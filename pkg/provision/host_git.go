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

package provision

import (
	"errors"
	"net"
	"net/url"
	"strconv"
	"strings"

	"github.com/GoogleCloudPlatform/scion/pkg/util"
)

// HostCloneProtocols is the GIT_ALLOW_PROTOCOL value of a hardened host-side
// clone (ProvisionInput.HostGitHardened). git applies it to every transport
// it uses, including redirects and submodules, ahead of any config.
const HostCloneProtocols = "https:ssh:git"

// HostCloneGitArgs returns the -c settings a hardened host-side clone
// carries ahead of the subcommand: hostGitArgs, then HostCloneGitConfig.
func HostCloneGitArgs() []string {
	args := hostGitArgs()
	for _, kv := range HostCloneGitConfig() {
		args = append(args, "-c", kv)
	}
	return args
}

// HostCloneGitConfig returns the key=value settings a hardened host-side
// clone or fetch adds after the base host pins (util.HostGitArgs): a
// transport allow-list that denies every protocol except https, ssh and
// git. protocol.file.allow=never overrides the base
// protocol.file.allow=user, so a local path or file:// URL is refused even
// on the command line. http.followRedirects=false: git never follows an
// HTTP redirect to another URL.
func HostCloneGitConfig() []string {
	return []string{
		"http.followRedirects=false",
		"protocol.allow=never",
		"protocol.file.allow=never",
		"protocol.https.allow=always",
		"protocol.ssh.allow=always",
		"protocol.git.allow=always",
	}
}

// hostGitArgs returns the base -c settings every host-side git invocation in a
// repository that agents can write carries, ahead of the subcommand. It
// delegates to util.HostGitArgs so there is a single source of truth for the
// base pins (no hooks, no fsmonitor, no pager, restricted ext/file transports,
// no submodule recursion, no signature verification or signing); see
// util.HostGitArgs for the per-setting rationale.
func hostGitArgs() []string {
	return util.HostGitArgs()
}

// ErrHostCloneURLRefused is returned by CheckHostCloneURL. Its text names no
// part of the refused URL.
var ErrHostCloneURLRefused = errors.New("the repository URL must use https, ssh or git; local paths and other URL schemes are not cloned")

// CheckHostCloneURL accepts only a URL a hardened host-side clone may use:
// https://, ssh:// or git:// with a host, or an scp-style ssh address
// ([user@]host:path). It refuses, and never rewrites, everything else: local
// paths, file://, http:// and other schemes, git's "<transport>::<address>"
// form (ext::, fd::, ...), a host or user starting with "-", and a value
// with surrounding space, control characters or a leading "-".
func CheckHostCloneURL(raw string) error {
	if raw == "" || raw != strings.TrimSpace(raw) || strings.HasPrefix(raw, "-") || remoteHelperForm(raw) {
		return ErrHostCloneURLRefused
	}
	for _, r := range raw {
		if r < 0x20 || r == 0x7f {
			return ErrHostCloneURLRefused
		}
	}
	if strings.Contains(raw, "://") {
		u, err := url.Parse(raw)
		if err != nil || u.Host == "" || u.Opaque != "" || strings.HasPrefix(u.Hostname(), "-") ||
			(u.User != nil && strings.HasPrefix(u.User.Username(), "-")) {
			return ErrHostCloneURLRefused
		}
		// url.Parse lower-cases the scheme; git does not, so it must be
		// written in lower case.
		if !strings.HasPrefix(raw, u.Scheme+"://") {
			return ErrHostCloneURLRefused
		}
		switch u.Scheme {
		case "https", "ssh", "git":
			return nil
		}
		return ErrHostCloneURLRefused
	}
	// scp-style: git reads "[user@]host:path" as ssh when the first ':'
	// comes before any '/'. Anything else without a scheme is a local path.
	colon := strings.Index(raw, ":")
	if colon <= 0 || strings.ContainsAny(raw[:colon], `/\`) || colon == len(raw)-1 {
		return ErrHostCloneURLRefused
	}
	host := raw[:colon]
	if at := strings.LastIndex(host, "@"); at >= 0 {
		host = host[at+1:]
	}
	host = strings.TrimSuffix(strings.TrimPrefix(host, "["), "]")
	// A one-letter host is a Windows drive letter ("C:/repos/x").
	if host == "" || strings.HasPrefix(host, "-") || len(host) == 1 {
		return ErrHostCloneURLRefused
	}
	return nil
}

// remoteHelperForm reports whether raw is git's "<transport>::<address>"
// form, which runs the git-remote-<transport> helper (ext:: runs a
// command): a scheme-like name directly followed by "::", as git itself
// reads it. A "::" elsewhere (an IPv6 address) does not count.
func remoteHelperForm(raw string) bool {
	i := 0
	for i < len(raw) {
		c := raw[i]
		letter := (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z')
		if !letter && (i == 0 || ((c < '0' || c > '9') && c != '+' && c != '-' && c != '.')) {
			break
		}
		i++
	}
	return i > 0 && strings.HasPrefix(raw[i:], "::")
}

// CloneTokenAllowed reports whether the project's git token may be offered
// to a clone of cloneURL, given the project's recorded remote tokenRemote
// (api.GitCloneConfig.TokenRemote, from the hub's project record). It applies
// the same rule as the hub's own clone (cloneTokenHost): cloneURL must be
// https without user info, query or fragment, and name tokenRemote's host and
// owner/repo. An empty tokenRemote allows nothing (fail closed). Every
// sciontool clone that can offer the token decides through this one
// function, so a further constraint on which remotes may get a token is
// added here.
func CloneTokenAllowed(tokenRemote, cloneURL string) bool {
	_, ok := cloneTokenHost(tokenRemote, cloneURL)
	return ok
}

// TokenRemoteCredentialScope returns the URL a git credential helper for the
// project's git token is scoped to (credential.<scope>.helper):
// "https://<host>" for the host of the recorded remote tokenRemote
// (util.NormalizeGitRemote form, host/owner/repo, or an https URL). It
// reports false, and no helper may be configured, when tokenRemote is empty,
// has no owner/repo path, or its host is not a plain DNS name, IPv4 address
// or bracketed IPv6 address with an optional port (anything that could break
// out of the config subsection). The scope always comes from the project
// record, never from a clone URL, a label or a repository's own git config.
func TokenRemoteCredentialScope(tokenRemote string) (string, bool) {
	remote := util.NormalizeGitRemote(tokenRemote)
	host, path, ok := strings.Cut(remote, "/")
	if !ok || host == "" || path == "" {
		return "", false
	}
	host = strings.ToLower(host)
	for _, c := range host {
		if (c < 'a' || c > 'z') && (c < '0' || c > '9') && c != '.' && c != '-' && c != ':' && c != '[' && c != ']' {
			return "", false
		}
	}
	if strings.HasPrefix(host, "-") || strings.HasPrefix(host, ".") {
		return "", false
	}
	// Brackets only around an IPv6 literal, optionally followed by a port.
	if strings.ContainsAny(host, "[]") {
		end := strings.Index(host, "]")
		if !strings.HasPrefix(host, "[") || end < 0 || strings.ContainsAny(host[end+1:], "[]") {
			return "", false
		}
		if ip := net.ParseIP(host[1:end]); ip == nil || ip.To4() != nil {
			return "", false
		}
		if rest := host[end+1:]; rest != "" && !strings.HasPrefix(rest, ":") {
			return "", false
		}
	}
	u, err := url.Parse("https://" + host + "/")
	if err != nil || u.Host != host {
		return "", false
	}
	return "https://" + host, true
}

// CloneTokenBound reports whether a project's git token may be offered to
// a host-side clone or fetch of cloneURL: cloneURL is https without user
// info and resolves to the host and owner/repo of the project's recorded
// git remote (cloneTokenHost). Any other URL gets no token.
func CloneTokenBound(projectRemote, cloneURL string) bool {
	_, ok := cloneTokenHost(projectRemote, cloneURL)
	return ok
}

// cloneTokenHost returns the host a project's git token may be offered to
// when cloning cloneURL: the URL's host, when cloneURL is https without user
// info and its normalized host and owner/repo path equal the project's
// recorded git remote (util.NormalizeGitRemote: case-insensitive, port kept,
// a trailing .git or / ignored). Otherwise it reports false and the clone
// gets no token. The host always comes from a URL that matches the
// project's own remote, never from another source.
func cloneTokenHost(projectRemote, cloneURL string) (string, bool) {
	remote := util.NormalizeGitRemote(projectRemote)
	if remote == "" || !strings.Contains(remote, "/") {
		return "", false
	}
	u, err := url.Parse(cloneURL)
	if err != nil || u.Scheme != "https" || u.Host == "" || u.User != nil || u.RawQuery != "" || u.Fragment != "" {
		return "", false
	}
	if util.NormalizeGitRemote(cloneURL) != remote {
		return "", false
	}
	return strings.ToLower(u.Host), true
}

// CloneSSHKeyBound reports whether a project's SSH key may be offered to a
// host-side clone or fetch of cloneURL: cloneURL must be an ssh:// or
// scp-style ([user@]host:path) URL whose host, port and repository path match
// projectRemote. HTTPS, git://, and all other non-SSH clone URLs never match
// (D11: transport follows URL scheme, never crossing).
//
// When projectRemote is an HTTPS/normalized non-SSH remote (no explicit SSH
// port), cloneURL must use the default SSH port 22. When both sides are SSH
// forms (or projectRemote is a stored normalized host:port/path remote), host,
// port and path must all match.
func CloneSSHKeyBound(projectRemote, cloneURL string) bool {
	cloneHost, clonePort, clonePath, ok := parseSSHRemote(cloneURL)
	if !ok {
		return false
	}
	projHost, projPort, projPath, ok := parseProjectRemoteForSSH(projectRemote)
	if !ok {
		return false
	}
	return cloneHost == projHost && clonePort == projPort && clonePath == projPath
}

// ParseSSHCloneHostPort parses an admitted ssh:// or scp-style clone URL into
// its lowercased hostname (unbracketed for IPv6) and TCP port (default 22).
// Returns ok=false for any URL that CloneSSHKeyBound would reject.
func ParseSSHCloneHostPort(cloneURL string) (host string, port int, ok bool) {
	h, p, _, parsed := parseSSHRemote(cloneURL)
	if !parsed {
		return "", 0, false
	}
	return h, p, true
}

// parseSSHRemote parses an ssh://[user@]host[:port]/path or scp-style
// [user@]host:path URL into its lowercased host (unbracketed for IPv6), port
// (default 22), and normalized path (lowercased, leading/trailing slashes and
// trailing .git stripped). Rejects non-SSH schemes, passwords/userinfo other
// than a plain user, query/fragment, control characters, surrounding
// whitespace, remote-helper forms, and leading dashes.
func parseSSHRemote(raw string) (host string, port int, path string, ok bool) {
	if raw == "" || raw != strings.TrimSpace(raw) || strings.HasPrefix(raw, "-") || remoteHelperForm(raw) {
		return "", 0, "", false
	}
	for _, r := range raw {
		if r < 0x20 || r == 0x7f {
			return "", 0, "", false
		}
	}
	if strings.Contains(raw, "://") {
		scheme, _, hasScheme := strings.Cut(raw, "://")
		if !hasScheme {
			return "", 0, "", false
		}
		switch strings.ToLower(scheme) {
		case "ssh", "git+ssh", "ssh+git":
		default:
			return "", 0, "", false
		}
		u, err := url.Parse(raw)
		if err != nil || u.Host == "" || u.Opaque != "" || u.RawQuery != "" || u.Fragment != "" {
			return "", 0, "", false
		}
		if u.User != nil {
			if _, hasPass := u.User.Password(); hasPass || u.User.Username() == "" || strings.HasPrefix(u.User.Username(), "-") {
				return "", 0, "", false
			}
		}
		h := strings.ToLower(u.Hostname())
		if h == "" || strings.HasPrefix(h, "-") {
			return "", 0, "", false
		}
		p := 22
		if portStr := u.Port(); portStr != "" {
			parsed, err := parseValidPort(portStr)
			if err != nil {
				return "", 0, "", false
			}
			p = parsed
		}
		np := normalizeSSHRepoPath(u.Path)
		if np == "" {
			return "", 0, "", false
		}
		return h, p, np, true
	}

	// scp-style: [user@]host:path or [user@][ipv6]:path (port is always 22).
	hostPart, pathPart, splitOK := splitSCPCloneURL(raw)
	if !splitOK || pathPart == "" {
		return "", 0, "", false
	}
	if at := strings.LastIndex(hostPart, "@"); at >= 0 {
		user := hostPart[:at]
		if user == "" || strings.HasPrefix(user, "-") || strings.ContainsAny(user, "@:") {
			return "", 0, "", false
		}
		hostPart = hostPart[at+1:]
	}
	if strings.HasPrefix(hostPart, "[") {
		if !strings.HasSuffix(hostPart, "]") {
			return "", 0, "", false
		}
		h := strings.ToLower(hostPart[1 : len(hostPart)-1])
		if ip := net.ParseIP(h); ip == nil || ip.To4() != nil {
			return "", 0, "", false
		}
		np := normalizeSSHRepoPath(pathPart)
		if np == "" {
			return "", 0, "", false
		}
		return h, 22, np, true
	}
	h := strings.ToLower(hostPart)
	if h == "" || strings.HasPrefix(h, "-") || len(h) == 1 || strings.ContainsAny(h, "[]") {
		return "", 0, "", false
	}
	np := normalizeSSHRepoPath(pathPart)
	if np == "" {
		return "", 0, "", false
	}
	return h, 22, np, true
}

// parseProjectRemoteForSSH parses projectRemote (which may be an ssh:// URL,
// an scp-style remote, an https/http/git URL, or a stored util.NormalizeGitRemote
// string such as "github.com/org/repo" or "altssh.gitlab.com:443/group/repo")
// into (host, port, path). Non-SSH scheme URLs (e.g. https://) always bind to
// SSH port 22.
func parseProjectRemoteForSSH(projectRemote string) (host string, port int, path string, ok bool) {
	raw := strings.TrimSpace(projectRemote)
	if raw == "" {
		return "", 0, "", false
	}
	if strings.Contains(raw, "://") {
		if strings.HasPrefix(strings.ToLower(raw), "ssh://") {
			// Accept case-insensitive scheme for stored projectRemote.
			return parseSSHRemote("ssh://" + raw[len("ssh://"):])
		}
		u, err := url.Parse(raw)
		if err != nil || u.Host == "" || u.Opaque != "" {
			return "", 0, "", false
		}
		switch strings.ToLower(u.Scheme) {
		case "https", "http", "git":
			h := strings.ToLower(u.Hostname())
			np := normalizeSSHRepoPath(u.Path)
			if h == "" || strings.HasPrefix(h, "-") || np == "" {
				return "", 0, "", false
			}
			// Non-SSH project remote binds to default SSH port 22 only.
			return h, 22, np, true
		default:
			return "", 0, "", false
		}
	}

	// Scheme-less form: either scp-style ([user@]host:path) or stored
	// normalized form (host[:port]/path).
	if strings.Contains(raw, "@") {
		return parseSSHRemote(raw)
	}
	// Check for normalized host[:port]/path when no '@' is present.
	if slash := strings.Index(raw, "/"); slash > 0 {
		hostPort := raw[:slash]
		restPath := raw[slash+1:]
		// Bracketed IPv6: "[::1]/path" or "[::1]:2222/path".
		if strings.HasPrefix(hostPort, "[") {
			if closeIdx := strings.Index(hostPort, "]"); closeIdx > 1 {
				ipStr := strings.ToLower(hostPort[1:closeIdx])
				if ip := net.ParseIP(ipStr); ip != nil && ip.To4() == nil {
					after := hostPort[closeIdx+1:]
					if after == "" {
						np := normalizeSSHRepoPath(restPath)
						return ipStr, 22, np, np != ""
					}
					if strings.HasPrefix(after, ":") {
						if p, err := parseValidPort(after[1:]); err == nil {
							np := normalizeSSHRepoPath(restPath)
							return ipStr, p, np, np != ""
						}
					}
				}
			}
			return parseSSHRemote(raw)
		}
		// Plain host/path (no ':' before '/').
		if !strings.Contains(hostPort, ":") {
			h := strings.ToLower(hostPort)
			np := normalizeSSHRepoPath(restPath)
			if h == "" || strings.HasPrefix(h, "-") || np == "" {
				return "", 0, "", false
			}
			return h, 22, np, true
		}
		// host:maybePort/path — if maybePort is a valid TCP port, treat as
		// normalized host:port/path; otherwise fall through to scp.
		colon := strings.Index(hostPort, ":")
		if p, err := parseValidPort(hostPort[colon+1:]); err == nil {
			h := strings.ToLower(hostPort[:colon])
			np := normalizeSSHRepoPath(restPath)
			if h != "" && !strings.HasPrefix(h, "-") && np != "" {
				return h, p, np, true
			}
		}
	}
	return parseSSHRemote(raw)
}

func parseValidPort(s string) (int, error) {
	if s == "" {
		return 0, errors.New("empty port")
	}
	for i := 0; i < len(s); i++ {
		if s[i] < '0' || s[i] > '9' {
			return 0, errors.New("non-digit port")
		}
	}
	p, err := strconv.Atoi(s)
	if err != nil || p < 1 || p > 65535 {
		return 0, errors.New("port out of range")
	}
	return p, nil
}

func normalizeSSHRepoPath(p string) string {
	p = strings.ToLower(p)
	p = strings.TrimPrefix(p, "/")
	p = strings.TrimRight(p, "/")
	p = strings.TrimSuffix(p, ".git")
	p = strings.TrimRight(p, "/")
	return p
}

func splitSCPCloneURL(raw string) (hostPart, pathPart string, ok bool) {
	if openBracket := strings.Index(raw, "["); openBracket >= 0 {
		if strings.ContainsAny(raw[:openBracket], `/\`) {
			return "", "", false
		}
		closeBracket := strings.Index(raw[openBracket:], "]")
		if closeBracket < 0 {
			return "", "", false
		}
		closeIdx := openBracket + closeBracket
		if closeIdx+1 >= len(raw) || raw[closeIdx+1] != ':' {
			return "", "", false
		}
		return raw[:closeIdx+1], raw[closeIdx+2:], true
	}
	colon := strings.Index(raw, ":")
	if colon <= 0 || strings.ContainsAny(raw[:colon], `/\`) || colon == len(raw)-1 {
		return "", "", false
	}
	return raw[:colon], raw[colon+1:], true
}
