package api

import (
	"fmt"
	"github.com/frappe/atlas/metal/internal/vm"
	"strings"
	"testing"
)

func TestFirewallValidationAcceptsSupportedRules(t *testing.T) {
	request := firewallRequest{
		Enabled: true,
		Inbound: []firewallRuleRequest{{
			Protocol: "tcp", Ports: "22", CIDRs: []string{"203.0.113.0/24", "2001:db8::/32"},
		}},
		Outbound: []firewallRuleRequest{{
			Protocol: "udp", Ports: "8000-9000", CIDRs: []string{"0.0.0.0/0"},
		}},
	}

	if err := request.validate(); err != nil {
		t.Fatal(err)
	}
}

func TestFirewallValidationRejectsInvalidRules(t *testing.T) {
	tests := []struct {
		name string
		rule firewallRuleRequest
		want string
	}{
		{"unknown protocol", firewallRuleRequest{Protocol: "gre", CIDRs: []string{"0.0.0.0/0"}}, "protocol"},
		{"ports on ICMP", firewallRuleRequest{Protocol: "icmp", Ports: "8", CIDRs: []string{"0.0.0.0/0"}}, "ports"},
		{"reversed ports", firewallRuleRequest{Protocol: "tcp", Ports: "100-50", CIDRs: []string{"0.0.0.0/0"}}, "ascending"},
		{"leading zero", firewallRuleRequest{Protocol: "tcp", Ports: "022", CIDRs: []string{"0.0.0.0/0"}}, "leading zeros"},
		{"missing CIDR", firewallRuleRequest{Protocol: "any"}, "cidrs"},
		{"host bits", firewallRuleRequest{Protocol: "any", CIDRs: []string{"203.0.113.7/24"}}, "canonical"},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			err := (firewallRequest{Inbound: []firewallRuleRequest{test.rule}}).validate()
			if err == nil || !strings.Contains(err.Error(), test.want) {
				t.Fatalf("error = %v, want %q", err, test.want)
			}
		})
	}
}

func TestFirewallValidationLimitsPrefixEntries(t *testing.T) {
	cidrs := make([]string, maximumFirewallPrefixes+1)
	for index := range cidrs {
		cidrs[index] = fmt.Sprintf("10.0.0.%d/32", index)
	}
	request := firewallRequest{Inbound: []firewallRuleRequest{{Protocol: "any", CIDRs: cidrs}}}

	err := request.validate()
	if err == nil || !strings.Contains(err.Error(), "50 prefix entries") {
		t.Fatalf("error = %v", err)
	}
}

func TestFirewallValidationChecksBlockedPorts(t *testing.T) {
	if err := (firewallRequest{BlockedPorts: []string{"25", "6660-6669"}}).validate(); err != nil {
		t.Fatal(err)
	}
	for _, ports := range []string{"", "0", "25,465"} {
		if err := (firewallRequest{BlockedPorts: []string{ports}}).validate(); err == nil {
			t.Errorf("blocked port %q was accepted", ports)
		}
	}
}

func TestRouteValidationAcceptsHostAndGatewayRoutes(t *testing.T) {
	request := networkRequest{
		WireGuardMeshIPv6: "fdaa:1::4a",
		Routes: []routeRequest{
			{Destination: "0.0.0.0/0", Via: "host"},
			{Destination: "2000::/3", Via: "fdaa:1::49"},
			{Destination: "fdac::/16", Via: "fdaa:1::7f"},
		},
	}
	if err := request.validateRoutes(); err != nil {
		t.Fatal(err)
	}
}

func TestRouteValidationRejectsInvalidValues(t *testing.T) {
	tests := []struct {
		name  string
		route routeRequest
		want  string
	}{
		{"public gateway", routeRequest{Destination: "::/0", Via: "2001:db8::1"}, "fdaa::/16"},
		{"unknown via", routeRequest{Destination: "0.0.0.0/0", Via: "server"}, "fdaa::/16"},
		{"IPv4 through a gateway", routeRequest{Destination: "0.0.0.0/0", Via: "fdaa:1::49"}, `via "host"`},
		{"destination with host bits", routeRequest{Destination: "fdac::5/16", Via: "fdaa:1::7f"}, "canonical"},
		{"upper case", routeRequest{Destination: "2001:DB8::/32", Via: "host"}, "canonical"},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			err := test.route.validate()
			if err == nil || !strings.Contains(err.Error(), test.want) {
				t.Fatalf("error = %v, want %q", err, test.want)
			}
		})
	}
}

func TestPublicIPv6ValidationRejectsANonCanonicalPrefix(t *testing.T) {
	hostRoute := []routeRequest{{Destination: "2000::/3", Via: "host"}}
	for _, prefix := range []string{"2001:db8::5/64", "2001:DB8::/64", "203.0.113.0/24"} {
		request := networkRequest{PublicIPv6: prefix, WireGuardMeshIPv6: "fdaa:1::49", Routes: hostRoute}
		if err := request.validatePublicAddresses(); err == nil || !strings.Contains(err.Error(), "canonical") {
			t.Fatalf("%s: error = %v", prefix, err)
		}
	}
}

func TestNetworkValidationRejectsAGatewayThatUsesWireGuardGatewayRoutes(t *testing.T) {
	request := networkRequest{
		WireGuardMeshIPv6:               "fdaa:1::49",
		Firewall:                        &firewallRequest{Inbound: []firewallRuleRequest{}, Outbound: []firewallRuleRequest{}},
		IsNetworkGateway:                true,
		IsAccessibleViaWireGuardGateway: true,
	}
	if err := request.validate(); err == nil || !strings.Contains(err.Error(), "WireGuard gateway") {
		t.Fatalf("error = %v", err)
	}
}

func TestGuestValidationBoundsMetadataServiceValues(t *testing.T) {
	request := guestRequest{
		Hostname: strings.Repeat("h", maximumHostnameLength),
		SSHKeys:  []string{},
		UserData: strings.Repeat("u", maximumUserDataLength),
	}
	if err := request.validate(); err != nil {
		t.Fatal(err)
	}

	request.UserData += "u"
	if err := request.validate(); err == nil || !strings.Contains(err.Error(), "user_data") {
		t.Fatalf("error = %v", err)
	}
}

func TestInterfaceCreateCarriesOnlyNetwork(t *testing.T) {
	network := networkRequest{WireGuardMeshIPv6: "fdaa:1:0:2a::8", Firewall: &firewallRequest{}}
	if err := (createRequest{Kind: vm.KindInterface, Network: network}).validate(); err != nil {
		t.Fatalf("a network-only interface is rejected: %v", err)
	}
	withCompute := createRequest{Kind: vm.KindInterface, Network: network, Compute: computeRequest{CPUMillicores: 1000, MemoryMiB: 512}}
	if err := withCompute.validate(); err == nil {
		t.Fatal("an interface with compute is accepted")
	}
	if err := (createRequest{Kind: "container", Network: network}).validate(); err == nil {
		t.Fatal("an unknown kind is accepted")
	}
}

func validTestImageRequest() imageRequest {
	return imageRequest{
		Ref:          "img-backup-1",
		Architecture: "amd64",
		Rootfs:       imageArtifactRequest{URL: "https://storage.example/rootfs", SHA256: strings.Repeat("a", 64)},
		Kernel:       imageArtifactRequest{URL: "https://storage.example/kernel", SHA256: strings.Repeat("b", 64)},
	}
}

func TestImageRequestValidationSupportsZFSStreamAndRejectsInvalidCombinations(t *testing.T) {
	fullStream := validTestImageRequest()
	fullStream.Format = "zfs-stream"
	if err := fullStream.validate(); err != nil {
		t.Fatalf("full zfs-stream rejected: %v", err)
	}

	diffStream := fullStream
	diffStream.BaseRootfs = &imageArtifactRequest{URL: "https://storage.example/base", SHA256: strings.Repeat("c", 64)}
	if err := diffStream.validate(); err != nil {
		t.Fatalf("differential zfs-stream rejected: %v", err)
	}
	if spec := diffStream.specification(); spec.BaseRootfsURL != diffStream.BaseRootfs.URL || spec.BaseRootfsSHA256 != diffStream.BaseRootfs.SHA256 {
		t.Fatalf("base rootfs not copied to specification: %+v", spec)
	}

	cases := []struct {
		name   string
		mutate func(*imageRequest)
		want   string
	}{
		{"unknown format", func(r *imageRequest) { r.Format = "qcow2" }, "image.format"},
		{"base on omitted format", func(r *imageRequest) {
			r.BaseRootfs = &imageArtifactRequest{URL: "https://storage.example/base", SHA256: strings.Repeat("c", 64)}
		}, "base_rootfs"},
		{"base on raw", func(r *imageRequest) {
			r.Format = "raw"
			r.BaseRootfs = &imageArtifactRequest{URL: "https://storage.example/base", SHA256: strings.Repeat("c", 64)}
		}, "base_rootfs"},
		{"bad base URL", func(r *imageRequest) {
			r.Format = "zfs-stream"
			r.BaseRootfs = &imageArtifactRequest{URL: "ftp://bad", SHA256: strings.Repeat("c", 64)}
		}, "base_rootfs URL"},
		{"bad base digest", func(r *imageRequest) {
			r.Format = "zfs-stream"
			r.BaseRootfs = &imageArtifactRequest{URL: "https://storage.example/base", SHA256: "short"}
		}, "base_rootfs SHA-256"},
		{"memory snapshot on zfs-stream", func(r *imageRequest) {
			r.Format = "zfs-stream"
			r.MemorySnapshot = true
		}, "memory_snapshot"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			req := validTestImageRequest()
			tc.mutate(&req)
			if err := req.validate(); err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("error = %v, want %q", err, tc.want)
			}
		})
	}
}
