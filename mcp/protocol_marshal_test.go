// Copyright 2026 The Go MCP SDK Authors. All rights reserved.
// Use of this source code is governed by the license
// that can be found in the LICENSE file.

package mcp

import (
	"encoding/json"
	"reflect"
	"slices"
	"testing"
)

func callToolResultMarshalCases() []struct {
	name string
	res  *CallToolResult
} {
	size := int64(7)
	ann := &Annotations{Audience: []Role{"user"}, Priority: 0.5}
	meta := Meta{"k": "v"}
	withType := &CallToolResult{Content: []Content{&TextContent{Text: "a"}}}
	withType.setResultType(resultTypeInputRequired)
	return []struct {
		name string
		res  *CallToolResult
	}{
		{"zero", &CallToolResult{}},
		{"empty content", &CallToolResult{Content: []Content{}}},
		{"nil element", &CallToolResult{Content: []Content{nil}}},
		{"typed nil elements", &CallToolResult{Content: []Content{(*TextContent)(nil), (*EmbeddedResource)(nil)}}},
		{"text", &CallToolResult{Content: []Content{&TextContent{Text: "a <b> &   \"c\"\n"}}}},
		{"empty text", &CallToolResult{Content: []Content{&TextContent{}}}},
		{"text with meta", &CallToolResult{Content: []Content{&TextContent{Text: "a", Meta: meta, Annotations: ann}}}},
		{"image", &CallToolResult{Content: []Content{&ImageContent{Data: []byte("img"), MIMEType: "image/png", Meta: meta, Annotations: ann}}}},
		{"image nil data", &CallToolResult{Content: []Content{&ImageContent{}}}},
		{"audio", &CallToolResult{Content: []Content{&AudioContent{Data: []byte("snd"), MIMEType: "audio/wav", Annotations: ann}}}},
		{"resource link", &CallToolResult{Content: []Content{&ResourceLink{URI: "file:///a", Name: "a", Title: "A", Description: "d", MIMEType: "text/plain", Size: &size, Meta: meta, Annotations: ann, Icons: []Icon{{Source: "https://x/i.png"}}}}}},
		{"embedded text", &CallToolResult{Content: []Content{&EmbeddedResource{Resource: &ResourceContents{URI: "file:///a", MIMEType: "text/plain", Text: "t", Meta: meta}, Meta: meta, Annotations: ann}}}},
		{"embedded empty text", &CallToolResult{Content: []Content{&EmbeddedResource{Resource: &ResourceContents{URI: "file:///a"}}}}},
		{"embedded blob", &CallToolResult{Content: []Content{&EmbeddedResource{Resource: &ResourceContents{URI: "file:///a", Blob: []byte{0, 1, 2}}}}}},
		{"embedded empty blob", &CallToolResult{Content: []Content{&EmbeddedResource{Resource: &ResourceContents{URI: "file:///a", Blob: []byte{}}}}}},
		{"embedded nil resource", &CallToolResult{Content: []Content{&EmbeddedResource{}}}},
		{"tool use", &CallToolResult{Content: []Content{&ToolUseContent{ID: "1", Name: "n"}, &ToolUseContent{ID: "2", Name: "n", Input: map[string]any{"x": 1}, Meta: meta}}}},
		{"tool result", &CallToolResult{Content: []Content{&ToolResultContent{ToolUseID: "1", Content: []Content{&TextContent{Text: "r"}}, StructuredContent: map[string]any{"a": 1}, IsError: true}}}},
		{"all fields", &CallToolResult{
			Meta:              meta,
			Content:           []Content{&TextContent{Text: "a"}, &ImageContent{Data: []byte("i")}},
			StructuredContent: map[string]any{"b": []any{1, "x"}},
			IsError:           true,
			RequestState:      "state",
		}},
		{"result type", withType},
		{"input requests", &CallToolResult{InputRequests: InputRequestMap{"r": &ElicitParams{Message: "m"}}}},
	}
}

// TestCallToolResultMarshalJSON checks the encoding byte for byte. The wanted
// values come from the encoding before CallToolResult used callToolResultWire,
// except for typed nil content, which panicked then.
func TestCallToolResultMarshalJSON(t *testing.T) {
	want := map[string]string{
		"zero":                  `{"content":null}`,
		"empty content":         `{"content":[]}`,
		"nil element":           `{"content":[null]}`,
		"typed nil elements":    `{"content":[null,null]}`,
		"text":                  `{"content":[{"type":"text","text":"a \u003cb\u003e \u0026 \u2028 \"c\"\n"}]}`,
		"empty text":            `{"content":[{"type":"text","text":""}]}`,
		"text with meta":        `{"content":[{"type":"text","text":"a","_meta":{"k":"v"},"annotations":{"audience":["user"],"priority":0.5}}]}`,
		"image":                 `{"content":[{"type":"image","mimeType":"image/png","data":"aW1n","_meta":{"k":"v"},"annotations":{"audience":["user"],"priority":0.5}}]}`,
		"image nil data":        `{"content":[{"type":"image","mimeType":"","data":""}]}`,
		"audio":                 `{"content":[{"type":"audio","mimeType":"audio/wav","data":"c25k","annotations":{"audience":["user"],"priority":0.5}}]}`,
		"resource link":         `{"content":[{"type":"resource_link","mimeType":"text/plain","uri":"file:///a","name":"a","title":"A","description":"d","size":7,"_meta":{"k":"v"},"annotations":{"audience":["user"],"priority":0.5},"icons":[{"src":"https://x/i.png"}]}]}`,
		"embedded text":         `{"content":[{"type":"resource","resource":{"uri":"file:///a","mimeType":"text/plain","text":"t","_meta":{"k":"v"}},"_meta":{"k":"v"},"annotations":{"audience":["user"],"priority":0.5}}]}`,
		"embedded empty text":   `{"content":[{"type":"resource","resource":{"uri":"file:///a","text":""}}]}`,
		"embedded blob":         `{"content":[{"type":"resource","resource":{"uri":"file:///a","blob":"AAEC"}}]}`,
		"embedded empty blob":   `{"content":[{"type":"resource","resource":{"uri":"file:///a","blob":""}}]}`,
		"embedded nil resource": `{"content":[{"type":"resource"}]}`,
		"tool use":              `{"content":[{"type":"tool_use","id":"1","name":"n","input":{}},{"type":"tool_use","id":"2","name":"n","input":{"x":1},"_meta":{"k":"v"}}]}`,
		"tool result":           `{"content":[{"type":"tool_result","toolUseId":"1","content":[{"type":"text","text":"r"}],"structuredContent":{"a":1},"isError":true}]}`,
		"all fields":            `{"_meta":{"k":"v"},"content":[{"type":"text","text":"a"},{"type":"image","mimeType":"","data":"aQ=="}],"structuredContent":{"b":[1,"x"]},"isError":true,"requestState":"state"}`,
		"result type":           `{"content":[{"type":"text","text":"a"}],"resultType":"input_required"}`,
		"input requests":        `{"content":null,"inputRequests":{"r":{"method":"elicitation/create","params":{"mode":"form","message":"m"}}}}`,
	}
	for _, tc := range callToolResultMarshalCases() {
		t.Run(tc.name, func(t *testing.T) {
			got, err := json.Marshal(tc.res)
			if err != nil {
				t.Fatal(err)
			}
			if string(got) != want[tc.name] {
				t.Errorf("got  %s\nwant %s", got, want[tc.name])
			}
		})
	}
}

// TestCallToolResultWireFields makes sure callToolResultWire is updated when
// CallToolResult gets a new field.
func TestCallToolResultWireFields(t *testing.T) {
	var got []string
	for f := range reflect.TypeFor[CallToolResult]().Fields() {
		if f.IsExported() {
			got = append(got, f.Name)
		}
	}
	want := []string{"Meta", "Content", "StructuredContent", "IsError", "InputRequests", "RequestState"}
	if !slices.Equal(got, want) {
		t.Errorf("CallToolResult fields = %v, want %v; update callToolResultWire", got, want)
	}
}
