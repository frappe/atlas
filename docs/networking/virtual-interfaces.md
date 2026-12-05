# Give a host process a VM network

A Virtual Interface gives a process on a Metal Server the network of a VM. Use it for a service that cannot run in Firecracker, for example because it needs direct disk access.

The process gets a mesh address in its tenant, the privileged flag, public IPv4 and IPv6, routes, a firewall and throughput limits. Atlas does not manage the process. The operator runs it with systemd.

## How it works

Metal stores a Virtual Interface as a VM record with `kind: "interface"`. It builds the same network as for a VM in the namespace `metal-<name>`. Only the guest end changes: `tap0` is a veth, and its peer `eth0` is in a second namespace, `<name>`, where the process runs.

```text
uplink + wg0 --veth--> metal-vif-0-0008 (firewall, NAT, limits) --tap0 = veth--> vif-0-0008 (process eth0)
```

| Namespace | Owner | Holds |
| --- | --- | --- |
| `metal-vif-0-0008` | Metal | Host veth end, firewall, NAT and `tc` limits. The same code as a VM. |
| `vif-0-0008` | Process | `eth0` with `172.16.0.2/24`, the mesh `/128` and the default routes. Metal writes these values. |

All traffic passes through the Metal namespace, so the firewall, NAT and limits apply and the process cannot change them. The process sees the same `eth0` view as a VM guest.

The name takes its number from the tenant's VM series, so `vif-0-0008` never shares a mesh address with a VM.

## Create one

1. In Desk, open **Virtual Interface** and click **Create Virtual Interface**. Set the tenant and the Metal Server. Automation uses `POST /api/atlas/virtual-interfaces` with a `host_id` from `GET /api/atlas/hosts`. The routes need scope `*` and tenant 0.
2. Wait until **Current State** is `running`. The host sync writes it, so it can be one sync interval old.
3. Run the process in the namespace `/run/netns/<name>`:

   ```ini
   [Unit]
   After=metal.service

   [Service]
   NetworkNamespacePath=/run/netns/vif-0-0008
   ExecStart=/usr/lib/postgresql/17/bin/postgres -D /data/pg
   Restart=on-failure
   RestartSec=5s
   ```

   After a reboot, `/run/netns` is empty until metald creates the namespace again. `Restart=on-failure` retries the start.

The form has the network actions of a VM: firewall, throughput, public IPs, routes, WireGuard gateway access, termination protection, privilege and network gateway.

The API has the same network routes as a VM: network, public IPv4 and IPv6, and termination protection. Upgrade metald on every host before you create Virtual Interfaces, because an older metald rejects the request.

## Rules

- Metal never recreates a process namespace that exists. A running process keeps its namespace, so Metal repairs inside it.
- Metal removes the interface only when Atlas sends a delete. Stop the processes in the namespace before you terminate the interface. A process that stays loses its network.
- A Virtual Interface cannot move. A full drain or an archive of its host is refused. A drain of selected VMs still works. A host in maintenance takes no new Virtual Interface.
- The process shares the host kernel. Use Virtual Interfaces only for trusted tenant-0 services.
- A direct IPv6 block larger than one address is not supported, because Metal routes it to a guest.
