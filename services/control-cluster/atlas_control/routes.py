import asyncio
import gzip
from typing import Annotated

from fastapi import APIRouter, Depends, Header, Request, Response

from .cluster import ClusterManager
from .messages import BatchReplicationRequest, HeartbeatRequest, Mutation, ReplicationRequest, VoteRequest
from .store import ClusterSnapshot


def create_cluster_router(cluster: ClusterManager) -> APIRouter:
	"""Return the peer-to-peer routes. Only callers with the cluster password reach them."""

	def require_cluster_password(
		password: Annotated[str | None, Header(alias="X-Atlas-Cluster-Password")] = None,
	) -> None:
		cluster.authenticate(password)

	router = APIRouter(
		prefix="/internal/cluster",
		dependencies=[Depends(require_cluster_password)],
		include_in_schema=False,
	)

	@router.get("/status")
	async def internal_cluster_status() -> dict[str, object]:
		return cluster.status()

	@router.get("/snapshot")
	async def internal_cluster_snapshot(request: Request) -> Response:
		body = await cluster.snapshot_json()
		if "gzip" not in request.headers.get("Accept-Encoding", ""):
			return Response(body, media_type="application/json")
		# zlib releases the interpreter lock, so the thread does not delay heartbeats.
		compressed = await asyncio.to_thread(gzip.compress, body, 1)
		return Response(compressed, media_type="application/json", headers={"Content-Encoding": "gzip"})

	@router.post("/snapshot")
	async def install_cluster_snapshot(request: Request) -> dict[str, int]:
		body = await request.body()
		if request.headers.get("Content-Encoding") == "gzip":
			body = await asyncio.to_thread(gzip.decompress, body)
		snapshot = await asyncio.to_thread(ClusterSnapshot.model_validate_json, body)
		await cluster.install_snapshot(snapshot)
		return {"generation": cluster.snapshot.generation}

	@router.post("/vote")
	async def request_cluster_vote(request: VoteRequest) -> dict[str, object]:
		return await cluster.request_vote(request)

	@router.post("/heartbeat")
	async def receive_cluster_heartbeat(request: HeartbeatRequest) -> dict[str, object]:
		return await cluster.heartbeat(request)

	@router.post("/replicate")
	async def replicate_cluster_mutation(request: ReplicationRequest) -> dict[str, int]:
		result = await cluster.apply_replication(request)
		return {"generation": result.generation}

	@router.post("/replicate-batch")
	async def replicate_cluster_batch(request: BatchReplicationRequest) -> dict[str, int]:
		await cluster.apply_batch(request)
		return {"generation": cluster.snapshot.generation}

	@router.post("/mutate")
	async def forward_cluster_mutation(mutation: Mutation) -> dict[str, object]:
		result = await cluster.mutate(mutation)
		return {"body": result.body, "generation": result.generation}

	return router
