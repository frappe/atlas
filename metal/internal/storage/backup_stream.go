package storage

import (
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

// isMissingZFSError reports whether ZFS failed because the target does not exist.
func isMissingZFSError(err error) bool {
	if err == nil {
		return false
	}
	message := strings.ToLower(err.Error())
	return strings.Contains(message, "does not exist") || strings.Contains(message, "could not find")
}
