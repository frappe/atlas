from __future__ import annotations

from typing import TYPE_CHECKING, Any, cast

import frappe
from frappe import _

from atlas.atlas.core.exceptions import AtlasConflictError, AtlasUserError
from atlas.vm.core.metal_client import MetalClientError
from atlas.vm.core.metal_record_service import MetalRecordService
from atlas.vm.core.models import MetalRecordCreateRequest
from atlas.vm.core.placement.transaction import use_read_committed

if TYPE_CHECKING:
	from atlas.metal_server.doctype.metal_server.metal_server import MetalServer
	from atlas.vm.doctype.virtual_interface.virtual_interface import VirtualInterface


class VirtualInterfaceService(MetalRecordService):
	"""Own Atlas orchestration for one Virtual Interface. Metal stores it as a VM record of kind interface."""

	@classmethod
	@use_read_committed
	def create(
		cls, server_name: str, tenant_id: int, request: MetalRecordCreateRequest
	) -> dict[str, str | bool]:
		"""Give a tenant an interface on a host that it manages.

		The row lock keeps the host with this tenant until the draft is committed.
		"""
		server: MetalServer = frappe.get_doc("Metal Server", server_name, for_update=True)
		if not server.is_managed_by(tenant_id):
			frappe.throw(
				_("Tenant {0} does not manage Metal Server {1}.").format(tenant_id, server.name),
				exc=AtlasUserError,
			)
		if server.status != "Running" or not server.is_provisioning_completed or server.is_in_maintenance:
			frappe.throw(
				_(
					"Metal Server {0} is not ready. It must run, finish its setup and not be in maintenance."
				).format(server.name),
				exc=AtlasConflictError,
			)

		interface = cls.insert_draft(server, request)
		service = cls(interface)
		try:
			is_confirmed = service.submit(request, service.get_metal_request(request))
		except MetalClientError as error:
			service.raise_metal_error(error)

		return {"name": cast(str, interface.name), "is_draft": not is_confirmed}

	@staticmethod
	def insert_draft(server: MetalServer, request: MetalRecordCreateRequest) -> VirtualInterface:
		interface = frappe.get_doc(
			{
				"doctype": "Virtual Interface",
				"is_draft": 1,
				"tenant_id": server.managed_by_tenant_id,
				"subnet_id": request.subnet_id,
				"server": server.name,
				"is_privileged": request.is_privileged,
				"is_termination_protected": request.is_termination_protected,
				"tags": [{"key": key, "value": value} for key, value in request.tags.items()],
			}
		)
		interface.flags.created_by_virtual_interface_api = True
		return interface.insert()

	def get_metal_request(self, request: MetalRecordCreateRequest) -> dict[str, Any]:
		"""Return the Metal create request. An interface has only a network."""
		return {"kind": "interface", "network": self.document.network.get_create_values(request)}
