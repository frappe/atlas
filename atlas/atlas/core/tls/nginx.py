"""Names of the region that the nginx of the Atlas VM serves with the wildcard certificate."""

from __future__ import annotations

import subprocess
from pathlib import Path
from typing import TYPE_CHECKING

import frappe

from atlas.atlas.core.dns_providers import DnsRecord
from atlas.metal_server.core.atlas_peer import write_private_file

if TYPE_CHECKING:
	from atlas.atlas.doctype.atlas_settings.atlas_settings import AtlasSettings

NGINX_DIRECTORY = Path("/etc/nginx/conf.d")
# scripts/install-<name>.py writes <name>.conf in the Atlas VM. It serves <name>.<wildcard domain>
# with the certificate in private/<name> of the site.
NGINX_SERVERS = ("warpgate", "atlas-console")


def publish_nginx_servers(settings: AtlasSettings) -> None:
	"""Point the name of each installed server at the Atlas site, and give it the wildcard certificate."""
	records = [
		DnsRecord(f"{name}.{settings.wildcard_domain}", "CNAME", [frappe.local.site])
		for name in installed_nginx_servers()
	]
	if records:
		settings.dns_provider_controller.upsert_records(records)
		install_wildcard_certificate(settings)


def install_wildcard_certificate(settings: AtlasSettings) -> None:
	"""Write the wildcard certificate where each installed server reads it, and reload nginx."""
	certificate = settings.get_password("wildcard_tls_certificate", raise_exception=False)
	key = settings.get_password("wildcard_tls_private_key", raise_exception=False)
	names = installed_nginx_servers()
	if not certificate or not key or not names:
		return

	for name in names:
		directory = Path(frappe.get_site_path("private", name))
		write_private_file(directory / "tls.crt", certificate)
		write_private_file(directory / "tls.key", key)
	# Pilot grants the bench user these two commands for its own sites.
	for command in (["nginx", "-t"], ["systemctl", "reload", "nginx"]):
		subprocess.run(["sudo", "-n", *command], check=True, capture_output=True, timeout=60)  # nosemgrep


def installed_nginx_servers() -> list[str]:
	return [name for name in NGINX_SERVERS if (NGINX_DIRECTORY / f"{name}.conf").exists()]
