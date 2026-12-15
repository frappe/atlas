# pinning: CPU allocation for VMs

For Go code, follow the repository [Go anti-pattern rules](../../../../llm/go-code-review-guide.md).

[Metal specification](../../../SPEC.md) · Input: [host topology](../../host/topology/SPEC.md) · VM classes: [compute rules](../SPEC.md#compute-rules)

## Purpose

Package `pinning` chooses the CPUs of every VM on the host. A `Strategy` makes the choice. `Allocate` checks the result against the hard rules, so no strategy can break them. The package imports only `host/topology` and the standard library. The [VM manager](../SPEC.md#cpu-pinning) calls it with the `Greedy` strategy, which metald sets in `cpuPinningConfig`.

## Contract

| Type | Role |
| --- | --- |
| `VirtualMachine` | What a strategy knows about one VM that uses compute: its class, running vCPU count, memory, guaranteed and burst millicores, and current pin. |
| `Request` | The topology, the reserved CPU count and memory, and the VMs. A new input is a new field. |
| `Allocation` | The CPUs of each VM, by VM ID. |
| `Strategy` | One method: `Allocate(Request) (Allocation, error)`. |

`Request.ReservedCPUs` returns the last `ReservedCPUCount` CPUs in topology order (node, cache group, core). On an SMT host that is the last whole core.

## Hard rules

`Allocation.Validate` checks these rules. `Allocate` returns no allocation when one fails.

- Every VM in the request has a non-empty set of online CPUs, and the allocation has no other VMs.
- A VM with dedicated CPUs owns exactly its vCPU count of CPUs: no other VM and not the host holds one. `Allocation.DedicatedCPUOwners` returns these CPUs.
- A VM with dedicated CPUs runs in a pool only when the CPUs outside the reserve cannot hold it beside the VMs that own their CPUs.

## Add a strategy

Add a type in a new file that implements `Strategy`, and its tests. To use it, set it in `cpuPinningConfig` in `cmd/metald/main.go`. Run each test case through `Allocate`, so the contract checks it too. A strategy may fail only when it cannot keep the hard rules.

## Greedy

`Greedy` is for testing. It keeps the hard rules but is not optimal.

1. A VM with dedicated CPUs keeps its current pin when the CPUs are still online, free and distinct, even across nodes. When 2 VMs claim the same CPUs, the lower ID keeps them.
2. The other VMs with dedicated CPUs go largest first. Each takes one cache group, else one node, else the fewest nodes. Between candidates, it prefers a node where its memory fits, then a group or node that already has dedicated CPUs, then the leftmost. A VM that does not fit in the free CPUs runs in a pool, as a VM with shared CPUs.
3. Inside a group, a VM takes whole cores from the left. An odd last CPU takes the free half of a split core first.
4. Each node has one pool: every CPU of the node that no VM holds as dedicated, including the reserved CPUs.
5. Each VM with shared CPUs, largest guaranteed load first, joins the pool where its memory fits, then where it has a CPU for each vCPU, then with the lowest guaranteed and then burst load per CPU, then its current pool, then the rightmost. A VM wider than every pool gets all pools.

Node memory room is the node `MemTotal` minus its share of the reserved memory and the memory of the VMs placed there.

## Tests

`pinning_test.go` covers the contract with a strategy that returns a fixed allocation. `greedy_test.go` covers `Greedy` on small topologies: one cache group, one node, left and right order, odd vCPU counts, kept pins, the reserve, full hosts, pool load, wakes and wide VMs.
