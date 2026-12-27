from __future__ import annotations

from typing import TYPE_CHECKING, Any, cast

import frappe
from frappe import _

from atlas.atlas.core.exceptions import AtlasConflictError, AtlasUserError
from atlas.atlas.core.mesh_address import get_virtual_machine_mesh_address
from atlas.metal_server.core.public_ip_service import PublicIPService
from atlas.vm.core.models import (
	IPV4_INTERNET_DESTINATION,
	IPV6_INTERNET_DESTINATION,
	ROUTE_VIA_HOST,
	FirewallConfiguration,
	MetalRecordCreateRequest,
	Route,
	parse_routes,
)

if TYPE_CHECKING:
	from atlas.vm.core.metal_record_service import MetalRecordService


class VirtualNetwork:
	"""The network of one Virtual Machine or Virtual Interface. Metal owns the values."""

	def __init__(self, service: MetalRecordService) -> None:
		self.service = service
		self.document = service.document

	def update(self, changes: dict[str, Any]) -> dict[str, Any]:
		"""Validate and apply the network changes that a user or tenant sends."""
		self.document.validate_network_change()
		with self.service.change_lock("network"):
			changes = self._resolve_changes(changes)
			try:
				return self.write(changes)
			except ValueError as error:
				frappe.throw(_(str(error)), exc=AtlasUserError)
				raise AssertionError from error

	def write(self, changes: dict[str, Any]) -> dict[str, Any]:
		"""Send the complete network to Metal with these values changed. The caller holds the change lock."""
		current_network = self.service.require_information().desired.network
		firewall = {
			"enabled": current_network.firewall.enabled,
			"inbound": [rule.as_dict() for rule in current_network.firewall.inbound],
			"outbound": [rule.as_dict() for rule in current_network.firewall.outbound],
			"blocked_ports": list(current_network.firewall.blocked_ports),
		}
		if "firewall" in changes:
			firewall_change = changes["firewall"]
			if not isinstance(firewall_change, dict):
				raise ValueError("Firewall change must be an object.")
			firewall = {**firewall, **firewall_change}
			firewall = FirewallConfiguration.from_value(firewall).as_dict()
		request = {
			"public_ipv4": current_network.public_ipv4,
			"wireguard_mesh_ipv6": current_network.wireguard_mesh_ipv6,
			"routes": [route.as_dict() for route in current_network.routes],
			"is_network_gateway": current_network.is_network_gateway,
			"is_accessible_via_wireguard_gateway": current_network.is_accessible_via_wireguard_gateway,
			"public_ipv6": current_network.public_ipv6,
			"private_network_throughput_mibps": current_network.private_network_throughput_mibps,
			"public_network_throughput_mibps": current_network.public_network_throughput_mibps,
			**changes,
			"firewall": firewall,
		}
		information = self.service.perform_metal_operation(
			lambda metal_client: metal_client.set_virtual_machine_network(
				cast(str, self.document.name), request
			)
		)
		return information.as_dict()

	def get_create_values(self, request: MetalRecordCreateRequest) -> dict[str, Any]:
		"""Return the first network of a new record. A public IP attaches after Metal holds the record."""
		return {
			"public_ipv4": "",
			"wireguard_mesh_ipv6": get_virtual_machine_mesh_address(self.document),
			"is_network_gateway": bool(self.document.is_network_gateway),
			"private_network_throughput_mibps": request.private_network_throughput_mibps,
			"public_network_throughput_mibps": request.public_network_throughput_mibps,
			"routes": [route.as_dict() for route in request.routes],
			"firewall": request.firewall.as_dict(),
		}

	def set_gateway(self, is_gateway: bool) -> None:
		"""Let this record carry traffic for other VMs, or stop it."""
		document = self.document
		with self.service.change_lock("network"):
			document.is_network_gateway = is_gateway
			changes: dict[str, Any] = {"is_network_gateway": is_gateway}
			if is_gateway:
				self._validate_gateway()
				changes["routes"] = self.get_routes_with(Route(IPV6_INTERNET_DESTINATION, ROUTE_VIA_HOST))

			self.write(changes)
			document.save()

	def set_routes(self, value: Any) -> dict[str, Any]:
		"""Replace the complete route list. Metal owns the routes."""
		with self.service.change_lock("network"):
			return self.write({"routes": self._validate_routes(value)})

	def get_routes(self) -> list[Route]:
		"""Read current Metal routes so an edit cannot replace pending state."""
		return list(self.service.require_information().desired.network.routes)

	def get_routes_with(self, route: Route) -> list[dict[str, str]]:
		routes = [current for current in self.get_routes() if current.destination != route.destination]
		return [current.as_dict() for current in [*routes, route]]

	def get_routes_without(self, destination: str) -> list[dict[str, str]]:
		return [route.as_dict() for route in self.get_routes() if route.destination != destination]

	def get_route_editor_rows(self) -> list[dict[str, str]]:
		"""Add known gateway VM names for the route editor."""
		gateway_names = {
			get_virtual_machine_mesh_address(gateway): gateway.name
			for gateway in frappe.get_all(
				"Virtual Machine",
				filters={"is_network_gateway": 1},
				fields=["name", "tenant_id", "subnet_id"],
			)
		}
		return [
			route.as_dict() | {"gateway_virtual_machine": gateway_names.get(route.via, "")}
			for route in self.get_routes()
		]

	def _resolve_changes(self, changes: dict[str, Any]) -> dict[str, Any]:
		"""Translate the API names to Metal values, and validate the routes."""
		changes = {**changes}
		if "ipv4_internet_access" in changes:
			changes["routes"] = self._get_routes_for_ipv4_internet_access(
				bool(changes.pop("ipv4_internet_access"))
			)
		if "wireguard_gateway_access" in changes:
			is_enabled = bool(changes.pop("wireguard_gateway_access"))
			if is_enabled and self.document.is_network_gateway:
				frappe.throw(_("A network gateway cannot use WireGuard gateway access."), exc=AtlasUserError)
			changes["is_accessible_via_wireguard_gateway"] = is_enabled
		if "routes" in changes:
			changes["routes"] = self._validate_routes(changes["routes"])
		return changes

	def _get_routes_for_ipv4_internet_access(self, is_enabled: bool) -> list[dict[str, str]]:
		if is_enabled:
			return self.get_routes_with(Route(IPV4_INTERNET_DESTINATION, ROUTE_VIA_HOST))
		if PublicIPService().get_prefix(self.document, 4):
			frappe.throw(
				_("Detach the public IPv4 address before you turn off IPv4 internet access."),
				exc=AtlasConflictError,
			)
		return self.get_routes_without(IPV4_INTERNET_DESTINATION)

	def _validate_gateway(self) -> None:
		document = self.document
		document.validate_network_gateway()
		if document.is_accessible_via_wireguard_gateway:
			frappe.throw(
				_("Disable WireGuard gateway access before this {0} becomes a gateway.").format(
					document.doctype
				),
				exc=AtlasUserError,
			)
		if any(not route.is_via_host for route in self.get_routes()):
			frappe.throw(
				_("Remove the gateway routes of this {0} before it becomes a gateway.").format(
					document.doctype
				),
				exc=AtlasUserError,
			)

	def _validate_routes(self, value: Any) -> list[dict[str, str]]:
		"""Parse a route list. An attached public IPv6 address owns the IPv6 Internet route."""
		try:
			routes = parse_routes(value)
		except ValueError as error:
			frappe.throw(_(str(error)), exc=AtlasUserError)
			raise AssertionError from error

		if PublicIPService().get_prefix(self.document, 4) and _find_route(
			routes, IPV4_INTERNET_DESTINATION
		) != Route(IPV4_INTERNET_DESTINATION, ROUTE_VIA_HOST):
			frappe.throw(
				_("Detach the public IPv4 address before you remove its IPv4 route via host."),
				exc=AtlasUserError,
			)
		if self.document.is_network_gateway and any(not route.is_via_host for route in routes):
			frappe.throw(
				_("A network gateway reaches other destinations only through its host."),
				exc=AtlasUserError,
			)
		if PublicIPService().get_prefix(self.document, 6) and _find_route(
			routes, IPV6_INTERNET_DESTINATION
		) != _find_route(self.get_routes(), IPV6_INTERNET_DESTINATION):
			frappe.throw(
				_("Detach the public IPv6 address before you change the {0} route.").format(
					IPV6_INTERNET_DESTINATION
				),
				exc=AtlasUserError,
			)
		return [route.as_dict() for route in routes]


def _find_route(routes: list[Route] | tuple[Route, ...], destination: str) -> Route | None:
	return next((route for route in routes if route.destination == destination), None)
