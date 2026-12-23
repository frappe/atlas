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


# create_encrypted_data_datasets makes each data dataset an encryption root with
# one random key. The pool root keeps two copies of the key: the KMS envelope that
# only Atlas can decrypt, and on a TPM host a copy that metald unseals at boot.
create_encrypted_data_datasets() {
	local pool_guid envelope credential

	# The key of an earlier run is lost, so its datasets cannot share the new key.
	if zfs list -H -o name -r "$storage_pool_name" | grep -qxE "$storage_pool_name/(images|staging|warm|data)"; then
		echo "A data dataset exists without $storage_pool_name/vms. Destroy the empty data datasets, then run setup again" >&2
		exit 1
	fi
	: "${DISK_ENCRYPTION_KMS_KEY_ARN:?DISK_ENCRYPTION_KMS_KEY_ARN is required}"
	: "${DISK_ENCRYPTION_KMS_PUBLIC_KEY:?DISK_ENCRYPTION_KMS_PUBLIC_KEY is required}"
	: "${DISK_ENCRYPTION_HOST:?DISK_ENCRYPTION_HOST is required}"

	# /run is in memory, so the key never reaches a disk.
	key_file=$(umask 077 && mktemp -p /run metal-key.XXXXXX)
	public_key_file=$(mktemp -p /run metal-kms.XXXXXX)
	trap 'rm -f "$key_file" "$public_key_file"' EXIT
	head -c 32 /dev/urandom > "$key_file"
	printf '%s' "$DISK_ENCRYPTION_KMS_PUBLIC_KEY" | base64 -d > "$public_key_file"

	# Store the copies first. A failed run leaves no data that uses an unsaved key.
	pool_guid=$(zpool get -H -p -o value guid "$storage_pool_name")
	# Atlas sends the key only to the server named in the envelope.
	envelope=$(printf '{"version":1,"host":"%s","pool_guid":"%s","key":"%s"}' "$DISK_ENCRYPTION_HOST" "$pool_guid" "$(base64 -w0 < "$key_file")" |
		openssl pkeyutl -encrypt -pubin -keyform DER -inkey "$public_key_file" \
			-pkeyopt rsa_padding_mode:oaep -pkeyopt rsa_oaep_md:sha256 -pkeyopt rsa_mgf1_md:sha256 |
		base64 -w0)
	if [ -z "$envelope" ]; then
		echo "Could not encrypt the key with the KMS public key" >&2
		exit 1
	fi
	zfs set "org.frappe.metal:kms-ciphertext=$envelope" "org.frappe.metal:kms-key-arn=$DISK_ENCRYPTION_KMS_KEY_ARN" "$storage_pool_name"
	if systemd-creds has-tpm2 --quiet; then
		credential=$(systemd-creds encrypt --with-key=tpm2 --tpm2-pcrs= --name= "$key_file" -)
		zfs set "org.frappe.metal:tpm-credential=$(printf '%s' "$credential" | tr -d '\n')" "$storage_pool_name"
	else
		echo "    the host has no TPM, so Atlas sends the key after each boot"
	fi

	local encryption="-o encryption=aes-256-gcm -o keyformat=raw -o keylocation=prompt"
	# metal/data holds the VM records, kernels and image files. They stay on one
	# file system, because metald hard-links kernels and warm memory into each jail.
	zfs create -o mountpoint="$base_dir/data" $encryption "$storage_pool_name/data" < "$key_file"
	for directory in machines images kernels snapshots; do
		mkdir -p "$base_dir/data/$directory"
		ln -sfn "data/$directory" "$base_dir/$directory"
	done
	# metal/vms comes last, because setup skips this step when it exists.
	for dataset in images staging warm vms; do
		zfs create -o mountpoint=none $encryption "$storage_pool_name/$dataset" < "$key_file"
	done
}

step "install zfs"
if command -v zpool >/dev/null; then
	skip "zfs"
else
	export DEBIAN_FRONTEND=noninteractive
	apt update -qq
	apt install -y -qq zfsutils-linux
fi

step "install the TPM library"
# systemd loads this library at run time. Without it, systemd-creds reports no usable TPM.
if dpkg -s libtss2-rc0t64 >/dev/null 2>&1; then
	skip "libtss2-rc0t64"
else
	export DEBIAN_FRONTEND=noninteractive
	apt update -qq
	apt install -y -qq --no-install-recommends libtss2-rc0t64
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

step "data datasets"
if zfs list "$storage_pool_name/vms" >/dev/null 2>&1; then
	skip "data datasets"
else
	create_encrypted_data_datasets
fi
# A guest flush runs a ZIL commit on the VM zvol, which blocks the whole VM.
# With the default logbias=latency and no log device, ZFS copies every pending
# write into the ZIL first, and a burst of small writes froze guests for 20 s.
zfs set logbias=throughput "$storage_pool_name/vms"
