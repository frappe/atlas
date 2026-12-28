from __future__ import annotations

from typing import TYPE_CHECKING, Any

import frappe

from atlas.api.core.base import (
	ApiResult,
	ListQuery,
	Page,
	add_tag_filter,
	build_page,
	get_owned_document,
)
from atlas.api.core.docs import api_docs
from atlas.api.core.errors import ResourceConflict
from atlas.api.models import (
	CapacityUnavailableResponse,
	ChangeKernelPayload,
	ConsoleTokenPayload,
	ConsoleTokenResponse,
	CreateVirtualMachinePayload,
	DiskUpdatePayload,
	ImageResponse,
	MetadataReplacementPayload,
	NetworkUpdatePayload,
	PublicIPAssignmentPayload,
	ResizePayload,
	SnapshotPayload,
	SSHKeysReplacementPayload,
	TerminationProtectionPayload,
	VirtualMachineDetailResponse,
	VirtualMachineListResponse,
	VirtualMachineMetricsQuery,
	VirtualMachineMetricsResponse,
	VirtualMachineResponse,
)
from atlas.api.router import (
	get_resource_location,
	virtual_machine_actions,
	virtual_machine_configuration,
	virtual_machines,
)
from atlas.api.routes.images import get_owned_image
from atlas.atlas.core.tags import read_tags_for
from atlas.auth.identity import get_current_tenant_id
from atlas.vm.core.console_token import CONSOLE_TOKEN_TTL_SECONDS
from atlas.vm.core.vm_state import get_reported_state_rows
from atlas.vm.doctype.virtual_machine.virtual_machine import create as create_virtual_machine_request

if TYPE_CHECKING:
	from atlas.vm.doctype.virtual_machine.virtual_machine import VirtualMachine
	from atlas.vm.doctype.virtual_machine_image.virtual_machine_image import VirtualMachineImage


ACCEPTED_RESPONSE = {202: {"description": "The change is accepted. Poll the virtual machine route."}}
PUBLIC_IP_ATTACH_RESPONSES = {
	**ACCEPTED_RESPONSE,
	409: {"description": "A different address is attached, or no compatible shared allocation is available."},
}


def get_owned_virtual_machine(virtual_machine_id: str) -> VirtualMachine:
	"""Return one virtual machine that the request tenant owns."""
	return get_owned_document("Virtual Machine", virtual_machine_id)


def request_virtual_machine_power_state(
	virtual_machine_id: str, state: str
) -> ApiResult[VirtualMachineResponse]:
	"""Ask the host for one desired power state."""
	virtual_machine = get_owned_virtual_machine(virtual_machine_id)
	virtual_machine.set_power_state(state)
	return ApiResult(VirtualMachineResponse.from_document(virtual_machine), status=202)


@virtual_machines.post("")
@api_docs(
	request_example={
		"image_id": "8f1c2d3e4b5a6978",
		"cpu_millicores": 2000,
		"memory_mib": 2048,
		"disk_mib": 20480,
		"hostname": "worker-1",
		"ssh_keys": ["ssh-ed25519 AAAA"],
	},
	responses={
		202: {"description": "The virtual machine and its public IP intents are stored."},
		503: {
			"description": (
				"The virtual machine was not placed. `error.code` is `out_of_capacity` when no host "
				"can hold it, which needs more capacity in the region, `capacity_unknown` when a host "
				"sent no recent capacity sample, for example while Atlas updates, or `placement_busy` "
				"when every candidate host was held by another placement. The last 2 only need a "
				"retry and carry `Retry-After` in seconds. `affinity_unsatisfied` means that no "
				"host with room meets the affinity rules of the VM."
			),
			"model": CapacityUnavailableResponse,
			"headers": {
				"Retry-After": {
					"description": "Seconds to wait before retrying a `capacity_unknown` or `placement_busy` response.",
					"schema": {"type": "integer"},
				}
			},
		},
	},
)
def create_virtual_machine(
	payload: CreateVirtualMachinePayload,
) -> ApiResult[VirtualMachineResponse]:
	"""Create VM.

	Creates a tenant VM from an image and requests the specified compute, disk, network, and guest configuration. Only tenant 0 can set `is_privileged`, which lets the VM reach every tenant through the mesh.

	Set `is_termination_protected` to refuse deletion of the new VM. The termination protection route changes it later.

	Use `tags` to label the VM, for example, `{"role": "cargo-server"}`. `placement_rules` limits the Metal Servers for the VM by host tags and by the tags of other VMs on the host. Atlas Settings selects whether a VM that no host with room can satisfy fails with `affinity_unsatisfied` or goes to any host.
	"""
	image = get_owned_image(payload.image_id)
	request = payload.to_domain_request(get_current_tenant_id(), image.name)
	result = create_virtual_machine_request(request)

	virtual_machine: VirtualMachine = frappe.get_doc("Virtual Machine", result["name"])

	return ApiResult(
		VirtualMachineResponse.from_document(virtual_machine),
		status=202,
		headers={
			"Location": get_resource_location("virtual-machines", virtual_machine.name),
		},
	)


@virtual_machines.get("")
@api_docs()
def list_virtual_machines(query: ListQuery) -> Page[VirtualMachineListResponse]:
	"""List VMs.

	Returns one page of tenant VM records in newest-first order, with the state each host last reported. This request does not contact the host.
	"""
	filters: dict[str, Any] = {"tenant_id": get_current_tenant_id()}
	if not add_tag_filter("Virtual Machine", query, filters):
		return build_page([], query)

	rows: list[VirtualMachine] = frappe.get_list(
		"Virtual Machine",
		filters=filters,
		fields=[
			"name",
			"tenant_id",
			"virtual_machine_image",
			"architecture",
			"cpu_millicores",
			"memory_mib",
			"disk_mib",
			"sleep_after_idle_seconds",
			"deep_sleep_after_idle_seconds",
			"coma_after_idle_seconds",
			"is_burstable",
			"baseline_cpu_millicores",
			"sliding_window_minutes",
			"is_draft",
			"is_terminating",
			"is_termination_protected",
			"active_migration",
			"creation",
		],
		order_by="creation desc",
		offset=query.offset,
		limit=query.fetch_limit,
	)
	names = [row.name for row in rows]
	states = get_reported_state_rows(names)
	tags = read_tags_for("Virtual Machine", names)
	return build_page(
		[
			VirtualMachineListResponse.from_document_and_state(row, states.get(row.name), tags[row.name])
			for row in rows
		],
		query,
	)


@virtual_machines.get("<virtual_machine_id>")
@api_docs()
def get_virtual_machine(virtual_machine_id: str) -> VirtualMachineDetailResponse:
	"""Get VM.

	Returns the stored VM record together with its desired state and current state.
	"""
	virtual_machine = get_owned_virtual_machine(virtual_machine_id)
	information = virtual_machine.get_metal_vm_info()
	return VirtualMachineDetailResponse.from_document_and_metal(virtual_machine, information)


@virtual_machines.get("<virtual_machine_id>/metrics")
@api_docs()
def get_virtual_machine_metrics(
	virtual_machine_id: str, query: VirtualMachineMetricsQuery
) -> VirtualMachineMetricsResponse:
	"""Get VM metrics history."""
	virtual_machine = get_owned_virtual_machine(virtual_machine_id)
	metrics = virtual_machine.get_metal_vm_metrics(
		start=query.start, end=query.end, max_samples=query.max_samples
	)
	return VirtualMachineMetricsResponse.from_metrics(virtual_machine_id, metrics)


@virtual_machines.delete("<virtual_machine_id>")
@api_docs(
	responses={202: {"description": "Termination started. Poll the virtual machine route."}},
)
def delete_virtual_machine(virtual_machine_id: str) -> ApiResult[VirtualMachineResponse]:
	"""Delete VM.

	Starts VM termination and detaches its public IP address without releasing the tenant reservation. Poll the VM until cleanup removes the record and this route returns 404.

	A VM with `is_termination_protected` returns `400`. Clear the protection first.
	"""
	virtual_machine = get_owned_virtual_machine(virtual_machine_id)
	virtual_machine.terminate()
	return ApiResult(VirtualMachineResponse.from_document(virtual_machine), status=202)


@virtual_machine_actions.post("<virtual_machine_id>/actions/start")
@api_docs(
	responses={202: {"description": "The request is accepted. Poll the virtual machine route."}},
)
def start_virtual_machine(virtual_machine_id: str) -> ApiResult[VirtualMachineResponse]:
	"""Start VM.

	Requests the running state. Poll the VM route to observe completion.
	"""
	return request_virtual_machine_power_state(virtual_machine_id, "running")


@virtual_machine_actions.post("<virtual_machine_id>/actions/stop")
@api_docs(
	responses={202: {"description": "The request is accepted. Poll the virtual machine route."}},
)
def stop_virtual_machine(virtual_machine_id: str) -> ApiResult[VirtualMachineResponse]:
	"""Stop VM.

	Requests the stopped state. Poll the VM route to observe completion.
	"""
	return request_virtual_machine_power_state(virtual_machine_id, "stopped")


@virtual_machine_actions.post("<virtual_machine_id>/actions/pause")
@api_docs(
	responses={202: {"description": "The request is accepted. Poll the virtual machine route."}},
)
def pause_virtual_machine(virtual_machine_id: str) -> ApiResult[VirtualMachineResponse]:
	"""Pause VM.

	Pauses the VM without stopping it. Poll the VM route to observe completion.
	"""
	return request_virtual_machine_power_state(virtual_machine_id, "paused")


@virtual_machine_actions.post("<virtual_machine_id>/actions/resume")
@api_docs(
	responses={202: {"description": "The request is accepted. Poll the virtual machine route."}},
)
def resume_virtual_machine(virtual_machine_id: str) -> ApiResult[VirtualMachineResponse]:
	"""Resume VM.

	Returns a paused VM to the running state. Poll the VM route to observe completion.
	"""
	return request_virtual_machine_power_state(virtual_machine_id, "running")


@virtual_machine_actions.post("<virtual_machine_id>/actions/restart")
@api_docs(
	responses={202: {"description": "The request is accepted. Poll the virtual machine route."}},
)
def restart_virtual_machine(virtual_machine_id: str) -> ApiResult[VirtualMachineResponse]:
	"""Restart VM.

	Requests an in-place restart. Poll the VM route to observe completion.
	"""
	virtual_machine = get_owned_virtual_machine(virtual_machine_id)
	virtual_machine.reboot()
	return ApiResult(VirtualMachineResponse.from_document(virtual_machine), status=202)


@virtual_machine_actions.post("<virtual_machine_id>/actions/enable-rescue-mode")
@api_docs(
	responses={
		**ACCEPTED_RESPONSE,
		409: {"description": "No rescue image is configured."},
	},
)
def enable_virtual_machine_rescue_mode(virtual_machine_id: str) -> ApiResult[VirtualMachineResponse]:
	"""Enable rescue mode.

	`is_rescue_mode_enabled` turns true now. The next restart boots the rescue image and attaches the VM disk as `/dev/vdb`. `is_in_rescue_mode` turns true after that boot. Rescue mode then blocks every change except a disk resize, a snapshot of the VM disk, a restart, power changes, and deletion.
	"""
	virtual_machine = get_owned_virtual_machine(virtual_machine_id)
	virtual_machine.enable_rescue_mode()
	return ApiResult(VirtualMachineResponse.from_document(virtual_machine), status=202)


@virtual_machine_actions.post("<virtual_machine_id>/actions/change-kernel")
@api_docs(
	responses={
		**ACCEPTED_RESPONSE,
		400: {"description": "The kernel architecture differs from the VM."},
		404: {"description": "The VM or the kernel does not exist."},
	},
)
def change_virtual_machine_kernel(
	virtual_machine_id: str, payload: ChangeKernelPayload
) -> ApiResult[VirtualMachineResponse]:
	"""Change the kernel.

	The VM restarts on the new kernel and loses its memory state. `kernel_id` in the VM response shows the new kernel. New Ubuntu 24.04 and 26.04 images install the matching `linux-modules-<version>` package on boot. On an older image, install it in the guest first. Without it, the guest cannot load modules, and Docker or eBPF can stop working.
	"""
	virtual_machine = get_owned_virtual_machine(virtual_machine_id)
	virtual_machine.change_kernel(payload.kernel_id)
	return ApiResult(VirtualMachineResponse.from_document(virtual_machine), status=202)


@virtual_machine_actions.post("<virtual_machine_id>/actions/disable-rescue-mode")
@api_docs(responses=ACCEPTED_RESPONSE)
def disable_virtual_machine_rescue_mode(virtual_machine_id: str) -> ApiResult[VirtualMachineResponse]:
	"""Disable rescue mode.

	`is_rescue_mode_enabled` turns false now. The next restart boots the VM disk and removes the rescue disk. `is_in_rescue_mode` turns false after that boot.
	"""
	virtual_machine = get_owned_virtual_machine(virtual_machine_id)
	virtual_machine.disable_rescue_mode()
	return ApiResult(VirtualMachineResponse.from_document(virtual_machine), status=202)


@virtual_machine_actions.post("<virtual_machine_id>/actions/resize")
@api_docs(
	request_example={"cpu_millicores": 4000, "memory_mib": 8192, "disk_mib": 40960},
	responses={
		**ACCEPTED_RESPONSE,
		503: {
			"description": (
				"No host can hold the new shape. `error.code` is `out_of_capacity`, `capacity_unknown` or "
				"`placement_busy`."
			),
			"model": CapacityUnavailableResponse,
		},
	},
)
def resize_virtual_machine(
	virtual_machine_id: str, payload: ResizePayload
) -> ApiResult[VirtualMachineResponse]:
	"""Resize VM.

	Changes CPU, memory, disk, idle shutdown, or CPU burst. Omitted fields keep their current value. The disk only grows.

	Stop the VM before changing CPU, memory, or disk. Atlas resizes in place or migrates it. Idle and CPU burst changes work in any VM state. `0` disables idle shutdown. A burstable VM without a baseline gets 20% of its CPU, and without a sliding window gets 60 minutes. A CPU below the baseline is rejected.
	"""
	virtual_machine = get_owned_virtual_machine(virtual_machine_id)
	virtual_machine.resize(**payload.model_dump(exclude_none=True))
	return ApiResult(VirtualMachineResponse.from_document(virtual_machine), status=202)


@virtual_machine_actions.post("<virtual_machine_id>/actions/snapshot")
@api_docs(
	request_example={
		"title": "worker-1 golden",
		"image_type": "machine",
		"cache_image": False,
		"memory_snapshot": False,
		"memory_snapshot_configuration": {"virtual_cpu_count": 2, "memory_mib": 4096},
		"is_termination_protected": False,
		"tags": {"purpose": "pilot"},
	},
	responses={201: {"description": "The Machine image record is created."}},
)
def create_virtual_machine_snapshot(
	virtual_machine_id: str, payload: SnapshotPayload
) -> ApiResult[ImageResponse]:
	"""Create snapshot.

	Creates a reusable Machine image from the current VM disk. The new image belongs to the same tenant.

	If `memory_snapshot` is true, Atlas also records the VM shape for compatible warm starts. Only tenant 0 can set `image_type` to `system`, which shares the image with every tenant, and only tenant 0 can set `cache_image` and `memory_snapshot`. These values cannot change after creation.

	Use `memory_snapshot_configuration` to record a different shape. Each absent value keeps the source VM value. The request needs `memory_snapshot`.

	Set `is_termination_protected` to refuse deletion of the new image. A `system` image is always protected.

	Use tags to label the image and filter it later, for example, `{"purpose": "pilot"}` and `?tag=purpose:pilot`.
	"""
	virtual_machine = get_owned_virtual_machine(virtual_machine_id)
	image_name = virtual_machine.create_machine_image(
		payload.title.strip(),
		image_type=payload.image_type,
		cache_image=payload.cache_image,
		memory_snapshot=payload.memory_snapshot,
		memory_snapshot_configuration=payload.memory_snapshot_configuration.model_dump(exclude_none=True),
		is_termination_protected=payload.is_termination_protected,
		tags=payload.tags,
	)
	image: VirtualMachineImage = frappe.get_doc("Virtual Machine Image", image_name)

	return ApiResult(
		ImageResponse.from_document(image),
		status=201,
		headers={"Location": get_resource_location("images", image.name)},
	)


@virtual_machine_actions.post("<virtual_machine_id>/actions/console-token")
@api_docs(
	request_example={"mode": "tty"},
	responses={200: {"description": "A single-use console token."}},
)
def create_virtual_machine_console_token(
	virtual_machine_id: str, payload: ConsoleTokenPayload
) -> ConsoleTokenResponse:
	"""Create console token.

	Returns a single-use token for the TTY or SSH console. The token expires after 30 seconds. When the region has a public console, `console_url` opens it in a browser. Otherwise, use the token with the Atlas realtime server.
	"""
	virtual_machine = get_owned_virtual_machine(virtual_machine_id)
	connection = virtual_machine.get_console_token(payload.mode)
	return ConsoleTokenResponse(
		token=connection["token"],
		mode=payload.mode,
		expires_in=CONSOLE_TOKEN_TTL_SECONDS,
		console_url=connection.get("console_url"),
	)


@virtual_machine_configuration.patch("<virtual_machine_id>/termination-protection")
@api_docs(
	request_example={"enabled": True},
	responses=ACCEPTED_RESPONSE,
)
def update_virtual_machine_termination_protection(
	virtual_machine_id: str, payload: TerminationProtectionPayload
) -> ApiResult[VirtualMachineResponse]:
	"""Update termination protection.

	Sets or clears termination protection. Termination and deletion of a protected VM are refused until a later request clears it.
	"""
	virtual_machine = get_owned_virtual_machine(virtual_machine_id)
	virtual_machine.set_termination_protection(payload.enabled)
	return ApiResult(VirtualMachineResponse.from_document(virtual_machine), status=202)


@virtual_machine_configuration.patch("<virtual_machine_id>/disk")
@api_docs(
	request_example={"disk_mib": 40960, "disk_throughput_mibps": 100},
	responses={
		**ACCEPTED_RESPONSE,
		409: {"description": "The host has no room. `error.code` is `insufficient_capacity`."},
	},
)
def update_virtual_machine_disk(
	virtual_machine_id: str, payload: DiskUpdatePayload
) -> ApiResult[VirtualMachineResponse]:
	"""Update disk in-place.

	Works while the VM runs. The disk only grows, and `0` removes a limit. A full host returns `409 insufficient_capacity`. Stop the VM and use resize to move it.
	"""
	virtual_machine = get_owned_virtual_machine(virtual_machine_id)
	virtual_machine.update_disk(payload.to_domain_changes())
	return ApiResult(VirtualMachineResponse.from_document(virtual_machine), status=202)


@virtual_machine_configuration.patch("<virtual_machine_id>/network")
@api_docs(
	request_example={
		"firewall": {
			"enabled": True,
			"inbound": [{"protocol": "tcp", "ports": "22", "cidrs": ["203.0.113.0/24"]}],
		}
	},
	responses=ACCEPTED_RESPONSE,
)
def update_virtual_machine_network(
	virtual_machine_id: str, payload: NetworkUpdatePayload
) -> ApiResult[VirtualMachineResponse]:
	"""Update network.

	Changes IPv4 internet access, WireGuard gateway access, network throughput limits, or firewall fields. `ipv4_internet_access` reaches the IPv4 internet through host NAT, and a public IPv4 address needs it. A public IPv6 address brings its own internet path.
	"""
	virtual_machine = get_owned_virtual_machine(virtual_machine_id)
	virtual_machine.update_network(payload.model_dump(exclude_unset=True, exclude_none=True))
	return ApiResult(VirtualMachineResponse.from_document(virtual_machine), status=202)


@virtual_machine_configuration.put("<virtual_machine_id>/ssh-keys")
@api_docs(
	request_example={"ssh_keys": ["ssh-ed25519 AAAA"]},
	responses=ACCEPTED_RESPONSE,
)
def replace_virtual_machine_ssh_keys(
	virtual_machine_id: str, payload: SSHKeysReplacementPayload
) -> ApiResult[VirtualMachineResponse]:
	"""Replace SSH keys.

	Replaces the complete authorized SSH key list. Keys that are not in the request are removed.
	"""
	virtual_machine = get_owned_virtual_machine(virtual_machine_id)
	virtual_machine.replace_ssh_keys(payload.ssh_keys)
	return ApiResult(VirtualMachineResponse.from_document(virtual_machine), status=202)


@virtual_machine_configuration.put("<virtual_machine_id>/metadata")
@api_docs(
	request_example={"metadata": {"environment": "production"}},
	responses=ACCEPTED_RESPONSE,
)
def replace_virtual_machine_metadata(
	virtual_machine_id: str, payload: MetadataReplacementPayload
) -> ApiResult[VirtualMachineResponse]:
	"""Replace metadata.

	Replaces the complete custom metadata map. Entries that are not in the request are removed.
	"""
	virtual_machine = get_owned_virtual_machine(virtual_machine_id)
	virtual_machine.replace_metadata(payload.metadata)
	return ApiResult(VirtualMachineResponse.from_document(virtual_machine), status=202)


@virtual_machine_configuration.put("<virtual_machine_id>/public-ipv4")
@api_docs(
	request_example={"public_ip": "auto"},
	responses=PUBLIC_IP_ATTACH_RESPONSES,
)
def attach_virtual_machine_public_ipv4(
	virtual_machine_id: str, payload: PublicIPAssignmentPayload
) -> ApiResult[VirtualMachineResponse]:
	"""Attach public IPv4.

	Attaches an automatic allocation or one direct allocation that the tenant reserved.
	"""
	virtual_machine = get_owned_virtual_machine(virtual_machine_id)
	virtual_machine.attach_public_ip(4, payload.public_ip)
	return ApiResult(VirtualMachineResponse.from_document(virtual_machine), status=202)


@virtual_machine_configuration.delete("<virtual_machine_id>/public-ipv4")
@api_docs(responses=ACCEPTED_RESPONSE)
def detach_virtual_machine_public_ipv4(
	virtual_machine_id: str,
) -> ApiResult[VirtualMachineResponse]:
	"""Detach public IPv4.

	Detaches the public IPv4 allocation. A reserved allocation stays with the tenant.
	"""
	virtual_machine = get_owned_virtual_machine(virtual_machine_id)
	virtual_machine.detach_public_ip(4)
	return ApiResult(VirtualMachineResponse.from_document(virtual_machine), status=202)


@virtual_machine_configuration.put("<virtual_machine_id>/public-ipv6")
@api_docs(request_example={"public_ip": "auto"}, responses=PUBLIC_IP_ATTACH_RESPONSES)
def attach_virtual_machine_public_ipv6(
	virtual_machine_id: str, payload: PublicIPAssignmentPayload
) -> ApiResult[VirtualMachineResponse]:
	"""Attach public IPv6.

	Attaches automatic direct or routed IPv6, or one direct allocation that the tenant reserved.
	"""
	virtual_machine = get_owned_virtual_machine(virtual_machine_id)
	virtual_machine.attach_public_ip(6, payload.public_ip)
	return ApiResult(VirtualMachineResponse.from_document(virtual_machine), status=202)


@virtual_machine_configuration.delete("<virtual_machine_id>/public-ipv6")
@api_docs(responses=ACCEPTED_RESPONSE)
def detach_virtual_machine_public_ipv6(
	virtual_machine_id: str,
) -> ApiResult[VirtualMachineResponse]:
	"""Detach public IPv6.

	Detaches direct or routed IPv6. A new routed attach can use a different address.
	"""
	virtual_machine = get_owned_virtual_machine(virtual_machine_id)
	virtual_machine.detach_public_ip(6)
	return ApiResult(VirtualMachineResponse.from_document(virtual_machine), status=202)
