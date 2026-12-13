import asyncio
import json
import os
from itertools import islice
from pathlib import Path
from typing import Any

from pydantic import BaseModel, ConfigDict, Field

from .messages import Mutation

# A chunk of this many entries takes a few milliseconds to encode.
ENTRIES_PER_CHUNK = 20_000


class ClusterSnapshot(BaseModel):
	"""Complete durable cluster state: election data and the service state."""

	model_config = ConfigDict(extra="forbid")

	term: int = 0
	voted_for: str = ""
	generation: int = 0
	mutation_term: int = 0
	operation_id: str = ""
	state: dict[str, Any] = Field(default_factory=dict)


class SnapshotStore:
	"""Persist the cluster snapshot as one full file and an append-only log of later changes.

	The log of a snapshot is named after its generation and operation, so a crash between
	writing a new snapshot and starting its log never replays changes of another snapshot."""

	def __init__(self, path: Path):
		self.path = path
		self.log_records = 0
		self.log_file: Any = None

	def load(self) -> ClusterSnapshot | None:
		try:
			snapshot = ClusterSnapshot.model_validate_json(self.path.read_text())
		except FileNotFoundError:
			return None

		log_path = self._log_path(snapshot)
		try:
			body = log_path.read_bytes()
		except FileNotFoundError:
			body = b""
		# A record is complete only with its newline. A torn last record was never acknowledged,
		# so remove it: the next append must start on a new line.
		complete_length = body.rfind(b"\n") + 1
		if complete_length < len(body):
			os.truncate(log_path, complete_length)
		lines = body[:complete_length].splitlines()
		for line in lines:
			replay(snapshot, json.loads(line))
		self.log_records = len(lines)
		self.log_file = log_path.open("a")
		self._sync_directory()
		return snapshot

	def save(self, snapshot: ClusterSnapshot, body: bytes | None = None) -> None:
		"""Write one complete snapshot and start its empty log. `body` is the encoded snapshot."""
		self.path.parent.mkdir(mode=0o750, parents=True, exist_ok=True)
		temporary_path = self.path.with_suffix(f"{self.path.suffix}.tmp")
		with temporary_path.open("wb") as target:
			target.write(body if body is not None else snapshot.model_dump_json().encode())
			target.write(b"\n")
			target.flush()
			os.fsync(target.fileno())
		os.chmod(temporary_path, 0o600)
		os.replace(temporary_path, self.path)

		if self.log_file:
			self.log_file.close()
		log_path = self._log_path(snapshot)
		self.log_file = log_path.open("w")
		os.chmod(log_path, 0o600)
		self.log_records = 0
		# The new snapshot and log names must be on disk before the old log goes.
		self._sync_directory()
		for stale_log in self.path.parent.glob(f"{self.path.name}.*.log"):
			if stale_log != log_path:
				stale_log.unlink(missing_ok=True)

	def append(self, records: list[dict[str, Any]]) -> None:
		"""Make changes durable with one disk sync."""
		self.log_file.write("".join(json.dumps(record, separators=(",", ":")) + "\n" for record in records))
		self.log_file.flush()
		os.fsync(self.log_file.fileno())
		self.log_records += len(records)

	def _sync_directory(self) -> None:
		directory = os.open(self.path.parent, os.O_RDONLY)
		try:
			os.fsync(directory)
		finally:
			os.close(directory)

	def _log_path(self, snapshot: ClusterSnapshot) -> Path:
		return self.path.with_name(
			f"{self.path.name}.{snapshot.generation}-{snapshot.operation_id or 'none'}.log"
		)


def change_records(snapshot: ClusterSnapshot, mutations: list[Mutation]) -> list[dict[str, Any]]:
	"""Return the log records of the last applied `mutations`, with the value that each key holds now."""
	first_generation = snapshot.generation - len(mutations) + 1
	records = []
	for generation, mutation in enumerate(mutations, start=first_generation):
		record = {
			"generation": generation,
			"mutation_term": snapshot.mutation_term,
			"operation_id": mutation.operation_id,
			"kind": mutation.kind,
			"key": mutation.key,
		}
		kind_state = snapshot.state.get(mutation.kind, {})
		if mutation.key in kind_state:
			record["value"] = kind_state[mutation.key]
		records.append(record)
	return records


def replay(snapshot: ClusterSnapshot, record: dict[str, Any]) -> None:
	if "voted_for" in record:
		if record["term"] > snapshot.term:
			snapshot.term = record["term"]
			snapshot.voted_for = record["voted_for"]
		elif record["term"] == snapshot.term and record["voted_for"]:
			snapshot.voted_for = record["voted_for"]
		return

	if record["generation"] <= snapshot.generation:
		return
	kind_state = snapshot.state.setdefault(record["kind"], {})
	if "value" in record:
		kind_state[record["key"]] = record["value"]
	else:
		kind_state.pop(record["key"], None)
	snapshot.generation = record["generation"]
	snapshot.mutation_term = record["mutation_term"]
	snapshot.operation_id = record["operation_id"]


async def encode_snapshot(snapshot: ClusterSnapshot) -> bytes:
	"""Encode a snapshot as JSON. The caller holds the mutation lock, so the state does not change meanwhile."""
	header = snapshot.model_dump_json(exclude={"state"})
	parts = [header[:-1].encode(), b',"state":{']
	for kind_index, (kind, values) in enumerate(snapshot.state.items()):
		parts.append(("," if kind_index else "").encode() + json.dumps(kind).encode() + b":")
		if isinstance(values, dict):
			parts.append(await encode_map(values))
		else:
			parts.append(json.dumps(values).encode())
	parts.append(b"}}")
	return b"".join(parts)


async def encode_map(values: dict[str, Any]) -> bytes:
	"""Encode a map as JSON in chunks, with an event-loop turn between chunks.

	One JSON encode of a large map holds the interpreter lock long enough to delay heartbeats,
	also in a thread. The map must not change until this returns."""
	remaining_entries = iter(values.items())
	parts = []
	separator = b"{"
	while chunk := dict(islice(remaining_entries, ENTRIES_PER_CHUNK)):
		parts.append(separator + json.dumps(chunk)[1:-1].encode())
		separator = b","
		await asyncio.sleep(0)
	parts.append(b"{}" if separator == b"{" else b"}")
	return b"".join(parts)
