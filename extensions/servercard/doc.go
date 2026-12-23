// Copyright 2025 The Go MCP SDK Authors. All rights reserved.
// Use of this source code is governed by an MIT-style
// license that can be found in the LICENSE file.

// Package servercard builds and serves MCP Server Cards from the experimental
// [Server Card extension] introduced by [SEP-2127].
//
// Server Cards are static JSON documents that describe a remote MCP server's
// identity and connection details for pre-connection discovery. They do not
// describe the server's tools, resources, or prompts; clients must use the live
// MCP session as the authoritative source for capabilities and access.
//
// This package is experimental. Its API and the wire format may change or be
// removed without deprecation as the Server Card extension evolves. Server
// Cards are normally public, so they must not contain credentials or private
// network topology.
//
// A server builds a card with [BuildServerCard], serves it next to its
// Streamable HTTP endpoint with [NewHandler], and lists it in an AI Catalog
// with [NewCatalogHandler].
//
// The endpoint URL passed to [NewHandler] must be the server's public URL. The
// handlers never derive it from the request's Host header.
//
// [Server Card extension]: https://github.com/modelcontextprotocol/ext-server-card
// [SEP-2127]: https://github.com/modelcontextprotocol/modelcontextprotocol/pull/2127
package servercard
