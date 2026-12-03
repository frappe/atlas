package host

import (
	"context"
	"runtime"
	"testing"

	"github.com/frappe/atlas/metal/internal/network"
	"github.com/frappe/atlas/metal/internal/storage"
	"github.com/frappe/atlas/metal/internal/vm"
	"github.com/frappe/atlas/metal/internal/vm/migration"
)

func TestMissingCompatibilityPreservesHostSync(t *testing.T) {
	dependencies := &testHostDependencies{
		virtualMachines: []vm.Information{{ID: "vm-1", State: vm.StateRunning}},
	}
	service, err := NewService(Dependencies{
		WireGuard: dependencies, Images: dependencies, GatewayRoutes: dependencies,
		VirtualMachines: dependencies, Storage: dependencies,
		Wake: func() { dependencies.wakeCount++ },
	})
	if err != nil {
		t.Fatal(err)
	}
	result, err := service.Synchronize(t.Context(), DesiredState{})
	if err != nil || result.Compatibility != nil {
		t.Fatalf("sync result = %+v, error = %v", result, err)
	}
	if result.Capacity.TotalStorageMiB != 4096 || result.VirtualMachines["vm-1"].State != vm.StateRunning || dependencies.wakeCount != 1 {
		t.Fatalf("probe failure interrupted host sync: %+v", result)
	}
}

type testHostDependencies struct {
	privilegedAddresses []string
	wireGuardPeers      []network.WireGuardPeer
	unicast             bool
	peerSyncs           int
	images              []vm.Image
	virtualMachines     []vm.Information
	invalid             []string
	gatewayRoutes       []vm.Route
	wakeCount           int
	// onList, when set, runs after List reads the VM records.
	onList func()
}

func (*testHostDependencies) EnsureHooks(context.Context) error { return nil }

func (dependencies *testHostDependencies) ApplyPrivilegedAddresses(_ context.Context, addresses []string) error {
	dependencies.privilegedAddresses = append([]string(nil), addresses...)
	return nil
}

func (dependencies *testHostDependencies) Apply(_ context.Context, peers []network.WireGuardPeer, _ int) ([]string, error) {
	dependencies.wireGuardPeers = append([]network.WireGuardPeer(nil), peers...)
	return nil, nil
}

func (dependencies *testHostDependencies) SetImagePolicies(_ context.Context, images []vm.Image) error {
	dependencies.images = append([]vm.Image(nil), images...)
	return nil
}

func (dependencies *testHostDependencies) SyncPeerState(_ context.Context, unicast bool, _ []string) error {
	dependencies.unicast = unicast
	dependencies.peerSyncs++
	return nil
}

func (dependencies *testHostDependencies) PrivateNetworkMAC() (string, error) {
	return "02:00:00:00:00:01", nil
}

func (dependencies *testHostDependencies) List(context.Context) ([]vm.Information, []string, error) {
	virtualMachines := append([]vm.Information(nil), dependencies.virtualMachines...)
	if dependencies.onList != nil {
		dependencies.onList()
	}
	return virtualMachines, dependencies.invalid, nil
}

func (dependencies *testHostDependencies) SetWireGuardGatewayRoutes(_ context.Context, routes []vm.Route) error {
	dependencies.gatewayRoutes = append([]vm.Route(nil), routes...)
	return nil
}

func (dependencies *testHostDependencies) Capacity(context.Context) (storage.Capacity, error) {
	return storage.Capacity{TotalMiB: 4096, UsedMiB: 1024, AvailableMiB: 3072}, nil
}

func TestSynchronizeAppliesControllerStateAndReportsCapacity(t *testing.T) {
	compatibility := vm.HostCompatibility{Architecture: "amd64", CPUProfile: "builtin:baseline"}
	dependencies := &testHostDependencies{
		virtualMachines: []vm.Information{{ID: "vm-00001", State: vm.StateRunning, CPUMillicores: 1500}},
	}
	service, err := NewService(Dependencies{
		Compatibility: &compatibility,
		Mesh:          dependencies, WireGuard: dependencies, Images: dependencies, GatewayRoutes: dependencies,
		VirtualMachines: dependencies, Storage: dependencies,
		Wake: func() { dependencies.wakeCount++ },
	})
	if err != nil {
		t.Fatal(err)
	}

	desired := DesiredState{
		PrivilegedVirtualMachineAddresses: []string{"fdaa::2"},
		WireGuardPeers:                    []network.WireGuardPeer{{Node: "node-2"}},
		Images:                            []vm.Image{{Name: "ubuntu"}},
		WireGuardGatewayRoutes:            []vm.Route{{Destination: "fdac:1:1::/48", Via: "fdaa:1::1"}},
	}
	result, err := service.Synchronize(t.Context(), desired)
	if err != nil {
		t.Fatal(err)
	}

	if len(dependencies.privilegedAddresses) != 1 || len(dependencies.wireGuardPeers) != 1 ||
		len(dependencies.images) != 1 || len(dependencies.gatewayRoutes) != 1 {
		t.Fatalf("controller state was not applied: %+v", dependencies)
	}
	if dependencies.wakeCount != 1 {
		t.Fatalf("wake count = %d, want 1", dependencies.wakeCount)
	}
	capacity := result.Capacity
	if capacity.AvailableCPUMillicores != max(runtime.NumCPU()*1000-1500, 0) || capacity.TotalStorageMiB != 4096 || capacity.AvailableStorageMiB != 3072 {
		t.Fatalf("capacity = %+v", capacity)
	}
	if result.VirtualMachines["vm-00001"].State != vm.StateRunning {
		t.Fatalf("virtual machines = %+v", result.VirtualMachines)
	}
	if result.Compatibility == nil || *result.Compatibility != compatibility {
		t.Fatalf("compatibility = %+v", result.Compatibility)
	}
}

func TestCapacityCountsProvisionedDisks(t *testing.T) {
	dependencies := &testHostDependencies{
		virtualMachines: []vm.Information{{ID: "vm-00001", State: vm.StateRunning, DiskMiB: 3072}},
	}
	service, err := NewService(Dependencies{
		WireGuard: dependencies, Images: dependencies, GatewayRoutes: dependencies,
		VirtualMachines: dependencies, Storage: dependencies, Wake: func() {},
	})
	if err != nil {
		t.Fatal(err)
	}

	capacity, err := service.Capacity(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	// The thin disk uses little pool space now, but it can grow to 3072 MiB.
	if capacity.AvailableStorageMiB != 4096-3072 {
		t.Fatalf("available storage = %d, want 1024", capacity.AvailableStorageMiB)
	}
}

func TestReportedCapacitySubtractsWakeReservationsButWakeAdmissionDoesNot(t *testing.T) {
	dependencies := &testHostDependencies{}
	reservedMiB := 256
	service, err := NewService(Dependencies{
		WireGuard: dependencies, Images: dependencies, GatewayRoutes: dependencies,
		VirtualMachines: dependencies, Storage: dependencies, Wake: func() {},
		WakeReservations: func() int { return reservedMiB },
	})
	if err != nil {
		t.Fatal(err)
	}
	capacity, err := service.Capacity(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	// Leave 1 GiB uncommitted, so the result does not depend on host MemAvailable.
	dependencies.virtualMachines = []vm.Information{{ID: "vm-00001", State: vm.StateRunning, MemoryMiB: capacity.TotalMemoryMiB - 1024}}
	// The wake finishes after List read the records: the listed records miss the
	// VM, and the reservation is gone. Capacity must still count the wake.
	dependencies.onList = func() { reservedMiB = 0 }

	capacity, err = service.Capacity(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	admissionMiB, err := service.AvailableMemoryMiB(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	// Atlas and incoming migrations must not use memory that a wake reserved.
	// admitWake subtracts its own reservations, so its source must not.
	if capacity.AvailableMemoryMiB != 768 || admissionMiB != 1024 {
		t.Fatalf("reported %d MiB and admission %d MiB, want 768 and 1024", capacity.AvailableMemoryMiB, admissionMiB)
	}
}

func TestStorageOvercommitLetsDisksProvisionPastThePoolUpToItsRealFreeSpace(t *testing.T) {
	dependencies := &testHostDependencies{
		virtualMachines: []vm.Information{{ID: "vm-00001", State: vm.StateRunning, DiskMiB: 6144}},
	}
	service, err := NewService(Dependencies{
		WireGuard: dependencies, Images: dependencies, GatewayRoutes: dependencies,
		VirtualMachines: dependencies, Storage: dependencies, Wake: func() {},
	})
	if err != nil {
		t.Fatal(err)
	}

	for _, test := range []struct {
		factor       float64
		availableMiB int
	}{
		{factor: 1, availableMiB: 0},
		{factor: 2, availableMiB: 2*4096 - 6144},
		{factor: 3, availableMiB: 3072},
	} {
		result, err := service.Synchronize(t.Context(), DesiredState{StorageOvercommitFactor: test.factor})
		if err != nil {
			t.Fatal(err)
		}
		capacity := result.Capacity
		if capacity.AvailableStorageMiB != test.availableMiB || capacity.UsedStorageMiB != 1024 {
			t.Fatalf("factor %.0f: available %d MiB, used %d MiB, want %d and 1024",
				test.factor, capacity.AvailableStorageMiB, capacity.UsedStorageMiB, test.availableMiB)
		}
	}
}

func TestAnUnreadableRecordStopsPlacementButNotSync(t *testing.T) {
	dependencies := &testHostDependencies{
		virtualMachines: []vm.Information{{ID: "vm-00001", State: vm.StateRunning}},
		invalid:         []string{"vm-00002"},
	}
	service, err := NewService(Dependencies{
		WireGuard: dependencies, Images: dependencies, GatewayRoutes: dependencies,
		VirtualMachines: dependencies, Storage: dependencies, Wake: func() {},
	})
	if err != nil {
		t.Fatal(err)
	}

	result, err := service.Synchronize(t.Context(), DesiredState{})
	if err != nil {
		t.Fatal(err)
	}
	// The unreadable VM holds an unknown shape, so the host offers no capacity.
	capacity := result.Capacity
	if capacity.AvailableCPUMillicores != 0 || capacity.AvailableMemoryMiB != 0 || capacity.AvailableStorageMiB != 0 {
		t.Fatalf("capacity = %+v", capacity)
	}
	if result.VirtualMachines["vm-00001"].State != vm.StateRunning || len(result.InvalidVirtualMachineIDs) != 1 {
		t.Fatalf("sync result = %+v", result)
	}
}

func TestCapacitySubtractsMigrationReservations(t *testing.T) {
	dependencies := &testHostDependencies{
		virtualMachines: []vm.Information{{ID: "vm-00001", State: vm.StateRunning, CPUMillicores: 1500}},
	}
	reservations := func(context.Context) ([]migration.DestinationReservation, error) {
		return []migration.DestinationReservation{{VirtualMachineID: "vm-00002", CPUMillicores: 2500, MemoryMiB: 1024, DiskMiB: 2048}}, nil
	}
	service, err := NewService(Dependencies{
		Mesh: dependencies, WireGuard: dependencies, Images: dependencies, GatewayRoutes: dependencies,
		VirtualMachines: dependencies, Storage: dependencies,
		MigrationReservations: reservations, Wake: func() {},
	})
	if err != nil {
		t.Fatal(err)
	}

	capacity, err := service.Capacity(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if capacity.AvailableCPUMillicores != max(runtime.NumCPU()*1000-1500-2500, 0) {
		t.Fatalf("available CPU = %d", capacity.AvailableCPUMillicores)
	}
	if capacity.AvailableStorageMiB != 3072-2048 {
		t.Fatalf("available storage = %d, want 1024", capacity.AvailableStorageMiB)
	}
	// Migration destinations are not running VMs.
	if capacity.VirtualMachineCount != 1 {
		t.Fatalf("VM count = %d, want 1", capacity.VirtualMachineCount)
	}
}

func TestSynchronizeAllowsMeshToBeDisabled(t *testing.T) {
	dependencies := &testHostDependencies{}
	service, err := NewService(Dependencies{
		WireGuard: dependencies, Images: dependencies, GatewayRoutes: dependencies,
		VirtualMachines: dependencies, Storage: dependencies,
		Wake: func() {},
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := service.Synchronize(t.Context(), DesiredState{}); err != nil {
		t.Fatal(err)
	}
}

func TestSynchronizeSelectsTheNDPMode(t *testing.T) {
	for _, unicast := range []bool{true, false} {
		dependencies := &testHostDependencies{}
		service, err := NewService(Dependencies{
			WireGuard: dependencies, Images: dependencies, GatewayRoutes: dependencies,
			VirtualMachines: dependencies, Storage: dependencies,
			Mesh: dependencies, Wake: func() {},
		})
		if err != nil {
			t.Fatal(err)
		}

		if _, err := service.Synchronize(t.Context(), DesiredState{UnicastEnabled: unicast}); err != nil {
			t.Fatal(err)
		}

		if dependencies.unicast != unicast || dependencies.peerSyncs != 1 {
			t.Fatalf("unicast = %t, peer syncs = %d, want unicast %t", dependencies.unicast, dependencies.peerSyncs, unicast)
		}
	}
}

func TestSynchronizeRefusesUnicastWithoutTheMesh(t *testing.T) {
	dependencies := &testHostDependencies{}
	service, err := NewService(Dependencies{
		WireGuard: dependencies, Images: dependencies, GatewayRoutes: dependencies,
		VirtualMachines: dependencies, Storage: dependencies,
		Wake: func() {},
	})
	if err != nil {
		t.Fatal(err)
	}

	if _, err := service.Synchronize(t.Context(), DesiredState{UnicastEnabled: true}); err == nil {
		t.Fatal("unicast sync without the mesh succeeded")
	}
	if dependencies.wireGuardPeers != nil {
		t.Fatal("WireGuard peers were applied before the refusal")
	}
}

func TestCapacityCountsTheCPUOfAwakeVMsAtTheirBaseline(t *testing.T) {
	dependencies := &testHostDependencies{
		virtualMachines: []vm.Information{
			{ID: "vm-00001", State: vm.StateRunning, CPUMillicores: 100},
			{ID: "vm-00002", State: vm.StateRunning, CPUMillicores: 400, CPUBurst: vm.CPUBurst{IsBurstable: true, BaselineCPUMillicores: 50}},
			{ID: "vm-00003", State: vm.StateStopped, DesiredState: vm.StateRunning, SleepState: vm.SleepStateSleeping, CPUMillicores: 1000},
		},
	}
	service, err := NewService(Dependencies{
		WireGuard: dependencies, Images: dependencies, GatewayRoutes: dependencies,
		VirtualMachines: dependencies, Storage: dependencies, Wake: func() {},
		Reserve: Reserve{CPUMillicores: 200},
	})
	if err != nil {
		t.Fatal(err)
	}

	capacity, err := service.Capacity(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	// The burstable VM counts its baseline, and the sleeping VM counts nothing.
	if want := runtime.NumCPU()*1000 - 200 - 100 - 50; capacity.AvailableCPUMillicores != want {
		t.Fatalf("available CPU = %d, want %d", capacity.AvailableCPUMillicores, want)
	}
}

func TestCapacityCountsTheMemoryOfVMsAndTheReserve(t *testing.T) {
	totalMemoryMiB, _, err := memoryCapacityMiB()
	if err != nil {
		t.Fatal(err)
	}
	dependencies := &testHostDependencies{
		virtualMachines: []vm.Information{
			{ID: "vm-00001", State: vm.StateRunning, MemoryMiB: totalMemoryMiB / 2},
			{ID: "vm-00002", State: vm.StateUnknown, DesiredState: vm.StateRunning, SleepAfterIdleSeconds: 60, MemoryMiB: totalMemoryMiB / 4},
			{ID: "vm-00003", State: vm.StateStopped, DesiredState: vm.StateRunning, SleepState: vm.SleepStateSleeping, MemoryMiB: totalMemoryMiB},
		},
	}
	service, err := NewService(Dependencies{
		WireGuard: dependencies, Images: dependencies, GatewayRoutes: dependencies,
		VirtualMachines: dependencies, Storage: dependencies, Wake: func() {},
		Reserve: Reserve{MemoryMiB: totalMemoryMiB / 8, StoragePercent: 25},
	})
	if err != nil {
		t.Fatal(err)
	}

	capacity, err := service.Capacity(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	// The booting VM counts, and the sleeping VM does not.
	if limit := totalMemoryMiB - totalMemoryMiB/2 - totalMemoryMiB/4 - totalMemoryMiB/8; capacity.AvailableMemoryMiB > limit {
		t.Fatalf("available memory = %d, want at most %d", capacity.AvailableMemoryMiB, limit)
	}
	if capacity.AvailableMemoryMiB == 0 {
		t.Fatal("the sleeping VM holds memory")
	}
	if capacity.AvailableStorageMiB != 3072-1024 {
		t.Fatalf("available storage = %d, want 2048", capacity.AvailableStorageMiB)
	}
}
