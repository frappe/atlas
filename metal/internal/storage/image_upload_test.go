package storage

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"log/slog"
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
	// Kernel upload was skipped, so completed stream progress reports only the
	// measured uncompressed rootfs stream size.
	if wantTotal := int64(len(payload)); completedStatus.TotalBytes != wantTotal || completedStatus.UploadedBytes != wantTotal {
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

func TestDeleteSnapshotSerializesWithUploadAdmission(t *testing.T) {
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

	t.Run("delete blocks late admission while bookmark lock is held and lets other snapshots upload", func(t *testing.T) {
		store, _ := zfsStreamUploadFixture(t, "snap-race", "", 4096, 512)
		now := time.Now().UTC()
		if err := store.saveStagedSnapshot(stagedSnapshotMetadata{
			ID: "snap-other", SourceVirtualMachineID: "vm-2", Format: vm.ImageFormatZFSStream,
			Bookmark: "atlas-backup-snap-other", SnapshotGUID: "999",
			SourceSnapshot: "test/vms/vm-2@snap-other", RootfsSizeBytes: 4096, StreamSizeBytes: 1024,
			KernelSizeBytes: 512, CreatedAt: now, LastActivityAt: now,
		}); err != nil {
			t.Fatal(err)
		}
		runner := &recordingZFSRunner{}
		store.runner = runner
		recorder := newPartRecorder()
		server := recorder.server(t)
		req := SnapshotUploadRequest{
			Rootfs: SnapshotArtifactUpload{PartSizeBytes: minimumPartSizeBytes, UploadID: "u-1", Parts: partsFor(server, 1)},
		}

		// Hold vm-1's bookmark lock so StartUpload acquires snapshotLock and pauses before registration.
		bmLock := store.bookmarkLock("vm-1")
		bmLock.Lock()
		startErrCh := make(chan error, 1)
		go func() {
			startErrCh <- store.StartUpload(t.Context(), "snap-race", req)
		}()

		// Wait until StartUpload holds snap-race's snapshotLock.
		deadline := time.Now().Add(2 * time.Second)
		for time.Now().Before(deadline) {
			if store.snapshotLock("snap-race").TryLock() {
				store.snapshotLock("snap-race").Unlock()
				time.Sleep(5 * time.Millisecond)
				continue
			}
			break
		}

		deleteErrCh := make(chan error, 1)
		go func() {
			deleteErrCh <- store.DeleteSnapshot(t.Context(), "snap-race")
		}()
		// Another snapshot on vm-2 can start while snap-race waits on delete.
		if err := store.StartUpload(t.Context(), "snap-other", req); err != nil {
			bmLock.Unlock()
			t.Fatalf("unrelated snapshot upload blocked: %v", err)
		}

		// Give DeleteSnapshot time to set deletingSnapshots before releasing bmLock.
		time.Sleep(25 * time.Millisecond)
		bmLock.Unlock()

		select {
		case err := <-deleteErrCh:
			if err != nil {
				t.Fatalf("DeleteSnapshot error = %v", err)
			}
		case <-time.After(5 * time.Second):
			t.Fatal("DeleteSnapshot timed out")
		}
		select {
		case <-startErrCh:
		case <-time.After(5 * time.Second):
			t.Fatal("StartUpload timed out")
		}

		if store.currentUpload("snap-race") != nil {
			t.Fatal("upload remained registered after DeleteSnapshot returned")
		}
		if store.isBackupBookmarkHeld("test/vms/vm-1#atlas-backup-snap-race") {
			t.Fatal("bookmark hold leaked after DeleteSnapshot")
		}
		// Second delete is idempotent and does not deadlock.
		if err := store.DeleteSnapshot(t.Context(), "snap-race"); err != nil {
			t.Fatalf("second DeleteSnapshot error = %v", err)
		}
		if err := store.Shutdown(t.Context()); err != nil {
			t.Fatal(err)
		}
	})

	t.Run("delete cancels and joins an already running upload before removing staging", func(t *testing.T) {
		store, _ := zfsStreamUploadFixture(t, "snap-running", "", 4096, 512)
		runner := &recordingZFSRunner{}
		store.runner = runner
		recorder := newPartRecorder()
		req := SnapshotUploadRequest{
			Rootfs: SnapshotArtifactUpload{PartSizeBytes: minimumPartSizeBytes, UploadID: "u-run", Parts: partsFor(recorder.server(t), 1)},
		}
		if err := store.StartUpload(t.Context(), "snap-running", req); err != nil {
			t.Fatal(err)
		}
		deadline := time.Now().Add(5 * time.Second)
		for time.Now().Before(deadline) {
			if _, err := os.Stat(startedFile); err == nil {
				break
			}
			time.Sleep(10 * time.Millisecond)
		}

		if err := store.DeleteSnapshot(t.Context(), "snap-running"); err != nil {
			t.Fatalf("DeleteSnapshot error = %v", err)
		}
		if store.currentUpload("snap-running") != nil {
			t.Fatal("upload still registered after DeleteSnapshot")
		}
		assertProcessReaped(t, readProcessID(t, pidFile))
		want := []string{"test/vms/vm-1@snap-running", "test/vms/vm-1#atlas-backup-snap-running"}
		if got := runner.destroyedTargets(); !slices.Equal(got, want) {
			t.Fatalf("destroyed = %v, want %v", got, want)
		}
	})
}

type blockingLogHandler struct {
	slog.Handler
	targetMsg string
	entered   chan struct{}
	release   chan struct{}
	once      sync.Once
}

func (handler *blockingLogHandler) Handle(ctx context.Context, record slog.Record) error {
	if record.Message == handler.targetMsg {
		handler.once.Do(func() { close(handler.entered) })
		<-handler.release
	}
	return handler.Handler.Handle(ctx, record)
}

func TestStartUploadRetryAfterFailureWhileWorkerLogs(t *testing.T) {
	directory := t.TempDir()
	payloadPath := filepath.Join(directory, "stream.bin")
	payload := bytes.Repeat([]byte("retry-after-fail-"), 1024)
	if err := os.WriteFile(payloadPath, payload, 0o600); err != nil {
		t.Fatal(err)
	}
	installFakeZFSCommand(t, `#!/bin/sh
if [ "$1" = "send" ]; then
	exec cat `+strconv.Quote(payloadPath)+`
fi
`)

	entered := make(chan struct{})
	release := make(chan struct{})
	t.Cleanup(func() {
		select {
		case <-release:
		default:
			close(release)
		}
	})
	logger := slog.New(&blockingLogHandler{
		Handler:   slog.NewTextHandler(io.Discard, nil),
		targetMsg: "snapshot upload finished",
		entered:   entered,
		release:   release,
	})
	stores := NewStores(t.Context(), "test", filepath.Join(t.TempDir(), "images"), logger, telemetry.NewRegistry(nil))
	store := stores.Snapshots
	now := time.Now().UTC()
	if err := store.saveStagedSnapshot(stagedSnapshotMetadata{
		ID: "snap-retry", SourceVirtualMachineID: "vm-1", Format: vm.ImageFormatZFSStream,
		Bookmark: "atlas-backup-snap-retry", SnapshotGUID: "12345",
		SourceSnapshot: "test/vms/vm-1@snap-retry", RootfsSizeBytes: 1 << 20,
		StreamSizeBytes: int64(len(payload)), KernelSizeBytes: 512,
		CreatedAt: now, LastActivityAt: now,
	}); err != nil {
		t.Fatal(err)
	}

	recorder := newPartRecorder()
	recorder.failPart, recorder.failTimes, recorder.failCode = 1, 1, http.StatusForbidden
	server := recorder.server(t)

	if err := store.StartUpload(t.Context(), "snap-retry", SnapshotUploadRequest{
		Rootfs: SnapshotArtifactUpload{PartSizeBytes: minimumPartSizeBytes, UploadID: "upload-1", Parts: partsFor(server, 1)},
	}); err != nil {
		t.Fatal(err)
	}
	// Wait until worker #1 is blocked in its final log write.
	select {
	case <-entered:
	case <-time.After(5 * time.Second):
		t.Fatal("worker did not reach final log write")
	}

	status, err := store.UploadStatus(t.Context(), "snap-retry")
	if err != nil || status.State != UploadStateFailed {
		t.Fatalf("status while worker logs = (%+v, %v), want failed", status, err)
	}

	// Retry immediately while worker #1 is still logging.
	if err := store.StartUpload(t.Context(), "snap-retry", SnapshotUploadRequest{
		Rootfs: SnapshotArtifactUpload{PartSizeBytes: minimumPartSizeBytes, UploadID: "upload-2", Parts: partsFor(server, 1)},
	}); err != nil {
		t.Fatalf("retry StartUpload failed: %v", err)
	}
	close(release)

	finalStatus := waitForUploadTerminalStatus(t, store, "snap-retry")
	if err := store.Shutdown(t.Context()); err != nil {
		t.Fatal(err)
	}
	if finalStatus.State != UploadStateCompleted {
		t.Fatalf("final status = %+v, want completed", finalStatus)
	}
	recorder.mu.Lock()
	attempts := recorder.attempts[1]
	recorder.mu.Unlock()
	if attempts != 2 {
		t.Fatalf("attempts = %d, want 2 (retry must run, not be dropped)", attempts)
	}
}

func TestUploadZFSStreamStopsBlockedSenderOnPartFailure(t *testing.T) {
	directory := t.TempDir()
	payloadPath := filepath.Join(directory, "incompressible.bin")
	pidFile := filepath.Join(directory, "blocked-send.pid")

	// 6 MiB of deterministic incompressible data forces part 1 (5 MiB) to flush
	// while the sender stays alive waiting with stdout open.
	rng := rand.New(rand.NewPCG(42, 99))
	incompressible := make([]byte, 6<<20)
	for i := 0; i < len(incompressible); i += 8 {
		v := rng.Uint64()
		for b := 0; b < 8 && i+b < len(incompressible); b++ {
			incompressible[i+b] = byte(v >> (8 * b))
		}
	}
	if err := os.WriteFile(payloadPath, incompressible, 0o600); err != nil {
		t.Fatal(err)
	}
	installFakeZFSCommand(t, `#!/bin/sh
if [ "$1" = "send" ]; then
	echo $$ > `+strconv.Quote(pidFile)+`
	cat `+strconv.Quote(payloadPath)+`
	exec sleep 30
fi
`)

	store, _ := zfsStreamUploadFixture(t, "snap-blocked-sender", "atlas-backup-base", int64(len(incompressible)), 512)
	part1Rejected := make(chan struct{})
	var rejectOnce sync.Once
	server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		_, _ = io.Copy(io.Discard, request.Body)
		rejectOnce.Do(func() { close(part1Rejected) })
		writer.WriteHeader(http.StatusForbidden)
	}))
	t.Cleanup(server.Close)

	request := SnapshotUploadRequest{
		Rootfs: SnapshotArtifactUpload{
			PartSizeBytes: minimumPartSizeBytes,
			UploadID:      "upload-blocked",
			Parts:         partsFor(server, 2),
		},
	}
	if err := store.StartUpload(t.Context(), "snap-blocked-sender", request); err != nil {
		t.Fatal(err)
	}
	select {
	case <-part1Rejected:
	case <-time.After(10 * time.Second):
		t.Fatal("part 1 was never uploaded/rejected")
	}

	// Worker must finish on its own without calling Shutdown or DeleteSnapshot.
	status := waitForUploadTerminalStatus(t, store, "snap-blocked-sender")
	if status.State != UploadStateFailed {
		t.Fatalf("status = %+v, want failed", status)
	}
	if !strings.Contains(status.Error, "HTTP status 403") {
		t.Fatalf("error = %q, want preserved HTTP status 403", status.Error)
	}
	assertProcessReaped(t, readProcessID(t, pidFile))
	if store.isBackupBookmarkHeld("test/vms/vm-1#atlas-backup-base") {
		t.Fatal("base bookmark hold was not released")
	}
	matches, err := filepath.Glob(filepath.Join(store.snapshotDirectory("snap-blocked-sender"), "part-*"))
	if err != nil || len(matches) != 0 {
		t.Fatalf("leftover part buffers = %v (err=%v), want none", matches, err)
	}
}

func TestRunUploadReleasesChildContextOnCompletion(t *testing.T) {
	directory := t.TempDir()
	payloadPath := filepath.Join(directory, "stream.bin")
	payload := bytes.Repeat([]byte("ctx-release-"), 256)
	if err := os.WriteFile(payloadPath, payload, 0o600); err != nil {
		t.Fatal(err)
	}
	installFakeZFSCommand(t, `#!/bin/sh
if [ "$1" = "send" ]; then
	exec cat `+strconv.Quote(payloadPath)+`
fi
`)

	for _, tc := range []struct {
		name       string
		statusCode int
		wantState  string
	}{
		{name: "success releases child context", statusCode: http.StatusOK, wantState: UploadStateCompleted},
		{name: "ordinary failure releases child context", statusCode: http.StatusForbidden, wantState: UploadStateFailed},
	} {
		t.Run(tc.name, func(t *testing.T) {
			registry := telemetry.NewRegistry(nil)
			store := NewStores(t.Context(), "test", filepath.Join(t.TempDir(), "images"), nil, registry).Snapshots
			now := time.Now().UTC()
			metadata := stagedSnapshotMetadata{
				ID: "snap-ctx", SourceVirtualMachineID: "vm-1", Format: vm.ImageFormatZFSStream,
				Bookmark: "atlas-backup-snap-ctx", SnapshotGUID: "12345",
				SourceSnapshot: "test/vms/vm-1@snap-ctx", RootfsSizeBytes: 1 << 20,
				StreamSizeBytes: int64(len(payload)), KernelSizeBytes: 512,
				CreatedAt: now, LastActivityAt: now, UploadState: UploadStateUploading,
			}
			if err := store.saveStagedSnapshot(metadata); err != nil {
				t.Fatal(err)
			}

			recorder := newPartRecorder()
			if tc.statusCode != http.StatusOK {
				recorder.failPart, recorder.failTimes, recorder.failCode = 1, 1, tc.statusCode
			}
			server := recorder.server(t)

			uploadCtx, cancel := context.WithCancel(store.rootContext)
			upload := &snapshotUpload{cancel: cancel, done: make(chan struct{})}
			store.uploadsMutex.Lock()
			store.uploads["snap-ctx"] = upload
			store.uploadsMutex.Unlock()
			store.uploadsWaitGroup.Add(1)

			go store.runUpload(uploadCtx, "snap-ctx", upload, metadata, "", "", SnapshotUploadRequest{
				Rootfs: SnapshotArtifactUpload{PartSizeBytes: minimumPartSizeBytes, UploadID: "u-ctx", Parts: partsFor(server, 1)},
			})

			select {
			case <-upload.done:
			case <-time.After(5 * time.Second):
				t.Fatal("runUpload did not finish")
			}

			if !errors.Is(uploadCtx.Err(), context.Canceled) {
				t.Fatalf("uploadCtx.Err() = %v, want context.Canceled", uploadCtx.Err())
			}
			if store.rootContext.Err() != nil {
				t.Fatalf("store.rootContext canceled: %v", store.rootContext.Err())
			}
			status, err := store.UploadStatus(t.Context(), "snap-ctx")
			if err != nil || status.State != tc.wantState {
				t.Fatalf("status = (%+v, %v), want %q", status, err, tc.wantState)
			}
		})
	}
}

func TestUploadStatusReportsMeasuredSizesForCompletedZFSStream(t *testing.T) {
	directory := t.TempDir()
	payloadPath := filepath.Join(directory, "six-mib.bin")
	rng := rand.New(rand.NewPCG(7, 13))
	payload := make([]byte, 6<<20)
	for i := 0; i < len(payload); i += 8 {
		v := rng.Uint64()
		for b := 0; b < 8 && i+b < len(payload); b++ {
			payload[i+b] = byte(v >> (8 * b))
		}
	}
	if err := os.WriteFile(payloadPath, payload, 0o600); err != nil {
		t.Fatal(err)
	}
	installFakeZFSCommand(t, `#!/bin/sh
if [ "$1" = "send" ]; then
	exec cat `+strconv.Quote(payloadPath)+`
fi
`)

	t.Run("skipped kernel reports measured rootfs size even after restart", func(t *testing.T) {
		imagesDir := filepath.Join(t.TempDir(), "images")
		store := NewStores(t.Context(), "test", imagesDir, nil, telemetry.NewRegistry(nil)).Snapshots
		now := time.Now().UTC()
		// Deliberate severe underestimate (1000 bytes) vs actual 6 MiB, with 512-byte staged kernel.
		if err := store.saveStagedSnapshot(stagedSnapshotMetadata{
			ID: "snap-measured", SourceVirtualMachineID: "vm-1", Format: vm.ImageFormatZFSStream,
			Bookmark: "atlas-backup-snap-measured", SnapshotGUID: "12345",
			SourceSnapshot: "test/vms/vm-1@snap-measured", RootfsSizeBytes: 100 << 20,
			StreamSizeBytes: 1000, KernelSizeBytes: 512, CreatedAt: now, LastActivityAt: now,
		}); err != nil {
			t.Fatal(err)
		}

		recorder := newPartRecorder()
		server := recorder.server(t)
		if err := store.StartUpload(t.Context(), "snap-measured", SnapshotUploadRequest{
			Rootfs: SnapshotArtifactUpload{PartSizeBytes: minimumPartSizeBytes, UploadID: "u-m", Parts: partsFor(server, 2)},
		}); err != nil {
			t.Fatal(err)
		}
		status := waitForUploadTerminalStatus(t, store, "snap-measured")
		if err := store.Shutdown(t.Context()); err != nil {
			t.Fatal(err)
		}
		want := int64(6 << 20)
		if status.State != UploadStateCompleted || status.UploadedBytes != want || status.TotalBytes != want {
			t.Fatalf("completed status = %+v, want %d/%d", status, want, want)
		}

		reopened := NewStores(t.Context(), "test", imagesDir, nil, telemetry.NewRegistry(nil)).Snapshots
		persisted, err := reopened.UploadStatus(t.Context(), "snap-measured")
		if err != nil {
			t.Fatal(err)
		}
		if persisted.State != UploadStateCompleted || persisted.UploadedBytes != want || persisted.TotalBytes != want {
			t.Fatalf("persisted status = %+v, want %d/%d", persisted, want, want)
		}
	})

	t.Run("uploaded kernel adds measured kernel bytes and missing result does not panic", func(t *testing.T) {
		imagesDir := filepath.Join(t.TempDir(), "images")
		store := NewStores(t.Context(), "test", imagesDir, nil, telemetry.NewRegistry(nil)).Snapshots
		now := time.Now().UTC()
		if err := os.MkdirAll(store.snapshotDirectory("snap-with-kernel"), 0o750); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(store.snapshotDirectory("snap-with-kernel"), "vmlinux"), bytes.Repeat([]byte("k"), 512), 0o640); err != nil {
			t.Fatal(err)
		}
		if err := store.saveStagedSnapshot(stagedSnapshotMetadata{
			ID: "snap-with-kernel", SourceVirtualMachineID: "vm-1", Format: vm.ImageFormatZFSStream,
			Bookmark: "atlas-backup-snap-with-kernel", SnapshotGUID: "12345",
			SourceSnapshot: "test/vms/vm-1@snap-with-kernel", RootfsSizeBytes: 100 << 20,
			StreamSizeBytes: 20 << 20, KernelSizeBytes: 512, CreatedAt: now, LastActivityAt: now,
		}); err != nil {
			t.Fatal(err)
		}

		recorder := newPartRecorder()
		server := recorder.server(t)
		kernelReq := SnapshotArtifactUpload{PartSizeBytes: minimumPartSizeBytes, UploadID: "u-k", Parts: partsFor(server, 1)}
		if err := store.StartUpload(t.Context(), "snap-with-kernel", SnapshotUploadRequest{
			Rootfs: SnapshotArtifactUpload{PartSizeBytes: minimumPartSizeBytes, UploadID: "u-r", Parts: partsFor(server, 2)},
			Kernel: &kernelReq,
		}); err != nil {
			t.Fatal(err)
		}
		status := waitForUploadTerminalStatus(t, store, "snap-with-kernel")
		if err := store.Shutdown(t.Context()); err != nil {
			t.Fatal(err)
		}
		want := int64(6<<20) + 512
		if status.State != UploadStateCompleted || status.UploadedBytes != want || status.TotalBytes != want {
			t.Fatalf("completed with kernel = %+v, want %d/%d", status, want, want)
		}

		// Legacy completed record with nil UploadResult falls back safely without panic.
		if err := store.saveStagedSnapshot(stagedSnapshotMetadata{
			ID: "snap-legacy-nil", SourceVirtualMachineID: "vm-1", Format: vm.ImageFormatZFSStream,
			Bookmark: "atlas-backup-snap-legacy-nil", SnapshotGUID: "12345",
			SourceSnapshot: "test/vms/vm-1@snap-legacy-nil", RootfsSizeBytes: 1024,
			StreamSizeBytes: 500, KernelSizeBytes: 200, CreatedAt: now, LastActivityAt: now,
			UploadState: UploadStateCompleted,
		}); err != nil {
			t.Fatal(err)
		}
		legacyStatus, err := store.UploadStatus(t.Context(), "snap-legacy-nil")
		if err != nil || legacyStatus.TotalBytes != 700 || legacyStatus.UploadedBytes != 700 {
			t.Fatalf("legacy nil result status = (%+v, %v), want 700/700", legacyStatus, err)
		}
	})
}
