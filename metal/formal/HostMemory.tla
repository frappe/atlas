---- MODULE HostMemory ----
\* Host memory on one metald host: Sleepy VM wakes and sleeps, Atlas creates and
\* incoming migrations. A label is one step that other goroutines can run
\* between: one lock, one record write or one Firecracker call. Comments name
\* the Go function of each step.
EXTENDS Naturals, FiniteSets, TLC

CONSTANTS
  Machines,           \* Sleepy VMs on the host
  Large,              \* The Sleepy VM with 2 memory units. Each other VM has 1.
  Total,              \* Host memory units
  InitiallyAwake,
  InitiallyOffloaded, \* Sleepy VMs in deep sleep or coma: a wake downloads their state
  Creates,            \* VMs that Atlas can create on the host
  Incoming            \* VMs that can migrate to the host

Memory(v) == IF v = Large THEN 2 ELSE 1
RECURSIVE SumMemory(_)
SumMemory(set) == IF set = {} THEN 0 ELSE LET v == CHOOSE x \in set : TRUE IN Memory(v) + SumMemory(set \ {v})

(* --algorithm host_memory
variables
  recorded = InitiallyAwake,     \* Records that host capacity counts (host.isUsingCompute)
  running = InitiallyAwake,      \* VMs whose Firecracker holds memory
  admitted = {},                 \* wakeAdmission.admitted
  evictions = {},                \* wakeAdmission.evictions
  wakeRequested = {},            \* Sleeping VMs with a pending wake
  hasSave = Machines \ (InitiallyAwake \cup InitiallyOffloaded),
  offloaded = InitiallyOffloaded,
  idle = {},                     \* Awake VMs idle for at least minimumEvictionIdle
  stopRequested = {},            \* A stop or delete from Atlas
  created = {},
  migrationReserved = {},        \* migration.Manager.DestinationReservations
  allocation = "none";           \* Manager.allocationMutex

define
  Min(a, b) == IF a < b THEN a ELSE b
  \* Free memory as every user sees it: Atlas and incoming migrations through
  \* host.Service.Capacity, and admitWake through AvailableMemoryMiB less its own
  \* reservations. All three subtract recorded VMs, migrations and admitted wakes.
  Free == Total - SumMemory(recorded) - SumMemory(migrationReserved) - SumMemory(admitted)
  Evictable == (recorded \cap running \cap idle \cap Machines) \ (evictions \cup stopRequested)
  Sleeping(v) == v \notin recorded /\ v \notin running

  MemoryWithinHost == SumMemory(running) <= Total
  ReservedOrRecorded == \A v \in running : v \in recorded \/ v \in admitted \/ v \in migrationReserved
  AccountingWithinHost == SumMemory(recorded \cup admitted \cup migrationReserved) <= Total
  \* A reservation never outlives a VM that holds no memory after its pass ends.
  NoStaleReservation == \A v \in admitted : v \in running \/ pc[v] # "Reconcile"
  \* After its pass, a VM is counted once: by its record or by its wake reservation.
  CountedOnce == \A v \in admitted \cap recorded : pc[v] # "Reconcile"
end define;

\* Traffic, timers, the sleep transfer workers and Atlas.
process environment = "environment"
begin
  Environment:
  while TRUE do
    either
      with v \in {m \in Machines : Sleeping(m) /\ m \notin wakeRequested \cup stopRequested} do
        wakeRequested := wakeRequested \cup {v};
      end with;
    or
      with v \in (recorded \cap running) \ idle do idle := idle \cup {v}; end with;
    or
      with v \in idle do idle := idle \ {v}; end with;
    or
      \* pendingEvictionMiB forgets a request after evictionTimeout.
      with v \in evictions do evictions := evictions \ {v}; end with;
    or
      \* Between passes: inspect removes a save that Firecracker cannot resume, or
      \* offloadSleepArtifacts moves it to object storage. A queued wake stops an offload.
      with v \in {m \in hasSave : Sleeping(m) /\ pc[m] = "Reconcile"} do
        either
          hasSave := hasSave \ {v};
        or
          await v \notin wakeRequested;
          hasSave := hasSave \ {v};
          offloaded := offloaded \cup {v};
        end either;
      end with;
    or
      with v \in Machines \ stopRequested do stopRequested := stopRequested \cup {v}; end with;
    or
      \* Atlas places a create from a fresh capacity sample. A stale sample is model M1.
      with v \in Creates \ created do
        await Free >= Memory(v);
        created := created \cup {v};
        recorded := recorded \cup {v};
      end with;
    or
      with v \in (created \cap recorded) \ running do running := running \cup {v}; end with;
    end either;
  end while;
end process;

\* migration.Manager.reserveAndReconstructDestination, then the cut-over.
process incoming \in Incoming
variables seenWakes = 0;
begin
  LockAllocation:
    await allocation = "none";
    allocation := self;
  ReadWakeReservations:
    \* host.Service.Capacity reads wake reservations before it lists the VMs. A wake
    \* that finishes in between is counted twice, never zero times.
    seenWakes := SumMemory(admitted);
  ReserveShape:
    if Total - SumMemory(recorded) - SumMemory(migrationReserved) - seenWakes < Memory(self) then
      allocation := "none";
      goto Done;
    end if;
  ReconstructDestination:
    migrationReserved := migrationReserved \cup {self};
    allocation := "none";
  StartDestination:
    running := running \cup {self};
  FinishDestination:
    recorded := recorded \cup {self};
    migrationReserved := migrationReserved \ {self};
end process;

\* One Manager.Reconcile pass at a time for each VM.
process machine \in Machines
variables earlySleep = FALSE;
begin
  Reconcile:
  while TRUE do
    either
      await self \in wakeRequested /\ Sleeping(self) /\ self \notin stopRequested;
      AdmitWake:
        \* admitWake holds allocationMutex and its own mutex for the whole check.
        await allocation = "none";
        if Free >= Memory(self) then
          admitted := admitted \cup {self};
        else
          with shortfall = Memory(self) - Free - SumMemory(evictions) do
            if shortfall > 0 then
              with chosen \in {set \in SUBSET Evictable : SumMemory(set) >= Min(shortfall, SumMemory(Evictable))} do
                evictions := evictions \cup chosen;
              end with;
            end if;
          end with;
          goto SettleWake;
        end if;
      WriteAwakeBeforeColdBoot:
        \* reconcileActive: no local save and no current remote checkpoint.
        if self \notin hasSave /\ self \notin offloaded then
          either
            recorded := recorded \cup {self};
            admitted := admitted \ {self};
          or
            goto SettleWake;
          end either;
        end if;
      DownloadArtifacts:
        \* restoreSleepArtifacts, in a sleep restore worker.
        if self \in offloaded then
          either hasSave := hasSave \cup {self}; offloaded := offloaded \ {self};
          or goto SettleWake;
          end either;
        end if;
      RestoreSavedState:
        \* runtime.Restore, or coldBootSleepingDisk for a save that cannot resume.
        if self \in hasSave then
          either running := running \cup {self};
          or goto SettleWake;
          end either;
        end if;
      WriteAwake:
        \* writeAppliedState releases the wake once the awake record is written.
        if self \notin recorded then
          either
            recorded := recorded \cup {self};
            hasSave := hasSave \ {self};
            admitted := admitted \ {self};
          or
            goto SettleWake;
          end either;
        end if;
      ColdBoot:
        \* applyDesiredState starts a VM that has no saved state.
        if self \notin running then
          either running := running \cup {self};
          or goto SettleWake;
          end either;
        end if;
      FinishPass:
        \* A later step, such as DiskUsage, can fail and end the pass.
        either skip;
        or wakeRequested := wakeRequested \ {self};
        end either;
    or
      \* A running VM without an awake record: this pass writes its applied state.
      await self \in running /\ self \notin recorded;
      RecordRunning:
        \* The last writeObserved in reconcileRecords.
        recorded := recorded \cup {self};
        hasSave := hasSave \ {self};
        wakeRequested := wakeRequested \ {self};
      ReleaseRecordedWake:
        admitted := admitted \ {self};
    or
      \* A recorded VM whose boot failed: applyDesiredState boots it again.
      await self \in recorded /\ self \notin running /\ self \notin hasSave /\ self \notin offloaded /\ self \notin stopRequested;
      RetryBoot:
        running := running \cup {self};
        wakeRequested := wakeRequested \ {self};
    or
      await self \in stopRequested /\ (self \in running \/ self \in recorded);
      HardStop:
        running := running \ {self};
      WriteStopped:
        recorded := recorded \ {self};
        idle := idle \ {self};
        wakeRequested := wakeRequested \ {self};
    or
      await self \in recorded /\ self \in running /\ self \notin stopRequested;
      StopAfterIdle:
        \* sleepIdleTimeout: an early sleep request shortens the idle timeout.
        earlySleep := self \in evictions;
        either await self \in idle;
        or await self \in idle /\ earlySleep;
        or
          if earlySleep then evictions := evictions \ {self}; end if;
          goto SettleWake;
        end either;
      SaveAndStop:
        running := running \ {self};
        hasSave := hasSave \cup {self};
      StoppedSample:
        either
          \* A packet arrived during the save: restoreSavedState, with the record still awake.
          running := running \cup {self};
          idle := idle \ {self};
        or
          recorded := recorded \ {self};
          idle := idle \ {self};
        end either;
      ForgetEviction:
        if earlySleep then evictions := evictions \ {self}; end if;
    end either;
    SettleWake:
      \* settleWake, deferred by Reconcile: a VM that holds no memory needs no reservation.
      if self \notin running then
        admitted := admitted \ {self};
      end if;
  end while;
end process;
end algorithm; *)
====
