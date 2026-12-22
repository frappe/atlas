package storage

import (
	"errors"
	"slices"
	"testing"
)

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
