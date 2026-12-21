import re
from typing import Any

from fastapi import HTTPException

from proxy_control.abuse import is_client_key

from .client import REQUEST_TIMEOUT_SECONDS, ProxyClient

# OpenResty took 5.6 s to replace 1,000,000 routes under traffic. A leader snapshot
# repair waits for this replace, so it must stay below SNAPSHOT_TIMEOUT_SECONDS (30 s).
FULL_MAP_TIMEOUT_SECONDS = 20
REDIRECT_URL = re.compile(r"https?://[^/?#\x00-\x20\x7f]+[^\x00-\x20\x7f]*")


class MappingStore:
	"""Manage the OpenResty maps: sites and domains map to an address, blocked clients to the reason."""

	def __init__(
		self,
		client: ProxyClient,
		reserved_subdomains: tuple[str, ...] | str = (),
		wildcard_domain: str = "",
		auto_proxy_host_prefixes: tuple[str, ...] = (),
	):
		self.client = client
		if isinstance(reserved_subdomains, str):
			reserved_subdomains = (reserved_subdomains,) if reserved_subdomains else ()
		self.reserved_subdomains = {value.lower() for value in reserved_subdomains}
		self.wildcard_zone = wildcard_domain.lower().removeprefix("*.").rstrip(".")
		self.auto_proxy_host_prefixes = auto_proxy_host_prefixes

	async def get(self, kind: str) -> dict[str, str]:
		self._validate_kind(kind)
		status, body = await self.client.request(
			"GET", f"/v1/{kind}", timeout_seconds=FULL_MAP_TIMEOUT_SECONDS
		)
		self._check_response(status, body)
		if not self._is_map(body):
			raise HTTPException(status_code=502, detail="proxy returned an invalid map")
		return body

	async def replace(self, kind: str, values: dict[str, str]) -> dict[str, Any]:
		"""Replace one complete map."""
		self._validate_kind(kind)
		return await self._forward(
			"PUT", f"/v1/{kind}", self._without_reserved(kind, values), FULL_MAP_TIMEOUT_SECONDS
		)

	async def update(self, kind: str, key: str, value: str) -> dict[str, Any]:
		self._validate_kind(kind)
		self._validate_key(kind, key)
		if kind == "blocks":
			return await self._forward("PUT", f"/v1/blocks/{key}", {"reason": value})

		self._validate_address(kind, key, value)
		return await self._forward("PATCH", f"/v1/{kind}/{key}", {"address": value})

	async def delete(self, kind: str, key: str) -> None:
		self._validate_kind(kind)
		self._validate_key(kind, key)
		await self._forward("DELETE", f"/v1/{kind}/{key}")

	def is_reserved(self, kind: str, key: str) -> bool:
		"""Report whether a key is the control subdomain."""
		if kind != "sites":
			return False
		name = key.lower()
		return name == "proxy" or name.startswith("proxy-") or name in self.reserved_subdomains

	def without_reserved(self, kind: str, values: dict[str, str]) -> dict[str, str]:
		"""Return a map without control subdomains."""
		return self._without_reserved(kind, values)

	def _validate_key(self, kind: str, key: str) -> None:
		if kind == "blocks" and not is_client_key(key):
			raise HTTPException(
				status_code=422,
				detail=f"{key} is not an IPv4 address or an IPv6 /64 such as 2001:db8:0:1::/64",
			)

		if self.is_reserved(kind, key):
			raise HTTPException(status_code=409, detail=f"{key} is reserved for the proxy control daemon")

		if kind == "domains" and key.startswith("*"):
			raise HTTPException(status_code=422, detail="custom-domain wildcard routes are not supported")

		if kind == "domains" and self._is_wildcard_subdomain(key):
			raise HTTPException(status_code=409, detail=f"{key} belongs in the site map")

	def _validate_address(self, kind: str, key: str, address: str) -> None:
		if not address.startswith(("http://", "https://")):
			# An auto-proxy name takes only a redirect, so no route can send it to another VM.
			if kind == "sites" and self._has_auto_proxy_prefix(key):
				raise HTTPException(status_code=409, detail=f"{key} is reserved for auto proxy traffic")
			return

		if kind != "sites":
			raise HTTPException(status_code=422, detail="only a site route can redirect")

		if not REDIRECT_URL.fullmatch(address):
			raise HTTPException(status_code=422, detail=f"{address!r} is not a valid redirect URL")

	def _without_reserved(self, kind: str, values: dict[str, str]) -> dict[str, str]:
		for key, address in values.items():
			self._validate_key(kind, key)
			self._validate_address(kind, key, address)
		return values

	def _is_wildcard_subdomain(self, key: str) -> bool:
		if not self.wildcard_zone:
			return False
		name = key.lower().rstrip(".")
		return name == self.wildcard_zone or name.endswith(f".{self.wildcard_zone}")

	def _has_auto_proxy_prefix(self, key: str) -> bool:
		name = key.lower()
		for configured_prefix in self.auto_proxy_host_prefixes:
			if configured_prefix.startswith("*"):
				suffix = configured_prefix[1:]
				if (not suffix and name) or name.find(suffix) > 0:
					return True
			elif name.startswith(configured_prefix):
				return True
		return False

	async def _forward(
		self, method: str, path: str, body: Any = None, timeout_seconds: float = REQUEST_TIMEOUT_SECONDS
	) -> dict[str, Any]:
		status, response_body = await self.client.request(method, path, body, timeout_seconds)
		self._check_response(status, response_body)
		return response_body if isinstance(response_body, dict) else {}

	def _validate_kind(self, kind: str) -> None:
		if kind not in {"sites", "domains", "blocks"}:
			raise HTTPException(status_code=404, detail="mapping type not found")

	def _is_map(self, body: Any) -> bool:
		return isinstance(body, dict) and all(
			isinstance(key, str) and isinstance(address, str) for key, address in body.items()
		)

	def _check_response(self, status: int, body: Any) -> None:
		if status >= 300:
			raise HTTPException(
				status_code=502,
				detail={"proxy_status": status, "proxy": body},
			)
