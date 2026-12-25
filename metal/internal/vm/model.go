package vm

import (
	"maps"
	"slices"
	"strings"
	"time"
)

// millicoresPerCPU is the CPU share of one vCPU.
const millicoresPerCPU = 1000

// Specification contains the persistent configuration for one VM.
type Specification struct {
	// Kind is empty for a VM, or KindInterface for the network of a host process.
	Kind                  string `json:"kind,omitempty"`
	CPUMillicores         int    `json:"cpu_millicores"`
	MemoryMiB             int    `json:"memory_mib"`
	SleepAfterIdleSeconds int    `json:"sleep_after_idle_seconds,omitempty"`
	CPUBurst
	DiskMiB  int                  `json:"disk_mib"`
	Disk     Disk                 `json:"disk"`
	Image    Image                `json:"image"`
	Network  NetworkConfiguration `json:"network"`
	SSHKeys  []string             `json:"ssh_keys"`
	Hostname string               `json:"hostname"`
	UserData string               `json:"user_data"`
	Metadata map[string]string    `json:"metadata"`
	// RescueImage selects the image for the next cold boot. The VM disk becomes the second drive.
	RescueImage *Image `json:"rescue_image,omitempty"`
}

// KindInterface gives a host process the network of a VM, with no guest, disk or compute.
const KindInterface = "interface"

// IsInterface reports whether the record is the network of a host process.
func (specification Specification) IsInterface() bool {
	return specification.Kind == KindInterface
}

// Compute is the requested compute configuration of one VM.
type Compute struct {
	CPUMillicores         int
	MemoryMiB             int
	SleepAfterIdleSeconds int
	CPUBurst
}

// CPUBurst lets a VM use CPU above its baseline. Like the idle timeout, a change
// applies to a running VM. Omitted fields keep records of other VMs unchanged.
type CPUBurst struct {
	IsBurstable           bool `json:"is_burstable,omitempty"`
	BaselineCPUMillicores int  `json:"baseline_cpu_millicores,omitempty"`
	SlidingWindowMinutes  int  `json:"sliding_window_minutes,omitempty"`
}

// Image format values identify how rootfs artifacts are stored and restored.
const (
	ImageFormatRaw       = "raw"
	ImageFormatZFSStream = "zfs-stream"
)

// NormalizedImageFormat maps an omitted format to ImageFormatRaw.
func NormalizedImageFormat(format string) string {
	if format == "" {
		return ImageFormatRaw
	}
	return format
}

// Image identifies immutable boot files and their transport URLs.
type Image struct {
	Name                        string                       `json:"name"`
	Format                      string                       `json:"format,omitempty"`
	RootfsURL                   string                       `json:"rootfs_url"`
	RootfsSHA256                string                       `json:"rootfs_sha256"`
	BaseRootfsURL               string                       `json:"base_rootfs_url,omitempty"`
	BaseRootfsSHA256            string                       `json:"base_rootfs_sha256,omitempty"`
	KernelURL                   string                       `json:"kernel_url"`
	KernelSHA256                string                       `json:"kernel_sha256"`
	Architecture                string                       `json:"architecture"`
	CacheImage                  bool                         `json:"cache_image"`
	MemorySnapshot              bool                         `json:"memory_snapshot"`
	MemorySnapshotConfiguration *MemorySnapshotConfiguration `json:"memory_snapshot_configuration,omitempty"`
}

// MemorySnapshotConfiguration is the exact shape of a local warm image.
type MemorySnapshotConfiguration struct {
	VirtualCPUCount int `json:"virtual_cpu_count"`
	MemoryMiB       int `json:"memory_mib"`
	DiskMiB         int `json:"disk_mib"`
}

// Disk contains the requested VM disk limits. A zero value is unlimited.
type Disk struct {
	ThroughputMiBps int `json:"throughput_mibps"`
	IOPS            int `json:"iops"`
}

// RouteViaHost sends a destination through the Metal host uplink.
const RouteViaHost = "host"

// Route sends one destination range through the host or through a gateway VM.
// Via is RouteViaHost or the WG Mesh address of a gateway VM.
type Route struct {
	Destination string `json:"destination"`
	Via         string `json:"via"`
}

// IsViaHost reports whether the host uplink carries the route.
func (route Route) IsViaHost() bool {
	return route.Via == RouteViaHost
}

// IsIPv4 reports whether the route destination is an IPv4 prefix.
func (route Route) IsIPv4() bool {
	return !strings.Contains(route.Destination, ":")
}

// NetworkConfiguration contains the requested VM network configuration.
type NetworkConfiguration struct {
	PublicIPv4        string `json:"public_ipv4"`
	WireGuardMeshIPv6 string `json:"wireguard_mesh_ipv6"`
	// Routes send each destination range through the host or a gateway VM. A VM without routes reaches only the mesh.
	Routes []Route `json:"routes,omitempty"`
	// IsNetworkGateway lets this VM send a source address it does not own, so it can carry traffic for other VMs.
	IsNetworkGateway bool `json:"is_network_gateway,omitempty"`
	// IsAccessibleViaWireGuardGateway adds the host's WireGuard gateway return routes to the VM network.
	IsAccessibleViaWireGuardGateway bool `json:"is_accessible_via_wireguard_gateway,omitempty"`
	// PublicIPv6 is a public address or block. The host maps a /128 to the mesh address and routes a larger block into the VM.
	PublicIPv6                    string                `json:"public_ipv6,omitempty"`
	PrivateNetworkThroughputMiBps int                   `json:"private_network_throughput_mibps"`
	PublicNetworkThroughputMiBps  int                   `json:"public_network_throughput_mibps"`
	Firewall                      FirewallConfiguration `json:"firewall"`
}

// Equal reports whether two network configurations contain the same desired values.
func (configuration NetworkConfiguration) Equal(other NetworkConfiguration) bool {
	return configuration.PublicIPv4 == other.PublicIPv4 &&
		slices.Equal(configuration.Routes, other.Routes) &&
		configuration.IsNetworkGateway == other.IsNetworkGateway &&
		configuration.IsAccessibleViaWireGuardGateway == other.IsAccessibleViaWireGuardGateway &&
		configuration.PublicIPv6 == other.PublicIPv6 &&
		configuration.WireGuardMeshIPv6 == other.WireGuardMeshIPv6 &&
		configuration.PrivateNetworkThroughputMiBps == other.PrivateNetworkThroughputMiBps &&
		configuration.PublicNetworkThroughputMiBps == other.PublicNetworkThroughputMiBps &&
		configuration.Firewall.Equal(other.Firewall)
}

// HasNetworkAttachment reports whether the VM has a mesh network attachment.
func (configuration NetworkConfiguration) HasNetworkAttachment() bool {
	return configuration.WireGuardMeshIPv6 != ""
}

// HasIPv4HostRoute reports whether the host carries an IPv4 route.
func (configuration NetworkConfiguration) HasIPv4HostRoute() bool {
	return slices.ContainsFunc(configuration.Routes, func(route Route) bool { return route.IsIPv4() && route.IsViaHost() })
}

// HasIPv6HostRoute reports whether the host carries an IPv6 route.
func (configuration NetworkConfiguration) HasIPv6HostRoute() bool {
	return slices.ContainsFunc(configuration.Routes, func(route Route) bool { return !route.IsIPv4() && route.IsViaHost() })
}

// HasPublicIPv6Address reports whether PublicIPv6 is one mapped address.
func (configuration NetworkConfiguration) HasPublicIPv6Address() bool {
	return strings.HasSuffix(configuration.PublicIPv6, "/128")
}

// RoutesViaGateway returns routes that a gateway VM carries.
func (configuration NetworkConfiguration) RoutesViaGateway() []Route {
	var routes []Route
	for _, route := range configuration.Routes {
		if !route.IsViaHost() {
			routes = append(routes, route)
		}
	}
	return routes
}

// SameReservation reports whether two specifications reserve the same VM. It
// ignores signed image URLs, which can rotate without changing the reservation.
func (specification Specification) SameReservation(other Specification) bool {
	return specification.CPUMillicores == other.CPUMillicores &&
		specification.MemoryMiB == other.MemoryMiB &&
		specification.SleepAfterIdleSeconds == other.SleepAfterIdleSeconds &&
		specification.CPUBurst == other.CPUBurst &&
		specification.DiskMiB == other.DiskMiB &&
		specification.Disk == other.Disk &&
		specification.Image.Name == other.Image.Name &&
		NormalizedImageFormat(specification.Image.Format) == NormalizedImageFormat(other.Image.Format) &&
		strings.EqualFold(specification.Image.RootfsSHA256, other.Image.RootfsSHA256) &&
		strings.EqualFold(specification.Image.BaseRootfsSHA256, other.Image.BaseRootfsSHA256) &&
		strings.EqualFold(specification.Image.KernelSHA256, other.Image.KernelSHA256) &&
		specification.Image.Architecture == other.Image.Architecture &&
		specification.Network.Equal(other.Network) &&
		slices.Equal(specification.SSHKeys, other.SSHKeys) &&
		specification.Hostname == other.Hostname &&
		specification.UserData == other.UserData &&
		maps.Equal(specification.Metadata, other.Metadata)
}

// VirtualCPUCount returns the integer CPU count that Firecracker exposes to the guest.
func (specification Specification) VirtualCPUCount() int {
	return virtualCPUCount(specification.CPUMillicores)
}

// virtualCPUCount rounds millicores up to whole vCPUs.
func virtualCPUCount(cpuMillicores int) int {
	count := cpuMillicores / millicoresPerCPU
	if cpuMillicores%millicoresPerCPU != 0 {
		count++
	}
	return count
}

// RefreshImageSource replaces image URLs and caching intent so a retry can use
// fresh signed URLs without changing the reservation.
func (specification Specification) RefreshImageSource(other Specification) Specification {
	specification.Image.RootfsURL = other.Image.RootfsURL
	specification.Image.BaseRootfsURL = other.Image.BaseRootfsURL
	specification.Image.KernelURL = other.Image.KernelURL
	specification.Image.CacheImage = other.Image.CacheImage
	specification.Image.MemorySnapshot = other.Image.MemorySnapshot
	specification.Image.MemorySnapshotConfiguration = other.Image.MemorySnapshotConfiguration
	return specification
}

// State is a virtual machine condition.
type State string

const (
	// StateUnknown means the runtime has not been inspected yet.
	StateUnknown State = "unknown"
	// StateCreated means the guest exists but has not started.
	StateCreated State = "created"
	// StateRunning means the guest is executing.
	StateRunning State = "running"
	// StatePaused means the guest is resident but not executing.
	StatePaused State = "paused"
	// StateStopped means the guest is not running and can start again.
	StateStopped State = "stopped"
	// StateFailed means the runtime stopped the guest unexpectedly.
	StateFailed State = "failed"
	// StateDestroyed means every host resource is released.
	StateDestroyed State = "destroyed"
)

// SleepState says where Metal keeps the saved state of a Sleepy VM. It is
// separate from State, which stays stopped while the VM sleeps.
type SleepState string

const (
	// SleepStateAwake means the VM has no saved state to restore.
	SleepStateAwake SleepState = ""
	// SleepStateSleeping means the saved memory stays on the host.
	SleepStateSleeping SleepState = "sleeping"
	// SleepStateDeepSleeping means the saved memory is in object storage.
	SleepStateDeepSleeping SleepState = "deep-sleeping"
	// SleepStateComa means the saved memory and the disk are in object storage.
	SleepStateComa SleepState = "coma"
)

// IsDesiredState reports whether state is a valid requested state.
func IsDesiredState(state State) bool {
	switch state {
	case StateRunning, StateStopped, StatePaused, StateDestroyed:
		return true
	default:
		return false
	}
}

// isObservedState reports whether state is one a runtime can report.
func isObservedState(state State) bool {
	switch state {
	case StateUnknown, StateCreated, StateRunning, StatePaused, StateStopped, StateFailed, StateDestroyed:
		return true
	default:
		return false
	}
}

// Information describes a virtual machine.
type Information struct {
	IsInterface                     bool
	IsInRescueMode                  bool
	IsRescueModeEnabled             bool
	ID                              string
	State                           State
	DesiredState                    State
	SleepState                      SleepState
	SleepSnapshot                   *SleepSnapshotStatus
	LastRequestAt                   time.Time
	Error                           *PublicOperationError
	CPUMillicores                   int
	MemoryMiB                       int
	DiskMiB                         int
	DiskUsedMiB                     int
	DiskThroughputMiBps             int
	DiskIOPS                        int
	Image                           Image
	SSHKeys                         []string
	Hostname                        string
	Metadata                        map[string]string
	SleepAfterIdleSeconds           int
	CPUBurst                        CPUBurst
	MAC                             string
	PublicIPv4                      string
	WireGuardMeshIPv6               string
	Routes                          []Route
	IsNetworkGateway                bool
	IsAccessibleViaWireGuardGateway bool
	PublicIPv6                      string
	PrivateNetworkThroughputMiBps   int
	PublicNetworkThroughputMiBps    int
	Firewall                        FirewallConfiguration
	DesiredGeneration               uint64
	DesiredRestartGeneration        uint64
	ObservedGeneration              uint64
	ObservedRestartGeneration       uint64
	Phase                           string
	OperationID                     string
	OperationStartedAt              time.Time
	UpdatedAt                       time.Time
}

// IsUsingCompute reports whether a VM holds, or is about to hold, its CPU and memory.
// A guest touches its memory lazily, so the host reports less than it holds.
func (information Information) IsUsingCompute() bool {
	switch {
	case information.IsInterface:
		return false
	case information.State == StateRunning || information.State == StatePaused:
		return true
	case information.SleepState != SleepStateAwake:
		// A sleeping VM is stopped and frees its CPU and memory.
		return false
	default:
		return information.DesiredState == StateRunning || information.DesiredState == StatePaused
	}
}

// CommittedCPUMillicores is the CPU that the host promises the VM.
func (information Information) CommittedCPUMillicores() int {
	if information.CPUBurst.IsBurstable {
		// The limiter holds a busy burstable VM to its baseline.
		return information.CPUBurst.BaselineCPUMillicores
	}

	return information.CPUMillicores
}

// HasDedicatedCPUs reports whether the VM gets CPUs of its own: whole CPUs, no burst and no idle sleep.
// Other VMs share a pool of CPUs.
func (information Information) HasDedicatedCPUs() bool {
	// The class follows the configuration, not the state, so a sleepy VM stays shared while awake.
	return information.CPUMillicores%millicoresPerCPU == 0 &&
		!information.CPUBurst.IsBurstable &&
		information.SleepAfterIdleSeconds == 0
}

// VirtualCPUCount returns the integer CPU count that Firecracker exposes to the guest.
func (information Information) VirtualCPUCount() int {
	return virtualCPUCount(information.CPUMillicores)
}

// PublicOperationError contains safe reconciliation error data.
type PublicOperationError struct {
	Code      string
	Message   string
	UpdatedAt time.Time
}

// HostReachedDestinations lists the IPv6 destinations that a guest and its
// namespace send to the host. The host uplink or a gateway VM then carries them.
func HostReachedDestinations(network NetworkConfiguration) []string {
	var destinations []string
	for _, route := range network.Routes {
		if !route.IsIPv4() {
			destinations = append(destinations, route.Destination)
		}
	}
	return destinations
}
