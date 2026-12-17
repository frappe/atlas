from __future__ import annotations

import base64
import ipaddress
import re
import time
from datetime import datetime
from time import monotonic
from typing import TYPE_CHECKING, Any
from urllib.parse import quote

import frappe
import requests
from frappe.monitor import get_trace_id

from atlas.atlas.core.telemetry.events import count, observe
from atlas.atlas.core.tls.metal import ca_file, client_certificate_files
from atlas.vm.core.metal_models import MetalCPUBurstStatus, MetalVirtualMachine, MetalVirtualMachineMetrics

if TYPE_CHECKING:
	from atlas.metal_server.doctype.metal_server.metal_server import MetalServer

# Replace resource IDs to keep one metric series per route.
METAL_ROUTE_IDENTIFIER = re.compile(r"^(/v1/(?:vms|migrations|snapshots)/)[^/]+")


class MetalClientError(Exception):
	"""Store details for one failed Metal request."""

	def __init__(
		self,
		message: str,
		*,
		status: int | None = None,
		code: str | None = None,
		retryable: bool = False,
		uncertain: bool = False,
	) -> None:
		super().__init__(message)
		self.status = status
		self.code = code
		self.retryable = retryable
		self.uncertain = uncertain

	@property
	def is_not_found(self) -> bool:
		"""Report whether Metal answered that the resource does not exist."""
		return self.status == 404

	@property
	def is_insufficient_capacity(self) -> bool:
		"""Report whether the host has no room for a compute or disk increase."""
		return self.status == 409 and self.code == "insufficient_capacity"

	@property
	def is_in_rescue_mode(self) -> bool:
		"""Report whether rescue mode does not allow the request."""
		return self.status == 409 and self.code == "in_rescue_mode"

	@property
	def is_disk_locked(self) -> bool:
		"""Report whether the host data is locked until Atlas sends its key."""
		return self.status == 503 and self.code == "disk_locked"


class MetalClient:
	"""Call the Metal API on one bare-metal Server."""

	api_port = 9000
	coordination_port = 9001
	timeout_seconds = (5, 60)
	create_timeout_seconds = (5, 60)
	status_timeout_seconds = (5, 30)
	status_attempts = 3
	status_budget_seconds = 30
	retry_delay_seconds = 2
	snapshot_timeout_seconds = (5, 3600)

	def __init__(self, server: "MetalServer") -> None:
		self.server_name = server.name
		self.base_url = self.get_api_url(server)
		self.ca_file = ca_file()
		self.client_certificate = client_certificate_files()

	@classmethod
	def get_api_url(cls, server: "MetalServer") -> str:
		"""Return the Metal control address on the server wg0."""
		return f"https://[{cls.get_wireguard_address(server)}]:{cls.api_port}"

	@classmethod
	def get_coordination_url(cls, server: "MetalServer") -> str:
		"""Return the Metal coordination URL on the selected migration network."""
		return f"https://{cls.get_coordination_address(server)}"

	@classmethod
	def get_coordination_address(cls, server: "MetalServer") -> str:
		"""Return the coordination host and port on the migration network that Atlas Settings selects."""
		if server.settings.is_migration_on_wireguard:
			return f"[{cls.get_wireguard_address(server)}]:{cls.coordination_port}"
		try:
			address = ipaddress.IPv4Address(server.private_ipv4_address)
		except ipaddress.AddressValueError as error:
			raise MetalClientError(f"Server {server.name} has no valid private IPv4 address") from error
		return f"{address}:{cls.coordination_port}"

	@staticmethod
	def get_wireguard_address(server: "MetalServer") -> ipaddress.IPv6Address:
		"""Return the validated wg0 address of one server."""
		if not server.wireguard_ip_address:
			raise MetalClientError(f"Server {server.name} has no WireGuard IP address")
		try:
			return ipaddress.IPv6Address(server.wireguard_ip_address)
		except (ipaddress.AddressValueError, TypeError) as error:
			raise MetalClientError(f"Server {server.name} has an invalid WireGuard IP address") from error

	def get_console_connection(self, virtual_machine_id: str, mode: str = "tty") -> dict[str, str]:
		"""Return the websocket URL for a VM console. The bridge holds the client certificate."""
		websocket_url = self.base_url.replace("https://", "wss://", 1)
		return {"url": f"{websocket_url}/v1/vms/{quote(virtual_machine_id, safe='')}/console?mode={mode}"}

	def put_virtual_machine(self, virtual_machine_id: str, request: dict[str, Any]) -> MetalVirtualMachine:
		"""Store one VM request under its stable Atlas ID."""
		response = self._request(
			"PUT",
			f"/v1/vms/{quote(virtual_machine_id, safe='')}",
			json=request,
			expected_status=202,
			uncertain_on_failure=True,
			timeout=self.create_timeout_seconds,
		)
		return self._virtual_machine(response)

	def get_virtual_machine(self, virtual_machine_id: str) -> MetalVirtualMachine:
		"""Return the desired and observed state for one VM."""
		response = self._request(
			"GET",
			f"/v1/vms/{quote(virtual_machine_id, safe='')}",
			timeout=self.status_timeout_seconds,
			attempts=self.status_attempts,
			budget_seconds=self.status_budget_seconds,
		)
		return self._virtual_machine(response)

	def get_versions(self) -> dict[str, str]:
		"""Return the metald, Atlas WG Mesh, and Firecracker versions on the host."""
		return self._request(
			"GET",
			"/v1/versions",
			timeout=self.status_timeout_seconds,
			attempts=self.status_attempts,
			budget_seconds=self.status_budget_seconds,
		)

	def offload_sleep_state(self, virtual_machine_id: str, request: dict[str, Any]) -> MetalVirtualMachine:
		"""Request upload and eviction of selected sleep artifacts."""
		response = self._request(
			"POST",
			f"/v1/vms/{quote(virtual_machine_id, safe='')}/sleep-state",
			json=request,
			expected_status=202,
			uncertain_on_failure=True,
		)
		return self._virtual_machine(response)

	def refresh_sleep_state(self, virtual_machine_id: str, request: dict[str, Any]) -> MetalVirtualMachine:
		"""Refresh GET URLs without waking the VM."""
		response = self._request(
			"PATCH",
			f"/v1/vms/{quote(virtual_machine_id, safe='')}/sleep-state",
			json=request,
			expected_status=202,
			uncertain_on_failure=True,
		)
		return self._virtual_machine(response)

	def get_virtual_machine_metrics(
		self,
		virtual_machine_id: str,
		*,
		start: datetime | None = None,
		end: datetime | None = None,
		max_samples: int | None = None,
	) -> MetalVirtualMachineMetrics:
		params = {
			name: value.isoformat() for name, value in (("start", start), ("end", end)) if value is not None
		}
		if max_samples is not None:
			params["max_samples"] = str(max_samples)
		response = self._request(
			"GET",
			f"/v1/vms/{quote(virtual_machine_id, safe='')}/metrics",
			params=params,
			timeout=self.status_timeout_seconds,
			attempts=self.status_attempts,
			budget_seconds=self.status_budget_seconds,
		)
		return self._virtual_machine_metrics(response)

	def get_virtual_machine_cpu_burst(self, virtual_machine_id: str) -> MetalCPUBurstStatus:
		"""Return the sliding window average and current CPU limit of one burstable VM."""
		response = self._request(
			"GET",
			f"/v1/vms/{quote(virtual_machine_id, safe='')}/cpu-burst",
			timeout=self.status_timeout_seconds,
			attempts=self.status_attempts,
			budget_seconds=self.status_budget_seconds,
		)
		try:
			return MetalCPUBurstStatus.from_dict(response)
		except ValueError as error:
			raise MetalClientError("Metal returned an invalid CPU burst status response") from error

	def request_virtual_machine_restart(self, virtual_machine_id: str) -> MetalVirtualMachine:
		"""Store a restart request for one VM."""
		response = self._request(
			"POST",
			f"/v1/vms/{quote(virtual_machine_id, safe='')}/restart",
			expected_status=202,
			uncertain_on_failure=True,
		)
		return self._virtual_machine(response)

	def reset_virtual_machine_cpu_burst(self, virtual_machine_id: str) -> MetalVirtualMachine:
		"""Make one VM's sliding window ignore its CPU samples before now."""
		response = self._request(
			"POST",
			f"/v1/vms/{quote(virtual_machine_id, safe='')}/cpu-burst/reset",
			expected_status=200,
			uncertain_on_failure=True,
		)
		return self._virtual_machine(response)

	def delete_virtual_machine(self, virtual_machine_id: str) -> MetalVirtualMachine:
		"""Store a removal request for one VM."""
		response = self._request(
			"DELETE",
			f"/v1/vms/{quote(virtual_machine_id, safe='')}",
			expected_status=202,
			uncertain_on_failure=True,
		)
		return self._virtual_machine(response)

	def set_virtual_machine_power_state(self, virtual_machine_id: str, state: str) -> MetalVirtualMachine:
		"""Replace the desired power state for one VM."""
		response = self._request(
			"PUT",
			f"/v1/vms/{quote(virtual_machine_id, safe='')}/power",
			json={"state": state},
			expected_status=202,
			uncertain_on_failure=True,
		)
		return self._virtual_machine(response)

	def set_virtual_machine_rescue_mode(
		self, virtual_machine_id: str, image: dict[str, Any]
	) -> MetalVirtualMachine:
		"""Store the rescue image for the next cold boot."""
		response = self._request(
			"PUT",
			f"/v1/vms/{quote(virtual_machine_id, safe='')}/rescue-mode",
			json={"image": image},
			expected_status=202,
			uncertain_on_failure=True,
		)
		return self._virtual_machine(response)

	def delete_virtual_machine_rescue_mode(self, virtual_machine_id: str) -> MetalVirtualMachine:
		"""Clear the rescue image for the next cold boot."""
		response = self._request(
			"DELETE",
			f"/v1/vms/{quote(virtual_machine_id, safe='')}/rescue-mode",
			expected_status=202,
			uncertain_on_failure=True,
		)
		return self._virtual_machine(response)

	def set_virtual_machine_kernel(
		self, virtual_machine_id: str, kernel: dict[str, str]
	) -> MetalVirtualMachine:
		"""Store a new kernel and cold restart one VM."""
		response = self._request(
			"PUT",
			f"/v1/vms/{quote(virtual_machine_id, safe='')}/kernel",
			json={"kernel": kernel},
			expected_status=202,
			uncertain_on_failure=True,
		)
		return self._virtual_machine(response)

	def replace_virtual_machine_ssh_keys(
		self, virtual_machine_id: str, ssh_keys: list[str]
	) -> MetalVirtualMachine:
		"""Replace all authorized SSH keys for one VM."""
		response = self._request(
			"PUT",
			f"/v1/vms/{quote(virtual_machine_id, safe='')}/ssh-keys",
			json={"ssh_keys": ssh_keys},
			expected_status=(200, 202),
			uncertain_on_failure=True,
		)
		return self._virtual_machine(response)

	def replace_virtual_machine_metadata(
		self, virtual_machine_id: str, metadata: dict[str, str]
	) -> MetalVirtualMachine:
		"""Replace all custom metadata for one VM with a plain string-to-string map."""
		response = self._request(
			"PUT",
			f"/v1/vms/{quote(virtual_machine_id, safe='')}/metadata",
			json={"metadata": metadata},
			expected_status=(200, 202),
			uncertain_on_failure=True,
		)
		return self._virtual_machine(response)

	def set_virtual_machine_network(
		self, virtual_machine_id: str, network: dict[str, Any]
	) -> MetalVirtualMachine:
		"""Replace the complete desired network for one VM."""
		response = self._request(
			"PUT",
			f"/v1/vms/{quote(virtual_machine_id, safe='')}/network",
			json=network,
			expected_status=202,
			uncertain_on_failure=True,
		)
		return self._virtual_machine(response)

	def set_virtual_machine_disk(self, virtual_machine_id: str, disk: dict[str, Any]) -> MetalVirtualMachine:
		"""Replace the complete desired disk for one VM."""
		response = self._request(
			"PUT",
			f"/v1/vms/{quote(virtual_machine_id, safe='')}/disk",
			json=disk,
			expected_status=202,
			uncertain_on_failure=True,
		)
		return self._virtual_machine(response)

	def set_virtual_machine_compute(
		self, virtual_machine_id: str, compute: dict[str, Any]
	) -> MetalVirtualMachine:
		"""Replace the complete desired compute object for one VM."""
		response = self._request(
			"PUT",
			f"/v1/vms/{quote(virtual_machine_id, safe='')}/compute",
			json=compute,
			expected_status=202,
			uncertain_on_failure=True,
		)
		return self._virtual_machine(response)

	def resize_virtual_machine(self, virtual_machine_id: str, shape: dict[str, int]) -> MetalVirtualMachine:
		"""Replace the complete VM resource and idle shutdown shape."""
		response = self._request(
			"PUT",
			f"/v1/vms/{quote(virtual_machine_id, safe='')}/resize",
			json=shape,
			expected_status=202,
			uncertain_on_failure=True,
		)
		return self._virtual_machine(response)

	def create_snapshot(self, virtual_machine_id: str) -> dict[str, Any]:
		"""Create local image staging for one VM."""
		return self._request(
			"POST",
			f"/v1/vms/{quote(virtual_machine_id, safe='')}/snapshots",
			expected_status=201,
			uncertain_on_failure=True,
			timeout=self.snapshot_timeout_seconds,
		)

	def start_snapshot_upload(self, snapshot_id: str, request: dict[str, Any]) -> None:
		"""Ask Metal to start uploading staged artifacts. Returns at once."""
		self._request(
			"POST",
			f"/v1/snapshots/{quote(snapshot_id, safe='')}/upload",
			json=request,
			expected_status=202,
			uncertain_on_failure=True,
			timeout=self.snapshot_timeout_seconds,
		)

	def get_snapshot(self, snapshot_id: str) -> dict[str, Any]:
		"""Get the upload status for one staged snapshot."""
		return self._request(
			"GET",
			f"/v1/snapshots/{quote(snapshot_id, safe='')}",
			timeout=self.snapshot_timeout_seconds,
		)

	def delete_snapshot(self, snapshot_id: str) -> None:
		"""Delete local image staging."""
		self._request(
			"DELETE",
			f"/v1/snapshots/{quote(snapshot_id, safe='')}",
			expected_status=204,
			uncertain_on_failure=True,
			timeout=self.snapshot_timeout_seconds,
		)

	def sync(
		self,
		wireguard_peers: list[dict[str, Any]],
		images: list[dict[str, Any]],
		privileged_vm_addresses: list[str],
		wireguard_gateway_routes: list[dict[str, str]],
		unicast: bool,
		wireguard_tunnel_count: int,
		storage_overcommit_factor: float = 1.0,
	) -> dict[str, Any]:
		"""Exchange controller and host state."""
		request = {
			"wireguard_peers": wireguard_peers,
			"images": images,
			"privileged_vm_addresses": privileged_vm_addresses,
			"wireguard_gateway_routes": wireguard_gateway_routes,
			"unicast": unicast,
			"wireguard_tunnel_count": wireguard_tunnel_count,
			"storage_overcommit_factor": storage_overcommit_factor,
		}
		return self._request("POST", "/v1/sync", json=request, uncertain_on_failure=True)

	def get_disk_encryption(self) -> dict[str, Any]:
		"""Return the data encryption state and the KMS copy of the data key."""
		return self._request("GET", "/v1/disk-encryption")

	def unlock_disk(self, envelope: bytes) -> None:
		"""Send the KMS plaintext of the data key envelope to a locked host."""
		self._request(
			"POST",
			"/v1/disk-encryption/unlock",
			json={"envelope": base64.b64encode(envelope).decode()},
			expected_status=204,
		)

	def put_migration(
		self,
		migration_id: str,
		virtual_machine_id: str,
		source: str,
		resize: dict[str, Any] | None = None,
		has_memory_snapshot: bool = False,
		allow_disk_only_fallback: bool = False,
	) -> dict[str, Any]:
		"""Store one migration request at the target host. Safe to repeat."""
		request: dict[str, Any] = {"virtual_machine_id": virtual_machine_id, "source": source}
		if resize is not None:
			request["resize"] = resize
		if has_memory_snapshot:
			request["has_memory_snapshot"] = True
			request["allow_disk_only_fallback"] = allow_disk_only_fallback
		return self._request(
			"PUT",
			f"/v1/migrations/{quote(migration_id, safe='')}",
			json=request,
			expected_status=202,
			uncertain_on_failure=True,
			timeout=self.create_timeout_seconds,
		)

	def get_migration(self, migration_id: str) -> dict[str, Any]:
		"""Return the status and progress for one migration at the target host."""
		return self._request(
			"GET",
			f"/v1/migrations/{quote(migration_id, safe='')}",
			timeout=self.status_timeout_seconds,
		)

	def abort_migration(self, migration_id: str) -> dict[str, Any]:
		"""Ask the target host to abort one migration. Safe to repeat."""
		return self._request(
			"POST",
			f"/v1/migrations/{quote(migration_id, safe='')}/abort",
			expected_status=202,
			uncertain_on_failure=True,
		)

	def finish_migration(self, migration_id: str) -> dict[str, Any]:
		"""Tell the target host that Atlas committed the VM. Safe to repeat."""
		return self._request(
			"POST",
			f"/v1/migrations/{quote(migration_id, safe='')}/finish",
			expected_status=202,
			uncertain_on_failure=True,
		)

	def restore_migration_source(self, migration_id: str, virtual_machine_id: str) -> dict[str, Any]:
		"""Ask the source host to start and unlock a stopped source. Safe to repeat."""
		return self._request(
			"POST",
			f"/v1/migrations/{quote(migration_id, safe='')}/restore-source",
			expected_status=202,
			uncertain_on_failure=True,
			json={"virtual_machine_id": virtual_machine_id},
		)

	def discard_migration(self, migration_id: str) -> dict[str, Any]:
		"""Ask a returned destination host to remove a migration whose source was restored."""
		return self._request(
			"POST",
			f"/v1/migrations/{quote(migration_id, safe='')}/discard",
			expected_status=202,
			uncertain_on_failure=True,
		)

	def _request(
		self,
		method: str,
		path: str,
		*,
		expected_status: int | tuple[int, ...] | None = None,
		uncertain_on_failure: bool = False,
		attempts: int = 1,
		budget_seconds: float | None = None,
		**kwargs: Any,
	) -> dict[str, Any]:
		"""Send one request, and repeat a retryable failure within the caller budget.

		Every attempt shares one deadline, so a repeated call never waits longer
		than a single call would. A caller that reads state while a user waits
		keeps its own latency.
		"""
		timeout = kwargs.pop("timeout", self.timeout_seconds)
		deadline = monotonic() + budget_seconds if budget_seconds else None

		for attempt in range(1, attempts + 1):
			try:
				return self._send(
					method,
					path,
					expected_status=expected_status,
					uncertain_on_failure=uncertain_on_failure,
					timeout=self._attempt_timeout(timeout, deadline),
					**kwargs,
				)
			except MetalClientError as error:
				if not error.retryable or attempt == attempts:
					raise
				if deadline and monotonic() + self.retry_delay_seconds >= deadline:
					raise
				time.sleep(self.retry_delay_seconds)

		raise AssertionError("unreachable")

	@staticmethod
	def _attempt_timeout(timeout: tuple[float, float], deadline: float | None) -> tuple[float, float]:
		"""Return the timeout for one attempt, narrowed to the remaining budget."""
		if deadline is None:
			return timeout

		connect, read = timeout
		return (connect, max(0.1, min(read, deadline - monotonic())))

	@property
	def session(self) -> requests.Session:
		"""Return this request's reusable mutual-TLS session for the host."""
		sessions = getattr(frappe.local, "metal_client_sessions", None)
		if sessions is None:
			sessions = {}
			frappe.local.metal_client_sessions = sessions
		session = sessions.get(self.base_url)
		if session is None:
			session = requests.Session()
			sessions[self.base_url] = session
		return session

	def _send(
		self,
		method: str,
		path: str,
		*,
		expected_status: int | tuple[int, ...] | None = None,
		uncertain_on_failure: bool = False,
		**kwargs: Any,
	) -> dict[str, Any]:
		timeout = kwargs.pop("timeout", self.timeout_seconds)
		started_at = time.perf_counter()
		try:
			response = self.session.request(
				method,
				f"{self.base_url}{path}",
				timeout=timeout,
				verify=self.ca_file,
				cert=self.client_certificate,
				headers=get_correlation_headers(),
				**kwargs,
			)
		except requests.RequestException as error:
			record_metal_request(self.server_name, method, path, "unreachable", started_at)
			raise MetalClientError(str(error), retryable=True, uncertain=uncertain_on_failure) from error
		record_metal_request(self.server_name, method, path, str(response.status_code), started_at)

		if response.status_code >= 400:
			message, code, response_retryable = self._error_data(response)
			retryable = (
				response_retryable
				if response_retryable is not None
				else response.status_code in {408, 429} or response.status_code >= 500
			)
			raise MetalClientError(
				message,
				status=response.status_code,
				code=code,
				retryable=retryable,
				uncertain=uncertain_on_failure and retryable,
			)
		expected_statuses = (expected_status,) if isinstance(expected_status, int) else expected_status
		if expected_statuses is not None and response.status_code not in expected_statuses:
			raise MetalClientError(
				f"Metal returned HTTP {response.status_code}, expected {expected_statuses}",
				status=response.status_code,
				uncertain=uncertain_on_failure,
			)
		if not response.content:
			return {}
		try:
			body = response.json()
		except ValueError as error:
			raise MetalClientError(
				"Metal returned invalid JSON",
				status=response.status_code,
				uncertain=uncertain_on_failure,
			) from error
		if not isinstance(body, dict):
			raise MetalClientError(
				"Metal returned a non-object JSON response",
				status=response.status_code,
				uncertain=uncertain_on_failure,
			)
		return body

	def _virtual_machine(self, response: dict[str, Any]) -> MetalVirtualMachine:
		try:
			return MetalVirtualMachine.from_dict(response)
		except ValueError as error:
			raise MetalClientError("Metal returned an invalid virtual machine response") from error

	def _virtual_machine_metrics(self, response: dict[str, Any]) -> MetalVirtualMachineMetrics:
		try:
			return MetalVirtualMachineMetrics.from_dict(response)
		except ValueError as error:
			raise MetalClientError("Metal returned an invalid virtual machine metrics response") from error

	@staticmethod
	def _error_data(response: requests.Response) -> tuple[str, str | None, bool | None]:
		try:
			body = response.json()
		except ValueError:
			return f"Metal returned HTTP {response.status_code}", None, None
		if isinstance(body, dict):
			error = body.get("error")
			if isinstance(error, dict):
				message = error.get("message")
				code = error.get("code")
				retryable = error.get("retryable")
				if isinstance(message, str):
					return (
						message,
						code if isinstance(code, str) else None,
						retryable if isinstance(retryable, bool) else None,
					)
		return f"Metal returned HTTP {response.status_code}", None, None


def get_correlation_headers() -> dict[str, str]:
	"""Send the ID of this Atlas request or job, so Metal logs the same ID."""
	trace_id = get_trace_id()
	return {"X-Request-ID": trace_id} if trace_id else {}


def get_metal_route(path: str) -> str:
	"""Return the route of a Metal path, with the VM, migration, or snapshot ID as :id."""
	return METAL_ROUTE_IDENTIFIER.sub(r"\1:id", path.partition("?")[0])


def record_metal_request(server_name: str, method: str, path: str, status: str, started_at: float) -> None:
	"""Count Metal calls and observe mutation latency, except frequent host syncs."""
	route = get_metal_route(path)
	duration = time.perf_counter() - started_at
	count("atlas_metal_requests_total", method=method, route=route, status=status, server=server_name)
	count("atlas_metal_request_duration_seconds_total", duration, method=method, route=route)
	if method != "GET" and route != "/v1/sync":
		observe("atlas_metal_request_duration_seconds", duration, method=method, route=route, status=status)
