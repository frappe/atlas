from __future__ import annotations

from uuid import uuid7

import frappe
from frappe.tests import IntegrationTestCase

from atlas.api.routes.public_ips import list_public_ips
from atlas.api.routes.virtual_interfaces import (
	create_virtual_interface,
	delete_virtual_interface,
	list_virtual_interfaces,
)
from atlas.api.tests.test_support import TENANT_ID, api_request, call_route
from atlas.operations.doctype.metal_server_drain.test_metal_server_drain import insert_server

PATH = "/api/atlas/virtual-interfaces"


def insert_interface(**values) -> str:
	interface = frappe.new_doc("Virtual Interface")
	interface.update({"name": frappe.generate_hash(length=10), "server": insert_server(), **values})
	interface.db_insert()
	return interface.name


class TestVirtualInterfaceRoutes(IntegrationTestCase):
	def setUp(self) -> None:
		self.addCleanup(frappe.db.rollback)

	def test_only_tenant_zero_can_use_virtual_interfaces(self) -> None:
		with api_request("GET", PATH, tenant_id=TENANT_ID, send_tenant_header=True):
			status, body = call_route(list_virtual_interfaces)

		self.assertEqual(status, 403, body)

	def test_create_on_a_host_in_maintenance_is_a_conflict(self) -> None:
		server = insert_server()
		frappe.db.set_value("Metal Server", server, {"status": "Running", "is_in_maintenance": 1})

		with api_request("POST", PATH, tenant_id=0, send_tenant_header=True, json={"host_id": server}):
			status, body = call_route(create_virtual_interface)

		self.assertEqual(status, 409, body)
		self.assertFalse(frappe.db.exists("Virtual Interface", {"server": server}))

	def test_delete_of_a_protected_interface_is_a_conflict(self) -> None:
		interface = insert_interface(tenant_id=0, is_termination_protected=1)

		with api_request("DELETE", f"{PATH}/{interface}", tenant_id=0, send_tenant_header=True):
			status, body = call_route(delete_virtual_interface, interface)

		self.assertEqual(status, 409, body)
		self.assertFalse(frappe.db.get_value("Virtual Interface", interface, "is_terminating"))

	def test_the_list_shows_the_synced_state_of_tenant_zero_only(self) -> None:
		running = insert_interface(tenant_id=0, desired_state="running", current_state="running")
		draft = insert_interface(tenant_id=0, is_draft=1, desired_state="running")
		other_tenant = insert_interface(tenant_id=TENANT_ID, current_state="running")

		with api_request("GET", PATH, tenant_id=0, send_tenant_header=True, query_string={"limit": 100}):
			status, body = call_route(list_virtual_interfaces)

		self.assertEqual(status, 200, body)
		states = {
			interface["id"]: (interface["desired_state"], interface["current_state"])
			for interface in body["items"]
		}
		self.assertEqual(states[running], ("running", "running"))
		self.assertEqual(states[draft], ("running", "pending"))
		self.assertNotIn(other_tenant, states)

	def test_the_public_ip_list_names_the_attached_interface(self) -> None:
		interface = insert_interface(tenant_id=0, desired_state="running")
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
