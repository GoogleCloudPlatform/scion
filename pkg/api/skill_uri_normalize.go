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
	"net/url"
	"regexp"
	"slices"
	"strings"

	"github.com/GoogleCloudPlatform/scion/pkg/scm"
	"github.com/GoogleCloudPlatform/scion/pkg/scmauth"
)

// schemeName matches a URI scheme name (RFC 3986 section 3.1).
var schemeName = regexp.MustCompile(`^[A-Za-z][A-Za-z0-9+.-]*$`)

// fullHexSHARe matches a 40-character lowercase hex commit SHA.
var fullHexSHARe = regexp.MustCompile(`^[0-9a-f]{40}$`)

// validGCPComponent matches valid gcp-skill:// alias and SKILL_ID components
// (matching agent.ParseGCPSkillURI).
var validGCPComponent = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9._-]*$`)

// supportedSkillInputs lists the skill URI forms NormalizeSkillURI accepts,
// for its error texts.
const supportedSkillInputs = "supported inputs: gh://owner/repo/skill, skill://name, or a GitHub URL (https://github.com/...)"

// NormalizeSkillURI accepts a user-supplied skill URI in any supported input
// form and returns the canonical stored form.
//
// Supported input → canonical output:
//
//	gh://owner/repo/skill[@ref][?token=SECRET_NAME]
//	gh://owner/repo/path/to/skill[@ref][?token=SECRET_NAME]
//	  → validated, returned as-is (2-segment gh://owner/repo/skills/<name> collapses to gh://owner/repo/<name>)
//
//	https://github.com/owner/repo/tree/ref/skills/skill-name[?token=SECRET_NAME]
//	  → gh://owner/repo/skill-name@ref[?token=SECRET_NAME]   (shorthand)
//
//	https://github.com/owner/repo/tree/ref/other/path[?token=SECRET_NAME]
//	  → https://github.com/owner/repo/tree/ref/other/path[?token=SECRET_NAME]   (kept)
//
//	https://github.com/owner/repo/blob/ref/skills/skill-name/SKILL.md[?token=SECRET_NAME]
//	  → gh://owner/repo/skill-name@ref[?token=SECRET_NAME]   (blob: last segment stripped)
//
//	skill://[registry/][scope/]name[@version]  or  bare-name
//	  → validated via ParseSkillURI, returned as-is
//
// Returns a non-nil error with an actionable message for unsupported or
// ambiguous inputs (bare repo URL, unknown scheme, invalid component, etc.).
func NormalizeSkillURI(input string) (string, error) {
	return normalizeSkillURI(input, true)
}

// NormalizeSkillURIWithMultiProvider is NormalizeSkillURI with multi-provider
// SCM schemes (gl://, ado://, bb://, and GitLab/ADO/Bitbucket web URLs)
// gated by multiProvider. When multiProvider is false, those inputs return the
// exact unsupported-scheme error produced before multi-provider support was
// added, keeping Hub experiment-off behavior byte-identical.
func NormalizeSkillURIWithMultiProvider(input string, multiProvider bool) (string, error) {
	return normalizeSkillURI(input, multiProvider)
}

// NormalizeAgentSkillURI validates and normalizes a per-agent skill URI
// (for example CreateAgentRequest.Config.Skills). Unlike NormalizeSkillURI,
// which is used for hub-injected skills where broker-local GCP aliases are not
// permitted, NormalizeAgentSkillURI also accepts gcp-skill://alias/SKILL_ID[@version].
func NormalizeAgentSkillURI(input string, multiProvider bool) (string, error) {
	trimmed := strings.TrimSpace(input)
	if trimmed == "" {
		return "", fmt.Errorf("skill URI must not be empty")
	}
	if strings.HasPrefix(strings.ToLower(trimmed), "gcp-skill://") {
		return normalizeGCPSkillURI(trimmed)
	}
	return normalizeSkillURI(trimmed, multiProvider)
}

func normalizeGCPSkillURI(uri string) (string, error) {
	const prefix = "gcp-skill://"
	rest := uri[len(prefix):]

	// Preserve canonical lowercase scheme.
	canonical := prefix + rest

	if idx := strings.LastIndex(rest, "@"); idx >= 0 {
		version := rest[idx+1:]
		rest = rest[:idx]
		if version == "" {
			return "", fmt.Errorf("invalid gcp-skill URI %q: empty version after @", SkillURIWithoutQuery(uri))
		}
	}

	parts := strings.SplitN(rest, "/", 2)
	if len(parts) != 2 || parts[0] == "" || parts[1] == "" {
		return "", fmt.Errorf("invalid gcp-skill URI %q: expected gcp-skill://alias/SKILL_ID", SkillURIWithoutQuery(uri))
	}
	if strings.Contains(parts[1], "/") {
		return "", fmt.Errorf("invalid gcp-skill URI %q: SKILL_ID must not contain slashes", SkillURIWithoutQuery(uri))
	}
	if !validGCPComponent.MatchString(parts[0]) {
		return "", fmt.Errorf("invalid gcp-skill URI %q: invalid alias %q", SkillURIWithoutQuery(uri), parts[0])
	}
	if !validGCPComponent.MatchString(parts[1]) {
		return "", fmt.Errorf("invalid gcp-skill URI %q: invalid skill ID %q", SkillURIWithoutQuery(uri), parts[1])
	}
	return canonical, nil
}

// DedupeSkillReferences keeps only the final occurrence of each skill
// reference key (base URI plus As) and drops earlier ones, preserving the
// relative order of the references that remain. The key ignores a version
// specifier, so a later reference to a newer version of a skill replaces the
// entry for the older one.
func DedupeSkillReferences(refs []SkillReference) []SkillReference {
	if len(refs) < 2 {
		return refs
	}
	type key struct{ uri, as string }
	last := make(map[key]int, len(refs))
	for i, ref := range refs {
		last[key{SkillBaseURI(ref.URI), ref.As}] = i
	}
	out := make([]SkillReference, 0, len(last))
	for i, ref := range refs {
		if last[key{SkillBaseURI(ref.URI), ref.As}] == i {
			out = append(out, ref)
		}
	}
	return out
}

func normalizeSkillURI(input string, multiProvider bool) (string, error) {
	input = strings.TrimSpace(input)
	if input == "" {
		return "", fmt.Errorf("skill URI must not be empty")
	}

	lower := strings.ToLower(input)

	switch {
	case strings.HasPrefix(lower, "gh://"):
		return normalizeGHShorthand(input)
	case multiProvider && strings.HasPrefix(lower, "gl://"):
		return normalizeSCMShorthand(scm.GitLab, input)
	case multiProvider && strings.HasPrefix(lower, "ado://"):
		return normalizeSCMShorthand(scm.AzureDevOps, input)
	case multiProvider && strings.HasPrefix(lower, "bb://"):
		return normalizeSCMShorthand(scm.Bitbucket, input)
	case strings.HasPrefix(lower, "https://github.com/"),
		strings.HasPrefix(lower, "http://github.com/"):
		return normalizeGitHubURL(input)
	case multiProvider && strings.HasPrefix(lower, "https://"):
		if u, err := url.Parse(input); err == nil && u.Opaque == "" && u.Hostname() != "" {
			if entry, ok := scm.DefaultHostTable().LookupWebHost(u.Hostname()); ok && entry.Provider != scm.GitHub {
				return normalizeSCMWebURL(entry, input)
			}
		}
		return "", fmt.Errorf("unsupported scheme %q; %s", input[:strings.Index(input, "://")], supportedSkillInputs)
	case strings.HasPrefix(lower, "scion://"):
		return "", fmt.Errorf("scion:// is not a supported scheme; use skill:// for hub-bank skills")
	case strings.HasPrefix(lower, "skill://"):
		if _, err := ParseSkillURI(input); err != nil {
			return "", err
		}
		return input, nil
	case strings.Contains(input, "://"):
		// Unknown scheme. The error quotes the text before "://" only when
		// it is a scheme name; anything else (a query, user info) is not
		// echoed.
		scheme := input[:strings.Index(input, "://")]
		if !schemeName.MatchString(scheme) {
			return "", fmt.Errorf("unsupported scheme; %s", supportedSkillInputs)
		}
		return "", fmt.Errorf("unsupported scheme %q; %s", scheme, supportedSkillInputs)
	default:
		// Bare skill name
		if _, err := ParseSkillURI(input); err != nil {
			return "", err
		}
		return input, nil
	}
}

const (
	maxGHSkillSegmentBytes = 255
	maxGHSkillPathDepth    = 16
	maxGHSkillPathBytes    = 1024
)

// normalizeGHShorthand validates a gh:// URI and returns its canonical form.
// The grammar is:
//   - gh://owner/repo/skill-name[@ref][?token=SECRET_NAME]        (resolves skills/<skill-name>)
//   - gh://owner/repo/path/to/skill[@ref][?token=SECRET_NAME]     (resolves <path/to/skill>)
//
// A 2-segment path starting with lowercase "skills/" (gh://owner/repo/skills/<name>)
// collapses to the compact gh://owner/repo/<name> shorthand so both spellings share
// one canonical URI for deduplication and uniqueness.
// This mirrors parseGHShorthand in pkg/agent/github_uri.go.
func normalizeGHShorthand(uri string) (string, error) {
	// Error texts quote the URI without its query: whatever the caller put
	// there (a pasted credential instead of a secret name) is never echoed.
	shown := SkillURIWithoutQuery(uri)
	rest := uri[len("gh://"):]

	// Extract ?token=SECRET_NAME query param, which must be the last component.
	var tokenSuffix string
	if qIdx := strings.Index(rest, "?"); qIdx >= 0 {
		query := rest[qIdx+1:]
		rest = rest[:qIdx]
		if !strings.HasPrefix(query, "token=") {
			return "", fmt.Errorf("invalid gh:// URI %q: unsupported query parameter; only ?token=SECRET_NAME is supported", shown)
		}
		tokenName := query[len("token="):]
		if tokenName == "" {
			return "", fmt.Errorf("invalid gh:// URI %q: empty ?token= value", shown)
		}
		if !scmauth.ValidSecretName(tokenName) {
			return "", fmt.Errorf("invalid gh:// URI %q: the token secret name must match [A-Z][A-Z0-9_]* (uppercase env-var style)", shown)
		}
		tokenSuffix = "?" + query
	}

	// Extract @ref (split at last @; '@' is rejected in path segments below so at most one '@' may appear before '?').
	var refSuffix string
	if idx := strings.LastIndex(rest, "@"); idx >= 0 {
		ref := rest[idx+1:]
		rest = rest[:idx]
		if !validSCMRef(ref) {
			return "", fmt.Errorf("invalid gh:// URI %q: invalid ref %q", shown, ref)
		}
		refSuffix = "@" + ref
	}

	// Expect owner/repo followed by a 1-segment skill name or multi-segment path.
	parts := strings.Split(rest, "/")
	if len(parts) < 3 {
		return "", fmt.Errorf("invalid gh:// URI %q: expected gh://owner/repo/skill-name[@ref][?token=SECRET_NAME]", shown)
	}
	for _, p := range parts {
		if p == "" {
			return "", fmt.Errorf("invalid gh:// URI %q: empty path component", shown)
		}
	}
	if !scm.ValidSegment(parts[0]) {
		return "", fmt.Errorf("invalid gh:// URI %q: invalid owner %q (must match [a-zA-Z0-9._-]+)", shown, parts[0])
	}
	if !scm.ValidSegment(parts[1]) {
		return "", fmt.Errorf("invalid gh:// URI %q: invalid repo %q (must match [a-zA-Z0-9._-]+)", shown, parts[1])
	}
	pathParts := parts[2:]
	if len(pathParts) > maxGHSkillPathDepth {
		return "", fmt.Errorf("invalid gh:// URI %q: skill path exceeds maximum depth of %d segments", shown, maxGHSkillPathDepth)
	}
	joinedPath := strings.Join(pathParts, "/")
	if len(joinedPath) > maxGHSkillPathBytes {
		return "", fmt.Errorf("invalid gh:// URI %q: skill path exceeds maximum length of %d bytes", shown, maxGHSkillPathBytes)
	}
	for i, p := range pathParts {
		label := "path segment"
		if i == len(pathParts)-1 {
			label = "skill name"
		}
		if len(p) > maxGHSkillSegmentBytes {
			return "", fmt.Errorf("invalid gh:// URI %q: %s exceeds maximum length of %d bytes", shown, label, maxGHSkillSegmentBytes)
		}
		if strings.TrimSpace(p) != p {
			return "", fmt.Errorf("invalid gh:// URI %q: invalid %s %q", shown, label, p)
		}
		if p == "." || strings.Contains(p, "..") || strings.ContainsAny(p, "@:?#&=\\") || hasASCIIControlChar(p) {
			return "", fmt.Errorf("invalid gh:// URI %q: invalid %s %q", shown, label, p)
		}
	}

	if len(pathParts) == 2 && pathParts[0] == "skills" {
		rest = parts[0] + "/" + parts[1] + "/" + pathParts[1]
	}

	return "gh://" + rest + refSuffix + tokenSuffix, nil
}

// normalizeGitHubURL transforms a full GitHub URL (tree or blob form) into
// the canonical stored form.
//
// tree URLs with a skills/skill-name path → gh://owner/repo/skill-name@ref
// tree URLs with any other path            → full URL (kept, with https://)
// blob URLs                               → last segment stripped, then same rules as tree
func normalizeGitHubURL(uri string) (string, error) {
	// Error texts quote the URI without its query: whatever the caller put
	// there (a pasted credential instead of a secret name) is never echoed.
	shown := SkillURIWithoutQuery(uri)
	// Determine the path part after the scheme+host, preserving original case.
	var rest string
	for _, prefix := range []string{"https://github.com/", "http://github.com/"} {
		if strings.HasPrefix(strings.ToLower(uri), prefix) {
			rest = uri[len(prefix):]
			break
		}
	}

	// Extract ?token=SECRET_NAME before path parsing.
	var tokenSuffix string
	if qIdx := strings.Index(rest, "?"); qIdx >= 0 {
		query := rest[qIdx+1:]
		rest = rest[:qIdx]
		if !strings.HasPrefix(query, "token=") {
			return "", fmt.Errorf("invalid GitHub URL %q: unsupported query parameter; only ?token=SECRET_NAME is supported", shown)
		}
		tokenName := query[len("token="):]
		if tokenName == "" {
			return "", fmt.Errorf("invalid GitHub URL %q: empty ?token= value", shown)
		}
		if !scmauth.ValidSecretName(tokenName) {
			return "", fmt.Errorf("invalid GitHub URL %q: the token secret name must match [A-Z][A-Z0-9_]* (uppercase env-var style)", shown)
		}
		tokenSuffix = "?" + query
	}

	// Split: owner / repo / keyword / ref / path...
	// Use SplitN 5 so the path portion is kept whole.
	parts := strings.SplitN(rest, "/", 5)
	if len(parts) < 4 {
		return "", fmt.Errorf("invalid GitHub URL %q: expected https://github.com/owner/repo/tree/ref/path/to/skill", shown)
	}

	owner := parts[0]
	repo := parts[1]
	keyword := strings.ToLower(parts[2])
	ref := parts[3]

	if !scm.ValidSegment(owner) {
		return "", fmt.Errorf("invalid GitHub URL %q: invalid owner %q", shown, owner)
	}
	if !scm.ValidSegment(repo) {
		return "", fmt.Errorf("invalid GitHub URL %q: invalid repo %q", shown, repo)
	}
	if ref == "" || ref == "." || ref == ".." {
		return "", fmt.Errorf("invalid GitHub URL %q: empty or invalid ref %q", shown, ref)
	}

	var skillFullPath string
	switch keyword {
	case "tree":
		if len(parts) < 5 || parts[4] == "" {
			return "", fmt.Errorf("invalid GitHub URL %q: missing skill path after ref; example: https://github.com/owner/repo/tree/main/skills/my-skill", shown)
		}
		skillFullPath = parts[4]
	case "blob":
		if len(parts) < 5 || parts[4] == "" {
			return "", fmt.Errorf("invalid GitHub URL %q: missing file path after ref", shown)
		}
		filePath := parts[4]
		// Blob URLs always end in a filename; strip the last segment to get
		// the skill directory.
		if idx := strings.LastIndex(filePath, "/"); idx >= 0 {
			filePath = filePath[:idx]
		} else {
			// No slash means the file is at the repo root — no skill directory.
			return "", fmt.Errorf("invalid GitHub URL %q: cannot determine skill directory from blob URL (no parent directory)", shown)
		}
		if filePath == "" {
			return "", fmt.Errorf("invalid GitHub URL %q: cannot determine skill directory from blob URL", shown)
		}
		skillFullPath = filePath
	default:
		return "", fmt.Errorf("invalid GitHub URL %q: expected /tree/ or /blob/ after owner/repo, got /%s/", shown, parts[2])
	}

	if strings.Contains(skillFullPath, "..") {
		return "", fmt.Errorf("invalid GitHub URL %q: path must not contain '..'", shown)
	}

	// Try to produce the compact gh:// shorthand.
	// The shorthand maps gh://owner/repo/skill-name → skills/skill-name in the
	// repo (implicit "skills/" prefix). Only use it for paths of exactly that form.
	pathParts := strings.Split(skillFullPath, "/")
	if len(pathParts) == 2 && strings.ToLower(pathParts[0]) == "skills" && pathParts[1] != "" {
		skillName := pathParts[1]
		if strings.Contains(skillName, "..") || strings.ContainsAny(skillName, "?#&=") {
			return "", fmt.Errorf("invalid GitHub URL %q: invalid skill name %q", shown, skillName)
		}
		return "gh://" + owner + "/" + repo + "/" + skillName + "@" + ref + tokenSuffix, nil
	}

	// Non-standard path: keep as full canonical tree URL (resolver handles it).
	return "https://github.com/" + owner + "/" + repo + "/tree/" + ref + "/" + skillFullPath + tokenSuffix, nil
}

// NestedGitLabGroupHint is the fixed error hint returned when a gl:// URI has
// more than 3 slash-separated segments without an explicit '//' delimiter.
const NestedGitLabGroupHint = "nested GitLab groups need '//' before the skill name"

// normalizeSCMShorthand validates a gl://, ado://, or bb:// shorthand skill URI
// and returns its canonical shorthand form.
//
// Grammar:
//   - gl://group/project/skill[@ref][?token=NAME]
//   - gl://group/sub/.../project//skill[@ref][?token=NAME]
//   - ado://org/project/repo/skill[@ref][?token=NAME]
//   - bb://workspace/repo/skill[@ref][?token=NAME]
//
// Explicit '//' is accepted for any provider; it is mandatory for gl:// when
// the repository path has more than 2 segments (total > 3 segments).
func normalizeSCMShorthand(provider scm.Provider, uri string) (string, error) {
	scheme := provider.SkillScheme()
	shown := SkillURIWithoutQuery(uri)
	rest := uri[len(scheme)+len("://"):]

	if strings.Contains(rest, "#") {
		return "", fmt.Errorf("invalid %s:// URI %q: fragments are not supported", scheme, shown)
	}

	var tokenSuffix string
	if qIdx := strings.Index(rest, "?"); qIdx >= 0 {
		query := rest[qIdx+1:]
		rest = rest[:qIdx]
		if !strings.HasPrefix(query, "token=") {
			return "", fmt.Errorf("invalid %s:// URI %q: unsupported query parameter; only ?token=SECRET_NAME is supported", scheme, shown)
		}
		tokenName := query[len("token="):]
		if tokenName == "" {
			return "", fmt.Errorf("invalid %s:// URI %q: empty ?token= value", scheme, shown)
		}
		if !scmauth.ValidSecretName(tokenName) {
			return "", fmt.Errorf("invalid %s:// URI %q: the token secret name must match [A-Z][A-Z0-9_]* (uppercase env-var style)", scheme, shown)
		}
		tokenSuffix = "?" + query
	}

	var refSuffix string
	if idx := strings.LastIndex(rest, "@"); idx >= 0 {
		ref := rest[idx+1:]
		rest = rest[:idx]
		if !validSCMRef(ref) {
			return "", fmt.Errorf("invalid %s:// URI %q: invalid ref %q", scheme, shown, ref)
		}
		refSuffix = "@" + ref
	}

	repoParts, skillName, err := splitSCMShorthandPath(provider, rest, shown)
	if err != nil {
		return "", err
	}

	if provider == scm.GitLab && len(repoParts) > 2 {
		return scheme + "://" + strings.Join(repoParts, "/") + "//" + skillName + refSuffix + tokenSuffix, nil
	}
	return scheme + "://" + strings.Join(repoParts, "/") + "/" + skillName + refSuffix + tokenSuffix, nil
}

func splitSCMShorthandPath(provider scm.Provider, rest, shown string) (repoParts []string, skillName string, err error) {
	scheme := provider.SkillScheme()
	if before, after, hasDelim := strings.Cut(rest, "//"); hasDelim {
		if strings.Contains(after, "//") {
			return nil, "", fmt.Errorf("invalid %s:// URI %q: multiple '//' delimiters are not allowed", scheme, shown)
		}
		if before == "" || after == "" {
			return nil, "", fmt.Errorf("invalid %s:// URI %q: empty path component", scheme, shown)
		}
		if strings.Contains(after, "/") {
			return nil, "", fmt.Errorf("invalid %s:// URI %q: skill name after '//' must be a single segment; use a full web URL for custom paths", scheme, shown)
		}
		repoParts = strings.Split(before, "/")
		skillName = after
		switch provider {
		case scm.GitLab:
			if len(repoParts) < 2 {
				return nil, "", fmt.Errorf("invalid gl:// URI %q: expected at least group/project before '//'", shown)
			}
		case scm.AzureDevOps:
			if len(repoParts) != 3 {
				return nil, "", fmt.Errorf("invalid ado:// URI %q: expected ado://org/project/repo/skill[@ref][?token=SECRET_NAME]", shown)
			}
		case scm.Bitbucket:
			if len(repoParts) != 2 {
				return nil, "", fmt.Errorf("invalid bb:// URI %q: expected bb://workspace/repo/skill[@ref][?token=SECRET_NAME]", shown)
			}
		}
	} else {
		parts := strings.Split(rest, "/")
		switch provider {
		case scm.GitLab:
			if len(parts) > 3 {
				return nil, "", fmt.Errorf("invalid gl:// URI %q: %s", shown, NestedGitLabGroupHint)
			}
			if len(parts) < 3 {
				return nil, "", fmt.Errorf("invalid gl:// URI %q: expected gl://group/project/skill[@ref][?token=SECRET_NAME]", shown)
			}
			repoParts = parts[:2]
			skillName = parts[2]
		case scm.AzureDevOps:
			if len(parts) != 4 {
				return nil, "", fmt.Errorf("invalid ado:// URI %q: expected ado://org/project/repo/skill[@ref][?token=SECRET_NAME]", shown)
			}
			repoParts = parts[:3]
			skillName = parts[3]
		case scm.Bitbucket:
			if len(parts) != 3 {
				return nil, "", fmt.Errorf("invalid bb:// URI %q: expected bb://workspace/repo/skill[@ref][?token=SECRET_NAME]", shown)
			}
			repoParts = parts[:2]
			skillName = parts[2]
		}
	}

	for _, seg := range repoParts {
		if seg == "" {
			return nil, "", fmt.Errorf("invalid %s:// URI %q: empty path component", scheme, shown)
		}
		if !scm.ValidSegment(seg) {
			return nil, "", fmt.Errorf("invalid %s:// URI %q: invalid repository segment %q (must match [a-zA-Z0-9._-]+)", scheme, shown, seg)
		}
	}
	if err := validateSCMSkillName(skillName, scheme+":// URI", shown); err != nil {
		return nil, "", err
	}
	return repoParts, skillName, nil
}

func validateSCMSkillName(name, label, shown string) error {
	if name == "" {
		return fmt.Errorf("invalid %s %q: empty path component", label, shown)
	}
	if name == "." || strings.Contains(name, "..") || strings.ContainsAny(name, "?#&=\\\x00") {
		return fmt.Errorf("invalid %s %q: invalid skill name %q", label, shown, name)
	}
	return nil
}

func validSCMRef(ref string) bool {
	if ref == "" || len(ref) > 255 {
		return false
	}
	if ref == "." || ref == ".." || strings.Contains(ref, "..") {
		return false
	}
	if strings.HasPrefix(ref, "/") || strings.HasSuffix(ref, "/") {
		return false
	}
	if strings.ContainsAny(ref, "@:?#\\\x00 \t\r\n") || hasASCIIControlChar(ref) {
		return false
	}
	for _, seg := range strings.Split(ref, "/") {
		if seg == "" || seg == "." || seg == ".." {
			return false
		}
	}
	return true
}

func hasASCIIControlChar(s string) bool {
	for i := 0; i < len(s); i++ {
		if s[i] < 0x20 || s[i] == 0x7f {
			return true
		}
	}
	return false
}

func normalizeSCMWebURL(entry scm.HostEntry, uri string) (string, error) {
	u, err := url.Parse(uri)
	if err != nil {
		return "", fmt.Errorf("invalid %s URL", entry.Provider.DisplayName())
	}
	if u.User != nil {
		return "", fmt.Errorf("invalid %s URL: source URL must not include a username or password", entry.Provider.DisplayName())
	}
	if u.Port() != "" && u.Port() != "443" {
		return "", fmt.Errorf("invalid %s URL: unsupported port", entry.Provider.DisplayName())
	}
	if u.Fragment != "" {
		return "", fmt.Errorf("invalid %s URL %q: fragments are not supported", entry.Provider.DisplayName(), SkillURIWithoutQuery(uri))
	}

	switch entry.Provider {
	case scm.GitLab:
		return normalizeGitLabURL(u, entry.WebHost, uri)
	case scm.AzureDevOps:
		return normalizeADOURL(u, entry.WebHost, uri)
	case scm.Bitbucket:
		return normalizeBitbucketURL(u, entry.WebHost, uri)
	default:
		return "", fmt.Errorf("unsupported scheme %q; %s", "https", supportedSkillInputs)
	}
}

func normalizeGitLabURL(u *url.URL, webHost, raw string) (string, error) {
	shown := SkillURIWithoutQuery(raw)

	var tokenSuffix string
	if u.RawQuery != "" {
		if strings.Contains(u.RawQuery, ";") {
			return "", fmt.Errorf("invalid GitLab URL %q: unsupported query parameter; only ?token=SECRET_NAME is supported", shown)
		}
		for _, param := range strings.Split(u.RawQuery, "&") {
			if param == "" {
				continue
			}
			k, v, hasEq := strings.Cut(param, "=")
			if !hasEq {
				return "", fmt.Errorf("invalid GitLab URL %q: unsupported query parameter; only ?token=SECRET_NAME is supported", shown)
			}
			switch k {
			case "token":
				if tokenSuffix != "" {
					return "", fmt.Errorf("invalid GitLab URL %q: duplicate ?token= parameter", shown)
				}
				if v == "" {
					return "", fmt.Errorf("invalid GitLab URL %q: empty ?token= value", shown)
				}
				if !scmauth.ValidSecretName(v) {
					return "", fmt.Errorf("invalid GitLab URL %q: the token secret name must match [A-Z][A-Z0-9_]* (uppercase env-var style)", shown)
				}
				tokenSuffix = "?token=" + v
			case "ref_type":
				if v != "heads" && v != "tags" {
					return "", fmt.Errorf("invalid GitLab URL %q: unsupported query parameter; only ?token=SECRET_NAME is supported", shown)
				}
			default:
				return "", fmt.Errorf("invalid GitLab URL %q: unsupported query parameter; only ?token=SECRET_NAME is supported", shown)
			}
		}
	}

	trimmed := strings.Trim(u.Path, "/")
	parts := strings.Split(trimmed, "/")
	dashIdx := slices.Index(parts, "-")
	if dashIdx < 2 || dashIdx+3 >= len(parts) {
		return "", fmt.Errorf("invalid GitLab URL %q: expected https://%s/group/project/-/tree/ref/path/to/skill", shown, webHost)
	}

	repoParts := slices.Clone(parts[:dashIdx])
	last := repoParts[len(repoParts)-1]
	if len(last) > len(".git") && strings.HasSuffix(strings.ToLower(last), ".git") {
		repoParts[len(repoParts)-1] = last[:len(last)-len(".git")]
	}
	for _, seg := range repoParts {
		if !scm.ValidSegment(seg) {
			return "", fmt.Errorf("invalid GitLab URL %q: invalid repository segment %q", shown, seg)
		}
	}

	keyword := strings.ToLower(parts[dashIdx+1])
	ref := parts[dashIdx+2]
	if !validSCMRef(ref) {
		return "", fmt.Errorf("invalid GitLab URL %q: invalid ref %q", shown, ref)
	}

	pathSegs := parts[dashIdx+3:]
	for _, seg := range pathSegs {
		if seg == "" || seg == "." || strings.Contains(seg, "..") || strings.ContainsAny(seg, "\\\x00?#") {
			return "", fmt.Errorf("invalid GitLab URL: invalid skill path")
		}
	}

	switch keyword {
	case "tree":
		// pathSegs is the skill directory path.
	case "blob":
		if len(pathSegs) < 2 {
			return "", fmt.Errorf("invalid GitLab URL %q: cannot determine skill directory from blob URL (no parent directory)", shown)
		}
		pathSegs = pathSegs[:len(pathSegs)-1]
	default:
		return "", fmt.Errorf("invalid GitLab URL %q: expected /-/tree/ or /-/blob/, got /-/%s/", shown, parts[dashIdx+1])
	}

	if len(pathSegs) == 2 && strings.EqualFold(pathSegs[0], "skills") {
		skillName := pathSegs[1]
		if err := validateSCMSkillName(skillName, "GitLab URL", shown); err != nil {
			return "", err
		}
		if len(repoParts) > 2 {
			return "gl://" + strings.Join(repoParts, "/") + "//" + skillName + "@" + ref + tokenSuffix, nil
		}
		return "gl://" + strings.Join(repoParts, "/") + "/" + skillName + "@" + ref + tokenSuffix, nil
	}

	return "https://" + webHost + "/" + strings.Join(repoParts, "/") + "/-/tree/" + ref + "/" + strings.Join(pathSegs, "/") + tokenSuffix, nil
}

func normalizeADOURL(u *url.URL, webHost, raw string) (string, error) {
	shown := SkillURIWithoutQuery(raw)

	baseURL := "https://" + strings.ToLower(u.Hostname()) + u.EscapedPath()
	repo, err := scm.ParseRemote(baseURL, scm.DefaultHostTable())
	if err != nil || repo.Provider != scm.AzureDevOps || len(repo.Path) != 3 {
		return "", fmt.Errorf("invalid Azure DevOps URL %q: expected https://%s/org/project/_git/repo?path=/skills/name", shown, webHost)
	}

	if u.RawQuery == "" || strings.Contains(u.RawQuery, ";") {
		return "", fmt.Errorf("invalid Azure DevOps URL %q: missing required path query parameter", shown)
	}
	q, err := url.ParseQuery(u.RawQuery)
	if err != nil {
		return "", fmt.Errorf("invalid Azure DevOps URL %q: invalid query string", shown)
	}

	var skillPath, versionRaw, versionRef, tokenName string
	for k, vals := range q {
		if len(vals) != 1 {
			return "", fmt.Errorf("invalid Azure DevOps URL %q: duplicate query parameter", shown)
		}
		v := vals[0]
		switch k {
		case "path":
			trimmed := strings.Trim(v, "/")
			if trimmed == "" {
				return "", fmt.Errorf("invalid Azure DevOps URL %q: empty path query parameter", shown)
			}
			for _, seg := range strings.Split(trimmed, "/") {
				if seg == "" || seg == "." || strings.Contains(seg, "..") || strings.ContainsAny(seg, "\\\x00") {
					return "", fmt.Errorf("invalid Azure DevOps URL %q: invalid skill path", shown)
				}
			}
			skillPath = trimmed
		case "version":
			ref, canonicalVer, ok := parseADOVersionForSkill(v)
			if !ok {
				return "", fmt.Errorf("invalid Azure DevOps URL %q: invalid version parameter", shown)
			}
			versionRaw = canonicalVer
			versionRef = ref
		case "token":
			if v == "" {
				return "", fmt.Errorf("invalid Azure DevOps URL %q: empty ?token= value", shown)
			}
			if !scmauth.ValidSecretName(v) {
				return "", fmt.Errorf("invalid Azure DevOps URL %q: the token secret name must match [A-Z][A-Z0-9_]* (uppercase env-var style)", shown)
			}
			tokenName = v
		default:
			return "", fmt.Errorf("invalid Azure DevOps URL %q: unsupported query parameter", shown)
		}
	}
	if skillPath == "" {
		return "", fmt.Errorf("invalid Azure DevOps URL %q: missing required path query parameter", shown)
	}

	allSegmentsValid := scm.ValidSegment(repo.Path[0]) && scm.ValidSegment(repo.Path[1]) && scm.ValidSegment(repo.Path[2])
	pathSegs := strings.Split(skillPath, "/")
	if allSegmentsValid && len(pathSegs) == 2 && strings.EqualFold(pathSegs[0], "skills") {
		skillName := pathSegs[1]
		if err := validateSCMSkillName(skillName, "Azure DevOps URL", shown); err != nil {
			return "", err
		}
		out := "ado://" + repo.Path[0] + "/" + repo.Path[1] + "/" + repo.Path[2] + "/" + skillName
		if versionRef != "" {
			out += "@" + versionRef
		}
		if tokenName != "" {
			out += "?token=" + tokenName
		}
		return out, nil
	}

	// Non-standard path (or repo segment with characters not allowed in shorthand):
	// return canonical full web URL.
	escapedPath := formatADOPathQuery(pathSegs)
	out := "https://" + webHost + "/" + url.PathEscape(repo.Path[0]) + "/" + url.PathEscape(repo.Path[1]) + "/_git/" + url.PathEscape(repo.Path[2]) + "?path=" + escapedPath
	if versionRaw != "" {
		out += "&version=" + url.QueryEscape(versionRaw)
	}
	if tokenName != "" {
		out += "&token=" + tokenName
	}
	return out, nil
}

func formatADOPathQuery(segs []string) string {
	escaped := make([]string, len(segs))
	for i, seg := range segs {
		// Escape each segment as a query component so '+', '&', '=', '%', and
		// '#' survive url.ParseQuery round-trips; use %20 for spaces.
		escaped[i] = strings.ReplaceAll(url.QueryEscape(seg), "+", "%20")
	}
	return "/" + strings.Join(escaped, "/")
}

func parseADOVersionForSkill(v string) (ref, canonical string, ok bool) {
	if len(v) < 3 {
		return "", "", false
	}
	prefix := v[:2]
	rest := v[2:]
	switch prefix {
	case "GB", "GT":
		if !validSCMRef(rest) {
			return "", "", false
		}
		return rest, prefix + rest, true
	case "GC":
		sha := strings.ToLower(rest)
		if !fullHexSHARe.MatchString(sha) {
			return "", "", false
		}
		return sha, "GC" + sha, true
	default:
		return "", "", false
	}
}

func normalizeBitbucketURL(u *url.URL, webHost, raw string) (string, error) {
	shown := SkillURIWithoutQuery(raw)

	var tokenSuffix string
	if u.RawQuery != "" {
		if !strings.HasPrefix(u.RawQuery, "token=") {
			return "", fmt.Errorf("invalid Bitbucket URL %q: unsupported query parameter; only ?token=SECRET_NAME is supported", shown)
		}
		tokenName := u.RawQuery[len("token="):]
		if tokenName == "" {
			return "", fmt.Errorf("invalid Bitbucket URL %q: empty ?token= value", shown)
		}
		if !scmauth.ValidSecretName(tokenName) {
			return "", fmt.Errorf("invalid Bitbucket URL %q: the token secret name must match [A-Z][A-Z0-9_]* (uppercase env-var style)", shown)
		}
		tokenSuffix = "?" + u.RawQuery
	}

	trimmed := strings.Trim(u.Path, "/")
	parts := strings.Split(trimmed, "/")
	if len(parts) < 5 || strings.ToLower(parts[2]) != "src" {
		return "", fmt.Errorf("invalid Bitbucket URL %q: expected https://%s/workspace/repo/src/ref/path/to/skill", shown, webHost)
	}

	workspace := parts[0]
	repo := parts[1]
	if len(repo) > len(".git") && strings.HasSuffix(strings.ToLower(repo), ".git") {
		repo = repo[:len(repo)-len(".git")]
	}
	if !scm.ValidSegment(workspace) {
		return "", fmt.Errorf("invalid Bitbucket URL %q: invalid workspace %q", shown, workspace)
	}
	if !scm.ValidSegment(repo) {
		return "", fmt.Errorf("invalid Bitbucket URL %q: invalid repo %q", shown, repo)
	}

	ref := parts[3]
	if !validSCMRef(ref) {
		return "", fmt.Errorf("invalid Bitbucket URL %q: invalid ref %q", shown, ref)
	}

	pathSegs := parts[4:]
	for _, seg := range pathSegs {
		if seg == "" || seg == "." || strings.Contains(seg, "..") || strings.ContainsAny(seg, "\\\x00?#") {
			return "", fmt.Errorf("invalid Bitbucket URL: invalid skill path")
		}
	}

	if len(pathSegs) == 2 && strings.EqualFold(pathSegs[0], "skills") {
		skillName := pathSegs[1]
		if err := validateSCMSkillName(skillName, "Bitbucket URL", shown); err != nil {
			return "", err
		}
		return "bb://" + workspace + "/" + repo + "/" + skillName + "@" + ref + tokenSuffix, nil
	}

	return "https://" + webHost + "/" + workspace + "/" + repo + "/src/" + ref + "/" + strings.Join(pathSegs, "/") + tokenSuffix, nil
}
