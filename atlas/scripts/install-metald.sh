#!/usr/bin/env bash
# Install metald and its host dependencies. You can run this script again after a failure.

set -eu

: "${METALD_DOWNLOAD_URL:?METALD_DOWNLOAD_URL is required}"
: "${METALD_SHA256:?METALD_SHA256 is required}"
: "${MESH_UPLINK_INTERFACE:?MESH_UPLINK_INTERFACE is required}"
: "${PRIVATE_NETWORK_CIDR:?PRIVATE_NETWORK_CIDR is required}"
: "${WG_MESH_DOWNLOAD_URL:?WG_MESH_DOWNLOAD_URL is required}"
: "${WG_MESH_SHA256:?WG_MESH_SHA256 is required}"
: "${COORDINATION_LISTEN_ADDRESS:?COORDINATION_LISTEN_ADDRESS is required}"
: "${ATLAS_COMMON_NAME:?ATLAS_COMMON_NAME is required}"
: "${ATLAS_MESH_ADDRESS:?ATLAS_MESH_ADDRESS is required}"

storage_pool_name=${STORAGE_POOL_NAME:-metal}
firecracker_version=${FIRECRACKER_VERSION:-v1.18.0-hotfix.1}
listen_address=${LISTEN_ADDRESS:?LISTEN_ADDRESS is required}
wireguard_interface=${WIREGUARD_INTERFACE:-wg0}
mesh_binary_path=${MESH_BINARY_PATH:-/usr/local/bin/atlas-wg-mesh}

base_dir=/var/lib/metal
machines_dir=$base_dir/machines
images_dir=$base_dir/images
sockets_dir=/run/metal
config_file=$base_dir/metald.toml
# An Atlas build from before the setting does not send it.
case "${CPU_TEMPLATE_DISABLED:-false}" in
true) cpu_template_line="cpu_template_disabled = true" ;;
false) cpu_template_line="" ;;
*)
	echo "CPU_TEMPLATE_DISABLED must be true or false" >&2
	exit 1
	;;
esac
# An Atlas build from before the setting does not send it.
case "${CPU_PINNING_ENABLED:-false}" in
true) cpu_pinning_line="cpu_pinning_enabled = true" ;;
false) cpu_pinning_line="" ;;
*)
	echo "CPU_PINNING_ENABLED must be true or false" >&2
	exit 1
	;;
esac
# An Atlas build from before the setting does not send it, so metald keeps its default.
case "${VM_MESH_MTU:-}" in
"") vm_mtu_line="" ;;
*[!0-9]*)
	echo "VM_MESH_MTU must be a number" >&2
	exit 1
	;;
*) vm_mtu_line="vm_mtu = $VM_MESH_MTU" ;;
esac

if [ "$(id -u)" -ne 0 ]; then
	echo "install-metald must run as root" >&2
	exit 1
fi

# One metald install or upgrade at a time on a host, whichever path starts it.
exec 9>/run/lock/metald-install.lock
if ! flock -n 9; then
	echo "another metald install or upgrade runs on this host" >&2
	exit 1
fi

step() { echo "==> $*"; }
skip() { echo "    $* is already installed"; }

# reported_version returns a tool version or "unknown".
reported_version() {
	local tool_version
	tool_version=$("$1" version 2>/dev/null | head -1) || tool_version=""
	[ -n "$tool_version" ] || tool_version=unknown
	echo "$tool_version"
}

# uplink_nic_firmware prints "driver firmware" for the uplink and each device below it.
uplink_nic_firmware() {
	local uplink_path=/sys/class/net/$1 device

	for device in "$uplink_path" "$uplink_path"/lower_* "$uplink_path"/lower_*/lower_*; do
		[ -e "$device" ] || continue
		ethtool -i "$(basename "$(readlink -f "$device")")" | awk '/^driver:/ { driver = $2 } /^firmware-version:/ { print driver, $2 }'
	done
}

# set_config_line replaces the line of a key in a config section. An empty line removes it.
set_config_line() {
	local section=$1 key=$2 line=$3

	sed -i "/^$key[[:space:]]*=/d" "$config_file"
	if [ -z "$line" ]; then
		return
	fi
	if grep -q "^\\[$section\\]" "$config_file"; then
		sed -i "/^\\[$section\\]/a $line" "$config_file"
	else
		printf '\n[%s]\n%s\n' "$section" "$line" >>"$config_file"
	fi
}

# service_is_stable checks that the metal service stays active.
service_is_stable() {
	local checks_remaining=5

	while [ "$checks_remaining" -gt 0 ]; do
		systemctl is-active --quiet metal.service || return 1
		checks_remaining=$((checks_remaining - 1))
		[ "$checks_remaining" -eq 0 ] || sleep 1
	done

	return 0
}


step "install required packages"
if ! command -v zpool >/dev/null || ! command -v curl >/dev/null || ! command -v iptables >/dev/null || ! command -v openssl >/dev/null || ! command -v nc >/dev/null || ! command -v ethtool >/dev/null; then
	export DEBIAN_FRONTEND=noninteractive
	apt update -qq
	apt install -y -qq curl ethtool iptables netcat-openbsd openssl tar zfsutils-linux
else
	skip "packages"
fi

step "time sync"
# chrony pulls in networkd-dispatcher, which logs an error for each VM link that goes away. timesyncd replaces chrony.
if ! dpkg-query -W -f='${Status}' systemd-timesyncd 2>/dev/null | grep -q "ok installed"; then
	export DEBIAN_FRONTEND=noninteractive
	apt update -qq
	apt install -y -qq systemd-timesyncd
fi
if dpkg-query -W -f='${Status}' networkd-dispatcher 2>/dev/null | grep -q "ok installed"; then
	DEBIAN_FRONTEND=noninteractive apt remove -y -qq networkd-dispatcher
fi
systemctl enable --now systemd-timesyncd.service


step "install firecracker and jailer"
if [ -x /usr/bin/firecracker ] && [ -x /usr/bin/jailer ]; then
	skip "firecracker $(/usr/bin/firecracker --version | head -1)"
else
	architecture=$(uname -m)
	releases=https://api.github.com/repos/frappe/firecracker/releases
	if [ "$firecracker_version" = "latest" ]; then
		firecracker_version=$(curl -fsSL "$releases/latest" |
			sed -n 's/.*"tag_name": *"\([^"]*\)".*/\1/p' | head -1)
		[ -n "$firecracker_version" ] || {
			echo "could not resolve the latest firecracker release" >&2
			exit 1
		}
	fi
	echo "    installing firecracker $firecracker_version"

	download_directory=$(mktemp -d)
	trap 'rm -rf "$download_directory"' EXIT
	archive=firecracker-$firecracker_version-$architecture.tgz
	curl -fsSL -o "$download_directory/$archive" \
		"${FIRECRACKER_DOWNLOAD_URL:-https://github.com/frappe/firecracker/releases/download/$firecracker_version/$archive}"
	# Atlas sends the hash of the release that Atlas Settings pins.
	if [ -n "${FIRECRACKER_SHA256:-}" ]; then
		archive_hash=$(sha256sum "$download_directory/$archive" | cut -d' ' -f1)
		if [ "$archive_hash" != "$FIRECRACKER_SHA256" ]; then
			echo "the firecracker release has hash $archive_hash, expected $FIRECRACKER_SHA256" >&2
			exit 1
		fi
	fi
	tar -xzf "$download_directory/$archive" -C "$download_directory"

	binary_directory=$download_directory/release-$firecracker_version-$architecture
	install -m 755 "$binary_directory/firecracker-$firecracker_version-$architecture" /usr/bin/firecracker
	install -m 755 "$binary_directory/jailer-$firecracker_version-$architecture" /usr/bin/jailer
	rm -rf "$download_directory"
	trap - EXIT
fi


# install_binary replaces the installed binary and keeps the previous copy.
install_binary() {
	local destination=$1
	local source_url=$2
	local expected_hash=$3
	local download

	download=$(mktemp "$destination.staged.XXXXXX")
	trap "rm -f '$download'" EXIT
	curl -fsSL -o "$download" "$source_url"

	# The version command below runs this file, so check it before that.
	download_hash=$(sha256sum "$download" | cut -d' ' -f1)
	if [ "$download_hash" != "$expected_hash" ]; then
		echo "the file at $source_url has hash $download_hash, expected $expected_hash" >&2
		exit 1
	fi
	chmod 0755 "$download"

	if [ -x "$destination" ]; then
		echo "    replacing $(reported_version "$destination") with $(reported_version "$download")"
		cp -a "$destination" "$destination.previous"
	fi

	mv -f "$download" "$destination"
	trap - EXIT
}


step "install metald"
install_binary /usr/bin/metald "$METALD_DOWNLOAD_URL" "$METALD_SHA256"


step "install atlas-wg-mesh"
install -d -m 0755 "$(dirname "$mesh_binary_path")"
install_binary "$mesh_binary_path" "$WG_MESH_DOWNLOAD_URL" "$WG_MESH_SHA256"


step "create directories for metald"
mkdir -p "$machines_dir" "$images_dir"


# mesh_sections appends the WireGuard and Atlas WG Mesh settings. Atlas owns the
# uplink name, because only Atlas knows which interface carries Atlas NDP.
mesh_sections() {
	cat >> "$config_file" <<EOF

[wireguard]
interface = "$wireguard_interface"

[wg_mesh]
binary_path = "$mesh_binary_path"
uplink = "$MESH_UPLINK_INTERFACE"
controller_address = "$ATLAS_MESH_ADDRESS"
EOF
}

# tls_sections appends the required TLS file paths.
tls_sections() {
	cat >> "$config_file" <<EOF

[tls]
ca_file = "$base_dir/tls/ca.crt"
certificate_file = "$base_dir/tls/node.crt"
private_key_file = "$base_dir/tls/node.key"
atlas_common_name = "$ATLAS_COMMON_NAME"
EOF
}

step "config ($config_file)"
# configure-metald-telemetry.sh edits the same file under this lock.
exec 8>"$config_file.lock"
flock 8
# Keep the matching config for rollback.
previous_config=$config_file.previous
if [ -f "$config_file" ]; then
	cp -a "$config_file" "$previous_config"
	sed -i "s|^listen[[:space:]]*=.*|listen   = \"$listen_address\"|" "$config_file"
	if grep -q '^coordination_listen[[:space:]]*=' "$config_file"; then
		sed -i "s|^coordination_listen[[:space:]]*=.*|coordination_listen = \"$COORDINATION_LISTEN_ADDRESS\"|" "$config_file"
	else
		sed -i "/^listen[[:space:]]*=/a coordination_listen = \"$COORDINATION_LISTEN_ADDRESS\"" "$config_file"
	fi
	if grep -q '^atlas_common_name[[:space:]]*=' "$config_file"; then
		sed -i "s|^atlas_common_name[[:space:]]*=.*|atlas_common_name = \"$ATLAS_COMMON_NAME\"|" "$config_file"
	elif grep -q '^\[tls\]' "$config_file"; then
		sed -i "/^\[tls\]/a atlas_common_name = \"$ATLAS_COMMON_NAME\"" "$config_file"
	fi
	sed -i "/^auth_token_hash[[:space:]]*=/d" "$config_file"
	if grep -q '^\[wg_mesh\]' "$config_file"; then
		sed -i "s|^uplink = .*|uplink = \"$MESH_UPLINK_INTERFACE\"|" "$config_file"
		if grep -q '^controller_address[[:space:]]*=' "$config_file"; then
			sed -i "s|^controller_address[[:space:]]*=.*|controller_address = \"$ATLAS_MESH_ADDRESS\"|" "$config_file"
		else
			sed -i "/^uplink = /a controller_address = \"$ATLAS_MESH_ADDRESS\"" "$config_file"
		fi
		sed -i "s|^binary_path = \"/usr/local/bin/atlas-wg-mesh\"|binary_path = \"$mesh_binary_path\"|" "$config_file"
	else
		mesh_sections
	fi
	if ! grep -q '^\[tls\]' "$config_file"; then
		tls_sections
	fi
else
	cat > "$config_file" <<EOF
[metald]
base_dir = "$base_dir"
listen   = "$listen_address"
coordination_listen = "$COORDINATION_LISTEN_ADDRESS"

[firecracker]
binary_path = "/usr/bin/firecracker"
sockets_dir = "$sockets_dir"

[jailer]
binary_path = "/usr/bin/jailer"

[zfs]
pool = "$storage_pool_name"
EOF
	mesh_sections
	tls_sections
	chmod 600 "$config_file"
fi
# Atlas owns these lines: metald boots every VM without a CPU template while it is present.
set_config_line firecracker cpu_template_disabled "$cpu_template_line"
set_config_line firecracker cpu_pinning_enabled "$cpu_pinning_line"
set_config_line wg_mesh vm_mtu "$vm_mtu_line"
# The ZFS ARC maximum, the host system, and the Atlas VM on the host that runs it.
reserved_memory_mib=18432
reserved_cpu_millicores=2000
atlas_vm_configuration=/var/lib/atlas-vm/atlas/firecracker.json
if [ -f "$atlas_vm_configuration" ]; then
	read -r atlas_vm_memory_mib atlas_vm_vcpu_count < <(python3 -c 'import json, sys; machine = json.load(open(sys.argv[1]))["machine-config"]; print(machine["mem_size_mib"], machine["vcpu_count"])' "$atlas_vm_configuration")
	reserved_memory_mib=$((reserved_memory_mib + atlas_vm_memory_mib))
	reserved_cpu_millicores=$((reserved_cpu_millicores + atlas_vm_vcpu_count * 1000))
fi
set_config_line capacity reserved_memory_mib "reserved_memory_mib = $reserved_memory_mib"
set_config_line capacity reserved_cpu_millicores "reserved_cpu_millicores = $reserved_cpu_millicores"
set_config_line capacity reserved_storage_percent "reserved_storage_percent = 10"


step "NIC workarounds"
# Add a case for each NIC driver or firmware with a known fault.
blacklisted_modules=()
while read -r driver firmware; do
	case "$driver $firmware" in
	# Firmware before 230 stops receiving in all-multicast mode.
	# bnxt_re stalls udev at boot, so the storage pool does not import.
	"bnxt_en "*)
		if [ "${firmware%%.*}" -lt 230 ]; then
			echo "bnxt_en firmware $firmware stops receiving in all-multicast mode. Update the NIC firmware to 230 or later." >&2
			exit 1
		fi
		blacklisted_modules+=(bnxt_re)
		;;
	esac
done < <(uplink_nic_firmware "$MESH_UPLINK_INTERFACE")

initramfs_changed=""
for module in "${blacklisted_modules[@]}"; do
	[ ! -f "/etc/modprobe.d/blacklist-$module.conf" ] || continue
	echo "blacklist $module" > "/etc/modprobe.d/blacklist-$module.conf"
	initramfs_changed=1
done
[ -z "$initramfs_changed" ] || update-initramfs -u


step "network setup"
install -d -m 0755 /usr/local/lib/metal
cat > /usr/local/lib/metal/network-setup <<EOF
#!/bin/sh
set -eu

uplink=\$(ip -4 route show default | awk 'NR == 1 { print \$5 }')
[ -n "\$uplink" ] || {
	echo "metald network setup requires an IPv4 default route" >&2
	exit 1
}

iptables -C FORWARD -i vh+ -d "$PRIVATE_NETWORK_CIDR" -j DROP 2>/dev/null ||
	iptables -A FORWARD -i vh+ -d "$PRIVATE_NETWORK_CIDR" -j DROP

iptables -t nat -C POSTROUTING -s 10.0.0.0/8 -o "\$uplink" -j MASQUERADE 2>/dev/null ||
	iptables -t nat -A POSTROUTING -s 10.0.0.0/8 -o "\$uplink" -j MASQUERADE

ip link set "$MESH_UPLINK_INTERFACE" allmulticast on
EOF
chmod 0755 /usr/local/lib/metal/network-setup


step "systemd units"
cat > /etc/systemd/system/metal.service <<EOF
[Unit]
Description=metal daemon
Wants=network-online.target wg-quick@$wireguard_interface.service
After=network-online.target wg-quick@$wireguard_interface.service
RequiresMountsFor=$base_dir
StartLimitIntervalSec=0

[Service]
ExecStartPre=/usr/local/lib/metal/network-setup
ExecStart=/usr/bin/metald serve --config $config_file
Restart=always
RestartSec=5
WatchdogSec=60
# Signal only metald on stop, so it cancels its host commands before they die.
KillMode=mixed
# Keep PTY masters across a metald restart or stop.
NotifyAccess=main
FileDescriptorStoreMax=4096
FileDescriptorStorePreserve=yes

[Install]
WantedBy=multi-user.target
EOF

cat > /etc/systemd/system/metal-vm@.service <<EOF
[Unit]
Description=metal microVM %i
After=network.target
RequiresMountsFor=$base_dir

[Service]
Type=exec
EnvironmentFile=$machines_dir/%i/jailer.env
ExecStart=/usr/bin/jailer \$JAILER_ARGS
StandardInput=tty-force
StandardOutput=tty
StandardError=journal
TTYPath=/run/metal/consoles/%i
TTYReset=yes
TTYVHangup=yes
Restart=no
IOAccounting=yes
EOF

# A firewall reload or flush removes the host rules, so a timer adds them again.
cat > /etc/systemd/system/metal-network-setup.service <<EOF
[Unit]
Description=metal host network rules

[Service]
Type=oneshot
ExecStart=/usr/local/lib/metal/network-setup
EOF

cat > /etc/systemd/system/metal-network-setup.timer <<EOF
[Unit]
Description=Restore metal host network rules

[Timer]
OnActiveSec=30
OnUnitActiveSec=30

[Install]
WantedBy=timers.target
EOF

step "set kernel parameters"
# A forwarding host ignores router advertisements unless accept_ra is 2, and a
# gateway VM needs its host to hold the IPv6 default route.
# A new CPU pin does not move memory. NUMA balancing moves the pages of a VM to
# the node of its new CPUs. On a host with one node it scans and moves nothing.
public_interface=$(ip -4 route show default | awk 'NR == 1 { print $5 }')
numa_nodes=(/sys/devices/system/node/node[0-9]*)
{
	printf 'net.ipv4.ip_forward = 1\n'
	if [ "${#numa_nodes[@]}" -gt 1 ]; then
		printf 'kernel.numa_balancing = 1\n'
	fi
	if [ -n "$public_interface" ]; then
		printf 'net.ipv6.conf.%s.accept_ra = 2\n' "$public_interface"
	fi
} > /etc/sysctl.d/99-metald.conf
sysctl -q -p /etc/sysctl.d/99-metald.conf
/usr/local/lib/metal/network-setup


step "enable and start metal service"
systemctl daemon-reload
systemctl enable --now metal-network-setup.timer
systemctl enable metal.service
# Restart preserves console descriptors and running VMs.
if ! systemctl restart metal.service || ! service_is_stable; then
	echo "==> metal.service did not stay up; restoring the previous binary and config"
	if [ -f "$previous_config" ]; then
		mv -f "$previous_config" "$config_file"
	fi
	if [ -x /usr/bin/metald.previous ]; then
		mv -f /usr/bin/metald.previous /usr/bin/metald
	fi
	if [ -x "$mesh_binary_path.previous" ]; then
		mv -f "$mesh_binary_path.previous" "$mesh_binary_path"
	fi
	systemctl restart metal.service || true
	journalctl -u metal.service -n 20 --no-pager -o cat >&2 || true
	echo "metal.service did not start with the installed build" >&2
	exit 1
fi

step "running metald $(reported_version /usr/bin/metald)"
