# VM images and artifact storage

Atlas owns image records and artifacts. Metal caches the artifacts on hosts and creates VM disks. See the [transfer flow](index.md) for the sequence.

| Image type | Access |
| --- | --- |
| System | Shared with every tenant. |
| Machine | Owned by the source VM's tenant. |

An image records its root filesystem, architecture, sizes, and SHA-256 digests, and links one kernel record. **Only an enabled, Available image can create a VM.**

## Kernels

A `Virtual Machine Kernel` record stores one kernel under its SHA-256 value. Every image with that kernel links the same record, so Atlas stores and uploads each kernel once. Atlas deletes a kernel record and its stored file when no image and no VM links to it.

### Change the kernel of a VM

A VM boots the kernel of its image. A tenant can give a running VM another kernel:

1. Call `GET /kernels` to find a kernel `id`. Pass `architecture` to narrow the list. Every kernel record is in the list.
2. Call `POST /virtual-machines/{id}/actions/change-kernel` with `{"kernel_id": "<id>"}`. Atlas returns 202, or 400 when the kernel architecture differs from the VM.

In Desk, use **Dangerous Actions > Change Kernel** on the VM form. The VM **Kernel** field and `kernel_id` in the VM detail response then show the new kernel, and a Machine image of the VM links it.

Metal stores the new kernel and restarts the VM at once. The restart is a cold boot, so the VM loses its memory state, and a sleeping VM loses its sleep checkpoint. Metal rejects the change with 409 when the VM is stopped, and with `in_rescue_mode` while rescue mode is enabled.

The new kernel has no modules on the VM disk. On boot, the `atlas-kernel-modules` unit of an Ubuntu 24.04 or 26.04 image installs `linux-modules-<version>` from the Ubuntu archive before Docker and containerd start.

The unit needs network access, and the archive must still list that version. If the install fails, `systemctl status atlas-kernel-modules` shows the reason.

An older image does not have this unit. Docker, eBPF tools and the guest agent fail until the guest installs the modules:

```sh
sudo apt-get install --no-install-recommends linux-modules-7.0.0-44-generic
```

To go back, change to the earlier kernel. The old modules stay on the disk.

A Debian image does not have this unit, because the Debian archive does not have Ubuntu kernel modules. After a kernel change, a Debian VM has only the modules of the kernel that its image installed.

## System images

`build-base-image --image <name>` builds and publishes a kernel and root filesystem as a new Available System image. The names are `ubuntu-24.04`, `ubuntu-26.04`, `debian-13` and `debian-14`. Add `--minimal` for the Ubuntu minimal cloud image. The default title is the name, with `-minimal` for a minimal image. `build-ubuntu-base-image --version <version>` still works but is deprecated. Each build gets a new record and its own rootfs path. A build with an unchanged kernel reuses its kernel record.

Each Ubuntu image build uses the latest Ubuntu cloud image release and the newest kernel that Ubuntu supports for that release: the HWE (hardware enablement) kernel for 24.04, and the generic kernel for 26.04. The rescue image uses the 24.04 steps. The build log shows the download URLs.

A Debian image build uses the newest Debian generic cloud image. Debian 13 (trixie) uses its latest release. Debian 14 (forky) uses its latest daily build until it has a release. The image boots the Ubuntu 26.04 kernel and its modules, not a Debian kernel. Firecracker boots without an initrd. The Debian kernels build the virtio disk and network drivers as modules, so a Debian kernel cannot find its root disk. The Debian images share one kernel record with each other, and with Ubuntu 26.04 images that have the same kernel.

The Debian build mounts the root partition of the cloud image disk with a read-only loop device, so it needs root. On macOS, the builder Docker container runs with `--privileged` for this mount.

```sh
pilot --site <site> build-base-image --image debian-13 --architecture amd64
```

The image has the tags `os=Debian` and `os_version=13` or `14`. The WireGuard gateway always uses the newest Ubuntu base image.

Each image includes [`atlas-guest-agent`](../compute/index.md#read-vm-metrics). The builder compiles it from `metal/` with `make guest-agent` for the image architecture, so the build host needs `make`. Atlas downloads a Go toolchain when the host has none. On macOS, the build runs in Docker.

Each Ubuntu and Debian image applies a subset of the CIS Ubuntu benchmark. The sshd drop-in `10-atlas-hardening.conf` sets `MaxAuthTries 4`, `LoginGraceTime 60`, a 300-second client alive check, and `X11Forwarding no`. The sysctl drop-in `60-atlas-hardening.conf` rejects ICMP redirects and source routes, logs martian packets, and turns on SYN cookies. It does not change IP forwarding, so containers in the VM still work.

The builder checks earlier Available images with the same title, architecture, and purpose tag. If one has the same digests, the build changes nothing.

After base image publication, the builder retires the earlier base images. Rescue builds keep earlier images. See [rescue mode](../compute/rescue.md).

Atlas protects each new System image from termination. The base image builder removes this protection from earlier base images before it retires them.

::: info Guest disk errors
New Ubuntu and Debian System images set ext4 to remount the root filesystem read-only when it detects an error. This stops further writes to a damaged filesystem.

The remount does not repair the disk. See the [guest disk incident](../incidents/2026-09-24-guest-disk-corruption.md) for the reason behind this setting.
:::

## Artifact storage

The `artifact_storage` field selects the artifact location:

| Value | Location | Download URL |
| --- | --- | --- |
| `Object Storage` | Atlas Settings bucket: the rootfs under `images/<image ID>/`, the kernel under `kernels/<SHA-256>` | Signed. Valid for 24 hours. |
| `Site File` | Public site File under `/files/` | Public. No expiry. |

### Bootstrap without object storage

Build the first System image with `--storage site-file`. Set `atlas_internal_url` to an address the host can reach.

Site Files are public, so only System images can use them. The tenant download route refuses Site File images.

### Move artifacts to object storage

Saving object-storage settings queues migration of Available Site File images. A job checks again every **15 minutes**, including images whose earlier migration failed.

Use **Migrate to Object Storage** to start one migration immediately.

For each image, the job:

1. Uploads the rootfs under a key owned by the image, and the kernel under `kernels/<SHA-256>` when it is not in object storage yet. It compares sizes.
2. Saves the keys and changes `artifact_storage`.
3. Keeps the site Files for six hours so hosts can finish earlier downloads, then deletes them.

Hosts have a downloadable copy at each step. The `immutable_reference` uses architecture and digests, so hosts keep their existing cache.

## Machine images

Select **Create Machine Image** to stage the VM disk on Metal. Metal's UUIDv7 snapshot ID becomes the image record name. The image links the kernel of its source VM, so Metal uploads only the disk.

Atlas saves multipart upload IDs before it starts the transfer. It checks hashes and sizes before publication.

If a transfer fails, Atlas keeps the source host, snapshot ID, object keys, and upload IDs. **Retry Transfer** uses the same image record and upload IDs.

Atlas does not write signed URLs to logs.

## Listing

- `GET /api/atlas/images`: enabled tenant images and enabled System images. Filter with `image_type=system` or `image_type=machine`.
- `GET /api/atlas/images/<image ID>`: also returns disabled images so clients can follow retirement.

## Image status

```mermaid
flowchart LR
    P[Pending] --> U[Uploading] --> C[Completing]
    C --> K[Cleaning] --> A[Available]
    U -->|failure| F[Failed]
    F -->|Retry Transfer| U
```

The diagram shows a Machine image transfer and its retry path. A transfer can also fail before upload or during completion.

A timeout or a `5xx` answer from the source host does not fail the transfer. Atlas shows the error on the image, keeps its status, and the pending-transfer job tries again.

Retirement changes an Available or Failed image to `Archived`.

## Retirement and deletion

Retire an Available or Failed image to stop new use immediately. Retiring an image that is already `Deleting` or `Archived` changes nothing.

Termination protection blocks retirement for both System and Machine images.

Atlas keeps a retired image's objects or public site files for six hours. This gives hosts time to finish downloads that started before retirement.

A migrated image also keeps its old site files until the separate migration deadline ends.

The image stays `Archived` with its rootfs and kernel while any VM record names it. A host can prune its cached copy, so a VM that starts, restarts, or migrates must still be able to download the image.

After the deadline and the last VM record, Atlas changes the image to `Deleting`, deletes the remote rootfs and Metal staging, and removes the record.

Atlas records a cleanup failure and retries every **30 seconds**.

## Cached and warm artifacts

Host sync requests caching for enabled Available images with `cache_image`.

A warm artifact contains disk, memory, and Firecracker state for one image and VM shape. It stays on its host.

If a shared warm artifact cannot be used, the VM starts without it.

## Limits and recovery

Check artifact URL access and free host storage before you retry a transfer.

See [Metal storage](host-storage.md) for local staging and cleanup. See the [Atlas API](/api/atlas/) for image operations.

::: details Source code and tests

- [Image DocType](../../atlas/vm/doctype/virtual_machine_image/virtual_machine_image.py) owns image metadata and visibility.
- [System image builder](../../atlas/vm/core/image_builder.py) publishes base and rescue artifacts with separate purpose tags.
- [Rescue image recipe](../../atlas/vm/scripts/build_ubuntu_rescue_image.sh) builds the independent repair image. See [rescue operation](../compute/rescue.md).
- [Ubuntu image script](../../atlas/vm/scripts/build_ubuntu_server_image.sh) and [Debian image script](../../atlas/vm/scripts/build_debian_server_image.sh) build the guest root filesystem. [Shared image steps](../../atlas/vm/scripts/image_functions.sh) install the kernel, the guest agent and the network, and set the error behavior.
- [Machine image transfer](../../atlas/vm/core/vm_image_transfer.py) owns snapshot progress.
- [Storage migration](../../atlas/vm/core/vm_image_storage_migration.py) moves bootstrap files to object storage.
- [Image deletion](../../atlas/vm/core/vm_image_deletion.py) retires and reclaims artifacts.
- [Object storage client](../../atlas/atlas/object_storage.py) owns signed URLs and object operations.

:::
