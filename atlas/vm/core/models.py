from __future__ import annotations

import ipaddress
import json
import re
from dataclasses import asdict, dataclass, field
from typing import Any

import frappe

from atlas.atlas.core.mesh_address import MAXIMUM_SUBNET_ID, MESH_NETWORK
from atlas.atlas.core.parsing import strict_bool
from atlas.vm.core.placement.affinity import AffinityRules

ROUTE_VIA_HOST = "host"
IPV4_INTERNET_DESTINATION = "0.0.0.0/0"
IPV6_INTERNET_DESTINATION = "2000::/3"
MINIMUM_CPU_MILLICORES = 100
MAXIMUM_CPU_MILLICORES = 32_000
MAXIMUM_SLEEP_AFTER_IDLE_SECONDS = 9_223_372_036
MAXIMUM_SLEEP_OFFLOAD_SECONDS = 2_147_483_647
DEFAULT_SLIDING_WINDOW_MINUTES = 60
MAXIMUM_SLIDING_WINDOW_MINUTES = 24 * 60
# A burstable VM without a baseline gets this share of its CPU.
DEFAULT_BASELINE_CPU_PERCENT = 20
# Deep sleep and coma move a VM to object storage. A larger VM takes too long to upload and wake.
MAXIMUM_OFFLOAD_MEMORY_MIB = 4096
MAXIMUM_OFFLOAD_DISK_MIB = 51200
FIREWALL_PROTOCOLS = ("any", "tcp", "udp", "icmp")
MAXIMUM_FIREWALL_PREFIXES = 50
MAXIMUM_BLOCKED_PORTS = 50
MAXIMUM_METADATA_BYTES = 48 * 1024
MAXIMUM_METADATA_COUNT = 16
FIREWALL_PORTS_PATTERN = re.compile(r"^[0-9]+(?:-[0-9]+)?$")


def validate_sleep_times(
	deep_sleep_after_idle_seconds: int, coma_after_idle_seconds: int, memory_mib: int, disk_mib: int
) -> None:
	"""Validate the VM's stored offload delays, their order, and the VM size they allow."""
	for value in (deep_sleep_after_idle_seconds, coma_after_idle_seconds):
		if (
			isinstance(value, bool)
			or not isinstance(value, int)
			or not 0 <= value <= MAXIMUM_SLEEP_OFFLOAD_SECONDS
		):
			raise ValueError("Sleep offload delays must be non-negative 32-bit integers.")
	if coma_after_idle_seconds and not 0 < deep_sleep_after_idle_seconds < coma_after_idle_seconds:
		raise ValueError("Coma After Idle needs a Deep Sleep After Idle that is set and shorter.")
	if deep_sleep_after_idle_seconds and (
		memory_mib > MAXIMUM_OFFLOAD_MEMORY_MIB or disk_mib > MAXIMUM_OFFLOAD_DISK_MIB
	):
		raise ValueError("Deep sleep and coma need at most 4 GiB of memory and 50 GiB of disk.")


@dataclass(frozen=True, slots=True)
class CPUBurst:
	"""Let a VM use CPU above its baseline. Metal measures its use over the sliding window."""

	is_burstable: bool = False
	baseline_cpu_millicores: int = 0
	sliding_window_minutes: int = 0

	@classmethod
	def for_cpu(
		cls,
		is_burstable: bool,
		baseline_cpu_millicores: int,
		sliding_window_minutes: int,
		cpu_millicores: int,
	) -> CPUBurst:
		"""Fill the unset values of a burstable VM and check them. A VM that is not burstable keeps none."""
		if not is_burstable:
			return cls()

		burst = cls(
			True,
			baseline_cpu_millicores or cpu_millicores * DEFAULT_BASELINE_CPU_PERCENT // 100,
			sliding_window_minutes or DEFAULT_SLIDING_WINDOW_MINUTES,
		)
		if not 0 < burst.baseline_cpu_millicores <= cpu_millicores:
			raise ValueError("Baseline CPU must be from 1 millicore to the CPU of the Virtual Machine.")
		if not 0 < burst.sliding_window_minutes <= MAXIMUM_SLIDING_WINDOW_MINUTES:
			raise ValueError(f"Sliding window must be from 1 to {MAXIMUM_SLIDING_WINDOW_MINUTES} minutes.")
		return burst

	@property
	def values(self) -> dict[str, bool | int]:
		"""Return the fields that Metal and the Virtual Machine document store."""
		return asdict(self)


@dataclass(frozen=True, slots=True)
class Route:
	"""Send one destination range through the host uplink or through a gateway VM mesh address."""

	destination: str
	via: str

	@property
	def is_via_host(self) -> bool:
		return self.via == ROUTE_VIA_HOST

	@property
	def is_ipv4(self) -> bool:
		return ipaddress.ip_network(self.destination).version == 4

	def as_dict(self) -> dict[str, str]:
		return {"destination": self.destination, "via": self.via}

	@classmethod
	def from_value(cls, value: Any) -> Route:
		"""Parse one route. Only the host carries IPv4, because a gateway VM is reached over the IPv6 mesh."""
		if not isinstance(value, dict):
			raise ValueError("A route must be an object with destination and via.")
		try:
			destination = ipaddress.ip_network(str(value.get("destination") or ""))
		except ValueError as error:
			raise ValueError("Route destination must be an IP prefix, such as 2000::/3.") from error

		via = str(value.get("via") or "")
		if via == ROUTE_VIA_HOST:
			return cls(str(destination), via)
		try:
			gateway = ipaddress.IPv6Address(via)
		except ValueError as error:
			raise ValueError(
				f"Route via must be {ROUTE_VIA_HOST} or a gateway address in {MESH_NETWORK}."
			) from error
		if gateway not in MESH_NETWORK:
			raise ValueError(f"Route via must be {ROUTE_VIA_HOST} or a gateway address in {MESH_NETWORK}.")
		if destination.version == 4:
			raise ValueError(f"IPv4 route {destination} must use via {ROUTE_VIA_HOST}.")
		return cls(str(destination), str(gateway))


DEFAULT_ROUTES = (Route(IPV4_INTERNET_DESTINATION, ROUTE_VIA_HOST),)


def parse_routes(value: Any) -> tuple[Route, ...]:
	"""Parse a complete route list and reject a destination that appears twice."""
	if not isinstance(value, list):
		raise ValueError("Routes must be a list.")

	routes = tuple(Route.from_value(route) for route in value)
	destinations = [route.destination for route in routes]
	if len(destinations) != len(set(destinations)):
		raise ValueError("Each route destination can appear only once.")
	return routes


@dataclass(frozen=True, slots=True)
class VirtualMachineShape:
	"""The CPU, memory, disk, idle shutdown, and CPU burst values of one VM."""

	cpu_millicores: int
	memory_mib: int
	disk_mib: int
	sleep_after_idle_seconds: int
	burst: CPUBurst = CPUBurst()

	def has_same_resources(self, other: VirtualMachineShape) -> bool:
		"""Report whether CPU, memory, and disk size match."""
		return (self.cpu_millicores, self.memory_mib, self.disk_mib) == (
			other.cpu_millicores,
			other.memory_mib,
			other.disk_mib,
		)

	@property
	def compute(self) -> dict[str, bool | int]:
		"""Return the complete Metal compute object."""
		return {
			"cpu_millicores": self.cpu_millicores,
			"memory_mib": self.memory_mib,
			"sleep_after_idle_seconds": self.sleep_after_idle_seconds,
			**self.burst.values,
		}

	@property
	def migration_resize(self) -> dict[str, int]:
		"""Return the resize object of a Metal migration request."""
		return {
			"cpu_millicores": self.cpu_millicores,
			"memory_mib": self.memory_mib,
			"disk_mib": self.disk_mib,
		}

	@property
	def resize(self) -> dict[str, bool | int]:
		"""Return the complete Metal in-place resize object. Its keys are also Virtual Machine fields."""
		return {**self.compute, "disk_mib": self.disk_mib}


@dataclass(frozen=True, slots=True)
class FirewallRule:
	"""Store one validated firewall allow rule."""

	protocol: str
	ports: str
	cidrs: tuple[str, ...]

	@classmethod
	def from_value(cls, value: object) -> FirewallRule:
		"""Parse one firewall rule."""
		if not isinstance(value, dict) or any(not isinstance(key, str) for key in value):
			raise ValueError("Each firewall rule must be an object.")
		unknown = set(value) - {"protocol", "ports", "cidrs"}
		if unknown:
			raise ValueError(f"Unknown firewall rule field: {sorted(unknown)[0]}.")

		protocol = value.get("protocol")
		if protocol not in FIREWALL_PROTOCOLS:
			raise ValueError("Firewall protocol must be any, tcp, udp, or icmp.")
		ports = value.get("ports") or ""
		if not isinstance(ports, str):
			raise ValueError("Firewall ports must be a string.")
		cls.validate_ports(protocol, ports)

		cidr_values = value.get("cidrs")
		if not isinstance(cidr_values, list) or not cidr_values:
			raise ValueError("Firewall CIDRs must be a non-empty list.")
		cidrs = tuple(cls.canonical_cidr(cidr) for cidr in cidr_values)
		return cls(protocol=protocol, ports=ports, cidrs=cidrs)

	@staticmethod
	def validate_ports(protocol: str, ports: str) -> None:
		"""Reject a port value that Metal cannot apply."""
		if not ports:
			return
		if protocol not in {"tcp", "udp"}:
			raise ValueError("Firewall ports are valid only for tcp or udp.")
		if not FIREWALL_PORTS_PATTERN.fullmatch(ports):
			raise ValueError("Firewall ports must be one port or one inclusive range.")

		start_value, separator, end_value = ports.partition("-")
		start = int(start_value)
		end = int(end_value) if separator else start
		if str(start) != start_value or (separator and str(end) != end_value):
			raise ValueError("Firewall ports must not contain leading zeros.")
		if start < 1 or end > 65535 or start > end:
			raise ValueError("Firewall ports must be between 1 and 65535 in ascending order.")

	@staticmethod
	def canonical_cidr(value: object) -> str:
		"""Return one canonical IP prefix."""
		if not isinstance(value, str):
			raise ValueError("Each firewall CIDR must be a string.")
		try:
			network = ipaddress.ip_network(value, strict=True)
		except ValueError as error:
			raise ValueError(f"Firewall CIDR {value!r} must be a canonical IPv4 or IPv6 prefix.") from error
		return str(network)

	def as_dict(self) -> dict[str, object]:
		"""Return a JSON-compatible rule."""
		return {"protocol": self.protocol, "ports": self.ports, "cidrs": list(self.cidrs)}


@dataclass(frozen=True, slots=True)
class FirewallConfiguration:
	"""Store the complete desired firewall configuration."""

	enabled: bool = False
	inbound: tuple[FirewallRule, ...] = ()
	outbound: tuple[FirewallRule, ...] = ()
	# Dropped for TCP and UDP in both directions, even when the firewall is disabled.
	blocked_ports: tuple[str, ...] = ()

	@classmethod
	def from_value(cls, value: object | None) -> FirewallConfiguration:
		"""Parse and validate one complete firewall configuration."""
		if value is None:
			return cls()
		if not isinstance(value, dict) or any(not isinstance(key, str) for key in value):
			raise ValueError("Firewall must be an object.")
		unknown = set(value) - {"enabled", "inbound", "outbound", "blocked_ports"}
		if unknown:
			raise ValueError(f"Unknown firewall field: {sorted(unknown)[0]}.")

		inbound = cls.rules_from_value(value.get("inbound", []), "inbound")
		outbound = cls.rules_from_value(value.get("outbound", []), "outbound")
		if sum(len(rule.cidrs) for rule in (*inbound, *outbound)) > MAXIMUM_FIREWALL_PREFIXES:
			raise ValueError(f"Firewall must not exceed {MAXIMUM_FIREWALL_PREFIXES} prefix entries.")
		return cls(
			enabled=strict_bool(value.get("enabled"), "firewall.enabled"),
			inbound=inbound,
			outbound=outbound,
			blocked_ports=cls.blocked_ports_from_value(value.get("blocked_ports", [])),
		)

	@staticmethod
	def blocked_ports_from_value(value: object) -> tuple[str, ...]:
		"""Parse the blocked port list. Each entry is one port or one inclusive range."""
		if not isinstance(value, list) or any(not isinstance(ports, str) or not ports for ports in value):
			raise ValueError("Firewall blocked ports must be a list of ports or ranges.")
		if len(value) > MAXIMUM_BLOCKED_PORTS:
			raise ValueError(f"Firewall must not exceed {MAXIMUM_BLOCKED_PORTS} blocked port entries.")
		for ports in value:
			FirewallRule.validate_ports("tcp", ports)
		return tuple(value)

	@staticmethod
	def rules_from_value(value: object, direction: str) -> tuple[FirewallRule, ...]:
		"""Parse one direction's complete rule list."""
		if not isinstance(value, list):
			raise ValueError(f"Firewall {direction} rules must be a list.")
		return tuple(FirewallRule.from_value(rule) for rule in value)

	def as_dict(self) -> dict[str, object]:
		"""Return a JSON-compatible firewall configuration."""
		return {
			"enabled": self.enabled,
			"inbound": [rule.as_dict() for rule in self.inbound],
			"outbound": [rule.as_dict() for rule in self.outbound],
			"blocked_ports": list(self.blocked_ports),
		}


@dataclass(frozen=True, slots=True, kw_only=True)
class MetalRecordCreateRequest:
	"""The create values that a Virtual Machine and a Virtual Interface share."""

	subnet_id: int = 0
	is_privileged: bool = False
	is_termination_protected: bool = False
	routes: tuple[Route, ...] = DEFAULT_ROUTES
	private_network_throughput_mibps: int = 0
	public_network_throughput_mibps: int = 0
	public_ipv4: str | None = None
	public_ipv6: str | None = None
	firewall: FirewallConfiguration = field(default_factory=FirewallConfiguration)
	tags: dict[str, str] = field(default_factory=dict)


@dataclass(frozen=True, slots=True)
class VirtualMachineCreateRequest(MetalRecordCreateRequest):
	"""Store the validated values for one virtual machine request."""

	virtual_machine_image: str
	cpu_millicores: int
	memory_mib: int
	disk_mib: int
	tenant_id: int
	hostname: str = ""
	ssh_keys: tuple[str, ...] = ()
	user_data: str = ""
	sleep_after_idle_seconds: int = 0
	deep_sleep_after_idle_seconds: int = 0
	coma_after_idle_seconds: int = 0
	burst: CPUBurst = CPUBurst()
	disk_throughput_mibps: int = 0
	disk_iops: int = 0
	metadata: dict[str, str] = field(default_factory=dict)
	placement_rules: AffinityRules = field(default_factory=AffinityRules)

	@classmethod
	def from_value(cls, value: str | dict[str, Any]) -> VirtualMachineCreateRequest:
		"""Parse and validate one virtual machine request."""
		payload = frappe.parse_json(value) if isinstance(value, str) else value
		if not isinstance(payload, dict):
			raise ValueError("Virtual Machine request must be a JSON object.")

		image = payload.get("virtual_machine_image")
		if not isinstance(image, str) or not image:
			raise ValueError("Virtual Machine Image is required.")

		cpu_millicores = cls.positive_integer(payload, "cpu_millicores", "CPU millicores")
		if cpu_millicores < MINIMUM_CPU_MILLICORES:
			raise ValueError(f"CPU millicores must be at least {MINIMUM_CPU_MILLICORES}.")
		if cpu_millicores > MAXIMUM_CPU_MILLICORES:
			raise ValueError(f"CPU millicores must not exceed {MAXIMUM_CPU_MILLICORES}.")
		memory_mib = cls.positive_integer(payload, "memory_mib", "Memory")
		disk_mib = cls.positive_integer(payload, "disk_mib", "Disk")
		tenant_id = payload.get("tenant_id")
		if not isinstance(tenant_id, int) or isinstance(tenant_id, bool) or not 0 <= tenant_id <= 0xFFFFFFFF:
			raise ValueError("Tenant ID must be a 32-bit unsigned integer.")
		subnet_id = cls.non_negative_integer(payload, "subnet_id")
		if subnet_id > MAXIMUM_SUBNET_ID:
			raise ValueError(f"Subnet ID must not exceed {MAXIMUM_SUBNET_ID}.")

		routes = DEFAULT_ROUTES if payload.get("routes") is None else parse_routes(payload["routes"])
		public_network_throughput_mibps = cls.non_negative_integer(payload, "public_network_throughput_mibps")
		public_ipv4 = payload.get("public_ipv4") or None
		public_ipv6 = payload.get("public_ipv6") or None

		sleep_after_idle_seconds = cls.non_negative_integer(payload, "sleep_after_idle_seconds")
		if sleep_after_idle_seconds > MAXIMUM_SLEEP_AFTER_IDLE_SECONDS:
			raise ValueError("sleep_after_idle_seconds is too large.")
		deep_sleep_after_idle_seconds = cls.non_negative_integer(payload, "deep_sleep_after_idle_seconds")
		coma_after_idle_seconds = cls.non_negative_integer(payload, "coma_after_idle_seconds")
		validate_sleep_times(deep_sleep_after_idle_seconds, coma_after_idle_seconds, memory_mib, disk_mib)

		return cls(
			virtual_machine_image=image,
			cpu_millicores=cpu_millicores,
			memory_mib=memory_mib,
			disk_mib=disk_mib,
			tenant_id=tenant_id,
			subnet_id=subnet_id,
			is_privileged=strict_bool(payload.get("is_privileged"), "is_privileged"),
			is_termination_protected=strict_bool(
				payload.get("is_termination_protected"), "is_termination_protected"
			),
			hostname=str(payload.get("hostname") or ""),
			ssh_keys=cls.ssh_keys_tuple(payload),
			user_data=str(payload.get("user_data") or ""),
			routes=routes,
			sleep_after_idle_seconds=sleep_after_idle_seconds,
			deep_sleep_after_idle_seconds=deep_sleep_after_idle_seconds,
			coma_after_idle_seconds=coma_after_idle_seconds,
			burst=CPUBurst.for_cpu(
				strict_bool(payload.get("is_burstable"), "is_burstable"),
				cls.non_negative_integer(payload, "baseline_cpu_millicores"),
				cls.non_negative_integer(payload, "sliding_window_minutes"),
				cpu_millicores,
			),
			disk_throughput_mibps=cls.non_negative_integer(payload, "disk_throughput_mibps"),
			disk_iops=cls.non_negative_integer(payload, "disk_iops"),
			private_network_throughput_mibps=cls.non_negative_integer(
				payload, "private_network_throughput_mibps"
			),
			public_network_throughput_mibps=public_network_throughput_mibps,
			public_ipv4=public_ipv4,
			public_ipv6=public_ipv6,
			metadata=cls.metadata_map(payload),
			firewall=FirewallConfiguration.from_value(payload.get("firewall")),
			tags=cls.tag_map(payload),
			placement_rules=AffinityRules.from_value(payload.get("placement_rules")),
		)

	@staticmethod
	def ssh_keys_tuple(payload: dict[str, Any]) -> tuple[str, ...]:
		"""Return the authorized keys from a list or from a newline-separated block."""
		value = payload.get("ssh_keys") or []
		if isinstance(value, str):
			value = value.splitlines()
		if not isinstance(value, list) or any(not isinstance(key, str) for key in value):
			raise ValueError("SSH keys must be a list of strings.")

		return tuple(key.strip() for key in value if key.strip())

	@staticmethod
	def non_negative_integer(payload: dict[str, Any], field_name: str) -> int:
		"""Return one optional non-negative integer."""
		value = payload.get(field_name) or 0
		if not isinstance(value, int) or isinstance(value, bool) or value < 0:
			raise ValueError(f"{field_name} must be a non-negative integer.")
		return value

	@staticmethod
	def tag_map(payload: dict[str, Any]) -> dict[str, str]:
		"""Return the VM tags. The Virtual Machine record trims them and applies the tag limits."""
		value = payload.get("tags") or {}
		if not isinstance(value, dict) or any(
			not isinstance(key, str) or not isinstance(item, str) for key, item in value.items()
		):
			raise ValueError("Tags must be a string-to-string map.")

		return dict(value)

	@staticmethod
	def metadata_map(payload: dict[str, Any]) -> dict[str, str]:
		"""Return validated metadata with clean keys."""
		value = payload.get("metadata", {})
		if not isinstance(value, dict):
			raise ValueError("Metadata must be a string-to-string map.")
		if len(value) > MAXIMUM_METADATA_COUNT:
			raise ValueError("Metadata cannot contain more than 16 entries.")

		metadata: dict[str, str] = {}
		for key, item in value.items():
			if not isinstance(key, str) or not isinstance(item, str):
				raise ValueError("Metadata keys and values must be strings.")
			key = key.strip()
			if not key:
				raise ValueError("Metadata key cannot be empty.")
			if key in metadata:
				raise ValueError(f"Metadata key {key!r} appears more than once.")
			metadata[key] = item
		if (
			len(json.dumps(metadata, ensure_ascii=False, separators=(",", ":")).encode())
			> MAXIMUM_METADATA_BYTES
		):
			raise ValueError("Metadata must not exceed 48 KiB.")
		return metadata

	@staticmethod
	def positive_integer(payload: dict[str, Any], field_name: str, label: str) -> int:
		"""Return one required positive integer."""
		value = payload.get(field_name)
		if not isinstance(value, int) or isinstance(value, bool) or value <= 0:
			raise ValueError(f"{label} must be a positive integer.")
		return value
