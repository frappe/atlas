from dataclasses import dataclass
from typing import Any, Literal, Protocol

from pydantic import BaseModel, ConfigDict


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
