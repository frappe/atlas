from uuid import uuid7

import frappe
from frappe.tests import IntegrationTestCase
from frappe.utils import add_days, now_datetime
from frappe.utils.logging import get_log_db

from atlas.vm.doctype.placement_decision_trace.placement_decision_trace import (
	HOST_DOCTYPE,
	PlacementDecisionTrace,
)


def insert_trace(host_names: list[str], **values: object) -> PlacementDecisionTrace:
	"""Insert one trace with a host row for each name, as placement writes it."""
	trace = frappe.get_doc(
		{
			"doctype": "Placement Decision Trace",
			"virtual_machine": str(uuid7()),
			"hosts": [
				{"metal_server": name, "outcome": "No Room", "free_memory_mib": index, "attempt": 1}
				for index, name in enumerate(host_names)
			],
			**values,
		}
	)
	trace.db_insert()
	return trace


def count_host_rows(trace_name: str) -> int:
	return get_log_db().count(HOST_DOCTYPE, {"parent": trace_name})


class TestPlacementDecisionTrace(IntegrationTestCase):
	def test_a_trace_loads_its_host_rows_in_their_order(self) -> None:
		"""Frappe does not store child rows of a virtual DocType. The trace writes its host rows to
		the log database and loads them back in their original order, with their values."""
		trace = insert_trace(["c", "a", "b"])

		stored = frappe.get_doc("Placement Decision Trace", trace.name)

		self.assertEqual(
			[(host.metal_server, host.free_memory_mib, host.outcome, host.idx) for host in stored.hosts],
			[("c", 0, "No Room", 1), ("a", 1, "No Room", 2), ("b", 2, "No Room", 3)],
		)

	def test_retention_deletes_old_traces_with_their_host_rows(self) -> None:
		"""clear_old_logs(30) deletes a 31-day-old trace and its host rows, and keeps a new trace and
		its host rows."""
		old = insert_trace(["a", "b"], creation=add_days(now_datetime(), -31))
		new = insert_trace(["a"])

		PlacementDecisionTrace.clear_old_logs(30)

		self.assertFalse(frappe.get_all("Placement Decision Trace", filters={"name": old.name}))
		self.assertEqual(count_host_rows(old.name), 0)
		self.assertTrue(frappe.get_all("Placement Decision Trace", filters={"name": new.name}))
		self.assertEqual(count_host_rows(new.name), 1)
