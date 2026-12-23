# How do I move a VM between hosts?

Atlas selects the destination host. Destination Metal copies the source disk. **Atlas changes VM ownership only after destination Metal reports `ready`.** Metal saves checkpoints so interrupted work can continue.

## How do I start a migration?

| Step | Action |
| --- | --- |
| 1 | Open **Dangerous Actions → Migrate VM** on the Virtual Machine form. |
| 2 | Select a destination Metal Server, or leave it empty for automatic placement. |
| 3 | Optionally select **Memory Snapshot**. Set **Allow Disk-Only Fallback** as described below. |
| 4 | Follow the new migration record. |

Atlas excludes the source host and checks destination readiness, recent capacity, architecture, memory, and disk capacity. Desk users cannot create or edit migration records directly.

The VM `migrate` method accepts `has_memory_snapshot`, with default `false`, and `allow_disk_only_fallback`, with default `true`. Atlas sends both options to Metal when it requests a memory snapshot.

A stopped VM also moves when a resize cannot fit on its host. Atlas stores `target_cpu_millicores`, `target_memory_mib`, and `target_disk_mib`. Atlas commits the destination and these values together. The tenant API reports `migrating` during the move.

### What does Allow Disk-Only Fallback control?

| Option | Atlas compatibility failure | Metal source has no memory to save | Metal destination restore failure |
| --- | --- | --- | --- |
| Selected | Atlas clears **Memory Snapshot**, records the reason, and continues with disk only. | Metal stops the source without memory and continues with disk only. | Metal removes the failed runtime, recreates the network, and applies the desired state from disk. |
| Clear | Atlas fails before transfer with `migration_incompatible`. | A source that was stopped at lock, such as a sleeping VM, continues with disk only. A running source fails with `transfer_failed`. | Metal reports `transfer_failed`. Atlas requests rollback. |

The option does not recover every memory transfer failure. The scenario table identifies the failures that require rollback.

## How do I move VMs off a host? {#drain-a-host}

Use a **Metal Server Drain**. By default, it migrates all VMs of one source Metal Server, oldest VM first. **Parallel Migrations** sets how many migrations run at the same time.

| Step | Action |
| --- | --- |
| 1 | Open **Dangerous Actions → Drain Server** on the Metal Server form. Or create a Metal Server Drain and select the **Source Metal Server**. |
| 2 | Keep **Allow Any Destination**, or clear it and add the destination Metal Servers. In the dialog, leave **Destination Metal Servers** empty for any destination. |
| 3 | Set **Memory Snapshot** and **Allow Disk-Only Fallback**. They apply to each migration. |
| 4 | Keep **Retry Failed Migrations**, or clear it to disable retries. Set **Parallel Migrations**. The default is 1. |
| 5 | Select **Drain** in the dialog, or submit the drain. Follow the **Migrations** table. |

To move only selected VMs, create a Metal Server Drain directly. Select **Move Only Selected VMs** and add VMs to the **Virtual Machines** table before you submit. Select VMs on the source that are not drafts or terminating.

Each VM can appear only once. When the option is clear, the table is hidden and its rows do not limit the drain.

A source can have one running drain. Submit sets **In Maintenance** on the source, so placement puts no new VM there. The flag stays set after the drain. Clear it on the Metal Server when the host can take VMs again.

Each migration writes its status, progress, and destination into its row when they change, also after the drain is cancelled.

Every 5 seconds, the drain starts migrations until **Parallel Migrations** run. A VM that cannot start ends that run, so its retry waits for the next one. It starts no migration while VM migrations are paused. It does not finish while another migration moves a VM in its scope off the source.

A failed migration does not stop the drain. **Retry Failed Migrations** is selected by default. The drain migrates a failed VM again after all other VMs, up to 3 attempts. Each attempt adds a row. An aborted migration is not retried.

A VM that cannot start a migration gets a `failed` row without a migration. The **Error** column of a row shows why its migration failed or could not start. A completed row shows no error.

When the last migration has finished, the drain copies each migration into its row again. The drain is **Completed** when no VM in its scope is left on the source. For a selected-only drain, other VMs can stay on the source.

Otherwise it is **Failed**, and its **Error** section lists each VM in its scope that is still on the source, with each failure reason and the number of attempts that failed with it.

**Progress (%)** shows the share of VMs that the drain moved. For a selected-only drain, unselected VMs do not count. Cancel stops new migrations. The active migrations continue.

## Which compatibility checks apply? {#compatibility-before-transfer}

Atlas checks memory compatibility after destination selection, before requesting destination migration. It uses reports from [host sync](../region/host-sync.md). Missing reports, a desired state of `stopped`, and a resize each fail this check. Disk-only migrations of VMs without offloaded memory skip the memory compatibility check.

| Memory snapshot migration check | Required compatibility |
| --- | --- |
| Architecture and profile | VM and host architecture match. Source and destination CPU template JSON content matches. |
| CPU | CPU vendors match. Native profiles also need matching host CPU models and features. |
| Runtime | Matching fingerprint of Firecracker binary contents, architecture, and host kernel release. |
| Shape | The VM shape cannot change. |
| x86 clock | Both hosts report stable clocks. Differences above Firecracker's 250 ppm tolerance need destination TSC scaling. |

Atlas compares configured CPU profiles. Raw host features do not gate migration with a non-native profile. Firecracker and KVM validate saved CPU state when the destination loads memory.

A successful load does not prove compatibility for every guest instruction. Use a validated common CPU profile before the guest first boots.

After you change a profile or replace Firecracker, cold-boot existing VMs before their memory migration. Atlas does not inspect each guest's captured CPU configuration. Validate custom profiles on each host combination. See [CPU templates](cpu-templates.md#migration-validation).

## How do I move an offloaded VM? {#move-an-offloaded-vm}

Use the normal migration action for a VM in deep sleep or coma. Atlas requires memory-compatible hosts and disables disk-only fallback for this move, regardless of the dialog choices. A resize is not allowed. Upgrade both Metal hosts before the move. Older destinations cannot lock an offloaded source.

A VM in deep sleep or coma cannot fall back to a disk-only move. To move it between hosts with a different Firecracker binary or kernel, start the VM first. The running VM then uses the normal disk-only fallback and cold-boots on the destination, so it loses its memory state.

| Source sleep state | Transfer |
| --- | --- |
| `deep-sleeping` | The full disk copies before the source stops, while its network stays connected. Only a small final snapshot copies after stop. The remote memory checkpoint stays in object storage. |
| `coma` | Configuration and remote memory and disk references move. No memory or disk snapshots transfer. |

Neither host downloads remote snapshots or starts Firecracker during migration. The destination copies a missing kernel through the existing kernel transfer. The source removes its network before destination network setup. The destination stays stopped with its original sleep state through `ready` and `finish`.

Locking the source cancels a running sleep upload, so the checkpoint that moves cannot change. Traffic to the source before it stops fails the migration: the source refuses to stop, and the VM wakes on the source after Atlas aborts. Finish releases the destination for normal traffic wake. Only a subsequent wake downloads missing artifacts. Abort removes destination resources and reconnects the source network without restoring the source guest. Keep the original object storage objects available after the source host is removed.

For direct Metal calls, use `has_memory_snapshot: true` after checking host compatibility. Supply each artifact's original `object_key` through the sleep-state URL refresh before migration. A disk-only request rejects an offloaded checkpoint rather than cold-booting it.

## What happens in each migration scenario?

```mermaid
flowchart LR
    A[Atlas reserves destination] --> B[Metal copies disk while VM runs]
    B --> C[Metal stops source and copies final changes]
    C --> D[Destination reports ready]
    D --> E[Atlas commits new host]
    E --> F[Atlas moves public IPs and finishes cleanup]
```

The tables show Atlas statuses unless they explicitly name Metal. “Original desired state” means running, paused, or stopped. A sleeping VM has saved memory and a desired state of running.

Atlas retains source ownership before commit. After `ready`, Atlas commits destination ownership and any resize in one transaction. A pending cancellation prevents this commit.

Every 5 seconds, a reconciler queues one job on the `short` queue for each active migration. Each job does one step: it selects a destination, or it polls the destination once and acts on the answer. No job waits for a migration. Thus **Parallel Migrations** of a drain limits how many migrations run, not the number of workers. Atlas sees `ready` up to 5 seconds after Metal reports it, plus the wait in the queue.

### What can happen before transfer?

| Trigger | What Atlas and Metal do | VM location and state | Visible status or error |
| --- | --- | --- | --- |
| Migrations are paused, or the VM is not running, stopped, or paused | Atlas rejects creation. Active migrations continue when new migrations are paused. | Source, unchanged. | User error. No new migration. |
| The VM is draft, terminating, already migrating, or changing its public address | Atlas rejects creation. | Source, unchanged. | User error. No new migration. |
| Automatic placement finds no destination | Atlas records the selection failure and retries once a minute. | Source, unchanged. | `scheduled`, with selection attempts and a message. |
| The requested destination is unavailable or equals the source | Atlas rejects placement and releases its VM action lock. | Source, unchanged. | `failed`, `destination_unavailable`. |
| Memory compatibility fails and fallback is selected | Atlas clears `has_memory_snapshot` and requests disk-only transfer. | Source until cutover. Destination then uses the original desired state. | `preparing`. **Error Message** explains the skipped memory snapshot. |
| Memory compatibility fails and fallback is clear | Atlas releases its reservation without a Metal transfer. This includes stopped VMs and resize requests. | Source, with its original state and shape. | `failed`, `migration_incompatible`. |
| A destination request has an uncertain response | Atlas repeats the same migration ID and polls. Metal returns matching active work or the settled result. | Current host and runtime state remain unchanged by the repeated request. | Current migration status, possibly `metal_client_error`. |
| A direct Metal request changes an active migration or conflicts with existing resources | Metal rejects the request. Atlas treats a nonretryable client exception as a worker error. | Existing VM resources remain. Atlas recovery follows current ownership. | Metal HTTP 409, `conflict`. Atlas can record `migration_worker_error`. |
| Metal cannot prepare the source or reserve capacity | Metal records the error and retries preparation. | Source, unchanged. Destination remains reserved. | `preparing`. Metal records `migration_error`. |
| Preparation exceeds 10 minutes from destination creation | Metal starts destination cleanup and source recovery. | Source after cleanup, in its original desired state. | Metal phase `rollback`, then `aborted`. Atlas settles from the recorded cause. |

### What can happen during copy?

| Trigger | What Atlas and Metal do | VM location and state | Visible status or error |
| --- | --- | --- | --- |
| The source runs | Metal copies a full ZFS snapshot, then incremental changes. | Source, running until cutover. | `copying`. Transfer rows show completed copies. |
| The source is paused, stopped, or sleeping | Metal skips live copy and enters cutover before the full disk transfer. | Source stops before transfer. Atlas still records source ownership. | `copying` during the full final transfer. |
| Metal completes 16 intervals, exceeds 30 minutes after copy starts, or sees a small delta | Metal enters cutover between intervals. The delta threshold is `migration.final_delta_mib`, with default 512 MiB. | Source stops for the final delta. | `cutting_over`, or `copying` without an earlier interval. |
| A stream or host worker stops temporarily | Metal retries from saved checkpoints. Completed disk and memory transfers remain complete. | Source before cutover. Source stays stopped after cutover. | Current phase remains visible. Metal logs the interruption. |
| A memory download fails its size or checksum check | Metal retries the memory copy. This error does not trigger disk-only fallback. | Source stays stopped. Destination waits for verified memory. | `copying` or `cutting_over`, with Metal interruption logs. |
| A snapshot GUID differs, the final sequence is invalid, or an unrelated destination dataset exists | Metal preserves transfer data and reports failure. Atlas requests rollback. | Source after rollback, in its original desired state. | Metal `failed`, `transfer_failed`. Atlas `canceling`, then `failed`. |
| Copy exceeds disk size at 25 MiB/s plus 1 hour | Atlas requests rollback only while Metal reports `preparing` or `copying`. Cancellation disables this limit. | Source after rollback, in its original desired state. | `canceling`, then `failed`, with `copy_timeout`. |
| Destination polls fail for 10 minutes since the last successful poll | Atlas records failure and requests abort. Each successful poll resets the timer. | Source remains the recorded owner. Runtime state depends on cutover and recovery. | `destination_unreachable`. Cleanup stays pending until Metal responds. |
| A deadlock, lock wait timeout, RQ job timeout, or retryable Metal error interrupts Atlas | Atlas resumes through reconciliation. Connection errors can record `metal_client_error`. | Current host and runtime state remain unchanged. | No terminal failure from the transient error. |
| Another Atlas worker error occurs | Atlas records failure. Recovery requests abort before commit and finish after commit. | Source before commit. Destination after commit. Recovery can remain pending. | `migration_worker_error`. `canceling` before commit, `finalizing` after commit. |

The copy deadline starts at `started_at`. A 100 GiB disk gets about 2 hours 8 minutes. Metal's 30-minute copy budget does not interrupt an active interval.

The visibility timer starts when Atlas selects the destination. Atlas stores the time of each successful poll, so the timer continues from one job to the next. A temporary client error cannot replace a definite failure or change a terminal result. The visibility timeout cannot replace an existing cancellation or its cause.

### What can happen at cutover and start?

| Trigger | What Atlas and Metal do | VM location and state | Visible status or error |
| --- | --- | --- | --- |
| Disk-only migration reaches cutover | Metal stops the source, removes its network, and copies the final disk. | Destination cold-boots for running, cold-boots then pauses for paused, or stays stopped. | `cutting_over`, `starting`, then `finalizing`. |
| A sleeping VM uses disk-only migration | Metal restores saved source memory, then stops the source normally. | Destination cold-boots and runs. Saved guest memory does not move. | `copying`, `starting`, then `finalizing`. |
| Memory snapshot migration reaches cutover | Metal saves source memory and transfers it beside the final disk. | Source stops. Destination loads the guest paused until finish. | `memory_snapshot_status`: `creating`, `transferring`, `restoring`, then `completed`. |
| A sleeping VM uses a memory snapshot | Metal transfers its saved state without a source wake. | Destination loads paused, then resumes at finish. | `memory_snapshot_status` reaches `completed`. |
| Source memory is unavailable and the source was stopped at lock, or fallback is selected | `SaveAndStop` returns a conflict. A sleeping VM has none after a Firecracker upgrade removes its local save. Metal records the cause and stops the source again without memory. | Destination cold-boots and uses the original desired state. | Metal retains `memory_snapshot_error`. `memory_snapshot_status` stays `failed`, including after migration status `completed`. |
| Source memory is unavailable for a running source and fallback is clear | Metal maps `ErrNoMemoryToSave` to a definite transfer failure. | Source remains the owner. Atlas requests rollback. | Source API: HTTP 422, `memory_snapshot_unavailable`. Destination: `transfer_failed`. Atlas eventually `failed`. |
| Destination memory restore fails and fallback is selected | Metal removes the runtime, recreates the network, and applies disk-only state. Atlas continues. | Destination uses the original desired state after a cold boot, if needed. | Metal retains `memory_snapshot_error`. `memory_snapshot_status` stays `failed`, including after migration status `completed`. |
| Fallback runtime cleanup or network creation fails | Metal retries cleanup before it records fallback and applies disk-only state. | Source stays stopped. Destination setup remains incomplete. | `starting`, with Metal interruption logs. |
| Destination memory restore fails and fallback is clear | Metal reports failure. Atlas requests source recovery. | Source returns to its original desired state after rollback. | `transfer_failed`, then Atlas `failed`. |
| Destination network setup or disk-only start fails | Metal reports failure. Atlas requests rollback. | Source returns to its original desired state after rollback. | `transfer_failed`, then Atlas `failed`. |

### What can happen after commit?

| Trigger | What Atlas and Metal do | VM location and state | Visible status or error |
| --- | --- | --- | --- |
| Atlas commits destination ownership | Atlas requests public IP moves and Metal finish. Metal activates saved memory before source removal. | Destination resumes for running, remains paused for paused, or stays stopped. | `finalizing`, then `completed`. |
| A public IP move fails | The allocation service retries on its own schedule. Atlas keeps destination ownership. | Destination. Guest state follows finish. Public IP recovery can remain pending. | Migration can complete. The allocation can remain `Attaching` with `failure_message`. |
| Resume returns an error | Metal inspects the guest. A running guest keeps memory. A paused guest retries resume. | Destination, running or paused until recovery succeeds. | `finalizing`. Metal remains `finishing` on an unresolved error. |
| The restored process disappears or fails | Metal cold-boots the current disk. It preserves disk writes after activation. | Destination, in its desired state after recovery. RAM state is lost. | `finalizing` until activation succeeds. |
| A failed cold boot leaves `StateCreated` | Metal removes the incomplete runtime and retries a cold boot. | Destination reaches its desired state after recovery. | `finalizing` until recovery succeeds. |
| Recovery boots a paused VM, but pause fails | Metal retries only pause on the running process. | Destination runs temporarily, then pauses. | `finalizing` until pause succeeds. |
| The optional guest SSH check fails | Metal retries the check and retains source recovery data. Paused and stopped guests skip the check. | Destination, running. | `finalizing`, Metal `finishing`. |
| Activation, source removal, or staging cleanup fails | Metal retries forward. Atlas requests finish again. | Destination remains the owner. Source recovery data can remain until cleanup succeeds. | `finalizing`, then `completed` after recovery. |

### What can happen during cancellation and rollback?

| Trigger | What Atlas and Metal do | VM location and state | Visible status or error |
| --- | --- | --- | --- |
| The operator aborts a scheduled migration | Atlas releases the VM action lock without transfer. | Source, unchanged. | `aborted`. |
| The operator aborts before commit and source stop | Atlas requests abort. Metal removes destination data and releases the source lock. | Source, with its original state. | `canceling`, then `aborted`. |
| The operator aborts after source stop, before commit | Metal removes destination resources, then restores the source before unlock. | Source resumes saved memory for memory mode. Disk-only mode applies the original desired state from disk. | `canceling`, then `aborted`. |
| The source stop reply is lost | Source unlock rejects the stopped source. Destination recovery switches to source restore. | Source reaches its original desired state before unlock. | `canceling` until rollback completes. |
| Source memory restore returns an error | Metal inspects the guest. A guest in its desired state keeps memory. Otherwise Metal cold-boots the disk. | Source reaches its original desired state. This also recovers sleeping VMs to running. | `canceling` until rollback completes. |
| A source cold boot runs, but pause fails | The next restore pass only pauses the running process. | Source runs temporarily, then pauses. | `canceling` until rollback completes. |
| Rollback cleanup, restore, or cold boot fails | Metal retains checkpoints and locks, then retries. | Atlas keeps source ownership. Runtime state depends on the failed step. | `canceling`. Metal phase `rollback`. |
| Failure causes the abort | Atlas preserves the failure code through cleanup. | Source, in its original desired state after recovery. | `canceling`, then `failed`. A client error alone permits `aborted`. |
| Metal refuses rollback with HTTP 409 | Atlas commits the destination and finishes. A disk-only destination refuses rollback once its guest runs, so an operator abort or the visibility timeout at `ready` cannot drop its writes. | Destination remains the owner. | `canceling`, then `finalizing`, then `completed`. |
| The operator aborts after commit | Atlas rejects abort and continues finish. Metal also rejects abort after finish starts. | Destination remains the owner. | Atlas user error. Metal HTTP 409, `conflict`. |
| Finish and abort requests compete at Metal | Metal accepts finish only from `ready`. The first accepted intent controls recovery. | Destination after finish, or source after abort. | A conflicting request returns HTTP 409, `conflict`. |
| Destination control contact stops for 15 minutes | Metal rolls back abandoned work, including failed transfers. Ready, finishing, and rollback states do not expire. | Source after successful rollback, in its original desired state. | Metal `rollback`, then `aborted`. Atlas needs contact to settle. |
| A pre-stop source has no contact for 15 minutes | Metal expires its lock only when no source stream runs. It restores disk limits and removes migration snapshots. | Source, with its current runtime state. | Source record `expired`. The same migration ID cannot restart it. |
| A source is stopped or a destination is ready | Metal does not expire these records automatically. | Source remains locked, or destination remains ready, until recovery continues. | Current migration status remains visible. |
| The destination host is lost for good after source stop | An operator runs **Dangerous Actions > Restore Source** on the migration. Atlas allows it only before commit and after the destination has not reported for 15 minutes. Metal starts and unlocks the source. If the destination host reports again within 30 days, Atlas discards its copy. | Source, in its original desired state. Writes the guest made on the destination after cutover are lost. | `failed`, error `destination_lost`. |

The **Abort Migration** button sends the record name. The server reads the latest record and locks the VM before the migration record. This avoids a stale form save while the worker records progress.

**Keep unfinished migration records** on both hosts and in Atlas. Use [Metal checkpoints and recovery](migration-engine.md) to inspect interrupted work.

## How do I read migration progress?

| Atlas status | Meaning |
| --- | --- |
| `scheduled` | Atlas waits for an eligible destination. |
| `preparing` | Atlas reserves the destination. Metal prepares the source. |
| `copying` | Metal copies disk snapshots. |
| `cutting_over` | Metal stops the source and copies final changes. |
| `starting` | Metal creates the destination network and applies VM state. |
| `finalizing` | Atlas commits ownership. Metal finishes activation and cleanup. |
| `canceling` | Metal removes destination resources and recovers the source. |
| `completed` | Atlas records destination ownership. Metal completes cleanup. |
| `failed` | Migration fails. A transfer failure reaches this status after rollback. |
| `aborted` | Cancellation and cleanup complete. |

`progress_percent` estimates lifecycle progress. Use transfer rows for copied MiB. Each row identifies a `Disk` or `Memory` transfer. A disk row shows the bytes received so far while it copies, so a stalled copy shows a flat byte count. Throughput is the copied MiB divided by the time since the row started. Retries update the same sequence row.

A memory row starts with the VM memory size. Its final total includes the verified state, memory, and metadata files.

Metal reports `memory_snapshot_status` as `not_started` before memory capture. The form shows this field only when `has_memory_snapshot` is selected. Hosts that omit this response field show no intermediate memory progress. Atlas stores a fallback reason in **Error Message** unless a definite migration failure takes precedence.

## How do I measure SSH downtime?

Run [benchmark_migration.py](../../atlas/vm/scripts/benchmark_migration.py) from the Frappe bench directory with its Python environment. Each round runs memory snapshot migration in both directions, then disk-only migration in both directions.

The VM must run on one specified host without an active migration. Disk-only migration cold-boots the guest.

```sh
env/bin/python apps/atlas/atlas/vm/scripts/benchmark_migration.py run \
  --site development.localhost --virtual-machine VM_ID \
  --host-a METAL_SERVER_A --host-b METAL_SERVER_B \
  --observer root@OBSERVER_HOST --guest-address STABLE_VM_IP \
  --output migration-timing.jsonl
```

The observer stays on one host and probes the same guest address throughout each move. Use a stable address that the observer can reach on both hosts. Each probe opens a new SSH connection. The default probe checks SSH key exchange without guest credentials.

For authenticated `ssh true` probes, pass `--identity-file` with an existing guest key path on the observer. The observer also needs a matching entry in its known-hosts file. The script does not install guest keys.

| Measurement | Meaning |
| --- | --- |
| JSONL output | JSON Lines records contain the migration ID, mode, direction, duration, and each SSH outage window. |
| `ssh_gap_seconds` | Time from the last successful SSH response before failure to the first successful response after recovery. |
| Duration clock | The observer uses its monotonic clock. Control connection latency does not affect these durations. |
| UTC timestamps | Coordinated Universal Time identifies the first failed probe and recovery. |
| Probe defaults | The interval is 0.25 seconds. Each probe has a 1-second timeout. |
| Outage total | The output retains each window and sums its gaps. Zero means the observer detects no outage. |

Gaps include probe intervals and SSH handshake time. They measure observed availability, rather than exact guest stop and resume times. Use `--rounds` to repeat comparisons.

The comparison stops after a migration failure, observer loss, timeout, or failure to recover the guest. It leaves unfinished migrations active. The script removes temporary observer files after each case.

::: details Source code and tests

| Source | Purpose |
| --- | --- |
| [Atlas migration service](../../atlas/vm/core/vm_migration.py) | selects, polls, commits, and finishes. |
| [VM module specification](../../atlas/vm/SPEC.md) | defines the `Virtual Machine Migration` record and resize rules. |
| [Metal migration manager](../../metal/internal/vm/migration/manager.go) | owns host records and locks. |
| [Destination transfer](../../metal/internal/vm/migration/transfer.go) | owns snapshot and cutover order. |
| [Metal stream](../../metal/internal/storage/migration_transfer.go) | carries ZFS data over TLS. |
| [Public allocation service](../../atlas/metal_server/core/public_ip_service.py) | moves direct addresses after commit. |
| [Atlas migration tests](../../atlas/vm/core/test_vm_migration.py) and [resize tests](../../atlas/vm/core/test_vm_resize.py) | Check regional state and retry. |

:::
