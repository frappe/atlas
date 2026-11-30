package vm

import (
	"context"
	"errors"
	"testing"
)

const newKernelSHA256 = "cccccccccccccccccccccccccccccccccccccccccccccccccccccccccccccccc"

func setKernel(t *testing.T, manager *Manager) {
	t.Helper()
	if err := manager.SetKernel(context.Background(), "vm-1", "https://example.com/new-kernel", newKernelSHA256); err != nil {
		t.Fatal(err)
	}
	if err := manager.Reconcile(context.Background(), "vm-1"); err != nil {
		t.Fatal(err)
	}
}

func TestSetKernelRestartsOnceIntoTheNewKernel(t *testing.T) {
	manager, runtime := newRescueManager(t)
	runtime.hasSavedState = true

	setKernel(t, manager)
	desired, err := manager.store.readDesired("vm-1")
	if err != nil {
		t.Fatal(err)
	}
	if desired.Specification.Image.KernelSHA256 != newKernelSHA256 || runtime.starts != 2 || runtime.hasSavedState {
		t.Fatalf("kernel=%s starts=%d saved state=%t, want new kernel, a cold restart and no saved state",
			desired.Specification.Image.KernelSHA256, runtime.starts, runtime.hasSavedState)
	}

	setKernel(t, manager)
	if runtime.starts != 2 {
		t.Fatalf("a repeat with the same kernel restarted the VM: starts=%d", runtime.starts)
	}
}

func TestSetKernelRejectsRescueModeAndStoppedVM(t *testing.T) {
	manager, _ := newRescueManager(t)
	ctx := context.Background()

	if err := manager.EnableRescueMode(ctx, "vm-1", testRescueImage()); err != nil {
		t.Fatal(err)
	}
	if err := manager.SetKernel(ctx, "vm-1", "https://example.com/new-kernel", newKernelSHA256); !errors.Is(err, ErrRescueMode) {
		t.Fatalf("rescue mode error = %v, want ErrRescueMode", err)
	}

	if err := manager.DisableRescueMode(ctx, "vm-1"); err != nil {
		t.Fatal(err)
	}
	if err := manager.SetPowerState(ctx, "vm-1", StateStopped); err != nil {
		t.Fatal(err)
	}
	if err := manager.SetKernel(ctx, "vm-1", "https://example.com/new-kernel", newKernelSHA256); !errors.Is(err, ErrConflict) {
		t.Fatalf("stopped VM error = %v, want ErrConflict", err)
	}
}
