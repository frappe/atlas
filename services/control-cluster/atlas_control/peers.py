import httpx

from .config import ClusterConfig, ClusterPeer

PEER_TIMEOUT_SECONDS = 0.2
# One peer call retries once with the previous cluster password.
PEER_CALL_ATTEMPTS = 2


class PeerClient:
	"""Call other cluster members with the cluster password, and retry once with the previous password."""

	def __init__(self, configuration: ClusterConfig):
		self.configuration = configuration
		self.client = httpx.AsyncClient(timeout=PEER_TIMEOUT_SECONDS)

	async def get(
		self, peer: ClusterPeer, path: str, timeout_seconds: float = PEER_TIMEOUT_SECONDS
	) -> httpx.Response:
		response = await self.client.get(
			f"{peer.address}{path}", headers=self._headers, timeout=timeout_seconds
		)
		if response.status_code == 401 and self.configuration.has_valid_previous_password:
			response = await self.client.get(
				f"{peer.address}{path}",
				headers={"X-Atlas-Cluster-Password": self.configuration.previous_password},
				timeout=timeout_seconds,
			)
		response.raise_for_status()
		return response

	async def post(
		self,
		peer: ClusterPeer,
		path: str,
		body: dict[str, object] | None = None,
		timeout_seconds: float = PEER_TIMEOUT_SECONDS,
		content: bytes | None = None,
		headers: dict[str, str] | None = None,
	) -> dict[str, object]:
		headers = {**self._headers, "Content-Type": "application/json", **(headers or {})}
		response = await self.client.post(
			f"{peer.address}{path}", headers=headers, json=body, content=content, timeout=timeout_seconds
		)
		if response.status_code == 401 and self.configuration.has_valid_previous_password:
			response = await self.client.post(
				f"{peer.address}{path}",
				headers={**headers, "X-Atlas-Cluster-Password": self.configuration.previous_password},
				json=body,
				content=content,
				timeout=timeout_seconds,
			)
		response.raise_for_status()
		return response.json() if response.content else {}

	async def close(self) -> None:
		await self.client.aclose()

	@property
	def _headers(self) -> dict[str, str]:
		return {"X-Atlas-Cluster-Password": self.configuration.password}
