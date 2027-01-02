// Copyright 2026 The Go MCP SDK Authors. All rights reserved.
// Use of this source code is governed by the license
// that can be found in the LICENSE file.

package jsonrpc2

import (
	"encoding/json"
	"errors"
	"reflect"
	"testing"
)

// encodeGeneric is EncodeMessage without the shortcut for results.
func encodeGeneric(t *testing.T, msg Message) []byte {
	t.Helper()
	wire := wireCombined{VersionTag: wireVersion}
	msg.marshal(&wire)
	data, err := jsonMarshal(&wire)
	if err != nil {
		t.Fatal(err)
	}
	return data
}

// newResponse is NewResponse that fails the test on an error.
func newResponse(t *testing.T, id ID, result any) *Response {
	t.Helper()
	resp, err := NewResponse(id, result, nil)
	if err != nil {
		t.Fatal(err)
	}
	return resp
}

func TestEncodeMessageResult(t *testing.T) {
	type plain struct {
		A int `json:"a"`
	}
	// want is empty when EncodeMessage must fall back to the generic encoding.
	for _, tc := range []struct {
		name string
		resp func(*testing.T) *Response
		want string
	}{
		{"int id", func(t *testing.T) *Response { return newResponse(t, Int64ID(7), rawMarshaler(`{"a":1}`)) }, `{"jsonrpc":"2.0","id":7,"result":{"a":1}}`},
		{"string id", func(t *testing.T) *Response { return newResponse(t, StringID(`a"<&>`), rawMarshaler(`[1,"x"]`)) }, `{"jsonrpc":"2.0","id":"a\"<&>","result":[1,"x"]}`},
		{"escapes kept", func(t *testing.T) *Response { return newResponse(t, Int64ID(1), rawMarshaler(`{"t":"a\"b\\c<d é"}`)) }, `{"jsonrpc":"2.0","id":1,"result":{"t":"a\"b\\c<d é"}}`},
		{"spaces and tabs kept", func(t *testing.T) *Response { return newResponse(t, Int64ID(1), rawMarshaler("{ \"a\":\t1 }")) }, "{\"jsonrpc\":\"2.0\",\"id\":1,\"result\":{ \"a\":\t1 }}"},
		{"raw U+2028 kept", func(t *testing.T) *Response { return newResponse(t, Int64ID(1), rawMarshaler("{\"t\":\"a\u2028b\"}")) }, "{\"jsonrpc\":\"2.0\",\"id\":1,\"result\":{\"t\":\"a\u2028b\"}}"},
		{"scalar", func(t *testing.T) *Response { return newResponse(t, Int64ID(1), rawMarshaler(`null`)) }, `{"jsonrpc":"2.0","id":1,"result":null}`},
		{"newline", func(t *testing.T) *Response { return newResponse(t, Int64ID(1), rawMarshaler("{\n  \"a\": 1\n}")) }, ""},
		{"carriage return", func(t *testing.T) *Response { return newResponse(t, Int64ID(1), rawMarshaler("{\r\"a\":1}")) }, ""},
		{"struct", func(t *testing.T) *Response { return newResponse(t, Int64ID(1), plain{A: 1}) }, ""},
		{"raw message", func(t *testing.T) *Response { return newResponse(t, Int64ID(1), json.RawMessage(`{"a":1}`)) }, ""},
		{"result replaced", func(t *testing.T) *Response {
			resp := newResponse(t, Int64ID(1), rawMarshaler(`{"a":1}`))
			resp.Result = json.RawMessage("{\n  \"a\": 1\n}")
			return resp
		}, ""},
		{"result resliced", func(t *testing.T) *Response {
			resp := newResponse(t, Int64ID(1), rawMarshaler(`[1,2] `))
			resp.Result = resp.Result[:5]
			return resp
		}, ""},
		{"copy with result replaced", func(t *testing.T) *Response {
			c := *newResponse(t, Int64ID(1), rawMarshaler(`{"a":1}`))
			c.Result = json.RawMessage(`{ "b": 2 }`)
			return &c
		}, ""},
		{"built by hand", func(*testing.T) *Response { return &Response{ID: Int64ID(1), Result: json.RawMessage("{ \"a\": 1 }")} }, ""},
		{"error", func(*testing.T) *Response { return &Response{ID: Int64ID(1), Error: errors.New("boom")} }, ""},
		{"no id", func(t *testing.T) *Response { return newResponse(t, ID{}, rawMarshaler(`{}`)) }, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			resp := tc.resp(t)
			got, err := EncodeMessage(resp)
			if err != nil {
				t.Fatal(err)
			}
			want := tc.want
			if want == "" {
				want = string(encodeGeneric(t, resp))
			}
			if string(got) != want {
				t.Errorf("EncodeMessage = %s\nwant           %s", got, want)
			}
			if _, ok := encodeResult(resp); ok != (tc.want != "") {
				t.Errorf("encodeResult took the shortcut = %v, want %v", ok, tc.want != "")
			}
		})
	}
	if _, err := EncodeMessage(&Response{ID: Int64ID(1), Result: json.RawMessage(`{"a":`)}); err == nil {
		t.Error("EncodeMessage accepted an invalid result")
	}
}

type rawMarshaler string

func (m rawMarshaler) MarshalJSON() ([]byte, error) { return []byte(m), nil }

type failingMarshaler struct{}

func (failingMarshaler) MarshalJSON() ([]byte, error) { return nil, errors.New("boom") }

func TestMarshalToRawMarshaler(t *testing.T) {
	// want is empty when marshalToRaw must fall back to the generic encoding.
	for _, tc := range []struct {
		name string
		obj  rawMarshaler
		want string
	}{
		{"compact", `{"a":[1,2],"b":"x y"}`, `{"a":[1,2],"b":"x y"}`},
		{"spaces kept", `{"a": 1}`, `{"a": 1}`},
		{"raw U+2028 kept", "{\"t\":\"a\u2028b\"}", "{\"t\":\"a\u2028b\"}"},
		{"newline", "{\n  \"a\": 1\n}", ""},
		{"newline with raw U+2029", "{\"t\":\n\"a\u2029b\"}", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := marshalToRaw(tc.obj)
			if err != nil {
				t.Fatal(err)
			}
			want := tc.want
			if want == "" {
				generic, err := jsonMarshal(tc.obj)
				if err != nil {
					t.Fatal(err)
				}
				want = string(generic)
			}
			if string(got) != want {
				t.Errorf("marshalToRaw = %s, want %s", got, want)
			}
		})
	}

	if _, err := marshalToRaw(rawMarshaler(`{"a":`)); err == nil {
		t.Error("marshalToRaw accepted invalid JSON from a Marshaler")
	}
	_, err := marshalToRaw(rawMarshaler("{\"a\": "))
	if merr, ok := errors.AsType[*json.MarshalerError](err); !ok || merr.Type != reflect.TypeFor[rawMarshaler]() {
		t.Errorf("marshalToRaw error = %v, want a *json.MarshalerError for rawMarshaler", err)
	}
	_, err = marshalToRaw(failingMarshaler{})
	if _, ok := errors.AsType[*json.MarshalerError](err); !ok {
		t.Errorf("marshalToRaw error = %v, want a *json.MarshalerError", err)
	}
}

type countingMarshaler struct {
	data  string
	calls *int
}

func (m countingMarshaler) MarshalJSON() ([]byte, error) {
	*m.calls++
	return []byte(m.data), nil
}

func TestMarshalToRawCallsMarshalJSONOnce(t *testing.T) {
	for _, data := range []string{`{"a":1}`, "{\n  \"a\": 1\n}"} {
		var calls int
		if _, err := marshalToRaw(countingMarshaler{data, &calls}); err != nil {
			t.Fatal(err)
		}
		if calls != 1 {
			t.Errorf("marshalToRaw(%q) called MarshalJSON %d times, want 1", data, calls)
		}
	}
}

type ptrMarshaler struct{ v int }

func (m *ptrMarshaler) MarshalJSON() ([]byte, error) { return json.Marshal(m.v) }

func TestMarshalToRawNilPointerMarshaler(t *testing.T) {
	for _, obj := range []any{(*ptrMarshaler)(nil), (*json.RawMessage)(nil)} {
		got, err := marshalToRaw(obj)
		if err != nil {
			t.Fatalf("marshalToRaw(%T(nil)): %v", obj, err)
		}
		if string(got) != "null" {
			t.Errorf("marshalToRaw(%T(nil)) = %s, want null", obj, got)
		}
	}
}

type nilMarshaler struct{}

func (nilMarshaler) MarshalJSON() ([]byte, error) { return nil, nil }

func TestMarshalToRawEmptyMarshalerOutput(t *testing.T) {
	for _, obj := range []any{rawMarshaler(""), nilMarshaler{}} {
		_, err := marshalToRaw(obj)
		if merr, ok := errors.AsType[*json.MarshalerError](err); !ok || merr.Type != reflect.TypeOf(obj) {
			t.Errorf("marshalToRaw(%T) error = %v, want a *json.MarshalerError for it", obj, err)
		}
	}
}

func TestEncodeMessageResultLeavesRoomForNewline(t *testing.T) {
	data, err := EncodeMessage(newResponse(t, Int64ID(1), rawMarshaler(`{"a":1}`)))
	if err != nil {
		t.Fatal(err)
	}
	// The stdio transport appends '\n'; without room it copies the message again.
	if cap(data) == len(data) {
		t.Errorf("EncodeMessage returned no spare capacity (len = cap = %d)", len(data))
	}
}

func TestMarshalToRawDoesNotShareMemory(t *testing.T) {
	buf := []byte(`{"a":1}`)
	n, err := NewNotification("m", json.RawMessage(buf))
	if err != nil {
		t.Fatal(err)
	}
	copy(buf, `{"b":2}`)
	if got := string(n.Params); got != `{"a":1}` {
		t.Errorf("Params changed with the caller's buffer: %s", got)
	}
}
