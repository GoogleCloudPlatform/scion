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

package agent

import (
	"fmt"
	"strings"

	"github.com/GoogleCloudPlatform/scion/pkg/api"
	"github.com/GoogleCloudPlatform/scion/pkg/githubfetch"
	"github.com/GoogleCloudPlatform/scion/pkg/scm"
	"github.com/GoogleCloudPlatform/scion/pkg/scmauth"
)

// GitHubSkillRef is the parsed representation of a GitHub skill URI.
type GitHubSkillRef struct {
	Owner           string // GitHub user or organization
	Repo            string // Repository name
	SkillName       string // Leaf skill directory name
	Ref             string // Branch, tag, or commit SHA; empty = default branch
	SkillPath       string // Full path within repo (1-segment gh:// defaults to "skills/{SkillName}"; multi-segment uses explicit path)
	Raw             string // Original URI for error messages
	TokenSecretName string // Secret name from ?token= param; empty = use default credential
}

// Source converts r into a githubfetch.Source.
func (r *GitHubSkillRef) Source() githubfetch.Source {
	return githubfetch.Source{
		Owner: r.Owner,
		Repo:  r.Repo,
		Ref:   r.Ref,
		Path:  r.SkillPath,
	}
}

// ParseGitHubSkillURI parses a gh:// shorthand or full GitHub URL
// into a GitHubSkillRef.
func ParseGitHubSkillURI(uri string) (*GitHubSkillRef, error) {
	lower := strings.ToLower(uri)

	var normalized string
	switch {
	case strings.HasPrefix(lower, "gh://"):
		normalized = "gh://" + uri[len("gh://"):]
	case strings.HasPrefix(lower, "https://github.com/"):
		normalized = "https://github.com/" + uri[len("https://github.com/"):]
	case strings.HasPrefix(lower, "http://github.com/"):
		normalized = "http://github.com/" + uri[len("http://github.com/"):]
	default:
		return nil, fmt.Errorf("not a GitHub skill URI: %q", api.SkillURIWithoutQuery(uri))
	}

	var ref *GitHubSkillRef
	var err error
	if strings.HasPrefix(normalized, "gh://") {
		ref, err = parseGHShorthand(normalized)
	} else {
		ref, err = parseGitHubFullURL(normalized)
	}
	if ref != nil {
		ref.Raw = uri
	}
	return ref, err
}

const (
	maxGHSkillSegmentBytes = 255
	maxGHSkillPathDepth    = 16
	maxGHSkillPathBytes    = 1024
)

func parseGHShorthand(uri string) (*GitHubSkillRef, error) {
	// Error texts quote the URI without its query: whatever the caller put
	// there (a pasted credential instead of a secret name) is never echoed.
	shown := api.SkillURIWithoutQuery(uri)
	rest := strings.TrimPrefix(uri, "gh://")

	// Extract ?token=SECRET_NAME query param if present.
	// The ?token= must come after the @ref (if any) and after the path.
	// Supported:
	//   gh://owner/repo/skill[@ref][?token=SECRET_NAME]             (resolves skills/<skill>)
	//   gh://owner/repo/path/to/skill[@ref][?token=SECRET_NAME]     (resolves <path/to/skill>)
	var tokenSecretName string
	if qIdx := strings.Index(rest, "?"); qIdx >= 0 {
		query := rest[qIdx+1:]
		rest = rest[:qIdx]
		// Only support a single ?token= param; anything else is invalid.
		if !strings.HasPrefix(query, "token=") {
			return nil, fmt.Errorf("invalid gh:// URI %q: unsupported query parameter; only ?token=SECRET_NAME is supported", shown)
		}
		tokenSecretName = query[len("token="):]
		if tokenSecretName == "" {
			return nil, fmt.Errorf("invalid gh:// URI %q: empty ?token= value", shown)
		}
		if !scmauth.ValidSecretName(tokenSecretName) {
			return nil, fmt.Errorf("invalid gh:// URI %q: the token secret name must match [A-Z][A-Z0-9_]* (uppercase env-var style)", shown)
		}
	}

	// Split off @ref (at most one '@' is allowed before '?'; '@' is rejected in path segments below).
	var ref string
	if idx := strings.LastIndex(rest, "@"); idx >= 0 {
		ref = rest[idx+1:]
		rest = rest[:idx]
		if !validGHRef(ref) {
			return nil, fmt.Errorf("invalid gh:// URI %q: invalid ref %q", shown, ref)
		}
	}

	parts := strings.Split(rest, "/")
	if len(parts) < 3 {
		return nil, fmt.Errorf("invalid gh:// URI %q: expected gh://owner/repo/skill-name[@ref][?token=SECRET_NAME]", shown)
	}
	for _, p := range parts {
		if p == "" {
			return nil, fmt.Errorf("invalid gh:// URI %q: empty path component", shown)
		}
	}
	if !scm.ValidSegment(parts[0]) {
		return nil, fmt.Errorf("invalid gh:// URI %q: invalid owner %q", shown, parts[0])
	}
	if !scm.ValidSegment(parts[1]) {
		return nil, fmt.Errorf("invalid gh:// URI %q: invalid repo %q", shown, parts[1])
	}
	pathParts := parts[2:]
	if len(pathParts) > maxGHSkillPathDepth {
		return nil, fmt.Errorf("invalid gh:// URI %q: skill path exceeds maximum depth of %d segments", shown, maxGHSkillPathDepth)
	}
	joinedPath := strings.Join(pathParts, "/")
	if len(joinedPath) > maxGHSkillPathBytes {
		return nil, fmt.Errorf("invalid gh:// URI %q: skill path exceeds maximum length of %d bytes", shown, maxGHSkillPathBytes)
	}
	for i, p := range pathParts {
		label := "path segment"
		if i == len(pathParts)-1 {
			label = "skill name"
		}
		if len(p) > maxGHSkillSegmentBytes {
			return nil, fmt.Errorf("invalid gh:// URI %q: %s exceeds maximum length of %d bytes", shown, label, maxGHSkillSegmentBytes)
		}
		if strings.TrimSpace(p) != p {
			return nil, fmt.Errorf("invalid gh:// URI %q: %s must not have leading or trailing whitespace", shown, label)
		}
		if p == "." || strings.Contains(p, "..") {
			return nil, fmt.Errorf("invalid gh:// URI %q: %s must not be '.' or contain '..'", shown, label)
		}
		if strings.ContainsAny(p, "@:?#&=\\") || hasASCIIControlChar(p) {
			return nil, fmt.Errorf("invalid gh:// URI %q: %s contains invalid characters", shown, label)
		}
	}

	skillName := pathParts[len(pathParts)-1]
	skillPath := "skills/" + skillName
	if len(pathParts) > 1 {
		skillPath = joinedPath
	}

	return &GitHubSkillRef{
		Owner:           parts[0],
		Repo:            parts[1],
		SkillName:       skillName,
		Ref:             ref,
		SkillPath:       skillPath,
		Raw:             uri,
		TokenSecretName: tokenSecretName,
	}, nil
}

func validGHRef(ref string) bool {
	if ref == "" || len(ref) > maxGHSkillSegmentBytes {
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

// parseGitHubFullURL parses a full GitHub URL into a GitHubSkillRef.
// Supports:
//
//	https://github.com/owner/repo/tree/ref/path/to/skill-name
//	https://github.com/owner/repo/tree/ref/skills/skill-name
func parseGitHubFullURL(uri string) (*GitHubSkillRef, error) {
	// Error texts quote the URI without its query: whatever the caller put
	// there (a pasted credential instead of a secret name) is never echoed.
	shown := api.SkillURIWithoutQuery(uri)
	rest := uri
	for _, prefix := range []string{"https://github.com/", "http://github.com/"} {
		if strings.HasPrefix(rest, prefix) {
			rest = strings.TrimPrefix(rest, prefix)
			break
		}
	}

	// Strip ?token=SECRET_NAME query parameter before path parsing.
	// If present, validate it and carry it through to the result.
	// Any other query string (or a malformed ?token=) is an error.
	var tokenSecretName string
	if qIdx := strings.Index(rest, "?"); qIdx >= 0 {
		query := rest[qIdx+1:]
		rest = rest[:qIdx]
		if !strings.HasPrefix(query, "token=") {
			return nil, fmt.Errorf("invalid GitHub URL %q: unsupported query parameter; only ?token=SECRET_NAME is supported", shown)
		}
		tokenSecretName = query[len("token="):]
		if tokenSecretName == "" {
			return nil, fmt.Errorf("invalid GitHub URL %q: empty ?token= value", shown)
		}
		if !scmauth.ValidSecretName(tokenSecretName) {
			return nil, fmt.Errorf("invalid GitHub URL %q: the token secret name must match [A-Z][A-Z0-9_]* (uppercase env-var style)", shown)
		}
	}

	// Expected: owner/repo/tree/ref/path/to/skill-name
	parts := strings.SplitN(rest, "/", 5)
	if len(parts) < 5 || parts[2] != "tree" {
		return nil, fmt.Errorf("invalid GitHub URL %q: expected https://github.com/owner/repo/tree/ref/path/to/skill", shown)
	}

	owner := parts[0]
	repo := parts[1]
	if !scm.ValidSegment(owner) {
		return nil, fmt.Errorf("invalid GitHub URL %q: invalid owner %q", shown, owner)
	}
	if !scm.ValidSegment(repo) {
		return nil, fmt.Errorf("invalid GitHub URL %q: invalid repo %q", shown, repo)
	}
	refAndPath := parts[3] + "/" + parts[4]

	// Split ref from path: assume first segment is the ref.
	// For ambiguous cases (multi-segment refs), use gh:// shorthand with @ref.
	refParts := strings.SplitN(refAndPath, "/", 2)
	if len(refParts) < 2 {
		return nil, fmt.Errorf("invalid GitHub URL %q: missing skill path after ref", shown)
	}
	ref := refParts[0]
	if ref == "." || ref == ".." || strings.Contains(ref, ":") {
		return nil, fmt.Errorf("invalid GitHub URL %q: invalid ref %q", shown, ref)
	}
	skillFullPath := refParts[1]

	pathParts := strings.Split(skillFullPath, "/")
	skillName := pathParts[len(pathParts)-1]
	if skillName == "" {
		return nil, fmt.Errorf("invalid GitHub URL %q: empty skill name", shown)
	}
	if strings.Contains(skillFullPath, "..") {
		return nil, fmt.Errorf("invalid GitHub URL %q: path must not contain '..'", shown)
	}

	return &GitHubSkillRef{
		Owner:           owner,
		Repo:            repo,
		SkillName:       skillName,
		Ref:             ref,
		SkillPath:       skillFullPath,
		Raw:             uri,
		TokenSecretName: tokenSecretName,
	}, nil
}
