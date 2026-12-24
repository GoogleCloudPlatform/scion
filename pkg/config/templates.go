// Copyright 2026 Google LLC
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//     http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

package config

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"sync"

	"github.com/GoogleCloudPlatform/scion/pkg/api"
	"github.com/GoogleCloudPlatform/scion/pkg/githubfetch"
	"github.com/GoogleCloudPlatform/scion/pkg/scionfs"
	"github.com/GoogleCloudPlatform/scion/pkg/transfer"
	"github.com/GoogleCloudPlatform/scion/pkg/util"
	"gopkg.in/yaml.v3"
)

// ErrTemplateNotFound marks a template resolution failure where the named
// template does not exist in any searched location (project or global
// template directories). Wrapped into the returned error so callers (e.g.
// the runtime broker's create/provision handlers) can classify an
// unresolvable name as a client-facing 4xx naming the resource, instead of
// folding it into a generic 5xx (ptone/scion#1316 fault 3).
var ErrTemplateNotFound = errors.New("template not found")

// TemplateNotFoundError is the typed form of ErrTemplateNotFound
// (errors.Is(err, ErrTemplateNotFound) still matches). Error() keeps the
// full diagnostic text, which can name broker filesystem paths; Name is the
// display-safe template name for client-facing messages (ptone/scion#3113).
type TemplateNotFoundError struct {
	// Name is FriendlyTemplateName of the reference that did not resolve:
	// a plain name, an absolute path's base name, or "" when the only
	// identifier is a content hash.
	Name string
	msg  string
}

// NewTemplateNotFoundError returns a TemplateNotFoundError for ref whose
// Error() is msg (the caller's full diagnostic text, without the
// sentinel's own text, which Error() appends).
func NewTemplateNotFoundError(ref, msg string) *TemplateNotFoundError {
	return &TemplateNotFoundError{Name: FriendlyTemplateName(ref), msg: msg}
}

func (e *TemplateNotFoundError) Error() string { return e.msg + ": " + ErrTemplateNotFound.Error() }
func (e *TemplateNotFoundError) Unwrap() error { return ErrTemplateNotFound }

type Template struct {
	Name  string
	Path  string
	Scope string // "global" or "project"

	// root and rel, when set (templateBelow), record the trusted directory
	// the template was found from and the template's path below it
	// (Path == filepath.Join(root, rel)); content files are then read
	// through a walk from root that follows no link (openDir).
	root, rel string
}

// ResolveContent resolves a template content field value (agent_instructions
// or system_prompt) in this template alone, with the rules of
// ResolveContentInChain.
func (t *Template) ResolveContent(field string) ([]byte, error) {
	return resolveContentInTemplates([]*Template{t}, field)
}

// ResolveContentInChain resolves a template content field value
// (agent_instructions or system_prompt) by searching the template chain in
// reverse order (most specific first), so a custom template that inherits a
// file reference like "agents.md" from a parent's config finds the file in
// the parent. A value with a line break is inline content. A single-line
// value must be a relative path inside the template directory; the file is
// read only from inside a template directory, without following a symbolic
// link, and a file that exists but is refused is an error
// (ErrTemplateContentRefused). Only when no template in the chain holds the
// file is the value treated as inline content.
func ResolveContentInChain(chain []*Template, field string) ([]byte, error) {
	return resolveContentInTemplates(chain, field)
}

// LoadConfig loads the template's (or agent directory's) scion-agent config
// file: scion-agent.yaml, then .yml, then .json. The directory is opened
// without following a symbolic link (from the trusted directory the
// template was found from, or below its parent), and the file is read
// without following one either: a config file that is a link, sits below
// one, is not a plain single-link regular file or is larger than 4 MiB is
// refused with an error wrapping ErrAgentConfigRefused, never read and never
// treated as "no config". A missing directory or file is an empty config.
func (t *Template) LoadConfig() (*api.ScionConfig, error) {
	configPath, data, err := t.readAgentConfigFile()
	if err != nil {
		return nil, err
	}
	if configPath == "" {
		// No config file found, return empty config
		return &api.ScionConfig{}, nil
	}

	var cfg api.ScionConfig
	ext := filepath.Ext(configPath)
	if ext == ".yaml" || ext == ".yml" {
		if err := unmarshalYAMLNormalized(data, &cfg); err != nil {
			return nil, fmt.Errorf("failed to parse YAML config %s: %w", configPath, err)
		}
	} else {
		if err := json.Unmarshal(data, &cfg); err != nil {
			return nil, fmt.Errorf("failed to parse JSON config %s: %w", configPath, err)
		}
	}

	if err := api.ValidateVolumes(cfg.Volumes); err != nil {
		return nil, fmt.Errorf("invalid volume config in %s: %w", configPath, &TemplatePreflightError{
			Field:   "volumes",
			Message: err.Error(),
		})
	}

	if err := api.ValidateServices(cfg.Services); err != nil {
		return nil, fmt.Errorf("invalid services config in %s: %w", configPath, &TemplatePreflightError{
			Field:   "services",
			Message: err.Error(),
		})
	}

	if err := api.ValidateMCPServers(cfg.MCPServers); err != nil {
		return nil, fmt.Errorf("invalid mcp_servers config in %s: %w", configPath, &TemplatePreflightError{
			Field:   "mcp_servers",
			Message: err.Error(),
		})
	}

	if err := api.ValidateContexts(cfg.Contexts); err != nil {
		return nil, fmt.Errorf("invalid contexts config in %s: %w", configPath, &TemplatePreflightError{
			Field:   "contexts",
			Message: err.Error(),
		})
	}

	if err := cfg.CloneDepth.Validate(); err != nil {
		return nil, fmt.Errorf("invalid config in %s: %w", configPath, &TemplatePreflightError{
			Field:   "clone_depth",
			Message: err.Error(),
		})
	}

	if err := api.ValidateSparsePaths(cfg.SparsePaths); err != nil {
		return nil, fmt.Errorf("invalid config in %s: %w", configPath, &TemplatePreflightError{
			Field:   "sparse_paths",
			Message: err.Error(),
		})
	}

	if err := api.ValidateMessageMode(cfg.MessageMode); err != nil {
		return nil, fmt.Errorf("invalid config in %s: %w", configPath, &TemplatePreflightError{
			Field:   "message_mode",
			Message: err.Error(),
		})
	}

	// Telemetry TLS is intentionally not rejected here: LoadConfig also loads
	// persisted scion-agent.json at agent start, where invalid telemetry TLS
	// must warn rather than block start (pkg/agent/run.go). Template save and
	// preflight validation check it in ValidateTemplateConfigPreflight.
	return &cfg, nil
}

// unmarshalYAMLNormalized parses YAML into a ScionConfig, normalizing
// top-level hyphenated keys to underscored keys. This allows template
// authors to use either `harness-config` or `harness_config` style keys.
// ParseScionAgentConfig decodes scion-agent config bytes the same way
// Template.LoadConfig does (hyphenated top-level YAML keys normalized), without
// running LoadConfig's volume/service validation. name selects the format:
// ".yaml"/".yml" suffixes are parsed as YAML, anything else as JSON. Used by
// the Hub to read template configs straight from storage.
func ParseScionAgentConfig(name string, data []byte) (*api.ScionConfig, error) {
	var cfg api.ScionConfig
	ext := filepath.Ext(name)
	if ext == ".yaml" || ext == ".yml" {
		if err := unmarshalYAMLNormalized(data, &cfg); err != nil {
			return nil, fmt.Errorf("failed to parse YAML config %s: %w", name, err)
		}
		return &cfg, nil
	}
	if err := json.Unmarshal(data, &cfg); err != nil {
		return nil, fmt.Errorf("failed to parse JSON config %s: %w", name, err)
	}
	return &cfg, nil
}

func unmarshalYAMLNormalized(data []byte, cfg *api.ScionConfig) error {
	var node yaml.Node
	if err := yaml.Unmarshal(data, &node); err != nil {
		return err
	}
	normalizeYAMLMappingKeys(&node)
	return node.Decode(cfg)
}

// normalizeYAMLMappingKeys replaces hyphens with underscores in the
// top-level mapping keys of a YAML document node. Only the first level
// of mapping keys is normalized to avoid altering map values such as
// env variable names.
func normalizeYAMLMappingKeys(node *yaml.Node) {
	if node.Kind == yaml.DocumentNode {
		for _, child := range node.Content {
			normalizeYAMLMappingKeys(child)
		}
		return
	}
	if node.Kind == yaml.MappingNode {
		for i := 0; i < len(node.Content); i += 2 {
			key := node.Content[i]
			if key.Kind == yaml.ScalarNode {
				key.Value = strings.ReplaceAll(key.Value, "-", "_")
			}
		}
	}
}

// templateLookupName returns the template name a lookup resolves. The empty
// name means the default template, so no lookup joins an empty name under a
// templates directory and resolves that directory itself as a template.
func templateLookupName(name string) string {
	if name == "" {
		return "default"
	}
	return name
}

func FindTemplate(name string) (*Template, error) {
	return FindTemplateWithContext(context.Background(), name)
}

// FindTemplateWithContext finds a template by name, supporting remote URIs.
// Remote templates are fetched and cached locally before being returned.
// The empty name resolves the default template.
func FindTemplateWithContext(ctx context.Context, name string) (*Template, error) {
	name = templateLookupName(name)

	// 0. Check if name is a remote URI (URL or rclone connection string)
	if IsRemoteURI(name) {
		// Validate the URI format
		if err := ValidateRemoteURI(name); err != nil {
			return nil, fmt.Errorf("invalid remote template URI: %w", err)
		}

		// Fetch the remote template to local cache
		cachedPath, err := FetchRemoteTemplateWithOptions(ctx, name, FetchOptions{
			SCMCredential: EnvSCMCredentialForURL(name),
		})
		if err != nil {
			return nil, fmt.Errorf("failed to fetch remote template: %w", err)
		}

		// Derive a short name from the URI for display purposes
		shortName := DeriveTemplateName(name)

		return &Template{Name: shortName, Path: cachedPath}, nil
	}

	// 1. Check if name is an absolute path
	if filepath.IsAbs(name) {
		return TemplateFromDir(name)
	}

	// Any other name is a template name: one path component, joined under
	// a templates directory.
	if err := checkLookupName(name); err != nil {
		return nil, err
	}

	// 2. Check project-local templates
	projectTemplatesDir, err := GetProjectTemplatesDir()
	if err == nil {
		root := filepath.Dir(projectTemplatesDir)
		rel := path.Join(filepath.Base(projectTemplatesDir), name)
		d, oErr := scionfs.OpenBelow(root, rel, scionfs.Options{Policy: scionfs.PolicyProjectReadOnly})
		if oErr == nil {
			_ = d.Close()
			return templateBelow(name, root, filepath.Join(filepath.Base(projectTemplatesDir), name), ""), nil
		}
		if errors.Is(oErr, scionfs.ErrSymlink) {
			return nil, fmt.Errorf("template %s refused: %w", name, oErr)
		}
	}

	// 3. Check global templates
	globalTemplatesDir, err := GetGlobalTemplatesDir()
	if err == nil {
		globalRoot := filepath.Dir(globalTemplatesDir)
		globalRel := path.Join(filepath.Base(globalTemplatesDir), name)
		d, oErr := scionfs.OpenBelow(globalRoot, globalRel, scionfs.Options{Policy: scionfs.PolicyProjectReadOnly})
		if oErr == nil {
			_ = d.Close()
			return templateBelow(name, globalRoot, filepath.Join(filepath.Base(globalTemplatesDir), name), ""), nil
		}
		if errors.Is(oErr, scionfs.ErrSymlink) {
			return nil, fmt.Errorf("template %s refused: %w", name, oErr)
		}
	}

	// TODO: Future enhancement - when operating with a remote hub system,
	// simple template names could also be resolved to remote storage locations:
	// <bucket-name>/<scion-prefix>/<project-id>/templates/<template-name>
	// This would enable shared templates across teams/organizations.

	return nil, fmt.Errorf("template %s not found", name)
}

// FindTemplateInScope finds a template by name in a specific scope only.
// Scope must be "global" or "project". Returns nil if not found in that scope,
// or when name is not a single path component (checkLookupName). The empty
// name resolves the default template.
func FindTemplateInScope(name, scope string) *Template {
	name = templateLookupName(name)
	if checkLookupName(name) != nil {
		return nil
	}
	var dir string
	var err error

	switch scope {
	case "global":
		dir, err = GetGlobalTemplatesDir()
	case "project":
		dir, err = GetProjectTemplatesDir()
	default:
		return nil
	}

	if err != nil {
		return nil
	}

	root := filepath.Dir(dir)
	rel := path.Join(filepath.Base(dir), name)
	if d, oErr := scionfs.OpenBelow(root, rel, scionfs.Options{Policy: scionfs.PolicyProjectReadOnly}); oErr == nil {
		_ = d.Close()
		return templateBelow(name, root, filepath.Join(filepath.Base(dir), name), scope)
	}

	return nil
}

// TemplateFromDir returns the template stored in dir, an absolute directory
// path. The directory must exist and must not be a symlink. The template's name
// is derived from the directory's base name with templateNameFromDir, so it is
// "" for a content-addressed cache directory.
func TemplateFromDir(dir string) (*Template, error) {
	d, err := scionfs.Open(dir, scionfs.Options{Policy: scionfs.PolicyProjectReadOnly})
	if err == nil {
		_ = d.Close()
		return &Template{Name: templateNameFromDir(dir), Path: dir}, nil
	}
	return nil, fmt.Errorf("template path %s not found or not a directory: %w", dir, err)
}

// templateNameFromDir derives a template name from a template directory path.
// A content-addressed cache directory is named after the template's content
// hash, which is not a template name, so it yields "".
func templateNameFromDir(dir string) string {
	base := filepath.Base(dir)
	if isTemplateHashName(base) {
		return ""
	}
	return base
}

// isTemplateHashName reports whether s is a content hash rather than a
// template name: the canonical cache hash form (transfer.IsContentHash), or
// an unprefixed or mixed-case 64-hex SHA-256 digest (ptone/scion#3113).
// transfer.IsContentHash is checked first so any future change to the cache's
// canonical hash form is recognized automatically.
func isTemplateHashName(s string) bool {
	if transfer.IsContentHash(s) {
		return true
	}
	const digestLength = 64
	prefixLength := len(transfer.HashPrefix)
	if len(s) != digestLength && len(s) != prefixLength+digestLength {
		return false
	}
	if len(s) == digestLength {
		return isASCIIHex64(s)
	}
	if !asciiEqualFold(s[:prefixLength], transfer.HashPrefix) {
		return false
	}
	return isASCIIHex64(s[prefixLength:])
}

func isASCIIHex64(s string) bool {
	if len(s) != 64 {
		return false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		if (c < '0' || c > '9') && (c < 'a' || c > 'f') && (c < 'A' || c > 'F') {
			return false
		}
	}
	return true
}

func asciiEqualFold(a, b string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := 0; i < len(a); i++ {
		x, y := a[i], b[i]
		if x >= 'A' && x <= 'Z' {
			x += 'a' - 'A'
		}
		if y >= 'A' && y <= 'Z' {
			y += 'a' - 'A'
		}
		if x != y {
			return false
		}
	}
	return true
}

// FriendlyTemplateName converts a raw template reference (cache path, URI, or
// simple name) to a human-friendly short name suitable for display.
// Simple names pass through unchanged; absolute paths return filepath.Base,
// except that a content-hash cache directory or a bare content hash yields "";
// remote URIs are handled by DeriveTemplateName.
func FriendlyTemplateName(ref string) string {
	if ref == "" {
		return ref
	}
	if IsRemoteURI(ref) {
		return DeriveTemplateName(ref)
	}
	if filepath.IsAbs(ref) {
		return templateNameFromDir(ref)
	}
	if isTemplateHashName(ref) {
		return ""
	}
	return ref
}

// DeriveTemplateName extracts a short template name from a URI for display purposes.
func DeriveTemplateName(uri string) string {
	// For GitHub URLs, extract the folder name
	if src, err := githubfetch.ParseURL(uri); err == nil {
		if src.Path != "" {
			return path.Base(src.Path)
		}
		return src.Repo
	}

	// For HTTP(S) URLs, use the last element of the URL path only: the
	// query (e.g. a signed-URL token) and any userinfo never become part of
	// the name, since it is shown to users (ptone/scion#3113).
	if strings.HasPrefix(uri, "http://") || strings.HasPrefix(uri, "https://") {
		u, err := url.Parse(uri)
		if err != nil {
			return "remote"
		}
		if u.Path == "" {
			if host := u.Hostname(); host != "" {
				return host
			}
			return "remote"
		}
		// EscapedPath, not Path: the name keeps the reference's own
		// percent-encoding, so an encoded "/" or control character
		// (a%2Fb, a%0Ab) is never decoded into the displayed name.
		base := path.Base(u.EscapedPath())
		if base == "/" || base == "." || base == ".." {
			return "remote"
		}
		return trimArchiveExt(base)
	}

	// For archive paths, extract filename without extension
	if isArchiveURL(uri) {
		return trimArchiveExt(filepath.Base(uri))
	}

	// For rclone paths, use the last path component
	if idx := len(uri) - 1; idx > 0 {
		// Find the last slash
		for i := len(uri) - 1; i >= 0; i-- {
			if uri[i] == '/' {
				if i < len(uri)-1 {
					return uri[i+1:]
				}
				break
			}
		}
	}

	// Fallback: use "remote"
	return "remote"
}

// trimArchiveExt removes a .tar.gz, .tgz or .zip extension from base.
func trimArchiveExt(base string) string {
	for _, ext := range []string{".tar.gz", ".tgz", ".zip"} {
		if len(base) > len(ext) && base[len(base)-len(ext):] == ext {
			return base[:len(base)-len(ext)]
		}
	}
	return base
}

// GetTemplateChain returns a list of templates in inheritance order (base first).
// For non-default templates, the default template is automatically prepended
// to the chain so that common home files and config are inherited.
// The empty name is the default template.
func GetTemplateChain(name string) ([]*Template, error) {
	name = templateLookupName(name)
	var chain []*Template

	// For non-default templates, prepend the default template as a base layer
	if name != "default" {
		defaultTpl, err := FindTemplate("default")
		if err == nil {
			chain = append(chain, defaultTpl)
		}
		// If default template is not found, proceed without it
	}

	tpl, err := FindTemplate(name)
	if err != nil {
		if name == "default" {
			return chain, nil
		}
		return nil, err
	}
	chain = append(chain, tpl)

	return chain, nil
}

// FindTemplateInProjectPath finds a template by name, using a specific project path
// for project-scoped template resolution instead of relying on CWD.
// When projectPath is empty, it falls back to FindTemplateWithContext (CWD-based resolution).
// The empty name resolves the default template.
func FindTemplateInProjectPath(ctx context.Context, name, projectPath string) (*Template, error) {
	name = templateLookupName(name)
	if projectPath == "" {
		return FindTemplateWithContext(ctx, name)
	}

	// A project-scoped lookup runs on a Runtime Broker for a template value
	// that came with a request (or from an agent's records). It never fetches
	// a remote source (those come only from operator settings, through
	// FindOperatorTemplateInProjectPath), and accepts an absolute directory
	// only below a registered hydration root: a directory the broker wrote
	// itself.
	if IsRemoteURI(name) {
		return nil, templateRefNotAllowed("a remote template source is not accepted from a request")
	}
	if filepath.IsAbs(name) {
		return hydratedTemplateDir(name)
	}
	if err := checkLookupName(name); err != nil {
		return nil, err
	}

	// Check project-specific templates directory (in-repo .scion/templates/ for git projects)
	if root := projectTemplatesRoot(projectPath); root != "" {
		d, oErr := scionfs.OpenBelow(root, path.Join("templates", name), scionfs.Options{Policy: scionfs.PolicyProjectReadOnly})
		if oErr == nil {
			_ = d.Close()
			return templateBelow(name, root, filepath.Join("templates", name), "project"), nil
		}
		if errors.Is(oErr, scionfs.ErrSymlink) {
			return nil, fmt.Errorf("template %s refused: %w", name, oErr)
		}
	}

	// Fall back to global templates
	globalTemplatesDir, err := GetGlobalTemplatesDir()
	if err == nil {
		globalRoot := filepath.Dir(globalTemplatesDir)
		globalRel := path.Join(filepath.Base(globalTemplatesDir), name)
		d, oErr := scionfs.OpenBelow(globalRoot, globalRel, scionfs.Options{Policy: scionfs.PolicyProjectReadOnly})
		if oErr == nil {
			_ = d.Close()
			return templateBelow(name, globalRoot, filepath.Join(filepath.Base(globalTemplatesDir), name), "global"), nil
		}
		if errors.Is(oErr, scionfs.ErrSymlink) {
			return nil, fmt.Errorf("template %s refused: %w", name, oErr)
		}
	}

	return nil, NewTemplateNotFoundError(name, fmt.Sprintf("template %s not found", name))
}

// FindOperatorTemplateInProjectPath is FindTemplateInProjectPath for a
// template reference from operator configuration (a settings
// default_template): a remote source is fetched as FindTemplateWithContext
// does. Every other reference resolves as FindTemplateInProjectPath.
func FindOperatorTemplateInProjectPath(ctx context.Context, name, projectPath string) (*Template, error) {
	if projectPath != "" && IsRemoteURI(name) {
		return FindTemplateWithContext(ctx, name)
	}
	return FindTemplateInProjectPath(ctx, name, projectPath)
}

// projectTemplatesRoot returns the directory whose templates/ subdirectory
// is the project template tier for projectPath. A project path that is a
// workspace root holding a .scion entry (the broker's path for a
// hub-managed project, ~/.scion/projects/<slug>) resolves to the project's
// .scion directory, or the external directory a .scion marker file names,
// as ResolveProjectPath does; the workspace root's own templates/ directory
// is ordinary workspace content and never a template source; such a root
// with no .scion entry at all, below the hub projects directory, has no
// project tier ("" is returned). Any other path, including a .scion
// directory itself, is used as given.
func projectTemplatesRoot(projectPath string) string {
	if filepath.Base(projectPath) == DotScion {
		return projectPath
	}
	if _, err := os.Lstat(filepath.Join(projectPath, DotScion)); err != nil {
		if isHubWorkspaceRootWithoutScion(projectPath) {
			// A hub-managed workspace root without a .scion entry has no
			// project template tier.
			return ""
		}
		return projectPath
	}
	resolved, _, err := ResolveProjectPath(projectPath)
	if err != nil {
		return projectPath
	}
	return resolved
}

// isHubWorkspaceRootWithoutScion reports whether p is a hub-managed
// workspace root (below the hub projects directory, not a .scion path)
// that has no .scion entry: it then has no project configuration tier.
//
// "Below the hub projects directory" is isUnderHubProjectsDir
// (hub_projects_dir_other.go and hub_projects_dir_windows.go): p lies below
// the global directory's projects/ directory, where hub-managed workspaces
// live. It is the only containment decision for the project layer of a hub
// workspace root: settings, project templates and harness-configs all read
// it through this function.
func isHubWorkspaceRootWithoutScion(p string) bool {
	if p == "" || filepath.Base(p) == DotScion {
		return false
	}
	if _, err := os.Lstat(filepath.Join(p, DotScion)); err == nil {
		return false
	}
	return isUnderHubProjectsDir(p)
}

// LegacyProjectTemplatesWarning returns a start warning when projectPath is
// a workspace root (see projectTemplatesRoot) with templates under its own
// templates/ directory, which was the project template tier for
// hub-managed projects before it moved to <project>/.scion/templates. Only
// subdirectories that hold a scion-agent config count, so an unrelated
// templates/ directory in the repository does not warn. It returns "" when
// there is nothing to report.
func LegacyProjectTemplatesWarning(projectPath string) string {
	if projectPath == "" {
		return ""
	}
	root := projectTemplatesRoot(projectPath)
	if root == projectPath {
		return ""
	}
	newDir := filepath.Join(root, "templates")
	if root == "" {
		newDir = filepath.Join(projectPath, DotScion, "templates")
	}
	legacyDir := filepath.Join(projectPath, "templates")
	entries, err := os.ReadDir(legacyDir)
	if err != nil {
		return ""
	}
	var names []string
	for _, e := range entries {
		if e.IsDir() && GetScionAgentConfigPath(filepath.Join(legacyDir, e.Name())) != "" {
			names = append(names, e.Name())
		}
	}
	if len(names) == 0 {
		return ""
	}
	return fmt.Sprintf("Warning: templates in %s (%s) are no longer used; project templates are read from %s. Move them there, or upload them to the hub",
		legacyDir, strings.Join(names, ", "), newDir)
}

// findOrHydrateDefaultTemplate resolves the default template, seeding it from the
// embedded copy into the global templates directory when it is absent from the
// filesystem. Broker instances have no seeded ~/.scion/templates/default, so without
// this the default template — and the common home files it carries (.tmux.conf,
// .zshrc, .gitconfig) — would be silently dropped from every template chain.
// Seeding never overwrites existing files, so user customizations are preserved.
//
// Hydration is published atomically: the embedded copy is seeded into a staging
// directory and renamed into place, so concurrent callers never observe a
// partially-seeded default template. defaultHydrationMu de-duplicates hydration
// within the process (broker creates run up to 20-ways concurrent); the staging
// directory plus rename covers cross-process races.
var defaultHydrationMu sync.Mutex

func findOrHydrateDefaultTemplate(ctx context.Context, projectPath string) (*Template, error) {
	tpl, err := FindTemplateInProjectPath(ctx, "default", projectPath)
	if err == nil {
		return tpl, nil
	}

	globalDir, gErr := GetGlobalTemplatesDir()
	if gErr != nil {
		return nil, fmt.Errorf("getting global templates dir: %w", gErr)
	}

	defaultHydrationMu.Lock()
	defer defaultHydrationMu.Unlock()

	// Another goroutine may have hydrated while we waited.
	if tpl, rErr := FindTemplateInProjectPath(ctx, "default", projectPath); rErr == nil {
		return tpl, nil
	}

	// Stage outside globalDir: ListTemplates scans every directory entry there, so a
	// staging dir leaked by a SIGKILL mid-seed would surface as a template forever.
	// ~/.scion is on the same filesystem, so the publish rename stays atomic.
	scionDir, sdErr := GetGlobalDir()
	if sdErr != nil {
		util.Debugf("failed to resolve scion dir for staging: %v", sdErr)
		return nil, fmt.Errorf("resolving scion dir for staging: %w", sdErr)
	}
	if _, mErr := EnsurePrivateStateDir(scionDir, 0o755); mErr != nil {
		util.Debugf("failed to prepare global scion dir: %v", mErr)
		return nil, fmt.Errorf("preparing global scion dir: %w", mErr)
	}
	tplRoot, mErr := scionfs.OpenCreate(scionDir, "templates", 0755, scionfs.Options{Policy: scionfs.PolicyProjectReadOnly})
	if mErr != nil {
		util.Debugf("failed to prepare global templates dir: %v", mErr)
		return nil, fmt.Errorf("preparing global templates dir: %w", mErr)
	}
	_ = tplRoot.Close()

	staging, tErr := os.MkdirTemp(scionDir, ".default-hydrate-")
	if tErr != nil {
		util.Debugf("failed to stage default template: %v", tErr)
		return nil, fmt.Errorf("creating staging dir for default template: %w", tErr)
	}
	defer func() {
		if d, oErr := scionfs.Open(scionDir, scionfs.Options{Policy: scionfs.PolicyBrokerDelete}); oErr == nil {
			_ = d.RemoveAll(filepath.Base(staging))
			_ = d.Close()
		}
	}()
	// MkdirTemp creates 0700 and SeedAgnosticTemplate's MkdirAll is a no-op on an
	// existing dir, so without this the published default diverges from every other
	// seeding path, which yields 0755.
	_ = os.Chmod(staging, 0755) //winsec:not-protection mode 0755 is not a privacy mode

	if sErr := SeedAgnosticTemplate(staging, false); sErr != nil {
		util.Debugf("failed to hydrate embedded default template: %v", sErr)
		return nil, fmt.Errorf("seeding default template: %w", sErr)
	}
	// Atomic publish. ENOTEMPTY/EEXIST means another process won the race — fine,
	// the retry below picks up their copy.
	if rErr := os.Rename(staging, filepath.Join(globalDir, "default")); rErr != nil {
		util.Debugf("failed to publish hydrated default template: %v", rErr)
	}

	return FindTemplateInProjectPath(ctx, "default", projectPath)
}

// GetTemplateChainInProject returns a list of templates in inheritance order,
// using a specific project path for template resolution instead of CWD.
// For non-default templates, the default template is automatically prepended
// to the chain so that common home files and config are inherited.
// The empty name is the default template: the chain holds the default
// template only.
func GetTemplateChainInProject(ctx context.Context, name, projectPath string) ([]*Template, error) {
	return templateChainInProject(ctx, name, projectPath, FindTemplateInProjectPath)
}

// GetOperatorTemplateChainInProject is GetTemplateChainInProject for a
// template reference from operator configuration (a settings
// default_template), which may be a remote source
// (FindOperatorTemplateInProjectPath).
func GetOperatorTemplateChainInProject(ctx context.Context, name, projectPath string) ([]*Template, error) {
	return templateChainInProject(ctx, name, projectPath, FindOperatorTemplateInProjectPath)
}

func templateChainInProject(ctx context.Context, name, projectPath string, find func(ctx context.Context, name, projectPath string) (*Template, error)) ([]*Template, error) {
	name = templateLookupName(name)
	if name == "default" {
		tpl, err := findOrHydrateDefaultTemplate(ctx, projectPath)
		if err != nil {
			// When the default template cannot be resolved, proceed without it
			// (e.g. hub-dispatched agents on brokers with no local templates)
			return nil, nil
		}
		return []*Template{tpl}, nil
	}

	var chain []*Template

	// For non-default templates, prepend the default template as a base layer
	defaultTpl, err := findOrHydrateDefaultTemplate(ctx, projectPath)
	if err == nil {
		chain = append(chain, defaultTpl)
	}
	// If the default template cannot be resolved, proceed without it

	tpl, err := find(ctx, name, projectPath)
	if err != nil {
		return nil, err
	}
	chain = append(chain, tpl)

	return chain, nil
}

// openTemplatesDirForWrite ensures templatesDir exists without following
// symlinks at templatesDir itself and returns a confined *scionfs.Dir.
func openTemplatesDirForWrite(templatesDir string) (*scionfs.Dir, error) {
	parent := filepath.Dir(templatesDir)
	if handled, err := EnsurePrivateStateDir(parent, 0o755); handled {
		if err != nil {
			return nil, err
		}
	} else if err := os.MkdirAll(parent, 0o755); err != nil {
		return nil, err
	}
	return scionfs.OpenCreate(parent, filepath.Base(templatesDir), 0o755, scionfs.Options{
		Policy: scionfs.PolicyProjectReadOnly,
	})
}

// CopyTemplateDir copies a template directory from srcPath to
// filepath.Join(destTemplatesDir, destName) through pkg/scionfs, refusing
// symlinks, hard links, and non-regular files in the source and destination.
func CopyTemplateDir(srcPath, destTemplatesDir, destName string) error {
	if err := checkLookupName(destName); err != nil {
		return err
	}
	srcDir, err := scionfs.Open(srcPath, scionfs.Options{Policy: scionfs.PolicyProjectReadOnly})
	if err != nil {
		return err
	}
	defer func() { _ = srcDir.Close() }()

	destTemplates, err := openTemplatesDirForWrite(destTemplatesDir)
	if err != nil {
		return err
	}
	defer func() { _ = destTemplates.Close() }()

	destPath := filepath.Join(destTemplatesDir, destName)
	exists, err := destTemplates.Exists(destName)
	if err != nil {
		return err
	}
	if exists {
		return fmt.Errorf("template %s already exists at %s", destName, destPath)
	}

	if err := destTemplates.MkdirAll(destName, 0o755); err != nil {
		return err
	}
	destDir, err := destTemplates.OpenDir(destName)
	if err != nil {
		_ = destTemplates.RemoveAll(destName)
		return err
	}

	copyErr := srcDir.WalkDir(".", scionfs.WalkOptions{RefuseSymlinks: true}, func(rel string, entry fs.DirEntry, wErr error) error {
		if wErr != nil {
			return wErr
		}
		if rel == "." {
			return nil
		}
		if entry.IsDir() {
			return destDir.MkdirAll(rel, 0o755)
		}
		if !entry.Type().IsRegular() {
			return fmt.Errorf("%w: %s", scionfs.ErrNotRegular, rel)
		}
		data, rErr := srcDir.ReadFile(rel)
		if rErr != nil {
			return rErr
		}
		perm := fs.FileMode(0o644)
		if info, iErr := entry.Info(); iErr == nil && info.Mode().Perm() != 0 {
			perm = info.Mode().Perm()
		}
		return destDir.WriteFileAtomic(rel, data, perm)
	})
	closeErr := destDir.Close()
	if copyErr != nil {
		_ = destTemplates.RemoveAll(destName)
		return copyErr
	}
	return closeErr
}

func CreateTemplate(name string, global bool) error {
	if err := checkLookupName(name); err != nil {
		return err
	}
	var templatesDir string
	var err error

	if global {
		templatesDir, err = GetGlobalTemplatesDir()
	} else {
		templatesDir, err = GetProjectTemplatesDir()
	}

	if err != nil {
		return err
	}

	dir, err := openTemplatesDirForWrite(templatesDir)
	if err != nil {
		return err
	}
	defer func() { _ = dir.Close() }()

	templateDir := filepath.Join(templatesDir, name)
	exists, err := dir.Exists(name)
	if err != nil {
		return err
	}
	if exists {
		return fmt.Errorf("template %s already exists at %s", name, templateDir)
	}

	return SeedAgnosticTemplate(templateDir, false)
}

func CloneTemplate(srcName, destName string, global bool) error {
	if err := checkLookupName(destName); err != nil {
		return err
	}
	srcTpl, err := FindTemplate(srcName)
	if err != nil {
		return err
	}

	var destTemplatesDir string
	if global {
		destTemplatesDir, err = GetGlobalTemplatesDir()
	} else {
		destTemplatesDir, err = GetProjectTemplatesDir()
	}
	if err != nil {
		return err
	}

	return CopyTemplateDir(srcTpl.Path, destTemplatesDir, destName)
}

func UpdateDefaultTemplates(force bool, harnesses []api.Harness) error {
	globalDir, err := GetGlobalDir()
	if err != nil {
		return err
	}

	harnessConfigsDir := filepath.Join(globalDir, harnessConfigsDirName)

	if !force {
		templatesDir, err := GetGlobalTemplatesDir()
		if err != nil {
			return err
		}
		defaultDir := filepath.Join(templatesDir, "default")
		if d, oErr := scionfs.OpenBelow(globalDir, path.Join("templates", "default"), scionfs.Options{Policy: scionfs.PolicyProjectReadOnly}); oErr == nil {
			_ = d.Close()
			return fmt.Errorf("default template already exists at %s; use --force to overwrite", defaultDir)
		} else if !errors.Is(oErr, fs.ErrNotExist) {
			return oErr
		}
	}

	if err := MaterializeBundledResources(globalDir, MaterializeOptions{Force: true}); err != nil {
		return err
	}

	// Seed embed-only harness-configs (e.g. Gemini).
	for _, h := range harnesses {
		if err := SeedHarnessConfig(filepath.Join(harnessConfigsDir, h.Name()), h, true); err != nil {
			return err
		}
	}
	return nil
}

func DeleteTemplate(name string, global bool) error {
	if name == "default" {
		return fmt.Errorf("cannot delete protected template: %s", name)
	}
	if err := checkLookupName(name); err != nil {
		return err
	}

	var templatesDir string
	var err error

	if global {
		templatesDir, err = GetGlobalTemplatesDir()
	} else {
		templatesDir, err = GetProjectTemplatesDir()
	}

	if err != nil {
		return err
	}

	dir, err := scionfs.Open(templatesDir, scionfs.Options{Policy: scionfs.PolicyBrokerDelete})
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return fmt.Errorf("template %s not found", name)
		}
		return err
	}
	defer func() { _ = dir.Close() }()

	templateDir := filepath.Join(templatesDir, name)
	info, err := dir.Lstat(name)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return fmt.Errorf("template %s not found", name)
		}
		return err
	}
	if scionfs.IsSymlinkOrReparse(info.Mode()) {
		return fmt.Errorf("refusing to delete symlinked template %s: %w", name, scionfs.ErrSymlink)
	}
	if !info.IsDir() {
		return fmt.Errorf("%s is not a directory", templateDir)
	}

	return dir.RemoveAll(name)
}

// ListTemplatesGrouped returns templates grouped by scope (global and project).
// Unlike ListTemplates, this preserves the scope information and does not merge duplicates.
func ListTemplatesGrouped() (global []*Template, project []*Template, err error) {
	projectDir, _ := GetProjectDir()
	return ListTemplatesGroupedForProject(projectDir)
}

// ListTemplatesGroupedForProject returns templates grouped by scope (global and
// project), scanning project templates from projectDir/templates when projectDir
// is non-empty and skipping project templates when projectDir is empty.
// Unlike ListTemplates, this preserves the scope information and does not merge duplicates.
func ListTemplatesGroupedForProject(projectDir string) (global []*Template, project []*Template, err error) {
	// Helper to scan a directory for templates without following symlinks.
	scan := func(root, rel, scope string) []*Template {
		d, err := scionfs.OpenBelow(root, rel, scionfs.Options{Policy: scionfs.PolicyProjectReadOnly})
		if err != nil {
			return nil
		}
		defer func() { _ = d.Close() }()
		entries, err := d.ReadDir(".")
		if err != nil {
			return nil
		}
		var templates []*Template
		for _, e := range entries {
			if scionfs.IsSymlinkOrReparse(e.Type()) || !e.IsDir() {
				continue
			}
			entryRel := e.Name()
			if rel != "." && rel != "" {
				entryRel = filepath.Join(rel, e.Name())
			}
			templates = append(templates, templateBelow(e.Name(), root, entryRel, scope))
		}
		return templates
	}

	// Scan global templates
	if globalDir, err := GetGlobalTemplatesDir(); err == nil {
		global = scan(filepath.Dir(globalDir), filepath.Base(globalDir), "global")
	}

	// Scan project templates only when a local project directory is provided
	if projectDir != "" {
		project = scan(projectDir, "templates", "project")
	}

	// Sort both lists by name for consistent output
	sortTemplates := func(templates []*Template) {
		sort.Slice(templates, func(i, j int) bool {
			return templates[i].Name < templates[j].Name
		})
	}
	sortTemplates(global)
	sortTemplates(project)

	return global, project, nil
}

func ListTemplates() ([]*Template, error) {
	templates := make(map[string]*Template)

	// Helper to scan a directory for templates without following symlinks.
	scan := func(root, rel, scope string) {
		d, err := scionfs.OpenBelow(root, rel, scionfs.Options{Policy: scionfs.PolicyProjectReadOnly})
		if err != nil {
			return
		}
		defer func() { _ = d.Close() }()
		entries, err := d.ReadDir(".")
		if err != nil {
			return
		}
		for _, e := range entries {
			if scionfs.IsSymlinkOrReparse(e.Type()) || !e.IsDir() {
				continue
			}
			entryRel := e.Name()
			if rel != "." && rel != "" {
				entryRel = filepath.Join(rel, e.Name())
			}
			templates[e.Name()] = templateBelow(e.Name(), root, entryRel, scope)
		}
	}

	// 1. Scan global templates (lower precedence in map)
	if globalDir, err := GetGlobalTemplatesDir(); err == nil {
		scan(filepath.Dir(globalDir), filepath.Base(globalDir), "global")
	}

	// 2. Scan project templates (higher precedence)
	if projectDir, err := GetProjectTemplatesDir(); err == nil {
		scan(filepath.Dir(projectDir), filepath.Base(projectDir), "project")
	}

	var list []*Template
	for _, t := range templates {
		list = append(list, t)
	}
	return list, nil
}

// TemplatePreflightError reports a template agent config field that the
// Runtime Broker's start preflight rejects. Both template save validation
// (Hub, CLI) and broker start preflight (Template.LoadConfig,
// ValidateAgnosticTemplate, agent.Preflight) share this type so save-time
// refusal and start-time failure stay in sync and surface an actionable,
// path-free message naming the offending field.
type TemplatePreflightError struct {
	Field   string
	Message string
}

func (e *TemplatePreflightError) Error() string {
	return e.Message
}

// PublicMessage returns a client-safe, path-free message naming the offending
// template field and how to fix it.
func (e *TemplatePreflightError) PublicMessage() string {
	if e.Field == "" {
		return e.Message
	}
	return fmt.Sprintf("template config field %q: %s", e.Field, e.Message)
}

// legacyTemplateHarnessMessage is the canonical refusal message for a template
// carrying the removed top-level 'harness' field.
const legacyTemplateHarnessMessage = "invalid template: 'harness' field is no longer supported in scion-agent.yaml. Remove it and use --harness-config (or default_harness_config) to specify the harness"

// ValidateAgnosticTemplate validates that a ScionConfig is a valid agnostic template.
// It rejects templates that still use the legacy 'harness' field and validates
// that agnostic template fields are properly configured.
func ValidateAgnosticTemplate(cfg *api.ScionConfig) error {
	if cfg == nil {
		return nil
	}
	if cfg.Harness != "" {
		return &TemplatePreflightError{
			Field:   "harness",
			Message: legacyTemplateHarnessMessage,
		}
	}
	return nil
}

// ValidateTemplateConfigPreflight runs the same template-config checks that the
// Runtime Broker's start preflight (Template.LoadConfig, ValidateAgnosticTemplate,
// and ResolveHarnessConfigName) applies at agent start time. Returning structured
// ValidationErrors allows Hub save handlers, CLI sync warnings, and admin
// resource validation to share the exact same preflight rules as the broker.
func ValidateTemplateConfigPreflight(cfg *api.ScionConfig) []ValidationError {
	if cfg == nil {
		return nil
	}
	var findings []ValidationError
	if err := ValidateAgnosticTemplate(cfg); err != nil {
		findings = append(findings, ValidationError{
			Path:    "harness",
			Message: err.Error(),
		})
	}
	if cfg.DefaultHarnessConfig == ShellHarnessConfigName {
		findings = append(findings, ValidationError{
			Path:    "default_harness_config",
			Message: fmt.Sprintf("harness-config %q cannot be resolved from a template; specify it explicitly at start time", ShellHarnessConfigName),
		})
	}
	if cfg.HarnessConfig == ShellHarnessConfigName {
		findings = append(findings, ValidationError{
			Path:    "harness_config",
			Message: fmt.Sprintf("harness-config %q cannot be resolved from a template; specify it explicitly at start time", ShellHarnessConfigName),
		})
	}
	if err := api.ValidateVolumes(cfg.Volumes); err != nil {
		findings = append(findings, ValidationError{
			Path:    "volumes",
			Message: err.Error(),
		})
	}
	if err := api.ValidateServices(cfg.Services); err != nil {
		findings = append(findings, ValidationError{
			Path:    "services",
			Message: err.Error(),
		})
	}
	if err := api.ValidateMCPServers(cfg.MCPServers); err != nil {
		findings = append(findings, ValidationError{
			Path:    "mcp_servers",
			Message: err.Error(),
		})
	}
	if err := api.ValidateContexts(cfg.Contexts); err != nil {
		findings = append(findings, ValidationError{
			Path:    "contexts",
			Message: err.Error(),
		})
	}
	if err := cfg.CloneDepth.Validate(); err != nil {
		findings = append(findings, ValidationError{
			Path:    "clone_depth",
			Message: err.Error(),
		})
	}
	if err := api.ValidateSparsePaths(cfg.SparsePaths); err != nil {
		findings = append(findings, ValidationError{
			Path:    "sparse_paths",
			Message: err.Error(),
		})
	}
	if err := api.ValidateMessageMode(cfg.MessageMode); err != nil {
		findings = append(findings, ValidationError{
			Path:    "message_mode",
			Message: err.Error(),
		})
	}
	if cfg.Telemetry != nil && cfg.Telemetry.Cloud != nil {
		if err := ValidateTelemetryTLS(cfg.Telemetry.Cloud.TLS); err != nil {
			findings = append(findings, ValidationError{
				Path:    "telemetry.cloud.tls",
				Message: err.Error(),
			})
		}
	}
	return findings
}

// ValidateTemplatePreflightBytes decodes raw scion-agent.{yaml,yml,json} bytes
// the way Template.LoadConfig does and runs ValidateTemplateConfigPreflight.
// Empty, whitespace-only, comments-only, or null-root files return no findings.
func ValidateTemplatePreflightBytes(name string, data []byte) ([]ValidationError, error) {
	if len(bytes.TrimSpace(data)) == 0 {
		return nil, nil
	}
	cfg, err := ParseScionAgentConfig(name, data)
	if err != nil {
		return nil, err
	}
	return ValidateTemplateConfigPreflight(cfg), nil
}

// KnownModelAliases is the canonical set of recognized model aliases.
var KnownModelAliases = map[string]bool{
	"auto":        true,
	"small":       true,
	"medium":      true,
	"large":       true,
	"extra-large": true,
}

// WarnDeprecatedTemplateFields returns deprecation warnings for harness-specific
// fields that should live in the harness-config rather than the template.
// These fields are still accepted for backward compatibility but should be migrated.
func WarnDeprecatedTemplateFields(cfg *api.ScionConfig) []string {
	if cfg == nil {
		return nil
	}
	var warnings []string
	if cfg.Image != "" {
		warnings = append(warnings, "template sets 'image' which is harness-specific; move it to your harness-config's config.yaml instead")
	}
	if cfg.AuthSelectedType != "" {
		warnings = append(warnings, "template sets 'auth_selectedType' which is harness-specific; move it to your harness-config's config.yaml instead")
	}
	if cfg.Model != "" && !KnownModelAliases[NormalizeModelAlias(cfg.Model)] {
		warnings = append(warnings, fmt.Sprintf("template sets 'model' to a concrete model name %q; consider using a model alias (auto, small, medium, large, extra-large) for portability across harnesses", cfg.Model))
	}
	return warnings
}

// NormalizeModelAlias normalizes shorthand model alias names to their canonical form.
// Handles single-letter shortcuts (S/M/L) and the XL shorthand in addition
// to case normalization.
func NormalizeModelAlias(model string) string {
	model = strings.ToLower(model)
	switch model {
	case "s":
		return "small"
	case "m":
		return "medium"
	case "l":
		return "large"
	case "xl":
		return "extra-large"
	}
	return model
}

// ModelSizeAlias returns the canonical model alias (auto, small, medium, large
// or extra-large) that model names, accepting the short forms s, m, l and xl
// in any case. It returns "" for an empty model or a concrete model ID.
// It recognizes exactly the values ResolveModelAlias treats as aliases.
func ModelSizeAlias(model string) string {
	alias := NormalizeModelAlias(model)
	if !KnownModelAliases[alias] {
		return ""
	}
	return alias
}

// ResolvedModelAlias is what a size alias resolves to.
type ResolvedModelAlias struct {
	Model         string // concrete ID (or input unchanged if not an alias)
	ThinkingLevel *int   // nil when the alias declares no level or input is concrete
}

// ModelAliasTable pairs a model_aliases map with its matching
// model_alias_thinking_levels map from the same source tier (e.g. a stored or
// on-disk harness config, or the harness's built-in defaults).
type ModelAliasTable struct {
	Aliases map[string]string
	Levels  map[string]int
}

// ResolveModelAliasWithLevelFromTables resolves model across ordered candidate
// alias tables (highest precedence first). For "auto", explicit "auto" keys
// are checked across every candidate table before falling back to "medium"
// (again in table precedence order), so a stale or partial override table that
// lacks an "auto" entry does not pre-empt a built-in native "auto" mapping.
// Each resolved model's thinking level is always drawn from the same table
// that resolved the model.
func ResolveModelAliasWithLevelFromTables(model string, tables ...ModelAliasTable) ResolvedModelAlias {
	if model == "" {
		return ResolvedModelAlias{Model: model}
	}
	normalized := NormalizeModelAlias(model)
	if !KnownModelAliases[normalized] {
		return ResolvedModelAlias{Model: model}
	}
	// Pass 1: explicit key match across all tables in precedence order.
	for _, tbl := range tables {
		if concrete, ok := tbl.Aliases[normalized]; ok {
			res := ResolvedModelAlias{Model: concrete}
			if lvl, ok := tbl.Levels[normalized]; ok {
				v := lvl
				res.ThinkingLevel = &v
			}
			return res
		}
	}
	// Pass 2: last-resort auto -> medium fallback across tables in precedence order.
	if normalized == "auto" {
		for _, tbl := range tables {
			if concrete, ok := tbl.Aliases["medium"]; ok {
				res := ResolvedModelAlias{Model: concrete}
				if lvl, ok := tbl.Levels["auto"]; ok {
					v := lvl
					res.ThinkingLevel = &v
				} else if lvl, ok := tbl.Levels["medium"]; ok {
					v := lvl
					res.ThinkingLevel = &v
				}
				return res
			}
		}
	}
	res := ResolvedModelAlias{Model: normalized}
	for _, tbl := range tables {
		if lvl, ok := tbl.Levels[normalized]; ok {
			v := lvl
			res.ThinkingLevel = &v
			break
		}
	}
	return res
}

// ResolveModelAlias resolves a model alias to a concrete model name
// using the given alias map. Alias lookup is case-insensitive (and accepts
// short forms s, m, l, xl). If the model is not a known alias, it is returned
// unchanged (preserving its exact casing). When the alias is "auto" and the
// alias map has no "auto" entry, it falls back to aliases["medium"] if present.
// If the alias map still does not contain a mapping, the normalized alias name
// is returned.
func ResolveModelAlias(model string, aliases map[string]string) string {
	if model == "" || aliases == nil {
		return model
	}
	normalized := NormalizeModelAlias(model)
	if !KnownModelAliases[normalized] {
		return model // concrete model name, pass through unchanged
	}
	if concrete, ok := aliases[normalized]; ok {
		return concrete
	}
	if normalized == "auto" {
		if concrete, ok := aliases["medium"]; ok {
			return concrete
		}
	}
	return normalized // alias not mapped, pass through normalized
}

// ResolveModelAliasWithLevel resolves a model alias to a concrete model
// name and optional canonical thinking level (0-100). Concrete model names
// pass through unchanged with a nil ThinkingLevel. When "auto" falls back to
// aliases["medium"] (because aliases has no "auto" entry) and levels has no
// "auto" entry, levels["medium"] applies if present.
func ResolveModelAliasWithLevel(model string, aliases map[string]string, levels map[string]int) ResolvedModelAlias {
	res := ResolvedModelAlias{
		Model: ResolveModelAlias(model, aliases),
	}
	if model == "" || len(levels) == 0 {
		return res
	}
	normalized := NormalizeModelAlias(model)
	if !KnownModelAliases[normalized] {
		return res
	}
	if lvl, ok := levels[normalized]; ok {
		v := lvl
		res.ThinkingLevel = &v
		return res
	}
	if normalized == "auto" {
		_, hasAuto := aliases["auto"]
		_, hasMedium := aliases["medium"]
		if !hasAuto && hasMedium {
			if lvl, ok := levels["medium"]; ok {
				v := lvl
				res.ThinkingLevel = &v
			}
		}
	}
	return res
}

// ValidateModelAliasThinkingLevels checks that every key in levels is a
// recognized size alias (KnownModelAliases) and every value is in 0..100.
// Keys absent from aliases are allowed (they apply to the pass-through alias
// name) and returned as warnings.
func ValidateModelAliasThinkingLevels(levels map[string]int, aliases map[string]string) ([]string, error) {
	if len(levels) == 0 {
		return nil, nil
	}
	keys := make([]string, 0, len(levels))
	for k := range levels {
		keys = append(keys, k)
	}
	sort.Strings(keys)

	var warnings []string
	for _, k := range keys {
		if !KnownModelAliases[k] {
			return nil, fmt.Errorf("model_alias_thinking_levels: unknown size alias %q (must be one of auto, small, medium, large, extra-large)", k)
		}
		v := levels[k]
		if v < 0 || v > 100 {
			return nil, fmt.Errorf("model_alias_thinking_levels[%q]: thinking level must be between 0 and 100, got %d", k, v)
		}
		if _, ok := aliases[k]; !ok {
			warnings = append(warnings, fmt.Sprintf("model_alias_thinking_levels[%q] has no corresponding entry in model_aliases", k))
		}
	}
	return warnings, nil
}

func MergeScionConfig(base, override *api.ScionConfig) *api.ScionConfig {
	if base == nil {
		base = &api.ScionConfig{}
	}
	if override == nil {
		return base
	}

	result := *base // Shallow copy initially

	if override.Harness != "" {
		result.Harness = override.Harness
	}
	if override.HarnessConfig != "" {
		result.HarnessConfig = override.HarnessConfig
	}
	if override.ConfigDir != "" {
		result.ConfigDir = override.ConfigDir
	}
	if override.Env != nil {
		newEnv := make(map[string]string, len(base.Env)+len(override.Env))
		for k, v := range base.Env {
			newEnv[k] = v
		}
		for k, v := range override.Env {
			newEnv[k] = v
		}
		result.Env = newEnv
	}
	if override.Volumes != nil {
		newVolumes := make([]api.VolumeMount, 0, len(base.Volumes)+len(override.Volumes))
		newVolumes = append(newVolumes, base.Volumes...)
		newVolumes = append(newVolumes, override.Volumes...)
		result.Volumes = newVolumes
	}
	if override.Detached != nil {
		result.Detached = override.Detached
	}
	if len(override.CommandArgs) > 0 {
		result.CommandArgs = override.CommandArgs
	}
	if override.TaskFlag != "" {
		result.TaskFlag = override.TaskFlag
	}
	if override.Model != "" {
		result.Model = override.Model
	}
	if override.MessageMode != "" {
		result.MessageMode = override.MessageMode
	}
	if override.GitIdentity != nil {
		result.GitIdentity = override.GitIdentity.Clone()
	}
	// ThinkingLevel is a *int: nil means "unset", so a nil override never
	// clobbers a base value. Copy the pointee rather than the pointer — the
	// merge's shallow copy above already aliases base's fields, and adding a
	// second alias to a caller-owned struct is a trap for the next editor
	// (at provision.go the override is opts.InlineConfig, which is reachable
	// from the broker's request struct).
	if override.ThinkingLevel != nil {
		v := *override.ThinkingLevel
		result.ThinkingLevel = &v
	}
	// Secrets is deliberately NOT cased here. Secrets reach agents via
	// start_context.go; a merge case would create a second, competing secret
	// channel with its own precedence rules.
	if override.Kubernetes != nil {
		result.Kubernetes = mergeKubernetesConfig(result.Kubernetes, override.Kubernetes)
	}
	if override.Substrate != nil {
		result.Substrate = mergeSubstrateConfig(result.Substrate, override.Substrate)
	}
	if override.Resources != nil {
		result.Resources = MergeResourceSpec(result.Resources, override.Resources)
	}
	if override.AuthSelectedType != "" {
		result.AuthSelectedType = override.AuthSelectedType
	}
	if override.Image != "" {
		result.Image = override.Image
	}
	if override.Services != nil {
		result.Services = override.Services
	}
	if override.MCPServers != nil {
		merged := make(map[string]api.MCPServerConfig, len(base.MCPServers)+len(override.MCPServers))
		for k, v := range base.MCPServers {
			merged[k] = v
		}
		for k, v := range override.MCPServers {
			merged[k] = v
		}
		result.MCPServers = merged
	}
	// Count limits are *int (ptone/scion#5605): a set override wins, 0
	// ("no limit") included, so an explicit Unlimited overrides an
	// inherited limit. Copy the pointee, as for ThinkingLevel.
	if override.MaxTurns != nil {
		result.MaxTurns = api.CloneIntPtr(override.MaxTurns)
	}
	if override.MaxDuration != "" {
		result.MaxDuration = override.MaxDuration
	}
	if override.CloneDepth != "" {
		result.CloneDepth = override.CloneDepth
	}
	if len(override.SparsePaths) > 0 {
		result.SparsePaths = slices.Clone(override.SparsePaths)
	} else if len(result.SparsePaths) > 0 {
		result.SparsePaths = slices.Clone(result.SparsePaths)
	}
	if override.Hub != nil {
		if result.Hub == nil {
			result.Hub = &api.AgentHubConfig{}
		}
		if override.Hub.Endpoint != "" {
			result.Hub.Endpoint = override.Hub.Endpoint
		}
	}
	if override.Telemetry != nil {
		result.Telemetry = mergeTelemetryConfig(result.Telemetry, override.Telemetry)
	}
	if override.AgentInstructions != "" {
		result.AgentInstructions = override.AgentInstructions
	}
	if override.SystemPrompt != "" {
		result.SystemPrompt = override.SystemPrompt
	}
	if override.DefaultHarnessConfig != "" {
		result.DefaultHarnessConfig = override.DefaultHarnessConfig
	}
	if override.User != "" {
		result.User = override.User
	}
	if override.Task != "" {
		result.Task = override.Task
	}
	if override.ExplicitWorkspace {
		result.ExplicitWorkspace = true
	}
	if override.EmptyPerAgentWorkspace {
		result.EmptyPerAgentWorkspace = true
	}
	if override.Branch != "" {
		result.Branch = override.Branch
	}
	if override.MaxModelCalls != nil {
		result.MaxModelCalls = api.CloneIntPtr(override.MaxModelCalls)
	}
	if override.Info != nil {
		if result.Info == nil {
			infoCopy := *override.Info
			result.Info = &infoCopy
		} else {
			infoCopy := *result.Info
			if override.Info.ID != "" {
				infoCopy.ID = override.Info.ID
			}
			if override.Info.Name != "" {
				infoCopy.Name = override.Info.Name
			}
			if override.Info.Template != "" {
				infoCopy.Template = override.Info.Template
			}
			if override.Info.Project != "" {
				infoCopy.Project = override.Info.Project
			}
			if override.Info.ProjectPath != "" {
				infoCopy.ProjectPath = override.Info.ProjectPath
			}
			if override.Info.ContainerStatus != "" {
				infoCopy.ContainerStatus = override.Info.ContainerStatus
			}
			if override.Info.Phase != "" {
				infoCopy.Phase = override.Info.Phase
			}
			if override.Info.Activity != "" {
				infoCopy.Activity = override.Info.Activity
			}
			if override.Info.Image != "" {
				infoCopy.Image = override.Info.Image
			}
			if override.Info.Runtime != "" {
				infoCopy.Runtime = override.Info.Runtime
			}
			if override.Info.Kubernetes != nil {
				infoCopy.Kubernetes = override.Info.Kubernetes
			}
			result.Info = &infoCopy
		}
	}

	// Skills: append (deferred override semantics per #230), then dedupe by
	// (base URI, As) so an explicit override skill replaces an earlier template
	// entry for the same skill (last wins).
	// Annotate override skills with "template" scope for destination-name
	// collision resolution on the local (non-hub) provisioning path.
	// Copy the slice to avoid mutating the caller's config.
	if len(override.Skills) > 0 {
		annotated := make([]api.SkillReference, len(override.Skills))
		copy(annotated, override.Skills)
		for i := range annotated {
			if annotated[i].Scope == "" {
				annotated[i].Scope = "template"
			}
		}
		result.Skills = api.DedupeSkillReferences(append(result.Skills, annotated...))
	}

	// AgentPlugins: append, annotate "template" scope, then dedupe by path
	// (last one wins). GetAgent re-merges the persisted scion-agent.json over
	// the template chain, so a plain append would grow the persisted list on
	// every re-provision. The merged list is informational, not the
	// effective set: the persisted copy of an entry keeps its old fields
	// after a template edits them, and entries a template dropped stay in
	// it. Provisioning resolves each template's own entries against its own
	// directory.
	if len(override.AgentPlugins) > 0 {
		merged := make([]api.AgentPluginReference, 0, len(base.AgentPlugins)+len(override.AgentPlugins))
		merged = append(merged, base.AgentPlugins...)
		for _, ref := range override.AgentPlugins {
			if ref.Scope == "" {
				ref.Scope = "template"
			}
			merged = append(merged, ref)
		}
		result.AgentPlugins = dedupeAgentPluginRefs(merged)
	}

	// Contexts: append across template chain and inline overrides, annotate
	// empty Scope with "template", then dedupe by normalized Name (last wins),
	// mirroring Skills and AgentPlugins (GoogleCloudPlatform/scion#625).
	if len(override.Contexts) > 0 {
		merged := make([]api.ContextItem, 0, len(base.Contexts)+len(override.Contexts))
		for _, item := range base.Contexts {
			merged = append(merged, cloneContextItem(item))
		}
		for _, item := range override.Contexts {
			cp := cloneContextItem(item)
			if cp.Scope == "" {
				cp.Scope = "template"
			}
			merged = append(merged, cp)
		}
		result.Contexts = api.DedupeContextItems(merged)
	} else if len(result.Contexts) > 0 {
		cloned := make([]api.ContextItem, len(result.Contexts))
		for i, item := range result.Contexts {
			cloned[i] = cloneContextItem(item)
		}
		result.Contexts = cloned
	}

	return &result
}

func cloneContextItem(item api.ContextItem) api.ContextItem {
	cp := item
	if item.FileMode != nil {
		mode := *item.FileMode
		cp.FileMode = &mode
	}
	if item.Git != nil {
		g := *item.Git
		cp.Git = &g
	}
	if item.URL != nil {
		u := *item.URL
		cp.URL = &u
	}
	return cp
}

// dedupeAgentPluginRefs drops every entry whose path (ignoring a leading
// "./" and redundant separators) recurs later in refs, so the last
// declaration of a path wins and keeps its position.
func dedupeAgentPluginRefs(refs []api.AgentPluginReference) []api.AgentPluginReference {
	key := func(p string) string { return filepath.Clean(strings.TrimPrefix(p, "./")) }
	last := make(map[string]int, len(refs))
	for i, r := range refs {
		last[key(r.Path)] = i
	}
	out := make([]api.AgentPluginReference, 0, len(last))
	for i, r := range refs {
		if last[key(r.Path)] == i {
			out = append(out, r)
		}
	}
	return out
}

func mergeKubernetesConfig(base, override *api.KubernetesConfig) *api.KubernetesConfig {
	if override == nil {
		return base
	}

	if base == nil {
		base = &api.KubernetesConfig{}
	}

	result := *base

	if override.Context != "" {
		result.Context = override.Context
	}
	if override.Namespace != "" {
		result.Namespace = override.Namespace
	}
	if override.RuntimeClassName != "" {
		result.RuntimeClassName = override.RuntimeClassName
	}
	if override.ServiceAccountName != "" {
		result.ServiceAccountName = override.ServiceAccountName
	}
	if override.PriorityClassName != "" {
		result.PriorityClassName = override.PriorityClassName
	}
	if override.Resources != nil {
		if result.Resources == nil {
			result.Resources = &api.K8sResources{}
		}
		result.Resources = &api.K8sResources{
			Requests: mergeMaps(result.Resources.Requests, override.Resources.Requests),
			Limits:   mergeMaps(result.Resources.Limits, override.Resources.Limits),
		}
	}
	if override.NodeSelector != nil {
		result.NodeSelector = mergeMaps(result.NodeSelector, override.NodeSelector)
	}
	if override.Tolerations != nil {
		result.Tolerations = append([]api.K8sToleration(nil), override.Tolerations...)
	}
	if override.ImagePullPolicy != "" {
		result.ImagePullPolicy = override.ImagePullPolicy
	}
	if override.SharedDirStorageClass != "" {
		result.SharedDirStorageClass = override.SharedDirStorageClass
	}
	if override.SharedDirSize != "" {
		result.SharedDirSize = override.SharedDirSize
	}
	if override.SafeToEvict != nil {
		v := *override.SafeToEvict
		result.SafeToEvict = &v
	}

	return &result
}

func mergeSubstrateConfig(base, override *api.SubstrateConfig) *api.SubstrateConfig {
	if override == nil {
		return base
	}
	var result api.SubstrateConfig
	if base != nil {
		result = *base
	}
	if override.SourceTag != "" {
		result.SourceTag = override.SourceTag
	}
	return &result
}

// mergeTelemetryConfig merges override telemetry settings on top of base.
// Non-nil override fields replace base values (last write wins).
func mergeTelemetryConfig(base, override *api.TelemetryConfig) *api.TelemetryConfig {
	if base == nil {
		cp := *override
		return &cp
	}
	result := *base

	if override.Enabled != nil {
		result.Enabled = override.Enabled
	}
	if override.Cloud != nil {
		if result.Cloud == nil {
			result.Cloud = &api.TelemetryCloudConfig{}
		} else {
			cloudCopy := *result.Cloud
			result.Cloud = &cloudCopy
		}
		if override.Cloud.Enabled != nil {
			result.Cloud.Enabled = override.Cloud.Enabled
		}
		if override.Cloud.Endpoint != "" {
			result.Cloud.Endpoint = override.Cloud.Endpoint
		}
		if override.Cloud.Protocol != "" {
			result.Cloud.Protocol = override.Cloud.Protocol
		}
		if override.Cloud.Headers != nil {
			result.Cloud.Headers = mergeMaps(result.Cloud.Headers, override.Cloud.Headers)
		}
		if override.Cloud.TLS != nil {
			if result.Cloud.TLS == nil {
				result.Cloud.TLS = &api.TelemetryTLS{}
			} else {
				tlsCopy := *result.Cloud.TLS
				result.Cloud.TLS = &tlsCopy
			}
			if override.Cloud.TLS.Enabled != nil {
				result.Cloud.TLS.Enabled = override.Cloud.TLS.Enabled
			}
			if override.Cloud.TLS.InsecureSkipVerify != nil {
				result.Cloud.TLS.InsecureSkipVerify = override.Cloud.TLS.InsecureSkipVerify
			}
			if override.Cloud.TLS.CAFile != "" {
				result.Cloud.TLS.CAFile = override.Cloud.TLS.CAFile
			}
			// The client certificate and its key are one setting: a layer
			// that sets either replaces both, so the pair never mixes
			// files from different layers. A layer that sets only one
			// leaves the other empty, which ValidateTelemetryTLS reports.
			if override.Cloud.TLS.CertFile != "" || override.Cloud.TLS.KeyFile != "" {
				result.Cloud.TLS.CertFile = override.Cloud.TLS.CertFile
				result.Cloud.TLS.KeyFile = override.Cloud.TLS.KeyFile
			}
		}
		if override.Cloud.Batch != nil {
			if result.Cloud.Batch == nil {
				result.Cloud.Batch = &api.TelemetryBatch{}
			} else {
				batchCopy := *result.Cloud.Batch
				result.Cloud.Batch = &batchCopy
			}
			if override.Cloud.Batch.MaxSize > 0 {
				result.Cloud.Batch.MaxSize = override.Cloud.Batch.MaxSize
			}
			if override.Cloud.Batch.Timeout != "" {
				result.Cloud.Batch.Timeout = override.Cloud.Batch.Timeout
			}
		}
		if override.Cloud.Provider != "" {
			result.Cloud.Provider = override.Cloud.Provider
		}
		if override.Cloud.GCPProjectID != nil {
			result.Cloud.GCPProjectID = override.Cloud.GCPProjectID
		}
		if override.Cloud.CloudLogging != nil {
			result.Cloud.CloudLogging = override.Cloud.CloudLogging
		}
	}
	if override.Hub != nil {
		if result.Hub == nil {
			result.Hub = &api.TelemetryHubConfig{}
		} else {
			hubCopy := *result.Hub
			result.Hub = &hubCopy
		}
		if override.Hub.Enabled != nil {
			result.Hub.Enabled = override.Hub.Enabled
		}
		if override.Hub.ReportInterval != "" {
			result.Hub.ReportInterval = override.Hub.ReportInterval
		}
	}
	if override.Local != nil {
		if result.Local == nil {
			result.Local = &api.TelemetryLocalConfig{}
		} else {
			localCopy := *result.Local
			result.Local = &localCopy
		}
		if override.Local.Enabled != nil {
			result.Local.Enabled = override.Local.Enabled
		}
		if override.Local.File != "" {
			result.Local.File = override.Local.File
		}
		if override.Local.Console != nil {
			result.Local.Console = override.Local.Console
		}
	}
	if override.Filter != nil {
		if result.Filter == nil {
			result.Filter = &api.TelemetryFilterConfig{}
		} else {
			filterCopy := *result.Filter
			result.Filter = &filterCopy
		}
		if override.Filter.Enabled != nil {
			result.Filter.Enabled = override.Filter.Enabled
		}
		if override.Filter.RespectDebugMode != nil {
			result.Filter.RespectDebugMode = override.Filter.RespectDebugMode
		}
		if override.Filter.Events != nil {
			if result.Filter.Events == nil {
				result.Filter.Events = &api.TelemetryEventsConfig{}
			} else {
				eventsCopy := *result.Filter.Events
				result.Filter.Events = &eventsCopy
			}
			if override.Filter.Events.Include != nil {
				result.Filter.Events.Include = override.Filter.Events.Include
			}
			if override.Filter.Events.Exclude != nil {
				result.Filter.Events.Exclude = override.Filter.Events.Exclude
			}
		}
		if override.Filter.Attributes != nil {
			if result.Filter.Attributes == nil {
				result.Filter.Attributes = &api.TelemetryAttributesConfig{}
			} else {
				attrCopy := *result.Filter.Attributes
				result.Filter.Attributes = &attrCopy
			}
			if override.Filter.Attributes.Redact != nil {
				result.Filter.Attributes.Redact = override.Filter.Attributes.Redact
			}
			if override.Filter.Attributes.Hash != nil {
				result.Filter.Attributes.Hash = override.Filter.Attributes.Hash
			}
		}
		if override.Filter.Sampling != nil {
			if result.Filter.Sampling == nil {
				result.Filter.Sampling = &api.TelemetrySamplingConfig{}
			} else {
				sampCopy := *result.Filter.Sampling
				result.Filter.Sampling = &sampCopy
			}
			if override.Filter.Sampling.Default != nil {
				result.Filter.Sampling.Default = override.Filter.Sampling.Default
			}
			if override.Filter.Sampling.Rates != nil {
				// Build a fresh map: result.Filter.Sampling is only a
				// shallow copy of base, so writing into its Rates would
				// mutate the base config (for example a shared settings or
				// hub default object) and leak rates between agents.
				rates := make(map[string]float64, len(result.Filter.Sampling.Rates)+len(override.Filter.Sampling.Rates))
				for k, v := range result.Filter.Sampling.Rates {
					rates[k] = v
				}
				for k, v := range override.Filter.Sampling.Rates {
					rates[k] = v
				}
				result.Filter.Sampling.Rates = rates
			}
		}
	}
	if override.Resource != nil {
		result.Resource = mergeMaps(result.Resource, override.Resource)
	}

	return &result
}
