# How Metal runs a VM

Metal prepares the guest and controls it through Firecracker's local API. systemd owns the VM process.

Metal uses the [Frappe Firecracker build](https://github.com/frappe/firecracker/releases). It is upstream Firecracker with multi-buffer virtio-block requests on Sync drives. Its snapshots do not restore on an upstream binary. Metal matches the binary before each local restore, and Atlas matches it before each migration. Do not downgrade a host to an upstream binary while it holds a migrated sleep checkpoint, because Metal does not check that checkpoint's binary at wake.

## Start a guest

1. Prepare the disk and network.
2. Create the jail and serial console.
3. Start the `metal-vm@` systemd unit.
4. Wait for Firecracker's API socket, configure the machine, and start the guest.

Metal inspects systemd first: an inactive unit has no live Firecracker API.

### Cold and warm starts

**Shared warm memory works only for a first boot from a fresh disk clone, with the exact vCPU count and memory and a disk at least as large as the warm disk.** Later starts cold-boot the existing disk.

This rule prevents the [warm-memory disk corruption incident](../incidents/2026-09-24-guest-disk-corruption.md).

A warm start grows the clone to the VM disk size before the snapshot loads. Before resume, Metal refreshes the drive, so the guest sees the larger disk and gets its disk limits. The guest image grows its file system when the disk grows.

### Resource limits

Firecracker receives guest CPUs rounded up from the millicore entitlement. systemd applies the exact CPU quota. Firecracker drive limiters enforce disk throughput and IOPS.

### CPU pinning

CPU pinning binds each VM to a set of host CPUs, so its vCPUs stay close to its memory and its caches. It is off by default.

Run **Dangerous Actions > Enable CPU Pinning** on a Metal Server to turn it on for that host. The action sets the **Enable CPU Pinning** check and queues **Upgrade Metald**. Atlas then writes `cpu_pinning_enabled = true` into the `[firecracker]` section of `metald.toml` and restarts metald. **Disable CPU Pinning** reverses it. Atlas owns this line: install and upgrade remove it when the check is clear.

When CPU pinning is off, metald moves every pinned VM to every CPU when it starts. Running VMs move at once. A VM without a pin gets no write.

metald needs the [host topology](../region/metald.md#host-topology) to pin. Without it, metald logs `CPU pinning is off: the host topology is unavailable` and runs every VM unpinned.

A VM has dedicated CPUs when its `cpu_millicores` is whole CPUs, it is not burstable, and it has no idle sleep. It gets CPUs of its own. Every other VM has shared CPUs: it runs on the pool of its node, which holds every CPU of the node that no VM holds as dedicated. The host keeps `ceil(reserved_cpu_millicores / 1000)` CPUs that no VM gets as dedicated CPUs. These CPUs stay in a pool.

Dedicated CPUs are free of other VMs, not of host work. metald, ZFS, the Atlas VM and interrupts are not confined to the reserved CPUs. The kernel runs host work on an idle dedicated CPU, and on every CPU when the host is busy, so a VM with dedicated CPUs can see short delays under storage or network load.

Atlas can place more dedicated vCPUs on a host than it has CPUs outside the reserve. A VM with dedicated CPUs that does not fit then runs in a pool. VMs that already hold their CPUs keep them, so a VM that starts is usually the one that runs in a pool. This is the worst case since this shouldn't happen as the placement algorithm should ensure there are enough CPUs before placement.

A warm image build always runs in a pool, so it moves no other VM. metald counts it until the build ends, so its pool shrinks when another VM needs CPUs.

metald sets the pin, the systemd `AllowedCPUs` of the VM unit, at these times:

| When | What metald pins |
| --- | --- |
| Right before a unit starts: a boot, a wake, a restore or an incoming migration | Every VM, with the starting VM counted. The starting VM gets its pin last, while its unit is still stopped, so its memory lands on the node of its CPUs. |
| Every minute | Every VM that runs, pauses or boots. metald writes only the pins that changed. |

When the starting VM gets no pin, for example because VMs with shared CPUs have no pool left, metald logs `VM starts unpinned`, clears the last pin of the unit, and starts the VM on every CPU. A pass that cannot pin every VM logs `CPU pinning failed` and changes no pin.

A pin is a runtime property of the unit. It survives a unit restart and a metald restart, and a reboot clears it. A stopped unit keeps its last pin, which metald replaces before the next start. A unit that a person starts with `systemctl` uses its last pin until the next pass.

A new pin moves the threads of a running VM, not its memory. New pages go to the node of the new CPUs. Old pages stay on the old node until automatic NUMA balancing moves them. This kernel feature finds pages that a CPU on another node uses and moves them to that node, a little at a time.

On a host with more than one NUMA node, `install-metald.sh` sets `kernel.numa_balancing = 1` in `/etc/sysctl.d/99-metald.conf`. A host with one node keeps the kernel default, which is off, because the balancing scan has no other node to move pages to. A host that was installed before this setting keeps its kernel default. Check it with `sysctl kernel.numa_balancing`.

To check a pin on a host:

```sh
systemctl show -p AllowedCPUs metal-vm@<id>
grep Cpus_allowed_list /proc/$(systemctl show -p MainPID --value metal-vm@<id>)/status
```

`metald` logs `pinned VM CPUs` with the VM, its CPUs and its class for each pin it changes. The strategy and its rules are in the [pinning specification](../../metal/internal/vm/pinning/SPEC.md).

### Common CPU configuration

Metal selects a built-in Intel x86-64, AMD x86-64, or ARM64 CPU template at startup and applies it before every cold boot. `firecracker.cpu_template_file` overrides this selection with an explicit JSON file. See [guest CPU templates](cpu-templates.md) for the profiles, migration limits, validation, and snapshot upgrade requirements.

## Stop, pause, and restore a guest

Power requests accept `running`, `paused`, or `stopped`.

| Action | Saved state | Result |
| --- | --- | --- |
| Explicit stop | Removed. | Guest shutdown requested. Metal waits for the unit. |
| Automatic idle stop | Memory and device state saved under `machines/<id>/saved-state/`. | Desired state stays `running`. Observed state becomes `stopped`. |
| Guest-directed IPv4 or IPv6 traffic, except ICMP | Same VM state restored. | Idle VM wakes. |
| Restart or shape change | Removed. | Next start follows the normal boot path. |
| VM removal | Removed. | Guest resources are deleted. |

[Sleepy VMs](sleepy-vms.md) explains automatic idle stop and wake-up.

### Guest clock after a memory restore

A guest restored from memory keeps the wall clock of its snapshot. A warm image can be days old, and time sync needs network and a server reply before it corrects the clock. Until then, the guest rejects tokens that other services issued at the current time, and it expires its sessions and cache entries when the clock jumps.

Before every resume from memory, Metal writes the host wall clock to the guest metadata as `meta-data/host-time-unix-ms`. This applies to warm starts, saved-state wakes, and memory snapshot migrations. The guest `atlas-metadata.service` steps the clock forward to that time when the guest clock is more than 2 seconds behind it. It never steps the clock back. Time sync then corrects the remaining gap.

Images built before this change ignore the key and wait for time sync.

The host clock comes from `systemd-timesyncd`. `install-metald.sh` installs it in place of chrony and removes `networkd-dispatcher`, which chrony pulls in. `networkd-dispatcher` logs an error each time a VM link goes away before it can read the link. A host that was installed before this change keeps chrony until `install-metald.sh` runs again.

## Limits and recovery

### Daemon restart

Running guests survive only when systemd retains their console master descriptors and Metal adopts them. The installed unit uses systemd's file-descriptor store.

Without that store, daemon exit closes the consoles and stops the guests. Startup logs report how many running consoles Metal adopted.

### Failed restore

The runtime returns restore errors to the VM manager. The manager owns [wake recovery](sleepy-vms.md#wake-an-offloaded-vm), including cold-boot fallback. Metal never reuses shared warm memory with an existing disk.

::: details Source code and tests

- [Firecracker runtime](../../metal/internal/firecracker/runtime.go) owns guest launch and inspection.
- [Machine operations](../../metal/internal/firecracker/machine.go) distinguish first boot, cold boot, stop, and saved-state restore.
- [Memory snapshot launch](../../metal/internal/firecracker/launch.go) writes the restore metadata, including the host time.
- [Guest metadata agent](../../metal/internal/guestagent/metadata.go) steps the guest clock forward.
- [Console broker](../../metal/internal/console/serial_broker.go) manages serial PTYs.
- [Console adoption](../../metal/cmd/metald/main.go) checks the systemd descriptor store at startup.
- [Idle watcher](../../metal/internal/vm/idle_watcher.go) decides when to save or restore a guest.
- [Runtime tests](../../metal/internal/firecracker/machine_test.go) check start and stop behavior.

:::
