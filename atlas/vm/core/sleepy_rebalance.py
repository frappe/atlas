from __future__ import annotations

from collections import Counter
from datetime import timedelta
from functools import cached_property

import frappe
from frappe.utils import now_datetime

from atlas.atlas.core.background_jobs import run_as_admin
from atlas.atlas.core.exceptions import AtlasUserError
from atlas.vm.core.metal_client import MetalClient
from atlas.vm.core.metal_models import MetalVirtualMachine
from atlas.vm.core.placement import AffinityRules, PlacementRequirements
from atlas.vm.core.placement.capacity_expansion import enqueue_capacity_expansion
from atlas.vm.core.placement.context import CAPACITY_MAXIMUM_AGE, SLEEPY_TARGET_PERCENT, PlacementContext
from atlas.vm.core.placement.models import HostUsage
from atlas.vm.core.placement.transaction import use_read_committed
from atlas.vm.core.vm_migration import MigrationService

# A host above this share of awake memory or disk starts a rebalance.
PRESSURE_PERCENT = 80
# Metal holds memory for a VM that runs, pauses, boots, or that it retries after a failure.
AWAKE_STATUSES = frozenset({"running", "paused", "created", "failed"})


class SleepyHostRebalance:
	"""Select VM moves from one sleepy host with too much awake memory or disk."""

	def __init__(
		self,
		server_name: str,
		virtual_machines: set[str] | None = None,
		*,
		allowed_destinations: set[str] | None = None,
	) -> None:
		self.server = frappe.get_doc("Metal Server", server_name)
		self.virtual_machines = virtual_machines
		self.allowed_destinations = allowed_destinations
		self.pressure_reports: dict[str, frappe._dict | None] = {}
		self.unplaced: frappe._dict | None = None
		self._planned_memory: Counter[str] = Counter()
		self._planned_disk: Counter[str] = Counter()

	def pressure_report(self, server_name: str) -> frappe._dict | None:
		"""Read fresh capacity and host-matched VM states without guessing missing states."""
		if server_name in self.pressure_reports:
			report = self.pressure_reports[server_name]
			return report if report and report.creation >= now_datetime() - CAPACITY_MAXIMUM_AGE else None
		cutoff = now_datetime() - CAPACITY_MAXIMUM_AGE
		samples = frappe.get_all(
			"Metal Server Usage",
			filters={"server": server_name, "creation": (">=", cutoff)},
			fields=["creation", "total_memory_mib", "total_storage_mib", "used_storage_mib"],
			order_by="creation desc",
			limit=1,
		)
		machines = frappe.get_all(
			"Virtual Machine",
			filters={"server": server_name, "is_draft": 0},
			fields=["name", "memory_mib"],
		)
		states = {
			row.name: row.status
			for row in frappe.get_all(
				"Virtual Machine State",
				filters={"server": server_name, "synced_at": (">=", cutoff)},
				fields=["name", "status"],
			)
		}
		report = None
		if (
			samples
			and samples[0].total_memory_mib > 0
			and samples[0].total_storage_mib > 0
			and all(
				states.get(machine.name) in AWAKE_STATUSES | {"stopped", "destroyed"} for machine in machines
			)
		):
			report = samples[0]
			report.awake_memory_mib = sum(
				machine.memory_mib for machine in machines if states[machine.name] in AWAKE_STATUSES
			)
		self.pressure_reports[server_name] = report
		return report

	@property
	def is_ready_source(self) -> bool:
		return (
			self.server.status == "Running"
			and self.server.is_sleepy_vm_host
			and self.server.is_provisioning_completed
		)

	def is_eligible(self, information: MetalVirtualMachine) -> bool:
		"""Recheck sleep state and pressure before an automatic move starts."""
		report = self.pressure_report(self.server.name) if self.is_ready_source else None
		if (
			report is None
			or information.desired.state != "running"
			or information.desired.compute.sleep_after_idle_seconds <= 0
		):
			return False

		if information.observed.state == "stopped":
			return information.observed.sleep_state in {"sleeping", "deep-sleeping", "coma"} and _is_over(
				report, report.awake_memory_mib, report.used_storage_mib, SLEEPY_TARGET_PERCENT
			)
		return information.observed.state == "running" and _exceeds(
			report.awake_memory_mib, report.total_memory_mib, SLEEPY_TARGET_PERCENT
		)

	@cached_property
	def candidates(self) -> list[frappe._dict]:
		"""Order eligible running VMs by recent moves, then sleeping VMs by the resource over target."""
		report = self.pressure_report(self.server.name)
		if not report:
			return []
		filters = {
			"server": self.server.name,
			"sleep_after_idle_seconds": (">", 0),
			"is_draft": 0,
			"is_terminating": 0,
			"is_termination_protected": 0,
			"active_migration": ("is", "not set"),
		}
		if self.virtual_machines is not None:
			filters["name"] = ("in", list(self.virtual_machines))
		services = self._service_virtual_machines()
		client = MetalClient(self.server)
		candidates = []
		for machine in frappe.get_all(
			"Virtual Machine",
			filters=filters,
			fields=[
				"name",
				"memory_mib",
				"disk_mib",
				"cpu_millicores",
				"tenant_id",
				"placement_rules",
			],
		):
			if machine.name in services:
				continue
			information = client.get_virtual_machine(machine.name)
			if self.is_eligible(information):
				machine.is_running = information.observed.state == "running"
				machine.disk_used_mib = information.observed.disk.used_mib
				candidates.append(machine)
		counts = Counter(
			frappe.get_all(
				"Virtual Machine Migration",
				filters={
					"status": "completed",
					"finished_at": (">=", now_datetime() - timedelta(days=1)),
				},
				pluck="virtual_machine",
			)
		)
		size_field = (
			"memory_mib"
			if _exceeds(report.awake_memory_mib, report.total_memory_mib, SLEEPY_TARGET_PERCENT)
			else "disk_used_mib"
		)
		return sorted(
			candidates,
			key=lambda machine: (
				not machine.is_running,
				counts[machine.name] if machine.is_running else 0,
				-machine[size_field],
				machine.name,
			),
		)

	@use_read_committed
	def destinations(self, machine: frappe._dict) -> list[HostUsage]:
		"""Reuse placement admission inputs and retain compatible sleepy hosts that stay under target."""
		placement = PlacementContext(
			self.placement_requirements(machine, AffinityRules.from_json(machine.placement_rules)),
			1.0,
			{self.server.name},
			allowed_servers=self.allowed_destinations,
		)
		checker = MigrationService(
			frappe.get_doc(
				{
					"doctype": "Virtual Machine Migration",
					"source_metal_server": self.server.name,
					"has_memory_snapshot": 1,
				}
			)
		)
		targets = []
		for host in placement.usage.hosts:
			if not self._has_room(host, machine, self.pressure_report(host.name)):
				continue
			if frappe.db.exists(
				"Metal Server Drain", {"source_metal_server": host.name, "status": "Running"}
			):
				continue
			try:
				checker.validate_compatibility(host.name, self.server.architecture)
			except AtlasUserError:
				continue
			targets.append(host)
		return sorted(
			targets,
			key=lambda host: (
				max(
					self.pressure_reports[host.name].awake_memory_mib / host.total.memory_mib,
					host.used_storage_mib / host.total.storage_mib,
				),
				host.name,
			),
		)

	def plan(self) -> tuple[list[str], list[str]]:
		"""Fit a batch that brings a pressured source to the target share."""
		selected = []
		destinations: set[str] = set()
		self._planned_memory.clear()
		self._planned_disk.clear()
		self.unplaced = None
		source = self.pressure_report(self.server.name)
		if source is None or not _is_over(
			source, source.awake_memory_mib, source.used_storage_mib, PRESSURE_PERCENT
		):
			return [], []

		awake_memory, used_storage = source.awake_memory_mib, source.used_storage_mib
		for machine in self.candidates:
			if not _relieves_pressure(machine, source, awake_memory, used_storage):
				continue

			targets = self.destinations(machine)
			if not targets:
				self.unplaced = self.unplaced or machine
				continue

			selected.append(machine.name)
			destinations.update(host.name for host in targets)
			self._planned_memory[targets[0].name] += machine.memory_mib
			self._planned_disk[targets[0].name] += machine.disk_mib
			used_storage -= machine.disk_used_mib
			if machine.is_running:
				awake_memory -= machine.memory_mib
		return selected, sorted(destinations)

	def needs_new_host(self) -> bool:
		"""Return whether a VM found no destination because the whole sleepy pool is over target."""
		if self.unplaced is None or not frappe.db.get_single_value(
			"Atlas Settings", "use_dedicated_sleepy_vm_hosts"
		):
			return False

		pool = PlacementContext(self.placement_requirements(self.unplaced, AffinityRules()), 1.0).usage
		used_storage_mib = sum(host.used_storage_mib for host in pool.hosts)
		has_provisioned_room = any(
			host.free.storage_mib >= self.unplaced.disk_mib
			for host in pool.hosts
			if host.name != self.server.name
		)
		return (
			_exceeds(
				pool.total.memory_mib - pool.free.memory_mib, pool.total.memory_mib, SLEEPY_TARGET_PERCENT
			)
			or _exceeds(used_storage_mib, pool.total.storage_mib, SLEEPY_TARGET_PERCENT)
			or not has_provisioned_room
		)

	def placement_requirements(self, machine: frappe._dict, rules: AffinityRules) -> PlacementRequirements:
		return PlacementRequirements(
			machine.cpu_millicores,
			machine.memory_mib,
			machine.disk_mib,
			self.server.architecture,
			machine.tenant_id,
			True,
			rules,
			machine.name,
		)

	def _has_room(self, host: HostUsage, machine: frappe._dict, report: frappe._dict | None) -> bool:
		if not host.is_sleepy or report is None:
			return False
		memory = machine.memory_mib + self._planned_memory[host.name]
		disk = machine.disk_mib + self._planned_disk[host.name]
		used_memory = max(report.awake_memory_mib, host.total.memory_mib - host.free.memory_mib)
		return (
			not _exceeds(used_memory + memory, host.total.memory_mib, SLEEPY_TARGET_PERCENT)
			and host.free.memory_mib >= memory
			and host.free.storage_mib >= disk
		)

	@staticmethod
	def _service_virtual_machines() -> set[str]:
		return {
			name
			for doctype in ("Proxy Server", "Cargo Server", "IPv6 Router Server", "Wireguard Gateway Server")
			if frappe.db.table_exists(doctype)
			for name in frappe.get_all(doctype, pluck="virtual_machine")
			if name
		}


@run_as_admin
def enqueue_sleepy_host_rebalances() -> None:
	"""Queue one check per ready sleepy host, including hosts in maintenance."""
	for name in frappe.get_all(
		"Metal Server",
		filters={
			"is_sleepy_vm_host": 1,
			"status": "Running",
			"is_provisioning_completed": 1,
		},
		pluck="name",
	):
		frappe.enqueue(
			rebalance_sleepy_host,
			server_name=name,
			queue="long",
			timeout=600,
			job_id=f"atlas||sleepy-rebalance||{name}",
			deduplicate=True,
			enqueue_after_commit=True,
		)


@run_as_admin
@use_read_committed
def rebalance_sleepy_host(server_name: str) -> None:
	"""Submit a selected-only drain without changing host maintenance."""
	if frappe.db.get_single_value("Atlas Settings", "is_vm_migration_paused"):
		return
	policy = SleepyHostRebalance(server_name)
	if not policy.is_ready_source:
		return
	if frappe.db.exists("Metal Server Drain", {"source_metal_server": server_name, "status": "Running"}):
		return
	selected, destinations = policy.plan()
	if policy.needs_new_host():
		enqueue_capacity_expansion(policy.placement_requirements(policy.unplaced, AffinityRules()))
	if not selected:
		return
	frappe.get_doc(
		{
			"doctype": "Metal Server Drain",
			"source_metal_server": server_name,
			"is_sleepy_rebalance": 1,
			"move_only_selected_vms": 1,
			"virtual_machines": [{"virtual_machine": name} for name in selected],
			"allow_any_destination": 0,
			"destinations": [{"metal_server": name} for name in destinations],
			"has_memory_snapshot": 1,
			"allow_disk_only_fallback": 0,
			"parallel_migrations": 4,
		}
	).insert().submit()


def _exceeds(used_mib: int, total_mib: int, percent: int) -> bool:
	return used_mib * 100 > total_mib * percent


def _relieves_pressure(
	machine: frappe._dict, report: frappe._dict, awake_memory_mib: int, used_storage_mib: int
) -> bool:
	"""Moving a running VM frees memory now. Moving a sleeper frees disk and future wake memory."""
	if _exceeds(awake_memory_mib, report.total_memory_mib, SLEEPY_TARGET_PERCENT):
		return True
	return not machine.is_running and _exceeds(
		used_storage_mib, report.total_storage_mib, SLEEPY_TARGET_PERCENT
	)


def _is_over(report: frappe._dict, memory_mib: int, storage_mib: int, percent: int) -> bool:
	return _exceeds(memory_mib, report.total_memory_mib, percent) or _exceeds(
		storage_mib, report.total_storage_mib, percent
	)
