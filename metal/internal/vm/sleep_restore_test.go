package vm

import (
	"context"
	"errors"
	"fmt"
	"testing"

	"github.com/frappe/atlas/metal/internal/network/traffic"
)

func sleepRestoreManager(t *testing.T, state SleepState) (*Manager, *fakeRuntime, *fakeStorage, *sleepSnapshots) {
	t.Helper()
	manager, runtime, storage, snapshots := sleepyManager(t)
	if state != SleepStateSleeping {
		request := SleepStateRequest{Memory: sleepTarget()}
		if state == SleepStateComa {
			request.Disk = sleepTarget()
		}
		if err := manager.OffloadSleepState(t.Context(), "vm-1", request); err != nil {
			t.Fatal(err)
		}
		if err := manager.offloadSleepArtifacts(t.Context(), "vm-1"); err != nil {
			t.Fatal(err)
		}
	}
	// The snapshot fake restores the disk; HasDisk reads the separate storage fake.
	storage.hasDisk = true
	return manager, runtime, storage, snapshots
}

func TestRepeatedSleepRestoreFailuresColdBootTheExistingDisk(t *testing.T) {
	for _, state := range []SleepState{SleepStateSleeping, SleepStateDeepSleeping, SleepStateComa} {
		for _, resultState := range []State{StateRunning, StatePaused} {
			t.Run(string(state)+"/"+string(resultState), func(t *testing.T) {
				manager, runtime, storage, _ := sleepRestoreManager(t, state)
				releases := storage.releases
				runtime.restoreError = errors.New("snapshot load failed")
				runtime.restoreFailureState = StateFailed
				if err := manager.SetPowerState(t.Context(), "vm-1", resultState); err != nil {
					t.Fatal(err)
				}
				for range maximumRestoreAttempts - 1 {
					if err := reconcileSleeping(t.Context(), manager, "vm-1"); err == nil {
						t.Fatal("a failed restore reported success")
					}
					if runtime.coldStarts != 0 || !runtime.hasSavedState {
						t.Fatalf("one failed restore discarded the saved state: %+v", runtime)
					}
				}
				if err := reconcileSleeping(t.Context(), manager, "vm-1"); err != nil {
					t.Fatal(err)
				}
				if err := manager.Reconcile(t.Context(), "vm-1"); err != nil {
					t.Fatal(err)
				}
				information, err := manager.Information(t.Context(), "vm-1")
				if err != nil || information.State != resultState || information.SleepState != SleepStateAwake || information.Error != nil {
					t.Fatalf("fallback did not complete: %+v, %v", information, err)
				}
				if runtime.coldStarts != 1 || runtime.removes != 1 || runtime.hasSavedState || runtime.restores+runtime.restoresPaused != maximumRestoreAttempts || storage.releases != releases {
					t.Fatalf("fallback repeated, retained memory, or released the disk: runtime=%+v storage=%+v", runtime, storage)
				}
			})
		}
	}
}

func TestASleepingVMWithoutItsLocalSaveStaysAsleepUntilWoken(t *testing.T) {
	manager, runtime, _, _ := sleepRestoreManager(t, SleepStateSleeping)
	// Inspect removed the save, as after a Firecracker upgrade.
	runtime.hasSavedState = false
	manager.traffic = &traffic.Monitor{}
	// The fixture has no TAP hook, so the traffic watch fails after the VM stays stopped.
	if err := manager.Reconcile(t.Context(), "vm-1"); !errors.Is(err, traffic.ErrNotFound) {
		t.Fatalf("expected a missing traffic hook, got %v", err)
	}
	if runtime.starts != 0 || runtime.state != StateStopped {
		t.Fatalf("reconcile woke a sleeping VM: %+v", runtime)
	}

	if err := wakeTestSleep(t.Context(), manager); err != nil {
		t.Fatal(err)
	}
	information, err := manager.Information(t.Context(), "vm-1")
	if err != nil || information.State != StateRunning || information.SleepState != SleepStateAwake {
		t.Fatalf("wake did not boot the VM: %+v, %v", information, err)
	}
	if runtime.starts != 1 || runtime.restores != 0 {
		t.Fatalf("wake did not cold boot: %+v", runtime)
	}
}

func TestARestartStartsASleepingVMWithoutItsLocalSave(t *testing.T) {
	manager, runtime, _, _ := sleepRestoreManager(t, SleepStateSleeping)
	runtime.hasSavedState = false
	manager.traffic = &traffic.Monitor{}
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

func TestAnIncompatibleRemoteCheckpointColdBootsTheDisk(t *testing.T) {
	for _, state := range []SleepState{SleepStateDeepSleeping, SleepStateComa} {
		t.Run(string(state), func(t *testing.T) {
			manager, runtime, _, _ := sleepRestoreManager(t, state)
			runtime.hasSavedState = false
			runtime.installError = fmt.Errorf("%w: old build", ErrSavedStateIncompatible)
			if err := wakeTestSleep(t.Context(), manager); err != nil {
				t.Fatal(err)
			}
			information, err := manager.Information(t.Context(), "vm-1")
			if err != nil || information.State != StateRunning || information.SleepState != SleepStateAwake || information.Error != nil {
				t.Fatalf("wake did not cold boot: %+v, %v", information, err)
			}
			if runtime.coldStarts != 1 || runtime.restores != 0 {
				t.Fatalf("wake restored incompatible memory: %+v", runtime)
			}
		})
	}
}

func TestSleepRestoreKeepsAGuestThatResumedDespiteAnError(t *testing.T) {
	manager, runtime, _, _ := sleepRestoreManager(t, SleepStateDeepSleeping)
	runtime.restoreError = errors.New("saved state cleanup failed")
	runtime.restoreFailureState = StateRunning
	if err := wakeTestSleep(t.Context(), manager); err != nil {
		t.Fatal(err)
	}
	if runtime.coldStarts != 0 || runtime.removes != 0 || runtime.state != StateRunning {
		t.Fatalf("fallback replaced a resumed guest: %+v", runtime)
	}
}

func TestAGuestResumedFromARemoteCheckpointNeverCountsOnThatCheckpointAgain(t *testing.T) {
	for _, state := range []SleepState{SleepStateDeepSleeping, SleepStateComa} {
		t.Run(string(state), func(t *testing.T) {
			manager, runtime, _, _ := sleepRestoreManager(t, state)
			// The guest writes to its disk from here on. If it dies before the awake record,
			// the remote memory no longer matches the disk, so the record must not offer it.
			runtime.onRestore = func() {
				observed, err := manager.store.readObserved("vm-1")
				if err != nil || observed.hasRemoteSleepState() {
					t.Errorf("the guest runs while the record still offers the remote checkpoint: %q, %v", observed.SleepState, err)
				}
			}

			if err := wakeTestSleep(t.Context(), manager); err != nil {
				t.Fatal(err)
			}
			if runtime.restores != 1 {
				t.Fatalf("restores = %d, want 1", runtime.restores)
			}
		})
	}
}

func TestSleepRestoreFallbackStopsOnCancellationOrAMissingDisk(t *testing.T) {
	for _, failure := range []string{"canceled", "deadline", "disk", "download"} {
		t.Run(failure, func(t *testing.T) {
			manager, runtime, storage, snapshots := sleepRestoreManager(t, SleepStateComa)
			runtime.restoreError = errors.New("snapshot load failed")
			switch failure {
			case "canceled":
				runtime.restoreError = context.Canceled
			case "deadline":
				runtime.restoreError = context.DeadlineExceeded
			case "disk":
				storage.hasDisk = false
			case "download":
				snapshots.downloadError = errors.New("expired URL")
			}
			if err := wakeTestSleep(t.Context(), manager); err == nil {
				t.Fatal("wake failure was hidden")
			}
			// Once the checkpoint is installed, the host holds it as a local save, and only that save can resume.
			wantSleepState := SleepStateSleeping
			if failure == "download" {
				wantSleepState = SleepStateComa
			}
			information, err := manager.Information(t.Context(), "vm-1")
			if err != nil || information.Error == nil || information.SleepState != wantSleepState || runtime.coldStarts != 0 || runtime.removes != 0 {
				t.Fatalf("failed wake discarded memory or booted: %+v, %v; runtime=%+v", information, err, runtime)
			}
		})
	}
}

func TestSleepRestoreFallbackRetryDoesNotReloadRemoteMemory(t *testing.T) {
	for _, failure := range []string{"cleanup", "boot"} {
		t.Run(failure, func(t *testing.T) {
			manager, runtime, storage, snapshots := sleepRestoreManager(t, SleepStateComa)
			runtime.restoreError = errors.New("snapshot load failed")
			if failure == "cleanup" {
				runtime.deleteError = errors.New("saved state cleanup failed")
			} else {
				runtime.coldStartError = errors.New("cold boot failed")
			}
			if err := manager.SetPowerState(t.Context(), "vm-1", StateRunning); err != nil {
				t.Fatal(err)
			}
			for range maximumRestoreAttempts {
				if err := reconcileSleeping(t.Context(), manager, "vm-1"); err == nil {
					t.Fatal("restore or fallback failure was hidden")
				}
			}
			information, err := manager.Information(t.Context(), "vm-1")
			if err != nil || information.Error == nil || information.SleepState != SleepStateAwake {
				t.Fatalf("failed fallback kept remote memory eligible: %+v, %v", information, err)
			}
			downloads := len(snapshots.downloads)
			runtime.deleteError, runtime.coldStartError, runtime.restoreError = nil, nil, nil
			restarted, err := NewManager(manager.configuration, ManagerDependencies{Runtime: runtime, Network: manager.network,
				Storage: storage, Snapshots: snapshots, Telemetry: manager.telemetry})
			if err != nil {
				t.Fatal(err)
			}
			if err := restarted.Reconcile(t.Context(), "vm-1"); err != nil {
				t.Fatal(err)
			}
			wantRestores := maximumRestoreAttempts
			if failure == "cleanup" {
				wantRestores++
			}
			if runtime.state != StateRunning || runtime.restores != wantRestores || len(snapshots.downloads) != downloads {
				t.Fatalf("retry restored stale memory: runtime=%+v downloads=%v", runtime, snapshots.downloads)
			}
		})
	}
}

func TestANewSaveOfAPausedGuestReplacesTheRemoteCheckpoint(t *testing.T) {
	manager, runtime, _, snapshots := sleepRestoreManager(t, SleepStateDeepSleeping)
	// The guest resumed paused, but the record still shows the remote checkpoint.
	runtime.state, runtime.hasSavedState = StatePaused, false

	if err := reconcileSleeping(t.Context(), manager, "vm-1"); err != nil {
		t.Fatal(err)
	}

	information, err := manager.Information(t.Context(), "vm-1")
	if err != nil || information.SleepSnapshot != nil || information.Error != nil {
		t.Fatalf("the new local save kept the remote checkpoint: %+v, %v", information, err)
	}
	if runtime.saves != 1 || len(snapshots.downloads) != 0 {
		t.Fatalf("the guest resumed the older remote checkpoint: runtime=%+v downloads=%v", runtime, snapshots.downloads)
	}
}

func TestAWakeForgetsTheCheckpoint(t *testing.T) {
	manager, _, _, _ := sleepRestoreManager(t, SleepStateComa)
	if err := wakeTestSleep(t.Context(), manager); err != nil {
		t.Fatal(err)
	}
	information, err := manager.Information(t.Context(), "vm-1")
	if err != nil || information.SleepState != SleepStateAwake || information.SleepSnapshot != nil {
		t.Fatalf("an awake VM still reports its checkpoint: %+v, %v", information, err)
	}
}
