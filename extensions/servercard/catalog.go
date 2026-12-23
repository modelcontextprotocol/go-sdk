// Copyright 2025 The Go MCP SDK Authors. All rights reserved.
// Use of this source code is governed by an MIT-style
// license that can be found in the LICENSE file.

package servercard

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strings"
)

const (
	// CatalogMediaType is the media type for AI Catalog documents.
	CatalogMediaType = "application/ai-catalog+json"

	// CatalogPath is the well-known path for a domain's AI Catalog.
	CatalogPath = "/.well-known/ai-catalog.json"

	// CatalogSpecVersion is the AI Catalog specification version that
	// [NewCatalogHandler] declares.
	CatalogSpecVersion = "1.0"
)

// CatalogEntry is an AI Catalog entry. It has exactly one of URL, the location
// of the artifact, or Data, the complete artifact inline.
type CatalogEntry struct {
	// Identifier uniquely identifies the artifact, such as
	// "urn:air:example.com:mcp:weather".
	Identifier string `json:"identifier"`
	// Type is the artifact's media type. It defaults to [MediaType].
	Type string          `json:"type"`
	URL  string          `json:"url,omitempty"`
	Data json.RawMessage `json:"data,omitempty"`
}

// CatalogHost identifies the operator of an AI Catalog.
type CatalogHost struct {
	DisplayName      string `json:"displayName"`
	Identifier       string `json:"identifier,omitempty"`
	DocumentationURL string `json:"documentationUrl,omitempty"`
	LogoURL          string `json:"logoUrl,omitempty"`
}

// CatalogOptions configures [NewCatalogHandler].
type CatalogOptions struct {
	// Host, if set, identifies who operates the catalog.
	Host *CatalogHost
}

type catalog struct {
	SpecVersion string         `json:"specVersion"`
	Host        *CatalogHost   `json:"host,omitempty"`
	Entries     []CatalogEntry `json:"entries"`
}

// NewCatalogHandler returns a handler that serves an AI Catalog listing
// entries. Mount it at [CatalogPath] for domain-level discovery. Use
// [Handler.Entry] to list a hosted Server Card.
//
// NewCatalogHandler returns an error if an entry or the host is invalid, or if
// two entries share an identifier. Like [Handler], it answers GET, HEAD and
// OPTIONS with discovery CORS, caching and ETag headers.
func NewCatalogHandler(entries []CatalogEntry, opts *CatalogOptions) (http.Handler, error) {
	doc := catalog{SpecVersion: CatalogSpecVersion, Entries: make([]CatalogEntry, 0, len(entries))}
	if opts != nil && opts.Host != nil {
		if err := validateHost(opts.Host); err != nil {
			return nil, err
		}
		host := *opts.Host
		doc.Host = &host
	}
	seen := make(map[string]bool)
	for i, entry := range entries {
		if entry.Type == "" {
			entry.Type = MediaType
		}
		if err := validateEntry(entry); err != nil {
			return nil, fmt.Errorf("catalog entry %d: %w", i, err)
		}
		if seen[entry.Identifier] {
			return nil, fmt.Errorf("catalog entry %d: identifier %q is not unique", i, entry.Identifier)
		}
		seen[entry.Identifier] = true
		doc.Entries = append(doc.Entries, entry)
	}
	d, err := newDocument(doc, CatalogMediaType)
	if err != nil {
		return nil, err
	}
	return http.HandlerFunc(d.serveHTTP), nil
}

func validateEntry(entry CatalogEntry) error {
	if strings.TrimSpace(entry.Identifier) == "" {
		return errors.New("identifier must be set")
	}
	if (entry.URL == "") == (entry.Data == nil) {
		return errors.New("exactly one of url and data must be set")
	}
	if entry.URL != "" {
		if strings.Contains(entry.URL, "{") {
			return fmt.Errorf("url must not be a template: %q", entry.URL)
		}
		if err := validateLink(entry.URL); err != nil {
			return fmt.Errorf("url %w", err)
		}
		return nil
	}
	if !json.Valid(entry.Data) {
		return errors.New("data must be valid JSON")
	}
	if entry.Type == MediaType {
		var card ServerCard
		if err := json.Unmarshal(entry.Data, &card); err != nil {
			return fmt.Errorf("data must be a Server Card: %w", err)
		}
		if err := card.Validate(); err != nil {
			return fmt.Errorf("data: %w", err)
		}
	}
	return nil
}

func validateHost(host *CatalogHost) error {
	if host.DisplayName == "" {
		return errors.New("catalog host display name must be set")
	}
	for name, link := range map[string]string{"documentation URL": host.DocumentationURL, "logo URL": host.LogoURL} {
		if link == "" {
			continue
		}
		if err := validateLink(link); err != nil {
			return fmt.Errorf("catalog host %s %w", name, err)
		}
	}
	return nil
}

func validateLink(link string) error {
	if !isAbsoluteURI(link) {
		return fmt.Errorf("must be an absolute URI: %q", link)
	}
	if u, err := url.Parse(link); err != nil || u.User != nil {
		return fmt.Errorf("must not contain a username or password: %q", link)
	}
	return nil
}
