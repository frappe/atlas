package pinning

import (
	"cmp"
	"errors"
	"slices"
)

// Greedy places VMs with dedicated CPUs one at a time, largest first, then gives each VM with
// shared CPUs the least loaded pool. It keeps the hard rules but is not optimal: it is for testing.
type Greedy struct{}

// Allocate implements Strategy.
func (Greedy) Allocate(request Request) (Allocation, error) {
	host := newHostState(request)

	var dedicated, shared []VirtualMachine
	for _, virtualMachine := range request.VirtualMachines {
		if virtualMachine.HasDedicatedCPUs {
			dedicated = append(dedicated, virtualMachine)
		} else {
			shared = append(shared, virtualMachine)
		}
	}

	// A VM with dedicated CPUs that does not fit runs in a pool, so every VM stays pinned.
	allocation, inPool := host.placeDedicated(dedicated)
	if err := host.assignShared(append(shared, inPool...), allocation); err != nil {
		return nil, err
	}

	return allocation, nil
}

// hostState is the free CPUs and the memory room of the host during one Allocate call.
type hostState struct {
	// groups are in topology order: node, then cache ID.
	groups []cacheGroupState

	// nodeOf maps each CPU to its node.
	nodeOf map[int]int

	// memoryRoomMiB is the memory left for VMs on each node, by node ID.
	memoryRoomMiB map[int]int

	// dedicated are the CPUs given to VMs with dedicated CPUs.
	dedicated map[int]bool

	// reserved are the host's CPUs: never dedicated, always in a pool.
	reserved map[int]bool
}

// cacheGroupState is the cores of one cache group.
type cacheGroupState struct {
	nodeID int
	cores  [][]int
}

// newHostState builds the state from the request, with every non-reserved CPU free.
func newHostState(request Request) *hostState {
	host := &hostState{
		nodeOf:        map[int]int{},
		memoryRoomMiB: map[int]int{},
		dedicated:     map[int]bool{},
		reserved:      request.ReservedCPUs(),
	}

	totalMemoryMiB := 0
	for _, node := range request.Topology.Nodes {
		totalMemoryMiB += node.MemoryMiB
	}

	for _, node := range request.Topology.Nodes {
		// The host reserve is spread over the nodes in proportion to their memory.
		host.memoryRoomMiB[node.ID] = node.MemoryMiB
		if totalMemoryMiB > 0 {
			host.memoryRoomMiB[node.ID] -= request.ReservedMemoryMiB * node.MemoryMiB / totalMemoryMiB
		}

		for _, group := range node.CacheGroups {
			state := cacheGroupState{nodeID: node.ID}
			for _, core := range group.Cores {
				state.cores = append(state.cores, core.CPUs)
				for _, cpu := range core.CPUs {
					host.nodeOf[cpu] = node.ID
				}
			}
			host.groups = append(host.groups, state)
		}
	}

	return host
}

// isFree reports whether a VM with dedicated CPUs may take cpu.
func (host *hostState) isFree(cpu int) bool {
	return !host.dedicated[cpu] && !host.reserved[cpu]
}

// freeCount returns the free CPUs of group.
func (host *hostState) freeCount(group cacheGroupState) int {
	count := 0
	for _, core := range group.cores {
		for _, cpu := range core {
			if host.isFree(cpu) {
				count++
			}
		}
	}

	return count
}

// placeDedicated gives each VM with dedicated CPUs CPUs of its own, and returns the VMs that do not fit.
func (host *hostState) placeDedicated(virtualMachines []VirtualMachine) (Allocation, []VirtualMachine) {
	allocation := Allocation{}

	// ID order makes the result repeatable: when 2 VMs claim the same CPUs, the lower ID keeps them.
	sorted := slices.Clone(virtualMachines)
	slices.SortFunc(sorted, func(first, second VirtualMachine) int { return cmp.Compare(first.ID, second.ID) })

	var unplaced []VirtualMachine
	for _, virtualMachine := range sorted {
		if !host.canKeep(virtualMachine) {
			unplaced = append(unplaced, virtualMachine)
			continue
		}
		cpus := slices.Sorted(slices.Values(virtualMachine.CurrentCPUs))
		host.claim(virtualMachine, cpus)
		allocation[virtualMachine.ID] = cpus
	}

	// The largest VMs go first, while large holes are still free.
	slices.SortStableFunc(unplaced, func(first, second VirtualMachine) int {
		return cmp.Compare(second.VirtualCPUCount, first.VirtualCPUCount)
	})
	var inPool []VirtualMachine
	for _, virtualMachine := range unplaced {
		cpus := host.takeDedicated(virtualMachine)
		if cpus == nil {
			inPool = append(inPool, virtualMachine)
			continue
		}
		host.claim(virtualMachine, cpus)
		allocation[virtualMachine.ID] = cpus
	}

	return allocation, inPool
}

// canKeep reports whether a VM's current CPUs are still free, distinct and on one node.
func (host *hostState) canKeep(virtualMachine VirtualMachine) bool {
	if len(virtualMachine.CurrentCPUs) == 0 || len(virtualMachine.CurrentCPUs) != virtualMachine.VirtualCPUCount {
		return false
	}

	nodeID, isKnown := host.nodeOf[virtualMachine.CurrentCPUs[0]]
	seen := map[int]bool{}
	for _, cpu := range virtualMachine.CurrentCPUs {
		cpuNodeID, isOnline := host.nodeOf[cpu]
		if !isKnown || !isOnline || cpuNodeID != nodeID || !host.isFree(cpu) || seen[cpu] {
			return false
		}
		seen[cpu] = true
	}

	return true
}

// claim marks cpus as dedicated to the VM and takes its memory from their nodes, in proportion to
// the CPUs on each node.
func (host *hostState) claim(virtualMachine VirtualMachine, cpus []int) {
	for _, cpu := range cpus {
		host.dedicated[cpu] = true
		host.memoryRoomMiB[host.nodeOf[cpu]] -= virtualMachine.MemoryMiB / len(cpus)
	}
}

// takeDedicated chooses free CPUs for one VM: one cache group, else one node, else the fewest nodes. It
// returns nil when the host has too few free CPUs.
func (host *hostState) takeDedicated(virtualMachine VirtualMachine) []int {
	need := virtualMachine.VirtualCPUCount

	var fittingGroups []fitCandidate
	for index, group := range host.groups {
		if host.freeCount(group) >= need {
			fittingGroups = append(fittingGroups, fitCandidate{nodeID: group.nodeID, hasDedicated: host.hasDedicated(group), order: index})
		}
	}
	if len(fittingGroups) > 0 {
		best := slices.MinFunc(fittingGroups, func(first, second fitCandidate) int { return host.compareFit(first, second, virtualMachine) })
		return host.takeFromGroups([]int{best.order}, need)
	}

	nodeIDs := host.nodeIDs()
	var fittingNodes []fitCandidate
	for _, nodeID := range nodeIDs {
		if host.nodeFreeCount(nodeID) >= need {
			fittingNodes = append(fittingNodes, fitCandidate{nodeID: nodeID, hasDedicated: host.nodeHasDedicated(nodeID), order: nodeID})
		}
	}
	if len(fittingNodes) > 0 {
		best := slices.MinFunc(fittingNodes, func(first, second fitCandidate) int { return host.compareFit(first, second, virtualMachine) })
		return host.takeFromGroups(host.groupIndexesByFreeCount([]int{best.nodeID}), need)
	}

	return host.takeAcrossNodes(virtualMachine, nodeIDs)
}

// fitCandidate is a cache group or a node with enough free CPUs for a VM.
type fitCandidate struct {
	nodeID       int
	hasDedicated bool

	// order is the group index or the node ID: lower is further left.
	order int
}

// takeAcrossNodes takes CPUs from the nodes with the most free CPUs first, so the VM spans the fewest nodes.
func (host *hostState) takeAcrossNodes(virtualMachine VirtualMachine, nodeIDs []int) []int {
	totalFree := 0
	for _, nodeID := range nodeIDs {
		totalFree += host.nodeFreeCount(nodeID)
	}
	if totalFree < virtualMachine.VirtualCPUCount {
		return nil
	}

	slices.SortStableFunc(nodeIDs, func(first, second int) int {
		return cmp.Compare(host.nodeFreeCount(second), host.nodeFreeCount(first))
	})

	return host.takeFromGroups(host.groupIndexesByFreeCount(nodeIDs), virtualMachine.VirtualCPUCount)
}

// compareFit orders 2 candidates for a VM: memory fits, then already has dedicated CPUs, then leftmost.
func (host *hostState) compareFit(first, second fitCandidate, virtualMachine VirtualMachine) int {
	return cmp.Or(
		cmp.Compare(host.memoryMisfit(first.nodeID, virtualMachine), host.memoryMisfit(second.nodeID, virtualMachine)),
		cmp.Compare(isNotUsed(first.hasDedicated), isNotUsed(second.hasDedicated)),
		cmp.Compare(first.order, second.order),
	)
}

// isNotUsed is 0 for a candidate that already has dedicated CPUs and 1 otherwise.
func isNotUsed(hasDedicated bool) int {
	if hasDedicated {
		return 0
	}

	return 1
}

// hasDedicated reports whether a VM already holds a CPU of group.
func (host *hostState) hasDedicated(group cacheGroupState) bool {
	for _, core := range group.cores {
		for _, cpu := range core {
			if host.dedicated[cpu] {
				return true
			}
		}
	}

	return false
}

// nodeHasDedicated reports whether a VM already holds a CPU of the node.
func (host *hostState) nodeHasDedicated(nodeID int) bool {
	for _, group := range host.groups {
		if group.nodeID == nodeID && host.hasDedicated(group) {
			return true
		}
	}

	return false
}

// memoryMisfit is 0 when the VM's memory fits the node and 1 when it does not.
func (host *hostState) memoryMisfit(nodeID int, virtualMachine VirtualMachine) int {
	if host.memoryRoomMiB[nodeID] >= virtualMachine.MemoryMiB {
		return 0
	}

	return 1
}

// nodeIDs returns the IDs of the nodes that have CPUs, in topology order.
func (host *hostState) nodeIDs() []int {
	var nodeIDs []int
	for _, group := range host.groups {
		if !slices.Contains(nodeIDs, group.nodeID) {
			nodeIDs = append(nodeIDs, group.nodeID)
		}
	}

	return nodeIDs
}

// nodeFreeCount returns the free CPUs of a node.
func (host *hostState) nodeFreeCount(nodeID int) int {
	count := 0
	for _, group := range host.groups {
		if group.nodeID == nodeID {
			count += host.freeCount(group)
		}
	}

	return count
}

// groupIndexesByFreeCount returns the groups of the nodes in node order, with the groups of each
// node ordered by most free CPUs first, so a VM spans the fewest groups.
func (host *hostState) groupIndexesByFreeCount(nodeIDs []int) []int {
	var indexes []int
	for _, nodeID := range nodeIDs {
		var nodeIndexes []int
		for index, group := range host.groups {
			if group.nodeID == nodeID {
				nodeIndexes = append(nodeIndexes, index)
			}
		}
		slices.SortStableFunc(nodeIndexes, func(first, second int) int {
			return cmp.Compare(host.freeCount(host.groups[second]), host.freeCount(host.groups[first]))
		})
		indexes = append(indexes, nodeIndexes...)
	}

	return indexes
}

// takeFromGroups takes need free CPUs from the groups in order. The caller checked that they hold enough.
func (host *hostState) takeFromGroups(groupIndexes []int, need int) []int {
	var cpus []int
	for _, index := range groupIndexes {
		taken := host.take(host.groups[index], min(need-len(cpus), host.freeCount(host.groups[index])))
		cpus = append(cpus, taken...)
	}
	slices.Sort(cpus)

	return cpus
}

// take takes count free CPUs from group, from the left, and marks them dedicated.
func (host *hostState) take(group cacheGroupState, count int) []int {
	var cpus []int
	takeFree := func(core []int, limit int) {
		for _, cpu := range core {
			if len(cpus) < limit && host.isFree(cpu) {
				cpus = append(cpus, cpu)
				host.dedicated[cpu] = true
			}
		}
	}

	// Whole cores first. An odd last CPU then takes the free half of a split core, so 2 one-vCPU VMs
	// share a core instead of each leaving a sibling to the pool.
	for _, core := range group.cores {
		if host.isWholeFree(core) && len(cpus)+len(core) <= count {
			takeFree(core, count)
		}
	}
	for _, core := range group.cores {
		if !host.isWholeFree(core) {
			takeFree(core, count)
		}
	}
	for _, core := range group.cores {
		takeFree(core, count)
	}

	return cpus
}

// isWholeFree reports whether every CPU of core is free.
func (host *hostState) isWholeFree(core []int) bool {
	for _, cpu := range core {
		if !host.isFree(cpu) {
			return false
		}
	}

	return true
}

// pool is the CPUs of one node that no VM with dedicated CPUs holds. VMs with shared CPUs float over it.
type pool struct {
	nodeID int
	cpus   []int

	// guaranteedMillicores and burstMillicores are the load of the VMs assigned so far.
	guaranteedMillicores, burstMillicores int
}

// pools returns one pool for each node with a CPU that no VM with dedicated CPUs holds, in node order.
func (host *hostState) pools() []*pool {
	var pools []*pool
	for _, nodeID := range host.nodeIDs() {
		nodePool := &pool{nodeID: nodeID}
		for _, group := range host.groups {
			if group.nodeID != nodeID {
				continue
			}
			for _, core := range group.cores {
				for _, cpu := range core {
					if !host.dedicated[cpu] {
						nodePool.cpus = append(nodePool.cpus, cpu)
					}
				}
			}
		}
		if len(nodePool.cpus) > 0 {
			slices.Sort(nodePool.cpus)
			pools = append(pools, nodePool)
		}
	}

	return pools
}

// assignShared gives each VM with shared CPUs the CPUs of one pool.
func (host *hostState) assignShared(virtualMachines []VirtualMachine, allocation Allocation) error {
	if len(virtualMachines) == 0 {
		return nil
	}

	pools := host.pools()
	if len(pools) == 0 {
		return errors.New("no shared CPUs are left: every CPU is dedicated or reserved, and VMs with shared CPUs need a pool")
	}
	widest := slices.MaxFunc(pools, func(first, second *pool) int { return cmp.Compare(len(first.cpus), len(second.cpus)) })

	sorted := slices.Clone(virtualMachines)
	slices.SortFunc(sorted, func(first, second VirtualMachine) int {
		return cmp.Or(cmp.Compare(second.GuaranteedMillicores, first.GuaranteedMillicores), cmp.Compare(first.ID, second.ID))
	})

	for _, virtualMachine := range sorted {
		if virtualMachine.VirtualCPUCount > len(widest.cpus) {
			allocation[virtualMachine.ID] = host.assignToEveryPool(pools, virtualMachine)
			continue
		}

		best := slices.MinFunc(pools, func(first, second *pool) int { return host.comparePools(first, second, virtualMachine) })
		best.guaranteedMillicores += virtualMachine.GuaranteedMillicores
		best.burstMillicores += virtualMachine.BurstMillicores
		host.memoryRoomMiB[best.nodeID] -= virtualMachine.MemoryMiB
		allocation[virtualMachine.ID] = slices.Clone(best.cpus)
	}

	return nil
}

// assignToEveryPool gives a VM wider than every pool all pools, and spreads its load and memory over
// them in proportion to their CPUs.
func (host *hostState) assignToEveryPool(pools []*pool, virtualMachine VirtualMachine) []int {
	var cpus []int
	for _, nodePool := range pools {
		cpus = append(cpus, nodePool.cpus...)
	}

	for _, nodePool := range pools {
		nodePool.guaranteedMillicores += virtualMachine.GuaranteedMillicores * len(nodePool.cpus) / len(cpus)
		nodePool.burstMillicores += virtualMachine.BurstMillicores * len(nodePool.cpus) / len(cpus)
		host.memoryRoomMiB[nodePool.nodeID] -= virtualMachine.MemoryMiB * len(nodePool.cpus) / len(cpus)
	}
	slices.Sort(cpus)

	return cpus
}

// comparePools orders 2 pools for a VM by the rules, best first.
func (host *hostState) comparePools(first, second *pool, virtualMachine VirtualMachine) int {
	// Loads per CPU compare by cross-multiplying, a/x < b/y as a*y < b*x, so nothing rounds.
	return cmp.Or(
		cmp.Compare(host.memoryMisfit(first.nodeID, virtualMachine), host.memoryMisfit(second.nodeID, virtualMachine)),
		cmp.Compare(widthMisfit(first, virtualMachine), widthMisfit(second, virtualMachine)),
		cmp.Compare((first.guaranteedMillicores+virtualMachine.GuaranteedMillicores)*len(second.cpus),
			(second.guaranteedMillicores+virtualMachine.GuaranteedMillicores)*len(first.cpus)),
		cmp.Compare((first.burstMillicores+virtualMachine.BurstMillicores)*len(second.cpus),
			(second.burstMillicores+virtualMachine.BurstMillicores)*len(first.cpus)),
		cmp.Compare(host.currentPoolMisfit(first, virtualMachine), host.currentPoolMisfit(second, virtualMachine)),
		cmp.Compare(second.nodeID, first.nodeID),
	)
}

// widthMisfit is 0 when the pool has a CPU for each vCPU of the VM and 1 when it does not.
func widthMisfit(nodePool *pool, virtualMachine VirtualMachine) int {
	if len(nodePool.cpus) >= virtualMachine.VirtualCPUCount {
		return 0
	}

	return 1
}

// currentPoolMisfit is 0 when the pool is on the node of the VM's current CPUs and 1 otherwise.
func (host *hostState) currentPoolMisfit(nodePool *pool, virtualMachine VirtualMachine) int {
	if len(virtualMachine.CurrentCPUs) == 0 {
		return 1
	}

	if nodeID, isOnline := host.nodeOf[virtualMachine.CurrentCPUs[0]]; isOnline && nodeID == nodePool.nodeID {
		return 0
	}

	return 1
}
