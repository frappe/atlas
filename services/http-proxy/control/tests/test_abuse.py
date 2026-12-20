import asyncio
import json

import pytest
from fastapi import HTTPException

from proxy_control.abuse import AbuseMonitor, is_client_key

CLIENT = "203.0.113.7"


def _buckets(first_tick: int, counts: list[int], kind: str = "bot_scan") -> list[dict]:
	return [
		{"tick": first_tick + index, "counts": {kind: {CLIENT: count}} if count else {}}
		for index, count in enumerate(counts)
	]


def test_the_first_poll_sums_its_six_ticks():
	assert (
		AbuseMonitor(proxy=None, cluster=None).get_clients_over_limit(_buckets(100, [5, 5, 5, 5, 5, 5]))
		== set()
	)
	assert AbuseMonitor(proxy=None, cluster=None).get_clients_over_limit(
		_buckets(100, [5, 5, 5, 5, 5, 6])
	) == {(CLIENT, "bot_scan")}


def test_a_burst_across_two_polls_is_caught_by_an_overlapping_window():
	monitor = AbuseMonitor(proxy=None, cluster=None)
	monitor.get_clients_over_limit(_buckets(100, [0, 0, 0, 0, 0, 20]))

	assert monitor.get_clients_over_limit(_buckets(106, [15, 0, 0, 0, 0, 0])) == {(CLIENT, "bot_scan")}


def test_hits_more_than_six_ticks_apart_never_share_a_window():
	monitor = AbuseMonitor(proxy=None, cluster=None)
	monitor.get_clients_over_limit(_buckets(100, [16, 0, 0, 0, 0, 0]))

	assert monitor.get_clients_over_limit(_buckets(106, [0, 15, 0, 0, 0, 0])) == set()


def test_a_bucket_seen_in_two_polls_counts_once():
	monitor = AbuseMonitor(proxy=None, cluster=None)
	monitor.get_clients_over_limit(_buckets(100, [0, 0, 0, 0, 0, 20]))

	assert monitor.get_clients_over_limit(_buckets(105, [20, 0, 0, 0, 0, 0])) == set()


def test_a_later_poll_asks_only_for_the_new_ticks():
	client = _RecordingClient(_buckets(100, [0, 0, 0, 0, 0, 1]))
	monitor = AbuseMonitor(client, None)

	asyncio.run(monitor.check())
	asyncio.run(monitor.check())

	assert client.bucket_paths == ["/v1/abuse/buckets", "/v1/abuse/buckets?since=105"]


def test_a_forgotten_client_is_not_blocked_for_its_events_from_before_the_block():
	monitor = AbuseMonitor(proxy=None, cluster=None)
	monitor.get_clients_over_limit(_buckets(100, [0, 0, 0, 0, 25, 0]))

	monitor.forget_client(CLIENT)

	assert monitor.get_clients_over_limit(_buckets(106, [10])) == set()


def test_each_kind_has_its_own_limit():
	assert (
		AbuseMonitor(proxy=None, cluster=None).get_clients_over_limit(_buckets(100, [100] * 6, "4xx"))
		== set()
	)
	assert AbuseMonitor(proxy=None, cluster=None).get_clients_over_limit(_buckets(100, [101] * 6, "4xx")) == {
		(CLIENT, "4xx")
	}
	assert (
		AbuseMonitor(proxy=None, cluster=None).get_clients_over_limit(_buckets(100, [200] * 6, "5xx"))
		== set()
	)
	assert (
		AbuseMonitor(proxy=None, cluster=None).get_clients_over_limit(_buckets(100, [1000] * 6, "2xx"))
		== set()
	)


class _RecordingClient:
	"""Answer the bucket request and record the other requests."""

	def __init__(self, buckets: list[dict]):
		self.buckets = buckets
		self.bucket_paths = []
		self.requests = []
		self.on_bucket_request = None

	async def request(self, method, path, body=None):
		if path.startswith("/v1/abuse/buckets"):
			self.bucket_paths.append(path)
			if self.on_bucket_request:
				self.on_bucket_request()
			return 200, self.buckets
		self.requests.append((method, path, body))
		return 204, None


class _RecordingCluster:
	"""Record the mutations, or refuse them like a cluster without a leader."""

	def __init__(self, has_leader: bool = True):
		self.has_leader = has_leader
		self.mutations = []

	async def mutate(self, mutation):
		if not self.has_leader:
			raise HTTPException(status_code=503, detail={"error": "leader unavailable"})
		self.mutations.append((mutation.kind, mutation.action, mutation.key, mutation.value))


def test_a_block_goes_to_the_cluster(tmp_path):
	client = _RecordingClient(_buckets(100, [10, 10, 10, 10, 20, 10]))
	cluster = _RecordingCluster()

	asyncio.run(AbuseMonitor(client, cluster, tmp_path / "waiting.json").check())

	assert cluster.mutations == [("blocks", "update", CLIENT, "bot_scan")]
	assert client.requests == []


def test_without_a_leader_a_block_applies_here_and_goes_to_the_cluster_in_the_next_poll(tmp_path):
	client = _RecordingClient(_buckets(100, [10, 10, 10, 10, 20, 10]))
	cluster = _RecordingCluster(has_leader=False)
	monitor = AbuseMonitor(client, cluster, tmp_path / "waiting.json")

	asyncio.run(monitor.check())
	assert client.requests == [("PUT", f"/v1/blocks/{CLIENT}", {"reason": "bot_scan"})]

	cluster.has_leader = True
	client.buckets = []
	asyncio.run(monitor.check())
	asyncio.run(monitor.check())
	assert cluster.mutations == [("blocks", "update", CLIENT, "bot_scan")]


def test_a_waiting_block_survives_a_restart_of_the_daemon(tmp_path):
	path = tmp_path / "waiting.json"
	cluster = _RecordingCluster(has_leader=False)
	asyncio.run(
		AbuseMonitor(_RecordingClient(_buckets(100, [10, 10, 10, 10, 20, 10])), cluster, path).check()
	)

	cluster.has_leader = True
	asyncio.run(AbuseMonitor(_RecordingClient([]), cluster, path).check())

	assert cluster.mutations == [("blocks", "update", CLIENT, "bot_scan")]
	assert json.loads(path.read_text()) == {}


def test_a_removed_block_stops_waiting_for_the_cluster(tmp_path):
	path = tmp_path / "waiting.json"
	cluster = _RecordingCluster(has_leader=False)
	monitor = AbuseMonitor(_RecordingClient(_buckets(100, [10, 10, 10, 10, 20, 10])), cluster, path)
	asyncio.run(monitor.check())

	monitor.forget_client(CLIENT)
	cluster.has_leader = True
	monitor.proxy.buckets = []
	asyncio.run(monitor.check())

	assert cluster.mutations == []
	assert json.loads(path.read_text()) == {}


def test_an_unblock_during_a_poll_removes_the_events_of_the_client_from_the_answer(tmp_path):
	client = _RecordingClient(_buckets(100, [10, 10, 10, 10, 20, 10]))
	cluster = _RecordingCluster()
	monitor = AbuseMonitor(client, cluster, tmp_path / "waiting.json")
	client.on_bucket_request = lambda: monitor.forget_client(CLIENT)

	asyncio.run(monitor.check())

	assert cluster.mutations == []
	assert client.requests == []


def test_a_failed_save_of_the_waiting_blocks_does_not_stop_the_check(tmp_path):
	client = _RecordingClient(_buckets(100, [10, 10, 10, 10, 20, 10]))
	monitor = AbuseMonitor(client, _RecordingCluster(has_leader=False), tmp_path / "missing" / "waiting.json")

	asyncio.run(monitor.check())

	assert client.requests == [("PUT", f"/v1/blocks/{CLIENT}", {"reason": "bot_scan"})]
	assert monitor.waiting_blocks == {CLIENT: "bot_scan"}


def test_a_busy_client_is_throttled_on_this_node_and_not_blocked(tmp_path):
	client = _RecordingClient(_buckets(100, [1001] * 6, "2xx"))
	cluster = _RecordingCluster()

	asyncio.run(AbuseMonitor(client, cluster, tmp_path / "waiting.json").check())

	assert client.requests == [("PUT", f"/v1/throttles/{CLIENT}", None)]
	assert cluster.mutations == []


@pytest.mark.parametrize(
	("key", "is_valid"),
	[
		("203.0.113.7", True),
		("2001:db8:0:1::/64", True),
		("2001:db8:0:0::/64", True),
		("2001:db8::/64", False),
		("2001:0db8:0:1::/64", False),
		("2001:db8:0:1::/48", False),
		("2001:db8:0:1::1", False),
		("203.0.113.7/32", False),
		("../sites", False),
	],
)
def test_a_client_key_has_the_form_that_openresty_writes(key: str, is_valid: bool):
	assert is_client_key(key) is is_valid
