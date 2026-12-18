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

package harness

import (
	"fmt"
	"net/url"
	"regexp"
	"strconv"
	"strings"

	"github.com/GoogleCloudPlatform/scion/pkg/mcpauth"
)

// ClaudeMCPAuthAdapter encapsulates Claude Code (>= 2.1.332, < 3.0.0)
// command construction and bounded output classification for native MCP
// OAuth login and health checks (ptone/scion#10066, ptone/scion#12062).
//
// Security invariant: raw output bytes are inspected only inside this adapter
// and never returned in errors or structured results.
type ClaudeMCPAuthAdapter struct {
	MinVersion string
}

// NewClaudeMCPAuthAdapter returns the v1 adapter enforcing the bounded
// Claude Code semver floor (MinClaudeVersion <= v < next major).
func NewClaudeMCPAuthAdapter() *ClaudeMCPAuthAdapter {
	return &ClaudeMCPAuthAdapter{
		MinVersion: mcpauth.MinClaudeVersion,
	}
}

var (
	ansiEscapeRe = regexp.MustCompile(`\x1b\[[0-9;?]*[ -/]*[@-~]|\x1b\][^\x07\x1b]*(?:\x07|\x1b\\)`)
	// Matches "2.1.332" at the start of `claude --version` output ("2.1.332 (Claude Code)").
	claudeVersionRe = regexp.MustCompile(`^([0-9]+\.[0-9]+\.[0-9]+)(?:\s|$)`)
	// Matches explicit HTTP 401 status phrases without triggering on ports or timestamps containing "401".
	http401StatusRe = regexp.MustCompile(`\b(?:http(?:/[0-9.]+)?\s+401|status(?:\s+code)?[:\s]+401|401\s+unauthorized)\b`)
)

// StripANSI removes terminal escape sequences from bounded PTY output.
func StripANSI(s string) string {
	return ansiEscapeRe.ReplaceAllString(s, "")
}

// ValidateServerName enforces safe MCP server names (alphanumeric start/end,
// interior [A-Za-z0-9_-], max 128 chars, never starting with '-' to prevent
// CLI flag injection).
func (a *ClaudeMCPAuthAdapter) ValidateServerName(name string) error {
	if !mcpauth.ValidateServerName(name) {
		return &mcpauth.BrokerError{
			ErrorCode: mcpauth.ErrConfigurationMismatch,
			Message:   "invalid MCP server name",
		}
	}
	return nil
}

// VersionCommandArgv returns the fixed argv to check the installed Claude version.
func (a *ClaudeMCPAuthAdapter) VersionCommandArgv() []string {
	return []string{"claude", "--version"}
}

func parseSemverTriple(raw string) (major, minor, patch int, ok bool) {
	parts := strings.Split(raw, ".")
	if len(parts) != 3 {
		return 0, 0, 0, false
	}
	maj, err1 := strconv.Atoi(parts[0])
	min, err2 := strconv.Atoi(parts[1])
	pat, err3 := strconv.Atoi(parts[2])
	if err1 != nil || err2 != nil || err3 != nil || maj < 0 || min < 0 || pat < 0 {
		return 0, 0, 0, false
	}
	return maj, min, pat, true
}

// ValidateVersion checks `claude --version` output against the bounded semver
// floor: MinVersion <= v < (minMajor + 1).0.0.
// Returns nil when supported, or a bounded unsupported_client error.
func (a *ClaudeMCPAuthAdapter) ValidateVersion(rawOutput string) error {
	minVer := a.MinVersion
	if minVer == "" {
		minVer = mcpauth.MinClaudeVersion
	}
	minMaj, minMin, minPat, minOK := parseSemverTriple(minVer)
	if !minOK {
		return &mcpauth.BrokerError{
			ErrorCode: mcpauth.ErrUnsupportedClient,
			Message:   "invalid minimum Claude Code version configuration",
		}
	}
	clean := strings.TrimSpace(StripANSI(rawOutput))
	m := claudeVersionRe.FindStringSubmatch(clean)
	if len(m) < 2 {
		return &mcpauth.BrokerError{
			ErrorCode: mcpauth.ErrUnsupportedClient,
			Message:   fmt.Sprintf("unsupported Claude Code version; required >= %s and < %d.0.0", minVer, minMaj+1),
		}
	}
	maj, min, pat, ok := parseSemverTriple(m[1])
	if !ok || maj != minMaj || min < minMin || (min == minMin && pat < minPat) {
		return &mcpauth.BrokerError{
			ErrorCode: mcpauth.ErrUnsupportedClient,
			Message:   fmt.Sprintf("unsupported Claude Code version; required >= %s and < %d.0.0", minVer, minMaj+1),
		}
	}
	return nil
}

// LoginCommandArgv returns the fixed, shell-free argv for `claude mcp login`.
// Note: --callback-port is NOT valid on `claude mcp login` (it belongs only on
// `claude mcp add`).
func (a *ClaudeMCPAuthAdapter) LoginCommandArgv(serverName string) ([]string, error) {
	if err := a.ValidateServerName(serverName); err != nil {
		return nil, err
	}
	return []string{"claude", "mcp", "login", serverName, "--no-browser"}, nil
}

// HealthCheckCommandArgv returns the fixed, shell-free argv for `claude mcp get`.
func (a *ClaudeMCPAuthAdapter) HealthCheckCommandArgv(serverName string) ([]string, error) {
	if err := a.ValidateServerName(serverName); err != nil {
		return nil, err
	}
	return []string{"claude", "mcp", "get", serverName}, nil
}

// ParsedAuthURL is the extracted, validated OAuth authorization URL and its
// non-secret display metadata.
type ParsedAuthURL struct {
	URL            string
	AuthHost       string
	RequestedScope string
	CallbackPort   int
}

// ExtractAuthURLOptions controls OAuth authorization URL extraction behavior.
type ExtractAuthURLOptions struct {
	// ExpectedCallbackPort, when > 0, requires the loopback redirect_uri port
	// to match this exact port.
	ExpectedCallbackPort int
	// AllowEOF permits accepting a URL at the very end of rawOutput without a
	// trailing whitespace/newline terminator (used only on process exit or PTY
	// read idle).
	AllowEOF bool
}

// ExtractAuthorizationURL scans bounded PTY output from `claude mcp login --no-browser`
// for a terminated, validated OAuth 2.1 PKCE authorization URL.
// Raw output is never echoed back.
func (a *ClaudeMCPAuthAdapter) ExtractAuthorizationURL(rawOutput string, expectedCallbackPort int) (*ParsedAuthURL, bool) {
	return a.ExtractAuthorizationURLWithOptions(rawOutput, ExtractAuthURLOptions{
		ExpectedCallbackPort: expectedCallbackPort,
		AllowEOF:             false,
	})
}

// ExtractAuthorizationURLWithOptions scans bounded PTY output for a terminated
// OAuth authorization URL, unwrapping PTY line-wrap continuations and validating
// required OAuth 2.1 PKCE parameters (response_type=code, code_challenge_method=S256,
// non-empty code_challenge and state, loopback redirect_uri matching
// ExpectedCallbackPort when set, and https scheme or loopback http fixture).
func (a *ClaudeMCPAuthAdapter) ExtractAuthorizationURLWithOptions(rawOutput string, opts ExtractAuthURLOptions) (*ParsedAuthURL, bool) {
	clean := StripANSI(rawOutput)
	candidates := extractTerminatedURLCandidates(clean, opts.AllowEOF)
	for _, cand := range candidates {
		// Trim trailing punctuation that sometimes follows a URL in prose.
		cand = strings.TrimRight(cand, ".,;:")
		u, err := url.Parse(cand)
		if err != nil || u.Host == "" {
			continue
		}
		switch u.Scheme {
		case "https":
			// Allowed for any non-empty host.
		case "http":
			// Only allow plaintext http for explicit loopback test fixtures.
			if !isLoopbackHost(u.Hostname()) {
				continue
			}
		default:
			continue
		}
		q := u.Query()
		if q.Get("response_type") != "code" ||
			q.Get("code_challenge_method") != "S256" ||
			strings.TrimSpace(q.Get("code_challenge")) == "" ||
			strings.TrimSpace(q.Get("state")) == "" {
			continue
		}
		redir := q.Get("redirect_uri")
		if redir == "" {
			continue
		}
		ru, rerr := url.Parse(redir)
		if rerr != nil || ru.Scheme != "http" || !isLoopbackHost(ru.Hostname()) || ru.Port() == "" {
			continue
		}
		port, perr := strconv.Atoi(ru.Port())
		if perr != nil || port <= 0 || port > 65535 {
			continue
		}
		if opts.ExpectedCallbackPort > 0 && port != opts.ExpectedCallbackPort {
			continue
		}
		return &ParsedAuthURL{
			URL:            cand,
			AuthHost:       u.Host,
			RequestedScope: q.Get("scope"),
			CallbackPort:   port,
		}, true
	}
	return nil, false
}

func isLoopbackHost(host string) bool {
	h := strings.ToLower(strings.TrimSpace(host))
	return h == "localhost" || h == "127.0.0.1" || h == "::1"
}

func isURLTerminatorByte(b byte) bool {
	switch b {
	case ' ', '\t', '\r', '\n', '"', '\'', '<', '>', ']', ')':
		return true
	default:
		return b < 0x20 || b == 0x7f
	}
}

func isLikelyWrapWidth(lineLen int) bool {
	return lineLen == 80 || lineLen == 200
}

func hasURLSyntaxChar(s string) bool {
	return strings.ContainsAny(s, "&=%/?")
}

func isURLContinuationLine(prevLine, nextLine string) bool {
	if nextLine == "" {
		return false
	}
	if strings.HasPrefix(nextLine, "http://") || strings.HasPrefix(nextLine, "https://") {
		return false
	}
	if strings.HasSuffix(nextLine, "...") || strings.Contains(nextLine, "…") {
		return false
	}
	for i := 0; i < len(nextLine); i++ {
		if isURLTerminatorByte(nextLine[i]) {
			return false
		}
	}
	return isLikelyWrapWidth(len(prevLine)) || hasURLSyntaxChar(nextLine)
}

func extractTerminatedURLCandidates(clean string, allowEOF bool) []string {
	norm := strings.ReplaceAll(clean, "\r\n", "\n")
	norm = strings.ReplaceAll(norm, "\r", "\n")
	lines := strings.Split(norm, "\n")

	var out []string
	for i := 0; i < len(lines); i++ {
		line := lines[i]
		searchFrom := 0
		for searchFrom < len(line) {
			idxHTTP := strings.Index(line[searchFrom:], "http://")
			idxHTTPS := strings.Index(line[searchFrom:], "https://")
			rel := -1
			switch {
			case idxHTTP >= 0 && idxHTTPS >= 0:
				if idxHTTP < idxHTTPS {
					rel = idxHTTP
				} else {
					rel = idxHTTPS
				}
			case idxHTTP >= 0:
				rel = idxHTTP
			case idxHTTPS >= 0:
				rel = idxHTTPS
			}
			if rel < 0 {
				break
			}
			start := searchFrom + rel
			end := start
			for end < len(line) && !isURLTerminatorByte(line[end]) {
				end++
			}
			if end < len(line) {
				// Terminated on the same line by whitespace or closing delimiter.
				out = append(out, line[start:end])
				searchFrom = end + 1
				continue
			}

			// URL reached end of line i; unwrap any CRLF/LF continuation lines.
			var sb strings.Builder
			sb.WriteString(line[start:end])
			j := i
			for j+1 < len(lines) && isURLContinuationLine(lines[j], lines[j+1]) {
				j++
				sb.WriteString(lines[j])
			}

			// Check whether the unwrapped URL is terminated.
			terminated := false
			if j < len(lines)-1 {
				// There is at least a newline after line j.
				// If line j is at a standard PTY wrap width and nothing follows its
				// trailing newline yet, wait for the next chunk or allowEOF.
				if !allowEOF && j == len(lines)-2 && lines[j+1] == "" && isLikelyWrapWidth(len(lines[j])) {
					terminated = false
				} else {
					terminated = true
				}
			} else if allowEOF {
				terminated = true
			}
			if terminated {
				out = append(out, sb.String())
			}
			i = j
			break
		}
	}
	return out
}

// ClassifyLoginExit classifies the terminal outcome of `claude mcp login --no-browser`.
// Per design.md §2, login exit alone yields StateAuthorized, NEVER StateReady.
func (a *ClaudeMCPAuthAdapter) ClassifyLoginExit(exitCode int, sawURL bool, rawOutput string) (mcpauth.State, *mcpauth.ErrorCode) {
	cleanLower := strings.ToLower(StripANSI(rawOutput))

	if strings.Contains(cleanLower, "not found") ||
		strings.Contains(cleanLower, "no mcp server") ||
		strings.Contains(cleanLower, "does not exist") {
		ec := mcpauth.ErrConfigurationMismatch
		return mcpauth.StateFailed, &ec
	}

	if exitCode == 0 {
		if !sawURL && !strings.Contains(cleanLower, "authenticated") && !strings.Contains(cleanLower, "authorized") && !strings.Contains(cleanLower, "success") {
			ec := mcpauth.ErrURLParseFailed
			return mcpauth.StateFailed, &ec
		}
		return mcpauth.StateAuthorized, nil
	}

	if !sawURL {
		ec := mcpauth.ErrURLParseFailed
		return mcpauth.StateFailed, &ec
	}
	ec := mcpauth.ErrLoginFailed
	return mcpauth.StateFailed, &ec
}

// HealthCheckOutcome is the bounded, classified result of `claude mcp get <name>`.
type HealthCheckOutcome struct {
	State     mcpauth.State
	ErrorCode *mcpauth.ErrorCode
	NativeURL string
}

// ClassifyHealthCheck inspects the bounded output and exit code of
// `claude mcp get <name>` against expectedServerURL (when non-empty).
//
// Contract (design.md §2):
//   - Mismatched native URL or missing server -> configuration_mismatch (failed)
//   - Auth-required indicators -> login_required (failed in check mode / verification_failed)
//   - Explicit connected indicator with exit 0 and matching URL -> ready
//   - Any unknown or ambiguous output -> verification_failed (never guessed ready)
func (a *ClaudeMCPAuthAdapter) ClassifyHealthCheck(exitCode int, rawOutput, expectedServerURL string) HealthCheckOutcome {
	clean := StripANSI(rawOutput)
	lower := strings.ToLower(clean)

	// Extract native URL from "URL: <url>" line when present.
	nativeURL := extractFieldLine(clean, "URL:")
	if strings.Contains(lower, "not found") ||
		strings.Contains(lower, "no mcp server") ||
		strings.Contains(lower, "does not exist") {
		ec := mcpauth.ErrConfigurationMismatch
		return HealthCheckOutcome{State: mcpauth.StateFailed, ErrorCode: &ec, NativeURL: nativeURL}
	}

	if expectedServerURL != "" && nativeURL != "" {
		if !sameNormalizedURL(nativeURL, expectedServerURL) {
			ec := mcpauth.ErrConfigurationMismatch
			return HealthCheckOutcome{State: mcpauth.StateFailed, ErrorCode: &ec, NativeURL: nativeURL}
		}
	}

	// Explicit authentication-required signals.
	if strings.Contains(lower, "needs authentication") ||
		strings.Contains(lower, "authentication required") ||
		strings.Contains(lower, "not authenticated") ||
		strings.Contains(lower, "unauthorized") ||
		http401StatusRe.MatchString(lower) {
		ec := mcpauth.ErrLoginRequired
		return HealthCheckOutcome{State: mcpauth.StateFailed, ErrorCode: &ec, NativeURL: nativeURL}
	}

	// Explicit connected indicator (Claude Code 2.1.332 `claude mcp get`).
	// Require exitCode == 0, an explicit "connected" status line without
	// failure/disconnected markers, and (when expectedServerURL is given) a
	// matching native URL.
	if exitCode == 0 &&
		(strings.Contains(clean, "✓ Connected") ||
			hasStatusLineConnected(clean)) &&
		!strings.Contains(lower, "disconnected") &&
		!strings.Contains(lower, "failed to connect") &&
		!strings.Contains(lower, "pending approval") {
		if expectedServerURL != "" && nativeURL == "" {
			// Cannot confirm native server URL agrees with Hub effective URL.
			ec := mcpauth.ErrConfigurationMismatch
			return HealthCheckOutcome{State: mcpauth.StateFailed, ErrorCode: &ec}
		}
		return HealthCheckOutcome{State: mcpauth.StateReady, NativeURL: nativeURL}
	}

	// Unknown or failed health check -> verification_failed (never guess ready).
	ec := mcpauth.ErrVerificationFailed
	return HealthCheckOutcome{State: mcpauth.StateVerificationFailed, ErrorCode: &ec, NativeURL: nativeURL}
}

func extractFieldLine(clean, prefix string) string {
	for _, line := range strings.Split(clean, "\n") {
		trimmed := strings.TrimSpace(line)
		if strings.HasPrefix(trimmed, prefix) {
			return strings.TrimSpace(strings.TrimPrefix(trimmed, prefix))
		}
	}
	return ""
}

func hasStatusLineConnected(clean string) bool {
	status := strings.ToLower(extractFieldLine(clean, "Status:"))
	return strings.Contains(status, "connected") && !strings.Contains(status, "disconnected")
}

func sameNormalizedURL(a, b string) bool {
	na := strings.TrimRight(strings.TrimSpace(a), "/")
	nb := strings.TrimRight(strings.TrimSpace(b), "/")
	return na == nb
}
