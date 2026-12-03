package vm

import (
	"cmp"
	"context"
	"slices"
	"sync"
	"time"

	"github.com/frappe/atlas/metal/internal/network/traffic"
)

const (
	// minimumEvictionIdle keeps early sleep away from a VM that served a request recently.
	minimumEvictionIdle = 30 * time.Second

	// evictionTimeout forgets an early sleep request that its VM never acted on.
	evictionTimeout = time.Minute

	// heldWakeTimeout forgets a held wake that no reconcile pass tried again, such as one of a deleted VM.
	heldWakeTimeout = 30 * time.Second
)

// wakeAdmission keeps waking Sleepy VMs within host memory. It holds what the
// records do not show yet: admitted wakes that have not resumed, held wakes,
// and awake VMs asked to sleep early that still hold their memory.
type wakeAdmission struct {
	mutex     sync.Mutex
	admitted  map[string]int
	held      map[string]heldWake
	evictions map[string]eviction
}

type heldWake struct {
	since, lastTry time.Time
}

type eviction struct {
	memoryMiB   int
	requestedAt time.Time
}

type evictionCandidate struct {
	id        string
	memoryMiB int
	idleFor   time.Duration
}

// admitWake reserves host memory for a Sleepy VM that wakes. When memory is
// short, it asks the longest-idle awake Sleepy VMs to sleep now and reports
// false, so the wake waits for a later pass.
//
// The reservation lasts until host capacity counts the VM: writeAppliedState
// records it awake, or settleWake finds that it holds no memory. A failed step
// in between keeps it, because Firecracker can already hold the memory.
func (manager *Manager) admitWake(ctx context.Context, desired DesiredRecord) bool {
	if manager.availableMemory == nil {
		return true
	}
	// Incoming migrations check host capacity under allocationMutex. Holding it
	// here too stops a migration and a wake from taking the same free memory.
	// Lock order: VM operation lock, allocationMutex, then the admission mutex.
	manager.allocationMutex.Lock()
	defer manager.allocationMutex.Unlock()
	admission := &manager.wakeAdmission
	admission.mutex.Lock()
	defer admission.mutex.Unlock()

	availableMiB, err := manager.availableMemory(ctx)
	if err != nil {
		// Holding every wake on this host would be an outage, so the wake goes ahead unchecked.
		manager.logger.WarnContext(ctx, "wake memory check failed", "virtual_machine_id", desired.ID, "error", err)
		return true
	}

	memoryMiB := desired.Specification.MemoryMiB
	for _, admittedMiB := range admission.admitted {
		availableMiB -= admittedMiB
	}
	if availableMiB >= memoryMiB {
		admission.admitted[desired.ID] = memoryMiB
		delete(admission.held, desired.ID)
		return true
	}

	now := time.Now()
	held, wasHeld := admission.held[desired.ID]
	if !wasHeld {
		held.since = now
	}
	held.lastTry = now
	admission.held[desired.ID] = held

	shortfallMiB := memoryMiB - availableMiB - admission.pendingEvictionMiB()
	if shortfallMiB > 0 {
		for _, candidate := range chooseEvictions(manager.evictionCandidates(admission), shortfallMiB) {
			admission.evictions[candidate.id] = eviction{memoryMiB: candidate.memoryMiB, requestedAt: time.Now()}
			manager.telemetry.Count("metal_vm_early_sleeps_total", 1, nil)
			manager.logger.InfoContext(ctx, "asked an idle Sleepy VM to sleep to free memory for a wake",
				"virtual_machine_id", candidate.id, "waking_virtual_machine_id", desired.ID,
				"idle_seconds", int(candidate.idleFor.Seconds()))
		}
	}
	return false
}

// releaseWake drops the reservation of a wake once host capacity counts the VM.
func (manager *Manager) releaseWake(virtualMachineID string) {
	manager.wakeAdmission.mutex.Lock()
	defer manager.wakeAdmission.mutex.Unlock()
	delete(manager.wakeAdmission.admitted, virtualMachineID)
}

// settleWake runs at the end of each reconcile pass. It drops the reservation of
// a wake whose VM holds no memory, such as after a failed restore, a stop or a
// delete. A VM that runs without an awake record keeps it until a later pass
// writes the record and releases it.
func (manager *Manager) settleWake(ctx context.Context, desired DesiredRecord, observed ObservedRecord) {
	if !manager.hasWakeReservation(desired.ID) {
		return
	}
	status, err := manager.runtime.Inspect(ctx, runtimeMachine(desired, observed.NetworkInterface))
	if err != nil || status.State == StateRunning || status.State == StatePaused {
		return
	}
	manager.releaseWake(desired.ID)
}

// WakeReservedMemoryMiB returns the memory of admitted wakes that host capacity
// does not count yet. host.Service.Capacity subtracts it.
func (manager *Manager) WakeReservedMemoryMiB() int {
	manager.wakeAdmission.mutex.Lock()
	defer manager.wakeAdmission.mutex.Unlock()
	reservedMiB := 0
	for _, memoryMiB := range manager.wakeAdmission.admitted {
		reservedMiB += memoryMiB
	}
	return reservedMiB
}

func (manager *Manager) hasWakeReservation(virtualMachineID string) bool {
	manager.wakeAdmission.mutex.Lock()
	defer manager.wakeAdmission.mutex.Unlock()
	_, reserved := manager.wakeAdmission.admitted[virtualMachineID]
	return reserved
}

// heldWakes forgets held wakes that no pass tried again, and returns how long each other one waits.
func (manager *Manager) heldWakes() map[string]time.Duration {
	admission := &manager.wakeAdmission
	admission.mutex.Lock()
	defer admission.mutex.Unlock()

	now := time.Now()
	waiting := make(map[string]time.Duration, len(admission.held))
	for identifier, held := range admission.held {
		if now.Sub(held.lastTry) > heldWakeTimeout {
			delete(admission.held, identifier)
			continue
		}
		waiting[identifier] = now.Sub(held.since)
	}
	return waiting
}

// isEvictionRequested reports whether a wake asked this VM to sleep early.
func (manager *Manager) isEvictionRequested(virtualMachineID string) bool {
	manager.wakeAdmission.mutex.Lock()
	defer manager.wakeAdmission.mutex.Unlock()
	_, requested := manager.wakeAdmission.evictions[virtualMachineID]
	return requested
}

// forgetEviction clears an early sleep request after its VM sleeps or stays awake.
func (manager *Manager) forgetEviction(virtualMachineID string) {
	manager.wakeAdmission.mutex.Lock()
	defer manager.wakeAdmission.mutex.Unlock()
	delete(manager.wakeAdmission.evictions, virtualMachineID)
}

// evictionCandidates lists awake Sleepy VMs that can sleep early, with their idle time.
// The caller holds the admission mutex.
func (manager *Manager) evictionCandidates(admission *wakeAdmission) []evictionCandidate {
	identifiers, err := manager.store.listIDs()
	if err != nil {
		manager.logger.Warn("list VMs for early sleep failed", "error", err)
		return nil
	}

	var candidates []evictionCandidate
	for _, identifier := range identifiers {
		if _, requested := admission.evictions[identifier]; requested {
			continue
		}
		if candidate, ok := manager.evictionCandidate(identifier); ok {
			candidates = append(candidates, candidate)
		}
	}
	return candidates
}

// evictionCandidate reports one VM when it can sleep early.
func (manager *Manager) evictionCandidate(identifier string) (evictionCandidate, bool) {
	desired, observed, err := manager.newVirtualMachine(identifier).records()
	if err != nil || !manager.isEvictable(desired, observed) {
		return evictionCandidate{}, false
	}

	sample, err := manager.traffic.Sample(traffic.Target{VirtualMachineID: identifier, UserID: desired.UserID})
	if err != nil {
		return evictionCandidate{}, false
	}
	return evictionCandidate{id: identifier, memoryMiB: desired.Specification.MemoryMiB, idleFor: sample.IdleFor}, true
}

// pendingEvictionMiB forgets stale early sleep requests and sums the memory of the rest.
func (admission *wakeAdmission) pendingEvictionMiB() int {
	memoryMiB := 0
	for identifier, pending := range admission.evictions {
		if time.Since(pending.requestedAt) > evictionTimeout {
			delete(admission.evictions, identifier)
			continue
		}
		memoryMiB += pending.memoryMiB
	}
	return memoryMiB
}

// isWaking reports whether a reconcile is about to give a sleeping VM its memory back.
func isWaking(desired DesiredRecord, observed ObservedRecord, status RuntimeStatus) bool {
	return observed.SleepState != SleepStateAwake && status.State != StateRunning &&
		(desired.State == StateRunning || desired.State == StatePaused)
}

// isEvictable reports whether stopAfterIdle can save and stop an awake VM that no migration holds.
func (manager *Manager) isEvictable(desired DesiredRecord, observed ObservedRecord) bool {
	return observed.SleepState == SleepStateAwake && !manager.isMigrating(desired.ID) &&
		manager.canSleepAfterIdle(desired, observed, observed.State)
}

// chooseEvictions picks the longest-idle candidates, idle for at least minimumEvictionIdle,
// until their memory covers the shortfall.
func chooseEvictions(candidates []evictionCandidate, shortfallMiB int) []evictionCandidate {
	slices.SortFunc(candidates, func(left, right evictionCandidate) int {
		return cmp.Or(cmp.Compare(right.idleFor, left.idleFor), cmp.Compare(left.id, right.id))
	})
	var chosen []evictionCandidate
	for _, candidate := range candidates {
		if shortfallMiB <= 0 || candidate.idleFor < minimumEvictionIdle {
			break
		}
		chosen = append(chosen, candidate)
		shortfallMiB -= candidate.memoryMiB
	}
	return chosen
}
