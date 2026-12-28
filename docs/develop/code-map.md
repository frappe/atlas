# Code map

Use this page to go from a topic to its code. Each row names the handbook page, the specification (`SPEC.md`) that owns the details, and the place to start in the code. Read the specification before a structural change.

## Atlas app (Python, Frappe)

Tests sit beside the code as `test_*.py`.

| Area | Handbook | Specification | Start in code |
| --- | --- | --- | --- |
| Tenant API and auth | [Signing keys](../interfaces/signing-keys.md), [Tenant API](../interfaces/tenant-api.md) | [Atlas app](../../atlas/SPEC.md) | [Router](../../atlas/api/router.py), [authentication](../../atlas/auth/) |
| Placement | [Placement](../compute/placement.md) | [VM module](../../atlas/vm/SPEC.md) | [Placement package](../../atlas/vm/core/placement/) |
| VM create, change, delete | [VM records](../compute/vm-records.md) | [VM module](../../atlas/vm/SPEC.md) | [VM service](../../atlas/vm/core/vm_service.py) |
| Guest SSH keys | [Change SSH keys](../compute/ssh-keys.md) | [VM module](../../atlas/vm/SPEC.md) | [Metal key API](../../metal/internal/api/vm_ssh_keys.go), [guest key command](../../metal/internal/guestagent/metadata.go) |
| Calls to Metal | [How a VM request works](../start/how-a-vm-request-works.md) | [VM module](../../atlas/vm/SPEC.md) | [Metal client](../../atlas/vm/core/metal_client.py) |
| Migration and resize | [VM migration](../compute/migration.md) | [VM module](../../atlas/vm/SPEC.md) | [Migration](../../atlas/vm/core/vm_migration.py), [resize](../../atlas/vm/core/vm_resize.py) |
| Images | [Images](../storage/image-records.md) | [VM module](../../atlas/vm/SPEC.md) | [Image transfer](../../atlas/vm/core/vm_image_transfer.py) |
| Hosts and providers | [Hosts and providers](../region/hosts-and-providers.md) | [Metal Server module](../../atlas/metal_server/SPEC.md) | [Provisioning](../../atlas/metal_server/core/provisioning.py), [providers](../../atlas/atlas/core/server_providers/) |
| `metald` rollout | [Roll out a build](../region/hosts-and-providers.md#roll-out-a-build) | [Operations](../../atlas/operations/SPEC.md) | [Metald Update](../../atlas/operations/doctype/metald_update/metald_update.py), [upgrade script](../../atlas/scripts/upgrade-metald.sh) |
| Metal Server Console | [Run a script on many hosts](../region/hosts-and-providers.md#run-a-script-on-many-hosts) | [Operations](../../atlas/operations/SPEC.md) | [Metal Server Console Log](../../atlas/operations/doctype/metal_server_console_log/metal_server_console_log.py) |
| Investigation agents | [Investigate a problem](../operate/investigate.md) | [Operations](../../atlas/operations/SPEC.md#investigation) | [Investigation](../../atlas/operations/doctype/investigation/investigation.py), [tools](../../atlas/operations/investigator/tools/), [skill](../../skills/incident-investigation/SKILL.md) |
| People access to hosts | [Host access](../region/host-access.md#people-access-through-warpgate) | [Service module](../../atlas/service/SPEC.md) | [Warpgate](../../atlas/service/core/warpgate/), [host API](../../atlas/api/routes/hosts.py) |
| Host sync | [Host sync](../region/host-sync.md) | [Metal Server module](../../atlas/metal_server/SPEC.md) | [Usage job](../../atlas/metal_server/usage.py) |
| Public IPs | [Public IPs](../networking/public-ips.md) | [Metal Server module](../../atlas/metal_server/SPEC.md) | [Public IP service](../../atlas/metal_server/core/public_ip_service.py) |
| Virtual Interfaces | [Virtual Interfaces](../networking/virtual-interfaces.md) | [VM module](../../atlas/vm/SPEC.md) | [Virtual network](../../atlas/vm/core/virtual_network.py), [interface service](../../atlas/vm/core/virtual_interface_service.py) |
| Service VM lifecycle | [Service VMs](../region/service-vms.md) | [Service module](../../atlas/service/SPEC.md) | [Service records](../../atlas/service/doctype/) |
| Proxy setup | [Provision a proxy](../networking/http-proxy/provisioning.md) | [Service module](../../atlas/service/SPEC.md) | [Proxy provisioner](../../atlas/service/core/proxy/provisioning.py) |
| Cargo setup and bucket | [Cargo service](../region/cargo.md) | [Service module](../../atlas/service/SPEC.md) | [Cargo provisioner](../../atlas/service/core/cargo/provisioning.py), [bucket job](../../atlas/service/core/cargo/bucket.py) |
| IPv6 router setup | [IPv6 router](../networking/ipv6-router.md) | [Service module](../../atlas/service/SPEC.md) | [Router provisioner](../../atlas/service/core/ipv6_router/provisioning.py) |
| Atlas VM replication | [Replicate the Atlas VM](../region/atlas-vm-cluster.md) | [Settings and providers](../../atlas/atlas/SPEC.md) | [Atlas Instance](../../atlas/atlas/doctype/atlas_instance/), [cluster job](../../atlas/atlas/core/atlas_vm_cluster.py), [host script](../../atlas/scripts/install-atlas-vm-replica.sh), [resize script](../../atlas/scripts/resize-atlas-vm.sh) |
| Settings and TLS | [Configuration](../region/configuration.md) | [Settings and providers](../../atlas/atlas/SPEC.md) | [Atlas Settings](../../atlas/atlas/doctype/atlas_settings/) |
| Browser console | [Console access](../compute/console.md) | [VM module](../../atlas/vm/SPEC.md) | [Realtime handlers](../../atlas/realtime/handlers.py) |
| Scheduled jobs | [Atlas troubleshooting](../operate/atlas.md) | [Atlas app](../../atlas/SPEC.md) | [Hooks](../../atlas/hooks.py) |

## Metal (Go, `metald`)

| Area | Handbook | Specification | Start in code |
| --- | --- | --- | --- |
| Daemon startup and config | [Daemon and API](../region/metald.md) | [metald](../../metal/cmd/metald/SPEC.md) | [Daemon entry](../../metal/cmd/metald/main.go) |
| HTTP API | [Daemon and API](../region/metald.md) | [API](../../metal/internal/api/SPEC.md) | [Routes](../../metal/internal/api/routes.go) |
| VM records and reconcile | [Reconciliation](../compute/reconciliation.md) | [VM](../../metal/internal/vm/SPEC.md) | [Manager](../../metal/internal/vm/manager.go), [reconciler](../../metal/internal/vm/reconcile.go) |
| Formal models | [Formal models](formal-models.md) | [README](../../metal/formal/README.md) | [Models](../../metal/formal/), [TLC script](../../metal/formal/tlc.py) |
| Firecracker and systemd | [VM runtime](../compute/runtime.md) | [Firecracker](../../metal/internal/firecracker/SPEC.md) | [Machine](../../metal/internal/firecracker/machine.go) |
| Disks, images, snapshots | [Storage](../storage/host-storage.md) | [Storage](../../metal/internal/storage/SPEC.md) | [Storage package](../../metal/internal/storage/) |
| Disk encryption | [Disk encryption](../storage/disk-encryption.md) | [Storage](../../metal/internal/storage/SPEC.md#disk-encryption) | [Keystore](../../metal/internal/storage/encryption/keystore.go), [unlock job](../../atlas/metal_server/core/disk_unlock.py) |
| VM networking | [Networking](../networking/host-networking.md) | [Network](../../metal/internal/network/SPEC.md) | [Linux allocator](../../metal/internal/network/linux_allocator.go) |
| Migration | [Metal migration](../compute/migration-engine.md) | [Migration](../../metal/internal/vm/migration/SPEC.md) | [Migration package](../../metal/internal/vm/migration/) |
| Host sync | [Host sync](../region/host-sync.md) | [Host](../../metal/internal/host/SPEC.md) | [Host service](../../metal/internal/host/service.go) |
| Host topology | [Daemon and API](../region/metald.md#host-topology) | [Topology](../../metal/internal/host/topology/SPEC.md) | [Topology reader](../../metal/internal/host/topology/topology.go) |
| Package map | [Metal overview](metal.md) | [Internal packages](../../metal/SPEC.md) | [Internal packages](../../metal/internal/) |

Tests sit next to the code as `*_test.go`. Host integration tests need a Linux host. See [integration testing](metal-testing.md).

## Network services

| Service | Handbook | Specification | Start in code |
| --- | --- | --- | --- |
| WG Mesh | [Network design](../networking/index.md), [development](wg-mesh.md) | [WG Mesh](../../services/wg-mesh/SPEC.md) | [BPF rules](../../services/wg-mesh/bpf/vm.h), [CLI](../../services/wg-mesh/cli/) |
| HTTP proxy | [HTTP proxy](../networking/http-proxy/index.md) | [HTTP proxy](../../services/http-proxy/SPEC.md) | [Control daemon](../../services/http-proxy/control/proxy_control/), [OpenResty](../../services/http-proxy/nginx/) |
| IPv6 router | [IPv6 router](../networking/ipv6-router.md) | [IPv6 router](../../services/ipv6-router/SPEC.md) | [BPF rules](../../services/ipv6-router/bpf/) |
| Public VM console | [Public console](../compute/public-console.md) | [atlas-console](../../services/atlas-console/SPEC.md) | [Public server](../../services/atlas-console/internal/public/), [bridge](../../services/atlas-console/internal/bridge/), [installer](../../scripts/install-atlas-console.py) |

The [repository map](../../SPEC.md) lists every component and its CI job.
