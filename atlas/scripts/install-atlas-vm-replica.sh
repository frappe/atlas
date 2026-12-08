#!/usr/bin/env bash
# Hold one of the 3 copies of the Atlas VM disk. DRBD 9 replicates the disk and drbd-reactor runs the VM on the primary.

set -eu

: "${CLUSTER_HOSTS:?CLUSTER_HOSTS is required}"
: "${DISK_MIB:?DISK_MIB is required}"
: "${METAL_SERVER:?METAL_SERVER is required}"
: "${ATLAS_VM_SCRIPT:?ATLAS_VM_SCRIPT is required}"
: "${ATLAS_VM_CONFIGURATION:?ATLAS_VM_CONFIGURATION is required}"
: "${VM_TRUSTED_KEYS:?VM_TRUSTED_KEYS is required}"

volume=${STORAGE_POOL_NAME:-metal}/atlas-vm

if [ "$(id -u)" -ne 0 ]; then
	echo "install-atlas-vm-replica must run as root" >&2
	exit 1
fi

step() { echo "==> $*"; }


step "install drbd 9 and drbd-reactor"
if ! command -v drbd-reactor >/dev/null; then
	export DEBIAN_FRONTEND=noninteractive
	add-apt-repository -y ppa:linbit/linbit-drbd9-stack >/dev/null
	apt-get install -y -qq drbd-dkms drbd-utils drbd-reactor
fi
# Ubuntu loads its in-kernel DRBD 8.4 module first; 8.4 cannot talk to DRBD 9 peers.
if ! grep -q '^version: 9' /proc/drbd 2>/dev/null; then
	modprobe -r drbd_transport_tcp drbd 2>/dev/null || true
	modprobe drbd
	systemctl restart drbd-reactor
fi
systemctl disable --quiet drbd 2>/dev/null || true


step "create the disk volume"
if ! zfs list "$volume" >/dev/null 2>&1; then
	zfs create -V "${DISK_MIB}M" -o volblocksize=16K "$volume"
	udevadm settle
fi


step "write the DRBD resource"
{
	cat <<EOF
resource atlas {
  device minor 0;
  disk /dev/zvol/$volume;
  meta-disk internal;

  options {
    # A host that loses the majority fails its writes, so it cannot acknowledge a write that the others miss.
    quorum majority;
    on-no-quorum io-error;
    on-no-data-accessible io-error;
  }
  net {
    rr-conflict retry-connect;
    # A crashed peer stalls writes for ping-int plus ping-timeout.
    ping-int 3;
    ping-timeout 10;
    timeout 20;
  }
  disk {
    # The default resync controller asks for about 1 MiB/s, so a full sync of a new standby takes hours.
    c-plan-ahead 20;
    c-fill-target 10M;
    c-min-rate 10M;
    c-max-rate 1000M;
    resync-rate 100M;
  }

EOF
	echo "$CLUSTER_HOSTS" | awk 'NF == 3 { printf "  on %s { node-id %s; address %s:7789; }\n", $1, $3, $2 }'
	echo "  connection-mesh { hosts $(echo "$CLUSTER_HOSTS" | awk 'NF == 3 { printf "%s ", $1 }'); }"
	echo "}"
} > /etc/drbd.d/atlas.res.staged
drbdadm -c /etc/drbd.d/atlas.res.staged dump atlas >/dev/null
mv -f /etc/drbd.d/atlas.res.staged /etc/drbd.d/atlas.res


step "start DRBD"
# dump-md also fails on attached or unclean metadata, so only this message means there is none.
if drbdadm dump-md atlas 2>&1 | grep -q 'No valid meta data found'; then
	drbdadm create-md --force --max-peers 2 atlas
fi
drbdadm adjust atlas


step "install atlas-vm"
printf '%s\n' "$ATLAS_VM_SCRIPT" > /usr/local/bin/atlas-vm
chmod 0755 /usr/local/bin/atlas-vm
if ! drbdadm role atlas | grep -q Primary; then
	install -d -m 0700 /var/lib/atlas-vm
	printf '%s\n' "$ATLAS_VM_CONFIGURATION" > /var/lib/atlas-vm/atlas-vm.toml
	chmod 0600 /var/lib/atlas-vm/atlas-vm.toml
	atlas-vm create --standby --config /var/lib/atlas-vm/atlas-vm.toml
fi


step "run the VM on the DRBD primary"
cat > /etc/systemd/system/atlas-vm-dns.service <<EOF
[Unit]
Description=Point the Atlas DNS record at this host
After=atlas-pilot-vm.service
PartOf=atlas-pilot-vm.service

[Service]
Type=oneshot
RemainAfterExit=yes
ExecStart=/usr/local/bin/atlas-vm update-dns $METAL_SERVER
TimeoutStartSec=600

[Install]
WantedBy=atlas-pilot-vm.service
EOF
install -d /etc/drbd-reactor.d
cat > /etc/drbd-reactor.d/atlas.toml <<'EOF'
[[promoter]]
[promoter.resources.atlas]
start = ["atlas-pilot-vm.service"]
on-drbd-demote-failure = "reboot-immediate"
EOF
systemctl daemon-reload
systemctl enable --quiet atlas-vm-dns drbd-reactor
systemctl reload-or-restart drbd-reactor


if drbdadm role atlas | grep -q Primary; then
	step "trust the disk hosts in the Atlas VM"
	keys=$(echo "$VM_TRUSTED_KEYS" | awk 'NF { print $0 " # atlas-vm cluster" }' | base64 -w0)
	atlas-vm ssh "grep -v ' # atlas-vm cluster\$' /root/.ssh/authorized_keys > /root/.ssh/authorized_keys.new; echo $keys | base64 -d >> /root/.ssh/authorized_keys.new && chmod 0600 /root/.ssh/authorized_keys.new && mv /root/.ssh/authorized_keys.new /root/.ssh/authorized_keys"
fi

echo "==> atlas-vm replica ready"
