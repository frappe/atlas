import frappe
from frappe import _

from atlas.atlas.doctype.ssh_task.ssh_task import SSHTask

TIMEOUT_SECONDS = 60


def disable_connection_tracking(virtual_machine: str) -> None:
	"""Unload and block the conntrack module of a service VM, so no table can fill up. Safe to run again."""
	task = SSHTask.create_for_script_file(
		target_type="Virtual Machine",
		target=virtual_machine,
		script_path="disable-connection-tracking.sh",
		timeout_seconds=TIMEOUT_SECONDS,
		run_in_background=False,
	)
	result = task.result
	if result is None or not result.is_success:
		frappe.throw(_("Turning off connection tracking failed. See SSH Task {0}.").format(task.name))
