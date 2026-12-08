# Replicate the Atlas VM

The Atlas VM holds the only copy of the regional Atlas database. The Atlas VM cluster keeps 3 copies of its disk on 3 hosts. When the active host stops, another host starts the Atlas VM in less than one minute. No acknowledged write is lost.

Replication is optional. A region without Atlas Instances runs one Atlas VM, as before.

## How the cluster works

```text
 active host                 standby host                standby host
┌───────────────────┐       ┌───────────────────┐       ┌───────────────────┐
│ Atlas VM on drbd0 │──────>│ drbd0 (secondary) │       │ drbd0 (secondary) │
│ drbd-reactor      │──────────────────────────────────>│ drbd-reactor      │
└───────────────────┘       └───────────────────┘       └───────────────────┘
          DRBD 9 protocol C: a write completes when all connected hosts have it
```

| Part | Job |
|---|---|
| DRBD 9 | Copies each disk write to the other hosts. It acknowledges a write only after every connected host has it. |
| DRBD quorum | A host may write only while it sees at least 2 of the 3 hosts. A host that loses the majority fails its writes. |
| drbd-reactor | Watches DRBD on each host. When this host may become primary, it promotes DRBD and starts `atlas-pilot-vm.service`. |

Any 2 hosts include at least one host of the last majority that accepted writes. DRBD compares the data generations when hosts connect, and only a host with the newest data can become primary. So a host that missed writes cannot start the Atlas VM.

The disk is the `metal/atlas-vm` ZFS volume. DRBD shows it as `/dev/drbd0`. The `[vm] disk_device` value in `atlas-vm.toml` points the Atlas VM to it. With `disk_device`, `atlas-vm start`, `stop`, `restart` and `resize` refuse to run, because drbd-reactor owns the VM. Use `drbd-reactorctl disable|enable|restart atlas`.

## What failover costs

Tests on three development hosts crashed the active host with a kernel reset during constant database writes.

| Measure | Result |
|---|---|
| Acknowledged writes lost | 0 |
| Write pause when a standby crashes | 2 to 4 seconds |
| Crash to the first write on the new active host | 15 to 22 seconds |
| DRBD sees the lost host and drbd-reactor promotes another | about 4 seconds |

The rest of the time is the boot of the Atlas VM and its database.

When a standby stops, writes on the active host pause for about 2 to 4 seconds until DRBD notices the lost host. Then the active host keeps writing with the other standby. The returned host resyncs only the blocks that changed. When 2 hosts stop, the third host stops its writes and waits.

## How clients find the active host

Atlas owns the DNS record `atlas.<wildcard domain>`. It is an A record with the public IPv4 address of the active host and a TTL of 60 seconds. Point the Atlas site name to it with a CNAME record one time.

After the Atlas VM starts, systemd starts `atlas-vm-dns.service` on the same host. The unit runs `atlas-vm update-dns <Metal Server>`. That command runs `update-atlas-dns-record <Metal Server>` in the Atlas VM and tries again for 5 minutes while the bench starts. Atlas reads the address from the Metal Server, writes the record with the Route53 key in Atlas Settings, and marks the Atlas Instance `Active`. The hosts keep no DNS key.

Only one Atlas VM can run, so only the Atlas on the active host can write the record. A failed DNS update does not stop or move the Atlas VM.

## Set up the cluster

You need 3 Metal Servers on one private network, each with a `metal` ZFS pool.

### Move the Atlas VM disk to DRBD

This step stops Atlas for some minutes. Do it once, on the host that runs the Atlas VM. Make `DISK_MIB` at least 1024 MiB larger than `disk_gib`, because DRBD keeps its metadata at the end of the volume.

```sh
sudo atlas-vm stop
sudo sed -i '/^\[vm\]/a disk_device = "/dev/drbd0"' /var/lib/atlas-vm/atlas-vm.toml
export CLUSTER_HOSTS="$(uname -n) <private-ip> 0" DISK_MIB=25600 METAL_SERVER=<metal-server-name>
export ATLAS_VM_SCRIPT="$(cat scripts/atlas-vm/atlas_vm.py)" ATLAS_VM_CONFIGURATION="$(sudo cat /var/lib/atlas-vm/atlas-vm.toml)"
export VM_TRUSTED_KEYS="$(sudo cat /root/.ssh/id_ed25519.pub)"
sudo -E bash atlas/scripts/install-atlas-vm-replica.sh
sudo systemctl stop drbd-reactor
sudo drbdadm primary --force atlas
sudo dd if=/var/lib/atlas-vm/atlas/rootfs.ext4 of=/dev/drbd0 bs=4M conv=sparse,fsync
sudo drbdadm secondary atlas
sudo systemctl start drbd-reactor
```

drbd-reactor stays stopped while `dd` writes the disk. When it starts again, it promotes the disk and starts the Atlas VM. Keep `rootfs.ext4` until the cluster is ready.

### Add the instances in Atlas

1. Create an **Atlas Instance** with role `Active` for the host that runs the Atlas VM. It gets DRBD node ID 0, as in the step above.
2. Create an Atlas Instance with role `Standby` for each of the other 2 hosts.

When the cluster has 3 instances, a background job runs `install-atlas-vm-replica.sh` on each host. The script installs DRBD 9 and drbd-reactor, creates the ZFS volume, and writes the same DRBD resource on each host. On a standby, it also installs the Atlas VM files with `atlas-vm create --standby`. On the active host, it adds the root keys of the 3 hosts to the Atlas VM, so `atlas-vm ssh` and `update-dns` work after a failover. It marks these lines with `# atlas-vm cluster` and replaces them on each run.

The script is idempotent. Use **Configure Cluster** to run the job again after a failure.

The first sync copies the full volume. Atlas shows its progress in **Sync Progress**.

## Read the health

A job reads `drbdsetup status atlas --json` on each `Ready` or `Failed` instance every minute over SSH.

| Field | Meaning |
|---|---|
| Role | The DRBD primary is `Active`. After a failover, the job swaps the roles. |
| Cluster State | `Online` when the host is in the DRBD majority. `Offline` when it is not or SSH fails. |
| Replication State | The local DRBD disk: `Up To Date`, `Syncing`, `Outdated` or `Diskless`. `Disconnected` when the disk is up to date but a peer is missing. |
| Sync Progress | The lowest percent in sync of the peers. |

## Recover a lost host

When the host comes back, DRBD resyncs it. You do not need to do anything.

When the host does not come back, archive its Atlas Instance and create a new `Standby`. The new instance takes the DRBD node ID of the archived one, and the job copies the full volume to it.

Until a new standby is ready, the cluster has 2 copies. Another failure then stops Atlas until a host comes back.

## Limits

- DRBD 9 comes from the LINBIT PPA as a DKMS module. The Ubuntu kernel has DRBD 8.4, which cannot talk to DRBD 9. The script loads the DKMS module.
- When the DNS update fails for 5 minutes, systemd stops trying. The Atlas VM keeps running. Fix the cause, then run `systemctl restart atlas-vm-dns`.
