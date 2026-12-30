# network: VM and host network code contract

For Go code, follow the [Go review guide](../../../llm/go-code-review-guide.md). Read [host networking](../../../docs/networking/host-networking.md) for packet paths, addresses, firewall behavior, and limits. Read [sleepy VMs](../../../docs/compute/sleepy-vms.md) for traffic tracking behavior.

This package converges one VM network and applies the host WireGuard peer set. It does not allocate guest addresses. Each VM has a separate namespace.

## Owners

| Type | Code responsibility |
| --- | --- |
| `LinuxAllocator` | Implements `vm.Network`. Reads and converges one VM's namespace, links, routes, firewall, and traffic control. |
| `Mesh` | Registers VM addresses through the WG Mesh command. |
| `WireGuardManager` | Owns the mesh tunnels `wg1` to `wgN`, their peers, and the peer routes. |
| `traffic.Monitor` | Owns TAP attachments, samples, packet events, and the event reader. |

## Convergence invariants

- `Ensure` stores no applied VM-network state. It reads host resources and accepts resources that already exist, so another pass can repair a partial failure.
- Remove unwanted links and routes before adding new ones. Add the veth first and mesh registration last so the first attracted packet has a complete path.
- Apply both firewall tables before exposing the VM through a veth, public address, or mesh registration. If the second table update fails, restore the first. The drift cache is memory only.
- `Mesh.syncVM` skips `wg-mesh vm sync` for unchanged arguments and veth index. The cache is memory only, so a metald restart syncs every VM. The `ip` route steps run on every pass.
- A VM with a mesh address needs a veth pair. Only a warm-image capture VM has neither. `Release` removes mesh registration before deleting the namespace.
- `routes.go` restores the `default` prefix and host route lengths that `ip` omits. IPv4 NAT exists only while an IPv4 route uses `host`.
- Public-address rules are found by their `metal-public-ipv4-<vm-id>` or `metal-public-ipv6-<vm-id>` comments. Treat each rule set as one unit. For `iptables -C`, only exit code 1 means absent.
- To release a public address, remove its rules, then its conntrack entries, then the route that marks the claim. `Release` keeps the namespace when this fails, so a retry still finds the claim. Do not use the kernel conntrack filter, because it selects the wrong IPv6 entries.
- Traffic policers sit on the namespace end of the veth. WG Mesh owns the host end. Private filters have priority over public filters.
- `LinuxAllocator` attaches monitoring after TAP creation and detaches it before TAP removal. `vm.Manager` decides when a VM sleeps. The monitor only reports activity.
- The TAP eBPF hook counts unicast packets and returns `TCX_NEXT`. IPv6 multicast, replies on TCP connections that the guest started, and UDP replies from ports 53, 123, and 443 must not keep an idle VM awake. Use attachment time as the idle baseline, not wall-clock time.
- The guest-outgoing TAP hook also counts ICMP, UDP, TCP SYN, and TCP RST packets. Its maps belong to the Metal process; a restart creates new maps and resets all counters.
- With `HasProcessNamespace`, `tap0` is a veth whose peer is `eth0` in the process namespace named after the VM ID. `ensureProcessNamespace` never recreates a namespace that exists, because a running process keeps the old one. `Release` deletes it before the Metal namespace, so a retry still finds it. See [Virtual Interfaces](../../../docs/networking/virtual-interfaces.md).
- `withNetworkNamespace` is the only in-process namespace helper. Only TCX attachment uses it.

## Host sync boundary

`EnsureHost` applies uplink and WireGuard interfaces. `EnsureHooks` runs on every host sync and calls `EnsureHost` again when a restart of `wg0` or the uplink removed a mesh hook. The WG Mesh command refuses an uplink change until an operator resets the mesh. `ApplyPrivilegedAddresses` and `WireGuardManager.Apply` each replace a complete set. `Apply` drops this host from its peer set and rejects missing, invalid, or duplicate mesh addresses. `SyncPeerState` replaces the BPF peer map. `Apply` does not change `wg0`. It creates `wg1` to `wgN` for the tunnel count in the sync request, deletes higher tunnels, sets the peers on each tunnel, routes each peer over the tunnels with a multipath route, and returns their names for `SyncPeerState`.

## Validation

Run `make bpf` before direct Go tests. The [integration tests](../../../docs/develop/metal-testing.md) need Linux, root, and the `integration` tag. The [VM contract](../vm/SPEC.md) defines `Network`. The [Firecracker contract](../firecracker/SPEC.md) attaches the guest to TAP.
