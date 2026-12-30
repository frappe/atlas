package protocol

import (
	"strings"
	"testing"
)

// The bridge puts the ticket in a Redis key, so no other character can pass.
func TestIsValidTicketAcceptsOnlyLettersAndDigits(t *testing.T) {
	prefix := strings.Repeat("a", 251)
	cases := map[string]bool{
		"":                false,
		prefix + "azAZ0":  true,
		prefix + "09Zz":   false,
		prefix + "azAZ09": false,
		prefix + "abcé":   false,
	}
	// These characters are next to a valid range, or end a Redis command.
	for _, character := range "/:@[`{\r\n " {
		cases[prefix+"abcd"+string(character)] = false
	}

	for ticket, want := range cases {
		if got := IsValidTicket(ticket); got != want {
			t.Errorf("IsValidTicket(%q) = %v, want %v", ticket[max(0, len(ticket)-6):], got, want)
		}
	}
}
