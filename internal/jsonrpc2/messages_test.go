// Copyright 2026 The Go MCP SDK Authors. All rights reserved.
// Use of this source code is governed by an MIT-style
// license that can be found in the LICENSE file.

package jsonrpc2

import (
	"encoding/json"
	"errors"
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

func TestEncodeMessageResultMatchesTheGenericEncoding(t *testing.T) {
	for _, tc := range []struct {
		name     string
		resp     *Response
		shortcut bool
	}{
		{"int id", &Response{ID: Int64ID(7), Result: json.RawMessage(`{"a":1}`)}, true},
		{"string id", &Response{ID: StringID(`a"<&>`), Result: json.RawMessage(`[1,"x"]`)}, true},
		{"escapes kept", &Response{ID: Int64ID(1), Result: json.RawMessage(`{"t":"a\"b\\c<d é"}`)}, true},
		{"whitespace in strings", &Response{ID: Int64ID(1), Result: json.RawMessage(`{"t":"a b\tc"}`)}, true},
		{"scalar", &Response{ID: Int64ID(1), Result: json.RawMessage(`null`)}, true},
		{"indented result", &Response{ID: Int64ID(1), Result: json.RawMessage("{\n  \"a\": 1\n}")}, false},
		{"error", &Response{ID: Int64ID(1), Error: errors.New("boom")}, false},
		{"no id", &Response{Result: json.RawMessage(`{}`)}, false},
		{"no result", &Response{ID: Int64ID(1)}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := EncodeMessage(tc.resp)
			if err != nil {
				t.Fatal(err)
			}
			if want := encodeGeneric(t, tc.resp); string(got) != string(want) {
				t.Errorf("EncodeMessage = %s\nwant           %s", got, want)
			}
			if _, ok := encodeResult(tc.resp); ok != tc.shortcut {
				t.Errorf("encodeResult took the shortcut = %v, want %v", ok, tc.shortcut)
			}
		})
	}
}

type rawMarshaler string

func (m rawMarshaler) MarshalJSON() ([]byte, error) { return []byte(m), nil }

type failingMarshaler struct{}

func (failingMarshaler) MarshalJSON() ([]byte, error) { return nil, errors.New("boom") }

func TestMarshalToRawMarshalerMatchesTheGenericEncoding(t *testing.T) {
	for _, tc := range []struct {
		name string
		obj  rawMarshaler
		want string
	}{
		{"compact", `{"a":[1,2],"b":"x y"}`, `{"a":[1,2],"b":"x y"}`},
		{"indented", "{\n  \"a\": 1\n}", `{"a":1}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := marshalToRaw(tc.obj)
			if err != nil {
				t.Fatal(err)
			}
			want, err := jsonMarshal(tc.obj)
			if err != nil {
				t.Fatal(err)
			}
			if string(got) != tc.want || string(got) != string(want) {
				t.Errorf("marshalToRaw = %s, want %s (generic: %s)", got, tc.want, want)
			}
		})
	}

	if _, err := marshalToRaw(rawMarshaler(`{"a":`)); err == nil {
		t.Error("marshalToRaw accepted invalid JSON from a Marshaler")
	}
	_, err := marshalToRaw(failingMarshaler{})
	if _, ok := errors.AsType[*json.MarshalerError](err); !ok {
		t.Errorf("marshalToRaw error = %v, want a *json.MarshalerError", err)
	}
}
