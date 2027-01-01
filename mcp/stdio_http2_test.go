// Copyright 2026 The Go MCP SDK Authors. All rights reserved.
// Use of this source code is governed by the license
// that can be found in the LICENSE file.

package mcp

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/jsonrpc"
)

// stdioPipes returns the two ends of a pair of pipes, as seen by a client and
// by a server process connected through stdin/stdout.
type stdioPipes struct {
	clientR *io.PipeReader // server stdout -> client
	serverW *io.PipeWriter
	serverR *io.PipeReader // client -> server stdin
	clientW *io.PipeWriter
}

func newStdioPipes() *stdioPipes {
	cr, sw := io.Pipe()
	sr, cw := io.Pipe()
	return &stdioPipes{clientR: cr, serverW: sw, serverR: sr, clientW: cw}
}

type sayArgs struct {
	Text string `json:"text"`
}

type sleepArgs struct {
	MS int `json:"ms"`
}

// newStdioHTTP2TestServer returns a server with an echo tool and a sleep tool
// that reports progress and observes cancellation.
func newStdioHTTP2TestServer(cancelled chan<- struct{}) *Server {
	s := NewServer(testImpl, nil)
	AddTool(s, &Tool{Name: "echo"}, func(ctx context.Context, req *CallToolRequest, args sayArgs) (*CallToolResult, any, error) {
		return &CallToolResult{Content: []Content{&TextContent{Text: "echo: " + args.Text}}}, nil, nil
	})
	AddTool(s, &Tool{Name: "sleep"}, func(ctx context.Context, req *CallToolRequest, args sleepArgs) (*CallToolResult, any, error) {
		select {
		case <-time.After(time.Duration(args.MS) * time.Millisecond):
			return &CallToolResult{Content: []Content{&TextContent{Text: "slept"}}}, nil, nil
		case <-ctx.Done():
			if cancelled != nil {
				cancelled <- struct{}{}
			}
			return nil, nil, ctx.Err()
		}
	})
	return s
}

func textOf(t *testing.T, res *CallToolResult) string {
	t.Helper()
	if len(res.Content) != 1 {
		t.Fatalf("got %d content items, want 1", len(res.Content))
	}
	tc, ok := res.Content[0].(*TextContent)
	if !ok {
		t.Fatalf("content is %T, want *TextContent", res.Content[0])
	}
	return tc.Text
}

func TestStdioHTTP2_Upgrade(t *testing.T) {
	ctx := context.Background()
	p := newStdioPipes()
	cancelled := make(chan struct{}, 1)
	server := newStdioHTTP2TestServer(cancelled)

	serverDone := make(chan error, 1)
	var seen bytes.Buffer // everything the server reads, in both phases
	var seenMu sync.Mutex
	go func() {
		in := readCloser{io.TeeReader(p.serverR, lockedWriter{&seenMu, &seen}), p.serverR}
		serverDone <- server.Run(ctx, &IOTransport{Reader: in, Writer: p.serverW, HTTP2: true})
		p.serverW.Close()
	}()

	client := NewClient(testImpl, nil)
	cs, err := client.Connect(ctx, &IOTransport{Reader: p.clientR, Writer: p.clientW, HTTP2: true}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if !switchedToHTTP2(cs) {
		t.Fatal("client connection did not switch to HTTP/2")
	}
	// HTTP/2 DATA frames carry the JSON bodies unmodified, so this counts
	// discovery requests in both phases.
	if _, err := cs.CallTool(ctx, &CallToolParams{Name: "echo", Arguments: map[string]any{"text": "first"}}); err != nil {
		t.Fatal(err)
	}
	seenMu.Lock()
	if n := strings.Count(seen.String(), `"server/discover"`); n != 1 {
		t.Errorf("server received %d server/discover requests across both phases, want 1", n)
	}
	seenMu.Unlock()

	// A slow call must not block a fast one: they use separate HTTP/2 streams.
	var wg sync.WaitGroup
	wg.Add(1)
	slowDone := make(chan time.Time, 1)
	go func() {
		defer wg.Done()
		if _, err := cs.CallTool(ctx, &CallToolParams{Name: "sleep", Arguments: map[string]any{"ms": 500}}); err != nil {
			t.Errorf("sleep: %v", err)
		}
		slowDone <- time.Now()
	}()
	time.Sleep(50 * time.Millisecond)
	res, err := cs.CallTool(ctx, &CallToolParams{Name: "echo", Arguments: map[string]any{"text": "hi"}})
	if err != nil {
		t.Fatal(err)
	}
	fastDone := time.Now()
	if got, want := textOf(t, res), "echo: hi"; got != want {
		t.Errorf("echo = %q, want %q", got, want)
	}
	wg.Wait()
	if slow := <-slowDone; !fastDone.Before(slow) {
		t.Errorf("fast call finished at %v, after the slow call at %v", fastDone, slow)
	}

	// Cancelling a call reaches the server's handler.
	cctx, cancel := context.WithTimeout(ctx, 100*time.Millisecond)
	defer cancel()
	if _, err := cs.CallTool(cctx, &CallToolParams{Name: "sleep", Arguments: map[string]any{"ms": 10000}}); err == nil {
		t.Error("cancelled call succeeded")
	}
	select {
	case <-cancelled:
	case <-time.After(5 * time.Second):
		t.Error("server handler did not observe cancellation")
	}

	if err := cs.Close(); err != nil && !errors.Is(err, io.ErrClosedPipe) {
		t.Errorf("Close: %v", err)
	}
	select {
	case err := <-serverDone:
		if err != nil {
			t.Errorf("Server.Run: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("server did not exit after the client closed")
	}
}

// TestStdioHTTP2_ServerWithoutHTTP2 checks that the client falls back to
// JSON-RPC when the server does not advertise the HTTP/2 revision.
func TestStdioHTTP2_ServerWithoutHTTP2(t *testing.T) {
	ctx := context.Background()
	p := newStdioPipes()
	server := newStdioHTTP2TestServer(nil)
	var seen bytes.Buffer // everything the server reads
	var seenMu sync.Mutex
	go func() {
		in := readCloser{io.TeeReader(p.serverR, lockedWriter{&seenMu, &seen}), p.serverR}
		server.Run(ctx, &IOTransport{Reader: in, Writer: p.serverW})
	}()

	client := NewClient(testImpl, nil)
	cs, err := client.Connect(ctx, &IOTransport{Reader: p.clientR, Writer: p.clientW, HTTP2: true}, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer cs.Close()
	if switchedToHTTP2(cs) {
		t.Fatal("client connection switched to HTTP/2; want JSON-RPC")
	}
	res, err := cs.CallTool(ctx, &CallToolParams{Name: "echo", Arguments: map[string]any{"text": "plain"}})
	if err != nil {
		t.Fatal(err)
	}
	if got, want := textOf(t, res), "echo: plain"; got != want {
		t.Errorf("echo = %q, want %q", got, want)
	}
	seenMu.Lock()
	defer seenMu.Unlock()
	if n := strings.Count(seen.String(), `"method":"server/discover"`); n != 1 {
		t.Errorf("server received %d server/discover requests, want 1", n)
	}
}

type lockedWriter struct {
	mu *sync.Mutex
	w  io.Writer
}

func (w lockedWriter) Write(p []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.w.Write(p)
}

// TestStdioHTTP2_ClientWithoutHTTP2 checks that an existing JSON-RPC client
// works unchanged against a server that supports the switch.
func TestStdioHTTP2_ClientWithoutHTTP2(t *testing.T) {
	ctx := context.Background()
	p := newStdioPipes()
	server := newStdioHTTP2TestServer(nil)
	serverDone := make(chan error, 1)
	go func() {
		serverDone <- server.Run(ctx, &IOTransport{Reader: p.serverR, Writer: p.serverW, HTTP2: true})
	}()

	client := NewClient(testImpl, nil)
	cs, err := client.Connect(ctx, &IOTransport{Reader: p.clientR, Writer: p.clientW}, nil)
	if err != nil {
		t.Fatal(err)
	}
	res, err := cs.CallTool(ctx, &CallToolParams{Name: "echo", Arguments: map[string]any{"text": "old client"}})
	if err != nil {
		t.Fatal(err)
	}
	if got, want := textOf(t, res), "echo: old client"; got != want {
		t.Errorf("echo = %q, want %q", got, want)
	}
	cs.Close()
	select {
	case <-serverDone:
	case <-time.After(5 * time.Second):
		t.Fatal("server did not exit after the client closed")
	}
}

// TestStdioHTTP2_DiscoverAdvertisesRevision checks the server/discover result
// seen by a raw JSON-RPC peer.
func TestStdioHTTP2_DiscoverAdvertisesRevision(t *testing.T) {
	ctx := context.Background()
	p := newStdioPipes()
	go newStdioHTTP2TestServer(nil).Run(ctx, &IOTransport{Reader: p.serverR, Writer: p.serverW, HTTP2: true})
	defer p.clientW.Close()

	req := `{"jsonrpc":"2.0","id":1,"method":"server/discover","params":{"_meta":{` +
		`"io.modelcontextprotocol/protocolVersion":"2026-07-28",` +
		`"io.modelcontextprotocol/clientInfo":{"name":"raw","version":"v0"},` +
		`"io.modelcontextprotocol/clientCapabilities":{}}}}` + "\n"
	if _, err := io.WriteString(p.clientW, req); err != nil {
		t.Fatal(err)
	}
	line, err := bufio.NewReader(p.clientR).ReadBytes('\n')
	if err != nil {
		t.Fatal(err)
	}
	var resp struct {
		Result DiscoverResult `json:"result"`
	}
	if err := json.Unmarshal(line, &resp); err != nil {
		t.Fatal(err)
	}
	if v := resp.Result.SupportedVersions; len(v) == 0 || v[0] != HTTP2StdioProtocolVersion {
		t.Errorf("supportedVersions = %v, want %q first", v, HTTP2StdioProtocolVersion)
	}
}

// TestStdioHTTP2_FragmentedPreface sends the preface one byte at a time.
func TestStdioHTTP2_FragmentedPreface(t *testing.T) {
	ctx := context.Background()
	p := newStdioPipes()
	go newStdioHTTP2TestServer(nil).Run(ctx, &IOTransport{Reader: p.serverR, Writer: p.serverW, HTTP2: true})

	client := NewClient(testImpl, nil)
	w := &byteAtATimeWriter{WriteCloser: p.clientW, remaining: len(http2ClientPreface)}
	cs, err := client.Connect(ctx, &IOTransport{Reader: p.clientR, Writer: w, HTTP2: true}, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer cs.Close()
	if !switchedToHTTP2(cs) {
		t.Fatal("client connection did not switch to HTTP/2")
	}
	res, err := cs.CallTool(ctx, &CallToolParams{Name: "echo", Arguments: map[string]any{"text": "split"}})
	if err != nil {
		t.Fatal(err)
	}
	if got, want := textOf(t, res), "echo: split"; got != want {
		t.Errorf("echo = %q, want %q", got, want)
	}
}

// byteAtATimeWriter writes the first preface it sees one byte at a time.
type byteAtATimeWriter struct {
	io.WriteCloser
	mu        sync.Mutex
	remaining int
}

func (w *byteAtATimeWriter) Write(p []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.remaining > 0 && strings.HasPrefix(string(p), http2ClientPreface[:1]) {
		n := 0
		for ; n < len(p) && w.remaining > 0; n++ {
			if _, err := w.WriteCloser.Write(p[n : n+1]); err != nil {
				return n, err
			}
			w.remaining--
		}
		m, err := w.WriteCloser.Write(p[n:])
		return n + m, err
	}
	return w.WriteCloser.Write(p)
}

// TestStdioHTTP2_InvalidPreface checks that a bad preface ends the connection
// without any JSON-RPC fallback.
func TestStdioHTTP2_InvalidPreface(t *testing.T) {
	ctx := context.Background()
	p := newStdioPipes()
	serverDone := make(chan error, 1)
	go func() {
		serverDone <- newStdioHTTP2TestServer(nil).Run(ctx, &IOTransport{Reader: p.serverR, Writer: p.serverW, HTTP2: true})
	}()
	go io.Copy(io.Discard, p.clientR)
	if _, err := io.WriteString(p.clientW, "PRI * HTTP/1.1\r\n\r\nXX\r\n\r\n"); err != nil {
		t.Fatal(err)
	}
	select {
	case err := <-serverDone:
		if !errors.Is(err, errInvalidPreface) {
			t.Errorf("Server.Run = %v, want %v", err, errInvalidPreface)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("server did not reject the invalid preface")
	}
}

// TestStdioHTTP2_ServerNotifications checks that server-initiated messages
// reach the client after the switch.
func TestStdioHTTP2_ServerNotifications(t *testing.T) {
	ctx := context.Background()
	p := newStdioPipes()
	server := NewServer(testImpl, nil)
	AddTool(server, &Tool{Name: "work"}, func(ctx context.Context, req *CallToolRequest, args struct{}) (*CallToolResult, any, error) {
		for i := 1; i <= 3; i++ {
			err := req.Session.NotifyProgress(ctx, &ProgressNotificationParams{
				ProgressToken: req.Params.GetProgressToken(),
				Progress:      float64(i),
				Total:         3,
			})
			if err != nil {
				return nil, nil, err
			}
		}
		return &CallToolResult{Content: []Content{&TextContent{Text: "done"}}}, nil, nil
	})
	go server.Run(ctx, &IOTransport{Reader: p.serverR, Writer: p.serverW, HTTP2: true})

	var mu sync.Mutex
	var progress []float64
	client := NewClient(testImpl, &ClientOptions{
		ProgressNotificationHandler: func(_ context.Context, req *ProgressNotificationClientRequest) {
			mu.Lock()
			progress = append(progress, req.Params.Progress)
			mu.Unlock()
		},
	})
	cs, err := client.Connect(ctx, &IOTransport{Reader: p.clientR, Writer: p.clientW, HTTP2: true}, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer cs.Close()
	if !switchedToHTTP2(cs) {
		t.Fatal("client connection did not switch to HTTP/2")
	}
	params := &CallToolParams{Name: "work", Arguments: map[string]any{}}
	params.SetProgressToken("tok")
	if _, err := cs.CallTool(ctx, params); err != nil {
		t.Fatal(err)
	}
	// Notification handlers run asynchronously, so the last notification may
	// be handled after the call returns (as on any transport). Wait for all.
	deadline := time.Now().Add(5 * time.Second)
	for {
		mu.Lock()
		n := len(progress)
		mu.Unlock()
		if n == 3 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("received %d progress notifications, want 3", n)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// TestStdioHTTP2_JSONAfterPreface checks the client-side handoff: a stray
// JSON-RPC message the server wrote before it read the preface is discarded,
// and HTTP/2 starts exactly at the first HTTP/2 byte. An HTTP2Only client
// treats the same message as proof that the server lacks HTTP/2 support.
func TestStdioHTTP2_JSONAfterPreface(t *testing.T) {
	const note = `{"jsonrpc":"2.0","method":"notifications/message"}` + "\n"
	const h2 = "\x00\x00\x12\x04"
	for _, strict := range []bool{false, true} {
		pump := startLinePump(bufio.NewReader(strings.NewReader(note + "\n" + h2)))
		got, err := io.ReadAll(&http2StartReader{pump: pump, strict: strict, timeout: 5 * time.Second})
		if strict {
			if !errors.Is(err, errNotHTTP2) {
				t.Errorf("strict: err = %v, want %v", err, errNotHTTP2)
			}
			continue
		}
		if err != nil {
			t.Fatal(err)
		}
		if string(got) != h2 {
			t.Errorf("HTTP/2 connection read %q, want %q", got, h2)
		}
	}
}

// fakeStdioServer is a raw JSON-RPC server used to simulate servers the SDK
// cannot produce, such as legacy servers that ignore server/discover.
type fakeStdioServer struct {
	mu      sync.Mutex
	methods []string
}

// serve answers each request with respond(method, id). respond returns the
// response line to write, or "" for none; it may block to simulate delays.
func (f *fakeStdioServer) serve(t *testing.T, p *stdioPipes, respond func(method, id string) string) {
	t.Helper()
	go func() {
		defer p.serverW.Close()
		br := bufio.NewReader(p.serverR)
		var wmu sync.Mutex
		for {
			line, err := br.ReadBytes('\n')
			if err != nil {
				return
			}
			var msg struct {
				ID     json.RawMessage `json:"id"`
				Method string          `json:"method"`
			}
			if json.Unmarshal(line, &msg) != nil {
				continue
			}
			f.mu.Lock()
			f.methods = append(f.methods, msg.Method)
			f.mu.Unlock()
			if msg.ID == nil {
				continue
			}
			go func(method, id string) {
				if out := respond(method, id); out != "" {
					wmu.Lock()
					io.WriteString(p.serverW, out+"\n")
					wmu.Unlock()
				}
			}(msg.Method, string(msg.ID))
		}
	}()
}

func (f *fakeStdioServer) count(method string) int {
	f.mu.Lock()
	defer f.mu.Unlock()
	n := 0
	for _, m := range f.methods {
		if m == method {
			n++
		}
	}
	return n
}

const (
	fakeInitResult     = `{"protocolVersion":"2025-11-25","capabilities":{},"serverInfo":{"name":"fake","version":"v1"}}`
	fakeDiscoverResult = `{"supportedVersions":["2026-07-28"],"capabilities":{},"_meta":{"io.modelcontextprotocol/serverInfo":{"name":"fake","version":"v1"}}}`
)

func fakeResult(id, result string) string {
	return `{"jsonrpc":"2.0","id":` + id + `,"result":` + result + `}`
}

func fakeError(id string, code int, msg string) string {
	return fmt.Sprintf(`{"jsonrpc":"2.0","id":%s,"error":{"code":%d,"message":%q}}`, id, code, msg)
}

// TestStdioHTTP2_InitializeFirst: for a legacy server that ignores
// server/discover, the client can skip discovery with an explicit protocol
// version, as with any transport.
func TestStdioHTTP2_InitializeFirst(t *testing.T) {
	ctx := context.Background()
	p := newStdioPipes()
	var f fakeStdioServer
	f.serve(t, p, func(method, id string) string {
		switch method {
		case "initialize":
			return fakeResult(id, fakeInitResult)
		case "ping":
			return fakeResult(id, `{}`)
		}
		return "" // ignores server/discover
	})
	client := NewClient(testImpl, nil)
	cs, err := client.Connect(ctx, &IOTransport{Reader: p.clientR, Writer: p.clientW, HTTP2: true}, &ClientSessionOptions{ProtocolVersion: protocolVersion20251125})
	if err != nil {
		t.Fatal(err)
	}
	defer cs.Close()
	if switchedToHTTP2(cs) {
		t.Error("switched to HTTP/2 without discovery")
	}
	if err := cs.Ping(ctx, nil); err != nil {
		t.Errorf("Ping: %v", err)
	}
	if n := f.count("server/discover"); n != 0 {
		t.Errorf("server/discover sent %d times, want 0", n)
	}
}

// switchedToHTTP2 reports whether the session's connection switched.
func switchedToHTTP2(cs *ClientSession) bool {
	u, ok := cs.mcpConn.(*upgradableConn)
	if !ok {
		return false
	}
	u.mu.Lock()
	defer u.mu.Unlock()
	return u.h2 != nil
}

// TestStdioHTTP2_PreDiscoveryServer: a server that answers server/discover
// with MethodNotFound gets exactly one discover and then initialize.
func TestStdioHTTP2_PreDiscoveryServer(t *testing.T) {
	ctx := context.Background()
	p := newStdioPipes()
	var f fakeStdioServer
	f.serve(t, p, func(method, id string) string {
		switch method {
		case "server/discover":
			return fakeError(id, jsonrpc.CodeMethodNotFound, "method not found")
		case "initialize":
			return fakeResult(id, fakeInitResult)
		}
		return ""
	})
	client := NewClient(testImpl, nil)
	cs, err := client.Connect(ctx, &IOTransport{Reader: p.clientR, Writer: p.clientW, HTTP2: true}, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer cs.Close()
	if n := f.count("server/discover"); n != 1 {
		t.Errorf("server/discover sent %d times, want 1", n)
	}
	if got := cs.InitializeResult().ProtocolVersion; got != protocolVersion20251125 {
		t.Errorf("negotiated %q, want %q", got, protocolVersion20251125)
	}
}

// The tests below follow the compatibility table in transports-wg#66.

// countingServerInput returns the server's input with every byte it reads
// recorded, for counting server/discover requests in both phases (HTTP/2 DATA
// frames carry JSON bodies unmodified).
func countingServerInput(p *stdioPipes) (io.ReadCloser, func(string) int) {
	var mu sync.Mutex
	var seen bytes.Buffer
	in := readCloser{io.TeeReader(p.serverR, lockedWriter{&mu, &seen}), p.serverR}
	return in, func(s string) int {
		mu.Lock()
		defer mu.Unlock()
		return strings.Count(seen.String(), s)
	}
}

func checkEcho(t *testing.T, cs *ClientSession, text string) {
	t.Helper()
	res, err := cs.CallTool(context.Background(), &CallToolParams{Name: "echo", Arguments: map[string]any{"text": text}})
	if err != nil {
		t.Fatal(err)
	}
	if got, want := textOf(t, res), "echo: "+text; got != want {
		t.Errorf("echo = %q, want %q", got, want)
	}
}

// Multi-version client, HTTP/2-only server: the server rejects legacy
// discovery with -32022 listing the revision, and the client switches.
func TestStdioHTTP2_HTTP2OnlyServer(t *testing.T) {
	ctx := context.Background()
	p := newStdioPipes()
	in, count := countingServerInput(p)
	go newStdioHTTP2TestServer(nil).Run(ctx, &IOTransport{Reader: in, Writer: p.serverW, HTTP2Only: true})

	cs, err := NewClient(testImpl, nil).Connect(ctx, &IOTransport{Reader: p.clientR, Writer: p.clientW, HTTP2: true}, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer cs.Close()
	if !switchedToHTTP2(cs) {
		t.Fatal("client did not switch to HTTP/2")
	}
	checkEcho(t, cs, "only")
	// One rejected legacy discover, then discovery over HTTP/2.
	if n := count(`"server/discover"`); n != 2 {
		t.Errorf("server received %d server/discover requests, want 2", n)
	}
	if n := count(`"initialize"`); n != 0 {
		t.Errorf("server received %d initialize requests, want 0 (no legacy fallback after -32022)", n)
	}
}

// HTTP/2-only client, multi-version server: HTTP/2 starts at byte zero.
func TestStdioHTTP2_HTTP2OnlyClient(t *testing.T) {
	for _, only := range []bool{false, true} {
		t.Run(fmt.Sprintf("serverHTTP2Only=%v", only), func(t *testing.T) {
			ctx := context.Background()
			p := newStdioPipes()
			in, count := countingServerInput(p)
			go newStdioHTTP2TestServer(nil).Run(ctx, &IOTransport{Reader: in, Writer: p.serverW, HTTP2: !only, HTTP2Only: only})

			cs, err := NewClient(testImpl, nil).Connect(ctx, &IOTransport{Reader: p.clientR, Writer: p.clientW, HTTP2: true, HTTP2Only: true}, nil)
			if err != nil {
				t.Fatal(err)
			}
			defer cs.Close()
			checkEcho(t, cs, "byte zero")
			if n := count(`"server/discover"`); n != 1 {
				t.Errorf("server received %d server/discover requests, want 1 (over HTTP/2 only)", n)
			}
		})
	}
}

// HTTP/2-only client, legacy server: the client reports incompatibility
// promptly instead of waiting for its start timeout.
func TestStdioHTTP2_HTTP2OnlyClientLegacyServer(t *testing.T) {
	ctx := context.Background()
	p := newStdioPipes()
	go newStdioHTTP2TestServer(nil).Run(ctx, &IOTransport{Reader: p.serverR, Writer: p.serverW})
	start := time.Now()
	_, err := NewClient(testImpl, nil).Connect(ctx, &IOTransport{Reader: p.clientR, Writer: p.clientW, HTTP2: true, HTTP2Only: true, HTTP2StartTimeout: 5 * time.Second}, nil)
	if err == nil {
		t.Fatal("Connect succeeded against a legacy server")
	}
	if elapsed := time.Since(start); elapsed > 3*time.Second {
		t.Errorf("Connect failed after %v; want a prompt failure, not the start timeout", elapsed)
	}
}

// HTTP/2-only client, silent server: the start deadline bounds the wait.
func TestStdioHTTP2_HTTP2OnlyClientStartTimeout(t *testing.T) {
	ctx := context.Background()
	p := newStdioPipes()
	go io.Copy(io.Discard, p.serverR) // reads but never answers
	start := time.Now()
	_, err := NewClient(testImpl, nil).Connect(ctx, &IOTransport{Reader: p.clientR, Writer: p.clientW, HTTP2: true, HTTP2Only: true, HTTP2StartTimeout: 300 * time.Millisecond}, nil)
	if err == nil {
		t.Fatal("Connect succeeded against a silent server")
	}
	if elapsed := time.Since(start); elapsed > 3*time.Second {
		t.Errorf("Connect failed after %v; want about the 300ms start timeout", elapsed)
	}
}

// A 2026-07-28 client without HTTP/2 support cannot use an HTTP/2-only server.
func TestStdioHTTP2_LegacyClientHTTP2OnlyServer(t *testing.T) {
	ctx := context.Background()
	p := newStdioPipes()
	go newStdioHTTP2TestServer(nil).Run(ctx, &IOTransport{Reader: p.serverR, Writer: p.serverW, HTTP2Only: true})
	if _, err := NewClient(testImpl, nil).Connect(ctx, &IOTransport{Reader: p.clientR, Writer: p.clientW}, nil); err == nil {
		t.Fatal("Connect succeeded; want an incompatibility error")
	}
}

// TestStdioHTTP2_HandshakeFailureInConnect: the switch completes inside
// Client.Connect, so a server that advertises the revision but never starts
// HTTP/2 makes Connect fail, rather than the first request after it.
func TestStdioHTTP2_HandshakeFailureInConnect(t *testing.T) {
	ctx := context.Background()
	p := newStdioPipes()
	var f fakeStdioServer
	f.serve(t, p, func(method, id string) string {
		if method == "server/discover" {
			return fakeResult(id, `{"supportedVersions":["`+HTTP2StdioProtocolVersion+`","2026-07-28"],"capabilities":{}}`)
		}
		return ""
	})
	start := time.Now()
	_, err := NewClient(testImpl, nil).Connect(ctx, &IOTransport{Reader: p.clientR, Writer: p.clientW, HTTP2: true, HTTP2StartTimeout: 300 * time.Millisecond}, nil)
	if err == nil {
		t.Fatal("Connect succeeded although the server never started HTTP/2")
	}
	if elapsed := time.Since(start); elapsed > 3*time.Second {
		t.Errorf("Connect failed after %v, want about the 300ms start timeout", elapsed)
	}
}
