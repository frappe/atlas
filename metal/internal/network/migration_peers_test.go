package network

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"math/big"
	"net"
	"net/netip"
	"os"
	"path/filepath"
	"testing"
	"time"
)

const savedMigrationPeers = `[
	{"node": "host-a", "mesh_address": "fdab::a", "private_address": "10.1.0.3", "is_migration_allowed": true},
	{"node": "host-b", "mesh_address": "fdab::b", "private_address": "10.1.0.4"},
	{"node": "host-c", "mesh_address": "fdab::c", "private_address": "10.1.0.5", "is_migration_allowed": false}
]`

func TestMigrationPeersAdmitOnlyAnAllowedPeerAtAnAddressOfItsCertificate(t *testing.T) {
	peers := writeMigrationPeers(t, savedMigrationPeers)
	hostA := []string{"fdab::a", "10.1.0.3", "203.0.113.3"}
	hostC := []string{"fdab::c", "10.1.0.5", "203.0.113.5"}

	tests := []struct {
		name        string
		source      string
		certificate []string
		allowed     bool
	}{
		{"allowed peer on the mesh", "fdab::a", hostA, true},
		{"allowed peer on the private network", "10.1.0.3", hostA, true},
		{"peer from a sync without the field", "10.1.0.4", []string{"fdab::b", "10.1.0.4"}, true},
		{"peer that may not migrate", "10.1.0.5", hostC, false},
		{"address of no peer", "10.1.0.250", []string{"10.1.0.250"}, false},
		{"address of another peer", "10.1.0.3", hostC, false},
		{"public address of an allowed peer", "203.0.113.3", hostA, false},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			err := peers.Verify(netip.MustParseAddr(test.source), &x509.Certificate{IPAddresses: parseIPs(test.certificate)})
			if (err == nil) != test.allowed {
				t.Fatalf("Verify(%s) = %v, want allowed %t", test.source, err, test.allowed)
			}
		})
	}
}

func TestMigrationPeersRefuseEveryoneBeforeTheFirstSync(t *testing.T) {
	peers := NewMigrationPeers(filepath.Join(t.TempDir(), "wireguard-peers.json"))

	if err := peers.Verify(netip.MustParseAddr("10.1.0.3"), &x509.Certificate{IPAddresses: parseIPs([]string{"10.1.0.3"})}); err == nil {
		t.Fatal("a host without saved peers must refuse")
	}
}

func TestMigrationServerTLSChecksTheConnectionAddress(t *testing.T) {
	server, client := migrationTLSPair(t, "127.0.0.1")

	tests := []struct {
		name    string
		saved   string
		allowed bool
	}{
		{"allowed peer", `[{"node": "host-a", "mesh_address": "fdab::a", "private_address": "127.0.0.1"}]`, true},
		{"peer that may not migrate", `[{"node": "host-a", "mesh_address": "fdab::a", "private_address": "127.0.0.1", "is_migration_allowed": false}]`, false},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			listener, err := tls.Listen("tcp", "127.0.0.1:0", writeMigrationPeers(t, test.saved).ServerTLS(server))
			if err != nil {
				t.Fatal(err)
			}
			defer listener.Close()
			accepted := make(chan error, 1)
			go func() {
				connection, err := listener.Accept()
				if err != nil {
					accepted <- err
					return
				}
				defer connection.Close()
				accepted <- connection.(*tls.Conn).Handshake()
			}()

			connection, err := tls.Dial("tcp", listener.Addr().String(), client)
			if err == nil {
				connection.Close()
			}
			if handshakeError := <-accepted; (handshakeError == nil) != test.allowed {
				t.Fatalf("server handshake = %v, want allowed %t", handshakeError, test.allowed)
			}
		})
	}
}

func writeMigrationPeers(t *testing.T, contents string) MigrationPeers {
	t.Helper()
	path := filepath.Join(t.TempDir(), "wireguard-peers.json")
	if err := os.WriteFile(path, []byte(contents), 0o600); err != nil {
		t.Fatal(err)
	}
	return NewMigrationPeers(path)
}

func parseIPs(values []string) []net.IP {
	addresses := make([]net.IP, 0, len(values))
	for _, value := range values {
		addresses = append(addresses, net.ParseIP(value))
	}
	return addresses
}

func migrationTLSPair(t *testing.T, address string) (*tls.Config, *tls.Config) {
	t.Helper()
	authorityKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	authorityTemplate := &x509.Certificate{
		SerialNumber:          big.NewInt(1),
		Subject:               pkix.Name{CommonName: "test authority"},
		NotBefore:             time.Now().Add(-time.Hour),
		NotAfter:              time.Now().Add(time.Hour),
		IsCA:                  true,
		BasicConstraintsValid: true,
		KeyUsage:              x509.KeyUsageCertSign,
	}
	authorityDER, err := x509.CreateCertificate(rand.Reader, authorityTemplate, authorityTemplate, &authorityKey.PublicKey, authorityKey)
	if err != nil {
		t.Fatal(err)
	}
	authority, err := x509.ParseCertificate(authorityDER)
	if err != nil {
		t.Fatal(err)
	}

	nodeKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	nodeTemplate := &x509.Certificate{
		SerialNumber: big.NewInt(2),
		Subject:      pkix.Name{CommonName: "host-a"},
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().Add(time.Hour),
		IPAddresses:  parseIPs([]string{address}),
		KeyUsage:     x509.KeyUsageDigitalSignature,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth, x509.ExtKeyUsageClientAuth},
	}
	nodeDER, err := x509.CreateCertificate(rand.Reader, nodeTemplate, authority, &nodeKey.PublicKey, authorityKey)
	if err != nil {
		t.Fatal(err)
	}

	pool := x509.NewCertPool()
	pool.AddCert(authority)
	certificate := tls.Certificate{Certificate: [][]byte{nodeDER}, PrivateKey: nodeKey}
	server := &tls.Config{Certificates: []tls.Certificate{certificate}, ClientCAs: pool, ClientAuth: tls.RequireAndVerifyClientCert, MinVersion: tls.VersionTLS13}
	client := &tls.Config{Certificates: []tls.Certificate{certificate}, RootCAs: pool, ServerName: address, MinVersion: tls.VersionTLS13}
	return server, client
}
