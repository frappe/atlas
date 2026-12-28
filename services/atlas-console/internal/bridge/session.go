package bridge

import (
	"context"
	"encoding/json"
	"net/url"
	"sync"
	"time"

	"github.com/coder/websocket"

	"github.com/frappe/atlas/services/atlas-console/internal/protocol"
)

const (
	maximumDuration = 6 * time.Hour

	maximumTerminalDimension = 1000
)

// resizeMessage is the text message of a browser and of the Metal console.
type resizeMessage struct {
	Resize struct {
		Cols int `json:"cols"`
		Rows int `json:"rows"`
	} `json:"resize"`
}

// session joins one viewer to one VM console. The console connection changes when metald restarts.
type session struct {
	metal     *MetalClient
	resumeURL *url.URL
	viewer    *websocket.Conn

	mutex      sync.Mutex
	connection *websocket.Conn
	resize     []byte
}

func newSession(metal *MetalClient, resumeURL *url.URL, viewer, connection *websocket.Conn) *session {
	return &session{
		metal:      metal,
		resumeURL:  resumeURL,
		viewer:     viewer,
		connection: connection,
	}
}

// run carries messages until one side leaves or the session reaches the time limit.
func (s *session) run(ctx context.Context) {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()

	viewerLeft := make(chan struct{})
	go func() {
		defer close(viewerLeft)
		s.forwardInput(ctx)
	}()
	consoleEnded := make(chan struct{})
	go func() {
		defer close(consoleEnded)
		s.forwardOutput(ctx)
	}()

	reason := "Console session ended"
	select {
	case <-viewerLeft:
	case <-consoleEnded:
	case <-time.After(maximumDuration):
		reason = "Console closed after 6 hours"
	}
	_ = s.viewer.Close(websocket.StatusNormalClosure, reason)

	cancel()
	<-viewerLeft
	<-consoleEnded
}

// forwardInput sends keystrokes and resizes to the console until the viewer leaves or breaks the protocol.
func (s *session) forwardInput(ctx context.Context) {
	for {
		messageType, data, err := s.viewer.Read(ctx)
		if err != nil {
			return
		}

		if messageType == websocket.MessageText {
			if data, err = parseResize(data); err != nil {
				return
			}
		}
		s.send(ctx, messageType, data)
	}
}

// send writes one message to the console. Input during a metald restart is lost.
func (s *session) send(ctx context.Context, messageType websocket.MessageType, data []byte) {
	s.mutex.Lock()
	if messageType == websocket.MessageText {
		s.resize = data
	}
	connection := s.connection
	s.mutex.Unlock()

	// forwardOutput sees a lost connection and ends or reconnects the session.
	_ = write(ctx, connection, messageType, data)
}

// forwardOutput sends console output to the viewer until the console ends. It
// connects again after a metald restart.
func (s *session) forwardOutput(ctx context.Context) {
	connection := s.connection
	for {
		err := s.copyOutput(ctx, connection)
		_ = connection.CloseNow()
		if websocket.CloseStatus(err) != websocket.StatusServiceRestart {
			return
		}

		if connection, err = s.metal.reopen(ctx, s.resumeURL); err != nil {
			return
		}
		s.attach(ctx, connection)
	}
}

func (s *session) copyOutput(ctx context.Context, connection *websocket.Conn) error {
	for {
		messageType, data, err := connection.Read(ctx)
		if err != nil {
			return err
		}

		if err := write(ctx, s.viewer, messageType, data); err != nil {
			return err
		}
	}
}

// attach makes connection the console of this session and gives it the terminal size.
// It holds the lock during the write, so an older size cannot follow a newer one.
func (s *session) attach(ctx context.Context, connection *websocket.Conn) {
	s.mutex.Lock()
	defer s.mutex.Unlock()

	s.connection = connection
	if s.resize != nil {
		_ = write(ctx, connection, websocket.MessageText, s.resize)
	}
}

// parseResize returns the resize message for Metal with its values in range.
func parseResize(data []byte) ([]byte, error) {
	var message resizeMessage
	if err := json.Unmarshal(data, &message); err != nil {
		return nil, err
	}
	message.Resize.Cols = min(max(message.Resize.Cols, 1), maximumTerminalDimension)
	message.Resize.Rows = min(max(message.Resize.Rows, 1), maximumTerminalDimension)

	return json.Marshal(message)
}

func write(ctx context.Context, connection *websocket.Conn, messageType websocket.MessageType, data []byte) error {
	ctx, cancel := context.WithTimeout(ctx, protocol.WriteTimeout)
	defer cancel()

	return connection.Write(ctx, messageType, data)
}
