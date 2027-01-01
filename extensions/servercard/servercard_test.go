// Copyright 2025 The Go MCP SDK Authors. All rights reserved.
// Use of this source code is governed by an MIT-style
// license that can be found in the LICENSE file.

package servercard

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

const testEndpoint = "https://dice.example.com/mcp"

func testCard(t *testing.T, opts ...BuildOption) *ServerCard {
	t.Helper()
	impl := &mcp.Implementation{Name: "com.example/dice", Description: "Rolls dice.", Title: "Dice", Version: "1.0.0"}
	card, err := BuildServerCard(impl, opts...)
	if err != nil {
		t.Fatalf("BuildServerCard() error = %v", err)
	}
	return card
}

func TestBuildServerCard(t *testing.T) {
	card := testCard(t)
	if card.Schema != SchemaURL || card.Name != "com.example/dice" || card.Description != "Rolls dice." || card.Title != "Dice" {
		t.Fatalf("card = %+v, want implementation identity", card)
	}
	card = testCard(t, WithName("com.example/other"), WithDescription("Other."), WithRepository(Repository{URL: "https://github.com/example/dice", Source: "github"}))
	if card.Name != "com.example/other" || card.Description != "Other." || card.Repository.Source != "github" {
		t.Fatalf("card = %+v, want overrides", card)
	}

	for _, impl := range []*mcp.Implementation{
		nil,
		{Name: "dice", Description: "d", Version: "1.0.0"},
		{Name: "com.example/dice", Description: "d"},
		{Name: "com.example/dice", Version: "1.0.0"},
	} {
		if _, err := BuildServerCard(impl); err == nil {
			t.Errorf("BuildServerCard(%+v) succeeded, want error", impl)
		}
	}
}

func TestValidate(t *testing.T) {
	remote := func(r Remote) func(*ServerCard) {
		return func(c *ServerCard) { c.Remotes = []Remote{r} }
	}
	tests := []struct {
		name    string
		mutate  func(*ServerCard)
		wantErr string
	}{
		{"exact prerelease version", func(c *ServerCard) { c.Version = "1.0.0-rc.x+build.x" }, ""},
		{"date version", func(c *ServerCard) { c.Version = "2024-01-05" }, ""},
		{"100 Unicode characters", func(c *ServerCard) { c.Description = strings.Repeat("界", 100) }, ""},
		{"101 Unicode characters", func(c *ServerCard) { c.Description = strings.Repeat("界", 101) }, "100 characters"},
		{"version range", func(c *ServerCard) { c.Version = ">=1.0.0" }, "exact version"},
		{"version wildcard", func(c *ServerCard) { c.Version = "1.x" }, "exact version"},
		{"version hyphen range", func(c *ServerCard) { c.Version = "1.2.3 - 2.0.0" }, "exact version"},
		{"name without namespace", func(c *ServerCard) { c.Name = "dice" }, "reverse-DNS"},
		{"relative website", func(c *ServerCard) { c.WebsiteURL = "relative/path" }, "website URL"},
		{"website with space", func(c *ServerCard) { c.WebsiteURL = "https://example.com/a b" }, "website URL"},
		{"icon theme", func(c *ServerCard) { c.Icons = []Icon{{Source: "https://example.com/i.png", Theme: "auto"}} }, "theme"},
		{"relative repository", func(c *ServerCard) { c.Repository = &Repository{URL: "repo", Source: "github"} }, "repository URL"},
		{"remote type", remote(Remote{Type: "stdio", URL: testEndpoint}), "unsupported type"},
		{"templated remote", remote(Remote{Type: RemoteTypeStreamableHTTP, URL: "https://{tenant}.example.com/mcp", Variables: map[string]Input{"tenant": {Format: InputFormatString}}}), ""},
		{"variable format", remote(Remote{Type: RemoteTypeStreamableHTTP, URL: testEndpoint, Variables: map[string]Input{"v": {Format: "date"}}}), "input format"},
		{"header format", remote(Remote{Type: RemoteTypeStreamableHTTP, URL: testEndpoint, Headers: []KeyValueInput{{Name: "X", Input: Input{Format: "date"}}}}), "input format"},
		{"extensionsInfo", remote(Remote{Type: RemoteTypeStreamableHTTP, URL: testEndpoint, ExtensionsInfo: map[string]map[string]any{"io.modelcontextprotocol/events": {}}}), ""},
		{"extensionsInfo without prefix", remote(Remote{Type: RemoteTypeStreamableHTTP, URL: testEndpoint, ExtensionsInfo: map[string]map[string]any{"events": {}}}), "prefixed"},
		{"extensionsInfo null", remote(Remote{Type: RemoteTypeStreamableHTTP, URL: testEndpoint, ExtensionsInfo: map[string]map[string]any{"com.example/ext": nil}}), "object"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			card := testCard(t)
			tt.mutate(card)
			err := card.Validate()
			if tt.wantErr == "" && err != nil {
				t.Fatalf("Validate() error = %v", err)
			}
			if tt.wantErr != "" && (err == nil || !strings.Contains(err.Error(), tt.wantErr)) {
				t.Fatalf("Validate() error = %v, want error containing %q", err, tt.wantErr)
			}
		})
	}
}

func TestNewHandler(t *testing.T) {
	for _, tt := range []struct {
		name, endpoint string
		card           *ServerCard
	}{
		{"invalid card", testEndpoint, &ServerCard{}},
		{"missing endpoint", "", testCard(t)},
		{"relative endpoint", "/mcp", testCard(t)},
		{"template endpoint", "https://{tenant}.example.com/mcp", testCard(t)},
		{"credentials", "https://user:pass@dice.example.com/mcp", testCard(t)},
	} {
		if _, err := NewHandler(tt.card, tt.endpoint); err == nil {
			t.Errorf("%s: NewHandler() succeeded, want error", tt.name)
		}
	}

	card := testCard(t, WithName("io.github.example/dice-roller"))
	h, err := NewHandler(card, "https://dice.example.com/mcp/?tenant=a#top")
	if err != nil {
		t.Fatalf("NewHandler() error = %v", err)
	}
	want := CatalogEntry{Identifier: "urn:air:example.github.io:mcp:dice-roller", Type: MediaType, URL: "https://dice.example.com/mcp/server-card"}
	if got := h.Entry(); got.Identifier != want.Identifier || got.Type != want.Type || got.URL != want.URL {
		t.Fatalf("Entry() = %+v, want %+v", got, want)
	}

	card.Description = "Changed."
	_, _, body := serve(t, h, http.MethodGet, "")
	var served ServerCard
	if err := json.Unmarshal(body, &served); err != nil {
		t.Fatal(err)
	}
	if served.Description != "Rolls dice." {
		t.Errorf("served description = %q, want the card as of NewHandler", served.Description)
	}
	if len(served.Remotes) != 1 || served.Remotes[0].URL != "https://dice.example.com/mcp/?tenant=a#top" || served.Remotes[0].Type != RemoteTypeStreamableHTTP {
		t.Errorf("served remotes = %+v, want the endpoint", served.Remotes)
	}
}

func TestHandlersServeDiscoveryDocuments(t *testing.T) {
	cardHandler, err := NewHandler(testCard(t), testEndpoint)
	if err != nil {
		t.Fatal(err)
	}
	catalogHandler, err := NewCatalogHandler([]CatalogEntry{cardHandler.Entry()}, nil)
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name      string
		handler   http.Handler
		mediaType string
	}{
		{"card", cardHandler, MediaType},
		{"catalog", catalogHandler, CatalogMediaType},
	} {
		t.Run(tc.name, func(t *testing.T) {
			status, h, body := serve(t, tc.handler, http.MethodGet, "")
			sum := sha256.Sum256(body)
			etag := `"` + hex.EncodeToString(sum[:]) + `"`
			if status != http.StatusOK || h.Get("Content-Type") != tc.mediaType || h.Get("ETag") != etag || h.Get("Cache-Control") != "public, max-age=3600" {
				t.Fatalf("GET = %d %v", status, h)
			}
			for _, tt := range []struct {
				method, ifNoneMatch string
				wantStatus          int
				wantBody            bool
			}{
				{http.MethodHead, "", http.StatusOK, false},
				{http.MethodGet, etag, http.StatusNotModified, false},
				{http.MethodGet, "W/" + etag, http.StatusNotModified, false},
				{http.MethodGet, `"other", ` + etag, http.StatusNotModified, false},
				{http.MethodGet, "*", http.StatusNotModified, false},
				{http.MethodGet, `"other"`, http.StatusOK, true},
				{http.MethodOptions, "", http.StatusNoContent, false},
				{http.MethodPost, "", http.StatusMethodNotAllowed, true},
			} {
				status, h, got := serve(t, tc.handler, tt.method, tt.ifNoneMatch)
				if status != tt.wantStatus || (len(got) > 0) != tt.wantBody {
					t.Errorf("%s If-None-Match %q = %d with %d bytes, want %d", tt.method, tt.ifNoneMatch, status, len(got), tt.wantStatus)
				}
				for key, want := range map[string]string{
					"Access-Control-Allow-Origin":   "*",
					"Access-Control-Allow-Methods":  "GET, HEAD, OPTIONS",
					"Access-Control-Allow-Headers":  "Content-Type, If-None-Match",
					"Access-Control-Expose-Headers": "ETag",
				} {
					if h.Get(key) != want {
						t.Errorf("%s %s = %q, want %q", tt.method, key, h.Get(key), want)
					}
				}
				if tt.wantStatus == http.StatusMethodNotAllowed && (h.Get("Allow") != "GET, HEAD, OPTIONS" || h.Get("Cache-Control") != "no-store") {
					t.Errorf("405 headers = %v", h)
				}
			}
		})
	}
}

func TestNewCatalogHandler(t *testing.T) {
	inline, err := json.Marshal(testCard(t))
	if err != nil {
		t.Fatal(err)
	}
	h, err := NewCatalogHandler([]CatalogEntry{
		{Identifier: "urn:air:example.com:mcp:dice", Data: inline},
		{Identifier: "urn:air:example.com:skill:review", Type: "application/agent-skills+zip", URL: "https://example.com/review.zip"},
	}, &CatalogOptions{Host: &CatalogHost{DisplayName: "Example"}})
	if err != nil {
		t.Fatalf("NewCatalogHandler() error = %v", err)
	}
	_, _, body := serve(t, h, http.MethodGet, "")
	var got struct {
		SpecVersion string            `json:"specVersion"`
		Host        map[string]string `json:"host"`
		Entries     []CatalogEntry    `json:"entries"`
	}
	if err := json.Unmarshal(body, &got); err != nil {
		t.Fatal(err)
	}
	if got.SpecVersion != "1.0" || got.Host["displayName"] != "Example" || len(got.Entries) != 2 || got.Entries[0].Type != MediaType {
		t.Fatalf("catalog = %s", body)
	}
	h, _ = NewCatalogHandler(nil, nil)
	if _, _, body := serve(t, h, http.MethodGet, ""); string(body) != `{"specVersion":"1.0","entries":[]}` {
		t.Fatalf("empty catalog = %s", body)
	}

	url := "https://dice.example.com/mcp/server-card"
	for _, tt := range []struct {
		name    string
		entries []CatalogEntry
		host    *CatalogHost
	}{
		{"missing identifier", []CatalogEntry{{URL: url}}, nil},
		{"neither url nor data", []CatalogEntry{{Identifier: "a"}}, nil},
		{"both url and data", []CatalogEntry{{Identifier: "a", URL: url, Data: inline}}, nil},
		{"relative url", []CatalogEntry{{Identifier: "a", URL: "/server-card"}}, nil},
		{"template url", []CatalogEntry{{Identifier: "a", URL: "https://{t}.example.com/server-card"}}, nil},
		{"url credentials", []CatalogEntry{{Identifier: "a", URL: "https://user@example.com/server-card"}}, nil},
		{"invalid inline card", []CatalogEntry{{Identifier: "a", Data: json.RawMessage(`{"name":"dice"}`)}}, nil},
		{"duplicate identifier", []CatalogEntry{{Identifier: "a", URL: url}, {Identifier: "a", URL: url}}, nil},
		{"host without name", nil, &CatalogHost{}},
		{"host relative link", nil, &CatalogHost{DisplayName: "Example", LogoURL: "logo.png"}},
	} {
		if _, err := NewCatalogHandler(tt.entries, &CatalogOptions{Host: tt.host}); err == nil {
			t.Errorf("%s: NewCatalogHandler() succeeded, want error", tt.name)
		}
	}
}

func serve(t *testing.T, h http.Handler, method, ifNoneMatch string) (int, http.Header, []byte) {
	t.Helper()
	r := httptest.NewRequest(method, "/", nil)
	if ifNoneMatch != "" {
		r.Header.Set("If-None-Match", ifNoneMatch)
	}
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)
	return w.Code, w.Header(), w.Body.Bytes()
}
