// Copyright 2026 The Go MCP SDK Authors. All rights reserved.
// Use of this source code is governed by the license
// that can be found in the LICENSE file.

package authutil

import (
	"slices"
	"strings"

	"golang.org/x/oauth2"
)

// IssuersEqual reports whether two OAuth 2.0 authorization server issuer
// identifiers refer to the same server comparing them without the final trailing slash.
func IssuersEqual(a, b string) bool {
	return strings.TrimSuffix(a, "/") == strings.TrimSuffix(b, "/")
}

// SelectTokenAuthMethod selects the preferred token endpoint auth method based on
// the authorization server's supported methods, preferring client_secret_post over
// client_secret_basic per the OAuth 2.1 draft
// (https://www.ietf.org/archive/id/draft-ietf-oauth-v2-1-14.html#name-client-secret).
func SelectTokenAuthMethod(supported []string) oauth2.AuthStyle {
	if slices.Contains(supported, "client_secret_post") {
		return oauth2.AuthStyleInParams
	}
	if slices.Contains(supported, "client_secret_basic") {
		return oauth2.AuthStyleInHeader
	}
	return oauth2.AuthStyleAutoDetect
}
