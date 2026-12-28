# Atlas VM

`atlas-vm` runs one Atlas bench in a Firecracker VM on a bare metal host. The host needs root, KVM, and a Secure Shell key pair.

## Install

```sh
curl -fsSL https://raw.githubusercontent.com/frappe/atlas/develop/scripts/atlas-vm/atlas_vm.py |
	sudo install -m 0755 /dev/stdin /usr/local/bin/atlas-vm
```

## Create the VM

```sh
curl -fsSLo atlas-vm.toml https://raw.githubusercontent.com/frappe/atlas/develop/scripts/atlas-vm/atlas-vm.example.toml
# Set each value that contains change-me. Set the site names and email addresses.
sudo atlas-vm create
```

metald does not run the Atlas VM. When Atlas installs metald on this host, it reserves the memory and CPU of the Atlas VM. After you change `vcpu_count` or `memory_mib`, run **Re-configure Metald** on the host. See [host capacity](../../metal/internal/host/SPEC.md#capacity).

The configuration must contain the Atlas region, Route53, and Let's Encrypt values. Set `atlas.server_provider` to `Generic`, `Scaleway` or `AWS`. Atlas reads the matching provider table. `Generic` has no provider table. Route53 must contain an existing public zone for `atlas.wildcard_domain`. Do not add `*.` to the domain.

Set `atlas.unicast_network = true` when the provider network cannot carry IPv6 multicast between hosts. Atlas setup then enables **Use Unicast Networking**. AWS always uses unicast networking.

Atlas uses the `pilot.site` value with HTTPS as its public URL. Set `atlas.base_url` only if the public URL is different.

The `[atlas.vm_scheduling]` table configures VM placement and optional Metal Server auto-spawn. When auto-spawn is enabled, set both machine fields to names from the selected provider catalogs.

The setup generates a temporary password for Pilot and the site Administrator. It does not put this password in the configuration or output.

The setup creates one Secure Shell key for the `pilot.user`. Atlas uses this key to manage Metal Servers. The setup keeps this key when you run it again.

Set `atlas.import_server_id` to import this host as a Metal Server after Atlas setup. The import is optional and continues in the background. Set `atlas.import_storage_pool_device` only if the host needs a different storage device. See [provider server import](../../docs/region/hosts-and-providers.md#import-a-provider-server) for prerequisites and recovery.

In Atlas mode, setup creates the Atlas WireGuard peer and its systemd timer. See [Atlas access to hosts](../../docs/region/host-access.md) for the network path and host SSH access.

Add an `[atlas.warpgate]` table with `issuer_url`, `client_id`, and `client_secret` to run Warpgate in the VM. People then reach hosts with `ssh -p 2223 <email>:<host title>@warpgate.<wildcard>`. See [People access through Warpgate](../../docs/region/host-access.md#people-access-through-warpgate).

Setup also installs the [public VM console](../../docs/compute/public-console.md) at `atlas-console.<wildcard>`.

Gateway mode runs a development WireGuard gateway instead of Atlas. Deploy it with `pilot --site SITE deploy-dev-gateway <metal-server-id>`. See [development gateway setup](../../docs/region/host-access.md#development-gateway).

In Atlas mode, setup creates the server provider network resources and the Route53 records. It also gets the provider catalogs and a wildcard certificate. Each `[[image]]` table creates one system image in site-file storage. Without an `[[image]]` table, setup builds Ubuntu 24.04 and 26.04. Cargo's telemetry server needs 26.04. Cargo configures object storage later.

Setup also builds the rescue image. See [rescue mode](../../docs/compute/rescue.md).

The Atlas mode configuration contains provider secrets. `atlas-vm` stores its copy at `/var/lib/atlas-vm/atlas-vm.toml` with mode `0600`.

## Use the VM

```sh
sudo atlas-vm status
sudo atlas-vm ssh
sudo atlas-vm logs --setup --follow
sudo atlas-vm restart
sudo atlas-vm setup                         # Apply the configuration again.
sudo atlas-vm reset-password pilot          # Use site for the site password.
sudo atlas-vm resize --vcpu 8 --disk 60     # This restarts the VM. A disk can only grow. On a cluster, resize from Atlas.
```

`atlas-vm setup` updates credentials and other mutable values. It also fast-forwards the Atlas app to the configured branch, migrates the site, and restarts the bench. It stops if the configuration changes a region or provider value after provider setup. The host port forwards and the private network change only when the VM starts. When the configuration changes them, for example when it adds Warpgate, `setup` tells you to run `sudo atlas-vm restart`.

After you upgrade `atlas-vm`, run `sudo atlas-vm stop && sudo atlas-vm create` to boot the new kernel. `create` keeps the guest disk and runs setup. `atlas-vm setup` refuses a VM that boots an older kernel.

AWS uses one subnet in one availability zone, so a public IPv6 block can move to any host. An AWS region always uses unicast networking, because a VPC does not carry link-local multicast.

`atlas-vm stop` and a host shutdown send Ctrl+Alt+Del to the guest, so the guest shuts down cleanly before Firecracker exits. systemd starts the VM again 5 seconds after a guest reboot or a Firecracker crash. Only `atlas-vm stop` keeps it stopped.

The VM answers on host port 2222. In Atlas mode, host ports 80 and 443 also reach it, and port 2223 reaches Warpgate when the configuration has `[atlas.warpgate]`. Gateway mode forwards UDP port 51821 to its WireGuard interface.

## Replicate the VM

The VM disk is a file under DRBD, so Atlas can replicate it to 2 standby hosts. drbd-reactor starts the VM on the DRBD primary. See [replicate the Atlas VM](../../docs/region/atlas-vm-cluster.md).

## Delete the VM

```sh
sudo atlas-vm destroy
```

This deletes the bench, every site, and every database in the VM. There is no backup.
