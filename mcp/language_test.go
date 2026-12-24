// Copyright 2025 The Go MCP SDK Authors. All rights reserved.
// Use of this source code is governed by the license
// that can be found in the LICENSE file.

package mcp

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/internal/jsonrpc2"
	"github.com/modelcontextprotocol/go-sdk/jsonrpc"
)

func TestNegotiateLanguage(t *testing.T) {
	supported := []string{"en", "fr", "de", "fr-CA"}
	for _, tt := range []struct{ preference, want string }{
		{"FR-ca, en;q=0.1", "fr-CA"},
		{"fr-CH, en;q=0.1", "fr"},
		{"en;q=0.100, de;q=0.80", "de"},
		{"en;q=0, *;q=0.8", "fr"},
		{"fr;q=0.2, *;q=0.9", "en"},
		{"fr;q=0.9999, de", "en"},
		{"fr;q=1.001", "en"},
		{"fr-*, de", "en"},
		{"fr; q =0.8", "en"},
		{"fr; Q=0.8", "fr"},
		{" , de, ", "de"},
		{"es", "en"},
		{"*", "en"},
		{"", "en"},
	} {
		if got := NegotiateLanguage(tt.preference, supported, "en"); got != tt.want {
			t.Errorf("NegotiateLanguage(%q) = %q, want %q", tt.preference, got, tt.want)
		}
	}
}

func TestContentLanguage(t *testing.T) {
	for _, tt := range []struct{ value, want string }{
		{"fr", "fr"},
		{"fr-CA, en", "fr-CA, en"},
		{"zh-Hant-TW", "zh-Hant-TW"},
		{"x-klingon", "x-klingon"},
		{"not_a_language", ""},
		{"fr;q=1", ""},
		{"fr,", ""},
		{"", ""},
	} {
		res := &CallToolResult{Meta: Meta{MetaKeyContentLanguage: tt.value}}
		if got := ContentLanguage(res); got != tt.want {
			t.Errorf("ContentLanguage(%q) = %q, want %q", tt.value, got, tt.want)
		}
	}
	if got := ContentLanguage(&CallToolResult{Meta: Meta{MetaKeyContentLanguage: 1}}); got != "" {
		t.Errorf("ContentLanguage(non-string) = %q, want empty", got)
	}
}

func languageTestServer() *Server {
	s := NewServer(testImpl, nil)
	s.AddTool(&Tool{Name: "language", InputSchema: map[string]any{"type": "object"}},
		func(ctx context.Context, req *CallToolRequest) (*CallToolResult, error) {
			preference := AcceptLanguage(req)
			language := NegotiateLanguage(preference, []string{"en", "fr", "fr-CA"}, "en")
			if token := req.Params.GetProgressToken(); token != nil {
				progress := &ProgressNotificationParams{ProgressToken: token, Progress: 1, Message: "En cours"}
				SetContentLanguage(progress, language)
				if err := req.Session.NotifyProgress(ctx, progress); err != nil {
					return nil, err
				}
			}
			res := &CallToolResult{Meta: Meta{"example": true}, Content: []Content{&TextContent{Text: preference}}}
			SetContentLanguage(res, language)
			return res, nil
		})
	s.AddTool(&Tool{Name: "language-error", InputSchema: map[string]any{"type": "object"}},
		func(context.Context, *CallToolRequest) (*CallToolResult, error) {
			return nil, &jsonrpc.Error{
				Code:    -32001,
				Message: "stable error message",
				Data:    []byte(`{"display":"Erreur","_meta":{"io.modelcontextprotocol/contentLanguage":"fr"}}`),
			}
		})
	return s
}

func TestStreamableLanguageMirrors(t *testing.T) {
	s := languageTestServer()
	h := NewStreamableHTTPHandler(func(*http.Request) *Server { return s }, &StreamableHTTPOptions{Stateless: true, JSONResponse: true})
	httpServer := httptest.NewServer(h)
	defer httpServer.Close()

	const preference = "fr-CA, fr;q=0.800"
	for _, tt := range []struct {
		name        string
		preference  any
		headers     []string
		content     string
		wantPrivate bool
	}{
		{name: "combined", preference: preference, headers: []string{" \tfr-CA\t", "fr;q=0.800 "}, content: "fr-CA"},
		{name: "stripped", preference: preference, content: "fr-CA", wantPrivate: true},
		{name: "bare", headers: []string{preference}, content: "en", wantPrivate: true},
		{name: "omitted", content: "en"},
		{name: "different casing", preference: preference, headers: []string{"fr-ca, fr;q=0.800"}},
		{name: "different spacing", preference: preference, headers: []string{"fr-CA,fr;q=0.800"}},
		{name: "different quality spelling", preference: preference, headers: []string{"fr-CA, fr;q=0.8"}},
		{name: "invalid agrees", preference: "fr;q=2", headers: []string{"fr;q=2"}, content: "en"},
		{name: "invalid mismatches", preference: "fr;q=2", headers: []string{"fr;q=3"}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			p := &CallToolParams{Name: "language"}
			if tt.preference != nil {
				p.Meta = Meta{MetaKeyAcceptLanguage: tt.preference}
			}
			jreq, err := jsonrpc2.NewCall(jsonrpc2.Int64ID(1), methodCallTool, p)
			if err != nil {
				t.Fatal(err)
			}
			body, err := jsonrpc.EncodeMessage(jreq)
			if err != nil {
				t.Fatal(err)
			}
			req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, httpServer.URL, strings.NewReader(string(body)))
			if err != nil {
				t.Fatal(err)
			}
			req.Header.Set("Accept", "application/json, text/event-stream")
			req.Header.Set("Content-Type", "application/json")
			for _, line := range tt.headers {
				req.Header.Add(acceptLanguageHeader, line)
			}
			resp, err := httpServer.Client().Do(req)
			if err != nil {
				t.Fatal(err)
			}
			defer resp.Body.Close()
			gotBody, err := io.ReadAll(resp.Body)
			if err != nil {
				t.Fatal(err)
			}
			msg, err := jsonrpc.DecodeMessage(gotBody)
			if err != nil {
				t.Fatalf("decode: %v; status %d, body %s", err, resp.StatusCode, gotBody)
			}
			if tt.content == "" {
				var wireErr *jsonrpc.Error
				if resp.StatusCode != 400 || !errors.As(msg.(*jsonrpc.Response).Error, &wireErr) || wireErr.Code != CodeHeaderMismatch {
					t.Fatalf("want HTTP 400 / HeaderMismatch; got %d: %s", resp.StatusCode, gotBody)
				}
				return
			}
			if got := resp.Header.Values(contentLanguageHeader); resp.StatusCode != 200 || !slices.Equal(got, []string{tt.content}) {
				t.Errorf("got %d, Content-Language %q; want 200, %q", resp.StatusCode, got, tt.content)
			}
			if got, _ := messageContentLanguage(msg); got != tt.content {
				t.Errorf("contentLanguage = %q, want %q", got, tt.content)
			}
			if !slices.Contains(resp.Header.Values("Vary"), acceptLanguageHeader) {
				t.Errorf("Vary missing %s: %v", acceptLanguageHeader, resp.Header)
			}
			if got := slices.Contains(resp.Header.Values("Cache-Control"), "private"); got != tt.wantPrivate {
				t.Errorf("private response = %t, want %t", got, tt.wantPrivate)
			}
		})
	}
}

func TestStreamableLanguageClient(t *testing.T) {
	for _, mode := range []struct {
		name string
		json bool
	}{{"json", true}, {"sse", false}} {
		t.Run(mode.name, func(t *testing.T) {
			s := languageTestServer()
			h := NewStreamableHTTPHandler(func(*http.Request) *Server { return s }, &StreamableHTTPOptions{Stateless: true, JSONResponse: mode.json})
			httpServer := httptest.NewServer(h)
			defer httpServer.Close()

			var corrupt atomic.Bool
			var mu sync.Mutex
			var mirrored, responseHeader []string
			httpClient := &http.Client{Transport: roundTripperFunc(func(req *http.Request) (*http.Response, error) {
				resp, err := httpServer.Client().Transport.RoundTrip(req)
				if err == nil && req.Header.Get(methodHeader) == methodCallTool {
					mu.Lock()
					defer mu.Unlock()
					mirrored = req.Header.Values(acceptLanguageHeader)
					responseHeader = resp.Header.Values(contentLanguageHeader)
					if corrupt.Load() {
						resp.Header.Set(contentLanguageHeader, "de")
					}
				}
				return resp, err
			})}
			headers := func() ([]string, []string) {
				mu.Lock()
				defer mu.Unlock()
				return slices.Clone(mirrored), slices.Clone(responseHeader)
			}
			progress := make(chan *ProgressNotificationParams, 1)
			client := NewClient(testImpl, &ClientOptions{
				ProgressNotificationHandler: func(_ context.Context, req *ProgressNotificationClientRequest) {
					progress <- req.Params
				},
			})
			cs, err := client.Connect(t.Context(), &StreamableClientTransport{Endpoint: httpServer.URL, HTTPClient: httpClient}, &ClientSessionOptions{ProtocolVersion: protocolVersion20260728})
			if err != nil {
				t.Fatal(err)
			}
			defer cs.Close()
			for _, preference := range []string{"fr-CA, fr;q=0.800", "fr", ""} {
				params := &CallToolParams{Name: "language"}
				var wantHeader []string
				if preference != "" {
					params.Meta = Meta{MetaKeyAcceptLanguage: preference}
					wantHeader = []string{preference}
				}
				if !mode.json && preference == "fr" {
					params.SetProgressToken("progress")
				}
				res, err := cs.CallTool(t.Context(), params)
				if err != nil {
					t.Fatal(err)
				}
				wantLanguage, _, _ := strings.Cut(preference, ",")
				if wantLanguage == "" {
					wantLanguage = "en"
				}
				if got := res.Content[0].(*TextContent).Text; got != preference || res.Meta[MetaKeyContentLanguage] != wantLanguage || res.Meta["example"] != true {
					t.Errorf("result for %q: text %q, metadata %v", preference, got, res.Meta)
				}
				mirrored, responseHeader := headers()
				if !slices.Equal(mirrored, wantHeader) {
					t.Errorf("Accept-Language = %q, want %q", mirrored, wantHeader)
				}
				wantHeader = nil
				if mode.json {
					wantHeader = []string{wantLanguage}
				}
				if !slices.Equal(responseHeader, wantHeader) {
					t.Errorf("Content-Language = %q, want %q", responseHeader, wantHeader)
				}
			}
			if !mode.json {
				select {
				case p := <-progress:
					if p.ProgressToken != "progress" || p.Message != "En cours" || p.Meta[MetaKeyContentLanguage] != "fr" {
						t.Errorf("unexpected localized notification: %+v", p)
					}
				case <-time.After(5 * time.Second):
					t.Fatal("no progress notification")
				}
			}
			_, err = cs.CallTool(t.Context(), &CallToolParams{
				Name: "language",
				Meta: Meta{MetaKeyAcceptLanguage: " fr"},
			})
			if err == nil || !strings.Contains(err.Error(), "cannot be mirrored exactly") {
				t.Errorf("unmirrorable request: got %v, want transport error", err)
			}
			_, err = cs.CallTool(t.Context(), &CallToolParams{Name: "language-error"})
			var wireErr *jsonrpc.Error
			if !errors.As(err, &wireErr) || wireErr.Code != -32001 || wireErr.Message != "stable error message" {
				t.Fatalf("localized error did not preserve code and message: %v", err)
			}
			_, responseHeader = headers()
			if mode.json && !slices.Equal(responseHeader, []string{"fr"}) {
				t.Errorf("error Content-Language = %q, want fr", responseHeader)
			}
			corrupt.Store(true)
			for _, name := range []string{"language-error", "language"} {
				_, err = cs.CallTool(t.Context(), &CallToolParams{Name: name})
				if err == nil || !strings.Contains(err.Error(), "Content-Language header does not match") {
					t.Errorf("%s: expected mismatched Content-Language error, got %v", name, err)
				}
			}
		})
	}
}

func TestLanguageResourceCacheVariants(t *testing.T) {
	var calls atomic.Int32
	s := NewServer(testImpl, nil)
	const uri = "test://language/1"
	s.AddResourceTemplate(&ResourceTemplate{Name: "language", URITemplate: "test://language/{id}"},
		func(_ context.Context, req *ReadResourceRequest) (*ReadResourceResult, error) {
			calls.Add(1)
			res := &ReadResourceResult{
				Cacheable: Cacheable{TTLMs: 60_000},
				Contents:  []*ResourceContents{{URI: req.Params.URI, Text: AcceptLanguage(req)}},
			}
			SetContentLanguage(res, "fr")
			return res, nil
		})
	cs := mustConnect(t, s, nil)
	checkVariants := func() {
		t.Helper()
		for _, preference := range []any{nil, "fr", "FR", ""} {
			params := &ReadResourceParams{URI: uri}
			want, _ := preference.(string)
			if preference != nil {
				params.Meta = Meta{MetaKeyAcceptLanguage: preference}
			}
			res, err := cs.ReadResource(t.Context(), params)
			if err != nil {
				t.Fatal(err)
			}
			if got := res.Contents[0].Text; got != want {
				t.Errorf("read for preference %q returned %q", preference, got)
			}
		}
	}
	checkVariants()
	checkVariants()
	if got := calls.Load(); got != 4 {
		t.Fatalf("cache made %d server calls, want 4 exact variants", got)
	}
	if _, err := cs.client.callResourceUpdatedHandler(t.Context(), &ResourceUpdatedNotificationRequest{
		Session: cs,
		Params:  &ResourceUpdatedNotificationParams{URI: uri},
	}); err != nil {
		t.Fatal(err)
	}
	checkVariants()
	if got := calls.Load(); got != 8 {
		t.Errorf("after invalidation cache made %d total calls, want 8", got)
	}
}
