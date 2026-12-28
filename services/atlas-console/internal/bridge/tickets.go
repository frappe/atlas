package bridge

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/url"
	"time"
)

const (
	redisTimeout = 5 * time.Second

	// maximumConnectionBytes is far above one console connection record.
	maximumConnectionBytes = 4 << 10
)

// errUnknownTicket means that the ticket was used, has expired, or never existed.
var errUnknownTicket = errors.New("unknown console ticket")

// TicketStore reads the console tickets that Atlas stores in Redis.
type TicketStore struct {
	address string
	site    string
}

// NewTicketStore returns the store of one Atlas site.
func NewTicketStore(address, site string) *TicketStore {
	return &TicketStore{address: address, site: site}
}

// take returns the console URL of a ticket and deletes the ticket in the same Redis step.
func (s *TicketStore) take(ctx context.Context, ticket string) (*url.URL, error) {
	ctx, cancel := context.WithTimeout(ctx, redisTimeout)
	defer cancel()

	var dialer net.Dialer
	connection, err := dialer.DialContext(ctx, "tcp", s.address)
	if err != nil {
		return nil, fmt.Errorf("connect to Redis: %w", err)
	}
	defer connection.Close()
	stop := context.AfterFunc(ctx, func() { _ = connection.Close() })
	defer stop()

	key := "atlas:console:token:" + s.site + ":" + ticket
	if _, err := fmt.Fprintf(connection, "*2\r\n$6\r\nGETDEL\r\n$%d\r\n%s\r\n", len(key), key); err != nil {
		return nil, fmt.Errorf("send GETDEL to Redis: %w", err)
	}

	record, err := readBulkString(bufio.NewReader(connection))
	if err != nil {
		return nil, err
	}

	return parseConsoleURL(record)
}

// readBulkString reads one Redis bulk string reply.
func readBulkString(reader *bufio.Reader) ([]byte, error) {
	header, err := reader.ReadString('\n')
	if err != nil {
		return nil, fmt.Errorf("read the Redis reply: %w", err)
	}

	var length int
	if _, err := fmt.Sscanf(header, "$%d\r\n", &length); err != nil || length > maximumConnectionBytes {
		return nil, fmt.Errorf("unexpected Redis reply %q", header)
	}
	if length < 0 {
		return nil, errUnknownTicket
	}

	value := make([]byte, length)
	if _, err := io.ReadFull(reader, value); err != nil {
		return nil, fmt.Errorf("read the Redis reply: %w", err)
	}

	return value, nil
}

func parseConsoleURL(record []byte) (*url.URL, error) {
	var connection struct {
		URL string `json:"url"`
	}
	if err := json.Unmarshal(record, &connection); err != nil {
		return nil, fmt.Errorf("decode the console connection: %w", err)
	}

	consoleURL, err := url.Parse(connection.URL)
	if err != nil || consoleURL.Scheme != "wss" || consoleURL.Host == "" {
		return nil, errors.New("the console connection has an invalid WebSocket URL")
	}

	return consoleURL, nil
}
