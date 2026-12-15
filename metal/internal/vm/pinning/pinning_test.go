package pinning

import (
	"strings"
	"testing"

	"github.com/frappe/atlas/metal/internal/host/topology"
)

// nodeMemoryMiB is the memory of each node in the test hosts.
const nodeMemoryMiB = 16384

// newTopology builds a topology from nodes of cache groups of cores of CPUs. Cache IDs count up across the host.
func newTopology(nodes ...[][][]int) topology.Topology {
	var hostTopology topology.Topology
	cacheID := 0
	for nodeID, groups := range nodes {
		node := topology.Node{ID: nodeID, MemoryMiB: nodeMemoryMiB}
		for _, cores := range groups {
			group := topology.CacheGroup{ID: cacheID}
			for _, cpus := range cores {
				group.Cores = append(group.Cores, topology.Core{CPUs: cpus})
			}
			node.CacheGroups = append(node.CacheGroups, group)
			cacheID++
		}
		hostTopology.Nodes = append(hostTopology.Nodes, node)
	}
	return hostTopology
}

// twoNodeHost is 2 nodes, each one cache group of 4 SMT cores: node 0 holds CPUs 0-7, node 1 holds 8-15.
func twoNodeHost() topology.Topology {
	return newTopology(
		[][][]int{{{0, 1}, {2, 3}, {4, 5}, {6, 7}}},
		[][][]int{{{8, 9}, {10, 11}, {12, 13}, {14, 15}}},
	)
}

// dedicatedVM builds a VM with dedicated CPUs, 1 GiB of memory and no current CPUs.
func dedicatedVM(id string, virtualCPUCount int) VirtualMachine {
	return VirtualMachine{
		ID:                   id,
		HasDedicatedCPUs:     true,
		VirtualCPUCount:      virtualCPUCount,
		MemoryMiB:            1024,
		GuaranteedMillicores: virtualCPUCount * 1000,
		BurstMillicores:      virtualCPUCount * 1000,
	}
}

// sharedVM builds a VM with shared CPUs, 1 GiB of memory and no current CPUs. It can burst to all its vCPUs.
func sharedVM(id string, virtualCPUCount, guaranteedMillicores int) VirtualMachine {
	return VirtualMachine{
		ID:                   id,
		VirtualCPUCount:      virtualCPUCount,
		MemoryMiB:            1024,
		GuaranteedMillicores: guaranteedMillicores,
		BurstMillicores:      virtualCPUCount * 1000,
	}
}

// fixedStrategy returns the same allocation for every request, so a test can hand Allocate a bad one.
type fixedStrategy Allocation

// Allocate implements Strategy.
func (strategy fixedStrategy) Allocate(Request) (Allocation, error) {
	return Allocation(strategy), nil
}

// contractRequest is 2 nodes with 2 reserved CPUs (14 and 15), VMs a and b with 2 dedicated CPUs each,
// and VM s with shared CPUs.
func contractRequest() Request {
	return Request{
		Topology:         twoNodeHost(),
		ReservedCPUCount: 2,
		VirtualMachines:  []VirtualMachine{dedicatedVM("a", 2), dedicatedVM("b", 2), sharedVM("s", 1, 500)},
	}
}

// requireError fails the test unless err contains want.
func requireError(t *testing.T, err error, want string) {
	t.Helper()
	if err == nil || !strings.Contains(err.Error(), want) {
		t.Fatalf("error = %v, want one that contains %q", err, want)
	}
}

// TestAllocateRejectsAVMWithoutCPUs checks that every VM in the request must get CPUs: a missing VM
// and a VM with an empty set are both errors.
func TestAllocateRejectsAVMWithoutCPUs(t *testing.T) {
	_, err := Allocate(fixedStrategy{"a": {0, 1}, "b": {2, 3}}, contractRequest())
	requireError(t, err, "the allocation has 2 VMs, the request has 3")

	_, err = Allocate(fixedStrategy{"a": {0, 1}, "b": {2, 3}, "s": {}}, contractRequest())
	requireError(t, err, "vm s has no CPUs")
}

// TestAllocateRejectsSharedDedicatedCPUs checks that 2 VMs with dedicated CPUs never share a CPU.
func TestAllocateRejectsSharedDedicatedCPUs(t *testing.T) {
	_, err := Allocate(fixedStrategy{"a": {0, 1}, "b": {1, 2}, "s": {8}}, contractRequest())

	requireError(t, err, "vm a runs in a pool, but the host has 14 free CPUs for its 2 dedicated CPUs")
}

// TestAllocateRejectsADedicatedReservedCPU checks that a VM with dedicated CPUs never gets a CPU
// reserved for the host.
func TestAllocateRejectsADedicatedReservedCPU(t *testing.T) {
	_, err := Allocate(fixedStrategy{"a": {0, 1}, "b": {14, 15}, "s": {8}}, contractRequest())

	requireError(t, err, "vm b runs in a pool, but the host has 12 free CPUs for its 2 dedicated CPUs")
}

// TestAllocateRejectsASharedVMOnADedicatedCPU checks that a VM with shared CPUs never runs on a CPU
// that another VM holds as dedicated.
func TestAllocateRejectsASharedVMOnADedicatedCPU(t *testing.T) {
	_, err := Allocate(fixedStrategy{"a": {0, 1}, "b": {2, 3}, "s": {3, 4}}, contractRequest())

	requireError(t, err, "vm b runs in a pool, but the host has 12 free CPUs for its 2 dedicated CPUs")
}

// TestAllocateReturnsNoAllocationOnAFailedCheck checks that a strategy's bad result never reaches the
// caller, so no caller can apply part of it.
func TestAllocateReturnsNoAllocationOnAFailedCheck(t *testing.T) {
	allocation, err := Allocate(fixedStrategy{"a": {0, 1}, "b": {1, 2}, "s": {8}}, contractRequest())

	if err == nil || allocation != nil {
		t.Fatalf("Allocate() = %v, %v, want no allocation and an error", allocation, err)
	}
}
