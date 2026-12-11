// Copyright 2026 The Go MCP SDK Authors. All rights reserved.
// Use of this source code is governed by an MIT-style
// license that can be found in the LICENSE file.

// The stdio-http2 client launches the stdio-http2 server as a subprocess and
// talks to it over stdin/stdout. If both sides support it, the connection
// switches from JSON-RPC to HTTP/2 on the same pipes, as proposed in
// https://github.com/modelcontextprotocol/transports-wg/pull/66.
//
//	go build -o /tmp/server ./examples/stdio-http2/server
//	go run ./examples/stdio-http2/client -server /tmp/server
//	go run ./examples/stdio-http2/client -server /tmp/server -server-args=-http2=false
package main

import (
	"context"
	"flag"
	"fmt"
	"log"
	"log/slog"
	"os"
	"os/exec"
	"strings"
	"sync"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

var (
	serverPath = flag.String("server", "", "path to the stdio-http2 server binary")
	serverArgs = flag.String("server-args", "", "space-separated server arguments")
	useHTTP2   = flag.Bool("http2", true, "offer the switch to HTTP/2 over stdio")
	http2Only  = flag.Bool("http2-only", false, "start HTTP/2 at byte zero, without legacy discovery")
)

func main() {
	flag.Parse()
	if *serverPath == "" {
		log.Fatal("-server is required")
	}
	logger := slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: slog.LevelDebug}))
	ctx := context.Background()

	cmd := exec.Command(*serverPath, strings.Fields(*serverArgs)...)
	cmd.Stderr = os.Stderr
	var transport mcp.Transport = &mcp.CommandTransport{Command: cmd}
	if *useHTTP2 {
		transport = &mcp.StdioHTTP2CommandTransport{Command: cmd, HTTP2Only: *http2Only, Logger: logger}
	}

	client := mcp.NewClient(&mcp.Implementation{Name: "stdio-http2-example-client", Version: "v0.1.0"}, &mcp.ClientOptions{
		ProgressNotificationHandler: func(_ context.Context, req *mcp.ProgressNotificationClientRequest) {
			fmt.Printf("  progress %v/%v (server-initiated notification)\n", req.Params.Progress, req.Params.Total)
		},
	})
	start := time.Now()
	cs, err := client.Connect(ctx, transport, nil)
	if err != nil {
		log.Fatal(err)
	}
	defer cs.Close()
	fmt.Printf("connected in %v; launched server pid %d\n", time.Since(start).Round(time.Millisecond), cmd.Process.Pid)
	fmt.Printf("server reports: %s\n", call(ctx, cs, "whoami", nil))

	// A slow call with progress, a fast call, and a cancelled call, all at once.
	t0 := time.Now()
	var wg sync.WaitGroup
	wg.Add(3)
	go func() {
		defer wg.Done()
		params := &mcp.CallToolParams{Name: "sleep", Arguments: map[string]any{"ms": 900}}
		params.SetProgressToken("slow")
		res, err := cs.CallTool(ctx, params)
		report("slow sleep(900ms)", t0, res, err)
	}()
	go func() {
		defer wg.Done()
		time.Sleep(20 * time.Millisecond)
		res, err := cs.CallTool(ctx, &mcp.CallToolParams{Name: "whoami"})
		report("fast whoami", t0, res, err)
	}()
	go func() {
		defer wg.Done()
		cctx, cancel := context.WithTimeout(ctx, 200*time.Millisecond)
		defer cancel()
		res, err := cs.CallTool(cctx, &mcp.CallToolParams{Name: "sleep", Arguments: map[string]any{"ms": 10000}})
		report("cancelled sleep(10s)", t0, res, err)
	}()
	wg.Wait()
}

func call(ctx context.Context, cs *mcp.ClientSession, name string, args map[string]any) string {
	res, err := cs.CallTool(ctx, &mcp.CallToolParams{Name: name, Arguments: args})
	if err != nil {
		return "error: " + err.Error()
	}
	return res.Content[0].(*mcp.TextContent).Text
}

func report(label string, t0 time.Time, res *mcp.CallToolResult, err error) {
	at := time.Since(t0).Round(time.Millisecond)
	if err != nil {
		fmt.Printf("%-22s done at +%v: error: %v\n", label, at, err)
		return
	}
	fmt.Printf("%-22s done at +%v: %s\n", label, at, res.Content[0].(*mcp.TextContent).Text)
}
