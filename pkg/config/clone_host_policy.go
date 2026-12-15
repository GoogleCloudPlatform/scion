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
	"errors"
	"fmt"
	"net"
	"net/url"
	"strconv"
	"strings"
)

// AllowedCloneHostsKey is the settings key of HubServerConfig.AllowedCloneHosts.
// It is set only in the settings file (no environment variable; the
// server-config API refuses it in every mode), so a web session or env
// override cannot widen which Git hosts the Hub clones from at project create.
const AllowedCloneHostsKey = "server.hub.allowed_clone_hosts"

// ErrCloneHostNotAllowed is the sentinel error wrapped when a project's clone
// URL is refused by server.hub.allowed_clone_hosts.
var ErrCloneHostNotAllowed = errors.New("clone host not allowed")

// CloneHostRefusedError describes a clone URL refused by
// server.hub.allowed_clone_hosts. Its message names only the sanitized,
// normalized host (and non-default port, if any) — never credentials, query
// strings, fragments, or the raw URL.
type CloneHostRefusedError struct {
	Host string
}

func (e *CloneHostRefusedError) Error() string {
	if e.Host != "" {
		return fmt.Sprintf("cloning from host %q is not allowed by hub configuration (%s)", e.Host, AllowedCloneHostsKey)
	}
	return fmt.Sprintf("cloning from this host is not allowed by hub configuration (%s)", AllowedCloneHostsKey)
}

func (e *CloneHostRefusedError) Unwrap() error {
	return ErrCloneHostNotAllowed
}

// allowedCloneHostEntry is a parsed entry from server.hub.allowed_clone_hosts.
type allowedCloneHostEntry struct {
	host  string // lowercased DNS hostname (no trailing dot) or canonical IP string
	isIP6 bool
	port  int    // 0 when omitted (matches scheme default port only)
	owner string // lowercased owner or group/subgroup prefix without leading/trailing slash; empty when host-only
}

func (e allowedCloneHostEntry) canonical() string {
	h := e.host
	if e.isIP6 {
		h = "[" + h + "]"
	}
	if e.port != 0 {
		h = h + ":" + strconv.Itoa(e.port)
	}
	if e.owner != "" {
		h = h + "/" + e.owner
	}
	return h
}

// NormalizeAllowedCloneHosts validates and normalizes
// server.hub.allowed_clone_hosts entries at startup.
//
// Each entry must be a host (optionally with an explicit TCP port) and an
// optional owner/group path prefix:
//
//   - github.com
//   - ghe.corp.internal:8443
//   - github.com/my-org
//   - gitlab.com/my-group/my-subgroup
//   - [2001:db8::1]:2222/team
//
// Schemes (https://, ssh://), userinfo (@), wildcards (*), query strings,
// fragments, empty entries, and "."/".." path segments are rejected.
// Errors name the entry by position only.
func NormalizeAllowedCloneHosts(entries []string) ([]string, error) {
	if len(entries) == 0 {
		return nil, nil
	}
	out := make([]string, 0, len(entries))
	seen := make(map[string]struct{}, len(entries))
	for i, raw := range entries {
		parsed, err := parseAllowedCloneHostEntry(raw)
		if err != nil {
			return nil, fmt.Errorf("%s[%d]: %w", AllowedCloneHostsKey, i, err)
		}
		canon := parsed.canonical()
		if _, dup := seen[canon]; dup {
			continue
		}
		seen[canon] = struct{}{}
		out = append(out, canon)
	}
	return out, nil
}

// CheckCloneHostAllowed reports whether rawURL is permitted by allowlist
// (server.hub.allowed_clone_hosts). When allowlist is empty, every URL is
// permitted (preserving default behaviour).
//
// Matching normalizes case, scheme (https://, ssh://, git://, and scp-style
// [user@]host:path), userinfo, trailing FQDN dot, and scheme default ports
// (443 for https, 22 for ssh/scp, 9418 for git). Host comparison is exact —
// subdomains and lookalike hosts such as evil-github.com or
// github.com.evil.com never match github.com. A host-only entry without a port
// matches only the scheme's default port; a host:port entry matches only that
// exact port. An entry with an owner prefix (host/owner or host/group/sub)
// matches only repository paths under that exact whole-segment prefix and
// rejects path traversal segments.
func CheckCloneHostAllowed(rawURL string, allowlist []string) error {
	if len(allowlist) == 0 {
		return nil
	}
	target, ok := parseCloneURLTarget(rawURL)
	if !ok {
		return &CloneHostRefusedError{}
	}
	for _, rawEntry := range allowlist {
		entry, err := parseAllowedCloneHostEntry(rawEntry)
		if err != nil {
			continue
		}
		if cloneTargetMatchesEntry(target, entry) {
			return nil
		}
	}
	return &CloneHostRefusedError{Host: target.displayHost()}
}

func cloneTargetMatchesEntry(target cloneURLTarget, entry allowedCloneHostEntry) bool {
	if target.host != entry.host {
		return false
	}
	if entry.port != 0 {
		if target.port != entry.port {
			return false
		}
	} else if !target.isDefaultPort {
		return false
	}
	if entry.owner == "" {
		return true
	}
	if !target.pathValid || target.path == "" {
		return false
	}
	prefix := entry.owner + "/"
	return strings.HasPrefix(target.path, prefix) && len(target.path) > len(prefix)
}

func parseAllowedCloneHostEntry(raw string) (allowedCloneHostEntry, error) {
	s := strings.Trim(raw, " \t")
	if s == "" {
		return allowedCloneHostEntry{}, errors.New("must not be empty; expected host[:port] or host[:port]/owner")
	}
	for _, r := range s {
		if r <= 0x20 || r == 0x7f {
			return allowedCloneHostEntry{}, errors.New("must not contain whitespace or control characters")
		}
	}
	if strings.Contains(s, "://") {
		return allowedCloneHostEntry{}, errors.New("must not include a URL scheme (use host[:port] or host[:port]/owner)")
	}
	if strings.ContainsAny(s, "@?#\\*%") {
		return allowedCloneHostEntry{}, errors.New("must not contain userinfo, wildcards, query, fragment, backslash, or percent-encoding")
	}

	hostPort, ownerRaw, hasSlash := strings.Cut(s, "/")
	host, isIP6, port, err := parseCloneAllowlistHostPort(hostPort)
	if err != nil {
		return allowedCloneHostEntry{}, err
	}

	var owner string
	if hasSlash {
		ownerRaw = strings.TrimRight(ownerRaw, "/")
		if ownerRaw != "" {
			normOwner, err := normalizeCloneAllowlistOwner(ownerRaw)
			if err != nil {
				return allowedCloneHostEntry{}, err
			}
			owner = normOwner
		}
	}
	return allowedCloneHostEntry{
		host:  host,
		isIP6: isIP6,
		port:  port,
		owner: owner,
	}, nil
}

func parseCloneAllowlistHostPort(hostPort string) (host string, isIP6 bool, port int, err error) {
	if hostPort == "" {
		return "", false, 0, errors.New("host must not be empty")
	}
	if strings.HasPrefix(hostPort, "[") {
		closeIdx := strings.Index(hostPort, "]")
		if closeIdx <= 1 {
			return "", false, 0, errors.New("invalid IPv6 host syntax")
		}
		ipStr := hostPort[1:closeIdx]
		ip := net.ParseIP(ipStr)
		if ip == nil || ip.To4() != nil {
			return "", false, 0, errors.New("invalid IPv6 literal")
		}
		rest := hostPort[closeIdx+1:]
		if rest != "" {
			if !strings.HasPrefix(rest, ":") {
				return "", false, 0, errors.New("invalid port syntax after IPv6 host")
			}
			p, perr := parseCloneTCPPort(rest[1:])
			if perr != nil {
				return "", false, 0, perr
			}
			port = p
		}
		return strings.ToLower(ip.String()), true, port, nil
	}
	if strings.ContainsAny(hostPort, "[]") {
		return "", false, 0, errors.New("invalid bracket in host")
	}
	hostPart := hostPort
	if colon := strings.Index(hostPort, ":"); colon >= 0 {
		if strings.Contains(hostPort[colon+1:], ":") {
			return "", false, 0, errors.New("IPv6 literals must be enclosed in brackets")
		}
		p, perr := parseCloneTCPPort(hostPort[colon+1:])
		if perr != nil {
			return "", false, 0, perr
		}
		port = p
		hostPart = hostPort[:colon]
	}
	normHost, ok := normalizeCloneHost(hostPart)
	if !ok {
		return "", false, 0, errors.New("invalid host name or IP address")
	}
	return normHost, false, port, nil
}

func normalizeCloneAllowlistOwner(raw string) (string, error) {
	parts := strings.Split(raw, "/")
	out := make([]string, 0, len(parts))
	for _, seg := range parts {
		if seg == "" || seg == "." || seg == ".." {
			return "", errors.New("owner path must not contain empty, '.' or '..' segments")
		}
		out = append(out, strings.ToLower(seg))
	}
	return strings.Join(out, "/"), nil
}

func parseCloneTCPPort(s string) (int, error) {
	if s == "" {
		return 0, errors.New("port must not be empty")
	}
	for i := 0; i < len(s); i++ {
		if s[i] < '0' || s[i] > '9' {
			return 0, errors.New("port must be numeric")
		}
	}
	p, err := strconv.Atoi(s)
	if err != nil || p < 1 || p > 65535 || strconv.Itoa(p) != s {
		return 0, errors.New("port must be between 1 and 65535 without leading zeros")
	}
	return p, nil
}

// normalizeCloneHost validates and canonicalizes a non-IPv6 hostname or IPv4
// address: lowercased, single trailing DNS root dot stripped, valid labels.
func normalizeCloneHost(raw string) (string, bool) {
	h := strings.ToLower(raw)
	if h == "" || len(h) == 1 || strings.HasPrefix(h, "-") || strings.HasPrefix(h, ".") {
		return "", false
	}
	if strings.ContainsAny(h, " \t\r\n%\\/@:?#[]") {
		return "", false
	}
	if ip := net.ParseIP(h); ip != nil {
		if v4 := ip.To4(); v4 != nil {
			return v4.String(), true
		}
		return "", false
	}
	// Strip a single trailing FQDN root dot (e.g. "github.com." -> "github.com").
	h = strings.TrimSuffix(h, ".")
	if h == "" || len(h) == 1 {
		return "", false
	}
	labels := strings.Split(h, ".")
	for _, label := range labels {
		if len(label) == 0 || len(label) > 63 {
			return "", false
		}
		if label[0] == '-' || label[len(label)-1] == '-' {
			return "", false
		}
		for i := 0; i < len(label); i++ {
			c := label[i]
			isLower := c >= 'a' && c <= 'z'
			isDigit := c >= '0' && c <= '9'
			if !isLower && !isDigit && c != '-' {
				return "", false
			}
		}
	}
	return h, true
}

type cloneURLTarget struct {
	host          string
	isIP6         bool
	port          int
	isDefaultPort bool
	path          string
	pathValid     bool
}

func (t cloneURLTarget) displayHost() string {
	h := t.host
	if t.isIP6 {
		h = "[" + h + "]"
	}
	if !t.isDefaultPort && t.port != 0 {
		return h + ":" + strconv.Itoa(t.port)
	}
	return h
}

func parseCloneURLTarget(raw string) (cloneURLTarget, bool) {
	if raw == "" || raw != strings.TrimSpace(raw) || strings.HasPrefix(raw, "-") {
		return cloneURLTarget{}, false
	}
	for _, r := range raw {
		if r < 0x20 || r == 0x7f || r == '\\' {
			return cloneURLTarget{}, false
		}
	}
	if isCloneRemoteHelper(raw) {
		return cloneURLTarget{}, false
	}

	if strings.Contains(raw, "://") {
		scheme, rest, hasScheme := strings.Cut(raw, "://")
		if !hasScheme {
			return cloneURLTarget{}, false
		}
		var defaultPort int
		switch scheme {
		case "https":
			defaultPort = 443
		case "ssh":
			defaultPort = 22
		case "git":
			defaultPort = 9418
		default:
			return cloneURLTarget{}, false
		}
		authority := rest
		if end := strings.IndexAny(rest, "/?#"); end >= 0 {
			authority = rest[:end]
		}
		normHost, isIP6, explicitPort, ok := parseCloneSchemeAuthority(scheme, authority)
		if !ok {
			return cloneURLTarget{}, false
		}
		u, err := url.Parse(raw)
		if err != nil || u.Host == "" || u.Opaque != "" || u.Scheme != scheme {
			return cloneURLTarget{}, false
		}
		port := defaultPort
		if explicitPort != 0 {
			port = explicitPort
		}
		rawPath := u.RawPath
		if rawPath == "" {
			rawPath = u.Path
		}
		// Also inspect the raw path substring before query/fragment for
		// percent-encoded separators or dots (%2f, %5c, %2e).
		rawSub := rawPathFromSchemeURL(raw)
		normPath, pathOK := normalizeCloneRepoPath(u.Path, rawSub, rawPath)
		return cloneURLTarget{
			host:          normHost,
			isIP6:         isIP6,
			port:          port,
			isDefaultPort: port == defaultPort,
			path:          normPath,
			pathValid:     pathOK,
		}, true
	}

	// SCP-style SSH URL: [user@]host:path or [user@][ipv6]:path (port 22).
	hostPart, pathPart, ok := splitCloneSCPURL(raw)
	if !ok || pathPart == "" {
		return cloneURLTarget{}, false
	}
	if strings.Contains(hostPart, "@") {
		if strings.Count(hostPart, "@") != 1 {
			return cloneURLTarget{}, false
		}
		user, hostOnly, _ := strings.Cut(hostPart, "@")
		if !isValidCloneUserToken(user) {
			return cloneURLTarget{}, false
		}
		hostPart = hostOnly
	}
	var normHost string
	var isIP6 bool
	if strings.HasPrefix(hostPart, "[") {
		if !strings.HasSuffix(hostPart, "]") {
			return cloneURLTarget{}, false
		}
		ipStr := hostPart[1 : len(hostPart)-1]
		ip := net.ParseIP(ipStr)
		if ip == nil || ip.To4() != nil {
			return cloneURLTarget{}, false
		}
		normHost = strings.ToLower(ip.String())
		isIP6 = true
	} else {
		h, ok := normalizeCloneHost(hostPart)
		if !ok {
			return cloneURLTarget{}, false
		}
		normHost = h
	}
	normPath, pathOK := normalizeCloneRepoPath(pathPart, pathPart, pathPart)
	return cloneURLTarget{
		host:          normHost,
		isIP6:         isIP6,
		port:          22,
		isDefaultPort: true,
		path:          normPath,
		pathValid:     pathOK,
	}, true
}

func rawPathFromSchemeURL(raw string) string {
	_, rest, ok := strings.Cut(raw, "://")
	if !ok {
		return ""
	}
	if q := strings.IndexAny(rest, "?#"); q >= 0 {
		rest = rest[:q]
	}
	slash := strings.Index(rest, "/")
	if slash < 0 {
		return ""
	}
	return rest[slash:]
}

// parseCloneSchemeAuthority positively validates a scheme:// URL authority
// ([userinfo@]host[:port]). It accepts only:
//   - at most one '@' separating optional userinfo from host[:port]
//   - userinfo consisting solely of [A-Za-z0-9._~-] (not starting with '-'),
//     plus an optional ':password' of the same character set for https://
//   - host = DNS hostname (ASCII LDH, optional single trailing '.') or IPv4 or
//     bracketed IPv6 literal
//   - optional port = decimal TCP port 1..65535 without leading zeros
//
// Any percent-encoding, control characters, whitespace, backslashes, extra '@',
// empty userinfo, empty port, or other characters are rejected, closing
// Go-vs-git authority parser differentials.
func parseCloneSchemeAuthority(scheme, authority string) (host string, isIP6 bool, port int, ok bool) {
	if authority == "" {
		return "", false, 0, false
	}
	hostPort := authority
	if strings.Contains(authority, "@") {
		if strings.Count(authority, "@") != 1 {
			return "", false, 0, false
		}
		userinfo, hp, _ := strings.Cut(authority, "@")
		if !isValidCloneSchemeUserinfo(scheme, userinfo) {
			return "", false, 0, false
		}
		hostPort = hp
	}
	h, v6, p, err := parseCloneAllowlistHostPort(hostPort)
	if err != nil {
		return "", false, 0, false
	}
	return h, v6, p, true
}

func isCloneUserChar(c byte) bool {
	return (c >= 'a' && c <= 'z') ||
		(c >= 'A' && c <= 'Z') ||
		(c >= '0' && c <= '9') ||
		c == '.' || c == '_' || c == '~' || c == '-'
}

func isValidCloneUserToken(s string) bool {
	if s == "" || s[0] == '-' {
		return false
	}
	for i := 0; i < len(s); i++ {
		if !isCloneUserChar(s[i]) {
			return false
		}
	}
	return true
}

func isValidCloneSchemeUserinfo(scheme, userinfo string) bool {
	if userinfo == "" {
		return false
	}
	if scheme == "https" {
		user, pass, hasColon := strings.Cut(userinfo, ":")
		if !isValidCloneUserToken(user) {
			return false
		}
		if hasColon {
			for i := 0; i < len(pass); i++ {
				if !isCloneUserChar(pass[i]) {
					return false
				}
			}
		}
		return true
	}
	// ssh:// and git:// allow only a single login token (no ':').
	return isValidCloneUserToken(userinfo)
}

func normalizeCloneRepoPath(decodedPath, rawSub, rawPath string) (string, bool) {
	for _, check := range []string{rawSub, rawPath} {
		lower := strings.ToLower(check)
		if strings.Contains(lower, "%2f") || strings.Contains(lower, "%5c") || strings.Contains(lower, "%2e") {
			return "", false
		}
	}
	p := strings.TrimPrefix(decodedPath, "/")
	p = strings.TrimRight(p, "/")
	if p == "" {
		return "", false
	}
	parts := strings.Split(p, "/")
	for _, seg := range parts {
		if seg == "" || seg == "." || seg == ".." {
			return "", false
		}
	}
	p = strings.ToLower(p)
	p = strings.TrimSuffix(p, ".git")
	p = strings.TrimRight(p, "/")
	if p == "" {
		return "", false
	}
	return p, true
}

func splitCloneSCPURL(raw string) (hostPart, pathPart string, ok bool) {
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

func isCloneRemoteHelper(raw string) bool {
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
