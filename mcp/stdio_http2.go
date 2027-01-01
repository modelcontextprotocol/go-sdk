// Copyright 2026 The Go MCP SDK Authors. All rights reserved.
// Use of this source code is governed by the license
// that can be found in the LICENSE file.

// This file prototypes "HTTP/2 over STDIO" negotiation, as proposed in
// https://github.com/modelcontextprotocol/transports-wg/pull/66.
//
// A client and server that both support the (placeholder) revision
// [HTTP2StdioProtocolVersion] start on newline-delimited JSON-RPC, negotiate
// with server/discover, and then switch the same stdin/stdout pipes to HTTP/2
// by sending the HTTP/2 client connection preface. The server process is not
// restarted. After the switch, MCP runs over the existing Streamable HTTP
// transport, carried by HTTP/2 on the pipes.
//
// Peers that do not support the revision keep using JSON-RPC over STDIO.
//
// EXPERIMENTAL: this API exists to validate the proposal and will change.

package mcp

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"slices"
	"sync"
	"sync/atomic"
	"time"

	"github.com/modelcontextprotocol/go-sdk/internal/jsonrpc2"
	"github.com/modelcontextprotocol/go-sdk/jsonrpc"
)

// HTTP2StdioProtocolVersion is the placeholder protocol revision that a peer
// advertises in server/discover to signal that it accepts the HTTP/2
// connection preface on STDIO. It is not an assigned MCP specification
// version.
const HTTP2StdioProtocolVersion = "2027-03-30"

// http2ClientPreface is the HTTP/2 client connection preface (RFC 9113 §3.4).
const http2ClientPreface = "PRI * HTTP/2.0\r\n\r\nSM\r\n\r\n"

// stdioHTTP2Endpoint is the URL used for MCP requests after the switch. Its
// host is never resolved: the HTTP/2 connection is the STDIO pipe pair.
const stdioHTTP2Endpoint = "http://stdio/mcp"

// errInvalidPreface means that a message started like the HTTP/2 preface but
// was not a valid one. The connection must be closed: there is no way back to
// JSON-RPC once preface bytes have been sent.
var errInvalidPreface = errors.New("invalid HTTP/2 connection preface on stdio")

// extraVersionAdvertiser is implemented by transports that can serve
// protocol revisions beyond those the SDK implements natively, such as
// [HTTP2StdioProtocolVersion]. [Server.Connect] prepends them to the versions
// advertised by server/discover.
type extraVersionAdvertiser interface {
	extraAdvertisedVersions() []string
}

// ----------------------------------------------------------------------------
// Server

// A server opts in with [StdioTransport.HTTP2] (or [IOTransport.HTTP2]) and
// runs as usual with [Server.Run]:
//
//	server.Run(ctx, &mcp.StdioTransport{HTTP2: true})
//
// The transport serves JSON-RPC, advertising [HTTP2StdioProtocolVersion] in
// server/discover, until the input ends or the client sends the HTTP/2
// connection preface at a message boundary. In the latter case the JSON-RPC
// session ends once every in-flight request has been answered, and
// [Server.Run] continues by serving MCP over Streamable HTTP on HTTP/2 on the
// same streams, until the client closes the connection.
//
// Only [Server.Run] performs the switch: after it, MCP sessions are managed by
// a [StreamableHTTPHandler], which a single [ServerSession] returned by
// [Server.Connect] cannot represent.

// httpSwitchingTransport is implemented by transports whose JSON-RPC session
// may end because the peer switched the streams to HTTP. [Server.Run] calls
// continueAfterSession when the session ends.
type httpSwitchingTransport interface {
	// continueAfterSession reports whether the peer switched; if so, it
	// serves server over HTTP on the same streams and returns when that
	// connection ends.
	continueAfterSession(ctx context.Context, server *Server) (switched bool, err error)
}

// http2Switch holds the state shared by the JSON-RPC and HTTP/2 phases of a
// transport with HTTP2 enabled.
type http2Switch struct {
	br     *bufio.Reader
	gate   *prefaceGate
	out    io.Writer
	closer io.Closer // closes the underlying streams, or nil
	only   bool      // reject all legacy JSON-RPC requests
}

func newHTTP2Switch(in io.Reader, out io.Writer, closer io.Closer, only bool) *http2Switch {
	br := bufio.NewReaderSize(in, 64<<10)
	return &http2Switch{br: br, gate: &prefaceGate{br: br, atLineStart: true}, out: out, closer: closer, only: only}
}

// connect returns the JSON-RPC connection for the phase before the switch.
func (s *http2Switch) connect(maxLineLength int) Connection {
	conn := newIOConnLimited(rwc{io.NopCloser(s.gate), nopCloserWriter{s.out}}, maxLineLength)
	return &switchingConn{ioConn: conn, gate: s.gate, closer: s.closer, only: s.only, outstanding: make(map[jsonrpc.ID]bool)}
}

func (s *http2Switch) continueAfterSession(ctx context.Context, server *Server) (bool, error) {
	if s == nil || !s.gate.sawPreface.Load() {
		return false, nil
	}
	server.opts.Logger.Info("stdio: received HTTP/2 preface; serving MCP over HTTP/2")
	// The client negotiated a stateless (2026-07-28 or later) revision with
	// server/discover before switching, so the handler is stateless too.
	// Cancelling a request resets its HTTP/2 stream, which must cancel the
	// handler: the proposal maps MCP cancellation to stream closure.
	handler := NewStreamableHTTPHandler(func(*http.Request) *Server { return server }, &StreamableHTTPOptions{Stateless: true, PropagateRequestCancellation: true, Logger: server.opts.Logger})
	// The gate never consumed the preface, so br still starts with it.
	return true, serveHTTP2OnConn(ctx, &pipeConn{r: s.br, w: s.out, closer: s.closer}, handler)
}

func (s *http2Switch) extraAdvertisedVersions() []string {
	if s == nil {
		return nil
	}
	return []string{HTTP2StdioProtocolVersion}
}

// switchingConn is the server's JSON-RPC connection before the switch. When
// the client sends the preface, Read reports EOF only after every incoming
// call has been answered, as the proposal requires, which ends the JSON-RPC
// session cleanly. After that no JSON-RPC output can be written.
type switchingConn struct {
	*ioConn
	gate   *prefaceGate
	closer io.Closer // underlying streams; kept open if the peer switched
	only   bool      // HTTP/2-only server: reject every legacy request

	mu          sync.Mutex
	outstanding map[jsonrpc.ID]bool
	drained     chan struct{} // non-nil while Read waits for outstanding to drain
	switched    bool
	closeOnce   sync.Once
	closeErr    error
}

// Close ends the JSON-RPC phase. The underlying streams stay open if the peer
// switched to HTTP/2, since the HTTP/2 phase continues on them.
func (c *switchingConn) Close() error {
	c.closeOnce.Do(func() {
		c.closeErr = c.ioConn.Close()
		if !c.gate.sawPreface.Load() && c.closer != nil {
			c.closeErr = errors.Join(c.closeErr, c.closer.Close())
		}
	})
	return c.closeErr
}

func (c *switchingConn) Read(ctx context.Context) (jsonrpc.Message, error) {
	msg, err := c.ioConn.Read(ctx)
	for err == nil && c.only {
		// An HTTP/2-only server answers every legacy request with
		// UnsupportedProtocolVersion listing the only revision it serves, so
		// that a multi-version client switches. Notifications are dropped.
		if req, ok := msg.(*jsonrpc.Request); ok && req.IsCall() {
			data, _ := json.Marshal(UnsupportedProtocolVersionData{Supported: []string{HTTP2StdioProtocolVersion}})
			resp := &jsonrpc.Response{ID: req.ID, Error: &jsonrpc.Error{Code: CodeUnsupportedProtocolVersion, Message: "unsupported protocol version", Data: data}}
			if werr := c.ioConn.Write(ctx, resp); werr != nil {
				return nil, werr
			}
		}
		msg, err = c.ioConn.Read(ctx)
	}
	if err == nil {
		if req, ok := msg.(*jsonrpc.Request); ok && req.IsCall() {
			c.mu.Lock()
			c.outstanding[req.ID] = true
			c.mu.Unlock()
		}
		return msg, nil
	}
	if !c.gate.sawPreface.Load() {
		return nil, err
	}
	c.mu.Lock()
	if len(c.outstanding) > 0 {
		c.drained = make(chan struct{})
		drained := c.drained
		c.mu.Unlock()
		select {
		case <-drained:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
		c.mu.Lock()
	}
	c.switched = true
	c.mu.Unlock()
	return nil, io.EOF
}

func (c *switchingConn) Write(ctx context.Context, msg jsonrpc.Message) error {
	c.mu.Lock()
	if c.switched {
		c.mu.Unlock()
		return ErrConnectionClosed
	}
	c.mu.Unlock()
	err := c.ioConn.Write(ctx, msg)
	if resp, ok := msg.(*jsonrpc.Response); ok {
		c.resolve(resp.ID)
	}
	return err
}

// DropResponse implements [jsonrpc2.ResponseDropper]. A dropped response is
// never written, so it must not hold up the switch.
func (c *switchingConn) DropResponse(id jsonrpc.ID) {
	c.ioConn.DropResponse(id)
	c.resolve(id)
}

func (c *switchingConn) resolve(id jsonrpc.ID) {
	c.mu.Lock()
	defer c.mu.Unlock()
	delete(c.outstanding, id)
	if len(c.outstanding) == 0 && c.drained != nil {
		close(c.drained)
		c.drained = nil
	}
}

var _ jsonrpc2.ResponseDropper = (*switchingConn)(nil)

// prefaceGate feeds the JSON-RPC decoder at most one line per Read, so that it
// can inspect the first bytes of every message before the decoder sees them.
// When a message starts with the HTTP/2 preface, the gate reports EOF without
// consuming it, leaving the preface and everything after it in br for the
// HTTP/2 server.
type prefaceGate struct {
	br          *bufio.Reader
	atLineStart bool // only accessed by the reading goroutine
	sawPreface  atomic.Bool
}

func (g *prefaceGate) Read(p []byte) (int, error) {
	if len(p) == 0 {
		return 0, nil
	}
	if g.sawPreface.Load() {
		return 0, io.EOF
	}
	first, err := g.br.Peek(1)
	if err != nil {
		return 0, err
	}
	if g.atLineStart && first[0] == http2ClientPreface[0] {
		// Peek blocks until the whole preface has arrived, so a preface split
		// across several writes is reassembled here.
		pre, err := g.br.Peek(len(http2ClientPreface))
		if err != nil {
			return 0, fmt.Errorf("%w: %v", errInvalidPreface, err)
		}
		if string(pre) != http2ClientPreface {
			return 0, errInvalidPreface
		}
		g.sawPreface.Store(true)
		return 0, io.EOF
	}
	buf, _ := g.br.Peek(g.br.Buffered())
	n := len(buf)
	if i := bytes.IndexByte(buf, '\n'); i >= 0 {
		n = i + 1
	}
	n = copy(p, buf[:n])
	g.atLineStart = buf[n-1] == '\n'
	g.br.Discard(n)
	return n, nil
}

// serveHTTP2OnConn serves h with unencrypted HTTP/2 (prior knowledge) on the
// single connection conn, returning when the connection is closed or ctx is
// done.
func serveHTTP2OnConn(ctx context.Context, conn *pipeConn, h http.Handler) error {
	var protocols http.Protocols
	protocols.SetUnencryptedHTTP2(true)
	srv := &http.Server{Handler: h, Protocols: &protocols}
	l := newSingleConnListener(conn)
	stop := context.AfterFunc(ctx, func() { srv.Close() })
	defer stop()
	err := srv.Serve(l)
	if errors.Is(err, net.ErrClosed) || errors.Is(err, http.ErrServerClosed) {
		return nil
	}
	return err
}

// singleConnListener is a [net.Listener] that yields one connection and then
// closes once that connection is closed.
type singleConnListener struct {
	conn   chan net.Conn
	closed chan struct{}
	once   sync.Once
}

func newSingleConnListener(c *pipeConn) *singleConnListener {
	l := &singleConnListener{conn: make(chan net.Conn, 1), closed: make(chan struct{})}
	c.onClose = l.close
	l.conn <- c
	return l
}

func (l *singleConnListener) Accept() (net.Conn, error) {
	select {
	case c := <-l.conn:
		return c, nil
	case <-l.closed:
		return nil, net.ErrClosed
	}
}

func (l *singleConnListener) close()         { l.once.Do(func() { close(l.closed) }) }
func (l *singleConnListener) Close() error   { l.close(); return nil }
func (l *singleConnListener) Addr() net.Addr { return stdioAddr{} }

// pipeConn adapts a pair of streams to [net.Conn] for net/http's HTTP/2
// implementation. Pipes have no deadlines; waits are bounded by the MCP layer.
type pipeConn struct {
	r       io.Reader
	w       io.Writer
	closer  io.Closer // optional
	onClose func()    // optional

	closeOnce sync.Once
	closeErr  error
}

func (c *pipeConn) Read(p []byte) (int, error)  { return c.r.Read(p) }
func (c *pipeConn) Write(p []byte) (int, error) { return c.w.Write(p) }

func (c *pipeConn) Close() error {
	c.closeOnce.Do(func() {
		if c.closer != nil {
			c.closeErr = c.closer.Close()
		}
		if c.onClose != nil {
			c.onClose()
		}
	})
	return c.closeErr
}

func (c *pipeConn) LocalAddr() net.Addr              { return stdioAddr{} }
func (c *pipeConn) RemoteAddr() net.Addr             { return stdioAddr{} }
func (c *pipeConn) SetDeadline(time.Time) error      { return nil }
func (c *pipeConn) SetReadDeadline(time.Time) error  { return nil }
func (c *pipeConn) SetWriteDeadline(time.Time) error { return nil }

type stdioAddr struct{}

func (stdioAddr) Network() string { return "stdio" }
func (stdioAddr) String() string  { return "stdio" }

// ----------------------------------------------------------------------------
// Client
//
// A client opts in with [CommandTransport.HTTP2] (or [IOTransport.HTTP2] when
// the IOTransport is used by a client). The connection starts as plain
// JSON-RPC and has no MCP logic of its own: [Client.Connect] performs its
// normal handshake, and switches the connection to HTTP/2 on the same streams
// when the server/discover result advertises [HTTP2StdioProtocolVersion], or
// when the server rejects discovery with -32022 listing it. The switch, HTTP/2
// handshake included, completes inside [Client.Connect], and the session then
// continues over the existing Streamable HTTP client connection.

// defaultHTTP2StartTimeout bounds the HTTP/2 handshake after a switch.
const defaultHTTP2StartTimeout = 10 * time.Second

// clientConnector is implemented by transports whose client-side connection
// differs from the one Connect returns for a server. [Client.Connect] uses it
// instead of Connect.
type clientConnector interface {
	connectClient(ctx context.Context) (Connection, error)
}

// clientTransport adapts a clientConnector to [Transport].
type clientTransport struct{ clientConnector }

func (t clientTransport) Connect(ctx context.Context) (Connection, error) {
	return t.connectClient(ctx)
}

// http2ClientOptions are a transport's client-side HTTP/2 settings.
type http2ClientOptions struct {
	only          bool // start HTTP/2 at byte zero, without legacy discovery
	startTimeout  time.Duration
	maxLineLength int
}

// newUpgradableConn returns a client connection that reads the server's output
// from r and writes its input to w; closer closes both.
func newUpgradableConn(ctx context.Context, r io.Reader, w io.Writer, closer io.Closer, opts http2ClientOptions) (Connection, error) {
	pump := startLinePump(bufio.NewReaderSize(r, 64<<10))
	timeout := opts.startTimeout
	if timeout <= 0 {
		timeout = defaultHTTP2StartTimeout
	}
	c := &upgradableConn{
		pump:        pump,
		w:           w,
		streams:     closerFunc(func() error { pump.stop(); return closer.Close() }),
		logger:      ensureLogger(nil),
		h2Ready:     make(chan struct{}),
		startReader: &http2StartReader{pump: pump, strict: opts.only, timeout: timeout},
	}
	if opts.only {
		// No JSON-RPC phase: any JSON-RPC from the server means it does not
		// speak HTTP/2 over STDIO.
		c.jsonDone = true
		if err := c.switchToHTTP2(ctx); err != nil {
			c.Close()
			return nil, err
		}
		return c, nil
	}
	c.jsonReader = &pumpReader{pump: pump, stop: make(chan struct{})}
	c.json = newIOConnLimited(rwc{readCloser{c.jsonReader, closerFunc(func() error { return nil })}, nopCloserWriter{w}}, opts.maxLineLength)
	return c, nil
}

// http2Upgrader is implemented by client connections that can switch to
// HTTP/2 on their streams.
type http2Upgrader interface {
	switchToHTTP2(ctx context.Context) error
	switched() bool
}

// maybeSwitchToHTTP2 is called by [Client.Connect] with the outcome of
// server/discover, when no other request is in flight. It switches conn to
// HTTP/2 if conn supports that and the server advertised
// [HTTP2StdioProtocolVersion]: in the DiscoverResult, or, for a server that
// supports only that revision, in error.data.supported of an
// UnsupportedProtocolVersion (-32022) error. It reports whether it switched
// (or tried to).
func maybeSwitchToHTTP2(ctx context.Context, conn Connection, res *DiscoverResult, discoverErr error) (bool, error) {
	u, ok := conn.(http2Upgrader)
	if !ok || u.switched() {
		return false, nil
	}
	var versions []string
	if discoverErr == nil {
		versions = res.SupportedVersions
	} else {
		var werr *jsonrpc.Error
		if !errors.As(discoverErr, &werr) || werr.Code != CodeUnsupportedProtocolVersion {
			return false, nil
		}
		var data UnsupportedProtocolVersionData
		if json.Unmarshal(werr.Data, &data) != nil {
			return false, nil
		}
		versions = data.Supported
	}
	if !slices.Contains(versions, HTTP2StdioProtocolVersion) {
		return false, nil
	}
	return true, u.switchToHTTP2(ctx)
}

// upgradableConn is the client's [Connection] for a transport with HTTP/2
// enabled. It delegates to a JSON-RPC connection until switchToHTTP2, and to a
// Streamable HTTP client connection carried by HTTP/2 on the same streams
// afterwards. The jsonrpc2.Connection bound to it by [Client.Connect] is
// unaware of the switch.
type upgradableConn struct {
	json        *ioConn     // nil for HTTP2Only
	jsonReader  *pumpReader // feeds json; stopped by the switch
	startReader *http2StartReader
	pump        *linePump
	w           io.Writer
	streams     io.Closer // closes the underlying streams
	logger      *slog.Logger

	mu        sync.Mutex
	switching bool
	jsonDone  bool          // the JSON-RPC connection ended because of the switch
	h2        Connection    // set once the switch has started
	h2Ready   chan struct{} // closed when h2 is set
	state     *clientSessionState

	closeOnce sync.Once
	closeErr  error
}

func (c *upgradableConn) current() Connection {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.h2 != nil {
		return c.h2
	}
	return c.json
}

func (c *upgradableConn) switched() bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.switching
}

// Read reads from the JSON-RPC connection until the switch stops it, then
// from the HTTP/2 connection.
func (c *upgradableConn) Read(ctx context.Context) (jsonrpc.Message, error) {
	c.mu.Lock()
	jsonDone := c.jsonDone
	c.mu.Unlock()
	if !jsonDone {
		msg, err := c.json.Read(ctx)
		if err == nil {
			return msg, nil
		}
		c.mu.Lock()
		switching := c.switching
		c.jsonDone = switching
		c.mu.Unlock()
		if !switching {
			return nil, err
		}
	}
	select {
	case <-c.h2Ready:
	case <-ctx.Done():
		return nil, ctx.Err()
	}
	return c.h2.Read(ctx)
}

func (c *upgradableConn) Write(ctx context.Context, msg jsonrpc.Message) error {
	return c.current().Write(ctx, msg)
}

func (c *upgradableConn) SessionID() string { return c.current().SessionID() }

func (c *upgradableConn) Close() error {
	c.closeOnce.Do(func() {
		var errs []error
		c.mu.Lock()
		h2 := c.h2
		c.mu.Unlock()
		if h2 != nil {
			errs = append(errs, h2.Close())
		}
		if c.json != nil {
			errs = append(errs, c.json.Close())
		}
		errs = append(errs, c.streams.Close())
		c.closeErr = errors.Join(errs...)
	})
	return c.closeErr
}

// clientSessionUpdated records the session state and forwards it to the
// active connection; the Streamable HTTP connection uses it to set protocol
// headers.
func (c *upgradableConn) clientSessionUpdated(state clientSessionState) {
	c.mu.Lock()
	c.state = &state
	h2 := c.h2
	c.mu.Unlock()
	if cc, ok := h2.(clientConnection); ok {
		cc.clientSessionUpdated(state)
	}
}

// switchToHTTP2 moves both directions to HTTP/2 at once and completes the
// HTTP/2 handshake before returning, so that a failed upgrade surfaces in
// [Client.Connect] rather than on the first request after it.
func (c *upgradableConn) switchToHTTP2(ctx context.Context) error {
	c.mu.Lock()
	if c.switching {
		c.mu.Unlock()
		return nil
	}
	c.switching = true
	c.mu.Unlock()
	c.logger.Debug("stdio: switching to HTTP/2")

	// Stop the JSON-RPC connection now: its pending Read returns, and the
	// jsonrpc2 read loop moves on to the HTTP/2 connection. No legacy
	// response can be pending (Client.Connect switches between requests), and
	// the proposal forbids unsolicited server output during bootstrap.
	if c.jsonReader != nil {
		close(c.jsonReader.stop)
	}

	conn := &pipeConn{r: c.startReader, w: c.w}
	var dialed atomic.Bool
	var protocols http.Protocols
	protocols.SetUnencryptedHTTP2(true)
	tr := &http.Transport{
		Protocols: &protocols,
		DialContext: func(context.Context, string, string) (net.Conn, error) {
			if !dialed.CompareAndSwap(false, true) {
				if err := c.startReader.startErr(); err != nil {
					return nil, err
				}
				return nil, errors.New("stdio HTTP/2 connection is gone and cannot be redialed")
			}
			return conn, nil
		},
	}
	httpClient := &http.Client{Transport: tr}
	st := &StreamableClientTransport{
		Endpoint:   stdioHTTP2Endpoint,
		HTTPClient: httpClient,
		MaxRetries: -1,
	}
	h2, err := st.Connect(ctx)
	if err != nil {
		return err
	}
	c.mu.Lock()
	c.h2 = &closingConn{Connection: h2, onClose: tr.CloseIdleConnections}
	state := c.state
	c.mu.Unlock()
	if state != nil {
		if cc, ok := h2.(clientConnection); ok {
			cc.clientSessionUpdated(*state)
		}
	}
	close(c.h2Ready)

	// Complete the HTTP/2 handshake (preface, SETTINGS) now. Any response
	// proves the connection works; the endpoint does not serve OPTIONS.
	hctx, cancel := context.WithTimeout(ctx, c.startReader.timeout)
	defer cancel()
	req, err := http.NewRequestWithContext(hctx, http.MethodOptions, stdioHTTP2Endpoint, nil)
	if err != nil {
		return err
	}
	resp, err := httpClient.Do(req)
	if err != nil {
		if serr := c.startReader.startErr(); serr != nil {
			err = serr
		}
		return fmt.Errorf("stdio: HTTP/2 startup failed: %w", err)
	}
	resp.Body.Close()
	return nil
}

// closingConn runs onClose after closing the wrapped connection.
type closingConn struct {
	Connection
	onClose func()
}

func (c *closingConn) Close() error {
	err := c.Connection.Close()
	c.onClose()
	return err
}

func (c *closingConn) clientSessionUpdated(state clientSessionState) {
	if cc, ok := c.Connection.(clientConnection); ok {
		cc.clientSessionUpdated(state)
	}
}

// linePump is the only reader of the server's output before HTTP/2 starts.
// It delivers complete JSON-RPC lines, and stops without consuming anything
// at the first byte that cannot start one, which after a switch is the first
// byte of the server's HTTP/2 SETTINGS frame.
type linePump struct {
	br      *bufio.Reader
	lines   chan []byte
	done    chan struct{} // closed by stop
	stopped chan struct{} // closed when the pump exits
	once    sync.Once
	exitErr error // set before stopped is closed
}

func startLinePump(br *bufio.Reader) *linePump {
	p := &linePump{br: br, lines: make(chan []byte), done: make(chan struct{}), stopped: make(chan struct{})}
	go p.run()
	return p
}

func (p *linePump) run() {
	defer close(p.stopped)
	defer close(p.lines)
	for {
		b, err := p.br.Peek(1)
		if err != nil {
			p.exitErr = err
			return
		}
		switch b[0] {
		case '\n', '\r', ' ', '\t':
			p.br.ReadByte()
			continue
		case '{', '[':
		default:
			p.exitErr = errNotJSONRPC
			return
		}
		line, err := p.br.ReadBytes('\n')
		if len(bytes.TrimSpace(line)) > 0 {
			select {
			case p.lines <- line:
			case <-p.done:
				return
			}
		}
		if err != nil {
			p.exitErr = err
			return
		}
	}
}

func (p *linePump) stop() { p.once.Do(func() { close(p.done) }) }

// err returns why the pump exited, waiting for it to exit.
func (p *linePump) err() error {
	<-p.stopped
	return p.exitErr
}

// errNotJSONRPC means the server's output contained a byte that cannot start
// a JSON-RPC message.
var errNotJSONRPC = errors.New("output is not JSON-RPC")

// pumpReader feeds the JSON-RPC decoder from a linePump until stop is closed.
type pumpReader struct {
	pump *linePump
	stop chan struct{}
	cur  []byte
}

func (r *pumpReader) Read(p []byte) (int, error) {
	for len(r.cur) == 0 {
		select {
		case line, ok := <-r.pump.lines:
			if !ok {
				if err := r.pump.err(); err != nil && err != errNotJSONRPC {
					return 0, err
				}
				return 0, io.EOF
			}
			r.cur = line
		case <-r.stop:
			return 0, io.EOF
		}
	}
	n := copy(p, r.cur)
	r.cur = r.cur[n:]
	return n, nil
}

// http2StartReader delivers the server's output to the HTTP/2 client. Before
// the first HTTP/2 byte it consumes the pump: stray JSON-RPC lines are
// discarded, or, in strict mode (HTTP2Only clients), mean that the server does
// not speak HTTP/2 over STDIO. If HTTP/2 does not start within timeout, the
// connection fails.
type http2StartReader struct {
	pump    *linePump
	strict  bool
	timeout time.Duration
	started bool
	failure atomic.Pointer[error] // why HTTP/2 never started, if it didn't
}

func (r *http2StartReader) fail(err error) (int, error) {
	r.failure.Store(&err)
	return 0, err
}

// startErr returns why HTTP/2 never started, or nil.
func (r *http2StartReader) startErr() error {
	if p := r.failure.Load(); p != nil {
		return *p
	}
	return nil
}

// errNotHTTP2 means an HTTP2Only client got JSON-RPC instead of HTTP/2.
var errNotHTTP2 = errors.New("server answered with JSON-RPC, not HTTP/2: it does not support " + HTTP2StdioProtocolVersion)

func (r *http2StartReader) Read(p []byte) (int, error) {
	if !r.started {
		timer := time.NewTimer(r.timeout)
		defer timer.Stop()
	wait:
		for {
			select {
			case _, ok := <-r.pump.lines:
				if !ok {
					break wait
				}
				if r.strict {
					return r.fail(errNotHTTP2)
				}
				// A stray JSON-RPC message written before the server read
				// the preface; the proposal forbids these during bootstrap.
			case <-timer.C:
				return r.fail(fmt.Errorf("server did not start HTTP/2 within %v", r.timeout))
			}
		}
		if err := r.pump.err(); err != errNotJSONRPC {
			if err == nil || err == io.EOF {
				err = fmt.Errorf("server closed its output without starting HTTP/2; it may not support %s", HTTP2StdioProtocolVersion)
			}
			return r.fail(err)
		}
		r.started = true
	}
	return r.pump.br.Read(p)
}

// readCloser combines a reader with the closer of the stream it reads from.
type readCloser struct {
	io.Reader
	io.Closer
}

type closerFunc func() error

func (f closerFunc) Close() error { return f() }
