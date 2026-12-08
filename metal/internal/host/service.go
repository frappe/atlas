// Package host synchronizes controller-owned host state and reports capacity.
package host

import (
	"context"
	"fmt"
	"runtime"
	"sync"

	"github.com/frappe/atlas/metal/internal/network"
	"github.com/frappe/atlas/metal/internal/storage"
	"github.com/frappe/atlas/metal/internal/vm"
	"github.com/frappe/atlas/metal/internal/vm/migration"
)

// DesiredState contains the complete controller-owned host sets.
type DesiredState struct {
	WireGuardPeers                    []network.WireGuardPeer
	Images                            []vm.Image
	PrivilegedVirtualMachineAddresses []string
	// WireGuardGatewayRoutes are the return routes that opted-in VMs add to their network.
	WireGuardGatewayRoutes []vm.Route
	// UnicastEnabled selects the unicast NDP transport.
	UnicastEnabled bool
	// WireGuardTunnelCount is the number of mesh tunnels wg1 to wgN.
	WireGuardTunnelCount int
	// StorageOvercommitFactor lets VM disks provision this many times the pool. 0 or 1 turns overcommit off.
	StorageOvercommitFactor float64
}

// SyncResult contains what the controller reads back from one sync exchange.
type SyncResult struct {
	Compatibility   *vm.HostCompatibility
	Capacity        Capacity
	VirtualMachines map[string]vm.Information
	// InvalidVirtualMachineIDs lists the VMs whose records cannot be read.
	InvalidVirtualMachineIDs []string
	// PrivateNetworkMAC is the MAC of the mesh uplink. It is empty when the mesh is disabled.
	PrivateNetworkMAC string
}

// Capacity contains current host compute and storage capacity.
type Capacity struct {
	TotalCPUMillicores     int
	AvailableCPUMillicores int
	VirtualMachineCount    int
	TotalMemoryMiB         int
	AvailableMemoryMiB     int
	TotalStorageMiB        int
	UsedStorageMiB         int
	AvailableStorageMiB    int
}

// Mesh applies controller-owned mesh state and reports the MAC of the mesh uplink.
type Mesh interface {
	EnsureHooks(context.Context) error
	ApplyPrivilegedAddresses(context.Context, []string) error
	SyncPeerState(ctx context.Context, unicast bool, tunnels []string) error
	PrivateNetworkMAC() (string, error)
}

// WireGuardManager replaces controller-owned WireGuard peers.
type WireGuardManager interface {
	Apply(context.Context, []network.WireGuardPeer, int) ([]string, error)
}

// ImagePolicyStore replaces controller-owned image policies.
type ImagePolicyStore interface {
	SetImagePolicies(context.Context, []vm.Image) error
}

// VirtualMachineSource supplies valid host reservations and the VMs whose records cannot be read.
type VirtualMachineSource interface {
	List(context.Context) ([]vm.Information, []string, error)
}

// WireGuardGatewayRouteStore replaces the controller-owned WireGuard gateway return routes.
type WireGuardGatewayRouteStore interface {
	SetWireGuardGatewayRoutes(context.Context, []vm.Route) error
}

// StorageCapacitySource supplies current pool capacity.
type StorageCapacitySource interface {
	Capacity(context.Context) (storage.Capacity, error)
}

// MigrationReservations returns capacity held by incoming migration destinations.
// Destinations are absent from the VM list until reconstructed.
type MigrationReservations func(context.Context) ([]migration.DestinationReservation, error)

// Dependencies contains host synchronization services.
type Dependencies struct {
	Compatibility *vm.HostCompatibility
	// Mesh is nil when Atlas WG Mesh is disabled.
	Mesh                  Mesh
	WireGuard             WireGuardManager
	Images                ImagePolicyStore
	GatewayRoutes         WireGuardGatewayRouteStore
	VirtualMachines       VirtualMachineSource
	Storage               StorageCapacitySource
	MigrationReservations MigrationReservations
	// WakeReservations returns the memory of admitted Sleepy VM wakes that the
	// VM list does not count yet. Nil means none.
	WakeReservations func() int
	Reserve          Reserve
	// Wake starts a reconcile pass, so new controller state is applied at once
	// instead of at the next tick.
	Wake func()
}

// Reserve is host capacity that VMs never get: the host system, the ZFS ARC,
// and VMs that metald does not run, such as the Atlas VM.
type Reserve struct {
	CPUMillicores  int
	MemoryMiB      int
	StoragePercent int
}

// Service owns controller synchronization and host capacity calculation.
type Service struct {
	compatibility         *vm.HostCompatibility
	mesh                  Mesh
	wireGuard             WireGuardManager
	images                ImagePolicyStore
	gatewayRoutes         WireGuardGatewayRouteStore
	virtualMachines       VirtualMachineSource
	storage               StorageCapacitySource
	migrationReservations MigrationReservations
	wakeReservations      func() int
	reserve               Reserve
	wake                  func()

	// storageOvercommitFactor is the last factor the controller sent. It is 1 until the first sync.
	storageOvercommitMutex  sync.Mutex
	storageOvercommitFactor float64
}

// NewService returns a host service with explicit dependencies.
func NewService(dependencies Dependencies) (*Service, error) {
	if dependencies.WireGuard == nil || dependencies.Images == nil || dependencies.GatewayRoutes == nil ||
		dependencies.VirtualMachines == nil || dependencies.Storage == nil || dependencies.Wake == nil {
		return nil, fmt.Errorf("host service dependencies are required")
	}

	return &Service{
		compatibility:           dependencies.Compatibility,
		mesh:                    dependencies.Mesh,
		wireGuard:               dependencies.WireGuard,
		images:                  dependencies.Images,
		gatewayRoutes:           dependencies.GatewayRoutes,
		virtualMachines:         dependencies.VirtualMachines,
		storage:                 dependencies.Storage,
		migrationReservations:   dependencies.MigrationReservations,
		wakeReservations:        dependencies.WakeReservations,
		reserve:                 dependencies.Reserve,
		wake:                    dependencies.Wake,
		storageOvercommitFactor: 1,
	}, nil
}

// Synchronize applies controller-owned state and returns the sync result. Each
// set is replaced in full, so the controller never sends incremental changes.
func (service *Service) Synchronize(ctx context.Context, desired DesiredState) (SyncResult, error) {
	if service.mesh == nil && desired.UnicastEnabled {
		return SyncResult{}, fmt.Errorf("enable unicast transport: Atlas WG Mesh is disabled")
	}
	service.storageOvercommitMutex.Lock()
	service.storageOvercommitFactor = max(desired.StorageOvercommitFactor, 1)
	service.storageOvercommitMutex.Unlock()
	tunnels, err := service.wireGuard.Apply(ctx, desired.WireGuardPeers, desired.WireGuardTunnelCount)
	if err != nil {
		return SyncResult{}, fmt.Errorf("apply WireGuard peers: %w", err)
	}
	// The mesh reads the peer state that WireGuard.Apply just wrote.
	if service.mesh != nil {
		if err := service.mesh.EnsureHooks(ctx); err != nil {
			return SyncResult{}, fmt.Errorf("attach Atlas WG Mesh hooks: %w", err)
		}
		if err := service.mesh.ApplyPrivilegedAddresses(ctx, desired.PrivilegedVirtualMachineAddresses); err != nil {
			return SyncResult{}, fmt.Errorf("apply privileged virtual machine addresses: %w", err)
		}
		if err := service.mesh.SyncPeerState(ctx, desired.UnicastEnabled, tunnels); err != nil {
			return SyncResult{}, fmt.Errorf("sync mesh peer state: %w", err)
		}
	}
	if err := service.images.SetImagePolicies(ctx, desired.Images); err != nil {
		return SyncResult{}, fmt.Errorf("apply image policies: %w", err)
	}
	if err := service.gatewayRoutes.SetWireGuardGatewayRoutes(ctx, desired.WireGuardGatewayRoutes); err != nil {
		return SyncResult{}, fmt.Errorf("apply WireGuard gateway routes: %w", err)
	}

	service.wake()

	wakeReservedMiB := service.wakeReservedMemoryMiB()
	virtualMachines, invalidVirtualMachineIDs, err := service.virtualMachines.List(ctx)
	if err != nil {
		return SyncResult{}, fmt.Errorf("list virtual machine reservations: %w", err)
	}

	capacity, err := service.reportedCapacityOf(ctx, virtualMachines, invalidVirtualMachineIDs, wakeReservedMiB)
	if err != nil {
		return SyncResult{}, err
	}

	virtualMachinesByID := make(map[string]vm.Information, len(virtualMachines))
	for _, information := range virtualMachines {
		virtualMachinesByID[information.ID] = information
	}

	result := SyncResult{
		Compatibility:            service.compatibility,
		Capacity:                 capacity,
		VirtualMachines:          virtualMachinesByID,
		InvalidVirtualMachineIDs: invalidVirtualMachineIDs,
	}
	if service.mesh != nil {
		mac, err := service.mesh.PrivateNetworkMAC()
		if err != nil {
			return SyncResult{}, fmt.Errorf("read the private network MAC: %w", err)
		}
		result.PrivateNetworkMAC = mac
	}

	return result, nil
}

// Capacity returns current host capacity and valid VM reservations. CPU is
// reported against reservations. Memory is the smaller of what the host reports
// and total memory less the reserve and the memory of each VM. Storage is
// the smaller of free pool space and the pool size less every provisioned disk,
// because thin disks can grow to their full size.
func (service *Service) Capacity(ctx context.Context) (Capacity, error) {
	wakeReservedMiB := service.wakeReservedMemoryMiB()
	virtualMachines, invalidVirtualMachineIDs, err := service.virtualMachines.List(ctx)
	if err != nil {
		return Capacity{}, fmt.Errorf("list virtual machine reservations: %w", err)
	}

	return service.reportedCapacityOf(ctx, virtualMachines, invalidVirtualMachineIDs, wakeReservedMiB)
}

// AvailableMemoryMiB returns the memory a waking VM can use. Unlike Capacity,
// it fails when a VM record is unreadable, because that VM's memory is unknown.
// It does not subtract wake reservations, because admitWake subtracts them.
func (service *Service) AvailableMemoryMiB(ctx context.Context) (int, error) {
	virtualMachines, invalidVirtualMachineIDs, err := service.virtualMachines.List(ctx)
	if err != nil {
		return 0, fmt.Errorf("list virtual machine reservations: %w", err)
	}
	if len(invalidVirtualMachineIDs) > 0 {
		return 0, fmt.Errorf("virtual machine records are unreadable: %v", invalidVirtualMachineIDs)
	}

	capacity, err := service.capacityOf(ctx, virtualMachines, nil)
	return capacity.AvailableMemoryMiB, err
}

// reportedCapacityOf is the capacity that Atlas placement, VM resizes and incoming
// migrations see. It also subtracts admitted wakes, so none of them can take
// memory that a waking VM is about to use. Callers read wakeReservedMiB before
// they list the VMs. A wake records the VM before it drops its reservation, so a
// wake that finishes in between is counted twice, never zero times.
func (service *Service) reportedCapacityOf(ctx context.Context, virtualMachines []vm.Information, invalidVirtualMachineIDs []string, wakeReservedMiB int) (Capacity, error) {
	capacity, err := service.capacityOf(ctx, virtualMachines, invalidVirtualMachineIDs)
	if err != nil {
		return capacity, err
	}
	capacity.AvailableMemoryMiB = max(capacity.AvailableMemoryMiB-wakeReservedMiB, 0)
	return capacity, nil
}

func (service *Service) wakeReservedMemoryMiB() int {
	if service.wakeReservations == nil {
		return 0
	}
	return service.wakeReservations()
}

// capacityOf reports capacity against reservations the caller already listed.
// Incoming destinations reserve capacity before their data arrives. A VM whose
// records cannot be read holds an unknown shape, so the host offers nothing.
func (service *Service) capacityOf(ctx context.Context, virtualMachines []vm.Information, invalidVirtualMachineIDs []string) (Capacity, error) {
	reservedCPUMillicores, committedMemoryMiB, provisionedStorageMiB := service.reserve.CPUMillicores, service.reserve.MemoryMiB, 0
	for _, information := range virtualMachines {
		provisionedStorageMiB += information.DiskMiB
		if !isUsingCompute(information) {
			continue
		}

		cpuMillicores := information.CPUMillicores
		if information.CPUBurst.IsBurstable {
			// The limiter holds a busy burstable VM to its baseline.
			cpuMillicores = information.CPUBurst.BaselineCPUMillicores
		}
		reservedCPUMillicores += cpuMillicores
		committedMemoryMiB += information.MemoryMiB
	}

	reservedMemoryMiB, reservedStorageMiB := 0, 0
	if service.migrationReservations != nil {
		reservations, err := service.migrationReservations(ctx)
		if err != nil {
			return Capacity{}, fmt.Errorf("list migration reservations: %w", err)
		}
		for _, reservation := range reservations {
			reservedCPUMillicores += reservation.CPUMillicores
			reservedMemoryMiB += reservation.MemoryMiB
			reservedStorageMiB += reservation.DiskMiB
		}
	}

	totalMemoryMiB, availableMemoryMiB, err := memoryCapacityMiB()
	if err != nil {
		return Capacity{}, err
	}

	storageCapacity, err := service.storage.Capacity(ctx)
	if err != nil {
		return Capacity{}, fmt.Errorf("read storage capacity: %w", err)
	}

	totalCPUMillicores := runtime.NumCPU() * 1000
	totalStorageMiB := int(storageCapacity.TotalMiB)
	service.storageOvercommitMutex.Lock()
	provisionableStorageMiB := int(float64(totalStorageMiB) * service.storageOvercommitFactor)
	service.storageOvercommitMutex.Unlock()
	availableStorageMiB := min(int(storageCapacity.AvailableMiB), provisionableStorageMiB-provisionedStorageMiB) -
		reservedStorageMiB - totalStorageMiB*service.reserve.StoragePercent/100

	capacity := Capacity{
		TotalCPUMillicores:     totalCPUMillicores,
		AvailableCPUMillicores: max(totalCPUMillicores-reservedCPUMillicores, 0),
		VirtualMachineCount:    len(virtualMachines),
		TotalMemoryMiB:         totalMemoryMiB,
		AvailableMemoryMiB:     max(min(availableMemoryMiB, totalMemoryMiB-committedMemoryMiB)-reservedMemoryMiB, 0),
		TotalStorageMiB:        totalStorageMiB,
		UsedStorageMiB:         int(storageCapacity.UsedMiB),
		AvailableStorageMiB:    max(availableStorageMiB, 0),
	}
	if len(invalidVirtualMachineIDs) > 0 {
		capacity.AvailableCPUMillicores, capacity.AvailableMemoryMiB, capacity.AvailableStorageMiB = 0, 0, 0
	}
	return capacity, nil
}

// isUsingCompute reports whether a VM holds, or is about to hold, its CPU and memory.
// A guest touches its memory lazily, so the host reports less than it holds.
func isUsingCompute(information vm.Information) bool {
	switch {
	case information.State == vm.StateRunning || information.State == vm.StatePaused:
		return true
	case information.SleepState != vm.SleepStateAwake:
		// A sleeping VM is stopped and frees its CPU and memory.
		return false
	default:
		return information.DesiredState == vm.StateRunning || information.DesiredState == vm.StatePaused
	}
}
