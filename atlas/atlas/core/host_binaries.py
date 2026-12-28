"""Download or build the Atlas host binaries and publish them as public site files."""

from __future__ import annotations

import hashlib
import os
import platform
import re
import shutil
import subprocess
import tarfile
import urllib.request
from pathlib import Path

import frappe
from frappe import _
from frappe.utils import get_bench_path

from atlas.atlas.core.artifacts import publish_public_file
from atlas.atlas.core.host_binary_release import (
	GO_VERSION,
	HOST_BINARIES,
	IS_MACOS,
	REPOSITORY_PATH,
	GitHubReleases,
	HostBinary,
	source_digest,
)

GO_DOWNLOAD_URL = "https://go.dev/dl/go{version}.linux-{architecture}.tar.gz"
BUILD_TIMEOUT_SECONDS = 900

# Directories that hold the system headers a build includes.
INCLUDE_DIRECTORIES = (
	"/usr/include",
	f"/usr/include/{platform.machine()}-linux-gnu",
	"/usr/local/include",
)
BUILDER_IMAGE = "ghcr.io/frappe/atlas-builder:latest"


def publish_host_binaries() -> None:
	"""Download or build every host binary and link it in Atlas Settings.

	This runs from `after_install` and `after_migrate`. A host that cannot
	download or build the binaries cannot provision a server, so a missing
	build requirement fails here instead of at the first provision.
	`ATLAS_SKIP_HOST_BINARY_BUILD` skips it on a site that provisions no
	server, such as a CI test site.
	"""
	if os.environ.get("ATLAS_SKIP_HOST_BINARY_BUILD"):
		print("atlas: ATLAS_SKIP_HOST_BINARY_BUILD is set, skipped the host binary build")
		return

	pending_binaries = []
	for binary in HOST_BINARIES:
		digest = source_digest(binary)
		if is_published(binary, digest):
			print(f"atlas: {binary.label} is current, skipped the download and build")
		else:
			pending_binaries.append((binary, digest))

	releases = GitHubReleases()
	for binary, digest in pending_binaries:
		file_name = publish_host_binary(binary, digest, releases)
		print(f"atlas: published {binary.label} as File {file_name}")


def publish_host_binary(binary: HostBinary, digest: str, releases: GitHubReleases) -> str:
	"""Download the released build of this source, or build it here, then link it in Atlas Settings."""
	released = releases.find(binary, digest)
	if released and (content := releases.download(released)):
		version = released.version
	else:
		# A local build carries the newest released version with its source digest, such as v1.4.0+3f9a1c2e.
		version = f"{releases.get_latest_version(binary) or 'dev'}+{digest[:8]}"
		ensure_build_environment((binary,))
		content = build_host_binary(binary, version).read_bytes()

	file_name = publish_public_file(binary.file_name, binary.label, content)
	frappe.db.set_single_value("Atlas Settings", binary.settings_field, file_name)
	frappe.db.set_single_value("Atlas Settings", binary.version_field, version)
	frappe.db.set_single_value("Atlas Settings", binary.source_hash_field, digest)
	frappe.db.set_single_value(
		"Atlas Settings", binary.binary_hash_field, hashlib.sha256(content).hexdigest()
	)
	return file_name


def find_host_binary(key: str) -> HostBinary:
	"""Return the host binary that one command line names."""
	for binary in HOST_BINARIES:
		if binary.key == key:
			return binary
	raise KeyError(key)


def ensure_build_environment(binaries: tuple[HostBinary, ...] = HOST_BINARIES) -> None:
	"""Fail with every missing build requirement, not just the first one."""
	missing = {
		binary.label: requirements
		for binary in binaries
		if (requirements := missing_build_requirements(binary))
	}
	if not missing:
		return

	report = "; ".join(f"{label} needs {', '.join(items)}" for label, items in missing.items())
	frappe.throw(_("Atlas cannot build the host binaries: {0}.").format(report))


def is_published(binary: HostBinary, digest: str) -> bool:
	"""Report whether the linked File already matches the current source."""
	settings = frappe.get_cached_doc("Atlas Settings")
	file_name = settings.get(binary.settings_field)
	if not file_name or settings.get(binary.source_hash_field) != digest:
		return False
	# A site from before versioned builds has no version, so its first migrate rebuilds.
	if not settings.get(binary.binary_hash_field) or not settings.get(binary.version_field):
		return False
	return bool(frappe.db.exists("File", file_name))


def toolchain_path() -> Path:
	"""Return the bench directory that holds the downloaded Go toolchain.

	Image builds compile the guest agent, and setup compiles atlas-console, without a site.
	"""
	return Path(get_bench_path(), "toolchain")


def ensure_go_toolchain() -> str:
	"""Return a Go binary that is new enough, downloading one when needed."""
	system_go = shutil.which("go")
	if system_go and has_required_go_version(system_go):
		return system_go

	downloaded = toolchain_path() / "go" / "bin" / "go"
	if downloaded.exists() and has_required_go_version(str(downloaded)):
		return str(downloaded)

	return download_go_toolchain()


def has_required_go_version(go_binary: str) -> bool:
	"""Report whether a Go binary satisfies the version the modules need."""
	try:
		output = subprocess.run(  # nosemgrep
			[go_binary, "version"], capture_output=True, text=True, timeout=60, check=True
		).stdout
	except OSError, subprocess.SubprocessError:
		return False

	# "go version go1.26.2 linux/amd64"
	for word in output.split():
		if word.startswith("go1."):
			return version_fields(word.removeprefix("go")) >= version_fields(GO_VERSION)
	return False


def version_fields(version: str) -> tuple[int, ...]:
	"""Return the comparable numeric fields of a Go version string."""
	match = re.match(r"\d+(?:\.\d+){1,2}", version)
	if not match:
		return ()
	return tuple(int(field) for field in match.group().split("."))


def download_go_toolchain() -> str:
	"""Download and extract the Go toolchain, then return its binary path."""
	architecture = "arm64" if platform.machine() in ("aarch64", "arm64") else "amd64"
	url = GO_DOWNLOAD_URL.format(version=GO_VERSION, architecture=architecture)

	destination = toolchain_path()
	destination.mkdir(parents=True, exist_ok=True)
	archive = destination / f"go{GO_VERSION}.tar.gz"

	print(f"atlas: downloading the Go {GO_VERSION} toolchain")
	urllib.request.urlretrieve(url, archive)
	shutil.rmtree(destination / "go", ignore_errors=True)
	with tarfile.open(archive) as bundle:
		bundle.extractall(destination, filter="data")
	archive.unlink(missing_ok=True)

	go_binary = destination / "go" / "bin" / "go"
	if not go_binary.exists():
		raise FileNotFoundError(_("The Go archive did not contain {0}.").format(go_binary))
	return str(go_binary)


def missing_build_requirements(binary: HostBinary) -> list[str]:
	"""Return the commands and headers that one build needs and cannot find."""
	missing = [command for command in binary.required_commands if not shutil.which(command)]
	missing += [
		header
		for header in binary.required_headers
		if not any(Path(directory, header).exists() for directory in INCLUDE_DIRECTORIES)
	]
	return missing


def build_host_binary(binary: HostBinary, version: str) -> Path:
	"""Build one host binary with `make build` and return its artifact path."""
	missing = missing_build_requirements(binary)
	if missing:
		raise FileNotFoundError(_("{0} cannot build without {1}.").format(binary.label, ", ".join(missing)))

	run_make(binary.module_path, ["build", f"VERSION={version}"])
	artifact = binary.module_path / binary.artifact
	if not artifact.exists():
		raise FileNotFoundError(_("The build did not produce {0}.").format(artifact))
	return artifact


def build_guest_agent(architecture: str) -> Path:
	"""Build the atlas-guest-agent binaries that VM images install, and return the one for architecture."""
	module_path = REPOSITORY_PATH / "metal"
	run_make(module_path, ["guest-agent"])
	return module_path / "dist" / f"atlas-guest-agent-linux-{architecture}"


def build_console() -> Path:
	"""Build atlas-console and its bridge, and return the directory that holds both."""
	module_path = REPOSITORY_PATH / "services" / "atlas-console"
	run_make(module_path, ["build"])
	return module_path / "dist"


def run_make(module_path: Path, arguments: list[str]) -> None:
	"""Run make in a Go module, inside BUILDER_IMAGE on macOS."""
	search_path = os.environ.get("PATH", "")
	command = ["make", *arguments]
	if IS_MACOS:
		volume = f"--volume={REPOSITORY_PATH}:{REPOSITORY_PATH}"
		command = ["docker", "run", "--rm", volume, f"--workdir={module_path}", BUILDER_IMAGE, *command]
	else:
		search_path = f"{Path(ensure_go_toolchain()).parent}:{search_path}"

	environment = {"PATH": search_path, "HOME": os.environ.get("HOME", ""), "GOFLAGS": "-buildvcs=false"}
	result = subprocess.run(  # nosemgrep
		command,
		cwd=module_path,
		capture_output=True,
		text=True,
		timeout=BUILD_TIMEOUT_SECONDS,
		env=environment,
	)
	if result.returncode != 0:
		raise RuntimeError(f"make {' '.join(arguments)} failed in {module_path}: {result.stderr.strip()}")
