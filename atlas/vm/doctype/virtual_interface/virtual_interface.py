from __future__ import annotations

import frappe
from frappe import _
from frappe.model.document import Document
from frappe.model.naming import make_autoname

from atlas.atlas.core.parsing import strict_bool
from atlas.atlas.core.tags import validate_tags
from atlas.auth.identity import MAXIMUM_TENANT_ID
from atlas.vm.core.network_owner_document import NetworkOwnerDocument
from atlas.vm.core.virtual_interface_service import VirtualInterfaceService


class VirtualInterface(NetworkOwnerDocument, Document):
	"""The network of a Virtual Machine, given to a process on the host through a network namespace."""

	# begin: auto-generated types
	# This code is auto-generated. Do not modify anything in this block.

	from typing import TYPE_CHECKING

	if TYPE_CHECKING:
		from frappe.types import DF

		from atlas.atlas.doctype.atlas_tag.atlas_tag import AtlasTag

		firewall_summary: DF.Code | None
		is_draft: DF.Check
		is_network_gateway: DF.Check
		is_privileged: DF.Check
		is_terminating: DF.Check
		is_termination_protected: DF.Check
		routes: DF.Code | None
		server: DF.Link
		tags: DF.Table[AtlasTag]
		tenant_id: DF.Int
	# end: auto-generated types

	def autoname(self) -> None:
		"""Take the number from the tenant's Virtual Machine series, so no VM gets the same mesh address."""
		self.name = "vif-" + make_autoname(f"vm-{self.tenant_id}-.####", doc=self).removeprefix("vm-")

	@property
	def network_service(self) -> VirtualInterfaceService:
		return VirtualInterfaceService(self)

	@property
	def network_namespace_path(self) -> str:
		"""Return the namespace that Metal connects to the interface network."""
		return f"/run/netns/{self.name}"

	def before_insert(self) -> None:
		"""Reject a record created outside the Virtual Interface API."""
		if not getattr(self.flags, "created_by_virtual_interface_api", False):
			frappe.throw(_("Create Virtual Interfaces from the Virtual Interface list."))

	def validate(self) -> None:
		if not 0 <= self.tenant_id <= MAXIMUM_TENANT_ID:
			frappe.throw(_("Tenant ID must be a 32-bit unsigned integer."))
		validate_tags(self)
		self.validate_network_flags()

	def on_trash(self) -> None:
		"""Delete only after Metal confirms that the interface is absent."""
		self.ensure_not_termination_protected()
		self.network_service.validate_deletion()


@frappe.whitelist(methods=["POST"])
def create(
	tenant_id: int | str,
	server: str,
	is_privileged: bool | int | str = False,
	is_termination_protected: bool | int | str = False,
) -> dict[str, str | bool]:
	"""Create one Virtual Interface and send its network to Metal."""
	if not frappe.has_permission("Virtual Interface", ptype="create"):
		raise frappe.PermissionError

	return VirtualInterfaceService.create(
		int(tenant_id),
		server,
		strict_bool(is_privileged, "is_privileged"),
		strict_bool(is_termination_protected, "is_termination_protected"),
	)
