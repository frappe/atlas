// Package pinning chooses the CPUs of every VM on the host. A Strategy chooses them, and Allocate
// checks the result against the hard rules, so every strategy keeps them.
package pinning

import (
	"fmt"

	"github.com/frappe/atlas/metal/internal/host/topology"
)

// VirtualMachine is what a strategy needs to know about one VM that uses compute.
type VirtualMachine struct {
	ID string

	// HasDedicatedCPUs is vm.Information.HasDedicatedCPUs: the VM gets CPUs of its own.
	HasDedicatedCPUs bool

	// VirtualCPUCount is the running vCPU count. After a resize it can differ from the
	// requested count until the VM restarts.
	VirtualCPUCount int

	MemoryMiB int

	// GuaranteedMillicores is vm.Information.CommittedCPUMillicores.
	GuaranteedMillicores int

	// BurstMillicores is cpu_millicores: the most CPU the VM can use.
	BurstMillicores int

	// CurrentCPUs is the VM's pin in systemd, empty when it has none.
	CurrentCPUs []int
}

// Request is everything a strategy may use.
type Request struct {
	Topology          topology.Topology
	ReservedCPUCount  int
	ReservedMemoryMiB int
	VirtualMachines   []VirtualMachine
}

// ReservedCPUs returns the host's reserved CPUs: the last ReservedCPUCount CPUs in topology order.
// VMs with dedicated CPUs never get them, so the host always has CPUs of its own to run on.
func (request Request) ReservedCPUs() map[int]bool {
	cpus := topologyCPUs(request.Topology)

	reserved := make(map[int]bool, request.ReservedCPUCount)
	for index := len(cpus) - 1; index >= 0 && len(reserved) < request.ReservedCPUCount; index-- {
		reserved[cpus[index]] = true
	}

	return reserved
}

// Allocation maps each VM ID to the CPUs it may run on.
type Allocation map[string][]int

// Strategy chooses CPUs for every VM in a request.
type Strategy interface {
	// Allocate returns CPUs for every VM in request, or an error when it cannot keep the hard rules.
	Allocate(request Request) (Allocation, error)
}

// NewStrategy returns the strategy called name. A new strategy adds one case.
func NewStrategy(name string) (Strategy, error) {
	switch name {
	case "greedy":
		return Greedy{}, nil
	default:
		return nil, fmt.Errorf("unknown CPU allocation strategy %q", name)
	}
}

// Allocate runs strategy and checks its result, so a caller never applies an unchecked allocation.
func Allocate(strategy Strategy, request Request) (Allocation, error) {
	allocation, err := strategy.Allocate(request)
	if err != nil {
		return nil, err
	}

	if err := allocation.Validate(request); err != nil {
		return nil, fmt.Errorf("invalid CPU allocation: %w", err)
	}

	return allocation, nil
}

// Validate checks the hard rules that every strategy must keep.
func (allocation Allocation) Validate(request Request) error {
	if len(allocation) != len(request.VirtualMachines) {
		return fmt.Errorf("the allocation has %d VMs, the request has %d", len(allocation), len(request.VirtualMachines))
	}

	online := map[int]bool{}
	for _, cpu := range topologyCPUs(request.Topology) {
		online[cpu] = true
	}

	for _, virtualMachine := range request.VirtualMachines {
		cpus := allocation[virtualMachine.ID]
		if len(cpus) == 0 {
			return fmt.Errorf("vm %s has no CPUs", virtualMachine.ID)
		}
		for _, cpu := range cpus {
			if !online[cpu] {
				return fmt.Errorf("vm %s: cpu %d is not an online CPU of the host", virtualMachine.ID, cpu)
			}
		}
	}

	dedicatedOwners, err := allocation.validateDedicated(request)
	if err != nil {
		return err
	}

	return allocation.validateShared(request, dedicatedOwners)
}

// validateDedicated checks that each VM with dedicated CPUs has its vCPU count of CPUs that no other
// VM and not the host holds. It returns the owner of each dedicated CPU.
func (allocation Allocation) validateDedicated(request Request) (map[int]string, error) {
	reserved := request.ReservedCPUs()
	owners := map[int]string{}

	for _, virtualMachine := range request.VirtualMachines {
		if !virtualMachine.HasDedicatedCPUs {
			continue
		}

		cpus := allocation[virtualMachine.ID]
		if len(cpus) != virtualMachine.VirtualCPUCount {
			return nil, fmt.Errorf("vm %s has %d dedicated CPUs, want %d", virtualMachine.ID, len(cpus), virtualMachine.VirtualCPUCount)
		}

		for _, cpu := range cpus {
			if owner, isTaken := owners[cpu]; isTaken {
				return nil, fmt.Errorf("cpu %d is dedicated to both vm %s and vm %s", cpu, owner, virtualMachine.ID)
			}
			if reserved[cpu] {
				return nil, fmt.Errorf("vm %s: cpu %d is reserved for the host", virtualMachine.ID, cpu)
			}
			owners[cpu] = virtualMachine.ID
		}
	}

	return owners, nil
}

// validateShared checks that no VM with shared CPUs runs on a dedicated CPU.
func (allocation Allocation) validateShared(request Request, dedicatedOwners map[int]string) error {
	for _, virtualMachine := range request.VirtualMachines {
		if virtualMachine.HasDedicatedCPUs {
			continue
		}

		for _, cpu := range allocation[virtualMachine.ID] {
			if owner, isDedicated := dedicatedOwners[cpu]; isDedicated {
				return fmt.Errorf("vm %s shares cpu %d, which is dedicated to vm %s", virtualMachine.ID, cpu, owner)
			}
		}
	}

	return nil
}

// topologyCPUs returns the CPUs of the topology in order: node, cache group, core.
func topologyCPUs(hostTopology topology.Topology) []int {
	var cpus []int
	for _, node := range hostTopology.Nodes {
		for _, group := range node.CacheGroups {
			for _, core := range group.Cores {
				cpus = append(cpus, core.CPUs...)
			}
		}
	}

	return cpus
}
