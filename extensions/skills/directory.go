// Copyright 2025 The Go MCP SDK Authors. All rights reserved.
// Use of this source code is governed by the license
// that can be found in the LICENSE file.

package skills

import (
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"mime"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// DirectoryCacheOptions configures catalog caching. A zero value builds the
// catalog on the first request. Reads invalidate it if a file changes or disappears.
type DirectoryCacheOptions struct {
	// Preload builds the catalog during provider construction, so scan and
	// catalog validation errors are returned by the constructor. Invalid skill
	// headers are skipped, as in live discovery.
	Preload bool
	// MaxAge makes the catalog expire after this duration. The next request
	// rebuilds an expired catalog. A zero value disables expiry.
	MaxAge time.Duration
	// Invalidate marks the catalog stale. Signals are coalesced and consumed
	// when a request arrives, so callers should use a buffered channel.
	Invalidate <-chan struct{}
}

// DirectoryOptions configures a filesystem-backed provider.
type DirectoryOptions struct {
	URIPathPrefix string
	PageSize      int
	// Cache enables catalog caching. A nil value rebuilds the catalog for every
	// request.
	Cache             *DirectoryCacheOptions
	ServerOptions     *ServerOptions
	CatalogValidators []func(context.Context, []*Skill) error
}

// DirectoryProvider discovers and serves skills from a filesystem.
// It skips dot-prefixed entries and logs a warning for invalid skill headers.
// Publish only directories whose remaining files are safe for clients to read.
type DirectoryProvider struct {
	fsys              fs.FS
	osPath            string
	rootName          string
	prefix            []string
	pageSize          int
	serverOptions     *ServerOptions
	catalogValidators []func(context.Context, []*Skill) error
	cacheEnabled      bool
	preload           bool
	maxAge            time.Duration
	invalidate        <-chan struct{}
	cacheMu           sync.Mutex
	cached            *directoryCatalog
	refreshedAt       time.Time
	stale             bool
}

type catalogMode int

const (
	catalogMetadata catalogMode = iota
	catalogManifests
)

type directoryCatalog struct {
	skills    []*Skill
	bySkill   map[string]*Skill
	files     map[string]catalogFile
	dirs      map[string][]*mcp.Resource
	seen      map[[2]string]bool
	resources []*mcp.Resource
}

type catalogFile struct {
	path     string
	digest   string
	resource *mcp.Resource
}

type catalogEntry struct {
	path string
	info fs.FileInfo
}

type catalogDigest struct {
	digest string
	size   int64
}

type rootedFS struct{ root *os.Root }

func (f rootedFS) Open(name string) (fs.File, error) { return f.root.Open(name) }

// NewDirectoryProvider constructs a live provider rooted at dir.
func NewDirectoryProvider(dir string, options *DirectoryOptions) (*DirectoryProvider, error) {
	abs, err := filepath.Abs(dir)
	if err != nil {
		return nil, err
	}
	info, err := os.Stat(abs)
	if err != nil {
		return nil, err
	}
	if !info.IsDir() {
		return nil, fmt.Errorf("skills: %q is not a directory", dir)
	}
	provider, err := newDirectoryProvider(nil, options)
	if err != nil {
		return nil, err
	}
	provider.osPath = abs
	provider.rootName = filepath.Base(abs)
	return provider.initialize()
}

// NewFSProvider constructs a filesystem-backed provider using fsys.
func NewFSProvider(fsys fs.FS, options *DirectoryOptions) (*DirectoryProvider, error) {
	if fsys == nil {
		return nil, fmt.Errorf("skills: nil filesystem")
	}
	provider, err := newDirectoryProvider(fsys, options)
	if err != nil {
		return nil, err
	}
	return provider.initialize()
}

func newDirectoryProvider(fsys fs.FS, options *DirectoryOptions) (*DirectoryProvider, error) {
	p := &DirectoryProvider{fsys: fsys, pageSize: mcp.DefaultPageSize, serverOptions: &ServerOptions{Limits: BaselineLimits()}}
	if options != nil {
		if options.PageSize < 0 {
			return nil, fmt.Errorf("skills: invalid page size %d", options.PageSize)
		}
		if options.PageSize > 0 {
			p.pageSize = options.PageSize
		}
		if options.Cache != nil {
			if options.Cache.MaxAge < 0 {
				return nil, fmt.Errorf("skills: invalid cache max age %s", options.Cache.MaxAge)
			}
			p.cacheEnabled = true
			p.preload = options.Cache.Preload
			p.maxAge = options.Cache.MaxAge
			p.invalidate = options.Cache.Invalidate
		}
		if options.ServerOptions != nil {
			copy := *options.ServerOptions
			p.serverOptions = &copy
		}
		if err := p.serverOptions.Limits.validate(); err != nil {
			return nil, err
		}
		p.catalogValidators = slices.Clone(options.CatalogValidators)
		if options.URIPathPrefix != "" {
			p.prefix = strings.Split(strings.Trim(options.URIPathPrefix, "/"), "/")
			for _, segment := range p.prefix {
				if segment == "" || segment == "." || segment == ".." {
					return nil, fmt.Errorf("skills: invalid URI path prefix %q", options.URIPathPrefix)
				}
			}
		}
	}
	return p, nil
}

func (p *DirectoryProvider) initialize() (*DirectoryProvider, error) {
	if p.preload {
		if _, err := p.catalog(context.Background(), catalogManifests); err != nil {
			return nil, err
		}
	}
	return p, nil
}

// AddDirectory discovers and serves skills rooted at dir.
// Configure the server's capabilities with ExtensionID and directoryRead: true
// before constructing the server, as for AddHandlers.
func AddDirectory(server *mcp.Server, dir string, options *DirectoryOptions) error {
	provider, err := NewDirectoryProvider(dir, options)
	if err != nil {
		return err
	}
	return provider.AddTo(server)
}

// AddFS discovers and serves skills from fsys.
// Configure server capabilities as for AddDirectory.
func AddFS(server *mcp.Server, fsys fs.FS, options *DirectoryOptions) error {
	provider, err := NewFSProvider(fsys, options)
	if err != nil {
		return err
	}
	return provider.AddTo(server)
}

// AddTo registers the provider's extension handlers, resource template, and live
// resource listing. Register one filesystem provider per server, and configure
// its capabilities as for AddDirectory before constructing the server.
func (p *DirectoryProvider) AddTo(server *mcp.Server) error {
	if server == nil {
		return fmt.Errorf("skills: nil server")
	}
	if err := p.serverOptions.Limits.validate(); err != nil {
		return err
	}
	server.AddResourceTemplate(&mcp.ResourceTemplate{
		Name: "skills", Description: "Resources served by the MCP Skills extension.",
		URITemplate: "skill://{authority}/{+path}",
	}, p.ReadResource)
	if err := AddHandlers(server, &Handlers{
		List: p.ListSkills, Get: p.GetSkill, ReadDirectory: p.ReadDirectory,
	}, p.serverOptions); err != nil {
		return err
	}
	server.AddReceivingMiddleware(p.listResourcesMiddleware)
	return nil
}

// Refresh rebuilds a cached catalog immediately.
func (p *DirectoryProvider) Refresh(ctx context.Context) error {
	if !p.cacheEnabled {
		return fmt.Errorf("skills: explicit refresh requires a cached catalog mode")
	}
	p.cacheMu.Lock()
	defer p.cacheMu.Unlock()
	return p.refreshLocked(ctx)
}

// ListSkills returns a current, paginated view of the skills in the filesystem.
func (p *DirectoryProvider) ListSkills(ctx context.Context, req *ListSkillsRequest) (*ListSkillsResult, error) {
	catalog, err := p.catalog(ctx, catalogManifests)
	if err != nil {
		return nil, err
	}
	cursor := ""
	if req != nil && req.Params != nil {
		cursor = req.Params.Cursor
	}
	page, next, err := paginateSkills(catalog.skills, cursor, p.pageSize)
	if err != nil {
		return nil, invalidParams(err.Error())
	}
	return &ListSkillsResult{Skills: page, NextCursor: next}, nil
}

// GetSkill returns the current entry for one skill URI.
func (p *DirectoryProvider) GetSkill(ctx context.Context, req *GetSkillRequest) (*GetSkillResult, error) {
	if req == nil || req.Params == nil {
		return nil, invalidParams("missing required uri")
	}
	catalog, err := p.catalog(ctx, catalogManifests)
	if err != nil {
		return nil, err
	}
	skill, ok := catalog.bySkill[req.Params.URI]
	if !ok {
		return nil, nil
	}
	return &GetSkillResult{Skill: skill}, nil
}

// ReadResource resolves and reads a current skill resource. If the bytes differ
// from the cached manifest, it invalidates the catalog and returns an error.
// Fetch the skill again before retrying the read.
func (p *DirectoryProvider) ReadResource(ctx context.Context, req *mcp.ReadResourceRequest) (*mcp.ReadResourceResult, error) {
	if req == nil || req.Params == nil {
		return nil, invalidParams("missing required uri")
	}
	catalog, err := p.catalog(ctx, catalogMetadata)
	if err != nil {
		return nil, err
	}
	file, ok := catalog.files[req.Params.URI]
	if !ok {
		return nil, mcp.ResourceNotFoundError(req.Params.URI)
	}
	data, err := p.readFile(file.path)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			p.markStale(catalog)
			return nil, mcp.ResourceNotFoundError(req.Params.URI)
		}
		return nil, err
	}
	if p.cacheEnabled && digestFile(data).digest != file.digest {
		p.markStale(catalog)
		return nil, fmt.Errorf("skills: resource %q changed, fetch the skill again", req.Params.URI)
	}
	contents := &mcp.ResourceContents{URI: req.Params.URI, MIMEType: file.resource.MIMEType}
	if textualMIME(contents.MIMEType) && bytes.IndexByte(data, 0) < 0 && utf8.Valid(data) {
		contents.Text = string(data)
	} else {
		contents.Blob = data
	}
	return &mcp.ReadResourceResult{Contents: []*mcp.ResourceContents{contents}}, nil
}

// ReadDirectory returns a current, paginated view of a directory's direct children.
func (p *DirectoryProvider) ReadDirectory(ctx context.Context, req *ReadDirectoryRequest) (*ReadDirectoryResult, error) {
	if req == nil || req.Params == nil {
		return nil, invalidParams("missing required uri")
	}
	catalog, err := p.catalog(ctx, catalogMetadata)
	if err != nil {
		return nil, err
	}
	children, ok := catalog.dirs[req.Params.URI]
	if !ok {
		return nil, nil
	}
	page, next, err := PaginateDirectoryResources(children, req.Params.Cursor, p.pageSize)
	if err != nil {
		return nil, invalidParams(err.Error())
	}
	return &ReadDirectoryResult{Resources: page, NextCursor: next}, nil
}

func (p *DirectoryProvider) catalog(ctx context.Context, mode catalogMode) (*directoryCatalog, error) {
	if !p.cacheEnabled {
		return p.scanCatalog(ctx, mode)
	}
	p.cacheMu.Lock()
	defer p.cacheMu.Unlock()
	invalidated := p.invalidated()
	p.stale = p.stale || invalidated
	if p.cached != nil && !p.stale && (p.maxAge == 0 || time.Since(p.refreshedAt) < p.maxAge) {
		return p.cached, nil
	}
	if err := p.refreshLocked(ctx); err != nil {
		return nil, err
	}
	return p.cached, nil
}

func (p *DirectoryProvider) markStale(catalog *directoryCatalog) {
	p.cacheMu.Lock()
	defer p.cacheMu.Unlock()
	// A concurrent refresh may already have installed a newer catalog.
	if p.cached == catalog {
		p.stale = true
	}
}

func (p *DirectoryProvider) refreshLocked(ctx context.Context) error {
	p.stale = true
	catalog, err := p.scanCatalog(ctx, catalogManifests)
	if err != nil {
		return err
	}
	p.cached = catalog
	p.refreshedAt = time.Now()
	p.stale = false
	return nil
}

func (p *DirectoryProvider) invalidated() bool {
	requested := false
	for p.invalidate != nil {
		select {
		case _, ok := <-p.invalidate:
			if !ok {
				p.invalidate = nil
				return requested
			}
			requested = true
		default:
			return requested
		}
	}
	return requested
}

func (p *DirectoryProvider) scanCatalog(ctx context.Context, mode catalogMode) (*directoryCatalog, error) {
	manifests := mode == catalogManifests
	fsys, closeFS, err := p.openFS()
	if err != nil {
		return nil, err
	}
	defer closeFS()

	var entries []catalogEntry
	var skillDirs []string
	err = fs.WalkDir(fsys, ".", func(name string, dirEntry fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		if name != "." && strings.HasPrefix(dirEntry.Name(), ".") {
			if dirEntry.IsDir() {
				return fs.SkipDir
			}
			return nil
		}
		if dirEntry.Type()&fs.ModeSymlink != 0 {
			return fmt.Errorf("skills: symlink %q is not supported", name)
		}
		info, err := dirEntry.Info()
		if err != nil {
			return err
		}
		if !info.IsDir() && !info.Mode().IsRegular() {
			return fmt.Errorf("skills: non-regular file %q is not supported", name)
		}
		entries = append(entries, catalogEntry{path: name, info: info})
		if !info.IsDir() && path.Base(name) == "SKILL.md" {
			skillDirs = append(skillDirs, path.Dir(name))
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	slices.Sort(skillDirs)
	catalog := &directoryCatalog{
		bySkill: make(map[string]*Skill),
		files:   make(map[string]catalogFile),
		dirs:    make(map[string][]*mcp.Resource),
		seen:    make(map[[2]string]bool),
	}
	digests := make(map[string]catalogDigest)
	frontmatters := make(map[string]Frontmatter)
	// Process children first so a malformed subtree cannot be published
	// as supporting files of a valid parent.
	for _, skillDir := range slices.Backward(skillDirs) {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		name := path.Join(skillDir, "SKILL.md")
		data, err := fs.ReadFile(fsys, name)
		if err != nil {
			return nil, err
		}
		skill, err := p.skillHeader(skillDir, data)
		if err != nil {
			slog.WarnContext(ctx, "skills: skipping invalid skill", "path", name, "error", err)
			entries = slices.DeleteFunc(entries, func(e catalogEntry) bool { return withinDir(skillDir, e.path) })
			continue
		}
		rootURI := strings.TrimSuffix(skill.URI, "/SKILL.md")
		frontmatters[name] = skill.Frontmatter
		if manifests {
			// Hash the same bytes that supplied the frontmatter.
			digests[name] = digestFile(data)
		}
		var resources []*Resource
		limits := p.serverOptions.Limits
		var totalSize int64
		for _, item := range entries {
			if err := ctx.Err(); err != nil {
				return nil, err
			}
			if item.info.IsDir() || !withinDir(skillDir, item.path) {
				continue
			}
			if manifests {
				if limits.MaxResourcesPerSkill > 0 && len(resources) == limits.MaxResourcesPerSkill {
					return nil, fmt.Errorf("skill %q exceeds the resource limit of %d", rootURI, limits.MaxResourcesPerSkill)
				}
				if limits.MaxTotalSize > 0 && item.info.Size() > 0 && totalSize > limits.MaxTotalSize-item.info.Size() {
					return nil, fmt.Errorf("skill %q exceeds the total size limit of %d", rootURI, limits.MaxTotalSize)
				}
			}
			rel := item.path
			if skillDir != "." {
				rel = strings.TrimPrefix(item.path, skillDir+"/")
			}
			resourceURI := rootURI + "/" + escapePath(rel)
			file := catalogFile{path: item.path, resource: &mcp.Resource{
				URI: resourceURI, Name: path.Base(item.path), MIMEType: resourceMIME(item.path), Size: item.info.Size(),
			}}
			if !manifests {
				catalog.files[resourceURI] = file
				continue
			}
			totalSize += item.info.Size()
			digest, ok := digests[item.path]
			if !ok {
				data, err := fs.ReadFile(fsys, item.path)
				if err != nil {
					return nil, err
				}
				digest = digestFile(data)
				digests[item.path] = digest
			}
			file.digest = digest.digest
			file.resource.Size = digest.size
			catalog.files[resourceURI] = file
			resources = append(resources, &Resource{
				URI:    resourceURI,
				Digest: digest.digest,
				Size:   digest.size,
			})
		}
		p.addDirectories(catalog, skillDir, rootURI, entries)
		if manifests {
			slices.SortFunc(resources, func(a, b *Resource) int { return strings.Compare(a.URI, b.URI) })
			skill.Resources = StaticResources(resources...)
			if err := validateSkill(skill, p.serverOptions.Limits); err != nil {
				return nil, err
			}
			if _, exists := catalog.bySkill[skill.URI]; exists {
				return nil, fmt.Errorf("skills: duplicate skill URI %q", skill.URI)
			}
			catalog.skills = append(catalog.skills, skill)
			catalog.bySkill[skill.URI] = skill
		}
	}
	for _, file := range catalog.files {
		if frontmatter, ok := frontmatters[file.path]; ok {
			file.resource.Name = frontmatter.Name()
			file.resource.Description = frontmatter.Description()
		}
		catalog.resources = append(catalog.resources, file.resource)
	}
	slices.SortFunc(catalog.resources, func(a, b *mcp.Resource) int { return strings.Compare(a.URI, b.URI) })
	slices.SortFunc(catalog.skills, func(a, b *Skill) int { return strings.Compare(a.URI, b.URI) })
	for uri := range catalog.dirs {
		for i, resource := range catalog.dirs[uri] {
			if file, ok := catalog.files[resource.URI]; ok {
				catalog.dirs[uri][i] = file.resource
			}
		}
		slices.SortFunc(catalog.dirs[uri], func(a, b *mcp.Resource) int { return strings.Compare(a.URI, b.URI) })
	}
	if manifests {
		for _, validate := range p.catalogValidators {
			if validate != nil {
				if err := validate(ctx, catalog.skills); err != nil {
					return nil, err
				}
			}
		}
	}
	return catalog, nil
}

func digestFile(data []byte) catalogDigest {
	return catalogDigest{digest: fmt.Sprintf("sha256:%x", sha256.Sum256(data)), size: int64(len(data))}
}

func (p *DirectoryProvider) skillHeader(skillDir string, data []byte) (*Skill, error) {
	frontmatter, err := parseFrontmatter(data)
	if err != nil {
		return nil, err
	}
	segments := slices.Clone(p.prefix)
	if skillDir == "." {
		physicalName := p.rootName
		if physicalName == "" {
			physicalName = frontmatter.Name()
		}
		segments = append(segments, physicalName)
	} else {
		segments = append(segments, strings.Split(skillDir, "/")...)
	}
	rootURI, err := skillURI(segments)
	if err != nil {
		return nil, err
	}
	// Validate the header even for metadata-only requests, before indexing files.
	skill := &Skill{URI: rootURI + "/SKILL.md", Frontmatter: frontmatter, Resources: DynamicResources()}
	return skill, validateSkill(skill, Limits{})
}

func (p *DirectoryProvider) addDirectories(catalog *directoryCatalog, skillDir, rootURI string, entries []catalogEntry) {
	// Kept as a separate pass so empty directories are represented too.
	for _, item := range entries {
		if item.path == skillDir || !withinDir(skillDir, item.path) {
			continue
		}
		rel := item.path
		if skillDir != "." {
			rel = strings.TrimPrefix(item.path, skillDir+"/")
		}
		parts := strings.Split(rel, "/")
		parentURI := rootURI
		for i, part := range parts {
			childURI := parentURI + "/" + url.PathEscape(part)
			isDirectory := i < len(parts)-1 || item.info.IsDir()
			key := [2]string{parentURI, childURI}
			if !catalog.seen[key] {
				mimeType := ""
				var size int64
				if isDirectory {
					mimeType = "inode/directory"
				} else {
					mimeType = resourceMIME(part)
					size = item.info.Size()
				}
				catalog.dirs[parentURI] = append(catalog.dirs[parentURI], &mcp.Resource{
					URI: childURI, Name: part, MIMEType: mimeType, Size: size,
				})
				catalog.seen[key] = true
			}
			if isDirectory {
				if _, ok := catalog.dirs[childURI]; !ok {
					catalog.dirs[childURI] = []*mcp.Resource{}
				}
				parentURI = childURI
			}
		}
	}
	if _, ok := catalog.dirs[rootURI]; !ok {
		catalog.dirs[rootURI] = []*mcp.Resource{}
	}
}

func (p *DirectoryProvider) openFS() (fs.FS, func(), error) {
	if p.osPath == "" {
		return p.fsys, func() {}, nil
	}
	root, err := os.OpenRoot(p.osPath)
	if err != nil {
		return nil, nil, err
	}
	return rootedFS{root}, func() { _ = root.Close() }, nil
}

func (p *DirectoryProvider) readFile(name string) ([]byte, error) {
	fsys, closeFS, err := p.openFS()
	if err != nil {
		return nil, err
	}
	defer closeFS()
	return fs.ReadFile(fsys, name)
}

func skillURI(segments []string) (string, error) {
	if len(segments) == 0 || segments[0] == "" {
		return "", fmt.Errorf("skills: cannot construct a skill URI without a path")
	}
	u := &url.URL{Scheme: "skill", Host: segments[0]}
	if len(segments) > 1 {
		u.Path = "/" + strings.Join(segments[1:], "/")
	}
	return strings.TrimSuffix(u.String(), "/"), nil
}

func escapePath(name string) string {
	parts := strings.Split(name, "/")
	for i, part := range parts {
		parts[i] = url.PathEscape(part)
	}
	return strings.Join(parts, "/")
}

func withinDir(dir, name string) bool {
	return dir == "." || name == dir || strings.HasPrefix(name, dir+"/")
}

func textualMIME(mimeType string) bool {
	typ, _, _ := strings.Cut(mimeType, ";")
	switch typ {
	case "", "application/json", "application/xml", "application/yaml", "application/toml", "application/x-sh":
		return true
	}
	return strings.HasPrefix(typ, "text/")
}

func resourceMIME(filename string) string {
	ext := strings.ToLower(path.Ext(filename))
	switch ext {
	case ".md":
		return "text/markdown"
	case ".py":
		return "text/x-python"
	case ".sh":
		return "application/x-sh"
	case ".yaml", ".yml":
		return "application/yaml"
	case ".toml":
		return "application/toml"
	}
	return mime.TypeByExtension(ext)
}
