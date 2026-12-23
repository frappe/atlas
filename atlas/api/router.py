from __future__ import annotations

from atlas.api.core.base import Router
from atlas.api.core.docs import DocsConfig

API_PREFIX = "atlas"
API_VERSION = "1.0.0"

atlas_router = Router(
	prefix=API_PREFIX,
	name="Atlas",
	description="Tenant control plane for virtual machines, IP addresses, and images.",
	docs=DocsConfig(
		title="Atlas API",
		version=API_VERSION,
		description="Manage tenant virtual machines, public IP addresses, images, and webhooks in one Atlas region.",
	),
)

virtual_machine_group = atlas_router.subrouter(
	"virtual-machines",
	name="Virtual Machines",
	description="Create, manage, and terminate tenant virtual machines.",
	tag_kind="nav",
)

virtual_machines = virtual_machine_group.subrouter(
	"",
	name="VM Lifecycle",
	description="Create, read, and terminate virtual machines.",
	tag_parent="Virtual Machines",
)

virtual_machine_actions = virtual_machine_group.subrouter(
	"",
	name="VM Actions",
	description="Control virtual machine state and create snapshots and console tokens.",
	tag_parent="Virtual Machines",
)

virtual_machine_configuration = virtual_machine_group.subrouter(
	"",
	name="VM Configuration",
	description="Change virtual machine compute, storage, network, and guest settings.",
	tag_parent="Virtual Machines",
)

virtual_interface_group = atlas_router.subrouter(
	"virtual-interfaces",
	name="Virtual Interfaces",
	description="Give a process on a Metal host the network of a virtual machine.",
	tag_kind="nav",
)
virtual_interfaces = virtual_interface_group.subrouter(
	"",
	name="Interface Lifecycle",
	description="Create, read, and terminate Virtual Interfaces.",
	tag_parent="Virtual Interfaces",
)
virtual_interface_configuration = virtual_interface_group.subrouter(
	"",
	name="Interface Configuration",
	description="Change Virtual Interface network settings and termination protection.",
	tag_parent="Virtual Interfaces",
)
public_ips = atlas_router.subrouter(
	"public-ips",
	name="Public IP",
	description="Reserve, inspect, and release public IPs for one tenant.",
)

images = atlas_router.subrouter(
	"images",
	name="Images",
	description="Read and delete tenant virtual machine images.",
)

kernels = atlas_router.subrouter(
	"kernels",
	name="Kernels",
	description="List the kernels that a virtual machine can boot.",
)

hosts = atlas_router.subrouter(
	"hosts",
	name="Hosts",
	description="Read the Metal hosts that a tenant manages, control their power and change their tags. Tenant 0 also lists every host and grants people temporary SSH access through Warpgate.",
)

warpgate = atlas_router.subrouter(
	"warpgate",
	name="Warpgate",
	description="Close Warpgate sessions of a person. Tenant 0 only.",
)

dns_records = atlas_router.subrouter(
	"dns-records",
	name="DNS Records",
	description="Point regional service names to their private addresses. Tenant 0 only.",
)

investigations = atlas_router.subrouter(
	"investigations",
	name="Investigations",
	description="Hand a problem to the read-only investigator of the region and read its report. Tenant 0 only.",
)

beacon = atlas_router.subrouter(
	"beacon",
	name="Beacon",
	description="Serve the resource list that Beacon, the incident manager, monitors. Central only.",
)


def get_resource_location(collection: str, resource_id: str) -> str:
	"""Return the Location header value for one created resource."""
	return f"{atlas_router.prefix}/{collection}/{resource_id}"


def register_atlas_api() -> None:
	"""Import each module that registers Atlas API routes."""
	import atlas.api.routes.beacon
	import atlas.api.routes.dns_records
	import atlas.api.routes.hosts
	import atlas.api.routes.images
	import atlas.api.routes.investigations
	import atlas.api.routes.jwks
	import atlas.api.routes.kernels
	import atlas.api.routes.public_ips
	import atlas.api.routes.virtual_interfaces
	import atlas.api.routes.virtual_machines
	import atlas.api.routes.warpgate
	import atlas.api.routes.webhooks
