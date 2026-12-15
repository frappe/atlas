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
