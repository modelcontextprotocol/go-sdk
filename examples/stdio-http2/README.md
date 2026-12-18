# HTTP/2 over STDIO (prototype)

Prototype of the MCP Transports WG proposal
[transports-wg#66](https://github.com/modelcontextprotocol/transports-wg/pull/66).
Its purpose is to check that the proposal can be implemented in an SDK before
it becomes a SEP. It is not intended for merging as-is.

## What it does

A client and a server that both support the placeholder revision
`2027-03-30` (`mcp.HTTP2StdioProtocolVersion`):

1. Start on newline-delimited JSON-RPC over stdin/stdout.
2. `Client.Connect` sends its normal `server/discover`. The server includes
   `2027-03-30` in `supportedVersions`.
3. `Client.Connect` switches the connection to HTTP/2 and completes the
   HTTP/2 handshake before returning, so a failed upgrade surfaces in
   `Client.Connect`.
4. The server recognizes the preface at a JSON-RPC message boundary and waits
   until every in-flight JSON-RPC request has been answered. `Server.Run`
   then serves the existing `StreamableHTTPHandler` (stateless) over HTTP/2
   on the same streams.
5. The session continues over the existing Streamable HTTP client connection.
   The `jsonrpc2.Connection` bound by `Client.Connect` doesn't notice the
   switch.

The server process is never restarted, and `server/discover` is sent exactly
once. If either side lacks support, nothing changes: the connection stays on
JSON-RPC over STDIO, with the regular fallback to `initialize`.

The prototype also covers the proposal's single-version peers:

- **An HTTP/2-only server** (`HTTP2Only`) rejects every legacy request with
  `-32022`, listing `2027-03-30` in `error.data.supported`. A multi-version
  client then switches instead of falling back to `initialize`, and discovers
  again over HTTP/2.
- **An HTTP/2-only client** (`HTTP2Only`) skips legacy discovery and sends the
  preface at byte zero. It fails promptly if the server answers with
  JSON-RPC, or after `StartTimeout` if the server says nothing.

## API

| Side | API |
| --- | --- |
| Server | `server.Run(ctx, &mcp.StdioTransport{HTTP2: true})`, the usual call plus one field. Use `HTTP2Only: true` for an HTTP/2-only server. `mcp.IOTransport` has the same fields. |
| Client | `client.Connect(ctx, &mcp.CommandTransport{Command: cmd, HTTP2: true}, nil)`, the usual call plus one field. Use `HTTP2Only: true` for an HTTP/2-only client. `mcp.IOTransport` has the same fields; for a client they select the client side. |

Example: `examples/stdio-http2`, where `client` launches `server` as a
subprocess. Both take `-http2-only`. The server also takes `-http2=false` for
a plain stdio server.

## Implementation notes

- **No new dependencies.** HTTP/2 comes from `net/http`'s unencrypted HTTP/2
  (`http.Protocols.SetUnencryptedHTTP2`, Go 1.24+). `golang.org/x/net/http2`
  is not used.
- **The client transport has no MCP logic.** With `HTTP2` set,
  `CommandTransport` (or `IOTransport` used by a client) returns an
  `upgradableConn`. It delegates to a JSON-RPC connection until
  `switchToHTTP2` is called, and to a `StreamableClientTransport` connection
  dialed over the same pipes afterwards. `Client.Connect` runs its normal
  discovery, with the real client identity, capabilities, and middleware. It
  calls `switchToHTTP2` when the discovery result advertises the revision.
- **The switch is eager.** `switchToHTTP2` moves reads and writes to HTTP/2
  together and completes the HTTP/2 handshake with a no-op request before
  returning, so there is no split state and no deferred startup error.
- **Client-side handoff.** A single "line pump" goroutine is the only reader
  of the server's output during the JSON-RPC phase. It stops without
  consuming anything at the first byte that can't start a JSON-RPC message.
  After a switch, that is the first byte of the server's SETTINGS frame,
  because an HTTP/2 frame header starts with a zero byte. Stray JSON-RPC
  messages the server wrote before it read the preface are discarded, since
  the proposal forbids unsolicited output during bootstrap. Only then does
  the HTTP/2 connection start reading.
- **Server-side detection.** A `prefaceGate` feeds `ioConn`'s JSON decoder at
  most one line per `Read`, so it sees the first bytes of every message. When
  it sees the preface, it returns EOF without consuming it.
  `bufio.Reader.Peek` reassembles a preface split across writes.
- **Server-side switching.** `switchingConn` wraps `ioConn` and tracks
  incoming calls. After the preface, its `Read` reports EOF only when all of
  them are answered (or dropped after cancellation). That ends the JSON-RPC
  session without closing the streams.
- **Server API.** After the switch, MCP sessions belong to a
  `StreamableHTTPHandler` rather than to the single `ServerSession`.
  `Server.Run` therefore continues past the end of the session: if the
  transport reports that the peer switched (through the unexported
  `httpSwitchingTransport` interface), it serves the handler on the same
  streams until the client disconnects. `Server.Connect` alone does not
  switch. The handler is stateless, because a 2026-07-28 or later revision
  was negotiated, and propagates request cancellation: resetting an HTTP/2
  stream cancels the handler.
- **Changes to existing SDK code:**
  - `Server.Connect`: a transport can prepend extra revisions to the
    `server/discover` result (3 lines).
  - `Server.Run`: continues on HTTP when the transport switched (6 lines).
  - `Client.discover`: calls the switch hook after a successful discovery, or
    after a `-32022` that lists `2027-03-30` (about 10 lines).
  - `Client.Connect`: lets a transport provide a client-specific connection
    (3 lines), since `IOTransport` serves both roles.
  - `StdioTransport`, `IOTransport`, and `CommandTransport` gain `HTTP2` and
    `HTTP2Only` fields.

## Tests

`mcp/stdio_http2_test.go`, run with `-race`, covers:

- an upgrade with exactly one `server/discover` across both phases
- concurrent calls, where a fast call isn't blocked by a slow one
- cancellation reaching the server handler
- server-initiated progress notifications over HTTP/2
- a client that stays on JSON-RPC against a plain stdio server (one discover)
- an existing JSON-RPC client against a server that supports the switch
- the `server/discover` result advertising the revision
- a preface split across writes
- an invalid preface closing the connection
- the client-side handoff with JSON-RPC messages that arrive after the preface
- a server that advertises the revision but never starts HTTP/2: the failure
  surfaces in `Client.Connect`
- a pre-discovery server: one discover, then `initialize`
- an initialize-first client (explicit `ProtocolVersion`) for servers that
  ignore discovery
- the single-version rows of the proposal's compatibility table:
  - a multi-version client against an HTTP/2-only server: switch on `-32022`
    with no `initialize` fallback
  - an HTTP/2-only client against a multi-version or HTTP/2-only server:
    HTTP/2 at byte zero
  - an HTTP/2-only client against a legacy server: prompt incompatibility
    error
  - an HTTP/2-only client against a silent server: the start timeout
  - a 2026-07-28 client against an HTTP/2-only server: incompatibility

## Open questions for the WG and SDK

- **Silent or slow legacy servers.** As in the current proposal text,
  discovery failures and timeouts follow 2026-07-28's existing fallback rules.
  There is no overlapping `server/discover` and `initialize`. Clients can also
  choose initialize-first explicitly.
- **Upgrading an established session.** The upgrade happens only after
  discovery. Upgrading an already-initialized 2025-11 stateful session would
  need defined semantics for session state; the proposal leaves this open
  too.
- **Unanswerable server requests.** A server *request* (for example `ping`)
  written just before the server sees the preface can't be answered after the
  switch.
- **Complexity versus explicit selection.** In-band switching adds a handoff
  between parsers on both sides. The alternative
  ([transports-wg#61](https://github.com/modelcontextprotocol/transports-wg/pull/61))
  avoids this by selecting the transport through configuration. This
  prototype measures the cost of in-band switching: small hooks in
  `Server.Connect`, `Server.Run`, and `Client.discover`, no new dependencies,
  and no new server function.
