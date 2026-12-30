# WG Mesh design and packet rules

This page lists the exact rules and state of WG Mesh. Read [how VMs reach each other](../index.md) first. It explains the layers, lookups, privileged VMs, and gateways in plain terms.

## Addresses

| Range | Use |
| --- | --- |
| `fdaa::/16` | VM addresses: `fdaa \| region 16 bits \| tenant 32 bits \| subnet 16 bits \| padding 32 bits \| VM 16 bits`. See [address formats](../address-formats.md). |
| `fdab::/16` | Host WireGuard addresses. |

For example, `fdaa:1:0:2::3` is region `1`, tenant `2`, VM `3`. The data path reads the tenant and subnet fields for isolation.

## Hooks and state

All hooks are `tc` programs built from one BPF object, and they share one set of pinned maps.

For the Linux interface beneath these hooks, read the [kernel's BPF program and TC attach types](https://docs.kernel.org/bpf/libbpf/program_types.html).

```mermaid
flowchart LR
    VM[VM interface] -->|ingress| VH[VM hook<br/>bpf/vm.h]
    WG[wg0 and wg1 to wgN] -->|ingress| WH[WireGuard hook<br/>bpf/wireguard.h]
    UP[Private uplink] -->|ingress, egress| UH[Uplink hook<br/>bpf/uplink.h]
    PUB[Public interface] -->|ingress| PH[Public hook<br/>bpf/uplink.h]
    HV[mesh-tunnel veth] -->|ingress| HH[Host hook<br/>bpf/host.h]
    VH & WH & UH & PH & HH --- Maps[(Pinned maps)]
```

| Map | Holds |
| --- | --- |
| `config` | Host interfaces, addresses, and MAC addresses. |
| `local_vms` | VM address to local interface. |
| `remote_vms` | Remote VM address to host WireGuard address. Least recently used entries are evicted. |
| `privileged_vms` | Tenant-0 addresses that can reach every tenant. |
| `controller_address` | The Atlas tenant-0 address. The VM hook passes traffic to it to Linux, which routes it through `wg0`. |
| `peer_list` | Peer IPv4, MAC, and WireGuard addresses. |
| `mesh_tunnels` | The mesh tunnel interfaces `wg1` to `wgN`. |
| `discovery_limits` | NDP request limit for each VM interface. |
| `gateways` | Interfaces of the gateway VMs on this host. |
| `gateway_routes` | VM and destination prefix to gateway address. |
| `owned_prefixes` | Public prefix to owner interface. |
| `moved_prefixes` | Public prefix of a gateway that left this host, with a 5-minute expiry. |
| `announcement_limits` | Next allowed advertisement for each moved prefix address. |
| `build_hash` | Hash of the active BPF object. |

A `remote_vms` entry stays until eviction or a valid `NOT_HERE` removes it. Only the host stored for a VM can remove that entry.

## Mesh tunnels

One WireGuard peer carries about 10 Gbit/s, because the kernel encrypts and decrypts each peer on one CPU at a time. To use more of the host link, each host has the mesh tunnel interfaces `wg1` to `wgN` next to `wg0`. Atlas Settings sets N. Metal creates and deletes the mesh tunnel interfaces at each host sync. Atlas sets up `wg0` once, and it carries only the traffic to and from Atlas.

Each mesh tunnel interface uses the `wg0` key, has all peers, and listens on its own port. `wgN` on one host sends only to the `wgN` port of another host.

The VM hook hashes the inner flow before it adds the outer header. Then it redirects the packet to the mesh tunnel interface for that hash. A flow uses one mesh tunnel interface while the tunnel list stays the same, so tunnels with different delays do not reorder its packets.

Metal routes host-to-host traffic over the same interfaces with a multipath route. `net.ipv6.fib_multipath_hash_policy=1` makes Linux pick the interface from the TCP or UDP ports of each flow.

Metal calculates the ports. Tunnel `wgK` listens on `51840 + 4*(K-1)`, plus 2 when bit K-1 of a hash of the host WireGuard address is 1. The highest port is 51966. The bond selects a link from the XOR of the UDP ports, so the hash bits spread the tunnels of most host pairs over both links. Two hosts with equal or opposite hash bits use one link.

## VM hook rules

The VM hook checks each packet a VM sends, in this order:

1. Drop traffic to the host range `fdab::/16`, except a reply from the VM's own address: a TCP segment with ACK set or an ICMPv6 echo reply. Any host can open TCP to a VM or ping it, and a VM can only answer. A reply to this host goes to Linux. A reply to another host goes in a mesh tunnel to that host.
2. Send a destination that has a gateway route to its gateway.
3. Drop a packet whose source address the VM does not own.
4. Drop a packet to another tenant or another subnet, unless one side is privileged. The Atlas controller address is in no subnet, so this rule checks only its tenant.
5. Leave a VM-sourced packet to the Atlas controller address to Linux, which routes it through `wg0`.
6. Drop a foreign source to a local VM that has no gateway route back to that source.
7. Leave local delivery to Linux.
8. Tunnel a known remote destination through WireGuard.
9. Start an NDP lookup for an unknown destination. Each interface can start 10 lookups a second, with a burst of 50.

## Host hook rules

The host route `fdaa::/16 via fe80::1 dev mesh-host` uses the host WireGuard address as its source. A local VM has a more specific route, so only traffic to a remote VM enters the `mesh-host` and `mesh-tunnel` veth pair. The host hook runs on `mesh-tunnel` ingress:

1. Tunnel a packet from the host WireGuard address through WireGuard, as for a VM packet. An unknown VM starts an NDP lookup.
2. Send other traffic, such as from the Atlas controller, to the VM over the private uplink without encryption.

The veth MTU is the `wg0` MTU minus 40, the size of the outer IPv6 header.

## Lookup (NDP)

The VM hook replaces the first packet with a neighbor solicitation on the private uplink. The destination host answers with proxy NDP, and the uplink hook maps the answering peer's MAC address to its WireGuard address in `remote_vms`. A later packet or transport retry uses that entry.

`configure` sets `proxy_delay` to `0` on the uplink. Otherwise Linux delays a proxied answer by up to 0.8 seconds, and the mesh drops packets until the answer arrives.

`configure` also sets `proxy_ndp` to `1` on the uplink and writes `/etc/systemd/network/10-netplan-<uplink>.network.d/20-atlas-proxy-ndp.conf`. Without this file, `systemd-networkd` sets `proxy_ndp` back to `0` when it restarts, such as after an Ubuntu update, and the host stops answering lookups for its VMs. The file has an effect only on a host that configures the uplink with netplan and `systemd-networkd`.

The [Linux IPv6 sysctl reference](https://docs.kernel.org/networking/ip-sysctl.html) explains `proxy_ndp` and other host-side NDP settings.

Some underlays cannot carry multicast. In unicast mode, the uplink egress hook wraps each NDP packet in IPv4 protocol 41 and sends one copy to each peer. The receiving uplink hook checks the peer address and removes the IPv4 header.

WG Mesh does not change the uplink receive mode. The metald install sets the uplink to allmulticast, so the NIC receives every neighbor lookup.

When a VM moves, `vm sync` sends an unsolicited neighbor advertisement, so every peer learns the new host at once. `NOT_HERE` only repairs a missed advertisement.

## WireGuard hook rules

The WireGuard hook handles packets between `fdab::/16` addresses only.

| Packet arriving on `wg0` | Action |
| --- | --- |
| Tunnel to a local VM | Remove the outer IPv6 header and deliver. |
| Tunnel from a VM to this host | Remove the outer IPv6 header and deliver to Linux. |
| Tunnel from the sending host to a local VM | Remove the outer IPv6 header and deliver. A VM that is not here gets `NOT_HERE`. |
| Foreign source to a local VM without a gateway route back | Drop. |
| Tunnel to a VM that is not here | Reply `NOT_HERE` to the sender. |
| Gateway tunnel | Deliver to the local gateway that the tunnel names. |
| Client packet for a local public prefix | Advertise the address on the public interface once, then deliver. |
| Valid `NOT_HERE` | Remove the old location and start a new lookup. |

`NOT_HERE` uses IPv6 next header `253` and carries one VM address. A gateway tunnel uses next header `254`: the gateway address comes first, then the client packet. A gateway that is not on the host also returns `NOT_HERE`.

## Gateways

A gateway route selects a gateway by the longest destination prefix. A host can run several gateways. The tunnel names the gateway, so the receiving host delivers to that VM. The 16-byte gateway header fits the MTU: 1380 + 40 + 16 is 1436, and WireGuard carries 1440.

The public interface hook answers NDP for addresses in an owned prefix. The provider router caches the host MAC for each address and does not ask again when a gateway moves:

```mermaid
sequenceDiagram
    participant C as Client
    participant R as Provider router
    participant Old as Old host
    participant New as New host
    C->>R: Packet to gateway prefix
    R->>Old: Cached host MAC
    Old->>New: Forward through the mesh (moved_prefixes, 5 minutes)
    New-->>R: Unsolicited public advertisement
    C->>R: Next packet
    R->>New: Direct to the new host
```

[Gateways](gateways.md) explains how to configure one.

## Limits and recovery

NDP assumes a trusted host network. A lookup or move repair can drop a packet that the client must retry.

For a private traffic fault, check Metal's WireGuard peers and the VM namespace first, then `local_vms` and `remote_vms`. WG Mesh cannot repair a wrong Atlas address or a missing Metal link. [Operations](operations.md) has the inspection commands. WG Mesh does not own WireGuard keys, peer selection, NAT, DNS, or guest firewalls.

## Experimental

`NOT_HERE` (next header `253`) and the gateway tunnel (`254`) are working formats, not Internet standards.

::: details Source code and tests

- [WG Mesh specification](../../../services/wg-mesh/SPEC.md) defines service scope.
- [VM hook](../../../services/wg-mesh/bpf/vm.h) owns guest packet checks and lookup.
- [WireGuard hook](../../../services/wg-mesh/bpf/wireguard.h) handles cross-host delivery and repair.
- [Uplink hook](../../../services/wg-mesh/bpf/uplink.h) records lookup answers, unicast NDP, and public prefixes.
- [Maps](../../../services/wg-mesh/bpf/maps.h) defines the shared state.
- [Metal mesh attachment](../../../metal/internal/network/mesh.go) installs host and VM state.

:::
