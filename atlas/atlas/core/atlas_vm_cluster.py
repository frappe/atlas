from __future__ import annotations

import json
import time
import tomllib
from dataclasses import dataclass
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
STANDBY_CONNECT_TIMEOUT_SECONDS = 300
ATLAS_VM_SCRIPT = Path(__file__).resolve().parents[3] / "scripts" / "atlas-vm" / "atlas_vm.py"
HEALTH_COMMAND = "drbdsetup status atlas --json"
# atlas-vm makes this key on a new host, but the job reads it before atlas-vm runs on a new standby.
HOST_KEY_COMMAND = (
	"test -f /root/.ssh/id_ed25519.pub || test -f /root/.ssh/id_rsa.pub"
	" || ssh-keygen -q -t ed25519 -N '' -f /root/.ssh/id_ed25519;"
	" cat /root/.ssh/id_ed25519.pub 2>/dev/null || cat /root/.ssh/id_rsa.pub"
)
ATLAS_VM_CONFIGURATION_FILE = "/var/lib/atlas-vm/atlas-vm.toml"
# The free memory, CPUs and disk space of a host, and the space the disk file uses now.
HOST_CAPACITY_COMMAND = (
	"image=$(losetup -nO BACK-FILE /dev/loop42); nproc;"
	" awk '/MemAvailable/ { print int($2 / 1024) }' /proc/meminfo;"
	' df --output=avail -BM "$image" | tail -1 | tr -d M; du -BM "$image" | cut -f1 | tr -d M'
)
REPLICATION_STATES = {"UpToDate": "Up To Date", "Inconsistent": "Syncing", "Outdated": "Outdated"}


@dataclass(frozen=True)
class AtlasVmSize:
	vcpu_count: int
	memory_mib: int
	disk_gib: int


class AtlasVmCluster:
	"""Run the replica script on the 3 hosts of the live Atlas Instances."""

	def __init__(self, for_update: bool = True) -> None:
		# Locking reads see rows that concurrent inserts and archives committed, and hold them until commit.
		names = frappe.db.get_values(
			"Atlas Instance",
			{"status": ["!=", "Archived"]},
			"name",
			order_by="node_id asc",
			pluck=True,
			for_update=for_update,
		)
		self.instances: list[AtlasInstance] = [
			frappe.get_doc("Atlas Instance", name, for_update=for_update) for name in names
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
			self._set_final_status({"status": "Failed", "failure_message": str(error)})
			return

		self._set_final_status({"status": "Ready"})

	def read_size(self) -> AtlasVmSize:
		configuration = self._read(self.active.get_ssh_runner(), f"cat {ATLAS_VM_CONFIGURATION_FILE}")
		vm = tomllib.loads(configuration).get("vm", {})
		if not {"vcpu_count", "memory_mib", "disk_gib"} <= vm.keys():
			frappe.throw(
				_("Set vcpu_count, memory_mib and disk_gib in {0} on {1}.").format(
					ATLAS_VM_CONFIGURATION_FILE, self.active.metal_server
				)
			)
		return AtlasVmSize(vm["vcpu_count"], vm["memory_mib"], vm["disk_gib"])

	def check_can_resize(self) -> None:
		if not self.is_complete or any(instance.status != "Ready" for instance in self.instances):
			frappe.throw(_("Resize the Atlas VM when the cluster has 3 Ready instances."))
		if any(instance.replication_state != "Up To Date" for instance in self.instances):
			frappe.throw(_("Resize the Atlas VM when every copy of its disk is Up To Date."))

	def check_capacity(self, size: AtlasVmSize) -> None:
		"""Each host must run the Atlas VM after a failover, so each host needs room for the new size. The same size
		is valid, so a failed resize can run again."""
		current = self.read_size()
		if size.disk_gib < current.disk_gib:
			frappe.throw(_("The disk can only grow. It is {0} GiB.").format(current.disk_gib))

		for instance in self.instances:
			self._check_host_capacity(instance, size, current)

	def resize(self, size: AtlasVmSize) -> None:
		"""Resize the standbys, then the active host. The active host moves the Atlas VM to a standby when the
		vCPU count or memory size changes."""
		self.check_can_resize()
		self._set_live_status({"status": "Provisioning", "failure_message": None})
		frappe.db.commit()  # nosemgrep

		try:
			self.check_capacity(size)
			standbys = [instance for instance in self.instances if instance is not self.active]
			for instance in [*standbys, self.active]:
				self._run_resize_script(instance, size)
		except Exception as error:
			frappe.log_error(title="Atlas VM resize failed", message=frappe.get_traceback())
			self._set_final_status({"status": "Failed", "failure_message": str(error)})
			return

		self._set_final_status({"status": "Ready"})

	def _check_host_capacity(self, instance: AtlasInstance, size: AtlasVmSize, current: AtlasVmSize) -> None:
		vcpus, memory_available_mib, disk_available_mib, disk_used_mib = (
			int(value) for value in self._read(instance.get_ssh_runner(), HOST_CAPACITY_COMMAND).split()
		)
		if instance.role == "Active":
			memory_available_mib += current.memory_mib
		disk_needed_mib = size.disk_gib * 1024 - disk_used_mib

		if size.vcpu_count > vcpus:
			frappe.throw(_("{0} has {1} CPUs.").format(instance.metal_server, vcpus))
		if size.memory_mib > memory_available_mib:
			frappe.throw(
				_("{0} has {1} MiB of memory for the Atlas VM.").format(
					instance.metal_server, memory_available_mib
				)
			)
		if size.disk_gib > current.disk_gib and disk_needed_mib > disk_available_mib:
			frappe.throw(
				_("{0} needs {1} MiB of free disk space and has {2} MiB.").format(
					instance.metal_server, disk_needed_mib, disk_available_mib
				)
			)

	def _run_resize_script(self, instance: AtlasInstance, size: AtlasVmSize) -> None:
		result = instance.get_ssh_runner().run_script(
			"resize-atlas-vm.sh",
			data={
				"ATLAS_VM_SCRIPT": ATLAS_VM_SCRIPT.read_text(),
				"VCPU_COUNT": size.vcpu_count,
				"MEMORY_MIB": size.memory_mib,
				"DISK_GIB": size.disk_gib,
			},
			timeout_seconds=SCRIPT_TIMEOUT_SECONDS,
		)
		if not result.is_success:
			frappe.throw(
				_("resize-atlas-vm.sh failed on {0}: {1}").format(instance.metal_server, result.output[-500:])
			)

	def _run_scripts(self) -> None:
		runners = {instance.name: instance.get_ssh_runner() for instance in self.instances}
		active_runner = runners[self.active.name]
		status = active_runner.run_command(HEALTH_COMMAND, timeout_seconds=COMMAND_TIMEOUT_SECONDS)
		if not status.is_success or not read_replica_health(status.output)["is_primary"]:
			frappe.throw(
				_(
					"Run atlas-vm stop && atlas-vm create --skip-setup on {0} to put the Atlas VM disk on DRBD."
				).format(self.active.metal_server)
			)

		host_names = {
			instance.name: self._read(runners[instance.name], "uname -n") for instance in self.instances
		}
		script_variables = {
			"CLUSTER_HOSTS": "\n".join(
				f"{host_names[instance.name]} {self._private_address(instance)} {instance.node_id}"
				for instance in self.instances
			),
			"ATLAS_VM_SCRIPT": ATLAS_VM_SCRIPT.read_text(),
			"ATLAS_VM_CONFIGURATION": self._read(active_runner, f"cat {ATLAS_VM_CONFIGURATION_FILE}"),
			"VM_TRUSTED_KEYS": "\n".join(self._read(runner, HOST_KEY_COMMAND) for runner in runners.values()),
		}
		standbys = [instance for instance in self.instances if instance is not self.active]

		# A primary counts a configured peer that has not connected as a lost vote. When the active host
		# sees no standby of the new cluster, the new standbys would take its majority away and fail the
		# Atlas VM writes, so it runs without quorum until they connect.
		has_majority = bool(
			read_connected_peers(status.output) & {host_names[standby.name] for standby in standbys}
		)
		self._run_script(self.active, active_runner, script_variables, "majority" if has_majority else "off")
		for standby in standbys:
			self._run_script(standby, runners[standby.name], script_variables, "majority")
		if not has_majority:
			self._wait_for_standbys(active_runner)
			self._run_script(self.active, active_runner, script_variables, "majority")
		for standby in standbys:
			self._read(runners[standby.name], "drbd-reactorctl enable atlas")

	@staticmethod
	def _run_script(
		instance: AtlasInstance, runner: SSHRunner, script_variables: dict[str, str], quorum: str
	) -> None:
		result = runner.run_script(
			"install-atlas-vm-replica.sh",
			data={**script_variables, "QUORUM": quorum, "METAL_SERVER": instance.metal_server},
			timeout_seconds=SCRIPT_TIMEOUT_SECONDS,
		)
		if not result.is_success:
			frappe.throw(
				_("install-atlas-vm-replica.sh failed on {0}: {1}").format(
					instance.metal_server, result.output[-500:]
				)
			)

	def _wait_for_standbys(self, active_runner: SSHRunner) -> None:
		deadline = time.monotonic() + STANDBY_CONNECT_TIMEOUT_SECONDS
		while (
			read_replica_health(self._read(active_runner, HEALTH_COMMAND))["replication_state"]
			!= "Up To Date"
		):
			if time.monotonic() > deadline:
				frappe.throw(
					_(
						"The standbys did not connect to {0}. It runs without DRBD quorum until Configure Cluster succeeds."
					).format(self.active.metal_server)
				)
			time.sleep(5)

	def _set_final_status(self, values: dict[str, str | None]) -> None:
		"""The health job updates the rows while the job runs. A new transaction keeps the update off the old
		snapshot, which MariaDB refuses with error 1020."""
		frappe.db.commit()  # nosemgrep
		self._set_live_status(values)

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


def read_connected_peers(output: str) -> set[str]:
	"""Read the names of the peers that HEALTH_COMMAND shows as connected."""
	resource = json.loads(output)[0]
	return {
		connection["name"]
		for connection in resource["connections"]
		if connection["connection-state"] == "Connected"
	}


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
