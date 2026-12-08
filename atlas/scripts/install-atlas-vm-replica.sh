#!/usr/bin/env bash
# Hold one of the 3 copies of the Atlas VM disk. atlas-vm sets up DRBD 9, and drbd-reactor runs the VM on the primary.

set -eu

: "${CLUSTER_HOSTS:?CLUSTER_HOSTS is required}"
: "${QUORUM:?QUORUM is required}"
: "${METAL_SERVER:?METAL_SERVER is required}"
: "${ATLAS_VM_SCRIPT:?ATLAS_VM_SCRIPT is required}"
: "${ATLAS_VM_CONFIGURATION:?ATLAS_VM_CONFIGURATION is required}"
: "${VM_TRUSTED_KEYS:?VM_TRUSTED_KEYS is required}"

if [ "$(id -u)" -ne 0 ]; then
	echo "install-atlas-vm-replica must run as root" >&2
	exit 1
fi

step() { echo "==> $*"; }
is_primary() { drbdadm role atlas 2>/dev/null | grep -q Primary; }


step "install atlas-vm"
printf '%s\n' "$ATLAS_VM_SCRIPT" > /usr/local/bin/atlas-vm
chmod 0755 /usr/local/bin/atlas-vm
if ! is_primary; then
	install -d -m 0700 /var/lib/atlas-vm
	printf '%s\n' "$ATLAS_VM_CONFIGURATION" > /var/lib/atlas-vm/atlas-vm.toml
	chmod 0600 /var/lib/atlas-vm/atlas-vm.toml
fi


step "replicate the disk"
atlas-vm replicate --hosts "$CLUSTER_HOSTS" --quorum "$QUORUM" --metal-server "$METAL_SERVER"


if is_primary; then
	step "trust the disk hosts in the Atlas VM"
	keys=$(echo "$VM_TRUSTED_KEYS" | awk 'NF { print $0 " # atlas-vm cluster" }' | base64 -w0)
	atlas-vm ssh "grep -v ' # atlas-vm cluster\$' /root/.ssh/authorized_keys > /root/.ssh/authorized_keys.new; echo $keys | base64 -d >> /root/.ssh/authorized_keys.new && chmod 0600 /root/.ssh/authorized_keys.new && mv /root/.ssh/authorized_keys.new /root/.ssh/authorized_keys"
else
	step "install the standby VM files"
	atlas-vm create --standby --config /var/lib/atlas-vm/atlas-vm.toml
fi

echo "==> atlas-vm replica ready"
