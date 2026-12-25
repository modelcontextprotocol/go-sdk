// Copyright 2025 The Go MCP SDK Authors. All rights reserved.
// Use of this source code is governed by an MIT-style
// license that can be found in the LICENSE file.

package main

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// serve runs a server with a single tool that has the given handler. It returns
// the server's URL.
func serve(t *testing.T, tool string, h mcp.ToolHandlerFor[struct{}, any]) string {
	server := mcp.NewServer(&mcp.Implementation{Name: tool}, nil)
	mcp.AddTool(server, &mcp.Tool{Name: tool}, h)
	httpServer := httptest.NewServer(mcp.NewStreamableHTTPHandler(func(*http.Request) *mcp.Server { return server }, nil))
	t.Cleanup(httpServer.Close)
	return httpServer.URL
}

func connect(t *testing.T, url string, httpClient *http.Client) *mcp.ClientSession {
	client := mcp.NewClient(&mcp.Implementation{Name: "client"}, nil)
	cs, err := client.Connect(t.Context(), &mcp.StreamableClientTransport{Endpoint: url, HTTPClient: httpClient}, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { cs.Close() })
	return cs
}

type traceTransport struct{}

func (traceTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	req = req.Clone(req.Context())
	req.Header["X-Trace"] = []string{"a", "b"}
	return http.DefaultTransport.RoundTrip(req)
}

func TestHeaderForwarding(t *testing.T) {
	backendURL := serve(t, "echo_headers", func(_ context.Context, req *mcp.CallToolRequest, _ struct{}) (*mcp.CallToolResult, any, error) {
		return nil, req.Extra.Header, nil
	})
	backend := connect(t, backendURL, NewHeaderForwardingClient())
	proxyURL := serve(t, "forward_headers", func(ctx context.Context, req *mcp.CallToolRequest, _ struct{}) (*mcp.CallToolResult, any, error) {
		ctx = context.WithValue(ctx, headerContextKey, req.Extra.Header)
		res, err := backend.CallTool(ctx, &mcp.CallToolParams{Name: "echo_headers"})
		return res, nil, err
	})
	client := connect(t, proxyURL, &http.Client{Transport: traceTransport{}})

	res, err := client.CallTool(t.Context(), &mcp.CallToolParams{Name: "forward_headers"})
	if err != nil {
		t.Fatal(err)
	}
	if res.IsError {
		t.Fatalf("forward_headers failed: %s", res.Content[0].(*mcp.TextContent).Text)
	}
	headers := res.StructuredContent.(map[string]any)
	if got := headers["X-Trace"]; len(got.([]any)) != 2 {
		t.Errorf("X-Trace = %v, want both values forwarded", got)
	}
	// These describe the proxy's own request to the backend.
	for _, key := range []string{"Content-Type", "Mcp-Protocol-Version", "Mcp-Session-Id"} {
		if got, ok := headers[key].([]any); !ok || len(got) != 1 {
			t.Errorf("%s = %v, want one value", key, headers[key])
		}
	}
}
