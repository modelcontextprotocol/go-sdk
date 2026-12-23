// Copyright 2025 The Go MCP SDK Authors. All rights reserved.
// Use of this source code is governed by an MIT-style
// license that can be found in the LICENSE file.

package servercard

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func testCard(t *testing.T, opts ...BuildOption) *ServerCard {
	t.Helper()
	opts = append([]BuildOption{WithName("com.example/dice"), WithDescription("Rolls dice.")}, opts...)
	card, err := BuildServerCard(testImplementation(), opts...)
	if err != nil {
		t.Fatalf("BuildServerCard() error = %v", err)
	}
	return card
}

func TestNewHandlerRejectsInvalidInput(t *testing.T) {
	tests := []struct {
		name     string
		card     *ServerCard
		endpoint string
		wantErr  string
	}{
		{"invalid card", &ServerCard{}, "https://dice.example.com/mcp", "schema"},
		{"nil card", nil, "https://dice.example.com/mcp", "nil"},
		{"missing endpoint", testCard(t), "", "endpoint"},
		{"relative endpoint", testCard(t), "/mcp", "endpoint"},
		{"non-HTTP endpoint", testCard(t), "ftp://dice.example.com/mcp", "endpoint"},
		{"template endpoint", testCard(t), "https://{tenant}.example.com/mcp", "endpoint"},
		{"credentials", testCard(t), "https://user:pass@dice.example.com/mcp", "password"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, err := NewHandler(tt.card, tt.endpoint)
			if err == nil || !strings.Contains(err.Error(), tt.wantErr) {
				t.Fatalf("NewHandler() error = %v, want error containing %q", err, tt.wantErr)
			}
		})
	}
}

func TestNewHandlerDefaultsRemoteToEndpoint(t *testing.T) {
	card := testCard(t)
	h, err := NewHandler(card, "https://dice.example.com/mcp")
	if err != nil {
		t.Fatalf("NewHandler() error = %v", err)
	}
	_, _, body := serveServerCard(t, h, "")
	var got ServerCard
	if err := json.Unmarshal(body, &got); err != nil {
		t.Fatalf("decoding response: %v", err)
	}
	want := []Remote{{Type: RemoteTypeStreamableHTTP, URL: "https://dice.example.com/mcp"}}
	if len(got.Remotes) != 1 || got.Remotes[0].Type != want[0].Type || got.Remotes[0].URL != want[0].URL {
		t.Fatalf("remotes = %+v, want %+v", got.Remotes, want)
	}
	if len(card.Remotes) != 0 {
		t.Fatalf("NewHandler modified the caller's card: %+v", card.Remotes)
	}

	explicit := testCard(t, WithRemotes(Remote{Type: RemoteTypeSSE, URL: "https://dice.example.com/sse"}))
	h, err = NewHandler(explicit, "https://dice.example.com/mcp")
	if err != nil {
		t.Fatalf("NewHandler() error = %v", err)
	}
	_, _, body = serveServerCard(t, h, "")
	if err := json.Unmarshal(body, &got); err != nil {
		t.Fatalf("decoding response: %v", err)
	}
	if len(got.Remotes) != 1 || got.Remotes[0].URL != "https://dice.example.com/sse" {
		t.Fatalf("remotes = %+v, want the card's own remotes", got.Remotes)
	}
}

func TestHandlerEntry(t *testing.T) {
	tests := []struct {
		name     string
		cardName string
		endpoint string
		want     CatalogEntry
	}{
		{
			name:     "plain endpoint",
			cardName: "com.example/dice",
			endpoint: "https://dice.example.com/mcp",
			want:     CatalogEntry{Identifier: "urn:air:example.com:mcp:dice", Type: MediaType, URL: "https://dice.example.com/mcp/server-card"},
		},
		{
			name:     "trailing slash, query and fragment",
			cardName: "io.github.example/dice-roller",
			endpoint: "https://dice.example.com/mcp/?tenant=a#top",
			want:     CatalogEntry{Identifier: "urn:air:example.github.io:mcp:dice-roller", Type: MediaType, URL: "https://dice.example.com/mcp/server-card"},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			h, err := NewHandler(testCard(t, WithName(tt.cardName)), tt.endpoint)
			if err != nil {
				t.Fatalf("NewHandler() error = %v", err)
			}
			got := h.Entry()
			if got.Identifier != tt.want.Identifier || got.Type != tt.want.Type || got.URL != tt.want.URL || got.Data != nil {
				t.Fatalf("Entry() = %+v, want %+v", got, tt.want)
			}
		})
	}
}

func TestCatalogHandlerServesCatalog(t *testing.T) {
	card, err := NewHandler(testCard(t), "https://dice.example.com/mcp")
	if err != nil {
		t.Fatalf("NewHandler() error = %v", err)
	}
	inline, err := json.Marshal(testCard(t, WithName("com.example/coins")))
	if err != nil {
		t.Fatal(err)
	}
	h, err := NewCatalogHandler([]CatalogEntry{
		card.Entry(),
		{Identifier: "urn:air:example.com:mcp:coins", Data: inline},
		{Identifier: "urn:air:example.com:skill:review", Type: "application/agent-skills+zip", URL: "https://example.com/review.zip"},
	}, &CatalogOptions{Host: &CatalogHost{DisplayName: "Example", DocumentationURL: "https://example.com/docs"}})
	if err != nil {
		t.Fatalf("NewCatalogHandler() error = %v", err)
	}

	status, header, body := serveServerCard(t, h, "")
	if status != http.StatusOK {
		t.Fatalf("status = %d, want %d", status, http.StatusOK)
	}
	if got := header.Get("Content-Type"); got != CatalogMediaType {
		t.Fatalf("Content-Type = %q, want %q", got, CatalogMediaType)
	}
	assertDiscoveryHeaders(t, header)
	if got, want := header.Get("ETag"), quotedSHA256(body); got != want {
		t.Fatalf("ETag = %q, want %q", got, want)
	}
	status, _, _ = serveServerCard(t, h, header.Get("ETag"))
	if status != http.StatusNotModified {
		t.Fatalf("conditional status = %d, want %d", status, http.StatusNotModified)
	}

	var got struct {
		SpecVersion string                       `json:"specVersion"`
		Host        map[string]string            `json:"host"`
		Entries     []map[string]json.RawMessage `json:"entries"`
	}
	if err := json.Unmarshal(body, &got); err != nil {
		t.Fatalf("decoding catalog: %v", err)
	}
	if got.SpecVersion != "1.0" || got.Host["displayName"] != "Example" || len(got.Entries) != 3 {
		t.Fatalf("catalog = %s", body)
	}
	for i, wantType := range []string{MediaType, MediaType, "application/agent-skills+zip"} {
		var typ string
		if err := json.Unmarshal(got.Entries[i]["type"], &typ); err != nil || typ != wantType {
			t.Errorf("entry %d type = %s, want %q", i, got.Entries[i]["type"], wantType)
		}
		_, hasURL := got.Entries[i]["url"]
		_, hasData := got.Entries[i]["data"]
		if hasURL == hasData {
			t.Errorf("entry %d has url %t and data %t, want exactly one", i, hasURL, hasData)
		}
	}

	r := httptest.NewRequest(http.MethodOptions, CatalogPath, nil)
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)
	if w.Code != http.StatusNoContent || w.Header().Get("Access-Control-Allow-Headers") != "Content-Type, If-None-Match" {
		t.Fatalf("preflight = %d %v", w.Code, w.Header())
	}
}

func TestCatalogHandlerServesEmptyEntries(t *testing.T) {
	h, err := NewCatalogHandler(nil, nil)
	if err != nil {
		t.Fatalf("NewCatalogHandler() error = %v", err)
	}
	_, _, body := serveServerCard(t, h, "")
	if want := `{"specVersion":"1.0","entries":[]}`; string(body) != want {
		t.Fatalf("catalog = %s, want %s", body, want)
	}
}

func TestNewCatalogHandlerRejectsInvalidInput(t *testing.T) {
	entry := CatalogEntry{Identifier: "urn:air:example.com:mcp:dice", URL: "https://dice.example.com/mcp/server-card"}
	tests := []struct {
		name    string
		entries []CatalogEntry
		host    *CatalogHost
		wantErr string
	}{
		{"missing identifier", []CatalogEntry{{URL: entry.URL}}, nil, "identifier"},
		{"neither url nor data", []CatalogEntry{{Identifier: entry.Identifier}}, nil, "exactly one"},
		{"both url and data", []CatalogEntry{{Identifier: entry.Identifier, URL: entry.URL, Data: json.RawMessage(`{}`)}}, nil, "exactly one"},
		{"relative url", []CatalogEntry{{Identifier: entry.Identifier, URL: "/mcp/server-card"}}, nil, "absolute"},
		{"template url", []CatalogEntry{{Identifier: entry.Identifier, URL: "https://{tenant}.example.com/mcp/server-card"}}, nil, "template"},
		{"url credentials", []CatalogEntry{{Identifier: entry.Identifier, URL: "https://user@dice.example.com/mcp/server-card"}}, nil, "password"},
		{"invalid JSON data", []CatalogEntry{{Identifier: entry.Identifier, Data: json.RawMessage(`{`)}}, nil, "JSON"},
		{"invalid inline card", []CatalogEntry{{Identifier: entry.Identifier, Data: json.RawMessage(`{"name":"dice"}`)}}, nil, "data"},
		{"duplicate identifier", []CatalogEntry{entry, entry}, nil, "not unique"},
		{"host without name", nil, &CatalogHost{}, "display name"},
		{"host relative link", nil, &CatalogHost{DisplayName: "Example", LogoURL: "logo.png"}, "logo URL"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, err := NewCatalogHandler(tt.entries, &CatalogOptions{Host: tt.host})
			if err == nil || !strings.Contains(err.Error(), tt.wantErr) {
				t.Fatalf("NewCatalogHandler() error = %v, want error containing %q", err, tt.wantErr)
			}
		})
	}
}
