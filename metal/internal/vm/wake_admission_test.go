package vm

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/frappe/atlas/metal/internal/network/traffic"
	"github.com/frappe/atlas/metal/internal/telemetry"
)

func TestAHeldWakeKeepsTheVMAsleepUntilMemoryFrees(t *testing.T) {
	manager, runtime, storage, _ := sleepRestoreManager(t, SleepStateSleeping)
	var availableMiB atomic.Int64
	availableMiB.Store(1024)
	manager.availableMemory = func(context.Context) (int, error) { return int(availableMiB.Load()), nil }

	if err := wakeTestSleep(t.Context(), manager); err != nil {
		t.Fatal(err)
	}
	information, err := manager.Information(t.Context(), "vm-1")
	if err != nil || information.SleepState != SleepStateSleeping || runtime.restores != 0 {
		t.Fatalf("a wake without memory resumed the VM: %+v, restores=%d, %v", information, runtime.restores, err)
	}
	if !manager.HasPendingChange("vm-1") {
		t.Fatal("a held wake lost its pending change")
	}
	samples, err := manager.CollectTelemetry(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	// A held wake is reported on its own, not as a pending change that metald fails to apply.
	if held, pending := sampleValue(samples, "metal_vm_wakes_held"), sampleValue(samples, "metal_vm_pending"); held != 1 || pending != 0 {
		t.Fatalf("a held wake reported %v held and %v pending, want 1 and 0", held, pending)
	}

	availableMiB.Store(4096)
	// Host capacity counts the VM once it is recorded awake, so a kept reservation would count it twice.
	storage.onDiskUsage = func() {
		if len(manager.wakeAdmission.admitted) != 0 {
			t.Error("a restored VM kept its reservation after its awake state was written")
		}
	}
	if err := reconcileSleeping(t.Context(), manager, "vm-1"); err != nil {
		t.Fatal(err)
	}
	information, err = manager.Information(t.Context(), "vm-1")
	if err != nil || information.State != StateRunning || information.SleepState != SleepStateAwake || runtime.restores != 1 {
		t.Fatalf("the wake did not resume after memory freed: %+v, restores=%d, %v", information, runtime.restores, err)
	}
	if len(manager.wakeAdmission.admitted) != 0 || len(manager.heldWakes()) != 0 {
		t.Fatalf("a finished wake kept its reservation or hold: %v", manager.wakeAdmission.admitted)
	}
}

func TestARestartOfASleepingVMCountsInHostCapacityBeforeItBoots(t *testing.T) {
	manager, runtime, storage, _ := sleepRestoreManager(t, SleepStateSleeping)
	manager.availableMemory = func(context.Context) (int, error) { return 4096, nil }
	storage.onDiskUsage = func() {
		information, err := manager.Information(t.Context(), "vm-1")
		if err != nil || information.SleepState != SleepStateAwake || len(manager.wakeAdmission.admitted) != 0 {
			t.Errorf("a booted VM is neither recorded awake nor reserved: %+v, %v", information, err)
		}
	}

	if err := manager.RequestRestart(t.Context(), "vm-1"); err != nil {
		t.Fatal(err)
	}
	if err := manager.Reconcile(t.Context(), "vm-1"); err != nil {
		t.Fatal(err)
	}
	if runtime.starts != 1 || runtime.state != StateRunning {
		t.Fatalf("restart left the VM asleep: %+v", runtime)
	}
}

func TestAWakeWithoutASavedStateCountsInHostCapacityBeforeItBoots(t *testing.T) {
	manager, runtime, storage, _ := sleepRestoreManager(t, SleepStateSleeping)
	manager.availableMemory = func(context.Context) (int, error) { return 4096, nil }
	runtime.hasSavedState = false
	// A step after the cold boot can fail and drop the reservation, so the record must already count the VM.
	storage.onDiskUsage = func() {
		information, err := manager.Information(t.Context(), "vm-1")
		if err != nil || information.SleepState != SleepStateAwake {
			t.Errorf("a cold-booted VM is not recorded awake: %+v, %v", information, err)
		}
	}

	if err := wakeTestSleep(t.Context(), manager); err != nil {
		t.Fatal(err)
	}
	if runtime.starts != 1 || runtime.state != StateRunning {
		t.Fatalf("the wake did not cold boot the VM: %+v", runtime)
	}
}

func TestAnEarlySleepRequestShortensTheIdleTimeoutUntilThePassEnds(t *testing.T) {
	manager, _, _, _ := sleepRestoreManager(t, SleepStateSleeping)
	manager.availableMemory = func(context.Context) (int, error) { return 4096, nil }
	if err := wakeTestSleep(t.Context(), manager); err != nil {
		t.Fatal(err)
	}
	desired, observed, err := manager.newVirtualMachine("vm-1").records()
	if err != nil {
		t.Fatal(err)
	}
	if timeout, isEarlySleep := manager.sleepIdleTimeout(desired); isEarlySleep || timeout != time.Minute {
		t.Fatalf("a VM without a request has timeout %v, early sleep %v", timeout, isEarlySleep)
	}

	manager.wakeAdmission.evictions["vm-1"] = eviction{memoryMiB: 1024, requestedAt: time.Now()}
	if timeout, isEarlySleep := manager.sleepIdleTimeout(desired); !isEarlySleep || timeout != minimumEvictionIdle {
		t.Fatalf("a requested VM has timeout %v, early sleep %v", timeout, isEarlySleep)
	}

	// The fake traffic monitor has no idle sample, as for a VM that served a request, so the VM stays awake.
	manager.traffic = &traffic.Monitor{}
	stopped, err := manager.stopAfterIdle(t.Context(), desired, runtimeMachine(desired, observed.NetworkInterface), RuntimeStatus{State: StateRunning}, &observed, "test")
	if err != nil || stopped {
		t.Fatalf("a VM without an idle sample slept: %v, %v", stopped, err)
	}
	if manager.isEvictionRequested("vm-1") {
		t.Fatal("a VM that stayed awake kept its request, so the next held wake cannot ask another VM")
	}
}

func TestAFailedAwakeWriteKeepsTheWakeReservationUntilTheNextPassRecordsTheVM(t *testing.T) {
	manager, runtime, _, _ := sleepRestoreManager(t, SleepStateSleeping)
	manager.availableMemory = func(context.Context) (int, error) { return 4096, nil }
	// Firecracker holds the memory once the restore returns. A directory in place
	// of the observed record makes the awake write fail after that point.
	observedPath := manager.store.observedPath("vm-1")
	var sleepingRecord []byte
	runtime.onRestore = func() {
		var err error
		if sleepingRecord, err = os.ReadFile(observedPath); err != nil {
			t.Error(err)
		}
		if err := os.Remove(observedPath); err != nil {
			t.Error(err)
		}
		if err := os.MkdirAll(filepath.Join(observedPath, "blocked"), 0o750); err != nil {
			t.Error(err)
		}
	}

	if err := wakeTestSleep(t.Context(), manager); err == nil {
		t.Fatal("the awake record write did not fail")
	}
	if runtime.state != StateRunning || !manager.hasWakeReservation("vm-1") {
		t.Fatalf("a running VM without an awake record lost its reservation: state=%s", runtime.state)
	}
	if manager.WakeReservedMemoryMiB() != 2048 {
		t.Fatalf("host capacity sees %d MiB of wake reservations, want 2048", manager.WakeReservedMemoryMiB())
	}

	// The next pass records the running VM awake, so host capacity counts it and
	// the reservation must go.
	if err := os.RemoveAll(observedPath); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(observedPath, sleepingRecord, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := manager.Reconcile(t.Context(), "vm-1"); err != nil {
		t.Fatal(err)
	}
	if manager.hasWakeReservation("vm-1") {
		t.Fatal("a recorded VM kept its wake reservation, so host capacity counts it twice")
	}
}

func TestAFailedRestoreDropsTheWakeReservation(t *testing.T) {
	manager, runtime, _, _ := sleepRestoreManager(t, SleepStateSleeping)
	manager.availableMemory = func(context.Context) (int, error) { return 4096, nil }
	runtime.restoreError = errors.New("snapshot load failed")

	if err := wakeTestSleep(t.Context(), manager); err == nil {
		t.Fatal("the restore did not fail")
	}
	// Firecracker exits when a restore fails, so the VM holds no memory.
	if runtime.state == StateRunning || manager.hasWakeReservation("vm-1") {
		t.Fatalf("a VM that holds no memory kept its reservation: state=%s", runtime.state)
	}
}

func TestConcurrentWakesNeverReserveMoreThanAvailableMemory(t *testing.T) {
	manager, _, _, _ := newTestManager(t)
	manager.availableMemory = func(context.Context) (int, error) { return 4096, nil }

	var admitted atomic.Int32
	var group sync.WaitGroup
	for index := range 10 {
		group.Go(func() {
			desired := DesiredRecord{ID: fmt.Sprintf("vm-%d", index), Specification: Specification{MemoryMiB: 1024}}
			if manager.admitWake(t.Context(), desired) {
				admitted.Add(1)
			}
		})
	}
	group.Wait()
	if admitted.Load() != 4 {
		t.Fatalf("admitted %d wakes of 1 GiB into 4 GiB", admitted.Load())
	}

	var released string
	for identifier := range manager.wakeAdmission.admitted {
		released = identifier
	}
	manager.releaseWake(released)
	if !manager.admitWake(t.Context(), DesiredRecord{ID: "vm-late", Specification: Specification{MemoryMiB: 1024}}) {
		t.Fatal("a released reservation did not free memory for the next wake")
	}
}

func TestAFailedMemoryCheckDoesNotHoldTheWake(t *testing.T) {
	manager, _, _, _ := newTestManager(t)
	manager.availableMemory = func(context.Context) (int, error) { return 0, errors.New("records are unreadable") }
	if !manager.admitWake(t.Context(), DesiredRecord{ID: "vm-1", Specification: Specification{MemoryMiB: 1024}}) {
		t.Fatal("a failed memory check held the wake")
	}
}

func TestChooseEvictionsTakesTheLongestIdleUntilTheShortfallIsCovered(t *testing.T) {
	candidates := []evictionCandidate{
		{id: "recent", memoryMiB: 4096, idleFor: time.Minute},
		{id: "oldest", memoryMiB: 1024, idleFor: time.Hour},
		{id: "older", memoryMiB: 1024, idleFor: 10 * time.Minute},
		{id: "busy", memoryMiB: 8192, idleFor: minimumEvictionIdle - time.Second},
	}
	for _, test := range []struct {
		shortfallMiB int
		want         []string
	}{
		{shortfallMiB: 0, want: nil},
		{shortfallMiB: 1024, want: []string{"oldest"}},
		{shortfallMiB: 1500, want: []string{"oldest", "older"}},
		{shortfallMiB: 9000, want: []string{"oldest", "older", "recent"}},
		{shortfallMiB: 20000, want: []string{"oldest", "older", "recent"}},
	} {
		var chosen []string
		for _, candidate := range chooseEvictions(slices.Clone(candidates), test.shortfallMiB) {
			chosen = append(chosen, candidate.id)
		}
		if !slices.Equal(chosen, test.want) {
			t.Fatalf("shortfall %d MiB chose %v, want %v", test.shortfallMiB, chosen, test.want)
		}
	}
}

func sampleValue(samples []telemetry.Sample, metric string) float64 {
	for _, sample := range samples {
		if sample.Metric == metric {
			return sample.Value
		}
	}
	return -1
}
