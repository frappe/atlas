from __future__ import annotations

import time
from collections.abc import Iterator, Sequence
from contextlib import contextmanager
from dataclasses import asdict, dataclass
from datetime import datetime
from enum import StrEnum
from typing import Any
from uuid import uuid7

import frappe
from frappe.database.utils import commit_after_response
from frappe.deferred_insert import deferred_insert
from frappe.utils import now

from atlas.vm.core.placement.models import CurrentPlacement, PlacementRequirements


class HostOutcome(StrEnum):
	"""What placement decided about one host in one attempt. The values are the Desk options."""

	# Never locked: a higher-ranked host won, or the deadline or probe limit ran out.
	NOT_PROBED = "Not Probed"
	# The source host of a migration.
	EXCLUDED = "Excluded"
	# Outside the destinations of the drain that started the migration.
	NOT_ALLOWED = "Not Allowed"
	AFFINITY_FAILED = "Affinity Failed"
	NO_ROOM = "No Room"
	# Another placement held its lock, or the lock of a host in its `within` group.
	BUSY = "Busy"
	NO_ROOM_UNDER_LOCK = "No Room Under Lock"
	AFFINITY_FAILED_UNDER_LOCK = "Affinity Failed Under Lock"
	SELECTED = "Selected"


@dataclass(slots=True)
class HostTrace:
	"""One snapshot host and the decision about it in one attempt."""

	# Each retry reads a fresh snapshot and adds its own rows.
	attempt: int
	metal_server: str
	is_sleepy_vm_host: bool
	sample_created_at: datetime
	total_cpu_millicores: int
	total_memory_mib: int
	total_storage_mib: int
	# Held by drafts, new VMs and incoming migrations that the sample cannot include yet.
	reserved_cpu_millicores: int
	reserved_memory_mib: int
	reserved_storage_mib: int
	free_cpu_millicores: int
	free_memory_mib: int
	free_storage_mib: int
	used_storage_mib: int
	sleepy_reserved_memory_mib: int
	# Read under the host lock; 0 when the host was not locked.
	locked_free_memory_mib: int = 0
	locked_free_storage_mib: int = 0
	# 0 when the strategy did not rank the host.
	rank: int = 0
	outcome: HostOutcome = HostOutcome.NOT_PROBED


class PlacementTrace:
	"""Record what one placement saw and decided, and write it as a Placement Decision Trace.

	The trace copies values that placement already holds and runs no query. When the transaction
	ends, it is queued in Redis. Frappe inserts it later, so placement never waits for the write.
	"""

	def __init__(self, requirements: PlacementRequirements) -> None:
		self.requirements = requirements
		# Create sets this after placement, when the draft has a name.
		self.virtual_machine = requirements.virtual_machine
		# PlacementContext sets these four.
		self.action = ""
		self.current_placement: CurrentPlacement | None = None
		self.sleepy_vm_overcommit_factor = 0.0
		self.use_dedicated_sleepy_vm_hosts = False
		# Empty for a destination that an operator names.
		self.strategy = ""
		self.requested_metal_server: str | None = None
		self.is_pool_known_full = False
		self.is_affinity_applied = False
		# Empty unless placement read the Affinity Matching setting.
		self.affinity_matching = ""
		self.attempt_count = 0
		self.probe_count = 0
		self.selected_metal_server: str | None = None
		# "selected" or the error code, such as out_of_capacity.
		self.result = ""
		self.error_message = ""
		self.duration_ms = 0
		self.hosts: list[HostTrace] = []
		self._attempt_hosts: dict[str, HostTrace] = {}
		self.created_at = now()
		self._started_at = time.monotonic()

	def start_attempt(self, rows: list[frappe._dict]) -> None:
		"""Copy the snapshot rows of a new attempt, before any filter."""
		self.attempt_count += 1
		self._attempt_hosts = {
			row.name: HostTrace(
				attempt=self.attempt_count,
				metal_server=row.name,
				is_sleepy_vm_host=bool(row.is_sleepy_vm_host),
				sample_created_at=row.sample_created_at,
				total_cpu_millicores=row.total_cpu_millicores,
				total_memory_mib=row.total_memory_mib,
				total_storage_mib=row.total_storage_mib,
				reserved_cpu_millicores=row.reserved_cpu_millicores,
				reserved_memory_mib=row.reserved_memory_mib,
				reserved_storage_mib=row.reserved_storage_mib,
				free_cpu_millicores=row.free_cpu_millicores,
				free_memory_mib=row.free_memory_mib,
				free_storage_mib=row.free_storage_mib,
				used_storage_mib=row.used_storage_mib,
				sleepy_reserved_memory_mib=row.sleepy_reserved_memory_mib,
			)
			for row in rows
		}
		self.hosts.extend(self._attempt_hosts.values())

	def set_outcome(self, host_name: str, outcome: HostOutcome) -> None:
		"""Set the outcome of a host in the current attempt."""
		self._attempt_hosts[host_name].outcome = outcome
		if outcome == HostOutcome.SELECTED:
			self.selected_metal_server = host_name

	def set_locked_capacity(self, host_name: str, free_memory_mib: int, free_storage_mib: int) -> None:
		"""Store the committed free capacity that the recheck under the host lock read."""
		host = self._attempt_hosts[host_name]
		host.locked_free_memory_mib = free_memory_mib
		host.locked_free_storage_mib = free_storage_mib

	def set_ranks(self, host_names: Sequence[str]) -> None:
		"""Store the order in which the strategy probes hosts."""
		for rank, host_name in enumerate(host_names, start=1):
			self._attempt_hosts[host_name].rank = rank

	@contextmanager
	def record(self) -> Iterator[None]:
		"""Record the result of the placement in the block, and queue the trace when the transaction ends."""
		try:
			yield
		except Exception as error:
			self.result = getattr(error, "code", None) or "error"
			self.error_message = str(error)
			raise
		else:
			self.result = "selected"
		finally:
			self.duration_ms = round((time.monotonic() - self._started_at) * 1000)
			# Exactly one of these runs. Both run after the host lock release callbacks, and after
			# create sets the VM name.
			frappe.db.after_commit.add(self._queue_after_response)
			frappe.db.after_rollback.add(self._queue_after_response)

	def _queue_after_response(self) -> None:
		# A request queues after its response is sent. A job queues now.
		commit_after_response(self._queue)

	def _queue(self) -> None:
		# Document.deferred_insert drops child rows, so queue the record with its host rows.
		deferred_insert("Placement Decision Trace", [self.as_record()])

	def as_record(self) -> dict[str, Any]:
		"""Return the Placement Decision Trace document with the hosts as child rows, as JSON values."""
		requirements = self.requirements
		current = self.current_placement
		rules = requirements.placement_rules
		return {
			"doctype": "Placement Decision Trace",
			# A fixed name makes a replayed queue record a duplicate, so it is not inserted twice.
			"name": str(uuid7()),
			"creation": self.created_at,
			"result": self.result,
			"action": self.action,
			"selected_metal_server": self.selected_metal_server,
			"virtual_machine": self.virtual_machine,
			"strategy": self.strategy,
			"requested_metal_server": self.requested_metal_server,
			"duration_ms": self.duration_ms,
			"attempt_count": self.attempt_count,
			"probe_count": self.probe_count,
			"error_message": self.error_message,
			"cpu_millicores": requirements.cpu_millicores,
			"memory_mib": requirements.memory_mib,
			"disk_mib": requirements.disk_mib,
			"architecture": requirements.architecture,
			"tenant_id": requirements.tenant_id,
			"is_sleepy": requirements.is_sleepy,
			"current_metal_server": current.host_name if current else None,
			"current_memory_mib": current.memory_mib if current else 0,
			"current_disk_mib": current.disk_mib if current else 0,
			"sleepy_vm_overcommit_factor": self.sleepy_vm_overcommit_factor,
			"use_dedicated_sleepy_vm_hosts": self.use_dedicated_sleepy_vm_hosts,
			"affinity_matching": self.affinity_matching,
			"is_pool_known_full": self.is_pool_known_full,
			"is_affinity_applied": self.is_affinity_applied,
			"placement_rules": frappe.as_json(rules.as_list()) if rules.nodes else None,
			"hosts": [
				asdict(host) | {"sample_created_at": str(host.sample_created_at)} for host in self.hosts
			],
		}
