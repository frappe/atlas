import asyncio
import logging
import os
from collections.abc import Callable
from pathlib import Path
from typing import Any

from atlas_control.messages import Mutation
from atlas_control.store import encode_map
from fastapi import HTTPException

from .mappings import MappingStore

ROUTE_KINDS = ("sites", "domains")
KINDS = (*ROUTE_KINDS, "blocks")
# OpenResty loads these files when it starts. The stream file is for custom-domain TLS.
MAP_FILES = {
	"sites": (Path("/var/lib/nginx/map.json"),),
	"domains": (Path("/var/lib/nginx/domains-http-map.json"), Path("/var/lib/nginx/sni-map.json")),
	"blocks": (Path("/var/lib/nginx/blocked.json"),),
}
MAP_FILE_INTERVAL_SECONDS = 1.0

logger = logging.getLogger(__name__)


class RouteState:
	"""Replicate the site and domain maps and the blocked clients that OpenResty serves."""

	def __init__(self, mappings: MappingStore, map_files: dict[str, tuple[Path, ...]] = MAP_FILES):
		self.mappings = mappings
		self.map_files = map_files
		self.state: dict[str, Any] = {}
		self.changed_kinds: set[str] = set()
		# The abuse monitor forgets a client whose block the cluster removed.
		self.on_block_deleted: Callable[[str], None] | None = None

	async def initial_state(self) -> dict[str, Any]:
		return {**{kind: await self.mappings.get(kind) for kind in ROUTE_KINDS}, "blocks": {}}

	def is_serving(self) -> bool:
		# The OpenResty health check owns traffic health. The proxy places nothing on a member.
		return True

	async def prepare(self, state: dict[str, Any], mutation: Mutation, serving_members: frozenset[str]) -> Mutation:
		return mutation

	async def restore(self, state: dict[str, Any]) -> None:
		for kind in KINDS:
			await self.mappings.replace(kind, state.get(kind, {}))
		self._report_deleted_blocks(self.state.get("blocks", {}), state.get("blocks", {}))
		self.state = state
		self.changed_kinds.update(KINDS)

	async def apply(self, state: dict[str, Any], mutation: Mutation) -> dict[str, object]:
		self.state = state
		try:
			if mutation.action == "replace":
				if not _is_map(mutation.value):
					raise HTTPException(status_code=400, detail="a map replacement needs string values")
				values = self.mappings.without_reserved(mutation.kind, mutation.value)
				body = await self.mappings.replace(mutation.kind, values)
				if mutation.kind == "blocks":
					self._report_deleted_blocks(state.get("blocks", {}), values)
				state[mutation.kind] = dict(values)
				return body

			if mutation.action == "update":
				if not isinstance(mutation.value, str):
					raise HTTPException(status_code=400, detail="an update needs one string value")
				body = await self.mappings.update(mutation.kind, mutation.key, mutation.value)
				state.setdefault(mutation.kind, {})[mutation.key] = mutation.value
				return body

			await self.mappings.delete(mutation.kind, mutation.key)
			state.setdefault(mutation.kind, {}).pop(mutation.key, None)
			if mutation.kind == "blocks" and self.on_block_deleted:
				self.on_block_deleted(mutation.key)
			return {}
		finally:
			# Mark the map after it changes: the file writer can run while OpenResty answers.
			self.changed_kinds.add(mutation.kind)

	def _report_deleted_blocks(self, old: dict[str, Any], new: dict[str, Any]) -> None:
		if self.on_block_deleted:
			for key in old.keys() - new.keys():
				self.on_block_deleted(key)

	async def write_map_files(self) -> None:
		"""Write each changed map to the files that OpenResty loads at start.

		The daemon writes them because OpenResty would stop traffic while it reads a large map
		from its shared memory. A file can be up to one interval older than the served map."""
		while True:
			await asyncio.sleep(MAP_FILE_INTERVAL_SECONDS)
			await self.write_changed_maps()

	async def write_changed_maps(self) -> None:
		for kind in tuple(self.changed_kinds):
			self.changed_kinds.discard(kind)
			# Copy first: a mutation can change the map between encoded chunks.
			body = await encode_map(dict(self.state.get(kind, {})))
			try:
				for path in self.map_files[kind]:
					await asyncio.to_thread(_replace_file, path, body)
			except OSError as error:
				logger.error("cannot write the %s map file: %s", kind, error)
				self.changed_kinds.add(kind)

	@staticmethod
	def has_routes(state: dict[str, Any], counts: dict[str, object]) -> bool:
		"""Report whether OpenResty holds the routes of this state."""
		return all(not state.get(kind) or int(counts.get(kind, 0)) > 0 for kind in ROUTE_KINDS)


def _is_map(value: object) -> bool:
	return isinstance(value, dict) and all(
		isinstance(key, str) and isinstance(address, str) for key, address in value.items()
	)


def _replace_file(path: Path, body: bytes) -> None:
	temporary_path = path.with_suffix(f"{path.suffix}.tmp")
	temporary_path.write_bytes(body)
	os.replace(temporary_path, path)
