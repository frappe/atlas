---- MODULE MigrationLiveness ----
\* One VM migration between two metald hosts, driven by Atlas. It checks that a
\* migration always ends, that the VM then runs on exactly one host, and that
\* two hosts never run the guest at the same time.
\*
\* Hosts and the Atlas link fail at most MaxFailures times. Each failure heals,
\* so the liveness properties say: once failures stop, the migration ends.
\* A step that returns an error is a stutter: the worker tries it again.
\* Names follow internal/vm/migration: destination.go, transfer.go, source.go.
EXTENDS Naturals, TLC

CONSTANTS
  MaxFailures,      \* Host crashes plus lost Atlas contact
  HasMemorySnapshot \* TRUE: memory moves and the destination resumes it. FALSE: disk-only, cold boot.

Terminal == {"completed", "aborted"}

(* --algorithm migration
variables
  \* migration.destinationRecord.State, with the network and state checkpoints
  \* merged into "starting", and the two removal checkpoints into "removing".
  destination = "preparing",
  \* migration.sourceRecord.State. "none" is a VM without a source record.
  \* "expired" is the tombstone that rejects this migration ID.
  source = "none",
  sourceGuest = "running",    \* Firecracker on the source host
  destinationGuest = "none",  \* "none", "paused" (memory loaded), "running"
  coldBooted = FALSE,         \* The destination guest has written to its disk
  knowsSourceStopped = FALSE, \* The StopSource reply reached the destination
  lostWrites = FALSE,         \* Metal removed a disk that a guest had written to
  owner = "source",           \* Atlas Virtual Machine.server
  atlas = "migrating",        \* Atlas migration status: migrating, canceling, committed, finished
  destinationUp = TRUE,
  sourceUp = TRUE,
  contact = TRUE,             \* Atlas reaches the destination host
  failures = 0;

define
  \* The source lock expires only before the source stops (sourceIdleTimeout).
  SourceCanExpire == source = "locked" /\ ~destinationUp
  Unlocked == source \in {"none", "expired"}
  \* isDestinationAbandoned: no Atlas call for destinationIdleTimeout.
  Abandoned == ~contact /\ destination \in {"preparing", "copying", "stopping", "starting", "failed"}

  NeverTwoGuests == ~(sourceGuest = "running" /\ destinationGuest = "running")
  \* A guest resumes from transferred memory only after Atlas commits the destination.
  ResumeAfterCommit == (destinationGuest = "running" /\ ~coldBooted) => owner = "destination"
  \* The Atlas owner keeps its disk: the source disk is removed only after commit.
  OwnerKeepsDisk == source = "removed" => owner = "destination"
  \* Rollback never drops the writes of a cold-booted destination guest.
  NoLostWrites == ~lostWrites
  TerminalAgrees ==
    /\ destination = "completed" => owner = "destination" /\ destinationGuest = "running" /\ source = "removed"
    /\ destination = "aborted" => owner = "source" /\ sourceGuest = "running" /\ Unlocked /\ destinationGuest = "none"

  MigrationEnds == <>(destination \in Terminal)
  GuestRunsInTheEnd == <>[](sourceGuest = "running" \/ destinationGuest = "running")
end define;

\* Crashes and network loss. This process is not fair: a failure can happen or not.
process environment = "environment"
begin
  Fail:
  while failures < MaxFailures do
    either await destinationUp; destinationUp := FALSE;
    or await sourceUp; sourceUp := FALSE;
    or await contact; contact := FALSE;
    end either;
    failures := failures + 1;
  end while;
end process;

\* systemd restarts metald, and the network heals.
fair process repair = "repair"
begin
  Repair:
  while TRUE do
    either await ~destinationUp; destinationUp := TRUE;
    or await ~sourceUp; sourceUp := TRUE;
    or await ~contact; contact := TRUE;
    end either;
  end while;
end process;

\* The migration reconciler and transfer worker on the destination host.
\* Each label reads and writes the destination record once.
fair process destinationWorker = "destination"
begin
  Advance:
  while destination \notin Terminal do
    \* ready and failed wait for Atlas. A failed destination also expires.
    await destinationUp /\ (destination \notin {"ready", "failed"} \/ Abandoned);
    either
      \* reconcileDestination: roll back a migration that Atlas stopped driving.
      await Abandoned;
      destination := "removing";
    or
    await destination \notin {"ready", "failed"};
    if destination = "preparing" then
      \* PrepareSource locks the source. reserveAndReconstructDestination.
      await sourceUp;
      if source = "none" then
        source := "locked";
        destination := "copying";
      else
        \* The source lock expired before preparation finished.
        destination := "failed";
      end if;
    elsif destination = "copying" then
      \* advanceCopying, then StopSource. An expired source rejects the migration ID.
      \* A repeated StopSource on a stopped source succeeds.
      await sourceUp;
      if source \in {"locked", "stopped"} then
        sourceGuest := "stopped";
        source := "stopped";
        either
          knowsSourceStopped := TRUE;
          destination := "stopping";
        or
          skip; \* The reply is lost. The worker tries StopSource again.
        end either;
      else
        destination := "failed";
      end if;
    elsif destination = "stopping" then
      \* advanceStopping: receive the final disk and memory snapshots.
      either destination := "starting";
      or destination := "failed";       \* failTransfer
      end either;
    elsif destination = "starting" then
      \* advanceStarting: load memory paused, or cold boot the received disk.
      if HasMemorySnapshot then
        destinationGuest := "paused";
      else
        destinationGuest := "running";
        coldBooted := TRUE;
      end if;
      destination := "ready";
    elsif destination = "finishing" then
      \* advanceFinish: activate the destination, then DestroySource.
      if destinationGuest = "paused" then
        destinationGuest := "running";
      else
        await sourceUp;
        source := "removed";
        sourceGuest := "stopped";
        destination := "completed";
      end if;
    elsif destination = "removing" then
      \* cleanAbortDestination: remove the destination runtime and storage.
      lostWrites := lostWrites \/ coldBooted;
      destinationGuest := "none";
      coldBooted := FALSE;
      destination := IF knowsSourceStopped THEN "restoring" ELSE "unlocking";
    elsif destination = "restoring" then
      \* StartSourceRollback. A missing source record means Atlas restored it.
      await sourceUp;
      if source = "stopped" then
        sourceGuest := "running";
        source := "restored";
      end if;
      destination := "unlocking";
    elsif destination = "unlocking" then
      \* RemoveSource unlocks the source. A stopped source conflicts and restores first.
      await sourceUp;
      if source = "stopped" then
        destination := "restoring";
      else
        source := "none";
        destination := "aborted";
      end if;
    end if;
    end either;
  end while;
end process;

\* The source host expires a lock that no destination drives.
fair process sourceHost = "source"
begin
  Expire:
  while destination \notin Terminal do
    await SourceCanExpire \/ destination \in Terminal;
    if SourceCanExpire then
      \* expireSource: the VM keeps running and the lock goes.
      source := "expired";
    end if;
  end while;
end process;

\* The Atlas migration worker: poll, commit, finish or abort (vm_migration.py).
fair process atlasWorker = "atlas"
begin
  Poll:
  while destination \notin Terminal do
    either
      \* destination_unreachable: polls fail for 10 minutes before commit.
      await ~(contact /\ destinationUp) /\ atlas = "migrating";
      atlas := "canceling";
    or
    await contact /\ destinationUp;
    if destination = "ready" /\ atlas = "migrating" then
      \* commit_destination writes the owner in its own transaction.
      owner := "destination";
      atlas := "committed";
    elsif atlas = "committed" then
      \* finish: Metal moves a ready destination to finishing.
      if destination = "ready" then destination := "finishing"; end if;
      atlas := "finished";
    elsif destination = "failed" /\ atlas = "migrating" then
      \* advance: Metal failed. Record it and request abort.
      atlas := "canceling";
    elsif atlas = "canceling" then
      \* abort_or_take_destination
      if destination \in {"finishing", "completed"} \/ (destination = "ready" /\ coldBooted) then
        \* Metal refuses rollback with 409: Atlas commits the destination.
        owner := "destination";
        atlas := "committed";
      elsif destination \notin {"removing", "restoring", "unlocking"} then
        destination := "removing";
      end if;
    elsif atlas = "migrating" /\ destination \in {"preparing", "copying"} then
      \* The copy deadline: Atlas requests rollback before cutover only.
      either atlas := "canceling"; or skip; end either;
    end if;
    end either;
  end while;
end process;
end algorithm; *)
====
