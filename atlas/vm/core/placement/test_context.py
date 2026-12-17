import time
from contextlib import contextmanager
from datetime import datetime, timedelta
from types import SimpleNamespace
from unittest.mock import Mock, patch
from uuid import uuid7

import frappe
from frappe.tests import IntegrationTestCase, UnitTestCase
from frappe.utils import now_datetime

from atlas.vm.core.placement.affinity import AffinityRules, AffinityUnsatisfied
from atlas.vm.core.placement.context import (
	CAPACITY_MAXIMUM_AGE,
	LOCK_WAIT_MAXIMUM_SECONDS,
	PlacementContext,
	is_pool_known_full,
	remember_pool_is_full,
)
from atlas.vm.core.placement.models import CurrentPlacement, PlacementRequirements, Resources

NOW = datetime(2026, 9, 17, 12)


def host_row(name: str = "a", **overrides: object) -> frappe._dict:
	"""Return one aggregated capacity row as the placement query reports it."""
	row = frappe._dict(
		name=name,
		architecture="amd64",
		is_sleepy_vm_host=0,
		sample_created_at=NOW,
		total_cpu_millicores=1000,
		total_memory_mib=4096,
		total_storage_mib=20480,
		free_cpu_millicores=1000,
		free_memory_mib=4096,
		free_storage_mib=20480,
		used_storage_mib=0,
		reserved_cpu_millicores=0,
		reserved_memory_mib=0,
		reserved_storage_mib=0,
		sleepy_reserved_memory_mib=0,
	)
	row.update(overrides)
	return row


def _raise(error: Exception):
	raise error


class TestPlacementContext(UnitTestCase):
	def setUp(self) -> None:
		read_committed = patch("atlas.vm.core.placement.context.is_read_committed", return_value=True)
		read_committed.start()
		self.addCleanup(read_committed.stop)
		clock = patch("atlas.vm.core.placement.context.now_datetime", return_value=NOW)
		clock.start()
		self.addCleanup(clock.stop)

	@staticmethod
	def requirements(**overrides: object) -> PlacementRequirements:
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

	def context(self, rows: object, **kwargs: object) -> PlacementContext:
		with patch.object(PlacementContext, "_load_snapshot_rows", side_effect=rows):
			return PlacementContext(self.requirements(), 1.0, **kwargs)  # type: ignore[arg-type]

	def affinity_placement(self, current_host_name: str | None = None) -> PlacementContext:
		"""Return a placement whose rules only host "a" meets."""
		placement = object.__new__(PlacementContext)
		rules = AffinityRules.from_value(
			[{"resource": "metal_server", "operator": "has", "tags": {"rack": "a"}}]
		)
		placement.requirements = self.requirements(placement_rules=rules)
		placement.current_host_name = current_host_name
		placement.apply_affinity = False
		placement._excluded_servers = frozenset()
		placement._allowed_servers = None
		placement.trace = Mock(probe_count=0)
		return placement

	@staticmethod
	def affinity_rows(free_memory_of_a: int = 4096) -> list[frappe._dict]:
		return [
			frappe._dict(name="a", free_memory_mib=free_memory_of_a, free_storage_mib=20480),
			frappe._dict(name="b", free_memory_mib=4096, free_storage_mib=20480),
			frappe._dict(name="c", free_memory_mib=0, free_storage_mib=0),
		]

	def filter_by_affinity(
		self, placement: PlacementContext, rows: list, affinity_matching: str
	) -> list[str]:
		with (
			patch.object(PlacementContext, "_find_affinity_hosts", return_value=["a"]),
			patch("atlas.vm.core.placement.context.load_affinity_matching", return_value=affinity_matching),
		):
			return [row.name for row in placement._filter_by_affinity(rows)]

	def test_the_affinity_filter_keeps_only_matching_hosts_when_one_has_room(self) -> None:
		placement = self.affinity_placement()

		self.assertEqual(self.filter_by_affinity(placement, self.affinity_rows(), "Enforced"), ["a"])
		self.assertTrue(placement.apply_affinity)

	def test_the_affinity_filter_keeps_the_current_host_of_a_resize(self) -> None:
		placement = self.affinity_placement(current_host_name="c")

		self.assertEqual(self.filter_by_affinity(placement, self.affinity_rows(0), "Enforced"), ["a", "c"])

	def test_enforced_matching_fails_when_no_matching_host_has_room(self) -> None:
		with self.assertRaises(AffinityUnsatisfied):
			self.filter_by_affinity(self.affinity_placement(), self.affinity_rows(0), "Enforced")

	def test_preferred_matching_keeps_every_host_when_no_matching_host_has_room(self) -> None:
		placement = self.affinity_placement()

		self.assertEqual(
			self.filter_by_affinity(placement, self.affinity_rows(0), "Preferred"), ["a", "b", "c"]
		)
		self.assertFalse(placement.apply_affinity)

	def test_preferred_resize_keeps_every_host_when_no_matching_host_has_room(self) -> None:
		placement = self.affinity_placement(current_host_name="c")

		self.assertEqual(
			self.filter_by_affinity(placement, self.affinity_rows(0), "Preferred"), ["a", "b", "c"]
		)
		self.assertFalse(placement.apply_affinity)

	def test_a_rule_that_fails_under_the_lock_counts_as_contention(self) -> None:
		for has_capacity, is_contended in ((True, True), (False, False)):
			placement = object.__new__(PlacementContext)
			placement._selected_host = None
			placement._excluded_servers = frozenset()
			placement._allowed_servers = None
			placement.probe_count = 0
			placement.has_contended_hosts = False
			placement.last_probe_was_contended = False
			placement.trace = Mock(probe_count=0)
			with (
				self.subTest(has_capacity=has_capacity),
				patch.object(PlacementContext, "_find_snapshot_host", return_value=True),
				patch.object(PlacementContext, "_host_lock_name", return_value="lock"),
				patch.object(PlacementContext, "_acquire_host_lock", return_value=True),
				patch.object(PlacementContext, "_release_host_lock"),
				patch.object(PlacementContext, "_host_has_capacity", return_value=has_capacity),
				patch.object(PlacementContext, "_find_affinity_group", return_value=[]),
				patch.object(PlacementContext, "_host_meets_affinity", return_value=False),
			):
				self.assertFalse(placement.try_select("a"))

				self.assertEqual(placement.has_contended_hosts, is_contended)
				self.assertFalse(placement.last_probe_was_contended)

	@contextmanager
	def locked_group(self, acquired: list[bool], meets_affinity: bool = True):
		"""Patch the locks of host "a" and of its within group, hosts "b" and "c"."""
		with (
			patch.object(PlacementContext, "_find_snapshot_host", return_value=True),
			patch.object(PlacementContext, "_host_lock_name", side_effect=lambda name: f"lock-{name}"),
			patch.object(PlacementContext, "_acquire_host_lock", side_effect=acquired) as acquire,
			patch.object(PlacementContext, "_release_host_lock") as release,
			patch.object(PlacementContext, "_keep_host_lock_for_transaction") as keep,
			patch.object(PlacementContext, "_host_has_capacity", return_value=True),
			patch.object(PlacementContext, "_find_affinity_group", return_value=["b", "c"]),
			patch.object(PlacementContext, "_host_meets_affinity", return_value=meets_affinity),
		):
			yield acquire, release, keep

	@staticmethod
	def unselected_placement() -> PlacementContext:
		placement = object.__new__(PlacementContext)
		placement._selected_host = None
		placement._excluded_servers = frozenset()
		placement._allowed_servers = None
		placement.probe_count = 0
		placement.has_contended_hosts = False
		placement.last_probe_was_contended = False
		placement.trace = Mock(probe_count=0)
		return placement

	def test_the_within_group_locks_are_kept_until_the_transaction_ends(self) -> None:
		placement = self.unselected_placement()
		with self.locked_group([True, True, True]) as (acquire, release, keep):
			self.assertTrue(placement.try_select("a"))

		self.assertEqual([c.kwargs["wait"] for c in acquire.call_args_list], [False, False, False])
		self.assertEqual([c.args[0] for c in keep.call_args_list], ["lock-a", "lock-b", "lock-c"])
		release.assert_not_called()

	def test_a_busy_host_in_the_within_group_counts_as_contention(self) -> None:
		placement = self.unselected_placement()
		with self.locked_group([True, True, False]) as (_acquire, release, keep):
			self.assertFalse(placement.try_select("a"))

		self.assertTrue(placement.has_contended_hosts)
		self.assertEqual([c.args[0] for c in release.call_args_list], ["lock-a", "lock-b"])
		keep.assert_not_called()

	def test_a_rule_that_fails_under_the_group_locks_releases_them_all(self) -> None:
		placement = self.unselected_placement()
		with self.locked_group([True, True, True], meets_affinity=False) as (_acquire, release, _keep):
			self.assertFalse(placement.try_select("a"))

		self.assertTrue(placement.has_contended_hosts)
		self.assertEqual([c.args[0] for c in release.call_args_list], ["lock-a", "lock-b", "lock-c"])

	def test_a_cached_snapshot_is_shared_between_placements(self) -> None:
		rows = [host_row("a")]
		store: dict[str, object] = {}
		cache = SimpleNamespace(
			get_value=lambda key: store.get(key),
			set_value=lambda key, value, expires_in_sec: store.__setitem__(key, value),
		)
		with (
			patch.object(PlacementContext, "_load_snapshot_rows", return_value=rows) as load,
			patch("atlas.vm.core.placement.context.frappe.cache", return_value=cache),
		):
			first = PlacementContext(self.requirements(), 1.0, cache_snapshot=True)
			second = PlacementContext(self.requirements(), 1.0, cache_snapshot=True)

		load.assert_called_once()
		self.assertEqual(first.usage.hosts, second.usage.hosts)
		self.assertEqual(list(store), ["atlas:placement-snapshot:amd64:0:7"])

	def test_a_cached_snapshot_is_separate_for_each_pool_and_tenant(self) -> None:
		store: dict[str, object] = {}
		cache = SimpleNamespace(
			get_value=lambda key: store.get(key),
			set_value=lambda key, value, expires_in_sec: store.__setitem__(key, value),
		)
		with (
			patch.object(PlacementContext, "_load_snapshot_rows", return_value=[host_row("a")]),
			patch("atlas.vm.core.placement.context.frappe.cache", return_value=cache),
		):
			PlacementContext(self.requirements(), 1.0, cache_snapshot=True)
			PlacementContext(self.requirements(tenant_id=9), 1.0, cache_snapshot=True)
			PlacementContext(self.requirements(is_sleepy=True), 1.0, cache_snapshot=True)

		self.assertEqual(
			sorted(store),
			[
				"atlas:placement-snapshot:amd64:0:7",
				"atlas:placement-snapshot:amd64:0:9",
				"atlas:placement-snapshot:amd64:1:7",
			],
		)

	def test_a_snapshot_is_read_fresh_unless_caching_is_asked_for(self) -> None:
		with (
			patch.object(PlacementContext, "_load_snapshot_rows", return_value=[host_row("a")]) as load,
			patch("atlas.vm.core.placement.context.frappe.cache") as cache,
		):
			PlacementContext(self.requirements(), 1.0)
			PlacementContext(self.requirements(), 1.0)

		self.assertEqual(load.call_count, 2)
		cache.assert_not_called()

	def test_a_full_pool_is_remembered_for_an_equal_or_larger_shape(self) -> None:
		store: dict[str, object] = {}
		cache = SimpleNamespace(
			get_value=lambda key: store.get(key),
			set_value=lambda key, value, expires_in_sec: store.__setitem__(key, value),
		)
		with patch("atlas.vm.core.placement.context.frappe.cache", return_value=cache):
			remember_pool_is_full(self.requirements(memory_mib=2048, disk_mib=10240))

			self.assertTrue(is_pool_known_full(self.requirements(memory_mib=2048, disk_mib=10240)))
			self.assertTrue(is_pool_known_full(self.requirements(memory_mib=4096, disk_mib=20480)))
			self.assertFalse(is_pool_known_full(self.requirements(memory_mib=1024, disk_mib=10240)))
			self.assertFalse(is_pool_known_full(self.requirements(memory_mib=2048, disk_mib=5120)))
			self.assertFalse(is_pool_known_full(self.requirements(is_sleepy=True)))

	def test_a_full_pool_is_forgotten_when_the_entry_expires(self) -> None:
		store: dict[str, object] = {}
		cache = SimpleNamespace(
			get_value=lambda key: store.get(key),
			set_value=lambda key, value, expires_in_sec: store.__setitem__(key, value),
		)
		with patch("atlas.vm.core.placement.context.frappe.cache", return_value=cache):
			remember_pool_is_full(self.requirements())
			self.assertTrue(is_pool_known_full(self.requirements()))

			for entry in store.values():
				entry["until"] = time.time() - 1

			self.assertFalse(is_pool_known_full(self.requirements()))

	def test_dedicated_sleepy_hosts_keep_the_pools_apart(self) -> None:
		with patch("atlas.vm.core.placement.context.frappe.get_all", return_value=[]) as get_all:
			PlacementContext(self.requirements(), 1.0)

		self.assertEqual(get_all.call_args.kwargs["filters"]["is_sleepy_vm_host"], 0)

	def test_one_pool_drops_the_sleepy_host_filter(self) -> None:
		with patch("atlas.vm.core.placement.context.frappe.get_all", return_value=[]) as get_all:
			PlacementContext(self.requirements(), 1.0, use_dedicated_sleepy_vm_hosts=False)

		self.assertNotIn("is_sleepy_vm_host", get_all.call_args.kwargs["filters"])

	def test_one_pool_uses_its_own_snapshot_cache_entry(self) -> None:
		store: dict[str, object] = {}
		cache = SimpleNamespace(
			get_value=lambda key: store.get(key),
			set_value=lambda key, value, expires_in_sec: store.__setitem__(key, value),
		)
		with (
			patch.object(PlacementContext, "_load_snapshot_rows", return_value=[host_row("a")]),
			patch("atlas.vm.core.placement.context.frappe.cache", return_value=cache),
		):
			PlacementContext(self.requirements(), 1.0, cache_snapshot=True)
			PlacementContext(
				self.requirements(), 1.0, cache_snapshot=True, use_dedicated_sleepy_vm_hosts=False
			)

		self.assertEqual(
			sorted(store),
			["atlas:placement-snapshot:amd64:0:7", "atlas:placement-snapshot:amd64:any:7"],
		)

	def test_placement_refuses_a_repeatable_read_transaction(self) -> None:
		with (
			patch("atlas.vm.core.placement.context.is_read_committed", return_value=False),
			self.assertRaisesRegex(RuntimeError, "READ COMMITTED"),
		):
			PlacementContext(self.requirements(), 1.0)

	def test_host_locks_are_scoped_to_the_site_database(self) -> None:
		with patch.object(frappe.db, "cur_db_name", "site_a"):
			first_site_lock = PlacementContext._host_lock_name("shared-host")
		with patch.object(frappe.db, "cur_db_name", "site_b"):
			second_site_lock = PlacementContext._host_lock_name("shared-host")

		self.assertNotEqual(first_site_lock, second_site_lock)
		self.assertLessEqual(len(first_site_lock), 64)

	def test_snapshot_reads_only_the_required_pool(self) -> None:
		with patch("atlas.vm.core.placement.context.frappe.get_all", return_value=[]) as get_all:
			placement = PlacementContext(self.requirements(is_sleepy=True), 1.0)

		filters = get_all.call_args.kwargs["filters"]
		self.assertEqual((filters["architecture"], filters["is_sleepy_vm_host"]), ("amd64", 1))
		self.assertEqual(placement.usage.hosts, ())
		self.assertEqual(placement.usage.total, Resources(0, 0, 0))

	def test_snapshot_aggregates_hosts_and_drops_excluded_servers(self) -> None:
		rows = [
			host_row("a", free_memory_mib=3000, free_storage_mib=15000),
			host_row("b", total_memory_mib=8192, free_memory_mib=6000),
			host_row("excluded"),
		]
		placement = self.context([rows], exclude_servers={"excluded"})

		self.assertEqual([host.name for host in placement.usage.hosts], ["a", "b"])
		self.assertEqual(placement.usage.total, Resources(2000, 12288, 40960))
		self.assertEqual(placement.usage.free, Resources(2000, 9000, 35480))
		self.assertEqual(placement.action, "migration")

	def test_allowed_servers_limit_the_snapshot_and_selection(self) -> None:
		rows = [host_row("a"), host_row("b"), host_row("excluded")]
		placement = self.context([rows], exclude_servers={"excluded"}, allowed_servers={"b", "excluded"})

		self.assertEqual([host.name for host in placement.usage.hosts], ["b"])
		with patch.object(placement, "_acquire_host_lock") as acquire:
			self.assertFalse(placement.try_select("a"))
			self.assertFalse(placement.try_select("excluded"))

		acquire.assert_not_called()

	def test_select_holds_the_host_lock_after_the_capacity_check(self) -> None:
		placement = self.context([[host_row("a")]])
		lock_name = placement._host_lock_name("a")
		with (
			patch.object(placement, "_acquire_host_lock", return_value=True) as acquire,
			patch.object(placement, "_host_has_capacity", return_value=True) as capacity,
			patch.object(placement, "_keep_host_lock_for_transaction") as hold,
		):
			self.assertTrue(placement.try_select("a"))

		acquire.assert_called_once_with(lock_name, wait=False)
		capacity.assert_called_once_with("a")
		hold.assert_called_once_with(lock_name)
		self.assertEqual(placement.selected_host, "a")
		self.assertFalse(placement.has_contended_hosts)

	def test_a_host_without_capacity_releases_its_lock(self) -> None:
		placement = self.context([[host_row("a")]])
		lock_name = placement._host_lock_name("a")
		with (
			patch.object(placement, "_acquire_host_lock", return_value=True),
			patch.object(placement, "_host_has_capacity", return_value=False),
			patch.object(placement, "_release_host_lock") as release,
		):
			self.assertFalse(placement.try_select("a"))

		release.assert_called_once_with(lock_name)
		self.assertFalse(placement.has_contended_hosts)
		self.assertEqual(placement.probe_count, 1)

	def test_every_probed_host_is_counted(self) -> None:
		placement = self.context([[host_row("busy"), host_row("full")]])
		with (
			patch.object(placement, "_acquire_host_lock", side_effect=[False, True]),
			patch.object(placement, "_host_has_capacity", return_value=False),
			patch.object(placement, "_release_host_lock"),
		):
			self.assertFalse(placement.try_select("busy"))
			self.assertFalse(placement.try_select("full"))

		self.assertTrue(placement.has_contended_hosts)
		self.assertEqual(placement.probe_count, 2)

	def test_a_host_outside_the_snapshot_is_not_a_probe(self) -> None:
		placement = self.context([[host_row("a")]], exclude_servers={"excluded"})
		with patch.object(placement, "_acquire_host_lock") as acquire:
			self.assertFalse(placement.try_select("excluded"))
			self.assertFalse(placement.try_select("missing"))

		acquire.assert_not_called()
		self.assertEqual(placement.probe_count, 0)

	def test_capacity_failure_releases_the_host_lock(self) -> None:
		placement = self.context([[host_row("a")]])
		with (
			patch.object(placement, "_acquire_host_lock", return_value=True),
			patch.object(placement, "_host_has_capacity", side_effect=RuntimeError("database fault")),
			patch.object(placement, "_release_host_lock") as release,
			self.assertRaisesRegex(RuntimeError, "database fault"),
		):
			placement.try_select("a")

		release.assert_called_once()

	def test_a_waiting_selection_uses_the_remaining_lock_budget(self) -> None:
		placement = self.context([[host_row("a")]])
		with patch("atlas.vm.core.placement.context.frappe.db.sql", return_value=[(1,)]) as sql:
			self.assertTrue(placement._acquire_host_lock("lock-name", wait=True))

		self.assertEqual(sql.call_args.args, ("SELECT GET_LOCK(%s, %s)", ("lock-name", 0.15)))

	def test_a_waiting_selection_gives_up_within_the_remaining_budget(self) -> None:
		placement = self.context([[host_row("a")]])
		with patch("atlas.vm.core.placement.context.frappe.db.sql", return_value=[(0,)]) as sql:
			self.assertFalse(placement.try_select("a", wait=True))

		self.assertEqual(sql.call_args.args[1][1], LOCK_WAIT_MAXIMUM_SECONDS)
		self.assertTrue(placement.has_contended_hosts)

	def test_a_stuck_lock_holder_reports_contention_instead_of_failing(self) -> None:
		placement = self.context([[host_row("a")]])
		with patch("atlas.vm.core.placement.context.frappe.db.sql", return_value=[(0,)]):
			self.assertFalse(placement.try_select("a", wait=True))

		self.assertTrue(placement.has_contended_hosts)
		self.assertIsNone(placement.selected_host)

	def test_a_database_fault_while_locking_is_not_hidden(self) -> None:
		placement = self.context([[host_row("a")]])
		with (
			patch(
				"atlas.vm.core.placement.context.frappe.db.sql",
				side_effect=lambda *a, **k: _raise(
					frappe.db.OperationalError(2006, "MySQL server has gone away")
				),
			),
			self.assertRaises(frappe.db.OperationalError),
		):
			placement.try_select("a", wait=True)

	def test_a_missing_lock_is_an_error_during_placement(self) -> None:
		with (
			patch("atlas.vm.core.placement.context.frappe.db.sql", return_value=[(None,)]),
			self.assertRaisesRegex(RuntimeError, "RELEASE_LOCK returned None"),
		):
			PlacementContext._release_host_lock("missing-lock")

	def test_a_lost_lock_after_the_transaction_is_logged_without_raising(self) -> None:
		with (
			patch.object(
				PlacementContext,
				"_release_host_lock",
				side_effect=RuntimeError("connection changed"),
			),
			patch("atlas.vm.core.placement.context.frappe.logger") as logger,
		):
			PlacementContext._release_host_lock_after_transaction("lost-lock")

		logger.return_value.exception.assert_called_once_with(
			"Failed to release placement lock %s after the transaction ended", "lost-lock"
		)

	def test_an_exhausted_budget_never_queues_on_a_host(self) -> None:
		with patch.object(PlacementContext, "_load_snapshot_rows", return_value=[host_row("a")]):
			placement = PlacementContext(self.requirements(), 1.0, deadline=time.monotonic() - 1)

		with patch("atlas.vm.core.placement.context.frappe.db.sql") as sql:
			self.assertFalse(placement.try_select("a", wait=True))

		sql.assert_not_called()

	def test_select_reports_contention_instead_of_waiting_for_the_lock(self) -> None:
		placement = self.context([[host_row("a")]])
		with patch("atlas.vm.core.placement.context.frappe.db.sql", return_value=[(0,)]):
			self.assertFalse(placement.try_select("a"))

		self.assertTrue(placement.has_contended_hosts)

	def test_select_reports_a_database_lock_error(self) -> None:
		placement = self.context([[host_row("a")]])
		with (
			patch("atlas.vm.core.placement.context.frappe.db.sql", return_value=[(None,)]),
			self.assertRaisesRegex(RuntimeError, "GET_LOCK returned NULL"),
		):
			placement.try_select("a")

		self.assertFalse(placement.has_contended_hosts)

	def test_select_ignores_an_unknown_or_excluded_host(self) -> None:
		placement = self.context([[host_row("a")]], exclude_servers={"excluded"})
		with patch("atlas.vm.core.placement.context.frappe.db.sql") as sql:
			self.assertFalse(placement.try_select("excluded"))
			self.assertFalse(placement.try_select("missing"))

		sql.assert_not_called()
		self.assertFalse(placement.has_contended_hosts)

	def test_select_accepts_memory_and_storage_fit_with_oversubscribed_cpu(self) -> None:
		placement = self.context([[host_row("a")]])
		with patch.object(
			placement, "_load_capacity_rows", return_value=[host_row("a", free_cpu_millicores=0)]
		):
			self.assertTrue(placement._host_has_capacity("a"))
		with patch.object(
			placement, "_load_capacity_rows", return_value=[host_row("a", free_memory_mib=1023)]
		):
			self.assertFalse(placement._host_has_capacity("a"))

	def test_a_current_placement_marks_the_operation_as_a_resize(self) -> None:
		placement = self.context(
			[[host_row("a")]], current_placement=CurrentPlacement("a", memory_mib=1024, disk_mib=1024)
		)

		self.assertEqual(placement.action, "resize")
		self.assertEqual(placement.current_host_name, "a")

	def test_a_second_selection_is_a_programming_error(self) -> None:
		placement = self.context([[host_row("a")]])
		with (
			patch.object(placement, "_acquire_host_lock", return_value=True),
			patch.object(placement, "_host_has_capacity", return_value=True),
			patch.object(placement, "_keep_host_lock_for_transaction"),
		):
			self.assertTrue(placement.try_select("a"))
			with self.assertRaisesRegex(RuntimeError, "already selected"):
				placement.try_select("a")


class TestPlacementLockQuery(IntegrationTestCase):
	def setUp(self) -> None:
		super().setUp()
		with self.secondary_connection():
			secondary_connection_id = frappe.db.sql("SELECT CONNECTION_ID()")[0][0]

		# A Metal Server name column is a UUID, so it rejects any other value.
		self.host_name = str(uuid7())
		self.sample_name = f"test-usage-{frappe.generate_hash(length=8)}"
		with self.primary_connection():
			primary_connection_id = frappe.db.sql("SELECT CONNECTION_ID()")[0][0]
			frappe.db.sql(
				"""
				INSERT INTO `tabMetal Server`
					(name, creation, modified, owner, modified_by, status,
					 is_provisioning_completed, architecture, is_sleepy_vm_host)
				VALUES
					(%(name)s, %(now)s, %(now)s, 'Administrator', 'Administrator',
					 'Running', 1, 'amd64', 0)
				""",
				{"name": self.host_name, "now": NOW},
			)
			frappe.db.sql(
				"""
				INSERT INTO `tabMetal Server Usage`
					(name, creation, modified, owner, modified_by, server,
					 available_memory_mib, available_storage_mib)
				VALUES
					(%(name)s, %(now)s, %(now)s, 'Administrator', 'Administrator',
					 %(server)s, 4096, 20480)
				""",
				{"name": self.sample_name, "server": self.host_name, "now": NOW},
			)

		self.assertNotEqual(primary_connection_id, secondary_connection_id)

	def placement(
		self, current_placement: CurrentPlacement | None = None, **overrides: object
	) -> PlacementContext:
		placement = object.__new__(PlacementContext)
		placement.requirements = TestPlacementContext.requirements(**overrides)
		placement.current_placement = current_placement
		placement.current_host_name = current_placement.host_name if current_placement else None
		placement._created_at = NOW
		placement._deadline = None
		placement._excluded_servers = frozenset()
		placement._allowed_servers = None
		placement.apply_affinity = False
		placement._selected_host = None
		placement.has_contended_hosts = False
		placement.last_probe_was_contended = False
		placement.probe_count = 0
		placement.use_dedicated_sleepy_vm_hosts = True
		placement.trace = Mock(probe_count=0)
		placement.usage = PlacementContext._build_fleet_usage(placement, [host_row(self.host_name)])
		return placement

	def test_capacity_query_accepts_a_fitting_host(self) -> None:
		with self.primary_connection():
			self.assertTrue(self.placement()._host_has_capacity(self.host_name))

	def test_capacity_query_rejects_a_host_in_maintenance(self) -> None:
		with self.primary_connection():
			frappe.db.set_value("Metal Server", self.host_name, "is_in_maintenance", 1)
			self.assertFalse(self.placement()._host_has_capacity(self.host_name))

	def test_capacity_query_rejects_an_externally_managed_host(self) -> None:
		with self.primary_connection():
			frappe.db.set_value("Metal Server", self.host_name, "is_externally_managed", 1)
			self.assertFalse(self.placement()._host_has_capacity(self.host_name))

	def test_the_locked_affinity_check_reads_a_vm_that_breaks_a_rule(self) -> None:
		rules = AffinityRules.from_value(
			[{"resource": "virtual_machine", "operator": "has_not", "tags": {"role": "cargo-server"}}]
		)
		with self.primary_connection():
			placement = self.placement(placement_rules=rules)
			placement.apply_affinity = True
			self.assertTrue(placement._host_meets_affinity(self.host_name))

			# Another placement committed this VM after the snapshot was taken.
			virtual_machine = frappe.get_doc(
				{
					"doctype": "Virtual Machine",
					"name": f"test-vm-{frappe.generate_hash(length=8)}",
					"tenant_id": 7,
					"server": self.host_name,
					"tags": [{"key": "role", "value": "cargo-server"}],
				}
			)
			virtual_machine.db_insert()
			for row in virtual_machine.get_all_children():
				row.db_insert()

			self.assertFalse(placement._host_meets_affinity(self.host_name))

	def test_capacity_query_rejects_a_host_without_capacity(self) -> None:
		with self.primary_connection():
			self.assertFalse(self.placement(memory_mib=8192)._host_has_capacity(self.host_name))

	def test_the_current_host_of_a_resize_needs_room_only_for_the_increase(self) -> None:
		current_placement = CurrentPlacement(self.host_name, memory_mib=2048, disk_mib=0)
		with self.primary_connection():
			self.assertTrue(
				self.placement(current_placement, memory_mib=6144)._host_has_capacity(self.host_name)
			)
			self.assertFalse(self.placement(memory_mib=6144)._host_has_capacity(self.host_name))

	def test_a_resize_migration_reserves_its_target_shape(self) -> None:
		virtual_machine_name = f"test-vm-{frappe.generate_hash(length=8)}"
		with self.primary_connection():
			frappe.db.sql(
				"""
				INSERT INTO `tabVirtual Machine`
					(name, creation, modified, owner, modified_by, memory_mib, disk_mib)
				VALUES
					(%(name)s, %(created)s, %(created)s, 'Administrator', 'Administrator', 1024, 1024)
				""",
				{"name": virtual_machine_name, "created": NOW - timedelta(days=1)},
			)
			frappe.db.sql(
				"""
				INSERT INTO `tabVirtual Machine Migration`
					(name, creation, modified, owner, modified_by, virtual_machine, status,
					 destination_metal_server, target_memory_mib, target_disk_mib)
				VALUES
					(%(name)s, %(now)s, %(now)s, 'Administrator', 'Administrator', %(virtual_machine)s,
					 'copying', %(server)s, 4096, 1024)
				""",
				{
					"name": str(uuid7()),
					"now": NOW,
					"virtual_machine": virtual_machine_name,
					"server": self.host_name,
				},
			)

			self.assertFalse(self.placement(memory_mib=1024)._host_has_capacity(self.host_name))

	def test_rejected_host_releases_its_placement_lock(self) -> None:
		placement = self.placement(memory_mib=8192)
		with self.primary_connection():
			self.assertFalse(placement.try_select(self.host_name))

		with self.secondary_connection():
			lock_name = placement._host_lock_name(self.host_name)
			try:
				self.assertEqual(frappe.db.sql("SELECT GET_LOCK(%s, 0)", lock_name), ((1,),))
			finally:
				frappe.db.sql("SELECT RELEASE_LOCK(%s)", lock_name)

	def test_a_locked_host_takes_no_placement_until_the_transaction_ends(self) -> None:
		with self.secondary_connection():
			PlacementContext.lock_host_for_transaction(self.host_name)

		with self.primary_connection():
			self.assertFalse(self.placement().try_select(self.host_name))

		with self.secondary_connection():
			frappe.db.rollback()

		with self.primary_connection():
			self.assertTrue(self.placement().try_select(self.host_name))

	def test_selected_host_keeps_its_lock_until_rollback(self) -> None:
		placement = self.placement()
		lock_name = placement._host_lock_name(self.host_name)
		with self.primary_connection():
			self.assertTrue(placement.try_select(self.host_name))

			with self.secondary_connection():
				self.assertEqual(frappe.db.sql("SELECT GET_LOCK(%s, 0)", lock_name), ((0,),))

			frappe.db.rollback()

			with self.secondary_connection():
				try:
					self.assertEqual(frappe.db.sql("SELECT GET_LOCK(%s, 0)", lock_name), ((1,),))
				finally:
					frappe.db.sql("SELECT RELEASE_LOCK(%s)", lock_name)


class TestPlacementLockCommit(IntegrationTestCase):
	def test_commit_releases_the_selected_host_lock(self) -> None:
		with self.secondary_connection():
			secondary_connection_id = frappe.db.sql("SELECT CONNECTION_ID()")[0][0]

		lock_name = f"atlas:test-placement:{frappe.generate_hash(length=16)}"
		with self.primary_connection():
			primary_connection_id = frappe.db.sql("SELECT CONNECTION_ID()")[0][0]
			self.assertEqual(frappe.db.sql("SELECT GET_LOCK(%s, 0)", lock_name), ((1,),))
			PlacementContext._keep_host_lock_for_transaction(lock_name)

			with self.secondary_connection():
				self.assertEqual(frappe.db.sql("SELECT GET_LOCK(%s, 0)", lock_name), ((0,),))

			frappe.db.commit()  # nosemgrep

			with self.secondary_connection():
				try:
					self.assertEqual(frappe.db.sql("SELECT GET_LOCK(%s, 0)", lock_name), ((1,),))
				finally:
					frappe.db.sql("SELECT RELEASE_LOCK(%s)", lock_name)

		self.assertNotEqual(primary_connection_id, secondary_connection_id)


class TestPlacementSnapshot(IntegrationTestCase):
	def setUp(self) -> None:
		self.addCleanup(frappe.db.rollback)
		self.now = now_datetime()
		self.host_name = self.insert_host()

	def insert_host(self, **values: object) -> str:
		name = str(uuid7())
		frappe.get_doc(
			{
				"doctype": "Metal Server",
				"name": name,
				"status": "Running",
				"is_provisioning_completed": 1,
				"architecture": "amd64",
				**values,
			}
		).db_insert()
		return name

	def insert_sample(
		self, host_name: str, seconds_ago: int, available_memory_mib: int = 8192, **values: object
	) -> None:
		sample = frappe.get_doc(
			{
				"doctype": "Metal Server Usage",
				"name": f"test-usage-{frappe.generate_hash(length=8)}",
				"server": host_name,
				"available_memory_mib": available_memory_mib,
				"available_storage_mib": 20480,
				**values,
			}
		)
		sample.db_insert()
		sample.db_set("creation", self.now - timedelta(seconds=seconds_ago), update_modified=False)

	def insert_virtual_machine(self, seconds_ago: int, memory_mib: int = 1024, **values: object) -> str:
		virtual_machine = frappe.get_doc(
			{
				"doctype": "Virtual Machine",
				"name": str(uuid7()),
				"server": self.host_name,
				"tenant_id": 7,
				"memory_mib": memory_mib,
				**values,
			}
		)
		virtual_machine.db_insert()
		virtual_machine.db_set("creation", self.now - timedelta(seconds=seconds_ago), update_modified=False)
		return virtual_machine.name

	def snapshot(self) -> dict[str, frappe._dict]:
		placement = object.__new__(PlacementContext)
		placement.requirements = TestPlacementContext.requirements()
		placement.use_dedicated_sleepy_vm_hosts = True
		placement._created_at = self.now
		return {row.name: row for row in placement._load_snapshot_rows()}

	def test_only_a_host_with_a_fresh_sample_is_in_the_snapshot(self) -> None:
		stale_host = self.insert_host()
		self.insert_sample(self.host_name, seconds_ago=60, available_memory_mib=6000)
		self.insert_sample(self.host_name, seconds_ago=30, available_memory_mib=7000)
		self.insert_sample(stale_host, seconds_ago=180)

		snapshot = self.snapshot()

		self.assertNotIn(stale_host, snapshot)
		self.assertEqual(snapshot[self.host_name].free_memory_mib, 7000)

	def test_a_sleepy_host_offers_disk_only_up_to_the_target_share_of_real_use(self) -> None:
		sleepy_host = self.insert_host(is_sleepy_vm_host=1)
		storage = {"total_storage_mib": 100000, "available_storage_mib": 50000}
		self.insert_sample(sleepy_host, seconds_ago=30, used_storage_mib=70000, **storage)
		self.insert_sample(self.host_name, seconds_ago=30, used_storage_mib=70000, **storage)
		placement = object.__new__(PlacementContext)
		placement.requirements = TestPlacementContext.requirements()
		placement.use_dedicated_sleepy_vm_hosts = False
		placement._created_at = self.now

		snapshot = {row.name: row for row in placement._load_snapshot_rows()}

		self.assertEqual(snapshot[sleepy_host].free_storage_mib, 75000 - 70000)
		self.assertEqual(snapshot[self.host_name].free_storage_mib, 50000)

	def test_free_memory_subtracts_what_the_sample_cannot_include(self) -> None:
		self.insert_sample(self.host_name, seconds_ago=30)
		self.insert_virtual_machine(seconds_ago=10, memory_mib=1024)
		self.insert_virtual_machine(seconds_ago=60, memory_mib=512, is_draft=1)
		self.insert_virtual_machine(seconds_ago=60, memory_mib=256)
		resized = self.insert_virtual_machine(seconds_ago=3600, server=str(uuid7()))
		frappe.get_doc(
			{
				"doctype": "Virtual Machine Migration",
				"name": str(uuid7()),
				"virtual_machine": resized,
				"destination_metal_server": self.host_name,
				"status": "copying",
				"target_memory_mib": 2048,
			}
		).db_insert()

		# The VM made after the sample, the draft, and the resized migration target.
		self.assertEqual(self.snapshot()[self.host_name].free_memory_mib, 8192 - 1024 - 512 - 2048)
