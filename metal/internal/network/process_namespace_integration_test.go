//go:build integration

package network

import (
	"context"
	"os"
	"os/exec"
	"syscall"
	"testing"

	"github.com/frappe/atlas/metal/internal/vm"
)

// TestProcessNamespaceReachesTheMetalNamespaceAndSurvivesRepair runs as root, or in a user namespace:
//
//	go test -c -tags integration -o /tmp/network.test ./internal/network/
//	unshare -Urnm sh -c 'mount -t tmpfs tmpfs /run && /tmp/network.test -test.run TestProcessNamespace'
func TestProcessNamespaceReachesTheMetalNamespaceAndSurvivesRepair(t *testing.T) {
	if os.Geteuid() != 0 {
		t.Skip("needs root to create a network namespace")
	}

	ctx := context.Background()
	request := request{
		VirtualMachineID:     "vif-test-1",
		HasProcessNamespace:  true,
		NetworkConfiguration: vm.NetworkConfiguration{WireGuardMeshIPv6: "fdaa:1:0:2a::8"},
	}
	t.Cleanup(func() {
		_ = exec.Command("ip", "netns", "del", namespaceName(request.VirtualMachineID)).Run()
		_ = removeProcessNamespace(ctx, request.VirtualMachineID)
	})
	allocator := &LinuxAllocator{}
	converge := func() {
		t.Helper()
		if _, err := ensureNamespace(ctx, request.VirtualMachineID); err != nil {
			t.Fatalf("ensure the Metal namespace: %v", err)
		}
		if err := ensureNamespaceBase(ctx, request); err != nil {
			t.Fatalf("ensure tap0: %v", err)
		}
		if err := allocator.convergeProcessNamespace(ctx, request); err != nil {
			t.Fatalf("configure eth0: %v", err)
		}
	}

	converge()
	before := namespaceInode(t, request.VirtualMachineID)
	converge()
	if after := namespaceInode(t, request.VirtualMachineID); after != before {
		t.Fatal("a repair pass recreated the process namespace, so a running process would lose its network")
	}

	ping := exec.Command("ip", "netns", "exec", namespaceName(request.VirtualMachineID), "ping", "-c", "1", "-W", "2", guestIPAddress)
	if output, err := ping.CombinedOutput(); err != nil {
		t.Fatalf("the Metal namespace cannot reach eth0: %v: %s", err, output)
	}

	// A release retry after the Metal namespace is gone still removes the process namespace.
	if output, err := exec.Command("ip", "netns", "del", namespaceName(request.VirtualMachineID)).CombinedOutput(); err != nil {
		t.Fatalf("delete the Metal namespace: %v: %s", err, output)
	}
	if err := allocator.Release(ctx, ReleaseRequest{VirtualMachineID: request.VirtualMachineID, HasProcessNamespace: true}); err != nil {
		t.Fatalf("release: %v", err)
	}
	if exists, _ := namespaceExists(ctx, request.VirtualMachineID); exists {
		t.Fatal("the process namespace remains after release")
	}
}

func namespaceInode(t *testing.T, name string) uint64 {
	t.Helper()
	var status syscall.Stat_t
	if err := syscall.Stat("/run/netns/"+name, &status); err != nil {
		t.Fatalf("stat namespace %s: %v", name, err)
	}
	return status.Ino
}
