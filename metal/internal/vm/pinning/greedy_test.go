package pinning

import (
	"slices"
	"testing"

	"github.com/frappe/atlas/metal/internal/host/topology"
)

// twoCacheGroupHost is one node with 2 cache groups of 3 SMT cores, like a Ryzen 3600: CPUs 0-11.
func twoCacheGroupHost() topology.Topology {
	return newTopology([][][]int{
		{{0, 6}, {1, 7}, {2, 8}},
		{{3, 9}, {4, 10}, {5, 11}},
	})
}

// fourCacheGroupHost is 2 nodes, each 2 cache groups of 2 SMT cores: node 0 holds CPUs 0-7, node 1 holds 8-15.
func fourCacheGroupHost() topology.Topology {
	return newTopology(
		[][][]int{{{0, 1}, {2, 3}}, {{4, 5}, {6, 7}}},
		[][][]int{{{8, 9}, {10, 11}}, {{12, 13}, {14, 15}}},
	)
}

// mustAllocate runs the greedy strategy through Allocate, so the contract checks every case too,
// and fails the test on an error.
func mustAllocate(t *testing.T, hostTopology topology.Topology, reservedCPUCount int, virtualMachines ...VirtualMachine) Allocation {
	t.Helper()
	request := Request{Topology: hostTopology, ReservedCPUCount: reservedCPUCount, VirtualMachines: virtualMachines}
	allocation, err := Allocate(Greedy{}, request)
	if err != nil {
		t.Fatal(err)
	}
	return allocation
}

// requireCPUs fails the test unless the VM got exactly want.
func requireCPUs(t *testing.T, allocation Allocation, id string, want ...int) {
	t.Helper()
	if !slices.Equal(allocation[id], want) {
		t.Fatalf("vm %s CPUs = %v, want %v", id, allocation[id], want)
	}
}

// TestDedicatedCPUsStayInOneCacheGroup checks that a VM that fits one cache group gets only that
// group's CPUs, as whole cores from the left.
func TestDedicatedCPUsStayInOneCacheGroup(t *testing.T) {
	allocation := mustAllocate(t, twoCacheGroupHost(), 0, dedicatedVM("a", 4))

	requireCPUs(t, allocation, "a", 0, 1, 6, 7)
}

// TestDedicatedCPUsStayOnOneNode checks that a VM larger than a cache group but not a node spans
// groups of one node, never 2 nodes, and that the next VM fills the group the first one started.
func TestDedicatedCPUsStayOnOneNode(t *testing.T) {
	allocation := mustAllocate(t, fourCacheGroupHost(), 0, dedicatedVM("a", 2), dedicatedVM("b", 6))

	requireCPUs(t, allocation, "b", 0, 1, 2, 3, 4, 5)
	requireCPUs(t, allocation, "a", 6, 7)
}

// TestDedicatedCPUsFillFromTheLeftAndPoolsFromTheRight checks that dedicated CPUs start at the lowest
// CPU, and that the pool and the reserved CPUs (5 and 11) take the rest on the right.
func TestDedicatedCPUsFillFromTheLeftAndPoolsFromTheRight(t *testing.T) {
	allocation := mustAllocate(t, twoCacheGroupHost(), 2, dedicatedVM("a", 2), dedicatedVM("b", 2), sharedVM("s", 1, 500))

	requireCPUs(t, allocation, "a", 0, 6)
	requireCPUs(t, allocation, "b", 1, 7)
	requireCPUs(t, allocation, "s", 2, 3, 4, 5, 8, 9, 10, 11)
}

// TestOddDedicatedVMsShareACore checks that 2 one-vCPU VMs take the 2 CPUs of one core, so neither
// leaves a sibling to the pool.
func TestOddDedicatedVMsShareACore(t *testing.T) {
	allocation := mustAllocate(t, twoNodeHost(), 0, dedicatedVM("a", 1), dedicatedVM("b", 1))

	requireCPUs(t, allocation, "a", 0)
	requireCPUs(t, allocation, "b", 1)
}

// TestDedicatedVMKeepsItsCurrentCPUs checks that a VM keeps CPUs that are still free, so it does not
// move, even when CPUs further left are free.
func TestDedicatedVMKeepsItsCurrentCPUs(t *testing.T) {
	virtualMachine := dedicatedVM("a", 2)
	virtualMachine.CurrentCPUs = []int{12, 13}

	allocation := mustAllocate(t, twoNodeHost(), 0, virtualMachine)

	requireCPUs(t, allocation, "a", 12, 13)
}

// TestDedicatedVMThatSpansNodesKeepsItsCPUs checks that a running VM pinned across nodes keeps its CPUs
// when a larger VM starts, so the newcomer goes to a pool instead of the running VM.
func TestDedicatedVMThatSpansNodesKeepsItsCPUs(t *testing.T) {
	running := dedicatedVM("a", 10)
	running.CurrentCPUs = []int{0, 1, 2, 3, 4, 5, 6, 7, 8, 9}

	allocation := mustAllocate(t, twoNodeHost(), 2, running, dedicatedVM("b", 12))

	requireCPUs(t, allocation, "a", 0, 1, 2, 3, 4, 5, 6, 7, 8, 9)
	requireCPUs(t, allocation, "b", 10, 11, 12, 13, 14, 15)
}

// TestDedicatedVMsWithClashingCPUsGetSeparateCPUs checks that when 2 VMs claim the same current CPUs,
// the lower ID keeps them and the other gets new CPUs.
func TestDedicatedVMsWithClashingCPUsGetSeparateCPUs(t *testing.T) {
	first, second := dedicatedVM("a", 2), dedicatedVM("b", 2)
	first.CurrentCPUs, second.CurrentCPUs = []int{2, 3}, []int{2, 3}

	allocation := mustAllocate(t, twoNodeHost(), 0, second, first)

	requireCPUs(t, allocation, "a", 2, 3)
	requireCPUs(t, allocation, "b", 0, 1)
}

// TestDedicatedVMWithADuplicatePinIsPlacedAgain checks that a current pin that names one CPU twice is
// not kept, so the VM gets distinct CPUs instead of the whole allocation failing its check.
func TestDedicatedVMWithADuplicatePinIsPlacedAgain(t *testing.T) {
	virtualMachine := dedicatedVM("a", 2)
	virtualMachine.CurrentCPUs = []int{5, 5}

	allocation := mustAllocate(t, twoNodeHost(), 0, virtualMachine)

	requireCPUs(t, allocation, "a", 0, 1)
}

// TestDedicatedVMsNeverTakeReservedCPUs checks that the reserved CPUs (14 and 15) stay out of every
// dedicated set, even when VMs with dedicated CPUs fill the rest of the host.
func TestDedicatedVMsNeverTakeReservedCPUs(t *testing.T) {
	allocation := mustAllocate(t, twoNodeHost(), 2, dedicatedVM("a", 8), dedicatedVM("b", 6))

	requireCPUs(t, allocation, "a", 0, 1, 2, 3, 4, 5, 6, 7)
	requireCPUs(t, allocation, "b", 8, 9, 10, 11, 12, 13)
}

// TestDedicatedVMThatDoesNotFitRunsInAPool checks that a VM with dedicated CPUs that cannot get them
// runs in a pool beside the VMs with shared CPUs, so every VM stays pinned.
func TestDedicatedVMThatDoesNotFitRunsInAPool(t *testing.T) {
	allocation := mustAllocate(t, twoNodeHost(), 2, dedicatedVM("a", 8), dedicatedVM("b", 8), sharedVM("s", 1, 500))

	requireCPUs(t, allocation, "a", 0, 1, 2, 3, 4, 5, 6, 7)
	requireCPUs(t, allocation, "b", 8, 9, 10, 11, 12, 13, 14, 15)
	requireCPUs(t, allocation, "s", 8, 9, 10, 11, 12, 13, 14, 15)
}

// TestPoolsShrinkForDedicatedCPUs checks that VMs with dedicated CPUs always get them: the pool shrinks
// to what is left, and its VMs with shared CPUs stay pinned to it, overcommitted.
func TestPoolsShrinkForDedicatedCPUs(t *testing.T) {
	allocation := mustAllocate(t, twoNodeHost(), 2,
		dedicatedVM("a", 8), dedicatedVM("b", 6), sharedVM("s1", 2, 2000), sharedVM("s2", 2, 2000))

	requireCPUs(t, allocation, "b", 8, 9, 10, 11, 12, 13)
	requireCPUs(t, allocation, "s1", 14, 15)
	requireCPUs(t, allocation, "s2", 14, 15)
}

// TestPoolHoldsEveryNonDedicatedCPUOfItsNode checks that a node's pool is as big as possible: every
// CPU that no VM holds as dedicated, including the reserved CPUs and the spare sibling of an odd VM.
func TestPoolHoldsEveryNonDedicatedCPUOfItsNode(t *testing.T) {
	allocation := mustAllocate(t, twoCacheGroupHost(), 2, dedicatedVM("a", 3), sharedVM("s", 1, 500))

	requireCPUs(t, allocation, "a", 0, 1, 6)
	requireCPUs(t, allocation, "s", 2, 3, 4, 5, 7, 8, 9, 10, 11)
}

// TestSharedVMGoesToTheLeastLoadedPool checks that each VM with shared CPUs joins the pool with the
// lowest guaranteed load per CPU, and that the first VM takes the rightmost of equal pools.
func TestSharedVMGoesToTheLeastLoadedPool(t *testing.T) {
	allocation := mustAllocate(t, twoNodeHost(), 0, sharedVM("s1", 4, 4000), sharedVM("s2", 1, 1000), sharedVM("s3", 1, 1000))

	requireCPUs(t, allocation, "s1", 8, 9, 10, 11, 12, 13, 14, 15)
	requireCPUs(t, allocation, "s2", 0, 1, 2, 3, 4, 5, 6, 7)
	requireCPUs(t, allocation, "s3", 0, 1, 2, 3, 4, 5, 6, 7)
}

// TestWakingSharedVMReturnsToItsPool checks that a VM that wakes goes back to its last pool when the
// pools are equal, instead of the rightmost pool.
func TestWakingSharedVMReturnsToItsPool(t *testing.T) {
	virtualMachine := sharedVM("s", 1, 500)
	virtualMachine.CurrentCPUs = []int{0, 1, 2, 3, 4, 5, 6, 7}

	allocation := mustAllocate(t, twoNodeHost(), 0, virtualMachine)

	requireCPUs(t, allocation, "s", 0, 1, 2, 3, 4, 5, 6, 7)
}

// TestWakingSharedVMMovesWhenItsNodeLacksMemory checks that a VM that wakes leaves its last pool when
// that node has no memory room for it.
func TestWakingSharedVMMovesWhenItsNodeLacksMemory(t *testing.T) {
	memoryHeavy := dedicatedVM("a", 2)
	memoryHeavy.MemoryMiB = nodeMemoryMiB - 512
	virtualMachine := sharedVM("s", 1, 500)
	virtualMachine.CurrentCPUs = []int{2, 3, 4, 5, 6, 7}

	allocation := mustAllocate(t, twoNodeHost(), 0, memoryHeavy, virtualMachine)

	requireCPUs(t, allocation, "a", 0, 1)
	requireCPUs(t, allocation, "s", 8, 9, 10, 11, 12, 13, 14, 15)
}

// TestWideSharedVMGetsEveryPool checks that a VM with shared CPUs that is wider than every pool gets
// the CPUs of all pools, so its vCPUs do not compete for fewer CPUs than it has.
func TestWideSharedVMGetsEveryPool(t *testing.T) {
	allocation := mustAllocate(t, twoNodeHost(), 0, dedicatedVM("a", 6), sharedVM("s", 10, 2000))

	requireCPUs(t, allocation, "s", 6, 7, 8, 9, 10, 11, 12, 13, 14, 15)
}

// TestAllocateFailsWhenNoSharedCPUsAreLeft checks that VMs with shared CPUs and no pool left is an
// error, because every VM must be pinned.
func TestAllocateFailsWhenNoSharedCPUsAreLeft(t *testing.T) {
	request := Request{Topology: twoNodeHost(), VirtualMachines: []VirtualMachine{dedicatedVM("a", 8), dedicatedVM("b", 8), sharedVM("s", 1, 500)}}

	_, err := Allocate(Greedy{}, request)

	requireError(t, err, "no shared CPUs are left")
}
