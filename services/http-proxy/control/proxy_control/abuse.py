import asyncio
import ipaddress
import logging
from collections import Counter
from typing import Any

import httpx
from atlas_control.cluster import ClusterManager
from atlas_control.messages import Mutation
from fastapi import HTTPException

from .client import ProxyClient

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

logger = logging.getLogger(__name__)


class AbuseMonitor:
	"""Block or throttle a client whose events of one kind pass the limit of that kind in any 6 consecutive ticks.

	A block goes through the cluster to every node. Without a leader, the block applies to this node only and
	the next poll sends it to the cluster again."""

	def __init__(self, proxy: ProxyClient, cluster: ClusterManager):
		self.proxy = proxy
		self.cluster = cluster
		self.buckets: dict[int, dict[str, dict[str, int]]] = {}
		self.last_checked_tick = 0
		self.waiting_blocks: dict[str, str] = {}

	async def run(self) -> None:
		while True:
			await asyncio.sleep(POLL_INTERVAL_SECONDS)
			try:
				await self.check()
			except httpx.HTTPError as error:
				logger.error("Cannot check abuse counts: %s", error)

	async def check(self) -> None:
		status, buckets = await self.proxy.request("GET", "/v1/abuse/buckets")
		if status != 200:
			logger.error("OpenResty returned %s for the abuse buckets", status)
			return

		for client, kind in sorted(self.get_clients_over_limit(buckets)):
			if kind in THROTTLED_KINDS:
				await self.throttle(client, kind)
			else:
				self.waiting_blocks[client] = kind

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

		del self.waiting_blocks[client]
		logger.warning("Blocked %s for %s", client, kind)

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
