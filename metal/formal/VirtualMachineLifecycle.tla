---- MODULE VirtualMachineLifecycle ----
\* One VM on one metald host through every VM action: create, start, stop,
\* restart, a specification change, rescue mode, sleep, wake, deep sleep and coma.
\*
\* The safety rule comes from the 2026-09-24 guest disk corruption incident: a
\* memory snapshot resumes only over the exact disk version it was captured with.
\* The disk version goes up each time a guest writes to it.
\*
\* metald can crash between any two steps of a reconcile pass, and a restore can
\* fail. The next pass starts again from the records. Names follow
\* internal/vm/reconcile.go and internal/firecracker/machine.go.
EXTENDS Naturals, TLC

CONSTANTS
  MaxWrites,   \* Guest disk writes in one behavior
  MaxActions,  \* Atlas and traffic actions in one behavior
  MaxFailures, \* metald crashes and failed restores in one behavior
  None         \* A model value: it compares with numbers and records without an error
(* --algorithm lifecycle
variables
  \* DesiredRecord, written by the Metal API.
  desiredState = "running",
  desiredGenerations = [specification |-> 0, restart |-> 0],
  rescue = FALSE,
  sleepy = TRUE,
  \* ObservedRecord.
  appliedGenerations = [specification |-> 0, restart |-> 0],
  sleepState = "awake",          \* awake, sleeping, deep, coma
  \* Host and remote storage.
  disk = None,                   \* The local disk version. None before create and in a coma.
  guest = None,                  \* None, "vm" (the VM's own memory) or "rescue"
  localSave = None,              \* [base, generations]: Firecracker saved state
  remoteMemory = None,           \* [base, generations]: sleep-state.json and its memory object
  remoteDisk = None,             \* The disk version in the coma disk object
  wakeRequested = FALSE,         \* Traffic reached a sleeping VM: RestoreAfterTraffic
  writes = 0,
  failures = 0,
  actions = 0,
  corrupt = FALSE;               \* A memory snapshot resumed over another disk version

define
  IsCurrent(snapshot) == snapshot # None /\ snapshot.generations = desiredGenerations
  HasCurrentRemote == sleepState \in {"deep", "coma"} /\ IsCurrent(remoteMemory)
  \* isWaitingForTraffic: a Sleepy VM without a wake request or a desired change.
  \* It does not read the sleep state, so a crash before WriteSleeping keeps the VM asleep.
  IsWaiting == sleepy /\ desiredState = "running" /\ appliedGenerations = desiredGenerations /\ ~wakeRequested
  IsAsleep == guest = None /\ (localSave # None \/ sleepState # "awake")
  \* Sleep transfers take the VM operation lock that a reconcile pass holds, and a queued wake stops them.
  CanTransfer == pc["metald"] = "Pass" /\ ~wakeRequested

  NoCorruption == ~corrupt
  \* The stronger form: every snapshot that metald can still resume matches its disk.
  ResumableMatchesDisk ==
    /\ IsCurrent(localSave) => localSave.base = disk
    /\ HasCurrentRemote /\ sleepState = "deep" => remoteMemory.base = disk
    /\ HasCurrentRemote /\ sleepState = "coma" => remoteMemory.base = remoteDisk
  OneGuest == guest # None => localSave = None \/ ~IsCurrent(localSave)

  \* Once Atlas stops acting, the VM reaches its desired state.
  Settled ==
    /\ appliedGenerations = desiredGenerations
    /\ desiredState = "stopped" => guest = None
    /\ desiredState = "running" => guest # None \/ (IsWaiting /\ IsAsleep)
  ActionsTakeEffect == <>[]Settled
end define;

\* Resume a memory snapshot. Corruption is recorded, not prevented, so TLC finds it.
macro Resume(snapshotBase, diskVersion) begin
  corrupt := corrupt \/ snapshotBase # diskVersion;
  guest := "vm";
end macro;

\* Atlas requests, traffic and the sleep transfer workers.
process environment = "environment"
begin
  Act:
  while actions < MaxActions do
    actions := actions + 1;
    either desiredState := "running";
    or desiredState := "stopped";
    or await desiredGenerations.restart = 0; desiredGenerations.restart := 1;            \* RequestRestart, SetKernel
    or await desiredGenerations.specification = 0; desiredGenerations.specification := 1; \* SetDisk, Resize, SetNetwork
    or rescue := ~rescue;                                                               \* Enable or DisableRescueMode
    or
      \* OffloadSleepArtifacts uploads the local save, then the transfer reconciler
      \* removes it and records deep sleep. The record keeps the save identity.
      await CanTransfer /\ sleepState = "sleeping" /\ IsCurrent(localSave) /\ guest = None;
      remoteMemory := localSave;
      localSave := None;
      sleepState := "deep";
    or
      \* A coma also uploads the disk and removes it from the host.
      await CanTransfer /\ sleepState = "deep" /\ disk # None /\ guest = None;
      remoteDisk := disk;
      disk := None;
      sleepState := "coma";
    or
      await IsAsleep /\ desiredState = "running";
      wakeRequested := TRUE;
    or
      \* The guest dies: a host reboot, or Firecracker exits.
      await guest # None /\ failures < MaxFailures;
      guest := None;
      failures := failures + 1;
    or
      \* Inspect drops a save that this Firecracker cannot resume, such as after an upgrade.
      await pc["metald"] = "Pass" /\ localSave # None /\ guest = None;
      localSave := None;
    end either;
  end while;
end process;

\* The guest writes to whichever disk it runs on. Rescue mode attaches the VM disk.
process guestWrites = "guest"
begin
  Write:
  while writes < MaxWrites do
    await guest # None /\ disk # None;
    disk := disk + 1;
    writes := writes + 1;
  end while;
end process;

\* Manager.Reconcile. Each label is one record write or one runtime call. Any
\* label can be the last one before a crash: the "goto Pass" branches.
fair process metald = "metald"
begin
  Pass:
  while TRUE do
    either
      \* A stopped or changed VM in a coma gets its disk back first: restoreSleepDisk.
      await sleepState = "coma" /\ disk = None /\ (desiredState = "stopped" \/ appliedGenerations # desiredGenerations);
      disk := remoteDisk;
    or
      \* reconcileHardStop: runtime.Stop deletes saved state, then writeAppliedState
      \* records awake and removes the sleep record.
      await desiredState = "stopped" /\ ~(sleepState = "coma" /\ disk = None)
            /\ (guest # None \/ localSave # None \/ sleepState # "awake" \/ appliedGenerations # desiredGenerations);
      guest := None;
      localSave := None;
      either await failures < MaxFailures; failures := failures + 1; goto Pass; or skip; end either;
      WriteStopped:
        sleepState := "awake";
        remoteMemory := None;
        appliedGenerations := desiredGenerations;
    or
      \* A restart or specification change discards saved memory before the next boot.
      await desiredState = "running" /\ appliedGenerations # desiredGenerations /\ localSave # None;
      localSave := None;
    or
      \* applyRestart and applyDesiredSpecification restart a running guest.
      await desiredState = "running" /\ appliedGenerations # desiredGenerations /\ guest # None /\ localSave = None;
      guest := None;
    or
      \* A running guest makes a local save stale: delete it (reconcileSavedState).
      await guest # None /\ localSave # None;
      localSave := None;
    or
      \* Wake or start a VM without a guest. isWaking and reconcileSavedState.
      await desiredState = "running" /\ guest = None /\ ~(IsWaiting /\ IsAsleep)
            /\ (sleepState # "coma" \/ disk # None \/ HasCurrentRemote)
            /\ (appliedGenerations = desiredGenerations \/ localSave = None);
      if IsCurrent(localSave) then
        \* restoreSavedState: runtime.Restore.
        either
          Resume(localSave.base, disk);
          localSave := None;
          goto RecordAwake;
        or
          \* recoverSleepRestore gives up after maximumRestoreAttempts: coldBootSleepingDisk.
          \* It records awake first. A crash right after that counts as a second failure.
          sleepState := "awake";
          either await failures + 1 < MaxFailures; failures := failures + 2; goto Pass;
          or await failures < MaxFailures; failures := failures + 1;
          end either;
          DiscardMemory:
            localSave := None;  \* coldRestartForState: Remove, then DeleteSavedState
            either await failures < MaxFailures; failures := failures + 1; goto Pass; or skip; end either;
          ColdStartAfterRestoreFailure:
            guest := IF rescue THEN "rescue" ELSE "vm";
            goto RecordAwake;
        end either;
      elsif HasCurrentRemote then
        \* restoreSleepArtifacts downloads the coma disk and the memory, and installs the save.
        if sleepState = "coma" then
          disk := remoteDisk;
          either await failures < MaxFailures; failures := failures + 1; goto Pass; or skip; end either;
        end if;
        InstallSavedState:
          \* The installed save has the checkpoint identity. Recording it as a local
          \* save stops the remote checkpoint from counting, so a guest that runs and
          \* dies before RecordAwake never resumes the remote memory again.
          localSave := remoteMemory;
          sleepState := "sleeping";
          goto Pass;
      else
        \* No snapshot to resume. A remote checkpoint stops counting first, so a
        \* later pass never resumes it over a disk that this boot changes.
        sleepState := "awake";
        either await failures < MaxFailures; failures := failures + 1; goto Pass; or skip; end either;
        Start:
          \* machine.Start: the warm image memory only over a fresh clone of the image disk.
          if disk = None then
            disk := 0;
            if rescue then guest := "rescue"; else Resume(0, disk); end if;
          else
            guest := IF rescue THEN "rescue" ELSE "vm";
          end if;
          goto RecordAwake;
      end if;
    or
      \* stopAfterIdle: an idle Sleepy VM saves its memory and stops. saveAndStop
      \* removes the previous sleep record. Rescue mode never sleeps.
      await guest = "vm" /\ sleepy /\ ~rescue /\ desiredState = "running" /\ appliedGenerations = desiredGenerations;
      localSave := [base |-> disk, generations |-> appliedGenerations];
      guest := None;
      remoteMemory := None;
      either await failures < MaxFailures; failures := failures + 1; goto Pass; or skip; end either;
      WriteSleeping:
        sleepState := "sleeping";
    end either;
  end while;
  RecordAwake:
    \* writeAppliedState records the running guest at the desired generations.
    sleepState := "awake";
    remoteMemory := None;
    appliedGenerations := desiredGenerations;
    wakeRequested := FALSE;
    goto Pass;
end process;
end algorithm; *)
====
