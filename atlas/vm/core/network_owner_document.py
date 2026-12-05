from __future__ import annotations

import json
from typing import TYPE_CHECKING, Any

import frappe
from frappe import _, request_cache

from atlas.atlas.core.exceptions import AtlasConflictError, AtlasUserError
from atlas.atlas.core.parsing import strict_bool
from atlas.vm.core.models import IPV6_INTERNET_DESTINATION, ROUTE_VIA_HOST, Route

if TYPE_CHECKING:
	from atlas.vm.core.metal_models import MetalVirtualMachine
	from atlas.vm.core.network_owner_service import NetworkOwnerService

# Atlas WG Mesh reserves tenant 0 for the privileged tenant.
PRIVILEGED_TENANT_ID = 0
# Metal stores both as VM records, so each has a mesh address, a network and a lifecycle.
NETWORK_OWNER_DOCTYPES = ("Virtual Machine", "Virtual Interface")


class NetworkOwnerDocument:
	"""Network fields and actions shared by the Virtual Machine and Virtual Interface forms.

	Metal stores both as VM records, so every value reads through to the same record.
	"""

	@property
	def network_service(self) -> NetworkOwnerService:
		raise NotImplementedError

	@request_cache
	def get_metal_vm_info(self) -> MetalVirtualMachine | None:
		"""Return the Metal record, cached for one request.

		A record with no Server holds no Metal state. Frappe reads every virtual
		field to build the new document template, so this runs before placement.
		"""
		if not self.server:
			return None
		return self.network_service.get_information()

	def validate_network_flags(self) -> None:
		"""A privileged record must use tenant 0. Tenant 0 alone is not privileged.

		This runs on every save, because the flag is removable. Removing it drops
		the address from the next whitelist and ends cross-tenant traffic.
		"""
		if self.is_privileged and self.tenant_id != PRIVILEGED_TENANT_ID:
			frappe.throw(
				_("A privileged {0} must use tenant {1}.").format(self.doctype, PRIVILEGED_TENANT_ID)
			)

		if self.is_network_gateway:
			self.validate_network_gateway()

	def validate_network_gateway(self) -> None:
		"""A gateway carries traffic for other tenants, so it must be privileged."""
		if not self.is_privileged:
			frappe.throw(_("A network gateway needs the privileged flag."), exc=AtlasUserError)

	def ensure_not_migrating(self) -> None:
		"""Reject a change while a migration owns this record. Only a Virtual Machine migrates."""

	def ensure_not_in_rescue_mode(self) -> None:
		"""Reject a change that Metal refuses in rescue mode. Only a Virtual Machine has rescue mode."""

	@property
	def current_state(self) -> str:
		"""Return the state a user sees. A draft is pending, an absent record is unknown."""
		if self.is_draft:
			return "pending"

		if self.is_terminating:
			return "terminating"

		information = self.get_metal_vm_info()
		return information.observed.state if information else "unknown"

	@property
	def error(self) -> str | None:
		"""Return the last reconciliation failure message, when there is one."""
		information = self.get_metal_vm_info()
		return information.observed.error.message if information and information.observed.error else None

	@property
	def wireguard_mesh_ipv6(self) -> str | None:
		"""Return the Atlas WG Mesh address."""
		information = self.get_metal_vm_info()
		return information.desired.network.wireguard_mesh_ipv6 if information else None

	@property
	def public_ipv4(self) -> str | None:
		"""Return the public IPv4 address assigned in Atlas."""
		return self.network_service.get_public_ipv4()

	@property
	def public_ipv6(self) -> str:
		"""Return the IPv6 block assigned in Atlas."""
		return self.network_service.get_public_ipv6()

	@property
	def routed_ipv6(self) -> str:
		"""Return the routed public address, or an empty string."""
		return self.network_service.get_routed_ipv6()

	@property
	def routes(self) -> str:
		"""Return the routes that Metal holds."""
		information = self.get_metal_vm_info()
		routes = information.desired.network.routes if information else ()
		return json.dumps([route.as_dict() for route in routes], indent=2)

	@property
	def is_accessible_via_wireguard_gateway(self) -> bool:
		information = self.get_metal_vm_info()
		return bool(information and information.desired.network.is_accessible_via_wireguard_gateway)

	@property
	def private_network_throughput_mibps(self) -> int:
		"""Return the private network limit. Zero applies no limit."""
		information = self.get_metal_vm_info()
		return information.desired.network.private_network_throughput_mibps if information else 0

	@property
	def public_network_throughput_mibps(self) -> int:
		"""Return the public network limit. Zero applies no limit."""
		information = self.get_metal_vm_info()
		return information.desired.network.public_network_throughput_mibps if information else 0

	@property
	def firewall_summary(self) -> str:
		"""Return the desired firewall that Metal holds."""
		information = self.get_metal_vm_info()
		if not information:
			return json.dumps({"enabled": False, "inbound": [], "outbound": []}, indent=2)
		return json.dumps(information.desired.network.firewall.as_dict(), indent=2)

	@frappe.whitelist(methods=["POST"])
	def set_privileged(self, is_privileged: bool | int | str) -> None:
		"""Set or clear the privileged flag. Only tenant 0 may hold it."""
		self.check_permission("write")
		if self.tenant_id != PRIVILEGED_TENANT_ID:
			frappe.throw(_("Only tenant {0} can hold the privileged flag.").format(PRIVILEGED_TENANT_ID))
		if self.is_draft or self.is_terminating:
			frappe.throw(_("{0} {1} is not ready for this change.").format(self.doctype, self.name))
		self.ensure_not_migrating()

		self.is_privileged = strict_bool(is_privileged, "is_privileged")
		self.save()

	@frappe.whitelist(methods=["POST"])
	def set_routes(self, routes: list[dict[str, str]] | str | None = None) -> None:
		"""Replace the host or gateway address that carries each destination range."""
		self.check_permission("write")
		self.ensure_not_migrating()
		self.validate_network_change()
		self.network_service.set_routes(frappe.parse_json(routes) or [])

	@frappe.whitelist(methods=["GET"])
	def read_routes(self) -> list[dict[str, str]]:
		"""Return the routes with optional gateway VM names for the editor."""
		self.check_permission("read")
		return self.network_service.get_route_editor_rows()

	@frappe.whitelist(methods=["POST"])
	def set_network_gateway(self, is_network_gateway: bool | int | str) -> None:
		"""Let this record carry traffic for other VMs, or stop it."""
		self.check_permission("write")
		self.ensure_not_migrating()
		self.validate_network_change()
		service = self.network_service
		with service.change_lock("network"):
			self.is_network_gateway = strict_bool(is_network_gateway, "is_network_gateway")
			changes: dict[str, Any] = {"is_network_gateway": bool(self.is_network_gateway)}
			if self.is_network_gateway:
				self.validate_network_gateway()
				if self.is_accessible_via_wireguard_gateway:
					frappe.throw(
						_("Disable WireGuard gateway access before this {0} becomes a gateway.").format(
							self.doctype
						),
						exc=AtlasUserError,
					)
				if service.has_gateway_routes():
					frappe.throw(
						_("Remove the gateway routes of this {0} before it becomes a gateway.").format(
							self.doctype
						),
						exc=AtlasUserError,
					)
				changes["routes"] = service.get_routes_with(Route(IPV6_INTERNET_DESTINATION, ROUTE_VIA_HOST))
			service.update_network(changes)
			self.save()

	@frappe.whitelist(methods=["POST"])
	def set_wireguard_gateway_access(self, is_enabled: bool | int | str) -> None:
		"""Let customer devices on this tenant's WireGuard gateways reach this record, or stop it."""
		self.update_network({"wireguard_gateway_access": strict_bool(is_enabled, "is_enabled")})

	@frappe.whitelist(methods=["POST"])
	def terminate(self) -> None:
		"""Ask Metal to remove this record and release its IP addresses."""
		self.check_permission("write")
		self.ensure_not_termination_protected()
		self.ensure_not_migrating()
		self.network_service.terminate()

	@frappe.whitelist(methods=["POST"])
	def set_termination_protection(self, is_protected: bool | int | str) -> None:
		"""Set or clear termination protection."""
		self.check_permission("write")
		if self.is_terminating:
			frappe.throw(_("{0} {1} is terminating.").format(self.doctype, self.name), exc=AtlasUserError)

		self.is_termination_protected = strict_bool(is_protected, "is_protected")
		self.save()

	def ensure_not_termination_protected(self) -> None:
		"""Reject removal while termination protection holds this record."""
		if self.is_termination_protected:
			frappe.throw(
				_("{0} {1} is termination protected.").format(self.doctype, self.name),
				exc=AtlasConflictError,
			)

	@frappe.whitelist(methods=["POST"])
	def attach_public_ip(self, version: int, allocation: str) -> None:
		"""Store one public IP attachment intent."""
		self.check_permission("write")
		self.ensure_not_in_rescue_mode()
		from atlas.metal_server.core.public_ip_service import PublicIPService

		PublicIPService().attach(self, int(version), allocation)

	@frappe.whitelist(methods=["POST"])
	def detach_public_ip(self, version: int) -> None:
		"""Store one public IP detach intent."""
		self.check_permission("write")
		self.ensure_not_in_rescue_mode()
		from atlas.metal_server.core.public_ip_service import PublicIPService

		PublicIPService().detach(self, int(version))

	@frappe.whitelist(methods=["POST"])
	def update_network_throughput(
		self, private_network_throughput_mibps: int, public_network_throughput_mibps: int
	) -> dict[str, Any]:
		"""Change the throughput limits in MiB/s without a restart. A value of 0 removes the limit."""
		return self.update_network(
			{
				"private_network_throughput_mibps": self.parse_limit(
					private_network_throughput_mibps, _("Network throughput")
				),
				"public_network_throughput_mibps": self.parse_limit(
					public_network_throughput_mibps, _("Network throughput")
				),
			}
		)

	@frappe.whitelist(methods=["POST"])
	def update_firewall(self, firewall: dict[str, Any]) -> dict[str, Any]:
		"""Change the firewall without a restart."""
		return self.update_network({"firewall": firewall})

	def parse_limit(self, value: object, label: str) -> int:
		"""Return one rate limit. A malformed value is an error, not 0."""
		try:
			limit = int(str(value).strip())
		except TypeError, ValueError:
			frappe.throw(_("{0} must be a whole number.").format(label), exc=AtlasUserError)
			raise AssertionError from None
		if limit < 0:
			frappe.throw(_("{0} must not be negative.").format(label), exc=AtlasUserError)
		return limit

	def validate_network_change(self) -> None:
		"""Reject a network change while the request is not ready."""
		if self.is_draft:
			frappe.throw(
				_("Wait for {0} creation before a network change.").format(self.doctype), exc=AtlasUserError
			)
		if self.is_terminating:
			frappe.throw(_("{0} {1} is terminating.").format(self.doctype, self.name), exc=AtlasUserError)

	def update_network(self, changes: dict[str, Any]) -> dict[str, Any]:
		"""Apply selected network changes."""
		self.check_permission("write")
		self.ensure_not_migrating()
		return self.network_service.apply_network_changes(changes)
