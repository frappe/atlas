package network

import (
	"crypto/tls"
	"crypto/x509"
	"fmt"
	"net"
	"net/netip"
	"slices"
)

// MigrationPeers admits migration connections from the saved WireGuard peers.
type MigrationPeers struct {
	statePath string
}

// NewMigrationPeers reads the peers that the WireGuard manager saves at statePath.
func NewMigrationPeers(statePath string) MigrationPeers {
	return MigrationPeers{statePath: statePath}
}

// ServerTLS adds the peer check to base, which must require a client certificate.
func (peers MigrationPeers) ServerTLS(base *tls.Config) *tls.Config {
	server := base.Clone()
	server.GetConfigForClient = func(hello *tls.ClientHelloInfo) (*tls.Config, error) {
		source, err := netip.ParseAddrPort(hello.Conn.RemoteAddr().String())
		if err != nil {
			return nil, fmt.Errorf("read the migration client address: %w", err)
		}
		connection := base.Clone()
		connection.VerifyPeerCertificate = func(_ [][]byte, verifiedChains [][]*x509.Certificate) error {
			return peers.Verify(source.Addr().Unmap(), verifiedChains[0][0])
		}
		return connection, nil
	}
	return server
}

// Verify accepts the mesh or private address of a peer that may migrate, when its certificate lists that address.
func (peers MigrationPeers) Verify(source netip.Addr, certificate *x509.Certificate) error {
	saved, err := loadWireGuardPeers(peers.statePath)
	if err != nil {
		return fmt.Errorf("load the migration peers: %w", err)
	}
	index := slices.IndexFunc(saved, func(peer WireGuardPeer) bool { return peer.hasAddress(source) })
	if index < 0 || !saved[index].IsMigrationAllowed() {
		return fmt.Errorf("%s is not a migration peer", source)
	}
	if !slices.ContainsFunc(certificate.IPAddresses, func(address net.IP) bool {
		listed, ok := netip.AddrFromSlice(address)
		return ok && listed.Unmap() == source
	}) {
		return fmt.Errorf("the certificate of %s does not list %s", certificate.Subject.CommonName, source)
	}
	return nil
}

// IsMigrationAllowed reports whether the peer may migrate. A sync without the field allows it.
func (peer WireGuardPeer) IsMigrationAllowed() bool {
	return peer.MigrationAllowed == nil || *peer.MigrationAllowed
}

func (peer WireGuardPeer) hasAddress(source netip.Addr) bool {
	for _, value := range []string{peer.MeshAddress, peer.PrivateAddress} {
		if address, err := netip.ParseAddr(value); err == nil && address.Unmap() == source {
			return true
		}
	}
	return false
}
