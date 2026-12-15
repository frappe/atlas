package vm

import (
	"context"
	"slices"
	"testing"

	"github.com/frappe/atlas/metal/internal/host/topology"
	"github.com/frappe/atlas/metal/internal/vm/pinning"
)

// newPinningManager returns a test manager that pins VMs on one node of 4 SMT cores, CPUs 0-7.
func newPinningManager(t *testing.T) (*Manager, *fakeRuntime) {
	t.Helper()
	manager, runtime, _, _ := newTestManager(t)
	manager.configuration.CPUPinning = &CPUPinningConfig{
		Strategy: pinning.Greedy{},
		Topology: topology.Topology{Nodes: []topology.Node{{ID: 0, MemoryMiB: 16384, CacheGroups: []topology.CacheGroup{{
			Cores: []topology.Core{{CPUs: []int{0, 1}}, {CPUs: []int{2, 3}}, {CPUs: []int{4, 5}}, {CPUs: []int{6, 7}}},
		}}}}},
	}
	return manager, runtime
}

// createVM stores a VM with specification and fails the test on an error.
func createVM(t *testing.T, manager *Manager, identifier string, specification Specification) {
	t.Helper()
	if _, err := manager.Create(context.Background(), identifier, specification); err != nil {
		t.Fatal(err)
	}
}

// TestPinForStartCountsAWakingVM checks that a VM that wakes gets its pin before its unit starts,
// although its records still say it sleeps, so its memory lands on the node of its CPUs.
func TestPinForStartCountsAWakingVM(t *testing.T) {
	manager, runtime := newPinningManager(t)
	specification := testSpecification()
	specification.SleepAfterIdleSeconds = 300
	createVM(t, manager, "machine-1", specification)
	observed, err := manager.store.readObserved("machine-1")
	if err != nil {
		t.Fatal(err)
	}
	observed.State, observed.SleepState = StateStopped, SleepStateSleeping
	if err := manager.store.writeObserved("machine-1", observed); err != nil {
		t.Fatal(err)
	}

	if err := manager.PinForStart(context.Background(), RuntimeMachine{ID: "machine-1", Specification: specification}); err != nil {
		t.Fatal(err)
	}

	if got := runtime.cpuPins["machine-1"]; !slices.Equal(got, []int{0, 1, 2, 3, 4, 5, 6, 7}) {
		t.Fatalf("pin of the waking VM = %v, want the whole pool 0-7", got)
	}
}

// TestPinCPUsWritesOnlyChangedPins checks that a pass leaves a VM that is already on its planned CPUs
// alone, so a steady host makes no pin writes.
func TestPinCPUsWritesOnlyChangedPins(t *testing.T) {
	manager, runtime := newPinningManager(t)
	createVM(t, manager, "machine-1", testSpecification())

	for range 2 {
		if err := manager.PinCPUs(context.Background()); err != nil {
			t.Fatal(err)
		}
	}

	if !slices.Equal(runtime.cpuPinWrites, []string{"machine-1"}) || !slices.Equal(runtime.cpuPins["machine-1"], []int{0, 1}) {
		t.Fatalf("writes = %v, pin = %v, want one write of CPUs 0 and 1", runtime.cpuPinWrites, runtime.cpuPins["machine-1"])
	}
}

// TestPinCPUsShrinksPoolsBeforeHandingOutDedicatedCPUs checks that VMs with shared CPUs get their
// smaller pool before a VM with dedicated CPUs gets its CPUs, so no dedicated CPU is shared for long.
func TestPinCPUsShrinksPoolsBeforeHandingOutDedicatedCPUs(t *testing.T) {
	manager, runtime := newPinningManager(t)
	shared := testSpecification()
	shared.CPUMillicores = 500
	createVM(t, manager, "dedicated-1", testSpecification())
	createVM(t, manager, "shared-1", shared)

	if err := manager.PinCPUs(context.Background()); err != nil {
		t.Fatal(err)
	}

	if !slices.Equal(runtime.cpuPinWrites, []string{"shared-1", "dedicated-1"}) {
		t.Fatalf("write order = %v, want the shared VM first", runtime.cpuPinWrites)
	}
	if !slices.Equal(runtime.cpuPins["shared-1"], []int{2, 3, 4, 5, 6, 7}) {
		t.Fatalf("shared pin = %v, want 2-7", runtime.cpuPins["shared-1"])
	}
}

// TestPinCPUsKeepsPinsWhenAllocationFails checks that a VM with shared CPUs and no pool left makes the
// pass fail without a write, so every VM keeps the pin it has.
func TestPinCPUsKeepsPinsWhenAllocationFails(t *testing.T) {
	manager, runtime := newPinningManager(t)
	wholeHost := testSpecification()
	wholeHost.CPUMillicores = 8000
	shared := testSpecification()
	shared.CPUMillicores = 1500
	createVM(t, manager, "machine-1", wholeHost)
	createVM(t, manager, "machine-2", shared)

	err := manager.PinCPUs(context.Background())

	if err == nil || len(runtime.cpuPinWrites) != 0 {
		t.Fatalf("PinCPUs() = %v with writes %v, want an error and no writes", err, runtime.cpuPinWrites)
	}
}

// TestPinForStartShrinksTheTemporaryVMPool checks that a temporary VM, such as a warm image build, runs in
// the pool even when its size would give it dedicated CPUs, and that a VM that starts during the build
// moves it off the CPUs that the new VM gets.
func TestPinForStartShrinksTheTemporaryVMPool(t *testing.T) {
	manager, runtime := newPinningManager(t)
	var buildPin []int

	err := manager.RunTemporary(context.Background(), "warm-1", testSpecification(), func(machine RuntimeMachine) error {
		if err := manager.PinForStart(context.Background(), machine); err != nil {
			return err
		}
		buildPin = runtime.cpuPins["warm-1"]

		createVM(t, manager, "machine-1", testSpecification())
		return manager.PinForStart(context.Background(), RuntimeMachine{ID: "machine-1", Specification: testSpecification()})
	})

	if err != nil || !slices.Equal(buildPin, []int{0, 1, 2, 3, 4, 5, 6, 7}) ||
		!slices.Equal(runtime.cpuPins["warm-1"], []int{2, 3, 4, 5, 6, 7}) || !slices.Equal(runtime.cpuPins["machine-1"], []int{0, 1}) {
		t.Fatalf("RunTemporary() = %v; warm-1 pin %v then %v, machine-1 pin %v; want the pool 0-7, then 2-7 beside machine-1 on 0 and 1",
			err, buildPin, runtime.cpuPins["warm-1"], runtime.cpuPins["machine-1"])
	}
}

// TestClearCPUPinsMovesPinnedVMsToEveryCPU checks that turning CPU pinning off moves every pinned VM to
// every online CPU, and that a VM without a pin or already on every CPU gets no write.
func TestClearCPUPinsMovesPinnedVMsToEveryCPU(t *testing.T) {
	manager, runtime, _, _ := newTestManager(t)
	for _, identifier := range []string{"machine-1", "machine-2", "machine-3"} {
		createVM(t, manager, identifier, testSpecification())
	}
	runtime.cpuPins = map[string][]int{"machine-1": {0, 1}, "machine-3": {0, 1, 2, 3}}

	err := manager.ClearCPUPins(context.Background(), []int{2, 3, 0, 1})

	if err != nil || !slices.Equal(runtime.cpuPinWrites, []string{"machine-1"}) || !slices.Equal(runtime.cpuPins["machine-1"], []int{0, 1, 2, 3}) {
		t.Fatalf("ClearCPUPins() = %v with writes %v and machine-1 pin %v, want one write that moves machine-1 to CPUs 0-3",
			err, runtime.cpuPinWrites, runtime.cpuPins["machine-1"])
	}
}
