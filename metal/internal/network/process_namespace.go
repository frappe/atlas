package network

import (
	"context"
	"fmt"
	"strconv"

	platform "github.com/frappe/atlas/metal/internal/platform"
)

// processInterfaceName is the interface of a process namespace, the same name a guest sees.
const processInterfaceName = "eth0"

// outsideMeshMTU matches the guest routes outside the mesh, which can lead to a 1500-byte network.
const outsideMeshMTU = "1380"

// processNamespaceName is the namespace a host process joins, such as with systemd NetworkNamespacePath.
func processNamespaceName(virtualMachineID string) string { return virtualMachineID }

// convergeProcessNamespace sets eth0 the way a guest image and its agent set a guest eth0.
func (allocator *LinuxAllocator) convergeProcessNamespace(ctx context.Context, request request) error {
	if !request.HasProcessNamespace {
		return nil
	}

	meshMTU := DefaultVMMTU
	if allocator.mesh != nil {
		meshMTU = allocator.mesh.virtualMachineMTU()
	}
	namespace := processNamespaceName(request.VirtualMachineID)
	if err := runNetworkNamespaceSteps(ctx, namespace, processNamespaceSteps(request.WireGuardMeshIPv6, meshMTU)); err != nil {
		return fmt.Errorf("configure process namespace %s: %w", namespace, err)
	}
	return nil
}

// processNamespaceSteps keeps eth0 at the tap0 MTU, because a veth drops a packet larger
// than the MTU of its receiving end. Routes carry the guest MTUs instead.
func processNamespaceSteps(meshAddress string, meshMTU int) [][]string {
	steps := [][]string{
		{"ip", "link", "set", "lo", "up"},
		{"sysctl", "-q", "-w", "net.ipv6.conf." + processInterfaceName + ".accept_ra=0"},
		{"ip", "link", "set", processInterfaceName, "mtu", strconv.Itoa(max(defaultTapMTU, meshMTU))},
		{"ip", "addr", "replace", fmt.Sprintf("%s/%d", guestIPAddress, networkPrefixLength), "dev", processInterfaceName},
		{"ip", "link", "set", processInterfaceName, "up"},
		{"ip", "route", "replace", "default", "via", gatewayIPAddress, "dev", processInterfaceName, "mtu", outsideMeshMTU},
	}
	if meshAddress == "" {
		return steps
	}
	return append(steps,
		[]string{"ip", "-6", "addr", "replace", meshAddress + "/128", "dev", processInterfaceName, "nodad"},
		[]string{"ip", "-6", "route", "replace", meshPrefix, "via", meshGatewayAddress, "dev", processInterfaceName, "mtu", strconv.Itoa(meshMTU)},
		[]string{"ip", "-6", "route", "replace", "default", "via", meshGatewayAddress, "dev", processInterfaceName, "mtu", outsideMeshMTU},
	)
}

// ensureProcessNamespace never recreates a namespace that exists, because a running
// process keeps the old one and would lose its network.
func ensureProcessNamespace(ctx context.Context, virtualMachineID string) error {
	name := processNamespaceName(virtualMachineID)
	exists, err := namespaceExists(ctx, name)
	if err != nil || exists {
		return err
	}
	return platform.Run(ctx, "ip", "netns", "add", name)
}

func removeProcessNamespace(ctx context.Context, virtualMachineID string) error {
	name := processNamespaceName(virtualMachineID)
	exists, err := namespaceExists(ctx, name)
	if err != nil || !exists {
		return err
	}
	return platform.Run(ctx, "ip", "netns", "del", name)
}
