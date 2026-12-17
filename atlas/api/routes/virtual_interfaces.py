from __future__ import annotations

from typing import TYPE_CHECKING, Any, cast

import frappe

from atlas.api.core.base import ApiResult, ListQuery, Page, add_tag_filter, build_page, get_owned_document
from atlas.api.core.docs import api_docs
from atlas.api.models import (
	CreateVirtualInterfacePayload,
	NetworkUpdatePayload,
	PublicIPAssignmentPayload,
	TerminationProtectionPayload,
	VirtualInterfaceDetailResponse,
	VirtualInterfaceResponse,
)
from atlas.api.router import get_resource_location, virtual_interface_configuration, virtual_interfaces
from atlas.atlas.core.tags import read_tags_for
from atlas.auth.identity import get_current_tenant_id
from atlas.vm.core.virtual_interface_service import VirtualInterfaceService

if TYPE_CHECKING:
	from atlas.metal_server.doctype.metal_server.metal_server import MetalServer
	from atlas.vm.doctype.virtual_interface.virtual_interface import VirtualInterface


ACCEPTED_RESPONSE = {202: {"description": "The change is accepted. Poll the Virtual Interface route."}}
PUBLIC_IP_ATTACH_RESPONSES = {
	**ACCEPTED_RESPONSE,
	409: {"description": "A different address is attached, or no compatible shared allocation is available."},
}


def get_owned_virtual_interface(virtual_interface_id: str) -> VirtualInterface:
	"""Return one Virtual Interface that the request tenant owns."""
	return get_owned_document("Virtual Interface", virtual_interface_id)


@virtual_interfaces.post("")
@api_docs(
	request_example={
		"host_id": "01a0f3e4-a305-77e1-9e93-18b07224f795",
		"firewall": {
			"enabled": True,
			"inbound": [{"protocol": "tcp", "ports": "5432", "cidrs": ["fdaa:1::/64"]}],
		},
		"tags": {"role": "postgres"},
	},
	responses={
		202: {"description": "The request is accepted. Poll the Virtual Interface route."},
		404: {"description": "The host does not exist, or the tenant does not manage it."},
		409: {"description": "The host does not run, or Atlas still sets it up."},
	},
)
def create_virtual_interface(payload: CreateVirtualInterfacePayload) -> ApiResult[VirtualInterfaceResponse]:
	"""Create Virtual Interface.

	Gives a process on a host that the tenant manages the network of a VM: a mesh address, routes, a firewall, throughput limits and public IP addresses. Atlas does not run the process. Run it in the network namespace `/run/netns/<id>`, for example with systemd `NetworkNamespacePath`.

	Only tenant 0 can set `is_privileged`, which lets the process reach every tenant through the mesh.
	"""
	server: MetalServer = get_owned_document("Metal Server", payload.host_id)
	result = VirtualInterfaceService.create(
		cast(str, server.name), get_current_tenant_id(), payload.to_domain_request()
	)

	interface: VirtualInterface = frappe.get_doc("Virtual Interface", result["name"])
	return ApiResult(
		VirtualInterfaceResponse.from_document(interface),
		status=202,
		headers={"Location": get_resource_location("virtual-interfaces", interface.name)},
	)


@virtual_interfaces.get("")
@api_docs()
def list_virtual_interfaces(query: ListQuery) -> Page[VirtualInterfaceResponse]:
	"""List Virtual Interfaces.

	Returns one page in newest-first order, with the state each host last reported. This request does not contact the host.
	"""
	filters: dict[str, Any] = {"tenant_id": get_current_tenant_id()}
	if not add_tag_filter("Virtual Interface", query, filters):
		return build_page([], query)

	rows: list[VirtualInterface] = frappe.get_list(
		"Virtual Interface",
		filters=filters,
		fields=[
			"name",
			"tenant_id",
			"server",
			"current_state",
			"is_draft",
			"is_terminating",
			"is_privileged",
			"is_termination_protected",
			"creation",
		],
		order_by="creation desc",
		offset=query.offset,
		limit=query.fetch_limit,
	)
	tags = read_tags_for("Virtual Interface", [row.name for row in rows])
	return build_page([VirtualInterfaceResponse.from_document(row, tags[row.name]) for row in rows], query)


@virtual_interfaces.get("<virtual_interface_id>")
@api_docs()
def get_virtual_interface(virtual_interface_id: str) -> VirtualInterfaceDetailResponse:
	"""Get Virtual Interface.

	Returns the stored record together with its live network from the host.
	"""
	interface = get_owned_virtual_interface(virtual_interface_id)
	return VirtualInterfaceDetailResponse.from_document_and_metal(interface, interface.get_metal_vm_info())


@virtual_interfaces.delete("<virtual_interface_id>")
@api_docs(
	responses={
		202: {"description": "Termination started. Poll the Virtual Interface route."},
		409: {"description": "The Virtual Interface is termination protected."},
	}
)
def delete_virtual_interface(virtual_interface_id: str) -> ApiResult[VirtualInterfaceResponse]:
	"""Delete Virtual Interface.

	Removes the network and both namespaces, and detaches its public IP addresses without releasing the tenant reservation. Stop the processes in the namespace first, because a process that stays loses its network. Poll until this route returns 404.

	A Virtual Interface with `is_termination_protected` returns `409`. Clear the protection first.
	"""
	interface = get_owned_virtual_interface(virtual_interface_id)
	interface.terminate()
	return ApiResult(VirtualInterfaceResponse.from_document(interface), status=202)


@virtual_interface_configuration.patch("<virtual_interface_id>/termination-protection")
@api_docs(request_example={"enabled": True}, responses=ACCEPTED_RESPONSE)
def update_virtual_interface_termination_protection(
	virtual_interface_id: str, payload: TerminationProtectionPayload
) -> ApiResult[VirtualInterfaceResponse]:
	"""Update termination protection.

	Sets or clears termination protection. Deletion of a protected Virtual Interface is refused until a later request clears it.
	"""
	interface = get_owned_virtual_interface(virtual_interface_id)
	interface.set_termination_protection(payload.enabled)
	return ApiResult(VirtualInterfaceResponse.from_document(interface), status=202)


@virtual_interface_configuration.patch("<virtual_interface_id>/network")
@api_docs(
	request_example={
		"firewall": {
			"enabled": True,
			"inbound": [{"protocol": "tcp", "ports": "5432", "cidrs": ["fdaa:1::/64"]}],
		}
	},
	responses=ACCEPTED_RESPONSE,
)
def update_virtual_interface_network(
	virtual_interface_id: str, payload: NetworkUpdatePayload
) -> ApiResult[VirtualInterfaceResponse]:
	"""Update network.

	Changes IPv4 internet access, WireGuard gateway access, network throughput limits, or firewall fields, the same as for a VM.
	"""
	interface = get_owned_virtual_interface(virtual_interface_id)
	interface.update_network(payload.model_dump(exclude_unset=True, exclude_none=True))
	return ApiResult(VirtualInterfaceResponse.from_document(interface), status=202)


@virtual_interface_configuration.put("<virtual_interface_id>/public-ipv4")
@api_docs(request_example={"public_ip": "auto"}, responses=PUBLIC_IP_ATTACH_RESPONSES)
def attach_virtual_interface_public_ipv4(
	virtual_interface_id: str, payload: PublicIPAssignmentPayload
) -> ApiResult[VirtualInterfaceResponse]:
	"""Attach public IPv4.

	Attaches an automatic allocation or one direct allocation that the tenant reserved.
	"""
	interface = get_owned_virtual_interface(virtual_interface_id)
	interface.attach_public_ip(4, payload.public_ip)
	return ApiResult(VirtualInterfaceResponse.from_document(interface), status=202)


@virtual_interface_configuration.delete("<virtual_interface_id>/public-ipv4")
@api_docs(responses=ACCEPTED_RESPONSE)
def detach_virtual_interface_public_ipv4(virtual_interface_id: str) -> ApiResult[VirtualInterfaceResponse]:
	"""Detach public IPv4.

	Detaches the public IPv4 allocation. A reserved allocation stays with the tenant.
	"""
	interface = get_owned_virtual_interface(virtual_interface_id)
	interface.detach_public_ip(4)
	return ApiResult(VirtualInterfaceResponse.from_document(interface), status=202)


@virtual_interface_configuration.put("<virtual_interface_id>/public-ipv6")
@api_docs(request_example={"public_ip": "auto"}, responses=PUBLIC_IP_ATTACH_RESPONSES)
def attach_virtual_interface_public_ipv6(
	virtual_interface_id: str, payload: PublicIPAssignmentPayload
) -> ApiResult[VirtualInterfaceResponse]:
	"""Attach public IPv6.

	Attaches automatic direct or routed IPv6, or one direct allocation that the tenant reserved. A direct IPv6 block larger than one address is not supported.
	"""
	interface = get_owned_virtual_interface(virtual_interface_id)
	interface.attach_public_ip(6, payload.public_ip)
	return ApiResult(VirtualInterfaceResponse.from_document(interface), status=202)


@virtual_interface_configuration.delete("<virtual_interface_id>/public-ipv6")
@api_docs(responses=ACCEPTED_RESPONSE)
def detach_virtual_interface_public_ipv6(virtual_interface_id: str) -> ApiResult[VirtualInterfaceResponse]:
	"""Detach public IPv6.

	Detaches the public IPv6 allocation. A reserved allocation stays with the tenant.
	"""
	interface = get_owned_virtual_interface(virtual_interface_id)
	interface.detach_public_ip(6)
	return ApiResult(VirtualInterfaceResponse.from_document(interface), status=202)
