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

package api

import (
	"fmt"
	"regexp"
	"strings"
)

// SkillURI is the parsed representation of a skill reference URI.
type SkillURI struct {
	Registry string // "scion", "registry.example.com", etc. Default: "scion"
	Scope    string // "global", "project", "user", or "" (search)
	ScopeID  string // project ID or user ID; empty for global or search
	Name     string // kebab-case skill name
	Version  string // "1.2.3", "^1.0", "latest", "sha256:...", etc. Default: "latest"
	Raw      string // original input for error messages
}

const (
	// PlatformSkillScheme is the URI scheme (without "://") for display-only
	// platform (binary-embedded) skill entries seeded by the Hub in
	// hub_settings["injected_skills"].system. Provisioning installs platform
	// skills separately; optional entries with this scheme are skipped by skill
	// resolution, while required entries fail closed.
	PlatformSkillScheme = "scion-platform"

	skillURIScheme  = "skill://"
	defaultRegistry = "scion"
	defaultVersion  = "latest"
	maxSkillNameLen = 64
)

var validScopes = map[string]bool{
	"global":  true,
	"project": true,
	"user":    true,
}

var registryAliases = map[string]string{
	"global":  "global",
	"project": "project",
	"user":    "user",
}

var skillNameRegexp = regexp.MustCompile(`^[a-z0-9]([a-z0-9-]{0,62}[a-z0-9])?$`)

// ValidateSkillName checks that a string is a valid skill name:
// kebab-case, 1-64 chars, [a-z0-9]([a-z0-9-]*[a-z0-9])? pattern.
func ValidateSkillName(name string) error {
	if name == "" {
		return fmt.Errorf("skill name must not be empty")
	}
	if len(name) > maxSkillNameLen {
		return fmt.Errorf("skill name %q exceeds maximum length of %d characters", name, maxSkillNameLen)
	}
	if !skillNameRegexp.MatchString(name) {
		return fmt.Errorf("skill name %q must be kebab-case (lowercase alphanumeric with hyphens, no leading/trailing hyphens)", name)
	}
	return nil
}

// ParseSkillURI parses a skill URI string into its components.
// Accepts all forms from the normative grammar:
//   - Full:        skill://scion/global/scion@^1.0
//   - No reg:      skill:///global/scion@^1.0
//   - No ver:      skill://scion/global/scion
//   - Alias:       skill://global/my-skill, skill://project/my-skill@latest
//   - Single name: skill://my-skill  (equivalent to skill://scion/my-skill; AC #5)
//   - Bare:        scion
//
// Returns an error for invalid URIs (empty name, invalid scope, bad chars).
//
// skill:// URIs and bare names take no query and no fragment, so any input
// containing a '?' or '#' is rejected before it is parsed: otherwise text
// after it could be carried onward inside a parsed field (an "@1.0?..." or
// "@1.0#..." version is not validated). The error quotes raw only up to the
// first '?' or '#' and gives no detail, so whatever the caller put after it
// is never echoed.
func ParseSkillURI(raw string) (*SkillURI, error) {
	if i := strings.IndexAny(raw, "?#"); i >= 0 {
		return nil, fmt.Errorf("invalid skill URI %q: not a valid skill:// URI or bare skill name (the text from the first '?' or '#' on is not shown)", raw[:i])
	}
	return parseSkillURI(raw)
}

func parseSkillURI(raw string) (*SkillURI, error) {
	if raw == "" {
		return nil, fmt.Errorf("skill URI must not be empty")
	}

	uri := &SkillURI{Raw: raw}

	if strings.HasPrefix(raw, skillURIScheme) {
		return parseFullURI(raw, uri)
	}

	// Bare name form
	if strings.Contains(raw, "://") {
		return nil, fmt.Errorf("invalid skill URI %q: unsupported scheme (must use %q or bare name)", raw, "skill://")
	}
	if strings.Contains(raw, "/") || strings.Contains(raw, "..") {
		return nil, fmt.Errorf("invalid skill URI %q: bare names must not contain path separators or traversals", raw)
	}
	if err := ValidateSkillName(raw); err != nil {
		return nil, fmt.Errorf("invalid skill URI %q: %w", raw, err)
	}
	uri.Registry = defaultRegistry
	uri.Name = raw
	uri.Version = defaultVersion
	return uri, nil
}

func parseFullURI(raw string, uri *SkillURI) (*SkillURI, error) {
	rest := raw[len(skillURIScheme):]

	// Split off version at @ after the last path separator so that
	// authority credentials (skill://user:pass@host/...) are not confused
	// with version specifiers.
	var version string
	lastSlash := strings.LastIndex(rest, "/")
	tail := rest
	if lastSlash >= 0 {
		tail = rest[lastSlash:]
	}
	if idx := strings.LastIndex(tail, "@"); idx >= 0 {
		absIdx := idx
		if lastSlash >= 0 {
			absIdx += lastSlash
		}
		version = rest[absIdx+1:]
		rest = rest[:absIdx]
		if version == "" {
			return nil, fmt.Errorf("invalid skill URI %q: empty version after @", raw)
		}
	}

	// Strip leading 'v' prefix from version
	if version != "" {
		version = stripVersionPrefix(version)
	}

	// Split path segments
	segments := strings.Split(rest, "/")

	// First segment is the registry (may be empty for skill:///)
	registry := segments[0]
	pathSegments := segments[1:]

	if registry == "core" && len(pathSegments) >= 1 {
		name := ""
		if len(pathSegments) == 1 {
			name = pathSegments[0]
		} else if len(pathSegments) == 2 {
			name = pathSegments[1]
		}
		return nil, retiredCoreScopeError(raw, defaultRegistry, name, version)
	}

	// Handle registry aliases
	if alias, ok := registryAliases[registry]; ok {
		uri.Scope = alias
		uri.Registry = defaultRegistry

		// For alias forms like skill://project/my-skill, pathSegments are the rest
		return parseAliasPath(raw, uri, pathSegments, version)
	}

	// Single non-alias segment (e.g. skill://my-skill): treat as the skill name
	// with the default registry. The grammar comment states all qualifiers are
	// optional — skill://[registry/][scope/]name[@version] — so a bare
	// skill://name form is unambiguous and equivalent to skill://scion/name.
	// Fields are assigned inline rather than delegating to parseAliasPath to
	// keep the logic self-contained and avoid an unnecessary slice allocation.
	if len(pathSegments) == 0 && registry != "" {
		uri.Registry = defaultRegistry
		uri.Name = registry
		if err := ValidateSkillName(uri.Name); err != nil {
			return nil, fmt.Errorf("invalid skill URI %q: %w", raw, err)
		}
		if version == "" {
			uri.Version = defaultVersion
		} else {
			uri.Version = version
		}
		return uri, nil
	}

	if registry == "" {
		registry = defaultRegistry
	}
	uri.Registry = registry

	return parseScopedPath(raw, uri, pathSegments, version)
}

func parseAliasPath(raw string, uri *SkillURI, segments []string, version string) (*SkillURI, error) {
	switch len(segments) {
	case 0:
		return nil, fmt.Errorf("invalid skill URI %q: missing skill name", raw)
	case 1:
		// skill://project/my-skill — no scope ID
		uri.Name = segments[0]
	case 2:
		if uri.Scope == "global" {
			return nil, fmt.Errorf("invalid skill URI %q: global scope does not take a scope ID", raw)
		}
		// skill://project/my-proj-id/my-skill — with scope ID
		uri.ScopeID = segments[0]
		uri.Name = segments[1]
	default:
		return nil, fmt.Errorf("invalid skill URI %q: too many path segments", raw)
	}

	if err := ValidateSkillName(uri.Name); err != nil {
		return nil, fmt.Errorf("invalid skill URI %q: %w", raw, err)
	}

	if version == "" {
		uri.Version = defaultVersion
	} else {
		uri.Version = version
	}
	return uri, nil
}

func parseScopedPath(raw string, uri *SkillURI, segments []string, version string) (*SkillURI, error) {
	switch len(segments) {
	case 0:
		return nil, fmt.Errorf("invalid skill URI %q: missing skill name", raw)
	case 1:
		// skill://scion/my-skill — scope is empty (search order)
		uri.Name = segments[0]
	case 2:
		// skill://scion/global/my-skill — with scope keyword
		scope := segments[0]
		if scope == "core" {
			return nil, retiredCoreScopeError(raw, uri.Registry, segments[1], version)
		}
		if !validScopes[scope] {
			return nil, fmt.Errorf("invalid skill URI %q: unrecognized scope %q (must be global, project, or user)", raw, scope)
		}
		uri.Scope = scope
		uri.Name = segments[1]
	case 3:
		// skill://scion/project/my-proj-id/my-skill — with scope keyword and scope ID
		scope := segments[0]
		if scope == "core" {
			return nil, retiredCoreScopeError(raw, uri.Registry, segments[2], version)
		}
		if !validScopes[scope] {
			return nil, fmt.Errorf("invalid skill URI %q: unrecognized scope %q (must be global, project, or user)", raw, scope)
		}
		uri.Scope = scope
		uri.ScopeID = segments[1]
		uri.Name = segments[2]
	default:
		return nil, fmt.Errorf("invalid skill URI %q: too many path segments", raw)
	}

	if err := ValidateSkillName(uri.Name); err != nil {
		return nil, fmt.Errorf("invalid skill URI %q: %w", raw, err)
	}

	if version == "" {
		uri.Version = defaultVersion
	} else {
		uri.Version = version
	}
	return uri, nil
}

// SkillBaseURI strips a trailing version specifier from a skill URI, giving
// the key the Hub and the runtime broker both use to match references to the
// same skill: "scion://my-skill@1.0" becomes "scion://my-skill". For skill://
// and URL forms it follows ParseSkillURI: the version is an "@" in the last
// path segment, so an "@" in the authority ("skill://user@host/a") is not a
// version specifier. For SCM shorthand schemes (gh://, gl://, ado://, bb://),
// which have no authority userinfo and allow slashed branch refs such as
// "gh://o/r/.claude/skills/triage@release/v1.2", it strips from the "@" that
// follows the repository prefix ("owner/repo/"). A query or fragment
// ("?token=...") is not part of the path: it is set aside before the version
// is found and kept in the result, so "gh://o/r/s@v1?token=X" and
// "gh://o/r/s?token=X" share a key.
func SkillBaseURI(uri string) string {
	prefix, rest := "", uri
	if i := strings.Index(uri, "://"); i >= 0 {
		prefix, rest = uri[:i+3], uri[i+3:]
	}
	suffix := ""
	if i := strings.IndexAny(rest, "?#"); i >= 0 {
		rest, suffix = rest[:i], rest[i:]
	}
	switch strings.ToLower(prefix) {
	case "gh://", "gl://", "ado://", "bb://":
		if s1 := strings.IndexByte(rest, '/'); s1 >= 0 {
			if s2 := strings.IndexByte(rest[s1+1:], '/'); s2 >= 0 {
				pathStart := s1 + 1 + s2 + 1
				if i := strings.IndexByte(rest[pathStart:], '@'); i >= 0 {
					rest = rest[:pathStart+i]
				}
			}
		}
		return prefix + rest + suffix
	}
	tailStart := strings.LastIndex(rest, "/") + 1
	if i := strings.LastIndex(rest[tailStart:], "@"); i >= 0 {
		rest = rest[:tailStart+i]
	}
	return prefix + rest + suffix
}

// SkillURIScheme returns the raw scheme prefix of a skill URI.
// Note: This is NOT used for routing dispatch. The RoutingSkillResolver
// uses detectScheme() which maps full GitHub URLs to the 'gh' scheme.
// This function is a lightweight utility for non-routing scheme checks.
func SkillURIScheme(uri string) string {
	if idx := strings.Index(uri, "://"); idx > 0 {
		return strings.ToLower(uri[:idx])
	}
	return "skill"
}

func retiredCoreScopeError(raw, registry, name, version string) error {
	basePrefix := "skill://scion/global/"
	if registry != "" && registry != defaultRegistry {
		basePrefix = "skill://" + registry + "/global/"
	}
	replacement := basePrefix + "<name>"
	if name != "" && ValidateSkillName(name) == nil {
		replacement = basePrefix + name
		if version != "" {
			replacement += "@" + version
		}
	}
	return fmt.Errorf("invalid skill URI %q: the \"core\" skill scope is no longer supported; use %s instead", raw, replacement)
}

func stripVersionPrefix(v string) string {
	if strings.HasPrefix(v, "v") && len(v) > 1 {
		next := v[1]
		if next >= '0' && next <= '9' {
			return v[1:]
		}
	}
	return v
}
