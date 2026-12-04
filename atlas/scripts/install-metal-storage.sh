#!/usr/bin/env bash
# Create the Metal storage pool and datasets. Run this before anything writes under /var/lib/metal.

set -eu

: "${STORAGE_POOL_DEVICE:?STORAGE_POOL_DEVICE is required}"

storage_pool_name=${STORAGE_POOL_NAME:-metal}
base_dir=/var/lib/metal

if [ "$(id -u)" -ne 0 ]; then
	echo "install-metal-storage must run as root" >&2
	exit 1
fi

step() { echo "==> $*"; }
skip() { echo "    $* is already installed"; }


step "install zfs"
if command -v zpool >/dev/null; then
	skip "zfs"
else
	export DEBIAN_FRONTEND=noninteractive
	apt update -qq
	apt install -y -qq zfsutils-linux
fi


# is_empty_storage_pool_device checks the device immediately before ZFS can overwrite it.
is_empty_storage_pool_device() {
	if [ -f "$STORAGE_POOL_DEVICE" ]; then
		! blkid --probe "$STORAGE_POOL_DEVICE" >/dev/null 2>&1
		return
	fi

	[ -b "$STORAGE_POOL_DEVICE" ] || return 1
	# Scaleway gives a software RAID array, such as /dev/md2. A Generic host can give a partition.
	case "$(lsblk --raw --noheadings --output TYPE "$STORAGE_POOL_DEVICE")" in
	disk | part | raid*) ;;
	*) return 1 ;;
	esac
	[ "$(lsblk --raw --noheadings --output NAME "$STORAGE_POOL_DEVICE" | wc -l)" -eq 1 ] || return 1
	[ -z "$(lsblk --raw --noheadings --output FSTYPE,MOUNTPOINT "$STORAGE_POOL_DEVICE" | tr -d '[:space:]')" ] || return 1
	[ "$(lsblk --raw --noheadings --output RO "$STORAGE_POOL_DEVICE")" = 0 ] || return 1
	[ "$(lsblk --raw --noheadings --output RM "$STORAGE_POOL_DEVICE")" = 0 ] || return 1
	# Probe the device directly: lsblk can report the parent's partition table on a partition.
	[ -z "$(blkid --probe --output value --match-tag TYPE --match-tag PTTYPE "$STORAGE_POOL_DEVICE" 2>/dev/null)" ]
}


step "zfs pool ($storage_pool_name)"
if zpool list "$storage_pool_name" >/dev/null 2>&1; then
	skip "pool $storage_pool_name"
else
	if ! is_empty_storage_pool_device; then
		echo "$STORAGE_POOL_DEVICE is not an empty storage pool device" >&2
		exit 1
	fi
	echo "    device: $STORAGE_POOL_DEVICE"
	zpool create -m none "$storage_pool_name" "$STORAGE_POOL_DEVICE"
fi

step "zfs tuning"
# Deeper vdev queues keep the NVMe drives busy. The guests and the host page
# cache already cache VM data, so the ARC needs room mostly for metadata.
zfs_parameters="zfs_vdev_sync_read_max_active=64 zfs_vdev_sync_write_max_active=64 zfs_vdev_async_read_max_active=32 zfs_vdev_async_write_max_active=128 zfs_arc_max=17179869184 zfs_arc_min=4294967296"
echo "options zfs $zfs_parameters" > /etc/modprobe.d/zfs-metal.conf
for parameter in $zfs_parameters; do
	echo "${parameter#*=}" > "/sys/module/zfs/parameters/${parameter%%=*}"
done
if [ "$(zpool get -H -o value autotrim "$storage_pool_name")" != on ]; then
	zpool set autotrim=on "$storage_pool_name"
	# Autotrim covers only the space that is freed from now on.
	zpool trim "$storage_pool_name" || echo "    $STORAGE_POOL_DEVICE does not support trim"
fi

zfs list "$storage_pool_name/images" >/dev/null 2>&1 || zfs create -o mountpoint=none "$storage_pool_name/images"
zfs list "$storage_pool_name/vms" >/dev/null 2>&1 || zfs create -o mountpoint=none "$storage_pool_name/vms"
# A guest flush runs a ZIL commit on the VM zvol, which blocks the whole VM.
# With the default logbias=latency and no log device, ZFS copies every pending
# write into the ZIL first, and a burst of small writes froze guests for 20 s.
zfs set logbias=throughput "$storage_pool_name/vms"
zfs list "$storage_pool_name/staging" >/dev/null 2>&1 || zfs create -o mountpoint=none "$storage_pool_name/staging"
zfs list "$storage_pool_name/warm" >/dev/null 2>&1 || zfs create -o mountpoint=none "$storage_pool_name/warm"

# The root disk is small, so host state lives on the pool. An existing host
# moves its files to this dataset by hand before setup runs again.
if ! zfs list "$storage_pool_name/state" >/dev/null 2>&1; then
	if [ -n "$(ls -A "$base_dir" 2>/dev/null)" ]; then
		echo "$base_dir has files. Move them to $storage_pool_name/state, then run setup again" >&2
		exit 1
	fi
	zfs create -o mountpoint="$base_dir" "$storage_pool_name/state"
fi
# Keep room for Metal records when VM data fills the pool.
zfs set reservation=1G "$storage_pool_name/state"
if [ "$(zfs get -H -o value mounted "$storage_pool_name/state")" != yes ]; then
	zfs mount "$storage_pool_name/state"
fi
if [ "$(findmnt -n -o SOURCE --target "$base_dir")" != "$storage_pool_name/state" ]; then
	echo "$base_dir is not the mount point of $storage_pool_name/state" >&2
	exit 1
fi
