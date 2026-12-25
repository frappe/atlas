package vm

import (
	"context"
	"sync/atomic"
)

// Storage manages virtual machine disks.
type Storage interface {
	HasDisk(context.Context, string) (bool, error)
	DiskUsage(context.Context, string) (DiskUsage, error)
	ResizeDisk(context.Context, string, int) error
	Release(context.Context, string) error
	// EnsureImage imports an image that the host does not have yet.
	EnsureImage(context.Context, Image) error
}

// DiskUsage contains disk size and allocation values.
type DiskUsage struct {
	SizeMiB int `json:"size_mib"`
	UsedMiB int `json:"used_mib"`
}

// Snapshots stages and transfers virtual machine snapshots.
type Snapshots interface {
	EnsureKernel(ctx context.Context, kernelURL, kernelSHA256 string) error
	Stage(context.Context, SnapshotRequest) (StagedSnapshot, error)
	StageSleepMemory(context.Context, string, string) error
	StageSleepDisk(context.Context, SnapshotRequest, string) error
	DeleteSnapshot(context.Context, string) error
	UploadSleepMemory(context.Context, string, SleepArtifactTarget, *SleepUploadProgress) (SleepArtifact, error)
	UploadSleepDisk(context.Context, string, SleepArtifactTarget, *SleepUploadProgress) (SleepArtifact, error)
	DownloadSleepMemory(ctx context.Context, directory string, sources []string, artifact SleepArtifact) error
	RestoreSleepDisk(ctx context.Context, identifier string, sources []string, artifact SleepArtifact) error
}

// SleepUploadProgress counts artifact bytes read for compression and upload.
type SleepUploadProgress struct {
	UploadedBytes atomic.Int64
	TotalBytes    atomic.Int64
}

// SleepArtifact binds a remote object to its uncompressed content.
type SleepArtifact struct {
	SizeBytes       int64  `json:"size_bytes"`
	StoredSizeBytes int64  `json:"stored_size_bytes"`
	SHA256          string `json:"sha256"`
	// PartCount is how many signed parts hold the artifact, or 0 for one object.
	PartCount int `json:"part_count,omitempty"`
}

// SnapshotOptions selects optional snapshot format and differential base.
type SnapshotOptions struct {
	Format       string
	BaseBookmark string
}

// SnapshotRequest identifies the virtual machine, kernel, and optional stream backup settings to stage.
type SnapshotRequest struct {
	VirtualMachineID string
	KernelSHA256     string
	Format           string
	BaseBookmark     string
}

// StagedSnapshot describes a staged machine image.
type StagedSnapshot struct {
	ID                     string
	SourceVirtualMachineID string
	Format                 string
	RootfsSizeBytes        int64
	StreamSizeBytes        int64
	Bookmark               string
	SnapshotGUID           string
	KernelSizeBytes        int64
	KernelSHA256           string
}
