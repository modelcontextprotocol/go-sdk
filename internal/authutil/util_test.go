// Copyright 2026 The Go MCP SDK Authors. All rights reserved.
// Use of this source code is governed by the license
// that can be found in the LICENSE file.

package authutil

import (
	"testing"

	"golang.org/x/oauth2"
)

func TestIssuersEqual(t *testing.T) {
	tests := []struct {
		a, b string
		want bool
	}{
		{"https://issuer.example.com", "https://issuer.example.com", true},
		{"https://issuer.example.com/", "https://issuer.example.com", true},
		{"https://issuer.example.com", "https://issuer.example.com/", true},
		{"https://issuer.example.com/", "https://issuer.example.com/", true},
		{"https://issuer.example.com/tenant", "https://issuer.example.com/tenant", true},
		{"https://issuer.example.com/tenant/", "https://issuer.example.com/tenant", true},
		{"https://issuer.example.com", "https://other.example.com", false},
		{"https://issuer.example.com/a", "https://issuer.example.com/b", false},
		{"", "", true},
	}
	for _, tt := range tests {
		if got := IssuersEqual(tt.a, tt.b); got != tt.want {
			t.Errorf("IssuersEqual(%q, %q) = %v, want %v", tt.a, tt.b, got, tt.want)
		}
	}
}

func TestSelectTokenAuthMethod(t *testing.T) {
	tests := []struct {
		name      string
		supported []string
		want      oauth2.AuthStyle
	}{
		{"PostPreferredOverBasic", []string{"client_secret_basic", "client_secret_post"}, oauth2.AuthStyleInParams},
		{"BasicChosenIfPostNotSupported", []string{"private_key_jwt", "client_secret_basic"}, oauth2.AuthStyleInHeader},
		{"NoneSupported", []string{"private_key_jwt"}, oauth2.AuthStyleAutoDetect},
		{"Empty", nil, oauth2.AuthStyleAutoDetect},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := SelectTokenAuthMethod(tt.supported); got != tt.want {
				t.Errorf("SelectTokenAuthMethod(%v) = %v, want %v", tt.supported, got, tt.want)
			}
		})
	}
}
