import asyncio
import gzip
import hmac
import random
import time
from dataclasses import dataclass
from typing import Any, Literal, Protocol
from uuid import uuid4

import httpx
from fastapi import HTTPException, status
from pydantic import BaseModel, ConfigDict

from .config import ClusterConfig, ClusterPeer
from .store import ClusterSnapshot, SnapshotStore, encode_snapshot

HEARTBEAT_INTERVAL_SECONDS = 0.1
# A member that reported serving in a heartbeat this recently counts as serving.
MEMBER_LIVE_SECONDS = 1.0
# Long enough that a busy leader, whose event loop answers late, keeps its role.
ELECTION_TIMEOUT_SECONDS = (1.0, 1.5)
PEER_TIMEOUT_SECONDS = 0.2
# One peer call retries once with the previous cluster password.
PEER_CALL_ATTEMPTS = 2
# The leader needs three sequential peer calls to repair one stale peer.
PEER_REPAIR_CALLS = 3
FORWARDED_WRITE_TIMEOUT_SECONDS = PEER_REPAIR_CALLS * PEER_CALL_ATTEMPTS * PEER_TIMEOUT_SECONDS + 0.3
# A snapshot holds every route, so its transfer needs more time than one mutation.
SNAPSHOT_TIMEOUT_SECONDS = 30.0
# The store rewrites the full snapshot after this many logged changes.
LOG_RECORDS_PER_SNAPSHOT = 10_000
# The leader applies and replicates up to this many waiting mutations together.
MUTATIONS_PER_BATCH = 100
# More waiting mutations get 503 at once, so a burst cannot grow the wait past the client timeout.
MAXIMUM_WAITING_MUTATIONS = 500
# A follower applies each mutation of a batch to its service before it answers.
PEER_SECONDS_PER_MUTATION = 0.005
RETRY_AFTER_SECONDS = "1"
BEHIND_SECONDS_BEFORE_SNAPSHOT = 5.0


class Mutation(BaseModel):
	"""One ordered state mutation. The state machine validates `kind` and `value`."""

	model_config = ConfigDict(extra="forbid")

	kind: str
	action: Literal["replace", "update", "delete"]
	key: str = ""
	value: Any = None
	operation_id: str = ""


class ReplicationRequest(BaseModel):
	"""One mutation with its assigned generation."""

	model_config = ConfigDict(extra="forbid")

	term: int
	leader_id: str
	base_generation: int
	generation: int
	mutation: Mutation


class ReplicationEntry(BaseModel):
	"""One mutation of a batch with its assigned generation."""

	model_config = ConfigDict(extra="forbid")

	generation: int
	mutation: Mutation


class BatchReplicationRequest(BaseModel):
	"""Mutations with consecutive generations, applied in order after `base_generation`."""

	model_config = ConfigDict(extra="forbid")

	term: int
	leader_id: str
	base_generation: int
	entries: list[ReplicationEntry]


class VoteRequest(BaseModel):
	"""One request for an election vote."""

	model_config = ConfigDict(extra="forbid")

	term: int
	candidate_id: str
	generation: int
	mutation_term: int = 0


class HeartbeatRequest(BaseModel):
	"""One leader heartbeat."""

	model_config = ConfigDict(extra="forbid")

	term: int
	leader_id: str
	generation: int
	operation_id: str = ""


class StateMachine(Protocol):
	"""The service state that the cluster replicates. Every mutation must be safe to repeat."""

	async def initial_state(self) -> dict[str, Any]:
		"""Return the state of a node that has no stored snapshot."""

	async def restore(self, state: dict[str, Any]) -> None:
		"""Apply one complete state to the service."""

	def is_serving(self) -> bool:
		"""Report whether this node serves its traffic. Heartbeat replies carry it to the leader."""

	async def prepare(
		self, state: dict[str, Any], mutation: Mutation, serving_members: frozenset[str]
	) -> Mutation:
		"""Resolve a choice that only the leader can make, such as placement on a serving member.

		The leader runs it once before replication, so every node applies the same result."""

	async def apply(self, state: dict[str, Any], mutation: Mutation) -> dict[str, object]:
		"""Validate one mutation, apply it to the service and to `state`, and return the response body."""


@dataclass(frozen=True)
class MutationResult:
	"""Result returned after a replicated mutation."""

	body: dict[str, object]
	generation: int


class ClusterManager:
	"""Elect one leader and replicate state machine mutations."""

	def __init__(self, configuration: ClusterConfig, state_machine: StateMachine):
		self.configuration = configuration
		self.state_machine = state_machine
		self.store = SnapshotStore(configuration.state_path)
		self.snapshot = ClusterSnapshot()
		self.role = "follower"
		self.leader_id = ""
		self.is_initialized = False
		self.is_synchronized = False
		self.last_heartbeat = 0.0
		self.election_deadline = 0.0
		self.mutation_lock = asyncio.Lock()
		self.persistence_lock = asyncio.Lock()
		self.synchronization_lock = asyncio.Lock()
		self.client = httpx.AsyncClient(timeout=PEER_TIMEOUT_SECONDS)
		self.background_task: asyncio.Task[None] | None = None
		self.acknowledged_at: dict[str, float] = {}
		self.behind_generation = -1
		self.behind_since = 0.0
		self.quorum_at = 0.0
		self.waiting_mutations: list[tuple[Mutation, asyncio.Future[MutationResult]]] = []
		self.batch_task: asyncio.Task[None] | None = None

	@property
	def is_enabled(self) -> bool:
		"""Report whether cluster coordination is configured."""
		return self.configuration.is_enabled

	@property
	def is_ready(self) -> bool:
		"""Report whether this node can serve synchronized state."""
		if not self.is_initialized:
			return False
		return self.is_synchronized and (not self.is_enabled or bool(self.leader_id))

	@property
	def serving_members(self) -> frozenset[str]:
		"""Return the members that serve traffic: this node by its own check, peers by a recent heartbeat.

		Only the leader tracks peers."""
		now = time.monotonic()
		serving = {node_id for node_id, at in self.acknowledged_at.items() if now - at <= MEMBER_LIVE_SECONDS}
		if self.state_machine.is_serving():
			serving.add(self.configuration.node_id)
		return frozenset(serving)

	@property
	def member_count(self) -> int:
		"""Return the configured voting-member count."""
		return len(self.configuration.peers) if self.is_enabled else 1

	async def start(self) -> None:
		"""Restore local state and start cluster coordination."""
		stored = await asyncio.to_thread(self.store.load)
		if stored is None:
			stored = ClusterSnapshot(state=await self.state_machine.initial_state())
			await self._save_snapshot(stored)
		self.snapshot = stored
		await self.state_machine.restore(stored.state)
		self.is_initialized = True
		self.is_synchronized = True
		self._reset_election_deadline()
		if not self.is_enabled or self.member_count == 1:
			self.role = "leader"
			self.leader_id = self.configuration.node_id
			return
		await self.bootstrap()
		self.background_task = asyncio.create_task(self._run())

	async def close(self) -> None:
		"""Stop coordination and close peer connections."""
		for task in (self.background_task, self.batch_task):
			if task:
				task.cancel()
				try:
					await task
				except asyncio.CancelledError:
					pass
		await self.client.aclose()

	async def mutate(self, mutation: Mutation) -> MutationResult:
		"""Forward or replicate one public mutation."""
		mutation.operation_id = mutation.operation_id or str(uuid4())
		if self.is_enabled and self.leader_id != self.configuration.node_id:
			if not self.leader_id:
				raise HTTPException(status_code=503, detail={"error": "leader unavailable"})
			return await self._forward(mutation)

		if len(self.waiting_mutations) >= MAXIMUM_WAITING_MUTATIONS:
			raise _retryable_error("too many waiting mutations")
		future: asyncio.Future[MutationResult] = asyncio.get_running_loop().create_future()
		self.waiting_mutations.append((mutation, future))
		if self.batch_task is None or self.batch_task.done():
			self.batch_task = asyncio.create_task(self._run_batches())
		return await future

	async def apply_replication(self, request: ReplicationRequest) -> MutationResult:
		"""Apply one leader-assigned mutation. A leader of an older version sends these."""
		batch = BatchReplicationRequest(
			term=request.term,
			leader_id=request.leader_id,
			base_generation=request.base_generation,
			entries=[ReplicationEntry(generation=request.generation, mutation=request.mutation)],
		)
		bodies = await self.apply_batch(batch)
		return MutationResult(bodies[0] if bodies else {}, request.generation)

	async def apply_batch(self, request: BatchReplicationRequest) -> list[dict[str, object]]:
		"""Apply leader-assigned mutations in order, and skip the ones this node already holds."""
		async with self.mutation_lock:
			if not self._is_member(request.leader_id):
				raise HTTPException(status_code=409, detail={"error": "leader is not a member"})
			if request.term < self.snapshot.term:
				raise HTTPException(status_code=409, detail={"term": self.snapshot.term})
			if request.term > self.snapshot.term:
				await self._set_term(request.term)
			if self.leader_id and self.leader_id != request.leader_id:
				raise HTTPException(status_code=409, detail={"leader_id": self.leader_id})
			self.leader_id = request.leader_id

			entries = self._unapplied_entries(request)
			bodies: list[dict[str, object]] = []
			try:
				for entry in entries:
					bodies.append(await self.state_machine.apply(self.snapshot.state, entry.mutation))
					self._advance(entry.mutation, entry.generation)
			finally:
				await self._persist([entry.mutation for entry in entries[: len(bodies)]])
			return bodies

	def _unapplied_entries(self, request: BatchReplicationRequest) -> list[ReplicationEntry]:
		"""Return the entries after this node's generation. A retried batch repeats applied entries."""
		generation = self.snapshot.generation
		if request.base_generation == generation:
			return request.entries
		for index, entry in enumerate(request.entries):
			if entry.generation == generation and entry.mutation.operation_id == self.snapshot.operation_id:
				return request.entries[index + 1 :]
		raise HTTPException(
			status_code=409, detail={"error": "generation mismatch", "generation": self.snapshot.generation}
		)

	async def install_snapshot(self, snapshot: ClusterSnapshot, allow_older: bool = False) -> None:
		"""Install one complete snapshot."""
		async with self.mutation_lock:
			if snapshot.generation < self.snapshot.generation and not allow_older:
				raise HTTPException(
					status_code=409,
					detail={"error": "generation is older", "generation": self.snapshot.generation},
				)
			installed = snapshot.model_copy(
				update={
					"term": max(snapshot.term, self.snapshot.term),
					"voted_for": self.snapshot.voted_for if self.snapshot.term >= snapshot.term else "",
				}
			)
			await self._save_snapshot(installed)
			await self.state_machine.restore(installed.state)
			self.snapshot = installed
			self.is_synchronized = True
			# Parsing a large snapshot can stop the event loop past the election deadline.
			self._reset_election_deadline()

	async def request_vote(self, request: VoteRequest) -> dict[str, object]:
		"""Grant at most one vote in a term to an up-to-date candidate."""
		if not self._is_member(request.candidate_id):
			return {"term": self.snapshot.term, "granted": False}
		if request.term < self.snapshot.term:
			return {"term": self.snapshot.term, "granted": False}
		if request.term > self.snapshot.term:
			await self._set_term(request.term)
		can_vote = not self.snapshot.voted_for or self.snapshot.voted_for == request.candidate_id
		is_current = (request.mutation_term, request.generation) >= (
			self.snapshot.mutation_term,
			self.snapshot.generation,
		)
		granted = can_vote and is_current
		if granted:
			self.snapshot.voted_for = request.candidate_id
			await self._save_election()
			self._reset_election_deadline()
		return {"term": self.snapshot.term, "granted": granted}

	async def heartbeat(self, request: HeartbeatRequest) -> dict[str, object]:
		"""Accept a current leader heartbeat."""
		if not self._is_member(request.leader_id):
			return {"term": self.snapshot.term, "accepted": False, "generation": self.snapshot.generation}
		if request.term < self.snapshot.term:
			return {"term": self.snapshot.term, "accepted": False, "generation": self.snapshot.generation}
		if request.term > self.snapshot.term:
			await self._set_term(request.term)
		self.role = "follower"
		self.leader_id = request.leader_id
		self.last_heartbeat = asyncio.get_running_loop().time()
		self._reset_election_deadline()
		if self._needs_snapshot(request) and not self.synchronization_lock.locked():
			self.is_synchronized = False
			asyncio.create_task(self._synchronize_from_leader())
		return {
			"term": self.snapshot.term,
			"accepted": True,
			"generation": self.snapshot.generation,
			"operation_id": self.snapshot.operation_id,
			"serving": self.state_machine.is_serving(),
		}

	async def bootstrap(self) -> None:
		"""Restore the newest snapshot exposed by configured peers."""
		peers = self._other_peers()
		statuses = await asyncio.gather(
			*(self._peer_get(peer, "/internal/cluster/status") for peer in peers),
			return_exceptions=True,
		)
		available = [
			(peer, item.json())
			for peer, item in zip(peers, statuses, strict=True)
			if isinstance(item, httpx.Response)
		]
		if not available:
			return
		source_peer, newest = max(available, key=lambda item: int(item[1].get("generation", -1)))
		leader_id = str(newest.get("leader_id") or "")
		if not self._is_member(leader_id):
			leader_id = ""
		if int(newest.get("generation", 0)) > self.snapshot.generation:
			await self.install_snapshot(await self._fetch_snapshot(source_peer))
		self.leader_id = leader_id
		self.is_synchronized = int(newest.get("generation", 0)) == self.snapshot.generation
		self._reset_election_deadline()

	def status(self) -> dict[str, object]:
		"""Return public cluster status without secrets."""
		return {
			"node_id": self.configuration.node_id,
			"role": self.role,
			"leader_id": self.leader_id,
			"term": self.snapshot.term,
			"generation": self.snapshot.generation,
			"members": self.member_count,
			"ready": self.is_ready,
		}

	def authenticate(self, password: str | None) -> None:
		"""Authenticate one internal cluster request."""
		accepted = [self.configuration.password]
		if self._has_valid_previous_password:
			accepted.append(self.configuration.previous_password)
		if not password or not any(secret and hmac.compare_digest(password, secret) for secret in accepted):
			raise HTTPException(status_code=status.HTTP_401_UNAUTHORIZED, detail="unauthorized")

	async def _run(self) -> None:
		while True:
			if self.role == "leader":
				await self._send_heartbeats()
				await asyncio.sleep(HEARTBEAT_INTERVAL_SECONDS)
				continue
			if asyncio.get_running_loop().time() >= self.election_deadline:
				await self._elect()
			await asyncio.sleep(0.05)

	def _needs_snapshot(self, request: HeartbeatRequest) -> bool:
		"""Report whether this follower must copy the leader snapshot.

		A follower with other changes than the leader copies it at once. A follower that is behind
		copies it only after it made no progress for a while: the leader replicates and repairs
		a peer that is behind, and a full copy of a large state is slow."""
		if self.snapshot.generation >= request.generation:
			self.behind_generation = -1
			return (self.snapshot.generation, self.snapshot.operation_id) != (
				request.generation,
				request.operation_id,
			)

		now = time.monotonic()
		if self.snapshot.generation != self.behind_generation:
			self.behind_generation = self.snapshot.generation
			self.behind_since = now
			return False
		return now - self.behind_since >= BEHIND_SECONDS_BEFORE_SNAPSHOT

	async def _fetch_snapshot(self, peer: ClusterPeer) -> ClusterSnapshot:
		response = await self._peer_get(peer, "/internal/cluster/snapshot", SNAPSHOT_TIMEOUT_SECONDS)
		return await asyncio.to_thread(ClusterSnapshot.model_validate_json, response.content)

	async def _synchronize_from_leader(self) -> None:
		async with self.synchronization_lock:
			peer = self._peer(self.leader_id)
			if peer is None:
				return
			try:
				await self.install_snapshot(await self._fetch_snapshot(peer), allow_older=True)
			except httpx.HTTPError, HTTPException, ValueError:
				return

	async def _elect(self) -> None:
		self.role = "candidate"
		self.leader_id = ""
		await self._set_term(self.snapshot.term + 1)
		self.snapshot.voted_for = self.configuration.node_id
		await self._save_election()
		request = VoteRequest(
			term=self.snapshot.term,
			candidate_id=self.configuration.node_id,
			generation=self.snapshot.generation,
			mutation_term=self.snapshot.mutation_term,
		)
		responses = await asyncio.gather(
			*(
				self._peer_post(peer, "/internal/cluster/vote", request.model_dump())
				for peer in self._other_peers()
			),
			return_exceptions=True,
		)
		higher_term = max(
			(int(item.get("term", 0)) for item in responses if isinstance(item, dict)),
			default=0,
		)
		if higher_term > self.snapshot.term:
			await self._set_term(higher_term)
			self._reset_election_deadline()
			return
		votes = 1 + sum(bool(item.get("granted")) for item in responses if isinstance(item, dict))
		if votes >= self._majority:
			self.role = "leader"
			self.leader_id = self.configuration.node_id
			self.quorum_at = time.monotonic()
			return
		self.role = "follower"
		self._reset_election_deadline()

	async def _send_heartbeats(self) -> None:
		request = HeartbeatRequest(
			term=self.snapshot.term,
			leader_id=self.configuration.node_id,
			generation=self.snapshot.generation,
			operation_id=self.snapshot.operation_id,
		)
		peers = self._other_peers()
		responses = await asyncio.gather(
			*(self._peer_post(peer, "/internal/cluster/heartbeat", request.model_dump()) for peer in peers),
			return_exceptions=True,
		)
		higher_term = max(
			(int(item.get("term", 0)) for item in responses if isinstance(item, dict)),
			default=0,
		)
		if higher_term > self.snapshot.term:
			await self._set_term(higher_term)
			self._reset_election_deadline()
			return
		now = time.monotonic()
		for peer, item in zip(peers, responses, strict=True):
			if isinstance(item, dict) and item.get("accepted") and item.get("serving"):
				self.acknowledged_at[peer.node_id] = now
			else:
				self.acknowledged_at.pop(peer.node_id, None)
		accepted = 1 + sum(bool(item.get("accepted")) for item in responses if isinstance(item, dict))
		if accepted >= self._majority:
			self.quorum_at = now
		# One late round does not end the leadership. A majority that stays away for an election timeout does.
		elif now - self.quorum_at >= ELECTION_TIMEOUT_SECONDS[0]:
			self.role = "follower"
			self.leader_id = ""
			self._reset_election_deadline()

	async def _run_batches(self) -> None:
		while self.waiting_mutations:
			batch = self.waiting_mutations[:MUTATIONS_PER_BATCH]
			del self.waiting_mutations[:MUTATIONS_PER_BATCH]
			try:
				async with self.mutation_lock:
					await self._replicate_batch(batch)
			except BaseException as error:
				# Every caller gets an answer, also when the batch fails in an unexpected way.
				_fail(batch, "the mutation batch failed")
				if isinstance(error, asyncio.CancelledError):
					raise

	async def _replicate_batch(self, batch: list[tuple[Mutation, asyncio.Future[MutationResult]]]) -> None:
		if self.is_enabled and self.leader_id != self.configuration.node_id:
			_fail(batch, "leader changed")
			return

		base_generation = self.snapshot.generation
		entries: list[ReplicationEntry] = []
		applied: list[tuple[asyncio.Future[MutationResult], dict[str, object]]] = []
		try:
			await self._apply_on_leader(batch, entries, applied)
		finally:
			await self._persist([entry.mutation for entry in entries])
		if not entries:
			return

		request = BatchReplicationRequest(
			term=self.snapshot.term,
			leader_id=self.configuration.node_id,
			base_generation=base_generation,
			entries=entries,
		)
		responses = await asyncio.gather(
			*(self._replicate(peer, request) for peer in self._other_peers()),
			return_exceptions=True,
		)
		acknowledged = 1 + sum(item is True for item in responses)
		for (future, body), entry in zip(applied, entries, strict=True):
			if future.done():
				continue
			if acknowledged < self._required_acknowledgements:
				future.set_exception(
					_retryable_error(
						"replication threshold not met",
						generation=entry.generation,
						required=self._required_acknowledgements,
						acknowledged=acknowledged,
					)
				)
			else:
				future.set_result(MutationResult(body, entry.generation))

	async def _apply_on_leader(
		self,
		batch: list[tuple[Mutation, asyncio.Future[MutationResult]]],
		entries: list[ReplicationEntry],
		applied: list[tuple[asyncio.Future[MutationResult], dict[str, object]]],
	) -> None:
		"""Apply each waiting mutation and add it to `entries` and `applied`. A rejected one fails alone."""
		for mutation, future in batch:
			if future.done():
				continue
			try:
				prepared = await self.state_machine.prepare(
					self.snapshot.state, mutation, self.serving_members
				)
				body = await self.state_machine.apply(self.snapshot.state, prepared)
			except HTTPException as error:
				future.set_exception(error)
				continue
			generation = self.snapshot.generation + 1
			self._advance(prepared, generation)
			entries.append(ReplicationEntry(generation=generation, mutation=prepared))
			applied.append((future, body))

	async def _replicate(self, peer: ClusterPeer, request: BatchReplicationRequest) -> bool:
		timeout_seconds = PEER_TIMEOUT_SECONDS + PEER_SECONDS_PER_MUTATION * len(request.entries)
		try:
			await self._peer_post(
				peer,
				"/internal/cluster/replicate-batch",
				request.model_dump(),
				timeout_seconds=timeout_seconds,
			)
			return True
		except httpx.HTTPStatusError as error:
			if error.response.status_code == 404:
				return await self._replicate_one_by_one(peer, request)
			if not self._is_generation_conflict(error.response):
				raise
		# The mutation lock holds the snapshot at this batch, so it repairs the peer in one call.
		# The peer has the batch route, so it also reads a compressed body.
		body = await asyncio.to_thread(gzip.compress, await encode_snapshot(self.snapshot), 1)
		await self._peer_post(
			peer,
			"/internal/cluster/snapshot",
			content=body,
			timeout_seconds=SNAPSHOT_TIMEOUT_SECONDS,
			headers={"Content-Encoding": "gzip"},
		)
		return True

	async def _replicate_one_by_one(self, peer: ClusterPeer, request: BatchReplicationRequest) -> bool:
		"""Replicate to a peer of an older version, which has no batch route."""
		base_generation = request.base_generation
		for entry in request.entries:
			single = ReplicationRequest(
				term=request.term,
				leader_id=request.leader_id,
				base_generation=base_generation,
				generation=entry.generation,
				mutation=entry.mutation,
			)
			await self._peer_post(peer, "/internal/cluster/replicate", single.model_dump())
			base_generation = entry.generation
		return True

	async def _forward(self, mutation: Mutation) -> MutationResult:
		peer = self._peer(self.leader_id)
		if peer is None:
			raise HTTPException(status_code=503, detail={"error": "leader unavailable"})
		try:
			body = await self._peer_post(
				peer,
				"/internal/cluster/mutate",
				mutation.model_dump(),
				timeout_seconds=FORWARDED_WRITE_TIMEOUT_SECONDS,
			)
		except httpx.HTTPStatusError as error:
			raise self._forwarded_error(error.response) from error
		except httpx.HTTPError as error:
			raise HTTPException(status_code=503, detail={"error": "leader unavailable"}) from error
		return MutationResult(dict(body.get("body", {})), int(body["generation"]))

	@staticmethod
	def _forwarded_error(response: httpx.Response) -> HTTPException:
		"""Return the leader answer as an error the caller can act on."""
		if response.status_code in {401, 403}:
			return HTTPException(status_code=502, detail={"error": "cluster authentication failed"})
		try:
			detail = response.json()["detail"]
		except ValueError, KeyError:
			detail = {"error": "leader rejected the mutation"}
		retry_after = response.headers.get("Retry-After")
		headers = {"Retry-After": retry_after} if retry_after else None
		return HTTPException(status_code=response.status_code, detail=detail, headers=headers)

	def _advance(self, mutation: Mutation, generation: int) -> None:
		self.snapshot.generation = generation
		self.snapshot.mutation_term = self.snapshot.term
		self.snapshot.operation_id = mutation.operation_id

	async def _persist(self, mutations: list[Mutation]) -> None:
		"""Make applied mutations durable: their changed keys in the log, or a full snapshot."""
		if not mutations:
			return
		if (
			any(mutation.action == "replace" for mutation in mutations)
			or self.store.log_records + len(mutations) > LOG_RECORDS_PER_SNAPSHOT
		):
			await self._save_snapshot(self.snapshot)
			return

		first_generation = self.snapshot.generation - len(mutations) + 1
		records = []
		for generation, mutation in enumerate(mutations, start=first_generation):
			record = {
				"generation": generation,
				"mutation_term": self.snapshot.mutation_term,
				"operation_id": mutation.operation_id,
				"kind": mutation.kind,
				"key": mutation.key,
			}
			values = self.snapshot.state.get(mutation.kind, {})
			if mutation.key in values:
				record["value"] = values[mutation.key]
			records.append(record)
		await self._append(records)

	async def _set_term(self, term: int) -> None:
		self.snapshot.term = term
		self.snapshot.voted_for = ""
		self.role = "follower"
		self.leader_id = ""
		await self._save_election()

	async def snapshot_json(self) -> bytes:
		"""Return the encoded snapshot for a peer."""
		async with self.mutation_lock:
			return await encode_snapshot(self.snapshot)

	async def _save_snapshot(self, snapshot: ClusterSnapshot) -> None:
		# Hold the lock while encoding: a vote logged now would go to the log that this save replaces.
		async with self.persistence_lock:
			body = await encode_snapshot(snapshot)
			await asyncio.to_thread(self.store.save, snapshot.model_copy(), body)

	async def _save_election(self) -> None:
		await self._append([{"term": self.snapshot.term, "voted_for": self.snapshot.voted_for}])

	async def _append(self, records: list[dict[str, Any]]) -> None:
		if self.store.log_file is None:
			# No snapshot is on disk yet, so the full snapshot holds the change.
			await self._save_snapshot(self.snapshot)
			return

		async with self.persistence_lock:
			await asyncio.to_thread(self.store.append, records)

	async def _peer_get(
		self, peer: ClusterPeer, path: str, timeout_seconds: float = PEER_TIMEOUT_SECONDS
	) -> httpx.Response:
		response = await self.client.get(
			f"{peer.address}{path}", headers=self._headers, timeout=timeout_seconds
		)
		if response.status_code == 401 and self._has_valid_previous_password:
			response = await self.client.get(
				f"{peer.address}{path}",
				headers={"X-Atlas-Cluster-Password": self.configuration.previous_password},
				timeout=timeout_seconds,
			)
		response.raise_for_status()
		return response

	async def _peer_post(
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
		if response.status_code == 401 and self._has_valid_previous_password:
			response = await self.client.post(
				f"{peer.address}{path}",
				headers={**headers, "X-Atlas-Cluster-Password": self.configuration.previous_password},
				json=body,
				content=content,
				timeout=timeout_seconds,
			)
		response.raise_for_status()
		return response.json() if response.content else {}

	@property
	def _headers(self) -> dict[str, str]:
		return {"X-Atlas-Cluster-Password": self.configuration.password}

	@property
	def _has_valid_previous_password(self) -> bool:
		return bool(
			self.configuration.previous_password
			and time.time() <= self.configuration.previous_password_valid_until
		)

	@property
	def _majority(self) -> int:
		return self.member_count // 2 + 1

	@property
	def _required_acknowledgements(self) -> int:
		return self.member_count if self.member_count <= 3 else self._majority

	def _other_peers(self) -> tuple[ClusterPeer, ...]:
		return tuple(peer for peer in self.configuration.peers if peer.node_id != self.configuration.node_id)

	def _peer(self, node_id: str) -> ClusterPeer | None:
		return next((peer for peer in self.configuration.peers if peer.node_id == node_id), None)

	def _is_member(self, node_id: str) -> bool:
		return not self.is_enabled or self._peer(node_id) is not None

	@staticmethod
	def _is_generation_conflict(response: httpx.Response) -> bool:
		if response.status_code != 409:
			return False
		try:
			return response.json().get("detail", {}).get("error") == "generation mismatch"
		except ValueError:
			return False

	def _reset_election_deadline(self) -> None:
		delay = random.uniform(*ELECTION_TIMEOUT_SECONDS)
		self.election_deadline = asyncio.get_running_loop().time() + delay


def _retryable_error(error: str, **detail: object) -> HTTPException:
	return HTTPException(
		status_code=503,
		detail={"error": error, **detail, "retryable": True},
		headers={"Retry-After": RETRY_AFTER_SECONDS},
	)


def _fail(batch: list[tuple[Mutation, asyncio.Future[MutationResult]]], error: str) -> None:
	for _, future in batch:
		if not future.done():
			future.set_exception(_retryable_error(error))
