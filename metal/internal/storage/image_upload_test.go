package storage

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"math/rand/v2"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/klauspost/compress/zstd"

	"github.com/frappe/atlas/metal/internal/telemetry"
	"github.com/frappe/atlas/metal/internal/vm"
)

// partRecorder stands in for the object store. It records the parts it stored
// and can refuse a chosen part a number of times.
type partRecorder struct {
	mu        sync.Mutex
	bodies    map[int][]byte
	attempts  map[int]int
	failPart  int
	failTimes int
	failCode  int
}

func newPartRecorder() *partRecorder {
	return &partRecorder{bodies: map[int][]byte{}, attempts: map[int]int{}, failCode: http.StatusInternalServerError}
}

func (recorder *partRecorder) server(t *testing.T) *httptest.Server {
	t.Helper()
	server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		partNumber := 0
		fmt.Sscanf(request.URL.Query().Get("part"), "%d", &partNumber)
		body, err := io.ReadAll(request.Body)
		if err != nil {
			if request.Context().Err() != nil || errors.Is(err, io.ErrUnexpectedEOF) {
				return
			}
			t.Errorf("read part %d: %v", partNumber, err)
		}

		recorder.mu.Lock()
		recorder.attempts[partNumber]++
		shouldFail := partNumber == recorder.failPart && recorder.attempts[partNumber] <= recorder.failTimes
		if !shouldFail {
			recorder.bodies[partNumber] = body
		}
		recorder.mu.Unlock()

		if shouldFail {
			writer.WriteHeader(recorder.failCode)
			return
		}
		writer.Header().Set("ETag", fmt.Sprintf("etag-%d", partNumber))
		writer.WriteHeader(http.StatusOK)
	}))
	t.Cleanup(server.Close)
	return server
}

// uploadFixture builds a store with one staged snapshot and one artifact file.
func uploadFixture(t *testing.T, contents []byte) (*SnapshotStore, string, string) {
	t.Helper()
	store := NewStores(t.Context(), "test", filepath.Join(t.TempDir(), "images"), nil, telemetry.NewRegistry(nil)).Snapshots
	snapshotID := "snapshot-1"
	now := time.Now().UTC()
	if err := store.saveStagedSnapshot(stagedSnapshotMetadata{
		ID: snapshotID, SourceVirtualMachineID: "vm-1", SourceSnapshot: "test/vms/vm-1@snapshot-1",
		RootfsSizeBytes: int64(len(contents)), KernelSizeBytes: 1, CreatedAt: now, LastActivityAt: now,
	}); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(t.TempDir(), "rootfs.img")
	if err := os.WriteFile(path, contents, 0o600); err != nil {
		t.Fatal(err)
	}
	return store, snapshotID, path
}

func partsFor(server *httptest.Server, count int) []SnapshotUploadPart {
	parts := make([]SnapshotUploadPart, 0, count)
	for number := 1; number <= count; number++ {
		parts = append(parts, SnapshotUploadPart{PartNumber: number, URL: fmt.Sprintf("%s/object?part=%d", server.URL, number)})
	}
	return parts
}

func TestUploadArtifactDigestsTheWholeArtifact(t *testing.T) {
	contents := bytes.Repeat([]byte("atlas"), 1000)
	store, snapshotID, path := uploadFixture(t, contents)
	recorder := newPartRecorder()
	request := SnapshotArtifactUpload{PartSizeBytes: 64 << 20, UploadID: "upload-1", Parts: partsFor(recorder.server(t), 1)}

	var uploaded atomic.Int64
	artifact, err := store.uploadArtifact(t.Context(), snapshotID, rootfsArtifact, path, int64(len(contents)), request, &uploaded)
	if err != nil {
		t.Fatal(err)
	}

	sum := sha256.Sum256(contents)
	if artifact.SHA256 != hex.EncodeToString(sum[:]) {
		t.Fatalf("digest = %s", artifact.SHA256)
	}
	if len(artifact.Parts) != 1 || artifact.Parts[0].ETag != "etag-1" {
		t.Fatalf("parts = %+v", artifact.Parts)
	}
	if uploaded.Load() != int64(len(contents)) {
		t.Fatalf("uploaded = %d", uploaded.Load())
	}
}

func TestUploadArtifactRejectsAShortArtifact(t *testing.T) {
	contents := bytes.Repeat([]byte("atlas"), 1000)
	store, snapshotID, path := uploadFixture(t, contents)
	recorder := newPartRecorder()
	request := SnapshotArtifactUpload{PartSizeBytes: 64 << 20, UploadID: "upload-1", Parts: partsFor(recorder.server(t), 1)}

	var uploaded atomic.Int64
	if _, err := store.uploadArtifact(t.Context(), snapshotID, rootfsArtifact, path, int64(len(contents))+1, request, &uploaded); err == nil {
		t.Fatal("a short artifact was uploaded")
	}
}

func TestUploadArtifactRepeatsAPartTheStoreRefuses(t *testing.T) {
	contents := bytes.Repeat([]byte("z"), 512)
	store, snapshotID, path := uploadFixture(t, contents)
	recorder := newPartRecorder()
	recorder.failPart, recorder.failTimes = 1, 2
	request := SnapshotArtifactUpload{PartSizeBytes: 64 << 20, UploadID: "upload-1", Parts: partsFor(recorder.server(t), 1)}

	var uploaded atomic.Int64
	if _, err := store.uploadArtifact(t.Context(), snapshotID, rootfsArtifact, path, int64(len(contents)), request, &uploaded); err != nil {
		t.Fatalf("a part refused twice must still succeed: %v", err)
	}

	recorder.mu.Lock()
	defer recorder.mu.Unlock()
	if recorder.attempts[1] != 3 {
		t.Fatalf("attempts = %d, want 3", recorder.attempts[1])
	}
	// Every attempt must send the whole part, never a body a failed try drained.
	decoder, err := zstd.NewReader(bytes.NewReader(recorder.bodies[1]))
	if err != nil {
		t.Fatal(err)
	}
	defer decoder.Close()
	decoded, err := io.ReadAll(decoder)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(decoded, contents) {
		t.Fatalf("stored part decodes to %d bytes, want %d", len(decoded), len(contents))
	}
}

func TestUploadArtifactGivesUpOnAFailureItCannotRetry(t *testing.T) {
	contents := bytes.Repeat([]byte("z"), 64)
	store, snapshotID, path := uploadFixture(t, contents)
	recorder := newPartRecorder()
	recorder.failPart, recorder.failTimes, recorder.failCode = 1, 1, http.StatusForbidden
	request := SnapshotArtifactUpload{PartSizeBytes: 64 << 20, UploadID: "upload-1", Parts: partsFor(recorder.server(t), 1)}

	var uploaded atomic.Int64
	if _, err := store.uploadArtifact(t.Context(), snapshotID, rootfsArtifact, path, int64(len(contents)), request, &uploaded); err == nil {
		t.Fatal("a rejected part must fail the artifact")
	}
	recorder.mu.Lock()
	defer recorder.mu.Unlock()
	if recorder.attempts[1] != 1 {
		t.Fatalf("attempts = %d, want 1", recorder.attempts[1])
	}
}

func TestUploadArtifactSendsEveryPartInOrder(t *testing.T) {
	contents := make([]byte, 8<<10)
	rand.NewChaCha8([32]byte{}).Read(contents)
	store, snapshotID, path := uploadFixture(t, contents)
	recorder := newPartRecorder()
	request := SnapshotArtifactUpload{PartSizeBytes: 1 << 10, UploadID: "upload-1", Parts: partsFor(recorder.server(t), 12)}

	var uploaded atomic.Int64
	artifact, err := store.uploadArtifact(t.Context(), snapshotID, rootfsArtifact, path, int64(len(contents)), request, &uploaded)
	if err != nil {
		t.Fatal(err)
	}

	var stored []byte
	for index, part := range artifact.Parts {
		if part.PartNumber != index+1 {
			t.Fatalf("parts = %+v", artifact.Parts)
		}
		stored = append(stored, recorder.bodies[part.PartNumber]...)
	}
	decoder, err := zstd.NewReader(bytes.NewReader(stored))
	if err != nil {
		t.Fatal(err)
	}
	defer decoder.Close()
	decoded, err := io.ReadAll(decoder)
	if err != nil || !bytes.Equal(decoded, contents) {
		t.Fatalf("stored parts decode to %d bytes, error %v", len(decoded), err)
	}
}

func TestUploadArtifactStopsAfterAPartFails(t *testing.T) {
	contents := make([]byte, 8<<10)
	rand.NewChaCha8([32]byte{}).Read(contents)
	store, snapshotID, path := uploadFixture(t, contents)
	recorder := newPartRecorder()
	recorder.failPart, recorder.failTimes, recorder.failCode = 1, 1, http.StatusForbidden
	request := SnapshotArtifactUpload{PartSizeBytes: 1 << 10, UploadID: "upload-1", Parts: partsFor(recorder.server(t), 12)}

	var uploaded atomic.Int64
	if _, err := store.uploadArtifact(t.Context(), snapshotID, rootfsArtifact, path, int64(len(contents)), request, &uploaded); err == nil {
		t.Fatal("a rejected part must fail the artifact")
	}
	recorder.mu.Lock()
	defer recorder.mu.Unlock()
	if recorder.attempts[2] != 0 {
		t.Fatalf("part 2 was sent after part 1 failed")
	}
	buffers, _ := filepath.Glob(filepath.Join(store.snapshotDirectory(snapshotID), "part-*"))
	if len(buffers) != 0 {
		t.Fatalf("part buffers left behind: %v", buffers)
	}
}

func TestUploadArtifactResumesWithoutResendingStoredParts(t *testing.T) {
	contents := bytes.Repeat([]byte("q"), 128)
	store, snapshotID, path := uploadFixture(t, contents)
	recorder := newPartRecorder()
	request := SnapshotArtifactUpload{PartSizeBytes: 64 << 20, UploadID: "upload-1", Parts: partsFor(recorder.server(t), 1)}

	var uploaded atomic.Int64
	first, err := store.uploadArtifact(t.Context(), snapshotID, rootfsArtifact, path, int64(len(contents)), request, &uploaded)
	if err != nil {
		t.Fatal(err)
	}

	// The same upload ID resumes. The part is already stored, so nothing is sent.
	second, err := store.uploadArtifact(t.Context(), snapshotID, rootfsArtifact, path, int64(len(contents)), request, &uploaded)
	if err != nil {
		t.Fatal(err)
	}
	recorder.mu.Lock()
	attemptsAfterResume := recorder.attempts[1]
	recorder.mu.Unlock()
	if attemptsAfterResume != 1 {
		t.Fatalf("attempts = %d, want 1: a stored part must not be sent again", attemptsAfterResume)
	}
	if second.SHA256 != first.SHA256 || second.Parts[0].ETag != first.Parts[0].ETag {
		t.Fatalf("resume changed the result: %+v against %+v", second, first)
	}
}

func TestUploadArtifactStartsAgainAfterTheUploadIDChanges(t *testing.T) {
	contents := bytes.Repeat([]byte("q"), 128)
	store, snapshotID, path := uploadFixture(t, contents)
	recorder := newPartRecorder()
	server := recorder.server(t)

	var uploaded atomic.Int64
	if _, err := store.uploadArtifact(t.Context(), snapshotID, rootfsArtifact, path, int64(len(contents)),
		SnapshotArtifactUpload{PartSizeBytes: 64 << 20, UploadID: "upload-1", Parts: partsFor(server, 1)}, &uploaded); err != nil {
		t.Fatal(err)
	}
	// The controller replaced the multipart upload, so the stored ETag is worthless.
	if _, err := store.uploadArtifact(t.Context(), snapshotID, rootfsArtifact, path, int64(len(contents)),
		SnapshotArtifactUpload{PartSizeBytes: 64 << 20, UploadID: "upload-2", Parts: partsFor(server, 1)}, &uploaded); err != nil {
		t.Fatal(err)
	}

	recorder.mu.Lock()
	defer recorder.mu.Unlock()
	if recorder.attempts[1] != 2 {
		t.Fatalf("attempts = %d, want 2: a replaced upload must send the part again", recorder.attempts[1])
	}
}

func zfsStreamUploadFixture(
	t *testing.T,
	snapshotID, baseBookmark string,
	streamEstimate, kernelSize int64,
) (*SnapshotStore, stagedSnapshotMetadata) {
	t.Helper()
	store := NewStores(t.Context(), "test", filepath.Join(t.TempDir(), "images"), nil, telemetry.NewRegistry(nil)).Snapshots
	now := time.Now().UTC()
	metadata := stagedSnapshotMetadata{
		ID:                     snapshotID,
		SourceVirtualMachineID: "vm-1",
		Format:                 vm.ImageFormatZFSStream,
		BaseBookmark:           baseBookmark,
		SnapshotGUID:           "1234567890",
		SourceSnapshot:         "test/vms/vm-1@" + snapshotID,
		RootfsSizeBytes:        1 << 30,
		StreamSizeBytes:        streamEstimate,
		KernelSizeBytes:        kernelSize,
		CreatedAt:              now,
		LastActivityAt:         now,
	}
	if baseBookmark == "" {
		metadata.Bookmark = "atlas-backup-" + snapshotID
	}
	if err := store.saveStagedSnapshot(metadata); err != nil {
		t.Fatal(err)
	}
	return store, metadata
}

func waitForUploadTerminalStatus(t *testing.T, store *SnapshotStore, snapshotID string) SnapshotUploadStatus {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		status, err := store.UploadStatus(t.Context(), snapshotID)
		if err != nil {
			t.Fatal(err)
		}
		if status.State == UploadStateCompleted || status.State == UploadStateFailed {
			return status
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for upload %s to finish", snapshotID)
	return SnapshotUploadStatus{}
}

func TestUploadZFSStreamArtifactFullAndDifferential(t *testing.T) {
	payload := make([]byte, 256<<10)
	rand.NewChaCha8([32]byte{42}).Read(payload)
	expectedDigest := sha256.Sum256(payload)
	expectedSHA256 := hex.EncodeToString(expectedDigest[:])

	cases := []struct {
		name         string
		snapshotID   string
		baseBookmark string
		wantArgs     string
	}{
		{
			name:       "full stream",
			snapshotID: "snap-full",
			wantArgs:   "send test/vms/vm-1@snap-full",
		},
		{
			name:         "differential stream",
			snapshotID:   "snap-diff",
			baseBookmark: "atlas-backup-base",
			wantArgs:     "send -i test/vms/vm-1#atlas-backup-base test/vms/vm-1@snap-diff",
		},
	}

	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			directory := t.TempDir()
			logFile := filepath.Join(directory, "commands.log")
			payloadPath := filepath.Join(directory, "stream.bin")
			if err := os.WriteFile(payloadPath, payload, 0o600); err != nil {
				t.Fatal(err)
			}
			installFakeZFSCommand(t, `#!/bin/sh
echo "$*" >> `+strconv.Quote(logFile)+`
if [ "$1" = "send" ]; then
	exec cat `+strconv.Quote(payloadPath)+`
fi
`)

			// Use an estimate that differs from actualStreamBytes to verify streaming
			// zstd does not fail when the estimate disagrees with the actual stream.
			const estimatedStreamBytes = 1 << 20
			const kernelSizeBytes = 2048
			store, metadata := zfsStreamUploadFixture(t, testCase.snapshotID, testCase.baseBookmark, estimatedStreamBytes, kernelSizeBytes)

			status, err := store.UploadStatus(t.Context(), testCase.snapshotID)
			if err != nil {
				t.Fatal(err)
			}
			if want := int64(estimatedStreamBytes + kernelSizeBytes); status.TotalBytes != want {
				t.Fatalf("TotalBytes = %d, want %d", status.TotalBytes, want)
			}

			recorder := newPartRecorder()
			request := SnapshotArtifactUpload{
				PartSizeBytes: 64 << 10,
				UploadID:      "upload-1",
				Parts:         partsFor(recorder.server(t), 8),
			}

			var uploaded atomic.Int64
			artifact, err := store.uploadZFSStreamArtifact(t.Context(), testCase.snapshotID, metadata, request, &uploaded)
			if err != nil {
				t.Fatalf("uploadZFSStreamArtifact failed: %v", err)
			}
			if got := commandLog(t, logFile); !slices.Equal(got, []string{testCase.wantArgs}) {
				t.Fatalf("zfs args = %v, want [%s]", got, testCase.wantArgs)
			}
			if artifact.SHA256 != expectedSHA256 {
				t.Fatalf("SHA256 = %s, want %s", artifact.SHA256, expectedSHA256)
			}
			if artifact.SizeBytes != int64(len(payload)) {
				t.Fatalf("SizeBytes = %d, want %d", artifact.SizeBytes, len(payload))
			}
			if uploaded.Load() != int64(len(payload)) {
				t.Fatalf("uploaded counter = %d, want %d", uploaded.Load(), len(payload))
			}

			var compressed []byte
			recorder.mu.Lock()
			for index, part := range artifact.Parts {
				if part.PartNumber != index+1 {
					recorder.mu.Unlock()
					t.Fatalf("part number = %d at index %d", part.PartNumber, index)
				}
				compressed = append(compressed, recorder.bodies[part.PartNumber]...)
			}
			recorder.mu.Unlock()

			if artifact.StoredSizeBytes != int64(len(compressed)) {
				t.Fatalf("StoredSizeBytes = %d, want %d", artifact.StoredSizeBytes, len(compressed))
			}

			var header zstd.Header
			if err := header.Decode(compressed); err != nil {
				t.Fatalf("decode zstd header: %v", err)
			}
			if header.HasFCS {
				t.Fatal("streaming zstd frame unexpectedly includes FrameContentSize")
			}

			decoder, err := zstd.NewReader(bytes.NewReader(compressed))
			if err != nil {
				t.Fatal(err)
			}
			defer decoder.Close()
			decoded, err := io.ReadAll(decoder)
			if err != nil {
				t.Fatal(err)
			}
			if !bytes.Equal(decoded, payload) {
				t.Fatalf("decoded %d bytes, want %d matching bytes", len(decoded), len(payload))
			}
		})
	}
}

func TestStartUploadZFSStreamFailsWhenSenderExitsNonZeroAfterData(t *testing.T) {
	directory := t.TempDir()
	payloadPath := filepath.Join(directory, "partial.bin")
	payload := bytes.Repeat([]byte("truncated-zfs-stream-"), 2048)
	if err := os.WriteFile(payloadPath, payload, 0o600); err != nil {
		t.Fatal(err)
	}
	installFakeZFSCommand(t, `#!/bin/sh
if [ "$1" = "send" ]; then
	cat `+strconv.Quote(payloadPath)+`
	echo "cannot send 'test/vms/vm-1@snap-trunc': I/O error" >&2
	exit 1
fi
`)

	store, _ := zfsStreamUploadFixture(t, "snap-trunc", "", int64(len(payload)), 512)
	recorder := newPartRecorder()
	request := SnapshotUploadRequest{
		Rootfs: SnapshotArtifactUpload{
			PartSizeBytes: minimumPartSizeBytes,
			UploadID:      "upload-trunc",
			Parts:         partsFor(recorder.server(t), 1),
		},
	}

	if err := store.StartUpload(t.Context(), "snap-trunc", request); err != nil {
		t.Fatalf("StartUpload failed: %v", err)
	}
	status := waitForUploadTerminalStatus(t, store, "snap-trunc")
	if err := store.Shutdown(t.Context()); err != nil {
		t.Fatal(err)
	}
	if status.State != UploadStateFailed {
		t.Fatalf("state = %q, want %q", status.State, UploadStateFailed)
	}
	if !strings.Contains(status.Error, "I/O error") {
		t.Fatalf("error = %q, want zfs send stderr", status.Error)
	}
}

func TestUploadZFSStreamFailsWhenSourceDisappearsOrStreamEmpty(t *testing.T) {
	t.Run("disappearing source", func(t *testing.T) {
		directory := t.TempDir()
		pidFile := filepath.Join(directory, "send.pid")
		installFakeZFSCommand(t, `#!/bin/sh
if [ "$1" = "send" ]; then
	echo $$ > `+strconv.Quote(pidFile)+`
	echo "cannot open 'test/vms/vm-1@snap-gone': dataset does not exist" >&2
	exit 1
fi
`)

		store, metadata := zfsStreamUploadFixture(t, "snap-gone", "", 4096, 512)
		recorder := newPartRecorder()
		request := SnapshotArtifactUpload{
			PartSizeBytes: 64 << 10,
			UploadID:      "upload-gone",
			Parts:         partsFor(recorder.server(t), 1),
		}

		var uploaded atomic.Int64
		_, err := store.uploadZFSStreamArtifact(t.Context(), "snap-gone", metadata, request, &uploaded)
		if err == nil || !strings.Contains(err.Error(), "does not exist") {
			t.Fatalf("error = %v, want missing dataset stderr", err)
		}
		assertProcessReaped(t, readProcessID(t, pidFile))
	})

	t.Run("empty zero-exit stream", func(t *testing.T) {
		installFakeZFSCommand(t, `#!/bin/sh
exit 0
`)

		store, metadata := zfsStreamUploadFixture(t, "snap-empty", "", 4096, 512)
		recorder := newPartRecorder()
		request := SnapshotArtifactUpload{
			PartSizeBytes: 64 << 10,
			UploadID:      "upload-empty",
			Parts:         partsFor(recorder.server(t), 1),
		}

		var uploaded atomic.Int64
		_, err := store.uploadZFSStreamArtifact(t.Context(), "snap-empty", metadata, request, &uploaded)
		if err == nil || !strings.Contains(err.Error(), "empty ZFS send stream") {
			t.Fatalf("error = %v, want empty ZFS send stream", err)
		}
	})
}

func TestUploadZFSStreamOverrunKillsAndReapsSender(t *testing.T) {
	directory := t.TempDir()
	pidFile := filepath.Join(directory, "send.pid")
	payloadPath := filepath.Join(directory, "overrun.bin")
	payload := make([]byte, 64<<10)
	rand.NewChaCha8([32]byte{7}).Read(payload)
	if err := os.WriteFile(payloadPath, payload, 0o600); err != nil {
		t.Fatal(err)
	}
	installFakeZFSCommand(t, `#!/bin/sh
if [ "$1" = "send" ]; then
	echo $$ > `+strconv.Quote(pidFile)+`
	cat `+strconv.Quote(payloadPath)+`
	exec sleep 30
fi
`)

	store, metadata := zfsStreamUploadFixture(t, "snap-overrun", "", 2048, 512)
	recorder := newPartRecorder()
	request := SnapshotArtifactUpload{
		PartSizeBytes: 1 << 10,
		UploadID:      "upload-overrun",
		Parts:         partsFor(recorder.server(t), 2),
	}

	var uploaded atomic.Int64
	_, err := store.uploadZFSStreamArtifact(t.Context(), "snap-overrun", metadata, request, &uploaded)
	if !errors.Is(err, ErrInvalidUpload) {
		t.Fatalf("error = %v, want ErrInvalidUpload", err)
	}
	assertProcessReaped(t, readProcessID(t, pidFile))
	buffers, _ := filepath.Glob(filepath.Join(store.snapshotDirectory("snap-overrun"), "part-*"))
	if len(buffers) != 0 {
		t.Fatalf("part buffers left behind: %v", buffers)
	}
}

func TestUploadZFSStreamNeverReusesPartsByLength(t *testing.T) {
	directory := t.TempDir()
	payloadPath := filepath.Join(directory, "stream.bin")
	payload := bytes.Repeat([]byte("deterministic-zfs-stream-"), 1024)
	if err := os.WriteFile(payloadPath, payload, 0o600); err != nil {
		t.Fatal(err)
	}
	installFakeZFSCommand(t, `#!/bin/sh
if [ "$1" = "send" ]; then
	exec cat `+strconv.Quote(payloadPath)+`
fi
`)

	store, metadata := zfsStreamUploadFixture(t, "snap-no-reuse", "", int64(len(payload)), 512)
	recorder := newPartRecorder()
	request := SnapshotArtifactUpload{
		PartSizeBytes: 64 << 20,
		UploadID:      "upload-same",
		Parts:         partsFor(recorder.server(t), 1),
	}

	var uploaded atomic.Int64
	first, err := store.uploadZFSStreamArtifact(t.Context(), "snap-no-reuse", metadata, request, &uploaded)
	if err != nil {
		t.Fatal(err)
	}

	loaded, found, err := store.loadStagedSnapshot("snap-no-reuse")
	if err != nil || !found {
		t.Fatalf("loadStagedSnapshot = (%+v, %v, %v)", loaded, found, err)
	}
	if loaded.RootfsProgress != nil {
		t.Fatalf("RootfsProgress = %+v, want nil for ZFS stream", loaded.RootfsProgress)
	}

	// Even if progress with the same UploadID and compressed part length were
	// present, stream uploads must never skip re-uploading parts.
	loaded.RootfsProgress = &artifactProgress{
		UploadID: "upload-same",
		Parts:    []storedPart{{PartNumber: 1, ETag: "stale-etag", SizeBytes: first.StoredSizeBytes}},
	}
	if err := store.saveStagedSnapshot(loaded); err != nil {
		t.Fatal(err)
	}

	second, err := store.uploadZFSStreamArtifact(t.Context(), "snap-no-reuse", loaded, request, &uploaded)
	if err != nil {
		t.Fatal(err)
	}
	recorder.mu.Lock()
	attempts := recorder.attempts[1]
	recorder.mu.Unlock()
	if attempts != 2 {
		t.Fatalf("attempts = %d, want 2: stream parts must never be reused", attempts)
	}
	if second.Parts[0].ETag != "etag-1" {
		t.Fatalf("ETag = %q, want etag-1 from fresh upload", second.Parts[0].ETag)
	}
}

func TestStartUploadZFSStreamRetriesAfterSignedURLExpiry(t *testing.T) {
	directory := t.TempDir()
	payloadPath := filepath.Join(directory, "stream.bin")
	payload := bytes.Repeat([]byte("signed-url-expiry-"), 4096)
	if err := os.WriteFile(payloadPath, payload, 0o600); err != nil {
		t.Fatal(err)
	}
	expectedDigest := sha256.Sum256(payload)
	installFakeZFSCommand(t, `#!/bin/sh
if [ "$1" = "send" ]; then
	exec cat `+strconv.Quote(payloadPath)+`
fi
`)

	const kernelSizeBytes = 1024
	store, _ := zfsStreamUploadFixture(t, "snap-expiry", "", int64(len(payload)), kernelSizeBytes)
	recorder := newPartRecorder()
	recorder.failPart, recorder.failTimes, recorder.failCode = 1, 1, http.StatusForbidden
	server := recorder.server(t)

	expiredRequest := SnapshotUploadRequest{
		Rootfs: SnapshotArtifactUpload{
			PartSizeBytes: minimumPartSizeBytes,
			UploadID:      "upload-expired",
			Parts:         partsFor(server, 1),
		},
	}
	if err := store.StartUpload(t.Context(), "snap-expiry", expiredRequest); err != nil {
		t.Fatal(err)
	}
	failedStatus := waitForUploadTerminalStatus(t, store, "snap-expiry")
	if failedStatus.State != UploadStateFailed {
		t.Fatalf("first upload state = %q, want %q", failedStatus.State, UploadStateFailed)
	}

	freshRequest := SnapshotUploadRequest{
		Rootfs: SnapshotArtifactUpload{
			PartSizeBytes: minimumPartSizeBytes,
			UploadID:      "upload-fresh",
			Parts:         partsFor(server, 1),
		},
	}
	if err := store.StartUpload(t.Context(), "snap-expiry", freshRequest); err != nil {
		t.Fatal(err)
	}
	completedStatus := waitForUploadTerminalStatus(t, store, "snap-expiry")
	if err := store.Shutdown(t.Context()); err != nil {
		t.Fatal(err)
	}
	if completedStatus.State != UploadStateCompleted {
		t.Fatalf("retry state = %q, want %q (error: %s)", completedStatus.State, UploadStateCompleted, completedStatus.Error)
	}
	if completedStatus.Result.Rootfs.SHA256 != hex.EncodeToString(expectedDigest[:]) {
		t.Fatalf("SHA256 = %s, want %s", completedStatus.Result.Rootfs.SHA256, hex.EncodeToString(expectedDigest[:]))
	}
	if wantTotal := int64(len(payload) + kernelSizeBytes); completedStatus.TotalBytes != wantTotal || completedStatus.UploadedBytes != wantTotal {
		t.Fatalf("progress = %d/%d, want %d/%d", completedStatus.UploadedBytes, completedStatus.TotalBytes, wantTotal, wantTotal)
	}

	recorder.mu.Lock()
	attempts := recorder.attempts[1]
	recorder.mu.Unlock()
	if attempts != 2 {
		t.Fatalf("attempts = %d, want 2", attempts)
	}
}

func TestUploadZFSStreamContextCancellationKillsAndReapsChild(t *testing.T) {
	directory := t.TempDir()
	pidFile := filepath.Join(directory, "send.pid")
	startedFile := filepath.Join(directory, "started")
	installFakeZFSCommand(t, `#!/bin/sh
if [ "$1" = "send" ]; then
	echo $$ > `+strconv.Quote(pidFile)+`
	touch `+strconv.Quote(startedFile)+`
	exec sleep 30
fi
`)

	store, metadata := zfsStreamUploadFixture(t, "snap-cancel", "", 4096, 512)
	recorder := newPartRecorder()
	request := SnapshotArtifactUpload{
		PartSizeBytes: 64 << 10,
		UploadID:      "upload-cancel",
		Parts:         partsFor(recorder.server(t), 1),
	}

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()

	errCh := make(chan error, 1)
	go func() {
		var uploaded atomic.Int64
		_, err := store.uploadZFSStreamArtifact(ctx, "snap-cancel", metadata, request, &uploaded)
		errCh <- err
	}()

	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if _, err := os.Stat(startedFile); err == nil {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	cancel()

	if err := <-errCh; err == nil {
		t.Fatal("canceled upload unexpectedly succeeded")
	}
	assertProcessReaped(t, readProcessID(t, pidFile))
}

func TestStartUploadDifferentialHoldsAndReleasesBaseBookmark(t *testing.T) {
	cases := []struct {
		name       string
		statusCode int
		wantState  string
	}{
		{name: "releases after completion", statusCode: http.StatusOK, wantState: UploadStateCompleted},
		{name: "releases after failure", statusCode: http.StatusForbidden, wantState: UploadStateFailed},
	}

	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			directory := t.TempDir()
			payloadPath := filepath.Join(directory, "diff.bin")
			payload := bytes.Repeat([]byte("diff-block-"), 128)
			if err := os.WriteFile(payloadPath, payload, 0o600); err != nil {
				t.Fatal(err)
			}
			installFakeZFSCommand(t, `#!/bin/sh
if [ "$1" = "send" ]; then
	exec cat `+strconv.Quote(payloadPath)+`
fi
`)

			store, _ := zfsStreamUploadFixture(t, "snap-hold", "atlas-backup-base", int64(len(payload)), 512)
			listKey := "list -Hp -r -d 1 -t bookmark -o name,createtxg test/vms/vm-1"
			runner := &recordingZFSRunner{
				outputs: map[string]string{
					listKey: strings.Join([]string{
						"test/vms/vm-1#atlas-backup-older\t100",
						"test/vms/vm-1#atlas-backup-base\t150",
						"test/vms/vm-1#atlas-backup-keep\t200",
					}, "\n") + "\n",
				},
			}
			store.runner = runner

			inFlight := make(chan struct{})
			release := make(chan struct{})
			var signalOnce sync.Once
			server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
				_, _ = io.Copy(io.Discard, request.Body)
				signalOnce.Do(func() { close(inFlight) })
				<-release
				if testCase.statusCode != http.StatusOK {
					writer.WriteHeader(testCase.statusCode)
					return
				}
				writer.Header().Set("ETag", "etag-1")
				writer.WriteHeader(http.StatusOK)
			}))
			t.Cleanup(server.Close)

			request := SnapshotUploadRequest{
				Rootfs: SnapshotArtifactUpload{
					PartSizeBytes: minimumPartSizeBytes,
					UploadID:      "upload-hold",
					Parts:         partsFor(server, 1),
				},
			}
			if err := store.StartUpload(t.Context(), "snap-hold", request); err != nil {
				t.Fatal(err)
			}

			<-inFlight
			if err := store.PruneBackupBookmarks(t.Context(), "vm-1", "atlas-backup-keep"); err != nil {
				close(release)
				t.Fatal(err)
			}
			if got := runner.destroyedTargets(); !slices.Equal(got, []string{"test/vms/vm-1#atlas-backup-older"}) {
				close(release)
				t.Fatalf("while upload active, destroyed = %v, want only atlas-backup-older", got)
			}

			close(release)
			status := waitForUploadTerminalStatus(t, store, "snap-hold")
			if err := store.Shutdown(t.Context()); err != nil {
				t.Fatal(err)
			}
			if status.State != testCase.wantState {
				t.Fatalf("state = %q, want %q", status.State, testCase.wantState)
			}

			runner.calls = nil
			if err := store.PruneBackupBookmarks(t.Context(), "vm-1", "atlas-backup-keep"); err != nil {
				t.Fatal(err)
			}
			wantAfter := []string{"test/vms/vm-1#atlas-backup-older", "test/vms/vm-1#atlas-backup-base"}
			if got := runner.destroyedTargets(); !slices.Equal(got, wantAfter) {
				t.Fatalf("after upload finished, destroyed = %v, want %v", got, wantAfter)
			}
		})
	}
}
