from __future__ import annotations

from datetime import datetime
from typing import TYPE_CHECKING, Any, TypedDict, cast

import frappe
from frappe import _

from atlas.atlas.core.exceptions import AtlasConflictError, AtlasUserError
from atlas.atlas.core.mesh_address import get_virtual_machine_mesh_address
from atlas.metal_server.core.public_ip_service import PublicIPService
from atlas.vm.core.metal_client import MetalClientError
from atlas.vm.core.metal_models import MetalCPUBurstStatus, MetalVirtualMachineMetrics
from atlas.vm.core.models import VirtualMachineCreateRequest, validate_sleep_times
from atlas.vm.core.network_owner_service import MetalOperationError, NetworkOwnerService
from atlas.vm.core.placement import PlacementRequirements, PlacementStrategy
from atlas.vm.core.placement.transaction import use_read_committed
from atlas.vm.doctype.virtual_machine_image.virtual_machine_image import SIGNED_URL_EXPIRY_SECONDS

if TYPE_CHECKING:
	from atlas.vm.doctype.virtual_machine.virtual_machine import VirtualMachine
	from atlas.vm.doctype.virtual_machine_image.virtual_machine_image import VirtualMachineImage


class VirtualMachineCreateError(MetalOperationError):
	"""Report a failed create and the draft that records it."""

	def __init__(self, virtual_machine_name: str, error: MetalClientError) -> None:
		super().__init__(_("Metal request failed: {0}").format(error))
		self.virtual_machine_name = virtual_machine_name


class VirtualMachineCreateResult(TypedDict):
	"""The stored result of one virtual machine create request."""

	name: str
	is_draft: bool


class VirtualMachineService(NetworkOwnerService):
	"""Own Atlas orchestration for one virtual machine."""

	allocation_field = "virtual_machine"

	def __init__(self, virtual_machine: VirtualMachine) -> None:
		super().__init__(virtual_machine)
		self.virtual_machine = virtual_machine

	@classmethod
	@use_read_committed
	def create(cls, value: str | dict[str, Any] | VirtualMachineCreateRequest) -> VirtualMachineCreateResult:
		"""Create and commit an Atlas request before the Metal request."""
		if isinstance(value, VirtualMachineCreateRequest):
			request = value
		else:
			try:
				request = VirtualMachineCreateRequest.from_value(value)
			except ValueError as error:
				frappe.throw(_(str(error)))
				raise AssertionError from error

		image = cls.get_image(request.virtual_machine_image, request.tenant_id)
		image.validate_compatibility(request.disk_mib)
		requirements = PlacementRequirements(
			request.cpu_millicores,
			request.memory_mib,
			request.disk_mib,
			image.architecture,
			request.tenant_id,
			request.sleep_after_idle_seconds > 0,
			placement_rules=request.placement_rules,
		)
		server_name = PlacementStrategy.find_server(requirements)
		virtual_machine = cls.insert_draft(request, image, server_name)
		service = cls(virtual_machine)
		for version, selector in ((4, request.public_ipv4), (6, request.public_ipv6)):
			if selector:
				PublicIPService().attach(virtual_machine, version, selector)
		metal_request = service.get_metal_request(request, image)
		frappe.db.commit()  # nosemgrep

		virtual_machine_name = cast(str, virtual_machine.name)
		try:
			service.metal_client.put_virtual_machine(virtual_machine_name, metal_request)
		except MetalClientError as error:
			if error.uncertain:
				return {"name": virtual_machine_name, "is_draft": True}
			raise VirtualMachineCreateError(virtual_machine_name, error) from error

		virtual_machine.is_draft = 0
		virtual_machine.save()
		return {"name": virtual_machine_name, "is_draft": False}

	@staticmethod
	def get_image(image_name: str, tenant_id: int) -> VirtualMachineImage:
		"""Return one enabled and available virtual machine image."""
		image: VirtualMachineImage = frappe.get_doc("Virtual Machine Image", image_name)
		if not image.is_visible_to_tenant(tenant_id):
			frappe.throw(
				_("Virtual Machine Image {0} is not available.").format(image.title),
				exc=frappe.DoesNotExistError,
			)
		if not image.enabled:
			frappe.throw(_("Virtual Machine Image {0} is disabled.").format(image.title), exc=AtlasUserError)
		image.validate_is_available()
		return image

	@staticmethod
	def insert_draft(
		request: VirtualMachineCreateRequest, image: VirtualMachineImage, server_name: str
	) -> VirtualMachine:
		"""Insert one draft that reserves capacity before a Metal request.

		The draft copies the image architecture, so later placement never reads the
		image again and the image stays deletable.
		"""
		virtual_machine = frappe.get_doc(
			{
				"doctype": "Virtual Machine",
				"is_draft": 1,
				"server": server_name,
				"virtual_machine_image": image.name,
				"architecture": image.architecture,
				"cpu_millicores": request.cpu_millicores,
				"memory_mib": request.memory_mib,
				"disk_mib": request.disk_mib,
				"tenant_id": request.tenant_id,
				"is_privileged": request.is_privileged,
				"is_termination_protected": request.is_termination_protected,
				"sleep_after_idle_seconds": request.sleep_after_idle_seconds,
				"deep_sleep_after_idle_seconds": request.deep_sleep_after_idle_seconds,
				"coma_after_idle_seconds": request.coma_after_idle_seconds,
				**request.burst.values,
				"tags": [{"key": key, "value": value} for key, value in request.tags.items()],
				"placement_rules": frappe.as_json(request.placement_rules.as_list())
				if request.placement_rules.nodes
				else None,
			}
		)
		virtual_machine.flags.created_by_virtual_machine_api = True
		return virtual_machine.insert()

	def get_metal_request(
		self,
		request: VirtualMachineCreateRequest,
		image: VirtualMachineImage,
	) -> dict[str, Any]:
		"""Return the complete Metal create request."""
		return {
			"compute": {
				"cpu_millicores": request.cpu_millicores,
				"memory_mib": request.memory_mib,
				"sleep_after_idle_seconds": request.sleep_after_idle_seconds,
				**request.burst.values,
			},
			"disk": {
				"size_mib": request.disk_mib,
				"throughput_mibps": request.disk_throughput_mibps,
				"iops": request.disk_iops,
			},
			"image": image.get_metal_image_request(),
			"network": {
				"public_ipv4": "",
				"wireguard_mesh_ipv6": get_virtual_machine_mesh_address(self.virtual_machine),
				"is_network_gateway": bool(self.virtual_machine.is_network_gateway),
				"private_network_throughput_mibps": request.private_network_throughput_mibps,
				"public_network_throughput_mibps": request.public_network_throughput_mibps,
				"routes": [route.as_dict() for route in request.routes],
				"firewall": request.firewall.as_dict(),
			},
			"guest": {
				"hostname": request.hostname,
				"ssh_keys": list(request.ssh_keys),
				"metadata": dict(request.metadata),
				"user_data": request.user_data,
			},
		}

	def replace_ssh_keys(self, ssh_keys: list[str]) -> dict[str, Any]:
		"""Replace all desired SSH keys in Metal."""
		information = self.perform_metal_operation(
			lambda metal_client: metal_client.replace_virtual_machine_ssh_keys(
				cast(str, self.virtual_machine.name), ssh_keys
			)
		)
		return information.as_dict()

	def replace_metadata(self, metadata: dict[str, str]) -> dict[str, Any]:
		"""Replace all desired guest metadata in Metal."""
		information = self.perform_metal_operation(
			lambda metal_client: metal_client.replace_virtual_machine_metadata(
				cast(str, self.virtual_machine.name), metadata
			)
		)
		return information.as_dict()

	def set_power_state(self, state: str) -> None:
		"""Set the desired power state in Metal."""
		self.perform_metal_operation(
			lambda metal_client: metal_client.set_virtual_machine_power_state(
				cast(str, self.virtual_machine.name), state
			)
		)

	def get_console_connection(self, mode: str) -> dict[str, str]:
		"""Return the Metal console connection values."""
		return self.perform_metal_operation(
			lambda metal_client: metal_client.get_console_connection(
				cast(str, self.virtual_machine.name), mode
			)
		)

	def enable_rescue_mode(self) -> None:
		"""Store the configured rescue image for the next cold boot."""
		image_name = frappe.db.get_single_value("Atlas Settings", "rescue_virtual_machine_image")
		if not image_name or not frappe.db.exists(
			"Virtual Machine Image", {"name": image_name, "enabled": 1, "status": "Available"}
		):
			frappe.throw(
				_("VM rescue feature isn't available due to missing rescue system images"),
				exc=AtlasConflictError,
			)
		image_request = frappe.get_doc("Virtual Machine Image", image_name).get_metal_image_request()
		self.perform_metal_operation(
			lambda metal_client: metal_client.set_virtual_machine_rescue_mode(
				cast(str, self.virtual_machine.name), image_request
			)
		)

	def disable_rescue_mode(self) -> None:
		"""Clear the rescue image for the next cold boot."""
		self.perform_metal_operation(
			lambda metal_client: metal_client.delete_virtual_machine_rescue_mode(
				cast(str, self.virtual_machine.name)
			)
		)

	def set_kernel(self, kernel: str) -> None:
		"""Boot a new kernel. Metal restarts the VM, so it loses its memory state."""
		kernel_document = frappe.get_doc("Virtual Machine Kernel", kernel)
		if kernel_document.architecture != self.virtual_machine.architecture:
			frappe.throw(_("The kernel architecture must match the Virtual Machine."), exc=AtlasUserError)

		request = {
			"url": kernel_document.get_url(SIGNED_URL_EXPIRY_SECONDS),
			"sha256": kernel_document.sha256,
		}
		with self.change_lock("kernel"):
			information = self.perform_metal_operation(
				lambda metal_client: metal_client.set_virtual_machine_kernel(
					cast(str, self.virtual_machine.name), request
				)
			)
			self.virtual_machine.db_set("kernel", information.desired.image.kernel.sha256)

	def get_metrics(
		self, *, start: datetime | None = None, end: datetime | None = None, max_samples: int | None = None
	) -> MetalVirtualMachineMetrics | None:
		try:
			return self.metal_client.get_virtual_machine_metrics(
				cast(str, self.virtual_machine.name), start=start, end=end, max_samples=max_samples
			)
		except MetalClientError as error:
			if error.is_not_found:
				return None
			self.raise_metal_error(error)

	def get_cpu_burst_status(self) -> MetalCPUBurstStatus | None:
		"""Return Metal's CPU burst status, or no value when the virtual machine is absent."""
		try:
			return self.metal_client.get_virtual_machine_cpu_burst(cast(str, self.virtual_machine.name))
		except MetalClientError as error:
			if error.is_not_found:
				return None
			self.raise_metal_error(error)

	def request_restart(self) -> None:
		"""Request one restart in Metal."""
		self.perform_metal_operation(
			lambda metal_client: metal_client.request_virtual_machine_restart(
				cast(str, self.virtual_machine.name)
			)
		)

	def reset_cpu_burst(self) -> None:
		"""Make Metal ignore CPU samples before now in the sliding window."""
		self.perform_metal_operation(
			lambda metal_client: metal_client.reset_virtual_machine_cpu_burst(
				cast(str, self.virtual_machine.name)
			)
		)

	def set_compute(self, compute: dict[str, Any]) -> dict[str, Any]:
		"""Set the complete compute values in Metal."""
		information = self.perform_metal_operation(
			lambda metal_client: metal_client.set_virtual_machine_compute(
				cast(str, self.virtual_machine.name), compute
			)
		)
		return information.as_dict()

	def set_disk(self, size_mib: int, throughput_mibps: int, iops: int) -> dict[str, Any]:
		"""Set the complete disk values in Metal."""
		information = self.perform_metal_operation(
			lambda metal_client: metal_client.set_virtual_machine_disk(
				cast(str, self.virtual_machine.name),
				{"size_mib": size_mib, "throughput_mibps": throughput_mibps, "iops": iops},
			)
		)
		return information.as_dict()

	def update_disk(self, changes: dict[str, int]) -> dict[str, Any]:
		"""Apply selected disk changes and keep the stored disk size in step."""
		current_disk = self.require_information().desired.disk
		size_mib = changes.get("size_mib", current_disk.size_mib)
		if size_mib < current_disk.size_mib:
			frappe.throw(_("Disk size can only increase."), exc=AtlasUserError)
		machine = self.virtual_machine
		try:
			validate_sleep_times(
				machine.deep_sleep_after_idle_seconds or 0,
				machine.coma_after_idle_seconds or 0,
				machine.memory_mib,
				size_mib,
			)
		except ValueError as error:
			frappe.throw(_(str(error)), exc=AtlasUserError)

		information = self.set_disk(
			size_mib,
			changes.get("throughput_mibps", current_disk.throughput_mibps),
			changes.get("iops", current_disk.iops),
		)
		# A retry after a lost response finds the size already applied in Metal, so compare
		# with the stored size to repair it.
		if size_mib != self.virtual_machine.disk_mib:
			self.virtual_machine.db_set("disk_mib", size_mib)

		return information
