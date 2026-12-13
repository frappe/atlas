from atlas_control.store import ClusterSnapshot, SnapshotStore


def _change(generation: int, key: str, value: str | None = None) -> dict:
	record = {
		"generation": generation,
		"mutation_term": 1,
		"operation_id": f"op-{generation}",
		"kind": "items",
		"key": key,
	}
	if value is not None:
		record["value"] = value
	return record


def test_a_snapshot_loads_with_its_logged_changes_and_votes(tmp_path):
	store = SnapshotStore(tmp_path / "cluster-state.json")
	store.save(ClusterSnapshot(term=1, generation=1, state={"items": {"erp": "::1"}}))
	store.append([_change(2, "shop", "::2"), _change(3, "erp"), {"term": 2, "voted_for": "node-002"}])

	snapshot = SnapshotStore(tmp_path / "cluster-state.json").load()

	assert snapshot.state == {"items": {"shop": "::2"}}
	assert (snapshot.generation, snapshot.operation_id) == (3, "op-3")
	assert (snapshot.term, snapshot.voted_for) == (2, "node-002")


def test_a_torn_record_does_not_break_later_starts(tmp_path):
	store = SnapshotStore(tmp_path / "cluster-state.json")
	store.save(ClusterSnapshot(generation=1, state={"items": {}}))
	store.append([_change(2, "erp", "::1")])
	store.log_file.write('{"generation": 3, "mutat')
	store.log_file.close()

	restarted = SnapshotStore(tmp_path / "cluster-state.json")
	assert restarted.load().generation == 2
	restarted.append([_change(3, "shop", "::3")])

	snapshot = SnapshotStore(tmp_path / "cluster-state.json").load()
	assert snapshot.state == {"items": {"erp": "::1", "shop": "::3"}}


def test_snapshot_store_replaces_complete_state(tmp_path):
	store = SnapshotStore(tmp_path / "state.json")
	snapshot = ClusterSnapshot(generation=7, state={"items": {"erp": "2001:db8::1"}})

	store.save(snapshot)

	assert store.load() == snapshot
	assert (tmp_path / "state.json").stat().st_mode & 0o777 == 0o600
