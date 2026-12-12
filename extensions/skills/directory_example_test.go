// Copyright 2025 The Go MCP SDK Authors. All rights reserved.
// Use of this source code is governed by the license
// that can be found in the LICENSE file.

package skills_test

import (
	"log"
	"testing/fstest"

	"github.com/modelcontextprotocol/go-sdk/extensions/skills"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

func ExampleAddFS() {
	caps := &mcp.ServerCapabilities{}
	caps.AddExtension(skills.ExtensionID, map[string]any{"directoryRead": true})
	server := mcp.NewServer(&mcp.Implementation{Name: "skills", Version: "v1.0.0"}, &mcp.ServerOptions{Capabilities: caps})
	skillFS := fstest.MapFS{
		"demo/SKILL.md": {
			Data: []byte("---\nname: demo\ndescription: Demonstrates an in-memory skill.\n---\n# Demo\n"),
		},
		"demo/references/guide.md": {Data: []byte("# Guide\n")},
	}
	if err := skills.AddFS(server, skillFS, &skills.DirectoryOptions{
		Cache: &skills.DirectoryCacheOptions{Preload: true},
	}); err != nil {
		log.Fatal(err)
	}
}
