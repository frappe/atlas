package public_test

import (
	"bufio"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"encoding/pem"
	"fmt"
	"io"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/coder/websocket"

	"github.com/frappe/atlas/services/atlas-console/internal/bridge"
	"github.com/frappe/atlas/services/atlas-console/internal/public"
)

const domain = "atlas-console.example.test"

// region is one Atlas region: Redis, a Metal host, the bridge and the public server.
type region struct {
	address string
	redis   *fakeRedis
	metal   *fakeMetal
}

func newRegion(t *testing.T) *region {
	t.Helper()
	certificate, directory := newCertificate(t)
	redis := newFakeRedis(t)
	metal := newFakeMetal(t, certificate)

	client, err := bridge.NewMetalClient(directory)
	if err != nil {
		t.Fatal(err)
	}
	socket := filepath.Join(t.TempDir(), "console.sock")
	serve(t, listen(t, "unix", socket), bridge.New(bridge.NewTicketStore(redis.address, "atlas.test"), client))

	server, err := public.NewServer(domain, socket)
	if err != nil {
		t.Fatal(err)
	}
	listener := listen(t, "tcp4", "127.0.0.1:0")
	serve(t, listener, server)

	return &region{address: listener.Addr().String(), redis: redis, metal: metal}
}

// issueTicket stores a ticket for one VM, as the Atlas app does.
func (r *region) issueTicket(name, virtualMachine string) string {
	ticket := name + strings.Repeat("0", 256-len(name))
	r.redis.set("atlas:console:token:atlas.test:"+ticket,
		fmt.Sprintf(`{"url": "wss://%s/v1/vms/%s/console?mode=ssh"}`, r.metal.address, virtualMachine))

	return ticket
}

// dial opens the public WebSocket from a page with this origin, as nginx passes it on.
func (r *region) dial(t *testing.T, origin, address string) (*websocket.Conn, *http.Response, error) {
	t.Helper()
	header := http.Header{"X-Real-Ip": {address}}
	if origin != "" {
		header.Set("Origin", origin)
	}

	connection, response, err := websocket.Dial(t.Context(), "ws://"+r.address+"/console", &websocket.DialOptions{HTTPHeader: header})
	if err == nil {
		t.Cleanup(func() { _ = connection.CloseNow() })
	}

	return connection, response, err
}

// open sends a ticket from the console page.
func (r *region) open(t *testing.T, ticket string) *websocket.Conn {
	t.Helper()
	browser, _, err := r.dial(t, "https://"+domain, "192.0.2.1")
	if err != nil {
		t.Fatal(err)
	}
	send(t, browser, websocket.MessageText, ticket)

	return browser
}

// fakeRedis keeps string keys and answers GET and GETDEL.
type fakeRedis struct {
	address string
	mutex   sync.Mutex
	values  map[string]string
}

func newFakeRedis(t *testing.T) *fakeRedis {
	listener := listen(t, "tcp4", "127.0.0.1:0")
	redis := &fakeRedis{address: listener.Addr().String(), values: map[string]string{}}
	go func() {
		for {
			connection, err := listener.Accept()
			if err != nil {
				return
			}
			go redis.answer(connection)
		}
	}()

	return redis
}

func (r *fakeRedis) set(key, value string) {
	r.mutex.Lock()
	defer r.mutex.Unlock()
	r.values[key] = value
}

func (r *fakeRedis) answer(connection net.Conn) {
	defer connection.Close()
	var fields []string
	scanner := bufio.NewScanner(connection)
	for len(fields) < 5 && scanner.Scan() {
		fields = append(fields, scanner.Text())
	}
	if len(fields) < 5 {
		return
	}

	r.mutex.Lock()
	defer r.mutex.Unlock()
	command, key := fields[2], fields[4]
	value, ok := r.values[key]
	if !ok {
		_, _ = io.WriteString(connection, "$-1\r\n")
		return
	}
	if command == "GETDEL" {
		delete(r.values, key)
	}
	_, _ = fmt.Fprintf(connection, "$%d\r\n%s\r\n", len(value), value)
}

// fakeMetal echoes terminal bytes and reports each other event, such as "open vm-1" or "size {...}".
type fakeMetal struct {
	address  string
	events   chan string
	mutex    sync.Mutex
	consoles []*websocket.Conn
}

func newFakeMetal(t *testing.T, certificate tls.Certificate) *fakeMetal {
	metal := &fakeMetal{events: make(chan string, 100)}
	server := httptest.NewUnstartedServer(metal)
	authorities := x509.NewCertPool()
	authorities.AddCert(certificate.Leaf)
	server.TLS = &tls.Config{
		Certificates: []tls.Certificate{certificate},
		ClientAuth:   tls.RequireAndVerifyClientCert,
		ClientCAs:    authorities,
	}
	server.StartTLS()
	t.Cleanup(server.Close)
	metal.address = server.Listener.Addr().String()

	return metal
}

func (m *fakeMetal) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Metal-Console-Session", "session-1")
	console, err := websocket.Accept(w, r, nil)
	if err != nil {
		return
	}
	defer console.CloseNow()

	m.mutex.Lock()
	m.consoles = append(m.consoles, console)
	m.mutex.Unlock()
	m.events <- "open " + strings.Split(r.URL.Path, "/")[3] + " " + r.URL.Query().Get("session")

	for {
		messageType, data, err := console.Read(r.Context())
		if err != nil {
			m.events <- "close"
			return
		}
		if messageType == websocket.MessageText {
			m.events <- "size " + string(data)
			continue
		}
		_ = console.Write(r.Context(), websocket.MessageBinary, data)
	}
}

// restart closes the consoles with the code that metald sends when it stops.
func (m *fakeMetal) restart() {
	m.mutex.Lock()
	defer m.mutex.Unlock()
	for _, console := range m.consoles {
		_ = console.Close(websocket.StatusServiceRestart, "metald restarts")
	}
	m.consoles = nil
}

// waitFor skips other events until this one arrives.
func (m *fakeMetal) waitFor(t *testing.T, want string) {
	t.Helper()
	timeout := time.After(10 * time.Second)
	for {
		select {
		case event := <-m.events:
			if event == want {
				return
			}
		case <-timeout:
			t.Fatalf("Metal did not report %q", want)
		}
	}
}

// newCertificate returns a certificate that is its own authority, and a directory with the bridge files.
func newCertificate(t *testing.T) (tls.Certificate, string) {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	template := &x509.Certificate{
		SerialNumber:          big.NewInt(1),
		NotAfter:              time.Now().Add(time.Hour),
		IPAddresses:           []net.IP{net.IPv4(127, 0, 0, 1)},
		IsCA:                  true,
		BasicConstraintsValid: true,
	}
	der, err := x509.CreateCertificate(rand.Reader, template, template, key.Public(), key)
	if err != nil {
		t.Fatal(err)
	}
	keyBytes, err := x509.MarshalPKCS8PrivateKey(key)
	if err != nil {
		t.Fatal(err)
	}

	directory := t.TempDir()
	certificatePEM := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})
	keyPEM := pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: keyBytes})
	for name, content := range map[string][]byte{"ca.crt": certificatePEM, "atlas.crt": certificatePEM, "atlas.key": keyPEM} {
		if err := os.WriteFile(filepath.Join(directory, name), content, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	certificate, err := tls.X509KeyPair(certificatePEM, keyPEM)
	if err != nil {
		t.Fatal(err)
	}

	return certificate, directory
}

func listen(t *testing.T, network, address string) net.Listener {
	t.Helper()
	listener, err := net.Listen(network, address)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = listener.Close() })

	return listener
}

func serve(t *testing.T, listener net.Listener, handler http.Handler) {
	server := &http.Server{Handler: handler}
	go func() { _ = server.Serve(listener) }()
	t.Cleanup(func() { _ = server.Close() })
}

func send(t *testing.T, connection *websocket.Conn, messageType websocket.MessageType, data string) {
	t.Helper()
	if err := connection.Write(t.Context(), messageType, []byte(data)); err != nil {
		t.Fatal(err)
	}
}
