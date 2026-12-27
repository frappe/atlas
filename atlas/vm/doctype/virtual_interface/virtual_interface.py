from __future__ import annotations

import frappe
from frappe import _
from frappe.model.document import Document
from frappe.model.naming import make_autoname

from atlas.atlas.core.tags import validate_tags
from atlas.vm.core.metal_record_document import MetalRecordDocument
from atlas.vm.core.models import MetalRecordCreateRequest
from atlas.vm.core.virtual_interface_service import VirtualInterfaceService


class VirtualInterface(MetalRecordDocument, Document):
	"""The network of a Virtual Machine, given to a process on the host through a network namespace."""

	# begin: auto-generated types
	# This code is auto-generated. Do not modify anything in this block.

	from typing import TYPE_CHECKING

	if TYPE_CHECKING:
		from frappe.types import DF

		from atlas.atlas.doctype.atlas_tag.atlas_tag import AtlasTag

		current_state: DF.Data | None
		firewall_summary: DF.Code | None
		is_draft: DF.Check
		is_network_gateway: DF.Check
		is_privileged: DF.Check
		is_terminating: DF.Check
		is_termination_protected: DF.Check
		routes: DF.Code | None
		server: DF.Link
		subnet_id: DF.Int
		tags: DF.Table[AtlasTag]
		tenant_id: DF.Int
	# end: auto-generated types

	# Metal gives the process one IPv6 address, so no block works.
	is_ipv6_block_supported = False

	def autoname(self) -> None:
		"""Take the number from the tenant's Virtual Machine series, so no VM gets the same mesh address."""
		self.name = "vif-" + make_autoname(f"vm-{self.tenant_id}-.####", doc=self).removeprefix("vm-")

	@property
	def metal_service(self) -> VirtualInterfaceService:
		return VirtualInterfaceService(self)

	def before_insert(self) -> None:
		"""Reject a record created outside the Virtual Interface API."""
		if not getattr(self.flags, "created_by_virtual_interface_api", False):
			frappe.throw(_("Create Virtual Interfaces from the Virtual Interface list."))

	def validate(self) -> None:
		validate_tags(self)
		self.validate_network_flags()

	def on_trash(self) -> None:
		"""Delete only after Metal confirms that the interface is absent."""
		self.ensure_not_termination_protected()
		self.metal_service.validate_deletion()


@frappe.whitelist(methods=["POST"])
def create(server: str) -> dict[str, str | bool]:
	"""Create one Virtual Interface for the tenant that manages a host."""
	if not frappe.has_permission("Virtual Interface", ptype="create"):
		raise frappe.PermissionError

	tenant_id = frappe.db.get_value("Metal Server", server, "managed_by_tenant_id")
	return VirtualInterfaceService.create(server, tenant_id, MetalRecordCreateRequest())
