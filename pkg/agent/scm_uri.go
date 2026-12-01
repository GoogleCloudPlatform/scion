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
	"net/url"
	"slices"
	"strings"

	"github.com/GoogleCloudPlatform/scion/pkg/api"
	"github.com/GoogleCloudPlatform/scion/pkg/scm"
	"github.com/GoogleCloudPlatform/scion/pkg/scmauth"
	"github.com/GoogleCloudPlatform/scion/pkg/scmfetch"
)

// SCMSkillRef is the parsed representation of a multi-provider SCM skill URI
// (gl://, ado://, bb://, or a full GitLab, Azure DevOps, or Bitbucket web URL).
type SCMSkillRef struct {
	Provider        scm.Provider
	Repo            scm.Repo
	SkillName       string   // Leaf directory name
	Ref             string   // Branch, tag, or 40-hex commit SHA; empty = default branch
	RefAmbiguous    []string // Raw ref+path segments from web URLs for slashed-branch disambiguation
	SkillPath       string   // Full path within repo (shorthand: "skills/<SkillName>")
	Raw             string   // Original URI
	TokenSecretName string   // Secret name from ?token= param; empty = use convention/default
}

// Source converts r into an scmfetch.Source suitable for scmfetch.Fetcher calls.
func (r *SCMSkillRef) Source() scmfetch.Source {
	return scmfetch.Source{
		Repo:         r.Repo,
		Ref:          r.Ref,
		Path:         r.SkillPath,
		RefAmbiguous: slices.Clone(r.RefAmbiguous),
	}
}

// ParseSCMSkillURI parses a gl://, ado://, or bb:// shorthand URI or a full
// GitLab, Azure DevOps, or Bitbucket HTTPS web URL into an SCMSkillRef.
//
// Error messages never echo raw query strings or URL userinfo.
func ParseSCMSkillURI(uri string) (*SCMSkillRef, error) {
	return parseSCMSkillURIWithTable(uri, scm.DefaultHostTable())
}

func parseSCMSkillURIWithTable(uri string, hosts *scm.HostTable) (*SCMSkillRef, error) {
	if hosts == nil {
		hosts = scm.DefaultHostTable()
	}
	lower := strings.ToLower(uri)

	switch {
	case strings.HasPrefix(lower, "gl://"):
		return parseSCMShorthand(scm.GitLab, uri, hosts)
	case strings.HasPrefix(lower, "ado://"):
		return parseSCMShorthand(scm.AzureDevOps, uri, hosts)
	case strings.HasPrefix(lower, "bb://"):
		return parseSCMShorthand(scm.Bitbucket, uri, hosts)
	case strings.HasPrefix(lower, "https://"):
		return parseSCMWebURL(uri, hosts)
	default:
		return nil, fmt.Errorf("not an SCM skill URI: %q", api.SkillURIWithoutQuery(uri))
	}
}

func canonicalWebHostForProvider(provider scm.Provider, hosts *scm.HostTable) string {
	for _, e := range hosts.Entries() {
		if e.Provider == provider && e.WebHost != "" {
			return e.WebHost
		}
	}
	return ""
}

func parseSCMShorthand(provider scm.Provider, uri string, hosts *scm.HostTable) (*SCMSkillRef, error) {
	scheme := provider.SkillScheme()
	shown := api.SkillURIWithoutQuery(uri)
	rest := uri[len(scheme)+len("://"):]

	if strings.Contains(rest, "#") {
		return nil, fmt.Errorf("invalid %s:// URI %q: fragments are not supported", scheme, shown)
	}

	var tokenSecretName string
	if qIdx := strings.Index(rest, "?"); qIdx >= 0 {
		query := rest[qIdx+1:]
		rest = rest[:qIdx]
		if !strings.HasPrefix(query, "token=") {
			return nil, fmt.Errorf("invalid %s:// URI %q: unsupported query parameter; only ?token=SECRET_NAME is supported", scheme, shown)
		}
		tokenSecretName = query[len("token="):]
		if tokenSecretName == "" {
			return nil, fmt.Errorf("invalid %s:// URI %q: empty ?token= value", scheme, shown)
		}
		if !scmauth.ValidSecretName(tokenSecretName) {
			return nil, fmt.Errorf("invalid %s:// URI %q: the token secret name must match [A-Z][A-Z0-9_]* (uppercase env-var style)", scheme, shown)
		}
	}

	var ref string
	if idx := strings.LastIndex(rest, "@"); idx >= 0 {
		ref = rest[idx+1:]
		rest = rest[:idx]
		if !validSCMRefSegment(ref) {
			return nil, fmt.Errorf("invalid %s:// URI %q: invalid ref %q", scheme, shown, ref)
		}
	}

	var repoParts []string
	var skillName string
	if before, after, hasDelim := strings.Cut(rest, "//"); hasDelim {
		if strings.Contains(after, "//") {
			return nil, fmt.Errorf("invalid %s:// URI %q: multiple '//' delimiters are not allowed", scheme, shown)
		}
		if before == "" || after == "" {
			return nil, fmt.Errorf("invalid %s:// URI %q: empty path component", scheme, shown)
		}
		if strings.Contains(after, "/") {
			return nil, fmt.Errorf("invalid %s:// URI %q: skill name after '//' must be a single segment; use a full web URL for custom paths", scheme, shown)
		}
		repoParts = strings.Split(before, "/")
		skillName = after
		switch provider {
		case scm.GitLab:
			if len(repoParts) < 2 {
				return nil, fmt.Errorf("invalid gl:// URI %q: expected at least group/project before '//'", shown)
			}
		case scm.AzureDevOps:
			if len(repoParts) != 3 {
				return nil, fmt.Errorf("invalid ado:// URI %q: expected ado://org/project/repo/skill[@ref][?token=SECRET_NAME]", shown)
			}
		case scm.Bitbucket:
			if len(repoParts) != 2 {
				return nil, fmt.Errorf("invalid bb:// URI %q: expected bb://workspace/repo/skill[@ref][?token=SECRET_NAME]", shown)
			}
		}
	} else {
		parts := strings.Split(rest, "/")
		switch provider {
		case scm.GitLab:
			if len(parts) > 3 {
				return nil, fmt.Errorf("invalid gl:// URI %q: %s", shown, api.NestedGitLabGroupHint)
			}
			if len(parts) < 3 {
				return nil, fmt.Errorf("invalid gl:// URI %q: expected gl://group/project/skill[@ref][?token=SECRET_NAME]", shown)
			}
			repoParts = parts[:2]
			skillName = parts[2]
		case scm.AzureDevOps:
			if len(parts) != 4 {
				return nil, fmt.Errorf("invalid ado:// URI %q: expected ado://org/project/repo/skill[@ref][?token=SECRET_NAME]", shown)
			}
			repoParts = parts[:3]
			skillName = parts[3]
		case scm.Bitbucket:
			if len(parts) != 3 {
				return nil, fmt.Errorf("invalid bb:// URI %q: expected bb://workspace/repo/skill[@ref][?token=SECRET_NAME]", shown)
			}
			repoParts = parts[:2]
			skillName = parts[2]
		}
	}

	for _, seg := range repoParts {
		if seg == "" {
			return nil, fmt.Errorf("invalid %s:// URI %q: empty path component", scheme, shown)
		}
		if !scm.ValidSegment(seg) {
			return nil, fmt.Errorf("invalid %s:// URI %q: invalid repository segment %q", scheme, shown, seg)
		}
	}
	if skillName == "" || skillName == "." || strings.Contains(skillName, "..") || strings.ContainsAny(skillName, "?#&=\\\x00") {
		return nil, fmt.Errorf("invalid %s:// URI %q: invalid skill name %q", scheme, shown, skillName)
	}

	return &SCMSkillRef{
		Provider: provider,
		Repo: scm.Repo{
			Provider: provider,
			Host:     canonicalWebHostForProvider(provider, hosts),
			Path:     scm.RepoPath(repoParts),
		},
		SkillName:       skillName,
		Ref:             ref,
		SkillPath:       "skills/" + skillName,
		Raw:             uri,
		TokenSecretName: tokenSecretName,
	}, nil
}

func parseSCMWebURL(uri string, hosts *scm.HostTable) (*SCMSkillRef, error) {
	u, err := url.Parse(uri)
	if err != nil || u.Opaque != "" || u.Hostname() == "" {
		return nil, fmt.Errorf("invalid SCM skill URL")
	}
	if u.User != nil {
		return nil, fmt.Errorf("invalid SCM skill URL: source URL must not include a username or password")
	}
	if u.Port() != "" && u.Port() != "443" {
		return nil, fmt.Errorf("invalid SCM skill URL: unsupported port")
	}
	if u.Fragment != "" {
		return nil, fmt.Errorf("invalid SCM skill URL %q: fragments are not supported", api.SkillURIWithoutQuery(uri))
	}

	entry, ok := hosts.LookupWebHost(u.Hostname())
	if !ok || entry.Provider == scm.GitHub {
		return nil, fmt.Errorf("not an SCM skill URI: %q", api.SkillURIWithoutQuery(uri))
	}

	switch entry.Provider {
	case scm.GitLab:
		return parseGitLabSkillWebURL(u, entry, uri)
	case scm.AzureDevOps:
		return parseADOSkillWebURL(u, entry, uri, hosts)
	case scm.Bitbucket:
		return parseBitbucketSkillWebURL(u, entry, uri)
	default:
		return nil, fmt.Errorf("not an SCM skill URI: %q", api.SkillURIWithoutQuery(uri))
	}
}

func parseGitLabSkillWebURL(u *url.URL, entry scm.HostEntry, raw string) (*SCMSkillRef, error) {
	shown := api.SkillURIWithoutQuery(raw)

	var tokenSecretName string
	if u.RawQuery != "" {
		if strings.Contains(u.RawQuery, ";") {
			return nil, fmt.Errorf("invalid GitLab URL %q: unsupported query parameter; only ?token=SECRET_NAME is supported", shown)
		}
		for _, param := range strings.Split(u.RawQuery, "&") {
			if param == "" {
				continue
			}
			k, v, hasEq := strings.Cut(param, "=")
			if !hasEq {
				return nil, fmt.Errorf("invalid GitLab URL %q: unsupported query parameter; only ?token=SECRET_NAME is supported", shown)
			}
			switch k {
			case "token":
				if tokenSecretName != "" {
					return nil, fmt.Errorf("invalid GitLab URL %q: duplicate ?token= parameter", shown)
				}
				if v == "" {
					return nil, fmt.Errorf("invalid GitLab URL %q: empty ?token= value", shown)
				}
				if !scmauth.ValidSecretName(v) {
					return nil, fmt.Errorf("invalid GitLab URL %q: the token secret name must match [A-Z][A-Z0-9_]* (uppercase env-var style)", shown)
				}
				tokenSecretName = v
			case "ref_type":
				if v != "heads" && v != "tags" {
					return nil, fmt.Errorf("invalid GitLab URL %q: unsupported query parameter; only ?token=SECRET_NAME is supported", shown)
				}
			default:
				return nil, fmt.Errorf("invalid GitLab URL %q: unsupported query parameter; only ?token=SECRET_NAME is supported", shown)
			}
		}
	}

	trimmed := strings.Trim(u.Path, "/")
	parts := strings.Split(trimmed, "/")
	dashIdx := slices.Index(parts, "-")
	if dashIdx < 2 || dashIdx+3 >= len(parts) {
		return nil, fmt.Errorf("invalid GitLab URL %q: expected https://%s/group/project/-/tree/ref/path/to/skill", shown, entry.WebHost)
	}

	repoParts := slices.Clone(parts[:dashIdx])
	last := repoParts[len(repoParts)-1]
	if len(last) > len(".git") && strings.HasSuffix(strings.ToLower(last), ".git") {
		repoParts[len(repoParts)-1] = last[:len(last)-len(".git")]
	}
	for _, seg := range repoParts {
		if !scm.ValidSegment(seg) {
			return nil, fmt.Errorf("invalid GitLab URL %q: invalid repository segment %q", shown, seg)
		}
	}

	keyword := strings.ToLower(parts[dashIdx+1])
	ref := parts[dashIdx+2]
	if !validSCMRefSegment(ref) {
		return nil, fmt.Errorf("invalid GitLab URL %q: invalid ref %q", shown, ref)
	}

	pathSegs := parts[dashIdx+3:]
	for _, seg := range pathSegs {
		if seg == "" || seg == "." || strings.Contains(seg, "..") || strings.ContainsAny(seg, "\\\x00") {
			return nil, fmt.Errorf("invalid GitLab URL %q: invalid skill path", shown)
		}
	}

	var refAmbiguous []string
	switch keyword {
	case "tree":
		if !scmfetch.IsFullCommitSHA(ref) {
			refAmbiguous = slices.Clone(parts[dashIdx+2:])
		}
	case "blob":
		if len(pathSegs) < 2 {
			return nil, fmt.Errorf("invalid GitLab URL %q: cannot determine skill directory from blob URL (no parent directory)", shown)
		}
		pathSegs = pathSegs[:len(pathSegs)-1]
	default:
		return nil, fmt.Errorf("invalid GitLab URL %q: expected /-/tree/ or /-/blob/, got /-/%s/", shown, parts[dashIdx+1])
	}

	skillName := pathSegs[len(pathSegs)-1]
	return &SCMSkillRef{
		Provider: scm.GitLab,
		Repo: scm.Repo{
			Provider: scm.GitLab,
			Host:     entry.WebHost,
			Path:     scm.RepoPath(repoParts),
		},
		SkillName:       skillName,
		Ref:             ref,
		RefAmbiguous:    refAmbiguous,
		SkillPath:       strings.Join(pathSegs, "/"),
		Raw:             raw,
		TokenSecretName: tokenSecretName,
	}, nil
}

func parseADOSkillWebURL(u *url.URL, entry scm.HostEntry, raw string, hosts *scm.HostTable) (*SCMSkillRef, error) {
	shown := api.SkillURIWithoutQuery(raw)

	baseURL := "https://" + strings.ToLower(u.Hostname()) + u.EscapedPath()
	repo, err := scm.ParseRemote(baseURL, hosts)
	if err != nil || repo.Provider != scm.AzureDevOps || len(repo.Path) != 3 {
		return nil, fmt.Errorf("invalid Azure DevOps URL %q: expected https://%s/org/project/_git/repo?path=/skills/name", shown, entry.WebHost)
	}

	if u.RawQuery == "" || strings.Contains(u.RawQuery, ";") {
		return nil, fmt.Errorf("invalid Azure DevOps URL %q: missing required path query parameter", shown)
	}
	q, err := url.ParseQuery(u.RawQuery)
	if err != nil {
		return nil, fmt.Errorf("invalid Azure DevOps URL %q: invalid query string", shown)
	}

	var skillPath, ref, tokenSecretName string
	for k, vals := range q {
		if len(vals) != 1 {
			return nil, fmt.Errorf("invalid Azure DevOps URL %q: duplicate query parameter", shown)
		}
		v := vals[0]
		switch k {
		case "path":
			trimmed := strings.Trim(v, "/")
			if trimmed == "" {
				return nil, fmt.Errorf("invalid Azure DevOps URL %q: empty path query parameter", shown)
			}
			for _, seg := range strings.Split(trimmed, "/") {
				if seg == "" || seg == "." || strings.Contains(seg, "..") || strings.ContainsAny(seg, "\\\x00") {
					return nil, fmt.Errorf("invalid Azure DevOps URL %q: invalid skill path", shown)
				}
			}
			skillPath = trimmed
		case "version":
			parsedRef, ok := parseADOVersionRef(v)
			if !ok {
				return nil, fmt.Errorf("invalid Azure DevOps URL %q: invalid version parameter", shown)
			}
			ref = parsedRef
		case "token":
			if v == "" {
				return nil, fmt.Errorf("invalid Azure DevOps URL %q: empty ?token= value", shown)
			}
			if !scmauth.ValidSecretName(v) {
				return nil, fmt.Errorf("invalid Azure DevOps URL %q: the token secret name must match [A-Z][A-Z0-9_]* (uppercase env-var style)", shown)
			}
			tokenSecretName = v
		default:
			return nil, fmt.Errorf("invalid Azure DevOps URL %q: unsupported query parameter", shown)
		}
	}
	if skillPath == "" {
		return nil, fmt.Errorf("invalid Azure DevOps URL %q: missing required path query parameter", shown)
	}

	pathSegs := strings.Split(skillPath, "/")
	return &SCMSkillRef{
		Provider:        scm.AzureDevOps,
		Repo:            repo,
		SkillName:       pathSegs[len(pathSegs)-1],
		Ref:             ref,
		SkillPath:       skillPath,
		Raw:             raw,
		TokenSecretName: tokenSecretName,
	}, nil
}

func parseADOVersionRef(v string) (string, bool) {
	if len(v) < 3 {
		return "", false
	}
	prefix := v[:2]
	rest := v[2:]
	switch prefix {
	case "GB":
		if !validSCMRefSegment(rest) {
			return "", false
		}
		return "refs/heads/" + rest, true
	case "GT":
		if !validSCMRefSegment(rest) {
			return "", false
		}
		return "refs/tags/" + rest, true
	case "GC":
		sha := strings.ToLower(rest)
		if !scmfetch.IsFullCommitSHA(sha) {
			return "", false
		}
		return sha, true
	default:
		return "", false
	}
}

func parseBitbucketSkillWebURL(u *url.URL, entry scm.HostEntry, raw string) (*SCMSkillRef, error) {
	shown := api.SkillURIWithoutQuery(raw)

	var tokenSecretName string
	if u.RawQuery != "" {
		if !strings.HasPrefix(u.RawQuery, "token=") {
			return nil, fmt.Errorf("invalid Bitbucket URL %q: unsupported query parameter; only ?token=SECRET_NAME is supported", shown)
		}
		tokenSecretName = u.RawQuery[len("token="):]
		if tokenSecretName == "" {
			return nil, fmt.Errorf("invalid Bitbucket URL %q: empty ?token= value", shown)
		}
		if !scmauth.ValidSecretName(tokenSecretName) {
			return nil, fmt.Errorf("invalid Bitbucket URL %q: the token secret name must match [A-Z][A-Z0-9_]* (uppercase env-var style)", shown)
		}
	}

	trimmed := strings.Trim(u.Path, "/")
	parts := strings.Split(trimmed, "/")
	if len(parts) < 5 || strings.ToLower(parts[2]) != "src" {
		return nil, fmt.Errorf("invalid Bitbucket URL %q: expected https://%s/workspace/repo/src/ref/path/to/skill", shown, entry.WebHost)
	}

	workspace := parts[0]
	repo := parts[1]
	if len(repo) > len(".git") && strings.HasSuffix(strings.ToLower(repo), ".git") {
		repo = repo[:len(repo)-len(".git")]
	}
	if !scm.ValidSegment(workspace) {
		return nil, fmt.Errorf("invalid Bitbucket URL %q: invalid workspace %q", shown, workspace)
	}
	if !scm.ValidSegment(repo) {
		return nil, fmt.Errorf("invalid Bitbucket URL %q: invalid repo %q", shown, repo)
	}

	ref := parts[3]
	if !validSCMRefSegment(ref) {
		return nil, fmt.Errorf("invalid Bitbucket URL %q: invalid ref %q", shown, ref)
	}

	pathSegs := parts[4:]
	for _, seg := range pathSegs {
		if seg == "" || seg == "." || strings.Contains(seg, "..") || strings.ContainsAny(seg, "\\\x00") {
			return nil, fmt.Errorf("invalid Bitbucket URL %q: invalid skill path", shown)
		}
	}

	var refAmbiguous []string
	if !scmfetch.IsFullCommitSHA(ref) {
		refAmbiguous = slices.Clone(parts[3:])
	}

	return &SCMSkillRef{
		Provider: scm.Bitbucket,
		Repo: scm.Repo{
			Provider: scm.Bitbucket,
			Host:     entry.WebHost,
			Path:     scm.RepoPath{workspace, repo},
		},
		SkillName:       pathSegs[len(pathSegs)-1],
		Ref:             ref,
		RefAmbiguous:    refAmbiguous,
		SkillPath:       strings.Join(pathSegs, "/"),
		Raw:             raw,
		TokenSecretName: tokenSecretName,
	}, nil
}

func validSCMRefSegment(ref string) bool {
	if ref == "" || len(ref) > 255 {
		return false
	}
	if ref == "." || ref == ".." || strings.Contains(ref, "..") {
		return false
	}
	if strings.HasPrefix(ref, "/") || strings.HasSuffix(ref, "/") {
		return false
	}
	if strings.ContainsAny(ref, ":?#\\\x00 \t\r\n") {
		return false
	}
	for _, seg := range strings.Split(ref, "/") {
		if seg == "" || seg == "." || seg == ".." {
			return false
		}
	}
	return true
}
