"""Describe the Atlas host binaries and the GitHub releases that carry them.

The Release workflow runs this file without Frappe, inside a Python 3.13 image,
so it uses only the standard library and Python 3.13 syntax.
"""

from __future__ import annotations

import argparse
import hashlib
import json
import platform
import re
import shutil
import subprocess
import urllib.request
from dataclasses import asdict, dataclass
from pathlib import Path

# metal/go.mod and services/wg-mesh/cli/go.mod need 1.26.12.
GO_VERSION = "1.26.12"
REPOSITORY_PATH = Path(__file__).parents[3]
RELEASES_URL = "https://api.github.com/repos/frappe/atlas/releases?per_page=20"
RELEASE_DOWNLOAD_URL = "https://github.com/frappe/atlas/releases/download/{tag}/{file_name}"
MANIFEST_NAME = "host-binaries.json"
# Hosts ran 0.1.0 builds before the Release workflow versioned the binaries.
FIRST_VERSION = "v0.1.1"
DOWNLOAD_TIMEOUT_SECONDS = 300
BREAKING_CHANGE = re.compile(r"^[a-z]+(\([^)]*\))?!:", re.MULTILINE)

# macOS has no Linux or libbpf headers, so it builds inside the builder image.
IS_MACOS = platform.system() == "Darwin"
if IS_MACOS:
	BUILD_COMMANDS: tuple[str, ...] = ("docker",)
	BUILD_HEADERS: tuple[str, ...] = ()
else:
	BUILD_COMMANDS = ("make", "clang")
	BUILD_HEADERS = ("bpf/bpf_helpers.h", "bpf/bpf_endian.h", "linux/bpf.h", "asm/types.h")


@dataclass(frozen=True)
class HostBinary:
	"""One Go tool that Atlas builds from this repository and serves to hosts."""

	key: str
	label: str
	module_directory: str
	artifact: str
	settings_field: str
	source_hash_field: str
	binary_hash_field: str
	version_field: str
	required_commands: tuple[str, ...] = ("make",)
	required_headers: tuple[str, ...] = ()

	@property
	def file_name(self) -> str:
		"""Return the published file name for this binary."""
		return Path(self.artifact).name

	@property
	def module_path(self) -> Path:
		"""Return the Go module directory that builds this binary."""
		return REPOSITORY_PATH / self.module_directory


HOST_BINARIES = (
	HostBinary(
		key="metald",
		label="metald",
		module_directory="metal",
		artifact="dist/metald-linux-amd64",
		settings_field="metald_binary_x86_64_file",
		source_hash_field="metald_source_hash",
		binary_hash_field="metald_binary_hash",
		version_field="metald_version",
		required_commands=BUILD_COMMANDS,
		required_headers=BUILD_HEADERS,
	),
	HostBinary(
		key="wg-mesh",
		label="Atlas WG Mesh",
		module_directory="services/wg-mesh",
		artifact="dist/atlas-wg-mesh-linux-amd64",
		settings_field="wg_mesh_binary_x86_64_file",
		source_hash_field="wg_mesh_source_hash",
		binary_hash_field="wg_mesh_binary_hash",
		version_field="wg_mesh_version",
		required_commands=BUILD_COMMANDS,
		required_headers=BUILD_HEADERS,
	),
)


@dataclass(frozen=True)
class ReleasedBinary:
	"""One host binary in the manifest of an Atlas release."""

	version: str
	source_hash: str
	sha256: str
	url: str


class GitHubReleases:
	"""Find the released host binaries in the manifests of the recent Atlas releases."""

	def __init__(self) -> None:
		self._manifests: list[dict[str, ReleasedBinary]] | None = None

	@property
	def manifests(self) -> list[dict[str, ReleasedBinary]]:
		"""Return the manifests of the recent releases, newest first. Return none when GitHub is not available."""
		if self._manifests is None:
			try:
				self._manifests = read_release_manifests()
			except (OSError, ValueError) as error:
				print(f"atlas: cannot read the Atlas releases, so Atlas builds the host binaries: {error}")
				self._manifests = []
		return self._manifests

	def find(self, binary: HostBinary, digest: str) -> ReleasedBinary | None:
		"""Return the newest released build of this source, or None."""
		for manifest in self.manifests:
			released = manifest.get(binary.key)
			if released and released.source_hash == digest:
				return released
		return None

	def get_latest_version(self, binary: HostBinary) -> str | None:
		"""Return the version of the newest release of this binary, or None."""
		for manifest in self.manifests:
			if released := manifest.get(binary.key):
				return released.version
		return None

	def download(self, released: ReleasedBinary) -> bytes | None:
		"""Download a released binary, or return None when GitHub is not available."""
		try:
			with urllib.request.urlopen(released.url, timeout=DOWNLOAD_TIMEOUT_SECONDS) as response:
				content = response.read()
		except OSError as error:
			print(f"atlas: cannot download {released.url}, so Atlas builds it: {error}")
			return None

		if hashlib.sha256(content).hexdigest() != released.sha256:
			raise ValueError(f"{released.url} does not match the SHA-256 in its release manifest.")
		return content


def source_digest(binary: HostBinary) -> str:
	"""Return one digest of every source file that changes the build output."""
	digest = hashlib.sha256()
	digest.update(GO_VERSION.encode())

	for path in sorted(binary.module_path.rglob("*")):
		if not path.is_file() or is_build_output(path.relative_to(binary.module_path)):
			continue
		digest.update(str(path.relative_to(binary.module_path)).encode())
		digest.update(path.read_bytes())
	return digest.hexdigest()


def is_build_output(relative_path: Path) -> bool:
	"""Report whether a path is produced by the build and not an input."""
	# make build writes the gitignored API specification, so a fresh checkout has none and the
	# release digest would never match a site that built once.
	return (
		relative_path.parts[0] == "dist"
		or relative_path.suffix == ".o"
		or relative_path == Path("internal/api/swagger.json")
	)


def get_next_version(previous: ReleasedBinary | None, digest: str, is_breaking: bool) -> str:
	"""Keep the version of unchanged source. A breaking change bumps the minor version, others the patch."""
	if previous is None:
		return FIRST_VERSION
	if previous.source_hash == digest:
		return previous.version

	major, minor, patch = (int(number) for number in previous.version.removeprefix("v").split("."))
	if is_breaking:
		return f"v{major}.{minor + 1}.0"
	return f"v{major}.{minor}.{patch + 1}"


def has_breaking_change(binary: HostBinary, since_tag: str) -> bool:
	"""Report whether a commit after since_tag marks a breaking change in this binary's module."""
	if not since_tag:
		return False
	log = subprocess.run(
		["git", "log", "--format=%s%n%b", f"{since_tag}..HEAD", "--", binary.module_directory],
		cwd=REPOSITORY_PATH,
		capture_output=True,
		text=True,
		check=True,
	).stdout
	return bool(BREAKING_CHANGE.search(log))


def read_release_manifests() -> list[dict[str, ReleasedBinary]]:
	"""Download the host binary manifest of each recent release that has one, newest first."""
	request = urllib.request.Request(RELEASES_URL, headers={"Accept": "application/vnd.github+json"})
	with urllib.request.urlopen(request, timeout=DOWNLOAD_TIMEOUT_SECONDS) as response:
		releases = json.load(response)

	manifests = []
	for release in releases:
		for asset in release["assets"]:
			if asset["name"] == MANIFEST_NAME:
				with urllib.request.urlopen(
					asset["browser_download_url"], timeout=DOWNLOAD_TIMEOUT_SECONDS
				) as response:
					manifests.append(parse_manifest(response.read().decode()))
	return manifests


def parse_manifest(text: str) -> dict[str, ReleasedBinary]:
	"""Return the binaries of one release manifest by their key."""
	return {key: ReleasedBinary(**entry) for key, entry in json.loads(text).items()}


def build_release(tag: str, since_tag: str, previous_manifest: Path | None, output: Path) -> None:
	"""Build every host binary for a release and write them with their manifest to output."""
	previous = parse_manifest(previous_manifest.read_text()) if previous_manifest else {}
	output.mkdir(parents=True, exist_ok=True)

	manifest = {}
	for binary in HOST_BINARIES:
		digest = source_digest(binary)
		version = get_next_version(previous.get(binary.key), digest, has_breaking_change(binary, since_tag))
		subprocess.run(["make", "build", f"VERSION={version}"], cwd=binary.module_path, check=True)

		destination = output / binary.file_name
		shutil.copyfile(binary.module_path / binary.artifact, destination)
		manifest[binary.key] = asdict(
			ReleasedBinary(
				version=version,
				source_hash=digest,
				sha256=hashlib.sha256(destination.read_bytes()).hexdigest(),
				url=RELEASE_DOWNLOAD_URL.format(tag=tag, file_name=binary.file_name),
			)
		)
		print(f"{binary.label} {version}")

	(output / MANIFEST_NAME).write_text(json.dumps(manifest, indent=2) + "\n")


if __name__ == "__main__":
	parser = argparse.ArgumentParser(description="Build the host binaries for an Atlas release.")
	parser.add_argument("--tag", required=True, help="The release tag, such as v1.0.7.")
	parser.add_argument("--since", default="", help="The previous release tag. Empty for the first release.")
	parser.add_argument(
		"--previous-manifest", type=Path, help="The host binary manifest of the previous release."
	)
	parser.add_argument("--output", type=Path, required=True, help="The directory for the release files.")
	arguments = parser.parse_args()
	build_release(arguments.tag, arguments.since, arguments.previous_manifest, arguments.output)
