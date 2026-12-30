// Copyright 2025 The Go MCP SDK Authors. All rights reserved.
// Use of this source code is governed by an MIT-style
// license that can be found in the LICENSE file.

package oauthex

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/http/httptrace"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/internal/util"
)

func TestCheckHTTPSOrLoopback(t *testing.T) {
	tests := []struct {
		name    string
		addr    string
		wantErr bool
	}{
		{name: "empty", addr: "", wantErr: false},
		{name: "https dns allowed", addr: "https://example.com/prm", wantErr: false},
		{name: "cleartext dns disallowed", addr: "http://example.com/prm", wantErr: true},
		{name: "https loopback ip allowed", addr: "http://127.0.0.1:8080/prm", wantErr: false},
		{name: "http localhost allowed", addr: "http://localhost/prm", wantErr: false},
		{name: "https private ip disallowed", addr: "https://10.0.0.1/prm", wantErr: true},
		{name: "link local metadata disallowed", addr: "https://169.254.169.254/", wantErr: true},
		{name: "mapped private address disallowed", addr: "https://[::ffff:10.0.0.1]/prm", wantErr: true},
		{name: "https public ip allowed", addr: "https://8.8.8.8/prm", wantErr: false},
		{name: "https uppercase allowed", addr: "HTTPS://example.com/prm", wantErr: false},
		{name: "http ipv6 loopback allowed", addr: "http://[::1]:8080/prm", wantErr: false},
		{name: "non-http scheme on localhost disallowed", addr: "ftp://localhost/prm", wantErr: true},
		{name: "file scheme on localhost disallowed", addr: "file://localhost/prm", wantErr: true},
		{name: "custom scheme on ipv4 loopback disallowed", addr: "custom://127.0.0.1/prm", wantErr: true},
		{name: "custom scheme on ipv6 loopback disallowed", addr: "custom://[::1]/prm", wantErr: true},
		{name: "scheme-relative localhost disallowed", addr: "//localhost/prm", wantErr: true},
		{name: "opaque https disallowed", addr: "https:opaque", wantErr: true},
		{name: "https empty host disallowed", addr: "https:///prm", wantErr: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := checkHTTPSOrLoopback(tt.addr)
			if (err != nil) != tt.wantErr {
				t.Errorf("checkHTTPSOrLoopback(%q) error = %v, wantErr %v", tt.addr, err, tt.wantErr)
			}
		})
	}
}

func TestCheckHTTPOrHTTPS(t *testing.T) {
	tests := []struct {
		name    string
		addr    string
		wantErr bool
	}{
		{name: "empty", addr: "", wantErr: false},
		{name: "https allowed", addr: "https://example.com/docs", wantErr: false},
		{name: "http allowed", addr: "http://example.com/docs", wantErr: false},
		{name: "uppercase scheme allowed", addr: "HTTPS://example.com/docs", wantErr: false},
		{name: "ftp disallowed", addr: "ftp://example.com/docs", wantErr: true},
		{name: "file disallowed", addr: "file://localhost/docs", wantErr: true},
		{name: "custom scheme disallowed", addr: "custom://example.com/docs", wantErr: true},
		{name: "opaque http disallowed", addr: "http:opaque", wantErr: true},
		{name: "empty host disallowed", addr: "https:///docs", wantErr: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := checkHTTPOrHTTPS(tt.addr)
			if (err != nil) != tt.wantErr {
				t.Errorf("checkHTTPOrHTTPS(%q) error = %v, wantErr %v", tt.addr, err, tt.wantErr)
			}
		})
	}
}

func TestDiscoveryClientRedirect(t *testing.T) {
	newRequestTo := func(u string) *http.Request {
		t.Helper()
		r, err := http.NewRequest(http.MethodGet, u, nil)
		if err != nil {
			t.Fatalf("NewRequest(%q): %v", u, err)
		}
		return r
	}
	testCases := []struct {
		name        string
		custom      *http.Client
		req         *http.Request
		via         []*http.Request
		wantBlocked bool
	}{
		{
			name:        "redirect to public allowed",
			req:         newRequestTo("https://8.8.8.8/"),
			via:         []*http.Request{newRequestTo("https://93.184.216.34/")},
			wantBlocked: false,
		},
		{
			name:        "downgrade blocked",
			req:         newRequestTo("http://93.184.216.34/"),
			via:         []*http.Request{newRequestTo("https://93.184.216.34/")},
			wantBlocked: true,
		},
		{
			name:        "redirect to loopback blocked",
			req:         newRequestTo("https://127.0.0.1/"),
			via:         []*http.Request{newRequestTo("https://93.184.216.34/")},
			wantBlocked: true,
		},
		{
			name:        "redirect to hostname resolving to loopback blocked",
			req:         newRequestTo("https://localhost/"),
			via:         []*http.Request{newRequestTo("https://93.184.216.34/")},
			wantBlocked: true,
		},
		{
			name:        "custom client with no custom check",
			custom:      &http.Client{},
			req:         newRequestTo("https://127.0.0.1/"),
			via:         []*http.Request{newRequestTo("https://93.184.216.34/")},
			wantBlocked: true,
		},
		{
			name: "custom client check disable",
			custom: &http.Client{
				CheckRedirect: func(req *http.Request, via []*http.Request) error {
					return nil
				},
			},
			req:         newRequestTo("https://127.0.0.1/"),
			via:         []*http.Request{newRequestTo("https://93.184.216.34/")},
			wantBlocked: false,
		},
		{
			name: "too many redirects",
			req:  newRequestTo("https://8.8.8.8/"),
			via: func() []*http.Request {
				via := make([]*http.Request, maxDiscoveryRedirects)
				for i := range via {
					via[i] = newRequestTo("https://8.8.8.8/")
				}
				return via
			}(),
			wantBlocked: true,
		},
	}
	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			client, cleanup := newDiscoveryClient(tc.custom)
			defer cleanup()
			gotErr := client.CheckRedirect(tc.req, tc.via)
			if gotErr != nil && !tc.wantBlocked {
				t.Fatalf("client.CheckRedirect() error = %v", gotErr)
			}
			if gotErr == nil && tc.wantBlocked {
				t.Fatal("client.CheckRedirect() error = nil, want blocked")
			}
		})
	}
}

func TestDiscoveryBlocksInternalTarget(t *testing.T) {
	ctx := t.Context()
	for _, target := range []string{
		"https://169.254.169.254/latest/meta-data/",
		"https://10.0.0.1/.well-known/oauth-protected-resource",
	} {
		t.Run(target, func(t *testing.T) {
			_, err := GetProtectedResourceMetadata(ctx, target, target, nil)
			if err == nil {
				t.Fatalf("GetProtectedResourceMetadata(%q) succeeded, want SSRF rejection", target)
			}
			if !strings.Contains(err.Error(), "non-public") {
				t.Errorf("error = %v, want it to mention a non-public address", err)
			}
		})
	}
}

func TestDiscoveryAllowsLoopbackInitial(t *testing.T) {
	ctx := t.Context()
	h := &fakeResourceHandler{}
	server := httptest.NewTLSServer(h)
	defer server.Close()
	h.installHandlers(server.URL)

	metadataURL := server.URL + "/.well-known/oauth-protected-resource"
	prm, err := GetProtectedResourceMetadata(ctx, metadataURL, server.URL, server.Client())
	if err != nil {
		t.Fatalf("GetProtectedResourceMetadata on loopback failed: %v", err)
	}
	if prm == nil {
		t.Fatal("nil prm")
	}
}

func TestDiscoveryClosesClonedTransportConnections(t *testing.T) {
	run := func(t *testing.T, enableHTTP2 bool, mode string) {
		t.Helper()

		var (
			mu         sync.Mutex
			openConns  int
			totalConns int
			allClosed  = make(chan struct{}, 1)
		)
		inHandler := make(chan struct{}, 1)
		var srv *httptest.Server
		srv = httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if enableHTTP2 && r.ProtoMajor != 2 {
				t.Errorf("got HTTP/%d, want HTTP/2", r.ProtoMajor)
			}
			switch mode {
			case "ok":
				w.Header().Set("Content-Type", "application/json")
				_ = json.NewEncoder(w).Encode(&AuthServerMeta{
					Issuer:                srv.URL,
					AuthorizationEndpoint: srv.URL + "/authorize",
					TokenEndpoint:         srv.URL + "/token",
				})
			case "error":
				http.Error(w, "internal error", http.StatusInternalServerError)
			case "cancel":
				select {
				case inHandler <- struct{}{}:
				default:
				}
				<-r.Context().Done()
			default:
				t.Errorf("unknown mode %q", mode)
			}
		}))
		srv.EnableHTTP2 = enableHTTP2
		srv.Config.ConnState = func(_ net.Conn, s http.ConnState) {
			mu.Lock()
			defer mu.Unlock()
			switch s {
			case http.StateNew:
				openConns++
				totalConns++
			case http.StateClosed:
				openConns--
				if openConns == 0 {
					select {
					case allClosed <- struct{}{}:
					default:
					}
				}
			}
		}
		if enableHTTP2 {
			srv.StartTLS()
		} else {
			srv.Start()
		}
		defer srv.Close()

		var client *http.Client
		if enableHTTP2 {
			pool := x509.NewCertPool()
			pool.AddCert(srv.Certificate())
			client = &http.Client{
				Transport: &http.Transport{
					TLSClientConfig:   &tls.Config{RootCAs: pool},
					ForceAttemptHTTP2: true,
				},
			}
		} else {
			client = &http.Client{
				Transport: &http.Transport{
					TLSClientConfig: &tls.Config{MinVersion: tls.VersionTLS12},
				},
			}
		}

		switch mode {
		case "ok":
			for range 5 {
				meta, err := GetAuthServerMeta(t.Context(), srv.URL+"/.well-known/oauth-authorization-server", srv.URL, client)
				if err != nil {
					t.Fatalf("GetAuthServerMeta failed: %v", err)
				}
				if meta == nil {
					t.Fatal("GetAuthServerMeta returned nil metadata")
				}
			}
		case "error":
			for range 3 {
				if _, err := GetAuthServerMeta(t.Context(), srv.URL+"/.well-known/oauth-authorization-server", srv.URL, client); err == nil {
					t.Fatal("GetAuthServerMeta succeeded unexpectedly on HTTP 500")
				}
			}
		case "cancel":
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			done := make(chan error, 1)
			go func() {
				_, err := GetAuthServerMeta(ctx, srv.URL+"/.well-known/oauth-authorization-server", srv.URL, client)
				done <- err
			}()
			select {
			case <-inHandler:
			case err := <-done:
				t.Fatalf("GetAuthServerMeta returned before reaching handler: %v", err)
			}
			cancel()
			if err := <-done; err == nil {
				t.Fatal("GetAuthServerMeta succeeded unexpectedly after context cancellation")
			}
		}

		deadline := time.NewTimer(5 * time.Second)
		defer deadline.Stop()
		for {
			mu.Lock()
			open, total := openConns, totalConns
			mu.Unlock()
			if open == 0 {
				if total == 0 {
					t.Fatal("expected at least one connection to be opened")
				}
				return
			}
			select {
			case <-allClosed:
			case <-deadline.C:
				mu.Lock()
				open = openConns
				mu.Unlock()
				t.Fatalf("leaked %d open connections after discovery calls", open)
			}
		}
	}

	for _, proto := range []struct {
		name        string
		enableHTTP2 bool
	}{
		{"http1", false},
		{"http2", true},
	} {
		for _, mode := range []string{"ok", "error", "cancel"} {
			t.Run(proto.name+"_"+mode, func(t *testing.T) {
				run(t, proto.enableHTTP2, mode)
			})
		}
	}
}

func TestDiscoveryDoesNotCloseSharedOrProxyTransports(t *testing.T) {
	var discoverySrv *httptest.Server
	discoverySrv = httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(&AuthServerMeta{
			Issuer:                discoverySrv.URL,
			AuthorizationEndpoint: discoverySrv.URL + "/authorize",
			TokenEndpoint:         discoverySrv.URL + "/token",
		})
	}))
	discoverySrv.Start()
	defer discoverySrv.Close()

	// Separate keep-alive server used to verify that discovery does not close
	// idle connections owned by shared or uncloned transports.
	keepaliveSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	defer keepaliveSrv.Close()

	warmIdleConn := func(t *testing.T, rt http.RoundTripper) {
		t.Helper()
		c := &http.Client{Transport: rt}
		for range 10 {
			var putOK bool
			ctx := httptrace.WithClientTrace(t.Context(), &httptrace.ClientTrace{
				PutIdleConn: func(err error) {
					if err == nil {
						putOK = true
					}
				},
			})
			req, err := http.NewRequestWithContext(ctx, http.MethodGet, keepaliveSrv.URL, nil)
			if err != nil {
				t.Fatal(err)
			}
			resp, err := c.Do(req)
			if err != nil {
				t.Fatal(err)
			}
			_, _ = io.Copy(io.Discard, resp.Body)
			resp.Body.Close()
			if putOK {
				return
			}
		}
		t.Fatal("failed to place a connection into the idle pool")
	}

	assertIdleConnPreserved := func(t *testing.T, rt http.RoundTripper, client *http.Client) {
		t.Helper()
		warmIdleConn(t, rt)

		if _, err := GetAuthServerMeta(t.Context(), discoverySrv.URL+"/.well-known/oauth-authorization-server", discoverySrv.URL, client); err != nil {
			t.Fatalf("GetAuthServerMeta failed: %v", err)
		}

		var reused bool
		ctx := httptrace.WithClientTrace(t.Context(), &httptrace.ClientTrace{
			GotConn: func(info httptrace.GotConnInfo) {
				reused = info.Reused
			},
		})
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, keepaliveSrv.URL, nil)
		if err != nil {
			t.Fatal(err)
		}
		resp, err := (&http.Client{Transport: rt}).Do(req)
		if err != nil {
			t.Fatal(err)
		}
		_, _ = io.Copy(io.Discard, resp.Body)
		resp.Body.Close()
		if !reused {
			t.Error("idle connection on uncloned transport was closed by discovery")
		}
	}

	t.Run("nil_client", func(t *testing.T) {
		assertIdleConnPreserved(t, defaultDiscoveryTransport(), nil)
	})

	t.Run("nil_transport", func(t *testing.T) {
		assertIdleConnPreserved(t, defaultDiscoveryTransport(), &http.Client{})
	})

	t.Run("custom_dial_context", func(t *testing.T) {
		tr := &http.Transport{
			DialContext: (&net.Dialer{}).DialContext,
		}
		defer tr.CloseIdleConnections()
		assertIdleConnPreserved(t, tr, &http.Client{Transport: tr})
	})

	t.Run("proxy_transport", func(t *testing.T) {
		proxyURL, err := url.Parse("http://127.0.0.1:1")
		if err != nil {
			t.Fatal(err)
		}
		tr := &http.Transport{
			Proxy: func(req *http.Request) (*url.URL, error) {
				if !util.IsLoopback(req.URL.Host) {
					return proxyURL, nil
				}
				return nil, nil
			},
		}
		defer tr.CloseIdleConnections()
		assertIdleConnPreserved(t, tr, &http.Client{Transport: tr})
	})
}
