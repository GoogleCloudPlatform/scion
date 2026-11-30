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

package scm

import (
	"errors"
	"net/netip"
	"net/url"
	"slices"
	"strings"
)

var (
	// ErrUnknownProvider is returned by ParseRemote when the remote URL is
	// syntactically valid but its host is not in the HostTable. The returned
	// Repo still has Host and Path populated for callers that only need
	// host/path binding.
	ErrUnknownProvider = errors.New("scm: unknown provider")

	// ErrInvalidRemote is returned by ParseRemote when the input is not a
	// valid git remote URL or violates the provider's repository path rules.
	ErrInvalidRemote = errors.New("scm: invalid remote URL")
)

// RepoPath is the provider-native repository path, as ordered segments.
//   - GitHub:      [owner, repo]            fixed depth 2
//   - GitLab:      [group, sub..., project] depth >= 2
//   - AzureDevOps: [org, project, repo]     fixed depth 3
//   - Bitbucket:   [workspace, repo]        fixed depth 2
type RepoPath []string

// String returns the slash-joined path segments.
func (p RepoPath) String() string {
	return strings.Join(p, "/")
}

// Repo identifies a repository on an SCM host.
type Repo struct {
	Provider Provider
	Host     string   // canonical web/git host, lowercased: "gitlab.com"
	Path     RepoPath // ".git" suffix stripped
}

// Canonical returns the lowercased "<host>/<path>" identifier (e.g.
// "gitlab.com/group/sub/project") used for binding and cache keys.
func (r Repo) Canonical() string {
	host := strings.ToLower(strings.TrimSpace(r.Host))
	if host == "" {
		return ""
	}
	if len(r.Path) == 0 {
		return host
	}
	return host + "/" + strings.ToLower(strings.Join(r.Path, "/"))
}

// ParseRemote parses https, http, ssh://, git://, and scp-style git remotes
// into a Repo. If t is nil, DefaultHostTable() is used.
//
// It handles provider quirks:
//   - ADO "https://org@dev.azure.com/org/proj/_git/repo": userinfo dropped, "_git" stripped
//   - ADO "git@ssh.dev.azure.com:v3/org/proj/repo"
//   - "*.visualstudio.com/proj/_git/repo" -> dev.azure.com/org/proj/repo
//   - GitLab "/-/" web suffixes
//   - ".git" suffix stripped
//
// Unknown hosts return (Repo{Host: h, Path: path}, ErrUnknownProvider).
// Error values never echo credentials or raw URLs.
func ParseRemote(raw string, t *HostTable) (Repo, error) {
	if t == nil {
		t = DefaultHostTable()
	}
	s := strings.TrimSpace(raw)
	if s == "" {
		return Repo{}, ErrInvalidRemote
	}

	host, rawPath, err := splitRemoteHostAndPath(s)
	if err != nil {
		return Repo{}, err
	}
	host = strings.ToLower(host)

	segs, err := splitCleanPath(rawPath)
	if err != nil {
		return Repo{}, err
	}

	entry, ok := t.Lookup(host)
	if !ok {
		segs = stripTrailingDotGit(segs)
		if len(segs) == 0 {
			return Repo{}, ErrInvalidRemote
		}
		return Repo{
			Host: host,
			Path: RepoPath(segs),
		}, ErrUnknownProvider
	}

	repoPath, err := normalizeProviderPath(entry.Provider, host, segs)
	if err != nil {
		return Repo{}, err
	}
	canonicalHost := entry.WebHost
	if canonicalHost == "" {
		canonicalHost = host
	}
	return Repo{
		Provider: entry.Provider,
		Host:     canonicalHost,
		Path:     repoPath,
	}, nil
}

func splitRemoteHostAndPath(s string) (host, rawPath string, err error) {
	// Reject local filesystem paths.
	if strings.HasPrefix(s, "/") || strings.HasPrefix(s, "./") || strings.HasPrefix(s, "../") {
		return "", "", ErrInvalidRemote
	}

	if idx := strings.Index(s, "://"); idx > 0 {
		scheme := strings.ToLower(s[:idx])
		switch scheme {
		case "https", "http", "ssh", "git":
		default:
			return "", "", ErrInvalidRemote
		}
		u, parseErr := url.Parse(s)
		if parseErr != nil || u.Opaque != "" {
			return "", "", ErrInvalidRemote
		}
		h := u.Hostname()
		if h == "" {
			return "", "", ErrInvalidRemote
		}
		// Preserve bracketed IPv6 if Hostname() stripped brackets?
		// url.URL.Hostname() strips brackets from IPv6 literals; keep bare host.
		return h, u.Path, nil
	}

	// SCP-style SSH shorthand: [user@]host:path (e.g. git@github.com:org/repo.git)
	// Reject strings with no colon or where a slash precedes the colon.
	var afterUser string
	if atIdx := strings.Index(s, "@"); atIdx >= 0 {
		userPart := s[:atIdx]
		if userPart == "" || strings.ContainsAny(userPart, "/:") {
			return "", "", ErrInvalidRemote
		}
		afterUser = s[atIdx+1:]
		// Reject a second '@' before the first '/' (e.g. git@user:PW@host:org/repo).
		if secondAt := strings.Index(afterUser, "@"); secondAt >= 0 {
			slashIdx := strings.Index(afterUser, "/")
			if slashIdx < 0 || secondAt < slashIdx {
				return "", "", ErrInvalidRemote
			}
		}
	} else {
		afterUser = s
	}

	if strings.HasPrefix(afterUser, "[") {
		end := strings.Index(afterUser, "]")
		if end < 0 || end+1 >= len(afterUser) || afterUser[end+1] != ':' {
			return "", "", ErrInvalidRemote
		}
		ipLit := afterUser[1:end]
		if _, ipErr := netip.ParseAddr(ipLit); ipErr != nil {
			return "", "", ErrInvalidRemote
		}
		return ipLit, afterUser[end+2:], nil
	}

	colonIdx := strings.Index(afterUser, ":")
	if colonIdx <= 0 {
		return "", "", ErrInvalidRemote
	}
	slashIdx := strings.Index(afterUser, "/")
	if slashIdx >= 0 && slashIdx < colonIdx {
		return "", "", ErrInvalidRemote
	}
	h := afterUser[:colonIdx]
	p := afterUser[colonIdx+1:]
	if h == "" || p == "" {
		return "", "", ErrInvalidRemote
	}
	return h, p, nil
}

func splitCleanPath(rawPath string) ([]string, error) {
	trimmed := strings.Trim(rawPath, "/")
	if trimmed == "" {
		return nil, ErrInvalidRemote
	}
	if strings.ContainsAny(trimmed, "\\\x00") {
		return nil, ErrInvalidRemote
	}
	parts := strings.Split(trimmed, "/")
	for _, p := range parts {
		if p == "" || p == "." || p == ".." {
			return nil, ErrInvalidRemote
		}
	}
	return parts, nil
}

func stripTrailingDotGit(segs []string) []string {
	if len(segs) == 0 {
		return segs
	}
	out := slices.Clone(segs)
	last := out[len(out)-1]
	if len(last) > len(".git") && strings.HasSuffix(strings.ToLower(last), ".git") {
		out[len(out)-1] = last[:len(last)-len(".git")]
	}
	return out
}

func normalizeProviderPath(provider Provider, host string, segs []string) (RepoPath, error) {
	switch provider {
	case GitHub, Bitbucket:
		if len(segs) != 2 {
			return nil, ErrInvalidRemote
		}
		segs = stripTrailingDotGit(segs)
		if segs[0] == "" || segs[1] == "" {
			return nil, ErrInvalidRemote
		}
		return RepoPath(segs), nil

	case GitLab:
		// Strip GitLab web "/-/" suffixes (e.g. /-/tree/main, /-/blob/main/file).
		if dashIdx := slices.Index(segs, "-"); dashIdx >= 0 {
			segs = segs[:dashIdx]
		}
		if len(segs) < 2 {
			return nil, ErrInvalidRemote
		}
		segs = stripTrailingDotGit(segs)
		for _, seg := range segs {
			if seg == "" {
				return nil, ErrInvalidRemote
			}
		}
		return RepoPath(segs), nil

	case AzureDevOps:
		return normalizeADOPath(host, segs)

	default:
		return nil, ErrUnknownProvider
	}
}

func normalizeADOPath(host string, segs []string) (RepoPath, error) {
	// SSH form: git@ssh.dev.azure.com:v3/org/project/repo
	// or org@vs-ssh.visualstudio.com:v3/org/project/repo
	if host == "ssh.dev.azure.com" || host == "vs-ssh.visualstudio.com" {
		if len(segs) != 4 || !strings.EqualFold(segs[0], "v3") {
			return nil, ErrInvalidRemote
		}
		out := stripTrailingDotGit(segs[1:])
		if out[0] == "" || out[1] == "" || out[2] == "" {
			return nil, ErrInvalidRemote
		}
		return RepoPath(out), nil
	}

	// Legacy visualstudio.com form:
	//   https://<org>.visualstudio.com/<project>/_git/<repo>
	//   https://<org>.visualstudio.com/DefaultCollection/<project>/_git/<repo>
	//   https://<org>.visualstudio.com/_git/<repo> (default project == repo)
	if strings.HasSuffix(host, ".visualstudio.com") {
		org := strings.TrimSuffix(host, ".visualstudio.com")
		if org == "" || strings.Contains(org, ".") {
			return nil, ErrInvalidRemote
		}
		rest := segs
		if len(rest) >= 1 && strings.EqualFold(rest[0], "DefaultCollection") {
			rest = rest[1:]
		}
		switch {
		case len(rest) == 3 && rest[1] == "_git":
			repo := stripTrailingDotGit([]string{rest[2]})[0]
			if rest[0] == "" || repo == "" {
				return nil, ErrInvalidRemote
			}
			return RepoPath{org, rest[0], repo}, nil
		case len(rest) == 2 && rest[0] == "_git":
			repo := stripTrailingDotGit([]string{rest[1]})[0]
			if repo == "" {
				return nil, ErrInvalidRemote
			}
			return RepoPath{org, repo, repo}, nil
		default:
			return nil, ErrInvalidRemote
		}
	}

	// Modern dev.azure.com form:
	//   https://[org@]dev.azure.com/<org>/<project>/_git/<repo>
	//   https://[org@]dev.azure.com/<org>/_git/<repo> (default project == repo)
	switch {
	case len(segs) == 4 && segs[2] == "_git":
		repo := stripTrailingDotGit([]string{segs[3]})[0]
		if segs[0] == "" || segs[1] == "" || repo == "" {
			return nil, ErrInvalidRemote
		}
		return RepoPath{segs[0], segs[1], repo}, nil
	case len(segs) == 3 && segs[1] == "_git":
		repo := stripTrailingDotGit([]string{segs[2]})[0]
		if segs[0] == "" || repo == "" {
			return nil, ErrInvalidRemote
		}
		return RepoPath{segs[0], repo, repo}, nil
	default:
		return nil, ErrInvalidRemote
	}
}
