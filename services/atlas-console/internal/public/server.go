// Package public serves the console page and carries its messages to the bridge.
//
// It faces the internet behind nginx, so it holds no Atlas or Metal credential.
package public

import (
	"context"
	"embed"
	"io/fs"
	"net"
	"net/http"
)

//go:embed web
var webFiles embed.FS

// securityHeaders lets the page load only its own files. xterm.js writes inline styles.
var securityHeaders = map[string]string{
	"Content-Security-Policy": "default-src 'none'; script-src 'self'; style-src 'self' 'unsafe-inline'; " +
		"connect-src 'self'; base-uri 'none'; form-action 'none'; frame-ancestors 'none'",
	"Cross-Origin-Opener-Policy": "same-origin",
	"Referrer-Policy":            "no-referrer",
	"Strict-Transport-Security":  "max-age=31536000",
	"X-Content-Type-Options":     "nosniff",
}

// Server is the public console server of one region.
type Server struct {
	domain  string
	bridge  *http.Client
	files   http.Handler
	waiting waitingRoom
}

// NewServer returns the server for domain. It reaches the bridge on a Unix socket.
func NewServer(domain, bridgeSocket string) (*Server, error) {
	files, err := fs.Sub(webFiles, "web")
	if err != nil {
		return nil, err
	}
	transport := &http.Transport{
		DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
			var dialer net.Dialer
			return dialer.DialContext(ctx, "unix", bridgeSocket)
		},
	}

	return &Server{
		domain:  domain,
		bridge:  &http.Client{Transport: transport, Timeout: bridgeOpenTimeout},
		files:   http.FileServerFS(files),
		waiting: waitingRoom{addresses: map[string]int{}},
	}, nil
}

// ServeHTTP serves the page and its WebSocket.
func (s *Server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	for name, value := range securityHeaders {
		w.Header().Set(name, value)
	}

	if r.URL.Path == "/console" {
		s.openConsole(w, r)
		return
	}
	s.files.ServeHTTP(w, r)
}
