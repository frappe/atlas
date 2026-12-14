from frappe.model.document import Document


class PlacementDecisionTraceHost(Document):
	"""One host of a Placement Decision Trace. The trace writes and reads these rows."""

	# begin: auto-generated types
	# This code is auto-generated. Do not modify anything in this block.

	from typing import TYPE_CHECKING

	if TYPE_CHECKING:
		from frappe.types import DF

		attempt: DF.Int
		free_cpu_millicores: DF.Int
		free_memory_mib: DF.Int
		free_storage_mib: DF.Int
		is_sleepy_vm_host: DF.Check
		locked_free_memory_mib: DF.Int
		locked_free_storage_mib: DF.Int
		metal_server: DF.Data | None
		outcome: DF.Literal[
			"Not Probed",
			"Excluded",
			"Not Allowed",
			"Affinity Failed",
			"No Room",
			"Busy",
			"No Room Under Lock",
			"Affinity Failed Under Lock",
			"Selected",
		]
		parent: DF.Data
		parentfield: DF.Data
		parenttype: DF.Data
		rank: DF.Int
		reserved_cpu_millicores: DF.Int
		reserved_memory_mib: DF.Int
		reserved_storage_mib: DF.Int
		sample_created_at: DF.Datetime | None
		sleepy_reserved_memory_mib: DF.Int
		total_cpu_millicores: DF.Int
		total_memory_mib: DF.Int
		total_storage_mib: DF.Int
		used_storage_mib: DF.Int
	# end: auto-generated types
