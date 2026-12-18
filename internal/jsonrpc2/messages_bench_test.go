// Copyright 2026 The Go MCP SDK Authors. All rights reserved.
// Use of this source code is governed by the license
// that can be found in the LICENSE file.

package jsonrpc2

import (
	"encoding/json"
	"strings"
	"testing"
)

type benchContent struct {
	Type string `json:"type"`
	Text string `json:"text"`
}

type benchResult struct {
	Content []benchContent `json:"content"`
}

// benchMarshaler stands in for result types with a MarshalJSON method, such as mcp.CallToolResult.
type benchMarshaler benchResult

func (m *benchMarshaler) MarshalJSON() ([]byte, error) { return json.Marshal((*benchResult)(m)) }

// BenchmarkEncodeResponse measures a response from NewResponse to the bytes
// that the stdio transport writes.
func BenchmarkEncodeResponse(b *testing.B) {
	for _, size := range []struct {
		name string
		n    int
	}{{"1KB", 1 << 10}, {"1MB", 1 << 20}} {
		text := strings.Repeat("lorem ipsum ", size.n/12)
		for _, tc := range []struct {
			name   string
			result any
		}{
			{"struct", &benchResult{Content: []benchContent{{"text", text}}}},
			{"marshaler", &benchMarshaler{Content: []benchContent{{"text", text}}}},
		} {
			b.Run(size.name+"/"+tc.name, func(b *testing.B) {
				b.ReportAllocs()
				b.SetBytes(int64(len(text)))
				for b.Loop() {
					resp, err := NewResponse(Int64ID(1), tc.result, nil)
					if err != nil {
						b.Fatal(err)
					}
					data, err := EncodeMessage(resp)
					if err != nil {
						b.Fatal(err)
					}
					_ = append(data, '\n')
				}
			})
		}
	}
}
