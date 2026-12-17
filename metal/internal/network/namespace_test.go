package network

import (
	"slices"
	"testing"
)

func TestTransitAddresses(t *testing.T) {
	hostAddress, namespaceAddress := transitAddresses(100000)
	if hostAddress != "10.6.26.129" || namespaceAddress != "10.6.26.130" {
		t.Errorf("transitAddresses(100000) = %q, %q", hostAddress, namespaceAddress)
	}

	secondHostAddress, _ := transitAddresses(100001)
	if hostAddress == secondHostAddress {
		t.Error("transit addresses collide across user IDs")
	}
}

func TestVirtualEthernetNamesFitInterfaceLimit(t *testing.T) {
	hostName, guestName := virtualEthernetNames(165535)
	if hostName != "vh-165535" || guestName != "vg-165535" {
		t.Errorf("virtualEthernetNames = %q, %q", hostName, guestName)
	}

	for _, name := range []string{hostName, guestName} {
		if len(name) > 15 {
			t.Errorf("%q is %d characters, over the 15 character limit", name, len(name))
		}
	}
}

func TestProcessNamespaceKeepsTheTapMTUAndRoutesWithGuestMTUs(t *testing.T) {
	steps := processNamespaceSteps("fdaa:1:0:2a::8", 8880)

	wanted := [][]string{
		{"ip", "link", "set", "eth0", "mtu", "8880"},
		{"ip", "-6", "route", "replace", "fdaa::/16", "via", "fe80::1", "dev", "eth0", "mtu", "8880"},
		{"ip", "-6", "route", "replace", "default", "via", "fe80::1", "dev", "eth0", "mtu", "1380"},
		{"ip", "route", "replace", "default", "via", "172.16.0.1", "dev", "eth0", "mtu", "1380"},
	}
	for _, step := range wanted {
		if !slices.ContainsFunc(steps, func(candidate []string) bool { return slices.Equal(candidate, step) }) {
			t.Fatalf("steps miss %v:\n%v", step, steps)
		}
	}
	if slices.ContainsFunc(processNamespaceSteps("fdaa:1:0:2a::8", 1380), func(step []string) bool {
		return slices.Equal(step, []string{"ip", "link", "set", "eth0", "mtu", "1380"})
	}) {
		t.Fatal("eth0 must keep the 1500-byte tap0 MTU, or the veth drops full IPv4 packets")
	}
}

func TestProcessNamespaceWithoutAMeshAddressHasNoIPv6(t *testing.T) {
	for _, step := range processNamespaceSteps("", DefaultVMMTU) {
		if slices.Contains(step, "-6") {
			t.Fatalf("unexpected IPv6 step %v", step)
		}
	}
}
