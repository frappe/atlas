// Package storage manages ZFS images, virtual machine disks, and snapshots.
package storage

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"path/filepath"
	"strings"
	"sync"

	"github.com/frappe/atlas/metal/internal/platform"
	"github.com/frappe/atlas/metal/internal/telemetry"
	"github.com/frappe/atlas/metal/internal/vm"
)

var (
	// ErrNotFound indicates that a disk, snapshot, or image does not exist.
	ErrNotFound = errors.New("storage: not found")

	// ErrInUse indicates that a host artifact has dependent virtual machines.
	ErrInUse = vm.ErrInUse

	// ErrImageConflict indicates that an image reference has different content.
	ErrImageConflict = errors.New("storage: image content conflict")

	// ErrImageIntegrity indicates that image verification failed.
	ErrImageIntegrity = errors.New("storage: image integrity check failed")

	// ErrInvalidUpload indicates that upload parts do not match the artifact.
	// The caller sent a bad request, so it must not read as a host fault.
	ErrInvalidUpload = errors.New("storage: invalid upload parts")

	// ErrInvalidSnapshot indicates an invalid snapshot format or bookmark name.
	ErrInvalidSnapshot = errors.New("storage: invalid snapshot request")

	// ErrBaseBookmarkMissing indicates that the requested differential base bookmark
	// does not exist on the VM dataset.
	ErrBaseBookmarkMissing = errors.New("storage: base bookmark not found")

	// ErrShuttingDown indicates that the store no longer accepts new work. The
	// caller should try again against the restarted daemon.
	ErrShuttingDown = errors.New("storage: shutting down")

	// ErrDiskNotFresh reports an existing VM disk that is not an unchanged clone of
	// the requested source snapshot. Warm memory must not resume over it.
	ErrDiskNotFresh = errors.New("storage: disk is not an unchanged clone")
)

// ZFSPool manages datasets in one ZFS pool.
type ZFSPool struct {
	name string
}

// VirtualMachineStore manages virtual machine disks.
type VirtualMachineStore struct {
	pool   *ZFSPool
	images *ImageStore
}

// ImageStore manages local image artifacts and cache policy.
type ImageStore struct {
	pool             *ZFSPool
	directory        string
	kernelsDirectory string
	policiesFile     string
	httpClient       *http.Client
	imageLocks       sync.Map
	maxStreamBytes   int64
	logger           *slog.Logger
	telemetry        *telemetry.Registry
}

// SnapshotStore manages staged snapshots and their uploads.
type SnapshotStore struct {
	pool          *ZFSPool
	images        *ImageStore
	directory     string
	httpClient    *http.Client
	snapshotLocks sync.Map
	bookmarkLocks sync.Map

	uploadsMutex      sync.Mutex
	uploads           map[string]*snapshotUpload
	deletingSnapshots map[string]int
	activeBookmarks   map[string]int
	lifecycleMutex    sync.Mutex
	rootContext       context.Context
	rootCancel        context.CancelFunc
	uploadsWaitGroup  sync.WaitGroup
	closed            bool
	logger            *slog.Logger
	telemetry         *telemetry.Registry
	runner            stagingCommandRunner
}

// stagingCommandRunner runs the ZFS commands used for staging cleanup.
type stagingCommandRunner interface {
	Run(ctx context.Context, name string, args ...string) error
	Output(ctx context.Context, name string, args ...string) (string, error)
}

// Stores contains the host storage services. They share one pool and one image
// store, so a disk clone and its base image always agree.
type Stores struct {
	Pool            *ZFSPool
	VirtualMachines *VirtualMachineStore
	Images          *ImageStore
	Snapshots       *SnapshotStore
}

// NewStores returns storage services for one ZFS pool.
func NewStores(parentContext context.Context, poolName, imagesDirectory string, logger *slog.Logger, registry *telemetry.Registry) Stores {
	rootContext, rootCancel := context.WithCancel(parentContext)
	if logger == nil {
		logger = slog.Default()
	}
	pool := &ZFSPool{name: poolName}
	baseDirectory := filepath.Dir(imagesDirectory)
	images := &ImageStore{
		pool:             pool,
		directory:        imagesDirectory,
		kernelsDirectory: filepath.Join(baseDirectory, "kernels"),
		policiesFile:     filepath.Join(baseDirectory, "image-policies.json"),
		httpClient:       newImageHTTPClient(logger),
		logger:           logger,
		telemetry:        registry,
	}

	return Stores{
		Pool:            pool,
		VirtualMachines: &VirtualMachineStore{pool: pool, images: images},
		Images:          images,
		Snapshots: &SnapshotStore{
			pool:              pool,
			images:            images,
			directory:         filepath.Join(baseDirectory, "snapshots"),
			httpClient:        newImageHTTPClient(logger),
			uploads:           make(map[string]*snapshotUpload),
			deletingSnapshots: make(map[string]int),
			activeBookmarks:   make(map[string]int),
			rootContext:       rootContext,
			rootCancel:        rootCancel,
			logger:            logger,
			telemetry:         registry,
			runner:            platform.HostRunner{},
		},
	}
}

// Shutdown stops new uploads and waits for active uploads to finish.
func (store *SnapshotStore) Shutdown(shutdownContext context.Context) error {
	store.lifecycleMutex.Lock()
	if !store.closed {
		store.closed = true
		store.rootCancel()
	}
	store.lifecycleMutex.Unlock()

	finished := make(chan struct{})
	go func() {
		store.uploadsWaitGroup.Wait()
		close(finished)
	}()
	select {
	case <-finished:
		return nil
	case <-shutdownContext.Done():
		return fmt.Errorf("wait for snapshot uploads: %w", shutdownContext.Err())
	}
}

// imageDirectory holds the manifest and warm artifacts of one image.
func (store *ImageStore) imageDirectory(imageReference string) string {
	return filepath.Join(store.directory, imageReference)
}

// kernelFile is one uncompressed kernel. Images with the same kernel share it.
func (store *ImageStore) kernelFile(kernelSHA256 string) string {
	return filepath.Join(store.kernelsDirectory, strings.ToLower(kernelSHA256))
}

// manifestFile records the content one image reference is bound to.
func (store *ImageStore) manifestFile(imageReference string) string {
	return filepath.Join(store.imageDirectory(imageReference), "manifest.json")
}

// imageLock returns the lock that serializes work on one image reference.
func (store *ImageStore) imageLock(imageReference string) *sync.Mutex {
	lock, _ := store.imageLocks.LoadOrStore(imageReference, &sync.Mutex{})
	return lock.(*sync.Mutex)
}

// snapshotLock serializes staging, upload, and delete of one snapshot.
func (store *SnapshotStore) snapshotLock(snapshotID string) *sync.Mutex {
	lock, _ := store.snapshotLocks.LoadOrStore(snapshotID, &sync.Mutex{})
	return lock.(*sync.Mutex)
}

// bookmarkLock serializes backup bookmark operations on one virtual machine.
func (store *SnapshotStore) bookmarkLock(virtualMachineID string) *sync.Mutex {
	lock, _ := store.bookmarkLocks.LoadOrStore(virtualMachineID, &sync.Mutex{})
	return lock.(*sync.Mutex)
}

// holdBackupBookmark marks a dataset#bookmark in use by an active send.
func (store *SnapshotStore) holdBackupBookmark(fullBookmark string) {
	if fullBookmark == "" {
		return
	}
	store.uploadsMutex.Lock()
	store.activeBookmarks[fullBookmark]++
	store.uploadsMutex.Unlock()
}

// releaseBackupBookmark clears one active send reference for dataset#bookmark.
func (store *SnapshotStore) releaseBackupBookmark(fullBookmark string) {
	if fullBookmark == "" {
		return
	}
	store.uploadsMutex.Lock()
	if count := store.activeBookmarks[fullBookmark]; count <= 1 {
		delete(store.activeBookmarks, fullBookmark)
	} else {
		store.activeBookmarks[fullBookmark] = count - 1
	}
	store.uploadsMutex.Unlock()
}

// isBackupBookmarkHeld reports whether an active send is using dataset#bookmark.
func (store *SnapshotStore) isBackupBookmarkHeld(fullBookmark string) bool {
	store.uploadsMutex.Lock()
	defer store.uploadsMutex.Unlock()
	return store.activeBookmarks[fullBookmark] > 0
}

// beginSnapshotDeletion blocks new upload admission for snapshotID while
// deletion cancels an active upload and removes staging resources.
func (store *SnapshotStore) beginSnapshotDeletion(snapshotID string) {
	store.uploadsMutex.Lock()
	store.deletingSnapshots[snapshotID]++
	store.uploadsMutex.Unlock()
}

// endSnapshotDeletion releases one deletion marker for snapshotID.
func (store *SnapshotStore) endSnapshotDeletion(snapshotID string) {
	store.uploadsMutex.Lock()
	if count := store.deletingSnapshots[snapshotID]; count <= 1 {
		delete(store.deletingSnapshots, snapshotID)
	} else {
		store.deletingSnapshots[snapshotID] = count - 1
	}
	store.uploadsMutex.Unlock()
}

// currentUpload returns the active upload for snapshotID, or nil if none runs.
func (store *SnapshotStore) currentUpload(snapshotID string) *snapshotUpload {
	store.uploadsMutex.Lock()
	defer store.uploadsMutex.Unlock()
	return store.uploads[snapshotID]
}

// snapshotDirectory holds the staged kernel and metadata of one snapshot.
func (store *SnapshotStore) snapshotDirectory(snapshotID string) string {
	return filepath.Join(store.directory, snapshotID)
}

// notFoundAware turns the ZFS "does not exist" message into ErrNotFound. ZFS
// reports a missing dataset on stderr, not with a distinct exit code.
func notFoundAware(err error) error {
	if err != nil && strings.Contains(err.Error(), "does not exist") {
		return ErrNotFound
	}

	return err
}

// VirtualMachineStorageRequest identifies the files and disk for one virtual machine.
type VirtualMachineStorageRequest struct {
	VirtualMachineID string
	ImageReference   string
	Image            vm.Image
	ChrootRoot       string
	UserID           uint32
	GroupID          uint32
	DiskMiB          int
	SourceSnapshot   string
	RescueImage      *vm.Image
}

// BootConfiguration contains the files that Firecracker needs to boot.
type BootConfiguration struct {
	Kernel     string
	KernelArgs string
	Drives     []Drive
}

// Drive describes one Firecracker block device.
type Drive struct {
	Path     string
	ReadOnly bool
	Root     bool
}

// Usage describes disk allocation.
type Usage = vm.DiskUsage
