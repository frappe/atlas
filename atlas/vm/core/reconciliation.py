from __future__ import annotations

from collections.abc import Callable
from typing import TYPE_CHECKING, cast

import frappe
from frappe.utils import add_to_date, now_datetime

from atlas.atlas.core.background_jobs import run_as_admin
from atlas.vm.core.metal_client import MetalClientError

if TYPE_CHECKING:
	from atlas.vm.doctype.virtual_interface.virtual_interface import VirtualInterface
	from atlas.vm.doctype.virtual_machine.virtual_machine import VirtualMachine

	NetworkOwner = VirtualMachine | VirtualInterface

# Metal stores both as VM records, so both settle the same way.
NETWORK_OWNER_DOCTYPES = ("Virtual Machine", "Virtual Interface")
DRAFT_EXPIRY_MINUTES = 2
# A host outage fails every pass, so a repeated failure is logged once an hour.
FAILURE_REPEAT_SECONDS = 3600


@run_as_admin
def reconcile_stale_drafts() -> None:
	"""Resolve old drafts without deletion when the result is uncertain."""
	cutoff = add_to_date(now_datetime(), minutes=-DRAFT_EXPIRY_MINUTES)
	for doctype in NETWORK_OWNER_DOCTYPES:
		for name in frappe.get_all(doctype, filters={"is_draft": 1, "creation": ["<", cutoff]}, pluck="name"):
			reconcile_stale_draft(doctype, name)


@run_as_admin
def reconcile_terminating_records() -> None:
	"""Delete terminated records that Metal reports as absent."""
	for doctype in NETWORK_OWNER_DOCTYPES:
		for name in frappe.get_all(doctype, filters={"is_terminating": 1}, pluck="name"):
			reconcile_terminating(doctype, name)


@run_as_admin
def reconcile_stale_draft(doctype: str, name: str) -> None:
	"""Finalize a draft that Metal holds, or delete one that Metal does not."""
	settle(doctype, name, "draft reconciliation", on_present=lambda document: document.db_set("is_draft", 0))


@run_as_admin
def reconcile_terminating(doctype: str, name: str) -> None:
	"""Delete a terminating record after Metal confirms its absence."""
	settle(doctype, name, "termination reconciliation", on_present=None)


def settle(
	doctype: str,
	name: str,
	description: str,
	on_present: Callable[[NetworkOwner], None] | None,
) -> None:
	"""Settle one Atlas record against Metal. Metal is the authority."""
	document: NetworkOwner = frappe.get_doc(doctype, name)

	try:
		document.network_service.metal_client.get_virtual_machine(name)
	except MetalClientError as error:
		if not error.is_not_found:
			log_failure(name, description)
			return

		delete_record(document, description)
		return

	if on_present:
		on_present(document)


def delete_record(document: NetworkOwner, description: str) -> None:
	"""Delete one absent record. A failure is logged and does not stop the batch."""
	document.flags.metal_absence_confirmed = True

	try:
		document.delete()
		frappe.db.commit()  # nosemgrep
	except Exception:
		frappe.db.rollback()
		log_failure(cast(str, document.name), description)


def log_failure(name: str, description: str) -> None:
	"""Record why one record did not settle, once an hour."""
	key = failure_key(name, description)
	if frappe.cache.get_value(key):
		return
	frappe.cache.set_value(key, 1, expires_in_sec=FAILURE_REPEAT_SECONDS)
	frappe.log_error(
		message=frappe.get_traceback(),
		title=f"{name} {description} failed",
	)


def failure_key(name: str, description: str) -> str:
	return f"atlas:reconciliation-failure:{description}:{name}"
