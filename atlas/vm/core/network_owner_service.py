from __future__ import annotations

from collections.abc import Callable, Iterator
from contextlib import contextmanager
from typing import TYPE_CHECKING, Any, Never, cast

import frappe
from frappe import _
from frappe.utils.synchronization import LockTimeoutError, filelock

from atlas.atlas.core.exceptions import AtlasConflictError, AtlasUserError
from atlas.atlas.core.mesh_address import get_virtual_machine_mesh_address
from atlas.vm.core.metal_client import MetalClient, MetalClientError
from atlas.vm.core.metal_models import MetalVirtualMachine
from atlas.vm.core.models import (
	IPV4_INTERNET_DESTINATION,
	IPV6_INTERNET_DESTINATION,
	ROUTE_VIA_HOST,
	FirewallConfiguration,
	Route,
	parse_routes,
)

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


class NetworkOwnerService:
	"""Own the Metal network of one Virtual Machine or Virtual Interface. Metal stores both as VM records."""

	allocation_field: str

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
		self.release_public_addresses()
		for name in self.get_allocation_names():
			frappe.get_doc("Public IP Allocation", name).reconcile()

	def terminate(self) -> None:
		"""Request deletion in Metal, then release the public address intent."""
		try:
			self.metal_client.delete_virtual_machine(cast(str, self.document.name))
		except MetalClientError as error:
			if not error.is_not_found:
				self.raise_metal_error(error)

		self.document.db_set("is_terminating", 1)
		self.release_public_addresses()

	def update_network(self, changes: dict[str, Any]) -> dict[str, Any]:
		"""Replace the complete network after applying selected changes."""
		current_network = self.require_information().desired.network
		firewall = {
			"enabled": current_network.firewall.enabled,
			"inbound": [rule.as_dict() for rule in current_network.firewall.inbound],
			"outbound": [rule.as_dict() for rule in current_network.firewall.outbound],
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
		information = self.perform_metal_operation(
			lambda metal_client: metal_client.set_virtual_machine_network(
				cast(str, self.document.name), request
			)
		)
		return information.as_dict()

	def apply_network_changes(self, changes: dict[str, Any]) -> dict[str, Any]:
		"""Validate and apply selected network changes."""
		self.document.validate_network_change()
		with self.change_lock("network"):
			return self._apply_network_changes(changes)

	def _apply_network_changes(self, changes: dict[str, Any]) -> dict[str, Any]:
		if "ipv4_internet_access" in changes:
			changes = {**changes}
			changes["routes"] = self._routes_for_ipv4_internet_access(
				bool(changes.pop("ipv4_internet_access"))
			)
		if "wireguard_gateway_access" in changes:
			changes = {**changes}
			is_enabled = bool(changes.pop("wireguard_gateway_access"))
			if is_enabled and self.document.is_network_gateway:
				frappe.throw(_("A network gateway cannot use WireGuard gateway access."), exc=AtlasUserError)
			changes["is_accessible_via_wireguard_gateway"] = is_enabled
		if "routes" in changes:
			changes = {
				**changes,
				"routes": [route.as_dict() for route in self.validate_routes(changes["routes"])],
			}

		try:
			return self.update_network(changes)
		except ValueError as error:
			frappe.throw(_(str(error)), exc=AtlasUserError)
			raise AssertionError from error

	def _routes_for_ipv4_internet_access(self, enabled: bool) -> list[dict[str, str]]:
		if enabled:
			return self.get_routes_with(Route(IPV4_INTERNET_DESTINATION, ROUTE_VIA_HOST))
		if self.get_ipv4_address_name():
			frappe.throw(
				_("Detach the public IPv4 address before you turn off IPv4 internet access."),
				exc=AtlasConflictError,
			)
		return self.get_routes_without(IPV4_INTERNET_DESTINATION)

	@contextmanager
	def change_lock(self, kind: str) -> Iterator[None]:
		"""Serialize one kind of change, such as "network" or "compute", that reads and replaces a complete Metal value.

		A file lock, not a row lock, so no database lock waits on the Metal calls.
		"""
		try:
			with filelock(f"atlas:vm-{kind}:{self.document.name}", timeout=CHANGE_LOCK_TIMEOUT_SECONDS):
				yield
		except LockTimeoutError:
			frappe.throw(
				_("Another {0} change of {1} is in progress. Retry later.").format(kind, self.document.name),
				exc=AtlasConflictError,
			)

	def set_routes(self, value: Any) -> dict[str, Any]:
		"""Replace the complete route list. Metal owns the routes."""
		with self.change_lock("network"):
			return self.update_network({"routes": [route.as_dict() for route in self.validate_routes(value)]})

	def validate_routes(self, value: Any) -> tuple[Route, ...]:
		"""Parse a route list. An attached public IPv6 address owns the IPv6 Internet route."""
		try:
			routes = parse_routes(value)
		except ValueError as error:
			frappe.throw(_(str(error)), exc=AtlasUserError)
			raise AssertionError from error

		if self.get_ipv4_address_name() and _find_route(routes, IPV4_INTERNET_DESTINATION) != Route(
			IPV4_INTERNET_DESTINATION, ROUTE_VIA_HOST
		):
			frappe.throw(
				_("Detach the public IPv4 address before you remove its IPv4 route via host."),
				exc=AtlasUserError,
			)
		if self.document.is_network_gateway and any(not route.is_via_host for route in routes):
			frappe.throw(
				_("A network gateway reaches other destinations only through its host."),
				exc=AtlasUserError,
			)
		if self.get_public_ipv6() and _find_route(routes, IPV6_INTERNET_DESTINATION) != _find_route(
			self.get_routes(), IPV6_INTERNET_DESTINATION
		):
			frappe.throw(
				_("Detach the public IPv6 address before you change the {0} route.").format(
					IPV6_INTERNET_DESTINATION
				),
				exc=AtlasUserError,
			)
		return routes

	def get_routes(self) -> list[Route]:
		"""Read current Metal routes so an edit cannot replace pending state."""
		return list(self.require_information().desired.network.routes)

	def has_gateway_routes(self) -> bool:
		return any(not route.is_via_host for route in self.get_routes())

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
				"Virtual Machine", filters={"is_network_gateway": 1}, fields=["name", "tenant_id"]
			)
		}
		return [
			route.as_dict() | {"gateway_virtual_machine": gateway_names.get(route.via, "")}
			for route in self.get_routes()
		]

	def get_public_ipv4(self) -> str | None:
		"""Return the public IPv4 address that Atlas assigned."""
		prefix = frappe.db.get_value(
			"Public IP Allocation", {self.allocation_field: self.document.name, "version": "4"}, "prefix"
		)
		return prefix.partition("/")[0] if prefix else None

	def get_public_ipv6(self) -> str:
		"""Return the public IPv6 prefix that Atlas assigned."""
		return (
			frappe.db.get_value(
				"Public IP Allocation", {self.allocation_field: self.document.name, "version": "6"}, "prefix"
			)
			or ""
		)

	def get_routed_ipv6(self) -> str:
		"""Return the routed public address, or an empty string."""
		row = frappe.db.get_value(
			"Public IP Allocation",
			{self.allocation_field: self.document.name, "version": "6"},
			["prefix", "pool"],
			as_dict=True,
		)
		if not row or not frappe.db.get_value("Public IP Pool", row.pool, "gateway"):
			return ""
		return row.prefix.partition("/")[0]

	def release_public_addresses(self) -> None:
		"""Set a detach intent for every public allocation of a record that is going away."""
		for name in self.get_allocation_names():
			frappe.get_doc("Public IP Allocation", name).begin_detach()

	def get_allocation_names(self) -> list[str]:
		return frappe.get_all(
			"Public IP Allocation", filters={self.allocation_field: self.document.name}, pluck="name"
		)

	def get_ipv4_address_name(self) -> str | None:
		"""Return the public IPv4 allocation this record holds."""
		return frappe.db.get_value(
			"Public IP Allocation", {self.allocation_field: self.document.name, "version": "4"}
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


def _find_route(routes: list[Route] | tuple[Route, ...], destination: str) -> Route | None:
	return next((route for route in routes if route.destination == destination), None)
