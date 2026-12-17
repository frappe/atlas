package vm

import (
	"context"
	"errors"
	"os"
	"testing"
	"time"
)

func TestReconcileSkipsVirtualMachineRemovedAfterListing(t *testing.T) {
	ctx := context.Background()
	manager, _, _, _ := newTestManager(t)
	if _, err := manager.Create(ctx, "machine-1", testSpecification()); err != nil {
		t.Fatal(err)
	}
	if err := manager.Delete(ctx, "machine-1"); err != nil {
		t.Fatal(err)
	}
	if err := manager.Reconcile(ctx, "machine-1"); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(manager.store.virtualMachineDirectory("machine-1")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("records remain after destroy: %v", err)
	}

	operations := map[string]func(context.Context, string) error{
		"reconcile":     manager.Reconcile,
		"sleep restore": manager.RestoreSleepState,
		"sleep upload":  manager.OffloadSleepArtifacts,
	}
	for name, operation := range operations {
		if err := operation(ctx, "machine-1"); err != nil {
			t.Errorf("%s of a removed VM failed: %v", name, err)
		}
	}
}

func TestReconcileFailsWhenObservedRecordIsMissing(t *testing.T) {
	ctx := context.Background()
	manager, _, _, _ := newTestManager(t)
	if _, err := manager.Create(ctx, "machine-1", testSpecification()); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(manager.store.observedPath("machine-1")); err != nil {
		t.Fatal(err)
	}
	if err := manager.Reconcile(ctx, "machine-1"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("error = %v, want ErrNotFound", err)
	}
}

func TestSetNetworkDoesNotWaitForFirstBootImageImport(t *testing.T) {
	ctx := context.Background()
	manager, _, _, storage := newTestManager(t)
	storage.hasDisk = false
	specification := testSpecification()
	if _, err := manager.Create(ctx, "machine-1", specification); err != nil {
		t.Fatal(err)
	}

	var setNetworkError error
	storage.onImport = func() {
		requestContext, cancel := context.WithTimeout(ctx, time.Second)
		defer cancel()
		setNetworkError = manager.SetNetwork(requestContext, "machine-1", specification.Network)
	}
	if err := manager.Reconcile(ctx, "machine-1"); err != nil {
		t.Fatal(err)
	}
	if storage.imports != 1 || setNetworkError != nil {
		t.Fatalf("imports = %d, set network error = %v", storage.imports, setNetworkError)
	}

	if err := manager.Reconcile(ctx, "machine-1"); err != nil {
		t.Fatal(err)
	}
	if storage.imports != 1 {
		t.Fatalf("a booted VM imported its image again: imports = %d", storage.imports)
	}
}

func TestReconcileDoesNotImportTheImageOfAVirtualMachineWithADisk(t *testing.T) {
	ctx := context.Background()
	manager, _, _, storage := newTestManager(t)
	if _, err := manager.Create(ctx, "machine-1", testSpecification()); err != nil {
		t.Fatal(err)
	}
	if err := manager.Reconcile(ctx, "machine-1"); err != nil {
		t.Fatal(err)
	}
	if storage.imports != 0 {
		t.Fatalf("imports = %d, want 0", storage.imports)
	}
}

func TestReconcileRecordsAFailedFirstBootImageImport(t *testing.T) {
	ctx := context.Background()
	manager, _, _, storage := newTestManager(t)
	storage.hasDisk = false
	storage.importError = errors.New("download failed")
	if _, err := manager.Create(ctx, "machine-1", testSpecification()); err != nil {
		t.Fatal(err)
	}
	if err := manager.Reconcile(ctx, "machine-1"); err == nil {
		t.Fatal("reconcile succeeded while the import failed")
	}
	observed, err := manager.store.readObserved("machine-1")
	if err != nil {
		t.Fatal(err)
	}
	if observed.Phase != phaseStorage || observed.Error == nil || observed.Error.LocalDetail != "download failed" {
		t.Fatalf("observed phase = %q, error = %+v", observed.Phase, observed.Error)
	}
}

func TestInterfaceReconcilesOnlyItsNetwork(t *testing.T) {
	manager, runtime, network, storage := newTestManager(t)
	ctx := context.Background()
	specification := Specification{Kind: KindInterface, Network: NetworkConfiguration{WireGuardMeshIPv6: "fdaa:1:0:2a::8"}}
	if _, err := manager.Create(ctx, "vif-42-0008", specification); err != nil {
		t.Fatal(err)
	}

	if err := manager.Reconcile(ctx, "vif-42-0008"); err != nil {
		t.Fatal(err)
	}
	information, err := manager.Information(ctx, "vif-42-0008")
	if err != nil {
		t.Fatal(err)
	}
	if information.State != StateRunning || !network.lastEnsure.HasProcessNamespace {
		t.Fatalf("state %s, process namespace %t", information.State, network.lastEnsure.HasProcessNamespace)
	}
	if runtime.starts+runtime.coldStarts+runtime.restores != 0 {
		t.Fatal("an interface started a guest")
	}
	runtime.cpuLimit = 1000
	if err := manager.LimitCPUBursts(ctx); err != nil || runtime.cpuLimitSets != 0 {
		t.Fatalf("CPU burst pass: %v, %d CPU limit sets", err, runtime.cpuLimitSets)
	}

	if err := manager.Delete(ctx, "vif-42-0008"); err != nil {
		t.Fatal(err)
	}
	if err := manager.Reconcile(ctx, "vif-42-0008"); err != nil {
		t.Fatal(err)
	}
	if !network.lastRelease.HasProcessNamespace || runtime.removes != 0 || storage.releases != 0 {
		t.Fatalf("release %+v, runtime removes %d, storage releases %d", network.lastRelease, runtime.removes, storage.releases)
	}
	if _, err := manager.Information(ctx, "vif-42-0008"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("records remain after delete: %v", err)
	}
}
