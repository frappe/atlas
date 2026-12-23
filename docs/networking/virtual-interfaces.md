# Give a host process a VM network

A Virtual Interface gives a process on an [externally managed host](../region/hosts-and-providers.md#externally-managed-hosts) the network of a VM. Use it for a service that cannot run in Firecracker, for example because it needs direct disk access.

The process gets a mesh address in its tenant, public IPv4 and IPv6, routes, a firewall and throughput limits. An interface of tenant 0 can also be privileged. Atlas does not manage the process. The tenant that manages the host runs it, for example with systemd.

## How it works

Metal stores a Virtual Interface as a VM record with `kind: "interface"`. It builds the same network as for a VM in the namespace `metal-<name>`. Only the guest end changes: `tap0` is a veth, and its peer `eth0` is in a second namespace, `<name>`, where the process runs.

```text
uplink + wg0 --veth--> metal-vif-42-0008 (firewall, NAT, limits) --tap0 = veth--> vif-42-0008 (process eth0)
```

| Namespace | Owner | Holds |
| --- | --- | --- |
| `metal-vif-42-0008` | Metal | Host veth end, firewall, NAT and `tc` limits. The same code as a VM. |
| `vif-42-0008` | Process | `eth0` with `172.16.0.2/24`, the mesh `/128` and the default routes. Metal writes these values. |

All traffic passes through the Metal namespace, so the firewall, NAT and limits apply to the process. The process sees the same `eth0` view as a VM guest.

The name takes its number from the tenant's VM series, so `vif-42-0008` never shares a mesh address with a VM.

## Create one

1. Send `POST /api/atlas/virtual-interfaces` with a `host_id` from `GET /api/atlas/hosts`. A System Manager can also open **Virtual Interface** in Desk and click **Create Virtual Interface**. The interface belongs to the tenant that manages the host. The request accepts the network fields of the VM create request, so the firewall and the limits apply from the start.
2. Wait until `current_state` is `running`. The host sync writes it, so it can be one sync interval old.
3. Run the process in the namespace `/run/netns/<name>`. Every API response has it as `network_namespace_path`:

   ```ini
   [Unit]
   After=metal.service

   [Service]
   NetworkNamespacePath=/run/netns/vif-42-0008
   ExecStart=/usr/lib/postgresql/17/bin/postgres -D /data/pg
   Restart=on-failure
   RestartSec=5s
   ```

   After a reboot, `/run/netns` is empty until metald creates the namespace again. `Restart=on-failure` retries the start.

The form has the network actions of a VM: firewall, throughput, public IPs, routes, WireGuard gateway access, termination protection, privilege and network gateway.

The API has the same network routes as a VM: network, public IPv4 and IPv6, and termination protection. Upgrade metald on the host before you create a Virtual Interface, because an older metald rejects the request.

## Rules

- Metal never recreates a process namespace that exists. A running process keeps its namespace, so Metal repairs inside it.
- Metal removes the interface only when Atlas sends a delete. Stop the processes in the namespace before you terminate the interface. A process that stays loses its network.
- Only the tenant that manages an externally managed host can create a Virtual Interface on it. The API answers `404` for every other host, also for tenant 0.
- The host must run, have finished its setup and not be in maintenance. Otherwise the API answers `409`.
- A Virtual Interface cannot move. Atlas refuses to archive its host, to clear **Externally Managed** or to change **Managed By Tenant ID** until you delete it.
- The process shares the host kernel.
- A public IPv6 must be a single address. Atlas refuses a reserved IPv6 block with `unsupported_ipv6_block`, and `auto` skips the pools that give blocks.
