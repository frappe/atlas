# Sleepy VMs

A **sleepy VM** is one that Metal saves and stops after an idle period. Metal restores it when new traffic arrives. While it sleeps, it uses no CPU or memory on the host, so a host can hold many more quiet VMs. It suits sites and VMs that are idle most of the day.

A VM is sleepy when `sleep_after_idle_seconds` is greater than `0`. Set it when you create the VM or with a resize. `0` turns sleeping off.

## How it sleeps and wakes

An explicit stop ends both states. Setting the timeout to `0` wakes a sleeping VM and turns sleeping off.

**Going to sleep:**

1. Metal watches requests sent from the host to the VM.
2. Every 5 seconds, reconciliation checks running sleepy VMs with no pending change or error.
3. After the idle timeout, Metal saves memory and device state under `machines/<id>/saved-state/` and stops Firecracker.
4. Metal checks for requests again. If a request arrived during the save, it restores the VM.

**Waking up.** An eBPF hook on the VM's `tap0` sees the next request and tells Metal. Metal restores the saved state, and the VM carries on from where it stopped: open files and processes are intact.

```mermaid
sequenceDiagram
    participant C as Client
    participant H as Host (tap0 hook)
    participant M as Metal
    participant V as VM
    C->>H: Packet to the sleeping VM
    H->>M: Traffic event
    Note over C,H: This first packet can be lost
    M->>V: Restore memory and state, start Firecracker
    C->>V: Retry reaches the running VM
```

Only incoming requests count: unicast IPv4 or IPv6 packets from the host to the VM, except ICMP, replies on TCP connections that the VM started, and UDP replies from ports 53, 123, and 443 (DNS, NTP, and QUIC). Traffic the VM sends, these replies, ICMP such as ping, ARP, and IPv6 multicast chatter do not keep it awake or wake it.

Requests through a TCP connection that the VM started do not count, so a reverse tunnel out of the VM does not keep it awake or wake it. Metal keeps these connections in a limited map, and it loses them when `metald` restarts. A reply on a lost connection counts as a request.

All other UDP counts as a request, so a VM that calls another UDP service can stay awake.

### Wake memory check

Before Metal gives a sleeping VM its memory back, it checks host memory. The check uses the same available memory that Metal reports to Atlas, minus the memory of other wakes that it admitted but that have not resumed yet. One lock orders all checks on a host, so many wakes at the same time cannot use the same memory.

The reservation lasts until Metal records the VM as awake, also when a later step fails. Until then, Metal subtracts it from the capacity that it reports to Atlas, so a create, a resize or an incoming migration cannot take that memory.

When memory is short, Metal holds the wake. The VM stays asleep and keeps its wake request, and the next reconcile pass, 5 seconds later, tries again. The request of the client waits or times out. All other VMs on the host are safe from the kernel out-of-memory killer.

To free memory, Metal asks the awake sleepy VMs that have been idle longest to sleep now, before their idle timeout. It asks for VMs that cover the missing memory. It does not ask a VM that had a request in the last 30 seconds. If that VM gets a request before it sleeps, it stays awake, and the next held wake selects another VM.

Metal can fail to read host memory, for example when a VM record is unreadable. Then the wake goes ahead without the check, and Metal logs a warning.

[Automatic host rebalancing](#automatic-host-rebalancing) in Atlas moves VMs away from a host that stays above 80%, so held wakes are a short-term state.

metald reports held wakes in `metal_vm_wakes_held` and `metal_vm_oldest_held_wake_seconds`, not as pending changes. It counts early sleep requests in `metal_vm_early_sleeps_total`. The Beacon rule `sleepy-wakes-held` alerts when a wake waits more than 1 minute, and `sleepy-host-pressured` alerts when a sleepy host stays above 80% memory for 30 minutes.

## What the state looks like

| Record | While sleeping |
| --- | --- |
| Desired state | `running`. Nobody asked the VM to stop. |
| Observed state | `stopped`. Firecracker is not running. |
| Sleep state | `sleeping`. See the values below. |
| Atlas list | Shows the last reported state, `stopped`. |
| Atlas VM API and state updates | `sleep_state` holds the sleep state. |

Metal reports the sleep state as `observed.sleep_state`. Atlas shows it as **Sleep State** on the VM. The sleep state tells where Metal keeps the saved state:

| Sleep state | Saved memory | Disk |
| --- | --- | --- |
| Empty | None. The VM is awake. | On the host |
| `sleeping` | On the host | On the host |
| `deep-sleeping` | In object storage | On the host |
| `coma` | In object storage | In object storage |

Metal sets `deep-sleeping` after it uploads and removes local saved memory. It sets `coma` after it also uploads and removes the local disk. A host with an older `metald` does not send the field, so Atlas shows the VM as awake.

The saved state belongs to one VM. It is not the shared [warm artifact](../storage/host-storage.md#snapshots-and-warm-artifacts) that speeds up a VM's first boot.

## Configure automatic offload

Every minute, Atlas reads the sleep state and last request time that host sync stored on each **Virtual Machine State**. It compares the last request time with **Deep Sleep After Idle (Seconds)** and **Coma After Idle (Seconds)** on each Virtual Machine. Both times start at the last request, not when the VM entered sleep. `0` disables that transition. Coma requires a shorter, nonzero deep-sleep threshold.

Deep sleep and coma are allowed only for a VM with at most 4 GiB of memory and 50 GiB of disk. Atlas rejects a create, resize, or disk resize that sets a threshold on a larger VM, or that makes a VM with a threshold larger.

Set the delays in the create or resize API request, or with **Actions → Edit Sleep Configuration**. New VMs default both offload delays to `0`. Atlas stores these two values locally and does not include them in Metal compute or resize requests. An offload-only update does not contact Metal or wake the VM.

At the deep-sleep threshold, Atlas supplies signed memory upload and download URLs. At the coma threshold, it also supplies disk URLs. If both thresholds have passed, it requests both artifacts together. Atlas skips awake, draft, terminating, and migrating VMs, and VMs above the size limit. Missing request timestamps do not trigger an upload.

Atlas signs each artifact as parts of 512 MiB, enough for the uncompressed size. Metal uses only the parts that it needs. Only a VM with due work gets a job, and only that job calls Metal.

Upgrade the target Metal hosts and configure **Object Storage** in Atlas Settings before enabling offload. Atlas names each new checkpoint and stores it in a directory with the same name, `sleep/<site>/<vm>/<checkpoint>/`, with `memory.<n>` and `disk.<n>` parts. A checkpoint from an older Atlas uses `sleep/<site>/<server>/<vm>/memory` and `disk`. An artifact keeps its object key after migration.

## Keep download URLs valid

A wake from deep sleep or coma downloads the artifacts with the signed GET URLs that Metal stored. An expired URL fails the wake. Atlas stores **Download URLs Expire At** on the **Virtual Machine State**. It signs new URLs when half of their lifetime has passed, so an Atlas outage shorter than half the lifetime cannot stop a wake.

**Signed URL Expiry (seconds)** in Atlas Settings sets the lifetime, from one hour to seven days. The default is one day. A change to it or to the object storage credentials makes Atlas sign new URLs for every checkpoint on the next minute, because a new key makes the old signatures invalid. New URLs also retry a wake that failed on expired URLs.

A failed check appears in Error Log at most once an hour per VM. It retries on the next minute's schedule.

## Delete unused objects

Each check of a sleeping or awake VM deletes every checkpoint directory of that VM except the current checkpoint. An awake VM keeps no objects. Atlas sets **Download URLs Expire At** before it asks Metal to upload, so a VM that wakes after any upload gets this check.

When Atlas deletes a VM, it deletes all of its sleep objects. A daily job also deletes the objects of VMs that no longer exist, in case that deletion failed.

## Upload saved snapshots

Atlas can offload snapshots with `POST /v1/vms/{id}/sleep-state`. The VM must already be sleeping. Supply presigned PUT and GET URLs for memory, disk, or both. Upload memory before disk. Atlas can request both together or add disk in a later request.

After each successful upload, Metal removes the matching local artifact to free host storage. An upload failure keeps the artifact needed for recovery. Metal records the remote checkpoint before it removes local data, so reconciliation can finish an interrupted eviction.

```json
{
  "memory": {
    "upload_url": "https://objects.example/sleep/checkpoint/memory?signature=...",
    "download_url": "https://objects.example/sleep/checkpoint/memory?signature=..."
  },
  "disk": {
    "upload_url": "https://objects.example/sleep/checkpoint/disk?signature=...",
    "download_url": "https://objects.example/sleep/checkpoint/disk?signature=..."
  }
}
```

An object store limits one PUT to 5 GiB. For a larger artifact, send `part_size_bytes` and a `parts` list instead of the two URLs. Each part has its own `upload_url` and `download_url`. Metal compresses the artifact into consecutive parts of that size as it reads, so it never holds a full compressed copy on the host. Sign enough parts for the uncompressed size. Metal uses only the parts it needs, reports their number in `artifact.part_count`, and forgets the rest.

```json
{
  "disk": {
    "part_size_bytes": 536870912,
    "parts": [
      {"upload_url": "https://objects.example/sleep/checkpoint/disk.1?signature=...", "download_url": "https://objects.example/sleep/checkpoint/disk.1?signature=..."},
      {"upload_url": "https://objects.example/sleep/checkpoint/disk.2?signature=...", "download_url": "https://objects.example/sleep/checkpoint/disk.2?signature=..."}
    ]
  }
}
```

Each upload URL must accept a complete object with HTTP PUT. Memory is a zstd-compressed tar archive of `state`, `memory`, and `metadata.json`. Disk uses the zstd-compressed raw image format. Metal records each artifact's SHA-256 digest and size. The digest covers the uncompressed content, including the tar headers for memory.

The request returns `202` and the VM response. Poll `observed.sleep_snapshot` for the checkpoint ID, artifact details, and `uploaded` flags. `observed.phase` reports upload work and `observed.error` reports a failure. Signed URLs stay out of responses and logs. A repeated request for the same checkpoint does not upload a completed artifact again. The first request for a new checkpoint can set `snapshot_id`, so the controller can name its objects after the checkpoint. Without it, Metal chooses the ID. A later request for the same checkpoint must use the same ID.

In Desk, each **Virtual Machine State** shows the **Sleep State**, **Last Request At**, and **Sleep Checkpoint** that the host reported in its last sync. It also shows **Download URLs Expire At**, which Atlas sets. Atlas does not store upload progress. Read `observed.phase` from Metal for that.

Atlas can store refreshed GET URLs with `PATCH /v1/vms/{id}/sleep-state`:

```json
{
  "snapshot_id": "<observed.sleep_snapshot.id>",
  "memory": {
    "download_url": "https://objects.example/sleep/checkpoint/memory?signature=..."
  }
}
```

An omitted artifact keeps its GET URL. A refresh must name the stored checkpoint and keep each URL's scheme, host, and object path. A split artifact needs one `download_url` for each of its `part_count` parts, in order. It cannot supply an upload URL. This request stores URLs only. It does not download artifacts or wake the VM.

Artifact status includes `object_key` when stored. Set it with the optional `object_key` field in an upload or URL refresh request. A nonempty key cannot change within a checkpoint. Atlas fills missing keys before migration. Older hosts ignore this optional request field.

Uploads use stable staging data, so a wake can proceed during upload. A wake, or any other change to the VM, cancels a running upload, because the VM no longer needs its checkpoint. No part reaches object storage after Atlas deletes the checkpoint objects. The upload status belongs to its checkpoint ID. A request for a later sleep checkpoint creates a new ID.

Staging, compression, and uploads run in a separate pool of eight background workers. Slow object storage does not consume normal VM reconciliation workers. The daemon cancels and waits for upload workers during shutdown. A later pass retries incomplete transfers after restart.

## Wake an offloaded VM

Traffic and an explicit start use one restore path for all sleep states. For a VM in coma, Metal first recovers a missing disk. For either remote sleep state, it then recovers missing memory and calls the normal saved-state restore. It verifies artifact checksums and checkpoint metadata before use. A completed local download can be reused on retry.

After the download, Metal records the VM as `sleeping`, before the guest resumes. Then only the memory on the host can resume. Firecracker uses it up when the resume succeeds, so a guest that writes to its disk and dies never resumes the old remote memory over that disk.

Start returns `202` after it saves the wake request. Normal VM reconciliation restores memory that is on the host. VMs in deep sleep or coma restore in a separate pool of eight background workers, so a slow download does not delay other VMs. Poll the VM response for `observed.phase`, `observed.error`, and completion. A repeated pending start returns without waiting for the download. The daemon cancels and waits for restore workers at shutdown, and a saved wake request resumes after restart.

A download or artifact validation failure leaves the VM asleep and reports `observed.error`. Metal rearms traffic events after a failed wake and retries pending requests. If a GET URL expires, Atlas refreshes it with PATCH. PATCH stores URLs only. It does not create a wake request, but a pending wake uses the new URLs on retry.

If runtime restore fails after artifact preparation, Metal checks whether the guest already reached the requested state. If not, it keeps the saved memory and tries again. After 3 failed attempts since metald started, it removes the failed runtime and saved memory, then cold-boots the existing disk. This keeps the disk but loses processes and unsaved memory. A VM in coma must recover its disk first.

If the downloaded memory comes from another Firecracker build or CPU template, Metal does not retry. It discards the memory and cold-boots the existing disk at once.

Local saved memory from another Firecracker build or CPU template is removed when Metal inspects the VM, for example after a Firecracker upgrade. The VM stays asleep and keeps its traffic watch. Its next wake cold-boots the existing disk. Thus an upgrade does not start every sleeping VM on the host.

Cancellation and timeout errors retry without a cold boot. Metal logs the fallback and prevents later retries from loading the old remote memory. Cleanup and cold-boot failures report `observed.error`.

An explicit stop, restart, or shape change recovers an offloaded disk before it discards saved memory. [Migration](migration.md#move-an-offloaded-vm) moves an offloaded VM without waking it or downloading its snapshots.

## Automatic host rebalancing

Every minute, Atlas checks ready sleepy hosts, including hosts in maintenance. It measures two resources on each host:

| Resource | Used share |
| --- | --- |
| Awake memory | The configured memory of VMs that run, pause, boot, or failed, divided by host memory. It does not use guest RSS or the sleepy memory overcommit factor. |
| Disk | Real pool use from the host sample, divided by the pool size. Thin VM disks count only the data that they hold. A host whose metald does not report real use gets no disk pressure. |

A host above 80% on either resource starts a rebalance. Atlas moves VMs until the projected share of the source is 75% or less. The gap stops a host from switching on and off at each check.

| Resource over 75% | VMs that move | Order |
| --- | --- | --- |
| Awake memory | Running sleepy VMs, then sleepers | Running VMs: fewest completed migrations in the last 24 hours, then largest memory. Sleepers: largest memory. |
| Disk only | Sleepers (sleeping, deep-sleeping, or coma) | Most data on disk |

Paused VMs count toward pressure but do not move automatically. There is no fixed VM-count cap.

Atlas submits a selected-only [Metal Server Drain](migration.md#drain-a-host) with four parallel migrations, memory snapshots enabled, and disk-only fallback disabled. Automatic drains leave the source maintenance flag unchanged. Manual drains keep their normal maintenance behavior.

Destinations must be ready sleepy hosts outside maintenance. After the batch, a destination must stay at 75% or less of memory and of real disk use. Destination memory counts the full memory of each moved VM. Atlas also checks affinity and memory compatibility through the existing placement and migration code. Planning counts the whole batch and existing incoming reservations. Placement rechecks capacity under its normal lock.

Atlas queues one new sleepy host when a VM finds no destination and the sleepy pool is full. The pool is full when it is above 75% on memory or real disk use. It is also full when no other host has provisioned room for the VM. This needs auto-spawn and **Use Dedicated Sleepy VM Hosts** in Atlas Settings. Atlas starts no second host while one is pending.

Host capacity and cached VM states must be at most two minutes old and match the current host. An unknown VM state stops the check for that host. Metal confirms each candidate's sleep state. Draft, terminating, protected, service, and already migrating VMs are excluded. A host with a running drain gets no second drain.

Automatic drains recheck eligibility before starting migrations. A queued migration is aborted before placement if the source is at 75% or less, or the VM no longer qualifies. A drain can complete with selected VMs still on the source when they no longer qualify. Started migrations use the normal recovery path.

Follow automatic moves in Metal Server Drain and Virtual Machine Migration. The hidden `is_sleepy_rebalance` field identifies automatic drains. Pausing VM migrations also pauses new rebalance drains and migration starts.

Ordinary sleeping VMs resume on the destination. VMs in deep sleep or coma stay asleep until a later wake. Moving sleepers reduces future wake demand, not the current running-memory sum.

## Placement

Sleepy VMs can live on their own hosts. With **Use Dedicated Sleepy VM Hosts** on in Atlas Settings, sleepy VMs go only to sleepy hosts, and regular VMs only to regular hosts. Auto-spawn creates a host for the right pool.

Because most sleepy VMs are asleep at any time, the `balanced` strategy divides sleepy memory by `sleepy_vm_overcommit_factor` when it ranks hosts. The capacity check still uses real free memory. `spread-3` and `best-fit` pack sleepy VMs onto the fullest sleepy host. See [placement](placement.md#strategies).

### Disk overcommit

A thin VM disk holds less data than its size. **Sleepy VM Disk Overcommit Factor** in Atlas Settings lets VM disks on a sleepy host add up to that many times the pool. It needs **Use Dedicated Sleepy VM Hosts**. `1.0` turns overcommit off. Regular hosts never overcommit disk.

Atlas sends the factor to each sleepy host on every sync. Metal applies it to the free storage that it reports, so placement, disk resizes and incoming migrations all use it. Free storage never exceeds the real free space of the pool.

On a sleepy host, placement also keeps real pool use plus each new disk, at its full size, at 75% or less. A new VM then does not start a rebalance at once.

## Limits and recovery

- **The first packet can be lost** while the VM wakes. Clients must retry, as they would on any network.
- **Migration keeps the memory only with a memory snapshot.** A memory snapshot migration sends the saved state, and the VM resumes awake on the new host. A disk-only migration wakes the VM, shuts it down, and cold-boots it on the new host.
- **Some actions throw the saved state away:** an explicit stop, a restart, a shape change, or deleting the VM. The next start is a normal boot.
- **A failed runtime restore can lose memory.** See [wake recovery](#wake-an-offloaded-vm) for cold-boot fallback and retry behavior.
- A `metald` restart resets the idle clock, so a VM can sleep later than expected, never earlier.
- A start resets the idle clock. Boot traffic is not a request, so set a timeout longer than the guest's boot.
- **Work without requests does not keep a VM awake.** A job in the guest pauses at the idle timeout and continues after the next wake. Set a timeout longer than such jobs.
- **A full host holds wakes and sleeps idle VMs early.** See [wake memory check](#wake-memory-check).
- **Data growth can fill an overcommitted pool.** Rebalance moves sleepers above 80% real disk use. If guests write data faster than migrations move it, a full pool gives I/O errors to every VM on the host.

To check a sleepy VM, see [Automatic idle shutdown](../operate/metal.md#automatic-idle-shutdown-does-not-stop-or-restore-a-vm) in the Metal runbook.

::: details Source code and tests

- [Idle watcher](../../metal/internal/vm/idle_watcher.go) decides when to save and when to restore.
- [Wake admission](../../metal/internal/vm/wake_admission.go) holds a wake that does not fit in host memory and selects idle VMs to sleep early.
- [Traffic monitor](../../metal/internal/network/traffic/monitor.go) and [eBPF program](../../metal/internal/network/traffic/bpf/track_traffic.c) record host-to-guest traffic.
- [Firecracker machine](../../metal/internal/firecracker/machine.go) saves and restores the VM state.
- [Placement strategies](../../atlas/vm/core/placement/strategies/balanced.py) apply the sleepy pools and overcommit factor.

:::
