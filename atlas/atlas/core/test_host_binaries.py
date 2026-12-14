from __future__ import annotations

from types import SimpleNamespace
from unittest.mock import patch

from frappe.tests import UnitTestCase

from atlas.atlas.core import host_binaries
from atlas.atlas.core.host_binaries import version_fields
from atlas.atlas.core.host_binary_release import HOST_BINARIES, ReleasedBinary


class TestHostBinaries(UnitTestCase):
	def test_version_fields_compare_numerically(self) -> None:
		"""A string compare would rank 1.9 above 1.26."""
		self.assertGreater(version_fields("1.26.2"), version_fields("1.9.0"))
		self.assertGreater(version_fields("1.26.2"), version_fields("1.26.1"))
		self.assertEqual(version_fields("1.26.2"), version_fields("1.26.2"))

	def test_version_fields_ignore_release_suffixes(self) -> None:
		self.assertEqual(version_fields("1.26rc1"), (1, 26))
		self.assertEqual(version_fields("invalid"), ())

	def test_the_toolchain_path_does_not_need_a_site(self) -> None:
		with patch.object(host_binaries.frappe, "get_site_path", side_effect=AttributeError("site_path")):
			self.assertTrue(host_binaries.toolchain_path().is_absolute())

	def test_find_host_binary_reads_the_command_line_key(self) -> None:
		self.assertEqual(host_binaries.find_host_binary("metald").label, "metald")
		self.assertEqual(host_binaries.find_host_binary("wg-mesh").label, "Atlas WG Mesh")
		with self.assertRaises(KeyError):
			host_binaries.find_host_binary("missing")

	def test_every_binary_names_distinct_settings_fields(self) -> None:
		fields = [binary.settings_field for binary in HOST_BINARIES]
		fields += [binary.source_hash_field for binary in HOST_BINARIES]
		fields += [binary.binary_hash_field for binary in HOST_BINARIES]
		fields += [binary.version_field for binary in HOST_BINARIES]
		fields += [binary.key for binary in HOST_BINARIES]

		self.assertEqual(len(fields), len(set(fields)))

	def test_a_published_binary_without_its_digest_or_version_is_rebuilt(self) -> None:
		"""A host verifies the digest and a Metald Update pins the version, so a binary is useless without them."""
		binary = host_binaries.find_host_binary("metald")
		for missing_field in (binary.binary_hash_field, binary.version_field):
			values = {
				binary.settings_field: "metald-file",
				binary.source_hash_field: "source-digest",
				binary.binary_hash_field: "binary-digest",
				binary.version_field: "0.1.0+3f9a1c2e",
				missing_field: None,
			}
			settings = SimpleNamespace(get=values.get)

			with (
				self.subTest(missing_field=missing_field),
				patch.object(host_binaries.frappe, "get_cached_doc", return_value=settings),
			):
				self.assertFalse(host_binaries.is_published(binary, "source-digest"))

	def test_ensure_build_environment_reports_every_missing_tool(self) -> None:
		with (
			patch.object(host_binaries.shutil, "which", return_value=None),
			patch.object(host_binaries, "INCLUDE_DIRECTORIES", ("/nonexistent",)),
			patch.object(host_binaries.frappe, "throw", side_effect=ValueError) as throw,
			self.assertRaises(ValueError),
		):
			host_binaries.ensure_build_environment()

		reported = throw.call_args.args[0]
		self.assertIn("make", reported)
		self.assertIn("clang", reported)
		self.assertIn("bpf/bpf_helpers.h", reported)

	def test_ensure_build_environment_passes_when_everything_is_present(self) -> None:
		with (
			patch.object(host_binaries.shutil, "which", return_value="/usr/bin/tool"),
			patch.object(host_binaries.Path, "exists", return_value=True),
			patch.object(host_binaries.frappe, "throw", side_effect=ValueError) as throw,
		):
			host_binaries.ensure_build_environment()

		throw.assert_not_called()

	def test_publish_skips_build_setup_when_every_binary_is_current(self) -> None:
		with (
			patch.object(host_binaries, "source_digest", return_value="current"),
			patch.object(host_binaries, "is_published", return_value=True),
			patch.object(host_binaries, "ensure_build_environment") as ensure_build_environment,
			patch.object(host_binaries, "ensure_go_toolchain") as ensure_go_toolchain,
		):
			host_binaries.publish_host_binaries()

		ensure_build_environment.assert_not_called()
		ensure_go_toolchain.assert_not_called()

	def test_has_required_go_version_reads_the_version_word(self) -> None:
		for output, expected in (
			("go version go1.26.2 linux/amd64", True),
			("go version go1.27.0 linux/amd64", True),
			("go version go1.25.9 linux/amd64", False),
			("go version weird output", False),
		):
			with (
				patch.object(host_binaries, "GO_VERSION", "1.26.2"),
				patch.object(host_binaries.subprocess, "run", return_value=SimpleNamespace(stdout=output)),
			):
				self.assertEqual(host_binaries.has_required_go_version("go"), expected, output)

	def test_wg_mesh_needs_clang_and_its_headers(self) -> None:
		"""clang compiles the BPF object, so name what is missing before make runs."""
		mesh = next(binary for binary in HOST_BINARIES if "clang" in binary.required_commands)

		with (
			patch.object(host_binaries.shutil, "which", return_value=None),
			patch.object(host_binaries.subprocess, "run") as run,
			self.assertRaises(FileNotFoundError) as caught,
		):
			host_binaries.build_host_binary(mesh, "dev")

		self.assertIn("clang", str(caught.exception))
		run.assert_not_called()

	def test_missing_build_requirements_reports_absent_headers(self) -> None:
		mesh = next(binary for binary in HOST_BINARIES if binary.required_headers)

		with (
			patch.object(host_binaries.shutil, "which", return_value="/usr/bin/clang"),
			patch.object(host_binaries, "INCLUDE_DIRECTORIES", ("/nonexistent",)),
		):
			missing = host_binaries.missing_build_requirements(mesh)

		self.assertEqual(missing, list(mesh.required_headers))

	def test_publish_uses_the_release_binary_of_the_same_source(self) -> None:
		binary = host_binaries.find_host_binary("metald")
		released = ReleasedBinary("v0.1.4", "source-digest", "binary-digest", "https://example.com/metald")
		releases = SimpleNamespace(find=lambda *_: released, download=lambda _: b"released")

		with (
			patch.object(
				host_binaries, "publish_public_file", return_value="metald-file"
			) as publish_public_file,
			patch.object(host_binaries.frappe.db, "set_single_value") as set_single_value,
			patch.object(host_binaries, "build_host_binary") as build_host_binary,
		):
			host_binaries.publish_host_binary(binary, "source-digest", releases)

		build_host_binary.assert_not_called()
		self.assertEqual(publish_public_file.call_args.args[2], b"released")
		set_single_value.assert_any_call("Atlas Settings", binary.version_field, "v0.1.4")

	def test_publish_builds_when_no_release_has_the_source(self) -> None:
		"""A local build must not take a release version, or a Metald Update would skip a different binary."""
		binary = host_binaries.find_host_binary("metald")
		releases = SimpleNamespace(find=lambda *_: None, get_latest_version=lambda _: "v0.1.4")

		with (
			patch.object(host_binaries, "publish_public_file", return_value="metald-file"),
			patch.object(host_binaries.frappe.db, "set_single_value"),
			patch.object(host_binaries, "ensure_build_environment"),
			patch.object(host_binaries, "build_host_binary") as build_host_binary,
		):
			build_host_binary.return_value.read_bytes.return_value = b"built"
			host_binaries.publish_host_binary(binary, "3f9a1c2e0000", releases)

		build_host_binary.assert_called_once_with(binary, "v0.1.4+3f9a1c2e")
