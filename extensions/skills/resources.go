// Copyright 2025 The Go MCP SDK Authors. All rights reserved.
// Use of this source code is governed by the license
// that can be found in the LICENSE file.

package skills

import (
	"context"
	"encoding/base64"
	"fmt"
	"log/slog"
	"maps"
	"slices"
	"strings"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// ListResources returns a current, paginated listing of skill files. It reads
// frontmatter for resource metadata without hashing supporting files. Directory
// entries are available separately through ReadDirectory.
func (p *DirectoryProvider) ListResources(ctx context.Context, req *mcp.ListResourcesRequest) (*mcp.ListResourcesResult, error) {
	catalog, err := p.catalog(ctx, catalogMetadata)
	if err != nil {
		return nil, err
	}
	cursor := ""
	if req != nil && req.Params != nil {
		cursor = req.Params.Cursor
	}
	page, next, err := PaginateDirectoryResources(catalog.resources, cursor, p.pageSize)
	if err != nil {
		return nil, invalidParams(err.Error())
	}
	return &mcp.ListResourcesResult{
		Resources: page, NextCursor: next,
		Cacheable: mcp.Cacheable{CacheScope: "private"},
	}, nil
}

func (p *DirectoryProvider) listResourcesMiddleware(next mcp.MethodHandler) mcp.MethodHandler {
	return func(ctx context.Context, method string, req mcp.Request) (mcp.Result, error) {
		if method != "resources/list" {
			return next(ctx, method, req)
		}
		// Keep the server's opaque page cursor separate from the last URI
		// emitted. A small output page can resume within the same server page.
		request := *req.(*mcp.ListResourcesRequest)
		params := mcp.ListResourcesParams{}
		if request.Params != nil {
			params = *request.Params
			params.Meta = maps.Clone(params.Meta)
		}
		var after string
		if params.Cursor != "" {
			encoded, upstream, ok := strings.Cut(params.Cursor, ".")
			last, err := base64.RawURLEncoding.DecodeString(encoded)
			if !ok || err != nil || len(last) == 0 && upstream == "" {
				return nil, invalidParams("invalid cursor")
			}
			after, params.Cursor = string(last), upstream
		}
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		request.Params = &params
		response, err := next(ctx, method, &request)
		if err != nil {
			return nil, err
		}
		listed, ok := response.(*mcp.ListResourcesResult)
		if !ok || listed == nil {
			return nil, fmt.Errorf("skills: resources/list returned an invalid result")
		}
		if listed.NextCursor != "" && listed.NextCursor == params.Cursor {
			return nil, fmt.Errorf("skills: resources/list repeated a cursor")
		}

		// The server lists registrations in URI order. Stop at the last
		// registration on this page so an exact match on a later page wins.
		byURI := make(map[string]*mcp.Resource)
		var upper string
		for _, r := range listed.Resources {
			if r == nil || r.URI == "" {
				return nil, fmt.Errorf("skills: resources/list returned an invalid resource")
			}
			upper = max(upper, r.URI)
			if r.URI > after {
				byURI[r.URI] = r
			}
		}
		catalog, err := p.catalog(ctx, catalogMetadata)
		if err != nil {
			if ctx.Err() != nil {
				return nil, ctx.Err()
			}
			slog.WarnContext(ctx, "skills: omitting unavailable catalog", "error", err)
		} else {
			for _, r := range catalog.resources {
				if listed.NextCursor != "" && r.URI > upper {
					break
				}
				if r.URI > after && byURI[r.URI] == nil {
					byURI[r.URI] = r
				}
			}
		}
		result := *listed
		result.Resources, result.NextCursor, err = PaginateDirectoryResources(slices.Collect(maps.Values(byURI)), "", p.pageSize)
		if err != nil {
			return nil, err
		}
		if result.NextCursor != "" || listed.NextCursor != "" {
			// Advance the registered listing only once this page is exhausted.
			upstream := listed.NextCursor
			if result.NextCursor != "" {
				upstream = params.Cursor
			}
			if len(result.Resources) > 0 {
				after = result.Resources[len(result.Resources)-1].URI
			}
			result.NextCursor = base64.RawURLEncoding.EncodeToString([]byte(after)) + "." + upstream
		}
		// Filesystem changes are discovered on request, without notifications.
		// Do not inherit a TTL intended only for the registered resources.
		result.Cacheable = mcp.Cacheable{CacheScope: "private"}
		return &result, nil
	}
}
