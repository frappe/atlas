# vm: virtual machine manager

For Go code, follow the repository [Go anti-pattern rules](../../../llm/go-code-review-guide.md).

[Metal specification](../../SPEC.md) · overview: [Metal reconciliation](../../../docs/compute/reconciliation.md)

## Purpose

This package owns VM records, state transitions, and reconciliation. Host packages implement runtime, network, storage, and snapshot operations through small interfaces declared here.

## Request flow

```mermaid
flowchart TB
    Request[API request] --> Desired[(Desired record)]
    Desired --> Reconcile[Reconcile pass]
    Reconcile --> Host[Runtime, network, storage, traffic]
    Host --> Observed[(Observed record)]
```

- The desired generation rises only for a real desired change.
- The restart generation rises for each accepted restart.

## Records

```text
machines/<id>/config.json   desired state and specification
machines/<id>/status.json   observed state and operation progress
machines/<id>/metrics/     seven days of daily VM usage files
```

- The create fingerprint excludes signed image URLs.
- A firewall change increases the specification generation.
- `cpu_millicores` accepts 100 through 32000. Firecracker receives `ceil(cpu_millicores / 1000)` vCPUs.
- A `sleep_after_idle_seconds` change does not change `SpecificationGeneration`.
- Every read and write validates a record. An unreadable record takes only its own VM out of management; `List` returns its identifier separately. metald does not repair or remove an invalid record.
- A record format change ships a patch in `internal/patches`. See [Change stored state with a patch](../../../docs/develop/metal.md#change-stored-state-with-a-patch).

## Compute rules

`Information` owns the compute rules. Host capacity and CPU pinning use the same methods, so they count the same VMs and the same CPU.

| Method | Returns |
| --- | --- |
| `IsUsingCompute` | True when the VM runs, pauses or boots. A sleeping VM holds no CPU or memory. A VM that wakes by cold boot counts from the moment it is marked awake. |
| `CommittedCPUMillicores` | `baseline_cpu_millicores` for a burstable VM, otherwise `cpu_millicores`. |
| `HasDedicatedCPUs` | True for a VM with whole CPUs, no burst and no idle sleep: it gets CPUs of its own. Other VMs have shared CPUs. The class follows the configuration, not the state. |
| `VirtualCPUCount` | `ceil(cpu_millicores / 1000)`, the same count as `Specification.VirtualCPUCount`. |

## CPU pinning

`cpu_pinning.go` owns CPU pinning when `ManagerConfig.CPUPinning` is set.

- `PinForStart` runs from the launch, right before a unit starts. It counts the starting VM from its machine, not its records, so a waking VM counts. Only the starting VM's own pin can fail it.
- `PinCPUs` runs every minute from the [reconciler](../reconciler/SPEC.md) and writes only changed pins.
- `ClearCPUPins` runs once when metald starts with CPU pinning off, because a pin survives a unit restart. It pins each pinned VM to every online CPU. An empty pin would leave the last pinned VM on its old CPUs, because the kernel does not move a task when the slice drops its cpuset controller.
- Both methods count each VM of `RunTemporary`, such as a warm image build, from its specification. It runs in a pool until `RunTemporary` returns.
- One mutex covers every allocation and pin write. Neither method takes a VM lock, and no code takes a VM lock while it holds the mutex. The mutex comes before `allocationMutex`, which guards the temporary VMs.
- Pins of VMs in a pool are written before pins of VMs that own their CPUs, so pools shrink first.
- The strategy and the hard rules are in [vm/pinning](pinning/SPEC.md).

## Reconciliation

| Desired power state | Action |
| --- | --- |
| `running` | Start, resume, or restore. Stop after idle when configured. |
| `paused` | Start or restore, then pause. |
| `stopped` | Hard stop and delete saved state. |
| `destroyed` | Remove runtime, network, storage, and records. |

A record with `kind: "interface"` has only a network. `reconcileInterface` converges it with the process namespace and reports `running`. It has no runtime, storage, sleep or metrics. See [Virtual Interfaces](../../../docs/networking/virtual-interfaces.md).

Idle behavior is in [Sleepy VMs](../../../docs/compute/sleepy-vms.md).

`wake_admission.go` checks host memory before a sleeping VM wakes. `ManagerDependencies.AvailableMemory` supplies the memory, from `host.Service.AvailableMemoryMiB`. The `wakeAdmission` mutex orders checks. It owns two in-memory maps. One holds admitted wakes that have not written their awake state. The other holds early sleep requests, until `stopAfterIdle` saves the VM or keeps it awake. A held wake does not change the desired record, so its pending change stays. See [wake memory check](../../../docs/compute/sleepy-vms.md#wake-memory-check).

`sleep_state.go` owns `machines/<id>/sleep-state.json`, a mode `0600` record for one upload checkpoint and its artifact URLs. `sleep_transfer.go` uploads artifacts through a separate eight-worker reconciler and evicts local data only for the matching sleeping checkpoint. It persists the remote sleep state before eviction.

A per-VM transfer lock serializes uploads. The operation lock protects staging and status updates, and is released while upload bytes move. Wake holds the operation lock through download and restore. Reconciliation skips a busy VM instead of waiting for its lock. `restoreSavedState` prepares remote artifacts for both deep sleep and coma before runtime restore. See [offloaded wake](../../../docs/compute/sleepy-vms.md#wake-an-offloaded-vm).

`OffloadSleepArtifacts` runs under the daemon-owned upload pool. `RestoreSleepState` reconciles sleeping VMs in a separate eight-worker pool. Normal VM reconciliation does not wait for either pool. Sleep reconciliation preserves upload phases while the checkpoint still matches. A stop, restart, shape change, or destruction can proceed without acquiring the transfer lock. A late upload failure cannot replace a wake or stop result.

Upload completion cannot evict artifacts after migration takes the VM's source lock.

Start and traffic requests increase the desired generation for a sleeping VM. A pending generation prevents further offload and tells reconciliation to restore instead of rearming sleep. The request survives daemon restart. Duplicate pending starts do not wait for the restore lock or add another generation.

The existing VM response adds optional `upload_percent` to each artifact under `observed.sleep_snapshot.memory` and `.disk`. It is absent before HTTP upload and after a failed transfer ends. Active uploads report 0 through 99 from compressed bytes read by HTTP. Only an acknowledged artifact reports 100.

`SleepUploadProgress` counters belong to the active transfer, reset on each retry, and are never written to records. `observed.phase` distinguishes `prepare-sleep-memory`, `compress-sleep-memory`, and `upload-sleep-memory`, with matching disk phases. Live progress does not replace a wake operation's phase.

[Sleep-state tests](sleep_state_test.go) check partial selection, eviction retries, a wake during upload, request-triggered wake, and URL refresh after a failed download.

- A valid saved state is authoritative when Firecracker is stopped.
- A saved state beside a running Firecracker process is stale and is deleted.
- Wake restore failures reuse `recoverFailedRestore` in `migration_state.go`. `sleep_restore_test.go` checks fallback, cancellation, missing disks, and retries after daemon restart. See [wake recovery](../../../docs/compute/sleepy-vms.md#wake-an-offloaded-vm).
- A restart or machine shape change deletes the saved state.
- Traffic restore takes the per-VM lock. A stale or duplicate event has no effect.
- The phase and operation ID are written before each host call.
- Destroy records progress per resource, so an interrupted destroy resumes.

## Rescue mode

The handbook owns [rescue mode](../../../docs/compute/rescue.md). `Specification.RescueImage` selects the next cold boot. `ObservedRecord.IsInRescueMode` reports the last boot, from `Runtime.IsInRescueMode`. Manager methods call `assertNotInRescueMode` for each change that the mode rejects.

## Migration

The migration lifecycle lives in [internal/vm/migration/SPEC.md](migration/SPEC.md). This package does not import that package.

- The daemon injects a `MigrationGuard` with `SetMigrationGuard`.
- Without a guard, no VM is migrating.
- `migration_sleep.go` exposes `SleepMigration` and captures and applies an acknowledged checkpoint without runtime calls. `SleepCheckpoint.SourceUserID` supplies the original identity for installation on a later wake.

## Boundaries

- Host packages implement `Runtime`, `Network`, `Storage`, and `Snapshots`.
- `RuntimeUsage` carries a runtime's CPU time, memory, and disk I/O to the VM metrics sampler.
- `Specification.CPUBurst` holds the [CPU burst settings](../../../docs/compute/index.md#set-cpu-burst). Like the idle timeout, a change does not raise `SpecificationGeneration`. The fields are omitted when empty, so records of other VMs do not change.
- `sliding_window_usage.go` owns `Manager.RecordMetrics` and the in-memory average. Each burstable VM has a fixed-size ring sized for its own window. The metrics sampler calls `RecordMetrics` after each stored record. It adds the sample to the ring, or fills the ring from the optional `ManagerDependencies.Metrics` store after a metald restart or a window change. A fill reads from one sample interval before the window start. The average reads only memory. One mutex guards all rings and is never held during a disk read. A VM that stops being burstable or has no desired record loses its ring at the next sweep. Destroy and `MigrationHost.RemoveVirtualMachineRecords` drop it at once. See [average CPU use over a window](../../../docs/compute/index.md#average-cpu-use-over-a-window). `sliding_window_usage_test.go` checks the ring order, the pair rules, the window filter, idle missing history and down time, the fill from the store, and window changes.
- `cpu_burst.go` owns `Manager.LimitCPUBursts`. It sets the runtime CPU limit of each running burstable VM from its sliding window average. It takes the VM operation lock with `TryLock` and skips a migrating VM. The runtime CPU quota is the limit state. A VM without samples in memory keeps its limit. `Manager.ResetCPUBurst` stores `DesiredRecord.CPUBurstResetAt`, and the average ignores older samples. `Manager.CPUBurstStatus` reads the settings, the average, and the runtime limit without a lock. See [set CPU burst](../../../docs/compute/index.md#set-cpu-burst). `cpu_burst_test.go` checks the limit rule, the job, resets, and the status.
- The daemon traffic listener passes each `traffic.Event` to `Manager.RestoreAfterTraffic`, then wakes the restore reconciler.
- `WarmImageBuilder` creates shared start artifacts. It does not use the saved state of an idle VM.

## Related

- [internal/firecracker/SPEC.md](../firecracker/SPEC.md) implements `Runtime`.
- [internal/storage/SPEC.md](../storage/SPEC.md) implements `Storage` and `Snapshots`.
- [internal/network/SPEC.md](../network/SPEC.md) implements `Network` and owns packet tracking.
- [internal/reconciler/SPEC.md](../reconciler/SPEC.md) drives reconciliation.
