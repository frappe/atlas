# storage: ZFS images and VM disks code contract

For Go code, follow the [Go review guide](../../../llm/go-code-review-guide.md). The handbook explains [image transfer](../../../docs/storage/index.md), [host storage](../../../docs/storage/host-storage.md), and the [host layout](../../../docs/storage/host-layout.md).

This package imports images, clones VM disks, manages warm artifacts, and stages Machine image uploads. Consumers define the small interfaces they need. This package exports no broad storage interface.

## Owners

| Type | Code responsibility |
| --- | --- |
| `ZFSPool` | Dataset names, device paths, and capacity. |
| `VirtualMachineStore` | VM disk preparation, growth, usage, and release. |
| `ImageStore` | Image locks, manifests, cache policy, pruning, and warm artifacts. |
| `SnapshotStore` | Snapshot locks, staging, upload, deletion, and pruning. |
| `MigrationTransfer` | ZFS snapshot transfer between hosts. |
| `Stores` | The four services from `NewStores`. |
| `encryption.Keystore` | Key status, TPM unseal, KMS envelope check and key load for the [encrypted datasets](../../../docs/storage/disk-encryption.md). It checks for a TPM once, at creation. |

## Invariants

- `EnsureImage` validates architecture, URLs, and SHA-256 values. One image reference cannot identify different content. A dependent VM clone keeps its source image from deletion.
- Kernels are stored once per SHA-256 value. `PruneKernels` keeps a kernel that a stored image or a listed VM uses.
- `PrepareBoot` ensures the kernel, kernel link, disk clone and growth, and block node in the jail. It imports the image only for a new disk and holds the image lock across image ensure and `zfs clone` so concurrent pruning cannot remove the image before cloning. `PrepareRootFileSystem` does disk work without the kernel. `Release` promotes dependent staging clones before removing a VM disk.
- `SetImagePolicies` atomically replaces the policy file. The [image reconciler](../reconciler/SPEC.md) downloads and prunes.
- `Stage` creates a UUIDv7 snapshot ID. Raw snapshots create a read-only staging clone. `zfs-stream` snapshots write `intent.json` before ZFS create, skip the staging clone, create `#atlas-backup-<id>` for full backups, verify the requested `base_bookmark` on the VM dataset for differentials, and report logical `volsize`, `zfs send -nP` `stream_size_bytes`, and decimal `snapshot_guid`. `StartUpload` checks signed parts, removes leftover part buffers, and starts asynchronous upload.
- `zfs-stream` uploads pipe `zfs send` (matching the estimation flags, without `--compressed`) through zstd without a frame content size header, hash the uncompressed stream, disable part reuse by length, reap the sender on all exits, and fail if `zfs send` exits non-zero even after EOF.
- `DeleteSnapshot` blocks new upload starts for that snapshot while it cancels and waits for any active upload. It removes raw staging clones before the source snapshot, and for `zfs-stream` keeps a completed full bookmark while removing unverified bookmarks from failed or pending attempts without touching any prior base bookmark. When `metadata.json` is corrupt and no raw staging dataset exists in ZFS, cleanup keeps the corrupt record and returns an error so unverified bookmarks stay ineligible. `PruneStagedSnapshots` continues past individual record failures and returns joined errors.
- `PruneBackupBookmarks` removes only strictly older owned (`atlas-backup-*`) bookmarks that are not held by an active upload and leaves current or newer bases untouched when `keep` is missing or stale. Atlas owns final object storage availability. Metal rejects a `base_bookmark` or `keep` target whose local staging record or crash intent is still incomplete, pending, uploading, failed, or corrupt (`ErrInUse`).
- `EnsureImage` writes `import-intent.json` before ZFS creates a dataset, decodes each `zfs-stream` artifact into a private size-bounded `stream-*` file to verify its SHA-256 before running `zfs recv -u` (without `-F`), verifies the received dataset is a volume before creating `@ready` and writing `manifest.json`, requires both a matching manifest and `@ready` for a cache hit, and refreshes `last-used` on success. Recovery and `PruneImages` destroy an existing dataset only when a valid `manifest.json` or `import-intent.json` proves ownership. Both remove leftover `stream-*` files under the image lock (including for retained and non-idle images), and `PruneImages` continues past individual image failures and returns joined errors.
- The controller chooses the multipart part size, because it signs each part. Part count is an upper bound until compressed size is known. The digest covers uncompressed bytes. `UploadedArtifact` reports both raw and stored sizes.
- Staging metadata holds uploaded parts and the multipart upload ID. After restart, send only missing parts. Reuse a stored part only when this pass produced the same length. A new upload ID must not reuse an old ETag. Retry a refused part at most three times.
- Live upload progress is in memory. `UploadStatus` reports a running upload with no goroutine as pending so the controller can restart it. Shutdown cancels uploads and waits within the daemon deadline.
- A download detects zstd by frame magic, sizes a raw ZFS volume from the frame content size, and checks the decoded digest.
- Migration receives only one matching snapshot GUID. Its resume token must name the requested snapshot. It cannot read another dataset. `AbortReceive` removes destination data before VM records.
- One lock covers each image reference or snapshot ID. A failed multi-step create removes what it made. Deletes accept an absent resource.
- `sleep.go` reuses snapshot staging, upload retries, verified downloads, and zstd for [sleep snapshots](../../../docs/compute/sleepy-vms.md#upload-saved-snapshots). Memory extraction accepts only the three regular saved-state files. Disk restore publishes a verified staging volume and never replaces an existing VM disk. [Sleep storage tests](sleep_test.go) check immutable staging, archive safety, and checksum-verified round trips.
- A warm key includes image identity, exact VM shape, and Firecracker compatibility. Warm memory and Firecracker state stay on the host.

## Disk encryption

- The key reaches `zfs load-key` and `systemd-creds` only through standard input, never through arguments or files.
- An envelope must have version 1, the pool GUID of this host and a 32-byte key. `UnlockWithEnvelope` loads nothing when one check fails.
- A host with a TPM seals the key to its TPM after each envelope unlock. `UnlockWithTPM` does nothing when the keys are loaded.
- [Keystore tests](encryption/keystore_test.go) check each path.

## Rescue disk

`PrepareBoot` clones the rescue image to `<pool>/vms/<vm>:rescue` at each rescue boot and adds the VM disk as the second drive. A normal boot and `Release` remove that clone. See [rescue mode](../../../docs/compute/rescue.md).

## Validation

Use [image upload tests](image_upload_test.go) and [migration transfer tests](migration_transfer_test.go) for retry and cleanup changes. The [VM manager contract](../vm/SPEC.md) coordinates storage with runtime and network.
