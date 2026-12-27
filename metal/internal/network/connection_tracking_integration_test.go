//go:build integration

package network

import (
	"context"
	"net"
	"net/netip"
	"os"
	"os/exec"
	"testing"
	"time"

	"golang.org/x/sys/unix"

	"github.com/frappe/atlas/metal/internal/platform"
)

const (
	connectionTestVirtualMachineID = "test-connections"
	connectionTestUserID           = 999001
	connectionTestMeshIPv6         = "fdaa:1:0:2a::7"
	connectionTestPublicIPv4       = "203.0.113.7"
	connectionTestPublicIPv6       = "2001:db8:5::7"
)

// TestReleasedPublicAddressLeavesOpenConnections runs as root, or in a user namespace:
//
//	go test -c -tags integration -o /tmp/network.test ./internal/network/
//	unshare -Urnm sh -c 'mount -t tmpfs tmpfs /run && /tmp/network.test -test.run TestReleasedPublicAddress'
func TestReleasedPublicAddressLeavesOpenConnections(t *testing.T) {
	if os.Geteuid() != 0 {
		t.Skip("needs root to create a network namespace")
	}

	ctx := context.Background()
	attachPublicAddresses(t, ctx)
	_, guestTransitIPv4 := transitAddresses(connectionTestUserID)

	for _, test := range []struct {
		name, guest, public, host, internet string
		release                             func() error
	}{
		{"IPv4", guestTransitIPv4, connectionTestPublicIPv4, "198.51.100.1", "198.51.100.2",
			func() error {
				return releasePublicIPv4Claims(ctx, connectionTestVirtualMachineID, connectionTestUserID, "test-uplink", "")
			}},
		{"IPv6", connectionTestMeshIPv6, connectionTestPublicIPv6, "2001:db8:1::1", "2001:db8:1::2",
			func() error {
				return releasePublicIPv6Claims(ctx, connectionTestVirtualMachineID, connectionTestUserID, "test-uplink", "")
			}},
	} {
		t.Run(test.name, func(t *testing.T) {
			internet := openUDPSocket(t, "/run/netns/test-internet", test.internet)
			guest := openUDPSocket(t, namespacePath(connectionTestVirtualMachineID), test.guest)
			other := openUDPSocket(t, "/proc/self/ns/net", test.host)

			if source := sourceOfNextPacket(t, guest, internet); source != test.public {
				t.Fatalf("source before the release = %s, want %s", source, test.public)
			}
			sourceOfNextPacket(t, other, internet)

			if err := test.release(); err != nil {
				t.Fatalf("release the address: %v", err)
			}
			if !isTracked(t, test.host) {
				t.Error("the release deleted a connection of another address")
			}
			if source := sourceOfNextPacket(t, guest, internet); source != test.host {
				t.Errorf("source after the release = %s, want %s", source, test.host)
			}
		})
	}
}

// attachPublicAddresses connects a VM namespace and an internet namespace through the host, and gives the VM both public addresses.
func attachPublicAddresses(t *testing.T, ctx context.Context) {
	t.Helper()
	namespace := namespaceName(connectionTestVirtualMachineID)
	hostVirtualEthernet, guestVirtualEthernet := virtualEthernetNames(connectionTestUserID)
	hostTransitIPv4, _ := transitAddresses(connectionTestUserID)
	masquerade := []string{"-t", "nat", "-A", "POSTROUTING", "-o", "test-uplink", "-j", "MASQUERADE"}

	t.Cleanup(func() {
		masquerade[2] = "-D"
		_ = exec.Command("iptables", masquerade...).Run()
		_ = exec.Command("ip6tables", masquerade...).Run()
		_ = removePublicIPv4Rules(ctx, connectionTestVirtualMachineID)
		_ = removePublicIPv6Rules(ctx, connectionTestVirtualMachineID)
		for _, name := range []string{namespace, "test-internet"} {
			_ = exec.Command("ip", "netns", "del", name).Run()
		}
	})
	runHostSteps := func(steps [][]string) {
		t.Helper()
		if err := runSteps(ctx, steps); err != nil {
			t.Fatal(err)
		}
	}
	runHostSteps([][]string{
		{"ip", "netns", "add", "test-internet"},
		{"ip", "link", "add", "test-uplink", "type", "veth", "peer", "name", "eth0", "netns", "test-internet"},
		{"ip", "addr", "add", "198.51.100.1/24", "dev", "test-uplink"},
		{"ip", "addr", "add", "2001:db8:1::1/64", "dev", "test-uplink", "nodad"},
		{"ip", "link", "set", "test-uplink", "up"},
		{"ip", "-n", "test-internet", "addr", "add", "198.51.100.2/24", "dev", "eth0"},
		{"ip", "-n", "test-internet", "addr", "add", "2001:db8:1::2/64", "dev", "eth0", "nodad"},
		{"ip", "-n", "test-internet", "link", "set", "eth0", "up"},
		{"ip", "-n", "test-internet", "route", "add", "default", "via", "198.51.100.1"},
		{"sysctl", "-q", "-w", "net.ipv4.ip_forward=1", "net.ipv6.conf.all.forwarding=1"},
		append([]string{"iptables"}, masquerade...),
		append([]string{"ip6tables"}, masquerade...),
		{"ip", "netns", "add", namespace},
	})
	if err := setVirtualEthernet(ctx, connectionTestVirtualMachineID, connectionTestUserID, true); err != nil {
		t.Fatal(err)
	}
	runHostSteps([][]string{
		{"ip", "-n", namespace, "route", "add", "default", "via", hostTransitIPv4},
		{"ip", "-6", "addr", "add", "fe80::1/64", "dev", hostVirtualEthernet, "nodad"},
		{"ip", "-n", namespace, "addr", "add", connectionTestMeshIPv6 + "/128", "dev", guestVirtualEthernet, "nodad"},
		{"ip", "-n", namespace, "-6", "route", "add", "default", "via", "fe80::1", "dev", guestVirtualEthernet},
		{"ip", "-6", "route", "add", connectionTestMeshIPv6 + "/128", "dev", hostVirtualEthernet},
		// The mesh adds this route, which marks the public IPv6 claim.
		{"ip", "-6", "route", "add", connectionTestPublicIPv6, "via", connectionTestMeshIPv6, "dev", hostVirtualEthernet, "onlink"},
	})
	if err := ensurePublicIPv4(ctx, connectionTestVirtualMachineID, connectionTestUserID, connectionTestPublicIPv4); err != nil {
		t.Fatal(err)
	}
	if err := claimPublicIPv4(ctx, connectionTestUserID, "test-uplink", connectionTestPublicIPv4, announcePublicIPv4); err != nil {
		t.Fatal(err)
	}
	if err := ensurePublicIPv6(ctx, connectionTestVirtualMachineID, connectionTestPublicIPv6, connectionTestMeshIPv6); err != nil {
		t.Fatal(err)
	}
}

func openUDPSocket(t *testing.T, namespacePath, address string) *net.UDPConn {
	t.Helper()
	var socket *net.UDPConn
	err := platform.WithNetworkNamespace(namespacePath, func() (err error) {
		socket, err = net.ListenUDP("udp", net.UDPAddrFromAddrPort(netip.AddrPortFrom(netip.MustParseAddr(address), 0)))
		return err
	})
	if err != nil {
		t.Fatalf("open a socket on %s: %v", address, err)
	}
	t.Cleanup(func() { _ = socket.Close() })
	return socket
}

// sourceOfNextPacket sends one packet and returns the source address that the receiver sees.
func sourceOfNextPacket(t *testing.T, sender, receiver *net.UDPConn) string {
	t.Helper()
	if _, err := sender.WriteTo([]byte("packet"), receiver.LocalAddr()); err != nil {
		t.Fatalf("send: %v", err)
	}
	if err := receiver.SetReadDeadline(time.Now().Add(3 * time.Second)); err != nil {
		t.Fatal(err)
	}
	_, source, err := receiver.ReadFromUDPAddrPort(make([]byte, 64))
	if err != nil {
		t.Fatalf("receive: %v", err)
	}
	return source.Addr().Unmap().String()
}

// isTracked reports whether the host tracks a connection of the address.
func isTracked(t *testing.T, address string) bool {
	t.Helper()
	socket, err := unix.Socket(unix.AF_NETLINK, unix.SOCK_RAW, unix.NETLINK_NETFILTER)
	if err != nil {
		t.Fatal(err)
	}
	defer unix.Close(socket)
	connections, err := listTrackedConnections(context.Background(), socket, netip.MustParseAddr(address))
	if err != nil {
		t.Fatal(err)
	}
	return len(connections) > 0
}
