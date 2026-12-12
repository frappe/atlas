import asyncio
import time

import httpx

from atlas_control.config import ClusterConfig, ClusterPeer
from atlas_control.peers import PeerClient

PEER = ClusterPeer(node_id="node-002", address="https://node-002.example.com")


def _read_status(tmp_path, previous_password_valid_until: int, responses: list[int]) -> tuple[int, list[str]]:
	"""Read a peer status and return the final status code and the passwords that were sent."""
	configuration = ClusterConfig(
		state_path=tmp_path / "cluster-state.json",
		node_id="node-001",
		password="current-secret",
		previous_password="previous-secret",
		previous_password_valid_until=previous_password_valid_until,
		peers=(PEER,),
	)
	passwords = []

	def respond(request):
		passwords.append(request.headers["X-Atlas-Cluster-Password"])
		return httpx.Response(responses[len(passwords) - 1], json={"generation": 4})

	async def run():
		peers = PeerClient(configuration)
		await peers.close()
		peers.client = httpx.AsyncClient(transport=httpx.MockTransport(respond))
		try:
			return (await peers.get(PEER, "/internal/cluster/status")).status_code
		except httpx.HTTPStatusError as error:
			return error.response.status_code
		finally:
			await peers.close()

	return asyncio.run(run()), passwords


def test_peer_reads_retry_with_the_previous_password(tmp_path):
	assert _read_status(tmp_path, int(time.time()) + 600, [401, 200]) == (
		200,
		["current-secret", "previous-secret"],
	)


def test_peer_reads_do_not_retry_with_an_expired_password(tmp_path):
	assert _read_status(tmp_path, int(time.time()) - 1, [401]) == (401, ["current-secret"])
