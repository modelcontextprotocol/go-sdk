// Copyright 2018 The Go MCP SDK Authors. All rights reserved.
// Use of this source code is governed by an MIT-style
// license that can be found in the LICENSE file.

package jsonrpc2

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"reflect"

	internaljson "github.com/modelcontextprotocol/go-sdk/internal/json"
)

// ID is a Request identifier, which is defined by the spec to be a string, integer, or null.
// https://www.jsonrpc.org/specification#request_object
type ID struct {
	value any
}

// MakeID coerces the given Go value to an ID. The value should be the JSON
// decoding of a Request identifier: nil, float64, json.Number, or string.
// Decoding with json.Number keeps integer IDs above 2^53 exact; a json.Number
// must be an integer literal in the int64 range.
//
// Returns an error if the value type was not a valid Request ID type.
//
// TODO: ID can't be a json.Marshaler/Unmarshaler, because we want to omitzero.
// Simplify this package by making ID json serializable once we can rely on
// omitzero.
func MakeID(v any) (ID, error) {
	switch v := v.(type) {
	case nil:
		return ID{}, nil
	case float64:
		return Int64ID(int64(v)), nil
	case json.Number:
		if i, err := v.Int64(); err == nil {
			return Int64ID(i), nil
		}
		// Fallback to maintain backward compatibility
		if f, err := v.Float64(); err == nil {
			return Int64ID(int64(f)), nil
		}
		return ID{}, fmt.Errorf("%w: invalid numeric ID %q", ErrParse, v)
	case string:
		return StringID(v), nil
	}
	return ID{}, fmt.Errorf("%w: invalid ID type %T", ErrParse, v)
}

// Message is the interface to all jsonrpc2 message types.
// They share no common functionality, but are a closed set of concrete types
// that are allowed to implement this interface. The message types are *Request
// and *Response.
type Message interface {
	// marshal builds the wire form from the API form.
	// It is private, which makes the set of Message implementations closed.
	marshal(to *wireCombined)
}

// Request is a Message sent to a peer to request behavior.
// If it has an ID it is a call, otherwise it is a notification.
type Request struct {
	// ID of this request, used to tie the Response back to the request.
	// This will be nil for notifications.
	ID ID
	// Method is a string containing the method name to invoke.
	Method string
	// Params is either a struct or an array with the parameters of the method.
	Params json.RawMessage
	// Extra is additional information that does not appear on the wire. It can be
	// used to pass information from the application to the underlying transport.
	Extra any
}

// Response is a Message used as a reply to a call Request.
// It will have the same ID as the call it is a response to.
type Response struct {
	// result is the content of the response.
	Result json.RawMessage
	// err is set only if the call failed.
	Error error
	// id of the request this is a response to.
	ID ID
	// Extra is additional information that does not appear on the wire. It can be
	// used to pass information from the underlying transport to the application.
	Extra any
	// wireResult is Result as NewResponse took it from MarshalJSON and
	// validForWire accepted it. EncodeMessage writes Result as is only while
	// Result is still this slice.
	wireResult json.RawMessage
}

// StringID creates a new string request identifier.
func StringID(s string) ID { return ID{value: s} }

// Int64ID creates a new integer request identifier.
func Int64ID(i int64) ID { return ID{value: i} }

// IsValid returns true if the ID is a valid identifier.
// The default value for ID will return false.
func (id ID) IsValid() bool { return id.value != nil }

// Raw returns the underlying value of the ID.
func (id ID) Raw() any { return id.value }

// NewNotification constructs a new Notification message for the supplied
// method and parameters.
func NewNotification(method string, params any) (*Request, error) {
	p, merr := marshalToRaw(params)
	return &Request{Method: method, Params: p}, merr
}

// NewCall constructs a new Call message for the supplied ID, method and
// parameters.
func NewCall(id ID, method string, params any) (*Request, error) {
	p, merr := marshalToRaw(params)
	return &Request{ID: id, Method: method, Params: p}, merr
}

func (msg *Request) IsCall() bool { return msg.ID.IsValid() }

func (msg *Request) marshal(to *wireCombined) {
	to.ID = msg.ID.value
	to.Method = msg.Method
	to.Params = msg.Params
}

// NewResponse constructs a new Response message that is a reply to the
// supplied. If err is set result may be ignored.
func NewResponse(id ID, result any, rerr error) (*Response, error) {
	r, forWire, merr := marshalResult(result)
	resp := &Response{ID: id, Result: r, Error: rerr}
	if forWire {
		resp.wireResult = r
	}
	return resp, merr
}

func (msg *Response) marshal(to *wireCombined) {
	to.ID = msg.ID.value
	to.Error = toWireError(msg.Error)
	to.Result = msg.Result
}

func toWireError(err error) *WireError {
	if err == nil {
		// no error, the response is complete
		return nil
	}
	if err, ok := err.(*WireError); ok {
		// already a wire error, just use it
		return err
	}
	result := &WireError{Message: err.Error()}
	var wrapped *WireError
	if errors.As(err, &wrapped) {
		// if we wrapped a wire error, keep the code and data from the wrapped
		// error but the message from the outer error
		result.Code = wrapped.Code
		result.Data = wrapped.Data
	}
	return result
}

func EncodeMessage(msg Message) ([]byte, error) {
	if resp, ok := msg.(*Response); ok {
		if data, ok := encodeResult(resp); ok {
			return data, nil
		}
	}
	wire := wireCombined{VersionTag: wireVersion}
	msg.marshal(&wire)
	data, err := jsonMarshal(&wire)
	if err != nil {
		return nil, fmt.Errorf("marshaling jsonrpc message: %w", err)
	}
	return data, nil
}

// EncodeIndent is like EncodeMessage, but honors indents.
// TODO(rfindley): refactor so that this concern is handled independently.
// Perhaps we should pass in a json.Encoder?
func EncodeIndent(msg Message, prefix, indent string) ([]byte, error) {
	wire := wireCombined{VersionTag: wireVersion}
	msg.marshal(&wire)
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	enc.SetIndent(prefix, indent)
	if err := enc.Encode(&wire); err != nil {
		return nil, fmt.Errorf("marshaling jsonrpc message: %w", err)
	}
	return bytes.TrimRight(buf.Bytes(), "\n"), nil
}

// wireDecode is the decode form of [wireCombined]. Method is a [json.RawMessage]
// so we can tell whether the "method" key was present on the wire, including
// when its value is the empty string (see go-sdk#976).
type wireDecode struct {
	VersionTag string          `json:"jsonrpc"`
	ID         json.RawMessage `json:"id,omitempty"`
	Method     json.RawMessage `json:"method"`
	Params     json.RawMessage `json:"params,omitempty"`
	Result     json.RawMessage `json:"result,omitempty"`
	Error      *WireError      `json:"error,omitempty"`
}

func DecodeMessage(data []byte) (Message, error) {
	msg := wireDecode{}
	if err := internaljson.Unmarshal(data, &msg); err != nil {
		return nil, fmt.Errorf("unmarshaling jsonrpc message: %w", err)
	}
	if msg.VersionTag != wireVersion {
		return nil, fmt.Errorf("invalid message version tag %q; expected %q", msg.VersionTag, wireVersion)
	}
	var id ID
	if len(msg.ID) > 0 {
		// UseNumber keeps a numeric ID exact (see MakeID).
		var rawID any
		if err := internaljson.UnmarshalUseNumber(msg.ID, &rawID); err != nil {
			return nil, fmt.Errorf("unmarshaling jsonrpc message: %w", err)
		}
		var err error
		id, err = MakeID(rawID)
		if err != nil {
			return nil, err
		}
	}
	if len(msg.Method) > 0 {
		// The "method" key was present. Decode its value (including "").
		var method string
		if err := internaljson.Unmarshal(msg.Method, &method); err != nil {
			return nil, fmt.Errorf("unmarshaling jsonrpc message: %w", err)
		}
		return &Request{
			Method: method,
			ID:     id,
			Params: msg.Params,
		}, nil
	}
	// no method key, should be a response
	if !id.IsValid() {
		// Allow error-only responses with an omitted ID.
		if len(msg.ID) > 0 || msg.Error == nil || len(msg.Result) > 0 {
			return nil, ErrInvalidRequest
		}
	}
	resp := &Response{
		ID:     id,
		Result: msg.Result,
	}
	// we have to check if msg.Error is nil to avoid a typed error
	if msg.Error != nil {
		resp.Error = msg.Error
	}
	return resp, nil
}

func marshalToRaw(obj any) (json.RawMessage, error) {
	data, _, err := marshalResult(obj)
	return data, err
}

// marshalResult is marshalToRaw that also reports whether the output is a
// MarshalJSON output used as is, which EncodeMessage can then write as is.
func marshalResult(obj any) (json.RawMessage, bool, error) {
	if obj == nil {
		return nil, false, nil
	}
	// Use a Marshaler's output as is, to save a copy of a large result.
	// The encoder writes null for a nil pointer, so leave those to it, and
	// a json.RawMessage is the caller's buffer, so let the encoder copy it.
	v := reflect.ValueOf(obj)
	m, ok := obj.(json.Marshaler)
	switch obj.(type) {
	case json.RawMessage, *json.RawMessage:
		ok = false
	}
	if ok && (v.Kind() != reflect.Pointer || !v.IsNil()) {
		data, err := m.MarshalJSON()
		if err != nil {
			return nil, false, &json.MarshalerError{Type: reflect.TypeOf(obj), Err: err}
		}
		if validForWire(data) {
			return json.RawMessage(data), true, nil
		}
		// A nil RawMessage encodes as null; keep empty output an error.
		if data == nil {
			data = []byte{}
		}
		// Re-encode data instead of obj, so MarshalJSON is not called again.
		data, err = jsonMarshal(json.RawMessage(data))
		if err != nil {
			if merr, ok := errors.AsType[*json.MarshalerError](err); ok {
				err = merr.Err
			}
			return nil, false, &json.MarshalerError{Type: reflect.TypeOf(obj), Err: err}
		}
		return json.RawMessage(data), false, nil
	}
	data, err := jsonMarshal(obj)
	if err != nil {
		return nil, false, err
	}
	return json.RawMessage(data), false, nil
}

// jsonMarshal marshals obj to JSON like json.Marshal but without HTML escaping.
func jsonMarshal(obj any) ([]byte, error) {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(obj); err != nil {
		return nil, err
	}
	// json.Encoder.Encode adds a trailing newline. Trim it to be consistent with json.Marshal.
	return bytes.TrimRight(buf.Bytes(), "\n"), nil
}

// encodeResult writes the envelope around a result that NewResponse took
// from MarshalJSON as is, so a large result is not copied again. Other
// results keep the generic encoding. It reports false when the caller must
// encode.
func encodeResult(resp *Response) ([]byte, bool) {
	if !sameSlice(resp.Result, resp.wireResult) || resp.Error != nil || resp.ID.value == nil {
		return nil, false
	}
	id, err := jsonMarshal(resp.ID.value)
	if err != nil {
		return nil, false
	}
	const head, sep, tail = `{"jsonrpc":"` + wireVersion + `","id":`, `,"result":`, `}`
	// The extra byte lets the stdio transport append '\n' without a copy.
	size := len(head) + len(id) + len(sep) + len(tail) + 1
	if len(resp.Result) > math.MaxInt-size {
		return nil, false
	}
	data := make([]byte, 0, size+len(resp.Result))
	data = append(data, head...)
	data = append(data, id...)
	data = append(data, sep...)
	data = append(data, resp.Result...)
	data = append(data, tail...)
	return data, true
}

// sameSlice reports whether a and b are the same non-empty slice, so a
// Result that was replaced after NewResponse is checked again.
func sameSlice(a, b json.RawMessage) bool {
	return len(a) > 0 && len(a) == len(b) && &a[0] == &b[0]
}

// validForWire reports whether data is valid JSON with no line break, which
// would split a message on stdio. Strings cannot hold a raw line break.
func validForWire(data []byte) bool {
	return bytes.IndexByte(data, '\n') < 0 && bytes.IndexByte(data, '\r') < 0 && json.Valid(data)
}
