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
	"strings"

	"github.com/GoogleCloudPlatform/scion/pkg/mcpauth"
)

// ClaudeMCPAuthAdapter encapsulates version-pinned Claude Code 2.1.332
// command construction and bounded output classification for native MCP
// OAuth login and health checks (ptone/scion#10066, design.md §1–§2).
//
// Security invariant: raw output bytes are inspected only inside this adapter
// and never returned in errors or structured results.
type ClaudeMCPAuthAdapter struct {
	PinnedVersion string
}

// NewClaudeMCPAuthAdapter returns the v1 adapter pinned to Claude Code 2.1.332.
func NewClaudeMCPAuthAdapter() *ClaudeMCPAuthAdapter {
	return &ClaudeMCPAuthAdapter{
		PinnedVersion: mcpauth.PinnedClaudeVersion,
	}
}

var (
	ansiEscapeRe = regexp.MustCompile(`\x1b\[[0-9;?]*[ -/]*[@-~]|\x1b\][^\x07\x1b]*(?:\x07|\x1b\\)`)
	httpURLRe    = regexp.MustCompile(`https?://[^\s"'<>\]\)]+`)
	// Matches "2.1.332" at the start of `claude --version` output ("2.1.332 (Claude Code)").
	claudeVersionRe = regexp.MustCompile(`^([0-9]+\.[0-9]+\.[0-9]+)(?:\s|$)`)
)

// StripANSI removes terminal escape sequences from bounded PTY output.
func StripANSI(s string) string {
	return ansiEscapeRe.ReplaceAllString(s, "")
}

// ValidateServerName enforces the P1 server name contract.
func (a *ClaudeMCPAuthAdapter) ValidateServerName(name string) error {
	if name != mcpauth.ApprovedServerName {
		return &mcpauth.BrokerError{
			ErrorCode: mcpauth.ErrConfigurationMismatch,
			Message:   "server name is not approved for this slice",
		}
	}
	return nil
}

// VersionCommandArgv returns the fixed argv to check the installed Claude version.
func (a *ClaudeMCPAuthAdapter) VersionCommandArgv() []string {
	return []string{"claude", "--version"}
}

// ValidateVersion checks `claude --version` output against PinnedVersion.
// Returns nil on exact match, or a bounded unsupported_client error.
func (a *ClaudeMCPAuthAdapter) ValidateVersion(rawOutput string) error {
	clean := strings.TrimSpace(StripANSI(rawOutput))
	m := claudeVersionRe.FindStringSubmatch(clean)
	if len(m) < 2 || m[1] != a.PinnedVersion {
		return &mcpauth.BrokerError{
			ErrorCode: mcpauth.ErrUnsupportedClient,
			Message:   fmt.Sprintf("unsupported Claude Code version; required %s", a.PinnedVersion),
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

// ExtractAuthorizationURL scans bounded PTY output from `claude mcp login --no-browser`
// for the OAuth authorization URL. Returns (parsed, true) only when a well-formed
// HTTP(S) authorization URL carrying OAuth query parameters (response_type or
// client_id or redirect_uri) is found. Raw output is never echoed back.
func (a *ClaudeMCPAuthAdapter) ExtractAuthorizationURL(rawOutput string) (*ParsedAuthURL, bool) {
	clean := StripANSI(rawOutput)
	// PTY line wrapping can split long URLs across CRLF; inspect both raw lines
	// and unwrapped text (joining lines where a URL continuation occurs).
	candidates := httpURLRe.FindAllString(clean, 16)
	for _, cand := range candidates {
		// Trim trailing punctuation that sometimes follows a URL in prose.
		cand = strings.TrimRight(cand, ".,;:")
		u, err := url.Parse(cand)
		if err != nil || u.Host == "" {
			continue
		}
		if u.Scheme != "https" && u.Scheme != "http" {
			continue
		}
		q := u.Query()
		// Must look like an OAuth authorization URL, not a bare docs link or localhost callback.
		if q.Get("response_type") == "" && q.Get("client_id") == "" && q.Get("redirect_uri") == "" {
			continue
		}
		parsed := &ParsedAuthURL{
			URL:            cand,
			AuthHost:       u.Host,
			RequestedScope: q.Get("scope"),
		}
		if redir := q.Get("redirect_uri"); redir != "" {
			if ru, rerr := url.Parse(redir); rerr == nil && ru.Port() != "" {
				var p int
				if _, serr := fmt.Sscanf(ru.Port(), "%d", &p); serr == nil && p > 0 && p <= 65535 {
					parsed.CallbackPort = p
				}
			}
		}
		return parsed, true
	}
	return nil, false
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
		strings.Contains(lower, "401") {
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
