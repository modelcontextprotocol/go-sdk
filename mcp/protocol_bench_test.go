// Copyright 2026 The Go MCP SDK Authors. All rights reserved.
// Use of this source code is governed by the license
// that can be found in the LICENSE file.

package mcp

import (
	"strings"
	"testing"
)

func BenchmarkCallToolResultMarshalJSON(b *testing.B) {
	const size = 1 << 20
	text := strings.Repeat("lorem ipsum ", size/12)
	for _, tc := range []struct {
		name string
		res  *CallToolResult
	}{
		{"text", &CallToolResult{Content: []Content{&TextContent{Text: text}}}},
		{"blob", &CallToolResult{Content: []Content{&EmbeddedResource{Resource: &ResourceContents{URI: "file:///a", Blob: []byte(text)}}}}},
	} {
		b.Run(tc.name, func(b *testing.B) {
			b.ReportAllocs()
			b.SetBytes(size)
			for b.Loop() {
				if _, err := tc.res.MarshalJSON(); err != nil {
					b.Fatal(err)
				}
			}
		})
	}
}
