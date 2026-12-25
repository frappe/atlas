package vm

import (
	"slices"
	"testing"
)

func TestSleepingIsNotAVirtualMachineState(t *testing.T) {
	if isObservedState(State("sleeping")) || IsDesiredState(State("sleeping")) {
		t.Error("sleeping must not be a virtual machine state")
	}
}

func TestRoutesDecideHostPaths(t *testing.T) {
	network := NetworkConfiguration{
		WireGuardMeshIPv6: "fdaa:1::7",
		Routes: []Route{
			{Destination: "0.0.0.0/0", Via: RouteViaHost},
			{Destination: "2000::/3", Via: "fdaa:1::56"},
		},
	}

	if !network.HasNetworkAttachment() || !network.HasIPv4HostRoute() {
		t.Fatal("an attached VM with an IPv4 host route must report both")
	}
	if network.HasIPv6HostRoute() {
		t.Fatal("a gateway route must not count as an IPv6 host route")
	}
	if got := network.RoutesViaGateway(); !slices.Equal(got, []Route{{Destination: "2000::/3", Via: "fdaa:1::56"}}) {
		t.Fatalf("gateway routes = %v", got)
	}
}

func TestEmptyNetworkHasNoAttachment(t *testing.T) {
	if (NetworkConfiguration{}).HasNetworkAttachment() {
		t.Fatal("an empty network must not have an attachment")
	}
}

func TestOnlyOneAddressIsAPublicIPv6Address(t *testing.T) {
	if !(NetworkConfiguration{PublicIPv6: "2001:db8::7/128"}).HasPublicIPv6Address() {
		t.Fatal("a /128 must be a public IPv6 address")
	}
	if (NetworkConfiguration{PublicIPv6: "2001:db8::/64"}).HasPublicIPv6Address() {
		t.Fatal("a /64 must stay a routed block")
	}
}

// TestVirtualCPUCountRoundsMillicoresUp checks that a fractional CPU share becomes one more vCPU,
// and that a VM record and its information give the same count.
func TestVirtualCPUCountRoundsMillicoresUp(t *testing.T) {
	for _, testCase := range []struct {
		cpuMillicores int
		want          int
	}{
		{100, 1},
		{999, 1},
		{1000, 1},
		{1001, 2},
		{32000, 32},
	} {
		specification := Specification{CPUMillicores: testCase.cpuMillicores}
		if got := specification.VirtualCPUCount(); got != testCase.want {
			t.Errorf("VirtualCPUCount(%d) = %d, want %d", testCase.cpuMillicores, got, testCase.want)
		}
		information := Information{CPUMillicores: testCase.cpuMillicores}
		if got := information.VirtualCPUCount(); got != testCase.want {
			t.Errorf("Information.VirtualCPUCount(%d) = %d, want %d", testCase.cpuMillicores, got, testCase.want)
		}
	}
}

// TestOnlyWholeSteadyVMsHaveDedicatedCPUs checks that a VM gets CPUs of its own only with whole
// CPUs, no burst and no idle sleep; fractional, burstable and sleepy VMs share a pool. A sleepy VM
// stays shared while it is awake, because the class comes from its configuration, not its state.
func TestOnlyWholeSteadyVMsHaveDedicatedCPUs(t *testing.T) {
	for _, testCase := range []struct {
		name        string
		information Information
		want        bool
	}{
		{"whole CPUs", Information{CPUMillicores: 2000}, true},
		{"fractional CPU", Information{CPUMillicores: 1500}, false},
		{"burstable", Information{CPUMillicores: 2000, CPUBurst: CPUBurst{IsBurstable: true, BaselineCPUMillicores: 400}}, false},
		{"sleepy and asleep", Information{CPUMillicores: 2000, SleepAfterIdleSeconds: 300, State: StateStopped, SleepState: SleepStateSleeping}, false},
		{"sleepy and awake", Information{CPUMillicores: 2000, SleepAfterIdleSeconds: 300, State: StateRunning}, false},
	} {
		if got := testCase.information.HasDedicatedCPUs(); got != testCase.want {
			t.Errorf("%s: HasDedicatedCPUs() = %t, want %t", testCase.name, got, testCase.want)
		}
	}
}

// TestIsUsingComputeFollowsSleepAndWake checks when a VM holds host CPU and memory as it sleeps and
// wakes: a sleeping VM holds none, a VM that resumes from its saved state holds them once its unit
// runs, and a VM that wakes by cold boot holds them from the moment it is marked awake.
func TestIsUsingComputeFollowsSleepAndWake(t *testing.T) {
	for _, testCase := range []struct {
		name        string
		information Information
		want        bool
	}{
		{"running", Information{State: StateRunning, DesiredState: StateRunning}, true},
		{"the network of a host process", Information{State: StateRunning, DesiredState: StateRunning, IsInterface: true}, false},
		{"paused", Information{State: StatePaused, DesiredState: StatePaused}, true},
		{"booting", Information{State: StateCreated, DesiredState: StateRunning}, true},
		{"stopped on request", Information{State: StateStopped, DesiredState: StateStopped}, false},
		{"asleep, waiting for traffic", Information{State: StateStopped, DesiredState: StateRunning, SleepState: SleepStateSleeping}, false},
		{"in deep sleep", Information{State: StateStopped, DesiredState: StateRunning, SleepState: SleepStateDeepSleeping}, false},
		{"in a coma", Information{State: StateStopped, DesiredState: StateRunning, SleepState: SleepStateComa}, false},
		{"resumed from its saved state, not yet marked awake", Information{State: StateRunning, DesiredState: StateRunning, SleepState: SleepStateSleeping}, true},
		{"waking by cold boot, marked awake before it boots", Information{State: StateStopped, DesiredState: StateRunning, SleepState: SleepStateAwake}, true},
	} {
		if got := testCase.information.IsUsingCompute(); got != testCase.want {
			t.Errorf("%s: IsUsingCompute() = %t, want %t", testCase.name, got, testCase.want)
		}
	}
}

func TestFirewallChangesTheReservation(t *testing.T) {
	first := Specification{Network: NetworkConfiguration{Firewall: FirewallConfiguration{Enabled: false}}}
	second := first
	second.Network.Firewall.Enabled = true

	if first.SameReservation(second) {
		t.Fatal("different firewalls have the same reservation")
	}
}

func TestCloneSpecificationCopiesFirewallRules(t *testing.T) {
	original := Specification{
		Network: NetworkConfiguration{
			Firewall: FirewallConfiguration{
				Inbound: []FirewallRule{{
					Protocol: FirewallProtocolTCP,
					Ports:    "22",
					CIDRs:    []string{"203.0.113.0/24"},
				}},
			},
		},
	}
	cloned := cloneSpecification(original)
	cloned.Network.Firewall.Inbound[0].CIDRs[0] = "198.51.100.0/24"
	cloned.Network.Firewall.Inbound[0].Ports = "443"

	if original.Network.Firewall.Inbound[0].CIDRs[0] != "203.0.113.0/24" {
		t.Fatal("clone shares firewall CIDRs with the source")
	}
	if original.Network.Firewall.Inbound[0].Ports != "22" {
		t.Fatal("clone shares firewall rules with the source")
	}
}

func TestHostReachedDestinationsListIPv6Routes(t *testing.T) {
	network := NetworkConfiguration{Routes: []Route{
		{Destination: "0.0.0.0/0", Via: RouteViaHost},
		{Destination: "2000::/3", Via: RouteViaHost},
		{Destination: "fdac::/16", Via: "fdaa:1::2"},
	}}

	if got := HostReachedDestinations(network); !slices.Equal(got, []string{"2000::/3", "fdac::/16"}) {
		t.Fatalf("destinations = %v", got)
	}
	if got := HostReachedDestinations(NetworkConfiguration{}); len(got) != 0 {
		t.Fatalf("a VM without routes reached %v", got)
	}
}

func TestImageFormatAndBaseRootfsAffectReservation(t *testing.T) {
	base := Specification{Image: Image{
		Name:         "img-1",
		RootfsSHA256: "aaaa",
		KernelSHA256: "bbbb",
		Architecture: "amd64",
	}}
	explicitRaw := base
	explicitRaw.Image.Format = ImageFormatRaw
	if !base.SameReservation(explicitRaw) {
		t.Fatal("omitted format and explicit raw must share one reservation")
	}

	stream := base
	stream.Image.Format = ImageFormatZFSStream
	if base.SameReservation(stream) {
		t.Fatal("raw and zfs-stream must not share one reservation")
	}

	diff := stream
	diff.Image.BaseRootfsSHA256 = "cccc"
	if stream.SameReservation(diff) {
		t.Fatal("full and differential zfs-stream must not share one reservation")
	}

	refreshed := diff.RefreshImageSource(Specification{Image: Image{
		RootfsURL:     "https://storage.example/new-child",
		BaseRootfsURL: "https://storage.example/new-parent",
		KernelURL:     "https://storage.example/new-kernel",
	}})
	if refreshed.Image.BaseRootfsURL != "https://storage.example/new-parent" {
		t.Fatalf("BaseRootfsURL = %q", refreshed.Image.BaseRootfsURL)
	}
}
