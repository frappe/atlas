from frappe.utils.logging import get_log_db, log_cutoff, log_table
from frappe.utils.sqlite_document import SQLiteLogDocument

HOST_DOCTYPE = "Placement Decision Trace Host"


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
			"",
			"selected",
			"out_of_capacity",
			"capacity_unknown",
			"placement_busy",
			"affinity_unsatisfied",
			"error",
		]
		selected_metal_server: DF.Data | None
		sleepy_vm_overcommit_factor: DF.Float
		strategy: DF.Data | None
		tenant_id: DF.Int
		use_dedicated_sleepy_vm_hosts: DF.Check
		virtual_machine: DF.Data | None
	# end: auto-generated types

	def set_user_and_timestamp(self) -> None:
		"""Keep the placement time. Frappe inserts a queued trace up to 15 minutes later."""
		creation = self.creation
		super().set_user_and_timestamp()
		if creation:
			# Retention deletes host rows by the creation of their trace.
			self.creation = creation
			for host in self.hosts:
				host.creation = creation

	def validate(self) -> None:
		"""Store an error code that is not a Result option as `error`, and keep the code in the message."""
		if self.result not in self.meta.get_options("result").split("\n"):
			self.error_message = f"{self.result}: {self.error_message}"
			self.result = "error"

	def after_insert(self) -> None:
		"""Insert the host rows. Frappe does not write the child rows of a virtual DocType."""
		if not self.hosts:
			return

		rows = [host.get_valid_dict(convert_dates_to_str=True, ignore_virtual=True) for host in self.hosts]
		columns = list(rows[0])
		database = get_log_db()
		try:
			database.bulk_insert(HOST_DOCTYPE, columns, [[row[column] for column in columns] for row in rows])
		except Exception:
			# The log database commits each statement. Delete the partial trace, so a replay of the
			# queued record stores all of it.
			database.delete(HOST_DOCTYPE, {"parent": self.name})
			self.delete()
			raise
		database.commit()

	def load_from_db(self) -> None:
		"""Load the trace, then its host rows in their original order."""
		super().load_from_db()
		self.set(
			"hosts",
			get_log_db().get_values(
				HOST_DOCTYPE, {"parent": self.name}, "*", order_by="idx asc", as_dict=True
			),
		)

	@staticmethod
	def clear_old_logs(days: int = 30) -> None:
		"""Delete traces and their host rows older than `days`."""
		cutoff = log_cutoff(days)
		database = get_log_db()
		for doctype in (HOST_DOCTYPE, "Placement Decision Trace"):
			query_builder, table = log_table(doctype)
			database.sql(query_builder.from_(table).where(table.creation < cutoff).delete())
		database.commit()
