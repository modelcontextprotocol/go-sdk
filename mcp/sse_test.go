// Copyright 2025 The Go MCP SDK Authors. All rights reserved.
// Use of this source code is governed by an MIT-style
// license that can be found in the LICENSE file.

package mcp

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/go-cmp/cmp"
	"github.com/modelcontextprotocol/go-sdk/jsonrpc"
)

// TestSSEServerTransport_SupportedVersions verifies that the deprecated
// HTTP+SSE transport does not advertise protocol revisions that only define
// stdio and Streamable HTTP (see #1112).
func TestSSEServerTransport_SupportedVersions(t *testing.T) {
	var tr SSEServerTransport
	versions := filterSupportedVersions(&tr, supportedProtocolVersions)
	if slices.Contains(versions, protocolVersion20260728) {
		t.Errorf("filterSupportedVersions(SSEServerTransport) = %v, must not include %q",
			versions, protocolVersion20260728)
	}
	if !slices.Contains(versions, protocolVersion20241105) {
		t.Errorf("filterSupportedVersions(SSEServerTransport) = %v, want %q (SSE-defined revision)",
			versions, protocolVersion20241105)
	}
	if len(versions) == 0 {
		t.Error("filterSupportedVersions(SSEServerTransport) is empty; want legacy SSE revisions")
	}
	for _, v := range supportedProtocolVersions {
		got := tr.SupportsProtocolVersion(v)
		want := v < protocolVersion20260728
		if got != want {
			t.Errorf("SupportsProtocolVersion(%q) = %v, want %v", v, got, want)
		}
	}
}

// TestSSEHandler_DiscoverFallsBackToInitialize checks that a Modern-first
// client connecting over HTTP+SSE does not stick on 2026-07-28: discover
// advertises only SSE-defined revisions, and Connect falls back to legacy
// initialize successfully.
func TestSSEHandler_DiscoverFallsBackToInitialize(t *testing.T) {
	ctx := context.Background()
	server := NewServer(testImpl, nil)
	sseHandler := NewSSEHandler(func(*http.Request) *Server { return server }, nil)
	httpServer := httptest.NewServer(sseHandler)
	defer httpServer.Close()

	client := NewClient(testImpl, nil)
	// Default Client.Connect probes with the latest protocol version (2026-07-28).
	cs, err := client.Connect(ctx, &SSEClientTransport{Endpoint: httpServer.URL}, nil)
	if err != nil {
		t.Fatalf("Connect over SSE with modern client: %v", err)
	}
	defer cs.Close()

	ir := cs.InitializeResult()
	if ir == nil {
		t.Fatal("InitializeResult is nil after Connect")
	}
	if ir.ProtocolVersion == protocolVersion20260728 {
		t.Errorf("InitializeResult.ProtocolVersion = %q; HTTP+SSE must not negotiate that revision",
			ir.ProtocolVersion)
	}
	if ir.ProtocolVersion != protocolVersion20251125 {
		// Client.Connect falls back to protocolVersion20251125 for legacy initialize.
		t.Errorf("InitializeResult.ProtocolVersion = %q, want %q (legacy fallback)",
			ir.ProtocolVersion, protocolVersion20251125)
	}
	if err := cs.Ping(ctx, nil); err != nil {
		t.Errorf("Ping after SSE fallback initialize: %v", err)
	}
}

func TestSSEServer(t *testing.T) {
	for _, closeServerFirst := range []bool{false, true} {
		t.Run(fmt.Sprintf("closeServerFirst=%t", closeServerFirst), func(t *testing.T) {
			ctx := context.Background()
			server := NewServer(testImpl, nil)
			AddTool(server, &Tool{Name: "greet"}, sayHi)

			sseHandler := NewSSEHandler(func(*http.Request) *Server { return server }, nil)

			serverSessions := make(chan *ServerSession, 1)
			sseHandler.onConnection = func(ss *ServerSession) {
				select {
				case serverSessions <- ss:
				default:
				}
			}
			httpServer := httptest.NewServer(sseHandler)
			defer httpServer.Close()

			var customClientUsed int64
			customClient := &http.Client{
				Transport: roundTripperFunc(func(req *http.Request) (*http.Response, error) {
					atomic.AddInt64(&customClientUsed, 1)
					return http.DefaultTransport.RoundTrip(req)
				}),
			}

			clientTransport := &SSEClientTransport{
				Endpoint:   httpServer.URL,
				HTTPClient: customClient,
			}

			c := NewClient(testImpl, nil)
			cs, err := c.Connect(ctx, clientTransport, nil)
			if err != nil {
				t.Fatal(err)
			}
			if err := cs.Ping(ctx, nil); err != nil {
				t.Fatal(err)
			}
			ss := <-serverSessions
			gotHi, err := cs.CallTool(ctx, &CallToolParams{
				Name:      "greet",
				Arguments: map[string]any{"Name": "user"},
			})
			if err != nil {
				t.Fatal(err)
			}
			wantHi := &CallToolResult{
				Content: []Content{
					&TextContent{Text: "hi user"},
				},
			}
			if diff := cmp.Diff(wantHi, gotHi, ctrCmpOpts...); diff != "" {
				t.Errorf("tools/call 'greet' mismatch (-want +got):\n%s", diff)
			}

			// Verify that customClient was used
			if atomic.LoadInt64(&customClientUsed) == 0 {
				t.Error("Expected custom HTTP client to be used, but it wasn't")
			}

			t.Run("badrequests", func(t *testing.T) {
				msgEndpoint := cs.mcpConn.(*sseClientConn).msgEndpoint.String()

				// Test some invalid data, and verify that we get 400s.
				badRequests := []struct {
					name             string
					body             string
					responseContains string
				}{
					{"not a method", `{"jsonrpc":"2.0", "method":"notamethod"}`, "not handled"},
					{"missing ID", `{"jsonrpc":"2.0", "method":"ping"}`, "missing id"},
				}
				for _, r := range badRequests {
					t.Run(r.name, func(t *testing.T) {
						resp, err := http.Post(msgEndpoint, "application/json", bytes.NewReader([]byte(r.body)))
						if err != nil {
							t.Fatal(err)
						}
						defer resp.Body.Close()
						if got, want := resp.StatusCode, http.StatusBadRequest; got != want {
							t.Errorf("Sending bad request %q: got status %d, want %d", r.body, got, want)
						}
						result, err := io.ReadAll(resp.Body)
						if err != nil {
							t.Fatalf("Reading response: %v", err)
						}
						if !bytes.Contains(result, []byte(r.responseContains)) {
							t.Errorf("Response body does not contain %q:\n%s", r.responseContains, string(result))
						}
					})
				}
			})

			// Test that closing either end of the connection terminates the other
			// end.
			if closeServerFirst {
				cs.Close()
				ss.Wait()
			} else {
				ss.Close()
				cs.Wait()
			}
		})
	}
}

// roundTripperFunc is a helper to create a custom RoundTripper
type roundTripperFunc func(*http.Request) (*http.Response, error)

func (f roundTripperFunc) RoundTrip(req *http.Request) (*http.Response, error) {
	return f(req)
}

func TestSSEClientTransport_HTTPErrors(t *testing.T) {
	tests := []struct {
		name           string
		statusCode     int
		wantErrContain string
	}{
		{
			name:           "401 Unauthorized",
			statusCode:     http.StatusUnauthorized,
			wantErrContain: "Unauthorized",
		},
		{
			name:           "403 Forbidden",
			statusCode:     http.StatusForbidden,
			wantErrContain: "Forbidden",
		},
		{
			name:           "404 Not Found",
			statusCode:     http.StatusNotFound,
			wantErrContain: "Not Found",
		},
		{
			name:           "500 Internal Server Error",
			statusCode:     http.StatusInternalServerError,
			wantErrContain: "Internal Server Error",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			// Create a test server that returns the specified status code
			httpServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				http.Error(w, http.StatusText(tt.statusCode), tt.statusCode)
			}))
			defer httpServer.Close()

			clientTransport := &SSEClientTransport{
				Endpoint: httpServer.URL,
			}

			c := NewClient(testImpl, nil)
			_, err := c.Connect(context.Background(), clientTransport, nil)

			if err == nil {
				t.Fatalf("expected error, got nil")
			}

			errStr := err.Error()
			if !bytes.Contains([]byte(errStr), []byte(tt.wantErrContain)) {
				t.Errorf("error message %q does not contain %q", errStr, tt.wantErrContain)
			}
		})
	}
}

// TestSSE405AllowHeader verifies RFC 9110 §15.5.6 compliance:
// 405 Method Not Allowed responses MUST include an Allow header.
func TestSSE405AllowHeader(t *testing.T) {
	server := NewServer(testImpl, nil)

	handler := NewSSEHandler(func(req *http.Request) *Server { return server }, nil)
	httpServer := httptest.NewServer(handler)
	defer httpServer.Close()

	methods := []string{"PUT", "PATCH", "DELETE", "OPTIONS"}
	for _, method := range methods {
		t.Run(method, func(t *testing.T) {
			req, err := http.NewRequest(method, httpServer.URL, nil)
			if err != nil {
				t.Fatal(err)
			}

			resp, err := http.DefaultClient.Do(req)
			if err != nil {
				t.Fatal(err)
			}
			defer resp.Body.Close()

			if got, want := resp.StatusCode, http.StatusMethodNotAllowed; got != want {
				t.Errorf("status code: got %d, want %d", got, want)
			}

			allow := resp.Header.Get("Allow")
			if allow != "GET, POST" {
				t.Errorf("Allow header: got %q, want %q", allow, "GET, POST")
			}
		})
	}
}

// TestSSELocalhostProtection verifies that DNS rebinding protection
// is automatically enabled for localhost servers.
func TestSSELocalhostProtection(t *testing.T) {
	server := NewServer(testImpl, nil)

	tests := []struct {
		name              string
		listenAddr        string
		hostHeader        string
		disableProtection bool
		wantStatus        int
	}{
		{
			name:       "127.0.0.1 accepts 127.0.0.1",
			listenAddr: "127.0.0.1:0",
			hostHeader: "127.0.0.1:1234",
			wantStatus: http.StatusOK,
		},
		{
			name:       "127.0.0.1 accepts localhost",
			listenAddr: "127.0.0.1:0",
			hostHeader: "localhost:1234",
			wantStatus: http.StatusOK,
		},
		{
			name:       "127.0.0.1 rejects evil.com",
			listenAddr: "127.0.0.1:0",
			hostHeader: "evil.com",
			wantStatus: http.StatusForbidden,
		},
		{
			name:       "127.0.0.1 rejects evil.com:80",
			listenAddr: "127.0.0.1:0",
			hostHeader: "evil.com:80",
			wantStatus: http.StatusForbidden,
		},
		{
			name:       "127.0.0.1 rejects localhost.evil.com",
			listenAddr: "127.0.0.1:0",
			hostHeader: "localhost.evil.com",
			wantStatus: http.StatusForbidden,
		},
		{
			name:       "0.0.0.0 via localhost rejects evil.com",
			listenAddr: "0.0.0.0:0",
			hostHeader: "evil.com",
			wantStatus: http.StatusForbidden,
		},
		{
			name:              "disabled accepts evil.com",
			listenAddr:        "127.0.0.1:0",
			hostHeader:        "evil.com",
			disableProtection: true,
			wantStatus:        http.StatusOK,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			opts := &SSEOptions{
				DisableLocalhostProtection: tt.disableProtection,
			}
			handler := NewSSEHandler(func(req *http.Request) *Server { return server }, opts)

			listener, err := net.Listen("tcp", tt.listenAddr)
			if err != nil {
				t.Fatalf("Failed to listen on %s: %v", tt.listenAddr, err)
			}
			defer listener.Close()

			srv := &http.Server{Handler: handler}
			go srv.Serve(listener)
			defer srv.Close()

			// Use a GET request since it's the entry point for SSE sessions.
			// For accepted requests, the response will be a hanging SSE stream,
			// but we only need to check the initial status code.
			req, err := http.NewRequest("GET", fmt.Sprintf("http://%s", listener.Addr().String()), nil)
			if err != nil {
				t.Fatal(err)
			}
			req.Host = tt.hostHeader
			req.Header.Set("Accept", "text/event-stream")

			resp, err := http.DefaultClient.Do(req)
			if err != nil {
				t.Fatal(err)
			}
			defer resp.Body.Close()

			if got := resp.StatusCode; got != tt.wantStatus {
				t.Errorf("Status code: got %d, want %d", got, tt.wantStatus)
			}
		})
	}
}

// TestSSEServerTransportMaxRequestBodyBytes exercises the limit on the exported
// [SSEServerTransport] directly, since it is documented as usable on its own.
func TestSSEServerTransportMaxRequestBodyBytes(t *testing.T) {
	requestOfSize := func(n int) []byte {
		b := bytes.Repeat([]byte(" "), n)
		b[0], b[n-1] = '{', '}'
		return b
	}
	testCases := []struct {
		name     string
		limit    int64
		request  []byte
		wantCode int
	}{
		{
			name:     "over limit returns",
			limit:    1024,
			request:  requestOfSize(2048),
			wantCode: http.StatusRequestEntityTooLarge,
		},
		{
			name:     "under limit accepted",
			limit:    1024,
			request:  []byte(`{"jsonrpc":"2.0","id":1,"method":"ping"}`),
			wantCode: http.StatusAccepted,
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			tr := &SSEServerTransport{
				Endpoint:            "/msg",
				Response:            httptest.NewRecorder(),
				MaxRequestBodyBytes: tc.limit,
			}
			if _, err := tr.Connect(context.Background()); err != nil {
				t.Fatalf("Connect: %v", err)
			}
			req := httptest.NewRequest(http.MethodPost, "/msg", bytes.NewReader(tc.request))
			req.Header.Set("Content-Type", "application/json")
			rec := httptest.NewRecorder()
			tr.ServeHTTP(rec, req)
			if rec.Code != tc.wantCode {
				t.Errorf("status = %d, want %d", rec.Code, tc.wantCode)
			}
		})
	}
}

func TestSSEClientTransportBufferedEvents(t *testing.T) {
	const endpoint = "event: endpoint\ndata: /messages\n\n"
	const message = "event: message\ndata: {\"jsonrpc\":\"2.0\",\"method\":\"notifications/tools/list_changed\"}\n\n"
	for _, coalesced := range []bool{false, true} {
		t.Run(fmt.Sprintf("coalesced=%t", coalesced), func(t *testing.T) {
			reader, writer := io.Pipe()
			defer reader.Close()
			defer writer.Close()
			prefix := endpoint
			if coalesced {
				prefix += message
			}
			transport := &SSEClientTransport{
				Endpoint: "http://example.com/sse",
				HTTPClient: &http.Client{Transport: roundTripperFunc(func(req *http.Request) (*http.Response, error) {
					return &http.Response{
						StatusCode: http.StatusOK,
						Header:     http.Header{"Content-Type": {"text/event-stream"}},
						Body: struct {
							io.Reader
							io.Closer
						}{io.MultiReader(strings.NewReader(prefix), reader), reader},
					}, nil
				})},
			}
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			conn, err := transport.Connect(ctx)
			if err != nil {
				t.Fatal(err)
			}
			defer conn.Close()
			if !coalesced {
				go func() { _, _ = io.WriteString(writer, message) }()
			}
			msg, err := conn.Read(ctx)
			if err != nil {
				t.Fatalf("Read: %v", err)
			}
			if req, ok := msg.(*jsonrpc.Request); !ok || req.Method != "notifications/tools/list_changed" {
				t.Fatalf("Read = %v, want tools/list_changed notification", msg)
			}
		})
	}
}

// TestSSEClientTransportSkipsNonMessageEvents verifies that the SSE client
// delivers "message" events, including events without a name, and skips other
// events, such as keep-alive pings, and events without data. Decoding those as
// JSON-RPC messages failed the read, which ended the session.
func TestSSEClientTransportSkipsNonMessageEvents(t *testing.T) {
	const stream = "event: endpoint\ndata: /messages\n\n" +
		"event: ping\ndata: ping\n\n" +
		"event: ping\n\n" +
		"id: 1\n\n" +
		"data: {\"jsonrpc\":\"2.0\",\"method\":\"notifications/tools/list_changed\"}\n\n" +
		"event: message\ndata: {\"jsonrpc\":\"2.0\",\"method\":\"notifications/prompts/list_changed\"}\n\n"
	reader, writer := io.Pipe()
	defer reader.Close()
	defer writer.Close()
	transport := &SSEClientTransport{
		Endpoint: "http://example.com/sse",
		HTTPClient: &http.Client{Transport: roundTripperFunc(func(req *http.Request) (*http.Response, error) {
			return &http.Response{
				StatusCode: http.StatusOK,
				Header:     http.Header{"Content-Type": {"text/event-stream"}},
				Body: struct {
					io.Reader
					io.Closer
				}{io.MultiReader(strings.NewReader(stream), reader), reader},
			}, nil
		})},
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	conn, err := transport.Connect(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	for _, want := range []string{"notifications/tools/list_changed", "notifications/prompts/list_changed"} {
		msg, err := conn.Read(ctx)
		if err != nil {
			t.Fatalf("Read: %v", err)
		}
		if req, ok := msg.(*jsonrpc.Request); !ok || req.Method != want {
			t.Fatalf("Read = %v, want %s notification", msg, want)
		}
	}
}

// TestSSECustomMethod verifies that a custom method registered with
// [AddReceivingCustomMethod] is accepted over the SSE transport. The POST
// handler pre-validates the method name against the server's method set, and
// used to consult only the standard methods, so a custom call was rejected with
// HTTP 400, which the client then reported as a failed write on the session.
func TestSSECustomMethod(t *testing.T) {
	type echoParams struct {
		ParamsBase
		Text string `json:"text"`
	}
	type echoResult struct {
		ResultBase
		Text string `json:"text"`
	}

	ctx := context.Background()
	server := NewServer(testImpl, nil)
	if err := AddReceivingCustomMethod(server, "acme/echo", func(_ context.Context, _ *ServerSession, params *echoParams) (*echoResult, error) {
		return &echoResult{Text: params.Text}, nil
	}); err != nil {
		t.Fatal(err)
	}

	sseHandler := NewSSEHandler(func(*http.Request) *Server { return server }, nil)
	httpServer := httptest.NewServer(sseHandler)
	defer httpServer.Close()

	client := NewClient(testImpl, nil)
	if err := AddSendingCustomMethod[*echoParams, *echoResult](client, "acme/echo"); err != nil {
		t.Fatal(err)
	}
	cs, err := client.Connect(ctx, &SSEClientTransport{Endpoint: httpServer.URL}, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer cs.Close()

	got, err := CallCustomMethod[*echoParams, *echoResult](ctx, cs, "acme/echo", &echoParams{Text: "hello"})
	if err != nil {
		t.Fatalf("CallCustomMethod: %v", err)
	}
	if got.Text != "hello" {
		t.Errorf("CallCustomMethod: got %q, want %q", got.Text, "hello")
	}

	// The session must still be usable after the custom call.
	if err := cs.Ping(ctx, nil); err != nil {
		t.Errorf("Ping after custom method: %v", err)
	}
}

// TestSSEClientConnectContextCanceled verifies that canceling the context
// passed to Connect after the handshake does not tear down the event stream.
func TestSSEClientConnectContextCanceled(t *testing.T) {
	server := NewServer(testImpl, nil)
	httpServer := httptest.NewServer(NewSSEHandler(func(*http.Request) *Server { return server }, nil))
	defer httpServer.Close()

	ctx, cancel := context.WithCancel(context.Background())
	cs, err := NewClient(testImpl, nil).Connect(ctx, &SSEClientTransport{Endpoint: httpServer.URL}, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer cs.Close()
	cancel()
	time.Sleep(100 * time.Millisecond)

	pingCtx, pingCancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer pingCancel()
	if err := cs.Ping(pingCtx, nil); err != nil {
		t.Errorf("Ping after canceling Connect context failed: %v", err)
	}
}

// TestSSEClientTransportCrossOriginRedirect verifies that a POST redirected to
// another origin is not followed. See #1429.
func TestSSEClientTransportCrossOriginRedirect(t *testing.T) {
	ctx := context.Background()

	var targetHits atomic.Int32
	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		targetHits.Add(1)
		http.Error(w, "redirect target", http.StatusInternalServerError)
	}))
	defer target.Close()

	server := NewServer(testImpl, nil)
	sseHandler := NewSSEHandler(func(*http.Request) *Server { return server }, nil)
	httpServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPost {
			body, err := io.ReadAll(r.Body)
			if err != nil {
				http.Error(w, err.Error(), http.StatusInternalServerError)
				return
			}
			if bytes.Contains(body, []byte(`"method":"ping"`)) {
				http.Redirect(w, r, target.URL, http.StatusTemporaryRedirect)
				return
			}
			r.Body = io.NopCloser(bytes.NewReader(body))
		}
		sseHandler.ServeHTTP(w, r)
	}))
	defer httpServer.Close()

	session, err := NewClient(testImpl, nil).Connect(ctx, &SSEClientTransport{Endpoint: httpServer.URL}, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer session.Close()

	if err := session.Ping(ctx, nil); err == nil || !strings.Contains(err.Error(), "outside the origin") {
		t.Errorf("Ping() error = %v, want redirect not followed", err)
	}
	if n := targetHits.Load(); n != 0 {
		t.Errorf("redirect target got %d requests, want 0", n)
	}
}

func TestSSEClientTransportEndpointOrigin(t *testing.T) {
	ctx := context.Background()

	var targetHits atomic.Int32
	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		targetHits.Add(1)
		w.WriteHeader(http.StatusAccepted)
	}))
	defer target.Close()
	targetURL, err := url.Parse(target.URL)
	if err != nil {
		t.Fatal(err)
	}

	newEndpointServer := func(t *testing.T, tls bool, endpointFor func(serverURL string) string) *httptest.Server {
		t.Helper()
		var srv *httptest.Server
		h := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "text/event-stream")
			w.WriteHeader(http.StatusOK)
			_, _ = fmt.Fprintf(w, "event: endpoint\ndata: %s\n\n", endpointFor(srv.URL))
			if f, ok := w.(http.Flusher); ok {
				f.Flush()
			}
			<-r.Context().Done()
		})
		if tls {
			srv = httptest.NewTLSServer(h)
		} else {
			srv = httptest.NewServer(h)
		}
		t.Cleanup(srv.Close)
		return srv
	}

	tests := []struct {
		name        string
		tls         bool
		endpointFor func(serverURL string) string
		wantErr     string
	}{
		{
			name:        "absolute cross-origin",
			endpointFor: func(string) string { return target.URL + "/messages" },
			wantErr:     "outside the origin",
		},
		{
			name:        "scheme-relative cross-origin",
			endpointFor: func(string) string { return "//" + targetURL.Host + "/messages" },
			wantErr:     "outside the origin",
		},
		{
			name: "added userinfo",
			endpointFor: func(serverURL string) string {
				u, _ := url.Parse(serverURL)
				return "http://evil@" + u.Host + "/messages"
			},
			wantErr: "userinfo",
		},
		{
			name: "scheme downgrade",
			tls:  true,
			endpointFor: func(serverURL string) string {
				u, _ := url.Parse(serverURL)
				return "http://" + u.Host + "/messages"
			},
			wantErr: "outside the origin",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			targetHits.Store(0)
			srv := newEndpointServer(t, tt.tls, tt.endpointFor)
			transport := &SSEClientTransport{
				Endpoint:   srv.URL,
				HTTPClient: srv.Client(),
			}
			conn, err := transport.Connect(ctx)
			if conn != nil {
				conn.Close()
			}
			if err == nil || !strings.Contains(err.Error(), tt.wantErr) {
				t.Fatalf("Connect() error = %v, want error containing %q", err, tt.wantErr)
			}
			if n := targetHits.Load(); n != 0 {
				t.Errorf("cross-origin target got %d requests, want 0", n)
			}
		})
	}

	t.Run("same-origin absolute endpoint", func(t *testing.T) {
		server := NewServer(testImpl, nil)
		sseHandler := NewSSEHandler(func(*http.Request) *Server { return server }, nil)
		var srv *httptest.Server
		srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Method == http.MethodGet {
				// Wrap ResponseWriter to rewrite the relative endpoint to an absolute same-origin URL.
				sseHandler.ServeHTTP(&endpointRewriteWriter{ResponseWriter: w, base: srv.URL}, r)
				return
			}
			sseHandler.ServeHTTP(w, r)
		}))
		defer srv.Close()

		session, err := NewClient(testImpl, nil).Connect(ctx, &SSEClientTransport{Endpoint: srv.URL}, nil)
		if err != nil {
			t.Fatalf("Connect() failed for same-origin absolute endpoint: %v", err)
		}
		defer session.Close()
		if err := session.Ping(ctx, nil); err != nil {
			t.Errorf("Ping() failed: %v", err)
		}
	})

	t.Run("relative endpoint resolved against final GET URL", func(t *testing.T) {
		var postPath atomic.Value
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch {
			case r.Method == http.MethodGet && r.URL.Path == "/start":
				http.Redirect(w, r, "/nested/sse", http.StatusTemporaryRedirect)
			case r.Method == http.MethodGet && r.URL.Path == "/nested/sse":
				w.Header().Set("Content-Type", "text/event-stream")
				w.WriteHeader(http.StatusOK)
				_, _ = fmt.Fprintf(w, "event: endpoint\ndata: messages\n\n")
				if f, ok := w.(http.Flusher); ok {
					f.Flush()
				}
				<-r.Context().Done()
			case r.Method == http.MethodPost:
				postPath.Store(r.URL.Path)
				w.WriteHeader(http.StatusAccepted)
			default:
				http.Error(w, "unexpected path "+r.URL.Path, http.StatusNotFound)
			}
		}))
		defer srv.Close()

		conn, err := (&SSEClientTransport{Endpoint: srv.URL + "/start"}).Connect(ctx)
		if err != nil {
			t.Fatalf("Connect() failed: %v", err)
		}
		defer conn.Close()
		if err := conn.Write(ctx, &jsonrpc.Request{Method: "ping"}); err != nil {
			t.Fatalf("Write() failed: %v", err)
		}
		if got, want := postPath.Load(), "/nested/messages"; got != want {
			t.Errorf("POST path = %v, want %q", got, want)
		}
	})

	t.Run("allowcrossoriginsseendpoint opt-out", func(t *testing.T) {
		old := allowcrossoriginsseendpoint
		allowcrossoriginsseendpoint = "1"
		t.Cleanup(func() { allowcrossoriginsseendpoint = old })

		targetHits.Store(0)
		srv := newEndpointServer(t, false, func(string) string { return target.URL + "/messages" })
		conn, err := (&SSEClientTransport{Endpoint: srv.URL}).Connect(ctx)
		if err != nil {
			t.Fatalf("Connect() with allowcrossoriginsseendpoint=1 failed: %v", err)
		}
		defer conn.Close()
		if err := conn.Write(ctx, &jsonrpc.Request{Method: "ping"}); err != nil {
			t.Fatalf("Write() failed: %v", err)
		}
		if n := targetHits.Load(); n != 1 {
			t.Errorf("target got %d requests, want 1", n)
		}
	})
}

type endpointRewriteWriter struct {
	http.ResponseWriter
	base    string
	rewrote bool
}

func (w *endpointRewriteWriter) Write(p []byte) (int, error) {
	if !w.rewrote && bytes.Contains(p, []byte("event: endpoint\ndata: ")) {
		w.rewrote = true
		replaced := bytes.Replace(p, []byte("event: endpoint\ndata: "), []byte("event: endpoint\ndata: "+w.base), 1)
		_, err := w.ResponseWriter.Write(replaced)
		if err != nil {
			return 0, err
		}
		return len(p), nil
	}
	return w.ResponseWriter.Write(p)
}

func (w *endpointRewriteWriter) Flush() {
	if f, ok := w.ResponseWriter.(http.Flusher); ok {
		f.Flush()
	}
}
