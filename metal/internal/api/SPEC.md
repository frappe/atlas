# api: Metal HTTP server

For Go code, follow the repository [Go anti-pattern rules](../../../llm/go-code-review-guide.md).

[Metal specification](../../SPEC.md) · Behavior: [controller contract](../../../docs/interfaces/metal-contract.md) and [metald](../../../docs/region/metald.md)

## Purpose

This package owns request validation, the public response shape, and the error-to-status mapping. It owns no VM, image, or host state. A mutation stores desired state, wakes the reconciler, and returns without waiting for the host.

## Types

- `New(Config, Dependencies)` returns the Atlas API router.
- `NewCoordination` returns the node coordination router.
- `NewLocked` and `NewLockedCoordination` return the routers of a host whose data is locked. See [locked hosts](#locked-hosts).
- `Server` holds the injected services and handlers.
- `Dependencies` holds the injected services. Each is an interface declared in this package.

## Request flow

Each request goes through these steps in order:

1. Add the correlation IDs.
2. Write the request log.
3. Authenticate the route group.
4. Decode strict JSON in the handler.
5. Validate the request.
6. Call the domain service.
7. Wake the reconciler when needed.
8. Write the response.

- Each request gets an `X-Request-ID` and an `X-Operation-ID`. A caller value is kept only when it is safe to echo.
- JSON decoding ignores unknown fields and rejects trailing values.
- Request bodies are size capped.

## Routes

The generated [Metal API reference](/api/metal/) lists each route. Rules:

- Use PUT when a request replaces desired state, so a repeat is safe.
- Use POST only for an action that runs on each call, such as a restart, or to create a resource.
- The network PUT requires the complete network object, including `firewall`.
- `vm_sleep_state.go` owns POST and PATCH `/v1/vms/:id/sleep-state`. POST accepts artifact PUT and GET URLs. PATCH accepts the snapshot ID and replacement GET URLs. See [sleep snapshot uploads](../../../docs/compute/sleepy-vms.md#upload-saved-snapshots).
- `POST /v1/vms/:id/snapshots` accepts optional `format` (`raw` default or `zfs-stream`) and `base_bookmark` (`^atlas-backup-[A-Za-z0-9_-]{1,64}$`). Missing requested base bookmarks on an existing VM return `409 base_bookmark_missing`. If resuming a running guest fails after staging, `vm.ErrSnapshotResumeFailed` takes precedence over any joined staging error and returns `500 internal_error`. A `base_bookmark` or `keep` target whose local full staging is incomplete, pending, uploading, failed, or corrupt returns `409 conflict`. `DELETE /v1/vms/:id/backup-bookmarks?keep=<name>` removes superseded owned bookmarks after Atlas marks a new full image available, and Atlas remains the authority for final object storage availability.
- `PUT /v1/vms/:id` accepts optional `image.format` (`raw` default or `zfs-stream`) and `image.base_rootfs` (differential `zfs-stream` only). Rescue mode, warm memory images, and host cache sync accept only `raw` images.
- Every coordination route carries the VM ID as the `virtual_machine_id` query value.
- Source preparation accepts optional `sleep_state=true` from destinations that preserve offloaded checkpoints. See [asleep migration](../../../docs/compute/migration.md#move-an-offloaded-vm).
- The coordination stop route is idempotent. It returns the final snapshot.
- The coordination memory snapshot route streams one memory snapshot file for the final sequence with a SHA-256 trailer. The migration manager checks the source lock and file name.
- The coordination kernel route streams the kernel of the locked source VM with zstd. A source without the kernel returns 404.

| Listener | Caller | Routes |
|---|---|---|
| Control | Atlas client certificate | `/v1/sync`, `/v1/vms`, `/v1/snapshots`, destination `/v1/migrations/:id` |
| Coordination | Regional node certificate | Source routes under `/v1/migrations/:id` |
| Snapshot stream | One-shot mutual TLS | Owned by [vm/migration](../vm/migration/SPEC.md) |

## Capacity

Compute and disk handlers check only the increase against host memory and storage. CPU is never checked. See the [controller contract](../../../docs/interfaces/metal-contract.md#updates-replace-not-merge).

## Authentication

- Each route group names its middleware, so a route cannot inherit the wrong rule.
- The TLS listeners verify the client certificate. This package holds no credential.
- An unknown path or a wrong method under `/v1` returns `404`.

See [security](../../../docs/interfaces/security.md) for the certificate that each listener accepts.

## Errors

A domain error maps to one status and one safe message. An unknown error becomes `500` with no detail, and the log keeps its cause under the request ID.

| Domain error | Status | Code |
|---|---|---|
| `vm.ErrSnapshotResumeFailed` (takes precedence over joined staging errors) | `500` | `internal_error` |
| `vm.ErrNotFound`, `storage.ErrNotFound` | `404` | `not_found` |
| `vm.ErrConflict`, `storage.ErrInUse` | `409` | `conflict` |
| Compute or disk increase without host capacity | `409` | `insufficient_capacity` |
| `storage.ErrImageConflict` | `409` | `image_content_conflict` |
| `storage.ErrBaseBookmarkMissing` | `409` | `base_bookmark_missing` |
| `storage.ErrImageIntegrity` | `422` | `image_integrity_failed` |
| `storage.ErrShuttingDown` | `503` | `unavailable` |
| Any route except health, versions and disk encryption on a locked host | `503` | `disk_locked` |
| `encryption.ErrInvalidEnvelope` | `422` | `invalid_envelope` |
| `network.ErrInvalidPeers`, `storage.ErrInvalidUpload`, `storage.ErrInvalidSnapshot`, `vm.ErrMetadataServiceTooLarge` | `400` | `invalid_request` |

- Every error body carries a `retryable` flag. `501` is never retryable.
- `POST /v1/sync` maps a host-state not-found to `503`, not `404`. A `404` would stop the controller retry.
- Responses never carry command output, signed URL values, or local error detail.
- `http.Server.Shutdown` does not track WebSockets. Close each console with `1012` on shutdown so the Atlas bridge reconnects.

## Locked hosts

metald starts the locked routers when the [encrypted data](../../../docs/storage/disk-encryption.md) stays locked after the TPM step. They serve `/health`, `/v1/versions`, `GET /v1/disk-encryption` and `POST /v1/disk-encryption/unlock`. Every other route returns `503 disk_locked`, so an older Atlas reads a locked host as a failed sync and changes no VM state. A successful unlock calls the unlock callback once, and metald exits so that systemd starts it on the unlocked data. [Disk encryption tests](disk_encryption_test.go) check the 503 and the unlock.

## Related

- [internal/vm/SPEC.md](../vm/SPEC.md) defines the VM contracts and the generation model.
- [internal/console/SPEC.md](../console/SPEC.md) owns the serial console.
- [cmd/metald/SPEC.md](../../cmd/metald/SPEC.md) injects server dependencies.
