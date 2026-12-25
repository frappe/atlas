package storage

import (
	"context"
	"errors"
	"fmt"
	"os"
	"regexp"
	"strconv"
	"strings"

	"github.com/frappe/atlas/metal/internal/vm"
)

const backupBookmarkPrefix = "atlas-backup-"

var backupBookmarkPattern = regexp.MustCompile(`^atlas-backup-[A-Za-z0-9_-]{1,64}$`)

type backupBookmarkEntry struct {
	name      string
	fullName  string
	createTXG uint64
}

// ValidBackupBookmark reports whether name is an Atlas-owned backup bookmark.
func ValidBackupBookmark(name string) bool {
	return backupBookmarkPattern.MatchString(name)
}

// PruneBackupBookmarks removes Atlas-owned backup bookmarks on a VM dataset
// that are strictly older than keepBookmark and not held by an active send.
func (store *SnapshotStore) PruneBackupBookmarks(ctx context.Context, virtualMachineID, keepBookmark string) error {
	if !vm.ValidIdentifier(virtualMachineID) {
		return fmt.Errorf("%w: invalid virtual machine identifier %q", ErrInvalidSnapshot, virtualMachineID)
	}
	if !ValidBackupBookmark(keepBookmark) {
		return fmt.Errorf("%w: invalid keep bookmark %q", ErrInvalidSnapshot, keepBookmark)
	}

	lock := store.bookmarkLock(virtualMachineID)
	lock.Lock()
	defer lock.Unlock()

	dataset := store.pool.virtualMachineDataset(virtualMachineID)
	output, err := store.runner.Output(
		ctx,
		"zfs",
		"list",
		"-Hp",
		"-r",
		"-d",
		"1",
		"-t",
		"bookmark",
		"-o",
		"name,createtxg",
		dataset,
	)
	if err != nil {
		if isMissingZFSError(err) {
			return nil
		}
		return fmt.Errorf("list backup bookmarks for %s: %w", virtualMachineID, err)
	}

	entries, err := parseOwnedBackupBookmarks(dataset, output)
	if err != nil {
		return err
	}

	keepTXG, keepFound := findBookmarkCreateTXG(entries, keepBookmark)
	if !keepFound {
		return nil
	}
	if err := store.ensureBookmarkEligible(keepBookmark); err != nil {
		return err
	}

	for _, entry := range entries {
		if entry.name == keepBookmark || entry.createTXG >= keepTXG {
			continue
		}
		if store.isBackupBookmarkHeld(entry.fullName) {
			continue
		}
		if err := store.destroyBookmarkIfPresent(ctx, entry.fullName); err != nil {
			return fmt.Errorf("remove backup bookmark %s: %w", entry.fullName, err)
		}
	}

	return nil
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

// isExistingZFSError reports whether ZFS failed because the target already exists.
func isExistingZFSError(err error) bool {
	if err == nil {
		return false
	}
	return strings.Contains(strings.ToLower(err.Error()), "already exists")
}

// ensureBookmarkEligible rejects a backup bookmark whose local staging record
// is still incomplete, pending, uploading, failed, or corrupt. Atlas remains
// the authority for final object storage availability once staging is cleaned up.
func (store *SnapshotStore) ensureBookmarkEligible(bookmark string) error {
	snapshotID, ok := strings.CutPrefix(bookmark, backupBookmarkPrefix)
	if !ok || !vm.ValidIdentifier(snapshotID) {
		return fmt.Errorf("%w: invalid backup bookmark %q", ErrInvalidSnapshot, bookmark)
	}
	metadata, found, err := store.loadStagedSnapshot(snapshotID)
	if errors.Is(err, errInvalidStagedSnapshot) {
		return fmt.Errorf("backup bookmark %s has invalid staging metadata: %w", bookmark, ErrInUse)
	}
	if err != nil {
		return err
	}
	if found {
		if metadata.UploadState != UploadStateCompleted {
			return fmt.Errorf("backup bookmark %s upload is not completed: %w", bookmark, ErrInUse)
		}
		return nil
	}
	_, statErr := os.Stat(store.intentFile(snapshotID))
	if statErr == nil {
		return fmt.Errorf("backup bookmark %s has incomplete staging intent: %w", bookmark, ErrInUse)
	}
	if !errors.Is(statErr, os.ErrNotExist) {
		return statErr
	}
	return nil
}

// parseOwnedBackupBookmarks extracts Atlas-owned bookmarks and their creation TXGs.
func parseOwnedBackupBookmarks(dataset, output string) ([]backupBookmarkEntry, error) {
	prefix := dataset + "#"
	var entries []backupBookmarkEntry

	for _, line := range strings.Split(strings.TrimSpace(output), "\n") {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		fields := strings.Fields(line)
		if len(fields) != 2 {
			return nil, fmt.Errorf("parse backup bookmark list: unexpected line %q", line)
		}
		if !strings.HasPrefix(fields[0], prefix) {
			continue
		}
		name := strings.TrimPrefix(fields[0], prefix)
		if !ValidBackupBookmark(name) {
			continue
		}
		createTXG, err := strconv.ParseUint(fields[1], 10, 64)
		if err != nil {
			return nil, fmt.Errorf("parse backup bookmark %s createtxg: %w", name, err)
		}
		entries = append(entries, backupBookmarkEntry{
			name:      name,
			fullName:  fields[0],
			createTXG: createTXG,
		})
	}

	return entries, nil
}

// findBookmarkCreateTXG returns the creation TXG of target when present.
func findBookmarkCreateTXG(entries []backupBookmarkEntry, target string) (uint64, bool) {
	for _, entry := range entries {
		if entry.name == target {
			return entry.createTXG, true
		}
	}
	return 0, false
}
