# topology: host CPU and memory layout

For Go code, follow the repository [Go anti-pattern rules](../../../../llm/go-code-review-guide.md).

[Metal specification](../../../SPEC.md) · Behavior: [host topology](../../../../docs/region/metald.md#host-topology)

## Purpose

Package `topology` reads the NUMA nodes, L3 cache groups, and cores of the host from sysfs. It imports only the standard library.

## Types

| Type | Holds |
| --- | --- |
| `Topology` | The nodes, sorted by ID. |
| `Node` | `ID`, `MemoryMiB` (the node `MemTotal`), and the cache groups, sorted by ID. |
| `CacheGroup` | The kernel L3 cache `ID` and the cores, sorted by their first CPU. |
| `Core` | The online SMT sibling CPUs, sorted. |

`Read(sysRoot)` builds a `Topology`. `cmd/metald` calls it with `/sys` and owns the retry. `Topology.CPUs` returns the online CPUs in topology order: node, cache group, core.

## Files read

| File under `sysRoot/devices/system` | Gives |
| --- | --- |
| `cpu/online` | The online CPUs. |
| `node/online` | The node IDs. |
| `node/nodeN/cpulist` | The CPUs of the node. |
| `node/nodeN/meminfo` | The `MemTotal` of the node. |
| `cpu/cpuX/topology/thread_siblings_list` | The CPUs of the core of X. |
| `cpu/cpuX/cache/index*/level` and `id` | The L3 cache ID of X, from the entry with level 3. |

## Invariants

- Each online CPU is in exactly one core. A CPU that no node lists, or that 2 nodes or cores list, is an error.
- Each CPU has a level 3 entry under `cache/index*`. A CPU without one is an error.
- An error returns an empty `Topology`, never a partial one.
- Node and sibling lists skip offline CPUs.
- A node ID and a cache ID together name a group. A cache ID alone is not unique.
- A memory-only node has an empty, not nil, `CacheGroups` list, so the log shows `[]`.

## Tests

`topology_test.go` builds small sysfs trees with `addNode` and `addCPU`. The cases copy real layouts: an interleaved dual-socket Xeon, a Ryzen with 2 L3 caches, Sub-NUMA Clustering, SMT off, and a memory-only node. The failure cases cover a CPU without an L3 cache, an online CPU without a node, and a core that spans 2 nodes.
