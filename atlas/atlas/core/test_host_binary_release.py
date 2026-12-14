from __future__ import annotations

import hashlib
import io
from pathlib import Path
from unittest.mock import patch

from frappe.tests import UnitTestCase

from atlas.atlas.core import host_binary_release
from atlas.atlas.core.host_binary_release import (
	FIRST_VERSION,
	GitHubReleases,
	ReleasedBinary,
	get_next_version,
	is_build_input,
)


def released_binary(version: str, source_hash: str, content: bytes = b"") -> ReleasedBinary:
	return ReleasedBinary(
		version, source_hash, hashlib.sha256(content).hexdigest(), f"https://example.com/{version}"
	)


class TestHostBinaryRelease(UnitTestCase):
	def test_next_version_changes_only_with_the_source(self) -> None:
		"""A new version for unchanged source starts a Metald Update that changes nothing."""
		previous = released_binary("v1.9.0", "old-digest")

		self.assertEqual(get_next_version(None, "digest", False), FIRST_VERSION)
		self.assertEqual(get_next_version(previous, "old-digest", False), "v1.9.0")
		self.assertEqual(get_next_version(previous, "new-digest", False), "v1.10.0")
		self.assertEqual(get_next_version(previous, "new-digest", True), "v1.9.1")

	def test_find_returns_the_newest_release_of_the_same_source(self) -> None:
		"""A site that runs an older release commit must get that release's binary, not the latest one."""
		binary = host_binary_release.HOST_BINARIES[0]
		releases = GitHubReleases()
		releases._manifests = [
			{binary.key: released_binary("v1.6.0", "newer-digest")},
			{},
			{binary.key: released_binary("v1.5.0", "site-digest")},
			{binary.key: released_binary("v1.4.0", "site-digest")},
		]

		self.assertEqual(releases.find(binary, "site-digest").version, "v1.5.0")
		self.assertIsNone(releases.find(binary, "unreleased-digest"))
		self.assertEqual(releases.get_latest_version(binary), "v1.6.0")

	def test_an_unreachable_github_means_no_release(self) -> None:
		with patch.object(host_binary_release.urllib.request, "urlopen", side_effect=OSError("offline")):
			self.assertEqual(GitHubReleases().manifests, [])

	def test_download_rejects_a_binary_with_another_checksum(self) -> None:
		"""A changed file must stop the migration, not reach the hosts."""
		released = released_binary("v1.4.0", "digest", content=b"expected")

		with patch.object(host_binary_release.urllib.request, "urlopen", return_value=io.BytesIO(b"changed")):
			with self.assertRaises(ValueError):
				GitHubReleases().download(released)

		with patch.object(
			host_binary_release.urllib.request, "urlopen", return_value=io.BytesIO(b"expected")
		):
			self.assertEqual(GitHubReleases().download(released), b"expected")

	def test_only_build_inputs_change_the_digest(self) -> None:
		"""A digest change bumps the version and starts a Metald Update, so build output and docs must not change it."""
		for path in (
			"dist/metald-linux-amd64",
			"cli/atlas-wg-mesh.bpf.o",
			"internal/api/swagger.json",
			"README.md",
			"internal/vm/SPEC.md",
			"formal/HostMemory.tla",
		):
			self.assertFalse(is_build_input(Path(path)), path)

		for path in ("cli/main.go", "bpf/bpf.c", "go.sum", "internal/firecracker/cpu_templates/t2.json"):
			self.assertTrue(is_build_input(Path(path)), path)
