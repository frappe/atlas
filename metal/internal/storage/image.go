package storage

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"time"

	"github.com/frappe/atlas/metal/internal/platform"
	"github.com/frappe/atlas/metal/internal/telemetry"
	"github.com/frappe/atlas/metal/internal/vm"
)

const (
	// imageVolumeBlockSize matches the guest file system block size, so a write
	// inside the guest does not turn into a read and rewrite on the host.
	imageVolumeBlockSize = "16k"

	// lastUsedFileName records when a VM last started from an image.
	lastUsedFileName = "last-used"

	// imageImportIntentFileName records an in-progress image import before ZFS
	// creates the base dataset so crash recovery can discover and clean it.
	imageImportIntentFileName = "import-intent.json"
)

// imageImportIntent records ownership of an in-progress image import.
type imageImportIntent struct {
	ImageReference string    `json:"image_reference"`
	Dataset        string    `json:"dataset"`
	CreatedAt      time.Time `json:"created_at"`
}

// deleteImage removes one image and its warm artifacts. An image with a VM disk
// cloned from it reports ErrInUse instead of being destroyed.
func (store *ImageStore) deleteImage(ctx context.Context, imageReference string) error {
	lock := store.imageLock(imageReference)
	lock.Lock()
	defer lock.Unlock()

	return store.deleteImageLocked(ctx, imageReference)
}

func (store *ImageStore) deleteImageLocked(ctx context.Context, imageReference string) error {
	if err := store.RemoveWarmImages(ctx, imageReference); err != nil {
		return err
	}
	if err := store.destroyUnusedImageDataset(ctx, imageReference); err != nil {
		return err
	}
	if err := os.RemoveAll(store.imageDirectory(imageReference)); err != nil {
		return err
	}
	return nil
}

func (store *ImageStore) destroyUnusedImageDataset(ctx context.Context, imageReference string) error {
	err := platform.Run(ctx, "zfs", "destroy", "-r", store.pool.baseDataset(imageReference))
	switch {
	case err == nil, isMissingZFSError(err):
		return nil
	case strings.Contains(strings.ToLower(err.Error()), "dependent clone"):
		return ErrInUse
	default:
		return err
	}
}

// imageManifest records the content an image reference is bound to.
type imageManifest struct {
	Format           string `json:"format,omitempty"`
	RootfsSHA256     string `json:"rootfs_sha256,omitempty"`
	BaseRootfsSHA256 string `json:"base_rootfs_sha256,omitempty"`
	KernelSHA256     string `json:"kernel_sha256,omitempty"`
	Architecture     string `json:"architecture"`
}

// ensureImage makes one image present and verified. A reference is bound to its
// content: the same name with different digests is a conflict, never an update.
// A partial import is removed, so a later call starts clean rather than resuming.
func (store *ImageStore) ensureImage(ctx context.Context, imageReference string, image vm.Image) error {
	lock := store.imageLock(imageReference)
	lock.Lock()
	defer lock.Unlock()

	return store.ensureImageLocked(ctx, imageReference, image)
}

// cloneEnsuredImage ensures imageReference is present and clones its snapshot
// into targetDataset while holding the image lock, so concurrent pruning
// cannot delete the base image before the dependent VM clone exists.
func (store *ImageStore) cloneEnsuredImage(
	ctx context.Context,
	imageReference string,
	image vm.Image,
	sourceSnapshot string,
	targetDataset string,
) error {
	lock := store.imageLock(imageReference)
	lock.Lock()
	defer lock.Unlock()

	if err := store.ensureImageLocked(ctx, imageReference, image); err != nil {
		return err
	}
	if sourceSnapshot == "" {
		sourceSnapshot = store.pool.baseSnapshot(imageReference)
	}
	return platform.Run(ctx, "zfs", "clone", sourceSnapshot, targetDataset)
}

func (store *ImageStore) ensureImageLocked(ctx context.Context, imageReference string, image vm.Image) error {
	// Holding imageLock guarantees no import runs for this reference, so any
	// leftover stream-* file is from an interrupted restore and safe to remove.
	store.removeStreamTempFiles(imageReference)

	storedManifest, found, err := store.loadImageManifest(imageReference)
	if err != nil {
		return err
	}
	manifest, err := manifestForImage(image)
	if err != nil {
		return err
	}
	if manifest.Architecture != runtime.GOARCH {
		return fmt.Errorf("%w: image architecture does not match the host", ErrImageIntegrity)
	}
	if found && storedManifest != manifest {
		return fmt.Errorf("%w: image reference %q already identifies different content", ErrImageConflict, imageReference)
	}
	artifactsExist, err := datasetExists(ctx, store.pool.baseDataset(imageReference))
	if err != nil {
		return err
	}
	readyExists := false
	if artifactsExist {
		readyExists, err = snapshotExists(ctx, store.pool.baseSnapshot(imageReference))
		if err != nil {
			return err
		}
	}

	// A cache hit requires a matching manifest, the base dataset, and @ready.
	if found && artifactsExist && readyExists {
		if err := store.ensureKernel(ctx, image.KernelURL, manifest.KernelSHA256); err != nil {
			return err
		}
		return store.recordImageUseLocked(imageReference, time.Now())
	}

	// Recover an incomplete or damaged entry only when ownership is proven.
	if found {
		if artifactsExist {
			if err := store.destroyUnusedImageDataset(ctx, imageReference); err != nil {
				return fmt.Errorf("remove incomplete image %q: %w", imageReference, err)
			}
		}
		if err := os.Remove(store.manifestFile(imageReference)); err != nil && !errors.Is(err, os.ErrNotExist) {
			return fmt.Errorf("invalidate stale image manifest %q: %w", imageReference, err)
		}
	} else if artifactsExist {
		_, hasIntent, err := store.loadImportIntent(imageReference)
		if err != nil {
			return err
		}
		if !hasIntent {
			return fmt.Errorf("%w: base dataset %s exists without image manifest or import intent", ErrImageConflict, store.pool.baseDataset(imageReference))
		}
		if err := store.destroyUnusedImageDataset(ctx, imageReference); err != nil {
			return fmt.Errorf("remove incomplete image %q: %w", imageReference, err)
		}
	}

	// Persist durable ownership before ZFS creates any dataset so restart pruning
	// can discover and clean an abandoned import.
	if err := store.saveImportIntent(imageReference); err != nil {
		return fmt.Errorf("save image import intent: %w", err)
	}

	// An import that does not reach the manifest write cleans up its artifacts,
	// retaining import-intent.json if dataset destruction fails so prune retries.
	completed := false
	startedAt := time.Now()
	defer func() {
		store.recordImport(imageReference, startedAt, completed)
		if completed {
			return
		}
		store.removeStreamTempFiles(imageReference)
		if err := store.destroyUnusedImageDataset(context.Background(), imageReference); err != nil {
			store.logger.Warn("remove incomplete image", "image", imageReference, "error", err)
			return
		}
		if err := os.RemoveAll(store.imageDirectory(imageReference)); err != nil {
			store.logger.Warn("remove incomplete image directory", "image", imageReference, "error", err)
		}
	}()

	if err := store.ensureKernel(ctx, image.KernelURL, manifest.KernelSHA256); err != nil {
		return err
	}
	if err := store.importRootFileSystem(ctx, imageReference, image, manifest); err != nil {
		return err
	}
	if err := store.saveImageManifest(imageReference, manifest); err != nil {
		return fmt.Errorf("save image manifest: %w", err)
	}
	_ = os.Remove(store.importIntentFile(imageReference))
	if err := store.recordImageUseLocked(imageReference, time.Now()); err != nil {
		store.logger.Warn("record imported image use", "image", imageReference, "error", err)
	}
	completed = true
	return nil
}

// recordImport logs and observes one image import, which a VM create can wait for.
func (store *ImageStore) recordImport(imageReference string, startedAt time.Time, completed bool) {
	result := "ok"
	if !completed {
		result = "failed"
	}
	duration := time.Since(startedAt)
	store.telemetry.Count("metal_image_imports_total", 1, telemetry.Labels{"result": result})
	store.telemetry.Observe("metal_image_import_duration_seconds", duration.Seconds(), telemetry.Labels{"result": result})
	store.logger.Info("image import finished", "component", "storage", "image", imageReference, "result", result, "duration", duration)
}

// manifestForImage builds and validates the manifest a policy asks for.
func manifestForImage(image vm.Image) (imageManifest, error) {
	if image.RootfsURL == "" || image.KernelURL == "" {
		return imageManifest{}, fmt.Errorf("%w: image and kernel URLs are required", ErrImageIntegrity)
	}
	manifest := imageManifest{
		RootfsSHA256: strings.ToLower(image.RootfsSHA256),
		KernelSHA256: strings.ToLower(image.KernelSHA256),
		Architecture: image.Architecture,
	}
	if !validSHA256(manifest.RootfsSHA256) || !validSHA256(manifest.KernelSHA256) {
		return imageManifest{}, fmt.Errorf("%w: rootfs and kernel SHA-256 digests are required", ErrImageIntegrity)
	}
	if manifest.Architecture == "" {
		return imageManifest{}, fmt.Errorf("%w: image architecture is required", ErrImageIntegrity)
	}

	switch vm.NormalizedImageFormat(image.Format) {
	case vm.ImageFormatRaw:
		if image.BaseRootfsURL != "" || image.BaseRootfsSHA256 != "" {
			return imageManifest{}, fmt.Errorf("%w: raw image cannot have a base rootfs", ErrImageIntegrity)
		}
	case vm.ImageFormatZFSStream:
		manifest.Format = vm.ImageFormatZFSStream
		if image.BaseRootfsURL != "" || image.BaseRootfsSHA256 != "" {
			if image.BaseRootfsURL == "" || image.BaseRootfsSHA256 == "" {
				return imageManifest{}, fmt.Errorf("%w: base rootfs URL and SHA-256 digest must both be set", ErrImageIntegrity)
			}
			manifest.BaseRootfsSHA256 = strings.ToLower(image.BaseRootfsSHA256)
			if !validSHA256(manifest.BaseRootfsSHA256) {
				return imageManifest{}, fmt.Errorf("%w: base rootfs SHA-256 digest is invalid", ErrImageIntegrity)
			}
		}
	default:
		return imageManifest{}, fmt.Errorf("%w: unsupported image format %q", ErrImageIntegrity, image.Format)
	}
	return manifest, nil
}

// validSHA256 reports whether value is a full hexadecimal SHA-256 digest.
func validSHA256(value string) bool {
	if len(value) != sha256.Size*2 {
		return false
	}
	_, err := hex.DecodeString(value)
	return err == nil
}

// loadImageManifest reads the stored manifest and reports whether one exists.
func (store *ImageStore) loadImageManifest(imageReference string) (imageManifest, bool, error) {
	data, err := os.ReadFile(store.manifestFile(imageReference))
	if errors.Is(err, os.ErrNotExist) {
		return imageManifest{}, false, nil
	}
	if err != nil {
		return imageManifest{}, false, fmt.Errorf("read image manifest: %w", err)
	}

	var manifest imageManifest
	if err := json.Unmarshal(data, &manifest); err != nil {
		return imageManifest{}, false, fmt.Errorf("decode image manifest: %w", err)
	}
	if manifest.Architecture == "" {
		return imageManifest{}, false, fmt.Errorf("%w: stored image manifest is invalid", ErrImageIntegrity)
	}
	if !validSHA256(manifest.RootfsSHA256) || !validSHA256(manifest.KernelSHA256) {
		return imageManifest{}, false, fmt.Errorf("%w: stored image manifest is invalid", ErrImageIntegrity)
	}
	switch vm.NormalizedImageFormat(manifest.Format) {
	case vm.ImageFormatRaw:
		manifest.Format = ""
		if manifest.BaseRootfsSHA256 != "" {
			return imageManifest{}, false, fmt.Errorf("%w: stored image manifest is invalid", ErrImageIntegrity)
		}
	case vm.ImageFormatZFSStream:
		manifest.Format = vm.ImageFormatZFSStream
		if manifest.BaseRootfsSHA256 != "" && !validSHA256(manifest.BaseRootfsSHA256) {
			return imageManifest{}, false, fmt.Errorf("%w: stored image manifest is invalid", ErrImageIntegrity)
		}
	default:
		return imageManifest{}, false, fmt.Errorf("%w: stored image manifest has unsupported format %q", ErrImageIntegrity, manifest.Format)
	}
	return manifest, true, nil
}

// saveImageManifest publishes the manifest that marks an import complete.
func (store *ImageStore) saveImageManifest(imageReference string, manifest imageManifest) error {
	data, err := json.Marshal(manifest)
	if err != nil {
		return err
	}
	data = append(data, '\n')

	return platform.WriteFile(store.manifestFile(imageReference), data, 0o644)
}

// ensureKernel makes one kernel present and verified. A stored kernel that
// fails verification is an integrity error, not a reason to download again.
func (store *ImageStore) ensureKernel(ctx context.Context, kernelURL, expectedDigest string) error {
	target := store.kernelFile(expectedDigest)
	if _, err := os.Stat(target); err == nil {
		if err := verifyFileSHA256(target, expectedDigest); err != nil {
			return fmt.Errorf("%w: stored kernel verification failed", ErrImageIntegrity)
		}
		return os.Chmod(target, 0o644)
	} else if !errors.Is(err, os.ErrNotExist) {
		return err
	}

	kernel := &temporaryFileDestination{directory: store.directory}
	if err := download(ctx, store.httpClient, kernelURL, expectedDigest, kernel, store.logger); err != nil {
		return fmt.Errorf("download kernel: %w", err)
	}
	defer os.Remove(kernel.file.Name())
	if err := os.MkdirAll(store.kernelsDirectory, 0o755); err != nil {
		return err
	}
	if err := os.Rename(kernel.file.Name(), target); err != nil {
		return err
	}
	return os.Chmod(target, 0o644)
}

// HasKernel reports whether one kernel is stored.
func (store *ImageStore) HasKernel(kernelSHA256 string) (bool, error) {
	_, err := os.Stat(store.kernelFile(kernelSHA256))
	if errors.Is(err, os.ErrNotExist) {
		return false, nil
	}
	return err == nil, err
}

// OpenKernel opens one stored kernel.
func (store *ImageStore) OpenKernel(kernelSHA256 string) (*os.File, error) {
	if !validSHA256(kernelSHA256) {
		return nil, fmt.Errorf("invalid kernel digest %q", kernelSHA256)
	}
	file, err := os.Open(store.kernelFile(kernelSHA256))
	if errors.Is(err, os.ErrNotExist) {
		return nil, ErrNotFound
	}
	return file, err
}

// StoreKernel stores one kernel from source after its digest matches.
func (store *ImageStore) StoreKernel(kernelSHA256 string, source io.Reader) error {
	if !validSHA256(kernelSHA256) {
		return fmt.Errorf("invalid kernel digest %q", kernelSHA256)
	}
	kernel := &temporaryFileDestination{directory: store.directory}
	writer, err := kernel.open(context.Background(), 0)
	if err != nil {
		return err
	}
	defer kernel.discard()

	hash := sha256.New()
	if _, err := io.Copy(io.MultiWriter(writer, hash), source); err != nil {
		return err
	}
	if !strings.EqualFold(hex.EncodeToString(hash.Sum(nil)), kernelSHA256) {
		return fmt.Errorf("%w: received kernel digest mismatch", ErrImageIntegrity)
	}
	if err := kernel.commit(); err != nil {
		return err
	}
	if err := os.MkdirAll(store.kernelsDirectory, 0o755); err != nil {
		return err
	}
	if err := os.Rename(kernel.file.Name(), store.kernelFile(kernelSHA256)); err != nil {
		return err
	}
	return os.Chmod(store.kernelFile(kernelSHA256), 0o644)
}

// importRootFileSystem imports the root file system into a fresh base dataset
// and snapshots it. Every failure destroys the partial dataset, so no
// half-written base image can be cloned.
func (store *ImageStore) importRootFileSystem(ctx context.Context, imageReference string, image vm.Image, manifest imageManifest) error {
	if manifest.Format == vm.ImageFormatZFSStream {
		return store.importZFSStreamRootFileSystem(ctx, imageReference, image, manifest)
	}

	volume := &volumeDestination{dataset: store.pool.baseDataset(imageReference)}
	if err := download(ctx, store.httpClient, image.RootfsURL, manifest.RootfsSHA256, volume, store.logger); err != nil {
		return fmt.Errorf("download root file system: %w", err)
	}
	if err := platform.Run(ctx, "zfs", "snapshot", store.pool.baseSnapshot(imageReference)); err != nil {
		volume.destroy()
		return err
	}
	return nil
}

// importZFSStreamRootFileSystem verifies each ZFS stream artifact into a
// private temporary file before feeding it to `zfs recv -u`, validates the
// received dataset is a volume, and snapshots @ready.
func (store *ImageStore) importZFSStreamRootFileSystem(ctx context.Context, imageReference string, image vm.Image, manifest imageManifest) (resultErr error) {
	dataset := store.pool.baseDataset(imageReference)
	directory := store.imageDirectory(imageReference)
	maxStreamBytes := store.maxStreamBytes
	defer func() {
		if resultErr != nil {
			_ = destroyIfPresent(context.Background(), dataset)
		}
	}()

	if image.BaseRootfsURL != "" {
		baseFile, err := downloadVerifiedStream(ctx, store.httpClient, image.BaseRootfsURL, manifest.BaseRootfsSHA256, directory, maxStreamBytes, store.logger)
		if err != nil {
			return fmt.Errorf("download base root file system: %w", err)
		}
		recvErr := receiveVerifiedZFSStream(ctx, dataset, baseFile.file)
		baseFile.discard()
		if recvErr != nil {
			return fmt.Errorf("receive base root file system: %w", recvErr)
		}
	}

	rootfsFile, err := downloadVerifiedStream(ctx, store.httpClient, image.RootfsURL, manifest.RootfsSHA256, directory, maxStreamBytes, store.logger)
	if err != nil {
		return fmt.Errorf("download root file system: %w", err)
	}
	recvErr := receiveVerifiedZFSStream(ctx, dataset, rootfsFile.file)
	rootfsFile.discard()
	if recvErr != nil {
		return fmt.Errorf("receive root file system: %w", recvErr)
	}

	if err := verifyReceivedVolume(ctx, dataset); err != nil {
		return err
	}
	if err := platform.Run(ctx, "zfs", "snapshot", store.pool.baseSnapshot(imageReference)); err != nil {
		return err
	}
	return nil
}

// snapshotExists reports whether a specific ZFS snapshot exists, distinguishing
// absence from query errors.
func snapshotExists(ctx context.Context, snapshot string) (bool, error) {
	err := platform.Run(ctx, "zfs", "list", "-Hp", "-t", "snapshot", "-o", "name", snapshot)
	if err == nil {
		return true, nil
	}
	if isMissingZFSError(err) {
		return false, nil
	}
	return false, fmt.Errorf("check ZFS snapshot %s: %w", snapshot, err)
}

// verifyReceivedVolume confirms that a received ZFS image dataset is a zvol.
func verifyReceivedVolume(ctx context.Context, dataset string) error {
	output, err := platform.Output(ctx, "zfs", "get", "-Hp", "-o", "value", "type", dataset)
	if err != nil {
		return fmt.Errorf("verify received dataset %s type: %w", dataset, err)
	}
	datasetType := strings.TrimSpace(output)
	if datasetType != "volume" {
		return fmt.Errorf("%w: received dataset %s has unexpected type %q", ErrImageIntegrity, dataset, datasetType)
	}
	return nil
}

func (store *ImageStore) importIntentFile(imageReference string) string {
	return filepath.Join(store.imageDirectory(imageReference), imageImportIntentFileName)
}

func (store *ImageStore) saveImportIntent(imageReference string) error {
	if err := os.MkdirAll(store.imageDirectory(imageReference), 0o750); err != nil {
		return err
	}
	return writeJSONFile(store.importIntentFile(imageReference), imageImportIntent{
		ImageReference: imageReference,
		Dataset:        store.pool.baseDataset(imageReference),
		CreatedAt:      time.Now().UTC(),
	}, 0o640)
}

func (store *ImageStore) loadImportIntent(imageReference string) (imageImportIntent, bool, error) {
	data, err := os.ReadFile(store.importIntentFile(imageReference))
	if errors.Is(err, os.ErrNotExist) {
		return imageImportIntent{}, false, nil
	}
	if err != nil {
		return imageImportIntent{}, false, err
	}
	var intent imageImportIntent
	if err := json.Unmarshal(data, &intent); err != nil {
		return imageImportIntent{}, false, fmt.Errorf("decode image import intent: %w", err)
	}
	if intent.ImageReference != imageReference || intent.Dataset != store.pool.baseDataset(imageReference) {
		return imageImportIntent{}, false, fmt.Errorf("image import intent mismatch for %q", imageReference)
	}
	return intent, true, nil
}

func (store *ImageStore) removeStreamTempFiles(imageReference string) {
	matches, err := filepath.Glob(filepath.Join(store.imageDirectory(imageReference), "stream-*"))
	if err != nil {
		return
	}
	for _, path := range matches {
		_ = os.Remove(path)
	}
}

// volumeDestination downloads into a new ZFS volume.
type volumeDestination struct {
	dataset string
	device  *os.File
}

// imageVolumeSizeMiB is the smallest whole MiB that holds an image. The import writes only the image bytes.
func imageVolumeSizeMiB(sizeBytes int64) int64 {
	return (sizeBytes + (1 << bytesToMiBShift) - 1) >> bytesToMiBShift
}

func (destination *volumeDestination) open(ctx context.Context, sizeBytes int64) (io.Writer, error) {
	if err := platform.Run(ctx, "zfs", "create", "-V", fmt.Sprintf("%dM", imageVolumeSizeMiB(sizeBytes)), "-o", "volblocksize="+imageVolumeBlockSize, destination.dataset); err != nil {
		return nil, err
	}
	devicePath := "/dev/zvol/" + destination.dataset
	if _, err := waitForBlockDevice(devicePath); err != nil {
		destination.destroy()
		return nil, err
	}
	device, err := os.OpenFile(devicePath, os.O_WRONLY, 0)
	if err != nil {
		destination.destroy()
		return nil, err
	}
	destination.device = device
	return &SparseWriter{File: device}, nil
}

func (destination *volumeDestination) commit() error {
	if err := destination.device.Sync(); err != nil {
		return err
	}
	return destination.device.Close()
}

func (destination *volumeDestination) discard() {
	if destination.device != nil {
		destination.device.Close()
		destination.device = nil
	}
	destination.destroy()
}

func (destination *volumeDestination) destroy() {
	_ = platform.Run(context.Background(), "zfs", "destroy", "-r", destination.dataset)
}

// newImageHTTPClient returns a client with timeouts suited to large artifacts. It
// reaches object storage over the private network when Atlas publishes an address.
func newImageHTTPClient(logger *slog.Logger) *http.Client {
	transport := http.DefaultTransport.(*http.Transport).Clone()
	dialer := net.Dialer{Timeout: 10 * time.Second, KeepAlive: 30 * time.Second}
	transport.DialContext = platform.NewPrivateServiceDialer(dialer, logger).DialContext
	transport.TLSHandshakeTimeout = 10 * time.Second
	transport.ResponseHeaderTimeout = 30 * time.Second
	transport.IdleConnTimeout = 90 * time.Second
	return &http.Client{Transport: transport, Timeout: downloadTimeout}
}

// SetImagePolicies atomically records the complete desired image policy set.
func (store *ImageStore) SetImagePolicies(ctx context.Context, images []vm.Image) error {
	if err := ctx.Err(); err != nil {
		return err
	}

	seen := make(map[string]struct{}, len(images))
	for _, image := range images {
		if _, found := seen[image.Name]; found {
			return fmt.Errorf("duplicate image reference %q", image.Name)
		}
		seen[image.Name] = struct{}{}
	}
	return writeJSONFile(store.policiesFile, images, 0o600)
}

// ImagePolicies returns the desired image policy set.
func (store *ImageStore) ImagePolicies(ctx context.Context) ([]vm.Image, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}

	data, err := os.ReadFile(store.policiesFile)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}

	var images []vm.Image
	if err := json.Unmarshal(data, &images); err != nil {
		return nil, fmt.Errorf("decode image policies: %w", err)
	}
	return images, nil
}

// EnsureImage downloads and verifies one compatible image.
func (store *ImageStore) EnsureImage(ctx context.Context, image vm.Image) error {
	if image.Architecture != runtime.GOARCH {
		return nil
	}
	return store.ensureImage(ctx, image.Name, image)
}

// RecordImageUse records a successful virtual machine start.
func (store *ImageStore) RecordImageUse(imageReference string, now time.Time) error {
	lock := store.imageLock(imageReference)
	lock.Lock()
	defer lock.Unlock()

	return store.recordImageUseLocked(imageReference, now)
}

func (store *ImageStore) recordImageUseLocked(imageReference string, now time.Time) error {
	path := filepath.Join(store.imageDirectory(imageReference), lastUsedFileName)
	return writeJSONFile(path, now.UTC(), 0o640)
}

// PruneImages removes idle images that are not retained by policy.
func (store *ImageStore) PruneImages(ctx context.Context, policies []vm.Image, now time.Time, maximumIdle time.Duration) error {
	retained := make(map[string]bool, len(policies))
	for _, policy := range policies {
		retained[policy.Name] = policy.CacheImage && policy.Architecture == runtime.GOARCH
	}

	entries, err := os.ReadDir(store.directory)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	var pruneErrors []error
	for _, entry := range entries {
		if !entry.IsDir() {
			continue
		}
		if err := ctx.Err(); err != nil {
			pruneErrors = append(pruneErrors, err)
			break
		}
		if err := store.pruneImage(ctx, entry.Name(), retained[entry.Name()], now, maximumIdle); err != nil {
			pruneErrors = append(pruneErrors, fmt.Errorf("prune image %s: %w", entry.Name(), err))
		}
	}
	return errors.Join(pruneErrors...)
}

// pruneImage removes one image that has been idle for longer than maximumIdle.
// Eligibility is rechecked under the image lock so pruning cannot race with an
// active or freshly completed import.
func (store *ImageStore) pruneImage(ctx context.Context, imageReference string, retained bool, now time.Time, maximumIdle time.Duration) error {
	lock := store.imageLock(imageReference)
	lock.Lock()
	defer lock.Unlock()

	// Holding imageLock guarantees no import runs for this reference, so any
	// leftover stream-* file is from an interrupted restore and safe to remove.
	store.removeStreamTempFiles(imageReference)
	if retained {
		return nil
	}

	_, hasManifest, err := store.loadImageManifest(imageReference)
	if err != nil {
		return err
	}
	if hasManifest {
		lastUsed, err := store.imageLastUsed(imageReference)
		if err != nil {
			return err
		}
		if now.Sub(lastUsed) < maximumIdle {
			return nil
		}
		err = store.deleteImageLocked(ctx, imageReference)
		if errors.Is(err, ErrInUse) {
			return nil
		}
		return err
	}

	intent, hasIntent, err := store.loadImportIntent(imageReference)
	if err != nil {
		return err
	}
	lastUsed, err := store.imageLastUsed(imageReference)
	if err != nil {
		return err
	}
	if hasIntent && !intent.CreatedAt.IsZero() && intent.CreatedAt.After(lastUsed) {
		lastUsed = intent.CreatedAt
	}
	if now.Sub(lastUsed) < maximumIdle {
		return nil
	}

	if hasIntent {
		err := store.deleteImageLocked(ctx, imageReference)
		if errors.Is(err, ErrInUse) {
			return nil
		}
		return err
	}
	exists, err := datasetExists(ctx, store.pool.baseDataset(imageReference))
	if err != nil {
		return err
	}
	if exists {
		return nil
	}
	return os.RemoveAll(store.imageDirectory(imageReference))
}

// PruneKernels removes kernels idle for longer than maximumIdle that no stored
// image and no listed VM uses.
func (store *ImageStore) PruneKernels(usedKernelSHA256s []string, now time.Time, maximumIdle time.Duration) error {
	images, err := os.ReadDir(store.directory)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	for _, image := range images {
		if !image.IsDir() {
			continue
		}
		manifest, found, err := store.loadImageManifest(image.Name())
		if err != nil {
			return err
		}
		if found {
			usedKernelSHA256s = append(usedKernelSHA256s, manifest.KernelSHA256)
		}
	}

	kernels, err := os.ReadDir(store.kernelsDirectory)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	for _, kernel := range kernels {
		if slices.ContainsFunc(usedKernelSHA256s, func(used string) bool { return strings.EqualFold(used, kernel.Name()) }) {
			continue
		}
		information, err := kernel.Info()
		if err != nil {
			return err
		}
		if now.Sub(information.ModTime()) < maximumIdle {
			continue
		}
		if err := os.Remove(store.kernelFile(kernel.Name())); err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
	}
	return nil
}

// imageLastUsed reports when an image was last started from. It falls back to
// the manifest time, then the directory time, so an image with no recorded use
// still ages out.
func (store *ImageStore) imageLastUsed(imageReference string) (time.Time, error) {
	data, err := os.ReadFile(filepath.Join(store.imageDirectory(imageReference), lastUsedFileName))
	if err == nil {
		var lastUsed time.Time
		if json.Unmarshal(data, &lastUsed) == nil && !lastUsed.IsZero() {
			return lastUsed, nil
		}
	}
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return time.Time{}, err
	}

	information, err := os.Stat(store.manifestFile(imageReference))
	if errors.Is(err, os.ErrNotExist) {
		// Use directory age for incomplete images.
		directory, directoryErr := os.Stat(store.imageDirectory(imageReference))
		if directoryErr != nil {
			return time.Time{}, nil
		}
		return directory.ModTime(), nil
	}
	if err != nil {
		return time.Time{}, err
	}
	return information.ModTime(), nil
}
