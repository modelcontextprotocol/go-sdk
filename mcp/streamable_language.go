// Copyright 2025 The Go MCP SDK Authors. All rights reserved.
// Use of this source code is governed by the license
// that can be found in the LICENSE file.

package mcp

import (
	"errors"
	"net/http"
	"strings"

	"github.com/modelcontextprotocol/go-sdk/jsonrpc"
)

const (
	acceptLanguageHeader  = "Accept-Language"
	contentLanguageHeader = "Content-Language"
)

func combinedLanguageHeader(header http.Header, name string) (string, bool) {
	lines := header.Values(name)
	if len(lines) == 0 {
		return "", false
	}
	var value strings.Builder
	for i, line := range lines {
		if i != 0 {
			value.WriteString(", ")
		}
		value.WriteString(strings.Trim(line, " \t"))
	}
	return value.String(), true
}

func requestLanguage(msg *jsonrpc.Request) (string, bool) {
	return languageMetaValue(msg.Params, MetaKeyAcceptLanguage)
}

func messageContentLanguage(msg jsonrpc.Message) (string, bool) {
	switch msg := msg.(type) {
	case *jsonrpc.Request:
		return languageMetaValue(msg.Params, MetaKeyContentLanguage)
	case *jsonrpc.Response:
		if msg.Error == nil {
			return languageMetaValue(msg.Result, MetaKeyContentLanguage)
		}
		var wireErr *jsonrpc.Error
		if errors.As(msg.Error, &wireErr) {
			return languageMetaValue(wireErr.Data, MetaKeyContentLanguage)
		}
	}
	return "", false
}

func languageMetaValue(data []byte, key string) (string, bool) {
	value, ok := extractRequestMeta(data)[key].(string)
	return value, ok
}

func checkResponseLanguage(header http.Header, msg jsonrpc.Message) error {
	if headerValue, present := combinedLanguageHeader(header, contentLanguageHeader); present {
		if canonical, ok := messageContentLanguage(msg); ok && headerValue != canonical {
			return errors.New("Content-Language header does not match response contentLanguage metadata")
		}
	}
	return nil
}

// HTTP strips surrounding whitespace from a field line, and field values
// cannot contain control characters other than internal tabs.
func canMirrorLanguage(value string) bool {
	if strings.Trim(value, " \t") != value {
		return false
	}
	for i := range len(value) {
		if b := value[i]; (b < ' ' && b != '\t') || b == 0x7f {
			return false
		}
	}
	return true
}
