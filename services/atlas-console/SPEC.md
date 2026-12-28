# atlas-console specification

[Root specification](../../SPEC.md) · Behavior: [public console](../../docs/compute/public-console.md)

## Key files

| Path | Owns |
|---|---|
| `cmd/` | Flags and the Unix socket of each program |
| `internal/public/` | Page, security headers, `Origin` check, waiting WebSockets, relay |
| `internal/public/web/` | Browser files that the binary embeds |
| `internal/bridge/` | Tickets, session limits, Metal connection, reconnection |
| `internal/protocol/` | Limits and ticket format that both programs share |
| [`install-atlas-console.py`](../../scripts/install-atlas-console.py) | Users, systemd units, and the nginx server |
| [`nginx.py`](../../atlas/atlas/core/tls/nginx.py) | DNS record and wildcard certificate of the nginx server |

## Contract with Atlas

[`issue_console_token`](../../atlas/vm/core/console_token.py) writes the Redis key `atlas:console:token:<site>:<token>` with `{"url": "wss://..."}`. The bridge reads it with `GETDEL`. `protocol.TicketLength` must equal `CONSOLE_TOKEN_LENGTH`.

## Contract between the programs

`atlas-console` opens one WebSocket on the Unix socket for each browser, with the ticket as a bearer token. The bridge answers before it accepts the WebSocket:

| Status | Meaning |
|---|---|
| `101` | The VM console is open. |
| `403` | The ticket is unknown, used, or expired. |
| `429` | The VM or the region has no free session. |
| `502` | Redis or Metal did not answer. |

Binary messages hold terminal bytes. A text message from the browser holds `{"resize": {"cols": 80, "rows": 24}}`. The bridge gives the end of a session as the close reason, and `atlas-console` passes it to the browser.

## Invariants

- `atlas-console` holds no credential, and its imports contain no Metal or Redis code.
- The bridge treats each byte from `atlas-console` as untrusted. Only the ticket record names a host and a VM.
- `atlas-console` has no network. nginx and the bridge reach it on Unix sockets.
- nginx sets `X-Real-IP`. The limit for each address counts on it.
- A WebSocket counts as waiting until its console opens or it closes.
- `keepAlive` pings the browser, because nginx closes a silent WebSocket after 60 seconds and does not notice a lost browser.
- `forwardOutput` owns the Metal connection of a session. It closes each connection that it stops reading.
- A blocked write ends the session. Do not hold back Metal output instead, because Metal disconnects a serial viewer that is 256 KiB behind.
- The programs do not log tickets or terminal bytes.

## Validation

Run `go vet ./...` and `go test -race ./...`. The tests in `internal/public/` join both programs to a fake Redis and a fake Metal host over mutual TLS. Run `go test ./internal/bridge -fuzz FuzzParseResize` after a change to the browser messages.
