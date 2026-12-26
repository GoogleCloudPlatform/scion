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

package projectbundle

import (
	"fmt"
	"net/url"
	"regexp"
	"strings"
	"unicode"

	"github.com/GoogleCloudPlatform/scion/pkg/githubfetch"
	"github.com/GoogleCloudPlatform/scion/pkg/scm"
)

const (
	// MaxTemplateURIPathDepth is the maximum number of folder path segments
	// permitted in a templates[].uri reference.
	MaxTemplateURIPathDepth = 16

	// MaxTemplateURIPathBytes is the maximum joined byte length of the
	// repo-relative folder path in a templates[].uri reference.
	MaxTemplateURIPathBytes = 1024

	// MaxTemplateURISegmentBytes is the maximum byte length of any single
	// path segment in a templates[].uri reference.
	MaxTemplateURISegmentBytes = 255

	// MaxTemplateURIRefBytes is the maximum byte length of the optional ref
	// component in a templates[].uri reference.
	MaxTemplateURIRefBytes = 255
)

var (
	templateURIGithubOwnerRe = regexp.MustCompile(`^[A-Za-z0-9](?:[A-Za-z0-9-]{0,38})$`)
	templateURIGithubRepoRe  = regexp.MustCompile(`^[A-Za-z0-9._-]{1,100}$`)
)

// ParsedTemplateURI is a validated external GitHub folder reference parsed
// from a templates[].uri manifest field.
type ParsedTemplateURI struct {
	// Source is the githubfetch.Source ready for folder resolution and fetch.
	// When parsed from an HTTPS /tree/<seg1>/<seg2>/... URL whose first
	// segment is not a full 40-hex commit SHA, Source.RefAmbiguous holds the
	// raw segments after /tree/ so ResolveRef can disambiguate slashed refs.
	Source githubfetch.Source

	// Normalized is the normalized URI string without credentials, query
	// strings, or fragments (preserving gh:// or https://github.com/ form).
	Normalized string
}

// CanonicalTemplateURIKey returns the canonical deduplication key for a
// GitHub template folder tuple (owner, repo, ref, path). Owner and repo are
// lowercased (GitHub identifiers are case-insensitive); ref and path preserve
// case. Both gh:// and https://github.com/.../tree/... references pointing to
// the same (owner, repo, ref, path) produce the same key.
func CanonicalTemplateURIKey(owner, repo, ref, relPath string) string {
	key := "gh://" + strings.ToLower(owner) + "/" + strings.ToLower(trimGitRepoSuffix(repo)) + "/" + strings.Trim(relPath, "/")
	if ref != "" {
		key += "@" + ref
	}
	return key
}

// trimGitRepoSuffix strips a trailing case-insensitive ".git" suffix from a
// GitHub repository name so gh://o/r.git/... and https://github.com/o/r.git/...
// normalize identically to gh://o/r/...
func trimGitRepoSuffix(repo string) string {
	if len(repo) >= 4 && strings.EqualFold(repo[len(repo)-4:], ".git") {
		return repo[:len(repo)-4]
	}
	return repo
}

// DedupKey returns the canonical deduplication key for p.
func (p ParsedTemplateURI) DedupKey() string {
	return CanonicalTemplateURIKey(p.Source.Owner, p.Source.Repo, p.Source.Ref, p.Source.Path)
}

// ParseTemplateURI parses and strictly validates a templates[].uri value
// offline. It accepts two GitHub folder URI forms:
//
//  1. gh://<owner>/<repo>/<path>[@<ref>]
//     Literal repo-relative folder path with at least 1 segment (no 1-segment
//     skills/ shorthand). Optional @ref (branch, tag, or 40-hex commit SHA).
//  2. https://github.com/<owner>/<repo>/tree/<ref>/<path>
//     GitHub HTTPS folder URL with explicit /tree/<ref>/<path> and at least 1
//     path segment after <ref>.
//
// Query strings (including ?token=), fragments, embedded credentials/userinfo,
// non-GitHub hosts, non-HTTPS schemes, bare repo roots, ref-only /tree/<ref>
// URLs, and non-folder URLs (/blob/, /archive/, /releases/) are rejected.
// Returned error messages never echo the raw URI or any query string.
func ParseTemplateURI(raw string) (ParsedTemplateURI, error) {
	if raw == "" {
		return ParsedTemplateURI{}, fmt.Errorf("template uri must not be empty")
	}
	if strings.TrimSpace(raw) != raw {
		return ParsedTemplateURI{}, fmt.Errorf("template uri must not have leading or trailing whitespace")
	}
	if hasControlOrFormatChar(raw) {
		return ParsedTemplateURI{}, fmt.Errorf("template uri must not contain control or format characters")
	}
	if strings.ContainsAny(raw, "?#") {
		return ParsedTemplateURI{}, fmt.Errorf("template uri must not contain query parameters or fragments")
	}

	lower := strings.ToLower(raw)
	switch {
	case strings.HasPrefix(lower, "gh://"):
		return parseGHTemplateURI(raw)
	case strings.HasPrefix(lower, "https://"):
		return parseHTTPSTemplateURI(raw)
	default:
		return ParsedTemplateURI{}, fmt.Errorf("template uri must use gh:// or https://github.com/.../tree/... form")
	}
}

func parseGHTemplateURI(raw string) (ParsedTemplateURI, error) {
	rest := raw[len("gh://"):]
	if rest == "" {
		return ParsedTemplateURI{}, fmt.Errorf("invalid gh:// template uri: expected gh://<owner>/<repo>/<path>[@<ref>]")
	}

	// Extract optional @<ref> at the last '@'. '@' is forbidden in owner, repo,
	// path segments, and ref, so at most one '@' may appear in the URI.
	var ref string
	if idx := strings.LastIndex(rest, "@"); idx >= 0 {
		ref = rest[idx+1:]
		rest = rest[:idx]
		if strings.Contains(rest, "@") {
			return ParsedTemplateURI{}, fmt.Errorf("invalid gh:// template uri: at most one @ref separator is allowed")
		}
		if !validTemplateURIRef(ref) {
			return ParsedTemplateURI{}, fmt.Errorf("invalid gh:// template uri: invalid ref")
		}
	}

	if strings.HasPrefix(rest, "/") || strings.HasSuffix(rest, "/") {
		return ParsedTemplateURI{}, fmt.Errorf("invalid gh:// template uri: path must not have leading or trailing slash")
	}

	parts := strings.Split(rest, "/")
	if len(parts) < 3 {
		return ParsedTemplateURI{}, fmt.Errorf("invalid gh:// template uri: expected gh://<owner>/<repo>/<path>[@<ref>] with at least one folder path segment")
	}
	for _, p := range parts {
		if p == "" {
			return ParsedTemplateURI{}, fmt.Errorf("invalid gh:// template uri: empty path component")
		}
	}

	owner := parts[0]
	repo := trimGitRepoSuffix(parts[1])
	if err := validateGitHubOwnerRepo(owner, repo); err != nil {
		return ParsedTemplateURI{}, fmt.Errorf("invalid gh:// template uri: %w", err)
	}

	pathParts := parts[2:]
	if err := validateTemplateURIPathSegments(pathParts); err != nil {
		return ParsedTemplateURI{}, fmt.Errorf("invalid gh:// template uri: %w", err)
	}

	joinedPath := strings.Join(pathParts, "/")
	normalized := "gh://" + owner + "/" + repo + "/" + joinedPath
	if ref != "" {
		normalized += "@" + ref
	}

	return ParsedTemplateURI{
		Source: githubfetch.Source{
			Owner: owner,
			Repo:  repo,
			Ref:   ref,
			Path:  joinedPath,
		},
		Normalized: normalized,
	}, nil
}

func parseHTTPSTemplateURI(raw string) (ParsedTemplateURI, error) {
	u, err := url.Parse(raw)
	if err != nil || !strings.EqualFold(u.Scheme, "https") || u.Opaque != "" {
		return ParsedTemplateURI{}, fmt.Errorf("invalid GitHub template uri: must be https://github.com/<owner>/<repo>/tree/<ref>/<path>")
	}
	if u.User != nil {
		return ParsedTemplateURI{}, fmt.Errorf("invalid GitHub template uri: must not contain embedded credentials")
	}
	if !strings.EqualFold(u.Hostname(), "github.com") || (u.Port() != "" && u.Port() != "443") {
		return ParsedTemplateURI{}, fmt.Errorf("invalid GitHub template uri: host must be github.com")
	}
	if u.RawQuery != "" || u.ForceQuery || u.Fragment != "" {
		return ParsedTemplateURI{}, fmt.Errorf("template uri must not contain query parameters or fragments")
	}

	// Verify explicit /<owner>/<repo>/tree/<ref>/<path> structure before delegating
	// to githubfetch.ParseURL, which also accepts bare repo roots, ref-only /tree/<ref>,
	// and implicit-main paths without /tree/.
	trimmedPath := strings.TrimPrefix(u.Path, "/")
	if strings.HasSuffix(trimmedPath, "/") {
		return ParsedTemplateURI{}, fmt.Errorf("invalid GitHub template uri: path must not have a trailing slash")
	}
	rawParts := strings.Split(trimmedPath, "/")
	for _, p := range rawParts {
		if p == "" {
			return ParsedTemplateURI{}, fmt.Errorf("invalid GitHub template uri: empty path component")
		}
	}
	if len(rawParts) < 5 || rawParts[2] != "tree" {
		return ParsedTemplateURI{}, fmt.Errorf("invalid GitHub template uri: must have form https://github.com/<owner>/<repo>/tree/<ref>/<path>")
	}

	src, err := githubfetch.ParseURL(raw)
	if err != nil {
		return ParsedTemplateURI{}, fmt.Errorf("invalid GitHub template uri: must be https://github.com/<owner>/<repo>/tree/<ref>/<path>")
	}
	if src.Ref == "" || src.Path == "" {
		return ParsedTemplateURI{}, fmt.Errorf("invalid GitHub template uri: must include both ref and folder path after /tree/")
	}
	src.Repo = trimGitRepoSuffix(src.Repo)
	if err := validateGitHubOwnerRepo(src.Owner, src.Repo); err != nil {
		return ParsedTemplateURI{}, fmt.Errorf("invalid GitHub template uri: %w", err)
	}
	if !validTemplateURIRef(src.Ref) {
		return ParsedTemplateURI{}, fmt.Errorf("invalid GitHub template uri: invalid ref")
	}

	pathParts := strings.Split(src.Path, "/")
	if err := validateTemplateURIPathSegments(pathParts); err != nil {
		return ParsedTemplateURI{}, fmt.Errorf("invalid GitHub template uri: %w", err)
	}
	// Also validate any RefAmbiguous segments (which include src.Ref + pathParts).
	if len(src.RefAmbiguous) > 0 {
		for _, seg := range src.RefAmbiguous {
			if err := validateTemplateURISegment(seg); err != nil {
				return ParsedTemplateURI{}, fmt.Errorf("invalid GitHub template uri: %w", err)
			}
		}
	}

	normalized := "https://github.com/" + src.Owner + "/" + src.Repo + "/tree/" + src.Ref + "/" + src.Path
	return ParsedTemplateURI{
		Source:     src,
		Normalized: normalized,
	}, nil
}

func validateGitHubOwnerRepo(owner, repo string) error {
	if !scm.ValidSegment(owner) || !templateURIGithubOwnerRe.MatchString(owner) {
		return fmt.Errorf("invalid owner")
	}
	if !scm.ValidSegment(repo) || !templateURIGithubRepoRe.MatchString(repo) ||
		strings.Contains(repo, "..") || strings.EqualFold(repo, ".git") {
		return fmt.Errorf("invalid repository name")
	}
	return nil
}

func validateTemplateURIPathSegments(segs []string) error {
	if len(segs) == 0 {
		return fmt.Errorf("folder path must have at least one segment")
	}
	if len(segs) > MaxTemplateURIPathDepth {
		return fmt.Errorf("folder path exceeds maximum depth of %d segments", MaxTemplateURIPathDepth)
	}
	joined := strings.Join(segs, "/")
	if len(joined) > MaxTemplateURIPathBytes {
		return fmt.Errorf("folder path exceeds maximum length of %d bytes", MaxTemplateURIPathBytes)
	}
	for _, seg := range segs {
		if err := validateTemplateURISegment(seg); err != nil {
			return err
		}
	}
	return nil
}

func validateTemplateURISegment(seg string) error {
	if seg == "" {
		return fmt.Errorf("empty path segment")
	}
	if len(seg) > MaxTemplateURISegmentBytes {
		return fmt.Errorf("path segment exceeds maximum length of %d bytes", MaxTemplateURISegmentBytes)
	}
	if hasWhitespace(seg) {
		return fmt.Errorf("path segment must not contain whitespace")
	}
	if seg == "." || seg == ".." || strings.Contains(seg, "..") {
		return fmt.Errorf("path segment must not contain dot traversal")
	}
	if strings.EqualFold(seg, ".git") {
		return fmt.Errorf("path must not contain .git segment")
	}
	if strings.ContainsAny(seg, "@:?#&\\%") || hasControlOrFormatChar(seg) {
		return fmt.Errorf("path segment contains forbidden characters")
	}
	return nil
}

func validTemplateURIRef(ref string) bool {
	if ref == "" || len(ref) > MaxTemplateURIRefBytes {
		return false
	}
	if strings.HasPrefix(ref, "/") || strings.HasSuffix(ref, "/") {
		return false
	}
	if strings.ContainsAny(ref, "@:?#&\\%") || hasWhitespace(ref) || hasControlOrFormatChar(ref) {
		return false
	}
	for _, seg := range strings.Split(ref, "/") {
		if seg == "" || seg == "." || seg == ".." || strings.Contains(seg, "..") {
			return false
		}
	}
	return true
}

func hasWhitespace(s string) bool {
	for _, r := range s {
		if unicode.IsSpace(r) {
			return true
		}
	}
	return false
}

func hasControlOrFormatChar(s string) bool {
	for _, r := range s {
		if r < 0x20 || r == 0x7f || unicode.IsControl(r) || unicode.Is(unicode.Cf, r) {
			return true
		}
	}
	return false
}
