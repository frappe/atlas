from __future__ import annotations

from typing import TYPE_CHECKING, Any, cast

import frappe
from frappe import _

from atlas.atlas.core.exceptions import AtlasConflictError
from atlas.atlas.core.mesh_address import get_virtual_machine_mesh_address
from atlas.vm.core.metal_client import MetalClientError
from atlas.vm.core.models import DEFAULT_ROUTES, FirewallConfiguration
from atlas.vm.core.network_owner_service import NetworkOwnerService

if TYPE_CHECKING:
	from atlas.vm.doctype.virtual_interface.virtual_interface import VirtualInterface


class VirtualInterfaceService(NetworkOwnerService):
	"""Own Atlas orchestration for one Virtual Interface. Metal stores it as a VM record of kind interface."""

	allocation_field = "virtual_interface"

	@classmethod
	def create(
		cls,
		tenant_id: int,
		server: str,
		is_privileged: bool,
		is_termination_protected: bool,
		tags: dict[str, str] | None = None,
	) -> dict[str, str | bool]:
		"""Commit a draft before the Metal request, the same as for a Virtual Machine."""
		# The server row lock orders this create against a drain submit for the same server.
		host = frappe.db.get_value(
			"Metal Server", server, ["status", "is_in_maintenance"], as_dict=True, for_update=True
		)
		if not host:
			raise frappe.DoesNotExistError(_("Metal Server {0} does not exist.").format(server))
		if host.status != "Running" or host.is_in_maintenance:
			frappe.throw(
				_("Metal Server {0} must be running and not in maintenance.").format(server),
				exc=AtlasConflictError,
			)

		interface = frappe.get_doc(
			{
				"doctype": "Virtual Interface",
				"is_draft": 1,
				"desired_state": "running",
				"tenant_id": tenant_id,
				"server": server,
				"is_privileged": is_privileged,
				"is_termination_protected": is_termination_protected,
				"tags": [{"key": key, "value": value} for key, value in (tags or {}).items()],
			}
		)
		interface.flags.created_by_virtual_interface_api = True
		interface.insert()
		frappe.db.commit()  # nosemgrep

		name = cast(str, interface.name)
		service = cls(interface)
		try:
			service.metal_client.put_virtual_machine(name, service.get_metal_request())
		except MetalClientError as error:
			if error.uncertain:
				return {"name": name, "is_draft": True}
			service.raise_metal_error(error)

		interface.is_draft = 0
		interface.save()
		return {"name": name, "is_draft": False}

	def terminate(self) -> None:
		"""Atlas owns the desired state of an interface. The host sync reports only the current state."""
		super().terminate()
		self.document.db_set("desired_state", "destroyed")

	def get_metal_request(self) -> dict[str, Any]:
		"""Return the Metal create request. An interface has only a network."""
		return {
			"kind": "interface",
			"network": {
				"public_ipv4": "",
				"wireguard_mesh_ipv6": get_virtual_machine_mesh_address(self.document),
				"is_network_gateway": False,
				"private_network_throughput_mibps": 0,
				"public_network_throughput_mibps": 0,
				"routes": [route.as_dict() for route in DEFAULT_ROUTES],
				"firewall": FirewallConfiguration().as_dict(),
			},
		}
