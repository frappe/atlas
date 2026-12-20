import asyncio
import ipaddress
import json
import logging
import os
from collections import Counter
from collections.abc import Iterable
from pathlib import Path
from typing import Any

import httpx
from atlas_control.cluster import ClusterManager
from atlas_control.messages import Mutation
from fastapi import HTTPException

from proxy_control.client import ProxyClient

# OpenResty keeps 2 minutes of 10 second buckets, so a poll every 60 seconds plus a grace period finds every tick.
POLL_INTERVAL_SECONDS = 65
WINDOW_TICKS = 6
TICKS_TO_KEEP = 12

# Events of one client in any 60 seconds above which the client is blocked. A person never requests a
# scanner path. The error limits allow a busy office behind one address, and a 5xx is often a fault of
# the site, so its limit is the highest. The 2xx limit is 100 requests a second for a complete minute.
LIMITS = {"bot_scan": 30, "4xx": 600, "5xx": 1200, "2xx": 6000}
# A busy client of these kinds is slowed down by OpenResty for 10 minutes, not blocked.
THROTTLED_KINDS = {"2xx"}
# Blocks that wait for the cluster. The file keeps them when the daemon restarts.
WAITING_BLOCKS_PATH = Path("/var/lib/nginx/abuse-waiting-blocks.json")

logger = logging.getLogger(__name__)


class AbuseMonitor:
	"""Block or throttle a client whose events of one kind pass the limit of that kind in any 6 consecutive ticks.

	A block goes through the cluster to every node. Without a leader, the block applies to this node only and waits in a file, and each poll applies it again and sends it to the cluster. A removed block stops waiting."""

	def __init__(
		self, proxy: ProxyClient, cluster: ClusterManager, waiting_blocks_path: Path = WAITING_BLOCKS_PATH
	):
		self.proxy = proxy
		self.cluster = cluster
		self.buckets: dict[int, dict[str, dict[str, int]]] = {}
		self.last_checked_tick = 0
		self.clients_forgotten_during_poll: set[str] = set()
		self.waiting_blocks_path = waiting_blocks_path
		self.waiting_blocks: dict[str, str] = self._read_waiting_blocks()

	async def run(self) -> None:
		while True:
			await asyncio.sleep(POLL_INTERVAL_SECONDS)
			try:
				await self.check()
			except httpx.HTTPError as error:
				logger.error("Cannot check abuse counts: %s", error)

	async def check(self) -> None:
		# OpenResty sends only the ticks after the last checked one. The older ticks stay in memory.
		path = "/v1/abuse/buckets"
		if self.last_checked_tick:
			path += f"?since={self.last_checked_tick}"
		self.clients_forgotten_during_poll = set()
		status, buckets = await self.proxy.request("GET", path)
		if status != 200:
			logger.error("OpenResty returned %s for the abuse buckets", status)
			return

		# OpenResty can answer before an unblock that reaches the daemon during the request, so the answer can
		# hold events that OpenResty forgot after it answered.
		for client in self.clients_forgotten_during_poll:
			_drop_block_events([bucket["counts"] for bucket in buckets], client)

		new_blocks = {}
		for client, kind in sorted(self.get_clients_over_limit(buckets)):
			if kind in THROTTLED_KINDS:
				await self.throttle(client, kind)
			else:
				new_blocks[client] = kind
		if new_blocks:
			self.waiting_blocks.update(new_blocks)
			self._write_waiting_blocks()

		for client, kind in sorted(self.waiting_blocks.items()):
			await self.block(client, kind)

	async def throttle(self, client: str, kind: str) -> None:
		status, _ = await self.proxy.request("PUT", f"/v1/throttles/{client}")
		if status == 204:
			logger.warning("Throttled %s for %s", client, kind)
		else:
			logger.error("OpenResty returned %s when throttling %s", status, client)

	async def block(self, client: str, kind: str) -> None:
		try:
			await self.cluster.mutate(Mutation(kind="blocks", action="update", key=client, value=kind))
		except HTTPException as error:
			logger.error(
				"Cannot send the block of %s to the cluster, blocking it on this node: %s",
				client,
				error.detail,
			)
			await self.proxy.request("PUT", f"/v1/blocks/{client}", {"reason": kind})
			return

		self.waiting_blocks.pop(client, None)
		self._write_waiting_blocks()
		logger.warning("Blocked %s for %s", client, kind)

	def forget_client(self, client: str) -> None:
		"""Stop sending a waiting block and remove the block events of the client, because the cluster removed its block.

		OpenResty removes the same events from its buckets, but the daemon does not read those ticks again."""
		self.clients_forgotten_during_poll.add(client)
		_drop_block_events(self.buckets.values(), client)
		if self.waiting_blocks.pop(client, None):
			self._write_waiting_blocks()

	def _read_waiting_blocks(self) -> dict[str, str]:
		try:
			return json.loads(self.waiting_blocks_path.read_text())
		except FileNotFoundError:
			return {}

	def _write_waiting_blocks(self) -> None:
		"""Save the waiting blocks. On a failure they stay in memory, and the next change saves them again."""
		temporary = self.waiting_blocks_path.with_suffix(".tmp")
		try:
			temporary.write_text(json.dumps(self.waiting_blocks, sort_keys=True))
			os.replace(temporary, self.waiting_blocks_path)
		except OSError as error:
			logger.error("Cannot save the waiting blocks to %s: %s", self.waiting_blocks_path, error)

	def get_clients_over_limit(self, buckets: list[dict[str, Any]]) -> set[tuple[str, str]]:
		"""Return (client, kind) for each client over a limit in a window that ends at a new tick.

		The first poll checks only its newest window.
		"""
		for bucket in buckets:
			self.buckets[bucket["tick"]] = bucket["counts"]
		new_ticks = sorted(tick for tick in self.buckets if tick > self.last_checked_tick)
		if not new_ticks:
			return set()

		window_ends = new_ticks if self.last_checked_tick else new_ticks[-1:]
		clients = {
			(client, kind)
			for end in window_ends
			for kind, limit in LIMITS.items()
			for client, total in self.count_window(kind, end).items()
			if total > limit
		}
		self.last_checked_tick = new_ticks[-1]
		self.buckets = {
			tick: counts for tick, counts in self.buckets.items() if tick > new_ticks[-1] - TICKS_TO_KEEP
		}
		return clients

	def count_window(self, kind: str, end: int) -> Counter:
		"""Return the events of each client in the 6 ticks that end at end."""
		totals = Counter()
		for tick in range(end - WINDOW_TICKS + 1, end + 1):
			totals.update(self.buckets.get(tick, {}).get(kind, {}))
		return totals


def _drop_block_events(ticks: Iterable[dict[str, dict[str, int]]], client: str) -> None:
	for counts in ticks:
		for kind, clients in counts.items():
			if kind not in THROTTLED_KINDS:
				clients.pop(client, None)


def is_client_key(key: str) -> bool:
	"""Report whether `key` is a client as OpenResty writes it: an IPv4 address, or an IPv6 /64 with 4 groups."""
	try:
		if "/" not in key:
			return str(ipaddress.IPv4Address(key)) == key
		network = ipaddress.IPv6Network(key)
	except ValueError:
		return False

	groups = network.network_address.exploded.split(":")[:4]
	return network.prefixlen == 64 and key == ":".join(f"{int(group, 16):x}" for group in groups) + "::/64"
