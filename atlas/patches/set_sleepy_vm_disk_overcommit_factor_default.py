import frappe


def execute() -> None:
	"""Store the default factor, so saving existing settings passes validation."""
	if not frappe.db.get_single_value("Atlas Settings", "sleepy_vm_disk_overcommit_factor"):
		frappe.db.set_single_value("Atlas Settings", "sleepy_vm_disk_overcommit_factor", 1.0)
