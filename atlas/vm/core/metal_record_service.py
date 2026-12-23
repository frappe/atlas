from __future__ import annotations

from collections.abc import Callable, Iterator
from contextlib import contextmanager
from typing import TYPE_CHECKING, Any, Never, cast

import frappe
from frappe import _
from frappe.utils.synchronization import LockTimeoutError, filelock

from atlas.atlas.core.exceptions import AtlasConflictError, AtlasUserError
from atlas.metal_server.core.public_ip_service import PublicIPService
from atlas.vm.core.metal_client import MetalClient, MetalClientError
from atlas.vm.core.metal_models import MetalVirtualMachine
from atlas.vm.core.models import MetalRecordCreateRequest

if TYPE_CHECKING:
	from atlas.metal_server.doctype.metal_server.metal_server import MetalServer
	from atlas.vm.doctype.virtual_interface.virtual_interface import VirtualInterface
	from atlas.vm.doctype.virtual_machine.virtual_machine import VirtualMachine

CHANGE_LOCK_TIMEOUT_SECONDS = 10


class MetalOperationError(frappe.ValidationError):
	"""Report that the assigned host could not complete the request."""

	http_status_code = 502


class InsufficientHostCapacity(AtlasUserError):
	"""The assigned host has no room for an online increase."""

	code = "insufficient_capacity"
	http_status_code = 409


class MetalRecordService:
	"""The Metal record of one Virtual Machine or Virtual Interface, its lifecycle and every Metal call."""

	def __init__(self, document: VirtualMachine | VirtualInterface) -> None:
		self.document = document

	def get_information(self) -> MetalVirtualMachine | None:
		"""Return Metal state, or no value when the record is absent."""
		try:
			return self.metal_client.get_virtual_machine(cast(str, self.document.name))
		except MetalClientError as error:
			if error.is_not_found:
				return None
			self.raise_metal_error(error)

	def submit(self, request: MetalRecordCreateRequest, metal_request: dict[str, Any]) -> bool:
		"""Reserve the public IPs, commit the draft and create it in Metal. Return whether Metal confirmed it."""
		for version, selector in ((4, request.public_ipv4), (6, request.public_ipv6)):
			if selector:
				PublicIPService().attach(self.document, version, selector)
		frappe.db.commit()  # nosemgrep

		try:
			self.metal_client.put_virtual_machine(cast(str, self.document.name), metal_request)
		except MetalClientError as error:
			if error.uncertain:
				return False
			raise

		self.document.is_draft = 0
		self.document.save()
		return True

	def validate_deletion(self) -> None:
		"""Allow deletion only after Metal confirms absence."""
		is_absence_confirmed = getattr(self.document.flags, "metal_absence_confirmed", False)
		if self.document.is_draft and not is_absence_confirmed:
			frappe.throw(
				_("Wait for {0} creation reconciliation before deletion.").format(self.document.doctype),
				exc=AtlasUserError,
			)

		if not is_absence_confirmed:
			try:
				self.metal_client.get_virtual_machine(cast(str, self.document.name))
			except MetalClientError as error:
				if not error.is_not_found:
					self.raise_metal_error(error)
			else:
				frappe.throw(
					_("Terminate {0} {1} before deletion.").format(self.document.doctype, self.document.name),
					exc=AtlasUserError,
				)
		for allocation in PublicIPService().release(self.document):
			allocation.reconcile()

	def terminate(self) -> None:
		"""Request deletion in Metal, then release the public address intent."""
		try:
			self.metal_client.delete_virtual_machine(cast(str, self.document.name))
		except MetalClientError as error:
			if not error.is_not_found:
				self.raise_metal_error(error)

		self.document.db_set("is_terminating", 1)
		PublicIPService().release(self.document)

	@contextmanager
	def change_lock(self, kind: str, timeout_seconds: float | None = None) -> Iterator[None]:
		"""Serialize one kind of change, such as "network" or "compute", that reads and replaces a complete Metal value.

		A file lock, not a row lock, so no database lock waits on the Metal calls.
		"""
		try:
			with filelock(
				f"atlas:vm-{kind}:{self.document.name}",
				timeout=CHANGE_LOCK_TIMEOUT_SECONDS if timeout_seconds is None else timeout_seconds,
			):
				yield
		except LockTimeoutError:
			frappe.throw(
				_("Another {0} change of {1} is in progress. Retry later.").format(kind, self.document.name),
				exc=AtlasConflictError,
			)

	def require_information(self) -> MetalVirtualMachine:
		"""Return Metal state or raise a Frappe error."""
		return self.perform_metal_operation(
			lambda metal_client: metal_client.get_virtual_machine(cast(str, self.document.name))
		)

	def perform_metal_operation[Result](self, operation: Callable[[MetalClient], Result]) -> Result:
		"""Run one Metal operation and translate its error for Frappe."""
		try:
			return operation(self.metal_client)
		except MetalClientError as error:
			self.raise_metal_error(error)

	@property
	def metal_client(self) -> MetalClient:
		"""Return a Metal client for the assigned Server."""
		server: MetalServer = frappe.get_doc("Metal Server", self.document.server)
		return MetalClient(server)

	@staticmethod
	def raise_metal_error(error: MetalClientError) -> Never:
		"""Raise one safe Metal failure at the Frappe boundary."""
		if error.is_in_rescue_mode:
			frappe.throw(
				_("Disable rescue mode and restart the Virtual Machine first."), exc=AtlasConflictError
			)
		if error.is_insufficient_capacity:
			frappe.throw(
				_("The host has no room for this change. Stop the Virtual Machine and resize it to move it."),
				exc=InsufficientHostCapacity,
			)
		frappe.throw(_("Metal request failed: {0}").format(error), exc=MetalOperationError)
		raise AssertionError from error
