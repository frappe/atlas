package api

import (
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/netip"

	"github.com/labstack/echo/v5"

	"github.com/frappe/atlas/metal/internal/host"
	"github.com/frappe/atlas/metal/internal/network"
	"github.com/frappe/atlas/metal/internal/storage"
	"github.com/frappe/atlas/metal/internal/vm"
)

// syncRequest carries the complete controller-owned host state. Every set is
// complete: a missing field is rejected rather than read as an empty set.
type syncRequest struct {
	WireGuardPeers        []wireGuardPeerRequest `json:"wireguard_peers"`
	Images                []imageRequest         `json:"images"`
	PrivilegedVMAddresses []string               `json:"privileged_vm_addresses"`
	// WireGuardGatewayRoutes are the return routes of every active WireGuard gateway.
	WireGuardGatewayRoutes []routeRequest `json:"wireguard_gateway_routes"`
	// Unicast selects the unicast NDP transport. The transport builds its peer set from the WireGuard peers.
	Unicast bool `json:"unicast"`
	// WireGuardTunnelCount is the number of mesh tunnels wg1 to wgN on each host.
	WireGuardTunnelCount int `json:"wireguard_tunnel_count"`
	// StorageOvercommitFactor lets VM disks provision this many times the pool. Omitted means 1, no overcommit.
	StorageOvercommitFactor *float64 `json:"storage_overcommit_factor,omitempty" minimum:"1"`
}

// wireGuardPeerRequest is one desired WireGuard peer.
type wireGuardPeerRequest struct {
	Node              string `json:"node"`
	MeshAddress       string `json:"mesh_address"`
	PublicKey         string `json:"public_key"`
	Address           string `json:"address"`
	PublicAddress     string `json:"public_address"`
	PrivateAddress    string `json:"private_address"`
	PrivateNetworkMAC string `json:"private_network_mac_address"`
	MigrationAllowed  *bool  `json:"is_migration_allowed,omitempty"`
}

// syncResponse returns host capacity and virtual machine state in the same
// exchange as the sync.
type syncResponse struct {
	HostCompatibility *hostCompatibilityResponse `json:"host_compatibility,omitempty"`
	Capacity          capacityResponse           `json:"capacity"`
	// VirtualMachines maps a VM identifier to its last observed state.
	VirtualMachines map[string]virtualMachineStateResponse `json:"virtual_machines"`
	// InvalidVirtualMachines lists the VMs whose records metald cannot read. They are left out of virtual_machines.
	InvalidVirtualMachines []string `json:"invalid_virtual_machines,omitempty"`
	// PrivateNetworkMAC is the MAC of the mesh uplink. It is empty when the mesh is disabled.
	PrivateNetworkMAC string `json:"private_network_mac_address,omitempty"`
}

type hostCompatibilityResponse struct {
	Architecture string `json:"architecture"`
	CPUProfile   string `json:"cpu_profile"`
	CPUVendor    string `json:"cpu_vendor"`
	CPUModel     string `json:"cpu_model"`
	CPUFeatures  string `json:"cpu_features"`
	SnapshotHost string `json:"snapshot_host"`
	TSCKHz       int    `json:"tsc_khz"`
	TSCScaling   bool   `json:"tsc_scaling"`
	// DefaultCPUTemplateError is empty when the host can run the built-in CPU template.
	DefaultCPUTemplateError string `json:"default_cpu_template_error,omitempty"`
	// HasTPM reports a TPM 2.0 that unlocks the data at boot without Atlas.
	HasTPM bool `json:"has_tpm"`
}

// virtualMachineStateResponse is the state of one virtual machine on this host.
type virtualMachineStateResponse struct {
	Status        string `json:"status"`
	LastRequestAt string `json:"last_request_at,omitempty"`
	// SleepState is empty for an awake VM.
	SleepState      string `json:"sleep_state,omitempty"`
	SleepSnapshotID string `json:"sleep_snapshot_id,omitempty"`
}

// capacityResponse is what the controller needs to place the next VM.
type capacityResponse struct {
	TotalCPUMillicores     int `json:"total_cpu_millicores"`
	AvailableCPUMillicores int `json:"available_cpu_millicores"`
	VirtualMachineCount    int `json:"virtual_machine_count"`
	TotalMemoryMiB         int `json:"total_memory_mib"`
	AvailableMemoryMiB     int `json:"available_memory_mib"`
	TotalStorageMiB        int `json:"total_storage_mib"`
	// UsedStorageMiB is the space that pool data uses now. Thin VM disks use less than their size.
	UsedStorageMiB      int `json:"used_storage_mib"`
	AvailableStorageMiB int `json:"available_storage_mib"`
}

// @Summary	Exchange controller and host state
// @Description	Replace the controller-owned host sets and return current host capacity.
// @ID			synchronizeHost
// @Tags		Host synchronization
// @Accept		json
// @Produce	json
// @Param		request	body		syncRequest	true	"Complete controller state"
// @Success	200		{object}	syncResponse
// @Failure	400		{object}	errorResponse
// @Failure	401		{object}	errorResponse
// @Failure	409		{object}	errorResponse
// @Failure	422		{object}	errorResponse
// @Failure	500		{object}	errorResponse
// @Failure	503		{object}	errorResponse
// @Router		/v1/sync [post]
func (s *Server) exchangeControllerState(c *echo.Context) error {
	var request syncRequest
	if err := decodeJSONRequest(c, &request); err != nil {
		return err
	}
	if request.WireGuardPeers == nil {
		return badRequest("wireguard_peers is required")
	}
	if request.Images == nil {
		return badRequest("images is required")
	}
	// A missing field would read as an empty set and clear the whitelist.
	if request.PrivilegedVMAddresses == nil {
		return badRequest("privileged_vm_addresses is required")
	}
	if err := request.validateWireGuardGatewayRoutes(); err != nil {
		return badRequest(err.Error())
	}
	for _, image := range request.Images {
		if err := image.validate(); err != nil {
			return badRequest(err.Error())
		}
		if image.Format == vm.ImageFormatZFSStream {
			return badRequest("cached host images must use raw format")
		}
	}
	if err := request.validateMeshPeers(); err != nil {
		return badRequest(err.Error())
	}
	storageOvercommitFactor, err := request.storageOvercommitFactor()
	if err != nil {
		return badRequest(err.Error())
	}

	result, err := s.hostService.Synchronize(c.Request().Context(), host.DesiredState{
		WireGuardPeers: request.wireGuardPeers(), Images: request.imagePolicies(),
		PrivilegedVirtualMachineAddresses: request.PrivilegedVMAddresses,
		WireGuardGatewayRoutes:            toRouteSpecifications(request.WireGuardGatewayRoutes),
		UnicastEnabled:                    request.Unicast,
		WireGuardTunnelCount:              request.WireGuardTunnelCount,
		StorageOvercommitFactor:           storageOvercommitFactor,
	})
	if err != nil {
		return synchronizationFailure(err)
	}
	return c.JSON(http.StatusOK, syncResponse{
		HostCompatibility:      (*hostCompatibilityResponse)(result.Compatibility),
		Capacity:               capacityResponseFromHost(result.Capacity),
		VirtualMachines:        virtualMachineStateResponses(result.VirtualMachines),
		InvalidVirtualMachines: result.InvalidVirtualMachineIDs,
		PrivateNetworkMAC:      result.PrivateNetworkMAC,
	})
}

// synchronizationFailure keeps a host not-found out of the response. This
// endpoint addresses no resource, so a 404 stops the controller when it must
// try the request again.
func synchronizationFailure(err error) error {
	if errors.Is(err, vm.ErrNotFound) || errors.Is(err, storage.ErrNotFound) {
		unavailable := newAPIError(http.StatusServiceUnavailable, "unavailable", "host state is incomplete")
		return fmt.Errorf("%w: %w", unavailable, err)
	}
	return err
}

// imagePolicies converts the requested images into image policies.
func (request syncRequest) imagePolicies() []vm.Image {
	images := make([]vm.Image, 0, len(request.Images))
	for _, image := range request.Images {
		images = append(images, image.specification())
	}
	return images
}

// validateMeshPeers rejects a peer set that atlas-wg-mesh would refuse. WireGuard
// applies the set before the mesh reads it, so the whole set is checked first.
// storageOvercommitFactor returns the requested factor, or 1 when the controller omits it.
func (request syncRequest) storageOvercommitFactor() (float64, error) {
	if request.StorageOvercommitFactor == nil {
		return 1, nil
	}
	if *request.StorageOvercommitFactor < 1 {
		return 0, errors.New("storage_overcommit_factor must be at least 1")
	}
	return *request.StorageOvercommitFactor, nil
}

func (request syncRequest) validateMeshPeers() error {
	seen := make(map[string]struct{}, 2*len(request.WireGuardPeers))
	for _, peer := range request.WireGuardPeers {
		address, err := netip.ParseAddr(peer.PublicAddress)
		if err != nil || !address.Is4() {
			return fmt.Errorf("peer %q has no public IPv4 address", peer.Node)
		}
		if peer.PrivateAddress != "" {
			privateAddress, err := netip.ParseAddr(peer.PrivateAddress)
			if err != nil || !privateAddress.Is4() {
				return fmt.Errorf("peer %q has an invalid private IPv4 address", peer.Node)
			}
		}
		mac, err := net.ParseMAC(peer.PrivateNetworkMAC)
		if err != nil || len(mac) != 6 || mac[0]&1 == 1 {
			return fmt.Errorf("peer %q has no unicast MAC address", peer.Node)
		}
		for _, value := range []string{peer.PublicAddress, mac.String()} {
			if _, found := seen[value]; found {
				return fmt.Errorf("peer %q repeats %s", peer.Node, value)
			}
			seen[value] = struct{}{}
		}
	}
	return nil
}

// wireGuardPeers converts the requested peers into the network form.
func (request syncRequest) wireGuardPeers() []network.WireGuardPeer {
	peers := make([]network.WireGuardPeer, 0, len(request.WireGuardPeers))
	for _, peer := range request.WireGuardPeers {
		peers = append(peers, network.WireGuardPeer{
			Node:              peer.Node,
			MeshAddress:       peer.MeshAddress,
			PublicKey:         peer.PublicKey,
			Address:           peer.Address,
			PublicAddress:     peer.PublicAddress,
			PrivateAddress:    peer.PrivateAddress,
			PrivateNetworkMAC: peer.PrivateNetworkMAC,
			MigrationAllowed:  peer.MigrationAllowed,
		})
	}
	return peers
}

// capacityResponseFromHost converts host capacity into the response form.
func capacityResponseFromHost(capacity host.Capacity) capacityResponse {
	return capacityResponse{
		TotalCPUMillicores:     capacity.TotalCPUMillicores,
		AvailableCPUMillicores: capacity.AvailableCPUMillicores,
		VirtualMachineCount:    capacity.VirtualMachineCount,
		TotalMemoryMiB:         capacity.TotalMemoryMiB,
		AvailableMemoryMiB:     capacity.AvailableMemoryMiB,
		TotalStorageMiB:        capacity.TotalStorageMiB,
		UsedStorageMiB:         capacity.UsedStorageMiB,
		AvailableStorageMiB:    capacity.AvailableStorageMiB,
	}
}

// virtualMachineStateResponses converts host states into the response form.
func virtualMachineStateResponses(virtualMachines map[string]vm.Information) map[string]virtualMachineStateResponse {
	responses := make(map[string]virtualMachineStateResponse, len(virtualMachines))
	for identifier, information := range virtualMachines {
		response := virtualMachineStateResponse{
			Status:        string(information.State),
			LastRequestAt: formatRFC3339(information.LastRequestAt),
			SleepState:    string(information.SleepState),
		}
		if information.SleepSnapshot != nil {
			response.SleepSnapshotID = information.SleepSnapshot.ID
		}
		responses[identifier] = response
	}
	return responses
}

// validateWireGuardGatewayRoutes requires the complete set of IPv6 routes via gateway mesh addresses.
func (request syncRequest) validateWireGuardGatewayRoutes() error {
	// A missing field would read as an empty set and remove every return route.
	if request.WireGuardGatewayRoutes == nil {
		return fmt.Errorf("wireguard_gateway_routes is required")
	}
	destinations := make(map[string]bool, len(request.WireGuardGatewayRoutes))
	for _, route := range request.WireGuardGatewayRoutes {
		if err := route.validate(); err != nil {
			return fmt.Errorf("wireguard_gateway_routes: %w", err)
		}
		if route.Via == vm.RouteViaHost {
			return fmt.Errorf("wireguard_gateway_routes destination %s must use a gateway mesh address", route.Destination)
		}
		if destinations[route.Destination] {
			return fmt.Errorf("wireguard_gateway_routes destination %s is listed twice", route.Destination)
		}
		destinations[route.Destination] = true
	}
	return nil
}
