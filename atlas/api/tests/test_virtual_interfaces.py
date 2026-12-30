from __future__ import annotations

import ipaddress
from unittest.mock import Mock, patch
from uuid import uuid7

import frappe
from frappe.tests import IntegrationTestCase

from atlas.api.routes.public_ips import list_public_ips
from atlas.api.routes.virtual_interfaces import (
	create_virtual_interface,
	delete_virtual_interface,
	get_virtual_interface,
	list_virtual_interfaces,
)
from atlas.api.tests.test_support import OTHER_TENANT_ID, TENANT_ID, api_request, call_route
from atlas.metal_server.core.public_ip_service import PublicIPService
from atlas.metal_server.doctype.public_ip_allocation.public_ip_allocation import PublicIPAllocation
from atlas.metal_server.doctype.public_ip_allocation.test_public_ip_allocation import insert_pool
from atlas.operations.doctype.metal_server_drain.test_metal_server_drain import insert_server
from atlas.vm.core.virtual_interface_service import VirtualInterfaceService

PATH = "/api/atlas/virtual-interfaces"


def insert_interface(**values) -> str:
	interface = frappe.new_doc("Virtual Interface")
	interface.update({"name": frappe.generate_hash(length=10), "server": insert_server(), **values})
	interface.db_insert()
	return interface.name


class TestVirtualInterfaceRoutes(IntegrationTestCase):
	def setUp(self) -> None:
		self.addCleanup(frappe.db.rollback)

	def insert_host(self, **values) -> str:
		host = insert_server()
		frappe.db.set_value(
			"Metal Server", host, {"status": "Running", "is_provisioning_completed": 1, **values}
		)
		return host

	def create_on(self, host: str, tenant_id: int, **values) -> tuple[int, dict]:
		self.metal_client = Mock()
		payload = {"host_id": host, **values}
		with (
			api_request("POST", PATH, tenant_id=tenant_id, send_tenant_header=True, json=payload),
			patch.object(VirtualInterfaceService, "metal_client", self.metal_client),
			patch.object(PublicIPAllocation, "queue_reconcile"),
			patch("frappe.db.commit"),
		):
			return call_route(create_virtual_interface)

	def test_the_subnet_is_in_the_mesh_address_and_cannot_change(self) -> None:
		host = self.insert_host(is_externally_managed=1, managed_by_tenant_id=TENANT_ID)

		status, body = self.create_on(host, TENANT_ID, subnet_id=5)

		self.assertEqual((status, body["subnet_id"]), (202, 5), body)
		network = self.metal_client.put_virtual_machine.call_args.args[1]["network"]
		address = int(ipaddress.IPv6Address(network["wireguard_mesh_ipv6"]))
		self.assertEqual((address >> 48) & 0xFFFF, 5)
		interface = frappe.get_doc("Virtual Interface", body["id"])
		interface.subnet_id = 6
		with self.assertRaises(frappe.CannotChangeConstantError):
			interface.save()

	def test_a_subnet_above_1023_is_refused(self) -> None:
		host = self.insert_host(is_externally_managed=1, managed_by_tenant_id=TENANT_ID)

		status, _ = self.create_on(host, TENANT_ID, subnet_id=1024)

		self.assertEqual(status, 400)

	def test_a_tenant_creates_an_interface_on_its_own_host(self) -> None:
		host = self.insert_host(is_externally_managed=1, managed_by_tenant_id=TENANT_ID)

		status, body = self.create_on(host, TENANT_ID)

		self.assertEqual(status, 202, body)
		self.assertEqual((body["tenant_id"], body["host_id"]), (TENANT_ID, host))
		self.assertEqual(body["network_namespace_path"], f"/run/netns/{body['id']}")

	def test_create_sends_the_network_and_claims_the_public_ip(self) -> None:
		host = self.insert_host(is_externally_managed=1, managed_by_tenant_id=TENANT_ID)
		insert_pool("198.19.60.0/30", 32)
		reserved = PublicIPService().reserve(TENANT_ID, 4)
		rule = {"protocol": "tcp", "ports": "5432", "cidrs": ["fdaa:1::/64"]}

		status, body = self.create_on(
			host,
			TENANT_ID,
			public_ipv4=reserved.name,
			private_network_throughput_mibps=100,
			firewall={"enabled": True, "inbound": [rule], "blocked_ports": ["25"]},
		)

		self.assertEqual(status, 202, body)
		self.assertEqual(body["public_ipv4"]["id"], reserved.name)
		reserved.reload()
		self.assertEqual((reserved.status, reserved.virtual_interface), ("Attaching", body["id"]))

		request = self.metal_client.put_virtual_machine.call_args.args[1]
		self.assertEqual(request["kind"], "interface")
		self.assertEqual(request["network"]["firewall"]["inbound"][0]["ports"], "5432")
		self.assertEqual(request["network"]["firewall"]["blocked_ports"], ["25"])
		self.assertEqual(request["network"]["private_network_throughput_mibps"], 100)
		self.assertEqual(request["network"]["routes"], [{"destination": "0.0.0.0/0", "via": "host"}])

	def test_an_ipv6_block_is_refused(self) -> None:
		host = self.insert_host(is_externally_managed=1, managed_by_tenant_id=TENANT_ID)
		frappe.db.set_single_value("Atlas Settings", "use_ipv6_router_for_auto_assignment", 0)
		frappe.db.set_value("Public IP Pool", {"version": "6"}, "enabled", 0)
		insert_pool("2001:db8:60::/64", 80)
		reserved = PublicIPService().reserve(TENANT_ID, 6)

		for selector, code in ((reserved.name, "unsupported_ipv6_block"), ("auto", "public_ip_pool_empty")):
			with self.subTest(selector):
				_status, body = self.create_on(host, TENANT_ID, public_ipv6=selector)
				self.assertEqual(body.get("error", {}).get("code"), code)

		insert_pool("2001:db8:61::/120", 128)
		status, body = self.create_on(host, TENANT_ID, public_ipv6="auto")
		self.assertEqual(status, 202, body)

	def test_create_can_turn_off_ipv4_internet_access(self) -> None:
		host = self.insert_host(is_externally_managed=1, managed_by_tenant_id=TENANT_ID)

		status, body = self.create_on(host, TENANT_ID, ipv4_internet_access=False)

		self.assertEqual(status, 202, body)
		self.assertEqual(self.metal_client.put_virtual_machine.call_args.args[1]["network"]["routes"], [])

	def test_every_other_host_is_absent(self) -> None:
		normal = self.insert_host(managed_by_tenant_id=TENANT_ID)
		of_another_tenant = self.insert_host(is_externally_managed=1, managed_by_tenant_id=OTHER_TENANT_ID)

		for host, tenant_id in (
			(normal, TENANT_ID),
			(normal, 0),
			(of_another_tenant, TENANT_ID),
			(of_another_tenant, 0),
		):
			with self.subTest(host=host, tenant_id=tenant_id):
				status, body = self.create_on(host, tenant_id)
				self.assertEqual(status, 404, body)
				self.assertFalse(frappe.db.exists("Virtual Interface", {"server": host}))

	def test_another_tenant_cannot_read_or_delete_an_interface(self) -> None:
		interface = insert_interface(tenant_id=TENANT_ID)

		for route in (get_virtual_interface, delete_virtual_interface):
			with api_request(
				"GET", f"{PATH}/{interface}", tenant_id=OTHER_TENANT_ID, send_tenant_header=True
			):
				status, body = call_route(route, interface)
			self.assertEqual(status, 404, body)

	def test_delete_of_a_protected_interface_is_a_conflict(self) -> None:
		interface = insert_interface(tenant_id=0, is_termination_protected=1)

		with api_request("DELETE", f"{PATH}/{interface}", tenant_id=0, send_tenant_header=True):
			status, body = call_route(delete_virtual_interface, interface)

		self.assertEqual(status, 409, body)
		self.assertFalse(frappe.db.get_value("Virtual Interface", interface, "is_terminating"))

	def test_the_list_shows_the_synced_state_of_one_tenant(self) -> None:
		running = insert_interface(tenant_id=0, current_state="running")
		draft = insert_interface(tenant_id=0, is_draft=1)
		other_tenant = insert_interface(tenant_id=TENANT_ID, current_state="running")

		with api_request("GET", PATH, tenant_id=0, send_tenant_header=True, query_string={"limit": 100}):
			status, body = call_route(list_virtual_interfaces)

		self.assertEqual(status, 200, body)
		states = {interface["id"]: interface["current_state"] for interface in body["items"]}
		self.assertEqual(states[running], "running")
		self.assertEqual(states[draft], "pending")
		self.assertNotIn(other_tenant, states)

	def test_the_public_ip_list_names_the_attached_interface(self) -> None:
		interface = insert_interface(tenant_id=0)
		allocation = frappe.new_doc("Public IP Allocation")
		allocation.update(
			{
				"name": str(uuid7()),
				"tenant_id": 0,
				"prefix": "203.0.113.77/32",
				"version": "4",
				"status": "Attached",
				"virtual_interface": interface,
			}
		)
		allocation.db_insert()

		with api_request("GET", "/api/atlas/public-ips", tenant_id=0, send_tenant_header=True):
			status, body = call_route(list_public_ips)

		self.assertEqual(status, 200, body)
		attached = {public_ip["id"]: public_ip for public_ip in body["items"]}[allocation.name]
		self.assertEqual(
			(attached["virtual_machine_id"], attached["virtual_interface_id"]), (None, interface)
		)
