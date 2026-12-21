# Shared steps of the image recipes. A recipe sets these variables before it calls build_ubuntu_rootfs or configure_rootfs:
#   output, kernel_output  where to write the root file system and the kernel
#   script_directory       the folder that holds this file and guest/
#   guest_agent            the atlas-guest-agent binary
#   series                 the Ubuntu release of the kernel, and of the cloud image for build_ubuntu_rootfs
#   series_url, rootfs_name  the Ubuntu cloud image folder and file name without its extension, for build_ubuntu_rootfs
#   kernel_package         the Ubuntu metapackage that selects the boot kernel

archive_url="https://archive.ubuntu.com/ubuntu"

step() { echo "==> $*"; }

prepare_build() {
	local command
	for command in curl sha256sum unsquashfs mkfs.ext4 truncate zstd zcat ar depmod; do
		command -v "$command" >/dev/null || { echo "missing command: $command" >&2; exit 1; }
	done

	image_path=$(realpath -m "$output")
	kernel_path=$(realpath -m "$kernel_output")
	work_path=$(mktemp -d)
	rootfs_directory="$work_path/rootfs"
	trap 'rm -rf "$work_path"' EXIT

	mkdir -p "$(dirname "$image_path")"
	mkdir -p "$(dirname "$kernel_path")"
}

fetch() {
	local url=$1
	local checksum=$2
	local path=$3
	local checksum_command=${4:-sha256sum}
	[[ -n $checksum ]] || { echo "no checksum for $(basename "$path")" >&2; return 1; }
	step "download $url"
	curl -fL --progress-bar --output "$path" "$url"
	echo "$checksum  $path" | "$checksum_command" --check --status
	step "verified $(basename "$path")"
}

# Use the dated folder of the latest release, so a release published during the build cannot mix files.
fetch_ubuntu_rootfs() {
	local serial release_url checksum
	serial=$(curl -fsSL "$series_url/release/unpacked/build-info.txt" | sed -n 's/^serial=//p')
	release_url="$series_url/release-$serial"
	checksum=$(curl -fsSL "$release_url/SHA256SUMS" | awk -v file="*$rootfs_name.squashfs" '$2 == file { print $1 }')
	fetch "$release_url/$rootfs_name.squashfs" "$checksum" "$1"
}

package_field() {
	awk -v name="$1" -v field="$2:" '
		$1 == "Package:" { found = ($2 == name) }
		found && $1 == field { print $2 }' "$packages_path"
}

fetch_package() {
	local filename checksum
	filename=$(package_field "$1" Filename)
	checksum=$(package_field "$1" SHA256)
	fetch "$archive_url/$filename" "$checksum" "$2"
}

# Kernel image packages compress their data with zstd and modules packages do not. zstd -f passes plain data through.
extract_package() {
	local member
	member=$(ar t "$1" | grep '^data\.tar')
	mkdir -p "$2"
	ar p "$1" "$member" | zstd -dcf | tar -x --keep-directory-symlink -C "$2"
}

extract_vmlinux() {
	local image=$1 output=$2
	local zstd_magic offset
	zstd_magic=$(printf '\050\265\057\375')
	offset=$(grep -aboF -- "$zstd_magic" "$image" | head -n1 | cut -d: -f1)
	if [ -z "$offset" ]; then
		echo "no zstd stream in $image; the kernel compressor may have changed" >&2
		return 1
	fi

	# zstd writes the full kernel before it rejects the trailing bzImage data. Validate the ELF output below.
	tail -c "+$((offset + 1))" "$image" | zstd -cdq > "$output" 2>/dev/null || true
	if [ "$(head -c 4 "$output" | od -An -tx1 | tr -d ' \n')" != "7f454c46" ]; then
		echo "decompressed kernel is not an ELF vmlinux" >&2
		return 1
	fi
}

install_cloud_init_datasource() {
	install -d -m 0755 "$rootfs_directory/etc/cloud/cloud.cfg.d"
	cat > "$rootfs_directory/etc/cloud/cloud.cfg.d/99-atlas-datasource.cfg" <<'EOF'
datasource_list: [ Atlas ]
EOF

	install -m 0644 "$script_directory/guest/DataSourceAtlas.py" \
		"$rootfs_directory/usr/lib/python3/dist-packages/cloudinit/sources/DataSourceAtlas.py"
	python3 -m py_compile "$rootfs_directory/usr/lib/python3/dist-packages/cloudinit/sources/DataSourceAtlas.py"
}

install_guest_network() {
	install -d -m 0755 "$rootfs_directory/etc/cloud/cloud.cfg.d"
	cat > "$rootfs_directory/etc/cloud/cloud.cfg.d/99-atlas-network.cfg" <<'EOF'
network: {config: disabled}
EOF

	install -d -m 0755 "$rootfs_directory/etc/systemd/network"
	# Routes outside the mesh keep 1380. apply-metadata raises the link and the mesh route to meta-data/mesh-mtu.
	cat > "$rootfs_directory/etc/systemd/network/10-atlas.network" <<'EOF'
[Match]
Name=eth0

[Link]
MTUBytes=1380

[Network]
Address=172.16.0.2/24
DNS=1.1.1.1
DNS=1.0.0.1
DNS=2606:4700:4700::1111
DNS=2606:4700:4700::1001

[Route]
Gateway=172.16.0.1
MTUBytes=1380

[Route]
Destination=169.254.169.254/32
Scope=link

# The VM namespace routes decide which IPv6 destinations leave the host.
[Route]
Destination=::/0
Gateway=fe80::1
MTUBytes=1380
EOF
}

# DefaultDependencies=no lets the mesh address skip sysinit.target, which cloud-init holds for seconds.
# Never order this unit before cloud-init.service: systemd breaks the cycle by dropping cloud-init, so no SSH host keys.
install_metadata_service() {
	install -d -m 0755 "$rootfs_directory/etc/cloud/cloud.cfg.d"
	cat > "$rootfs_directory/etc/cloud/cloud.cfg.d/99-atlas-hostname.cfg" <<'EOF'
preserve_hostname: true
EOF

	install -D -m 0755 "$guest_agent" "$rootfs_directory/usr/local/lib/atlas/atlas-guest-agent"
	cat > "$rootfs_directory/etc/systemd/system/atlas-metadata.service" <<'EOF'
[Unit]
Description=Apply the per-VM Atlas metadata
DefaultDependencies=no
After=local-fs.target systemd-networkd.service
Wants=systemd-networkd.service
Conflicts=shutdown.target
Before=shutdown.target

[Service]
Type=exec
ExecStart=/usr/local/lib/atlas/atlas-guest-agent apply-metadata
Restart=always
RestartSec=1s

[Install]
WantedBy=multi-user.target
EOF

	install -d -m 0755 "$rootfs_directory/etc/systemd/system/multi-user.target.wants"
	ln -sf /etc/systemd/system/atlas-metadata.service \
		"$rootfs_directory/etc/systemd/system/multi-user.target.wants/atlas-metadata.service"
}

install_serial_console() {
	install -d -m 0755 "$rootfs_directory/etc/systemd/system/getty.target.wants"
	ln -sf /lib/systemd/system/serial-getty@.service \
		"$rootfs_directory/etc/systemd/system/getty.target.wants/serial-getty@ttyS0.service"
}

install_ssh_metadata() {
	install -d -m 0755 "$rootfs_directory/etc/ssh/sshd_config.d"
	cat > "$rootfs_directory/etc/ssh/sshd_config.d/90-atlas-mmds.conf" <<'EOF'
AuthorizedKeysCommand /usr/local/lib/atlas/atlas-guest-agent authorized-keys
AuthorizedKeysCommandUser nobody
EOF
}

# The cloud image keeps OpenSSH and kernel defaults that CIS Ubuntu 5.1 and 3.3 tighten. sshd uses the first value
# it reads, and 10- sorts before the cloud image's 60-cloudimg-settings.conf.
# eth0 exists before systemd-sysctl runs, so the redirect keys use * to reach it as well as all and default.
install_hardening() {
	install -d -m 0755 "$rootfs_directory/etc/ssh/sshd_config.d"
	cat > "$rootfs_directory/etc/ssh/sshd_config.d/10-atlas-hardening.conf" <<'EOF'
MaxAuthTries 4
LoginGraceTime 60
ClientAliveInterval 300
ClientAliveCountMax 3
X11Forwarding no
EOF

	install -d -m 0755 "$rootfs_directory/etc/sysctl.d"
	cat > "$rootfs_directory/etc/sysctl.d/60-atlas-hardening.conf" <<'EOF'
net.ipv4.conf.*.accept_redirects = 0
net.ipv4.conf.*.secure_redirects = 0
net.ipv4.conf.*.send_redirects = 0
net.ipv6.conf.*.accept_redirects = 0
net.ipv4.conf.all.accept_source_route = 0
net.ipv4.conf.default.accept_source_route = 0
net.ipv6.conf.all.accept_source_route = -1
net.ipv6.conf.default.accept_source_route = -1
net.ipv4.conf.all.log_martians = 1
net.ipv4.conf.default.log_martians = 1
net.ipv4.icmp_ignore_bogus_error_responses = 1
net.ipv4.icmp_echo_ignore_broadcasts = 1
net.ipv4.tcp_syncookies = 1
EOF
}

# metald asks the guest agent over vsock. systemd starts one agent process for each
# connection, so nothing runs between requests. The ports match metal/internal/guestagent.
install_guest_agent_sockets() {
	local system_directory="$rootfs_directory/etc/systemd/system"
	install -d -m 0755 "$system_directory/sockets.target.wants"
	local job port command
	while read -r job port command; do
		cat > "$system_directory/atlas-guest-agent-$job.socket" <<EOF
[Socket]
ListenStream=vsock::$port
Accept=yes

[Install]
WantedBy=sockets.target
EOF
		cat > "$system_directory/atlas-guest-agent-$job@.service" <<EOF
[Unit]
CollectMode=inactive-or-failed

[Service]
ExecStart=/usr/local/lib/atlas/atlas-guest-agent $command
StandardInput=socket
StandardOutput=socket
StandardError=journal
EOF
		ln -sf "/etc/systemd/system/atlas-guest-agent-$job.socket" "$system_directory/sockets.target.wants/"
	done <<'JOBS'
usage 100000 report-usage
freeze 100001 freeze-filesystems
grow 100002 grow-root-filesystem
reboot 100003 reboot
JOBS
}

# Every image boots this Ubuntu kernel. Firecracker boots without an initrd, and the Debian kernels build the
# virtio disk and network drivers as modules, so a Debian kernel cannot find the root disk.
install_kernel() {
	packages_path="$work_path/Packages"
	curl -fsSL "$archive_url/dists/$series-updates/main/binary-amd64/Packages.gz" | zcat > "$packages_path"
	# The kernel metapackage depends first on the versioned image, such as linux-image-7.0.0-38-generic.
	kernel_version=$(package_field "$kernel_package" Depends | sed -E 's/^linux-image-//; s/,$//')

	fetch_package "linux-image-$kernel_version" "$work_path/kernel.deb"
	extract_package "$work_path/kernel.deb" "$work_path/kernel"
	step "extract uncompressed vmlinux"
	extract_vmlinux "$work_path/kernel/boot/vmlinuz-$kernel_version" "$kernel_path.part" || {
		echo "could not extract an ELF vmlinux from the Ubuntu kernel" >&2
		exit 1
	}
	mv "$kernel_path.part" "$kernel_path"
	echo "$kernel_version" > "$kernel_path.release"
	step "extracted $(basename "$kernel_path")"

	# Docker and BPF need modules that match the kernel, whatever the root file system ships.
	fetch_package "linux-modules-$kernel_version" "$work_path/modules.deb"
	extract_package "$work_path/modules.deb" "$rootfs_directory"
	depmod -b "$rootfs_directory" "$kernel_version"
}

# Change Kernel boots a kernel whose modules are not on the disk. vsock is a module too, so after the install
# udev loads the drivers of devices that booted without one, and the guest agent sockets bind again.
install_kernel_modules_service() {
	cat > "$rootfs_directory/etc/systemd/system/atlas-kernel-modules.service" <<'EOF'
[Unit]
Description=Install the modules of the running kernel
ConditionPathExists=!/lib/modules/%v/modules.dep
Wants=network-online.target
After=network-online.target
Before=docker.service containerd.service

[Service]
Type=oneshot
TimeoutStartSec=10min
Environment=DEBIAN_FRONTEND=noninteractive
ExecStart=/usr/bin/apt-get -o DPkg::Lock::Timeout=300 update
ExecStart=/usr/bin/apt-get -o DPkg::Lock::Timeout=300 install -y --no-install-recommends linux-modules-%v
ExecStart=/usr/bin/udevadm trigger --action=add
ExecStart=/usr/bin/udevadm settle
ExecStart=/usr/bin/systemctl restart systemd-modules-load.service atlas-guest-agent-*.socket

[Install]
WantedBy=multi-user.target
EOF

	install -d -m 0755 "$rootfs_directory/etc/systemd/system/multi-user.target.wants"
	ln -sf /etc/systemd/system/atlas-kernel-modules.service \
		"$rootfs_directory/etc/systemd/system/multi-user.target.wants/atlas-kernel-modules.service"
}

build_ubuntu_rootfs() {
	local rootfs_path="$work_path/rootfs.squashfs"
	fetch_ubuntu_rootfs "$rootfs_path"
	step "extract root file system"
	unsquashfs -q -d "$rootfs_directory" "$rootfs_path"

	configure_rootfs
	install_kernel_modules_service
}

# Every Atlas image runs these steps on its root file system, so all of them boot and connect the same way.
configure_rootfs() {
	install_kernel
	install_cloud_init_datasource
	install_guest_network
	install_metadata_service
	install_serial_console
	install_ssh_metadata
	install_hardening
	install_guest_agent_sockets
}

package_rootfs() {
	step "create ext4 image"
	truncate -s 4G "$image_path.part"

	# Remount read-only at the first file system error, so a damaged disk stops taking writes.
	mkfs.ext4 -q -F -e remount-ro -d "$rootfs_directory" "$image_path.part"
	mv "$image_path.part" "$image_path"

	step "compress ext4 image"
	zstd -q -T0 -3 -f -o "$image_path.zst" "$image_path"

	echo "Built $image_path and $image_path.zst"
	echo "Built $kernel_path"
}
