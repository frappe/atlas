// Package bridge joins atlas-console to the VM consoles of the Metal hosts.
//
// It holds the Atlas client certificate, so it treats every byte from
// atlas-console as untrusted. Only a ticket record names a host and a VM.
package bridge

import (
	"errors"
	"log"
	"net/http"
	"net/url"
	"strings"
	"sync"

	"github.com/coder/websocket"

	"github.com/frappe/atlas/services/atlas-console/internal/protocol"
)

const (
	maximumSessions                  = 1000
	maximumSessionsPerVirtualMachine = 8
)

// Bridge opens one VM console for each request with a valid ticket.
type Bridge struct {
	tickets *TicketStore
	metal   *MetalClient

	mutex    sync.Mutex
	total    int
	sessions map[string]int
}

// New returns a bridge between a ticket store and the Metal hosts.
func New(tickets *TicketStore, metal *MetalClient) *Bridge {
	return &Bridge{tickets: tickets, metal: metal, sessions: map[string]int{}}
}

// ServeHTTP uses up the ticket and accepts the WebSocket when the VM console is open.
func (b *Bridge) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	ticket := strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
	if !protocol.IsValidTicket(ticket) {
		w.WriteHeader(http.StatusForbidden)
		return
	}

	consoleURL, err := b.tickets.take(r.Context(), ticket)
	if errors.Is(err, errUnknownTicket) {
		w.WriteHeader(http.StatusForbidden)
		return
	} else if err != nil {
		log.Printf("read a console ticket: %v", err)
		w.WriteHeader(http.StatusBadGateway)
		return
	}

	if !b.reserve(consoleURL) {
		w.WriteHeader(http.StatusTooManyRequests)
		return
	}
	defer b.release(consoleURL)

	connection, resumeURL, err := b.metal.open(r.Context(), consoleURL)
	if err != nil {
		log.Printf("open the console %s%s: %v", consoleURL.Host, consoleURL.Path, err)
		w.WriteHeader(http.StatusBadGateway)
		return
	}
	defer connection.CloseNow()

	viewer, err := websocket.Accept(w, r, nil)
	if err != nil {
		return
	}
	defer viewer.CloseNow()
	viewer.SetReadLimit(protocol.MaximumInputBytes)

	newSession(b.metal, resumeURL, viewer, connection).run(r.Context())
}

// reserve takes one session of the virtual machine, or reports that no session is free.
func (b *Bridge) reserve(consoleURL *url.URL) bool {
	virtualMachine := consoleURL.Host + consoleURL.Path

	b.mutex.Lock()
	defer b.mutex.Unlock()

	if b.total >= maximumSessions || b.sessions[virtualMachine] >= maximumSessionsPerVirtualMachine {
		return false
	}
	b.total++
	b.sessions[virtualMachine]++

	return true
}

func (b *Bridge) release(consoleURL *url.URL) {
	virtualMachine := consoleURL.Host + consoleURL.Path

	b.mutex.Lock()
	defer b.mutex.Unlock()

	b.total--
	b.sessions[virtualMachine]--
	if b.sessions[virtualMachine] == 0 {
		delete(b.sessions, virtualMachine)
	}
}
