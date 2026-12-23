#!/usr/bin/env bash
# Unload nf_conntrack in a service VM and stop it from loading again. You can run this script again.

set -eu

if [ "$(id -u)" -ne 0 ]; then
	echo "disable-connection-tracking must run as root" >&2
	exit 1
fi

# modprobe runs the install command instead of loading the module, also when another module or nft asks for it.
echo "install nf_conntrack /bin/false" > /etc/modprobe.d/atlas-no-conntrack.conf

if grep -q '^nf_conntrack ' /proc/modules; then
	if ! modprobe -r nf_conntrack; then
		echo "nf_conntrack is in use by: $(ls /sys/module/nf_conntrack/holders)" >&2
		exit 1
	fi
elif [ -d /sys/module/nf_conntrack ]; then
	echo "nf_conntrack is built into this kernel and cannot be unloaded" >&2
	exit 1
fi

echo "==> nf_conntrack is unloaded and cannot load again"
