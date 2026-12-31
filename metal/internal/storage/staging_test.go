package storage

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/frappe/atlas/metal/internal/telemetry"
	"github.com/frappe/atlas/metal/internal/vm"
)

type stagingRunner struct {
	origin        string
	destroyed     []string
	destroyErrors map[string]error
}

func (runner *stagingRunner) Run(_ context.Context, _ string, arguments ...string) error {
	if len(arguments) >= 2 && arguments[0] == "destroy" {
		target := arguments[len(arguments)-1]
		runner.destroyed = append(runner.destroyed, target)
		return runner.destroyErrors[target]
	}
	return nil
}

func (runner *stagingRunner) Output(context.Context, string, ...string) (string, error) {
	return runner.origin, nil
}

func TestSnapshotStoreShutdownRejectsNewUploads(t *testing.T) {
	store := NewStores(t.Context(), "test", filepath.Join(t.TempDir(), "images"), nil, telemetry.NewRegistry(nil)).Snapshots
	shutdownContext, cancel := context.WithCancel(t.Context())
	defer cancel()
	if err := store.Shutdown(shutdownContext); err != nil {
		t.Fatalf("shutdown: %v", err)
	}
	if err := store.StartUpload(t.Context(), "snapshot-1", SnapshotUploadRequest{}); err == nil {
		t.Fatal("upload started after shutdown")
	}
}

func TestPruneStagedSnapshotsRechecksActivityAfterLockWait(t *testing.T) {
	imagesDirectory := filepath.Join(t.TempDir(), "images")
	store := NewStores(t.Context(), "test", imagesDirectory, nil, telemetry.NewRegistry(nil)).Snapshots
	now := time.Now().UTC()
	metadata := stagedSnapshotMetadata{
		ID:                     "snapshot-1",
		SourceVirtualMachineID: "vm-1",
		SourceSnapshot:         "test/vms/vm-1@snapshot-1",
		RootfsSizeBytes:        1024,
		KernelSizeBytes:        512,
		CreatedAt:              now.Add(-49 * time.Hour),
		LastActivityAt:         now.Add(-49 * time.Hour),
	}
	if err := store.saveStagedSnapshot(metadata); err != nil {
		t.Fatal(err)
	}

	lock := store.snapshotLock(metadata.ID)
	lock.Lock()
	pruneResult := make(chan error, 1)
	go func() {
		pruneResult <- store.PruneStagedSnapshots(t.Context(), now, 48*time.Hour)
	}()

	metadata.LastActivityAt = now
	if err := store.saveStagedSnapshot(metadata); err != nil {
		lock.Unlock()
		t.Fatal(err)
	}
	lock.Unlock()

	if err := <-pruneResult; err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(store.snapshotDirectory(metadata.ID), "metadata.json")); err != nil {
		t.Fatalf("active staging was removed: %v", err)
	}
}

func TestPruneStagedSnapshotsKeepsAStagingCloneDuringUpload(t *testing.T) {
	store := NewStores(t.Context(), "test", filepath.Join(t.TempDir(), "images"), nil, telemetry.NewRegistry(nil)).Snapshots
	now := time.Now().UTC()
	metadata := stagedSnapshotMetadata{
		ID:                     "snapshot-1",
		SourceVirtualMachineID: "vm-1",
		SourceSnapshot:         "test/vms/vm-1@snapshot-1",
		RootfsSizeBytes:        1024,
		KernelSizeBytes:        512,
		CreatedAt:              now.Add(-49 * time.Hour),
		LastActivityAt:         now.Add(-49 * time.Hour),
	}
	if err := store.saveStagedSnapshot(metadata); err != nil {
		t.Fatal(err)
	}
	store.uploads[metadata.ID] = &snapshotUpload{}

	if err := store.PruneStagedSnapshots(t.Context(), now, 48*time.Hour); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(store.snapshotDirectory(metadata.ID), "metadata.json")); err != nil {
		t.Fatalf("active upload staging was removed: %v", err)
	}
}

func TestPruneStagedSnapshotsRemovesInvalidMetadata(t *testing.T) {
	store := NewStores(t.Context(), "test", filepath.Join(t.TempDir(), "images"), nil, telemetry.NewRegistry(nil)).Snapshots
	runner := &stagingRunner{origin: "test/vms/vm-1@snapshot-1\n"}
	store.runner = runner
	directory := store.snapshotDirectory("snapshot-1")
	if err := os.MkdirAll(directory, 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(directory, "metadata.json"), []byte("not json"), 0o640); err != nil {
		t.Fatal(err)
	}

	if err := store.PruneStagedSnapshots(t.Context(), time.Now().UTC(), 48*time.Hour); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(directory); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("invalid staging directory still exists: %v", err)
	}
	if got := strings.Join(runner.destroyed, ","); got != "test/staging/snapshot-1,test/vms/vm-1@snapshot-1" {
		t.Fatalf("destroyed = %q", got)
	}
}

func TestInvalidMetadataCleanupCanRetryAfterSourceRemovalFails(t *testing.T) {
	store := NewStores(t.Context(), "test", filepath.Join(t.TempDir(), "images"), nil, telemetry.NewRegistry(nil)).Snapshots
	sourceSnapshot := "test/vms/vm-1@snapshot-1"
	runner := &stagingRunner{
		origin:        sourceSnapshot + "\n",
		destroyErrors: map[string]error{sourceSnapshot: errors.New("source busy")},
	}
	store.runner = runner
	directory := store.snapshotDirectory("snapshot-1")
	if err := os.MkdirAll(directory, 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(directory, "metadata.json"), []byte("not json"), 0o640); err != nil {
		t.Fatal(err)
	}

	if err := store.PruneStagedSnapshots(t.Context(), time.Now().UTC(), 48*time.Hour); err == nil {
		t.Fatal("cleanup succeeded while source snapshot removal failed")
	}
	if _, _, err := store.loadStagedSnapshot("snapshot-1"); err != nil {
		t.Fatalf("recovery metadata was not saved: %v", err)
	}
	delete(runner.destroyErrors, sourceSnapshot)
	if err := store.PruneStagedSnapshots(t.Context(), time.Now().UTC(), 48*time.Hour); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(directory); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("staging directory still exists after retry: %v", err)
	}
}

func TestUploadStatusReportsPersistedState(t *testing.T) {
	store := NewStores(t.Context(), "test", filepath.Join(t.TempDir(), "images"), nil, telemetry.NewRegistry(nil)).Snapshots

	if _, err := store.UploadStatus(t.Context(), "missing"); err != ErrNotFound {
		t.Fatalf("missing snapshot: got %v, want ErrNotFound", err)
	}

	now := time.Now().UTC()
	metadata := stagedSnapshotMetadata{
		ID:                     "snapshot-1",
		SourceVirtualMachineID: "vm-1",
		SourceSnapshot:         "test/vms/vm-1@snapshot-1",
		RootfsSizeBytes:        1024,
		KernelSizeBytes:        512,
		CreatedAt:              now,
		LastActivityAt:         now,
	}
	if err := store.saveStagedSnapshot(metadata); err != nil {
		t.Fatal(err)
	}
	// An empty state reports "pending" so the controller starts the upload.
	status, err := store.UploadStatus(t.Context(), "snapshot-1")
	if err != nil {
		t.Fatal(err)
	}
	if status.State != UploadStatePending {
		t.Fatalf("empty state: got %q, want %q", status.State, UploadStatePending)
	}

	metadata.UploadState = UploadStateCompleted
	metadata.UploadResult = &SnapshotUploadResult{Rootfs: UploadedArtifact{SHA256: "abc"}}
	if err := store.saveStagedSnapshot(metadata); err != nil {
		t.Fatal(err)
	}
	status, err = store.UploadStatus(t.Context(), "snapshot-1")
	if err != nil {
		t.Fatal(err)
	}
	if status.State != UploadStateCompleted || status.Result.Rootfs.SHA256 != "abc" {
		t.Fatalf("completed state not reported: %+v", status)
	}
	if status.UploadedBytes != status.TotalBytes || status.TotalBytes != 1536 {
		t.Fatalf("completed progress wrong: %+v", status)
	}

	// An "uploading" state with no running goroutine is an upload orphaned by a
	// host restart. It reports "pending" so the controller starts it again.
	metadata.UploadState = UploadStateUploading
	metadata.UploadResult = nil
	if err := store.saveStagedSnapshot(metadata); err != nil {
		t.Fatal(err)
	}
	status, err = store.UploadStatus(t.Context(), "snapshot-1")
	if err != nil {
		t.Fatal(err)
	}
	if status.State != UploadStatePending {
		t.Fatalf("orphaned upload not reported pending: %+v", status)
	}
}

func TestSnapshotUploadPartsAreAnUpperBound(t *testing.T) {
	const partSizeBytes = 64 << 20
	onePart := SnapshotArtifactUpload{PartSizeBytes: partSizeBytes, Parts: []SnapshotUploadPart{{PartNumber: 1, URL: "https://storage.example/part-1"}}}
	if err := validateUploadParts(onePart, partSizeBytes); err != nil {
		t.Fatalf("exact part boundary: %v", err)
	}

	twoParts := onePart
	twoParts.Parts = append(onePart.Parts, SnapshotUploadPart{
		PartNumber: 2,
		URL:        "https://storage.example/part-2",
	})
	// The artifact is stored compressed, so it usually needs fewer parts than
	// its uncompressed size would take. A spare signed part is expected.
	if err := validateUploadParts(twoParts, partSizeBytes); err != nil {
		t.Fatalf("spare part rejected: %v", err)
	}

	if err := validateUploadParts(SnapshotArtifactUpload{PartSizeBytes: partSizeBytes}, partSizeBytes); err == nil {
		t.Fatal("an artifact with no signed part was accepted")
	}
	gap := SnapshotArtifactUpload{PartSizeBytes: partSizeBytes, Parts: []SnapshotUploadPart{{PartNumber: 2, URL: "https://storage.example/part-2"}}}
	if err := validateUploadParts(gap, partSizeBytes); err == nil {
		t.Fatal("parts that do not start at 1 were accepted")
	}
	tooSmall := onePart
	tooSmall.PartSizeBytes = 1 << 20
	if err := validateUploadParts(tooSmall, partSizeBytes); err == nil {
		t.Fatal("a part size below the object store minimum was accepted")
	}
}

func writeTestKernel(t *testing.T, store *SnapshotStore, sha string, contents []byte) {
	t.Helper()
	path := store.images.kernelFile(sha)
	if err := os.MkdirAll(filepath.Dir(path), 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, contents, 0o640); err != nil {
		t.Fatal(err)
	}
}

func TestStageRejectsInvalidFormatAndRawBaseBeforeZFS(t *testing.T) {
	store := NewStores(t.Context(), "test", filepath.Join(t.TempDir(), "images"), nil, telemetry.NewRegistry(nil)).Snapshots
	runner := &recordingZFSRunner{}
	store.runner = runner

	cases := []vm.SnapshotRequest{
		{VirtualMachineID: "vm-1", KernelSHA256: "abc", Format: vm.ImageFormatRaw, BaseBookmark: "atlas-backup-base"},
		{VirtualMachineID: "vm-1", KernelSHA256: "abc", Format: "", BaseBookmark: "atlas-backup-base"},
		{VirtualMachineID: "vm-1", KernelSHA256: "abc", Format: "qcow2"},
		{VirtualMachineID: "vm-1", KernelSHA256: "abc", Format: vm.ImageFormatZFSStream, BaseBookmark: "not-owned"},
	}
	for _, request := range cases {
		if _, err := store.Stage(t.Context(), request); !errors.Is(err, ErrInvalidSnapshot) {
			t.Fatalf("Stage(%+v) error = %v, want ErrInvalidSnapshot", request, err)
		}
	}
	if len(runner.calls) != 0 {
		t.Fatalf("ZFS was invoked for invalid stage requests: %v", runner.calls)
	}
}

func TestStageZFSStreamFullAndDifferential(t *testing.T) {
	const kernelSHA = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"

	t.Run("full stream", func(t *testing.T) {
		store := NewStores(t.Context(), "test", filepath.Join(t.TempDir(), "images"), nil, telemetry.NewRegistry(nil)).Snapshots
		writeTestKernel(t, store, kernelSHA, []byte("kernel-bytes"))

		runner := &recordingZFSRunner{
			outputs: map[string]string{
				"get -Hp -o value volsize test/vms/vm-1":     "1073741824\n",
				"get -Hp -o value guid test/vms/vm-1@snap-1": "12345678901234567890\n",
				"send -nP test/vms/vm-1@snap-1":              "full\ttest/vms/vm-1@snap-1\t4194304\nsize\t4194304\n",
			},
		}
		store.runner = runner

		staged, err := store.stageSnapshot(t.Context(), "vm-1", "snap-1", kernelSHA, vm.ImageFormatZFSStream, "")
		if err != nil {
			t.Fatal(err)
		}
		if staged.Format != vm.ImageFormatZFSStream {
			t.Fatalf("format = %q, want %q", staged.Format, vm.ImageFormatZFSStream)
		}
		if staged.Rootfs.SizeBytes != 1073741824 || staged.StreamSizeBytes != 4194304 {
			t.Fatalf("sizes = (rootfs=%d, stream=%d), want (1073741824, 4194304)", staged.Rootfs.SizeBytes, staged.StreamSizeBytes)
		}
		if staged.Bookmark != "atlas-backup-snap-1" || staged.SnapshotGUID != "12345678901234567890" {
			t.Fatalf("bookmark=%q guid=%q", staged.Bookmark, staged.SnapshotGUID)
		}
		for _, call := range runner.calls {
			if len(call.args) > 0 && call.args[0] == "clone" {
				t.Fatalf("ZFS stream staging must not create a clone: %v", call.args)
			}
		}

		loaded, found, err := store.loadStagedSnapshot("snap-1")
		if err != nil || !found {
			t.Fatalf("loadStagedSnapshot = (%+v, %v, %v)", loaded, found, err)
		}
		if loaded.Format != vm.ImageFormatZFSStream || loaded.Bookmark != "atlas-backup-snap-1" || loaded.StreamSizeBytes != 4194304 {
			t.Fatalf("loaded metadata mismatch: %+v", loaded)
		}
	})

	t.Run("differential stream", func(t *testing.T) {
		store := NewStores(t.Context(), "test", filepath.Join(t.TempDir(), "images"), nil, telemetry.NewRegistry(nil)).Snapshots
		writeTestKernel(t, store, kernelSHA, []byte("kernel-bytes"))

		runner := &recordingZFSRunner{
			outputs: map[string]string{
				"list -Hp -o name test/vms/vm-1":                                   "test/vms/vm-1\n",
				"list -Hp -t bookmark -o name test/vms/vm-1#atlas-backup-base":     "test/vms/vm-1#atlas-backup-base\n",
				"get -Hp -o value volsize test/vms/vm-1":                           "1073741824\n",
				"get -Hp -o value guid test/vms/vm-1@snap-2":                       "9876543210987654321\n",
				"send -nP -i test/vms/vm-1#atlas-backup-base test/vms/vm-1@snap-2": "incremental\tatlas-backup-base\ttest/vms/vm-1@snap-2\t65536\nsize\t65536\n",
			},
		}
		store.runner = runner

		staged, err := store.stageSnapshot(t.Context(), "vm-1", "snap-2", kernelSHA, vm.ImageFormatZFSStream, "atlas-backup-base")
		if err != nil {
			t.Fatal(err)
		}
		if staged.Bookmark != "" || staged.StreamSizeBytes != 65536 || staged.Rootfs.SizeBytes != 1073741824 {
			t.Fatalf("differential staged = %+v", staged)
		}
		for _, call := range runner.calls {
			if len(call.args) > 0 && (call.args[0] == "clone" || call.args[0] == "bookmark") {
				t.Fatalf("differential staging must not clone or create bookmark: %v", call.args)
			}
		}
	})
}

func TestStageDifferentialBaseBookmarkVerificationErrors(t *testing.T) {
	t.Run("missing base bookmark returns ErrBaseBookmarkMissing", func(t *testing.T) {
		store := NewStores(t.Context(), "test", filepath.Join(t.TempDir(), "images"), nil, telemetry.NewRegistry(nil)).Snapshots
		store.runner = &recordingZFSRunner{
			outputs: map[string]string{"list -Hp -o name test/vms/vm-1": "test/vms/vm-1\n"},
			outputErr: map[string]error{
				"list -Hp -t bookmark -o name test/vms/vm-1#atlas-backup-base": errors.New("cannot open 'test/vms/vm-1#atlas-backup-base': dataset does not exist"),
			},
		}
		_, err := store.stageSnapshot(t.Context(), "vm-1", "snap-2", "abc", vm.ImageFormatZFSStream, "atlas-backup-base")
		if !errors.Is(err, ErrBaseBookmarkMissing) {
			t.Fatalf("err = %v, want ErrBaseBookmarkMissing", err)
		}
	})

	t.Run("bookmark IO error does not return ErrBaseBookmarkMissing", func(t *testing.T) {
		store := NewStores(t.Context(), "test", filepath.Join(t.TempDir(), "images"), nil, telemetry.NewRegistry(nil)).Snapshots
		store.runner = &recordingZFSRunner{
			outputs: map[string]string{"list -Hp -o name test/vms/vm-1": "test/vms/vm-1\n"},
			outputErr: map[string]error{
				"list -Hp -t bookmark -o name test/vms/vm-1#atlas-backup-base": errors.New("permission denied"),
			},
		}
		_, err := store.stageSnapshot(t.Context(), "vm-1", "snap-2", "abc", vm.ImageFormatZFSStream, "atlas-backup-base")
		if err == nil || errors.Is(err, ErrBaseBookmarkMissing) || errors.Is(err, ErrNotFound) {
			t.Fatalf("err = %v, want wrapped IO error", err)
		}
	})

	t.Run("missing VM dataset returns ErrNotFound", func(t *testing.T) {
		store := NewStores(t.Context(), "test", filepath.Join(t.TempDir(), "images"), nil, telemetry.NewRegistry(nil)).Snapshots
		store.runner = &recordingZFSRunner{
			outputErr: map[string]error{
				"list -Hp -o name test/vms/vm-1": errors.New("cannot open 'test/vms/vm-1': dataset does not exist"),
			},
		}
		_, err := store.stageSnapshot(t.Context(), "vm-1", "snap-2", "abc", vm.ImageFormatZFSStream, "atlas-backup-base")
		if !errors.Is(err, ErrNotFound) || errors.Is(err, ErrBaseBookmarkMissing) {
			t.Fatalf("err = %v, want ErrNotFound", err)
		}
	})
}

func TestStageZFSStreamRollbackRemovesOnlyThisAttempt(t *testing.T) {
	t.Run("full stream failure removes created bookmark and snapshot", func(t *testing.T) {
		store := NewStores(t.Context(), "test", filepath.Join(t.TempDir(), "images"), nil, telemetry.NewRegistry(nil)).Snapshots
		runner := &recordingZFSRunner{
			outputs: map[string]string{
				"get -Hp -o value volsize test/vms/vm-1":     "1073741824\n",
				"get -Hp -o value guid test/vms/vm-1@snap-1": "1234567890\n",
			},
			outputErr: map[string]error{"send -nP test/vms/vm-1@snap-1": errors.New("send estimate failed")},
		}
		store.runner = runner
		if _, err := store.stageSnapshot(t.Context(), "vm-1", "snap-1", "missing-kernel", vm.ImageFormatZFSStream, ""); err == nil {
			t.Fatal("stage succeeded despite estimate failure")
		}
		wantDestroyed := []string{"test/vms/vm-1#atlas-backup-snap-1", "test/vms/vm-1@snap-1"}
		if got := runner.destroyedTargets(); !slices.Equal(got, wantDestroyed) {
			t.Fatalf("destroyed = %v, want %v", got, wantDestroyed)
		}
		if _, err := os.Stat(store.snapshotDirectory("snap-1")); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("staging directory was not removed: %v", err)
		}
	})

	t.Run("differential failure removes only snapshot and preserves base bookmark", func(t *testing.T) {
		store := NewStores(t.Context(), "test", filepath.Join(t.TempDir(), "images"), nil, telemetry.NewRegistry(nil)).Snapshots
		runner := &recordingZFSRunner{
			outputs: map[string]string{
				"list -Hp -o name test/vms/vm-1":                               "test/vms/vm-1\n",
				"list -Hp -t bookmark -o name test/vms/vm-1#atlas-backup-base": "test/vms/vm-1#atlas-backup-base\n",
				"get -Hp -o value volsize test/vms/vm-1":                       "1073741824\n",
				"get -Hp -o value guid test/vms/vm-1@snap-2":                   "1234567890\n",
			},
			outputErr: map[string]error{"send -nP -i test/vms/vm-1#atlas-backup-base test/vms/vm-1@snap-2": errors.New("send estimate failed")},
		}
		store.runner = runner
		if _, err := store.stageSnapshot(t.Context(), "vm-1", "snap-2", "missing-kernel", vm.ImageFormatZFSStream, "atlas-backup-base"); err == nil {
			t.Fatal("stage succeeded despite estimate failure")
		}
		if got := runner.destroyedTargets(); !slices.Equal(got, []string{"test/vms/vm-1@snap-2"}) {
			t.Fatalf("destroyed = %v, want only snapshot", got)
		}
	})
}

func TestDeleteZFSStreamStagedSnapshotBookmarkRetention(t *testing.T) {
	now := time.Now().UTC()
	cases := []struct {
		name          string
		metadata      stagedSnapshotMetadata
		wantDestroyed []string
	}{
		{
			name: "completed full retains bookmark",
			metadata: stagedSnapshotMetadata{
				ID: "snap-full-ok", SourceVirtualMachineID: "vm-1", Format: vm.ImageFormatZFSStream,
				Bookmark: "atlas-backup-snap-full-ok", SnapshotGUID: "12345",
				SourceSnapshot: "test/vms/vm-1@snap-full-ok", RootfsSizeBytes: 1024, StreamSizeBytes: 512,
				KernelSizeBytes: 256, CreatedAt: now, LastActivityAt: now, UploadState: UploadStateCompleted,
			},
			wantDestroyed: []string{"test/vms/vm-1@snap-full-ok"},
		},
		{
			name: "failed full removes unverified bookmark",
			metadata: stagedSnapshotMetadata{
				ID: "snap-full-fail", SourceVirtualMachineID: "vm-1", Format: vm.ImageFormatZFSStream,
				Bookmark: "atlas-backup-snap-full-fail", SnapshotGUID: "12345",
				SourceSnapshot: "test/vms/vm-1@snap-full-fail", RootfsSizeBytes: 1024, StreamSizeBytes: 512,
				KernelSizeBytes: 256, CreatedAt: now, LastActivityAt: now, UploadState: UploadStateFailed,
			},
			wantDestroyed: []string{"test/vms/vm-1@snap-full-fail", "test/vms/vm-1#atlas-backup-snap-full-fail"},
		},
		{
			name: "pending full removes unverified bookmark",
			metadata: stagedSnapshotMetadata{
				ID: "snap-full-pending", SourceVirtualMachineID: "vm-1", Format: vm.ImageFormatZFSStream,
				Bookmark: "atlas-backup-snap-full-pending", SnapshotGUID: "12345",
				SourceSnapshot: "test/vms/vm-1@snap-full-pending", RootfsSizeBytes: 1024, StreamSizeBytes: 512,
				KernelSizeBytes: 256, CreatedAt: now, LastActivityAt: now,
			},
			wantDestroyed: []string{"test/vms/vm-1@snap-full-pending", "test/vms/vm-1#atlas-backup-snap-full-pending"},
		},
		{
			name: "differential never touches base bookmark",
			metadata: stagedSnapshotMetadata{
				ID: "snap-diff", SourceVirtualMachineID: "vm-1", Format: vm.ImageFormatZFSStream,
				BaseBookmark: "atlas-backup-base", SnapshotGUID: "12345",
				SourceSnapshot: "test/vms/vm-1@snap-diff", RootfsSizeBytes: 1024, StreamSizeBytes: 256,
				KernelSizeBytes: 256, CreatedAt: now, LastActivityAt: now, UploadState: UploadStateFailed,
			},
			wantDestroyed: []string{"test/vms/vm-1@snap-diff"},
		},
	}

	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			store := NewStores(t.Context(), "test", filepath.Join(t.TempDir(), "images"), nil, telemetry.NewRegistry(nil)).Snapshots
			runner := &recordingZFSRunner{}
			store.runner = runner
			if err := store.saveStagedSnapshot(testCase.metadata); err != nil {
				t.Fatal(err)
			}
			if err := store.DeleteSnapshot(t.Context(), testCase.metadata.ID); err != nil {
				t.Fatal(err)
			}
			if got := runner.destroyedTargets(); !slices.Equal(got, testCase.wantDestroyed) {
				t.Fatalf("destroyed = %v, want %v", got, testCase.wantDestroyed)
			}
		})
	}
}

func TestLoadStagedSnapshotBackwardCompatibilityAndValidation(t *testing.T) {
	store := NewStores(t.Context(), "test", filepath.Join(t.TempDir(), "images"), nil, telemetry.NewRegistry(nil)).Snapshots
	now := time.Now().UTC()

	legacy := stagedSnapshotMetadata{
		ID:                     "legacy-raw",
		SourceVirtualMachineID: "vm-1",
		SourceSnapshot:         "test/vms/vm-1@legacy-raw",
		RootfsSizeBytes:        1024,
		KernelSizeBytes:        512,
		CreatedAt:              now,
		LastActivityAt:         now,
	}
	if err := store.saveStagedSnapshot(legacy); err != nil {
		t.Fatal(err)
	}
	loaded, found, err := store.loadStagedSnapshot("legacy-raw")
	if err != nil || !found || loaded.snapshot().Format != vm.ImageFormatRaw {
		t.Fatalf("legacy load = (%+v, %v, %v)", loaded, found, err)
	}

	invalidCases := []stagedSnapshotMetadata{
		{
			ID: "bad-stream-size", SourceVirtualMachineID: "vm-1", Format: vm.ImageFormatZFSStream,
			SnapshotGUID: "12345", SourceSnapshot: "test/vms/vm-1@bad-stream-size",
			RootfsSizeBytes: 1024, KernelSizeBytes: 512, CreatedAt: now, LastActivityAt: now,
		},
		{
			ID: "bad-guid", SourceVirtualMachineID: "vm-1", Format: vm.ImageFormatZFSStream,
			SnapshotGUID: "not-a-uint", SourceSnapshot: "test/vms/vm-1@bad-guid",
			RootfsSizeBytes: 1024, StreamSizeBytes: 512, KernelSizeBytes: 512, CreatedAt: now, LastActivityAt: now,
		},
		{
			ID: "bad-bookmark", SourceVirtualMachineID: "vm-1", Format: vm.ImageFormatZFSStream,
			Bookmark: "user-bm", SnapshotGUID: "12345", SourceSnapshot: "test/vms/vm-1@bad-bookmark",
			RootfsSizeBytes: 1024, StreamSizeBytes: 512, KernelSizeBytes: 512, CreatedAt: now, LastActivityAt: now,
		},
		{
			ID: "bad-base-bookmark", SourceVirtualMachineID: "vm-1", Format: vm.ImageFormatZFSStream,
			BaseBookmark: "user-bm", SnapshotGUID: "12345", SourceSnapshot: "test/vms/vm-1@bad-base-bookmark",
			RootfsSizeBytes: 1024, StreamSizeBytes: 512, KernelSizeBytes: 512, CreatedAt: now, LastActivityAt: now,
		},
	}
	for _, invalid := range invalidCases {
		if err := store.saveStagedSnapshot(invalid); err != nil {
			t.Fatal(err)
		}
		if _, _, err := store.loadStagedSnapshot(invalid.ID); !errors.Is(err, errInvalidStagedSnapshot) {
			t.Fatalf("loadStagedSnapshot(%s) error = %v, want errInvalidStagedSnapshot", invalid.ID, err)
		}
	}
}

func TestPruneStagedSnapshotsRecoversCrashedStreamStaging(t *testing.T) {
	now := time.Now().UTC()

	t.Run("crash after differential snapshot creation destroys snapshot and keeps base bookmark", func(t *testing.T) {
		imagesDir := filepath.Join(t.TempDir(), "images")
		beforeCrash := NewStores(t.Context(), "test", imagesDir, nil, telemetry.NewRegistry(nil)).Snapshots
		if err := beforeCrash.saveStagedIntent(stagingIntent{
			ID:                     "snap-crash-diff",
			SourceVirtualMachineID: "vm-1",
			SourceSnapshot:         "test/vms/vm-1@snap-crash-diff",
			CreatedAt:              now,
		}); err != nil {
			t.Fatal(err)
		}

		afterRestart := NewStores(t.Context(), "test", imagesDir, nil, telemetry.NewRegistry(nil)).Snapshots
		runner := &recordingZFSRunner{}
		afterRestart.runner = runner
		if err := afterRestart.PruneStagedSnapshots(t.Context(), now, 48*time.Hour); err != nil {
			t.Fatal(err)
		}
		if got := runner.destroyedTargets(); !slices.Equal(got, []string{"test/vms/vm-1@snap-crash-diff"}) {
			t.Fatalf("destroyed = %v, want only crashed snapshot", got)
		}
		if _, err := os.Stat(afterRestart.snapshotDirectory("snap-crash-diff")); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("crashed staging directory remains: %v", err)
		}
	})

	t.Run("crash after full bookmark creation destroys snapshot and unverified bookmark", func(t *testing.T) {
		imagesDir := filepath.Join(t.TempDir(), "images")
		beforeCrash := NewStores(t.Context(), "test", imagesDir, nil, telemetry.NewRegistry(nil)).Snapshots
		if err := beforeCrash.saveStagedIntent(stagingIntent{
			ID:                     "snap-crash-full",
			SourceVirtualMachineID: "vm-1",
			SourceSnapshot:         "test/vms/vm-1@snap-crash-full",
			Bookmark:               "atlas-backup-snap-crash-full",
			CreatedAt:              now,
		}); err != nil {
			t.Fatal(err)
		}

		afterRestart := NewStores(t.Context(), "test", imagesDir, nil, telemetry.NewRegistry(nil)).Snapshots
		runner := &recordingZFSRunner{}
		afterRestart.runner = runner
		if err := afterRestart.PruneStagedSnapshots(t.Context(), now, 48*time.Hour); err != nil {
			t.Fatal(err)
		}
		want := []string{"test/vms/vm-1@snap-crash-full", "test/vms/vm-1#atlas-backup-snap-crash-full"}
		if got := runner.destroyedTargets(); !slices.Equal(got, want) {
			t.Fatalf("destroyed = %v, want %v", got, want)
		}
		if _, err := os.Stat(afterRestart.snapshotDirectory("snap-crash-full")); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("crashed staging directory remains: %v", err)
		}
	})

	t.Run("completed full with leftover intent preserves verified bookmark", func(t *testing.T) {
		imagesDir := filepath.Join(t.TempDir(), "images")
		store := NewStores(t.Context(), "test", imagesDir, nil, telemetry.NewRegistry(nil)).Snapshots
		runner := &recordingZFSRunner{}
		store.runner = runner
		if err := store.saveStagedIntent(stagingIntent{
			ID:                     "snap-verified",
			SourceVirtualMachineID: "vm-1",
			SourceSnapshot:         "test/vms/vm-1@snap-verified",
			Bookmark:               "atlas-backup-snap-verified",
			CreatedAt:              now.Add(-49 * time.Hour),
		}); err != nil {
			t.Fatal(err)
		}
		if err := store.saveStagedSnapshot(stagedSnapshotMetadata{
			ID: "snap-verified", SourceVirtualMachineID: "vm-1", Format: vm.ImageFormatZFSStream,
			Bookmark: "atlas-backup-snap-verified", SnapshotGUID: "12345",
			SourceSnapshot: "test/vms/vm-1@snap-verified", RootfsSizeBytes: 1024, StreamSizeBytes: 512,
			KernelSizeBytes: 256, CreatedAt: now.Add(-49 * time.Hour), LastActivityAt: now.Add(-49 * time.Hour),
			UploadState: UploadStateCompleted,
		}); err != nil {
			t.Fatal(err)
		}
		if err := store.PruneStagedSnapshots(t.Context(), now, 48*time.Hour); err != nil {
			t.Fatal(err)
		}
		if got := runner.destroyedTargets(); !slices.Equal(got, []string{"test/vms/vm-1@snap-verified"}) {
			t.Fatalf("destroyed = %v, want only snapshot (verified bookmark preserved)", got)
		}
	})
}

func TestSnapshotCleanupRestrictsTargets(t *testing.T) {
	now := time.Now().UTC()

	t.Run("tampered dataset source snapshot and mismatched bookmark never trigger destroy or wipe", func(t *testing.T) {
		cases := []struct {
			name     string
			metadata stagedSnapshotMetadata
		}{
			{
				name: "source snapshot names vm dataset",
				metadata: stagedSnapshotMetadata{
					ID: "snap-1", SourceVirtualMachineID: "vm-1", Format: vm.ImageFormatZFSStream,
					Bookmark: "atlas-backup-snap-1", SnapshotGUID: "12345",
					SourceSnapshot: "test/vms/vm-1", RootfsSizeBytes: 1024, StreamSizeBytes: 512,
					KernelSizeBytes: 256, CreatedAt: now.Add(-49 * time.Hour), LastActivityAt: now.Add(-49 * time.Hour),
				},
			},
			{
				name: "full carries unrelated owned bookmark",
				metadata: stagedSnapshotMetadata{
					ID: "snap-2", SourceVirtualMachineID: "vm-1", Format: vm.ImageFormatZFSStream,
					Bookmark: "atlas-backup-prior", SnapshotGUID: "12345",
					SourceSnapshot: "test/vms/vm-1@snap-2", RootfsSizeBytes: 1024, StreamSizeBytes: 512,
					KernelSizeBytes: 256, CreatedAt: now.Add(-49 * time.Hour), LastActivityAt: now.Add(-49 * time.Hour),
				},
			},
			{
				name: "differential carries bookmark",
				metadata: stagedSnapshotMetadata{
					ID: "snap-3", SourceVirtualMachineID: "vm-1", Format: vm.ImageFormatZFSStream,
					BaseBookmark: "atlas-backup-base", Bookmark: "atlas-backup-snap-3", SnapshotGUID: "12345",
					SourceSnapshot: "test/vms/vm-1@snap-3", RootfsSizeBytes: 1024, StreamSizeBytes: 512,
					KernelSizeBytes: 256, CreatedAt: now.Add(-49 * time.Hour), LastActivityAt: now.Add(-49 * time.Hour),
				},
			},
		}

		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				store := NewStores(t.Context(), "test", filepath.Join(t.TempDir(), "images"), nil, telemetry.NewRegistry(nil)).Snapshots
				runner := &recordingZFSRunner{
					outputErr: map[string]error{
						"get -Hp -o value origin test/staging/" + tc.metadata.ID: errors.New("dataset does not exist"),
					},
				}
				store.runner = runner
				if err := store.saveStagedSnapshot(tc.metadata); err != nil {
					t.Fatal(err)
				}

				if err := store.DeleteSnapshot(t.Context(), tc.metadata.ID); !errors.Is(err, errInvalidStagedSnapshot) {
					t.Fatalf("DeleteSnapshot error = %v, want errInvalidStagedSnapshot", err)
				}
				if err := store.PruneStagedSnapshots(t.Context(), now, 48*time.Hour); !errors.Is(err, errInvalidStagedSnapshot) {
					t.Fatalf("PruneStagedSnapshots error = %v, want errInvalidStagedSnapshot", err)
				}
				if got := runner.destroyedTargets(); len(got) != 0 {
					t.Fatalf("unexpected destroys: %v", got)
				}
				if _, err := os.Stat(filepath.Join(store.snapshotDirectory(tc.metadata.ID), "metadata.json")); err != nil {
					t.Fatalf("malformed stream metadata was erased: %v", err)
				}
			})
		}
	})

	t.Run("mismatched intent bookmark never triggers destroy", func(t *testing.T) {
		store := NewStores(t.Context(), "test", filepath.Join(t.TempDir(), "images"), nil, telemetry.NewRegistry(nil)).Snapshots
		runner := &recordingZFSRunner{}
		store.runner = runner
		if err := store.saveStagedIntent(stagingIntent{
			ID:                     "snap-intent",
			SourceVirtualMachineID: "vm-1",
			SourceSnapshot:         "test/vms/vm-1@snap-intent",
			Bookmark:               "atlas-backup-other",
			CreatedAt:              now,
		}); err != nil {
			t.Fatal(err)
		}
		if err := store.DeleteSnapshot(t.Context(), "snap-intent"); !errors.Is(err, errInvalidStagedSnapshot) {
			t.Fatalf("DeleteSnapshot error = %v, want errInvalidStagedSnapshot", err)
		}
		if err := store.PruneStagedSnapshots(t.Context(), now, 48*time.Hour); !errors.Is(err, errInvalidStagedSnapshot) {
			t.Fatalf("PruneStagedSnapshots error = %v, want errInvalidStagedSnapshot", err)
		}
		if got := runner.destroyedTargets(); len(got) != 0 {
			t.Fatalf("unexpected destroys: %v", got)
		}
	})

	t.Run("snapshot destroy never passes recursive flag", func(t *testing.T) {
		store := NewStores(t.Context(), "test", filepath.Join(t.TempDir(), "images"), nil, telemetry.NewRegistry(nil)).Snapshots
		runner := &recordingZFSRunner{}
		store.runner = runner
		if err := store.saveStagedSnapshot(stagedSnapshotMetadata{
			ID: "snap-nonrec", SourceVirtualMachineID: "vm-1", Format: vm.ImageFormatZFSStream,
			Bookmark: "atlas-backup-snap-nonrec", SnapshotGUID: "12345",
			SourceSnapshot: "test/vms/vm-1@snap-nonrec", RootfsSizeBytes: 1024, StreamSizeBytes: 512,
			KernelSizeBytes: 256, CreatedAt: now, LastActivityAt: now, UploadState: UploadStateCompleted,
		}); err != nil {
			t.Fatal(err)
		}
		if err := store.DeleteSnapshot(t.Context(), "snap-nonrec"); err != nil {
			t.Fatal(err)
		}
		for _, call := range runner.calls {
			if strings.HasPrefix(call.key(), "destroy -r ") {
				t.Fatalf("recursive destroy used for snapshot: %q", call.key())
			}
		}
	})
}

func TestStageZFSStreamRollbackPreservesRecoveryIntent(t *testing.T) {
	now := time.Now().UTC()

	t.Run("busy snapshot rollback preserves intent and recovers after restart", func(t *testing.T) {
		imagesDir := filepath.Join(t.TempDir(), "images")
		volsizeErr := errors.New("volsize read failed")
		busyErr := errors.New("snapshot is busy")

		before := NewStores(t.Context(), "test", imagesDir, nil, telemetry.NewRegistry(nil)).Snapshots
		before.runner = &recordingZFSRunner{
			outputErr: map[string]error{"get -Hp -o value volsize test/vms/vm-1": volsizeErr},
			runErr:    map[string]error{"destroy test/vms/vm-1@snap-busy": busyErr},
		}
		_, err := before.stageSnapshot(t.Context(), "vm-1", "snap-busy", "abc", vm.ImageFormatZFSStream, "")
		if !errors.Is(err, volsizeErr) || !errors.Is(err, busyErr) {
			t.Fatalf("stage error = %v, want both volsizeErr and busyErr", err)
		}
		if _, statErr := os.Stat(before.intentFile("snap-busy")); statErr != nil {
			t.Fatalf("intent.json was removed despite failed rollback: %v", statErr)
		}

		after := NewStores(t.Context(), "test", imagesDir, nil, telemetry.NewRegistry(nil)).Snapshots
		afterRunner := &recordingZFSRunner{}
		after.runner = afterRunner
		if err := after.PruneStagedSnapshots(t.Context(), now, 48*time.Hour); err != nil {
			t.Fatal(err)
		}
		if got := afterRunner.destroyedTargets(); !slices.Equal(got, []string{"test/vms/vm-1@snap-busy"}) {
			t.Fatalf("after restart destroyed = %v, want only snapshot (bookmark already rolled back)", got)
		}
	})

	t.Run("busy bookmark rollback preserves intent and recovers after restart", func(t *testing.T) {
		imagesDir := filepath.Join(t.TempDir(), "images")
		volsizeErr := errors.New("volsize read failed")
		busyErr := errors.New("bookmark is busy")

		before := NewStores(t.Context(), "test", imagesDir, nil, telemetry.NewRegistry(nil)).Snapshots
		before.runner = &recordingZFSRunner{
			outputErr: map[string]error{"get -Hp -o value volsize test/vms/vm-1": volsizeErr},
			runErr:    map[string]error{"destroy test/vms/vm-1#atlas-backup-snap-bmbusy": busyErr},
		}
		_, err := before.stageSnapshot(t.Context(), "vm-1", "snap-bmbusy", "abc", vm.ImageFormatZFSStream, "")
		if !errors.Is(err, volsizeErr) || !errors.Is(err, busyErr) {
			t.Fatalf("stage error = %v, want both volsizeErr and busyErr", err)
		}
		if _, statErr := os.Stat(before.intentFile("snap-bmbusy")); statErr != nil {
			t.Fatalf("intent.json was removed despite failed bookmark rollback: %v", statErr)
		}

		after := NewStores(t.Context(), "test", imagesDir, nil, telemetry.NewRegistry(nil)).Snapshots
		afterRunner := &recordingZFSRunner{}
		after.runner = afterRunner
		if err := after.PruneStagedSnapshots(t.Context(), now, 48*time.Hour); err != nil {
			t.Fatal(err)
		}
		want := []string{"test/vms/vm-1@snap-bmbusy", "test/vms/vm-1#atlas-backup-snap-bmbusy"}
		if got := afterRunner.destroyedTargets(); !slices.Equal(got, want) {
			t.Fatalf("after restart destroyed = %v, want %v", got, want)
		}
	})

	t.Run("create collision never destroys pre-existing resources", func(t *testing.T) {
		imagesDir := filepath.Join(t.TempDir(), "images")
		store := NewStores(t.Context(), "test", imagesDir, nil, telemetry.NewRegistry(nil)).Snapshots
		runner := &recordingZFSRunner{
			runErr: map[string]error{
				"snapshot test/vms/vm-1@snap-exists": errors.New("cannot create snapshot 'test/vms/vm-1@snap-exists': dataset already exists"),
			},
		}
		store.runner = runner
		if _, err := store.stageSnapshot(t.Context(), "vm-1", "snap-exists", "abc", vm.ImageFormatZFSStream, ""); err == nil {
			t.Fatal("expected collision error")
		}
		if got := runner.destroyedTargets(); len(got) != 0 {
			t.Fatalf("collision triggered destroy: %v", got)
		}
		if _, statErr := os.Stat(store.intentFile("snap-exists")); !errors.Is(statErr, os.ErrNotExist) {
			t.Fatalf("intent.json left after snapshot collision: %v", statErr)
		}
	})

	t.Run("bookmark collision with busy snapshot rollback preserves pre-existing bookmark", func(t *testing.T) {
		imagesDir := filepath.Join(t.TempDir(), "images")
		before := NewStores(t.Context(), "test", imagesDir, nil, telemetry.NewRegistry(nil)).Snapshots
		before.runner = &recordingZFSRunner{
			runErr: map[string]error{
				"bookmark test/vms/vm-1@snap-bmcol test/vms/vm-1#atlas-backup-snap-bmcol": errors.New("cannot create bookmark: bookmark already exists"),
				"destroy test/vms/vm-1@snap-bmcol":                                        errors.New("snapshot busy"),
			},
		}
		if _, err := before.stageSnapshot(t.Context(), "vm-1", "snap-bmcol", "abc", vm.ImageFormatZFSStream, ""); err == nil {
			t.Fatal("expected bookmark collision error")
		}
		after := NewStores(t.Context(), "test", imagesDir, nil, telemetry.NewRegistry(nil)).Snapshots
		afterRunner := &recordingZFSRunner{}
		after.runner = afterRunner
		if err := after.PruneStagedSnapshots(t.Context(), now, 48*time.Hour); err != nil {
			t.Fatal(err)
		}
		if got := afterRunner.destroyedTargets(); !slices.Equal(got, []string{"test/vms/vm-1@snap-bmcol"}) {
			t.Fatalf("destroyed = %v, want only snapshot (pre-existing bookmark preserved)", got)
		}
	})

	t.Run("uncertain cancellation after create still cleans up snapshot", func(t *testing.T) {
		store := NewStores(t.Context(), "test", filepath.Join(t.TempDir(), "images"), nil, telemetry.NewRegistry(nil)).Snapshots
		runner := &recordingZFSRunner{
			runErr: map[string]error{
				"snapshot test/vms/vm-1@snap-cancel": context.Canceled,
			},
		}
		store.runner = runner
		_, err := store.stageSnapshot(t.Context(), "vm-1", "snap-cancel", "abc", vm.ImageFormatZFSStream, "")
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("err = %v, want context.Canceled", err)
		}
		if got := runner.destroyedTargets(); !slices.Equal(got, []string{"test/vms/vm-1@snap-cancel"}) {
			t.Fatalf("destroyed = %v, want uncertain snapshot cleaned up", got)
		}
	})
}

func TestCorruptMetadataWithoutStagingCloneKeepsBookmarkIneligible(t *testing.T) {
	store := NewStores(t.Context(), "test", filepath.Join(t.TempDir(), "images"), nil, telemetry.NewRegistry(nil)).Snapshots
	runner := &recordingZFSRunner{
		outputs: map[string]string{
			"list -Hp -r -d 1 -t bookmark -o name,createtxg test/vms/vm-1":         "test/vms/vm-1#atlas-backup-old\t10\ntest/vms/vm-1#atlas-backup-snap-corrupt\t20\n",
			"list -Hp -o name test/vms/vm-1":                                       "test/vms/vm-1\n",
			"list -Hp -t bookmark -o name test/vms/vm-1#atlas-backup-snap-corrupt": "test/vms/vm-1#atlas-backup-snap-corrupt\n",
		},
		outputErr: map[string]error{
			"get -Hp -o value origin test/staging/snap-corrupt": errors.New("dataset does not exist"),
		},
	}
	store.runner = runner

	dir := store.snapshotDirectory("snap-corrupt")
	if err := os.MkdirAll(dir, 0o750); err != nil {
		t.Fatal(err)
	}
	metadataPath := filepath.Join(dir, "metadata.json")
	if err := os.WriteFile(metadataPath, []byte("{truncated"), 0o640); err != nil {
		t.Fatal(err)
	}

	if err := store.DeleteSnapshot(t.Context(), "snap-corrupt"); !errors.Is(err, errInvalidStagedSnapshot) {
		t.Fatalf("DeleteSnapshot error = %v, want errInvalidStagedSnapshot", err)
	}
	if err := store.PruneStagedSnapshots(t.Context(), time.Now().UTC(), 48*time.Hour); !errors.Is(err, errInvalidStagedSnapshot) {
		t.Fatalf("PruneStagedSnapshots error = %v, want errInvalidStagedSnapshot", err)
	}
	if _, err := os.Stat(metadataPath); err != nil {
		t.Fatalf("corrupt metadata.json was deleted without a raw staging clone: %v", err)
	}

	if err := store.PruneBackupBookmarks(t.Context(), "vm-1", "atlas-backup-snap-corrupt"); !errors.Is(err, ErrInUse) {
		t.Fatalf("PruneBackupBookmarks error = %v, want ErrInUse", err)
	}
	if err := store.verifyBaseBookmark(t.Context(), "vm-1", "atlas-backup-snap-corrupt"); !errors.Is(err, ErrInUse) {
		t.Fatalf("verifyBaseBookmark error = %v, want ErrInUse", err)
	}
	if got := runner.destroyedTargets(); len(got) != 0 {
		t.Fatalf("unexpected destroys: %v", got)
	}
}

func TestPruneStagedSnapshotsContinuesPastCorruptRecord(t *testing.T) {
	now := time.Now().UTC()
	store := NewStores(t.Context(), "test", filepath.Join(t.TempDir(), "images"), nil, telemetry.NewRegistry(nil)).Snapshots
	runner := &recordingZFSRunner{
		outputErr: map[string]error{
			"get -Hp -o value origin test/staging/aaa-corrupt": errors.New("dataset does not exist"),
		},
	}
	store.runner = runner

	corruptDir := store.snapshotDirectory("aaa-corrupt")
	if err := os.MkdirAll(corruptDir, 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(corruptDir, "metadata.json"), []byte("{corrupt"), 0o640); err != nil {
		t.Fatal(err)
	}

	idle := stagedSnapshotMetadata{
		ID:                     "zzz-idle",
		SourceVirtualMachineID: "vm-1",
		Format:                 vm.ImageFormatZFSStream,
		Bookmark:               "atlas-backup-zzz-idle",
		SnapshotGUID:           "12345",
		SourceSnapshot:         "test/vms/vm-1@zzz-idle",
		RootfsSizeBytes:        1024,
		StreamSizeBytes:        512,
		KernelSizeBytes:        256,
		CreatedAt:              now.Add(-72 * time.Hour),
		LastActivityAt:         now.Add(-72 * time.Hour),
		UploadState:            UploadStateCompleted,
	}
	if err := store.saveStagedSnapshot(idle); err != nil {
		t.Fatal(err)
	}

	err := store.PruneStagedSnapshots(t.Context(), now, 48*time.Hour)
	if !errors.Is(err, errInvalidStagedSnapshot) {
		t.Fatalf("PruneStagedSnapshots error = %v, want errInvalidStagedSnapshot", err)
	}
	if _, statErr := os.Stat(store.snapshotDirectory("zzz-idle")); !errors.Is(statErr, os.ErrNotExist) {
		t.Fatalf("idle sibling snapshot was blocked by corrupt record: %v", statErr)
	}
	if got := runner.destroyedTargets(); !slices.Equal(got, []string{"test/vms/vm-1@zzz-idle"}) {
		t.Fatalf("destroyed = %v, want [test/vms/vm-1@zzz-idle]", got)
	}
}
