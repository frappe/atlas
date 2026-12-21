#!/usr/bin/env bash
# Build a Debian generic cloud image for Metal. It boots the Ubuntu kernel that image_functions.sh installs.
set -euo pipefail

output=""
kernel_output=""
guest_agent=""
architecture=""
version=""
script_directory=$(cd -- "$(dirname -- "${BASH_SOURCE[0]}")" && pwd)
source "$script_directory/image_functions.sh"

while [[ $# -gt 0 ]]; do
	case "$1" in
		--output) output=$2; shift 2 ;;
		--kernel-output) kernel_output=$2; shift 2 ;;
		--architecture) architecture=$2; shift 2 ;;
		--version) version=$2; shift 2 ;;
		--guest-agent) guest_agent=$2; shift 2 ;;
		*) echo "unknown argument: $1" >&2; exit 2 ;;
	esac
done

[[ -n $output && -n $kernel_output && -n $guest_agent && -n $architecture && -n $version ]] || { echo "--output, --kernel-output, --guest-agent, --architecture, and --version are required" >&2; exit 2; }
[[ $EUID -eq 0 ]] || { echo "run this builder with root permissions" >&2; exit 1; }

case "$architecture" in
	amd64) ;;
	*) echo "unsupported architecture: $architecture" >&2; exit 2 ;;
esac

# Debian 14 has no release yet, so it builds from the daily image of the testing suite.
case "$version" in
	13) images_url="https://cloud.debian.org/images/cloud/trixie"; image_prefix="debian-13-genericcloud-amd64" ;;
	14) images_url="https://cloud.debian.org/images/cloud/forky/daily"; image_prefix="debian-14-genericcloud-amd64-daily" ;;
	*) echo "unsupported version: $version" >&2; exit 2 ;;
esac
series=resolute
kernel_package=linux-image-generic

# Use the newest dated folder, so an image published during the build cannot mix files.
fetch_debian_rootfs() {
	local serial checksum
	serial=$(curl -fsSL "$images_url/" | grep -o 'href="[0-9]\{8\}-[0-9]*/"' | sed 's/^href="//; s/\/"$//' | sort -u | tail -n1)
	[[ -n $serial ]] || { echo "no dated image folder in $images_url" >&2; return 1; }
	checksum=$(curl -fsSL "$images_url/$serial/SHA512SUMS" | awk -v file="$image_prefix-$serial.tar.xz" '$2 == file { print $1 }')
	fetch "$images_url/$serial/$image_prefix-$serial.tar.xz" "$checksum" "$1" sha512sum
}

# A read-only loop mount and cp -a keep the setuid bits, owners and extended attributes of the image.
extract_debian_rootfs() {
	local archive_path="$work_path/disk.tar.xz"
	local disk_path="$work_path/disk.raw"
	local mount_directory="$work_path/mount"
	local start size
	fetch_debian_rootfs "$archive_path"
	step "extract root file system"
	tar -xJf "$archive_path" -C "$work_path" disk.raw
	read -r start size < <(partx -g -o START,SECTORS -n 1 "$disk_path")
	mkdir -p "$mount_directory" "$rootfs_directory"
	mount -o "loop,ro,offset=$((start * 512)),sizelimit=$((size * 512))" "$disk_path" "$mount_directory"
	cp -a "$mount_directory/." "$rootfs_directory/"
	umount "$mount_directory"
	rm "$disk_path"
}

# The image mounts its root and EFI partitions by PARTUUID. An Atlas VM has one disk with no partitions,
# so systemd waits for the EFI partition and stops the boot in emergency mode.
install_fstab() {
	cat > "$rootfs_directory/etc/fstab" <<'FSTAB'
/dev/vda / ext4 rw,discard,errors=remount-ro 0 1
FSTAB
}

for command in tar xz partx mount sha512sum; do
	command -v "$command" >/dev/null || { echo "missing command: $command" >&2; exit 1; }
done
prepare_build
extract_debian_rootfs
configure_rootfs
install_fstab
package_rootfs
