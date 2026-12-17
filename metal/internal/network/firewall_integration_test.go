//go:build integration

package network

import (
	"context"
	"os"
	"os/exec"
	"strings"
	"testing"
	"time"

	"github.com/frappe/atlas/metal/internal/platform"
	"github.com/frappe/atlas/metal/internal/vm"
)

// TestEnsureFirewallReplacesDrift verifies the host iptables restore path. Run it with:
//
//	sudo -E go test -tags integration -run TestEnsureFirewallReplacesDrift ./internal/network/
func TestEnsureFirewallReplacesDrift(t *testing.T) {
	if os.Geteuid() != 0 {
		t.Skip("needs root to create a network namespace")
	}

	const namespace = "metal-test-firewall"
	runOrSkipTest(t, "ip", "netns", "add", namespace)
	t.Cleanup(func() { _ = exec.Command("ip", "netns", "del", namespace).Run() })

	configuration := vm.FirewallConfiguration{
		Enabled: true,
		Inbound: []vm.FirewallRule{{
			Protocol: vm.FirewallProtocolTCP,
			Ports:    "22",
			CIDRs:    []string{"203.0.113.0/24", "2001:db8::/32"},
		}},
	}
	if err := ensureFirewall(context.Background(), namespace, configuration); err != nil {
		t.Fatal(err)
	}
	assertFirewallRule(t, namespace, "iptables-save", "-s 203.0.113.0/24", "--dport 22")
	assertFirewallRule(t, namespace, "ip6tables-save", "-s 2001:db8::/32", "--dport 22")

	runOrSkipTest(t, "ip", "netns", "exec", namespace, "iptables", "-I", "FORWARD", "1", "-j", "ACCEPT")
	if err := ensureFirewall(context.Background(), namespace, configuration); err != nil {
		t.Fatal(err)
	}
	output, err := platform.RunInNetworkNamespace(context.Background(), namespace, "iptables-save", "-t", "filter")
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(output, "-A FORWARD -j ACCEPT") {
		t.Fatalf("drift rule remains:\n%s", output)
	}
}

func TestEnsureFirewallRollsBackIPv4WhenIPv6Fails(t *testing.T) {
	if os.Geteuid() != 0 {
		t.Skip("needs root to create a network namespace")
	}

	const namespace = "metal-test-firewall-rollback"
	runOrSkipTest(t, "ip", "netns", "add", namespace)
	t.Cleanup(func() { _ = exec.Command("ip", "netns", "del", namespace).Run() })

	if err := ensureFirewall(context.Background(), namespace, vm.FirewallConfiguration{}); err != nil {
		t.Fatal(err)
	}
	err := ensureFirewallFamilies(
		context.Background(),
		namespace,
		vm.FirewallConfiguration{Enabled: true},
		[]firewallFamily{
			{saveCommand: "iptables-save", restoreCommand: "iptables-restore"},
			{saveCommand: "ip6tables-save", restoreCommand: "false", isIPv6: true},
		},
	)
	if err == nil || !strings.Contains(err.Error(), "apply IPv6 firewall") {
		t.Fatalf("error = %v, want IPv6 apply failure", err)
	}

	output, err := platform.RunInNetworkNamespace(context.Background(), namespace, "iptables-save", "-t", "filter")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(output, ":FORWARD ACCEPT") {
		t.Fatalf("IPv4 firewall was not rolled back:\n%s", output)
	}
}

func assertFirewallRule(t *testing.T, namespace, command string, fragments ...string) {
	t.Helper()
	output, err := platform.RunInNetworkNamespace(context.Background(), namespace, command, "-t", "filter")
	if err != nil {
		t.Fatal(err)
	}
	for _, fragment := range fragments {
		if !strings.Contains(output, fragment) {
			t.Fatalf("%s output does not contain %q:\n%s", command, fragment, output)
		}
	}
}

// TestARemovedRuleStopsAConnectionThatIsAlreadyOpen pings through the firewall, removes the ICMP rule, and expects the running ping to stop. Run it with:
//
//	sudo -E go test -tags integration -run TestARemovedRuleStopsAConnectionThatIsAlreadyOpen ./internal/network/
func TestARemovedRuleStopsAConnectionThatIsAlreadyOpen(t *testing.T) {
	if os.Geteuid() != 0 {
		t.Skip("needs root to create a network namespace")
	}

	const client, router, guest = "metal-test-fw-client", "metal-test-fw-router", "metal-test-fw-guest"
	for _, namespace := range []string{client, router, guest} {
		runOrSkipTest(t, "ip", "netns", "add", namespace)
		t.Cleanup(func() { _ = exec.Command("ip", "netns", "del", namespace).Run() })
	}
	for _, command := range [][]string{
		{"ip", "link", "add", "uplink", "netns", client, "type", "veth", "peer", "name", "uplink", "netns", router},
		{"ip", "link", "add", "tap0", "netns", router, "type", "veth", "peer", "name", "eth0", "netns", guest},
		{"ip", "-n", client, "address", "add", "10.99.1.1/24", "dev", "uplink"},
		{"ip", "-n", router, "address", "add", "10.99.1.2/24", "dev", "uplink"},
		{"ip", "-n", router, "address", "add", "10.99.2.1/24", "dev", "tap0"},
		{"ip", "-n", guest, "address", "add", "10.99.2.2/24", "dev", "eth0"},
		{"ip", "-n", client, "link", "set", "uplink", "up"},
		{"ip", "-n", router, "link", "set", "uplink", "up"},
		{"ip", "-n", router, "link", "set", "tap0", "up"},
		{"ip", "-n", guest, "link", "set", "eth0", "up"},
		{"ip", "-n", client, "route", "add", "default", "via", "10.99.1.2"},
		{"ip", "-n", guest, "route", "add", "default", "via", "10.99.2.1"},
		{"ip", "netns", "exec", router, "sysctl", "-qw", "net.ipv4.ip_forward=1"},
	} {
		runOrSkipTest(t, command[0], command[1:]...)
	}

	everywhere := []string{"0.0.0.0/0", "::/0"}
	open := vm.FirewallConfiguration{
		Enabled:  true,
		Inbound:  []vm.FirewallRule{{Protocol: vm.FirewallProtocolICMP, CIDRs: everywhere}},
		Outbound: []vm.FirewallRule{{Protocol: vm.FirewallProtocolAny, CIDRs: everywhere}},
	}
	if err := ensureFirewall(context.Background(), router, open); err != nil {
		t.Fatal(err)
	}

	ping := exec.Command("ip", "netns", "exec", client, "ping", "-c", "10", "-i", "0.2", "-W", "1", "10.99.2.2")
	var output strings.Builder
	ping.Stdout = &output
	if err := ping.Start(); err != nil {
		t.Fatal(err)
	}
	time.Sleep(700 * time.Millisecond)
	closed := open
	closed.Inbound = nil
	if err := ensureFirewall(context.Background(), router, closed); err != nil {
		t.Fatal(err)
	}
	_ = ping.Wait()

	if !strings.Contains(output.String(), "10 packets transmitted, ") || strings.Contains(output.String(), ", 10 received") {
		t.Fatalf("the running ping passed the removed rule:\n%s", output.String())
	}
	if reply, err := exec.Command("ip", "netns", "exec", guest, "ping", "-c", "2", "-W", "1", "10.99.1.1").CombinedOutput(); err != nil {
		t.Fatalf("the firewall dropped the replies to an outbound ping: %v\n%s", err, reply)
	}
}
