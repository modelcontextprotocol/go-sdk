// Copyright 2025 The Go MCP SDK Authors. All rights reserved.
// Use of this source code is governed by an MIT-style
// license that can be found in the LICENSE file.

package mcp

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/modelcontextprotocol/go-sdk/jsonrpc"
)

// postedResponse is the subset of a JSON-RPC response these tests inspect.
type postedResponse struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id"`
	Result  json.RawMessage `json:"result"`
	Error   *jsonrpc.Error  `json:"error"`
}

// postStreamableJSON POSTs body to a Streamable HTTP endpoint and returns the
// response with its body read.
func postStreamableJSON(t *testing.T, url, sessionID, body string) (*http.Response, []byte) {
	t.Helper()
	req, err := http.NewRequest(http.MethodPost, url, strings.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json, text/event-stream")
	req.Header.Set(protocolVersionHeader, protocolVersion20251125)
	if sessionID != "" {
		req.Header.Set(sessionIDHeader, sessionID)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatal(err)
	}
	return resp, raw
}

func decodePostedResponse(t *testing.T, raw []byte) postedResponse {
	t.Helper()
	var rpc postedResponse
	if err := json.Unmarshal(raw, &rpc); err != nil {
		t.Fatalf("unmarshal response %q: %v", raw, err)
	}
	return rpc
}

// TestStreamableRejectedRequestID verifies that a single request whose ID the
// decoder rejects is answered with an HTTP 400 JSON-RPC Invalid Request
// envelope instead of a plain-text body, that it is not dispatched, and that
// the connection remains usable afterwards (go-sdk#1391).
func TestStreamableRejectedRequestID(t *testing.T) {
	for _, mode := range []struct {
		name string
		opts *StreamableHTTPOptions
	}{
		{"stateful", &StreamableHTTPOptions{JSONResponse: true}},
		{"stateless", &StreamableHTTPOptions{Stateless: true, JSONResponse: true}},
	} {
		t.Run(mode.name, func(t *testing.T) {
			var calls atomic.Int64
			server := NewServer(testImpl, nil)
			AddTool(server, &Tool{Name: "probe"}, func(context.Context, *CallToolRequest, struct{}) (*CallToolResult, any, error) {
				calls.Add(1)
				return &CallToolResult{}, nil, nil
			})
			handler := NewStreamableHTTPHandler(func(*http.Request) *Server { return server }, mode.opts)
			httpServer := httptest.NewServer(mustNotPanic(t, handler))
			defer httpServer.Close()

			var sessionID string
			if !mode.opts.Stateless {
				initReq := `{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"` + protocolVersion20251125 + `","capabilities":{},"clientInfo":{"name":"test","version":"1.0"}}}`
				resp, raw := postStreamableJSON(t, httpServer.URL, "", initReq)
				if resp.StatusCode != http.StatusOK {
					t.Fatalf("initialize: status = %d, want 200; body = %s", resp.StatusCode, raw)
				}
				if rpc := decodePostedResponse(t, raw); rpc.Error != nil {
					t.Fatalf("initialize: unexpected error %v", rpc.Error)
				}
				sessionID = resp.Header.Get(sessionIDHeader)
				if sessionID == "" {
					t.Fatalf("initialize response missing %s header", sessionIDHeader)
				}
				resp, raw = postStreamableJSON(t, httpServer.URL, sessionID,
					`{"jsonrpc":"2.0","method":"notifications/initialized"}`)
				if resp.StatusCode != http.StatusAccepted && resp.StatusCode != http.StatusOK {
					t.Fatalf("initialized notification: status = %d, want 202 or 200; body = %s", resp.StatusCode, raw)
				}
			}

			for _, test := range []struct {
				name string
				id   string
			}{
				{"bool", `true`},
				{"object", `{}`},
				{"array", `[1]`},
			} {
				t.Run(test.name, func(t *testing.T) {
					body := `{"jsonrpc":"2.0","id":` + test.id + `,"method":"tools/call","params":{"name":"probe","arguments":{}}}`
					resp, raw := postStreamableJSON(t, httpServer.URL, sessionID, body)
					if resp.StatusCode != http.StatusBadRequest {
						t.Fatalf("status = %d, want 400; body = %s", resp.StatusCode, raw)
					}
					if got := resp.Header.Get("Content-Type"); got != "application/json" {
						t.Errorf("Content-Type = %q, want application/json", got)
					}
					rpc := decodePostedResponse(t, raw)
					if rpc.JSONRPC != "2.0" {
						t.Errorf("jsonrpc = %q, want \"2.0\"", rpc.JSONRPC)
					}
					if len(rpc.ID) != 0 {
						t.Errorf("response id = %s, want omitted", rpc.ID)
					}
					if len(rpc.Result) != 0 {
						t.Errorf("response result = %s, want none", rpc.Result)
					}
					if rpc.Error == nil {
						t.Fatalf("response has no error: %s", raw)
					}
					if rpc.Error.Code != jsonrpc.CodeInvalidRequest {
						t.Errorf("error code = %d, want %d", rpc.Error.Code, jsonrpc.CodeInvalidRequest)
					}
					if !strings.Contains(rpc.Error.Message, "invalid ID") {
						t.Errorf("error message = %q, want a description of the rejected ID", rpc.Error.Message)
					}
				})
			}

			if got := calls.Load(); got != 0 {
				t.Errorf("tool handler called %d times for rejected requests, want 0", got)
			}

			// Rejected frames must not end or reset the session.
			resp, raw := postStreamableJSON(t, httpServer.URL, sessionID, `{"jsonrpc":"2.0","id":2,"method":"ping"}`)
			if resp.StatusCode != http.StatusOK {
				t.Fatalf("ping after rejected frames: status = %d, want 200; body = %s", resp.StatusCode, raw)
			}
			rpc := decodePostedResponse(t, raw)
			if rpc.Error != nil {
				t.Fatalf("ping after rejected frames: error = %v", rpc.Error)
			}
			if string(rpc.ID) != "2" {
				t.Errorf("ping response id = %s, want 2", rpc.ID)
			}
		})
	}
}
