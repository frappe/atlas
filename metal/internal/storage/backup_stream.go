package storage

import (
	"context"
	"fmt"
	"regexp"
	"strings"

	"github.com/frappe/atlas/metal/internal/vm"
)

const backupBookmarkPrefix = "atlas-backup-"

var backupBookmarkPattern = regexp.MustCompile(`^atlas-backup-[A-Za-z0-9_-]{1,64}$`)

// ValidBackupBookmark reports whether name is an Atlas-owned backup bookmark.
func ValidBackupBookmark(name string) bool {
	return backupBookmarkPattern.MatchString(name)
}

// backupBookmarkName builds and validates the bookmark name for one snapshot.
func backupBookmarkName(snapshotID string) (string, error) {
	name := backupBookmarkPrefix + snapshotID
	if !ValidBackupBookmark(name) {
		return "", fmt.Errorf("%w: invalid backup bookmark %q", ErrInvalidSnapshot, name)
	}
	return name, nil
}

// validateSnapshotFormat normalizes format and checks base bookmark compatibility.
func validateSnapshotFormat(format, baseBookmark string) (string, error) {
	normalized := vm.NormalizedImageFormat(format)
	switch normalized {
	case vm.ImageFormatRaw:
		if baseBookmark != "" {
			return "", fmt.Errorf("%w: base bookmark is only supported for %s format", ErrInvalidSnapshot, vm.ImageFormatZFSStream)
		}
		return vm.ImageFormatRaw, nil
	case vm.ImageFormatZFSStream:
		if baseBookmark != "" && !ValidBackupBookmark(baseBookmark) {
			return "", fmt.Errorf("%w: invalid base bookmark %q", ErrInvalidSnapshot, baseBookmark)
		}
		return vm.ImageFormatZFSStream, nil
	default:
		return "", fmt.Errorf("%w: unsupported snapshot format %q", ErrInvalidSnapshot, format)
	}
}

// backupSendArguments builds matching zfs send arguments for estimation and
// streaming transfer. Both omit --compressed so the host controls compression.
func backupSendArguments(pool *ZFSPool, virtualMachineID, snapshotID, baseBookmark string, estimate bool) ([]string, error) {
	if !vm.ValidIdentifier(virtualMachineID) {
		return nil, fmt.Errorf("%w: invalid virtual machine identifier %q", ErrInvalidSnapshot, virtualMachineID)
	}
	if !vm.ValidIdentifier(snapshotID) || strings.ContainsAny(snapshotID, "@# \t\r\n") {
		return nil, fmt.Errorf("%w: invalid snapshot identifier %q", ErrInvalidSnapshot, snapshotID)
	}
	if baseBookmark != "" && !ValidBackupBookmark(baseBookmark) {
		return nil, fmt.Errorf("%w: invalid base bookmark %q", ErrInvalidSnapshot, baseBookmark)
	}

	arguments := []string{"send"}
	if estimate {
		arguments = append(arguments, "-nP")
	}
	if baseBookmark != "" {
		arguments = append(arguments, "-i", pool.bookmark(virtualMachineID, baseBookmark))
	}
	return append(arguments, pool.snapshot(virtualMachineID, snapshotID)), nil
}

// destroyBookmarkIfPresent destroys one bookmark and ignores an absent one.
func (store *SnapshotStore) destroyBookmarkIfPresent(ctx context.Context, fullBookmark string) error {
	err := store.runner.Run(ctx, "zfs", "destroy", fullBookmark)
	if err != nil && !isMissingZFSError(err) {
		return err
	}
	return nil
}

// isMissingZFSError reports whether ZFS failed because the target does not exist.
func isMissingZFSError(err error) bool {
	if err == nil {
		return false
	}
	message := strings.ToLower(err.Error())
	return strings.Contains(message, "does not exist") || strings.Contains(message, "could not find")
}
