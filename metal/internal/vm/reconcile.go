package vm

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"github.com/frappe/atlas/metal/internal/network/traffic"
)

// Phase names the host operation in progress. It is stored in the observed
// record so an operator can find where a pass stopped.
const (
	phaseInspect        = "inspect"
	phaseNetwork        = "network"
	phaseStorage        = "storage"
	phaseStart          = "start"
	phaseStop           = "stop"
	phasePause          = "pause"
	phaseResume         = "resume"
	phaseRestart        = "restart"
	phaseMetadata       = "metadata"
	phaseDisk           = "disk"
	phaseSnapshot       = "snapshot"
	phaseSaveState      = "save-state"
	phaseRestoreState   = "restore-state"
	phaseDestroyRuntime = "destroy-runtime"
	phaseDestroyNetwork = "destroy-network"
	phaseDestroyStorage = "destroy-storage"
)

func isRoutinePhase(phase string) bool {
	return phase == phaseInspect || phase == phaseNetwork || phase == phaseStorage
}

// Reconcile moves observed VM state toward the latest desired record.
func (manager *Manager) Reconcile(ctx context.Context, identifier string) error {
	if err := manager.importFirstBootImage(ctx, identifier); err != nil {
		return err
	}
	return manager.reconcile(ctx, identifier, false)
}

// RestoreSleepState reconciles VMs whose sleep state is in object storage, so a
// slow download does not hold a normal VM worker.
func (manager *Manager) RestoreSleepState(ctx context.Context, identifier string) error {
	// Skip a VM without remote sleep state before the VM lock, so this loop does not keep the normal reconcile out.
	if observed, err := manager.store.readObserved(identifier); err == nil && !observed.hasRemoteSleepState() {
		return nil
	}
	return manager.reconcile(ctx, identifier, true)
}

func (manager *Manager) reconcile(ctx context.Context, identifier string, remote bool) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	virtualMachine := manager.newVirtualMachine(identifier)
	unlock, acquired := manager.operationLocks.TryLock(identifier)
	if !acquired {
		return nil
	}
	defer unlock()

	// Migration sources and incoming destinations pause normal reconciliation.
	if manager.isMigrating(identifier) {
		return nil
	}

	desired, observed, err := virtualMachine.records()
	if virtualMachine.isRemoved(err) {
		// A pass lists IDs before it starts; a delete can finish in between.
		return nil
	}
	if err != nil {
		return err
	}
	if observed.hasRemoteSleepState() != remote {
		return nil
	}
	return manager.reconcileRecords(ctx, desired, observed)
}

// importFirstBootImage imports the image of a VM that has not booted yet,
// before reconcile takes the VM operation lock. An import can take minutes,
// and API writes such as SetNetwork wait for that lock.
func (manager *Manager) importFirstBootImage(ctx context.Context, identifier string) error {
	if manager.isMigrating(identifier) {
		return nil
	}

	virtualMachine := manager.newVirtualMachine(identifier)
	desired, observed, err := virtualMachine.records()
	if virtualMachine.isRemoved(err) {
		return nil
	}
	if err != nil {
		return err
	}
	if desired.State != StateRunning || observed.Generation != 0 {
		return nil
	}
	// A VM can have a disk before its first applied generation. A kernel change
	// since then no longer matches the image manifest, so only a VM without a disk imports.
	if hasDisk, err := manager.storage.HasDisk(ctx, identifier); err != nil || hasDisk {
		return err
	}
	if err := manager.storage.EnsureImage(ctx, desired.Specification.Image); err != nil {
		return manager.recordImportFailure(ctx, identifier, err)
	}
	return nil
}

// recordImportFailure stores a failed import in the observed record under the
// VM operation lock, so status readers see it as they see other phase errors.
func (manager *Manager) recordImportFailure(ctx context.Context, identifier string, importError error) error {
	unlock, acquired := manager.operationLocks.TryLock(identifier)
	if !acquired {
		return importError
	}
	defer unlock()

	observed, err := manager.store.readObserved(identifier)
	if err != nil {
		return errors.Join(importError, err)
	}
	return manager.runOperation(ctx, identifier, &observed, newOperationID(), phaseStorage, func() error {
		return importError
	})
}

func (manager *Manager) reconcileRecords(ctx context.Context, desired DesiredRecord, observed ObservedRecord) error {
	if pending, err := manager.hasPendingSleepTransfer(desired, observed); err != nil {
		return err
	} else if pending {
		return manager.maintainSleepTransfer(ctx, desired, observed)
	}
	operationID := newOperationID()
	acceptedAt := manager.desiredWrittenAt(desired.ID)
	defer manager.settleWake(ctx, desired, observed)

	var err error
	if desired.State == StateDestroyed {
		err = manager.reconcileDestroyed(ctx, desired, observed, operationID)
	} else if desired.Specification.IsInterface() {
		err = manager.reconcileInterface(ctx, desired, observed, operationID)
	} else {
		err = manager.reconcileActive(ctx, desired, observed, operationID)
	}
	if err == nil {
		manager.recordAction(desired, observed, acceptedAt)
	}
	return err
}

// reconcileActive applies network, restart, power, shape, and disk changes.
func (manager *Manager) reconcileActive(
	ctx context.Context,
	desired DesiredRecord,
	observed ObservedRecord,
	operationID string,
) error {
	var networkInterface NetworkInterface
	err := manager.runOperation(ctx, desired.ID, &observed, operationID, phaseNetwork, func() error {
		var ensureError error
		networkInterface, ensureError = manager.network.Ensure(ctx, manager.networkRequest(desired))
		return ensureError
	})
	if err != nil {
		return err
	}

	observed.NetworkInterface = networkInterface
	machine := runtimeMachine(desired, networkInterface)
	discardSavedState := desired.State == StateStopped || desired.SpecificationGeneration > observed.SpecificationGeneration ||
		desired.RestartGeneration > observed.RestartGeneration
	if discardSavedState && observed.SleepState == SleepStateComa {
		if err := manager.runOperation(ctx, desired.ID, &observed, operationID, phaseStorage, func() error {
			record, err := manager.readSleepRecord(desired.ID)
			if err != nil {
				return err
			}
			return manager.restoreSleepDisk(ctx, desired.ID, record)
		}); err != nil {
			return err
		}
	}

	if desired.State == StateStopped {
		// An inspect error falls through, because the hard stop can still kill an unresponsive process.
		status, err := manager.runtime.Inspect(ctx, machine)
		if err == nil && status.State == StateStopped && observed.State == StateStopped && observed.Error == nil &&
			observed.Generation == desired.Generation && observed.RestartGeneration == desired.RestartGeneration {
			observed.completeOperation()
			return manager.store.writeObserved(desired.ID, observed)
		}
		return manager.reconcileHardStop(ctx, desired, machine, &observed, operationID)
	}

	if desired.SpecificationGeneration > observed.SpecificationGeneration ||
		desired.RestartGeneration > observed.RestartGeneration {
		if err := manager.runOperation(ctx, desired.ID, &observed, operationID, phaseStop, func() error {
			return manager.runtime.DeleteSavedState(ctx, machine)
		}); err != nil {
			return err
		}
	}

	status, err := manager.inspect(ctx, desired.ID, machine, &observed, operationID)
	if err != nil {
		return err
	}
	if isWaking(desired, observed, status) && !manager.isWaitingForTraffic(desired, observed) {
		// A held wake keeps its pending change, so a later pass tries it again.
		if !manager.admitWake(ctx, desired) {
			return nil
		}

		// Without a saved state the VM cold boots, so host capacity must count it before a later step can fail.
		if !status.HasSavedState && !hasCurrentRemoteSleepState(desired, observed) {
			observed.SleepState = SleepStateAwake
			if err := manager.store.writeObserved(desired.ID, observed); err != nil {
				return err
			}
			manager.releaseWake(desired.ID)
		}
	}
	status, reconcileComplete, err := manager.reconcileSavedState(ctx, desired, machine, &observed, operationID, status)
	if err != nil || reconcileComplete {
		return err
	}

	if observed.RestartGeneration < desired.RestartGeneration {
		status, err = manager.applyRestart(ctx, desired.ID, machine, status, &observed, operationID)
		if err != nil {
			return err
		}
		observed.RestartGeneration = desired.RestartGeneration
	}

	previousState := status.State
	status, err = manager.applyDesiredState(ctx, desired.ID, machine, status, desired.State, &observed, operationID)
	if err != nil {
		return err
	}
	observed.IsInRescueMode = manager.runtime.IsInRescueMode(desired.ID)
	if previousState != StateRunning && status.State == StateRunning {
		manager.resetIdle(desired)
	}
	if desired.Generation != observed.Generation {
		if err := manager.applyDesiredSpecification(ctx, desired, machine, status, &observed, operationID); err != nil {
			return err
		}
		observed.Generation = desired.Generation
		observed.SpecificationGeneration = desired.SpecificationGeneration
	}
	if err := manager.runOperation(ctx, desired.ID, &observed, operationID, phaseStorage, func() error {
		var usageError error
		observed.Disk, usageError = manager.storage.DiskUsage(ctx, desired.ID)
		return usageError
	}); err != nil {
		return err
	}

	stopped, err := manager.stopAfterIdle(ctx, desired, machine, status, &observed, operationID)
	if err != nil || stopped {
		return err
	}

	observed.State = status.State
	observed.SleepState = SleepStateAwake
	observed.completeOperation()

	if err := manager.store.writeObserved(desired.ID, observed); err != nil {
		return err
	}
	// A wake whose awake write failed after the restore is recorded here.
	manager.releaseWake(desired.ID)
	return nil
}

// reconcileInterface applies only the network, because an interface has no guest, disk or
// compute. It runs while its network exists, whatever power state a caller requests.
func (manager *Manager) reconcileInterface(ctx context.Context, desired DesiredRecord, observed ObservedRecord, operationID string) error {
	err := manager.runOperation(ctx, desired.ID, &observed, operationID, phaseNetwork, func() error {
		var ensureError error
		observed.NetworkInterface, ensureError = manager.network.Ensure(ctx, manager.networkRequest(desired))
		return ensureError
	})
	if err != nil {
		return err
	}

	observed.State = StateRunning
	observed.SleepState = SleepStateAwake
	observed.Generation = desired.Generation
	observed.SpecificationGeneration = desired.SpecificationGeneration
	observed.RestartGeneration = desired.RestartGeneration
	observed.completeOperation()
	return manager.store.writeObserved(desired.ID, observed)
}

// reconcileSavedState applies the desired state when saved state is present.
func (manager *Manager) reconcileSavedState(
	ctx context.Context,
	desired DesiredRecord,
	machine RuntimeMachine,
	observed *ObservedRecord,
	operationID string,
	status RuntimeStatus,
) (RuntimeStatus, bool, error) {
	hasRemoteState := hasCurrentRemoteSleepState(desired, *observed)
	if !status.HasSavedState && !hasRemoteState {
		// Inspect removes a local save that this Firecracker cannot resume, such as after an upgrade.
		// The VM stays asleep, and its next wake cold boots the disk.
		if status.State == StateStopped && observed.SleepState == SleepStateSleeping && manager.isWaitingForTraffic(desired, *observed) {
			return status, true, manager.sleepUntilTraffic(desired, observed, SleepStateSleeping)
		}
		return status, false, nil
	}

	if status.State == StateRunning {
		if err := manager.runtime.DeleteSavedState(ctx, machine); err != nil {
			return status, false, fmt.Errorf("delete stale saved state for VM %s: %w", desired.ID, err)
		}
		manager.stopTrafficWatch(traffic.Target{VirtualMachineID: desired.ID, UserID: desired.UserID})
		status.HasSavedState = false
		return status, false, nil
	}

	if status.State == StatePaused {
		if err := manager.runOperation(ctx, desired.ID, observed, operationID, phaseSaveState, func() error {
			return manager.saveAndStop(ctx, machine)
		}); err != nil {
			return status, false, err
		}
		status.State = StateStopped
		// The new local save is newer than any remote checkpoint.
		hasRemoteState = false
		observed.SleepState = SleepStateSleeping
	}

	// Firecracker exits when a restore fails. The unit stays failed, and the saved state stays on disk.
	if status.State != StateStopped && status.State != StateFailed {
		return status, false, &TransitionError{DesiredState: desired.State, ObservedState: status.State}
	}

	switch desired.State {
	case StateRunning:
		if manager.isWaitingForTraffic(desired, *observed) {
			sleepState := observed.SleepState
			if !hasRemoteState {
				sleepState = SleepStateSleeping
			}
			return status, true, manager.sleepUntilTraffic(desired, observed, sleepState)
		}
		if err := manager.restoreSavedState(ctx, desired, machine, observed, operationID, StateRunning); err != nil {
			return status, false, err
		}
		return RuntimeStatus{State: StateRunning}, false, nil
	case StatePaused:
		if err := manager.restoreSavedState(ctx, desired, machine, observed, operationID, StatePaused); err != nil {
			return status, false, err
		}
		return RuntimeStatus{State: StatePaused}, false, nil
	default:
		return status, false, &TransitionError{DesiredState: desired.State, ObservedState: status.State}
	}
}

// isWaitingForTraffic reports whether a stopped Sleepy VM has no wake request, restart, or other desired change.
func (manager *Manager) isWaitingForTraffic(desired DesiredRecord, observed ObservedRecord) bool {
	return desired.State == StateRunning && desired.Specification.SleepAfterIdleSeconds > 0 && manager.traffic != nil &&
		desired.Generation == observed.Generation && desired.SpecificationGeneration == observed.SpecificationGeneration &&
		desired.RestartGeneration == observed.RestartGeneration
}

// hasCurrentRemoteSleepState reports whether a remote checkpoint can restore the current specification.
func hasCurrentRemoteSleepState(desired DesiredRecord, observed ObservedRecord) bool {
	return observed.hasRemoteSleepState() &&
		desired.SpecificationGeneration == observed.SpecificationGeneration && desired.RestartGeneration == observed.RestartGeneration
}

// sleepUntilTraffic keeps a VM stopped and wakes it on its next packet.
func (manager *Manager) sleepUntilTraffic(desired DesiredRecord, observed *ObservedRecord, sleepState SleepState) error {
	target := traffic.Target{VirtualMachineID: desired.ID, UserID: desired.UserID}
	if err := manager.traffic.StartWatching(target); err != nil {
		return fmt.Errorf("watch traffic for VM %s: %w", desired.ID, err)
	}
	return manager.writeAppliedState(desired, observed, StateStopped, sleepState)
}

// restoreSavedState restores a saved runtime and records its resulting state.
func (manager *Manager) restoreSavedState(
	ctx context.Context,
	desired DesiredRecord,
	machine RuntimeMachine,
	observed *ObservedRecord,
	operationID string,
	resultState State,
) error {
	restore := manager.runtime.Restore
	if resultState == StatePaused {
		restore = manager.runtime.RestorePaused
	}
	if err := manager.runOperation(ctx, desired.ID, observed, operationID, phaseRestoreState, func() error {
		err := manager.restoreSleepArtifacts(ctx, desired, machine, *observed)
		if errors.Is(err, ErrSavedStateIncompatible) {
			return manager.coldBootSleepingDisk(ctx, machine, observed, resultState, err)
		}
		if err != nil {
			return err
		}
		if observed.hasRemoteSleepState() {
			// The installed save has the checkpoint identity. Recording it as a local save stops the
			// remote checkpoint from counting, so a guest that runs and dies before writeAppliedState
			// never resumes the remote memory over the disk it changed.
			observed.SleepState = SleepStateSleeping
			if err := manager.store.writeObserved(desired.ID, *observed); err != nil {
				return err
			}
		}
		if err := restore(ctx, machine); err != nil {
			return manager.recoverSleepRestore(ctx, machine, observed, resultState, err)
		}
		manager.clearRestoreFailures(desired.ID)
		return nil
	}); err != nil {
		if resultState == StateRunning && manager.traffic != nil && desired.Specification.SleepAfterIdleSeconds > 0 {
			err = errors.Join(err, manager.traffic.StartWatching(traffic.Target{VirtualMachineID: desired.ID, UserID: desired.UserID}))
		}
		return err
	}
	if resultState == StateRunning {
		manager.resetIdle(desired)
	}
	manager.stopTrafficWatch(traffic.Target{VirtualMachineID: desired.ID, UserID: desired.UserID})
	return manager.writeAppliedState(desired, observed, resultState, SleepStateAwake)
}

// maximumRestoreAttempts is how many times a wake tries the saved state before it cold boots the disk.
const maximumRestoreAttempts = 3

func (manager *Manager) recoverSleepRestore(ctx context.Context, machine RuntimeMachine, observed *ObservedRecord, resultState State, cause error) error {
	if ctx.Err() != nil || errors.Is(cause, context.Canceled) || errors.Is(cause, context.DeadlineExceeded) {
		return cause
	}
	status, err := manager.runtime.Inspect(ctx, machine)
	if err != nil {
		return errors.Join(cause, err)
	}
	if status.State == resultState {
		manager.clearRestoreFailures(machine.ID)
		return nil
	}
	// A transient runtime error must not discard guest memory that a retry could restore.
	if manager.countRestoreFailure(machine.ID) < maximumRestoreAttempts {
		return cause
	}
	return manager.coldBootSleepingDisk(ctx, machine, observed, resultState, cause)
}

// coldBootSleepingDisk discards the saved memory and boots the existing disk.
func (manager *Manager) coldBootSleepingDisk(ctx context.Context, machine RuntimeMachine, observed *ObservedRecord, resultState State, cause error) error {
	hasDisk, err := manager.storage.HasDisk(ctx, machine.ID)
	if err != nil {
		return errors.Join(cause, err)
	}
	if !hasDisk {
		return fmt.Errorf("cannot cold boot VM %s without its disk: %w", machine.ID, cause)
	}

	// A failed cold boot must not retry remote memory over a disk the guest may have changed.
	observed.SleepState = SleepStateAwake
	if err := manager.store.writeObserved(machine.ID, *observed); err != nil {
		return errors.Join(cause, err)
	}
	_, err = manager.coldRestartForState(ctx, resultState, machine, cause)
	if err == nil {
		manager.clearRestoreFailures(machine.ID)
	}
	return err
}

func (manager *Manager) countRestoreFailure(identifier string) int {
	manager.restoreFailuresMutex.Lock()
	defer manager.restoreFailuresMutex.Unlock()
	manager.restoreFailures[identifier]++
	return manager.restoreFailures[identifier]
}

func (manager *Manager) clearRestoreFailures(identifier string) {
	manager.restoreFailuresMutex.Lock()
	defer manager.restoreFailuresMutex.Unlock()
	delete(manager.restoreFailures, identifier)
}

// reconcileHardStop stops the runtime and applies all stopped-state changes.
func (manager *Manager) reconcileHardStop(
	ctx context.Context,
	desired DesiredRecord,
	machine RuntimeMachine,
	observed *ObservedRecord,
	operationID string,
) error {
	manager.stopTrafficWatch(traffic.Target{VirtualMachineID: desired.ID, UserID: desired.UserID})
	if err := manager.runOperation(ctx, desired.ID, observed, operationID, phaseStop, func() error {
		return manager.runtime.Stop(ctx, machine)
	}); err != nil {
		return err
	}
	if err := manager.applyDesiredSpecification(ctx, desired, machine, RuntimeStatus{State: StateStopped}, observed, operationID); err != nil {
		return err
	}
	return manager.writeAppliedState(desired, observed, StateStopped, SleepStateAwake)
}

// writeAppliedState records a complete state transition at the desired generations.
func (manager *Manager) writeAppliedState(desired DesiredRecord, observed *ObservedRecord, state State, sleepState SleepState) error {
	observed.State = state
	observed.SleepState = sleepState
	observed.Generation = desired.Generation
	observed.SpecificationGeneration = desired.SpecificationGeneration
	observed.RestartGeneration = desired.RestartGeneration
	observed.completeOperation()
	if err := manager.store.writeObserved(desired.ID, *observed); err != nil {
		return err
	}
	if sleepState == SleepStateAwake {
		// Host capacity now counts the VM, so its wake reservation would count it twice.
		manager.releaseWake(desired.ID)
		// An awake VM no longer needs its checkpoint, so Metal stops reporting it.
		return manager.removeSleepRecord(desired.ID)
	}
	return nil
}

// inspect reads runtime state and stores StateUnknown on failure.
func (manager *Manager) inspect(
	ctx context.Context,
	identifier string,
	machine RuntimeMachine,
	observed *ObservedRecord,
	operationID string,
) (RuntimeStatus, error) {
	var status RuntimeStatus
	err := manager.runOperation(ctx, identifier, observed, operationID, phaseInspect, func() error {
		var inspectError error
		status, inspectError = manager.runtime.Inspect(ctx, machine)
		return inspectError
	})
	if err != nil {
		observed.State = StateUnknown
		_ = manager.store.writeObserved(identifier, *observed)
	}
	return status, err
}

// applyRestart restarts a VM with newer restart intent.
func (manager *Manager) applyRestart(
	ctx context.Context,
	identifier string,
	machine RuntimeMachine,
	status RuntimeStatus,
	observed *ObservedRecord,
	operationID string,
) (RuntimeStatus, error) {
	if status.State != StateRunning && status.State != StatePaused {
		return status, nil
	}
	err := manager.runOperation(ctx, identifier, observed, operationID, phaseRestart, func() error {
		if err := manager.runtime.Stop(ctx, machine); err != nil {
			return err
		}
		return manager.runtime.Start(ctx, machine)
	})
	if err != nil {
		return status, err
	}
	return RuntimeStatus{State: StateRunning}, nil
}

// applyDesiredState moves the runtime to the requested power state.
func (manager *Manager) applyDesiredState(
	ctx context.Context,
	identifier string,
	machine RuntimeMachine,
	status RuntimeStatus,
	desiredState State,
	observed *ObservedRecord,
	operationID string,
) (RuntimeStatus, error) {
	switch desiredState {
	case StateRunning:
		if status.State == StatePaused {
			return manager.runRuntimeTransition(ctx, identifier, machine, observed, operationID, phaseResume, StateRunning, manager.runtime.Resume)
		}
		if status.State != StateRunning {
			return manager.runRuntimeTransition(ctx, identifier, machine, observed, operationID, phaseStart, StateRunning, manager.runtime.Start)
		}
	case StatePaused:
		if status.State != StateRunning && status.State != StatePaused {
			if _, err := manager.runRuntimeTransition(ctx, identifier, machine, observed, operationID, phaseStart, StateRunning, manager.runtime.Start); err != nil {
				return status, err
			}
			status.State = StateRunning
		}
		if status.State == StateRunning {
			return manager.runRuntimeTransition(ctx, identifier, machine, observed, operationID, phasePause, StatePaused, manager.runtime.Pause)
		}
	default:
		return status, &TransitionError{DesiredState: desiredState, ObservedState: status.State}
	}
	return status, nil
}

// runRuntimeTransition runs one runtime call and reports the state it produces.
func (manager *Manager) runRuntimeTransition(
	ctx context.Context,
	identifier string,
	machine RuntimeMachine,
	observed *ObservedRecord,
	operationID string,
	phase string,
	resultState State,
	operation func(context.Context, RuntimeMachine) error,
) (RuntimeStatus, error) {
	err := manager.runOperation(ctx, identifier, observed, operationID, phase, func() error {
		return operation(ctx, machine)
	})
	return RuntimeStatus{State: resultState}, err
}

// applyDesiredSpecification applies specification changes.
func (manager *Manager) applyDesiredSpecification(
	ctx context.Context,
	desired DesiredRecord,
	machine RuntimeMachine,
	status RuntimeStatus,
	observed *ObservedRecord,
	operationID string,
) error {
	if err := manager.runOperation(ctx, desired.ID, observed, operationID, phaseStorage, func() error {
		return manager.storage.ResizeDisk(ctx, desired.ID, desired.Specification.DiskMiB)
	}); err != nil {
		return err
	}
	if status.State == StateRunning || status.State == StatePaused {
		if err := manager.runOperation(ctx, desired.ID, observed, operationID, phaseDisk, func() error {
			return manager.runtime.RefreshDisk(ctx, machine)
		}); err != nil {
			return err
		}
		if err := manager.runOperation(ctx, desired.ID, observed, operationID, phaseMetadata, func() error {
			return manager.runtime.RefreshMetadata(ctx, machine)
		}); err != nil {
			return err
		}
	}
	// A failed grow keeps the disk change, and the guest grows the file system at its next boot.
	if status.State == StateRunning {
		if err := manager.runtime.GrowGuestRootFilesystem(ctx, machine); err != nil {
			manager.logger.WarnContext(ctx, "guest root file system grow failed", "virtual_machine_id", desired.ID, "error", err)
		}
	}
	return nil
}

// reconcileDestroyed releases host resources in order and records each completed step.
func (manager *Manager) reconcileDestroyed(
	ctx context.Context,
	desired DesiredRecord,
	observed ObservedRecord,
	operationID string,
) error {
	machine := runtimeMachine(desired, NetworkInterface{})
	if desired.Specification.IsInterface() {
		observed.RuntimeCleanupComplete, observed.StorageCleanupComplete = true, true
	}
	steps := []struct {
		complete *bool
		phase    string
		run      func() error
	}{
		{&observed.RuntimeCleanupComplete, phaseDestroyRuntime, func() error { return manager.runtime.Remove(ctx, machine) }},
		{&observed.NetworkCleanupComplete, phaseDestroyNetwork, func() error {
			return manager.network.Release(ctx, NetworkReleaseRequest{
				VirtualMachineID:    desired.ID,
				UserID:              desired.UserID,
				WireGuardMeshIPv6:   desired.Specification.Network.WireGuardMeshIPv6,
				HasProcessNamespace: desired.Specification.IsInterface(),
			})
		}},
		{&observed.StorageCleanupComplete, phaseDestroyStorage, func() error { return manager.storage.Release(ctx, desired.ID) }},
	}
	for _, step := range steps {
		if *step.complete {
			continue
		}
		if err := manager.runOperation(ctx, desired.ID, &observed, operationID, step.phase, step.run); err != nil {
			return err
		}
		*step.complete = true
		observed.State = StateDestroyed
		if err := manager.store.writeObserved(desired.ID, observed); err != nil {
			return err
		}
	}
	if err := manager.store.remove(desired.ID); err != nil {
		return fmt.Errorf("remove virtual machine records: %w", err)
	}
	manager.slidingWindowUsage.forget(desired.ID)
	return nil
}

// runOperation stores the phase before a host call and records any failure.
func (manager *Manager) runOperation(
	ctx context.Context,
	identifier string,
	observed *ObservedRecord,
	operationID string,
	phase string,
	operation func() error,
) (operationError error) {
	now := time.Now().UTC()
	defer func() { manager.recordOperation(phase, now, operationError) }()
	observed.Phase = phase
	if observed.OperationID != operationID {
		observed.OperationStartedAt = now
	}
	observed.OperationID = operationID
	observed.UpdatedAt = now
	// The last error stays visible until the operation completes, so a retry does not hide it.
	if err := manager.store.writeObserved(identifier, *observed); err != nil {
		manager.logOperationFailure(ctx, identifier, observed, phase, now, err)
		return err
	}
	if err := operation(); err != nil {
		// A canceled context, such as at metald shutdown, kills host commands; that is not a VM failure.
		if errors.Is(ctx.Err(), context.Canceled) {
			return fmt.Errorf("%s: %w", phase, err)
		}
		observed.Error = &OperationError{
			Code: "operation_failed", Message: phase + " operation failed",
			LocalDetail: err.Error(), UpdatedAt: time.Now().UTC(),
		}
		observed.UpdatedAt = observed.Error.UpdatedAt
		if writeError := manager.store.writeObserved(identifier, *observed); writeError != nil {
			manager.logOperationFailure(ctx, identifier, observed, phase, now, errors.Join(err, writeError))
			return fmt.Errorf("%s: %w", phase, writeError)
		}
		manager.logOperationFailure(ctx, identifier, observed, phase, now, err)
		return fmt.Errorf("%s: %w", phase, err)
	}
	level := slog.LevelInfo
	if isRoutinePhase(phase) {
		level = slog.LevelDebug
	}
	manager.logger.Log(ctx, level, "virtual machine operation completed",
		"component", "vm", "operation", "reconcile", "phase", phase, "virtual_machine_id", identifier,
		"operation_id", operationID, "applied_generation", observed.Generation,
		"observed_state", observed.State, "duration", time.Since(now),
	)
	return nil
}

// logOperationFailure reports a failed host operation with its correlation data.
func (manager *Manager) logOperationFailure(
	ctx context.Context,
	identifier string,
	observed *ObservedRecord,
	phase string,
	startedAt time.Time,
	err error,
) {
	manager.logger.ErrorContext(ctx, "virtual machine operation failed",
		"component", "vm", "operation", "reconcile", "phase", phase, "virtual_machine_id", identifier,
		"operation_id", observed.OperationID, "applied_generation", observed.Generation,
		"observed_state", observed.State, "duration", time.Since(startedAt), "error", err,
	)
}
