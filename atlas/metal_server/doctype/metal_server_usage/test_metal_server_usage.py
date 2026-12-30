from datetime import datetime, timedelta
from types import SimpleNamespace
from unittest.mock import Mock, patch

import frappe
from frappe.tests import UnitTestCase

from atlas.metal_server.usage import (
	delete_old_usage_samples,
	enqueue_server_sync,
	enqueue_server_syncs,
	get_desired_images,
	get_privileged_vm_addresses,
	get_usage_values,
	get_wireguard_peers,
	is_unicast_network_enabled,
	sync_failure_key,
	sync_server,
)
from atlas.vm.core.metal_client import MetalClientError

CAPACITY = {
	"total_cpu_millicores": 8000,
	"available_cpu_millicores": 6000,
	"virtual_machine_count": 1,
	"total_memory_mib": 16384,
	"available_memory_mib": 8192,
	"total_storage_mib": 102400,
	"available_storage_mib": 51200,
}


class TestServerUsage(UnitTestCase):
	def setUp(self) -> None:
		frappe.cache.delete_value(sync_failure_key("server-1"))

	def test_sync_persists_changed_compatibility_only(self) -> None:
		report = {
			"architecture": "amd64",
			"cpu_profile": "custom:baseline",
			"cpu_vendor": "GenuineIntel",
			"cpu_model": "6/58",
			"cpu_features": "fpu sse",
			"snapshot_host": "build",
			"tsc_khz": 2_500_000,
			"tsc_scaling": True,
		}
		stored = frappe.as_json({**report, "default_cpu_template_error": "", "has_tpm": False})
		for compatibility, previous, changed in (
			(report, None, True),
			(report, stored, False),
			(None, stored, True),
			(None, None, False),
			(None, "", False),
			({}, stored, True),
		):
			with self.subTest(compatibility=compatibility, previous=previous):
				server = Mock(
					private_network_mac_address=None,
					host_compatibility_report=previous,
					tsc_scaling_supported=bool(previous),
				)
				server.name = "server-1"
				client = Mock()
				client.sync.return_value = {"capacity": CAPACITY, "host_compatibility": compatibility}
				with (
					patch("atlas.metal_server.usage.frappe.get_doc", return_value=server),
					patch("atlas.metal_server.usage.MetalClient", return_value=client),
					patch("atlas.metal_server.usage.get_desired_images", return_value=[]),
					patch("atlas.metal_server.usage.store_reported_states"),
					patch("atlas.metal_server.usage.frappe.db.set_value") as set_value,
					patch("atlas.metal_server.usage.frappe.log_error") as log_error,
				):
					sync_server("server-1", [], [], False)
				server.insert.assert_called_once()
				if changed:
					set_value.assert_called_once_with(
						"Metal Server",
						"server-1",
						{
							"host_compatibility_report": stored if compatibility == report else None,
							"tsc_scaling_supported": compatibility == report,
						},
						update_modified=False,
					)
				else:
					set_value.assert_not_called()
				if compatibility == {}:
					log_error.assert_called_once()

	def test_sync_disables_the_cpu_template_on_a_host_that_cannot_run_it(self) -> None:
		report = {
			"architecture": "amd64",
			"cpu_profile": "native",
			"cpu_vendor": "GenuineIntel",
			"cpu_model": "6/58",
			"cpu_features": "fpu sse",
			"snapshot_host": "build",
			"tsc_khz": 2_500_000,
			"tsc_scaling": False,
			"default_cpu_template_error": "host CPU does not support the built-in CPU template: missing avx2",
		}
		for is_disabled in (0, 1):
			with self.subTest(is_disabled=is_disabled):
				server = Mock(
					private_network_mac_address=None,
					host_compatibility_report=frappe.as_json({**report, "has_tpm": False}),
					tsc_scaling_supported=0,
					is_cpu_template_disabled=is_disabled,
				)
				server.name = "server-1"
				client = Mock()
				client.sync.return_value = {"capacity": CAPACITY, "host_compatibility": report}
				with (
					patch("atlas.metal_server.usage.frappe.get_doc", return_value=server),
					patch("atlas.metal_server.usage.MetalClient", return_value=client),
					patch("atlas.metal_server.usage.get_desired_images", return_value=[]),
					patch("atlas.metal_server.usage.store_reported_states"),
					patch("atlas.metal_server.usage.frappe.db.set_value") as set_value,
				):
					sync_server("server-1", [], [], False)

				if is_disabled:
					set_value.assert_not_called()
				else:
					set_value.assert_called_once_with(
						"Metal Server", "server-1", "is_cpu_template_disabled", 1, update_modified=False
					)

	def test_sync_logs_a_metal_connection_failure_once_until_it_recovers(self) -> None:
		server = Mock(
			private_network_mac_address=None, host_compatibility_report=None, tsc_scaling_supported=0
		)
		server.name = "server-1"
		client = Mock()
		failure = MetalClientError("connection refused")

		with (
			patch("atlas.metal_server.usage.frappe.get_doc", return_value=server),
			patch("atlas.metal_server.usage.MetalClient", return_value=client),
			patch("atlas.metal_server.usage.get_desired_images", return_value=[]),
			patch("atlas.metal_server.usage.store_reported_states"),
			patch("atlas.metal_server.usage.get_usage_values", return_value={}),
			patch("atlas.metal_server.usage.frappe.log_error") as log_error,
		):
			for result in (failure, failure, {"capacity": CAPACITY}, failure):
				client.sync.side_effect = result if isinstance(result, Exception) else None
				client.sync.return_value = result
				sync_server("server-1", [], [], False)

		# The repeated failure is logged once, and the failure after a recovery again.
		self.assertEqual(log_error.call_count, 2)
		self.assertEqual(log_error.call_args.args[1], "Metal synchronization failed for Server server-1")

	def test_sync_of_a_locked_host_queues_the_unlock_and_stores_no_sample(self) -> None:
		server = Mock()
		server.name = "server-1"
		client = Mock()
		client.sync.side_effect = MetalClientError("locked", status=503, code="disk_locked")

		with (
			patch("atlas.metal_server.usage.frappe.get_doc", return_value=server),
			patch("atlas.metal_server.usage.MetalClient", return_value=client),
			patch("atlas.metal_server.usage.get_desired_images", return_value=[]),
			patch("atlas.metal_server.usage.frappe.log_error") as log_error,
		):
			sync_server("server-1", [], [], False)

		server.enqueue_disk_unlock.assert_called_once_with()
		server.insert.assert_not_called()
		log_error.assert_not_called()

	def test_sync_logs_an_invalid_capacity_response(self) -> None:
		server = SimpleNamespace(is_externally_managed=0, name="server-1", storage_overcommit_factor=1.0)
		client = Mock()
		client.sync.return_value = {"capacity": {}}

		with (
			patch("atlas.metal_server.usage.frappe.get_doc", return_value=server),
			patch("atlas.metal_server.usage.MetalClient", return_value=client),
			patch("atlas.metal_server.usage.get_desired_images", return_value=[]),
			patch("atlas.metal_server.usage.frappe.log_error") as log_error,
		):
			sync_server("server-1", [], [], False)

		self.assertEqual(log_error.call_args.args[1], "Invalid synchronization response from Server server-1")

	def test_sync_logs_an_invalid_virtual_machine_response(self) -> None:
		server = SimpleNamespace(is_externally_managed=0, name="server-1", storage_overcommit_factor=1.0)
		client = Mock()
		client.sync.return_value = {"capacity": CAPACITY, "virtual_machines": {"vm-00001": {}}}

		with (
			patch("atlas.metal_server.usage.frappe.get_doc", return_value=server),
			patch("atlas.metal_server.usage.MetalClient", return_value=client),
			patch("atlas.metal_server.usage.get_desired_images", return_value=[]),
			patch("atlas.metal_server.usage.store_reported_states", side_effect=ValueError("bad")),
			patch("atlas.metal_server.usage.frappe.log_error") as log_error,
		):
			sync_server("server-1", [], [], False)

		self.assertEqual(log_error.call_args.args[1], "Invalid synchronization response from Server server-1")

	def test_sync_sends_images_only_to_a_host_that_atlas_manages(self) -> None:
		images = [{"ref": "sha256:image"}]
		for is_externally_managed, expected in ((0, images), (1, [])):
			server = Mock(is_externally_managed=is_externally_managed)
			with (
				patch("atlas.metal_server.usage.frappe.get_doc", return_value=server),
				patch("atlas.metal_server.usage.frappe.db.get_single_value", return_value=1),
				patch("atlas.metal_server.usage.get_desired_images", return_value=images),
				patch("atlas.metal_server.usage.get_wireguard_gateway_routes", return_value=[]),
				patch("atlas.metal_server.usage.log_sync_failure"),
				patch("atlas.metal_server.usage.MetalClient") as metal_client,
			):
				metal_client.return_value.sync.side_effect = ValueError
				sync_server("server-1", [], [], False)

			self.assertEqual(metal_client.return_value.sync.call_args.args[1], expected)

	def test_enqueue_uses_one_exchange_per_server(self) -> None:
		peers = [{"node": "server-1"}]
		addresses = ["fdaa:1::1"]
		with (
			patch("atlas.metal_server.usage.frappe.get_all", return_value=["server-1"]),
			patch("atlas.metal_server.usage.get_wireguard_peers", return_value=peers),
			patch("atlas.metal_server.usage.get_privileged_vm_addresses", return_value=addresses),
			patch("atlas.metal_server.usage.is_unicast_network_enabled", return_value=False),
			patch("atlas.metal_server.usage.frappe.enqueue") as enqueue,
		):
			enqueue_server_syncs()

		enqueue.assert_called_once_with(
			sync_server,
			queue="default",
			timeout=30,
			server_name="server-1",
			wireguard_peers=peers,
			privileged_vm_addresses=addresses,
			unicast=False,
			job_id="atlas||server-sync||server-1",
			deduplicate=True,
		)

	def test_a_privileged_virtual_interface_crosses_tenants_like_a_virtual_machine(self) -> None:
		rows_by_doctype = {
			"Virtual Machine": [frappe._dict(name="vm-0-0001", tenant_id=0, subnet_id=0)],
			"Virtual Interface": [frappe._dict(name="vif-0-0002", tenant_id=0, subnet_id=0)],
		}
		with (
			patch(
				"atlas.metal_server.usage.frappe.get_all",
				side_effect=lambda doctype, **_: rows_by_doctype[doctype],
			),
			patch(
				"atlas.atlas.core.mesh_address.frappe.get_single", return_value=SimpleNamespace(region_id=1)
			),
		):
			self.assertEqual(get_privileged_vm_addresses(), ["fdaa:1::1", "fdaa:1::2"])

	# The queued sync reads the shared sets itself.
	def test_one_server_exchange_reads_the_shared_sets(self) -> None:
		peers = [{"node": "server-1"}]
		addresses = ["fdaa:1::1"]
		with (
			patch("atlas.metal_server.usage.get_wireguard_peers", return_value=peers),
			patch("atlas.metal_server.usage.get_privileged_vm_addresses", return_value=addresses),
			patch("atlas.metal_server.usage.is_unicast_network_enabled", return_value=True),
			patch("atlas.metal_server.usage.frappe.enqueue") as enqueue,
		):
			enqueue_server_sync("server-1")

		self.assertEqual(enqueue.call_args.kwargs["wireguard_peers"], peers)
		self.assertEqual(enqueue.call_args.kwargs["privileged_vm_addresses"], addresses)
		self.assertTrue(enqueue.call_args.kwargs["unicast"])
		self.assertEqual(enqueue.call_args.kwargs["job_id"], "atlas||server-sync||server-1")

	def test_privileged_addresses_select_live_privileged_vms(self) -> None:
		"""Every host holds the same whitelist, so one region-wide set goes out."""
		rows = [{"name": "vm-00001", "tenant_id": 0}]
		with (
			patch(
				"atlas.metal_server.usage.frappe.get_all",
				side_effect=lambda doctype, **_: rows if doctype == "Virtual Machine" else [],
			) as get_all,
			patch(
				"atlas.metal_server.usage.get_virtual_machine_mesh_address",
				return_value="fdaa:1:0:0::1",
			),
			patch("atlas.metal_server.usage.frappe.get_doc") as get_doc,
		):
			addresses = get_privileged_vm_addresses()

		self.assertEqual(addresses, ["fdaa:1:0:0::1"])
		self.assertEqual(
			get_all.call_args.kwargs["filters"],
			{"is_privileged": 1, "is_draft": 0, "is_terminating": 0},
		)
		# One query keeps address lookup independent of VM count.
		self.assertEqual(get_all.call_args.kwargs["fields"], ["name", "tenant_id", "subnet_id"])
		get_doc.assert_not_called()

	def test_wireguard_peers_carry_the_stored_mesh_address(self) -> None:
		"""Metal takes the address from Atlas, so it never derives one from the name."""
		rows = [
			frappe._dict(
				name="01a0c05f-e209-70ad-a183-dda2a727cd8b",
				wireguard_public_key="key-1",
				wireguard_ip_address="fdab:1:e209:70ad:a183:dda2:a727:cd8b",
				public_ipv4_address="203.0.113.7",
				private_ipv4_address="10.0.0.7",
				port=51820,
				private_network_mac_address="aa:bb:cc:dd:ee:07",
				is_externally_managed=0,
			),
			frappe._dict(
				name="01a0c05f-e209-70ad-a183-dda2a727cd8c",
				wireguard_public_key="key-2",
				wireguard_ip_address="fdab:1:e209:70ad:a183:dda2:a727:cd8c",
				public_ipv4_address="203.0.113.8",
				private_ipv4_address="10.0.0.8",
				port=51820,
				private_network_mac_address="aa:bb:cc:dd:ee:08",
				is_externally_managed=1,
			),
		]

		with patch("atlas.metal_server.usage.frappe.get_all", return_value=rows):
			peers = get_wireguard_peers()

		self.assertEqual(
			peers,
			[
				{
					"node": "01a0c05f-e209-70ad-a183-dda2a727cd8b",
					"mesh_address": "fdab:1:e209:70ad:a183:dda2:a727:cd8b",
					"public_key": "key-1",
					"address": "10.0.0.7:51820",
					"public_address": "203.0.113.7",
					"private_address": "10.0.0.7",
					"private_network_mac_address": "aa:bb:cc:dd:ee:07",
					"is_migration_allowed": True,
				},
				{
					"node": "01a0c05f-e209-70ad-a183-dda2a727cd8c",
					"mesh_address": "fdab:1:e209:70ad:a183:dda2:a727:cd8c",
					"public_key": "key-2",
					"address": "10.0.0.8:51820",
					"public_address": "203.0.113.8",
					"private_address": "10.0.0.8",
					"private_network_mac_address": "aa:bb:cc:dd:ee:08",
					"is_migration_allowed": False,
				},
			],
		)

	def test_wireguard_peers_skip_a_server_without_a_mesh_address(self) -> None:
		"""A host that has not configured WireGuard yet cannot be an AllowedIPs entry."""
		rows = [
			frappe._dict(
				name="01a0c05f-e209-70ad-a183-dda2a727cd8b",
				wireguard_public_key="key-1",
				wireguard_ip_address=None,
				public_ipv4_address="203.0.113.7",
				private_ipv4_address="10.0.0.7",
				port=51820,
				private_network_mac_address="aa:bb:cc:dd:ee:07",
			)
		]

		with patch("atlas.metal_server.usage.frappe.get_all", return_value=rows):
			self.assertEqual(get_wireguard_peers(), [])

	def test_wireguard_peers_skip_a_server_without_a_mac_address(self) -> None:
		"""The mesh learns a location only from a peer MAC, so such a peer would stay unreachable."""
		rows = [
			frappe._dict(
				name="server-7",
				wireguard_public_key="key-1",
				wireguard_ip_address="fdab:1::7",
				public_ipv4_address="203.0.113.7",
				private_ipv4_address="10.0.0.7",
				port=51820,
				private_network_mac_address=None,
			)
		]

		with patch("atlas.metal_server.usage.frappe.get_all", return_value=rows):
			self.assertEqual(get_wireguard_peers(), [])

	def test_sync_stores_the_reported_private_network_mac_address(self) -> None:
		server = Mock(
			private_network_mac_address=None, host_compatibility_report=None, tsc_scaling_supported=0
		)
		server.name = "server-1"
		client = Mock()
		client.sync.return_value = {"capacity": CAPACITY, "private_network_mac_address": "aa:bb:cc:dd:ee:07"}

		with (
			patch("atlas.metal_server.usage.frappe.get_doc", return_value=server),
			patch("atlas.metal_server.usage.MetalClient", return_value=client),
			patch("atlas.metal_server.usage.get_desired_images", return_value=[]),
			patch("atlas.metal_server.usage.store_reported_states"),
			patch("atlas.metal_server.usage.get_usage_values", return_value={}),
			patch("atlas.metal_server.usage.frappe.db.set_value") as set_value,
		):
			sync_server("server-1", [], [], False)

		set_value.assert_called_once_with(
			"Metal Server", "server-1", "private_network_mac_address", "aa:bb:cc:dd:ee:07"
		)

	def test_desired_images_only_select_available_cached_images(self) -> None:
		image = Mock()
		image.get_desired_image.return_value = {"ref": "sha256:image", "cache_image": True}
		with (
			patch("atlas.metal_server.usage.frappe.get_all", return_value=["image-1"]) as get_all,
			patch("atlas.metal_server.usage.frappe.get_doc", return_value=image),
		):
			images = get_desired_images()

		self.assertEqual(images, [{"ref": "sha256:image", "cache_image": True}])
		self.assertEqual(
			get_all.call_args.kwargs["filters"],
			{"enabled": 1, "status": "Available", "cache_image": 1},
		)

	def test_capacity_parses_the_metal_response(self) -> None:
		capacity = {
			"total_cpu_millicores": 8000,
			"available_cpu_millicores": 6000,
			"virtual_machine_count": 1,
			"total_memory_mib": 16384,
			"available_memory_mib": 12288,
			"total_storage_mib": 100000,
			"available_storage_mib": 80000,
		}

		self.assertEqual(get_usage_values(capacity)["available_cpu_millicores"], 6000)
		self.assertEqual(get_usage_values(capacity)["used_storage_mib"], 0)
		self.assertEqual(get_usage_values(capacity | {"used_storage_mib": 20000})["used_storage_mib"], 20000)

	def test_capacity_rejects_boolean_values(self) -> None:
		capacity = {
			"total_cpu_millicores": 8000,
			"available_cpu_millicores": True,
			"virtual_machine_count": 1,
			"total_memory_mib": 16384,
			"available_memory_mib": 12288,
			"total_storage_mib": 100000,
			"available_storage_mib": 80000,
		}

		with self.assertRaises(ValueError):
			get_usage_values(capacity)

	def test_cleanup_deletes_samples_older_than_three_hours(self) -> None:
		current_time = datetime(2026, 9, 3, 12)

		with (
			patch("atlas.metal_server.usage.now_datetime", return_value=current_time),
			patch("atlas.metal_server.usage.frappe.db.delete") as delete,
		):
			delete_old_usage_samples()

		delete.assert_called_once_with(
			"Metal Server Usage",
			{"creation": ["<", current_time - timedelta(hours=3)]},
		)
