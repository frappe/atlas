#!/usr/bin/env bash
# Set the Atlas VM size on one cluster host. On the active host, a new vCPU count or memory size moves the VM to a standby.

set -eu

: "${ATLAS_VM_SCRIPT:?ATLAS_VM_SCRIPT is required}"
: "${VCPU_COUNT:?VCPU_COUNT is required}"
: "${MEMORY_MIB:?MEMORY_MIB is required}"
: "${DISK_GIB:?DISK_GIB is required}"

printf '%s\n' "$ATLAS_VM_SCRIPT" > /usr/local/bin/atlas-vm
chmod 0755 /usr/local/bin/atlas-vm
atlas-vm set-size --vcpu "$VCPU_COUNT" --memory "$MEMORY_MIB" --disk "$DISK_GIB"
