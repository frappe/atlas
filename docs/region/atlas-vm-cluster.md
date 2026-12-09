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

## Where the disk is

The disk is the file `/var/lib/atlas-vm/atlas/rootfs.ext4` on the root file system of each host. A systemd unit, `atlas-vm-disk.service`, attaches it as the loop device `/dev/loop42`. DRBD replicates the loop device and shows it as `/dev/drbd0`. The Atlas VM boots from `/dev/drbd0`.

`atlas-vm create` always puts the disk under DRBD, with the host alone. So a region without replication also runs DRBD and drbd-reactor, and Atlas can add standbys while the Atlas VM runs. The file is 128 MiB larger than `disk_gib`, because DRBD keeps its metadata at the end of the disk.

`atlas-vm start` and `stop` enable and disable drbd-reactor on the host. On a cluster, `atlas-vm stop` on the active host moves the Atlas VM to a standby. The host does not run the Atlas VM again until you run `atlas-vm start` on it.

`atlas-vm resize` refuses to run on a cluster. Use [Resize the Atlas VM](#resize-the-atlas-vm) instead.

## What failover costs

Tests on three development hosts crashed the active host with a kernel reset during constant database writes.

| Measure | Result |
|---|---|
| Acknowledged writes lost | 0 |
| Write pause when a standby crashes | 2 to 4 seconds |
| Crash to the first write on the new active host | 13 to 22 seconds |
| DRBD sees the lost host and drbd-reactor promotes another | about 4 seconds |

The rest of the time is the boot of the Atlas VM and its database.

When a standby stops, writes on the active host pause for about 2 to 4 seconds until DRBD notices the lost host. Then the active host keeps writing with the other standby. The returned host resyncs only the blocks that changed. When 2 hosts stop, the third host stops its writes and waits.

## How clients find the active host

Atlas owns the DNS records `atlas.<wildcard domain>` and `atlas-pilot.<wildcard domain>`, the Pilot admin of the Atlas VM. Each is an A record with the public IPv4 address of the active host and a TTL of 180 seconds. Point the Atlas site name to it with a CNAME record one time.

After the Atlas VM starts, systemd starts `atlas-vm-dns.service` on the same host. The unit runs `atlas-vm update-dns <Metal Server>`. That command runs `update-atlas-dns-record <Metal Server>` in the Atlas VM and tries again for 5 minutes while the bench starts. Atlas reads the address from the Metal Server, writes the records with the Route53 key in Atlas Settings, and marks the Atlas Instance `Active`. The hosts keep no DNS key.

Only one Atlas VM can run, so only the Atlas on the active host can write the record. A failed DNS update does not stop or move the Atlas VM.

## Set up the cluster

You need 3 Metal Servers on one private network. One of them runs the Atlas VM.

### Put an older Atlas VM on DRBD

An Atlas VM created before DRBD runs from its file. Move it to DRBD once, on its host. The Atlas VM restarts, so Atlas stops for about one minute.

```sh
sudo atlas-vm stop && sudo atlas-vm create --skip-setup
```

`atlas-vm create` keeps the disk file, grows it for the DRBD metadata, and starts the Atlas VM through drbd-reactor. An Atlas VM created with DRBD skips this step.

### Add the instances in Atlas

1. Create an **Atlas Instance** with role `Active` for the host that runs the Atlas VM.
2. Create an Atlas Instance with role `Standby` for each of the other 2 hosts.

When the cluster has 3 instances, a background job runs `install-atlas-vm-replica.sh` on each host. The script installs `atlas-vm` and runs `atlas-vm replicate`, which installs DRBD 9 and drbd-reactor and writes the same DRBD resource on each host. On a standby, it then installs the Atlas VM files with `atlas-vm create --standby`. On the active host, it adds the root keys of the 3 hosts to the Atlas VM, so `atlas-vm ssh` and `update-dns` work after a failover. It marks these lines with `# atlas-vm cluster` and replaces them on each run.

When the active host sees no standby yet, as in a new cluster, the job runs it without DRBD quorum until both standbys connect. DRBD counts a configured peer that has not connected as a lost vote. With quorum on, the new standbys would take the majority away from the active host, and the Atlas VM writes would fail.

| Step | Host | Quorum |
|---|---|---|
| 1 | Active | Off |
| 2 | Each standby | Majority |
| 3 | The job waits until the active host sees both standbys | |
| 4 | Active | Majority |
| 5 | The job enables drbd-reactor on each standby | |

A new standby starts with drbd-reactor disabled, and it cannot become primary while it syncs. So the active host is the only host that can write until step 5. When the job fails before step 4, the active host stays without quorum, and the standbys cannot take over. **Configure Cluster** shows `Failed`. Fix the cause and run it again.

When the active host already sees a standby of the new cluster, as when you replace a lost standby, it keeps its majority. The job then runs every host with quorum on.

The script is idempotent. Use **Configure Cluster** to run the job again after a failure.

The first sync copies the full disk. Atlas shows its progress in **Sync Progress**.

## Read the health

A job reads `drbdsetup status atlas --json` on each `Ready` or `Failed` instance every minute over SSH.

| Field | Meaning |
|---|---|
| Role | The DRBD primary is `Active`. After a failover, the job swaps the roles. |
| Cluster State | `Online` when the host is in the DRBD majority. `Offline` when it is not or SSH fails. |
| Replication State | The local DRBD disk: `Up To Date`, `Syncing`, `Outdated` or `Diskless`. `Disconnected` when the disk is up to date but a peer is missing. |
| Sync Progress | The lowest percent in sync of the peers. |

## Resize the Atlas VM

Open any Atlas Instance of a complete cluster and click **Actions** > **Resize Atlas VM**. The dialog shows the current vCPU count, memory size and disk size from `atlas-vm.toml` on the active host.

Atlas checks these conditions before it changes a host:

| Check | Condition |
|---|---|
| Cluster | 3 instances, all `Ready` and `Up To Date` |
| Disk | The disk can only grow. When it grows, each host has enough free space for the full disk file. |
| vCPUs | Not more than the CPUs of each host |
| Memory | Not more than the available memory of each host. The active host also counts the memory of the running Atlas VM. |

When the checks pass, a job runs `resize-atlas-vm.sh` on the 2 standbys, then on the active host. The script runs `atlas-vm set-size`, which writes the new size to `atlas-vm.toml` and grows the disk file. On the active host, DRBD then grows the disk, Firecracker reads the new size, and `resize2fs` grows the file system while the Atlas VM runs.

Firecracker sets the vCPU count and memory size at boot. `atlas-vm set-size` on the active host compares them with the running Atlas VM. When they differ, it waits until the standbys have synced the new disk space. Then, 30 seconds later, `drbd-reactorctl evict` moves the Atlas VM to a standby, which boots it with the new size.

The delay lets the job, which runs in the Atlas VM, end first. Do not start another cluster job until the failover ends. In tests, writes paused for 4 to 6 seconds and no acknowledged write was lost.

When the job fails, the instances show `Failed` and the hosts can have different sizes. Fix the cause and run **Configure Cluster**, which copies `atlas-vm.toml` from the active host to the standbys. Then resize again. A resize to the same size is valid, and it finishes the steps that did not run.

## Recover a lost host

When the host comes back, DRBD resyncs it. You do not need to do anything.

When the host does not come back, archive its Atlas Instance and create a new `Standby`. The new instance takes the DRBD node ID of the archived one, and the job copies the full disk to it.

Until a new standby is ready, the cluster has 2 copies. Another failure then stops Atlas until a host comes back.

## Limits

- DRBD 9 comes from the LINBIT PPA as a DKMS module. The Ubuntu kernel has DRBD 8.4, which cannot talk to DRBD 9. `atlas-vm` installs and loads the DKMS module, so `atlas-vm create` needs the PPA on every host.
- When the DNS update fails for 5 minutes, systemd stops trying. The Atlas VM keeps running. Fix the cause, then run `systemctl restart atlas-vm-dns`.
