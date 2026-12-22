// Copyright 2025 The Go MCP SDK Authors. All rights reserved.
// Use of this source code is governed by an MIT-style
// license that can be found in the LICENSE file.

//lint:file-ignore SA1019 tests exercise deprecated SEP-2577 APIs (roots, sampling, logging).

package mcp

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"net/http"
	"net/http/httptest"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/google/go-cmp/cmp"
	"github.com/google/go-cmp/cmp/cmpopts"
	"github.com/google/jsonschema-go/jsonschema"
	"github.com/modelcontextprotocol/go-sdk/internal/jsonrpc2"
	"github.com/modelcontextprotocol/go-sdk/jsonrpc"
)

type Item struct {
	Name  string
	Value string
}

type ListTestParams struct {
	Cursor string
}

func (p *ListTestParams) cursorPtr() *string {
	return &p.Cursor
}

type ListTestResult struct {
	Items      []*Item
	NextCursor string
}

func (r *ListTestResult) nextCursorPtr() *string {
	return &r.NextCursor
}

var allItems = []*Item{
	{"alpha", "val-A"},
	{"bravo", "val-B"},
	{"charlie", "val-C"},
	{"delta", "val-D"},
	{"echo", "val-E"},
	{"foxtrot", "val-F"},
	{"golf", "val-G"},
	{"hotel", "val-H"},
	{"india", "val-I"},
	{"juliet", "val-J"},
	{"kilo", "val-K"},
}

// generatePaginatedResults is a helper to create a sequence of mock responses for pagination.
// It simulates a server returning items in pages based on a given page size.
func generatePaginatedResults(all []*Item, pageSize int) []*ListTestResult {
	if len(all) == 0 {
		return []*ListTestResult{{Items: []*Item{}, NextCursor: ""}}
	}
	if pageSize <= 0 {
		panic("pageSize must be greater than 0")
	}
	numPages := (len(all) + pageSize - 1) / pageSize // Ceiling division
	var results []*ListTestResult
	for i := range numPages {
		startIndex := i * pageSize
		endIndex := min(startIndex+pageSize, len(all)) // Use min to prevent out of bounds
		nextCursor := ""
		if endIndex < len(all) { // If there are more items after this page
			nextCursor = fmt.Sprintf("cursor_%d", endIndex)
		}
		results = append(results, &ListTestResult{Items: all[startIndex:endIndex], NextCursor: nextCursor})
	}
	return results
}

func TestClientPaginateBasic(t *testing.T) {
	ctx := context.Background()
	testCases := []struct {
		name          string
		results       []*ListTestResult
		mockError     error
		initialParams *ListTestParams
		expected      []*Item
		expectError   bool
	}{
		{
			name:     "SinglePageAllItems",
			results:  generatePaginatedResults(allItems, len(allItems)),
			expected: allItems,
		},
		{
			name:     "MultiplePages",
			results:  generatePaginatedResults(allItems, 3),
			expected: allItems,
		},
		{
			name:     "EmptyResults",
			results:  generatePaginatedResults([]*Item{}, 10),
			expected: nil,
		},
		{
			name:        "ListFuncReturnsErrorImmediately",
			results:     []*ListTestResult{{}},
			mockError:   fmt.Errorf("API error on first call"),
			expected:    nil,
			expectError: true,
		},
		{
			name:          "InitialCursorProvided",
			initialParams: &ListTestParams{Cursor: "cursor_2"},
			results:       generatePaginatedResults(allItems[2:], 3),
			expected:      allItems[2:],
		},
		{
			name:          "CursorBeyondAllItems",
			initialParams: &ListTestParams{Cursor: "cursor_999"},
			results:       []*ListTestResult{{Items: []*Item{}, NextCursor: ""}},
			expected:      nil,
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			listFunc := func(ctx context.Context, params *ListTestParams) (*ListTestResult, error) {
				if len(tc.results) == 0 {
					t.Fatalf("listFunc called but no more results defined for test case %q", tc.name)
				}
				res := tc.results[0]
				tc.results = tc.results[1:]
				var err error
				if tc.mockError != nil {
					err = tc.mockError
				}
				return res, err
			}

			params := tc.initialParams
			if tc.initialParams == nil {
				params = &ListTestParams{}
			}

			var gotItems []*Item
			var iterationErr error
			seq := paginate(ctx, params, listFunc, func(r *ListTestResult) []*Item { return r.Items })
			for item, err := range seq {
				if err != nil {
					iterationErr = err
					break
				}
				gotItems = append(gotItems, item)
			}
			if tc.expectError {
				if iterationErr == nil {
					t.Errorf("paginate() expected an error during iteration, but got none")
				}
			} else {
				if iterationErr != nil {
					t.Errorf("paginate() got: %v, want: nil", iterationErr)
				}
			}
			if diff := cmp.Diff(tc.expected, gotItems, cmpopts.IgnoreUnexported(jsonschema.Schema{})); diff != "" {
				t.Fatalf("paginate() mismatch (-want +got):\n%s", diff)
			}
		})
	}
}

func TestClientLogger(t *testing.T) {
	// Case 1: No logger provided
	c1 := NewClient(&Implementation{Name: "test", Version: "1.0"}, nil)
	if c1.opts.Logger == nil {
		t.Error("expected default logger, got nil")
	}

	// Case 2: Logger provided
	logger := slog.Default()
	c2 := NewClient(&Implementation{Name: "test", Version: "1.0"}, &ClientOptions{
		Logger: logger,
	})
	if c2.opts.Logger != logger {
		t.Error("expected provided logger, got different one")
	}
}

func TestClientPaginateVariousPageSizes(t *testing.T) {
	ctx := context.Background()
	for i := 1; i < len(allItems)+1; i++ {
		testname := fmt.Sprintf("PageSize=%d", i)
		t.Run(testname, func(t *testing.T) {
			results := generatePaginatedResults(allItems, i)
			listFunc := func(ctx context.Context, params *ListTestParams) (*ListTestResult, error) {
				res := results[0]
				results = results[1:]
				return res, nil
			}
			var gotItems []*Item
			seq := paginate(ctx, &ListTestParams{}, listFunc, func(r *ListTestResult) []*Item { return r.Items })
			for item, err := range seq {
				if err != nil {
					t.Fatalf("paginate() unexpected error during iteration: %v", err)
				}
				gotItems = append(gotItems, item)
			}
			if diff := cmp.Diff(allItems, gotItems, cmpopts.IgnoreUnexported(jsonschema.Schema{})); diff != "" {
				t.Fatalf("paginate() mismatch (-want +got):\n%s", diff)
			}
		})
	}
}

func TestClientCapabilities(t *testing.T) {
	testCases := []struct {
		name             string
		configureClient  func(s *Client)
		clientOpts       ClientOptions
		protocolVersion  string // defaults to latestProtocolVersion if empty
		wantCapabilities *ClientCapabilities
	}{
		{
			name:            "default",
			configureClient: func(s *Client) {},
			wantCapabilities: &ClientCapabilities{
				Roots:   RootCapabilities{ListChanged: true},
				RootsV2: &RootCapabilities{ListChanged: true},
			},
		},
		{
			name:            "with sampling",
			configureClient: func(s *Client) {},
			clientOpts: ClientOptions{
				CreateMessageHandler: func(context.Context, *CreateMessageRequest) (*CreateMessageResult, error) {
					return nil, nil
				},
			},
			wantCapabilities: &ClientCapabilities{
				Roots:    RootCapabilities{ListChanged: true},
				RootsV2:  &RootCapabilities{ListChanged: true},
				Sampling: &SamplingCapabilities{},
			},
		},
		{
			name:            "with elicitation",
			configureClient: func(s *Client) {},
			clientOpts: ClientOptions{
				ElicitationHandler: func(context.Context, *ElicitRequest) (*ElicitResult, error) {
					return nil, nil
				},
			},
			protocolVersion: protocolVersion20251125,
			wantCapabilities: &ClientCapabilities{
				Roots:   RootCapabilities{ListChanged: true},
				RootsV2: &RootCapabilities{ListChanged: true},
				Elicitation: &ElicitationCapabilities{
					Form: &FormElicitationCapabilities{},
				},
			},
		},
		{
			name:            "with elicitation (old protocol)",
			configureClient: func(s *Client) {},
			clientOpts: ClientOptions{
				ElicitationHandler: func(context.Context, *ElicitRequest) (*ElicitResult, error) {
					return nil, nil
				},
			},
			protocolVersion: protocolVersion20250618,
			wantCapabilities: &ClientCapabilities{
				Roots:       RootCapabilities{ListChanged: true},
				RootsV2:     &RootCapabilities{ListChanged: true},
				Elicitation: &ElicitationCapabilities{},
			},
		},
		{
			name:            "with URL elicitation",
			configureClient: func(s *Client) {},
			clientOpts: ClientOptions{
				Capabilities: &ClientCapabilities{
					Roots:   RootCapabilities{ListChanged: true},
					RootsV2: &RootCapabilities{ListChanged: true},
					Elicitation: &ElicitationCapabilities{
						URL: &URLElicitationCapabilities{},
					},
				},
				ElicitationHandler: func(context.Context, *ElicitRequest) (*ElicitResult, error) {
					return nil, nil
				},
			},
			wantCapabilities: &ClientCapabilities{
				Roots:   RootCapabilities{ListChanged: true},
				RootsV2: &RootCapabilities{ListChanged: true},
				Elicitation: &ElicitationCapabilities{
					URL: &URLElicitationCapabilities{},
				},
			},
		},
		{
			name:            "with form and URL elicitation",
			configureClient: func(s *Client) {},
			clientOpts: ClientOptions{
				Capabilities: &ClientCapabilities{
					Roots:   RootCapabilities{ListChanged: true},
					RootsV2: &RootCapabilities{ListChanged: true},
					Elicitation: &ElicitationCapabilities{
						Form: &FormElicitationCapabilities{},
						URL:  &URLElicitationCapabilities{},
					},
				},
				ElicitationHandler: func(context.Context, *ElicitRequest) (*ElicitResult, error) {
					return nil, nil
				},
			},
			wantCapabilities: &ClientCapabilities{
				Roots:   RootCapabilities{ListChanged: true},
				RootsV2: &RootCapabilities{ListChanged: true},
				Elicitation: &ElicitationCapabilities{
					Form: &FormElicitationCapabilities{},
					URL:  &URLElicitationCapabilities{},
				},
			},
		},
		{
			name:            "no capabilities",
			configureClient: func(s *Client) {},
			clientOpts: ClientOptions{
				Capabilities: &ClientCapabilities{},
			},
			wantCapabilities: &ClientCapabilities{},
		},
		{
			name:            "no roots",
			configureClient: func(s *Client) {},
			clientOpts: ClientOptions{
				Capabilities: &ClientCapabilities{
					Sampling: &SamplingCapabilities{},
				},
			},
			wantCapabilities: &ClientCapabilities{
				Sampling: &SamplingCapabilities{},
			},
		},
		{
			name:            "roots-no list",
			configureClient: func(s *Client) {},
			clientOpts: ClientOptions{
				Capabilities: &ClientCapabilities{
					RootsV2: &RootCapabilities{ListChanged: false},
				},
			},
			wantCapabilities: &ClientCapabilities{
				RootsV2: &RootCapabilities{ListChanged: false},
			},
		},
		{
			name:            "custom capabilities with sampling",
			configureClient: func(s *Client) {},
			clientOpts: ClientOptions{
				Capabilities: &ClientCapabilities{
					RootsV2: &RootCapabilities{ListChanged: true},
				},
				CreateMessageHandler: func(context.Context, *CreateMessageRequest) (*CreateMessageResult, error) {
					return nil, nil
				},
			},
			wantCapabilities: &ClientCapabilities{
				Roots:    RootCapabilities{ListChanged: true},
				RootsV2:  &RootCapabilities{ListChanged: true},
				Sampling: &SamplingCapabilities{},
			},
		},
		{
			name:            "elicitation override",
			configureClient: func(s *Client) {},
			clientOpts: ClientOptions{
				Capabilities: &ClientCapabilities{
					Elicitation: &ElicitationCapabilities{
						URL: &URLElicitationCapabilities{},
					},
				},
				ElicitationHandler: func(context.Context, *ElicitRequest) (*ElicitResult, error) {
					return nil, nil
				},
			},
			wantCapabilities: &ClientCapabilities{
				Elicitation: &ElicitationCapabilities{
					URL: &URLElicitationCapabilities{},
				},
			},
		},
		{
			name:            "custom capabilities with experimental",
			configureClient: func(s *Client) {},
			clientOpts: ClientOptions{
				Capabilities: &ClientCapabilities{
					Experimental: map[string]any{"custom": "value"},
					RootsV2:      &RootCapabilities{ListChanged: true},
				},
			},
			wantCapabilities: &ClientCapabilities{
				Experimental: map[string]any{"custom": "value"},
				Roots:        RootCapabilities{ListChanged: true},
				RootsV2:      &RootCapabilities{ListChanged: true},
			},
		},
		{
			name:            "extensions preserved",
			configureClient: func(s *Client) {},
			clientOpts: func() ClientOptions {
				caps := &ClientCapabilities{
					RootsV2: &RootCapabilities{ListChanged: true},
				}
				caps.AddExtension("io.example/ext1", map[string]any{"key": "value"})
				caps.AddExtension("io.example/ext2", nil)
				return ClientOptions{Capabilities: caps}
			}(),
			wantCapabilities: &ClientCapabilities{
				Extensions: map[string]any{
					"io.example/ext1": map[string]any{"key": "value"},
					"io.example/ext2": map[string]any{},
				},
				Roots:   RootCapabilities{ListChanged: true},
				RootsV2: &RootCapabilities{ListChanged: true},
			},
		},
		{
			name:            "default (new protocol)",
			configureClient: func(s *Client) {},
			protocolVersion: protocolVersion20260728,
			wantCapabilities: &ClientCapabilities{
				Roots:   RootCapabilities{},
				RootsV2: &RootCapabilities{},
			},
		},
		{
			name:            "roots listChanged true (new protocol)",
			configureClient: func(s *Client) {},
			clientOpts: ClientOptions{
				Capabilities: &ClientCapabilities{
					RootsV2: &RootCapabilities{ListChanged: true},
				},
			},
			protocolVersion: protocolVersion20260728,
			wantCapabilities: &ClientCapabilities{
				Roots:   RootCapabilities{},
				RootsV2: &RootCapabilities{},
			},
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			client := NewClient(testImpl, &tc.clientOpts)
			tc.configureClient(client)
			protocolVersion := tc.protocolVersion
			if protocolVersion == "" {
				protocolVersion = protocolVersion20251125
			}
			gotCapabilities := client.capabilities(protocolVersion)
			if diff := cmp.Diff(tc.wantCapabilities, gotCapabilities); diff != "" {
				t.Errorf("capabilities() mismatch (-want +got):\n%s", diff)
			}
		})
	}
}

func TestLookupTool(t *testing.T) {
	tool1 := &Tool{Name: "tool1", Description: "first"}
	tool2 := &Tool{Name: "tool2", Description: "second"}
	tool1Updated := &Tool{Name: "tool1", Description: "updated"}

	// page represents a single cached ListToolsResult, keyed by cursor.
	type page struct {
		cursor string
		tools  []*Tool
	}

	testCases := []struct {
		name   string
		pages  []page
		lookup string
		want   *Tool
	}{
		{
			name:   "empty cache",
			lookup: "tool1",
			want:   nil,
		},
		{
			name:   "single tool found",
			pages:  []page{{cursor: "", tools: []*Tool{tool1}}},
			lookup: "tool1",
			want:   tool1,
		},
		{
			name:   "unknown tool",
			pages:  []page{{cursor: "", tools: []*Tool{tool1}}},
			lookup: "nonexistent",
			want:   nil,
		},
		{
			name:   "multiple tools single page",
			pages:  []page{{cursor: "", tools: []*Tool{tool1, tool2}}},
			lookup: "tool2",
			want:   tool2,
		},
		{
			name: "tool found across paginated pages",
			pages: []page{
				{cursor: "", tools: []*Tool{tool1}},
				{cursor: "page2", tools: []*Tool{tool2}},
			},
			lookup: "tool2",
			want:   tool2,
		},
		{
			name: "re-list same cursor overwrites entry",
			pages: []page{
				{cursor: "", tools: []*Tool{tool1}},
				{cursor: "", tools: []*Tool{tool1Updated}},
			},
			lookup: "tool1",
			want:   tool1Updated,
		},
		{
			name:   "empty page no-op",
			pages:  []page{{cursor: "", tools: []*Tool{}}},
			lookup: "tool1",
			want:   nil,
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			cs := &ClientSession{}
			for _, p := range tc.pages {
				cs.toolsCache.put(p.cursor, &ListToolsResult{
					Cacheable: Cacheable{TTLMs: 60_000},
					Tools:     p.tools,
				})
			}
			got := cs.lookupTool(tc.lookup)
			if diff := cmp.Diff(tc.want, got); diff != "" {
				t.Errorf("lookupTool(%q) mismatch (-want +got):\n%s", tc.lookup, diff)
			}
		})
	}
}

// cachedKeys returns the keys in mc, sorted.
func cachedKeys[R CacheableResult](mc *methodCache[R]) []string {
	mc.mu.Lock()
	defer mc.mu.Unlock()
	return slices.Sorted(maps.Keys(mc.cachedValues))
}

// TestClientCachesOnlyCacheableResults verifies that the client keeps only the
// results it can serve from its caches, except for tools/list results, which
// lookupTool reads after they expire.
func TestClientCachesOnlyCacheableResults(t *testing.T) {
	var stableReads atomic.Int32
	srv := NewServer(testImpl, nil)
	srv.AddPrompt(&Prompt{Name: "prompt"}, func(context.Context, *GetPromptRequest) (*GetPromptResult, error) {
		return &GetPromptResult{}, nil
	})
	srv.AddTool(&Tool{Name: "tool", InputSchema: map[string]any{"type": "object"}},
		func(context.Context, *CallToolRequest) (*CallToolResult, error) {
			return &CallToolResult{}, nil
		})
	srv.AddResourceTemplate(&ResourceTemplate{Name: "volatile", URITemplate: "test://volatile/{id}"},
		func(_ context.Context, req *ReadResourceRequest) (*ReadResourceResult, error) {
			return &ReadResourceResult{
				Contents: []*ResourceContents{{URI: req.Params.URI, Text: "volatile"}},
			}, nil
		})
	srv.AddResourceTemplate(&ResourceTemplate{Name: "stable", URITemplate: "test://stable/{id}"},
		func(_ context.Context, req *ReadResourceRequest) (*ReadResourceResult, error) {
			stableReads.Add(1)
			return &ReadResourceResult{
				Cacheable: Cacheable{TTLMs: 60_000},
				Contents:  []*ResourceContents{{URI: req.Params.URI, Text: "stable"}},
			}, nil
		})
	cs := mustConnect(t, srv, nil)

	ctx := t.Context()
	// The list results have no TTL, as the server sets none by default.
	if _, err := cs.ListPrompts(ctx, nil); err != nil {
		t.Fatalf("ListPrompts() error = %v", err)
	}
	if _, err := cs.ListTools(ctx, nil); err != nil {
		t.Fatalf("ListTools() error = %v", err)
	}
	if _, err := cs.ListResources(ctx, nil); err != nil {
		t.Fatalf("ListResources() error = %v", err)
	}
	if _, err := cs.ListResourceTemplates(ctx, nil); err != nil {
		t.Fatalf("ListResourceTemplates() error = %v", err)
	}
	for range 2 {
		for _, uri := range []string{"test://volatile/1", "test://volatile/2", "test://stable/1"} {
			if _, err := cs.ReadResource(ctx, &ReadResourceParams{URI: uri}); err != nil {
				t.Fatalf("ReadResource(%q) error = %v", uri, err)
			}
		}
	}

	if got := stableReads.Load(); got != 1 {
		t.Errorf("the cacheable resource was read from the server %d times, want 1", got)
	}
	got := map[string][]string{
		"prompts":            cachedKeys(&cs.promptsCache),
		"tools":              cachedKeys(&cs.toolsCache),
		"resources":          cachedKeys(&cs.resourcesCache),
		"resource templates": cachedKeys(&cs.resourceTemplatesCache),
		"read resource":      cachedKeys(&cs.readResourceCache),
	}
	want := map[string][]string{
		"prompts":            nil,
		"tools":              {""},
		"resources":          nil,
		"resource templates": nil,
		"read resource":      {"test://stable/1"},
	}
	if diff := cmp.Diff(want, got, cmpopts.EquateEmpty()); diff != "" {
		t.Errorf("cached keys mismatch (-want +got):\n%s", diff)
	}
}

func TestToolsCacheLimit(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var cs ClientSession
		for i := range maxCacheEntries {
			name := fmt.Sprintf("tool%d", i)
			cs.toolsCache.put(name, &ListToolsResult{
				Cacheable: Cacheable{TTLMs: 1},
				Tools:     []*Tool{{Name: name}},
			})
			time.Sleep(time.Millisecond)
		}

		cs.toolsCache.put("tool1", &ListToolsResult{Tools: []*Tool{{Name: "updated"}}})
		if got := len(cs.toolsCache.cachedValues); got != maxCacheEntries {
			t.Errorf("cache holds %d entries after replacing a page, want %d", got, maxCacheEntries)
		}

		cs.toolsCache.put("new", &ListToolsResult{Tools: []*Tool{{Name: "new"}}})
		if got := len(cs.toolsCache.cachedValues); got != maxCacheEntries {
			t.Errorf("cache holds %d entries after adding a page, want %d", got, maxCacheEntries)
		}
		if cs.lookupTool("tool0") != nil {
			t.Error("cache kept the oldest page")
		}
		for _, name := range []string{"tool2", "updated", "new"} {
			if cs.lookupTool(name) == nil {
				t.Errorf("lookupTool(%q) missed a retained tool", name)
			}
		}
	})
}

func TestMethodCachePutCacheable(t *testing.T) {
	result := func(ttlMs int) *ReadResourceResult {
		return &ReadResourceResult{Cacheable: Cacheable{TTLMs: ttlMs}}
	}

	t.Run("uncacheable result removes a cached one", func(t *testing.T) {
		var mc methodCache[*ReadResourceResult]
		mc.putCacheable("test://a", result(60_000))
		mc.putCacheable("test://a", result(0))
		if got := len(mc.cachedValues); got != 0 {
			t.Errorf("cache holds %d entries after an uncacheable result, want 0", got)
		}
	})

	t.Run("full cache removes expired entries", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			var mc methodCache[*ReadResourceResult]
			for i := range maxCacheEntries {
				mc.putCacheable(fmt.Sprintf("test://%d", i), result(1000))
			}
			time.Sleep(2 * time.Second)
			mc.putCacheable("test://new", result(60_000))
			if diff := cmp.Diff([]string{"test://new"}, cachedKeys(&mc)); diff != "" {
				t.Errorf("cached keys mismatch (-want +got):\n%s", diff)
			}
		})
	})

	t.Run("full cache removes the oldest entry", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			var mc methodCache[*ReadResourceResult]
			for i := range maxCacheEntries {
				mc.putCacheable(fmt.Sprintf("test://%d", i), result(60_000))
				time.Sleep(time.Millisecond)
			}
			mc.putCacheable("test://new", result(60_000))
			if got := len(mc.cachedValues); got != maxCacheEntries {
				t.Errorf("cache holds %d entries, want %d", got, maxCacheEntries)
			}
			if _, ok := mc.cachedValues["test://0"]; ok {
				t.Error("cache kept the oldest entry")
			}
		})
	})

	t.Run("full cache keeps its entries when one is replaced", func(t *testing.T) {
		var mc methodCache[*ReadResourceResult]
		for i := range maxCacheEntries {
			mc.putCacheable(fmt.Sprintf("test://%d", i), result(60_000))
		}
		mc.putCacheable("test://1", result(60_000))
		if got := len(mc.cachedValues); got != maxCacheEntries {
			t.Errorf("cache holds %d entries, want %d", got, maxCacheEntries)
		}
	})
}

func TestClientCapabilitiesOverWire(t *testing.T) {
	testCases := []struct {
		name             string
		clientOpts       *ClientOptions
		wantCapabilities *ClientCapabilities
	}{
		{
			name:       "Default capabilities",
			clientOpts: nil,
			wantCapabilities: &ClientCapabilities{
				Roots:   RootCapabilities{ListChanged: true},
				RootsV2: &RootCapabilities{ListChanged: true},
			},
		},
		{
			name: "Custom Capabilities with roots listChanged false",
			clientOpts: &ClientOptions{
				Capabilities: &ClientCapabilities{
					RootsV2: &RootCapabilities{ListChanged: false},
				},
			},
			wantCapabilities: &ClientCapabilities{
				Roots:   RootCapabilities{ListChanged: false},
				RootsV2: &RootCapabilities{ListChanged: false},
			},
		},
		{
			name: "Dynamic sampling capability",
			clientOpts: &ClientOptions{
				Capabilities: &ClientCapabilities{
					RootsV2: &RootCapabilities{ListChanged: true},
				},
				CreateMessageHandler: func(context.Context, *CreateMessageRequest) (*CreateMessageResult, error) {
					return nil, nil
				},
			},
			wantCapabilities: &ClientCapabilities{
				Roots:    RootCapabilities{ListChanged: true},
				RootsV2:  &RootCapabilities{ListChanged: true},
				Sampling: &SamplingCapabilities{},
			},
		},
		{
			name: "Empty capabilities disables defaults",
			clientOpts: &ClientOptions{
				Capabilities: &ClientCapabilities{},
			},
			wantCapabilities: &ClientCapabilities{},
		},
		{
			name: "Extensions over wire",
			clientOpts: func() *ClientOptions {
				caps := &ClientCapabilities{
					RootsV2: &RootCapabilities{ListChanged: true},
				}
				caps.AddExtension("io.example/ext", map[string]any{"key": "value"})
				return &ClientOptions{Capabilities: caps}
			}(),
			wantCapabilities: &ClientCapabilities{
				Extensions: map[string]any{
					"io.example/ext": map[string]any{"key": "value"},
				},
				Roots:   RootCapabilities{ListChanged: true},
				RootsV2: &RootCapabilities{ListChanged: true},
			},
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()

			// Create client.
			impl := &Implementation{Name: "testClient", Version: "v1.0.0"}
			client := NewClient(impl, tc.clientOpts)

			// Connect client and server.
			cTransport, sTransport := NewInMemoryTransports()
			server := NewServer(&Implementation{Name: "testServer", Version: "v1.0.0"}, nil)
			ss, err := server.Connect(ctx, sTransport, nil)
			if err != nil {
				t.Fatal(err)
			}
			defer ss.Close()

			cs, err := client.Connect(ctx, cTransport, &ClientSessionOptions{ProtocolVersion: protocolVersion20251125})
			if err != nil {
				t.Fatal(err)
			}
			defer cs.Close()

			// Check that the server received the expected capabilities.
			initParams := ss.InitializeParams()
			if initParams == nil {
				t.Fatal("InitializeParams is nil")
			}

			if diff := cmp.Diff(tc.wantCapabilities, initParams.Capabilities); diff != "" {
				t.Errorf("Capabilities mismatch (-want +got):\n%s", diff)
			}
		})
	}
}

// TestClientConnectDiscover exercises the SEP-2575 server/discover probe that
// Client.Connect now sends before falling back to the legacy initialize
// handshake.
//
// Each subtest installs a server-side receiving middleware that intercepts the
// "server/discover" method and returns a canned response: a successful
// DiscoverResult, a "Method not found" error, an UnsupportedProtocolVersion
// error, an unrelated failure, or a DiscoverResult whose supportedVersions
// don't overlap with the SDK. The test then asserts the resulting session
// state and whether the legacy initialize handshake ran.
func TestClientConnectDiscover(t *testing.T) {
	const otherVersionsOnly = "1999-01-01"

	tests := []struct {
		name string
		// discoverHandler decides how the server replies to server/discover.
		// Returning (nil, nil) means "let the default stub handle it" (which
		// returns ErrMethodNotFound).
		discoverHandler func() (Result, error)
		// wantInitialize is true if the legacy initialize handshake should
		// have run (i.e. discover signaled "not supported").
		wantInitialize bool
		// wantVersion is the protocol version expected to end up on
		// ClientSession.state.InitializeResult after Connect returns.
		wantVersion string
	}{
		{
			name: "discover success skips initialize",
			discoverHandler: func() (Result, error) {
				return &DiscoverResult{
					Meta: Meta{
						MetaKeyServerInfo: &Implementation{Name: "discoverServer", Version: "v1.0.0"},
					},
					SupportedVersions: []string{protocolVersion20260728},
					Capabilities: &ServerCapabilities{
						Tools: &ToolCapabilities{ListChanged: true},
					},
				}, nil
			},
			wantInitialize: false,
			wantVersion:    protocolVersion20260728,
		},
		{
			name: "method not found falls back to initialize",
			discoverHandler: func() (Result, error) {
				return nil, jsonrpc2.ErrMethodNotFound
			},
			wantInitialize: true,
			wantVersion:    protocolVersion20251125,
		},
		{
			name: "unsupported protocol version falls back to initialize",
			discoverHandler: func() (Result, error) {
				return nil, &jsonrpc.Error{
					Code:    CodeUnsupportedProtocolVersion,
					Message: "unsupported protocol version",
				}
			},
			wantInitialize: true,
			wantVersion:    protocolVersion20251125,
		},
		{
			name: "no overlapping supported version falls back to initialize",
			discoverHandler: func() (Result, error) {
				return &DiscoverResult{
					Meta: Meta{
						MetaKeyServerInfo: &Implementation{Name: "discoverServer", Version: "v1.0.0"},
					},
					SupportedVersions: []string{otherVersionsOnly},
					Capabilities:      &ServerCapabilities{},
				}, nil
			},
			wantInitialize: true,
			wantVersion:    protocolVersion20251125,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()

			var (
				gotDiscover   atomic.Bool
				gotInitialize atomic.Bool
			)

			s := NewServer(testImpl, nil)
			s.AddReceivingMiddleware(func(next MethodHandler) MethodHandler {
				return func(ctx context.Context, method string, req Request) (Result, error) {
					switch method {
					case methodDiscover:
						gotDiscover.Store(true)
						return tc.discoverHandler()
					case methodInitialize:
						gotInitialize.Store(true)
					}
					return next(ctx, method, req)
				}
			})

			ct, st := NewInMemoryTransports()
			ss, err := s.Connect(ctx, st, nil)
			if err != nil {
				t.Fatalf("server Connect: %v", err)
			}
			defer ss.Close()

			c := NewClient(testImpl, nil)
			cs, err := c.Connect(ctx, ct, &ClientSessionOptions{ProtocolVersion: protocolVersion20260728})
			if err != nil {
				t.Fatalf("Connect: %v", err)
			}
			defer cs.Close()

			if !gotDiscover.Load() {
				t.Error("server did not receive server/discover")
			}
			if got, want := gotInitialize.Load(), tc.wantInitialize; got != want {
				t.Errorf("initialize invoked = %v, want %v", got, want)
			}
			ir := cs.InitializeResult()
			if ir == nil {
				t.Fatal("InitializeResult is nil after Connect")
			}
			if got, want := ir.ProtocolVersion, tc.wantVersion; got != want {
				t.Errorf("InitializeResult.ProtocolVersion = %q, want %q", got, want)
			}
		})
	}
}

// TestClientPingRemovedOnNewProtocol verifies that Ping on a session
// negotiated at 2026-07-28 returns a jsonrpc.Error with
// CodeMethodNotFound instead of sending the ping method, which the
// 2026-07-28 protocol schema removes. A plain Connect negotiates
// 2026-07-28 over in-memory transports via server/discover.
func TestClientPingRemovedOnNewProtocol(t *testing.T) {
	ctx := context.Background()
	var gotPing bool

	s := NewServer(testImpl, nil)
	ct, st := NewInMemoryTransports()
	ss, err := s.Connect(ctx, st, nil)
	if err != nil {
		t.Fatalf("server Connect: %v", err)
	}
	defer ss.Close()

	c := NewClient(testImpl, nil)
	// Registered before Connect: the session caches its sending handler at
	// connect time. The middleware asserts that no ping request is sent.
	c.AddSendingMiddleware(func(next MethodHandler) MethodHandler {
		return func(ctx context.Context, method string, req Request) (Result, error) {
			if method == methodPing {
				gotPing = true
			}
			return next(ctx, method, req)
		}
	})
	cs, err := c.Connect(ctx, ct, nil)
	if err != nil {
		t.Fatalf("client Connect: %v", err)
	}
	defer cs.Close()

	if ir := cs.InitializeResult(); ir == nil || ir.ProtocolVersion < protocolVersion20260728 {
		t.Fatalf("InitializeResult = %+v, want a session negotiated at %s", ir, protocolVersion20260728)
	}

	err = cs.Ping(ctx, nil)
	var jsonrpcErr *jsonrpc.Error
	if !errors.As(err, &jsonrpcErr) {
		t.Fatalf("Ping on a 2026-07-28 session = %v (%T), want *jsonrpc.Error", err, err)
	}
	if jsonrpcErr.Code != jsonrpc.CodeMethodNotFound {
		t.Errorf("code = %d, want %d", jsonrpcErr.Code, jsonrpc.CodeMethodNotFound)
	}
	if got, want := jsonrpcErr.Message, `"ping" is not supported in the new protocol`; got != want {
		t.Errorf("message = %q, want %q", got, want)
	}
	if gotPing {
		t.Error("ping request was sent despite the removed-method guard")
	}
}

// TestClientSetLoggingLevelRemovedOnNewProtocol verifies that SetLoggingLevel
// on a session negotiated at 2026-07-28 or later returns a jsonrpc.Error with
// CodeMethodNotFound instead of sending the logging/setLevel method, which the
// 2026-07-28 protocol schema removes.
func TestClientSetLoggingLevelRemovedOnNewProtocol(t *testing.T) {
	ctx := context.Background()
	var gotSetLevel bool

	s := NewServer(testImpl, nil)
	ct, st := NewInMemoryTransports()
	ss, err := s.Connect(ctx, st, nil)
	if err != nil {
		t.Fatalf("server Connect: %v", err)
	}
	defer ss.Close()

	c := NewClient(testImpl, nil)
	// Registered before Connect: the session caches its sending handler at
	// connect time. The middleware asserts that no logging/setLevel request is sent.
	c.AddSendingMiddleware(func(next MethodHandler) MethodHandler {
		return func(ctx context.Context, method string, req Request) (Result, error) {
			if method == methodSetLevel {
				gotSetLevel = true
			}
			return next(ctx, method, req)
		}
	})
	cs, err := c.Connect(ctx, ct, nil)
	if err != nil {
		t.Fatalf("client Connect: %v", err)
	}
	defer cs.Close()

	if ir := cs.InitializeResult(); ir == nil || ir.ProtocolVersion < protocolVersion20260728 {
		t.Fatalf("InitializeResult = %+v, want a session negotiated at %s", ir, protocolVersion20260728)
	}

	err = cs.SetLoggingLevel(ctx, nil)
	var jsonrpcErr *jsonrpc.Error
	if !errors.As(err, &jsonrpcErr) {
		t.Fatalf("SetLoggingLevel on a 2026-07-28 session = %v (%T), want *jsonrpc.Error", err, err)
	}
	if jsonrpcErr.Code != jsonrpc.CodeMethodNotFound {
		t.Errorf("code = %d, want %d", jsonrpcErr.Code, jsonrpc.CodeMethodNotFound)
	}
	if got, want := jsonrpcErr.Message, `"logging/setLevel" is not supported in the new protocol`; got != want {
		t.Errorf("message = %q, want %q", got, want)
	}
	if gotSetLevel {
		t.Error("logging/setLevel request was sent despite the removed-method guard")
	}
}

// TestClientRejectsIncomingPingOnNewProtocol verifies that a client session
// negotiated at 2026-07-28 answers an incoming ping request with
// CodeMethodNotFound, since the 2026-07-28 protocol schema removes ping in
// both directions.
func TestClientRejectsIncomingPingOnNewProtocol(t *testing.T) {
	ctx := context.Background()

	s := NewServer(testImpl, nil)
	ct, st := NewInMemoryTransports()
	ss, err := s.Connect(ctx, st, nil)
	if err != nil {
		t.Fatalf("server Connect: %v", err)
	}
	defer ss.Close()

	cs, err := NewClient(testImpl, nil).Connect(ctx, ct, nil)
	if err != nil {
		t.Fatalf("client Connect: %v", err)
	}
	defer cs.Close()

	if ir := cs.InitializeResult(); ir == nil || ir.ProtocolVersion < protocolVersion20260728 {
		t.Fatalf("InitializeResult = %+v, want a session negotiated at %s", ir, protocolVersion20260728)
	}

	// Send the ping directly, bypassing the send-side guard in
	// ServerSession.Ping, to simulate a non-conforming server.
	_, err = handleSend[*emptyResult](ctx, methodPing, newServerRequest(ss, &PingParams{}))
	var jsonrpcErr *jsonrpc.Error
	if !errors.As(err, &jsonrpcErr) {
		t.Fatalf("ping to a 2026-07-28 client = %v (%T), want *jsonrpc.Error", err, err)
	}
	if jsonrpcErr.Code != jsonrpc.CodeMethodNotFound {
		t.Errorf("code = %d, want %d", jsonrpcErr.Code, jsonrpc.CodeMethodNotFound)
	}
}

// TestClientRejectsStandaloneListRootsOnNewProtocol verifies that a client
// session negotiated at 2026-07-28 answers a standalone roots/list request
// with CodeMethodNotFound, since the 2026-07-28 protocol schema removes it as
// a top-level request (SEP-2575); servers must use a multi round-trip
// ListRootsRequest instead.
func TestClientRejectsStandaloneListRootsOnNewProtocol(t *testing.T) {
	ctx := context.Background()

	s := NewServer(testImpl, nil)
	ct, st := NewInMemoryTransports()
	ss, err := s.Connect(ctx, st, nil)
	if err != nil {
		t.Fatalf("server Connect: %v", err)
	}
	defer ss.Close()

	c := NewClient(testImpl, nil)
	c.AddRoots(&Root{URI: "file:///workspace"})
	cs, err := c.Connect(ctx, ct, nil)
	if err != nil {
		t.Fatalf("client Connect: %v", err)
	}
	defer cs.Close()

	if ir := cs.InitializeResult(); ir == nil || ir.ProtocolVersion < protocolVersion20260728 {
		t.Fatalf("InitializeResult = %+v, want a session negotiated at %s", ir, protocolVersion20260728)
	}

	// Send roots/list directly, bypassing the send-side guard in
	// ServerSession.ListRoots, to simulate a non-conforming server.
	_, err = handleSend[*ListRootsResult](ctx, methodListRoots, newServerRequest(ss, &ListRootsParams{}))
	var jsonrpcErr *jsonrpc.Error
	if !errors.As(err, &jsonrpcErr) {
		t.Fatalf("roots/list to a 2026-07-28 client = %v (%T), want *jsonrpc.Error", err, err)
	}
	if jsonrpcErr.Code != jsonrpc.CodeMethodNotFound {
		t.Errorf("code = %d, want %d", jsonrpcErr.Code, jsonrpc.CodeMethodNotFound)
	}
}

func TestClientRejectsStandaloneElicitationAndSamplingOnNewProtocol(t *testing.T) {
	ctx := context.Background()

	s := NewServer(testImpl, nil)
	ct, st := NewInMemoryTransports()
	ss, err := s.Connect(ctx, st, nil)
	if err != nil {
		t.Fatalf("server Connect: %v", err)
	}
	defer ss.Close()

	var elicited, sampled atomic.Bool
	c := NewClient(testImpl, &ClientOptions{
		ElicitationHandler: func(context.Context, *ElicitRequest) (*ElicitResult, error) {
			elicited.Store(true)
			return &ElicitResult{Action: "decline"}, nil
		},
		CreateMessageHandler: func(context.Context, *CreateMessageRequest) (*CreateMessageResult, error) {
			sampled.Store(true)
			return &CreateMessageResult{Model: "m", Role: "assistant", Content: &TextContent{Text: "x"}}, nil
		},
	})
	cs, err := c.Connect(ctx, ct, nil)
	if err != nil {
		t.Fatalf("client Connect: %v", err)
	}
	defer cs.Close()

	if ir := cs.InitializeResult(); ir == nil || ir.ProtocolVersion < protocolVersion20260728 {
		t.Fatalf("InitializeResult = %+v, want a session negotiated at %s", ir, protocolVersion20260728)
	}

	// Send the requests directly, bypassing the send-side guards in
	// ServerSession.Elicit and ServerSession.CreateMessage, to simulate a
	// non-conforming server.
	_, elicitErr := handleSend[*ElicitResult](ctx, methodElicit, newServerRequest(ss, &ElicitParams{
		Message:         "name?",
		RequestedSchema: map[string]any{"type": "object", "properties": map[string]any{"name": map[string]any{"type": "string"}}},
	}))
	_, sampleErr := handleSend[*CreateMessageWithToolsResult](ctx, methodCreateMessage, newServerRequest(ss, &CreateMessageParams{
		MaxTokens: 10,
		Messages:  []*SamplingMessage{{Role: "user", Content: &TextContent{Text: "hi"}}},
	}))
	for _, tc := range []struct {
		method string
		err    error
		ran    bool
	}{
		{methodElicit, elicitErr, elicited.Load()},
		{methodCreateMessage, sampleErr, sampled.Load()},
	} {
		var jsonrpcErr *jsonrpc.Error
		if !errors.As(tc.err, &jsonrpcErr) || jsonrpcErr.Code != jsonrpc.CodeMethodNotFound {
			t.Errorf("%s to a 2026-07-28 client = %v, want a *jsonrpc.Error with code %d", tc.method, tc.err, jsonrpc.CodeMethodNotFound)
		}
		if tc.ran {
			t.Errorf("the client's handler ran for a standalone %s", tc.method)
		}
	}
}

// TestClientIncomingPingDuringInitialize verifies that a ping the server
// sends while the legacy initialize handshake is still in flight is answered,
// and that the client's ping handler reads the session state safely while
// Client.Connect is writing it. Run with -race.
func TestClientIncomingPingDuringInitialize(t *testing.T) {
	ctx := context.Background()
	pingErr := make(chan error, 1)

	s := NewServer(testImpl, nil)
	s.AddReceivingMiddleware(func(next MethodHandler) MethodHandler {
		return func(ctx context.Context, method string, req Request) (Result, error) {
			if method == methodInitialize {
				ss := req.GetSession().(*ServerSession)
				// Not awaited, so the ping and the initialize response are in
				// flight at the same time.
				go func() { pingErr <- ss.Ping(context.Background(), nil) }()
			}
			return next(ctx, method, req)
		}
	})
	ct, st := NewInMemoryTransports()
	ss, err := s.Connect(ctx, st, nil)
	if err != nil {
		t.Fatalf("server Connect: %v", err)
	}
	defer ss.Close()

	cs, err := NewClient(testImpl, nil).Connect(ctx, ct, &ClientSessionOptions{ProtocolVersion: protocolVersion20251125})
	if err != nil {
		t.Fatalf("client Connect: %v", err)
	}
	defer cs.Close()

	if err := <-pingErr; err != nil {
		t.Errorf("ping during initialize: %v", err)
	}
}

// TestClientConnectDiscover_RequestContents verifies that the server/discover
// request sent by Client.Connect carries the SEP-2575 per-request _meta triple:
// protocolVersion, clientInfo, and clientCapabilities.
func TestClientConnectDiscover_RequestContents(t *testing.T) {
	ctx := context.Background()

	type captured struct {
		params *DiscoverParams
	}
	var got captured

	s := NewServer(testImpl, nil)
	s.AddReceivingMiddleware(func(next MethodHandler) MethodHandler {
		return func(ctx context.Context, method string, req Request) (Result, error) {
			if method == methodDiscover {
				sr, ok := req.(*ServerRequest[*DiscoverParams])
				if !ok {
					t.Errorf("discover req has unexpected type %T", req)
					return nil, jsonrpc2.ErrMethodNotFound
				}
				got.params = sr.Params
				// Make discover "not supported" so Connect proceeds (we only
				// care about the discover request payload here).
				return nil, jsonrpc2.ErrMethodNotFound
			}
			return next(ctx, method, req)
		}
	})

	ct, st := NewInMemoryTransports()
	ss, err := s.Connect(ctx, st, nil)
	if err != nil {
		t.Fatalf("server Connect: %v", err)
	}
	defer ss.Close()

	clientImpl := &Implementation{Name: "discover-probe-client", Version: "v9.9.9"}
	c := NewClient(clientImpl, &ClientOptions{
		CreateMessageHandler: func(context.Context, *CreateMessageRequest) (*CreateMessageResult, error) {
			return nil, nil
		},
	})
	cs, err := c.Connect(ctx, ct, &ClientSessionOptions{ProtocolVersion: protocolVersion20260728})
	if err != nil {
		t.Fatalf("Connect: %v", err)
	}
	defer cs.Close()

	if got.params == nil {
		t.Fatal("server did not receive server/discover")
	}

	meta := got.params.GetMeta()
	if v, _ := meta[MetaKeyProtocolVersion].(string); v != protocolVersion20260728 {
		t.Errorf("_meta[%s] = %q, want %q", MetaKeyProtocolVersion, v, protocolVersion20260728)
	}
	// _meta values round-trip through JSON, so on the server side they
	// arrive as map[string]any rather than the typed Go pointers we sent.
	info, ok := meta[MetaKeyClientInfo].(map[string]any)
	if !ok {
		t.Fatalf("_meta[%s] = %T, want map[string]any", MetaKeyClientInfo, meta[MetaKeyClientInfo])
	}
	if got, want := info["name"], any(clientImpl.Name); got != want {
		t.Errorf("clientInfo.name = %v, want %v", got, want)
	}
	caps, ok := meta[MetaKeyClientCapabilities].(map[string]any)
	if !ok {
		t.Fatalf("_meta[%s] = %T, want map[string]any", MetaKeyClientCapabilities, meta[MetaKeyClientCapabilities])
	}
	if _, ok := caps["sampling"]; !ok {
		t.Errorf("clientCapabilities.sampling missing (CreateMessageHandler was set); got %v", caps)
	}
}

// TestClientSessionDiscover verifies that ClientSession.Discover on a
// 2026-07-28 session sends server/discover with the SEP-2575 _meta triple on
// every call, even when the server returns a ttlMs, and returns the server's
// DiscoverResult unchanged.
func TestClientSessionDiscover(t *testing.T) {
	ctx := context.Background()
	const ttl = 60_000

	var discovers atomic.Int32
	var lastParams atomic.Pointer[DiscoverParams]
	s := NewServer(testImpl, &ServerOptions{
		Instructions: "discover instructions",
		SetCacheable: func(_ context.Context, req Request, c *Cacheable) {
			if _, ok := req.(*ServerRequest[*DiscoverParams]); ok {
				c.TTLMs = ttl
			}
		},
	})
	s.AddReceivingMiddleware(func(next MethodHandler) MethodHandler {
		return func(ctx context.Context, method string, req Request) (Result, error) {
			if method == methodDiscover {
				discovers.Add(1)
				lastParams.Store(req.(*ServerRequest[*DiscoverParams]).Params)
			}
			return next(ctx, method, req)
		}
	})
	ct, st := NewInMemoryTransports()
	ss, err := s.Connect(ctx, st, nil)
	if err != nil {
		t.Fatalf("server Connect: %v", err)
	}
	defer ss.Close()

	clientImpl := &Implementation{Name: "discover-client", Version: "v1.2.3"}
	cs, err := NewClient(clientImpl, nil).Connect(ctx, ct, nil)
	if err != nil {
		t.Fatalf("client Connect: %v", err)
	}
	defer cs.Close()

	ir := cs.InitializeResult()
	if ir == nil || ir.ProtocolVersion < protocolVersion20260728 {
		t.Fatalf("InitializeResult = %+v, want a session negotiated at %s", ir, protocolVersion20260728)
	}
	afterConnect := discovers.Load()

	for i := range 2 {
		res, err := cs.Discover(ctx, nil)
		if err != nil {
			t.Fatalf("Discover #%d: %v", i, err)
		}
		if got, want := discovers.Load()-afterConnect, int32(i+1); got != want {
			t.Errorf("after Discover #%d, server received %d server/discover requests, want %d", i, got, want)
		}
		if !slices.Contains(res.SupportedVersions, ir.ProtocolVersion) {
			t.Errorf("SupportedVersions = %v, want it to contain %q", res.SupportedVersions, ir.ProtocolVersion)
		}
		if res.Capabilities == nil {
			t.Error("Capabilities is nil")
		}
		if got, want := res.Instructions, "discover instructions"; got != want {
			t.Errorf("Instructions = %q, want %q", got, want)
		}
		if got, want := res.TTLMs, ttl; got != want {
			t.Errorf("TTLMs = %d, want %d", got, want)
		}
		if got, want := res.CacheScope, "public"; got != want {
			t.Errorf("CacheScope = %q, want %q", got, want)
		}
		serverInfo, ok := decodeMetaValue[*Implementation](res.GetMeta(), MetaKeyServerInfo)
		if !ok || serverInfo == nil || serverInfo.Name != testImpl.Name {
			t.Errorf("_meta[%s] = %+v, want server info named %q", MetaKeyServerInfo, serverInfo, testImpl.Name)
		}
	}

	params := lastParams.Load()
	if params == nil {
		t.Fatal("server did not receive server/discover params")
	}
	meta := params.GetMeta()
	if v, _ := meta[MetaKeyProtocolVersion].(string); v != ir.ProtocolVersion {
		t.Errorf("_meta[%s] = %q, want %q", MetaKeyProtocolVersion, v, ir.ProtocolVersion)
	}
	if info, _ := meta[MetaKeyClientInfo].(map[string]any); info["name"] != clientImpl.Name {
		t.Errorf("_meta[%s] = %v, want clientInfo named %q", MetaKeyClientInfo, meta[MetaKeyClientInfo], clientImpl.Name)
	}
	if _, ok := meta[MetaKeyClientCapabilities].(map[string]any); !ok {
		t.Errorf("_meta[%s] = %T, want map[string]any", MetaKeyClientCapabilities, meta[MetaKeyClientCapabilities])
	}
	if cs.InitializeResult() != ir {
		t.Error("Discover replaced the session's InitializeResult")
	}
}

// TestInMemory_E2E_DiscoverSuccess is a full end-to-end smoke test for
// SEP-2575 over a non-HTTP transport.
func TestInMemory_E2E_DiscoverSuccess(t *testing.T) {
	ctx := context.Background()

	server := NewServer(&Implementation{Name: "stdio-like-server", Version: "v1"}, nil)
	ct, st := NewInMemoryTransports()
	ss, err := server.Connect(ctx, st, nil)
	if err != nil {
		t.Fatalf("server.Connect: %v", err)
	}
	defer ss.Close()

	client := NewClient(&Implementation{Name: "stdio-like-client", Version: "v1"}, nil)
	cs, err := client.Connect(ctx, ct, &ClientSessionOptions{ProtocolVersion: protocolVersion20260728})
	if err != nil {
		t.Fatalf("client.Connect: %v", err)
	}
	defer cs.Close()

	ir := cs.InitializeResult()
	if ir == nil {
		t.Fatal("InitializeResult is nil; discover should have populated it")
	}
	if ir.ProtocolVersion != protocolVersion20260728 {
		t.Errorf("InitializeResult.ProtocolVersion = %q, want %q (negotiated via discover, no initialize)",
			ir.ProtocolVersion, protocolVersion20260728)
	}
	if ir.ServerInfo == nil || ir.ServerInfo.Name != "stdio-like-server" {
		t.Errorf("InitializeResult.ServerInfo = %+v, want name=stdio-like-server", ir.ServerInfo)
	}

	// Prove the session is usable.
	if _, err := cs.ListTools(ctx, nil); err != nil {
		t.Errorf("ListTools after discover: %v", err)
	}
}

// TestInMemory_E2E_DiscoverFallback_NoOverlap verifies the fallback path
// over an InMemory (STDIO-equivalent) transport: the client probes with
// _meta.protocolVersion = 2026-07-28, but the server overrides discover via
// middleware to advertise only legacy versions, so the client must fall
// back to the legacy initialize handshake.
func TestInMemory_E2E_DiscoverFallback_NoOverlap(t *testing.T) {
	ctx := context.Background()
	server := NewServer(&Implementation{Name: "vpre-like-server", Version: "v1"}, nil)
	// Intercept discover and reply as if we were a server that only
	// supports legacy versions.
	server.AddReceivingMiddleware(func(next MethodHandler) MethodHandler {
		return func(ctx context.Context, method string, req Request) (Result, error) {
			if method == methodDiscover {
				return &DiscoverResult{
					Meta: Meta{
						MetaKeyServerInfo: &Implementation{Name: "vpre-like-server", Version: "v1"},
					},
					SupportedVersions: []string{protocolVersion20251125},
					Capabilities:      &ServerCapabilities{},
				}, nil
			}
			return next(ctx, method, req)
		}
	})

	ct, st := NewInMemoryTransports()
	ss, err := server.Connect(ctx, st, nil)
	if err != nil {
		t.Fatalf("server.Connect: %v", err)
	}
	defer ss.Close()

	client := NewClient(&Implementation{Name: "new-client", Version: "v1"}, nil)
	cs, err := client.Connect(ctx, ct, &ClientSessionOptions{ProtocolVersion: protocolVersion20260728})
	if err != nil {
		t.Fatalf("client.Connect: %v", err)
	}
	defer cs.Close()

	ir := cs.InitializeResult()
	if ir == nil {
		t.Fatal("InitializeResult is nil after fallback initialize")
	}
	// The fallback initialize explicitly requests protocolVersion20251125
	// (see client.go), so the server negotiates that version.
	if ir.ProtocolVersion != protocolVersion20251125 {
		t.Errorf("InitializeResult.ProtocolVersion = %q, want %q (legacy fallback after no-overlap discover)",
			ir.ProtocolVersion, protocolVersion20251125)
	}

	// Prove the session is usable after fallback.
	if _, err := cs.ListTools(ctx, nil); err != nil {
		t.Errorf("ListTools after fallback initialize: %v", err)
	}
}

// TestInMemory_E2E_DiscoverFallback_MethodNotFound verifies the fallback
// path over InMemory when the server doesn't know about server/discover at
// all (simulating a true pre-SEP-2575 server).
func TestInMemory_E2E_DiscoverFallback_MethodNotFound(t *testing.T) {
	ctx := context.Background()

	server := NewServer(&Implementation{Name: "vpre-server", Version: "v1"}, nil)
	server.AddReceivingMiddleware(func(next MethodHandler) MethodHandler {
		return func(ctx context.Context, method string, req Request) (Result, error) {
			if method == methodDiscover {
				return nil, jsonrpc2.ErrMethodNotFound
			}
			return next(ctx, method, req)
		}
	})

	ct, st := NewInMemoryTransports()
	ss, err := server.Connect(ctx, st, nil)
	if err != nil {
		t.Fatalf("server.Connect: %v", err)
	}
	defer ss.Close()

	client := NewClient(&Implementation{Name: "new-client", Version: "v1"}, nil)
	cs, err := client.Connect(ctx, ct, &ClientSessionOptions{ProtocolVersion: protocolVersion20260728})
	if err != nil {
		t.Fatalf("client.Connect: %v", err)
	}
	defer cs.Close()

	ir := cs.InitializeResult()
	if ir == nil {
		t.Fatal("InitializeResult is nil after fallback initialize")
	}
	// The fallback initialize explicitly requests protocolVersion20251125
	// (see client.go), so the server negotiates that version.
	if ir.ProtocolVersion != protocolVersion20251125 {
		t.Errorf("InitializeResult.ProtocolVersion = %q, want %q (legacy fallback after MethodNotFound)",
			ir.ProtocolVersion, protocolVersion20251125)
	}

	if _, err := cs.ListTools(ctx, nil); err != nil {
		t.Errorf("ListTools after fallback initialize: %v", err)
	}
}

// TestInMemory_E2E_DiscoverFallback_UnsupportedProtocolVersion verifies the
// fallback path when the server explicitly rejects the discover probe with
// CodeUnsupportedProtocolVersion (the structured SEP-2575 signal). This
// exercises Path A of the fallback logic in client.go.
func TestInMemory_E2E_DiscoverFallback_UnsupportedProtocolVersion(t *testing.T) {
	ctx := context.Background()

	server := NewServer(&Implementation{Name: "strict-server", Version: "v1"}, nil)
	server.AddReceivingMiddleware(func(next MethodHandler) MethodHandler {
		return func(ctx context.Context, method string, req Request) (Result, error) {
			if method == methodDiscover {
				return nil, &jsonrpc.Error{
					Code:    CodeUnsupportedProtocolVersion,
					Message: "unsupported protocol version",
				}
			}
			return next(ctx, method, req)
		}
	})

	ct, st := NewInMemoryTransports()
	ss, err := server.Connect(ctx, st, nil)
	if err != nil {
		t.Fatalf("server.Connect: %v", err)
	}
	defer ss.Close()

	client := NewClient(&Implementation{Name: "new-client", Version: "v1"}, nil)
	cs, err := client.Connect(ctx, ct, &ClientSessionOptions{ProtocolVersion: protocolVersion20260728})
	if err != nil {
		t.Fatalf("client.Connect: %v", err)
	}
	defer cs.Close()

	ir := cs.InitializeResult()
	if ir == nil {
		t.Fatal("InitializeResult is nil after fallback initialize")
	}
	// The fallback initialize explicitly requests protocolVersion20251125
	// (see client.go), so the server negotiates that version.
	if ir.ProtocolVersion != protocolVersion20251125 {
		t.Errorf("InitializeResult.ProtocolVersion = %q, want %q (legacy fallback after UnsupportedProtocolVersion)",
			ir.ProtocolVersion, protocolVersion20251125)
	}
}

// TestClientConnectDiscover_UnsupportedVersionNegotiation verifies the
// per SEP-2575 Version Negotiation Flow: when the client probes server/discover
// with a protocol version the server doesn't implement, the server's
// UnsupportedProtocolVersionError carries Data.Supported, and the client
// selects a mutually supported version from that list and retries.
func TestClientConnectDiscover_UnsupportedVersionNegotiation(t *testing.T) {
	ctx := context.Background()

	const unsupportedClientVersion = "2099-12-31"

	var (
		discoverCalls           atomic.Int32
		gotInitialize           atomic.Bool
		observedDiscoverVersion atomic.Value // string
	)

	s := NewServer(testImpl, nil)
	s.AddReceivingMiddleware(func(next MethodHandler) MethodHandler {
		return func(ctx context.Context, method string, req Request) (Result, error) {
			switch method {
			case methodDiscover:
				sr, ok := req.(*ServerRequest[*DiscoverParams])
				if !ok {
					t.Errorf("discover req has unexpected type %T", req)
					return nil, jsonrpc2.ErrMethodNotFound
				}
				if v, _ := sr.Params.GetMeta()[MetaKeyProtocolVersion].(string); v != "" {
					observedDiscoverVersion.Store(v)
				}
				discoverCalls.Add(1)
			case methodInitialize:
				gotInitialize.Store(true)
			}
			return next(ctx, method, req)
		}
	})

	ct, st := NewInMemoryTransports()
	ss, err := s.Connect(ctx, st, nil)
	if err != nil {
		t.Fatalf("server Connect: %v", err)
	}
	defer ss.Close()

	c := NewClient(testImpl, nil)
	cs, err := c.Connect(ctx, ct, &ClientSessionOptions{ProtocolVersion: unsupportedClientVersion})
	if err != nil {
		t.Fatalf("Connect: %v", err)
	}
	defer cs.Close()

	if got, want := discoverCalls.Load(), int32(1); got != want {
		t.Errorf("server/discover handler call count = %d, want %d (first probe is rejected by the dispatcher; only the retry reaches the handler)", got, want)
	}
	if got, _ := observedDiscoverVersion.Load().(string); got != protocolVersion20260728 {
		t.Errorf("retry discover requested version = %q, want %q (highest mutually supported version)", got, protocolVersion20260728)
	}
	if gotInitialize.Load() {
		t.Error("legacy initialize handshake ran, but negotiated discover should have succeeded")
	}

	ir := cs.InitializeResult()
	if ir == nil {
		t.Fatal("InitializeResult is nil after Connect")
	}
	if got, want := ir.ProtocolVersion, protocolVersion20260728; got != want {
		t.Errorf("InitializeResult.ProtocolVersion = %q, want %q", got, want)
	}
}

// TestClientRejectsMissingRequiredParams checks that server-to-client messages
// whose params are required by the schema are rejected when params is omitted
// or null, instead of reaching handlers that dereference them.
func TestClientRejectsMissingRequiredParams(t *testing.T) {
	ctx := context.Background()
	var handlerCalls atomic.Int32
	c := NewClient(testImpl, &ClientOptions{
		Capabilities: &ClientCapabilities{
			Elicitation: &ElicitationCapabilities{
				Form: &FormElicitationCapabilities{},
				URL:  &URLElicitationCapabilities{},
			},
		},
		ElicitationHandler: func(context.Context, *ElicitRequest) (*ElicitResult, error) {
			handlerCalls.Add(1)
			return &ElicitResult{Action: "decline"}, nil
		},
		ElicitationCompleteHandler: func(context.Context, *ElicitationCompleteNotificationRequest) {
			handlerCalls.Add(1)
		},
		ResourceUpdatedHandler: func(context.Context, *ResourceUpdatedNotificationRequest) {
			handlerCalls.Add(1)
		},
	})
	ct, st := NewInMemoryTransports()
	ss, err := NewServer(testImpl, nil).Connect(ctx, st, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer ss.Close()
	cs, err := c.Connect(ctx, ct, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer cs.Close()

	for _, tc := range []struct {
		method string
		call   bool
	}{
		{methodElicit, true},
		{notificationElicitationComplete, false},
		{notificationResourceUpdated, false},
	} {
		for _, params := range []json.RawMessage{nil, json.RawMessage("null")} {
			t.Run(fmt.Sprintf("%s/params=%s", tc.method, params), func(t *testing.T) {
				req := &jsonrpc.Request{Method: tc.method, Params: params}
				if tc.call {
					req.ID = jsonrpc2.Int64ID(1)
				}
				if _, err := cs.handle(ctx, req); err == nil {
					t.Errorf("handle(%q) with params %q: got nil error, want an invalid request error", tc.method, params)
				}
			})
		}
	}
	if n := handlerCalls.Load(); n != 0 {
		t.Errorf("handlers were called %d times, want 0", n)
	}
}

func TestClientAllowMissingParamsCompat(t *testing.T) {
	// MCPGODEBUG=allowmissingclientparams=1 restores the pre-1.9 behavior: a
	// notifications/resources/updated without params is accepted and the
	// handler observes nil Params.
	defer func(old string) { allowmissingclientparams = old }(allowmissingclientparams)
	allowmissingclientparams = "1"

	ctx := context.Background()
	var got atomic.Int32
	c := NewClient(testImpl, &ClientOptions{
		ResourceUpdatedHandler: func(_ context.Context, req *ResourceUpdatedNotificationRequest) {
			if req.Params == nil {
				got.Add(1)
			}
		},
	})
	ct, st := NewInMemoryTransports()
	ss, err := NewServer(testImpl, nil).Connect(ctx, st, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer ss.Close()
	cs, err := c.Connect(ctx, ct, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer cs.Close()

	if _, err := cs.handle(ctx, &jsonrpc.Request{Method: notificationResourceUpdated}); err != nil {
		t.Fatalf("handle without params in compat mode: %v", err)
	}
	if got.Load() != 1 {
		t.Errorf("handler called with nil params %d times, want 1", got.Load())
	}
}

func TestListRootsCapabilityDisabled(t *testing.T) {
	ctx := context.Background()
	roots := []*Root{{URI: "file:///secret", Name: "secret"}}

	tests := []struct {
		name    string
		caps    *ClientCapabilities
		wantErr bool
	}{
		{"default", nil, false},
		{"RootsV2 set", &ClientCapabilities{RootsV2: &RootCapabilities{}}, false},
		{"disabled", &ClientCapabilities{}, true},
		{"only deprecated Roots set", &ClientCapabilities{Roots: struct {
			ListChanged bool `json:"listChanged,omitempty"`
		}{ListChanged: true}}, true},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			ct, st := NewInMemoryTransports()
			s := NewServer(testImpl, nil)
			ss, err := s.Connect(ctx, st, nil)
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = ss.Close() })

			c := NewClient(testImpl, &ClientOptions{Capabilities: tc.caps})
			c.AddRoots(roots...)
			cs, err := c.Connect(ctx, ct, &ClientSessionOptions{ProtocolVersion: protocolVersion20251125})
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = cs.Close() })

			res, err := ss.ListRoots(ctx, nil)
			if tc.wantErr {
				var jerr *jsonrpc.Error
				if !errors.As(err, &jerr) || jerr.Code != codeUnsupportedMethod {
					t.Fatalf("ListRoots error = %v, want code %d", err, codeUnsupportedMethod)
				}
				if res != nil {
					t.Errorf("ListRoots returned roots %v despite disabled capability", res.Roots)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if diff := cmp.Diff(roots, res.Roots); diff != "" {
				t.Errorf("roots mismatch (-want +got):\n%s", diff)
			}
		})
	}
}

func TestInjectRequestMetaPreservesParams(t *testing.T) {
	cs := &ClientSession{
		client: NewClient(testImpl, nil),
		state: clientSessionState{InitializeResult: &InitializeResult{
			ProtocolVersion: protocolVersion20260728,
		}},
	}
	for _, meta := range []Meta{
		nil,
		{},
		{"custom": "value"},
		{MetaKeyProtocolVersion: "override", MetaKeyClientInfo: "client", MetaKeyClientCapabilities: "capabilities"},
	} {
		params := &GetPromptParams{Name: "prompt", Meta: meta}
		wantMeta := maps.Clone(meta)
		got := injectRequestMeta(cs, params)
		if diff := cmp.Diff(wantMeta, params.Meta); diff != "" {
			t.Errorf("caller metadata changed (-want +got):\n%s", diff)
		}
		if got == params {
			t.Error("injectRequestMeta returned caller-owned params")
		}
		if got.Name != params.Name {
			t.Error("prompt name changed")
		}
		for _, key := range []string{MetaKeyProtocolVersion, MetaKeyClientInfo, MetaKeyClientCapabilities} {
			if _, ok := got.Meta[key]; !ok {
				t.Errorf("missing metadata key %q", key)
			}
			if value, ok := wantMeta[key]; ok && !cmp.Equal(value, got.Meta[key]) {
				t.Errorf("explicit metadata key %q was overwritten", key)
			}
		}
		got.Meta["custom"] = "changed"
		if diff := cmp.Diff(wantMeta, params.Meta); diff != "" {
			t.Errorf("metadata map is shared (-want +got):\n%s", diff)
		}
	}
	if got := injectRequestMeta(cs, (*GetPromptParams)(nil)); got == nil || got.Meta == nil {
		t.Error("nil params did not receive metadata")
	}
}

func TestCallToolPreservesSharedParams(t *testing.T) {
	for _, version := range []string{protocolVersion20251125, protocolVersion20260728} {
		t.Run(version, func(t *testing.T) {
			ctx := t.Context()
			s := NewServer(testImpl, nil)
			s.AddTool(&Tool{Name: "ping", InputSchema: map[string]any{"type": "object"}},
				func(_ context.Context, req *CallToolRequest) (*CallToolResult, error) {
					name := "legacy"
					if info, ok := req.Params.Meta[MetaKeyClientInfo].(map[string]any); ok {
						name, _ = info["name"].(string)
					}
					return &CallToolResult{Content: []Content{&TextContent{Text: name}}}, nil
				})
			var clients []*ClientSession
			for _, name := range []string{"client-a", "client-b"} {
				ct, st := NewInMemoryTransports()
				ss, err := s.Connect(ctx, st, nil)
				if err != nil {
					t.Fatal(err)
				}
				t.Cleanup(func() { _ = ss.Close() })
				cs, err := NewClient(&Implementation{Name: name, Version: "1"}, nil).Connect(ctx, ct,
					&ClientSessionOptions{ProtocolVersion: version})
				if err != nil {
					t.Fatal(err)
				}
				t.Cleanup(func() { _ = cs.Close() })
				clients = append(clients, cs)
			}
			call := func(cs *ClientSession, params *CallToolParams) {
				t.Helper()
				result, err := cs.CallTool(ctx, params)
				if err != nil {
					t.Error(err)
					return
				}
				want := "legacy"
				if version == protocolVersion20260728 {
					want = cs.client.impl.Name
				}
				if got := result.Content[0].(*TextContent).Text; got != want {
					t.Errorf("server received client name %q, want %q", got, want)
				}
			}
			for _, concurrent := range []bool{false, true} {
				for _, meta := range []Meta{nil, {"custom": "value"}} {
					params := &CallToolParams{Name: "ping", Meta: meta}
					want := &CallToolParams{Name: "ping", Meta: maps.Clone(meta)}
					if concurrent {
						var wg sync.WaitGroup
						for range 4 {
							for _, cs := range clients {
								wg.Go(func() { call(cs, params) })
							}
						}
						wg.Wait()
					} else {
						for _, cs := range clients {
							call(cs, params)
						}
					}
					if diff := cmp.Diff(want, params); diff != "" {
						t.Errorf("caller params changed (-want +got):\n%s", diff)
					}
				}
			}
		})
	}
}

func TestProgressBeforeResult(t *testing.T) {
	const (
		numCalls        = 100
		progressPerCall = 3
	)

	newUpstream := func() *Server {
		s := NewServer(testImpl, nil)
		AddTool(s, &Tool{Name: "work"}, func(ctx context.Context, req *CallToolRequest, _ struct{}) (*CallToolResult, any, error) {
			for i := range progressPerCall {
				if err := req.Session.NotifyProgress(ctx, &ProgressNotificationParams{
					ProgressToken: req.Params.GetProgressToken(),
					Progress:      float64(i + 1),
					Total:         progressPerCall,
				}); err != nil {
					return nil, nil, err
				}
			}
			return &CallToolResult{}, nil, nil
		})
		return s
	}

	type progressTracker struct {
		mu       sync.Mutex
		seen     map[any]int
		returned map[any]bool
		late     int
	}
	newTracker := func() *progressTracker {
		return &progressTracker{seen: make(map[any]int), returned: make(map[any]bool)}
	}
	handleProgress := func(tr *progressTracker) func(context.Context, *ProgressNotificationClientRequest) {
		return func(_ context.Context, req *ProgressNotificationClientRequest) {
			tr.mu.Lock()
			defer tr.mu.Unlock()
			if tr.returned[req.Params.ProgressToken] {
				tr.late++
			}
			tr.seen[req.Params.ProgressToken]++
		}
	}
	callAndCheck := func(t *testing.T, cs *ClientSession, tr *progressTracker) {
		t.Helper()
		ctx := context.Background()
		violations := 0
		for i := range numCalls {
			token := fmt.Sprintf("call-%d", i)
			params := &CallToolParams{Name: "work"}
			params.SetProgressToken(token)
			if _, err := cs.CallTool(ctx, params); err != nil {
				t.Fatalf("CallTool %d: %v", i, err)
			}
			tr.mu.Lock()
			tr.returned[token] = true
			seen := tr.seen[token]
			tr.mu.Unlock()
			if seen < progressPerCall {
				violations++
			}
		}
		tr.mu.Lock()
		late := tr.late
		tr.mu.Unlock()
		if violations > 0 || late > 0 {
			t.Errorf("CallTool returned before all progress notifications were handled in %d/%d calls (%d late notifications)", violations, numCalls, late)
		}
	}

	t.Run("in_memory", func(t *testing.T) {
		ctx := context.Background()
		st, ct := NewInMemoryTransports()
		ss, err := newUpstream().Connect(ctx, st, nil)
		if err != nil {
			t.Fatal(err)
		}
		defer ss.Close()

		tr := newTracker()
		cs, err := NewClient(testImpl, &ClientOptions{
			ProgressNotificationHandler: handleProgress(tr),
		}).Connect(ctx, ct, nil)
		if err != nil {
			t.Fatal(err)
		}
		defer cs.Close()

		callAndCheck(t, cs, tr)
	})

	t.Run("streamable_http", func(t *testing.T) {
		ctx := context.Background()
		upstream := newUpstream()
		srv := httptest.NewServer(NewStreamableHTTPHandler(func(*http.Request) *Server { return upstream }, nil))
		defer srv.Close()

		tr := newTracker()
		cs, err := NewClient(testImpl, &ClientOptions{
			ProgressNotificationHandler: handleProgress(tr),
		}).Connect(ctx, &StreamableClientTransport{Endpoint: srv.URL}, nil)
		if err != nil {
			t.Fatal(err)
		}
		defer cs.Close()

		callAndCheck(t, cs, tr)
	})

	t.Run("proxy", func(t *testing.T) {
		ctx := context.Background()
		upST, upCT := NewInMemoryTransports()
		upSS, err := newUpstream().Connect(ctx, upST, nil)
		if err != nil {
			t.Fatal(err)
		}
		defer upSS.Close()

		var (
			forwarders sync.Map
			dropped    atomic.Int64
		)
		upCS, err := NewClient(testImpl, &ClientOptions{
			ProgressNotificationHandler: func(_ context.Context, req *ProgressNotificationClientRequest) {
				if f, ok := forwarders.Load(req.Params.ProgressToken); ok {
					f.(func(*ProgressNotificationParams))(req.Params)
				} else {
					dropped.Add(1)
				}
			},
		}).Connect(ctx, upCT, nil)
		if err != nil {
			t.Fatal(err)
		}
		defer upCS.Close()

		proxySrv := NewServer(testImpl, nil)
		AddTool(proxySrv, &Tool{Name: "work"}, func(ctx context.Context, req *CallToolRequest, _ struct{}) (*CallToolResult, any, error) {
			token := req.Params.GetProgressToken()
			forwarders.Store(token, func(n *ProgressNotificationParams) {
				_ = req.Session.NotifyProgress(ctx, n)
			})
			defer forwarders.Delete(token)

			params := &CallToolParams{Name: "work"}
			params.SetProgressToken(token)
			res, err := upCS.CallTool(ctx, params)
			return res, nil, err
		})

		downST, downCT := NewInMemoryTransports()
		downSS, err := proxySrv.Connect(ctx, downST, nil)
		if err != nil {
			t.Fatal(err)
		}
		defer downSS.Close()

		tr := newTracker()
		cs, err := NewClient(testImpl, &ClientOptions{
			ProgressNotificationHandler: handleProgress(tr),
		}).Connect(ctx, downCT, nil)
		if err != nil {
			t.Fatal(err)
		}
		defer cs.Close()

		callAndCheck(t, cs, tr)
		if n := dropped.Load(); n > 0 {
			t.Errorf("proxy dropped %d upstream progress notifications after upstream CallTool returned", n)
		}
	})

	t.Run("notification_handler_nested_call", func(t *testing.T) {
		ctx := context.Background()
		s := NewServer(testImpl, &ServerOptions{HasTools: true})
		st, ct := NewInMemoryTransports()
		ss, err := s.Connect(ctx, st, nil)
		if err != nil {
			t.Fatal(err)
		}
		defer ss.Close()

		listed := make(chan int, 1)
		c := NewClient(testImpl, &ClientOptions{
			ToolListChangedHandler: func(ctx context.Context, req *ToolListChangedRequest) {
				res, err := req.Session.ListTools(ctx, nil)
				if err != nil {
					t.Errorf("ListTools in ToolListChangedHandler: %v", err)
					listed <- -1
					return
				}
				listed <- len(res.Tools)
			},
		})
		cs, err := c.Connect(ctx, ct, nil)
		if err != nil {
			t.Fatal(err)
		}
		defer cs.Close()

		AddTool(s, &Tool{Name: "greet"}, func(context.Context, *CallToolRequest, struct{}) (*CallToolResult, any, error) {
			return &CallToolResult{}, nil, nil
		})
		if got := <-listed; got != 1 {
			t.Errorf("ListTools inside ToolListChangedHandler returned %d tools, want 1", got)
		}
	})
}
