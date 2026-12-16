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
// When allowlist is non-empty, rawURL must conform to a strict whole-URL
// grammar (no '?', '#', '%', whitespace, control characters, backslashes, or
// other characters anywhere):
//
//   - https://[user[:token]@]host[:port]/owner/[group/.../]repo[.git][/]
//   - ssh://[user@]host[:port]/owner/[group/.../]repo[.git][/]
//   - git://host[:port]/owner/[group/.../]repo[.git][/]
//   - [user@]host:owner/[group/.../]repo[.git][/]
//
// Host matching is exact and case-insensitive (with a single trailing FQDN
// root dot normalized on DNS hostnames). A host-only entry without a port
// matches only the scheme's default port (443, 22, 9418); a host:port entry
// matches only that exact port. An entry with an owner/group prefix
// (host/owner or host/group/subgroup) matches only repository paths under that
// exact whole-segment prefix.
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
	if target.path == "" {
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
		if !isValidClonePathSegment(seg) {
			return "", errors.New("owner path segments must match [A-Za-z0-9._-]+, not start with '-', and not be '.' or '..'")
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

// normalizeCloneHost validates and canonicalizes a non-IPv6 hostname or
// canonical dotted-quad IPv4 address:
//   - IPv4: strict canonical dotted-quad (no trailing dot, no leading zeros)
//   - DNS: lowercased ASCII LDH labels, optional single trailing FQDN root dot
//     stripped, length >= 2, and final label must not be all-numeric (RFC 3696 §2)
func normalizeCloneHost(raw string) (string, bool) {
	h := strings.ToLower(raw)
	if h == "" || len(h) == 1 || strings.HasPrefix(h, "-") || strings.HasPrefix(h, ".") {
		return "", false
	}
	if strings.ContainsAny(h, " \t\r\n%\\/@:?#[]") {
		return "", false
	}
	if ip := net.ParseIP(h); ip != nil {
		if v4 := ip.To4(); v4 != nil && v4.String() == h {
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
	// Reject all-numeric final label (RFC 3696 §2), which also rejects
	// trailing-dot IPv4 ("10.0.0.5.") and ambiguous numeric IPv4 forms
	// ("2130706433", "0177.0.0.1", "127.1", "0x7f.1").
	lastLabel := labels[len(labels)-1]
	allDigits := true
	for i := 0; i < len(lastLabel); i++ {
		if lastLabel[i] < '0' || lastLabel[i] > '9' {
			allDigits = false
			break
		}
	}
	if allDigits {
		return "", false
	}
	return h, true
}

type cloneURLTarget struct {
	host          string
	isIP6         bool
	port          int
	isDefaultPort bool
	path          string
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

// parseCloneURLTarget parses raw against the strict whole-URL grammar:
//   - https://[user[:token]@]host[:port]/owner/[group/.../]repo[.git][/]
//   - ssh://[user@]host[:port]/owner/[group/.../]repo[.git][/]
//   - git://host[:port]/owner/[group/.../]repo[.git][/]
//   - [user@]host:owner/[group/.../]repo[.git][/]
//
// No '?', '#', '%', whitespace, control characters, backslashes, or any other
// characters outside each component's strict character set are accepted.
func parseCloneURLTarget(raw string) (cloneURLTarget, bool) {
	if raw == "" || strings.HasPrefix(raw, "-") {
		return cloneURLTarget{}, false
	}
	for i := 0; i < len(raw); i++ {
		c := raw[i]
		if c <= 0x20 || c >= 0x7f || c == '?' || c == '#' || c == '%' || c == '\\' {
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
		// Split authority and path strictly on '/' (never '?' or '#').
		authority, repoPath, hasSlash := strings.Cut(rest, "/")
		if !hasSlash || authority == "" || repoPath == "" {
			return cloneURLTarget{}, false
		}
		normHost, isIP6, explicitPort, ok := parseCloneSchemeAuthority(scheme, authority)
		if !ok {
			return cloneURLTarget{}, false
		}
		normPath, ok := parseCloneRepoPath(repoPath)
		if !ok {
			return cloneURLTarget{}, false
		}
		port := defaultPort
		if explicitPort != 0 {
			port = explicitPort
		}
		return cloneURLTarget{
			host:          normHost,
			isIP6:         isIP6,
			port:          port,
			isDefaultPort: port == defaultPort,
			path:          normPath,
		}, true
	}

	// SCP-style SSH URL: [user@]host:owner/[group/.../]repo[.git][/] (port 22).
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
	normPath, ok := parseCloneRepoPath(pathPart)
	if !ok {
		return cloneURLTarget{}, false
	}
	return cloneURLTarget{
		host:          normHost,
		isIP6:         isIP6,
		port:          22,
		isDefaultPort: true,
		path:          normPath,
	}, true
}

// parseCloneSchemeAuthority positively validates a scheme:// URL authority
// ([userinfo@]host[:port]).
//   - https:// allows optional user[:token]@
//   - ssh:// allows optional user@
//   - git:// allows no userinfo
func parseCloneSchemeAuthority(scheme, authority string) (host string, isIP6 bool, port int, ok bool) {
	if authority == "" {
		return "", false, 0, false
	}
	hostPort := authority
	if strings.Contains(authority, "@") {
		if scheme == "git" || strings.Count(authority, "@") != 1 {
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
		user, token, hasColon := strings.Cut(userinfo, ":")
		if !isValidCloneUserToken(user) {
			return false
		}
		if hasColon && !isValidCloneUserToken(token) {
			return false
		}
		return true
	}
	// ssh:// allows only a single login token (no ':').
	return isValidCloneUserToken(userinfo)
}

func isClonePathChar(c byte) bool {
	return (c >= 'a' && c <= 'z') ||
		(c >= 'A' && c <= 'Z') ||
		(c >= '0' && c <= '9') ||
		c == '.' || c == '_' || c == '-'
}

func isValidClonePathSegment(seg string) bool {
	if seg == "" || seg == "." || seg == ".." || seg[0] == '-' {
		return false
	}
	for i := 0; i < len(seg); i++ {
		if !isClonePathChar(seg[i]) {
			return false
		}
	}
	return true
}

// parseCloneRepoPath validates owner/[group/.../]repo[.git][/] strictly:
//   - optional single trailing '/' (no leading '/', no '//')
//   - at least 2 segments (supports owner/repo and nested groups such as GitLab
//     group/subgroup/repo)
//   - each segment matches [A-Za-z0-9._-]+, not '.' or '..', not starting with '-'
//   - optional trailing ".git" (case-insensitive) stripped from the final segment,
//     leaving a valid non-empty segment
func parseCloneRepoPath(rawPath string) (string, bool) {
	p := strings.TrimSuffix(rawPath, "/")
	if p == "" {
		return "", false
	}
	parts := strings.Split(p, "/")
	if len(parts) < 2 {
		return "", false
	}
	out := make([]string, len(parts))
	for i, seg := range parts {
		if !isValidClonePathSegment(seg) {
			return "", false
		}
		lower := strings.ToLower(seg)
		if i == len(parts)-1 && strings.HasSuffix(lower, ".git") {
			stripped := strings.TrimSuffix(lower, ".git")
			if !isValidClonePathSegment(stripped) {
				return "", false
			}
			lower = stripped
		}
		out[i] = lower
	}
	return strings.Join(out, "/"), true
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
