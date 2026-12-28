#!/usr/bin/env python3
from __future__ import annotations

import argparse
import json
import os
import subprocess
import sys
from pathlib import Path
from urllib.parse import urlparse

BINARY_DIRECTORY = Path("/usr/local/bin")
UNIT_DIRECTORY = Path("/etc/systemd/system")
NGINX_CONFIG = Path("/etc/nginx/conf.d/atlas-console.conf")
CONSOLE = "atlas-console"
BRIDGE = "atlas-console-bridge"
CONSOLE_SOCKET = f"/run/{CONSOLE}/public.sock"
BRIDGE_SOCKET = f"/run/{BRIDGE}/console.sock"
NGINX_SERVER = """server {{
	listen 443 ssl;
	listen [::]:443 ssl;
	server_name {domain};
	ssl_certificate {certificate};
	ssl_certificate_key {key};

	location / {{
		proxy_pass http://unix:{console_socket};
		proxy_http_version 1.1;
		proxy_set_header Upgrade $http_upgrade;
		proxy_set_header Connection "upgrade";
		proxy_set_header Host $host;
		proxy_set_header X-Real-IP $remote_addr;
	}}
}}
"""
SANDBOX = """Restart=always
RestartSec=5
MemoryMax=512M
CPUQuota=100%
TasksMax=64
LimitNOFILE=8192
CapabilityBoundingSet=
NoNewPrivileges=yes
ProtectSystem=strict
ProtectHome=yes
ProtectProc=invisible
ProtectClock=yes
ProtectHostname=yes
ProtectControlGroups=yes
ProtectKernelLogs=yes
ProtectKernelModules=yes
ProtectKernelTunables=yes
PrivateDevices=yes
PrivateTmp=yes
InaccessiblePaths=-/run/dbus -/run/mysqld
LockPersonality=yes
MemoryDenyWriteExecute=yes
RestrictNamespaces=yes
RestrictRealtime=yes
RestrictSUIDSGID=yes
SystemCallArchitectures=native
SystemCallFilter=@system-service
SystemCallFilter=~@privileged @resources
"""
# The program faces the internet, so it has no network of its own: nginx and the bridge reach it
# on Unix sockets. nginx connects as another user, so the socket is open to every user.
CONSOLE_UNIT = """[Unit]
Description=Public virtual machine console
StartLimitIntervalSec=0

[Service]
User={console}
RuntimeDirectory={console}
UMask=0111
ExecStart={directory}/{console} --socket={console_socket} --domain={domain} --bridge-socket={bridge_socket}
PrivateNetwork=yes
RestrictAddressFamilies=AF_UNIX
{sandbox}
[Install]
WantedBy=multi-user.target
"""
# The group lets only atlas-console open the socket. Atlas writes the certificates before it first
# calls Metal, so in a new region the unit tries again until they exist.
BRIDGE_UNIT = """[Unit]
Description=Virtual machine console bridge to Metal
Wants=network-online.target
After=network-online.target
StartLimitIntervalSec=0

[Service]
User={bridge}
Group={console}
RuntimeDirectory={bridge}
RuntimeDirectoryMode=0750
UMask=0007
LoadCredential=ca.crt:{tls}/ca.crt
LoadCredential=atlas.crt:{tls}/atlas.crt
LoadCredential=atlas.key:{tls}/atlas.key
ExecStart={directory}/{bridge} --socket={bridge_socket} --site={site} --redis-address={redis} --tls-directory=%d
RestrictAddressFamilies=AF_UNIX AF_INET AF_INET6
{sandbox}
[Install]
WantedBy=multi-user.target
"""
# systemd copies the credentials when the bridge starts, so a renewed certificate needs a restart.
RENEWAL_PATH_UNIT = """[Unit]
Description=Watch the Atlas client certificate for the console bridge

[Path]
PathChanged={tls}/atlas.key

[Install]
WantedBy=multi-user.target
"""
RENEWAL_SERVICE_UNIT = """[Unit]
Description=Restart the console bridge with the renewed Atlas client certificate

[Service]
Type=oneshot
ExecStart=systemctl restart {bridge}.service
"""


def run(command: list[str], **keywords) -> None:
	subprocess.run(command, check=True, **keywords)


def write_when_changed(path: Path, content: bytes, mode: int) -> bool:
	"""Replace the file when its content differs, and report the change."""
	if path.exists() and path.read_bytes() == content:
		return False

	path.parent.mkdir(parents=True, exist_ok=True)
	staged = path.with_name(f".{path.name}.new")
	staged.write_bytes(content)
	staged.chmod(mode)
	staged.replace(path)
	return True


def ensure_user(name: str, group_arguments: list[str]) -> None:
	if subprocess.run(["id", name], capture_output=True).returncode != 0:
		run(
			[
				"useradd",
				"--system",
				"--no-create-home",
				"--shell",
				"/usr/sbin/nologin",
				*group_arguments,
				name,
			]
		)


def ensure_certificate(site_path: Path, domain: str) -> tuple[Path, Path]:
	"""Return the certificate and key for nginx. A test certificate holds the place until Atlas writes the wildcard one."""
	directory = site_path / "private" / CONSOLE
	certificate, key = directory / "tls.crt", directory / "tls.key"
	if not certificate.exists():
		owner = site_path.stat()
		directory.mkdir(mode=0o700, parents=True, exist_ok=True)
		run(
			[
				*("openssl", "req", "-x509", "-newkey", "rsa:2048", "-nodes", "-days", "1"),
				*("-subj", f"/CN={domain}", "-keyout", str(key), "-out", str(certificate)),
			],
			capture_output=True,
		)
		for path in (directory, certificate, key):
			os.chown(path, owner.st_uid, owner.st_gid)
	return certificate, key


def install(site_path: Path, build: Path, domain: str) -> None:
	"""Install both programs, and restart them when something changed. Safe to run again."""
	redis = urlparse(json.loads((site_path.parent / "common_site_config.json").read_text())["redis_cache"])
	certificate, key = ensure_certificate(site_path, domain)
	values = {
		"console": CONSOLE,
		"bridge": BRIDGE,
		"directory": BINARY_DIRECTORY,
		"console_socket": CONSOLE_SOCKET,
		"bridge_socket": BRIDGE_SOCKET,
		"sandbox": SANDBOX,
		"certificate": certificate,
		"key": key,
		"domain": domain,
		"site": site_path.name,
		"redis": f"{redis.hostname}:{redis.port}",
		"tls": site_path / "private/atlas-metal-tls",
	}
	units = {
		f"{CONSOLE}.service": CONSOLE_UNIT,
		f"{BRIDGE}.service": BRIDGE_UNIT,
		f"{BRIDGE}-renewal.path": RENEWAL_PATH_UNIT,
		f"{BRIDGE}-renewal.service": RENEWAL_SERVICE_UNIT,
	}

	ensure_user(CONSOLE, ["--user-group"])
	ensure_user(BRIDGE, ["--gid", CONSOLE])
	changes = []
	for name in (CONSOLE, BRIDGE):
		changes.append(write_when_changed(BINARY_DIRECTORY / name, (build / name).read_bytes(), 0o755))
	for name, unit in units.items():
		changes.append(write_when_changed(UNIT_DIRECTORY / name, unit.format(**values).encode(), 0o644))

	services = [f"{CONSOLE}.service", f"{BRIDGE}.service", f"{BRIDGE}-renewal.path"]
	run(["systemctl", "daemon-reload"])
	run(["systemctl", "enable", "--quiet", *services])
	run(["systemctl", "restart" if any(changes) else "start", *services])

	if write_when_changed(NGINX_CONFIG, NGINX_SERVER.format(**values).encode(), 0o644):
		run(["nginx", "-t"], capture_output=True)
		run(["systemctl", "reload", "nginx"])


def main() -> None:
	parser = argparse.ArgumentParser(
		description="Install atlas-console and its bridge in the Atlas VM as root."
	)
	parser.add_argument("--site-path", type=Path, required=True)
	parser.add_argument("--build", type=Path, required=True, help="directory with the two built programs")
	parser.add_argument("--domain", required=True)
	arguments = parser.parse_args()
	install(arguments.site_path.resolve(), arguments.build, arguments.domain)
	print(f"==> {arguments.domain} is installed", file=sys.stderr)


if __name__ == "__main__":
	main()
