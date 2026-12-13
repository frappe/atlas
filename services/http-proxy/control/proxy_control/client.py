from typing import Any

import httpx

REQUEST_TIMEOUT_SECONDS = 5


class ProxyClient:
	"""Send asynchronous HTTP requests to OpenResty through its Unix socket."""

	def __init__(self, socket_path: str):
		self.client = httpx.AsyncClient(
			transport=httpx.AsyncHTTPTransport(uds=socket_path),
			base_url="http://localhost",
		)

	async def request(
		self, method: str, path: str, body: Any = None, timeout_seconds: float = REQUEST_TIMEOUT_SECONDS
	) -> tuple[int, Any]:
		response = await self.client.request(method, path, json=body, timeout=timeout_seconds)
		if not response.content:
			return response.status_code, None
		try:
			return response.status_code, response.json()
		except ValueError:
			return response.status_code, response.text

	async def close(self) -> None:
		await self.client.aclose()
