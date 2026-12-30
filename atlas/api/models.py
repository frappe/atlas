from __future__ import annotations

import json
from dataclasses import asdict
from datetime import datetime
from typing import TYPE_CHECKING, Annotated, Any, Literal, Self
from zoneinfo import ZoneInfo

import frappe
from frappe.utils import get_datetime, get_system_timezone
from pydantic import (
	AnyHttpUrl,
	AwareDatetime,
	BaseModel,
	ConfigDict,
	Discriminator,
	Field,
	RootModel,
	StringConstraints,
	Tag,
	model_validator,
)

from atlas.api.core.base import ListQuery, PatchPayload, StrictModel
from atlas.api.core.errors import ApiErrorField
from atlas.atlas.core.dns_providers import HealthCheck
from atlas.atlas.core.mesh_address import MAXIMUM_SUBNET_ID
from atlas.atlas.core.tags import (
	MAXIMUM_TAG_KEY_LENGTH,
	MAXIMUM_TAG_VALUE_LENGTH,
	MAXIMUM_TAGS,
	read_tags,
	read_tags_for,
)
from atlas.vm.core.models import (
	DEFAULT_ROUTES,
	IPV4_INTERNET_DESTINATION,
	MAXIMUM_CPU_MILLICORES,
	MAXIMUM_FIREWALL_PREFIXES,
	MAXIMUM_SLEEP_OFFLOAD_SECONDS,
	MAXIMUM_SLIDING_WINDOW_MINUTES,
	MINIMUM_CPU_MILLICORES,
	CPUBurst,
	FirewallConfiguration,
	FirewallRule,
	MetalRecordCreateRequest,
	VirtualMachineCreateRequest,
	validate_sleep_times,
)
from atlas.vm.core.placement.affinity import AffinityOperator, AffinityResource, AffinityRules

if TYPE_CHECKING:
	from atlas.metal_server.doctype.metal_server.metal_server import MetalServer
	from atlas.metal_server.doctype.public_ip_allocation.public_ip_allocation import (
		PublicIPAllocation,
	)
	from atlas.operations.doctype.investigation.investigation import Investigation
	from atlas.vm.core.metal_models import MetalVirtualMachine, MetalVirtualMachineMetrics
	from atlas.vm.core.metal_record_document import MetalRecordDocument
	from atlas.vm.doctype.virtual_interface.virtual_interface import VirtualInterface
	from atlas.vm.doctype.virtual_machine.virtual_machine import VirtualMachine
	from atlas.vm.doctype.virtual_machine_image.virtual_machine_image import VirtualMachineImage

TagMap = Annotated[
	dict[
		Annotated[str, StringConstraints(max_length=MAXIMUM_TAG_KEY_LENGTH)],
		Annotated[str, StringConstraints(max_length=MAXIMUM_TAG_VALUE_LENGTH)],
	],
	Field(max_length=MAXIMUM_TAGS, description="Resource tags as key-value pairs."),
]
FirewallProtocol = Literal["any", "tcp", "udp", "icmp"]
BLOCKED_PORTS_DESCRIPTION = "Ports or inclusive ranges dropped for TCP and UDP in both directions, even when the firewall is disabled."
Architecture = Literal["amd64", "arm64"]
ImageType = Literal["system", "machine"]
PublicIPStatus = Literal["available", "reserved", "attaching", "attached", "detaching"]
ImageStatus = Literal[
	"pending",
	"snapshotting",
	"uploading",
	"completing",
	"cleaning",
	"available",
	"failed",
	"deleting",
	"archived",
]
AUTO_IP_ALLOCATION = "auto"


class OutOfCapacityError(BaseModel):
	"""No host can accept the VM. The fleet needs more capacity."""

	code: Literal["out_of_capacity"] = Field(description="Stable machine-readable error code.")
	message: str = Field(description="Safe description of the failure.")
	fields: list[ApiErrorField] = Field(description="Invalid request fields, or an empty list.")


class CapacityUnknownError(BaseModel):
	"""A host sent no recent capacity sample, for example while Atlas updates.

	The fleet may have room. Retry after the `Retry-After` header.
	"""

	code: Literal["capacity_unknown"] = Field(description="Stable machine-readable error code.")
	message: str = Field(description="Safe description of the failure.")
	fields: list[ApiErrorField] = Field(description="Invalid request fields, or an empty list.")


class PlacementBusyError(BaseModel):
	"""Every candidate host was held by another placement.

	The fleet has room. Retry at once, guided by the `Retry-After` header.
	"""

	code: Literal["placement_busy"] = Field(description="Stable machine-readable error code.")
	message: str = Field(description="Safe description of the failure.")
	fields: list[ApiErrorField] = Field(description="Invalid request fields, or an empty list.")


class AffinityUnsatisfiedError(BaseModel):
	"""No host with room meets the affinity rules of the VM."""

	code: Literal["affinity_unsatisfied"] = Field(description="Stable machine-readable error code.")
	message: str = Field(description="Safe description of the failure.")
	fields: list[ApiErrorField] = Field(description="Invalid request fields, or an empty list.")


CapacityError = Annotated[
	OutOfCapacityError | CapacityUnknownError | PlacementBusyError | AffinityUnsatisfiedError,
	Field(discriminator="code"),
]


class CapacityUnavailableResponse(BaseModel):
	"""The JSON body of a 503 from virtual machine creation.

	`error.code` separates a fleet that is full from one that is only busy, so a
	caller can retry a busy placement at once and escalate a full one.
	"""

	error: CapacityError = Field(description="Capacity failure details.")


def to_unix_timestamp(value: str | datetime) -> int:
	"""Convert one API time value to Unix seconds."""
	moment = get_datetime(value)
	if not isinstance(moment, datetime):
		raise ValueError("The timestamp is not valid.")
	if moment.tzinfo is None:
		moment = moment.replace(tzinfo=ZoneInfo(get_system_timezone()))
	return int(moment.timestamp())


class JSONWebKey(BaseModel):
	"""One public Ed25519 signature key."""

	kty: Literal["OKP"] = Field(description="JSON Web Key type.")
	crv: Literal["Ed25519"] = Field(description="Edwards curve name.")
	x: str = Field(description="Base64url-encoded public key.")
	kid: str = Field(description="Key ID used to select this key.")
	alg: Literal["EdDSA"] = Field(description="Signing algorithm.")
	use: Literal["sig"] = Field(description="Intended key use.")
	key_ops: list[Literal["verify"]] = Field(
		default_factory=lambda: ["verify"], description="Operations allowed for this public key."
	)


class JSONWebKeySetResponse(BaseModel):
	"""The public keys that this Atlas region trusts."""

	keys: list[JSONWebKey] = Field(description="Active public signature keys.")


class ConfigureWebhooksPayload(StrictModel):
	"""The destination of the event deliveries of one Central."""

	request_url: AnyHttpUrl = Field(description="HTTP or HTTPS URL that receives every delivery.")
	webhook_secret: str = Field(min_length=1, description="Shared secret that signs every delivery.")
	central_id: int = Field(default=1, ge=1, description="Receiving Central.")
	enabled: bool = Field(default=True, description="Whether Atlas sends webhook events.")

	@model_validator(mode="after")
	def validate_central_id(self) -> ConfigureWebhooksPayload:
		"""Restrict extra Central deliveries to development or an explicit site setting."""
		if self.central_id == 1:
			return self

		allows_multiple = (
			frappe.conf.get("developer_mode") == 1 or frappe.conf.get("allow_multiple_central_webhooks") == 1
		)
		if not allows_multiple:
			raise ValueError("central_id must be 1 unless multiple Central webhooks are enabled.")

		return self


class WebhookConfigurationResponse(BaseModel):
	"""The configured event deliveries of one Central."""

	model_config = ConfigDict(
		json_schema_extra={
			"examples": [
				{
					"central_id": 1,
					"enabled": True,
					"webhooks": [
						"Virtual Machine State - On Update - Central - 1",
						"Virtual Machine State - On Trash - Central - 1",
					],
				}
			]
		}
	)

	central_id: int = Field(description="Receiving Central.")
	enabled: bool = Field(description="Whether Atlas sends webhook events.")
	webhooks: list[str] = Field(description="Frappe webhook records managed for this Central.")


class PublicIPListQuery(ListQuery):
	"""Page through public IPs, and narrow them to one IP version when asked."""

	version: Literal["4", "6"] | None = Field(
		default=None, description="Return only this IP protocol version."
	)


class ReservePublicIPPayload(StrictModel):
	"""Select the IP version of one direct reservation."""

	version: Literal[4, 6] = Field(description="IP protocol version to reserve.")


class PublicIPResponse(BaseModel):
	"""One tenant public IP."""

	model_config = ConfigDict(
		json_schema_extra={
			"examples": [
				{
					"id": "32eb57bc-9548-4a89-8358-543e26883569",
					"tenant_id": 7,
					"prefix": "203.0.113.10/32",
					"version": 4,
					"status": "reserved",
					"reserved": True,
					"delivery": "direct",
					"virtual_machine_id": None,
					"tags": {"pool": "edge"},
					"created_at": 1788834165,
				}
			]
		}
	)

	id: str = Field(description="Public IP allocation ID.")
	tenant_id: int = Field(description="Tenant that owns the allocation.")
	prefix: str = Field(description="Allocated address or network in CIDR notation.")
	version: Literal[4, 6] = Field(description="IP protocol version.")
	status: PublicIPStatus = Field(description="Current allocation lifecycle state.")
	reserved: bool = Field(description="Whether the tenant keeps this allocation after detach.")
	delivery: Literal["direct", "routed"] = Field(description="How traffic reaches the virtual machine.")
	virtual_machine_id: str | None = Field(description="Attached virtual machine ID, or null when detached.")
	virtual_interface_id: str | None = Field(
		default=None, description="Attached Virtual Interface ID, or null when detached."
	)
	tags: dict[str, str] = Field(description="Resource tags as key-value pairs.")
	created_at: int = Field(ge=0, description="Creation time as Unix seconds.")

	@classmethod
	def from_document(
		cls, allocation: PublicIPAllocation, tags: dict[str, str] | None = None
	) -> PublicIPResponse:
		"""Build a response from an allocation document or query row."""
		gateway = getattr(allocation, "gateway", None)
		if gateway is None:
			gateway = frappe.db.get_value("Public IP Pool", allocation.pool, "gateway")
		return cls(
			id=allocation.name,
			tenant_id=allocation.tenant_id,
			prefix=allocation.prefix,
			version=int(allocation.version),
			status=allocation.status.lower(),
			reserved=bool(allocation.is_reserved),
			delivery="routed" if gateway else "direct",
			virtual_machine_id=allocation.virtual_machine or None,
			virtual_interface_id=allocation.virtual_interface or None,
			tags=read_tags(allocation) if tags is None else tags,
			created_at=to_unix_timestamp(allocation.creation),
		)


class ImageResponse(BaseModel):
	"""A tenant virtual machine image."""

	model_config = ConfigDict(
		json_schema_extra={
			"examples": [
				{
					"id": "8f1c2d3e4b5a6978",
					"tenant_id": 7,
					"title": "Worker snapshot",
					"image_type": "machine",
					"architecture": "amd64",
					"status": "available",
					"enabled": True,
					"cache_image": False,
					"memory_snapshot": False,
					"is_termination_protected": False,
					"rootfs_size_mib": 20480,
					"kernel_size_mib": 8,
					"transfer_progress": 100,
					"transfer_error": None,
					"tags": {"os": "Ubuntu", "os_version": "24.04"},
					"created_at": 1788834165,
				}
			]
		}
	)

	id: str = Field(description="Virtual machine image ID.")
	tenant_id: int = Field(description="Tenant that owns the image.")
	title: str = Field(description="Display title.")
	image_type: ImageType = Field(description="System image or tenant machine snapshot.")
	architecture: Architecture = Field(description="CPU architecture.")
	status: ImageStatus = Field(description="Current image lifecycle state.")
	enabled: bool = Field(description="Whether the image can create a virtual machine.")
	cache_image: bool = Field(description="Whether hosts may keep this image cached.")
	memory_snapshot: bool = Field(description="Whether the image includes guest memory.")
	is_termination_protected: bool = Field(description="Whether deletion is blocked.")
	rootfs_size_mib: int = Field(ge=0, description="Root filesystem size in MiB.")
	kernel_size_mib: int = Field(ge=0, description="Kernel artifact size in MiB.")
	transfer_progress: int = Field(ge=0, le=100, description="Transfer completion percentage.")
	transfer_error: str | None = Field(description="Last transfer error, or null.")
	tags: dict[str, str] = Field(description="Resource tags as key-value pairs.")
	created_at: int = Field(ge=0, description="Creation time as Unix seconds.")

	@classmethod
	def from_document(cls, image: VirtualMachineImage, tags: dict[str, str] | None = None) -> ImageResponse:
		"""Build a response from an image document, or from a query row with its tags."""
		return cls(
			id=image.name,
			tenant_id=image.tenant_id,
			title=image.title,
			image_type=image.image_type,
			architecture=image.architecture,
			status=image.status.lower(),
			enabled=bool(image.enabled),
			cache_image=bool(image.cache_image),
			memory_snapshot=bool(image.memory_snapshot),
			is_termination_protected=bool(image.is_termination_protected),
			rootfs_size_mib=image.image_size_mib,
			kernel_size_mib=image.kernel_size_mib,
			transfer_progress=image.transfer_progress,
			transfer_error=image.transfer_error or None,
			tags=read_tags(image) if tags is None else tags,
			created_at=to_unix_timestamp(image.creation),
		)


class ImageListQuery(ListQuery):
	"""Page through images, and narrow them to one image type when asked."""

	image_type: ImageType | None = Field(default=None, description="Return only this image type.")


class KernelResponse(BaseModel):
	"""A kernel that a virtual machine can boot."""

	model_config = ConfigDict(
		json_schema_extra={
			"examples": [
				{
					"id": "cb22d43a56a80275a27170ba95c107293ca3c64fa4d13db9144e666a6a66257f",
					"title": "ubuntu-24.04 - kernel 6.8.0-147-generic",
					"architecture": "amd64",
					"size_mib": 64,
				}
			]
		}
	)

	id: str = Field(description="Kernel ID, which is its SHA-256 digest.")
	title: str | None = Field(description="Display title, or null.")
	architecture: Architecture = Field(description="CPU architecture.")
	size_mib: int = Field(ge=0, description="Kernel size in MiB.")


class KernelListQuery(ListQuery):
	"""Page through kernels, and narrow them to one architecture when asked."""

	architecture: Architecture | None = Field(default=None, description="Return only this architecture.")


class ChangeKernelPayload(StrictModel):
	"""The kernel that the virtual machine boots next."""

	kernel_id: str = Field(min_length=1, description="ID of the kernel to boot.")


class ImageDownloadQuery(StrictModel):
	"""Select one image artifact to download."""

	artifact: Literal["rootfs", "kernel"] = Field(description="Image artifact to download.")


class ImageDownloadResponse(BaseModel):
	"""Signed downloads for one image."""

	model_config = ConfigDict(
		json_schema_extra={
			"examples": [
				{
					"artifact": "rootfs",
					"url": "https://storage.example/rootfs",
					"size_mib": 20480,
					"sha256": "a" * 64,
					"expires_in": 86400,
					"expires_at": 1788920565,
				}
			]
		}
	)

	artifact: Literal["rootfs", "kernel"] = Field(description="Image artifact represented by this URL.")
	url: AnyHttpUrl = Field(description="Temporary signed download URL.")
	size_mib: int = Field(ge=0, description="Artifact size in MiB.")
	sha256: str = Field(pattern=r"^[0-9a-f]{64}$", description="Lowercase SHA-256 digest.")
	expires_in: int = Field(ge=0, description="Seconds until the URL expires.")
	expires_at: int = Field(ge=0, description="URL expiry time as Unix seconds.")

	@classmethod
	def from_download(cls, download: dict[str, Any]) -> ImageDownloadResponse:
		"""Build a response from signed image download values."""
		return cls(
			artifact=download["artifact"],
			url=download["url"],
			size_mib=download["size_mib"],
			sha256=download["sha256"],
			expires_in=download["expires_in"],
			expires_at=to_unix_timestamp(download["expires_at"]),
		)


class FirewallRulePayload(StrictModel):
	"""One firewall allow rule."""

	protocol: FirewallProtocol = Field(description="Allowed IP protocol.")
	ports: str = Field(default="", description="Allowed ports or ranges. Leave empty for all ports.")
	cidrs: list[str] = Field(min_length=1, description="Source or destination networks in CIDR notation.")

	@model_validator(mode="after")
	def validate_rule(self) -> FirewallRulePayload:
		"""Apply the shared firewall rule validation."""
		FirewallRule.from_value(self.model_dump())
		return self


class FirewallPayload(StrictModel):
	"""The complete desired firewall configuration."""

	enabled: bool = Field(default=False, description="Whether the firewall enforces these rules.")
	inbound: list[FirewallRulePayload] = Field(default_factory=list, description="Inbound allow rules.")
	outbound: list[FirewallRulePayload] = Field(default_factory=list, description="Outbound allow rules.")
	blocked_ports: list[str] = Field(
		default_factory=list,
		description=BLOCKED_PORTS_DESCRIPTION,
		examples=[["25", "6660-6669"]],
	)

	@model_validator(mode="after")
	def validate_blocked_ports(self) -> FirewallPayload:
		"""Apply the shared blocked port validation."""
		FirewallConfiguration.blocked_ports_from_value(self.blocked_ports)
		return self

	@model_validator(mode="after")
	def validate_effective_rule_count(self) -> FirewallPayload:
		"""Limit the expanded CIDR count."""
		count = sum(len(rule.cidrs) for rule in (*self.inbound, *self.outbound))
		if count > MAXIMUM_FIREWALL_PREFIXES:
			raise ValueError(f"Firewall must not exceed {MAXIMUM_FIREWALL_PREFIXES} prefix entries.")
		return self


class FirewallUpdatePayload(PatchPayload):
	"""Selected firewall fields to replace."""

	enabled: bool | None = Field(default=None, description="New firewall enforcement state.")
	inbound: list[FirewallRulePayload] | None = Field(
		default=None, description="Complete inbound allow rule list."
	)
	outbound: list[FirewallRulePayload] | None = Field(
		default=None, description="Complete outbound allow rule list."
	)
	blocked_ports: list[str] | None = Field(
		default=None, description=f"Complete list. {BLOCKED_PORTS_DESCRIPTION}"
	)

	@model_validator(mode="after")
	def validate_blocked_ports(self) -> FirewallUpdatePayload:
		"""Apply the shared blocked port validation."""
		if self.blocked_ports is not None:
			FirewallConfiguration.blocked_ports_from_value(self.blocked_ports)
		return self

	@model_validator(mode="after")
	def validate_effective_rule_count(self) -> FirewallUpdatePayload:
		"""Reject a partial list that exceeds the complete firewall limit."""
		rules = (self.inbound or []) + (self.outbound or [])
		count = sum(len(rule.cidrs) for rule in rules)
		if count > MAXIMUM_FIREWALL_PREFIXES:
			raise ValueError(f"Firewall must not exceed {MAXIMUM_FIREWALL_PREFIXES} prefix entries.")
		return self


class AffinityRulePayload(StrictModel):
	"""One rule on the tags of the candidate Metal Server, or of a VM that runs on it."""

	resource: AffinityResource = Field(
		description="`metal_server` checks the candidate host. `virtual_machine` checks the VMs on the candidate host."
	)
	operator: AffinityOperator = Field(
		description="`has` needs a resource with every tag pair. `has_not` rejects such a resource."
	)
	tags: TagMap = Field(min_length=1, description="Tag pairs that must all be on one resource.")
	within: Annotated[str, StringConstraints(min_length=1, max_length=MAXIMUM_TAG_KEY_LENGTH)] | None = Field(
		default=None,
		description="A host tag key, such as `rack`. A `virtual_machine` rule then reads the VMs on every host that has the same value for this key as the candidate host. A host without the key fails the rule.",
	)


class AffinityAnyOfPayload(StrictModel):
	"""A group that holds when at least one of its rules or groups holds."""

	any_of: list[AffinityNodePayload] = Field(min_length=1, description="Rules or groups. One must hold.")


class AffinityAllOfPayload(StrictModel):
	"""A group that holds when every one of its rules or groups holds."""

	all_of: list[AffinityNodePayload] = Field(
		min_length=1, description="Rules or groups. Every one must hold."
	)


def _affinity_node_kind(value: object) -> str | None:
	"""Pick the node model by its keys, so an invalid node reports the errors of one model."""
	if isinstance(value, BaseModel):
		keys = type(value).model_fields
	elif isinstance(value, dict):
		keys = value
	else:
		return None

	return next((kind for kind in ("any_of", "all_of") if kind in keys), "rule")


AffinityNodePayload = Annotated[
	Annotated[AffinityRulePayload, Tag("rule")]
	| Annotated[AffinityAnyOfPayload, Tag("any_of")]
	| Annotated[AffinityAllOfPayload, Tag("all_of")],
	Discriminator(_affinity_node_kind),
]
AffinityAnyOfPayload.model_rebuild()
AffinityAllOfPayload.model_rebuild()


class MetalRecordCreatePayload(StrictModel):
	"""The create values that a virtual machine and a Virtual Interface share."""

	public_ipv4: str | None = Field(default=None, description="Reserved public IPv4 allocation ID, or null.")
	public_ipv6: str | None = Field(default=None, description="Reserved public IPv6 allocation ID, or null.")
	ipv4_internet_access: bool = Field(
		default=True,
		description="Reach the IPv4 internet through host NAT. A public IPv4 address needs it. Without it and without a public IPv6 address, only the mesh is reachable.",
	)
	subnet_id: int = Field(
		default=0,
		ge=0,
		le=MAXIMUM_SUBNET_ID,
		description="Subnet in the tenant. The mesh connects only the same subnet. It cannot change later.",
	)
	is_privileged: bool = Field(
		default=False, description="Reach every tenant through the mesh. Only tenant 0 can set it."
	)
	is_termination_protected: bool = Field(default=False, description="Whether deletion is blocked.")
	private_network_throughput_mibps: int = Field(
		default=0, ge=0, description="Private network throughput limit in MiB/s. Zero removes the limit."
	)
	public_network_throughput_mibps: int = Field(
		default=0, ge=0, description="Public network throughput limit in MiB/s. Zero removes the limit."
	)
	firewall: FirewallPayload = Field(
		default_factory=FirewallPayload, description="Desired firewall configuration."
	)
	tags: TagMap = Field(default_factory=dict)

	@model_validator(mode="after")
	def validate_ipv4_internet_access(self) -> Self:
		if self.public_ipv4 and not self.ipv4_internet_access:
			raise ValueError("A public IPv4 address needs ipv4_internet_access.")
		return self

	@property
	def shared_values(self) -> dict[str, Any]:
		"""Return the values of MetalRecordCreateRequest."""
		return {
			"subnet_id": self.subnet_id,
			"is_privileged": self.is_privileged,
			"is_termination_protected": self.is_termination_protected,
			"routes": DEFAULT_ROUTES if self.ipv4_internet_access else (),
			"private_network_throughput_mibps": self.private_network_throughput_mibps,
			"public_network_throughput_mibps": self.public_network_throughput_mibps,
			"firewall": FirewallConfiguration.from_value(self.firewall.model_dump()),
			"public_ipv4": self.public_ipv4,
			"public_ipv6": self.public_ipv6,
			"tags": self.tags,
		}


class CreateVirtualMachinePayload(MetalRecordCreatePayload):
	"""Values that create one virtual machine."""

	image_id: str = Field(min_length=1, description="Image used to create the virtual machine.")
	cpu_millicores: int = Field(
		ge=MINIMUM_CPU_MILLICORES,
		le=MAXIMUM_CPU_MILLICORES,
		description="CPU capacity in millicores. 1000 millicores equals one virtual CPU.",
	)
	memory_mib: int = Field(gt=0, description="Memory capacity in MiB.")
	disk_mib: int = Field(gt=0, description="Root disk capacity in MiB.")
	hostname: str = Field(default="", description="Guest hostname.")
	ssh_keys: list[str] = Field(default_factory=list, description="Authorized SSH public keys.")
	user_data: str = Field(default="", description="Cloud-init user data supplied to the guest.")
	metadata: dict[str, str] = Field(default_factory=dict, description="Custom guest metadata.")
	sleep_after_idle_seconds: int = Field(
		default=0, ge=0, le=9_223_372_036, description="Idle time before automatic stop. Zero disables it."
	)
	deep_sleep_after_idle_seconds: int = Field(
		default=0,
		strict=True,
		ge=0,
		le=MAXIMUM_SLEEP_OFFLOAD_SECONDS,
		description="Idle time before Atlas offloads saved memory. Zero disables it.",
	)
	coma_after_idle_seconds: int = Field(
		default=0,
		strict=True,
		ge=0,
		le=MAXIMUM_SLEEP_OFFLOAD_SECONDS,
		description="Idle time before Atlas offloads the disk. Zero disables it.",
	)
	is_burstable: bool = Field(default=False, description="Whether the VM can use CPU above its baseline.")
	baseline_cpu_millicores: int = Field(
		default=0,
		ge=0,
		le=MAXIMUM_CPU_MILLICORES,
		description="CPU a burstable VM can always use, at most its CPU. Zero uses 20% of CPU.",
	)
	sliding_window_minutes: int = Field(
		default=0,
		ge=0,
		le=MAXIMUM_SLIDING_WINDOW_MINUTES,
		description="How far back the average CPU use of a burstable VM is measured. Zero uses 60.",
	)
	disk_throughput_mibps: int = Field(
		default=0, ge=0, description="Disk throughput limit in MiB/s. Zero removes the limit."
	)
	disk_iops: int = Field(default=0, ge=0, description="Disk IOPS limit. Zero removes the limit.")
	placement_rules: list[AffinityNodePayload] = Field(
		default_factory=list,
		description="Rules that limit the Metal Servers for the virtual machine. Every listed rule or group must hold. Placement uses only the hosts that meet them.",
	)

	@model_validator(mode="after")
	def validate_placement_rules(self) -> CreateVirtualMachinePayload:
		"""Apply the shared affinity rule limits."""
		AffinityRules.from_value([node.model_dump() for node in self.placement_rules])
		return self

	@model_validator(mode="after")
	def validate_sleep_times(self) -> CreateVirtualMachinePayload:
		"""Require a positive deep-sleep delay before coma."""
		validate_sleep_times(
			self.deep_sleep_after_idle_seconds, self.coma_after_idle_seconds, self.memory_mib, self.disk_mib
		)
		return self

	@model_validator(mode="after")
	def validate_cpu_burst(self) -> CreateVirtualMachinePayload:
		"""Require a baseline that fits the CPU."""
		_ = self.cpu_burst
		return self

	@property
	def cpu_burst(self) -> CPUBurst:
		"""Return the CPU burst settings with defaults for unset values."""
		return CPUBurst.for_cpu(
			self.is_burstable, self.baseline_cpu_millicores, self.sliding_window_minutes, self.cpu_millicores
		)

	def to_domain_request(self, tenant_id: int, image_name: str) -> VirtualMachineCreateRequest:
		"""Build the domain request for this API payload."""
		return VirtualMachineCreateRequest(
			virtual_machine_image=image_name,
			cpu_millicores=self.cpu_millicores,
			memory_mib=self.memory_mib,
			disk_mib=self.disk_mib,
			tenant_id=tenant_id,
			hostname=self.hostname,
			ssh_keys=tuple(self.ssh_keys),
			user_data=self.user_data,
			metadata=self.metadata,
			sleep_after_idle_seconds=self.sleep_after_idle_seconds,
			deep_sleep_after_idle_seconds=self.deep_sleep_after_idle_seconds,
			coma_after_idle_seconds=self.coma_after_idle_seconds,
			burst=self.cpu_burst,
			disk_throughput_mibps=self.disk_throughput_mibps,
			disk_iops=self.disk_iops,
			placement_rules=AffinityRules.from_value([node.model_dump() for node in self.placement_rules]),
			**self.shared_values,
		)


class ResizePayload(PatchPayload):
	"""VM resource, idle shutdown, and CPU burst changes."""

	cpu_millicores: int | None = Field(
		default=None,
		ge=MINIMUM_CPU_MILLICORES,
		le=MAXIMUM_CPU_MILLICORES,
		description="New CPU capacity in millicores.",
	)
	memory_mib: int | None = Field(default=None, gt=0, description="New memory capacity in MiB.")
	disk_mib: int | None = Field(default=None, gt=0, description="New root disk capacity in MiB.")
	sleep_after_idle_seconds: int | None = Field(
		default=None,
		ge=0,
		le=9_223_372_036,
		description="New idle time before automatic stop. Zero disables it.",
	)
	deep_sleep_after_idle_seconds: int | None = Field(
		default=None,
		strict=True,
		ge=0,
		le=MAXIMUM_SLEEP_OFFLOAD_SECONDS,
		description="New idle time before Atlas offloads saved memory. Zero disables it.",
	)
	coma_after_idle_seconds: int | None = Field(
		default=None,
		strict=True,
		ge=0,
		le=MAXIMUM_SLEEP_OFFLOAD_SECONDS,
		description="New idle time before Atlas offloads the disk. Zero disables it.",
	)
	is_burstable: bool | None = Field(
		default=None,
		description="Whether the VM can use CPU above its baseline. False clears the baseline and window.",
	)
	baseline_cpu_millicores: int | None = Field(
		default=None,
		ge=0,
		le=MAXIMUM_CPU_MILLICORES,
		description="New CPU a burstable VM can always use, at most its CPU. Zero uses 20% of CPU.",
	)
	sliding_window_minutes: int | None = Field(
		default=None,
		ge=0,
		le=MAXIMUM_SLIDING_WINDOW_MINUTES,
		description="New sliding window of a burstable VM in minutes. Zero uses 60.",
	)


class DiskUpdatePayload(PatchPayload):
	"""New disk size and disk rate limits."""

	disk_mib: int | None = Field(default=None, gt=0, description="New root disk capacity in MiB.")
	disk_throughput_mibps: int | None = Field(
		default=None, ge=0, description="New disk throughput limit in MiB/s. Zero removes the limit."
	)
	disk_iops: int | None = Field(
		default=None, ge=0, description="New disk IOPS limit. Zero removes the limit."
	)

	def to_domain_changes(self) -> dict[str, int]:
		"""Return the field names that the VM service accepts."""
		changes = self.model_dump(exclude_none=True)
		if "disk_mib" in changes:
			changes["size_mib"] = changes.pop("disk_mib")
		return changes


class NetworkUpdatePayload(PatchPayload):
	"""New IPv4 internet access, network rate limits, or firewall fields."""

	ipv4_internet_access: bool = Field(
		default_factory=lambda: True,
		description="Reach the IPv4 internet through host NAT. A public IPv4 address needs it.",
	)
	private_network_throughput_mibps: int | None = Field(
		default=None,
		ge=0,
		description="New private network throughput limit in MiB/s. Zero removes the limit.",
	)
	public_network_throughput_mibps: int | None = Field(
		default=None,
		ge=0,
		description="New public network throughput limit in MiB/s. Zero removes the limit.",
	)
	wireguard_gateway_access: bool = Field(
		default=False,
		description="Let customer devices on the tenant's WireGuard gateways reach the VM. A network gateway cannot use it.",
	)
	firewall: FirewallUpdatePayload | None = Field(default=None, description="Firewall fields to replace.")


class SSHKeysReplacementPayload(StrictModel):
	"""The complete authorized key list."""

	ssh_keys: list[str] = Field(description="Complete authorized SSH public key list.")


class MetadataReplacementPayload(StrictModel):
	"""The complete custom metadata map."""

	metadata: dict[str, str] = Field(description="Complete custom guest metadata map.")


class PublicIPAssignmentPayload(StrictModel):
	"""The public IP to attach."""

	public_ip: str = Field(
		min_length=1,
		description=f"A reserved direct public IP, or {AUTO_IP_ALLOCATION} for automatic selection.",
	)


class MemorySnapshotConfigurationPayload(StrictModel):
	"""The virtual machine shape that a warm artifact serves."""

	virtual_cpu_count: int | None = Field(
		default=None, ge=1, description="Virtual CPU count served by the warm artifact."
	)
	memory_mib: int | None = Field(
		default=None, ge=1, description="Memory capacity served by the warm artifact in MiB."
	)
	disk_mib: int | None = Field(
		default=None, ge=1, description="Disk capacity served by the warm artifact in MiB."
	)


class SnapshotPayload(StrictModel):
	"""Values that create one image from a virtual machine."""

	title: str = Field(min_length=1, description="Display title for the new image.")
	image_type: ImageType = Field(default="machine", description="Image visibility and intended use.")
	cache_image: bool = Field(default=False, description="Whether hosts may keep this image cached.")
	memory_snapshot: bool = Field(default=False, description="Whether to include guest memory.")
	memory_snapshot_configuration: MemorySnapshotConfigurationPayload = Field(
		default_factory=MemorySnapshotConfigurationPayload,
		description="Shape served by the warm artifact.",
	)
	is_termination_protected: bool = Field(
		default=False, description="Whether deletion of the new image is blocked."
	)
	tags: TagMap = Field(default_factory=dict)


class TerminationProtectionPayload(StrictModel):
	"""The termination protection state to store."""

	enabled: bool = Field(description="New termination protection state.")


class ConsoleTokenPayload(StrictModel):
	"""The console mode that the token opens."""

	mode: Literal["tty", "ssh"] = Field(default="tty", description="Console protocol opened by the token.")


def get_current_state(record: VirtualMachine | VirtualInterface, reported_state: str | None) -> str:
	"""Return the state a caller sees. An Atlas transition hides the host state."""
	if record.is_draft:
		return "pending"
	if record.is_terminating:
		return "terminating"
	if getattr(record, "active_migration", None):
		return "migrating"
	return reported_state or "unknown"


class VirtualMachineResponse(BaseModel):
	"""A stored tenant virtual machine."""

	model_config = ConfigDict(
		json_schema_extra={
			"examples": [
				{
					"id": "vm-00001",
					"tenant_id": 7,
					"subnet_id": 0,
					"image_id": "8f1c2d3e4b5a6978",
					"architecture": "amd64",
					"cpu_millicores": 2000,
					"memory_mib": 2048,
					"disk_mib": 20480,
					"sleep_after_idle_seconds": 0,
					"is_termination_protected": False,
					"public_ipv4": None,
					"public_ipv6": None,
					"tags": {"env": "prod"},
					"created_at": 1788834165,
				}
			]
		}
	)

	id: str = Field(description="Virtual machine ID.")
	tenant_id: int = Field(description="Tenant that owns the virtual machine.")
	subnet_id: int = Field(default=0, description="Subnet in the tenant.")
	image_id: str = Field(description="Image used to create the virtual machine.")
	architecture: Architecture = Field(description="CPU architecture.")
	cpu_millicores: int = Field(description="CPU capacity in millicores.")
	memory_mib: int = Field(description="Memory capacity in MiB.")
	disk_mib: int = Field(description="Root disk capacity in MiB.")
	sleep_after_idle_seconds: int = Field(description="Idle time before automatic stop. Zero disables it.")
	deep_sleep_after_idle_seconds: int = Field(
		default=0, description="Idle time before memory offload. Zero disables it."
	)
	coma_after_idle_seconds: int = Field(
		default=0, description="Idle time before disk offload. Zero disables it."
	)
	is_burstable: bool = Field(default=False, description="Whether the VM can use CPU above its baseline.")
	baseline_cpu_millicores: int = Field(
		default=0, description="CPU a burstable VM can always use. Zero when not burstable."
	)
	sliding_window_minutes: int = Field(
		default=0, description="How far back average CPU use is measured. Zero when not burstable."
	)
	is_termination_protected: bool = Field(description="Whether deletion is blocked.")
	public_ipv4: PublicIPResponse | None = Field(description="Attached public IPv4 allocation, or null.")
	public_ipv6: PublicIPResponse | None = Field(description="Attached public IPv6 allocation, or null.")
	tags: dict[str, str] = Field(description="Resource tags as key-value pairs.")
	created_at: int = Field(ge=0, description="Creation time as Unix seconds.")

	@classmethod
	def from_document(
		cls, virtual_machine: VirtualMachine, tags: dict[str, str] | None = None
	) -> VirtualMachineResponse:
		"""Build a response from a VM document, or from a query row with its tags."""
		allocations = public_ip_allocations_for(virtual_machine.name)
		return cls(
			id=virtual_machine.name,
			tenant_id=virtual_machine.tenant_id,
			subnet_id=virtual_machine.subnet_id,
			image_id=virtual_machine.virtual_machine_image,
			architecture=virtual_machine.architecture,
			cpu_millicores=virtual_machine.cpu_millicores,
			memory_mib=virtual_machine.memory_mib,
			disk_mib=virtual_machine.disk_mib,
			sleep_after_idle_seconds=virtual_machine.sleep_after_idle_seconds,
			deep_sleep_after_idle_seconds=virtual_machine.deep_sleep_after_idle_seconds,
			coma_after_idle_seconds=virtual_machine.coma_after_idle_seconds,
			is_burstable=bool(virtual_machine.is_burstable),
			baseline_cpu_millicores=virtual_machine.baseline_cpu_millicores,
			sliding_window_minutes=virtual_machine.sliding_window_minutes,
			is_termination_protected=bool(virtual_machine.is_termination_protected),
			public_ipv4=allocations.get(4),
			public_ipv6=allocations.get(6),
			tags=read_tags(virtual_machine) if tags is None else tags,
			created_at=to_unix_timestamp(virtual_machine.creation),
		)


class VirtualMachineListResponse(VirtualMachineResponse):
	"""A stored virtual machine with its last known host state."""

	model_config = ConfigDict(
		json_schema_extra={
			"examples": [
				{
					**VirtualMachineResponse.model_config["json_schema_extra"]["examples"][0],
					"last_known_state": "running",
					"state_synced_at": 1788834165,
				}
			]
		}
	)

	last_known_state: str = Field(
		description="Last state reported by the host, including Atlas transition states."
	)
	state_synced_at: int | None = Field(
		description="Host state synchronization time as Unix seconds, or null."
	)

	@classmethod
	def from_document_and_state(
		cls, virtual_machine: VirtualMachine, state: Any | None, tags: dict[str, str] | None = None
	) -> VirtualMachineListResponse:
		"""Build a list response from Atlas and the stored host state."""
		stored = VirtualMachineResponse.from_document(virtual_machine, tags)
		return cls(
			**stored.model_dump(),
			last_known_state=get_current_state(virtual_machine, state.status if state else None),
			state_synced_at=to_unix_timestamp(state.synced_at) if state else None,
		)


class VirtualMachineCompute(BaseModel):
	"""The compute shape of one virtual machine."""

	cpu_millicores: int = Field(description="CPU capacity in millicores.")
	memory_mib: int = Field(description="Memory capacity in MiB.")
	sleep_after_idle_seconds: int = Field(description="Idle time before automatic stop. Zero disables it.")
	deep_sleep_after_idle_seconds: int = Field(
		default=0, description="Idle time before memory offload. Zero disables it."
	)
	coma_after_idle_seconds: int = Field(
		default=0, description="Idle time before disk offload. Zero disables it."
	)
	is_burstable: bool = Field(default=False, description="Whether the VM can use CPU above its baseline.")
	baseline_cpu_millicores: int = Field(
		default=0, description="CPU a burstable VM can always use. Zero when not burstable."
	)
	sliding_window_minutes: int = Field(
		default=0, description="How far back average CPU use is measured. Zero when not burstable."
	)


class VirtualMachineDisk(BaseModel):
	"""The disk size and its rate limits."""

	size_mib: int = Field(description="Root disk capacity in MiB.")
	throughput_mibps: int = Field(description="Disk throughput limit in MiB/s. Zero means unlimited.")
	iops: int = Field(description="Disk IOPS limit. Zero means unlimited.")
	used_mib: int | None = Field(description="Observed used disk space in MiB, or null when unavailable.")


class FirewallRuleResponse(BaseModel):
	"""One desired firewall allow rule."""

	protocol: FirewallProtocol = Field(description="Allowed IP protocol.")
	ports: str = Field(description="Allowed ports or ranges. Empty means all ports.")
	cidrs: list[str] = Field(description="Source or destination networks in CIDR notation.")


class FirewallResponse(BaseModel):
	"""The complete desired firewall configuration."""

	enabled: bool = Field(description="Whether the firewall enforces these rules.")
	inbound: list[FirewallRuleResponse] = Field(description="Inbound allow rules.")
	outbound: list[FirewallRuleResponse] = Field(description="Outbound allow rules.")
	blocked_ports: list[str] = Field(default_factory=list, description=BLOCKED_PORTS_DESCRIPTION)


class VirtualMachineNetwork(BaseModel):
	"""The addresses, internet access, and network limits of one virtual machine."""

	ipv4_internet_access: bool = Field(
		description="Whether the guest reaches the IPv4 internet through host NAT."
	)
	public_ipv4: str | None = Field(description="IPv4 address configured on the guest, or null.")
	public_ipv6: str | None = Field(description="IPv6 prefix assigned to the guest, or null.")
	mesh_ipv6: str | None = Field(description="Private WireGuard mesh IPv6 address, or null.")
	mac: str | None = Field(description="Observed network interface MAC address, or null.")
	private_network_throughput_mibps: int = Field(description="Private network throughput limit in MiB/s.")
	public_network_throughput_mibps: int = Field(description="Public network throughput limit in MiB/s.")
	wireguard_gateway_access: bool = Field(
		description="Whether customer devices on the tenant's WireGuard gateways reach the VM."
	)
	firewall: FirewallResponse = Field(description="Desired firewall configuration.")

	@classmethod
	def from_metal(
		cls, record: MetalRecordDocument, information: MetalVirtualMachine | None
	) -> VirtualMachineNetwork:
		"""Build the network of a Virtual Machine or Virtual Interface from the live Metal state."""
		public_ipv6 = record.public_ipv6 or None
		if information is None:
			return cls(
				ipv4_internet_access=False,
				public_ipv4=None,
				public_ipv6=public_ipv6,
				mesh_ipv6=None,
				mac=None,
				private_network_throughput_mibps=0,
				public_network_throughput_mibps=0,
				wireguard_gateway_access=False,
				firewall=FirewallResponse.model_validate({"enabled": False, "inbound": [], "outbound": []}),
			)

		network = information.desired.network
		return cls(
			ipv4_internet_access=any(
				route.destination == IPV4_INTERNET_DESTINATION and route.is_via_host
				for route in network.routes
			),
			public_ipv4=network.public_ipv4 or None,
			public_ipv6=public_ipv6,
			mesh_ipv6=network.wireguard_mesh_ipv6 or None,
			mac=information.observed.network.mac or None,
			private_network_throughput_mibps=network.private_network_throughput_mibps,
			public_network_throughput_mibps=network.public_network_throughput_mibps,
			wireguard_gateway_access=network.is_accessible_via_wireguard_gateway,
			firewall=FirewallResponse.model_validate(network.firewall.as_dict()),
		)


class VirtualMachineGuest(BaseModel):
	"""The guest configuration of one virtual machine."""

	hostname: str | None = Field(description="Guest hostname, or null.")
	ssh_keys: list[str] = Field(description="Authorized SSH public keys.")
	metadata: dict[str, str] = Field(description="Custom guest metadata.")


class VirtualMachineDetailResponse(BaseModel):
	"""One virtual machine with its state, addresses, and guest configuration."""

	model_config = ConfigDict(
		json_schema_extra={
			"examples": [
				{
					"id": "vm-00001",
					"tenant_id": 7,
					"subnet_id": 0,
					"image_id": "8f1c2d3e4b5a6978",
					"kernel_id": "cb22d43a56a80275a27170ba95c107293ca3c64fa4d13db9144e666a6a66257f",
					"architecture": "amd64",
					"tags": {"env": "prod"},
					"created_at": 1788834165,
					"is_privileged": False,
					"is_termination_protected": False,
					"is_in_rescue_mode": False,
					"is_rescue_mode_enabled": False,
					"public_ipv4": None,
					"public_ipv6": None,
					"desired_state": "running",
					"current_state": "running",
					"sleep_state": None,
					"error": None,
					"compute": {"cpu_millicores": 2000, "memory_mib": 2048, "sleep_after_idle_seconds": 0},
					"disk": {"size_mib": 20480, "throughput_mibps": 0, "iops": 0, "used_mib": 8123},
					"network": {
						"ipv4_internet_access": True,
						"public_ipv4": "203.0.113.10",
						"public_ipv6": "2001:db8:5::7/128",
						"mesh_ipv6": "fdaa:1::5",
						"mac": "52:54:00:12:34:56",
						"private_network_throughput_mibps": 0,
						"public_network_throughput_mibps": 0,
						"wireguard_gateway_access": False,
						"firewall": {"enabled": False, "inbound": [], "outbound": []},
					},
					"guest": {
						"hostname": "worker-1",
						"ssh_keys": ["ssh-ed25519 AAAA"],
						"metadata": {"role": "worker"},
					},
				}
			]
		}
	)

	id: str = Field(description="Virtual machine ID.")
	tenant_id: int = Field(description="Tenant that owns the virtual machine.")
	subnet_id: int = Field(default=0, description="Subnet in the tenant.")
	image_id: str = Field(description="Image used to create the virtual machine.")
	kernel_id: str | None = Field(
		default=None, description="Kernel that the virtual machine boots, or null when unavailable."
	)
	architecture: Architecture = Field(description="CPU architecture.")
	tags: dict[str, str] = Field(description="Resource tags as key-value pairs.")
	created_at: int = Field(ge=0, description="Creation time as Unix seconds.")
	is_privileged: bool = Field(description="Whether the guest can reach every tenant through the mesh.")
	is_termination_protected: bool = Field(description="Whether deletion is blocked.")
	is_in_rescue_mode: bool | None = Field(
		default=None, description="Whether the last boot used the rescue image, or null when unavailable."
	)
	is_rescue_mode_enabled: bool | None = Field(
		default=None,
		description="Whether the next cold boot uses the rescue image, or null when unavailable.",
	)
	public_ipv4: PublicIPResponse | None = Field(description="Attached public IPv4 allocation, or null.")
	public_ipv6: PublicIPResponse | None = Field(description="Attached public IPv6 allocation, or null.")
	desired_state: str | None = Field(description="State requested from the host, or null when unavailable.")
	current_state: str = Field(description="Current state reported by the host or managed by Atlas.")
	sleep_state: str | None = Field(
		default=None,
		description="`sleeping`, `deep-sleeping` or `coma` while the VM sleeps, or null when it is awake or unavailable.",
	)
	error: str | None = Field(description="Current host-reported error, or null.")
	compute: VirtualMachineCompute = Field(description="Compute configuration.")
	disk: VirtualMachineDisk = Field(description="Disk configuration and usage.")
	network: VirtualMachineNetwork = Field(description="Network configuration and addresses.")
	guest: VirtualMachineGuest = Field(description="Guest configuration.")

	@classmethod
	def from_document_and_metal(
		cls, virtual_machine: VirtualMachine, information: MetalVirtualMachine | None
	) -> VirtualMachineDetailResponse:
		"""Build a detailed response from Atlas storage and the live Metal state."""
		desired = information.desired if information else None
		observed = information.observed if information else None
		allocations = public_ip_allocations_for(virtual_machine.name)
		return cls(
			id=virtual_machine.name,
			tenant_id=virtual_machine.tenant_id,
			subnet_id=virtual_machine.subnet_id,
			image_id=virtual_machine.virtual_machine_image,
			kernel_id=desired.image.kernel.sha256 or None if desired else None,
			architecture=virtual_machine.architecture,
			tags=read_tags(virtual_machine),
			created_at=to_unix_timestamp(virtual_machine.creation),
			is_privileged=bool(virtual_machine.is_privileged),
			is_termination_protected=bool(virtual_machine.is_termination_protected),
			public_ipv4=allocations.get(4),
			public_ipv6=allocations.get(6),
			is_in_rescue_mode=observed.is_in_rescue_mode if observed else None,
			is_rescue_mode_enabled=desired.is_rescue_mode_enabled if desired else None,
			desired_state=desired.state if desired else None,
			current_state=get_current_state(virtual_machine, observed.state if observed else None),
			sleep_state=observed.sleep_state or None if observed else None,
			error=observed.error.message if observed and observed.error else None,
			compute=VirtualMachineCompute(
				cpu_millicores=virtual_machine.cpu_millicores,
				memory_mib=virtual_machine.memory_mib,
				sleep_after_idle_seconds=virtual_machine.sleep_after_idle_seconds,
				deep_sleep_after_idle_seconds=virtual_machine.deep_sleep_after_idle_seconds,
				coma_after_idle_seconds=virtual_machine.coma_after_idle_seconds,
				is_burstable=bool(virtual_machine.is_burstable),
				baseline_cpu_millicores=virtual_machine.baseline_cpu_millicores,
				sliding_window_minutes=virtual_machine.sliding_window_minutes,
			),
			disk=VirtualMachineDisk(
				size_mib=virtual_machine.disk_mib,
				throughput_mibps=desired.disk.throughput_mibps if desired else 0,
				iops=desired.disk.iops if desired else 0,
				used_mib=observed.disk.used_mib if observed else None,
			),
			network=VirtualMachineNetwork.from_metal(virtual_machine, information),
			guest=VirtualMachineGuest(
				hostname=desired.guest.hostname or None if desired else None,
				ssh_keys=list(desired.guest.ssh_keys) if desired else [],
				metadata=dict(desired.guest.metadata) if desired else {},
			),
		)


def public_ip_allocations_for(name: str, field: str = "virtual_machine") -> dict[int, PublicIPResponse]:
	"""Return each public IP version that belongs to one Virtual Machine or Virtual Interface."""
	rows = frappe.get_all(
		"Public IP Allocation",
		filters={field: name},
		fields=[
			"name",
			"tenant_id",
			"prefix",
			"pool",
			"version",
			"status",
			"is_reserved",
			"virtual_machine",
			"virtual_interface",
			"creation",
		],
	)
	tags = read_tags_for("Public IP Allocation", [row.name for row in rows])
	return {int(row.version): PublicIPResponse.from_document(row, tags[row.name]) for row in rows}


class CreateVirtualInterfacePayload(MetalRecordCreatePayload):
	"""Values that create one Virtual Interface."""

	host_id: str = Field(min_length=1, description="Externally managed host from the hosts route.")

	def to_domain_request(self) -> MetalRecordCreateRequest:
		"""Build the domain request for this API payload."""
		return MetalRecordCreateRequest(**self.shared_values)


class VirtualInterfaceResponse(BaseModel):
	"""A stored Virtual Interface with the state its host last reported."""

	model_config = ConfigDict(
		json_schema_extra={
			"examples": [
				{
					"id": "vif-42-0008",
					"tenant_id": 42,
					"subnet_id": 0,
					"host_id": "01a0f3e4-a305-77e1-9e93-18b07224f795",
					"current_state": "running",
					"network_namespace_path": "/run/netns/vif-42-0008",
					"is_privileged": False,
					"is_termination_protected": False,
					"public_ipv4": None,
					"public_ipv6": None,
					"tags": {"role": "postgres"},
					"created_at": 1788834165,
				}
			]
		}
	)

	id: str = Field(description="Virtual Interface ID.")
	tenant_id: int = Field(description="Tenant that owns the Virtual Interface.")
	subnet_id: int = Field(default=0, description="Subnet in the tenant.")
	host_id: str = Field(description="Metal host that holds the network namespace.")
	current_state: str = Field(description="State the host last reported, or an Atlas transition state.")
	network_namespace_path: str = Field(
		description="Network namespace on the host that the process joins, such as with systemd `NetworkNamespacePath`. It exists when `current_state` is `running`."
	)
	is_privileged: bool = Field(description="Whether the process can reach every tenant through the mesh.")
	is_termination_protected: bool = Field(description="Whether deletion is blocked.")
	public_ipv4: PublicIPResponse | None = Field(description="Attached public IPv4 allocation, or null.")
	public_ipv6: PublicIPResponse | None = Field(description="Attached public IPv6 allocation, or null.")
	tags: dict[str, str] = Field(description="Resource tags as key-value pairs.")
	created_at: int = Field(ge=0, description="Creation time as Unix seconds.")

	@classmethod
	def from_document(
		cls, interface: VirtualInterface, tags: dict[str, str] | None = None
	) -> VirtualInterfaceResponse:
		"""Build a response from a Virtual Interface document, or from a query row with its tags."""
		allocations = public_ip_allocations_for(interface.name, "virtual_interface")
		return cls(
			id=interface.name,
			tenant_id=interface.tenant_id,
			subnet_id=interface.subnet_id,
			host_id=interface.server,
			current_state=get_current_state(interface, interface.current_state),
			network_namespace_path=f"/run/netns/{interface.name}",
			is_privileged=bool(interface.is_privileged),
			is_termination_protected=bool(interface.is_termination_protected),
			public_ipv4=allocations.get(4),
			public_ipv6=allocations.get(6),
			tags=read_tags(interface) if tags is None else tags,
			created_at=to_unix_timestamp(interface.creation),
		)


class VirtualInterfaceDetailResponse(VirtualInterfaceResponse):
	"""One Virtual Interface with its live network from the host."""

	error: str | None = Field(description="Current host-reported error, or null.")
	network: VirtualMachineNetwork = Field(description="Network configuration and addresses.")

	@classmethod
	def from_document_and_metal(
		cls, interface: VirtualInterface, information: MetalVirtualMachine | None
	) -> VirtualInterfaceDetailResponse:
		"""Build a detailed response from Atlas storage and the live Metal state."""
		observed = information.observed if information else None
		return cls(
			**VirtualInterfaceResponse.from_document(interface).model_dump(),
			error=observed.error.message if observed and observed.error else None,
			network=VirtualMachineNetwork.from_metal(interface, information),
		)


class VirtualMachineComputeUsage(BaseModel):
	"""Cumulative CPU time and current memory use."""

	cpu_microseconds: int = Field(description="Cumulative CPU time since the guest's process started.")
	memory_bytes: int = Field(
		description="Memory in use inside the guest, in bytes. Without a guest report, the memory charged to the Firecracker cgroup."
	)


class VirtualMachineDiskUsage(BaseModel):
	"""The disk's size, configured limits, and sampled I/O rates."""

	size_mib: int = Field(description="Requested disk size.")
	used_mib: int = Field(description="Disk use as of the last reconcile pass.")
	throughput_limit_mibps: int = Field(
		default=0, description="Configured disk throughput limit. Zero means unlimited."
	)
	iops_limit: int = Field(default=0, description="Configured disk IOPS limit. Zero means unlimited.")
	read_bytes_per_second: int = Field(
		default=0, description="Average disk read throughput during the sample interval."
	)
	write_bytes_per_second: int = Field(
		default=0, description="Average disk write throughput during the sample interval."
	)
	read_milli_iops: int = Field(
		default=0, description="Average disk read operations per second, in thousandths of an IOPS."
	)
	write_milli_iops: int = Field(
		default=0, description="Average disk write operations per second, in thousandths of an IOPS."
	)


class VirtualMachineNetworkUsage(BaseModel):
	"""Cumulative unicast IP traffic for the lifetime of the traffic attachment.

	Counters survive guest stops while the attachment remains. Recreating the
	attachment or restarting Metal resets the counters.
	"""

	received_bytes: int = Field(description="Cumulative bytes received by the guest.")
	received_packets: int = Field(description="Cumulative packets received by the guest.")
	sent_bytes: int = Field(description="Cumulative bytes sent by the guest.")
	sent_packets: int = Field(description="Cumulative packets sent by the guest.")
	sent_icmp_packets: int = Field(default=0, description="Cumulative ICMP packets sent by the guest.")
	sent_udp_packets: int = Field(default=0, description="Cumulative UDP packets sent by the guest.")
	sent_tcp_syn_packets: int = Field(default=0, description="Cumulative TCP SYN packets sent by the guest.")
	sent_tcp_rst_packets: int = Field(default=0, description="Cumulative TCP RST packets sent by the guest.")


class VirtualMachineGuestMemory(BaseModel):
	"""Memory use that the guest kernel reports in `/proc/meminfo`."""

	total_bytes: int = 0
	free_bytes: int = Field(default=0, description="Memory that nothing uses, not even the page cache.")
	available_bytes: int = Field(
		default=0, description="Memory that new work can use without swap, including reclaimable cache."
	)
	cached_bytes: int = Field(default=0, description="Memory that the page cache uses.")
	swap_total_bytes: int = 0
	swap_free_bytes: int = 0


class VirtualMachineGuestFilesystem(BaseModel):
	"""Size and use of the guest root file system."""

	size_bytes: int = 0
	used_bytes: int = 0
	inodes_total: int = 0
	inodes_used: int = 0


class VirtualMachineGuestUsage(BaseModel):
	"""Resource use that the guest agent reports from inside the VM. The defaults describe a guest that did not answer."""

	load_average: list[float] = Field(
		default_factory=lambda: [0.0, 0.0, 0.0],
		min_length=3,
		max_length=3,
		description="Load average over 1, 5 and 15 minutes.",
	)
	memory: VirtualMachineGuestMemory = Field(default_factory=VirtualMachineGuestMemory)
	root_filesystem: VirtualMachineGuestFilesystem = Field(default_factory=VirtualMachineGuestFilesystem)
	system_state: str = Field(
		default="unreachable",
		description="Output of `systemctl is-system-running`, such as `running` or `degraded`. `unreachable` when the guest agent did not answer.",
	)


class VirtualMachineMetricsQuery(StrictModel):
	start: AwareDatetime | None = None
	end: AwareDatetime | None = None
	max_samples: int | None = Field(
		default=None, ge=10, le=2000, description="Maximum samples to return. Metal uses 300 by default."
	)

	@model_validator(mode="after")
	def validate_range(self) -> VirtualMachineMetricsQuery:
		if self.start is not None and self.end is not None and self.start >= self.end:
			raise ValueError("start must precede end")
		return self


class VirtualMachineMetricsSample(BaseModel):
	timestamp: int = Field(description="UTC Unix timestamp in seconds.")
	up: bool
	compute: VirtualMachineComputeUsage
	disk: VirtualMachineDiskUsage
	network: VirtualMachineNetworkUsage
	guest: VirtualMachineGuestUsage = Field(
		default_factory=VirtualMachineGuestUsage,
		description="When the image has no guest agent, the VM is not running, or the guest does not answer in time, `system_state` is `unreachable` and the other values are zero.",
	)


class VirtualMachineMetricsResponse(BaseModel):
	model_config = ConfigDict(
		json_schema_extra={
			"examples": [
				{
					"id": "vm-00001",
					"samples": [
						{
							"timestamp": 1794837563,
							"up": True,
							"compute": {"cpu_microseconds": 45968891, "memory_bytes": 258686976},
							"disk": {
								"size_mib": 12288,
								"used_mib": 390,
								"throughput_limit_mibps": 0,
								"iops_limit": 0,
								"read_bytes_per_second": 1045943,
								"write_bytes_per_second": 502709,
								"read_milli_iops": 2672,
								"write_milli_iops": 123933,
							},
							"network": {
								"received_bytes": 81974642,
								"received_packets": 14273,
								"sent_bytes": 288502,
								"sent_packets": 2932,
								"sent_icmp_packets": 32,
								"sent_udp_packets": 48,
								"sent_tcp_syn_packets": 32,
								"sent_tcp_rst_packets": 7,
							},
							"guest": {
								"load_average": [0.03, 0.05, 0.01],
								"memory": {
									"total_bytes": 1008353280,
									"free_bytes": 655757312,
									"available_bytes": 749666304,
									"cached_bytes": 215384064,
									"swap_total_bytes": 0,
									"swap_free_bytes": 0,
								},
								"root_filesystem": {
									"size_bytes": 12594667520,
									"used_bytes": 1521377280,
									"inodes_total": 786432,
									"inodes_used": 48938,
								},
								"system_state": "running",
							},
						}
					],
					"sample_interval_seconds": 10,
				}
			]
		}
	)

	id: str
	samples: list[VirtualMachineMetricsSample]
	sample_interval_seconds: int = Field(default=0, description="Seconds covered by each sample.")

	@classmethod
	def from_metrics(
		cls, virtual_machine_id: str, metrics: MetalVirtualMachineMetrics | None
	) -> VirtualMachineMetricsResponse:
		return cls(
			id=virtual_machine_id,
			sample_interval_seconds=metrics.sample_interval_seconds if metrics is not None else 0,
			samples=[VirtualMachineMetricsSample.model_validate(asdict(sample)) for sample in metrics.samples]
			if metrics is not None
			else [],
		)


class ConsoleTokenResponse(BaseModel):
	"""A single-use console token."""

	model_config = ConfigDict(
		json_schema_extra={
			"examples": [
				{
					"token": "console-token",
					"mode": "tty",
					"expires_in": 30,
					"console_url": "https://atlas-console.region-1.example.com/#console-token",
				}
			]
		}
	)

	token: str = Field(description="Single-use console token.")
	mode: Literal["tty", "ssh"] = Field(description="Console protocol opened by the token.")
	expires_in: int = Field(ge=0, description="Seconds until the token expires.")
	console_url: str = Field(description="Console page with the token in its fragment.")


class HostResponse(BaseModel):
	"""One Metal host."""

	model_config = ConfigDict(
		json_schema_extra={
			"examples": [
				{
					"id": "01a0f3e4-a305-77e1-9e93-18b07224f795",
					"title": "metal-osa-2-1",
					"status": "running",
					"tags": {"rack": "r1"},
				}
			]
		}
	)

	id: str = Field(description="Metal Server ID. Use it in the host routes.")
	title: str = Field(description="Host name. People type it in `ssh <email>:<title>@warpgate.<domain>`.")
	status: str = Field(description="Host lifecycle state.")
	tags: dict[str, str] = Field(description="Host tags as key-value pairs.")

	@classmethod
	def from_document(cls, server: MetalServer) -> HostResponse:
		"""Return the response for one Metal Server."""
		return cls(id=server.name, title=server.title, status=server.status.lower(), tags=read_tags(server))


class HostSizeResponse(BaseModel):
	"""The hardware size of one Metal host."""

	cpu_count: int = Field(description="Number of CPU threads.")
	memory_mib: int = Field(description="Memory in MiB.")
	disk_gib: int = Field(description="Storage in GiB.")


class HostDetailResponse(HostResponse):
	"""One Metal host that the tenant manages."""

	model_config = ConfigDict(
		json_schema_extra={
			"examples": [
				{
					"id": "01a0f3e4-a305-77e1-9e93-18b07224f795",
					"title": "metal-osa-2-1",
					"status": "running",
					"tags": {"rack": "r1"},
					"power_state": "On",
					"size": {"cpu_count": 64, "memory_mib": 524288, "disk_gib": 3500},
					"public_ipv4_address": "203.0.113.10",
					"private_ipv4_address": "10.0.0.10",
					"wireguard_ip_address": "fdab:1:a305:77e1:9e93:18b0:7224:f795",
				}
			]
		}
	)

	power_state: str | None = Field(
		description="Live power state, such as `On`, `Off`, `PoweringOn` or `PoweringOff`. Null when Atlas cannot read it."
	)
	size: HostSizeResponse = Field(description="Hardware size of the host.")
	public_ipv4_address: str | None = Field(description="Public IPv4 address of the host.")
	private_ipv4_address: str | None = Field(description="IPv4 address in the private network of the region.")
	wireguard_ip_address: str | None = Field(
		description="IPv6 address in the WireGuard network between hosts."
	)

	@classmethod
	def from_document(cls, server: MetalServer) -> HostDetailResponse:
		"""Return the response for one Metal Server. This reads the power state from the BMC or the provider API."""
		size = frappe.db.get_value(
			"Metal Server Size", server.server_size, ["cpu_count", "memory_mib", "disk_gib"], as_dict=True
		)
		return cls(
			**HostResponse.from_document(server).model_dump(),
			power_state=server.bmc_power_state,
			size=HostSizeResponse(**size),
			public_ipv4_address=server.public_ipv4_address or None,
			private_ipv4_address=server.private_ipv4_address or None,
			wireguard_ip_address=server.wireguard_ip_address or None,
		)


class HostPowerPayload(StrictModel):
	"""How to power off or reboot a host."""

	force: bool = Field(
		default=False,
		description="Cut the power instead of asking the operating system. Use it for a host that hangs. Unsaved data is lost. A provider without a forced action does the normal one.",
	)


class HostTagsPayload(RootModel):
	"""The host tags to change."""

	root: dict[
		Annotated[
			str, StringConstraints(strip_whitespace=True, min_length=1, max_length=MAXIMUM_TAG_KEY_LENGTH)
		],
		Annotated[str, StringConstraints(max_length=MAXIMUM_TAG_VALUE_LENGTH)] | None,
	] = Field(min_length=1, description="Tag values by key. A null value removes the tag.")


class BeaconResource(BaseModel):
	"""One regional resource that Beacon, the incident manager, monitors."""

	model_config = ConfigDict(
		json_schema_extra={
			"examples": [
				{
					"resource_id": "vm-00010",
					"resource_type": "Virtual Machine",
					"parent_id": "01a0f3e4-a305-77e1-9e93-18b07224f795",
					"title": "vm-00010",
					"status": "Active",
					"url": "https://atlas.example.com/desk/virtual-machine/vm-00010",
				}
			]
		}
	)

	resource_id: str = Field(description="Atlas ID. Telemetry from this resource carries it.")
	resource_type: str = Field(
		description="`Atlas`, `Metal Host`, `Virtual Machine`, a service node DocType, or `Cargo Server`."
	)
	parent_id: str = Field(description="Resource ID of the parent, or empty for a root resource.")
	title: str = Field(description="Name that people see.")
	status: str = Field(description="`Pending`, `Active`, `Suspended` or `Terminated`.")
	url: str = Field(
		default="", description="Desk URL of the Atlas record, so a responder opens it from Beacon."
	)


class BeaconResourceListResponse(BaseModel):
	"""Every resource that Beacon monitors in this region."""

	resources: list[BeaconResource] = Field(description="Atlas, then hosts, VMs, service nodes and Cargo.")


class HostAccessGrantPayload(StrictModel):
	"""Open one host, or every host, to one person until a time."""

	email: str = Field(description="Email that the person signs in to Central with.")
	expires_at: datetime = Field(
		description="End of the access, with a time zone. At most 24 hours away by default."
	)


class HostAccessRevokePayload(StrictModel):
	"""Close one host, or every host, to one person now."""

	email: str = Field(description="Email that the person signs in to Central with.")


class WarpgateSessionsClosePayload(StrictModel):
	"""End every live Warpgate session of one person now."""

	email: str = Field(description="Email that the person signs in to Central with.")


class HostAccessResponse(BaseModel):
	"""One active access grant."""

	host_id: str = Field(description="Metal Server ID, or `all`.")
	email: str = Field(description="Email of the person, in lowercase.")
	expires_at: datetime = Field(description="End of the access.")


class DnsRecordPayload(StrictModel):
	"""The records of one regional service name, or of one name under it."""

	type: Literal["A", "AAAA", "TXT", "CNAME"] = Field(description="Record type.")
	values: list[str] = Field(
		min_length=1,
		max_length=10,
		description="Addresses for A and AAAA, unquoted values for TXT, or one host name for CNAME. They replace the values the name had.",
	)
	ttl: int = Field(default=300, ge=60, le=86_400, description="Record TTL in seconds.")
	health_check: HealthCheck | None = Field(
		default=None,
		description="Give each address of a public A or AAAA name its own health check. DNS leaves out an unhealthy address while another address is healthy.",
	)


class InvestigationPayload(StrictModel):
	"""One problem for the read-only investigator of the region."""

	problem: str = Field(min_length=1, max_length=10_000, description="The problem to investigate.")
	title: str | None = Field(
		default=None, max_length=140, description="Short title. The default is the start of the problem."
	)
	context: dict[str, Any] | None = Field(
		default=None, description="Facts that help, such as resource IDs, alert names, and times."
	)
	requested_by: str | None = Field(
		default=None, max_length=140, description="Email of the person who asked."
	)


class InvestigationResponse(BaseModel):
	"""One investigation. Atlas masks credentials in each text field."""

	model_config = ConfigDict(
		json_schema_extra={
			"examples": [
				{
					"id": "investigation-00001",
					"title": "VM vm-0000076 does not boot",
					"status": "completed",
					"problem": "VM vm-0000076 does not boot after a restart.",
					"context": {"virtual_machine": "vm-0000076"},
					"outcome": "## Summary\nThe ZFS pool on waw-1 is full...",
					"error": None,
					"created_at": 1793141980,
				}
			]
		}
	)

	id: str = Field(description="Investigation ID.")
	title: str = Field(description="Short title.")
	status: Literal["queued", "running", "completed", "failed"] = Field(description="Investigation state.")
	problem: str = Field(description="The problem to investigate.")
	context: dict[str, Any] | None = Field(description="Facts sent with the problem.")
	outcome: str | None = Field(description="The report in Markdown, when the investigation is complete.")
	error: str | None = Field(description="Why the investigation failed.")
	created_at: int = Field(description="Creation time as Unix seconds.")

	@classmethod
	def from_document(cls, investigation: Investigation) -> InvestigationResponse:
		"""Build a response from an Investigation document."""
		return cls(
			id=investigation.name,
			title=investigation.title,
			status=investigation.status.lower(),
			problem=investigation.problem,
			context=json.loads(investigation.context) if investigation.context else None,
			outcome=investigation.outcome,
			error=investigation.error,
			created_at=to_unix_timestamp(investigation.creation),
		)
