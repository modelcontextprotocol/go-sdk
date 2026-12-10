// Copyright 2025 The Go MCP SDK Authors. All rights reserved.
// Use of this source code is governed by the license
// that can be found in the LICENSE file.

//lint:file-ignore SA1019 tests exercise deprecated SEP-2577 APIs (roots, sampling, logging).

package mcp

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/go-cmp/cmp"
	"github.com/google/jsonschema-go/jsonschema"
	"github.com/modelcontextprotocol/go-sdk/internal/jsonrpc2"
	"github.com/modelcontextprotocol/go-sdk/jsonrpc"
)

func TestMultiRoundTripRetryAfterReconnect(t *testing.T) {
	t.Run("Given a stateless input request, when a new client resumes it, assert that the request ID changes and the continuation completes", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
		defer cancel()
		requestIDs := make(chan jsonrpc.ID, 2)
		server := NewServer(testImpl, nil)
		AddTool(server, &Tool{Name: "connect"}, func(_ context.Context, request *CallToolRequest, _ struct{}) (*CallToolResult, any, error) {
			requestIDs <- request.ID
			if request.Params.RequestState == "" {
				return &CallToolResult{
					RequestState: "opaque-state",
					InputRequests: InputRequestMap{"connect-account": &ElicitParams{
						Mode: "url", URL: "https://example.com/connect", Message: "Connect account", ElicitationID: "browser-flow",
					}},
				}, nil, nil
			}
			response, ok := request.Params.InputResponses["connect-account"].(*ElicitResult)
			if request.Params.RequestState != "opaque-state" || !ok || response.Action != "accept" {
				return nil, nil, errors.New("continuation changed")
			}
			return &CallToolResult{Content: []Content{&TextContent{Text: "connected"}}}, nil, nil
		})
		endpoint := httptest.NewServer(NewStreamableHTTPHandler(func(*http.Request) *Server { return server }, &StreamableHTTPOptions{Stateless: true, JSONResponse: true}))
		t.Cleanup(endpoint.Close)
		connect := func() *ClientSession {
			t.Helper()
			client := NewClient(testImpl, &ClientOptions{
				Capabilities:   &ClientCapabilities{Elicitation: &ElicitationCapabilities{URL: &URLElicitationCapabilities{}}},
				MultiRoundTrip: &MultiRoundTripOptions{Disabled: true},
			})
			session, err := client.Connect(ctx, &StreamableClientTransport{Endpoint: endpoint.URL}, nil)
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() {
				if err := session.Close(); err != nil {
					t.Error(err)
				}
			})
			return session
		}
		first := connect()
		result, err := first.CallTool(ctx, &CallToolParams{Name: "connect"})
		if err != nil {
			t.Fatal(err)
		}
		if !result.NeedsInput() {
			t.Fatal("tool completed without requesting input")
		}
		if err := first.Close(); err != nil {
			t.Fatal(err)
		}
		result, err = connect().CallTool(ctx, &CallToolParams{
			Name: "connect", RequestState: result.RequestState,
			InputResponses: InputResponseMap{"connect-account": &ElicitResult{Action: "accept"}},
		})
		if err != nil {
			t.Fatal(err)
		}
		if result.IsError || result.NeedsInput() || len(result.Content) != 1 || result.Content[0].(*TextContent).Text != "connected" {
			t.Fatalf("resumed result = %#v", result)
		}
		initialID, retryID := <-requestIDs, <-requestIDs
		if initialID == retryID {
			t.Errorf("initial and resumed request IDs are both %v", initialID)
		}
	})
}

func TestMultiRoundTrip_ManualRetry(t *testing.T) {
	type deployResult struct {
		Deployed bool   `json:"deployed"`
		Reason   string `json:"reason,omitempty"`
	}

	ctx := context.Background()

	srv := NewServer(testImpl, nil)
	AddTool(srv, &Tool{Name: "deploy"}, func(ctx context.Context, req *CallToolRequest, input struct{}) (*CallToolResult, *deployResult, error) {
		if len(req.Params.InputResponses) == 0 {
			return &CallToolResult{
				InputRequests: InputRequestMap{"confirm": &ElicitParams{Message: "Deploy to production?"}},
				RequestState:  "deployment-123",
			}, nil, nil
		}

		resp, ok := req.Params.InputResponses["confirm"]
		if !ok {
			return &CallToolResult{
				InputRequests: InputRequestMap{"confirm": &ElicitParams{Message: "Please confirm (retry)"}},
			}, nil, nil
		}

		if req.Params.RequestState == "" {
			return &CallToolResult{}, &deployResult{Deployed: false, Reason: "no_state"}, nil
		}
		if elicitResult := resp.(*ElicitResult); elicitResult != nil && elicitResult.Action != "accept" {
			return &CallToolResult{}, &deployResult{Deployed: false, Reason: "cancelled"}, nil
		}

		return &CallToolResult{}, &deployResult{Deployed: true}, nil
	})

	conn := mustConnect(t, srv, &ClientOptions{
		MultiRoundTrip: &MultiRoundTripOptions{Disabled: true},
	})

	// Round 1: initiate deployment
	res, err := conn.CallTool(ctx, &CallToolParams{Name: "deploy"})
	if err != nil {
		t.Fatalf("CallTool() error = %v", err)
	}
	if !res.NeedsInput() {
		t.Fatal("NeedsInput() = false, want true")
	}
	if got := len(res.InputRequests); got != 1 {
		t.Fatalf("len(res.InputRequests) = %d, want 1", got)
	}
	if _, ok := res.InputRequests["confirm"].(*ElicitParams); !ok {
		t.Fatalf("res.InputRequests[confirm] type = %T, want *ElicitParams", res.InputRequests["confirm"])
	}

	// Round 2: retry with confirmation
	res, err = conn.CallTool(ctx, &CallToolParams{
		Name: "deploy",
		InputResponses: InputResponseMap{
			"confirm": &ElicitResult{Action: "accept", Content: map[string]any{"ok": true}},
		},
		RequestState: res.RequestState,
	})
	if err != nil {
		t.Fatalf("CallTool() follow-up error = %v", err)
	}
	if res.NeedsInput() {
		t.Fatal("NeedsInput() = true after follow-up, want false")
	}

	if diff := cmp.Diff(map[string]any{"deployed": true}, res.StructuredContent, ctrCmpOpts...); diff != "" {
		t.Errorf("result mismatch (-want +got):\n%s", diff)
	}
}

func TestMultiRoundTrip_AutoRetry(t *testing.T) {

	tests := []struct {
		name          string
		inputRequests InputRequestMap
		wantResult    map[string]any
	}{
		{
			name: "elicit",
			inputRequests: InputRequestMap{
				"confirm": &ElicitParams{Message: "Deploy?"},
			},
			wantResult: map[string]any{"ids": []any{"confirm"}},
		},
		{
			name: "createMessage",
			inputRequests: InputRequestMap{
				"summarize": &CreateMessageParams{
					Messages:  []*SamplingMessage{{Role: "user", Content: &TextContent{Text: "summarize"}}},
					MaxTokens: 100,
				},
			},
			wantResult: map[string]any{"ids": []any{"summarize"}},
		},
		{
			name: "listRoots",
			inputRequests: InputRequestMap{
				"roots": &ListRootsParams{},
			},
			wantResult: map[string]any{"ids": []any{"roots"}},
		},
		{
			name: "all three",
			inputRequests: InputRequestMap{
				"confirm": &ElicitParams{Message: "OK?"},
				"draft": &CreateMessageParams{
					Messages:  []*SamplingMessage{{Role: "user", Content: &TextContent{Text: "write"}}},
					MaxTokens: 50,
				},
				"roots": &ListRootsParams{},
			},
			wantResult: map[string]any{"ids": []any{"confirm", "draft", "roots"}},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ctx := context.Background()

			srv := NewServer(testImpl, nil)
			inputRequests := tt.inputRequests
			AddTool(srv, &Tool{Name: "act"}, func(ctx context.Context, req *CallToolRequest, input struct{}) (*CallToolResult, any, error) {
				if len(req.Params.InputResponses) == 0 {
					return &CallToolResult{
						InputRequests: inputRequests,
						RequestState:  "state-1",
					}, nil, nil
				}
				// Collect the IDs of fulfilled responses.
				var ids []string
				for id := range req.Params.InputResponses {
					ids = append(ids, id)
				}
				slices.Sort(ids)
				return &CallToolResult{}, map[string]any{"ids": ids}, nil
			})

			conn := mustConnect(t, srv, &ClientOptions{
				ElicitationHandler: func(_ context.Context, req *ElicitRequest) (*ElicitResult, error) {
					return &ElicitResult{Action: "accept"}, nil
				},
				CreateMessageHandler: func(_ context.Context, req *CreateMessageRequest) (*CreateMessageResult, error) {
					return &CreateMessageResult{
						Model:   "test-model",
						Role:    "assistant",
						Content: &TextContent{Text: "response"},
					}, nil
				},
			})
			conn.client.AddRoots(&Root{URI: "file:///workspace", Name: "workspace"})

			res, err := conn.CallTool(ctx, &CallToolParams{Name: "act"})
			if err != nil {
				t.Fatalf("CallTool() error = %v", err)
			}
			if res.NeedsInput() {
				t.Fatal("NeedsInput() = true after auto-retry, want false")
			}

			// Sort the expected IDs for stable comparison.
			if wantIDs, ok := tt.wantResult["ids"].([]any); ok {
				slices.SortFunc(wantIDs, func(a, b any) int {
					if a.(string) < b.(string) {
						return -1
					}
					return 1
				})
			}

			if diff := cmp.Diff(tt.wantResult, res.StructuredContent, ctrCmpOpts...); diff != "" {
				t.Errorf("result mismatch (-want +got):\n%s", diff)
			}
		})
	}
}

// inputRequestServer returns a server with a tool "ask" that asks the client
// for an elicitation, a sampling message and its roots before it completes.
func inputRequestServer() *Server {
	srv := NewServer(testImpl, nil)
	AddTool(srv, &Tool{Name: "ask"}, func(ctx context.Context, req *CallToolRequest, _ struct{}) (*CallToolResult, any, error) {
		if len(req.Params.InputResponses) == 0 {
			return &CallToolResult{InputRequests: InputRequestMap{
				"confirm": &ElicitParams{Message: "OK?"},
				"draft": &CreateMessageParams{
					Messages:  []*SamplingMessage{{Role: "user", Content: &TextContent{Text: "write"}}},
					MaxTokens: 50,
				},
				"roots": &ListRootsParams{},
			}}, nil, nil
		}
		return &CallToolResult{Content: []Content{&TextContent{Text: "done"}}}, nil, nil
	})
	return srv
}

var inputRequestClientOptions = &ClientOptions{
	ElicitationHandler: func(context.Context, *ElicitRequest) (*ElicitResult, error) {
		return &ElicitResult{Action: "accept"}, nil
	},
	CreateMessageHandler: func(context.Context, *CreateMessageRequest) (*CreateMessageResult, error) {
		return &CreateMessageResult{Model: "test-model", Role: "assistant", Content: &TextContent{Text: "response"}}, nil
	},
}

// TestMultiRoundTrip_InputRequestsReachReceivingMiddleware checks that client
// receiving middleware sees the requests a server makes for input in the same
// way whether they arrive as server-to-client requests (2025-11-25) or as
// input requests in a multi round-trip result (2026-07-28).
func TestMultiRoundTrip_InputRequestsReachReceivingMiddleware(t *testing.T) {
	for _, tc := range []struct {
		name    string
		connect func(*testing.T, *Server, *ClientOptions) *ClientSession
	}{
		{"2025-11-25", mustConnectOldProtocol},
		{"2026-07-28", mustConnect},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cs := tc.connect(t, inputRequestServer(), inputRequestClientOptions)
			cs.client.AddRoots(&Root{URI: "file:///workspace", Name: "workspace"})
			var (
				mu   sync.Mutex
				seen = map[string]string{} // method -> params type
			)
			cs.client.AddReceivingMiddleware(func(next MethodHandler) MethodHandler {
				return func(ctx context.Context, method string, req Request) (Result, error) {
					switch method {
					case methodElicit, methodCreateMessage, methodListRoots:
						mu.Lock()
						seen[method] = fmt.Sprintf("%T", req.GetParams())
						mu.Unlock()
					}
					return next(ctx, method, req)
				}
			})

			if _, err := cs.CallTool(context.Background(), &CallToolParams{Name: "ask"}); err != nil {
				t.Fatalf("CallTool() error = %v", err)
			}
			want := map[string]string{
				methodElicit:        "*mcp.ElicitParams",
				methodCreateMessage: "*mcp.CreateMessageWithToolsParams",
				methodListRoots:     "*mcp.ListRootsParams",
			}
			if diff := cmp.Diff(want, seen); diff != "" {
				t.Errorf("receiving middleware saw (-want +got):\n%s", diff)
			}
		})
	}
}

// TestMultiRoundTrip_AutoRetryDoesNotMutateCallerParams verifies that
// the client middleware carries inputResponses and requestState on a
// copy of the caller's params: after CallTool returns, the caller's
// struct is unchanged, and reusing it for a second call fulfills the
// input requests again instead of silently replaying the first call's
// answers against a server that gates on them.
func TestMultiRoundTrip_AutoRetryDoesNotMutateCallerParams(t *testing.T) {
	ctx := context.Background()

	srv := NewServer(testImpl, nil)
	AddTool(srv, &Tool{Name: "act"}, func(ctx context.Context, req *CallToolRequest, input struct{}) (*CallToolResult, any, error) {
		if len(req.Params.InputResponses) == 0 {
			return &CallToolResult{
				InputRequests: InputRequestMap{"confirm": &ElicitParams{Message: "Sure?"}},
				RequestState:  "state-1",
			}, nil, nil
		}
		return &CallToolResult{}, map[string]any{"ok": true}, nil
	})

	var elicitations atomic.Int32
	conn := mustConnect(t, srv, &ClientOptions{
		ElicitationHandler: func(_ context.Context, _ *ElicitRequest) (*ElicitResult, error) {
			elicitations.Add(1)
			return &ElicitResult{Action: "accept"}, nil
		},
	})

	params := &CallToolParams{Name: "act"}
	res, err := conn.CallTool(ctx, params)
	if err != nil {
		t.Fatalf("CallTool() error = %v", err)
	}
	if res.NeedsInput() {
		t.Fatal("NeedsInput() = true after auto-retry, want false")
	}
	if params.InputResponses != nil {
		t.Errorf("params.InputResponses = %v after CallTool, want nil (caller params must not be mutated)", params.InputResponses)
	}
	if params.RequestState != "" {
		t.Errorf("params.RequestState = %q after CallTool, want empty (caller params must not be mutated)", params.RequestState)
	}
	if got := elicitations.Load(); got != 1 {
		t.Fatalf("elicitations = %d, want 1", got)
	}

	// Reusing the same params struct must fulfill the input requests
	// again, not replay the first call's responses.
	if _, err := conn.CallTool(ctx, params); err != nil {
		t.Fatalf("CallTool() reuse error = %v", err)
	}
	if got := elicitations.Load(); got != 2 {
		t.Errorf("elicitations after reuse = %d, want 2 (stale responses must not be replayed)", got)
	}
}

// TestMultiRoundTrip_GetPrompt_AutoRetryDoesNotMutateCallerParams is the
// GetPrompt analogue of the CallTool caller-params test.
func TestMultiRoundTrip_GetPrompt_AutoRetryDoesNotMutateCallerParams(t *testing.T) {
	ctx := context.Background()

	srv := NewServer(testImpl, nil)
	srv.AddPrompt(&Prompt{Name: "review"}, func(_ context.Context, req *GetPromptRequest) (*GetPromptResult, error) {
		if len(req.Params.InputResponses) == 0 {
			return &GetPromptResult{
				InputRequests: InputRequestMap{"confirm": &ElicitParams{Message: "Include sensitive data?"}},
				RequestState:  "prompt-state",
			}, nil
		}
		return &GetPromptResult{
			Messages: []*PromptMessage{{Role: "user", Content: &TextContent{Text: "review this code"}}},
		}, nil
	})

	conn := mustConnect(t, srv, &ClientOptions{
		ElicitationHandler: func(_ context.Context, _ *ElicitRequest) (*ElicitResult, error) {
			return &ElicitResult{Action: "accept"}, nil
		},
	})

	params := &GetPromptParams{Name: "review"}
	res, err := conn.GetPrompt(ctx, params)
	if err != nil {
		t.Fatalf("GetPrompt() error = %v", err)
	}
	if res.NeedsInput() {
		t.Fatal("NeedsInput() = true after auto-retry, want false")
	}
	if params.InputResponses != nil {
		t.Errorf("params.InputResponses = %v after GetPrompt, want nil (caller params must not be mutated)", params.InputResponses)
	}
	if params.RequestState != "" {
		t.Errorf("params.RequestState = %q after GetPrompt, want empty (caller params must not be mutated)", params.RequestState)
	}
}

// TestMultiRoundTrip_ReadResource_AutoRetryDoesNotMutateCallerParams is
// the ReadResource analogue of the CallTool caller-params test.
func TestMultiRoundTrip_ReadResource_AutoRetryDoesNotMutateCallerParams(t *testing.T) {
	ctx := context.Background()

	srv := NewServer(testImpl, nil)
	srv.AddResource(&Resource{URI: "test://data", Name: "data"}, func(_ context.Context, req *ReadResourceRequest) (*ReadResourceResult, error) {
		if len(req.Params.InputResponses) == 0 {
			return &ReadResourceResult{
				InputRequests: InputRequestMap{"auth": &ElicitParams{Message: "Authenticate?"}},
				RequestState:  "resource-state",
			}, nil
		}
		return &ReadResourceResult{
			Contents: []*ResourceContents{{URI: "test://data", Text: "resource data"}},
		}, nil
	})

	conn := mustConnect(t, srv, &ClientOptions{
		ElicitationHandler: func(_ context.Context, _ *ElicitRequest) (*ElicitResult, error) {
			return &ElicitResult{Action: "accept"}, nil
		},
	})

	params := &ReadResourceParams{URI: "test://data"}
	res, err := conn.ReadResource(ctx, params)
	if err != nil {
		t.Fatalf("ReadResource() error = %v", err)
	}
	if res.NeedsInput() {
		t.Fatal("NeedsInput() = true after auto-retry, want false")
	}
	if params.InputResponses != nil {
		t.Errorf("params.InputResponses = %v after ReadResource, want nil (caller params must not be mutated)", params.InputResponses)
	}
	if params.RequestState != "" {
		t.Errorf("params.RequestState = %q after ReadResource, want empty (caller params must not be mutated)", params.RequestState)
	}
}

// wrappedCallToolParams embeds *CallToolParams so it satisfies Params and
// marshals identically, while being a concrete type the multi-round-trip
// retry does not recognize.
type wrappedCallToolParams struct{ *CallToolParams }

// rawJSONResult is a result sent exactly as given, standing in for a server
// built with another SDK.
type rawJSONResult struct {
	ResultBase
	raw string
}

func (r *rawJSONResult) MarshalJSON() ([]byte, error) { return []byte(r.raw), nil }

// TestMultiRoundTrip_AutoRetry_RequestStateOnly verifies that the client
// retries an input-required result that carries a requestState but no
// inputRequests, echoing the state, instead of returning it as the final
// result. The spec requires at least one of the two fields, so a result with
// only requestState is valid.
func TestMultiRoundTrip_AutoRetry_RequestStateOnly(t *testing.T) {
	ctx := context.Background()

	srv := NewServer(testImpl, nil)
	srv.AddTool(
		&Tool{Name: "act", InputSchema: &jsonschema.Schema{Type: "object"}},
		func(_ context.Context, req *CallToolRequest) (*CallToolResult, error) {
			return &CallToolResult{Content: []Content{&TextContent{Text: "state=" + req.Params.RequestState}}}, nil
		},
	)
	// The SDK's own server never sends a requestState-only result, so send
	// one directly on the first call.
	srv.AddReceivingMiddleware(func(next MethodHandler) MethodHandler {
		return func(ctx context.Context, method string, req Request) (Result, error) {
			if method == methodCallTool && req.GetParams().(*CallToolParamsRaw).RequestState == "" {
				return &rawJSONResult{raw: `{"resultType":"input_required","requestState":"continue"}`}, nil
			}
			return next(ctx, method, req)
		}
	})

	cs := mustConnect(t, srv, nil)

	res, err := cs.CallTool(ctx, &CallToolParams{Name: "act"})
	if err != nil {
		t.Fatalf("CallTool() error = %v", err)
	}
	if res.NeedsInput() {
		t.Fatalf("CallTool() returned an input-required result: requestState = %q", res.RequestState)
	}
	if len(res.Content) != 1 {
		t.Fatalf("CallTool() content = %v, want one content block", res.Content)
	}
	if got := res.Content[0].(*TextContent).Text; got != "state=continue" {
		t.Errorf("result text = %q, want %q", got, "state=continue")
	}
}

// TestMultiRoundTrip_AutoRetry_InputRequiredWithoutFields verifies that an
// input-required result with neither inputRequests nor requestState is not
// returned as the final result. It is retried like load shedding until the
// load-shedding limit is reached.
func TestMultiRoundTrip_AutoRetry_InputRequiredWithoutFields(t *testing.T) {
	ctx := context.Background()

	var calls atomic.Int32
	srv := NewServer(testImpl, nil)
	srv.AddTool(
		&Tool{Name: "act", InputSchema: &jsonschema.Schema{Type: "object"}},
		func(context.Context, *CallToolRequest) (*CallToolResult, error) {
			return &CallToolResult{Content: []Content{&TextContent{Text: "done"}}}, nil
		},
	)
	srv.AddReceivingMiddleware(func(next MethodHandler) MethodHandler {
		return func(ctx context.Context, method string, req Request) (Result, error) {
			if method == methodCallTool {
				calls.Add(1)
				return &rawJSONResult{raw: `{"resultType":"input_required"}`}, nil
			}
			return next(ctx, method, req)
		}
	})

	cs := mustConnect(t, srv, nil)

	if _, err := cs.CallTool(ctx, &CallToolParams{Name: "act"}); err == nil {
		t.Fatal("CallTool() err = nil, want error for an input-required result without inputRequests or requestState")
	}
	if got := calls.Load(); got != maxLoadSheddingMultiRoundTripRetries {
		t.Errorf("tools/call requests = %d, want %d", got, maxLoadSheddingMultiRoundTripRetries)
	}
}

// TestMultiRoundTrip_ServerRequestStateOnly verifies that a handler can return
// a result with only a RequestState for each multi round-trip method: the
// server labels it input_required, and the client retries it with the state
// echoed.
func TestMultiRoundTrip_ServerRequestStateOnly(t *testing.T) {
	ctx := context.Background()

	srv := NewServer(testImpl, nil)
	srv.AddTool(
		&Tool{Name: "act", InputSchema: &jsonschema.Schema{Type: "object"}},
		func(_ context.Context, req *CallToolRequest) (*CallToolResult, error) {
			if req.Params.RequestState == "" {
				return &CallToolResult{RequestState: "continue"}, nil
			}
			return &CallToolResult{Content: []Content{&TextContent{Text: "state=" + req.Params.RequestState}}}, nil
		},
	)
	srv.AddPrompt(&Prompt{Name: "review"}, func(_ context.Context, req *GetPromptRequest) (*GetPromptResult, error) {
		if req.Params.RequestState == "" {
			return &GetPromptResult{RequestState: "continue"}, nil
		}
		return &GetPromptResult{
			Messages: []*PromptMessage{{Role: "user", Content: &TextContent{Text: "state=" + req.Params.RequestState}}},
		}, nil
	})
	srv.AddResource(&Resource{URI: "test://data", Name: "data"}, func(_ context.Context, req *ReadResourceRequest) (*ReadResourceResult, error) {
		if req.Params.RequestState == "" {
			return &ReadResourceResult{RequestState: "continue"}, nil
		}
		return &ReadResourceResult{
			Contents: []*ResourceContents{{URI: "test://data", Text: "state=" + req.Params.RequestState}},
		}, nil
	})

	cs := mustConnect(t, srv, nil)
	const want = "state=continue"

	t.Run("tools/call", func(t *testing.T) {
		res, err := cs.CallTool(ctx, &CallToolParams{Name: "act"})
		if err != nil {
			t.Fatalf("CallTool() error = %v", err)
		}
		if len(res.Content) != 1 {
			t.Fatalf("CallTool() content = %v, want one content block", res.Content)
		}
		if got := res.Content[0].(*TextContent).Text; got != want {
			t.Errorf("result text = %q, want %q", got, want)
		}
	})
	t.Run("prompts/get", func(t *testing.T) {
		res, err := cs.GetPrompt(ctx, &GetPromptParams{Name: "review"})
		if err != nil {
			t.Fatalf("GetPrompt() error = %v", err)
		}
		if len(res.Messages) != 1 {
			t.Fatalf("GetPrompt() messages = %v, want one message", res.Messages)
		}
		if got := res.Messages[0].Content.(*TextContent).Text; got != want {
			t.Errorf("message text = %q, want %q", got, want)
		}
	})
	t.Run("resources/read", func(t *testing.T) {
		res, err := cs.ReadResource(ctx, &ReadResourceParams{URI: "test://data"})
		if err != nil {
			t.Fatalf("ReadResource() error = %v", err)
		}
		if len(res.Contents) != 1 {
			t.Fatalf("ReadResource() contents = %v, want one entry", res.Contents)
		}
		if got := res.Contents[0].Text; got != want {
			t.Errorf("contents text = %q, want %q", got, want)
		}
	})
}

// TestMultiRoundTrip_RequestStateOnly_MaxRetries verifies that the client
// counts requestState-only results as rounds, not as load shedding: a server
// that keeps asking to continue is called maxMultiRoundTripRetries times.
func TestMultiRoundTrip_RequestStateOnly_MaxRetries(t *testing.T) {
	ctx := context.Background()

	var calls atomic.Int32
	srv := NewServer(testImpl, nil)
	srv.AddTool(
		&Tool{Name: "loop", InputSchema: &jsonschema.Schema{Type: "object"}},
		func(context.Context, *CallToolRequest) (*CallToolResult, error) {
			calls.Add(1)
			return &CallToolResult{RequestState: "again"}, nil
		},
	)

	cs := mustConnect(t, srv, nil)

	_, err := cs.CallTool(ctx, &CallToolParams{Name: "loop"})
	if err == nil {
		t.Fatal("CallTool() err = nil, want error for exceeded max retries")
	}
	if !strings.Contains(err.Error(), "exceeded maximum retries") {
		t.Errorf("CallTool() err = %v, want it to mention the retry limit", err)
	}
	if got := calls.Load(); got != maxMultiRoundTripRetries {
		t.Errorf("tool calls = %d, want %d", got, maxMultiRoundTripRetries)
	}
}

// TestMultiRoundTrip_ContentWithRequestState verifies that a result with both
// content and a RequestState is rejected as a server bug, like content with
// InputRequests.
func TestMultiRoundTrip_ContentWithRequestState(t *testing.T) {
	ctx := context.Background()

	srv := NewServer(testImpl, nil)
	srv.AddTool(
		&Tool{Name: "mixed", InputSchema: &jsonschema.Schema{Type: "object"}},
		func(context.Context, *CallToolRequest) (*CallToolResult, error) {
			return &CallToolResult{
				Content:      []Content{&TextContent{Text: "done"}},
				RequestState: "stray",
			}, nil
		},
	)

	cs := mustConnect(t, srv, nil)

	_, err := cs.CallTool(ctx, &CallToolParams{Name: "mixed"})
	if err == nil {
		t.Fatal("CallTool() err = nil, want a server error for content with a requestState")
	}
	if !strings.Contains(err.Error(), "both content and inputRequests or requestState") {
		t.Errorf("CallTool() err = %v, want the content/requestState server error", err)
	}
}

// TestMultiRoundTrip_UnsupportedRetryParamsType verifies that the client
// retry loop reports an explicit error when the params carry a type it
// cannot build retry params for, instead of silently resending the request
// unchanged until the retry cap.
func TestMultiRoundTrip_UnsupportedRetryParamsType(t *testing.T) {
	ctx := context.Background()

	srv := NewServer(testImpl, nil)
	AddTool(srv, &Tool{Name: "act"}, func(ctx context.Context, req *CallToolRequest, input struct{}) (*CallToolResult, any, error) {
		return &CallToolResult{
			InputRequests: InputRequestMap{"confirm": &ElicitParams{Message: "Sure?"}},
			RequestState:  "state-1",
		}, nil, nil
	})

	st, ct := NewInMemoryTransports()
	ss, err := srv.Connect(t.Context(), st, nil)
	if err != nil {
		t.Fatalf("server.Connect() error = %v", err)
	}
	t.Cleanup(func() { _ = ss.Close() })

	c := NewClient(testImpl, &ClientOptions{
		ElicitationHandler: func(_ context.Context, _ *ElicitRequest) (*ElicitResult, error) {
			return &ElicitResult{Action: "accept"}, nil
		},
	})
	// Sending middleware added here wraps outside the multi-round-trip
	// middleware installed at client construction, so the retry loop sees
	// the substituted params type.
	c.AddSendingMiddleware(func(next MethodHandler) MethodHandler {
		return func(ctx context.Context, method string, req Request) (Result, error) {
			if method == methodCallTool {
				cs := req.GetSession().(*ClientSession)
				req = newClientRequest[Params](cs, wrappedCallToolParams{req.GetParams().(*CallToolParams)})
			}
			return next(ctx, method, req)
		}
	})
	cs, err := c.Connect(t.Context(), ct, nil)
	if err != nil {
		t.Fatalf("client.Connect() error = %v", err)
	}
	t.Cleanup(func() { _ = cs.Close() })

	_, err = cs.CallTool(ctx, &CallToolParams{Name: "act"})
	if err == nil || !strings.Contains(err.Error(), "unsupported params type") {
		t.Fatalf("CallTool() error = %v, want unsupported params type error", err)
	}
}

func TestMultiRoundTrip_MaxRetries(t *testing.T) {
	testCases := []struct {
		name        string
		requests    InputRequestMap
		state       string
		wantRetries int
	}{
		{
			name:        "load shedding",
			requests:    InputRequestMap{},
			wantRetries: maxLoadSheddingMultiRoundTripRetries,
		},
		{
			name:        "empty requests with state",
			requests:    InputRequestMap{},
			state:       "loop-state",
			wantRetries: maxMultiRoundTripRetries,
		},
		{
			name:        "input request",
			requests:    InputRequestMap{"confirm": &ElicitParams{Message: "Again?"}},
			state:       "loop-state",
			wantRetries: maxMultiRoundTripRetries,
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()

			var serverCalls atomic.Int32
			srv := NewServer(testImpl, nil)
			AddTool(srv, &Tool{Name: "loop"}, func(ctx context.Context, req *CallToolRequest, input struct{}) (*CallToolResult, any, error) {
				serverCalls.Add(1)
				return &CallToolResult{InputRequests: tc.requests, RequestState: tc.state}, nil, nil
			})

			conn := mustConnect(t, srv, &ClientOptions{
				ElicitationHandler: func(_ context.Context, req *ElicitRequest) (*ElicitResult, error) {
					return &ElicitResult{Action: "accept"}, nil
				},
			})

			_, err := conn.CallTool(ctx, &CallToolParams{Name: "loop"})
			if err == nil {
				t.Fatal("CallTool() err = nil, want error for exceeded max retries")
			}
			if serverCalls.Load() != int32(tc.wantRetries) {
				t.Errorf("serverCalls = %d, want %d", serverCalls.Load(), tc.wantRetries)
			}
		})
	}
}

func TestMultiRoundTrip_ServerMiddleware(t *testing.T) {
	// multiRoundTripToolHandler returns a ToolHandler (plain, non-generic) that requests
	// the given inputRequests on the first call and returns the fulfilled
	// response IDs on the second.
	multiRoundTripToolHandler := func(inputRequests InputRequestMap) ToolHandler {
		return func(ctx context.Context, req *CallToolRequest) (*CallToolResult, error) {
			if len(req.Params.InputResponses) == 0 {
				return &CallToolResult{
					InputRequests: inputRequests,
					RequestState:  "state-1",
				}, nil
			}
			var ids []string
			for id := range req.Params.InputResponses {
				ids = append(ids, id)
			}
			slices.Sort(ids)
			content := &TextContent{Text: fmt.Sprintf("%v", ids)}
			return &CallToolResult{Content: []Content{content}}, nil
		}
	}

	tests := []struct {
		name          string
		inputRequests InputRequestMap
		wantText      string
	}{
		{
			name: "elicit via ToolHandler",
			inputRequests: InputRequestMap{
				"confirm": &ElicitParams{Message: "Sure?"},
			},
			wantText: "[confirm]",
		},
		{
			name: "elicit and listRoots via ToolHandler",
			inputRequests: InputRequestMap{
				"confirm": &ElicitParams{Message: "OK?"},
				"roots":   &ListRootsParams{},
			},
			wantText: "[confirm roots]",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ctx := context.Background()

			srv := NewServer(testImpl, nil)
			srv.AddTool(
				&Tool{Name: "act", InputSchema: &jsonschema.Schema{Type: "object"}},
				multiRoundTripToolHandler(tt.inputRequests),
			)

			// Connect with an OLD protocol version where multi-round-trip is not supported.
			// The server middleware should handle it transparently.
			st, ct := NewInMemoryTransports()
			ss, err := srv.Connect(t.Context(), st, nil)
			if err != nil {
				t.Fatalf("server.Connect() error = %v", err)
			}
			t.Cleanup(func() { _ = ss.Close() })

			c := NewClient(testImpl, &ClientOptions{
				MultiRoundTrip: &MultiRoundTripOptions{Disabled: true},
				ElicitationHandler: func(_ context.Context, req *ElicitRequest) (*ElicitResult, error) {
					return &ElicitResult{Action: "accept"}, nil
				},
			})
			c.AddRoots(&Root{URI: "file:///workspace", Name: "workspace"})
			cs, err := c.Connect(t.Context(), ct, &ClientSessionOptions{ProtocolVersion: protocolVersion20251125})
			if err != nil {
				t.Fatalf("client.Connect() error = %v", err)
			}
			t.Cleanup(func() { _ = cs.Close() })

			res, err := cs.CallTool(ctx, &CallToolParams{Name: "act"})
			if err != nil {
				t.Fatalf("CallTool() error = %v", err)
			}
			if got := res.Content[0].(*TextContent).Text; got != tt.wantText {
				t.Errorf("result text = %q, want %q", got, tt.wantText)
			}
		})
	}
}

// TestMultiRoundTrip_ServerMiddleware_GetPrompt verifies the server-side
// shim retry for prompts: the rebuilt retry request must keep its concrete
// *ServerRequest[*GetPromptParams] type for the receiving dispatch.
func TestMultiRoundTrip_ServerMiddleware_GetPrompt(t *testing.T) {
	ctx := context.Background()

	srv := NewServer(testImpl, nil)
	srv.AddPrompt(&Prompt{Name: "review"}, func(_ context.Context, req *GetPromptRequest) (*GetPromptResult, error) {
		if len(req.Params.InputResponses) == 0 {
			return &GetPromptResult{
				InputRequests: InputRequestMap{"confirm": &ElicitParams{Message: "Sure?"}},
				RequestState:  "prompt-state",
			}, nil
		}
		return &GetPromptResult{
			Messages: []*PromptMessage{{Role: "user", Content: &TextContent{Text: "approved"}}},
		}, nil
	})

	conn := mustConnectOldProtocol(t, srv, &ClientOptions{
		MultiRoundTrip: &MultiRoundTripOptions{Disabled: true},
		ElicitationHandler: func(_ context.Context, _ *ElicitRequest) (*ElicitResult, error) {
			return &ElicitResult{Action: "accept"}, nil
		},
	})

	res, err := conn.GetPrompt(ctx, &GetPromptParams{Name: "review"})
	if err != nil {
		t.Fatalf("GetPrompt() error = %v", err)
	}
	if got := res.Messages[0].Content.(*TextContent).Text; got != "approved" {
		t.Errorf("message text = %q, want %q", got, "approved")
	}
}

// TestMultiRoundTrip_ServerMiddleware_MultipleRounds verifies that the
// server-side shim keeps fulfilling input requests for a client on an older
// protocol version until the handler completes, as the client-side
// middleware does, instead of returning a later round's input-required
// result, which that client cannot interpret.
func TestMultiRoundTrip_ServerMiddleware_MultipleRounds(t *testing.T) {
	ctx := context.Background()

	srv := NewServer(testImpl, nil)
	srv.AddTool(
		&Tool{Name: "act", InputSchema: &jsonschema.Schema{Type: "object"}},
		func(_ context.Context, req *CallToolRequest) (*CallToolResult, error) {
			switch req.Params.RequestState {
			case "":
				return &CallToolResult{
					InputRequests: InputRequestMap{"first": &ElicitParams{Message: "First?"}},
					RequestState:  "step-1",
				}, nil
			case "step-1":
				return &CallToolResult{
					InputRequests: InputRequestMap{"second": &ElicitParams{Message: "Second?"}},
					RequestState:  "step-2",
				}, nil
			default:
				return &CallToolResult{Content: []Content{&TextContent{Text: "done"}}}, nil
			}
		},
	)

	var elicitations atomic.Int32
	// Disable the client-side middleware so the client behaves like one
	// built for 2025-11-25, which has no notion of input-required results.
	cs := mustConnectOldProtocol(t, srv, &ClientOptions{
		MultiRoundTrip: &MultiRoundTripOptions{Disabled: true},
		ElicitationHandler: func(_ context.Context, _ *ElicitRequest) (*ElicitResult, error) {
			elicitations.Add(1)
			return &ElicitResult{Action: "accept"}, nil
		},
	})

	res, err := cs.CallTool(ctx, &CallToolParams{Name: "act"})
	if err != nil {
		t.Fatalf("CallTool() error = %v", err)
	}
	if len(res.Content) != 1 {
		t.Fatalf("CallTool() content = %v, inputRequests = %v; want one content block", res.Content, res.InputRequests)
	}
	if got := res.Content[0].(*TextContent).Text; got != "done" {
		t.Errorf("result text = %q, want %q", got, "done")
	}
	if got := elicitations.Load(); got != 2 {
		t.Errorf("elicitation requests = %d, want 2", got)
	}
}

// TestMultiRoundTrip_ServerMiddleware_MaxRetries verifies that the
// server-side shim stops after maxMultiRoundTripRetries handler calls when
// the handler keeps asking an older client for input.
func TestMultiRoundTrip_ServerMiddleware_MaxRetries(t *testing.T) {
	ctx := context.Background()

	var serverCalls atomic.Int32
	srv := NewServer(testImpl, nil)
	srv.AddTool(
		&Tool{Name: "loop", InputSchema: &jsonschema.Schema{Type: "object"}},
		func(_ context.Context, _ *CallToolRequest) (*CallToolResult, error) {
			serverCalls.Add(1)
			return &CallToolResult{
				InputRequests: InputRequestMap{"confirm": &ElicitParams{Message: "Again?"}},
				RequestState:  "loop-state",
			}, nil
		},
	)

	cs := mustConnectOldProtocol(t, srv, &ClientOptions{
		MultiRoundTrip: &MultiRoundTripOptions{Disabled: true},
		ElicitationHandler: func(_ context.Context, _ *ElicitRequest) (*ElicitResult, error) {
			return &ElicitResult{Action: "accept"}, nil
		},
	})

	_, err := cs.CallTool(ctx, &CallToolParams{Name: "loop"})
	if err == nil {
		t.Fatal("CallTool() err = nil, want error for exceeded max retries")
	}
	if !strings.Contains(err.Error(), "exceeded maximum retries") {
		t.Errorf("CallTool() err = %v, want it to mention the retry limit", err)
	}
	if got := serverCalls.Load(); got != maxMultiRoundTripRetries {
		t.Errorf("serverCalls = %d, want %d", got, maxMultiRoundTripRetries)
	}
}

// TestMultiRoundTrip_ServerMiddleware_RequestStateOnly verifies that, for a
// client on an older protocol version, the server-side shim calls the handler
// again with the state echoed when it returns a RequestState and no input
// requests.
func TestMultiRoundTrip_ServerMiddleware_RequestStateOnly(t *testing.T) {
	for _, tc := range []struct {
		name     string
		requests InputRequestMap
	}{
		{name: "nil requests", requests: nil},
		{name: "empty requests", requests: InputRequestMap{}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()

			var calls atomic.Int32
			srv := NewServer(testImpl, nil)
			srv.AddTool(
				&Tool{Name: "act", InputSchema: &jsonschema.Schema{Type: "object"}},
				func(_ context.Context, req *CallToolRequest) (*CallToolResult, error) {
					calls.Add(1)
					if req.Params.RequestState == "" {
						return &CallToolResult{InputRequests: tc.requests, RequestState: "continue"}, nil
					}
					return &CallToolResult{Content: []Content{&TextContent{Text: "state=" + req.Params.RequestState}}}, nil
				},
			)

			cs := mustConnectOldProtocol(t, srv, &ClientOptions{
				MultiRoundTrip: &MultiRoundTripOptions{Disabled: true},
			})

			res, err := cs.CallTool(ctx, &CallToolParams{Name: "act"})
			if err != nil {
				t.Fatalf("CallTool() error = %v", err)
			}
			if len(res.Content) != 1 {
				t.Fatalf("CallTool() content = %v, want one content block", res.Content)
			}
			if got := res.Content[0].(*TextContent).Text; got != "state=continue" {
				t.Errorf("result text = %q, want %q", got, "state=continue")
			}
			if got := calls.Load(); got != 2 {
				t.Errorf("tool calls = %d, want 2", got)
			}
		})
	}
}

// TestMultiRoundTrip_ServerMiddleware_Busy verifies that, for a client on an
// older protocol version, the server-side shim reports an empty input request
// map without a RequestState as busy instead of calling the handler again.
func TestMultiRoundTrip_ServerMiddleware_Busy(t *testing.T) {
	ctx := context.Background()

	var calls atomic.Int32
	srv := NewServer(testImpl, nil)
	srv.AddTool(
		&Tool{Name: "act", InputSchema: &jsonschema.Schema{Type: "object"}},
		func(_ context.Context, req *CallToolRequest) (*CallToolResult, error) {
			calls.Add(1)
			return &CallToolResult{InputRequests: InputRequestMap{}}, nil
		},
	)

	cs := mustConnectOldProtocol(t, srv, &ClientOptions{
		MultiRoundTrip: &MultiRoundTripOptions{Disabled: true},
	})

	_, err := cs.CallTool(ctx, &CallToolParams{Name: "act"})
	if err == nil || !strings.Contains(err.Error(), "busy") {
		t.Fatalf("CallTool() error = %v, want a busy error", err)
	}
	if got := calls.Load(); got != 1 {
		t.Errorf("tool calls = %d, want 1", got)
	}
}

func TestMultiRoundTrip_GetPrompt_AutoRetry(t *testing.T) {

	ctx := context.Background()

	srv := NewServer(testImpl, nil)
	srv.AddPrompt(&Prompt{Name: "review"}, func(_ context.Context, req *GetPromptRequest) (*GetPromptResult, error) {
		if len(req.Params.InputResponses) == 0 {
			return &GetPromptResult{
				InputRequests: InputRequestMap{"confirm": &ElicitParams{Message: "Include sensitive data?"}},
				RequestState:  "prompt-state",
			}, nil
		}
		return &GetPromptResult{
			Description: "Code review prompt",
			Messages:    []*PromptMessage{{Role: "user", Content: &TextContent{Text: "review this code"}}},
		}, nil
	})

	conn := mustConnect(t, srv, &ClientOptions{
		ElicitationHandler: func(_ context.Context, _ *ElicitRequest) (*ElicitResult, error) {
			return &ElicitResult{Action: "accept"}, nil
		},
	})

	res, err := conn.GetPrompt(ctx, &GetPromptParams{Name: "review"})
	if err != nil {
		t.Fatalf("GetPrompt() error = %v", err)
	}
	if res.NeedsInput() {
		t.Fatal("NeedsInput() = true after auto-retry, want false")
	}
	if len(res.Messages) != 1 {
		t.Fatalf("len(res.Messages) = %d, want 1", len(res.Messages))
	}
	if got := res.Messages[0].Content.(*TextContent).Text; got != "review this code" {
		t.Errorf("message text = %q, want %q", got, "review this code")
	}
}

func TestMultiRoundTrip_GetPrompt_ManualRetry(t *testing.T) {

	ctx := context.Background()

	srv := NewServer(testImpl, nil)
	srv.AddPrompt(&Prompt{Name: "review"}, func(_ context.Context, req *GetPromptRequest) (*GetPromptResult, error) {
		if len(req.Params.InputResponses) == 0 {
			return &GetPromptResult{
				InputRequests: InputRequestMap{"confirm": &ElicitParams{Message: "Include sensitive data?"}},
				RequestState:  "prompt-state",
			}, nil
		}
		return &GetPromptResult{
			Description: "Code review prompt",
			Messages:    []*PromptMessage{{Role: "user", Content: &TextContent{Text: "review this code"}}},
		}, nil
	})

	conn := mustConnect(t, srv, &ClientOptions{
		MultiRoundTrip: &MultiRoundTripOptions{Disabled: true},
	})

	res, err := conn.GetPrompt(ctx, &GetPromptParams{Name: "review"})
	if err != nil {
		t.Fatalf("GetPrompt() error = %v", err)
	}
	if !res.NeedsInput() {
		t.Fatal("NeedsInput() = false, want true")
	}
	if _, ok := res.InputRequests["confirm"].(*ElicitParams); !ok {
		t.Fatalf("InputRequests[confirm] type = %T, want *ElicitParams", res.InputRequests["confirm"])
	}

	res, err = conn.GetPrompt(ctx, &GetPromptParams{
		Name:           "review",
		InputResponses: InputResponseMap{"confirm": &ElicitResult{Action: "accept"}},
		RequestState:   res.RequestState,
	})
	if err != nil {
		t.Fatalf("GetPrompt() follow-up error = %v", err)
	}
	if res.NeedsInput() {
		t.Fatal("NeedsInput() = true after follow-up, want false")
	}
	if len(res.Messages) != 1 {
		t.Fatalf("len(res.Messages) = %d, want 1", len(res.Messages))
	}
}

func TestMultiRoundTrip_ReadResource_AutoRetry(t *testing.T) {

	ctx := context.Background()

	srv := NewServer(testImpl, nil)
	srv.AddResource(&Resource{URI: "test://data", Name: "data"}, func(_ context.Context, req *ReadResourceRequest) (*ReadResourceResult, error) {
		if len(req.Params.InputResponses) == 0 {
			return &ReadResourceResult{
				InputRequests: InputRequestMap{"auth": &ElicitParams{Message: "Authenticate?"}},
				RequestState:  "resource-state",
			}, nil
		}
		return &ReadResourceResult{
			Contents: []*ResourceContents{{URI: "test://data", Text: "resource data"}},
		}, nil
	})

	conn := mustConnect(t, srv, &ClientOptions{
		ElicitationHandler: func(_ context.Context, _ *ElicitRequest) (*ElicitResult, error) {
			return &ElicitResult{Action: "accept"}, nil
		},
	})

	res, err := conn.ReadResource(ctx, &ReadResourceParams{URI: "test://data"})
	if err != nil {
		t.Fatalf("ReadResource() error = %v", err)
	}
	if res.NeedsInput() {
		t.Fatal("NeedsInput() = true after auto-retry, want false")
	}
	if len(res.Contents) != 1 {
		t.Fatalf("len(res.Contents) = %d, want 1", len(res.Contents))
	}
	if got := res.Contents[0].Text; got != "resource data" {
		t.Errorf("resource text = %q, want %q", got, "resource data")
	}
}

func TestMultiRoundTrip_ReadResource_ManualRetry(t *testing.T) {

	ctx := context.Background()

	srv := NewServer(testImpl, nil)
	srv.AddResource(&Resource{URI: "test://data", Name: "data"}, func(_ context.Context, req *ReadResourceRequest) (*ReadResourceResult, error) {
		if len(req.Params.InputResponses) == 0 {
			return &ReadResourceResult{
				InputRequests: InputRequestMap{"auth": &ElicitParams{Message: "Authenticate?"}},
				RequestState:  "resource-state",
			}, nil
		}
		return &ReadResourceResult{
			Contents: []*ResourceContents{{URI: "test://data", Text: "resource data"}},
		}, nil
	})

	conn := mustConnect(t, srv, &ClientOptions{
		MultiRoundTrip: &MultiRoundTripOptions{Disabled: true},
	})

	res, err := conn.ReadResource(ctx, &ReadResourceParams{URI: "test://data"})
	if err != nil {
		t.Fatalf("ReadResource() error = %v", err)
	}
	if !res.NeedsInput() {
		t.Fatal("NeedsInput() = false, want true")
	}
	if _, ok := res.InputRequests["auth"].(*ElicitParams); !ok {
		t.Fatalf("InputRequests[auth] type = %T, want *ElicitParams", res.InputRequests["auth"])
	}

	res, err = conn.ReadResource(ctx, &ReadResourceParams{
		URI:            "test://data",
		InputResponses: InputResponseMap{"auth": &ElicitResult{Action: "accept"}},
		RequestState:   res.RequestState,
	})
	if err != nil {
		t.Fatalf("ReadResource() follow-up error = %v", err)
	}
	if res.NeedsInput() {
		t.Fatal("NeedsInput() = true after follow-up, want false")
	}
	if len(res.Contents) != 1 {
		t.Fatalf("len(res.Contents) = %d, want 1", len(res.Contents))
	}
}

// TestSetMultiRoundTripRetryParams pins the properties the retry-request
// builder must uphold: the original params are never mutated, the copy
// carries the responses and state, the server-side rebuild preserves the
// request's concrete *ServerRequest[P] type (the receiving dispatch
// type-asserts on it) and its Extra, and an unrecognized params type is an
// explicit error. The server readResource case matters here because the
// end-to-end shim path cannot reach it (the read handler's nil-contents
// validation rejects input-required results for old-protocol clients).
func TestSetMultiRoundTripRetryParams(t *testing.T) {
	ss := &ServerSession{server: NewServer(testImpl, nil)}
	extra := &RequestExtra{}
	responses := InputResponseMap{"confirm": &ElicitResult{Action: "accept"}}

	// checkRetry asserts the returned params carry the retry fields while
	// the original params were left untouched.
	checkRetry := func(t *testing.T, orig, retry Params) {
		t.Helper()
		switch p := retry.(type) {
		case *CallToolParams:
			if len(p.InputResponses) != 1 || p.RequestState != "s1" {
				t.Errorf("retry params = %+v, want responses and state carried", p)
			}
		case *CallToolParamsRaw:
			if len(p.InputResponses) != 1 || p.RequestState != "s1" {
				t.Errorf("retry params = %+v, want responses and state carried", p)
			}
		case *GetPromptParams:
			if len(p.InputResponses) != 1 || p.RequestState != "s1" {
				t.Errorf("retry params = %+v, want responses and state carried", p)
			}
		case *ReadResourceParams:
			if len(p.InputResponses) != 1 || p.RequestState != "s1" {
				t.Errorf("retry params = %+v, want responses and state carried", p)
			}
		default:
			t.Errorf("retry params type = %T, want one of the multi-round-trip params types", p)
		}
		switch p := orig.(type) {
		case *CallToolParams:
			if p.InputResponses != nil || p.RequestState != "" {
				t.Errorf("original params mutated: %+v", p)
			}
		case *CallToolParamsRaw:
			if p.InputResponses != nil || p.RequestState != "" {
				t.Errorf("original params mutated: %+v", p)
			}
		case *GetPromptParams:
			if p.InputResponses != nil || p.RequestState != "" {
				t.Errorf("original params mutated: %+v", p)
			}
		case *ReadResourceParams:
			if p.InputResponses != nil || p.RequestState != "" {
				t.Errorf("original params mutated: %+v", p)
			}
		}
	}

	t.Run("server callTool", func(t *testing.T) {
		orig := &CallToolParamsRaw{Name: "act"}
		id := jsonrpc2.StringID("mrtr-id")
		req, err := setMultiRoundTripRetryParams(methodCallTool, &ServerRequest[*CallToolParamsRaw]{Session: ss, Params: orig, Extra: extra, ID: id}, responses, "s1")
		if err != nil {
			t.Fatalf("setMultiRoundTripRetryParams() error = %v", err)
		}
		got, ok := req.(*ServerRequest[*CallToolParamsRaw])
		if !ok {
			t.Fatalf("retry request type = %T, want *ServerRequest[*CallToolParamsRaw]", req)
		}
		if got.Extra != extra {
			t.Error("retry request lost Extra")
		}
		if got.GetID() != id {
			t.Errorf("retry request id = %v, want %v", got.GetID().Raw(), id.Raw())
		}
		checkRetry(t, orig, got.Params)
	})

	t.Run("server getPrompt", func(t *testing.T) {
		orig := &GetPromptParams{Name: "review"}
		req, err := setMultiRoundTripRetryParams(methodGetPrompt, &ServerRequest[*GetPromptParams]{Session: ss, Params: orig, Extra: extra}, responses, "s1")
		if err != nil {
			t.Fatalf("setMultiRoundTripRetryParams() error = %v", err)
		}
		got, ok := req.(*ServerRequest[*GetPromptParams])
		if !ok {
			t.Fatalf("retry request type = %T, want *ServerRequest[*GetPromptParams]", req)
		}
		if got.Extra != extra {
			t.Error("retry request lost Extra")
		}
		checkRetry(t, orig, got.Params)
	})

	t.Run("server readResource", func(t *testing.T) {
		orig := &ReadResourceParams{URI: "test://data"}
		req, err := setMultiRoundTripRetryParams(methodReadResource, &ServerRequest[*ReadResourceParams]{Session: ss, Params: orig, Extra: extra}, responses, "s1")
		if err != nil {
			t.Fatalf("setMultiRoundTripRetryParams() error = %v", err)
		}
		got, ok := req.(*ServerRequest[*ReadResourceParams])
		if !ok {
			t.Fatalf("retry request type = %T, want *ServerRequest[*ReadResourceParams]", req)
		}
		if got.Extra != extra {
			t.Error("retry request lost Extra")
		}
		checkRetry(t, orig, got.Params)
	})

	t.Run("client params", func(t *testing.T) {
		id := jsonrpc2.StringID("mrtr-client-id")
		for _, orig := range []Params{
			&CallToolParams{Name: "act"},
			&GetPromptParams{Name: "review"},
			&ReadResourceParams{URI: "test://data"},
		} {
			creq := newClientRequest[Params](nil, orig)
			creq.ID = id
			req, err := setMultiRoundTripRetryParams(methodCallTool, creq, responses, "s1")
			if err != nil {
				t.Fatalf("setMultiRoundTripRetryParams(%T) error = %v", orig, err)
			}
			got, ok := req.(*ClientRequest[Params])
			if !ok {
				t.Fatalf("retry request type = %T, want *ClientRequest[Params]", req)
			}
			if got.GetID() != id {
				t.Errorf("retry request id = %v, want %v", got.GetID().Raw(), id.Raw())
			}
			checkRetry(t, orig, got.Params)
		}
	})

	t.Run("unsupported params type", func(t *testing.T) {
		wrapped := wrappedCallToolParams{&CallToolParams{Name: "act"}}
		_, err := setMultiRoundTripRetryParams(methodCallTool, newClientRequest[Params](nil, wrapped), responses, "s1")
		if err == nil || !strings.Contains(err.Error(), "unsupported params type") {
			t.Fatalf("setMultiRoundTripRetryParams() error = %v, want unsupported params type error", err)
		}
	})
}

func TestClientSupportsMultiRoundTrip(t *testing.T) {
	tests := []struct {
		name  string
		state ServerSessionState
		want  bool
	}{
		{
			// A new-protocol call records its version before it is dispatched,
			// so a session with none recorded is read as legacy.
			name: "no handshake",
			want: false,
		},
		{
			name: "discover, new protocol",
			state: ServerSessionState{
				InitializeParams: &InitializeParams{ProtocolVersion: protocolVersion20260728},
			},
			want: true,
		},
		{
			name: "initialize, legacy version",
			state: ServerSessionState{
				InitializeParams:          &InitializeParams{ProtocolVersion: protocolVersion20251125},
				NegotiatedProtocolVersion: protocolVersion20251125,
			},
			want: false,
		},
		{
			// initialize is deprecated in protocolVersion20260728, so a client
			// asking for it there is negotiated down and must be served the
			// legacy interaction whatever it declared.
			name: "initialize, negotiated down",
			state: ServerSessionState{
				InitializeParams:          &InitializeParams{ProtocolVersion: protocolVersion20260728},
				NegotiatedProtocolVersion: protocolVersion20251125,
			},
			want: false,
		},
		{
			name: "stateless request, legacy version",
			state: ServerSessionState{
				InitializeParams: &InitializeParams{ProtocolVersion: protocolVersion20250618},
			},
			want: false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ss := &ServerSession{state: tt.state}
			if got := clientSupportsMultiRoundTrip(ss); got != tt.want {
				t.Errorf("clientSupportsMultiRoundTrip() = %t, want %t", got, tt.want)
			}
		})
	}
}

// TestMultiRoundTrip_NegotiatedDownFromNewProtocol asserts that a session
// negotiated down to protocolVersion20251125 gets elicitation/create, not an
// input-required result that its version does not define.
func TestMultiRoundTrip_NegotiatedDownFromNewProtocol(t *testing.T) {
	ctx := context.Background()

	srv := NewServer(testImpl, nil)
	srv.AddTool(
		&Tool{Name: "act", InputSchema: &jsonschema.Schema{Type: "object"}},
		func(ctx context.Context, req *CallToolRequest) (*CallToolResult, error) {
			if len(req.Params.InputResponses) == 0 {
				return &CallToolResult{
					InputRequests: InputRequestMap{"confirm": &ElicitParams{Message: "OK?"}},
					RequestState:  "state-1",
				}, nil
			}
			return &CallToolResult{Content: []Content{&TextContent{Text: "confirmed"}}}, nil
		},
	)

	ct, st := NewInMemoryTransports()
	ss, err := srv.Connect(ctx, st, nil)
	if err != nil {
		t.Fatalf("server.Connect() error = %v", err)
	}
	defer ss.Close()

	conn, err := ct.Connect(ctx)
	if err != nil {
		t.Fatalf("transport.Connect() error = %v", err)
	}
	defer conn.Close()

	write := func(msg jsonrpc.Message, err error) {
		t.Helper()
		if err != nil {
			t.Fatalf("building message: %v", err)
		}
		if err := conn.Write(ctx, msg); err != nil {
			t.Fatalf("conn.Write() error = %v", err)
		}
	}
	read := func() jsonrpc.Message {
		t.Helper()
		msg, err := conn.Read(ctx)
		if err != nil {
			t.Fatalf("conn.Read() error = %v", err)
		}
		return msg
	}

	write(jsonrpc2.NewCall(jsonrpc2.Int64ID(1), methodInitialize, &InitializeParams{
		ProtocolVersion: protocolVersion20260728,
		ClientInfo:      testImpl,
		Capabilities:    &ClientCapabilities{Elicitation: &ElicitationCapabilities{}},
	}))
	initResp, ok := read().(*jsonrpc2.Response)
	if !ok {
		t.Fatalf("initialize: got %T, want *jsonrpc2.Response", initResp)
	}
	if initResp.Error != nil {
		t.Fatalf("initialize failed: %v", initResp.Error)
	}
	var initRes InitializeResult
	if err := json.Unmarshal(initResp.Result, &initRes); err != nil {
		t.Fatalf("unmarshalling initialize result: %v", err)
	}
	if initRes.ProtocolVersion != protocolVersion20251125 {
		t.Fatalf("negotiated protocol version = %q, want %q", initRes.ProtocolVersion, protocolVersion20251125)
	}
	write(jsonrpc2.NewNotification(notificationInitialized, &InitializedParams{}))

	write(jsonrpc2.NewCall(jsonrpc2.Int64ID(2), methodCallTool, &CallToolParams{Name: "act"}))
	msg := read()
	elicitReq, ok := msg.(*jsonrpc2.Request)
	if !ok {
		resp := msg.(*jsonrpc2.Response)
		t.Fatalf("tools/call was answered without an %q request: result = %s, error = %v",
			methodElicit, resp.Result, resp.Error)
	}
	if elicitReq.Method != methodElicit {
		t.Fatalf("server request method = %q, want %q", elicitReq.Method, methodElicit)
	}
	write(jsonrpc2.NewResponse(elicitReq.ID, &ElicitResult{Action: "accept"}, nil))

	callResp, ok := read().(*jsonrpc2.Response)
	if !ok {
		t.Fatalf("tools/call: got %T, want *jsonrpc2.Response", callResp)
	}
	if callResp.Error != nil {
		t.Fatalf("tools/call failed: %v", callResp.Error)
	}
	var callRes CallToolResult
	if err := json.Unmarshal(callResp.Result, &callRes); err != nil {
		t.Fatalf("unmarshalling tools/call result: %v", err)
	}
	if len(callRes.Content) != 1 {
		t.Fatalf("len(result.Content) = %d, want 1", len(callRes.Content))
	}
	if got := callRes.Content[0].(*TextContent).Text; got != "confirmed" {
		t.Errorf("result text = %q, want %q", got, "confirmed")
	}
}

func mustConnect(t *testing.T, s *Server, clientOpts *ClientOptions) *ClientSession {
	t.Helper()

	st, ct := NewInMemoryTransports()
	ss, err := s.Connect(t.Context(), st, nil)
	if err != nil {
		t.Fatalf("server.Connect() error = %v", err)
	}
	t.Cleanup(func() {
		_ = ss.Close()
	})

	c := NewClient(testImpl, clientOpts)
	cs, err := c.Connect(t.Context(), ct, &ClientSessionOptions{ProtocolVersion: protocolVersion20260728})
	if err != nil {
		t.Fatalf("client.Connect() error = %v", err)
	}
	t.Cleanup(func() {
		_ = cs.Close()
	})
	return cs
}

// mustConnectOldProtocol is mustConnect for a client on a protocol version
// that predates multi-round-trip: the server-side shim, not the client
// middleware, fulfills input requests.
func mustConnectOldProtocol(t *testing.T, s *Server, clientOpts *ClientOptions) *ClientSession {
	t.Helper()

	st, ct := NewInMemoryTransports()
	ss, err := s.Connect(t.Context(), st, nil)
	if err != nil {
		t.Fatalf("server.Connect() error = %v", err)
	}
	t.Cleanup(func() {
		_ = ss.Close()
	})

	c := NewClient(testImpl, clientOpts)
	cs, err := c.Connect(t.Context(), ct, &ClientSessionOptions{ProtocolVersion: protocolVersion20251125})
	if err != nil {
		t.Fatalf("client.Connect() error = %v", err)
	}
	t.Cleanup(func() {
		_ = cs.Close()
	})
	return cs
}

// TestMultiRoundTrip_NilHandlerResult verifies that a sampling or elicitation handler
// returning (nil, nil) fails the request that needed it, rather than
// panicking in the client or sending a null result to the server.
func TestMultiRoundTrip_NilHandlerResult(t *testing.T) {
	sampling := &CreateMessageParams{
		Messages:  []*SamplingMessage{{Role: "user", Content: &TextContent{Text: "hi"}}},
		MaxTokens: 10,
	}
	nilElicit := func(context.Context, *ElicitRequest) (*ElicitResult, error) { return nil, nil }
	tests := []struct {
		name  string
		input InputRequest
		opts  *ClientOptions
	}{
		{
			name:  "CreateMessageHandler",
			input: sampling,
			opts: &ClientOptions{CreateMessageHandler: func(context.Context, *CreateMessageRequest) (*CreateMessageResult, error) {
				return nil, nil
			}},
		},
		{
			name:  "CreateMessageWithToolsHandler",
			input: sampling,
			opts: &ClientOptions{CreateMessageWithToolsHandler: func(context.Context, *CreateMessageWithToolsRequest) (*CreateMessageWithToolsResult, error) {
				return nil, nil
			}},
		},
		{
			name:  "ElicitationHandler form",
			input: &ElicitParams{Message: "OK?"},
			opts:  &ClientOptions{ElicitationHandler: nilElicit},
		},
		{
			name:  "ElicitationHandler url",
			input: &ElicitParams{Mode: "url", Message: "Sign in", URL: "https://example.com/login", ElicitationID: "e1"},
			opts: &ClientOptions{
				ElicitationHandler: nilElicit,
				Capabilities:       &ClientCapabilities{Elicitation: &ElicitationCapabilities{URL: &URLElicitationCapabilities{}}},
			},
		},
	}
	connections := []struct {
		version string
		connect func(*testing.T, *Server, *ClientOptions) *ClientSession
	}{
		{protocolVersion20260728, mustConnect},
		{protocolVersion20251125, mustConnectOldProtocol},
	}
	for _, tt := range tests {
		t.Run(tt.name+" error code", func(t *testing.T) {
			c := NewClient(testImpl, tt.opts)
			var err error
			switch input := tt.input.(type) {
			case *CreateMessageParams:
				_, err = c.createMessage(t.Context(), &CreateMessageWithToolsRequest{Params: createMessageParamsToWithTools(input)})
			case *ElicitParams:
				_, err = c.elicit(t.Context(), &ElicitRequest{Params: input})
			default:
				t.Fatalf("unexpected input type %T", input)
			}
			if code := errorCode(err); code != jsonrpc.CodeInternalError {
				t.Errorf("got error %v (code %d), want code %d", err, code, jsonrpc.CodeInternalError)
			}
			if !errors.Is(err, jsonrpc2.ErrInternal) {
				t.Errorf("got error %v, want it to wrap jsonrpc2.ErrInternal", err)
			}
		})
		for _, conn := range connections {
			t.Run(tt.name+" "+conn.version, func(t *testing.T) {
				srv := NewServer(testImpl, nil)
				AddTool(srv, &Tool{Name: "ask"}, func(ctx context.Context, req *CallToolRequest, _ struct{}) (*CallToolResult, any, error) {
					if len(req.Params.InputResponses) == 0 {
						return &CallToolResult{InputRequests: InputRequestMap{"q": tt.input}}, nil, nil
					}
					return &CallToolResult{Content: []Content{&TextContent{Text: fmt.Sprintf("got %v", req.Params.InputResponses)}}}, nil, nil
				})
				cs := conn.connect(t, srv, tt.opts)
				res, err := cs.CallTool(t.Context(), &CallToolParams{Name: "ask"})
				if err == nil {
					t.Fatalf("CallTool succeeded with %+v, want an error", res)
				}
				if want := "returned a nil result"; !strings.Contains(err.Error(), want) {
					t.Errorf("CallTool error = %v, want it to mention %q", err, want)
				}
				if code := errorCode(err); code != jsonrpc.CodeInternalError {
					t.Errorf("CallTool error = %v (code %d), want code %d", err, code, jsonrpc.CodeInternalError)
				}
			})
		}
	}
}

// gatedResourceServer returns a server whose "test://gated" resource asks for
// an elicitation before it reveals its contents, and whose "test://plain"
// resource answers at once. Every result is marked cacheable for a minute.
// handlerCalls counts invocations of the gated handler.
func gatedResourceServer(handlerCalls *atomic.Int32) *Server {
	srv := NewServer(testImpl, &ServerOptions{
		SetCacheable: func(_ context.Context, _ Request, c *Cacheable) {
			c.TTLMs = 60_000
			c.CacheScope = "private"
		},
	})
	srv.AddResource(&Resource{URI: "test://gated", Name: "gated"}, func(_ context.Context, req *ReadResourceRequest) (*ReadResourceResult, error) {
		handlerCalls.Add(1)
		if len(req.Params.InputResponses) == 0 {
			return &ReadResourceResult{
				InputRequests: InputRequestMap{"confirm": &ElicitParams{Message: "Reveal the document?"}},
				RequestState:  "gated-state",
			}, nil
		}
		return &ReadResourceResult{
			Contents: []*ResourceContents{{URI: req.Params.URI, Text: "the document"}},
		}, nil
	})
	srv.AddResource(&Resource{URI: "test://plain", Name: "plain"}, func(_ context.Context, req *ReadResourceRequest) (*ReadResourceResult, error) {
		return &ReadResourceResult{
			Contents: []*ResourceContents{{URI: req.Params.URI, Text: "plain"}},
		}, nil
	})
	return srv
}

// TestMultiRoundTrip_ReadResource_RetryResultNotCached verifies that a
// resources/read result produced by an automatic multi round-trip retry is
// not cached: the caching specification says results of requests carrying
// inputResponses or requestState MUST NOT be cached, because they depend on
// inputs that are not part of the cache key. A second read of the same URI
// must therefore go back to the server and ask the user again, while a
// resource that needed no input stays cached.
func TestMultiRoundTrip_ReadResource_RetryResultNotCached(t *testing.T) {
	ctx := context.Background()
	var handlerCalls, elicitations atomic.Int32
	cs := mustConnect(t, gatedResourceServer(&handlerCalls), &ClientOptions{
		ElicitationHandler: func(_ context.Context, _ *ElicitRequest) (*ElicitResult, error) {
			elicitations.Add(1)
			return &ElicitResult{Action: "accept"}, nil
		},
	})

	for i := 1; i <= 2; i++ {
		res, err := cs.ReadResource(ctx, &ReadResourceParams{URI: "test://gated"})
		if err != nil {
			t.Fatalf("read %d: ReadResource() error = %v", i, err)
		}
		if len(res.Contents) != 1 || res.Contents[0].Text != "the document" {
			t.Fatalf("read %d: Contents = %+v, want the document", i, res.Contents)
		}
		// Each read is one input-required round plus one retry.
		if got, want := handlerCalls.Load(), int32(2*i); got != want {
			t.Errorf("read %d: handler calls = %d, want %d", i, got, want)
		}
		if got, want := elicitations.Load(), int32(i); got != want {
			t.Errorf("read %d: elicitations = %d, want %d; the retry result was served from the cache", i, got, want)
		}
	}

	// A result that needed no input is cacheable, so the second read of the
	// plain resource is served without a round trip.
	first, err := cs.ReadResource(ctx, &ReadResourceParams{URI: "test://plain"})
	if err != nil {
		t.Fatal(err)
	}
	second, err := cs.ReadResource(ctx, &ReadResourceParams{URI: "test://plain"})
	if err != nil {
		t.Fatal(err)
	}
	if first != second {
		t.Error("second read of test://plain was not served from the cache")
	}
}

// TestMultiRoundTrip_ReadResource_ManualRetryBypassesCache covers the
// caller-driven retry loop. An input-required result is not cacheable, the
// retry request carries parameters the cache key does not include and so
// must reach the server, and the retry's result must not be cached either.
func TestMultiRoundTrip_ReadResource_ManualRetryBypassesCache(t *testing.T) {
	ctx := context.Background()
	var handlerCalls atomic.Int32
	cs := mustConnect(t, gatedResourceServer(&handlerCalls), &ClientOptions{
		MultiRoundTrip: &MultiRoundTripOptions{Disabled: true},
	})

	interim, err := cs.ReadResource(ctx, &ReadResourceParams{URI: "test://gated"})
	if err != nil {
		t.Fatalf("ReadResource() error = %v", err)
	}
	if !interim.NeedsInput() {
		t.Fatal("NeedsInput() = false, want true")
	}

	res, err := cs.ReadResource(ctx, &ReadResourceParams{
		URI:            "test://gated",
		InputResponses: InputResponseMap{"confirm": &ElicitResult{Action: "accept"}},
		RequestState:   interim.RequestState,
	})
	if err != nil {
		t.Fatalf("ReadResource() retry error = %v", err)
	}
	if res.NeedsInput() {
		t.Fatal("retry: NeedsInput() = true, want false; the interim result was served from the cache")
	}
	if len(res.Contents) != 1 {
		t.Fatalf("retry: len(Contents) = %d, want 1", len(res.Contents))
	}
	if got := handlerCalls.Load(); got != 2 {
		t.Errorf("handler calls after the retry = %d, want 2", got)
	}

	// A fresh read must start the gate over instead of reusing the retry's
	// contents.
	again, err := cs.ReadResource(ctx, &ReadResourceParams{URI: "test://gated"})
	if err != nil {
		t.Fatalf("ReadResource() after retry error = %v", err)
	}
	if !again.NeedsInput() {
		t.Error("read after the retry: NeedsInput() = false, want true; the retry result was cached")
	}
	if got := handlerCalls.Load(); got != 3 {
		t.Errorf("handler calls after the third read = %d, want 3", got)
	}
}
