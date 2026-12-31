// Package protocol is the contract between atlas-console and its bridge.
//
// atlas-console opens one WebSocket to the bridge for each browser and sends the
// ticket as a bearer token. The bridge accepts the WebSocket only when the VM
// console is open. Then both sides carry the Metal console frames: a binary
// message holds terminal bytes, and a text message from the browser holds a resize.
package protocol

import "time"

const (
	// TicketLength is CONSOLE_TOKEN_LENGTH in the Atlas app.
	TicketLength = 256

	// MaximumInputBytes is the largest browser message. Metal reads at most this much.
	MaximumInputBytes = 32 << 10

	// MaximumOutputBytes holds the largest Metal message, which is the scrollback of a serial console.
	MaximumOutputBytes = 1 << 20

	// WriteTimeout is how long a peer can hold up one message before it is disconnected.
	WriteTimeout = 10 * time.Second
)

// IsValidTicket reports whether value has the format of a console token.
func IsValidTicket(value string) bool {
	if len(value) != TicketLength {
		return false
	}

	for _, character := range []byte(value) {
		isLetter := 'a' <= character|0x20 && character|0x20 <= 'z'
		if !isLetter && (character < '0' || character > '9') {
			return false
		}
	}

	return true
}
