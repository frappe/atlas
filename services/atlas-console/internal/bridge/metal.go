package bridge

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"time"

	"github.com/coder/websocket"

	"github.com/frappe/atlas/services/atlas-console/internal/protocol"
)

const (
	metalOpenTimeout = 10 * time.Second

	// reconnectTimeout is how long a session waits for the next metald. A host
	// upgrade restarts metald in a few seconds.
	reconnectTimeout  = 60 * time.Second
	reconnectInterval = time.Second

	// sshSessionHeader names the SSH session in the upgrade response of metald.
	// The session query parameter resumes the same shell.
	sshSessionHeader = "Metal-Console-Session"
)

// MetalClient opens VM consoles with the Atlas client certificate.
type MetalClient struct {
	httpClient *http.Client
}

// NewMetalClient loads ca.crt, atlas.crt and atlas.key from directory.
func NewMetalClient(directory string) (*MetalClient, error) {
	certificate, err := tls.LoadX509KeyPair(filepath.Join(directory, "atlas.crt"), filepath.Join(directory, "atlas.key"))
	if err != nil {
		return nil, fmt.Errorf("load the Atlas client certificate: %w", err)
	}
	authority, err := os.ReadFile(filepath.Join(directory, "ca.crt"))
	if err != nil {
		return nil, fmt.Errorf("load the Metal certificate authority: %w", err)
	}
	authorities := x509.NewCertPool()
	if !authorities.AppendCertsFromPEM(authority) {
		return nil, errors.New("ca.crt holds no certificate")
	}

	transport := &http.Transport{TLSClientConfig: &tls.Config{
		MinVersion:   tls.VersionTLS12,
		RootCAs:      authorities,
		Certificates: []tls.Certificate{certificate},
	}}

	return &MetalClient{httpClient: &http.Client{Transport: transport, Timeout: metalOpenTimeout}}, nil
}

// open connects to one console. It also returns the URL that resumes the same console.
func (c *MetalClient) open(ctx context.Context, consoleURL *url.URL) (*websocket.Conn, *url.URL, error) {
	connection, response, err := websocket.Dial(ctx, consoleURL.String(), &websocket.DialOptions{HTTPClient: c.httpClient})
	if err != nil {
		return nil, nil, err
	}
	connection.SetReadLimit(protocol.MaximumOutputBytes)

	resumeURL := *consoleURL
	if sessionID := response.Header.Get(sshSessionHeader); sessionID != "" {
		query := resumeURL.Query()
		query.Set("session", sessionID)
		resumeURL.RawQuery = query.Encode()
	}

	return connection, &resumeURL, nil
}

// reopen connects to the console again after a metald restart.
func (c *MetalClient) reopen(ctx context.Context, resumeURL *url.URL) (*websocket.Conn, error) {
	ctx, cancel := context.WithTimeout(ctx, reconnectTimeout)
	defer cancel()

	for {
		connection, _, err := c.open(ctx, resumeURL)
		if err == nil {
			return connection, nil
		}

		select {
		case <-ctx.Done():
			return nil, err
		case <-time.After(reconnectInterval):
		}
	}
}
