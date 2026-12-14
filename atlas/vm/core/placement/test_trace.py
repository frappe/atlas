from unittest.mock import patch
from uuid import uuid7

import frappe
from frappe.deferred_insert import deferred_insert, save_to_db
from frappe.tests import IntegrationTestCase, UnitTestCase
from frappe.utils import get_datetime

from atlas.vm.core.placement.affinity import AffinityRules, AffinityUnsatisfied
from atlas.vm.core.placement.context import PlacementContext
from atlas.vm.core.placement.models import PlacementRequirements
from atlas.vm.core.placement.strategies.base import OutOfCapacity, PlacementStrategy
from atlas.vm.core.placement.test_context import NOW, host_row
from atlas.vm.core.placement.trace import HostOutcome, PlacementTrace


def requirements(**overrides: object) -> PlacementRequirements:
	"""Return a 1 GiB, 10 GiB request that every default host_row can hold."""
	values: dict[str, object] = {
		"cpu_millicores": 1000,
		"memory_mib": 1024,
		"disk_mib": 10240,
		"architecture": "amd64",
		"tenant_id": 7,
		"is_sleepy": False,
	}
	values.update(overrides)
	return PlacementRequirements(**values)  # type: ignore[arg-type]


class TestPlacementTraceOutcomes(UnitTestCase):
	"""Run a real PlacementContext and a registered strategy on fixed snapshot rows."""

	def setUp(self) -> None:
		for target, value in (
			("atlas.vm.core.placement.context.is_read_committed", True),
			("atlas.vm.core.placement.context.now_datetime", NOW),
		):
			patcher = patch(target, return_value=value)
			patcher.start()
			self.addCleanup(patcher.stop)

	@staticmethod
	def place(
		rows: list[frappe._dict],
		*,
		placement_requirements: PlacementRequirements | None = None,
		locked_rows: dict[str, frappe._dict] | None = None,
		busy_hosts: frozenset[str] = frozenset(),
		strategy: str = "balanced",
		**context_options: object,
	) -> PlacementTrace:
		"""Select a host and return the trace.

		The read under the lock returns the snapshot row unless `locked_rows` replaces it. A host
		in `busy_hosts` refuses its lock. A busy host makes the strategy shuffle the hosts left,
		so the shuffle keeps their rank order here.
		"""
		locked = {row.name: row for row in rows} | (locked_rows or {})
		with (
			patch.object(PlacementContext, "_load_snapshot_rows", return_value=rows),
			patch.object(PlacementContext, "_load_capacity_rows", side_effect=lambda name: [locked[name]]),
			patch.object(PlacementContext, "_host_lock_name", side_effect=lambda name: name),
			patch.object(
				PlacementContext, "_acquire_host_lock", side_effect=lambda name, wait: name not in busy_hosts
			),
			patch.object(PlacementContext, "_release_host_lock"),
			patch.object(PlacementContext, "_keep_host_lock_for_transaction"),
			patch("atlas.vm.core.placement.strategies.base.random.shuffle"),
		):
			context = PlacementContext(
				placement_requirements or requirements(),
				1.0,
				**context_options,  # type: ignore[arg-type]
			)
			PlacementStrategy.bind_strategy(strategy, context).select_host()
		return context.trace

	@staticmethod
	def outcomes(trace: PlacementTrace) -> dict[str, tuple[str, int]]:
		return {host.metal_server: (host.outcome, host.rank) for host in trace.hosts}

	def test_each_snapshot_host_records_why_it_was_or_was_not_chosen(self) -> None:
		"""Each host in the snapshot records the outcome that explains the decision about it. Only
		ranked hosts have a rank, and a ranked host after the selected one stays Not Probed."""
		rows = [
			host_row("source"),
			host_row("outsider"),
			host_row("full", free_memory_mib=0),
			host_row("busy"),
			host_row("winner", free_memory_mib=3072),
			host_row("spare", free_memory_mib=2048),
		]
		trace = self.place(
			rows,
			busy_hosts=frozenset({"busy"}),
			exclude_servers={"source"},
			allowed_servers={"source", "full", "busy", "winner", "spare"},
		)

		self.assertEqual(
			self.outcomes(trace),
			{
				"source": (HostOutcome.EXCLUDED, 0),
				"outsider": (HostOutcome.NOT_ALLOWED, 0),
				"full": (HostOutcome.NO_ROOM, 0),
				"busy": (HostOutcome.BUSY, 1),
				"winner": (HostOutcome.SELECTED, 2),
				"spare": (HostOutcome.NOT_PROBED, 3),
			},
		)
		self.assertEqual(trace.selected_metal_server, "winner")
		self.assertEqual(trace.probe_count, 2)
		self.assertEqual(trace.action, "migration")

	def test_a_host_that_lost_room_under_the_lock_records_the_committed_capacity(self) -> None:
		"""When the read under the lock finds less room than the snapshot, the host records No Room
		Under Lock with the committed free memory and storage, and the next host is selected."""
		rows = [host_row("a"), host_row("b", free_memory_mib=3072)]
		trace = self.place(rows, locked_rows={"a": host_row("a", free_memory_mib=512)})

		host = trace.hosts[0]
		self.assertEqual(host.outcome, HostOutcome.NO_ROOM_UNDER_LOCK)
		self.assertEqual((host.locked_free_memory_mib, host.locked_free_storage_mib), (512, 20480))
		self.assertEqual(trace.selected_metal_server, "b")

	def test_the_preferred_fallback_records_the_mode_and_marks_no_host(self) -> None:
		"""When no host that meets the affinity rules has room and matching is Preferred, the trace
		records the mode, does not apply the rules, and marks no host as Affinity Failed."""
		rules = AffinityRules.from_value(
			[{"resource": "metal_server", "operator": "has", "tags": {"rack": "a"}}]
		)
		rows = [host_row("a", free_memory_mib=0), host_row("b")]
		with (
			patch.object(PlacementContext, "_find_affinity_hosts", return_value=["a"]),
			patch("atlas.vm.core.placement.context.load_affinity_matching", return_value="Preferred"),
		):
			trace = self.place(rows, placement_requirements=requirements(placement_rules=rules))

		self.assertEqual(trace.affinity_matching, "Preferred")
		self.assertFalse(trace.is_affinity_applied)
		self.assertEqual(
			self.outcomes(trace), {"a": (HostOutcome.NO_ROOM, 0), "b": (HostOutcome.SELECTED, 1)}
		)

	def test_an_enforced_failure_records_the_hosts_that_failed_the_rules(self) -> None:
		"""When no host that meets the affinity rules has room and matching is Enforced, placement
		fails, and the trace still marks every host that failed the rules as Affinity Failed."""
		rules = AffinityRules.from_value(
			[{"resource": "metal_server", "operator": "has", "tags": {"rack": "a"}}]
		)
		placement_requirements = requirements(placement_rules=rules)
		trace = PlacementTrace(placement_requirements)
		rows = [host_row("a", free_memory_mib=0), host_row("b"), host_row("c")]
		with (
			patch.object(PlacementContext, "_find_affinity_hosts", return_value=["a"]),
			patch("atlas.vm.core.placement.context.load_affinity_matching", return_value="Enforced"),
			self.assertRaises(AffinityUnsatisfied),
		):
			self.place(rows, placement_requirements=placement_requirements, trace=trace)

		self.assertEqual(trace.affinity_matching, "Enforced")
		self.assertEqual(
			[host.outcome for host in trace.hosts],
			[HostOutcome.NOT_PROBED, HostOutcome.AFFINITY_FAILED, HostOutcome.AFFINITY_FAILED],
		)

	def test_every_registered_strategy_records_hosts_without_room_and_its_ranking(self) -> None:
		"""Every registered strategy filters with get_eligible_hosts and selects with
		select_from_ranked, so its trace marks the host without room and ranks every other host."""
		rows = [host_row("full", free_memory_mib=0), *(host_row(name) for name in ("a", "b", "c"))]
		for strategy in PlacementStrategy.registered_names():
			with self.subTest(strategy=strategy):
				trace = self.place(rows, strategy=strategy)

				hosts = {host.metal_server: host for host in trace.hosts}
				self.assertEqual(hosts["full"].outcome, HostOutcome.NO_ROOM)
				self.assertEqual(sorted(hosts[name].rank for name in ("a", "b", "c")), [1, 2, 3])
				self.assertIsNotNone(trace.selected_metal_server)

	def test_a_retry_records_its_fresh_snapshot_as_a_new_attempt(self) -> None:
		"""A second attempt adds its own host rows. An outcome in attempt 2 does not change attempt 1."""
		trace = PlacementTrace(requirements())
		trace.start_attempt([host_row("a")])
		trace.set_outcome("a", HostOutcome.BUSY)
		trace.start_attempt([host_row("a")])
		trace.set_outcome("a", HostOutcome.SELECTED)

		self.assertEqual(
			[(host.attempt, host.outcome) for host in trace.hosts],
			[(1, HostOutcome.BUSY), (2, HostOutcome.SELECTED)],
		)
		self.assertEqual(trace.attempt_count, 2)


class TestPlacementTraceWrite(IntegrationTestCase):
	"""Use the real write path: transaction-end callbacks, the Redis queue, then the log database."""

	@staticmethod
	def find_traces(virtual_machine: str) -> list[str]:
		return frappe.get_all(
			"Placement Decision Trace", filters={"virtual_machine": virtual_machine}, pluck="name"
		)

	def test_a_failed_placement_is_written_once_after_the_transaction_ends(self) -> None:
		"""A placement that raises OutOfCapacity queues no trace while its transaction is open. After
		the rollback and the deferred insert, exactly one trace exists with the error code and
		message. A later transaction end does not queue it again."""
		virtual_machine = str(uuid7())
		trace = PlacementTrace(requirements(virtual_machine=virtual_machine))
		with self.assertRaises(OutOfCapacity), trace.record():
			raise OutOfCapacity("No Metal Server has capacity. Retry later.")

		save_to_db("Placement Decision Trace")
		self.assertEqual(self.find_traces(virtual_machine), [])

		frappe.db.rollback()
		frappe.db.rollback()
		save_to_db("Placement Decision Trace")

		names = self.find_traces(virtual_machine)
		self.assertEqual(len(names), 1)
		stored = frappe.get_doc("Placement Decision Trace", names[0])
		self.assertEqual(stored.result, "out_of_capacity")
		self.assertEqual(stored.error_message, "No Metal Server has capacity. Retry later.")

	def test_a_replayed_queue_record_stores_the_trace_once(self) -> None:
		"""The deferred insert puts records back in the queue after a lock timeout, although the log
		database already stored some of them. The queued name makes the second insert a duplicate,
		so the trace and its host rows are stored once."""
		virtual_machine = str(uuid7())
		trace = PlacementTrace(requirements(virtual_machine=virtual_machine))
		trace.start_attempt([host_row("a"), host_row("b")])
		record = trace.as_record()

		deferred_insert("Placement Decision Trace", [record])
		deferred_insert("Placement Decision Trace", [record])
		save_to_db("Placement Decision Trace")

		names = self.find_traces(virtual_machine)
		self.assertEqual(len(names), 1)
		self.assertEqual(len(frappe.get_doc("Placement Decision Trace", names[0]).hosts), 2)

	def test_a_vm_name_set_after_placement_is_stored_on_the_trace(self) -> None:
		"""Create learns the VM name only after placement. A name set on the trace before the
		transaction ends is stored, because the trace is queued when the transaction ends. The
		stored trace keeps the placement time, not the time of the deferred insert."""
		virtual_machine = str(uuid7())
		trace = PlacementTrace(requirements())
		with trace.record():
			pass
		trace.virtual_machine = virtual_machine

		frappe.db.rollback()
		save_to_db("Placement Decision Trace")

		names = self.find_traces(virtual_machine)
		self.assertEqual(len(names), 1)
		stored = frappe.get_doc("Placement Decision Trace", names[0])
		self.assertEqual(stored.result, "selected")
		self.assertEqual(get_datetime(stored.creation), get_datetime(trace.created_at))
