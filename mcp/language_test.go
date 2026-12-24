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
	"testing"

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
