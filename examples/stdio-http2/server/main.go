// Copyright 2026 The Go MCP SDK Authors. All rights reserved.
// Use of this source code is governed by an MIT-style
// license that can be found in the LICENSE file.

// The stdio-http2 server is an MCP server run as a subprocess by the
// stdio-http2 client. With -http2 (the default) it accepts the switch from
// JSON-RPC to HTTP/2 on stdin/stdout, as proposed in
// https://github.com/modelcontextprotocol/transports-wg/pull/66. With
// -http2=false it is a plain stdio server, for comparison.
package main

import (
	"context"
	"flag"
	"fmt"
	"log"
	"log/slog"
	"os"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

var (
	useHTTP2  = flag.Bool("http2", true, "accept the switch to HTTP/2 over stdio")
	http2Only = flag.Bool("http2-only", false, "support only HTTP/2 over stdio (reject legacy JSON-RPC)")
)

type sleepArgs struct {
	MS int `json:"ms" jsonschema:"how long to sleep, in milliseconds"`
}

func main() {
	flag.Parse()
	logger := slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: slog.LevelDebug}))
	pid := os.Getpid()

	server := mcp.NewServer(&mcp.Implementation{Name: "stdio-http2-example", Version: "v0.1.0"}, &mcp.ServerOptions{Logger: logger})
	mcp.AddTool(server, &mcp.Tool{Name: "whoami", Description: "Report the server process ID."},
		func(ctx context.Context, req *mcp.CallToolRequest, _ struct{}) (*mcp.CallToolResult, any, error) {
			return text(fmt.Sprintf("server pid %d", pid)), nil, nil
		})
	mcp.AddTool(server, &mcp.Tool{Name: "sleep", Description: "Sleep, reporting progress, until done or cancelled."},
		func(ctx context.Context, req *mcp.CallToolRequest, args sleepArgs) (*mcp.CallToolResult, any, error) {
			d := time.Duration(args.MS) * time.Millisecond
			tick := time.NewTicker(d / 3)
			defer tick.Stop()
			deadline := time.After(d)
			for i := 1; ; i++ {
				select {
				case <-tick.C:
					if tok := req.Params.GetProgressToken(); tok != nil {
						req.Session.NotifyProgress(ctx, &mcp.ProgressNotificationParams{ProgressToken: tok, Progress: float64(i), Total: 3})
					}
				case <-deadline:
					return text(fmt.Sprintf("slept %v", d)), nil, nil
				case <-ctx.Done():
					logger.Info("sleep cancelled by client", "ticks", i-1)
					return nil, nil, ctx.Err()
				}
			}
		})

	logger.Info("server started", "pid", pid, "http2", *useHTTP2, "http2Only", *http2Only)
	if err := server.Run(context.Background(), &mcp.StdioTransport{HTTP2: *useHTTP2, HTTP2Only: *http2Only}); err != nil {
		log.Fatal(err)
	}
	logger.Info("server exiting", "pid", pid)
}

func text(s string) *mcp.CallToolResult {
	return &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: s}}}
}
