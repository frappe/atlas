package public_test

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"testing"
	"time"

	"github.com/coder/websocket"
)

func TestATicketOpensOneConsole(t *testing.T) {
	region := newRegion(t)
	ticket := region.issueTicket("a", "vm-1")

	browser := region.open(t, ticket)
	region.metal.waitFor(t, "open vm-1 ")
	expectEcho(t, browser, "ls\r")

	expectClose(t, region.open(t, ticket), "This console link is invalid or expired.")
}

func TestAConsoleResumesItsShellAfterAMetaldRestart(t *testing.T) {
	region := newRegion(t)
	browser := region.open(t, region.issueTicket("a", "vm-1"))
	region.metal.waitFor(t, "open vm-1 ")
	send(t, browser, websocket.MessageText, `{"resize":{"cols":120,"rows":40}}`)
	region.metal.waitFor(t, `size {"resize":{"cols":120,"rows":40}}`)

	region.metal.restart()

	region.metal.waitFor(t, "open vm-1 session-1")
	region.metal.waitFor(t, `size {"resize":{"cols":120,"rows":40}}`)
	expectEcho(t, browser, "pwd\r")
}

func TestTheMetalConsoleClosesWhenTheBrowserLeaves(t *testing.T) {
	region := newRegion(t)
	browser := region.open(t, region.issueTicket("a", "vm-1"))
	region.metal.waitFor(t, "open vm-1 ")

	_ = browser.CloseNow()

	region.metal.waitFor(t, "close")
}

func TestOnlyTheConsolePageCanOpenTheSocket(t *testing.T) {
	region := newRegion(t)

	for _, origin := range []string{"", "null", "https://" + region.address, "https://evil.test", "http://" + domain} {
		_, response, err := region.dial(t, origin, "192.0.2.1")
		if err == nil || response == nil || response.StatusCode != http.StatusForbidden {
			t.Errorf("the origin %q got the response %v, want 403", origin, response)
		}
	}
}

func TestAVirtualMachineHasALimitOfOpenConsoles(t *testing.T) {
	region := newRegion(t)
	var browsers []*websocket.Conn
	for index := range 8 {
		browsers = append(browsers, region.open(t, region.issueTicket(fmt.Sprint("a", index), "vm-1")))
		region.metal.waitFor(t, "open vm-1 ")
	}

	expectClose(t, region.open(t, region.issueTicket("b", "vm-1")), "Too many consoles are open. Close one and try again.")
	expectEcho(t, region.open(t, region.issueTicket("c", "vm-2")), "other VM")

	_ = browsers[0].Close(websocket.StatusNormalClosure, "")
	region.metal.waitFor(t, "close")
	// The bridge frees the place just after it closes the Metal console.
	time.Sleep(100 * time.Millisecond)
	expectEcho(t, region.open(t, region.issueTicket("d", "vm-1")), "free again")
}

func TestAnAddressHasALimitOfWaitingConnections(t *testing.T) {
	region := newRegion(t)
	expectEcho(t, region.open(t, region.issueTicket("a", "vm-1")), "not waiting")
	origin := "https://" + domain

	for index := range 20 {
		if _, _, err := region.dial(t, origin, "192.0.2.1"); err != nil {
			t.Fatalf("connection %d was refused, so the open console still counts as waiting: %v", index+1, err)
		}
	}

	_, response, err := region.dial(t, origin, "192.0.2.1")
	if err == nil || response == nil || response.StatusCode != http.StatusTooManyRequests {
		t.Errorf("connection 21 got the response %v, want 429", response)
	}
	if _, _, err := region.dial(t, origin, "192.0.2.2"); err != nil {
		t.Errorf("another address was refused: %v", err)
	}
}

func expectEcho(t *testing.T, browser *websocket.Conn, text string) {
	t.Helper()
	send(t, browser, websocket.MessageBinary, text)

	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	_, data, err := browser.Read(ctx)
	if err != nil || string(data) != text {
		t.Fatalf("the console returned %q, %v, want %q", data, err, text)
	}
}

func expectClose(t *testing.T, browser *websocket.Conn, reason string) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()

	_, _, err := browser.Read(ctx)
	var closeError websocket.CloseError
	if !errors.As(err, &closeError) || closeError.Reason != reason {
		t.Fatalf("the console closed with %v, want the reason %q", err, reason)
	}
}
