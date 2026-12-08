from __future__ import annotations

import json

from frappe.tests import UnitTestCase

from atlas.atlas.core.atlas_vm_cluster import read_connected_peers, read_replica_health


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


class TestAtlasVmCluster(UnitTestCase):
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
