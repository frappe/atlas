# Metal daemon and API

`metald` is the process on a physical host that accepts Atlas VM requests and applies them to host resources. It also coordinates migration with other Metal hosts. [Work on Metal](../develop/metal.md) maps the Go packages. This page explains the running process.

## Three connection roles

```mermaid
flowchart LR
    A[Atlas app] -->|control API| M[metald]
    D[Destination Metal] -->|coordination API| M
    M -->|snapshot stream| D
    M --> H[VM records and host resources]
```

| Connection | Used for | Who can call it |
| --- | --- | --- |
| Control API | VM changes, snapshots, host sync, migration requests. | Atlas client certificate with its pinned common name. |
| Coordination API | Calls between source and destination during migration. | A certificate from the regional authority. |
| Snapshot stream | Direct ZFS transfer between migration hosts. | One-shot mutual TLS with regional authority validation. |

The listeners separate Atlas control calls from host-to-host migration calls. The control listener accepts the pinned Atlas client identity. The coordination listener accepts regional node certificates without a pinned node common name.

Disk snapshots use a separate stream because they carry ZFS data rather than API messages. The control and coordination APIs use TLS 1.3. Read [Metal listener security](../interfaces/security.md#metal-listeners) before you expose an address.

The control listener uses the WireGuard address. The coordination listener and the snapshot stream use the migration network. By default, this is the host's private IPv4 address.

Migration traffic already uses TLS, so by default it skips WireGuard. This removes a second encryption layer and the smaller WireGuard MTU from large transfers.

To move migration traffic to WireGuard, follow these steps:

1. Click **Pause VM Migrations** in the Virtual Machine Migration list.
2. Wait until no migration is running.
3. Turn on **Migrate VM over WireGuard** in Atlas Settings, under Networking, and save.
4. Run **Upgrade Metald** on each Metal Server.
5. Click **Resume VM Migrations**.

Atlas refuses the change unless migrations are paused and none is running. Atlas uses the new network for the source address at once. Each host moves its listener at its upgrade. Until then, a migration from that host fails before the source locks.

The host firewall admits migration traffic on both networks, so a change needs no firewall update.

## What happens at startup

Run `metald serve` with `/var/lib/metal/metald.toml`, or pass `--config` for another file. Startup runs in this order:

1. Load TLS credentials, validate the snapshot bind address, and open the control and coordination listeners.
2. Prepare WG Mesh when enabled, create host directories, read the [host topology](#host-topology), and connect to systemd.
3. Open storage and adopt the consoles of running VM units and SSH console sessions.
4. Create the VM, host, migration, network, and API services.
5. Serve the listeners, start the background workers, and set the systemd status to `ready <version>`.

systemd keeps the control and coordination sockets open during a restart. The kernel queues new connections until `metald` accepts them.

The VM and migration workers check for work every five seconds. The image worker checks every hour. Relevant requests also wake workers. The [reconciliation guide](../compute/reconciliation.md) explains why a saved request can still be in progress.

::: info Console adoption affects guest survival
At startup, Metal compares running VM units with adopted console handles. If systemd cannot preserve those handles, a later `metald` exit can stop running guests. See [runtime recovery](../compute/runtime.md#limits-and-recovery) and [Metal operations](../operate/metal.md#vms-stop-when-metald-stops).
:::

## Host topology

The host topology is the layout of the CPUs and memory of the host. metald reads it from sysfs (the `/sys` file system, where the kernel shows hardware facts) at each start, after the patches run. [CPU pinning](../compute/runtime.md#cpu-pinning) uses it.

The topology has 4 levels:

| Level | Meaning |
| --- | --- |
| NUMA node | A group of CPUs and the memory attached to them. Memory on another node is slower to reach. The topology records the total memory of each node, not its free memory. |
| L3 cache group | The cores of one node that share one L3 cache, the largest CPU cache. |
| Core | One physical core. |
| CPU | One SMT sibling (hardware thread) of a core. A core has 2 CPUs when SMT is on and 1 CPU when SMT is off. |

Offline CPUs are not in the topology. A node with memory and no CPUs, such as a CXL memory device, has its memory and no cache groups.

The ID of a cache group is the kernel's L3 cache ID, the same ID that `lscpu -e=CPU,NODE,CORE,CACHE` shows last in its `CACHE` column. The ID is unique only in its node. With Sub-NUMA Clustering, a BIOS mode that splits one socket into 2 nodes, the 2 nodes share one L3 cache. Each node then has its own group, and the 2 groups have the same ID. Use the node ID and the cache ID together to identify a group.

metald logs the topology on one line:

```json
{"level":"INFO","msg":"read the host topology","topology":{"nodes":[{"id":0,"memory_mib":31889,"cache_groups":[{"id":0,"cores":[{"cpus":[0,8]},{"cpus":[2,10]}]}]}]}}
```

A read fails when an online CPU is not in exactly one core of one node, or when a CPU has no L3 cache. A failed read gives no topology, not a partial one.

After a failed read, metald logs `could not read the host topology; trying again` with the error and reads again after 1 second. When the second read also fails, metald logs `metald starts without the host topology` and continues to start.

## Find a listener or record

| Setting | Default | What to check |
| --- | --- | --- |
| Control address | `127.0.0.1:8080` | Installation binds the host WireGuard address. See [Atlas access to hosts](host-access.md). A Unix socket is also accepted. |
| Coordination address | `127.0.0.1:9001` | Installation and `upgrade_metald` bind the host address on the migration network. |
| Snapshot ports | `9100` to `9199` | Bind on the coordination host address, not a wildcard. |
| `base_dir` | `/var/lib/metal` | Holds VM records and host state. |
| `zfs.pool` | `metal` | Names the pool Metal uses. Installation selects its device. |

The CA, server certificate, private key, and Atlas client common name are required at startup, even if the default TOML file is absent. The [metald specification](../../metal/cmd/metald/SPEC.md) lists the remaining configuration keys.

## Follow a request or failure

The [Atlas to Metal contract](../interfaces/metal-contract.md) defines request, retry, unit, and error rules. The [Metal API reference](/api/metal/) lists routes and schemas. Use the request ID in the response to find local logs. Operation IDs connect later host work to the original change.

`POST /v1/sync` replaces managed host policy and reports capacity and VM states. It is not a guest health check. The [host sync guide](host-sync.md) explains its inputs and freshness.

Metal hides command output and secrets in public errors. Read host logs and the VM's observed phase when an accepted request does not finish. The [console guide](../compute/console.md) explains the browser's WebSocket path and the difference between serial and SSH sessions.

## Restart after a failure

systemd restarts `metal.service` 5 seconds after it exits, with no start limit, so `metald` recovers by itself when its cause goes away. `metald` pings the systemd watchdog. If `metald` hangs for 60 seconds, systemd stops it and starts it again. VMs keep running during the restart.

## What shutdown stops

Shutdown stops listeners and workers, cancels uploads and migration streams, and closes owned connections within a bounded wait. It closes console WebSockets with code `1012` so `atlas-console` can reconnect. It does not stop VM units. Preserved console handles keep guests running.

::: details Source code and tests

- [Daemon composition](../../metal/cmd/metald/main.go) defines startup, listeners, and worker intervals.
- [Configuration](../../metal/cmd/metald/config.go) defines TOML defaults.
- [TLS rules](../../metal/cmd/metald/tls.go) define client certificate checks.
- [Shutdown](../../metal/cmd/metald/daemon.go) releases the daemon's resources.
- [TLS tests](../../metal/cmd/metald/tls_test.go) check certificate validation.

:::
