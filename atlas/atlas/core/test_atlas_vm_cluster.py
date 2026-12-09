from __future__ import annotations

import json
from unittest.mock import MagicMock, patch

import frappe
from frappe.tests import UnitTestCase

from atlas.atlas.core.atlas_vm_cluster import (
	AtlasVmCluster,
	AtlasVmSize,
	read_connected_peers,
	read_replica_health,
)

CURRENT_CONFIGURATION = "[vm]\nvcpu_count = 2\nmemory_mib = 2048\ndisk_gib = 24\n"


def status(role: str, disk_state: str, quorum: bool, peers: list[tuple[str, float]]) -> str:
	"""Build `drbdsetup status --json` output with one (connection state, percent in sync) pair per peer."""
	return json.dumps(
		[
			{
				"role": role,
				"devices": [{"disk-state": disk_state, "quorum": quorum}],
				"connections": [
					{
						"name": f"host-{index}",
						"connection-state": state,
						"peer_devices": [{"percent-in-sync": percent}],
					}
					for index, (state, percent) in enumerate(peers, start=1)
				],
			}
		]
	)


def cluster(capacities: list[str]) -> AtlasVmCluster:
	"""A Ready cluster whose first host is active. Each capacity is the output of HOST_CAPACITY_COMMAND."""
	instances = [
		frappe._dict(
			metal_server=f"host-{index}",
			role="Active" if index == 0 else "Standby",
			status="Ready",
			replication_state="Up To Date",
			get_ssh_runner=MagicMock(),
		)
		for index in range(3)
	]
	atlas_vm_cluster = AtlasVmCluster.__new__(AtlasVmCluster)
	atlas_vm_cluster.instances = instances
	atlas_vm_cluster.active = instances[0]
	atlas_vm_cluster._read = MagicMock(side_effect=[CURRENT_CONFIGURATION, *capacities])
	return atlas_vm_cluster


class TestAtlasVmCluster(UnitTestCase):
	def test_the_active_host_counts_the_memory_of_the_running_vm(self) -> None:
		roomy = "8\n4096\n10240\n8192"
		atlas_vm_cluster = cluster(["8\n2048\n10240\n8192", roomy, roomy])

		atlas_vm_cluster.check_capacity(AtlasVmSize(2, 4096, 24))

	def test_a_standby_without_room_for_the_disk_stops_the_resize(self) -> None:
		roomy = "8\n8192\n40960\n8192"
		atlas_vm_cluster = cluster([roomy, roomy, "8\n8192\n4000\n8192"])

		with patch("frappe.throw", side_effect=frappe.ValidationError) as throw:
			with self.assertRaises(frappe.ValidationError):
				atlas_vm_cluster.check_capacity(AtlasVmSize(2, 2048, 36))
		self.assertIn("host-2", throw.call_args.args[0])

	def test_a_syncing_standby_reports_its_progress(self) -> None:
		output = status("Secondary", "Inconsistent", True, [("Connected", 75.8), ("Connected", 100)])

		self.assertEqual(
			read_replica_health(output),
			{
				"is_primary": False,
				"cluster_state": "Online",
				"replication_state": "Syncing",
				"sync_percent": 75.8,
			},
		)

	def test_a_primary_that_lost_a_standby_is_disconnected(self) -> None:
		health = read_replica_health(
			status("Primary", "UpToDate", True, [("Connected", 100), ("Connecting", 99.9)])
		)

		self.assertTrue(health["is_primary"])
		self.assertEqual(health["replication_state"], "Disconnected")

	def test_a_host_outside_the_majority_is_offline(self) -> None:
		health = read_replica_health(
			status("Secondary", "Outdated", False, [("Connecting", 90), ("Connecting", 90)])
		)

		self.assertEqual((health["cluster_state"], health["replication_state"]), ("Offline", "Outdated"))

	def test_connected_peers_leave_out_a_lost_standby(self) -> None:
		output = status("Primary", "UpToDate", True, [("Connected", 100), ("Connecting", 99.9)])

		self.assertEqual(read_connected_peers(output), {"host-1"})
