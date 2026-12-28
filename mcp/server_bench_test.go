// Copyright 2025 The Go MCP SDK Authors. All rights reserved.
// Use of this source code is governed by the license
// that can be found in the LICENSE file.

package mcp_test

import (
	"bufio"
	"context"
	"io"
	"testing"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// BenchmarkServerRequest measures how long a server takes to answer one request
// at a time over an in-memory stream.
func BenchmarkServerRequest(b *testing.B) {
	type payment struct {
		From   string  `json:"from"`
		To     string  `json:"to"`
		Amount float64 `json:"amount"`
	}
	pay := func(context.Context, *mcp.CallToolRequest, payment) (*mcp.CallToolResult, any, error) {
		return &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: "ok"}}}, nil, nil
	}

	for _, bm := range []struct{ name, request string }{
		{"ping", `{"jsonrpc":"2.0","id":1,"method":"ping"}`},
		{"tools/call", `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"pay","arguments":{"from":"a","to":"b","amount":10}}}`},
	} {
		b.Run(bm.name, func(b *testing.B) {
			server := mcp.NewServer(&mcp.Implementation{Name: "bench", Version: "1"}, nil)
			mcp.AddTool(server, &mcp.Tool{Name: "pay"}, pay)
			serverIn, out := io.Pipe()
			in, serverOut := io.Pipe()
			defer out.Close()
			go server.Run(b.Context(), &mcp.IOTransport{Reader: serverIn, Writer: serverOut})
			answers := bufio.NewScanner(in)

			io.WriteString(out, `{"jsonrpc":"2.0","id":0,"method":"initialize","params":{"protocolVersion":"2025-06-18","capabilities":{},"clientInfo":{"name":"c","version":"1"}}}`+"\n")
			if !answers.Scan() {
				b.Fatal(answers.Err())
			}
			io.WriteString(out, `{"jsonrpc":"2.0","method":"notifications/initialized"}`+"\n")

			b.ReportAllocs()
			for b.Loop() {
				io.WriteString(out, bm.request+"\n")
				if !answers.Scan() {
					b.Fatal(answers.Err())
				}
			}
		})
	}
}
