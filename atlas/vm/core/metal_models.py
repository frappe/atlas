from __future__ import annotations

from dataclasses import asdict, dataclass, field, fields
from datetime import datetime
from typing import Any

from frappe.utils import convert_utc_to_system_timezone

from atlas.vm.core.models import Route, parse_routes


@dataclass(frozen=True, slots=True)
class MetalHostCompatibility:
	"""Store host facts from the last successful sync."""

	architecture: str
	cpu_profile: str
	cpu_vendor: str
	cpu_model: str
	cpu_features: str
	snapshot_host: str
	tsc_khz: int
	tsc_scaling: bool
	default_cpu_template_error: str = ""
	has_tpm: bool = False

	@classmethod
	def from_dict(cls, value: object) -> MetalHostCompatibility:
		"""Validate the optional sync report at the Metal boundary."""
		report = object_value(value, "host_compatibility")
		strings = {
			field: string_field(report, field)
			for field in (
				"architecture",
				"cpu_profile",
				"cpu_vendor",
				"cpu_model",
				"cpu_features",
				"snapshot_host",
			)
		}
		if not all(strings.values()) or strings["architecture"] not in {"amd64", "arm64"}:
			raise ValueError("Host compatibility report is incomplete")
		return cls(
			**strings,
			tsc_khz=integer_field(report, "tsc_khz"),
			tsc_scaling=boolean_field(report, "tsc_scaling"),
			default_cpu_template_error=string_field(report, "default_cpu_template_error", default=""),
			has_tpm=boolean_field(report, "has_tpm", default=False),
		)


@dataclass(frozen=True, slots=True)
class MetalCompute:
	"""Store the desired compute configuration."""

	cpu_millicores: int
	memory_mib: int
	sleep_after_idle_seconds: int
	is_burstable: bool = False
	baseline_cpu_millicores: int = 0
	sliding_window_minutes: int = 0


@dataclass(frozen=True, slots=True)
class MetalDisk:
	"""Store desired disk size and rate limits."""

	size_mib: int
	throughput_mibps: int
	iops: int


@dataclass(frozen=True, slots=True)
class MetalImageArtifact:
	"""Store the digest for one image artifact."""

	sha256: str


@dataclass(frozen=True, slots=True)
class MetalImage:
	"""Store the desired image identity and cache policy."""

	ref: str
	architecture: str
	rootfs: MetalImageArtifact
	kernel: MetalImageArtifact
	cache_image: bool
	memory_snapshot: bool
	memory_snapshot_configuration: dict[str, int] | None


@dataclass(frozen=True, slots=True)
class MetalNetwork:
	"""Store the complete desired network specification."""

	public_ipv4: str
	wireguard_mesh_ipv6: str
	routes: tuple[Route, ...]
	is_network_gateway: bool
	is_accessible_via_wireguard_gateway: bool
	public_ipv6: str
	private_network_throughput_mibps: int
	public_network_throughput_mibps: int
	firewall: MetalFirewall


@dataclass(frozen=True, slots=True)
class MetalFirewallRule:
	"""Store one desired firewall allow rule."""

	protocol: str
	ports: str
	cidrs: tuple[str, ...]

	def as_dict(self) -> dict[str, Any]:
		"""Return a JSON-compatible rule."""
		return {"protocol": self.protocol, "ports": self.ports, "cidrs": list(self.cidrs)}


@dataclass(frozen=True, slots=True)
class MetalFirewall:
	"""Store the complete desired firewall configuration."""

	enabled: bool
	inbound: tuple[MetalFirewallRule, ...]
	outbound: tuple[MetalFirewallRule, ...]
	blocked_ports: tuple[str, ...]

	def as_dict(self) -> dict[str, Any]:
		"""Return a JSON-compatible firewall configuration."""
		return {
			"enabled": self.enabled,
			"inbound": [rule.as_dict() for rule in self.inbound],
			"outbound": [rule.as_dict() for rule in self.outbound],
			"blocked_ports": list(self.blocked_ports),
		}


@dataclass(frozen=True, slots=True)
class MetalGuest:
	"""Store the desired guest configuration that Metal can return."""

	hostname: str
	ssh_keys: tuple[str, ...]
	metadata: dict[str, str]


@dataclass(frozen=True, slots=True)
class MetalDesiredState:
	"""Store one desired virtual machine state."""

	generation: int
	restart_generation: int
	state: str
	is_rescue_mode_enabled: bool
	compute: MetalCompute
	disk: MetalDisk
	image: MetalImage
	network: MetalNetwork
	guest: MetalGuest


@dataclass(frozen=True, slots=True)
class MetalObservedDisk:
	"""Store the observed disk usage."""

	used_mib: int


@dataclass(frozen=True, slots=True)
class MetalObservedNetwork:
	"""Store host-derived network data."""

	mac: str


@dataclass(frozen=True, slots=True)
class MetalOperationError:
	"""Store safe data for one reconciliation error."""

	code: str
	message: str
	updated_at: str


@dataclass(frozen=True, slots=True)
class MetalSleepArtifact:
	"""Store completion of one sleep artifact upload."""

	uploaded: bool
	object_key: str = ""
	# part_count is how many objects hold an uploaded artifact, or 0 for one object.
	part_count: int = 0

	@classmethod
	def from_dict(cls, value: object) -> MetalSleepArtifact:
		"""Validate one sleep artifact status from Metal."""
		artifact = object_value(value, "sleep artifact")
		content = artifact.get("artifact")
		part_count = (
			integer_field(object_value(content, "artifact"), "part_count", default=0) if content else 0
		)
		return cls(
			uploaded=boolean_field(artifact, "uploaded"),
			object_key=string_field(artifact, "object_key", default=""),
			part_count=part_count,
		)


@dataclass(frozen=True, slots=True)
class MetalSleepSnapshot:
	"""Identify a sleep checkpoint and its selected artifacts."""

	id: str
	memory: MetalSleepArtifact | None
	disk: MetalSleepArtifact | None

	@classmethod
	def from_dict(cls, value: object) -> MetalSleepSnapshot:
		"""Validate sleep snapshot status at the Metal boundary."""
		snapshot = object_value(value, "sleep_snapshot")
		artifacts = {}
		for name in ("memory", "disk"):
			artifact = snapshot.get(name)
			artifacts[name] = MetalSleepArtifact.from_dict(artifact) if artifact is not None else None
		return cls(id=string_field(snapshot, "id"), **artifacts)


@dataclass(frozen=True, slots=True)
class MetalObservedState:
	"""Store one observed virtual machine state."""

	generation: int
	restart_generation: int
	state: str
	sleep_state: str
	is_in_rescue_mode: bool
	last_request_at: str
	phase: str
	operation_id: str
	operation_started_at: str
	updated_at: str
	disk: MetalObservedDisk
	network: MetalObservedNetwork
	error: MetalOperationError | None
	sleep_snapshot: MetalSleepSnapshot | None = None


@dataclass(frozen=True, slots=True)
class MetalVirtualMachine:
	"""Store the desired and observed state from Metal."""

	id: str
	desired: MetalDesiredState
	observed: MetalObservedState

	@classmethod
	def from_dict(cls, value: dict[str, Any]) -> MetalVirtualMachine:
		"""Parse one Metal virtual machine response."""
		desired = object_field(value, "desired")
		observed = object_field(value, "observed")
		return cls(
			id=string_field(value, "id"),
			desired=parse_desired_state(desired),
			observed=parse_observed_state(observed),
		)

	def as_dict(self) -> dict[str, Any]:
		"""Return a JSON-compatible object."""
		return asdict(self)


@dataclass(frozen=True, slots=True)
class MetalComputeUsage:
	"""Store cumulative CPU time and current memory use."""

	cpu_microseconds: int
	memory_bytes: int


@dataclass(frozen=True, slots=True)
class MetalDiskUsage:
	"""Store disk size, configured limits, and sampled I/O rates."""

	size_mib: int
	used_mib: int
	throughput_limit_mibps: int = 0
	iops_limit: int = 0
	read_bytes_per_second: int = 0
	write_bytes_per_second: int = 0
	read_milli_iops: int = 0
	write_milli_iops: int = 0


@dataclass(frozen=True, slots=True)
class MetalNetworkUsage:
	"""Store cumulative received and sent IP traffic counters."""

	received_bytes: int
	received_packets: int
	sent_bytes: int
	sent_packets: int
	sent_icmp_packets: int = 0
	sent_udp_packets: int = 0
	sent_tcp_syn_packets: int = 0
	sent_tcp_rst_packets: int = 0


@dataclass(frozen=True, slots=True)
class MetalGuestMemory:
	"""Store the memory use that the guest kernel reports."""

	total_bytes: int = 0
	free_bytes: int = 0
	available_bytes: int = 0
	cached_bytes: int = 0
	swap_total_bytes: int = 0
	swap_free_bytes: int = 0


@dataclass(frozen=True, slots=True)
class MetalGuestFilesystem:
	"""Store the size and use of the guest root file system."""

	size_bytes: int = 0
	used_bytes: int = 0
	inodes_total: int = 0
	inodes_used: int = 0


@dataclass(frozen=True, slots=True)
class MetalGuestUsage:
	"""Store the usage report of the guest agent. The defaults describe a guest that did not answer."""

	load_average: tuple[float, float, float] = (0.0, 0.0, 0.0)
	memory: MetalGuestMemory = field(default_factory=MetalGuestMemory)
	root_filesystem: MetalGuestFilesystem = field(default_factory=MetalGuestFilesystem)
	system_state: str = "unreachable"

	@classmethod
	def from_dict(cls, value: dict[str, Any]) -> MetalGuestUsage:
		load_average = value.get("load_average")
		if (
			not isinstance(load_average, list)
			or len(load_average) != 3
			or any(not isinstance(item, int | float) or isinstance(item, bool) for item in load_average)
		):
			raise ValueError("load_average must hold three numbers")
		memory = object_field(value, "memory")
		root_filesystem = object_field(value, "root_filesystem")
		return cls(
			load_average=(float(load_average[0]), float(load_average[1]), float(load_average[2])),
			memory=MetalGuestMemory(
				**{item.name: integer_field(memory, item.name) for item in fields(MetalGuestMemory)}
			),
			root_filesystem=MetalGuestFilesystem(
				**{
					item.name: integer_field(root_filesystem, item.name)
					for item in fields(MetalGuestFilesystem)
				}
			),
			system_state=string_field(value, "system_state", default="unknown"),
		)


@dataclass(frozen=True, slots=True)
class MetalVirtualMachineMetricsSample:
	timestamp: int
	up: bool
	compute: MetalComputeUsage
	disk: MetalDiskUsage
	network: MetalNetworkUsage
	guest: MetalGuestUsage = field(default_factory=MetalGuestUsage)

	@classmethod
	def from_dict(cls, value: dict[str, Any]) -> MetalVirtualMachineMetricsSample:
		compute = object_field(value, "compute")
		disk = object_field(value, "disk")
		network = object_field(value, "network")
		guest = value.get("guest")
		return cls(
			timestamp=integer_field(value, "timestamp"),
			up=boolean_field(value, "up"),
			compute=MetalComputeUsage(
				cpu_microseconds=integer_field(compute, "cpu_microseconds"),
				memory_bytes=integer_field(compute, "memory_bytes"),
			),
			disk=MetalDiskUsage(
				size_mib=integer_field(disk, "size_mib"),
				used_mib=integer_field(disk, "used_mib"),
				throughput_limit_mibps=integer_field(disk, "throughput_limit_mibps", default=0),
				iops_limit=integer_field(disk, "iops_limit", default=0),
				read_bytes_per_second=integer_field(disk, "read_bytes_per_second", default=0),
				write_bytes_per_second=integer_field(disk, "write_bytes_per_second", default=0),
				read_milli_iops=integer_field(disk, "read_milli_iops", default=0),
				write_milli_iops=integer_field(disk, "write_milli_iops", default=0),
			),
			network=MetalNetworkUsage(
				received_bytes=integer_field(network, "received_bytes"),
				received_packets=integer_field(network, "received_packets"),
				sent_bytes=integer_field(network, "sent_bytes"),
				sent_packets=integer_field(network, "sent_packets"),
				sent_icmp_packets=integer_field(network, "sent_icmp_packets", default=0),
				sent_udp_packets=integer_field(network, "sent_udp_packets", default=0),
				sent_tcp_syn_packets=integer_field(network, "sent_tcp_syn_packets", default=0),
				sent_tcp_rst_packets=integer_field(network, "sent_tcp_rst_packets", default=0),
			),
			guest=MetalGuestUsage.from_dict(object_value(guest, "guest"))
			if guest is not None
			else MetalGuestUsage(),
		)


@dataclass(frozen=True, slots=True)
class MetalVirtualMachineMetrics:
	samples: tuple[MetalVirtualMachineMetricsSample, ...]
	sample_interval_seconds: int = 0

	@classmethod
	def from_dict(cls, value: dict[str, Any]) -> MetalVirtualMachineMetrics:
		samples = value.get("samples")
		if not isinstance(samples, list):
			raise ValueError("samples must be a list")
		return cls(
			samples=tuple(
				MetalVirtualMachineMetricsSample.from_dict(object_value(sample, "sample"))
				for sample in samples
			),
			sample_interval_seconds=integer_field(value, "sample_interval_seconds", default=0),
		)


@dataclass(frozen=True, slots=True)
class MetalCPUBurstStatus:
	"""A burstable VM's sliding window average and current CPU limit."""

	cpu_millicores: int
	baseline_cpu_millicores: int
	release_cpu_millicores: int
	sliding_window_minutes: int
	# None until metald has CPU samples of the VM in memory.
	average_cpu_millicores: int | None
	# None when the VM is not running.
	cpu_limit_millicores: int | None
	is_limited: bool
	up_seconds: int
	idle_seconds: int
	reset_at: datetime | None

	@classmethod
	def from_dict(cls, value: dict[str, Any]) -> MetalCPUBurstStatus:
		return cls(
			cpu_millicores=integer_field(value, "cpu_millicores"),
			baseline_cpu_millicores=integer_field(value, "baseline_cpu_millicores"),
			release_cpu_millicores=integer_field(value, "release_cpu_millicores"),
			sliding_window_minutes=integer_field(value, "sliding_window_minutes"),
			average_cpu_millicores=(
				integer_field(value, "average_cpu_millicores") if "average_cpu_millicores" in value else None
			),
			cpu_limit_millicores=(
				integer_field(value, "cpu_limit_millicores") if "cpu_limit_millicores" in value else None
			),
			is_limited=boolean_field(value, "is_limited"),
			up_seconds=integer_field(value, "up_seconds"),
			idle_seconds=integer_field(value, "idle_seconds"),
			reset_at=timestamp_field(value, "reset_at"),
		)


def parse_desired_state(value: dict[str, Any]) -> MetalDesiredState:
	"""Parse the desired half of a Metal VM response."""
	compute = object_field(value, "compute")
	disk = object_field(value, "disk")
	image = object_field(value, "image")
	network = object_field(value, "network")
	firewall = object_field(network, "firewall")
	guest = object_field(value, "guest")
	return MetalDesiredState(
		generation=integer_field(value, "generation"),
		restart_generation=integer_field(value, "restart_generation"),
		state=string_field(value, "state"),
		is_rescue_mode_enabled=boolean_field(value, "is_rescue_mode_enabled", default=False),
		compute=MetalCompute(
			cpu_millicores=integer_field(compute, "cpu_millicores"),
			memory_mib=integer_field(compute, "memory_mib"),
			sleep_after_idle_seconds=integer_field(compute, "sleep_after_idle_seconds"),
			# A host that is not upgraded yet omits the burst fields.
			is_burstable=boolean_field(compute, "is_burstable", default=False),
			baseline_cpu_millicores=integer_field(compute, "baseline_cpu_millicores", default=0),
			sliding_window_minutes=integer_field(compute, "sliding_window_minutes", default=0),
		),
		disk=MetalDisk(
			size_mib=integer_field(disk, "size_mib"),
			throughput_mibps=integer_field(disk, "throughput_mibps"),
			iops=integer_field(disk, "iops"),
		),
		image=parse_image(image),
		network=MetalNetwork(
			public_ipv4=string_field(network, "public_ipv4", default=""),
			wireguard_mesh_ipv6=string_field(network, "wireguard_mesh_ipv6"),
			routes=parse_routes(network.get("routes") or []),
			is_network_gateway=boolean_field(network, "is_network_gateway", default=False),
			is_accessible_via_wireguard_gateway=boolean_field(
				network, "is_accessible_via_wireguard_gateway", default=False
			),
			public_ipv6=string_field(network, "public_ipv6", default=""),
			private_network_throughput_mibps=integer_field(network, "private_network_throughput_mibps"),
			public_network_throughput_mibps=integer_field(network, "public_network_throughput_mibps"),
			firewall=MetalFirewall(
				enabled=boolean_field(firewall, "enabled"),
				inbound=parse_firewall_rules(firewall, "inbound"),
				outbound=parse_firewall_rules(firewall, "outbound"),
				blocked_ports=string_tuple_field(firewall, "blocked_ports")
				if "blocked_ports" in firewall
				else (),
			),
		),
		guest=MetalGuest(
			hostname=string_field(guest, "hostname"),
			ssh_keys=string_tuple_field(guest, "ssh_keys"),
			metadata=string_map_field(guest, "metadata"),
		),
	)


def parse_firewall_rules(value: dict[str, Any], field_name: str) -> tuple[MetalFirewallRule, ...]:
	"""Parse one firewall direction from a Metal response."""
	rules = value.get(field_name)
	if not isinstance(rules, list):
		raise ValueError(f"{field_name} must be a list")

	parsed_rules = []
	for rule in rules:
		rule_object = object_value(rule, field_name)
		parsed_rules.append(
			MetalFirewallRule(
				protocol=string_field(rule_object, "protocol"),
				ports=string_field(rule_object, "ports", default=""),
				cidrs=string_tuple_field(rule_object, "cidrs"),
			)
		)
	return tuple(parsed_rules)


def parse_image(value: dict[str, Any]) -> MetalImage:
	"""Parse the image object of a Metal VM response."""
	configuration = value.get("memory_snapshot_configuration")
	if configuration is not None:
		configuration = integer_map(configuration, "memory_snapshot_configuration")
	return MetalImage(
		ref=string_field(value, "ref"),
		architecture=string_field(value, "architecture"),
		rootfs=MetalImageArtifact(sha256=string_field(object_field(value, "rootfs"), "sha256")),
		kernel=MetalImageArtifact(sha256=string_field(object_field(value, "kernel"), "sha256")),
		cache_image=boolean_field(value, "cache_image"),
		memory_snapshot=boolean_field(value, "memory_snapshot"),
		memory_snapshot_configuration=configuration,
	)


def parse_observed_state(value: dict[str, Any]) -> MetalObservedState:
	"""Parse the observed half of a Metal VM response."""
	error_value = value.get("error")
	operation_error = None
	if error_value is not None:
		error_object = object_value(error_value, "error")
		operation_error = MetalOperationError(
			code=string_field(error_object, "code"),
			message=string_field(error_object, "message"),
			updated_at=string_field(error_object, "updated_at"),
		)
	return MetalObservedState(
		generation=integer_field(value, "generation"),
		restart_generation=integer_field(value, "restart_generation"),
		state=string_field(value, "state"),
		sleep_state=sleep_state_field(value),
		is_in_rescue_mode=boolean_field(value, "is_in_rescue_mode", default=False),
		last_request_at=string_field(value, "last_request_at", default=""),
		phase=string_field(value, "phase", default=""),
		operation_id=string_field(value, "operation_id", default=""),
		operation_started_at=string_field(value, "operation_started_at", default=""),
		updated_at=string_field(value, "updated_at"),
		disk=MetalObservedDisk(used_mib=integer_field(object_field(value, "disk"), "used_mib")),
		network=MetalObservedNetwork(mac=string_field(object_field(value, "network"), "mac", default="")),
		error=operation_error,
		sleep_snapshot=(
			MetalSleepSnapshot.from_dict(value["sleep_snapshot"])
			if value.get("sleep_snapshot") is not None
			else None
		),
	)


def object_field(value: dict[str, Any], field_name: str) -> dict[str, Any]:
	"""Return one nested object, or an empty mapping when it is absent."""
	return object_value(value.get(field_name), field_name)


def object_value(value: object, field_name: str) -> dict[str, Any]:
	"""Return one nested object value under a key."""
	if not isinstance(value, dict) or any(not isinstance(key, str) for key in value):
		raise ValueError(f"{field_name} must be an object")
	return value


def string_field(value: dict[str, Any], field_name: str, *, default: str | None = None) -> str:
	"""Return one string field, or an empty string."""
	field_value = value.get(field_name, default)
	if not isinstance(field_value, str):
		raise ValueError(f"{field_name} must be a string")
	return field_value


def sleep_state_field(value: dict[str, Any]) -> str:
	"""Return the sleep state. A metald older than Atlas reports coma as comatose."""
	sleep_state = string_field(value, "sleep_state", default="")
	return "coma" if sleep_state == "comatose" else sleep_state


def timestamp_field(value: dict[str, Any], field_name: str) -> datetime | None:
	"""Return one RFC 3339 timestamp as a naive site-timezone value.

	Metal sends UTC with nanosecond precision, which a Datetime column rejects.
	Go marshals an unset time as year 1, which is not a real timestamp.
	"""
	field_value = value.get(field_name)
	if not field_value:
		return None
	if not isinstance(field_value, str):
		raise ValueError(f"{field_name} must be a string")

	parsed = datetime.fromisoformat(field_value)
	if parsed.year == 1:
		return None

	return convert_utc_to_system_timezone(parsed).replace(tzinfo=None)


def integer_field(value: dict[str, Any], field_name: str, *, default: int | None = None) -> int:
	"""Return one non-negative integer field, with an optional default."""
	field_value = value.get(field_name, default)
	if not isinstance(field_value, int) or isinstance(field_value, bool) or field_value < 0:
		raise ValueError(f"{field_name} must be a non-negative integer")
	return field_value


def boolean_field(value: dict[str, Any], field_name: str, *, default: bool | None = None) -> bool:
	"""Return one boolean field, or its default."""
	field_value = value.get(field_name, default)
	if not isinstance(field_value, bool):
		raise ValueError(f"{field_name} must be a boolean")
	return field_value


def string_tuple_field(value: dict[str, Any], field_name: str) -> tuple[str, ...]:
	"""Return one list of strings as a tuple."""
	field_value = value.get(field_name)
	if not isinstance(field_value, list) or any(not isinstance(item, str) for item in field_value):
		raise ValueError(f"{field_name} must be a string list")
	return tuple(field_value)


def string_map_field(value: dict[str, Any], field_name: str) -> dict[str, str]:
	"""Return one string-to-string map."""
	field_value = object_field(value, field_name)
	if any(not isinstance(item, str) for item in field_value.values()):
		raise ValueError(f"{field_name} values must be strings")
	return dict(field_value)


def integer_map(value: object, field_name: str) -> dict[str, int]:
	"""Return one string-to-integer map."""
	field_value = object_value(value, field_name)
	if any(not isinstance(item, int) or isinstance(item, bool) or item < 0 for item in field_value.values()):
		raise ValueError(f"{field_name} values must be non-negative integers")
	return dict(field_value)
