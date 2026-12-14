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
	is_build_output,
)


def released_binary(version: str, source_hash: str, content: bytes = b"") -> ReleasedBinary:
	return ReleasedBinary(
		version, source_hash, hashlib.sha256(content).hexdigest(), f"https://example.com/{version}"
	)


class TestHostBinaryRelease(UnitTestCase):
	def test_next_version_changes_only_with_the_source(self) -> None:
		"""A new version for unchanged source starts a Metald Update that changes nothing."""
		previous = released_binary("v0.1.4", "old-digest")

		self.assertEqual(get_next_version(None, "digest", is_breaking=False), FIRST_VERSION)
		self.assertEqual(get_next_version(previous, "old-digest", is_breaking=True), "v0.1.4")
		self.assertEqual(get_next_version(previous, "new-digest", is_breaking=False), "v0.1.5")
		self.assertEqual(get_next_version(previous, "new-digest", is_breaking=True), "v0.2.0")

	def test_find_returns_the_newest_release_of_the_same_source(self) -> None:
		"""A site that runs an older release commit must get that release's binary, not the latest one."""
		binary = host_binary_release.HOST_BINARIES[0]
		releases = GitHubReleases()
		releases._manifests = [
			{binary.key: released_binary("v0.1.6", "newer-digest")},
			{},
			{binary.key: released_binary("v0.1.5", "site-digest")},
			{binary.key: released_binary("v0.1.4", "site-digest")},
		]

		self.assertEqual(releases.find(binary, "site-digest").version, "v0.1.5")
		self.assertIsNone(releases.find(binary, "unreleased-digest"))
		self.assertEqual(releases.get_latest_version(binary), "v0.1.6")

	def test_an_unreachable_github_means_no_release(self) -> None:
		with patch.object(host_binary_release.urllib.request, "urlopen", side_effect=OSError("offline")):
			self.assertEqual(GitHubReleases().manifests, [])

	def test_download_rejects_a_binary_with_another_checksum(self) -> None:
		"""A changed file must stop the migration, not reach the hosts."""
		released = released_binary("v0.1.4", "digest", content=b"expected")

		with patch.object(host_binary_release.urllib.request, "urlopen", return_value=io.BytesIO(b"changed")):
			with self.assertRaises(ValueError):
				GitHubReleases().download(released)

		with patch.object(
			host_binary_release.urllib.request, "urlopen", return_value=io.BytesIO(b"expected")
		):
			self.assertEqual(GitHubReleases().download(released), b"expected")

	def test_build_output_is_not_a_source_input(self) -> None:
		"""A rebuild must not change the digest that decides whether to rebuild."""
		self.assertTrue(is_build_output(Path("dist/metald-linux-amd64")))
		self.assertTrue(is_build_output(Path("cli/atlas-wg-mesh.bpf.o")))
		self.assertTrue(is_build_output(Path("internal/api/swagger.json")))
		self.assertFalse(is_build_output(Path("cli/main.go")))
		self.assertFalse(is_build_output(Path("bpf/bpf.c")))
