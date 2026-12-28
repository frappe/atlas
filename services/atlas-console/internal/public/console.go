package public

import (
	"context"
	"errors"
	"net/http"
	"time"

	"github.com/coder/websocket"

	"github.com/frappe/atlas/services/atlas-console/internal/protocol"
)

const (
	ticketTimeout = 5 * time.Second

	// bridgeOpenTimeout is longer than the 10 seconds that the bridge waits for Metal.
	bridgeOpenTimeout = 20 * time.Second

	// nginx closes a WebSocket that is silent for 60 seconds.
	pingInterval = 30 * time.Second
	// A slow browser answers only after it has read the output before the ping.
	pingTimeout = 30 * time.Second
)

// openConsole reads the ticket from the first message, then joins the browser to the bridge.
func (s *Server) openConsole(w http.ResponseWriter, r *http.Request) {
	// The library accepts a request without an Origin, which no browser sends here.
	if r.Header.Get("Origin") != "https://"+s.domain {
		w.WriteHeader(http.StatusForbidden)
		return
	}
	leaveWaitingRoom, ok := s.waiting.enter(r.Header.Get("X-Real-IP"))
	if !ok {
		w.WriteHeader(http.StatusTooManyRequests)
		return
	}
	defer leaveWaitingRoom()

	browser, err := websocket.Accept(w, r, &websocket.AcceptOptions{OriginPatterns: []string{s.domain}})
	if err != nil {
		return
	}
	defer browser.CloseNow()

	ticket, err := readTicket(r.Context(), browser)
	if err != nil {
		return
	}
	bridge, refusal := s.openBridge(r.Context(), ticket)
	if refusal != "" {
		_ = browser.Close(websocket.StatusPolicyViolation, refusal)
		return
	}
	defer bridge.CloseNow()

	leaveWaitingRoom()
	relay(r.Context(), browser, bridge)
}

func readTicket(ctx context.Context, browser *websocket.Conn) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, ticketTimeout)
	defer cancel()

	browser.SetReadLimit(protocol.TicketLength)
	_, ticket, err := browser.Read(ctx)
	browser.SetReadLimit(protocol.MaximumInputBytes)

	return string(ticket), err
}

// openBridge exchanges the ticket for an open console, or returns the message for the user.
func (s *Server) openBridge(ctx context.Context, ticket string) (*websocket.Conn, string) {
	const invalidTicket = "This console link is invalid or expired."
	if !protocol.IsValidTicket(ticket) {
		return nil, invalidTicket
	}

	bridge, response, err := websocket.Dial(ctx, "ws://bridge/", &websocket.DialOptions{
		HTTPClient: s.bridge,
		HTTPHeader: http.Header{"Authorization": {"Bearer " + ticket}},
	})
	if err == nil {
		bridge.SetReadLimit(protocol.MaximumOutputBytes)
		return bridge, ""
	}

	if response != nil && response.StatusCode == http.StatusForbidden {
		return nil, invalidTicket
	}
	if response != nil && response.StatusCode == http.StatusTooManyRequests {
		return nil, "Too many consoles are open. Close one and try again."
	}

	return nil, "Could not reach the virtual machine console."
}

// relay copies messages both ways until one side closes, then gives the browser the reason.
func relay(ctx context.Context, browser, bridge *websocket.Conn) {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()

	ended := make(chan error, 3)
	go func() { ended <- copyMessages(ctx, bridge, browser) }()
	go func() { ended <- copyMessages(ctx, browser, bridge) }()
	go func() { ended <- keepAlive(ctx, browser) }()

	reason := "Console disconnected"
	var closeError websocket.CloseError
	if errors.As(<-ended, &closeError) && closeError.Reason != "" {
		reason = closeError.Reason
	}
	_ = browser.Close(websocket.StatusNormalClosure, reason)
}

// keepAlive pings the browser until it does not answer in time.
func keepAlive(ctx context.Context, browser *websocket.Conn) error {
	ticker := time.NewTicker(pingInterval)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-ticker.C:
			if err := ping(ctx, browser); err != nil {
				return err
			}
		}
	}
}

func ping(ctx context.Context, connection *websocket.Conn) error {
	ctx, cancel := context.WithTimeout(ctx, pingTimeout)
	defer cancel()

	return connection.Ping(ctx)
}

func copyMessages(ctx context.Context, destination, source *websocket.Conn) error {
	for {
		messageType, data, err := source.Read(ctx)
		if err != nil {
			return err
		}
		if err := write(ctx, destination, messageType, data); err != nil {
			return err
		}
	}
}

func write(ctx context.Context, connection *websocket.Conn, messageType websocket.MessageType, data []byte) error {
	ctx, cancel := context.WithTimeout(ctx, protocol.WriteTimeout)
	defer cancel()

	return connection.Write(ctx, messageType, data)
}
