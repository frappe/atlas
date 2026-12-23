package storage

import (
	"context"
	"errors"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/frappe/atlas/metal/internal/telemetry"
	"github.com/frappe/atlas/metal/internal/vm"
)

type zfsCall struct {
	kind string
	args []string
}

func (call zfsCall) key() string {
	return strings.Join(call.args, " ")
}

type recordingZFSRunner struct {
	calls     []zfsCall
	runErr    map[string]error
	outputs   map[string]string
	outputErr map[string]error
}

func (runner *recordingZFSRunner) Run(_ context.Context, _ string, args ...string) error {
	call := zfsCall{kind: "run", args: slices.Clone(args)}
	runner.calls = append(runner.calls, call)
	return runner.runErr[call.key()]
}

func (runner *recordingZFSRunner) Output(_ context.Context, _ string, args ...string) (string, error) {
	call := zfsCall{kind: "output", args: slices.Clone(args)}
	runner.calls = append(runner.calls, call)
	key := call.key()
	return runner.outputs[key], runner.outputErr[key]
}

func (runner *recordingZFSRunner) destroyedTargets() []string {
	var targets []string
	for _, call := range runner.calls {
		if call.kind == "run" && len(call.args) >= 2 && call.args[0] == "destroy" {
			targets = append(targets, call.args[len(call.args)-1])
		}
	}
	return targets
}

func TestValidBackupBookmarkAndNameGeneration(t *testing.T) {
	valid := []string{
		"atlas-backup-a",
		"atlas-backup-01950000-0000-7000-8000-000000000001",
		"atlas-backup-AZ_09-",
		"atlas-backup-" + strings.Repeat("a", 64),
	}
	for _, name := range valid {
		if !ValidBackupBookmark(name) {
			t.Fatalf("ValidBackupBookmark(%q) = false, want true", name)
		}
	}

	invalid := []string{
		"",
		"atlas-backup-",
		"atlas-backup-" + strings.Repeat("a", 65),
		"other-prefix-123",
		"atlas-backup-bad.dot",
		"atlas-backup-bad/slash",
		"atlas-backup-bad@snap",
		"atlas-backup-bad#bm",
		"atlas-backup-with space",
	}
	for _, name := range invalid {
		if ValidBackupBookmark(name) {
			t.Fatalf("ValidBackupBookmark(%q) = true, want false", name)
		}
	}

	got, err := backupBookmarkName("snap-1")
	if err != nil || got != "atlas-backup-snap-1" {
		t.Fatalf("backupBookmarkName(snap-1) = %q, %v", got, err)
	}
	if _, err := backupBookmarkName(""); !errors.Is(err, ErrInvalidSnapshot) {
		t.Fatalf("empty snapshot ID error = %v, want ErrInvalidSnapshot", err)
	}
	if _, err := backupBookmarkName("bad.id"); !errors.Is(err, ErrInvalidSnapshot) {
		t.Fatalf("invalid snapshot ID error = %v, want ErrInvalidSnapshot", err)
	}
}

func TestValidateSnapshotFormat(t *testing.T) {
	cases := []struct {
		name         string
		format       string
		baseBookmark string
		want         string
		wantInvalid  bool
	}{
		{name: "empty defaults to raw", format: "", want: vm.ImageFormatRaw},
		{name: "explicit raw", format: vm.ImageFormatRaw, want: vm.ImageFormatRaw},
		{name: "raw rejects base bookmark", format: vm.ImageFormatRaw, baseBookmark: "atlas-backup-base", wantInvalid: true},
		{name: "empty format rejects base bookmark", format: "", baseBookmark: "atlas-backup-base", wantInvalid: true},
		{name: "full zfs stream", format: vm.ImageFormatZFSStream, want: vm.ImageFormatZFSStream},
		{name: "diff zfs stream", format: vm.ImageFormatZFSStream, baseBookmark: "atlas-backup-base", wantInvalid: false, want: vm.ImageFormatZFSStream},
		{name: "diff zfs stream rejects invalid base", format: vm.ImageFormatZFSStream, baseBookmark: "user-bookmark", wantInvalid: true},
		{name: "unsupported format", format: "qcow2", wantInvalid: true},
	}

	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			got, err := validateSnapshotFormat(testCase.format, testCase.baseBookmark)
			if testCase.wantInvalid {
				if !errors.Is(err, ErrInvalidSnapshot) {
					t.Fatalf("err = %v, want ErrInvalidSnapshot", err)
				}
				return
			}
			if err != nil || got != testCase.want {
				t.Fatalf("got (%q, %v), want (%q, nil)", got, err, testCase.want)
			}
		})
	}
}

func TestBackupSendArguments(t *testing.T) {
	pool := &ZFSPool{name: "tank"}

	fullTransfer, err := backupSendArguments(pool, "vm-1", "snap-1", "", false)
	if err != nil {
		t.Fatal(err)
	}
	if want := []string{"send", "tank/vms/vm-1@snap-1"}; !slices.Equal(fullTransfer, want) {
		t.Fatalf("full transfer = %v, want %v", fullTransfer, want)
	}

	fullEstimate, err := backupSendArguments(pool, "vm-1", "snap-1", "", true)
	if err != nil {
		t.Fatal(err)
	}
	if want := []string{"send", "-nP", "tank/vms/vm-1@snap-1"}; !slices.Equal(fullEstimate, want) {
		t.Fatalf("full estimate = %v, want %v", fullEstimate, want)
	}

	diffTransfer, err := backupSendArguments(pool, "vm-1", "snap-2", "atlas-backup-base", false)
	if err != nil {
		t.Fatal(err)
	}
	if want := []string{"send", "-i", "tank/vms/vm-1#atlas-backup-base", "tank/vms/vm-1@snap-2"}; !slices.Equal(diffTransfer, want) {
		t.Fatalf("diff transfer = %v, want %v", diffTransfer, want)
	}

	diffEstimate, err := backupSendArguments(pool, "vm-1", "snap-2", "atlas-backup-base", true)
	if err != nil {
		t.Fatal(err)
	}
	if want := []string{"send", "-nP", "-i", "tank/vms/vm-1#atlas-backup-base", "tank/vms/vm-1@snap-2"}; !slices.Equal(diffEstimate, want) {
		t.Fatalf("diff estimate = %v, want %v", diffEstimate, want)
	}

	for _, args := range [][]string{fullTransfer, fullEstimate, diffTransfer, diffEstimate} {
		if slices.Contains(args, "--compressed") {
			t.Fatalf("unexpected --compressed flag in %v", args)
		}
	}
	if !slices.Equal(append([]string{"send"}, diffEstimate[2:]...), diffTransfer) {
		t.Fatalf("estimate and transfer flags diverged: %v vs %v", diffEstimate, diffTransfer)
	}

	invalidCases := []struct {
		vmID         string
		snapshotID   string
		baseBookmark string
	}{
		{vmID: "", snapshotID: "snap-1"},
		{vmID: "../vm-1", snapshotID: "snap-1"},
		{vmID: "vm-1", snapshotID: ""},
		{vmID: "vm-1", snapshotID: "snap@bad"},
		{vmID: "vm-1", snapshotID: "snap-1", baseBookmark: "not-owned"},
	}
	for _, invalid := range invalidCases {
		if _, err := backupSendArguments(pool, invalid.vmID, invalid.snapshotID, invalid.baseBookmark, false); !errors.Is(err, ErrInvalidSnapshot) {
			t.Fatalf("args(%+v) error = %v, want ErrInvalidSnapshot", invalid, err)
		}
	}
}

func TestPruneBackupBookmarksDeletesOnlyOlderOwnedAndUnheldBookmarks(t *testing.T) {
	store := NewStores(t.Context(), "test", filepath.Join(t.TempDir(), "images"), nil, telemetry.NewRegistry(nil)).Snapshots
	listKey := "list -Hp -r -d 1 -t bookmark -o name,createtxg test/vms/vm-1"
	runner := &recordingZFSRunner{
		outputs: map[string]string{
			listKey: strings.Join([]string{
				"test/vms/vm-1#user-bookmark\t50",
				"test/vms/vm-1#atlas-backup-older-1\t100",
				"test/vms/vm-1#atlas-backup-held\t150",
				"test/vms/vm-1#atlas-backup-keep\t200",
				"test/vms/vm-1#atlas-backup-newer\t250",
			}, "\n") + "\n",
		},
	}
	store.runner = runner
	store.holdBackupBookmark("test/vms/vm-1#atlas-backup-held")

	if err := store.PruneBackupBookmarks(t.Context(), "vm-1", "atlas-backup-keep"); err != nil {
		t.Fatal(err)
	}
	if got := runner.destroyedTargets(); !slices.Equal(got, []string{"test/vms/vm-1#atlas-backup-older-1"}) {
		t.Fatalf("destroyed = %v, want only atlas-backup-older-1", got)
	}
	for _, call := range runner.calls {
		if call.kind == "run" && call.args[0] == "destroy" {
			if want := []string{"destroy", "test/vms/vm-1#atlas-backup-older-1"}; !slices.Equal(call.args, want) {
				t.Fatalf("bookmark destroy args = %v, want %v", call.args, want)
			}
		}
	}

	store.releaseBackupBookmark("test/vms/vm-1#atlas-backup-held")
	runner.calls = nil
	if err := store.PruneBackupBookmarks(t.Context(), "vm-1", "atlas-backup-keep"); err != nil {
		t.Fatal(err)
	}
	if want := []string{"test/vms/vm-1#atlas-backup-older-1", "test/vms/vm-1#atlas-backup-held"}; !slices.Equal(runner.destroyedTargets(), want) {
		t.Fatalf("destroyed after release = %v, want %v", runner.destroyedTargets(), want)
	}
}
