package storage

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/frappe/atlas/metal/internal/platform"
	"github.com/frappe/atlas/metal/internal/vm"
	"github.com/google/uuid"
)

const stagingIntentFileName = "intent.json"

var errInvalidStagedSnapshot = errors.New("invalid staged snapshot metadata")

// stagingIntent records ZFS stream resources before creation so crash recovery
// can remove an orphaned snapshot and unverified bookmark without a staging clone.
type stagingIntent struct {
	ID                     string    `json:"id"`
	SourceVirtualMachineID string    `json:"source_virtual_machine_id"`
	SourceSnapshot         string    `json:"source_snapshot"`
	Bookmark               string    `json:"bookmark,omitempty"`
	CreatedAt              time.Time `json:"created_at"`
}

// ArtifactSize contains the exact artifact size. The controller needs the byte
// count to plan a multipart upload.
type ArtifactSize struct {
	SizeBytes int64
}

// StagedSnapshot describes a local image staging snapshot.
type StagedSnapshot struct {
	ID                     string
	SourceVirtualMachineID string
	Format                 string
	Rootfs                 ArtifactSize
	StreamSizeBytes        int64
	Bookmark               string
	SnapshotGUID           string
	Kernel                 ArtifactSize
}

// stagedSnapshotMetadata is the on-disk record of one staged snapshot. It
// survives a restart, so an upload can be reported and retried after one.
type stagedSnapshotMetadata struct {
	ID                     string `json:"id"`
	SourceVirtualMachineID string `json:"source_virtual_machine_id"`

	Format          string    `json:"format,omitempty"`
	BaseBookmark    string    `json:"base_bookmark,omitempty"`
	Bookmark        string    `json:"bookmark,omitempty"`
	SnapshotGUID    string    `json:"snapshot_guid,omitempty"`
	SourceSnapshot  string    `json:"source_snapshot"`
	RootfsSizeBytes int64     `json:"rootfs_size_bytes"`
	StreamSizeBytes int64     `json:"stream_size_bytes,omitempty"`
	KernelSizeBytes int64     `json:"kernel_size_bytes"`
	CreatedAt       time.Time `json:"created_at"`
	LastActivityAt  time.Time `json:"last_activity_at"`

	UploadState  string                `json:"upload_state,omitempty"`
	UploadError  string                `json:"upload_error,omitempty"`
	UploadResult *SnapshotUploadResult `json:"upload_result,omitempty"`

	RootfsProgress *artifactProgress `json:"rootfs_progress,omitempty"`
	KernelProgress *artifactProgress `json:"kernel_progress,omitempty"`
}

// artifactProgress records parts already stored for a resumable upload.
type artifactProgress struct {
	UploadID string       `json:"upload_id"`
	Parts    []storedPart `json:"parts,omitempty"`
}

// storedPart records a stored part and the compressed length used to validate reuse.
type storedPart struct {
	PartNumber int    `json:"part_number"`
	ETag       string `json:"etag"`
	SizeBytes  int64  `json:"size_bytes"`
}

// storedParts returns progress for this multipart upload ID.
func (progress *artifactProgress) storedParts(uploadID string) []storedPart {
	if progress == nil || progress.UploadID == "" || progress.UploadID != uploadID {
		return nil
	}
	return progress.Parts
}

// EnsureKernel downloads a kernel that the host does not have yet.
func (store *SnapshotStore) EnsureKernel(ctx context.Context, kernelURL, kernelSHA256 string) error {
	return store.images.ensureKernel(ctx, kernelURL, kernelSHA256)
}

// Stage creates a staged snapshot for the VM manager.
func (store *SnapshotStore) Stage(ctx context.Context, request vm.SnapshotRequest) (vm.StagedSnapshot, error) {
	if _, err := validateSnapshotFormat(request.Format, request.BaseBookmark); err != nil {
		return vm.StagedSnapshot{}, err
	}
	snapshotID, err := uuid.NewV7()
	if err != nil {
		return vm.StagedSnapshot{}, fmt.Errorf("generate snapshot identifier: %w", err)
	}
	staged, err := store.stageSnapshot(
		ctx,
		request.VirtualMachineID,
		snapshotID.String(),
		request.KernelSHA256,
		request.Format,
		request.BaseBookmark,
	)
	if err != nil {
		return vm.StagedSnapshot{}, err
	}
	return vm.StagedSnapshot{
		ID:                     staged.ID,
		SourceVirtualMachineID: staged.SourceVirtualMachineID,
		Format:                 staged.Format,
		RootfsSizeBytes:        staged.Rootfs.SizeBytes,
		StreamSizeBytes:        staged.StreamSizeBytes,
		Bookmark:               staged.Bookmark,
		SnapshotGUID:           staged.SnapshotGUID,
		KernelSizeBytes:        staged.Kernel.SizeBytes,
		KernelSHA256:           request.KernelSHA256,
	}, nil
}

// StageSnapshot creates a stable root file system clone and kernel link.
func (store *SnapshotStore) StageSnapshot(ctx context.Context, virtualMachineID, snapshotID, kernelSHA256 string) (StagedSnapshot, error) {
	return store.stageSnapshot(ctx, virtualMachineID, snapshotID, kernelSHA256, vm.ImageFormatRaw, "")
}

// stageSnapshot validates format options and creates one staged snapshot.
func (store *SnapshotStore) stageSnapshot(
	ctx context.Context,
	virtualMachineID, snapshotID, kernelSHA256, format, baseBookmark string,
) (StagedSnapshot, error) {
	normalizedFormat, err := validateSnapshotFormat(format, baseBookmark)
	if err != nil {
		return StagedSnapshot{}, err
	}
	if !vm.ValidIdentifier(virtualMachineID) {
		return StagedSnapshot{}, fmt.Errorf("%w: invalid virtual machine identifier %q", ErrInvalidSnapshot, virtualMachineID)
	}
	if !vm.ValidIdentifier(snapshotID) || strings.ContainsAny(snapshotID, "@# \t\r\n") {
		return StagedSnapshot{}, fmt.Errorf("%w: invalid snapshot identifier %q", ErrInvalidSnapshot, snapshotID)
	}

	lock := store.snapshotLock(snapshotID)
	lock.Lock()
	defer lock.Unlock()

	metadata, found, err := store.loadStagedSnapshot(snapshotID)
	if err != nil {
		return StagedSnapshot{}, err
	}
	if found {
		if metadata.SourceVirtualMachineID != virtualMachineID ||
			vm.NormalizedImageFormat(metadata.Format) != normalizedFormat ||
			metadata.BaseBookmark != baseBookmark {
			return StagedSnapshot{}, ErrInUse
		}
		return metadata.snapshot(), nil
	}

	if normalizedFormat == vm.ImageFormatZFSStream {
		return store.createZFSStreamStagedSnapshot(ctx, virtualMachineID, snapshotID, kernelSHA256, baseBookmark)
	}
	return store.createRawStagedSnapshot(ctx, virtualMachineID, snapshotID, kernelSHA256)
}

// createRawStagedSnapshot snapshots the live disk, clones it read-only, and
// stages the kernel beside it. A failure attempts to destroy the clone and
// snapshot, so a retry normally starts clean.
func (store *SnapshotStore) createRawStagedSnapshot(ctx context.Context, virtualMachineID, snapshotID, kernelSHA256 string) (_ StagedSnapshot, resultError error) {
	sourceSnapshot := store.pool.snapshot(virtualMachineID, snapshotID)
	stagingDataset := store.pool.stagingDataset(snapshotID)
	directory := store.snapshotDirectory(snapshotID)

	if err := os.MkdirAll(directory, 0o750); err != nil {
		return StagedSnapshot{}, err
	}
	defer func() {
		if resultError != nil {
			_ = store.runner.Run(context.Background(), "zfs", "destroy", "-r", stagingDataset)
			_ = store.runner.Run(context.Background(), "zfs", "destroy", sourceSnapshot)
			_ = os.RemoveAll(directory)
		}
	}()

	if err := store.runner.Run(ctx, "zfs", "snapshot", sourceSnapshot); err != nil {
		return StagedSnapshot{}, fmt.Errorf("create source disk snapshot: %w", err)
	}
	if err := store.runner.Run(ctx, "zfs", "clone", "-o", "readonly=on", sourceSnapshot, stagingDataset); err != nil {
		return StagedSnapshot{}, fmt.Errorf("create staging disk clone: %w", err)
	}

	rootfsSize, err := store.volumeSizeBytes(ctx, stagingDataset)
	if err != nil {
		return StagedSnapshot{}, fmt.Errorf("read staging disk size: %w", err)
	}
	kernelSize, err := store.stageKernel(ctx, kernelSHA256, filepath.Join(directory, "vmlinux"))
	if err != nil {
		return StagedSnapshot{}, err
	}

	now := time.Now().UTC()
	metadata := stagedSnapshotMetadata{
		ID:                     snapshotID,
		SourceVirtualMachineID: virtualMachineID,
		SourceSnapshot:         sourceSnapshot,
		RootfsSizeBytes:        rootfsSize,
		KernelSizeBytes:        kernelSize,
		CreatedAt:              now,
		LastActivityAt:         now,
	}
	if err := store.saveStagedSnapshot(metadata); err != nil {
		return StagedSnapshot{}, fmt.Errorf("save staging metadata: %w", err)
	}

	return metadata.snapshot(), nil
}

type streamStagingPlan struct {
	dataset           string
	sourceSnapshot    string
	directory         string
	bookmark          string
	fullBookmark      string
	estimateArguments []string
}

type streamRollbackState struct {
	plan              streamStagingPlan
	intent            stagingIntent
	attemptedSnapshot bool
	snapshotCollision bool
	attemptedBookmark bool
	bookmarkCollision bool
}

type streamMeasurements struct {
	rootfsSize   int64
	streamSize   int64
	kernelSize   int64
	snapshotGUID string
}

func (store *SnapshotStore) prepareZFSStreamPlan(virtualMachineID, snapshotID, baseBookmark string) (streamStagingPlan, error) {
	plan := streamStagingPlan{
		dataset:        store.pool.virtualMachineDataset(virtualMachineID),
		sourceSnapshot: store.pool.snapshot(virtualMachineID, snapshotID),
		directory:      store.snapshotDirectory(snapshotID),
	}
	if baseBookmark == "" {
		bookmark, err := backupBookmarkName(snapshotID)
		if err != nil {
			return streamStagingPlan{}, err
		}
		plan.bookmark = bookmark
		plan.fullBookmark = store.pool.bookmark(virtualMachineID, bookmark)
	}
	estimateArguments, err := backupSendArguments(store.pool, virtualMachineID, snapshotID, baseBookmark, true)
	if err != nil {
		return streamStagingPlan{}, err
	}
	plan.estimateArguments = estimateArguments
	return plan, nil
}

// createZFSStreamResources runs the ZFS snapshot and optional full bookmark
// commands, recording attempts and pre-existing collisions for safe rollback.
func (store *SnapshotStore) createZFSStreamResources(ctx context.Context, state *streamRollbackState) error {
	state.attemptedSnapshot = true
	if err := store.runner.Run(ctx, "zfs", "snapshot", state.plan.sourceSnapshot); err != nil {
		state.snapshotCollision = isExistingZFSError(err)
		return fmt.Errorf("create source disk snapshot: %w", notFoundAware(err))
	}
	if state.plan.bookmark == "" {
		return nil
	}
	state.attemptedBookmark = true
	if err := store.runner.Run(ctx, "zfs", "bookmark", state.plan.sourceSnapshot, state.plan.fullBookmark); err != nil {
		state.bookmarkCollision = isExistingZFSError(err)
		return fmt.Errorf("create backup bookmark: %w", err)
	}
	return nil
}

// rollback destroys non-colliding ZFS resources from a failed stream stage.
// Caller must hold bookmarkLock for the source VM.
func (state *streamRollbackState) rollback(store *SnapshotStore) []error {
	var rollbackErrors []error
	remainingBookmark := ""
	if state.attemptedBookmark && !state.bookmarkCollision {
		if err := store.destroyBookmarkIfPresent(context.Background(), state.plan.fullBookmark); err != nil {
			rollbackErrors = append(rollbackErrors, fmt.Errorf("rollback backup bookmark: %w", err))
			remainingBookmark = state.plan.bookmark
		}
	}
	snapshotCleaned := true
	if state.attemptedSnapshot && !state.snapshotCollision {
		if err := store.destroySnapshotIfPresent(context.Background(), state.plan.sourceSnapshot); err != nil {
			rollbackErrors = append(rollbackErrors, fmt.Errorf("rollback source snapshot: %w", err))
			snapshotCleaned = false
		}
	}
	return state.finalizeRollbackDirectory(store, snapshotCleaned, remainingBookmark, rollbackErrors)
}

func (state *streamRollbackState) finalizeRollbackDirectory(
	store *SnapshotStore,
	snapshotCleaned bool,
	remainingBookmark string,
	rollbackErrors []error,
) []error {
	if len(rollbackErrors) == 0 {
		if err := os.RemoveAll(state.plan.directory); err != nil {
			return []error{fmt.Errorf("remove failed staging directory: %w", err)}
		}
		return nil
	}
	if !snapshotCleaned {
		state.intent.Bookmark = remainingBookmark
		if err := store.saveStagedIntent(state.intent); err != nil {
			rollbackErrors = append(rollbackErrors, fmt.Errorf("update staging intent: %w", err))
		}
	}
	return rollbackErrors
}

func (store *SnapshotStore) measureZFSStreamArtifacts(
	ctx context.Context,
	plan streamStagingPlan,
	kernelSHA256 string,
) (streamMeasurements, error) {
	rootfsSize, err := store.volumeSizeBytes(ctx, plan.dataset)
	if err != nil {
		return streamMeasurements{}, fmt.Errorf("read source disk size: %w", err)
	}
	snapshotGUID, err := store.snapshotGUID(ctx, plan.sourceSnapshot)
	if err != nil {
		return streamMeasurements{}, fmt.Errorf("read source snapshot guid: %w", err)
	}
	streamSize, err := store.estimateStreamBytes(ctx, plan.estimateArguments)
	if err != nil {
		return streamMeasurements{}, err
	}
	kernelSize, err := store.stageKernel(ctx, kernelSHA256, filepath.Join(plan.directory, "vmlinux"))
	if err != nil {
		return streamMeasurements{}, err
	}
	return streamMeasurements{
		rootfsSize:   rootfsSize,
		streamSize:   streamSize,
		kernelSize:   kernelSize,
		snapshotGUID: snapshotGUID,
	}, nil
}

// createZFSStreamStagedSnapshot creates a snapshot, optional full-backup
// bookmark, stream estimate, and kernel link without a staging clone.
func (store *SnapshotStore) createZFSStreamStagedSnapshot(
	ctx context.Context,
	virtualMachineID, snapshotID, kernelSHA256, baseBookmark string,
) (_ StagedSnapshot, resultError error) {
	plan, err := store.prepareZFSStreamPlan(virtualMachineID, snapshotID, baseBookmark)
	if err != nil {
		return StagedSnapshot{}, err
	}

	bookmarkLock := store.bookmarkLock(virtualMachineID)
	bookmarkLock.Lock()
	defer bookmarkLock.Unlock()

	if err := store.verifyBaseBookmark(ctx, virtualMachineID, baseBookmark); err != nil {
		return StagedSnapshot{}, err
	}
	intent := stagingIntent{
		ID:                     snapshotID,
		SourceVirtualMachineID: virtualMachineID,
		SourceSnapshot:         plan.sourceSnapshot,
		Bookmark:               plan.bookmark,
		CreatedAt:              time.Now().UTC(),
	}
	if err := store.persistStagingIntent(plan.directory, intent); err != nil {
		return StagedSnapshot{}, err
	}

	state := &streamRollbackState{plan: plan, intent: intent}
	defer func() {
		if resultError != nil {
			resultError = errors.Join(append([]error{resultError}, state.rollback(store)...)...)
		}
	}()

	if err := store.createZFSStreamResources(ctx, state); err != nil {
		return StagedSnapshot{}, err
	}
	measured, err := store.measureZFSStreamArtifacts(ctx, plan, kernelSHA256)
	if err != nil {
		return StagedSnapshot{}, err
	}

	now := time.Now().UTC()
	metadata := stagedSnapshotMetadata{
		ID: snapshotID, SourceVirtualMachineID: virtualMachineID,
		Format: vm.ImageFormatZFSStream, BaseBookmark: baseBookmark,
		Bookmark: plan.bookmark, SnapshotGUID: measured.snapshotGUID,
		SourceSnapshot: plan.sourceSnapshot, RootfsSizeBytes: measured.rootfsSize,
		StreamSizeBytes: measured.streamSize, KernelSizeBytes: measured.kernelSize,
		CreatedAt: now, LastActivityAt: now,
	}
	if err := store.saveStagedSnapshot(metadata); err != nil {
		return StagedSnapshot{}, fmt.Errorf("save staging metadata: %w", err)
	}
	_ = os.Remove(store.intentFile(snapshotID))
	return metadata.snapshot(), nil
}

func (store *SnapshotStore) persistStagingIntent(directory string, intent stagingIntent) error {
	if err := os.MkdirAll(directory, 0o750); err != nil {
		return err
	}
	if err := store.saveStagedIntent(intent); err != nil {
		return fmt.Errorf("save staging intent: %w", err)
	}
	return nil
}

// verifyBaseBookmark checks that the VM dataset and base bookmark exist.
func (store *SnapshotStore) verifyBaseBookmark(ctx context.Context, virtualMachineID, baseBookmark string) error {
	if baseBookmark == "" {
		return nil
	}
	dataset := store.pool.virtualMachineDataset(virtualMachineID)
	if _, err := store.runner.Output(ctx, "zfs", "list", "-Hp", "-o", "name", dataset); err != nil {
		if isMissingZFSError(err) {
			return fmt.Errorf("verify source dataset %s: %w", dataset, ErrNotFound)
		}
		return fmt.Errorf("verify source dataset %s: %w", dataset, err)
	}

	fullBookmark := store.pool.bookmark(virtualMachineID, baseBookmark)
	if _, err := store.runner.Output(ctx, "zfs", "list", "-Hp", "-t", "bookmark", "-o", "name", fullBookmark); err != nil {
		if isMissingZFSError(err) {
			return fmt.Errorf("verify base bookmark %s: %w", baseBookmark, ErrBaseBookmarkMissing)
		}
		return fmt.Errorf("verify base bookmark %s: %w", baseBookmark, err)
	}
	return store.ensureBookmarkEligible(baseBookmark)
}

// volumeSizeBytes reads the provisioned size of one ZFS volume.
func (store *SnapshotStore) volumeSizeBytes(ctx context.Context, dataset string) (int64, error) {
	output, err := store.runner.Output(ctx, "zfs", "get", "-Hp", "-o", "value", "volsize", dataset)
	if err != nil {
		return 0, notFoundAware(err)
	}
	sizeBytes, err := strconv.ParseInt(strings.TrimSpace(output), 10, 64)
	if err != nil {
		return 0, err
	}
	if sizeBytes <= 0 {
		return 0, fmt.Errorf("dataset %s returned invalid volsize %d", dataset, sizeBytes)
	}
	return sizeBytes, nil
}

// snapshotGUID reads and validates the decimal uint64 GUID of one snapshot.
func (store *SnapshotStore) snapshotGUID(ctx context.Context, snapshot string) (string, error) {
	output, err := store.runner.Output(ctx, "zfs", "get", "-Hp", "-o", "value", "guid", snapshot)
	if err != nil {
		return "", notFoundAware(err)
	}
	guid := strings.TrimSpace(output)
	parsed, err := strconv.ParseUint(guid, 10, 64)
	if err != nil || parsed == 0 {
		return "", fmt.Errorf("snapshot %s returned invalid guid %q", snapshot, guid)
	}
	return guid, nil
}

// estimateStreamBytes runs zfs send -nP and parses the estimated byte size.
func (store *SnapshotStore) estimateStreamBytes(ctx context.Context, arguments []string) (int64, error) {
	output, err := store.runner.Output(ctx, "zfs", arguments...)
	if err != nil {
		return 0, fmt.Errorf("estimate snapshot stream size: %w", err)
	}
	streamSize, err := parseSendSizeBytes(output)
	if err != nil {
		return 0, fmt.Errorf("parse snapshot stream size: %w", err)
	}
	if streamSize <= 0 {
		return 0, fmt.Errorf("estimate snapshot stream size: invalid size %d", streamSize)
	}
	return streamSize, nil
}

// stageKernel places the VM kernel beside the staged disk and returns its
// size. A hard link is used when the staging directory shares a file system.
func (store *SnapshotStore) stageKernel(ctx context.Context, kernelSHA256, destination string) (int64, error) {
	source := store.images.kernelFile(kernelSHA256)
	if err := os.Link(source, destination); err != nil {
		if err := copyReflink(ctx, source, destination); err != nil {
			return 0, fmt.Errorf("stage kernel: %w", err)
		}
	}

	information, err := os.Stat(destination)
	if err != nil {
		return 0, fmt.Errorf("read staged kernel size: %w", err)
	}
	return information.Size(), nil
}

// DeleteSnapshot cancels any running upload, waits for it to stop, and then
// removes the staging clone, the source snapshot, and the staged files.
func (store *SnapshotStore) DeleteSnapshot(ctx context.Context, snapshotID string) error {
	store.beginSnapshotDeletion(snapshotID)
	defer store.endSnapshotDeletion(snapshotID)

	lock := store.snapshotLock(snapshotID)
	for {
		lock.Lock()
		upload := store.currentUpload(snapshotID)
		if upload == nil {
			break
		}
		upload.cancel()
		lock.Unlock()
		<-upload.done
	}
	defer lock.Unlock()

	metadata, found, err := store.loadStagedSnapshot(snapshotID)
	if errors.Is(err, errInvalidStagedSnapshot) {
		store.logger.Warn("remove staged snapshot with invalid metadata", "snapshot_id", snapshotID, "error", err)
		if cleaned, intentErr := store.cleanupStagedIntent(ctx, snapshotID); intentErr != nil || cleaned {
			return intentErr
		}
		return store.deleteStagedSnapshotWithoutMetadata(ctx, snapshotID)
	}
	if err != nil {
		return err
	}
	if !found {
		_, err := store.cleanupStagedIntent(ctx, snapshotID)
		return err
	}

	return store.deleteStagedSnapshot(ctx, snapshotID, metadata)
}

// deleteStagedSnapshot removes the staging resources and files for one snapshot.
func (store *SnapshotStore) deleteStagedSnapshot(
	ctx context.Context,
	snapshotID string,
	metadata stagedSnapshotMetadata,
) error {
	if metadata.Format == vm.ImageFormatZFSStream {
		return store.deleteZFSStreamStagedSnapshot(ctx, snapshotID, metadata)
	}

	if err := store.destroyIfPresent(ctx, store.pool.stagingDataset(snapshotID)); err != nil {
		return fmt.Errorf("remove staging disk: %w", err)
	}
	if err := store.destroySnapshotIfPresent(ctx, metadata.SourceSnapshot); err != nil {
		return fmt.Errorf("release source disk snapshot: %w", err)
	}
	if err := os.RemoveAll(store.snapshotDirectory(snapshotID)); err != nil {
		return fmt.Errorf("remove staging files: %w", err)
	}

	return nil
}

// deleteZFSStreamStagedSnapshot removes a ZFS-stream source snapshot and
// staging files. It retains a completed full backup's bookmark and never
// touches a referenced base bookmark.
func (store *SnapshotStore) deleteZFSStreamStagedSnapshot(
	ctx context.Context,
	snapshotID string,
	metadata stagedSnapshotMetadata,
) error {
	if err := store.destroySnapshotIfPresent(ctx, metadata.SourceSnapshot); err != nil {
		return fmt.Errorf("release source disk snapshot: %w", err)
	}
	if metadata.Bookmark != "" && metadata.UploadState != UploadStateCompleted {
		bookmarkLock := store.bookmarkLock(metadata.SourceVirtualMachineID)
		bookmarkLock.Lock()
		err := store.destroyBookmarkIfPresent(ctx, store.pool.bookmark(metadata.SourceVirtualMachineID, metadata.Bookmark))
		bookmarkLock.Unlock()
		if err != nil {
			return fmt.Errorf("remove unverified backup bookmark: %w", err)
		}
	}
	if err := os.RemoveAll(store.snapshotDirectory(snapshotID)); err != nil {
		return fmt.Errorf("remove staging files: %w", err)
	}

	return nil
}

// deleteStagedSnapshotWithoutMetadata reads the clone origin from ZFS before
// it removes a staging record with corrupt metadata.
func (store *SnapshotStore) deleteStagedSnapshotWithoutMetadata(ctx context.Context, snapshotID string) error {
	origin, err := store.stagingOrigin(ctx, snapshotID)
	if err != nil {
		return err
	}
	if origin == "" {
		if store.hasMalformedStreamMetadata(snapshotID) {
			return errInvalidStagedSnapshot
		}
		if err := store.destroyIfPresent(ctx, store.pool.stagingDataset(snapshotID)); err != nil {
			return fmt.Errorf("remove staging disk: %w", err)
		}
		if err := os.RemoveAll(store.snapshotDirectory(snapshotID)); err != nil {
			return fmt.Errorf("remove staging files: %w", err)
		}
		return nil
	}

	virtualMachineID := strings.TrimSuffix(
		strings.TrimPrefix(origin, store.pool.virtualMachineDataset("")),
		"@"+snapshotID,
	)
	recoveryTime := time.Unix(0, 0).UTC()
	metadata := stagedSnapshotMetadata{
		ID:                     snapshotID,
		SourceVirtualMachineID: virtualMachineID,
		SourceSnapshot:         origin,
		RootfsSizeBytes:        1,
		KernelSizeBytes:        1,
		CreatedAt:              recoveryTime,
		LastActivityAt:         recoveryTime,
	}
	if err := store.saveStagedSnapshot(metadata); err != nil {
		return fmt.Errorf("save recovered staging metadata: %w", err)
	}
	return store.deleteStagedSnapshot(ctx, snapshotID, metadata)
}

// stagingOrigin returns the source snapshot of a staging clone. It accepts a
// clone that is already absent.
func (store *SnapshotStore) stagingOrigin(ctx context.Context, snapshotID string) (string, error) {
	output, err := store.runner.Output(
		ctx,
		"zfs",
		"get",
		"-Hp",
		"-o",
		"value",
		"origin",
		store.pool.stagingDataset(snapshotID),
	)
	if err != nil {
		if strings.Contains(err.Error(), "does not exist") {
			return "", nil
		}
		return "", fmt.Errorf("read staging disk origin: %w", err)
	}
	origin := strings.TrimSpace(output)
	if origin == "-" {
		return "", nil
	}
	expectedPrefix := store.pool.virtualMachineDataset("")
	virtualMachineID := strings.TrimSuffix(strings.TrimPrefix(origin, expectedPrefix), "@"+snapshotID)
	if !strings.HasPrefix(origin, expectedPrefix) ||
		!strings.HasSuffix(origin, "@"+snapshotID) ||
		!vm.ValidIdentifier(virtualMachineID) {
		return "", fmt.Errorf("staging disk returned invalid origin")
	}
	return origin, nil
}

// destroySnapshotIfPresent removes one snapshot without recursion and accepts
// one that is already gone.
func (store *SnapshotStore) destroySnapshotIfPresent(ctx context.Context, snapshot string) error {
	err := store.runner.Run(ctx, "zfs", "destroy", snapshot)
	if err != nil && !isMissingZFSError(err) {
		return err
	}
	return nil
}

// destroyIfPresent removes a dataset and accepts one that is already gone.
func (store *SnapshotStore) destroyIfPresent(ctx context.Context, dataset string) error {
	err := store.runner.Run(ctx, "zfs", "destroy", "-r", dataset)
	if err != nil && !isMissingZFSError(err) {
		return err
	}
	return nil
}

// destroyIfPresent removes a dataset and accepts one that is already gone.
func destroyIfPresent(ctx context.Context, dataset string) error {
	err := platform.Run(ctx, "zfs", "destroy", "-r", dataset)
	if err != nil && !strings.Contains(err.Error(), "does not exist") {
		return err
	}
	return nil
}

// loadStagedSnapshot reads and validates one staging record.
func (store *SnapshotStore) loadStagedSnapshot(snapshotID string) (stagedSnapshotMetadata, bool, error) {
	data, err := os.ReadFile(filepath.Join(store.snapshotDirectory(snapshotID), "metadata.json"))
	if errors.Is(err, os.ErrNotExist) {
		return stagedSnapshotMetadata{}, false, nil
	}
	if err != nil {
		return stagedSnapshotMetadata{}, false, err
	}

	var metadata stagedSnapshotMetadata
	if err := json.Unmarshal(data, &metadata); err != nil {
		return stagedSnapshotMetadata{}, false, fmt.Errorf("%w: %v", errInvalidStagedSnapshot, err)
	}
	if err := validateStagedSnapshotMetadata(store.pool, snapshotID, metadata); err != nil {
		return stagedSnapshotMetadata{}, false, err
	}
	return metadata, true, nil
}

// hasMalformedStreamMetadata reports whether an unreadable or invalid
// metadata.json appears to belong to a ZFS stream staging record.
func (store *SnapshotStore) hasMalformedStreamMetadata(snapshotID string) bool {
	data, err := os.ReadFile(filepath.Join(store.snapshotDirectory(snapshotID), "metadata.json"))
	if err != nil {
		return false
	}
	var metadata stagedSnapshotMetadata
	if err := json.Unmarshal(data, &metadata); err != nil {
		return false
	}
	return metadata.Format == vm.ImageFormatZFSStream ||
		metadata.Bookmark != "" ||
		metadata.BaseBookmark != "" ||
		metadata.SnapshotGUID != "" ||
		metadata.StreamSizeBytes != 0
}

// validateStagedSnapshotMetadata checks common and format-specific record fields.
func validateStagedSnapshotMetadata(pool *ZFSPool, snapshotID string, metadata stagedSnapshotMetadata) error {
	if err := validateCommonStagedMetadata(pool, snapshotID, metadata); err != nil {
		return err
	}
	normalizedFormat, err := validateSnapshotFormat(metadata.Format, metadata.BaseBookmark)
	if err != nil {
		return errInvalidStagedSnapshot
	}
	if normalizedFormat == vm.ImageFormatRaw {
		return validateRawStagedMetadata(metadata)
	}
	return validateZFSStreamStagedMetadata(snapshotID, metadata)
}

func validateStagingTarget(pool *ZFSPool, snapshotID, virtualMachineID, sourceSnapshot string) error {
	if !vm.ValidIdentifier(virtualMachineID) {
		return errInvalidStagedSnapshot
	}
	if sourceSnapshot != pool.snapshot(virtualMachineID, snapshotID) {
		return errInvalidStagedSnapshot
	}
	return nil
}

func validateOwnedBookmark(snapshotID, bookmark string, required bool) error {
	if bookmark == "" {
		if required {
			return errInvalidStagedSnapshot
		}
		return nil
	}
	expectedBookmark, err := backupBookmarkName(snapshotID)
	if err != nil || bookmark != expectedBookmark {
		return errInvalidStagedSnapshot
	}
	return nil
}

func validateCommonStagedMetadata(pool *ZFSPool, snapshotID string, metadata stagedSnapshotMetadata) error {
	if metadata.ID != snapshotID {
		return errInvalidStagedSnapshot
	}
	if err := validateStagingTarget(pool, snapshotID, metadata.SourceVirtualMachineID, metadata.SourceSnapshot); err != nil {
		return err
	}
	if metadata.RootfsSizeBytes <= 0 || metadata.KernelSizeBytes <= 0 {
		return errInvalidStagedSnapshot
	}
	if metadata.CreatedAt.IsZero() || metadata.LastActivityAt.IsZero() {
		return errInvalidStagedSnapshot
	}
	return nil
}

func validateRawStagedMetadata(metadata stagedSnapshotMetadata) error {
	if metadata.Bookmark != "" || metadata.SnapshotGUID != "" || metadata.StreamSizeBytes != 0 {
		return errInvalidStagedSnapshot
	}
	return nil
}

func validateZFSStreamStagedMetadata(snapshotID string, metadata stagedSnapshotMetadata) error {
	if metadata.StreamSizeBytes <= 0 || metadata.SnapshotGUID == "" {
		return errInvalidStagedSnapshot
	}
	parsedGUID, err := strconv.ParseUint(metadata.SnapshotGUID, 10, 64)
	if err != nil || parsedGUID == 0 {
		return errInvalidStagedSnapshot
	}
	if metadata.BaseBookmark != "" {
		if metadata.Bookmark != "" {
			return errInvalidStagedSnapshot
		}
		return nil
	}
	return validateOwnedBookmark(snapshotID, metadata.Bookmark, true)
}

func validateStagedIntent(pool *ZFSPool, snapshotID string, intent stagingIntent) error {
	if intent.ID != snapshotID {
		return errInvalidStagedSnapshot
	}
	if err := validateStagingTarget(pool, snapshotID, intent.SourceVirtualMachineID, intent.SourceSnapshot); err != nil {
		return err
	}
	return validateOwnedBookmark(snapshotID, intent.Bookmark, false)
}

// saveStagedSnapshot replaces one staging record.
func (store *SnapshotStore) saveStagedSnapshot(metadata stagedSnapshotMetadata) error {
	path := filepath.Join(store.snapshotDirectory(metadata.ID), "metadata.json")
	return writeJSONFile(path, metadata, 0o640)
}

func (store *SnapshotStore) intentFile(snapshotID string) string {
	return filepath.Join(store.snapshotDirectory(snapshotID), stagingIntentFileName)
}

func (store *SnapshotStore) saveStagedIntent(intent stagingIntent) error {
	return writeJSONFile(store.intentFile(intent.ID), intent, 0o640)
}

// cleanupStagedIntent removes orphaned ZFS stream resources recorded before a crash.
func (store *SnapshotStore) cleanupStagedIntent(ctx context.Context, snapshotID string) (bool, error) {
	data, err := os.ReadFile(store.intentFile(snapshotID))
	if errors.Is(err, os.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, err
	}

	var intent stagingIntent
	if err := json.Unmarshal(data, &intent); err != nil {
		return false, fmt.Errorf("decode staging intent: %w", err)
	}
	if err := validateStagedIntent(store.pool, snapshotID, intent); err != nil {
		return false, err
	}
	if err := store.destroySnapshotIfPresent(ctx, intent.SourceSnapshot); err != nil {
		return false, fmt.Errorf("release crashed snapshot: %w", err)
	}
	if err := store.destroyOwnedBookmark(ctx, intent.SourceVirtualMachineID, intent.Bookmark); err != nil {
		return false, fmt.Errorf("remove crashed backup bookmark: %w", err)
	}
	if err := os.RemoveAll(store.snapshotDirectory(snapshotID)); err != nil {
		return false, fmt.Errorf("remove crashed staging files: %w", err)
	}
	return true, nil
}

func (store *SnapshotStore) destroyOwnedBookmark(ctx context.Context, virtualMachineID, bookmark string) error {
	if bookmark == "" {
		return nil
	}
	bookmarkLock := store.bookmarkLock(virtualMachineID)
	bookmarkLock.Lock()
	defer bookmarkLock.Unlock()
	return store.destroyBookmarkIfPresent(ctx, store.pool.bookmark(virtualMachineID, bookmark))
}

// PruneStagedSnapshots removes staging with no recent activity.
func (store *SnapshotStore) PruneStagedSnapshots(
	ctx context.Context,
	now time.Time,
	maximumIdle time.Duration,
) error {
	entries, err := os.ReadDir(store.directory)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}

	for _, entry := range entries {
		if !entry.IsDir() {
			continue
		}
		if err := store.pruneStagedSnapshot(ctx, entry.Name(), now, maximumIdle); err != nil {
			return fmt.Errorf("prune snapshot %s: %w", entry.Name(), err)
		}
	}

	return nil
}

// pruneStagedSnapshot removes staging that has been idle past maximumIdle.
func (store *SnapshotStore) pruneStagedSnapshot(
	ctx context.Context,
	snapshotID string,
	now time.Time,
	maximumIdle time.Duration,
) error {
	lock := store.snapshotLock(snapshotID)
	lock.Lock()
	defer lock.Unlock()
	if store.isUploadRunning(snapshotID) {
		return nil
	}

	metadata, found, err := store.loadStagedSnapshot(snapshotID)
	if errors.Is(err, errInvalidStagedSnapshot) {
		store.logger.Warn("remove staged snapshot with invalid metadata", "snapshot_id", snapshotID, "error", err)
		if cleaned, intentErr := store.cleanupStagedIntent(ctx, snapshotID); intentErr != nil || cleaned {
			return intentErr
		}
		return store.deleteStagedSnapshotWithoutMetadata(ctx, snapshotID)
	}
	if err != nil {
		return err
	}
	if !found {
		_, err := store.cleanupStagedIntent(ctx, snapshotID)
		return err
	}
	if now.Sub(metadata.LastActivityAt) < maximumIdle {
		return nil
	}

	return store.deleteStagedSnapshot(ctx, snapshotID, metadata)
}

// snapshot returns the caller-facing view of one staging record.
func (metadata stagedSnapshotMetadata) snapshot() StagedSnapshot {
	return StagedSnapshot{
		ID:                     metadata.ID,
		SourceVirtualMachineID: metadata.SourceVirtualMachineID,
		Format:                 vm.NormalizedImageFormat(metadata.Format),
		Rootfs:                 ArtifactSize{SizeBytes: metadata.RootfsSizeBytes},
		StreamSizeBytes:        metadata.StreamSizeBytes,
		Bookmark:               metadata.Bookmark,
		SnapshotGUID:           metadata.SnapshotGUID,
		Kernel:                 ArtifactSize{SizeBytes: metadata.KernelSizeBytes},
	}
}

// writeJSONFile publishes one JSON document with an atomic rename.
func writeJSONFile(path string, value any, mode os.FileMode) error {
	data, err := json.MarshalIndent(value, "", "  ")
	if err != nil {
		return err
	}
	data = append(data, '\n')

	return platform.WriteFile(path, data, mode)
}
