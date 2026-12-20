import asyncio
import json

import pytest
from atlas_control.messages import Mutation
from fastapi import HTTPException

from proxy_control.routes import RouteState


class _MemoryMappings:
	"""Store maps without OpenResty."""

	def __init__(self):
		self.values = {"sites": {}, "domains": {}, "blocks": {}}

	async def get(self, kind):
		return dict(self.values[kind])

	async def replace(self, kind, values):
		self.values[kind] = dict(values)
		return {"synced": True, "entries": len(values)}

	async def update(self, kind, key, address):
		self.values[kind][key] = address
		return {"site": key, "address": address}

	async def delete(self, kind, key):
		self.values[kind].pop(key, None)

	def without_reserved(self, _kind, values):
		return {key: address for key, address in values.items() if key != "proxy"}


def test_mutations_change_openresty_and_the_state():
	mappings = _MemoryMappings()
	routes = RouteState(mappings)
	state = {}

	async def run():
		await routes.apply(
			state, Mutation(kind="sites", action="replace", value={"erp": "::1", "proxy": "::2"})
		)
		await routes.apply(state, Mutation(kind="sites", action="update", key="shop", value="::3"))
		await routes.apply(state, Mutation(kind="sites", action="delete", key="erp"))

	asyncio.run(run())
	assert state == {"sites": {"shop": "::3"}}
	assert mappings.values["sites"] == {"shop": "::3"}


def test_a_mutation_with_the_wrong_value_type_changes_nothing():
	routes = RouteState(_MemoryMappings())
	state = {}

	for mutation in (
		Mutation(kind="sites", action="replace", value=["erp"]),
		Mutation(kind="sites", action="update", key="erp", value={"address": "::1"}),
	):
		with pytest.raises(HTTPException):
			asyncio.run(routes.apply(state, mutation))
	assert state == {}


def test_health_needs_openresty_to_hold_every_kind_of_route_in_the_state():
	state = {
		"sites": {"erp": "2001:db8::1"},
		"domains": {"www.example.com": "2001:db8::2"},
		"blocks": {"203.0.113.7": "bot_scan"},
	}

	assert RouteState.has_routes({}, {"sites": 0, "domains": 0})
	assert not RouteState.has_routes(state, {"sites": 1, "domains": 0})
	assert RouteState.has_routes(state, {"sites": 1, "domains": 1})


def test_changed_maps_reach_the_files_that_openresty_loads(tmp_path):
	files = {"sites": (tmp_path / "map.json",), "domains": (tmp_path / "domains.json", tmp_path / "sni.json")}
	routes = RouteState(_MemoryMappings(), files)
	state = {}

	async def run():
		await routes.apply(state, Mutation(kind="sites", action="update", key="erp", value="::1"))
		await routes.apply(
			state, Mutation(kind="domains", action="update", key="shop.example.com", value="::2")
		)
		await routes.write_changed_maps()

	asyncio.run(run())
	assert json.loads((tmp_path / "map.json").read_text()) == {"erp": "::1"}
	assert json.loads((tmp_path / "domains.json").read_text()) == {"shop.example.com": "::2"}
	assert json.loads((tmp_path / "sni.json").read_text()) == {"shop.example.com": "::2"}


def test_blocks_reach_openresty_and_the_file_that_it_loads(tmp_path):
	mappings = _MemoryMappings()
	routes = RouteState(mappings, {"blocks": (tmp_path / "blocked.json",)})
	state = {}

	async def run():
		await routes.apply(
			state, Mutation(kind="blocks", action="update", key="203.0.113.7", value="bot_scan")
		)
		await routes.apply(state, Mutation(kind="blocks", action="update", key="203.0.113.8", value="4xx"))
		await routes.apply(state, Mutation(kind="blocks", action="delete", key="203.0.113.8"))
		await routes.write_changed_maps()

	asyncio.run(run())
	assert mappings.values["blocks"] == {"203.0.113.7": "bot_scan"}
	assert json.loads((tmp_path / "blocked.json").read_text()) == {"203.0.113.7": "bot_scan"}


def test_a_deleted_block_is_reported_to_the_abuse_monitor():
	routes = RouteState(_MemoryMappings(), {})
	deleted = []
	routes.on_block_deleted = deleted.append

	async def run():
		state = {}
		await routes.apply(
			state, Mutation(kind="blocks", action="update", key="203.0.113.7", value="bot_scan")
		)
		await routes.apply(state, Mutation(kind="sites", action="delete", key="erp"))
		await routes.apply(state, Mutation(kind="blocks", action="delete", key="203.0.113.7"))

	asyncio.run(run())
	assert deleted == ["203.0.113.7"]


def test_a_block_removed_by_a_replacement_or_a_restore_is_reported_to_the_abuse_monitor():
	routes = RouteState(_MemoryMappings(), {})
	deleted = []
	routes.on_block_deleted = deleted.append

	async def run():
		state = {"blocks": {"203.0.113.7": "bot_scan", "203.0.113.8": "4xx"}}
		await routes.apply(
			state, Mutation(kind="blocks", action="replace", value={"203.0.113.7": "bot_scan"})
		)
		await routes.restore({"blocks": {}})

	asyncio.run(run())
	assert deleted == ["203.0.113.8", "203.0.113.7"]


def test_a_restore_replaces_the_blocks_in_openresty():
	mappings = _MemoryMappings()
	mappings.values["blocks"] = {"203.0.113.9": "bot_scan"}

	asyncio.run(RouteState(mappings, {}).restore({"blocks": {"203.0.113.7": "4xx"}}))

	assert mappings.values["blocks"] == {"203.0.113.7": "4xx"}


def test_a_map_written_while_openresty_answers_is_written_again(tmp_path):
	files = {"sites": (tmp_path / "map.json",), "domains": (tmp_path / "domains.json",)}
	mappings = _MemoryMappings()
	routes = RouteState(mappings, files)
	openresty_called = asyncio.Event()
	openresty_answers = asyncio.Event()

	async def slow_update(kind, key, address):
		openresty_called.set()
		await openresty_answers.wait()
		return {"site": key, "address": address}

	mappings.update = slow_update

	async def run():
		state = {}
		mutation = asyncio.create_task(
			routes.apply(state, Mutation(kind="sites", action="update", key="erp", value="::1"))
		)
		await openresty_called.wait()
		await routes.write_changed_maps()
		openresty_answers.set()
		await mutation
		await routes.write_changed_maps()

	asyncio.run(run())
	assert json.loads((tmp_path / "map.json").read_text()) == {"erp": "::1"}
