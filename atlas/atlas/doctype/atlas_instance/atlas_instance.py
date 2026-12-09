from __future__ import annotations

from dataclasses import asdict

import frappe
from frappe import _
from frappe.model.document import Document
from frappe.utils import cint, now_datetime
from frappe.utils.background_jobs import is_job_enqueued

from atlas.atlas.core.atlas_vm_cluster import (
	CLUSTER_SIZE,
	COMMAND_TIMEOUT_SECONDS,
	HEALTH_COMMAND,
	AtlasVmCluster,
	AtlasVmSize,
	read_replica_health,
)
from atlas.atlas.core.dns_providers.base import DnsRecord
from atlas.atlas.core.ssh import SSHRunner

CLUSTER_JOB_ID = "atlas-vm-cluster-configure"
# The Atlas site and the Pilot admin of the Atlas VM.
ATLAS_DNS_LABELS = ("atlas", "atlas-pilot")
ATLAS_DNS_TTL_SECONDS = 180


class AtlasInstance(Document):
	"""One host of the Atlas VM cluster, with one of the 3 copies of the Atlas VM disk."""

	# begin: auto-generated types
	# This code is auto-generated. Do not modify anything in this block.

	from typing import TYPE_CHECKING

	if TYPE_CHECKING:
		from frappe.types import DF

		activated_at: DF.Datetime | None
		cluster_state: DF.Literal["", "Online", "Offline"]
		failure_message: DF.SmallText | None
		last_health_check: DF.Datetime | None
		metal_server: DF.Link
		node_id: DF.Int
		replication_state: DF.Literal["", "Up To Date", "Syncing", "Outdated", "Disconnected", "Diskless"]
		role: DF.Literal["Standby", "Active"]
		status: DF.Literal["Pending", "Provisioning", "Ready", "Failed", "Archived"]
		sync_percent: DF.Percent
	# end: auto-generated types

	def before_insert(self) -> None:
		"""The cluster has 3 hosts: one active and two standbys. Each keeps its DRBD node ID for life."""
		# The locking read makes a concurrent insert wait, so two rows cannot take one node ID.
		live = frappe.db.get_values(
			"Atlas Instance",
			{"status": ["!=", "Archived"]},
			["role", "node_id", "metal_server"],
			as_dict=True,
			for_update=True,
		)
		if len(live) == CLUSTER_SIZE:
			frappe.throw(_("The cluster already has {0} hosts. Archive one first.").format(CLUSTER_SIZE))
		if self.role == "Active" and any(instance.role == "Active" for instance in live):
			frappe.throw(_("The cluster already has an active instance."))
		if any(instance.metal_server == self.metal_server for instance in live):
			frappe.throw(_("Metal Server {0} already has a live Atlas Instance.").format(self.metal_server))

		used = {instance.node_id for instance in live}
		self.node_id = next(node_id for node_id in range(CLUSTER_SIZE) if node_id not in used)

	def after_insert(self) -> None:
		"""Record the host that runs the Atlas VM now. The job installs the cluster when it has 3 hosts."""
		if self.role == "Active":
			self.db_set({"status": "Ready", "activated_at": now_datetime()})
		if AtlasVmCluster().is_complete:
			self.configure_cluster()

	@frappe.whitelist()
	def configure_cluster(self) -> None:
		if not AtlasVmCluster().is_complete:
			frappe.throw(_("The cluster needs one Active and 2 Standby instances."))
		frappe.enqueue(
			configure_atlas_vm_cluster,
			queue="long",
			job_id=CLUSTER_JOB_ID,
			deduplicate=True,
			enqueue_after_commit=True,
		)

	@frappe.whitelist()
	def archive(self) -> None:
		if self.role == "Active":
			frappe.throw(
				_("The active instance runs the Atlas VM. Archive it after a failover makes it a standby.")
			)
		if frappe.db.get_value("Atlas Instance", self.name, "status", for_update=True) == "Provisioning":
			frappe.throw(_("Wait until the cluster configuration ends."))
		self.db_set("status", "Archived")

	def activate(self) -> None:
		"""Point the Atlas DNS records at this host and mark it active. `atlas-vm update-dns` calls it after the Atlas VM starts here."""
		if self.status == "Archived":
			frappe.throw(_("{0} is archived.").format(self.name))
		address = frappe.db.get_value("Metal Server", self.metal_server, "public_ipv4_address")
		if not address:
			frappe.throw(_("Metal Server {0} has no public IPv4 address.").format(self.metal_server))

		settings = frappe.get_single("Atlas Settings")
		settings.dns_provider_controller.upsert_records(
			[
				DnsRecord(f"{label}.{settings.wildcard_domain}", "A", [address], ATLAS_DNS_TTL_SECONDS)
				for label in ATLAS_DNS_LABELS
			]
		)
		self._mark_active()

	def sync_health(self) -> None:
		"""Read the disk state of the host. The DRBD primary is the active instance. A health read keeps
		`modified`, so a form that is open stays current."""
		result = self.get_ssh_runner().run_command(HEALTH_COMMAND, timeout_seconds=COMMAND_TIMEOUT_SECONDS)
		if not result.is_success:
			self.db_set("cluster_state", "Offline", commit=True, update_modified=False)
			return

		health = read_replica_health(result.output)
		if health.pop("is_primary"):
			self._mark_active()
		self.db_set({**health, "last_health_check": now_datetime()}, commit=True, update_modified=False)

	def get_ssh_runner(self) -> SSHRunner:
		return SSHRunner(frappe.get_doc("Metal Server", self.metal_server).ssh_host)

	def _mark_active(self) -> None:
		if self.role == "Active":
			return
		frappe.db.set_value(
			"Atlas Instance", {"role": "Active", "name": ["!=", self.name]}, "role", "Standby"
		)
		self.db_set({"role": "Active", "activated_at": now_datetime()})


def get_live_instance(metal_server: str) -> str | None:
	return frappe.db.get_value("Atlas Instance", {"metal_server": metal_server, "status": ["!=", "Archived"]})


def configure_atlas_vm_cluster() -> None:
	AtlasVmCluster().configure()


@frappe.whitelist(methods=["GET"])
def get_atlas_vm_size() -> dict[str, int]:
	frappe.has_permission("Atlas Instance", ptype="read", throw=True)
	return asdict(AtlasVmCluster(for_update=False).read_size())


@frappe.whitelist(methods=["POST"])
def resize_atlas_vm(vcpu_count: int, memory_mib: int, disk_gib: int) -> None:
	"""Check that every host has room, then resize in a job. Plain reads keep row locks off the SSH checks."""
	frappe.has_permission("Atlas Instance", ptype="write", throw=True)
	size = AtlasVmSize(cint(vcpu_count), cint(memory_mib), cint(disk_gib))
	if min(size.vcpu_count, size.memory_mib, size.disk_gib) < 1:
		frappe.throw(_("Give a vCPU count, memory size and disk size above 0."))
	if is_job_enqueued(CLUSTER_JOB_ID):
		frappe.throw(_("A cluster job runs. Try again when it ends."))

	cluster = AtlasVmCluster(for_update=False)
	cluster.check_can_resize()
	cluster.check_capacity(size)
	frappe.enqueue(
		resize_atlas_vm_cluster,
		queue="long",
		job_id=CLUSTER_JOB_ID,
		deduplicate=True,
		enqueue_after_commit=True,
		**asdict(size),
	)


def resize_atlas_vm_cluster(vcpu_count: int, memory_mib: int, disk_gib: int) -> None:
	AtlasVmCluster().resize(AtlasVmSize(vcpu_count, memory_mib, disk_gib))


def sync_atlas_instance_health() -> None:
	for name in frappe.get_all(
		"Atlas Instance", filters={"status": ["in", ("Ready", "Failed")]}, pluck="name"
	):
		try:
			frappe.get_doc("Atlas Instance", name).sync_health()
		except Exception:
			frappe.log_error(title=f"Atlas Instance health check failed: {name}")
