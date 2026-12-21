from __future__ import annotations

import hashlib
import json
from collections.abc import Callable
from pathlib import Path
from typing import Any

import click
import frappe
from frappe.commands import get_site, pass_context
from frappe.exceptions import SiteNotSpecifiedError
from frappe.utils.bench_helper import CliCtxObj

from atlas.atlas.core.host_binaries import find_host_binary, is_published, publish_host_binary
from atlas.atlas.core.host_binary_release import GitHubReleases, HostBinary, source_digest
from atlas.atlas.core.setup import AtlasSetup, AtlasSetupConfiguration
from atlas.atlas.doctype.atlas_instance.atlas_instance import get_live_instance
from atlas.atlas.object_storage import ObjectStorageError
from atlas.metal_server.core.atlas_peer import AtlasPeer
from atlas.metal_server.core.development_gateway import DevelopmentGateway
from atlas.metal_server.core.development_listener import DevelopmentListener, DevelopmentListenerError
from atlas.metal_server.doctype.metal_server.metal_server import MetalServer
from atlas.service.core.service_package import SERVICE_PACKAGES
from atlas.vm.core.image_builder import (
	ImagePurpose,
	OperatingSystem,
	build_debian_image,
	build_ubuntu_image,
	build_ubuntu_rescue_image,
	get_available_system_images,
	publish_system_image,
)


@click.command("configure-atlas")
@pass_context
def configure_atlas(context: CliCtxObj) -> None:
	"""Configure each selected Atlas site from a JSON document on standard input."""
	if not context.sites:
		raise SiteNotSpecifiedError

	try:
		values: dict[str, Any] = json.load(click.get_text_stream("stdin"))
		configuration = AtlasSetupConfiguration.from_dict(values)
	except (json.JSONDecodeError, TypeError, ValueError) as error:
		raise click.UsageError(str(error)) from error

	for site in context.sites:
		try:
			frappe.init(site)
			frappe.connect()
			click.echo(f"Configure Atlas on {site}")
			AtlasSetup(configuration).run()
			click.echo(f"Atlas setup is complete on {site}")
		finally:
			frappe.destroy()


@click.command("build-metald")
@pass_context
def build_metald(context: CliCtxObj) -> None:
	"""Download or build metald and link it in Atlas Settings."""
	build_and_publish(context, find_host_binary("metald"))


@click.command("build-wg-mesh")
@pass_context
def build_wg_mesh(context: CliCtxObj) -> None:
	"""Download or build the Atlas WG Mesh CLI and link it in Atlas Settings."""
	build_and_publish(context, find_host_binary("wg-mesh"))


def build_and_publish(context: CliCtxObj, binary: HostBinary) -> None:
	"""Download or build one host binary for each site, unless its sources are unchanged."""
	if not context.sites:
		raise SiteNotSpecifiedError

	for site in context.sites:
		try:
			frappe.init(site)
			frappe.connect()

			digest = source_digest(binary)
			if is_published(binary, digest):
				click.echo(f"{binary.label} is current on {site}")
				continue

			click.echo(f"Publishing {binary.label} for {site}")
			file_name = publish_host_binary(binary, digest, GitHubReleases())
			frappe.db.commit()  # nosemgrep
			click.echo(f"Published {binary.label} as File {file_name} on {site}")
		finally:
			frappe.destroy()


@click.command("build-service-packages")
@pass_context
def build_service_packages(context: CliCtxObj) -> None:
	"""Package each service component and link it in Atlas Settings."""
	if not context.sites:
		raise SiteNotSpecifiedError

	for site in context.sites:
		try:
			frappe.init(site)
			frappe.connect()

			for package in SERVICE_PACKAGES:
				archive = package.build_archive()
				digest = hashlib.sha256(archive).hexdigest()
				if package.is_published(digest):
					click.echo(f"{package.label} is current on {site}")
					continue

				file_name = package.publish_archive(archive, digest)
				frappe.db.commit()  # nosemgrep
				click.echo(f"Published {package.label} as File {file_name} on {site}")
		finally:
			frappe.destroy()


def base_image_options(command: Callable) -> Callable:
	"""Add the options that every base image command shares."""
	options = [
		click.option("--architecture", type=click.Choice(["amd64"]), default="amd64", show_default=True),
		click.option("--title"),
		click.option(
			"--skip-existing",
			is_flag=True,
			help="Do not build the image when a matching Available image exists.",
		),
		click.option(
			"--storage",
			type=click.Choice(["object-storage", "site-file"]),
			default="object-storage",
			show_default=True,
			help="Store the artifacts in object storage, or as public site files during bootstrap.",
		),
		click.option(
			"--output-directory", type=click.Path(path_type=Path), default=Path("./dist"), show_default=True
		),
	]
	for option in reversed(options):
		command = option(command)
	return command


@click.command("build-ubuntu-base-image")
@click.option("--version", type=click.Choice(["24.04", "26.04"]), required=True)
@click.option("--minimal", is_flag=True, help="Build the Ubuntu minimal cloud image.")
@base_image_options
@pass_context
def build_ubuntu_base_image(
	context: CliCtxObj,
	version: str,
	minimal: bool,
	architecture: str,
	title: str | None,
	skip_existing: bool,
	storage: str,
	output_directory: Path,
) -> None:
	"""Build and publish a public Ubuntu server cloud image."""
	title = title or f"ubuntu-{version}" + ("-minimal" if minimal else "")
	target_sites = get_base_image_target_sites(context, title, architecture, skip_existing)
	if not target_sites:
		return

	image_path, kernel_path = build_ubuntu_image(version, architecture, minimal, output_directory)
	_publish_image_to_sites(
		target_sites,
		title,
		"Ubuntu",
		version,
		architecture,
		image_path,
		kernel_path,
		storage,
		minimal=minimal,
	)


@click.command("build-debian-base-image")
@click.option("--version", type=click.Choice(["13", "14"]), required=True)
@base_image_options
@pass_context
def build_debian_base_image(
	context: CliCtxObj,
	version: str,
	architecture: str,
	title: str | None,
	skip_existing: bool,
	storage: str,
	output_directory: Path,
) -> None:
	"""Build and publish a public Debian generic cloud image that boots the Ubuntu kernel."""
	title = title or f"debian-{version}"
	target_sites = get_base_image_target_sites(context, title, architecture, skip_existing)
	if not target_sites:
		return

	image_path, kernel_path = build_debian_image(version, architecture, output_directory)
	_publish_image_to_sites(
		target_sites, title, "Debian", version, architecture, image_path, kernel_path, storage
	)


def get_base_image_target_sites(
	context: CliCtxObj, title: str, architecture: str, skip_existing: bool
) -> list[str]:
	"""Return the sites that need the base image, and say when none does."""
	if not context.sites:
		raise SiteNotSpecifiedError

	target_sites = context.sites
	if skip_existing:
		target_sites = [site for site in context.sites if not is_image_available(site, title, architecture)]
	if target_sites:
		click.echo(f"Building {title} for {architecture}")
	else:
		click.echo(f"Image {title} is already available")
	return target_sites


@click.command("build-ubuntu-rescue-image")
@click.option("--title", default="ubuntu-24.04-rescue", show_default=True)
@click.option(
	"--skip-existing", is_flag=True, help="Skip sites with an Available rescue image of this title."
)
@click.option(
	"--storage",
	type=click.Choice(["object-storage", "site-file"]),
	default="object-storage",
	show_default=True,
)
@click.option(
	"--output-directory", type=click.Path(path_type=Path), default=Path("./dist"), show_default=True
)
@pass_context
def build_ubuntu_rescue_image_command(
	context: CliCtxObj,
	title: str,
	skip_existing: bool,
	storage: str,
	output_directory: Path,
) -> None:
	"""Build and publish an independent Ubuntu 24.04 amd64 rescue image."""
	if not context.sites:
		raise SiteNotSpecifiedError
	target_sites = context.sites
	if skip_existing:
		target_sites = [
			site for site in context.sites if not is_image_available(site, title, "amd64", "rescue")
		]
	if not target_sites:
		click.echo(f"Image {title} is already available")
	else:
		click.echo(f"Building {title} for amd64")
		image_path, kernel_path = build_ubuntu_rescue_image(output_directory)
		_publish_image_to_sites(
			target_sites, title, "Ubuntu", "24.04", "amd64", image_path, kernel_path, storage, "rescue"
		)


def _publish_image_to_sites(
	target_sites: list[str],
	title: str,
	operating_system: OperatingSystem,
	version: str,
	architecture: str,
	image_path: Path,
	kernel_path: Path,
	storage: str,
	purpose: ImagePurpose = "base",
	*,
	minimal: bool = False,
) -> None:
	for site in target_sites:
		try:
			frappe.init(site)
			frappe.connect()
			click.echo(f"Publishing files to {site}")
			try:
				publish_system_image(
					title,
					operating_system,
					version,
					architecture,
					image_path,
					kernel_path,
					"Site File" if storage == "site-file" else "Object Storage",
					minimal,
					purpose=purpose,
				)
			except ObjectStorageError as error:
				raise click.UsageError(str(error)) from error
			frappe.db.commit()  # nosemgrep
			click.echo(f"Created Virtual Machine Image for {site}")
		finally:
			frappe.destroy()

	for path in (
		image_path,
		image_path.with_name(f"{image_path.name}.zst"),
		kernel_path,
		kernel_path.with_name(f"{kernel_path.name}.release"),
	):
		path.unlink()


def is_image_available(site: str, title: str, architecture: str, purpose: ImagePurpose = "base") -> bool:
	"""Return true when a site has the requested system image."""
	try:
		frappe.init(site)
		frappe.connect()
		return bool(get_available_system_images(title, architecture, purpose))
	finally:
		frappe.destroy()


@click.command("configure-atlas-wireguard")
@pass_context
def configure_atlas_wireguard(context: CliCtxObj) -> None:
	"""Create the Atlas wg0 identity once and write its wg-quick file."""
	if not context.sites:
		raise SiteNotSpecifiedError

	for site in context.sites:
		try:
			frappe.init(site)
			frappe.connect()
			atlas_peer = AtlasPeer()
			atlas_peer.ensure_identity()
			atlas_peer.write_config()
			frappe.db.commit()  # nosemgrep
			click.echo(f"{site}: {atlas_peer.settings.wireguard_ip_address} {atlas_peer.config_path}")
		finally:
			frappe.destroy()


@click.command("update-atlas-dns-record")
@click.argument("metal_server")
@pass_context
def update_atlas_dns_record(context: CliCtxObj, metal_server: str) -> None:
	"""Point atlas.<wildcard domain> and atlas-pilot.<wildcard domain> at the Metal Server that runs the Atlas VM now."""
	if not context.sites:
		raise SiteNotSpecifiedError

	for site in context.sites:
		try:
			frappe.init(site)
			frappe.connect()
			name = get_live_instance(metal_server)
			if not name:
				raise click.ClickException(f"Metal Server {metal_server} has no live Atlas Instance")
			frappe.get_doc("Atlas Instance", name).activate()
			frappe.db.commit()  # nosemgrep
			click.echo(f"{site}: the Atlas DNS record points at {metal_server}")
		finally:
			frappe.destroy()


@click.command("deploy-dev-gateway")
@click.argument("metal_server")
@click.option(
	"--ssh-host",
	help="Reach a host that has no Atlas link yet, for example the first host by its public IPv4.",
)
@pass_context
def deploy_dev_gateway(context: CliCtxObj, metal_server: str, ssh_host: str | None = None) -> None:
	"""Run the development gateway on a Metal host and write the local wg-quick file."""
	if not context.sites:
		raise SiteNotSpecifiedError

	for site in context.sites:
		try:
			frappe.init(site)
			frappe.connect()
			config_path = DevelopmentGateway(frappe.get_doc("Metal Server", metal_server)).install(ssh_host)
			frappe.db.commit()  # nosemgrep
			click.echo(f"{site}: {config_path}")
		finally:
			frappe.destroy()


@click.command("start-dev-listener")
@pass_context
def start_dev_listener(context: CliCtxObj) -> None:
	"""Development only: serve atlas_internal_url on this machine, so hosts can reach the site."""
	site = get_site(context)
	try:
		frappe.init(site)
		frappe.connect()
		listener = DevelopmentListener(site)
		click.echo(f"Forward {listener.url.geturl()} to {site} on 127.0.0.1:{listener.web_port}")
		listener.serve()
	except DevelopmentListenerError as error:
		raise click.ClickException(str(error)) from error
	finally:
		frappe.destroy()


@click.command("import-metal-server")
@click.argument("provider_server_id")
@click.option("--storage-pool-device", help="Device or disk image file for the storage pool.")
@pass_context
def import_metal_server(context: CliCtxObj, provider_server_id: str, storage_pool_device: str | None) -> None:
	"""Add a provider server that was created outside Atlas, or continue its setup."""
	if not context.sites:
		raise SiteNotSpecifiedError

	for site in context.sites:
		try:
			frappe.init(site)
			frappe.connect()
			server = MetalServer.import_from_provider(provider_server_id, storage_pool_device)
			frappe.db.commit()  # nosemgrep
			click.echo(f"{site}: Metal Server {server.name} ({server.title}) is {server.status}")
		finally:
			frappe.destroy()


commands = [
	configure_atlas,
	build_metald,
	build_wg_mesh,
	build_service_packages,
	build_ubuntu_base_image,
	build_debian_base_image,
	build_ubuntu_rescue_image_command,
	configure_atlas_wireguard,
	deploy_dev_gateway,
	start_dev_listener,
	import_metal_server,
	update_atlas_dns_record,
]
