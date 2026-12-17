from __future__ import annotations

from collections.abc import Callable
from unittest.mock import Mock, patch
from uuid import uuid4

import frappe
from frappe.tests import IntegrationTestCase, UnitTestCase

from atlas.api.routes.hosts import (
	change_host_tags,
	get_host,
	grant_host_access,
	list_hosts,
	power_off_host,
	power_on_host,
	reboot_host,
	revoke_host_access,
)
from atlas.api.tests.test_support import OTHER_TENANT_ID, TENANT_ID, api_request, call_route
from atlas.atlas.core.server_providers.base import ProviderOperationError, ServerPowerAction
from atlas.metal_server.doctype.metal_server.metal_server import MetalServer

ROUTES = "atlas.api.routes.hosts"


class TestHostRoutes(UnitTestCase):
	def test_hosts_need_a_tenant(self) -> None:
		with api_request("GET", "/api/atlas/hosts"):
			status, body = call_route(list_hosts)

		self.assertEqual(status, 400, body)

	def test_hosts_list_the_hosts_with_their_tags(self) -> None:
		rows = [frappe._dict(name="server-2", title="osa-2", status="Running")]
		with (
			api_request("GET", "/api/atlas/hosts", tenant_id=0, send_tenant_header=True),
			patch(f"{ROUTES}.frappe.get_all", return_value=rows),
			patch(f"{ROUTES}.read_tags_for", return_value={"server-2": {"rack": "r1"}}),
		):
			status, body = call_route(list_hosts)

		self.assertEqual(status, 200)
		self.assertEqual(
			body["items"], [{"id": "server-2", "title": "osa-2", "status": "running", "tags": {"rack": "r1"}}]
		)

	def test_grant_and_revoke_reach_host_access(self) -> None:
		with (
			api_request(
				"POST",
				"/api/atlas/hosts/server-2/access/grant",
				tenant_id=0,
				send_tenant_header=True,
				json={"email": "Alice@frappe.io", "expires_at": "2026-10-02T14:00:00Z"},
			),
			patch(f"{ROUTES}.HostAccess") as host_access,
		):
			host_access.return_value.grant.return_value = "alice@frappe.io"
			status, body = call_route(grant_host_access, host_id="server-2")

		self.assertEqual(status, 200)
		self.assertEqual(body["email"], "alice@frappe.io")
		host_access.assert_called_once_with("server-2")
		host_access.return_value.grant.assert_called_once()

		with (
			api_request(
				"POST",
				"/api/atlas/hosts/all/access/revoke",
				tenant_id=0,
				send_tenant_header=True,
				json={"email": "alice@frappe.io"},
			),
			patch(f"{ROUTES}.HostAccess") as host_access,
		):
			status, _ = call_route(revoke_host_access, host_id="all")

		self.assertEqual(status, 204)
		host_access.return_value.revoke.assert_called_once_with("alice@frappe.io")

	def test_another_tenant_cannot_grant(self) -> None:
		with (
			api_request(
				"POST",
				"/api/atlas/hosts/all/access/grant",
				tenant_id=TENANT_ID,
				send_tenant_header=True,
				json={"email": "alice@frappe.io", "expires_at": "2026-10-02T14:00:00Z"},
			),
			patch(f"{ROUTES}.HostAccess") as host_access,
		):
			status, _ = call_route(grant_host_access, host_id="all")

		self.assertEqual(status, 403)
		host_access.assert_not_called()


class TestManagedHostRoutes(IntegrationTestCase):
	def setUp(self) -> None:
		self.addCleanup(frappe.db.rollback)
		self.provider = Mock()
		self.provider.read_bmc_power_state.return_value = "On"
		settings = Mock(server_provider_controller=self.provider)
		self.enterContext(patch.object(MetalServer, "settings", settings))
		self.enterContext(patch.object(MetalServer, "_validate_title"))
		self.enterContext(
			patch("atlas.metal_server.doctype.metal_server.metal_server.is_job_enqueued", return_value=False)
		)

		self.size = f"test-{frappe.generate_hash(length=8)}"
		frappe.get_doc(
			doctype="Metal Server Size", name=self.size, cpu_count=64, memory_mib=524288, disk_gib=3500
		).db_insert()
		frappe.get_doc(doctype="Metal Server Image", name=self.size).db_insert()
		self.managed = self.insert_host(is_externally_managed=1, managed_by_tenant_id=TENANT_ID)
		self.normal = self.insert_host()
		self.deleted = self.insert_host(
			is_externally_managed=1, managed_by_tenant_id=TENANT_ID, status="Deleted"
		)

	def insert_host(self, **values: object) -> str:
		name = str(uuid4())
		server = frappe.get_doc(
			doctype="Metal Server",
			name=name,
			title=f"metal-test-{name[:8]}",
			is_provisioning_completed=1,
			is_cpu_template_disabled=1,
			architecture="amd64",
			server_size=self.size,
			server_image=self.size,
			provider_server_id=f"provider-{name}",
			wireguard_ip_address="fdab::7",
			tags=[{"key": "rack", "value": "r1"}, {"key": "old-label", "value": "x"}],
			**{"status": "Running", **values},
		)
		server.db_insert()
		for tag in server.tags:
			tag.db_insert()
		return name

	def call(self, handler: Callable, host_id: str | None = None, tenant_id: int = TENANT_ID, **options):
		arguments = {"host_id": host_id} if host_id else {}
		# A tenant user has no Desk role, so a role check in the shared code must fail here.
		with self.set_user("Guest"), api_request("POST", "/", tenant_id=tenant_id, **options):
			return call_route(handler, **arguments)

	def test_a_host_of_another_tenant_or_a_normal_host_is_absent(self) -> None:
		routes = (
			(get_host, {}),
			(change_host_tags, {"json": {"role": "postgres"}}),
			(power_on_host, {}),
			(power_off_host, {}),
			(reboot_host, {}),
		)
		for handler, options in routes:
			for host_id, tenant_id in (
				(self.managed, OTHER_TENANT_ID),
				(self.managed, 0),
				(self.normal, 0),
				(self.normal, TENANT_ID),
				(self.deleted, TENANT_ID),
				("missing", TENANT_ID),
			):
				with self.subTest(route=handler.__name__, host_id=host_id, tenant_id=tenant_id):
					status, body = self.call(handler, host_id, tenant_id, **options)
					self.assertEqual(status, 404, body)

		self.provider.set_power_state.assert_not_called()

	def test_a_tenant_lists_only_the_hosts_that_it_manages(self) -> None:
		for query in ({}, {"tag": "rack:r1"}):
			with self.subTest(query=query):
				ids = lambda tenant_id: {  # noqa: E731
					host["id"]
					for host in self.call(
						list_hosts, tenant_id=tenant_id, query_string={"limit": 100, **query}
					)[1]["items"]
				}
				self.assertEqual(ids(TENANT_ID), {self.managed})
				self.assertEqual(ids(OTHER_TENANT_ID), set())
				self.assertLessEqual({self.managed, self.normal}, ids(0))

	def test_the_detail_names_the_size_and_never_the_bmc(self) -> None:
		frappe.db.set_value("Metal Server", self.managed, "bmc_url", "https://bmc.example/redfish")

		status, body = self.call(get_host, self.managed)

		self.assertEqual(status, 200, body)
		self.assertEqual(body["power_state"], "On")
		self.assertEqual(body["size"], {"cpu_count": 64, "memory_mib": 524288, "disk_gib": 3500})
		self.assertNotIn("bmc", str(body))

	def test_a_power_action_reaches_the_provider_and_leaves_a_comment(self) -> None:
		cases = (
			(power_off_host, {}, ServerPowerAction.STOP, "Stopped"),
			(power_on_host, {}, ServerPowerAction.START, "Running"),
			(reboot_host, {}, ServerPowerAction.REBOOT, "Running"),
			(reboot_host, {"json": {"force": True}}, ServerPowerAction.FORCE_REBOOT, "Running"),
			(power_off_host, {"json": {"force": True}}, ServerPowerAction.FORCE_STOP, "Stopped"),
		)
		for handler, options, action, expected_status in cases:
			with self.subTest(action=action):
				status, body = self.call(handler, self.managed, **options)

				self.assertEqual(status, 202, body)
				self.provider.set_power_state.assert_called_with(f"provider-{self.managed}", action)
				self.assertEqual(frappe.db.get_value("Metal Server", self.managed, "status"), expected_status)
				comment = frappe.get_last_doc("Comment", {"reference_name": self.managed})
				self.assertIn(f"Tenant {TENANT_ID}", comment.content)

	def test_tenant_zero_controls_a_host_that_it_manages(self) -> None:
		host_id = self.insert_host(is_externally_managed=1, managed_by_tenant_id=0)

		self.assertEqual(self.call(reboot_host, host_id, 0)[0], 202)

	def test_a_provider_error_stays_out_of_the_response(self) -> None:
		self.provider.set_power_state.side_effect = ProviderOperationError("https://bmc.example refused")

		with patch(f"{ROUTES}.frappe.log_error") as log_error:
			status, body = self.call(power_off_host, self.managed)

		self.assertEqual((status, body["error"]["code"]), (503, "power_action_failed"))
		self.assertNotIn("bmc.example", str(body))
		self.assertEqual(frappe.db.get_value("Metal Server", self.managed, "status"), "Running")
		log_error.assert_called_once()

	def test_a_host_in_setup_refuses_power_actions(self) -> None:
		with patch("atlas.metal_server.doctype.metal_server.metal_server.is_job_enqueued", return_value=True):
			status, body = self.call(reboot_host, self.managed)

		self.assertEqual(status, 409, body)

	def test_a_tag_change_keeps_the_tags_that_it_does_not_name(self) -> None:
		status, body = self.call(change_host_tags, self.managed, json={"role": "postgres", "old-label": None})

		self.assertEqual(status, 200, body)
		self.assertEqual(body["tags"], {"rack": "r1", "role": "postgres"})
		self.assertEqual(self.call(get_host, self.managed)[1]["tags"], {"rack": "r1", "role": "postgres"})

	def test_a_tag_change_keeps_the_tag_limits(self) -> None:
		too_many = {f"key-{number}": "x" for number in range(31)}
		for changes in ({}, {" ": "x"}, {"key": "x" * 1001}, too_many):
			with self.subTest(changes=len(changes)):
				self.assertEqual(self.call(change_host_tags, self.managed, json=changes)[0], 400)
