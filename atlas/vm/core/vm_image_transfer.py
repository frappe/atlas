from __future__ import annotations

from typing import TYPE_CHECKING, Any, Literal, cast

import frappe
from frappe import _
from frappe.utils import now_datetime, time_diff_in_seconds

from atlas.atlas.core.background_jobs import run_as_admin
from atlas.atlas.core.telemetry.events import observe
from atlas.atlas.object_storage import ObjectStorageError
from atlas.vm.core.metal_client import MetalClient, MetalClientError
from atlas.vm.core.multipart_upload import MultipartUploadError, MultipartUploadService, bytes_to_mib
from atlas.vm.core.vm_service import VirtualMachineService

if TYPE_CHECKING:
	from atlas.atlas.doctype.atlas_settings.atlas_settings import AtlasSettings
	from atlas.metal_server.doctype.metal_server.metal_server import MetalServer
	from atlas.vm.doctype.virtual_machine.virtual_machine import VirtualMachine
	from atlas.vm.doctype.virtual_machine_image.virtual_machine_image import VirtualMachineImage

TRANSFER_TIMEOUT_SECONDS = 900
ImageStatus = Literal["Pending", "Uploading", "Completing", "Cleaning", "Available", "Failed"]


class VirtualMachineImageTransferError(Exception):
	"""Report invalid Machine image transfer data."""


class VirtualMachineImageTransferService:
	"""Create and transfer one Machine image."""

	def create_from_virtual_machine(
		self,
		virtual_machine: VirtualMachine,
		title: str,
		*,
		image_type: str = "machine",
		cache_image: bool = False,
		memory_snapshot: bool = False,
		memory_snapshot_configuration: dict[str, int] | None = None,
		is_termination_protected: bool = False,
		tags: dict[str, str] | None = None,
	) -> str:
		"""Create a snapshot record and enqueue its transfer. An absent memory snapshot
		value keeps the source VM shape."""
		shape: dict[str, int] = {}
		if memory_snapshot:
			shape = {
				"virtual_cpu_count": (virtual_machine.cpu_millicores + 999) // 1000,
				"memory_mib": virtual_machine.memory_mib,
				"disk_mib": virtual_machine.disk_mib,
			} | (memory_snapshot_configuration or {})

		kernel = self.get_source_kernel(virtual_machine)
		server: MetalServer = frappe.get_doc("Metal Server", virtual_machine.server)
		metal_client = MetalClient(server)
		try:
			snapshot = metal_client.create_snapshot(cast(str, virtual_machine.name))
		except MetalClientError as error:
			VirtualMachineService.raise_metal_error(error)

		snapshot_id = self.get_snapshot_id(snapshot)
		# Metal reports the kernel it staged, which a concurrent kernel change can make newer.
		kernel = (snapshot.get("kernel") or {}).get("sha256") or kernel
		image_size_mib = self.get_positive_size(snapshot, "rootfs")
		# A VM disk never shrinks, so its volume can be larger than disk_mib. The warm image must hold the rootfs.
		if memory_snapshot and "disk_mib" not in (memory_snapshot_configuration or {}):
			shape["disk_mib"] = max(shape["disk_mib"], image_size_mib)

		image = frappe.get_doc(
			{
				"doctype": "Virtual Machine Image",
				"title": title,
				"image_type": image_type,
				"tenant_id": virtual_machine.tenant_id,
				"status": "Pending",
				"enabled": 1,
				"architecture": virtual_machine.architecture,
				"tags": [{"key": key, "value": value} for key, value in (tags or {}).items()],
				"is_termination_protected": int(is_termination_protected),
				"cache_image": int(cache_image),
				"memory_snapshot": int(memory_snapshot),
				"memory_snapshot_virtual_cpu_count": shape.get("virtual_cpu_count", 0),
				"memory_snapshot_memory_mib": shape.get("memory_mib", 0),
				"memory_snapshot_disk_mib": shape.get("disk_mib", 0),
				"image_object_key": f"images/{snapshot_id}/rootfs.img",
				"image_size_mib": image_size_mib,
				"kernel": kernel,
				"source_virtual_machine": virtual_machine.name,
				"source_server": virtual_machine.server,
			}
		)
		try:
			image.insert(set_name=snapshot_id)
		except Exception:
			self.delete_abandoned_snapshot(metal_client, snapshot_id)
			raise

		self.enqueue(snapshot_id)
		return snapshot_id

	def enqueue(
		self, image_name: str, *, queue: str = "default", timeout: int = TRANSFER_TIMEOUT_SECONDS
	) -> None:
		"""Enqueue one idempotent Machine image transfer."""
		frappe.enqueue(
			"atlas.vm.core.vm_image_transfer.transfer_machine_image",
			queue=queue,
			timeout=timeout,
			image_name=image_name,
			job_id=f"atlas||machine-image||{image_name}",
			deduplicate=True,
			enqueue_after_commit=True,
		)

	def transfer(self, image_name: str) -> None:
		"""Advance one transfer and record a visible failure."""
		image: VirtualMachineImage = frappe.get_doc("Virtual Machine Image", image_name)
		try:
			self.advance(image)
		except MetalClientError as error:
			if not error.retryable:
				self.fail(image, error)
				return
			# The pending-transfer job retries a host that is down or busy.
			image.db_set("transfer_error", str(error)[:1000])
		except (ObjectStorageError, MultipartUploadError, VirtualMachineImageTransferError) as error:
			self.fail(image, error)

	def fail(self, image: VirtualMachineImage, error: Exception) -> None:
		"""Mark the transfer failed and log why."""
		self.mark_failed(image, str(error))
		frappe.log_error(
			title=f"Machine image transfer failed for {image.name}",
			message=frappe.get_traceback(),
		)

	def advance(self, image: VirtualMachineImage) -> None:
		"""Move one Machine image transfer forward by one step."""
		server: MetalServer = frappe.get_doc(
			"Metal Server", self.require_value(image.source_server, "source server")
		)
		metal_client = MetalClient(server)
		settings: AtlasSettings = frappe.get_single("Atlas Settings")
		object_storage_client = settings.get_object_storage_client()
		multipart_upload = MultipartUploadService(image, object_storage_client)

		if image.image_sha256:
			self.finalize(image, metal_client, multipart_upload)
			return

		try:
			status = metal_client.get_snapshot(cast(str, image.name))
		except MetalClientError as error:
			if error.is_not_found:
				raise VirtualMachineImageTransferError(
					"Metal has no staged snapshot for this image"
				) from error
			raise

		state = status.get("state")
		if state == "completed":
			self.record_completed_upload(image, status)
		elif state == "failed":
			self.mark_failed(image, status.get("error") or "Metal reported an upload failure")
		elif state == "pending":
			self.start_upload(image, metal_client, multipart_upload)
		else:
			self.record_progress(image, status)

	def start_upload(
		self,
		image: VirtualMachineImage,
		metal_client: MetalClient,
		multipart_upload: MultipartUploadService,
	) -> None:
		"""Save retry identifiers before the Metal upload request."""
		image.status = "Uploading"
		image.transfer_progress = 0
		image.transfer_error = None
		multipart_upload.ensure_uploads(save=False)
		image.save()
		metal_client.start_snapshot_upload(cast(str, image.name), multipart_upload.get_upload_request())

	def finalize(
		self,
		image: VirtualMachineImage,
		metal_client: MetalClient,
		multipart_upload: MultipartUploadService,
	) -> None:
		"""Complete stored objects and remove the staged Metal snapshot."""
		self.update_status(image, "Completing")
		multipart_upload.complete_stored_uploads()
		self.update_status(image, "Cleaning")
		metal_client.delete_snapshot(cast(str, image.name))
		self.mark_available(image)

	@staticmethod
	def record_progress(image: VirtualMachineImage, status: dict[str, Any]) -> None:
		"""Store changed transfer progress."""
		percent = status.get("progress_percent")
		if isinstance(percent, int) and percent != image.transfer_progress:
			image.db_set("transfer_progress", max(0, min(100, percent)))

	def record_completed_upload(self, image: VirtualMachineImage, status: dict[str, Any]) -> None:
		"""Store the checksum and compressed size before finalization removes the snapshot."""
		image.image_sha256 = self.require_artifact_sha256(status, "rootfs")
		image.image_stored_size_mib = self.get_stored_size(status, "rootfs")
		image.status = "Completing"
		image.transfer_progress = 100
		image.transfer_error = None
		image.save()

	@staticmethod
	def require_artifact_sha256(status: dict[str, Any], artifact: str) -> str:
		"""Return one valid artifact SHA-256 value."""
		value = status.get(artifact)
		sha256 = value.get("sha256") if isinstance(value, dict) else None
		if not isinstance(sha256, str) or len(sha256) != 64:
			raise VirtualMachineImageTransferError(f"Metal returned an invalid {artifact} SHA-256")
		if any(character not in "0123456789abcdef" for character in sha256):
			raise VirtualMachineImageTransferError(f"Metal returned an invalid {artifact} SHA-256")
		return sha256

	@staticmethod
	def get_stored_size(status: dict[str, Any], artifact: str) -> int:
		"""Return the size the object store holds for one artifact, in MiB."""
		value = status.get(artifact)
		size_bytes = value.get("stored_size_bytes") if isinstance(value, dict) else None
		if not isinstance(size_bytes, int) or isinstance(size_bytes, bool) or size_bytes <= 0:
			raise VirtualMachineImageTransferError(f"Metal returned an invalid stored {artifact} size")
		return bytes_to_mib(size_bytes)

	@staticmethod
	def get_source_kernel(virtual_machine: VirtualMachine) -> str:
		"""Return the kernel that the VM boots, which a kernel record already stores."""
		kernel = virtual_machine.kernel or frappe.db.get_value(
			"Virtual Machine Image", virtual_machine.virtual_machine_image, "kernel"
		)
		if not kernel:
			frappe.throw(_("The image of Virtual Machine {0} has no kernel.").format(virtual_machine.name))
		return kernel

	@staticmethod
	def get_snapshot_id(response: dict[str, Any]) -> str:
		"""Return the valid snapshot identifier from Metal."""
		snapshot_id = response.get("id")
		if not isinstance(snapshot_id, str) or not snapshot_id:
			raise VirtualMachineImageTransferError("Metal returned an invalid snapshot ID")
		return snapshot_id

	@staticmethod
	def get_positive_size(response: dict[str, Any], artifact: str) -> int:
		"""Return one positive artifact size in MiB."""
		value = response.get(artifact)
		size_bytes = value.get("size_bytes") if isinstance(value, dict) else None
		if not isinstance(size_bytes, int) or isinstance(size_bytes, bool) or size_bytes <= 0:
			raise VirtualMachineImageTransferError(f"Metal returned an invalid {artifact} size")
		return bytes_to_mib(size_bytes)

	@staticmethod
	def require_value(value: str | None, label: str) -> str:
		"""Return one required transfer value."""
		if not value:
			raise VirtualMachineImageTransferError(f"Machine image has no {label}")
		return value

	@staticmethod
	def delete_abandoned_snapshot(metal_client: MetalClient, snapshot_id: str) -> None:
		"""Try to remove a snapshot after its Atlas insert fails."""
		try:
			metal_client.delete_snapshot(snapshot_id)
		except MetalClientError:
			frappe.log_error(
				title=f"Could not delete abandoned snapshot {snapshot_id}",
				message=frappe.get_traceback(),
			)

	@staticmethod
	def update_status(image: VirtualMachineImage, status: ImageStatus) -> None:
		"""Save one active transfer status."""
		image.status = status
		image.transfer_error = None
		image.save()

	@staticmethod
	def mark_available(image: VirtualMachineImage) -> None:
		"""Mark an image available and clear completed upload identifiers."""
		image.status = "Available"
		image.rootfs_multipart_upload_id = None
		image.transfer_error = None
		image.save()
		observe_image_creation(image, "available")

	@staticmethod
	def mark_failed(image: VirtualMachineImage, message: str) -> None:
		"""Store a transfer error without clearing retry identifiers."""
		image.status = "Failed"
		image.transfer_error = message[:1000]
		image.save()
		observe_image_creation(image, "failed")


def observe_image_creation(image: VirtualMachineImage, result: str) -> None:
	"""Record the time from the image request to its final status."""
	seconds = time_diff_in_seconds(now_datetime(), image.creation)
	observe("atlas_image_create_duration_seconds", seconds, result=result)


def enqueue_pending_virtual_machine_image_transfers() -> None:
	"""Resume Virtual Machine image transfers that did not finish."""
	names = frappe.get_all(
		"Virtual Machine Image",
		filters={
			"status": ["in", ["Pending", "Uploading", "Completing", "Cleaning"]],
		},
		pluck="name",
	)
	service = VirtualMachineImageTransferService()
	for name in names:
		service.enqueue(name)


@run_as_admin
def transfer_machine_image(image_name: str) -> None:
	"""Advance one queued Machine image transfer."""
	VirtualMachineImageTransferService().transfer(image_name)
