from itertools import batched

import frappe
from frappe.utils.logging import get_log_db, log_cutoff, log_table
from frappe.utils.sqlite_document import SQLiteLogDocument

HOST_DOCTYPE = "Placement Decision Trace Host"
HOST_ROWS_PER_INSERT = 500


class PlacementDecisionTrace(SQLiteLogDocument):
	"""One placement decision and its host rows, stored in the site's SQLite log database.

	Frappe does not write or read the child rows of a virtual DocType, so this class does.
	"""

	# begin: auto-generated types
	# This code is auto-generated. Do not modify anything in this block.

	from typing import TYPE_CHECKING

	if TYPE_CHECKING:
		from frappe.types import DF

		from atlas.vm.doctype.placement_decision_trace_host.placement_decision_trace_host import (
			PlacementDecisionTraceHost,
		)

		action: DF.Literal["", "create", "resize", "migration"]
		affinity_matching: DF.Literal["", "Enforced", "Preferred"]
		architecture: DF.Data | None
		attempt_count: DF.Int
		cpu_millicores: DF.Int
		current_disk_mib: DF.Int
		current_memory_mib: DF.Int
		current_metal_server: DF.Data | None
		disk_mib: DF.Int
		duration_ms: DF.Int
		error_message: DF.SmallText | None
		hosts: DF.Table[PlacementDecisionTraceHost]
		is_affinity_applied: DF.Check
		is_pool_known_full: DF.Check
		is_sleepy: DF.Check
		memory_mib: DF.Int
		placement_rules: DF.Code | None
		probe_count: DF.Int
		requested_metal_server: DF.Data | None
		result: DF.Literal[
			"", "selected", "out_of_capacity", "placement_busy", "affinity_unsatisfied", "error"
		]
		selected_metal_server: DF.Data | None
		sleepy_vm_overcommit_factor: DF.Float
		strategy: DF.Data | None
		tenant_id: DF.Int
		use_dedicated_sleepy_vm_hosts: DF.Check
		virtual_machine: DF.Data | None
	# end: auto-generated types

	def db_insert(self, *args, **kwargs) -> None:
		"""Insert the trace, then its host rows in batched multi-row statements."""
		# The parent insert names the trace and retries a name collision, so it runs first.
		super().db_insert(*args, **kwargs)
		if not self.hosts:
			return

		rows = []
		for index, host in enumerate(self.hosts, start=1):
			host.update(
				{
					"name": frappe.generate_hash(),
					"parent": self.name,
					"parenttype": self.doctype,
					"parentfield": "hosts",
					"idx": index,
					# Retention deletes host rows by the creation of their trace.
					"creation": self.creation,
					"modified": self.modified,
					"owner": self.owner,
					"modified_by": self.modified_by,
				}
			)
			rows.append(host.get_valid_dict(convert_dates_to_str=True, ignore_virtual=True))

		self._get_host_table()
		columns = list(rows[0])
		column_list = ", ".join(f"`{column}`" for column in columns)
		placeholders = "({})".format(", ".join("?" * len(columns)))
		database = get_log_db()
		# Plain placeholders skip slow query building. Batches stay under SQLite's 32,766 bound values.
		for batch in batched(rows, HOST_ROWS_PER_INSERT, strict=False):
			database.sql(
				f"INSERT INTO `tab{HOST_DOCTYPE}` ({column_list}) VALUES {', '.join([placeholders] * len(batch))}",
				[row[column] for row in batch for column in columns],
			)
		database.commit()

	def load_from_db(self) -> None:
		"""Load the trace, then its host rows in their original order."""
		super().load_from_db()
		query_builder, table = self._get_host_table()
		rows = get_log_db().sql(
			query_builder.from_(table).select(table.star).where(table.parent == self.name).orderby(table.idx),
			as_dict=True,
		)
		self.set("hosts", rows)

	@staticmethod
	def _get_host_table():
		"""Return the host row table, with an index on its parent for loading one trace."""
		query_builder, table = log_table(HOST_DOCTYPE)
		# Frappe indexes only `creation` and search fields, and logs every DDL statement, so this runs
		# once per request or job.
		if not frappe.flags.has_placement_trace_host_index:
			get_log_db().sql_ddl(
				f"CREATE INDEX IF NOT EXISTS `tab{HOST_DOCTYPE}_parent_idx` ON `tab{HOST_DOCTYPE}` (`parent`)"
			)
			frappe.flags.has_placement_trace_host_index = True
		return query_builder, table

	@staticmethod
	def clear_old_logs(days: int = 30) -> None:
		"""Delete traces and their host rows older than `days`."""
		cutoff = log_cutoff(days)
		database = get_log_db()
		for doctype in (HOST_DOCTYPE, "Placement Decision Trace"):
			query_builder, table = log_table(doctype)
			database.sql(query_builder.from_(table).where(table.creation < cutoff).delete())
		database.commit()
