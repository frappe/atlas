from __future__ import annotations

import json
from pathlib import Path
from typing import TYPE_CHECKING

import frappe
from frappe import _

from atlas.atlas.core.ssh import SSHRunner

if TYPE_CHECKING:
	from atlas.atlas.doctype.atlas_instance.atlas_instance import AtlasInstance

CLUSTER_SIZE = 3
SCRIPT_TIMEOUT_SECONDS = 1_200
COMMAND_TIMEOUT_SECONDS = 30
ATLAS_VM_SCRIPT = Path(__file__).resolve().parents[3] / "scripts" / "atlas-vm" / "atlas_vm.py"
HEALTH_COMMAND = "drbdsetup status atlas --json"
HOST_KEY_COMMAND = "cat /root/.ssh/id_ed25519.pub 2>/dev/null || cat /root/.ssh/id_rsa.pub"
REPLICATION_STATES = {"UpToDate": "Up To Date", "Inconsistent": "Syncing", "Outdated": "Outdated"}


class AtlasVmCluster:
	"""Run the replica script on the 3 hosts of the live Atlas Instances."""

	def __init__(self) -> None:
		# Locking reads see rows that concurrent inserts and archives committed, and hold them until commit.
		names = frappe.db.get_values(
			"Atlas Instance",
			{"status": ["!=", "Archived"]},
			"name",
			order_by="node_id asc",
			pluck=True,
			for_update=True,
		)
		self.instances: list[AtlasInstance] = [
			frappe.get_doc("Atlas Instance", name, for_update=True) for name in names
		]
		self.active = next((instance for instance in self.instances if instance.role == "Active"), None)

	@property
	def is_complete(self) -> bool:
		return bool(self.active) and len(self.instances) == CLUSTER_SIZE

	def configure(self) -> None:
		"""Install every host. The script is idempotent, so a failed run can run again."""
		if not self.is_complete:
			return

		self._set_live_status({"status": "Provisioning", "failure_message": None})
		frappe.db.commit()  # nosemgrep

		try:
			self._run_scripts()
		except Exception as error:
			frappe.log_error(title="Atlas VM cluster configuration failed", message=frappe.get_traceback())
			self._set_live_status({"status": "Failed", "failure_message": str(error)})
			return

		self._set_live_status({"status": "Ready"})

	def _run_scripts(self) -> None:
		runners = [instance.get_ssh_runner() for instance in self.instances]
		active_runner = runners[self.instances.index(self.active)]
		health = read_replica_health(self._read(active_runner, HEALTH_COMMAND))
		if not health["is_primary"] or health["replication_state"] not in ("Up To Date", "Disconnected"):
			frappe.throw(
				_("Move the Atlas VM disk to DRBD on {0} before you add a standby.").format(
					self.active.metal_server
				)
			)

		script_variables = {
			"CLUSTER_HOSTS": "\n".join(
				f"{self._read(runner, 'uname -n')} {self._private_address(instance)} {instance.node_id}"
				for instance, runner in zip(self.instances, runners, strict=True)
			),
			"DISK_MIB": int(self._read(active_runner, "zfs get -Hpo value volsize metal/atlas-vm"))
			// 1024**2,
			"ATLAS_VM_SCRIPT": ATLAS_VM_SCRIPT.read_text(),
			"ATLAS_VM_CONFIGURATION": self._read(active_runner, "cat /var/lib/atlas-vm/atlas-vm.toml"),
			"VM_TRUSTED_KEYS": "\n".join(self._read(runner, HOST_KEY_COMMAND) for runner in runners),
		}
		for instance, runner in zip(self.instances, runners, strict=True):
			result = runner.run_script(
				"install-atlas-vm-replica.sh",
				data={**script_variables, "METAL_SERVER": instance.metal_server},
				timeout_seconds=SCRIPT_TIMEOUT_SECONDS,
			)
			if not result.is_success:
				frappe.throw(
					_("install-atlas-vm-replica.sh failed on {0}: {1}").format(
						instance.metal_server, result.output[-500:]
					)
				)

	def _set_live_status(self, values: dict[str, str | None]) -> None:
		"""Skip a row that an operator archived while the job ran."""
		frappe.db.set_value(
			"Atlas Instance",
			{"name": ["in", [instance.name for instance in self.instances]], "status": ["!=", "Archived"]},
			values,
		)

	def _read(self, runner: SSHRunner, command: str) -> str:
		result = runner.run_command(command, timeout_seconds=COMMAND_TIMEOUT_SECONDS)
		if not result.is_success:
			frappe.throw(_("{0} failed on {1}: {2}").format(command, runner.host, result.output[-500:]))
		return result.output.strip()

	@staticmethod
	def _private_address(instance: AtlasInstance) -> str:
		address = frappe.db.get_value("Metal Server", instance.metal_server, "private_ipv4_address")
		if not address:
			frappe.throw(_("Metal Server {0} has no private IPv4 address.").format(instance.metal_server))
		return address


def read_replica_health(output: str) -> dict[str, object]:
	"""Read the output of HEALTH_COMMAND on one host."""
	resource = json.loads(output)[0]
	device = resource["devices"][0]
	peers = [peer for connection in resource["connections"] for peer in connection["peer_devices"]]
	is_connected = all(
		connection["connection-state"] == "Connected" for connection in resource["connections"]
	)
	replication_state = REPLICATION_STATES.get(device["disk-state"], "Diskless")
	if replication_state == "Up To Date" and not is_connected:
		replication_state = "Disconnected"

	return {
		"is_primary": resource["role"] == "Primary",
		"cluster_state": "Online" if device["quorum"] else "Offline",
		"replication_state": replication_state,
		"sync_percent": min((peer["percent-in-sync"] for peer in peers), default=100),
	}
