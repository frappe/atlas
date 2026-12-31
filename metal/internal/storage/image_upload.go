package storage

import (
	"context"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"sync"
	"sync/atomic"
	"time"

	"github.com/frappe/atlas/metal/internal/telemetry"
	"github.com/frappe/atlas/metal/internal/vm"
)

// Artifact names for the stored upload progress of one staged snapshot.
const (
	rootfsArtifact = "rootfs"
	kernelArtifact = "kernel"
)

const (
	// uploadPartAttempts retries transient failures without restarting the artifact.
	uploadPartAttempts = 3
	uploadRetryDelay   = 2 * time.Second

	minimumPartSizeBytes = 5 << 20
	maximumPartSizeBytes = 5 << 30
)

// errRetryableUpload marks a part failure worth repeating.
var errRetryableUpload = errors.New("retryable upload failure")

// SnapshotUploadPart is one presigned destination for a part of an artifact.
type SnapshotUploadPart struct {
	PartNumber int
	URL        string
}

// SnapshotArtifactUpload contains all upload parts for one artifact.
type SnapshotArtifactUpload struct {
	// UploadID identifies the multipart upload for resumable part progress.
	UploadID      string
	PartSizeBytes int64
	Parts         []SnapshotUploadPart
}

// SnapshotUploadRequest contains upload URLs for each image artifact. A nil
// Kernel skips the kernel, which the controller already stores.
type SnapshotUploadRequest struct {
	Rootfs SnapshotArtifactUpload
	Kernel *SnapshotArtifactUpload
}

// UploadedPart contains the ETag returned for one part.
type UploadedPart struct {
	PartNumber int    `json:"part_number"`
	ETag       string `json:"etag"`
}

// UploadedArtifact describes one uploaded artifact. SizeBytes is the
// uncompressed image and StoredSizeBytes is what the object store holds.
type UploadedArtifact struct {
	SizeBytes       int64          `json:"size_bytes"`
	StoredSizeBytes int64          `json:"stored_size_bytes"`
	SHA256          string         `json:"sha256"`
	Parts           []UploadedPart `json:"parts"`
}

// SnapshotUploadResult describes the uploaded image artifacts.
type SnapshotUploadResult struct {
	Rootfs UploadedArtifact  `json:"rootfs"`
	Kernel *UploadedArtifact `json:"kernel,omitempty"`
}

// Snapshot upload states recorded in the staging metadata.
const (
	UploadStatePending   = "pending"
	UploadStateUploading = "uploading"
	UploadStateCompleted = "completed"
	UploadStateFailed    = "failed"
)

// SnapshotUploadStatus reports the upload progress of one staged snapshot.
type SnapshotUploadStatus struct {
	ID            string
	State         string
	UploadedBytes int64
	TotalBytes    int64
	Result        SnapshotUploadResult
	Error         string
}

// snapshotUpload lets deletion stop and wait for its upload goroutine.
type snapshotUpload struct {
	cancel   context.CancelFunc
	done     chan struct{}
	uploaded atomic.Int64
}

// StartUpload begins an asynchronous artifact upload and returns at once. It is
// idempotent: a call while an upload runs, or after it completes, does nothing.
func (store *SnapshotStore) StartUpload(_ context.Context, snapshotID string, request SnapshotUploadRequest) error {
	store.lifecycleMutex.Lock()
	if store.closed {
		store.lifecycleMutex.Unlock()
		return ErrShuttingDown
	}
	store.uploadsWaitGroup.Add(1)
	rootContext := store.rootContext
	store.lifecycleMutex.Unlock()

	// Release the shutdown counter unless a goroutine takes ownership.
	goroutineStarted := false
	defer func() {
		if !goroutineStarted {
			store.uploadsWaitGroup.Done()
		}
	}()

	lock := store.snapshotLock(snapshotID)
	lock.Lock()
	defer lock.Unlock()

	metadata, found, err := store.loadStagedSnapshot(snapshotID)
	if err != nil {
		return err
	}
	if !found {
		return ErrNotFound
	}
	if metadata.UploadState == UploadStateCompleted {
		return nil
	}
	if err := validateUploadParts(request.Rootfs, metadata.uploadRootfsSizeBytes()); err != nil {
		return fmt.Errorf("rootfs parts: %w", err)
	}
	if request.Kernel != nil {
		if err := validateUploadParts(*request.Kernel, metadata.KernelSizeBytes); err != nil {
			return fmt.Errorf("kernel parts: %w", err)
		}
	}

	var heldBase, heldBookmark string
	var bookmarkLock *sync.Mutex
	if metadata.Format == vm.ImageFormatZFSStream {
		if metadata.BaseBookmark != "" {
			heldBase = store.pool.bookmark(metadata.SourceVirtualMachineID, metadata.BaseBookmark)
		}
		if metadata.Bookmark != "" {
			heldBookmark = store.pool.bookmark(metadata.SourceVirtualMachineID, metadata.Bookmark)
		}
		// Lock order: snapshotLock (held) -> bookmarkLock -> uploadsMutex.
		bookmarkLock = store.bookmarkLock(metadata.SourceVirtualMachineID)
		bookmarkLock.Lock()
	}

	uploadContext, cancel := context.WithCancel(rootContext)
	upload := &snapshotUpload{
		cancel: cancel,
		done:   make(chan struct{}),
	}

	store.uploadsMutex.Lock()
	if store.deletingSnapshots[snapshotID] > 0 {
		store.uploadsMutex.Unlock()
		if bookmarkLock != nil {
			bookmarkLock.Unlock()
		}
		cancel()
		return ErrNotFound
	}
	if _, running := store.uploads[snapshotID]; running {
		store.uploadsMutex.Unlock()
		if bookmarkLock != nil {
			bookmarkLock.Unlock()
		}
		cancel()
		return nil
	}
	store.uploads[snapshotID] = upload
	store.uploadsMutex.Unlock()

	store.holdBackupBookmark(heldBase)
	store.holdBackupBookmark(heldBookmark)
	if bookmarkLock != nil {
		bookmarkLock.Unlock()
	}

	// Remove buffers left by a crashed upload.
	store.removeStalePartBuffers(snapshotID)

	metadata.UploadState = UploadStateUploading
	metadata.UploadError = ""
	metadata.LastActivityAt = time.Now().UTC()
	if err := store.saveStagedSnapshot(metadata); err != nil {
		cancel()
		store.releaseBackupBookmark(heldBase)
		store.releaseBackupBookmark(heldBookmark)
		store.removeUpload(snapshotID, upload)
		close(upload.done)
		return err
	}

	goroutineStarted = true
	go store.runUpload(uploadContext, snapshotID, upload, metadata, heldBase, heldBookmark, request)

	return nil
}

// runUpload sends both artifacts and records the result.
func (store *SnapshotStore) runUpload(
	ctx context.Context,
	snapshotID string,
	upload *snapshotUpload,
	metadata stagedSnapshotMetadata,
	heldBase, heldBookmark string,
	request SnapshotUploadRequest,
) {
	startedAt := time.Now()
	result := "failed"
	released := false
	defer func() {
		if !released {
			store.completeUpload(snapshotID, upload, heldBase, heldBookmark, nil)
		}
		store.recordUpload(ctx, snapshotID, startedAt, upload.uploaded.Load(), result)
		upload.cancel()
		close(upload.done)
		store.uploadsWaitGroup.Done()
	}()

	var (
		rootfs UploadedArtifact
		err    error
	)
	if metadata.Format == vm.ImageFormatZFSStream {
		rootfs, err = store.uploadZFSStreamArtifact(ctx, snapshotID, metadata, request.Rootfs, &upload.uploaded)
	} else {
		rootfs, err = store.uploadArtifact(ctx, snapshotID, rootfsArtifact,
			store.pool.stagingDevicePath(snapshotID), metadata.RootfsSizeBytes, request.Rootfs, &upload.uploaded)
	}
	if err != nil {
		store.failUpload(ctx, snapshotID, upload, heldBase, heldBookmark, fmt.Errorf("upload rootfs: %w", err))
		released = true
		return
	}
	uploaded := SnapshotUploadResult{Rootfs: rootfs}
	if request.Kernel != nil {
		kernel, err := store.uploadArtifact(ctx, snapshotID, kernelArtifact,
			filepath.Join(store.snapshotDirectory(snapshotID), "vmlinux"), metadata.KernelSizeBytes, *request.Kernel, &upload.uploaded)
		if err != nil {
			store.failUpload(ctx, snapshotID, upload, heldBase, heldBookmark, fmt.Errorf("upload kernel: %w", err))
			released = true
			return
		}
		uploaded.Kernel = &kernel
	}
	if store.finishUpload(snapshotID, upload, heldBase, heldBookmark, uploaded) {
		result = "ok"
	}
	released = true
}

// recordUpload logs and observes one upload. A shutdown cancels an upload
// that resumes later, so it counts as canceled, not failed.
func (store *SnapshotStore) recordUpload(ctx context.Context, snapshotID string, startedAt time.Time, uploadedBytes int64, result string) {
	if result != "ok" && ctx.Err() != nil {
		result = "canceled"
	}
	duration := time.Since(startedAt)
	labels := telemetry.Labels{"result": result}
	store.telemetry.Count("metal_snapshot_uploads_total", 1, labels)
	store.telemetry.Observe("metal_snapshot_upload_duration_seconds", duration.Seconds(), labels)
	store.telemetry.Observe("metal_snapshot_uploaded_bytes", float64(uploadedBytes), labels)
	store.logger.Info("snapshot upload finished",
		"component", "storage", "snapshot_id", snapshotID, "result", result,
		"duration", duration, "uploaded_bytes", uploadedBytes,
	)
}

// finishUpload records a completed upload and releases worker ownership atomically.
func (store *SnapshotStore) finishUpload(
	snapshotID string,
	upload *snapshotUpload,
	heldBase, heldBookmark string,
	result SnapshotUploadResult,
) bool {
	return store.completeUpload(snapshotID, upload, heldBase, heldBookmark, func(metadata *stagedSnapshotMetadata) {
		metadata.UploadState = UploadStateCompleted
		metadata.UploadError = ""
		metadata.UploadResult = &result
	})
}

// failUpload persists a failure unless canceled and releases worker ownership
// before any caller can observe the failed state and retry.
func (store *SnapshotStore) failUpload(
	ctx context.Context,
	snapshotID string,
	upload *snapshotUpload,
	heldBase, heldBookmark string,
	cause error,
) {
	var apply func(*stagedSnapshotMetadata)
	if ctx.Err() == nil {
		apply = func(metadata *stagedSnapshotMetadata) {
			metadata.UploadState = UploadStateFailed
			metadata.UploadError = cause.Error()
		}
	}
	store.completeUpload(snapshotID, upload, heldBase, heldBookmark, apply)
}

// completeUpload publishes terminal metadata, removes this worker from the
// active map, and releases its bookmark holds under the snapshot lock.
func (store *SnapshotStore) completeUpload(
	snapshotID string,
	upload *snapshotUpload,
	heldBase, heldBookmark string,
	apply func(*stagedSnapshotMetadata),
) bool {
	lock := store.snapshotLock(snapshotID)
	lock.Lock()
	defer lock.Unlock()

	store.uploadsMutex.Lock()
	owned := store.uploads[snapshotID] == upload
	store.uploadsMutex.Unlock()
	if !owned {
		return false
	}

	saved := true
	if apply != nil {
		metadata, found, err := store.loadStagedSnapshot(snapshotID)
		if err != nil || !found {
			saved = false
		} else {
			apply(&metadata)
			metadata.LastActivityAt = time.Now().UTC()
			if err := store.saveStagedSnapshot(metadata); err != nil {
				saved = false
			}
		}
	}

	store.uploadsMutex.Lock()
	if store.uploads[snapshotID] == upload {
		delete(store.uploads, snapshotID)
	}
	store.uploadsMutex.Unlock()
	store.releaseBackupBookmark(heldBase)
	store.releaseBackupBookmark(heldBookmark)
	return saved
}

// updateUploadMetadata applies one change to the staging record under its lock.
func (store *SnapshotStore) updateUploadMetadata(snapshotID string, apply func(*stagedSnapshotMetadata)) {
	lock := store.snapshotLock(snapshotID)
	lock.Lock()
	defer lock.Unlock()

	metadata, found, err := store.loadStagedSnapshot(snapshotID)
	if err != nil || !found {
		return
	}
	apply(&metadata)
	metadata.LastActivityAt = time.Now().UTC()
	_ = store.saveStagedSnapshot(metadata)
}

// removeUpload forgets an upload, unless a newer one already replaced it.
func (store *SnapshotStore) removeUpload(snapshotID string, upload *snapshotUpload) {
	store.uploadsMutex.Lock()
	defer store.uploadsMutex.Unlock()
	if store.uploads[snapshotID] == upload {
		delete(store.uploads, snapshotID)
	}
}

// isUploadRunning reports whether an upload goroutine owns the staging data.
func (store *SnapshotStore) isUploadRunning(snapshotID string) bool {
	store.uploadsMutex.Lock()
	defer store.uploadsMutex.Unlock()
	return store.uploads[snapshotID] != nil
}

// UploadStatus reports the current upload state of one staged snapshot. An
// upload recorded as running with no goroutine behind it did not survive a host
// restart, so it is reported as pending for the controller to start again.
func (store *SnapshotStore) UploadStatus(_ context.Context, snapshotID string) (SnapshotUploadStatus, error) {
	lock := store.snapshotLock(snapshotID)
	lock.Lock()
	defer lock.Unlock()

	metadata, found, err := store.loadStagedSnapshot(snapshotID)
	if err != nil {
		return SnapshotUploadStatus{}, err
	}
	if !found {
		return SnapshotUploadStatus{}, ErrNotFound
	}
	state := metadata.UploadState
	if state == "" {
		state = UploadStatePending
	}
	totalBytes := metadata.uploadRootfsSizeBytes() + metadata.KernelSizeBytes
	if state == UploadStateCompleted && metadata.Format == vm.ImageFormatZFSStream && metadata.UploadResult != nil {
		totalBytes = metadata.UploadResult.Rootfs.SizeBytes
		if metadata.UploadResult.Kernel != nil {
			totalBytes += metadata.UploadResult.Kernel.SizeBytes
		}
	}
	status := SnapshotUploadStatus{
		ID:         snapshotID,
		TotalBytes: totalBytes,
		Error:      metadata.UploadError,
	}
	if metadata.UploadResult != nil {
		status.Result = *metadata.UploadResult
	}

	if state == UploadStateCompleted {
		status.UploadedBytes = status.TotalBytes
	} else {
		store.uploadsMutex.Lock()
		upload := store.uploads[snapshotID]
		store.uploadsMutex.Unlock()
		if upload != nil {
			status.UploadedBytes = upload.uploaded.Load()
		} else if state == UploadStateUploading {
			// The upload goroutine did not survive a host restart. Report pending
			// so the controller starts the upload again.
			state = UploadStatePending
		}
	}
	status.State = state
	return status, nil
}

// isRetryableUploadStatus reports whether the object store may accept the part
// on another try.
func isRetryableUploadStatus(status int) bool {
	return status == http.StatusRequestTimeout || status == http.StatusTooManyRequests || status >= http.StatusInternalServerError
}

// storedParts returns the parts of one artifact the object store already holds.
func (store *SnapshotStore) storedParts(snapshotID, artifact, uploadID string) []storedPart {
	lock := store.snapshotLock(snapshotID)
	lock.Lock()
	defer lock.Unlock()

	metadata, found, err := store.loadStagedSnapshot(snapshotID)
	if err != nil || !found {
		return nil
	}
	if artifact == rootfsArtifact {
		return metadata.RootfsProgress.storedParts(uploadID)
	}
	return metadata.KernelProgress.storedParts(uploadID)
}

// recordParts saves the parts stored so far. A failure only costs the resume,
// so it must not fail the upload that is working.
func (store *SnapshotStore) recordParts(snapshotID, artifact, uploadID string, parts []storedPart) {
	saved := make([]storedPart, len(parts))
	copy(saved, parts)
	progress := &artifactProgress{UploadID: uploadID, Parts: saved}
	store.updateUploadMetadata(snapshotID, func(metadata *stagedSnapshotMetadata) {
		if artifact == rootfsArtifact {
			metadata.RootfsProgress = progress
			return
		}
		metadata.KernelProgress = progress
	})
}

// validateUploadParts checks that the signed parts are numbered from 1 without
// gaps and carry usable URLs.
//
// The count is an upper bound, not an exact figure. The artifact is stored
// compressed, so how many parts it needs is known only once it is written. The
// controller signs enough parts for the uncompressed size and the upload uses
// as many as it needs.
func validateUploadParts(upload SnapshotArtifactUpload, sizeBytes int64) error {
	if sizeBytes <= 0 {
		return fmt.Errorf("%w: artifact size must be positive", ErrInvalidUpload)
	}
	if upload.PartSizeBytes < minimumPartSizeBytes || upload.PartSizeBytes > maximumPartSizeBytes {
		return fmt.Errorf("%w: part size must be from 5 MiB to 5 GiB", ErrInvalidUpload)
	}
	parts := upload.Parts
	if len(parts) == 0 {
		return fmt.Errorf("%w: at least one part is required", ErrInvalidUpload)
	}
	for index, part := range parts {
		if part.PartNumber != index+1 {
			return fmt.Errorf("%w: part numbers must be consecutive from 1", ErrInvalidUpload)
		}
		if _, err := parseImageURL(part.URL); err != nil {
			return fmt.Errorf("%w: part %d has an invalid URL", ErrInvalidUpload, part.PartNumber)
		}
	}
	return nil
}

// uploadArtifact sends one artifact part by part and digests it as it reads, so
// the file is read once for both the upload and the checksum.
func (store *SnapshotStore) uploadArtifact(ctx context.Context, snapshotID, artifact, path string, sizeBytes int64, request SnapshotArtifactUpload, uploaded *atomic.Int64) (UploadedArtifact, error) {
	file, err := os.Open(path)
	if err != nil {
		return UploadedArtifact{}, err
	}
	defer file.Close()

	// The digest covers the raw bytes, not the compressed parts.
	source := newSHA256Reader(&countingReader{
		reader:  io.NewSectionReader(file, 0, sizeBytes),
		counter: uploaded,
	})
	storedBytes, parts, err := store.compressArtifact(ctx, snapshotID, artifact, source, sizeBytes, request,
		store.storedParts(snapshotID, artifact, request.UploadID), true, nil)
	// Call Sum before the error check, so the hash goroutine always exits.
	digest := source.Sum()
	if err != nil {
		return UploadedArtifact{}, err
	}

	return UploadedArtifact{
		SizeBytes:       sizeBytes,
		StoredSizeBytes: storedBytes,
		SHA256:          hex.EncodeToString(digest),
		Parts:           parts,
	}, nil
}

// uploadZFSStreamArtifact streams a full or differential `zfs send` directly
// through zstd into presigned parts without a staging clone or local buffer.
func (store *SnapshotStore) uploadZFSStreamArtifact(
	ctx context.Context,
	snapshotID string,
	metadata stagedSnapshotMetadata,
	request SnapshotArtifactUpload,
	uploaded *atomic.Int64,
) (UploadedArtifact, error) {
	args, err := backupSendArguments(store.pool, metadata.SourceVirtualMachineID, snapshotID, metadata.BaseBookmark, false)
	if err != nil {
		return UploadedArtifact{}, err
	}

	pipeReader, pipeWriter, err := os.Pipe()
	if err != nil {
		return UploadedArtifact{}, fmt.Errorf("create zfs send pipe: %w", err)
	}

	sendCtx, cancelSend := context.WithCancel(ctx)
	defer cancelSend()

	stderr := &limitedBuffer{limit: maxCommandStderrBytes}
	cmd := exec.CommandContext(sendCtx, "zfs", args...)
	cmd.Stdout = pipeWriter
	cmd.Stderr = stderr
	if err := cmd.Start(); err != nil {
		pipeReader.Close()
		pipeWriter.Close()
		return UploadedArtifact{}, fmt.Errorf("start zfs send: %w", err)
	}
	pipeWriter.Close()

	source := newSHA256Reader(&countingReader{
		reader:  pipeReader,
		counter: uploaded,
	})
	storedBytes, parts, compressErr := store.compressArtifact(ctx, snapshotID, rootfsArtifact, source, 0, request, nil, false, cancelSend)
	if compressErr != nil {
		cancelSend()
		_ = pipeReader.Close()
	}
	waitErr := cmd.Wait()
	digest := source.Sum()
	if compressErr == nil {
		_ = pipeReader.Close()
	}
	if compressErr != nil {
		return UploadedArtifact{}, compressErr
	}
	if waitErr != nil {
		return UploadedArtifact{}, commandError("zfs send", waitErr, stderr.String())
	}
	if source.readBytes == 0 {
		return UploadedArtifact{}, errors.New("empty ZFS send stream")
	}

	return UploadedArtifact{
		SizeBytes:       source.readBytes,
		StoredSizeBytes: storedBytes,
		SHA256:          hex.EncodeToString(digest),
		Parts:           parts,
	}, nil
}

func (metadata stagedSnapshotMetadata) uploadRootfsSizeBytes() int64 {
	if metadata.Format == vm.ImageFormatZFSStream {
		return metadata.StreamSizeBytes
	}
	return metadata.RootfsSizeBytes
}

// countingReader counts bytes read from its source.
type countingReader struct {
	reader  io.Reader
	counter *atomic.Int64
}

func (reader *countingReader) Read(buffer []byte) (int, error) {
	read, err := reader.reader.Read(buffer)
	if read > 0 {
		reader.counter.Add(int64(read))
	}
	return read, err
}

// uploadPartWithRetry sends one part, repeating a failure the object store may
// recover from. Each attempt reads the part again, so a partial body never
// reaches the next attempt.
func (store *SnapshotStore) uploadPartWithRetry(ctx context.Context, part SnapshotUploadPart, file *os.File, offset, length int64, uploaded *atomic.Int64) (string, error) {
	var lastError error
	for attempt := range uploadPartAttempts {
		body := uploadPartReader(file, offset, length, uploaded)
		if attempt > 0 {
			select {
			case <-ctx.Done():
				return "", ctx.Err()
			case <-time.After(time.Duration(attempt) * uploadRetryDelay):
			}
		}
		etag, err := store.uploadPart(ctx, part, body, length)
		if err == nil {
			return etag, nil
		}
		if ctx.Err() != nil || !errors.Is(err, errRetryableUpload) {
			return "", err
		}
		lastError = err
	}
	return "", lastError
}

func uploadPartReader(file *os.File, offset, length int64, uploaded *atomic.Int64) io.Reader {
	body := io.NewSectionReader(file, offset, length)
	if uploaded == nil {
		return body
	}
	uploaded.Store(0)
	return &countingReader{reader: body, counter: uploaded}
}

// uploadPart sends one part and returns the ETag the destination reports.
func (store *SnapshotStore) uploadPart(ctx context.Context, part SnapshotUploadPart, body io.Reader, sizeBytes int64) (string, error) {
	request, err := http.NewRequestWithContext(ctx, http.MethodPut, part.URL, body)
	if err != nil {
		return "", fmt.Errorf("create part %d request", part.PartNumber)
	}
	request.ContentLength = sizeBytes

	response, err := store.httpClient.Do(request)
	if err != nil {
		if ctx.Err() != nil {
			return "", ctx.Err()
		}
		return "", fmt.Errorf("%w: upload part %d to %s failed", errRetryableUpload, part.PartNumber, redactURL(part.URL))
	}
	defer response.Body.Close()
	_, _ = io.Copy(io.Discard, io.LimitReader(response.Body, 1<<20))

	if response.StatusCode < http.StatusOK || response.StatusCode >= http.StatusMultipleChoices {
		failure := fmt.Errorf("upload part %d to %s returned HTTP status %d", part.PartNumber, redactURL(part.URL), response.StatusCode)
		if isRetryableUploadStatus(response.StatusCode) {
			return "", fmt.Errorf("%w: %s", errRetryableUpload, failure)
		}
		return "", failure
	}
	etag := response.Header.Get("ETag")
	if etag == "" {
		return "", fmt.Errorf("upload part %d to %s returned no ETag", part.PartNumber, redactURL(part.URL))
	}
	return etag, nil
}
