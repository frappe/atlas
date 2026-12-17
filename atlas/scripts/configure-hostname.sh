#!/usr/bin/env bash
set -euo pipefail

: "${SERVER_HOSTNAME:?SERVER_HOSTNAME is required}"

# DRBD finds the section of this host by its name. A host that runs the Atlas VM has a
# resource with the old name, and DRBD refuses to start it after a reboot.
drbd_resource=/etc/drbd.d/atlas.res
old_hostname=$(uname -n)

echo "==> set hostname to $SERVER_HOSTNAME"
hostnamectl set-hostname "$SERVER_HOSTNAME"

if [ -d /etc/cloud/cloud.cfg.d ]; then
	printf 'preserve_hostname: true\n' > /etc/cloud/cloud.cfg.d/99-atlas-hostname.cfg
fi

if [ -f "$drbd_resource" ] && [ "$old_hostname" != "$SERVER_HOSTNAME" ]; then
	echo "==> rename this host in $drbd_resource"
	sed -i -E "s/(^|[[:space:]])${old_hostname//./\\.}([[:space:]]|;)/\1$SERVER_HOSTNAME\2/g" "$drbd_resource"
fi
