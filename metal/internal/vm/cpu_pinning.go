package vm

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"

	"github.com/frappe/atlas/metal/internal/host/topology"
	"github.com/frappe/atlas/metal/internal/vm/pinning"
)

// CPUPinningConfig turns on CPU pinning. A nil config leaves VMs unpinned.
type CPUPinningConfig struct {
	Strategy pinning.Strategy
	Topology topology.Topology

	// ReservedCPUMillicores is the host CPU reserve. The host keeps it as whole CPUs, rounded up, that
	// no VM with dedicated CPUs gets.
	ReservedCPUMillicores int

	// ReservedMemoryMiB is the host memory that no VM gets.
	ReservedMemoryMiB int
}

// PinForStart pins every VM right before machine's unit starts, with machine counted as using compute
// even while it wakes. It fails only when machine itself gets no pin. It runs under the caller's VM
// lock and takes no other VM lock.
func (manager *Manager) PinForStart(ctx context.Context, machine RuntimeMachine) error {
	if manager.configuration.CPUPinning == nil {
		return nil
	}

	// One lock for every allocation and pin write, so 2 starts never hand out one dedicated CPU twice.
	manager.cpuPinningMutex.Lock()
	defer manager.cpuPinningMutex.Unlock()

	request, allocation, err := manager.allocateCPUs(ctx, &machine)
	if err != nil {
		return err
	}

	// A start must not fail because another VM could not move. The next pass moves it.
	if err := manager.applyCPUPins(ctx, request, allocation, machine.ID); err != nil {
		manager.logger.WarnContext(ctx, "could not move VMs for a start", "virtual_machine_id", machine.ID, "error", err)
	}

	return manager.runtime.SetCPUPin(ctx, machine.ID, slices.Sorted(slices.Values(allocation[machine.ID])))
}

// PinCPUs pins every VM that uses compute, and writes only the pins that changed.
func (manager *Manager) PinCPUs(ctx context.Context) error {
	if manager.configuration.CPUPinning == nil {
		return nil
	}

	manager.cpuPinningMutex.Lock()
	defer manager.cpuPinningMutex.Unlock()

	request, allocation, err := manager.allocateCPUs(ctx, nil)
	if err != nil {
		return err
	}

	return manager.applyCPUPins(ctx, request, allocation, "")
}

// allocateCPUs builds the request and runs the strategy. starting is nil for a pass without a start.
func (manager *Manager) allocateCPUs(ctx context.Context, starting *RuntimeMachine) (pinning.Request, pinning.Allocation, error) {
	request, err := manager.cpuPinningRequest(ctx, starting)
	if err != nil {
		return pinning.Request{}, nil, err
	}

	allocation, err := pinning.Allocate(manager.configuration.CPUPinning.Strategy, request)
	if err != nil {
		return pinning.Request{}, nil, fmt.Errorf("allocate CPUs: %w", err)
	}

	return request, allocation, nil
}

// cpuPinningRequest builds the request from the VM records and the current pins. It takes no VM lock.
func (manager *Manager) cpuPinningRequest(ctx context.Context, starting *RuntimeMachine) (pinning.Request, error) {
	configuration := manager.configuration.CPUPinning
	request := pinning.Request{
		Topology:          configuration.Topology,
		ReservedCPUCount:  virtualCPUCount(configuration.ReservedCPUMillicores),
		ReservedMemoryMiB: configuration.ReservedMemoryMiB,
	}

	identifiers, err := manager.store.listIDs()
	if err != nil {
		return pinning.Request{}, err
	}

	for _, identifier := range identifiers {
		if starting != nil && identifier == starting.ID {
			continue
		}

		// An unreadable or incomplete record skips its VM, as List does.
		information, err := manager.information(identifier)
		if err != nil || !information.IsUsingCompute() {
			continue
		}

		currentCPUs, err := manager.runtime.CPUPin(ctx, identifier)
		if err != nil {
			return pinning.Request{}, fmt.Errorf("read the CPU pin of VM %s: %w", identifier, err)
		}
		request.VirtualMachines = append(request.VirtualMachines, pinningVirtualMachine(information, currentCPUs))
	}

	// A temporary VM, such as a warm image build, has no records and runs in a pool, so it moves no
	// other VM. Each pass counts it until it stops, so its pool shrinks when another VM needs CPUs.
	temporaryMachines := manager.temporaryMachinesCopy()
	for _, identifier := range slices.Sorted(maps.Keys(temporaryMachines)) {
		virtualMachine, err := manager.specificationPinningVirtualMachine(ctx, identifier, temporaryMachines[identifier])
		if err != nil {
			return pinning.Request{}, err
		}
		virtualMachine.HasDedicatedCPUs = false
		request.VirtualMachines = append(request.VirtualMachines, virtualMachine)
	}

	if starting == nil {
		return request, nil
	}
	if _, isTemporary := temporaryMachines[starting.ID]; isTemporary {
		return request, nil
	}

	// A waking VM is still asleep in its records, so the starting VM comes from its machine.
	virtualMachine, err := manager.specificationPinningVirtualMachine(ctx, starting.ID, starting.Specification)
	if err != nil {
		return pinning.Request{}, err
	}
	request.VirtualMachines = append(request.VirtualMachines, virtualMachine)

	return request, nil
}

// temporaryMachinesCopy returns the temporary VMs, read under allocationMutex.
func (manager *Manager) temporaryMachinesCopy() map[string]Specification {
	manager.allocationMutex.Lock()
	defer manager.allocationMutex.Unlock()

	return maps.Clone(manager.temporaryMachines)
}

// specificationPinningVirtualMachine builds a VM from its specification, not its records. Its last pin
// lets a woken VM go back to its pool.
func (manager *Manager) specificationPinningVirtualMachine(ctx context.Context, identifier string, specification Specification) (pinning.VirtualMachine, error) {
	currentCPUs, err := manager.runtime.CPUPin(ctx, identifier)
	if err != nil {
		return pinning.VirtualMachine{}, fmt.Errorf("read the CPU pin of VM %s: %w", identifier, err)
	}

	return pinningVirtualMachine(Information{
		ID:                    identifier,
		CPUMillicores:         specification.CPUMillicores,
		MemoryMiB:             specification.MemoryMiB,
		SleepAfterIdleSeconds: specification.SleepAfterIdleSeconds,
		CPUBurst:              specification.CPUBurst,
	}, currentCPUs), nil
}

// pinningVirtualMachine is what a CPU allocation strategy needs to know about one VM.
func pinningVirtualMachine(information Information, currentCPUs []int) pinning.VirtualMachine {
	return pinning.VirtualMachine{
		ID:                   information.ID,
		HasDedicatedCPUs:     information.HasDedicatedCPUs(),
		VirtualCPUCount:      information.VirtualCPUCount(),
		MemoryMiB:            information.MemoryMiB,
		GuaranteedMillicores: information.CommittedCPUMillicores(),
		BurstMillicores:      information.CPUMillicores,
		CurrentCPUs:          currentCPUs,
	}
}

// applyCPUPins writes the pins that changed, except skippedID's: VMs with shared CPUs first, so pools
// shrink before dedicated CPUs are handed out. One VM's error does not stop the others.
func (manager *Manager) applyCPUPins(ctx context.Context, request pinning.Request, allocation pinning.Allocation, skippedID string) error {
	var errs []error
	for _, isDedicated := range []bool{false, true} {
		for _, virtualMachine := range request.VirtualMachines {
			if virtualMachine.HasDedicatedCPUs != isDedicated {
				continue
			}

			cpus := slices.Sorted(slices.Values(allocation[virtualMachine.ID]))
			if virtualMachine.ID == skippedID || slices.Equal(cpus, virtualMachine.CurrentCPUs) {
				continue
			}

			if err := manager.runtime.SetCPUPin(ctx, virtualMachine.ID, cpus); err != nil {
				errs = append(errs, fmt.Errorf("pin VM %s: %w", virtualMachine.ID, err))
				continue
			}
			manager.logger.InfoContext(ctx, "pinned VM CPUs",
				"virtual_machine_id", virtualMachine.ID,
				"cpus", cpus,
				"has_dedicated_cpus", virtualMachine.HasDedicatedCPUs,
			)
		}
	}

	return errors.Join(errs...)
}
