// Copyright 2025 The Go MCP SDK Authors. All rights reserved.
// Use of this source code is governed by an MIT-style
// license that can be found in the LICENSE file.

package servercard_test

import (
	"fmt"
	"log"
	"net/http"
	"net/http/httptest"

	"github.com/modelcontextprotocol/go-sdk/extensions/servercard"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

func ExampleNewHandler() {
	// !+serve
	impl := &mcp.Implementation{
		Name:        "com.example/dice-roller",
		Title:       "Dice Roller",
		Description: "Rolls dice for tabletop games.",
		Version:     "1.0.0",
	}
	card, err := servercard.BuildServerCard(impl)
	if err != nil {
		log.Fatal(err)
	}
	cardHandler, err := servercard.NewHandler(card, "https://dice.example.com/mcp")
	if err != nil {
		log.Fatal(err)
	}
	catalogHandler, err := servercard.NewCatalogHandler([]servercard.CatalogEntry{cardHandler.Entry()}, nil)
	if err != nil {
		log.Fatal(err)
	}

	mux := http.NewServeMux()
	mux.Handle("/mcp/server-card", cardHandler)
	mux.Handle(servercard.CatalogPath, catalogHandler)
	// !-serve

	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, servercard.CatalogPath, nil))
	fmt.Println(rec.Body.String())
	// Output:
	// {"specVersion":"1.0","entries":[{"identifier":"urn:air:example.com:mcp:dice-roller","type":"application/mcp-server-card+json","url":"https://dice.example.com/mcp/server-card"}]}
}
