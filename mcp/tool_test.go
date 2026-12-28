// Copyright 2025 The Go MCP SDK Authors. All rights reserved.
// Use of this source code is governed by an MIT-style
// license that can be found in the LICENSE file.

package mcp

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"strings"
	"testing"

	"github.com/google/jsonschema-go/jsonschema"
	"github.com/modelcontextprotocol/go-sdk/jsonrpc"
)

func TestApplySchema(t *testing.T) {
	schema := &jsonschema.Schema{
		Type: "object",
		Properties: map[string]*jsonschema.Schema{
			"x": {Type: "integer", Default: json.RawMessage("3")},
		},
	}
	resolved, err := schema.Resolve(&jsonschema.ResolveOptions{ValidateDefaults: true})
	if err != nil {
		t.Fatal(err)
	}

	type S struct {
		X int `json:"x"`
	}

	for _, tt := range []struct {
		data string
		v    any
		want any
	}{
		{`{"x": 1}`, new(S), &S{X: 1}},
		{`{}`, new(S), &S{X: 3}}, // default applied
		{`{"x": 0}`, new(S), &S{X: 0}},
		{`{"x": 1}`, new(map[string]any), &map[string]any{"x": 1.0}},
		{`{}`, new(map[string]any), &map[string]any{"x": 3.0}}, // default applied
		{`{"x": 0}`, new(map[string]any), &map[string]any{"x": 0.0}},
		{`null`, new(S), &S{X: 3}},                               // default applied
		{`null`, new(map[string]any), &map[string]any{"x": 3.0}}, // default applied
	} {
		raw := json.RawMessage(tt.data)
		raw, err = applySchema(raw, resolved, false)
		if err != nil {
			t.Fatal(err)
		}
		if err := json.Unmarshal(raw, &tt.v); err != nil {
			t.Fatal(err)
		}
		if !reflect.DeepEqual(tt.v, tt.want) {
			t.Errorf("got %#v, want %#v", tt.v, tt.want)
		}
	}
}

func TestApplySchemaOutput(t *testing.T) {
	// SEP-2106: when forOutput is true, the schema may have a non-object root.
	for _, tc := range []struct {
		name    string
		schema  *jsonschema.Schema
		data    string
		want    string
		wantErr string
	}{
		{
			name:   "array root accepts array",
			schema: &jsonschema.Schema{Type: "array", Items: &jsonschema.Schema{Type: "integer"}},
			data:   `[1,2,3]`,
			want:   `[1,2,3]`,
		},
		{
			name:    "array root rejects wrong element type",
			schema:  &jsonschema.Schema{Type: "array", Items: &jsonschema.Schema{Type: "integer"}},
			data:    `[1,"two",3]`,
			wantErr: `"integer"`,
		},
		{
			name:   "primitive number root",
			schema: &jsonschema.Schema{Type: "number"},
			data:   `42`,
			want:   `42`,
		},
		{
			name:   "primitive string root",
			schema: &jsonschema.Schema{Type: "string"},
			data:   `"hello"`,
			want:   `"hello"`,
		},
		{
			name:   "object root with defaults",
			schema: &jsonschema.Schema{Type: "object", Properties: map[string]*jsonschema.Schema{"x": {Type: "integer", Default: json.RawMessage("3")}}},
			data:   `{}`,
			want:   `{"x":3}`,
		},
		{
			name:   "empty object root with defaults",
			schema: &jsonschema.Schema{Type: "object", Properties: map[string]*jsonschema.Schema{"x": {Type: "integer", Default: json.RawMessage("3")}}},
			data:   ``,
			want:   `{"x":3}`,
		},
		{
			name:   "object root accepts null as empty object",
			schema: &jsonschema.Schema{Type: "object"},
			data:   `null`,
			want:   `{}`,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			resolved, err := tc.schema.Resolve(&jsonschema.ResolveOptions{ValidateDefaults: true})
			if err != nil {
				t.Fatal(err)
			}
			got, err := applySchema(json.RawMessage(tc.data), resolved, true)
			if tc.wantErr != "" {
				if err == nil {
					t.Fatalf("got %s, want error containing %q", got, tc.wantErr)
				}
				if !strings.Contains(err.Error(), tc.wantErr) {
					t.Errorf("got error %q, want containing %q", err, tc.wantErr)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if string(got) != tc.want {
				t.Errorf("got %s, want %s", got, tc.want)
			}
		})
	}
}

func TestApplySchemaNumberPrecision(t *testing.T) {
	// Numbers must come out of applySchema exactly as they went in,
	// and be validated exactly.
	maxSafe := float64(1 << 53)
	schema := &jsonschema.Schema{
		Type: "object",
		Properties: map[string]*jsonschema.Schema{
			"i":    {Type: "integer"},
			"n":    {Type: "number"},
			"max":  {Type: "integer", Maximum: &maxSafe},
			"enum": {Enum: []any{int64(1<<53 + 1)}},
			"list": {Type: "array", Items: &jsonschema.Schema{Type: "integer"}},
			"d":    {Type: "integer", Default: json.RawMessage("3")},
		},
	}
	resolved, err := schema.Resolve(&jsonschema.ResolveOptions{ValidateDefaults: true})
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name    string
		data    string
		want    string // the "d" default is always added
		wantErr string
	}{
		{name: "above 2^53", data: `{"i":9007199254740993}`, want: `{"d":3,"i":9007199254740993}`},
		{name: "min int64", data: `{"i":-9223372036854775808}`, want: `{"d":3,"i":-9223372036854775808}`},
		{name: "max uint64", data: `{"i":18446744073709551615}`, want: `{"d":3,"i":18446744073709551615}`},
		{name: "long decimal", data: `{"n":0.1000000000000000000001}`, want: `{"d":3,"n":0.1000000000000000000001}`},
		{name: "array elements", data: `{"list":[9007199254740993,1]}`, want: `{"d":3,"list":[9007199254740993,1]}`},
		{name: "maximum is exact", data: `{"max":9007199254740993}`, wantErr: "maximum"},
		{name: "maximum boundary", data: `{"max":9007199254740992}`, want: `{"d":3,"max":9007199254740992}`},
		{name: "enum is exact", data: `{"enum":9007199254740993}`, want: `{"d":3,"enum":9007199254740993}`},
		{name: "enum rejects neighbor", data: `{"enum":9007199254740992}`, wantErr: "enum"},
		{name: "integer rejects fraction", data: `{"i":1.5}`, wantErr: `"integer"`},
		{name: "integer rejects string", data: `{"i":"9007199254740993"}`, wantErr: `"integer"`},
		{name: "float64 overflow", data: `{"n":1e400}`, wantErr: "1e400"},
	} {
		for _, forOutput := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/forOutput=%t", tc.name, forOutput), func(t *testing.T) {
				got, err := applySchema(json.RawMessage(tc.data), resolved, forOutput)
				if tc.wantErr != "" {
					if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
						t.Fatalf("got %s, %v; want error containing %q", got, err, tc.wantErr)
					}
					return
				}
				if err != nil {
					t.Fatal(err)
				}
				if string(got) != tc.want {
					t.Errorf("got %s, want %s", got, tc.want)
				}
			})
		}
	}
}

func TestApplySchemaIntegerNormalization(t *testing.T) {
	maxSafe := float64(1 << 53)
	schema := &jsonschema.Schema{
		Type: "object",
		Properties: map[string]*jsonschema.Schema{
			"i":      {Type: "integer"},
			"n":      {Type: "number"},
			"max":    {Type: "integer", Maximum: &maxSafe},
			"enum":   {Enum: []any{int64(1<<53 + 1)}},
			"list":   {Type: "array", Items: &jsonschema.Schema{Type: "integer"}},
			"nested": {Type: "object", Properties: map[string]*jsonschema.Schema{"a": {Type: "integer"}}},
		},
	}
	resolved, err := schema.Resolve(nil)
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name       string
		data       string
		wantInput  string
		wantOutput string
		wantErr    string
	}{
		{name: "zero fraction", data: `{"i":3.0}`, wantInput: `{"i":3}`, wantOutput: `{"i":3.0}`},
		{name: "scientific", data: `{"i":1e2}`, wantInput: `{"i":100}`, wantOutput: `{"i":1e2}`},
		{name: "scientific plus", data: `{"i":1E+2}`, wantInput: `{"i":100}`, wantOutput: `{"i":1E+2}`},
		{name: "fractional scientific", data: `{"i":1.5e2}`, wantInput: `{"i":150}`, wantOutput: `{"i":1.5e2}`},
		{name: "negative exponent integer", data: `{"i":100e-2}`, wantInput: `{"i":1}`, wantOutput: `{"i":100e-2}`},
		{name: "small frac positive exp", data: `{"i":0.001e3}`, wantInput: `{"i":1}`, wantOutput: `{"i":0.001e3}`},
		{name: "negative integer", data: `{"i":-3.0}`, wantInput: `{"i":-3}`, wantOutput: `{"i":-3.0}`},
		{name: "negative zero float", data: `{"i":-0.0}`, wantInput: `{"i":0}`, wantOutput: `{"i":-0.0}`},
		{name: "negative zero int", data: `{"i":-0}`, wantInput: `{"i":0}`, wantOutput: `{"i":-0}`},
		{name: "zero huge exponent", data: `{"i":0e999999}`, wantInput: `{"i":0}`, wantOutput: `{"i":0e999999}`},
		{name: "underflow kept", data: `{"n":1e-999999}`, wantInput: `{"n":1e-999999}`, wantOutput: `{"n":1e-999999}`},
		{name: "near integer long decimal kept", data: `{"n":1.0000000000000000000001}`, wantInput: `{"n":1.0000000000000000000001}`, wantOutput: `{"n":1.0000000000000000000001}`},
		{name: "above 2^53 decimal", data: `{"i":9007199254740993.0}`, wantInput: `{"i":9007199254740993}`, wantOutput: `{"i":9007199254740993.0}`},
		{name: "min int64 decimal", data: `{"i":-9223372036854775808.0}`, wantInput: `{"i":-9223372036854775808}`, wantOutput: `{"i":-9223372036854775808.0}`},
		{name: "max uint64 decimal", data: `{"i":18446744073709551615.0}`, wantInput: `{"i":18446744073709551615}`, wantOutput: `{"i":18446744073709551615.0}`},
		{name: "nested and array", data: `{"list":[3.0,1e2],"nested":{"a":2.0}}`, wantInput: `{"list":[3,100],"nested":{"a":2}}`, wantOutput: `{"list":[3.0,1e2],"nested":{"a":2.0}}`},
		{name: "out of uint64 range kept", data: `{"n":1e20}`, wantInput: `{"n":1e20}`, wantOutput: `{"n":1e20}`},
		{name: "above max uint64 kept", data: `{"n":18446744073709551616.0}`, wantInput: `{"n":18446744073709551616.0}`, wantOutput: `{"n":18446744073709551616.0}`},
		{name: "maximum exact on decimal", data: `{"max":9007199254740993.0}`, wantErr: "maximum"},
		{name: "enum exact on decimal", data: `{"enum":9007199254740993.0}`, wantInput: `{"enum":9007199254740993}`, wantOutput: `{"enum":9007199254740993.0}`},
	} {
		for _, forOutput := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/forOutput=%t", tc.name, forOutput), func(t *testing.T) {
				got, err := applySchema(json.RawMessage(tc.data), resolved, forOutput)
				if tc.wantErr != "" {
					if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
						t.Fatalf("got %s, %v; want error containing %q", got, err, tc.wantErr)
					}
					return
				}
				if err != nil {
					t.Fatal(err)
				}
				want := tc.wantInput
				if forOutput {
					want = tc.wantOutput
				}
				if string(got) != want {
					t.Errorf("got %s, want %s", got, want)
				}
			})
		}
	}
}

func TestAddToolIntegerArguments(t *testing.T) {
	type in struct {
		Count  int64   `json:"count"`
		UCount uint64  `json:"ucount,omitempty"`
		Items  []int64 `json:"items,omitempty"`
		Ratio  float64 `json:"ratio,omitempty"`
	}
	ctx := context.Background()
	srv := NewServer(testImpl, nil)
	AddTool(srv, &Tool{Name: "t"}, func(_ context.Context, _ *CallToolRequest, a in) (*CallToolResult, any, error) {
		return &CallToolResult{
			Content: []Content{&TextContent{
				Text: fmt.Sprintf("count=%d ucount=%d items=%v ratio=%g", a.Count, a.UCount, a.Items, a.Ratio),
			}},
		}, nil, nil
	})
	ct, st := NewInMemoryTransports()
	if _, err := srv.Connect(ctx, st, nil); err != nil {
		t.Fatal(err)
	}
	cs, err := NewClient(testImpl, nil).Connect(ctx, ct, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer cs.Close()

	for _, tc := range []struct {
		args    string
		want    string
		wantErr bool
	}{
		{args: `{"count":3}`, want: "count=3 ucount=0 items=[] ratio=0"},
		{args: `{"count":3.0}`, want: "count=3 ucount=0 items=[] ratio=0"},
		{args: `{"count":1e2}`, want: "count=100 ucount=0 items=[] ratio=0"},
		{args: `{"count":1.5e2,"ucount":-0.0,"items":[2.0,1e1],"ratio":4.0}`, want: "count=150 ucount=0 items=[2 10] ratio=4"},
		{args: `{"count":9007199254740993.0,"ucount":18446744073709551615.0}`, want: "count=9007199254740993 ucount=18446744073709551615 items=[] ratio=0"},
		{args: `{"count":3.5}`, wantErr: true},
	} {
		t.Run(tc.args, func(t *testing.T) {
			res, err := cs.CallTool(ctx, &CallToolParams{Name: "t", Arguments: json.RawMessage(tc.args)})
			if err != nil {
				t.Fatalf("CallTool failed: %v", err)
			}
			if res.IsError != tc.wantErr {
				t.Fatalf("IsError = %v, want %v (content: %v)", res.IsError, tc.wantErr, res.Content)
			}
			if !tc.wantErr {
				got := res.Content[0].(*TextContent).Text
				if got != tc.want {
					t.Errorf("got %q, want %q", got, tc.want)
				}
			}
		})
	}
}

func TestToolErrorHandling(t *testing.T) {
	// Construct server and add both tools at the top level
	server := NewServer(testImpl, nil)

	// Create a tool that returns a structured error
	structuredErrorHandler := func(ctx context.Context, req *CallToolRequest, args map[string]any) (*CallToolResult, any, error) {
		return nil, nil, &jsonrpc.Error{
			Code:    jsonrpc.CodeInvalidParams,
			Message: "internal server error",
		}
	}

	// Create a tool that returns a regular error
	regularErrorHandler := func(ctx context.Context, req *CallToolRequest, args map[string]any) (*CallToolResult, any, error) {
		return nil, nil, fmt.Errorf("tool execution failed")
	}

	AddTool(server, &Tool{Name: "error_tool", Description: "returns structured error"}, structuredErrorHandler)
	AddTool(server, &Tool{Name: "regular_error_tool", Description: "returns regular error"}, regularErrorHandler)

	// Connect server and client once
	ct, st := NewInMemoryTransports()
	_, err := server.Connect(context.Background(), st, nil)
	if err != nil {
		t.Fatal(err)
	}

	client := NewClient(testImpl, nil)
	cs, err := client.Connect(context.Background(), ct, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer cs.Close()

	// Test that structured JSON-RPC errors are returned directly
	t.Run("structured_error", func(t *testing.T) {
		// Call the tool
		_, err = cs.CallTool(context.Background(), &CallToolParams{
			Name:      "error_tool",
			Arguments: map[string]any{},
		})

		// Should get the structured error directly
		if err == nil {
			t.Fatal("expected error, got nil")
		}

		var wireErr *jsonrpc.Error
		if !errors.As(err, &wireErr) {
			t.Fatalf("expected jsonrpc.Error, got %[1]T: %[1]v", err)
		}

		if wireErr.Code != jsonrpc.CodeInvalidParams {
			t.Errorf("expected error code %d, got %d", jsonrpc.CodeInvalidParams, wireErr.Code)
		}
	})

	// Test that regular errors are embedded in tool results
	t.Run("regular_error", func(t *testing.T) {
		// Call the tool
		result, err := cs.CallTool(context.Background(), &CallToolParams{
			Name:      "regular_error_tool",
			Arguments: map[string]any{},
		})
		// Should not get an error at the protocol level
		if err != nil {
			t.Fatalf("unexpected protocol error: %v", err)
		}

		// Should get a result with IsError=true
		if !result.IsError {
			t.Error("expected IsError=true, got false")
		}

		// Should have error message in content
		if len(result.Content) == 0 {
			t.Error("expected error content, got empty")
		}

		if textContent, ok := result.Content[0].(*TextContent); !ok {
			t.Error("expected TextContent")
		} else if !strings.Contains(textContent.Text, "tool execution failed") {
			t.Errorf("expected error message in content, got: %s", textContent.Text)
		}
	})
}

func TestToolErrorResultOmitsOutput(t *testing.T) {
	type out struct {
		Status string `json:"status"`
	}
	server := NewServer(testImpl, nil)
	AddTool(server, &Tool{
		Name: "failing",
		OutputSchema: &jsonschema.Schema{
			Type:       "object",
			Required:   []string{"status"},
			Properties: map[string]*jsonschema.Schema{"status": {Type: "string", Enum: []any{"ok"}}},
		},
	}, func(context.Context, *CallToolRequest, map[string]any) (*CallToolResult, out, error) {
		return &CallToolResult{
			IsError: true,
			Content: []Content{&TextContent{Text: "no such item"}},
		}, out{}, nil
	})

	ct, st := NewInMemoryTransports()
	if _, err := server.Connect(context.Background(), st, nil); err != nil {
		t.Fatal(err)
	}
	cs, err := NewClient(testImpl, nil).Connect(context.Background(), ct, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer cs.Close()

	res, err := cs.CallTool(context.Background(), &CallToolParams{Name: "failing", Arguments: map[string]any{}})
	if err != nil {
		t.Fatalf("CallTool: %v", err)
	}
	if !res.IsError {
		t.Error("IsError = false, want true")
	}
	if res.StructuredContent != nil {
		t.Errorf("StructuredContent = %v, want nil", res.StructuredContent)
	}
	if len(res.Content) != 1 {
		t.Fatalf("got %d content blocks, want 1", len(res.Content))
	}
	if tc, ok := res.Content[0].(*TextContent); !ok || tc.Text != "no such item" {
		t.Errorf("Content[0] = %v, want the handler's error text", res.Content[0])
	}
}

func TestValidateToolName(t *testing.T) {
	t.Run("valid", func(t *testing.T) {
		validTests := []struct {
			label    string
			toolName string
		}{
			{"simple alphanumeric names", "getUser"},
			{"names with underscores", "get_user_profile"},
			{"names with dashes", "user-profile-update"},
			{"names with dots", "admin.tools.list"},
			{"mixed character names", "DATA_EXPORT_v2.1"},
			{"single character names", "a"},
			{"128 character names", strings.Repeat("a", 128)},
		}
		for _, test := range validTests {
			t.Run(test.label, func(t *testing.T) {
				if err := validateToolName(test.toolName); err != nil {
					t.Errorf("validateToolName(%q) = %v, want nil", test.toolName, err)
				}
			})
		}
	})

	t.Run("invalid", func(t *testing.T) {
		invalidTests := []struct {
			label             string
			toolName          string
			wantErrContaining string
		}{
			{"empty names", "", "tool name cannot be empty"},
			{"names longer than 128 characters", strings.Repeat("a", 129), "tool name exceeds maximum length of 128 characters (current: 129)"},
			{"names with spaces", "get user profile", `tool name contains invalid characters: " "`},
			{"names with commas", "get,user,profile", `tool name contains invalid characters: ","`},
			{"names with forward slashes", "user/profile/update", `tool name contains invalid characters: "/"`},
			{"names with other special chars", "user@domain.com", `tool name contains invalid characters: "@"`},
			{"names with multiple invalid chars", "user name@domain,com", `tool name contains invalid characters: " ", "@", ","`},
			{"names with unicode characters", "user-ñame", `tool name contains invalid characters: "ñ"`},
		}
		for _, test := range invalidTests {
			t.Run(test.label, func(t *testing.T) {
				if err := validateToolName(test.toolName); err == nil || !strings.Contains(err.Error(), test.wantErrContaining) {
					t.Errorf("validateToolName(%q) = %v, want error containing %q", test.toolName, err, test.wantErrContaining)
				}
			})
		}

	})

}
