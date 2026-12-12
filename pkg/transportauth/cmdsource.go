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

package transportauth

import (
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"
)

const (
	// EnvTransportTokenCmd is an optional credential helper command executed
	// directly (without a shell) whose stdout yields a transport bearer token.
	EnvTransportTokenCmd = "SCION_TRANSPORT_TOKEN_CMD"

	// DefaultCommandTimeout bounds one credential helper execution.
	DefaultCommandTimeout = 15 * time.Second

	// DefaultOpaqueTokenTTL is the in-memory cache lifetime used when a
	// credential helper outputs a non-JWT (opaque) token without an exp claim.
	DefaultOpaqueTokenTTL = 5 * time.Minute
)

// CommandExecRunner executes a parsed credential helper argv with timeout and
// returns its stdout. Subpackages outside sciontool's PID-1 import graph
// (such as pkg/transportauth/cmdsource) register DefaultCommandRunner at init
// time so pkg/transportauth itself never imports os/exec.
type CommandExecRunner func(argv []string, timeout time.Duration) (string, error)

// DefaultCommandRunner is the default subprocess runner used by CommandSource
// when no WithCommandRunner option is supplied. It remains nil in lean
// binaries such as sciontool that do not import pkg/transportauth/cmdsource.
var DefaultCommandRunner CommandExecRunner

// ParseCommandArgs splits a command string into argv tokens without invoking a
// shell. Single quotes preserve characters literally; double quotes recognize
// \" and \\ escapes; outside quotes, a backslash escapes whitespace or quotes
// while preserving literal backslashes (e.g. Windows paths). Control
// characters (NUL, CR, LF) and unclosed quotes are rejected.
func ParseCommandArgs(raw string) ([]string, error) {
	for _, r := range raw {
		if (r < 0x20 && r != '\t') || r == 0x7f {
			return nil, errors.New("transport token command contains control characters")
		}
	}

	var args []string
	var cur strings.Builder
	inToken := false
	inSingle := false
	inDouble := false

	runes := []rune(raw)
	for i := 0; i < len(runes); i++ {
		r := runes[i]
		switch {
		case inSingle:
			if r == '\'' {
				inSingle = false
			} else {
				cur.WriteRune(r)
			}
		case inDouble:
			if r == '"' {
				inDouble = false
			} else if r == '\\' && i+1 < len(runes) && (runes[i+1] == '"' || runes[i+1] == '\\') {
				i++
				cur.WriteRune(runes[i])
			} else {
				cur.WriteRune(r)
			}
		default:
			switch r {
			case ' ', '\t':
				if inToken {
					args = append(args, cur.String())
					cur.Reset()
					inToken = false
				}
			case '\'':
				inSingle = true
				inToken = true
			case '"':
				inDouble = true
				inToken = true
			case '\\':
				if i+1 < len(runes) && (runes[i+1] == ' ' || runes[i+1] == '\t' || runes[i+1] == '"' || runes[i+1] == '\'') {
					i++
					cur.WriteRune(runes[i])
				} else {
					cur.WriteRune(r)
				}
				inToken = true
			default:
				cur.WriteRune(r)
				inToken = true
			}
		}
	}

	if inSingle || inDouble {
		return nil, errors.New("transport token command has an unclosed quote")
	}
	if inToken {
		args = append(args, cur.String())
	}
	if len(args) == 0 || strings.TrimSpace(args[0]) == "" {
		return nil, errors.New("transport token command is empty")
	}
	return args, nil
}

// CommandRunner executes a parsed credential helper argv and returns its raw
// stdout. Overridable via WithCommandRunner in tests.
type CommandRunner func(argv []string) (string, error)

// CommandSource is a thread-safe, in-memory TokenSource that executes an
// explicitly configured credential helper command directly (without a shell),
// trims stdout, validates the token, and caches it in memory until RefreshMargin
// before its JWT exp claim (or for opaqueTTL if non-JWT).
type CommandSource struct {
	raw       string
	args      []string
	timeout   time.Duration
	opaqueTTL time.Duration
	now       func() time.Time
	runner    CommandRunner

	mu        sync.RWMutex
	token     string
	expiresAt time.Time
	refreshAt time.Time
}

// CommandSourceOption configures a CommandSource.
type CommandSourceOption func(*CommandSource)

// WithCommandTimeout overrides the per-invocation execution timeout.
func WithCommandTimeout(d time.Duration) CommandSourceOption {
	return func(s *CommandSource) {
		if d > 0 {
			s.timeout = d
		}
	}
}

// WithCommandClock overrides the clock (tests).
func WithCommandClock(now func() time.Time) CommandSourceOption {
	return func(s *CommandSource) { s.now = now }
}

// WithCommandOpaqueTTL overrides the cache TTL used when stdout is not a JWT.
func WithCommandOpaqueTTL(d time.Duration) CommandSourceOption {
	return func(s *CommandSource) {
		if d > 0 {
			s.opaqueTTL = d
		}
	}
}

// WithCommandRunner overrides command execution (tests).
func WithCommandRunner(fn CommandRunner) CommandSourceOption {
	return func(s *CommandSource) { s.runner = fn }
}

// NewCommandSource parses raw into argv without a shell and returns a
// CommandSource. Invalid command syntax fails immediately.
func NewCommandSource(raw string, opts ...CommandSourceOption) (*CommandSource, error) {
	args, err := ParseCommandArgs(raw)
	if err != nil {
		return nil, err
	}
	s := &CommandSource{
		raw:       raw,
		args:      args,
		timeout:   DefaultCommandTimeout,
		opaqueTTL: DefaultOpaqueTokenTTL,
		now:       time.Now,
	}
	for _, o := range opts {
		o(s)
	}
	return s, nil
}

// Token returns a cached token or executes the credential helper once to fetch
// a fresh one. Concurrent callers share a single execution.
func (s *CommandSource) Token() (string, error) {
	s.mu.RLock()
	if s.token != "" && s.now().Before(s.refreshAt) {
		tok := s.token
		s.mu.RUnlock()
		return tok, nil
	}
	s.mu.RUnlock()

	s.mu.Lock()
	defer s.mu.Unlock()

	now := s.now()
	if s.token != "" && now.Before(s.refreshAt) {
		return s.token, nil
	}

	var (
		out string
		err error
	)
	switch {
	case s.runner != nil:
		out, err = s.runner(append([]string(nil), s.args...))
	case DefaultCommandRunner != nil:
		out, err = DefaultCommandRunner(append([]string(nil), s.args...), s.timeout)
	default:
		return "", errors.New("transport token command execution is not available in this binary")
	}
	if err != nil {
		return "", err
	}

	tok := strings.TrimSpace(out)
	if tok == "" {
		return "", errors.New("transport token command returned an empty token")
	}
	for _, r := range tok {
		if r <= ' ' || r == 0x7f {
			return "", errors.New("transport token command returned a token containing whitespace or control characters")
		}
	}

	postNow := s.now()
	var expiresAt, refreshAt time.Time
	expTime, isJWT, err := inspectCommandJWTExpiry(tok, postNow)
	if err != nil {
		return "", err
	}
	if isJWT {
		expiresAt = expTime
		refreshAt = computeRefreshAt(postNow, expiresAt)
	} else {
		expiresAt = postNow.Add(s.opaqueTTL)
		refreshAt = expiresAt
	}

	s.token = tok
	s.expiresAt = expiresAt
	s.refreshAt = refreshAt
	return s.token, nil
}

// inspectCommandJWTExpiry inspects a 3-segment token. If its middle segment is
// a base64url-encoded JSON object, it is treated as a JWT and its RFC 7519
// numeric exp claim is enforced fail-closed (rejecting missing, non-numeric,
// non-positive, or expired exp claims). Non-JWT opaque tokens return
// (zero, false, nil) so callers fall back to opaqueTTL.
func inspectCommandJWTExpiry(tok string, now time.Time) (time.Time, bool, error) {
	if strings.Count(tok, ".") != 2 {
		return time.Time{}, false, nil
	}
	parts := strings.Split(tok, ".")
	payload, err := base64.RawURLEncoding.DecodeString(strings.TrimRight(parts[1], "="))
	if err != nil {
		return time.Time{}, false, nil
	}
	var claims map[string]json.RawMessage
	if err := json.Unmarshal(payload, &claims); err != nil || claims == nil {
		return time.Time{}, false, nil
	}
	rawExp, hasExp := claims["exp"]
	if !hasExp {
		return time.Time{}, true, errors.New("transport token command returned a JWT with no exp claim")
	}
	sec, ok, err := parseNumericDate(rawExp)
	if err != nil {
		return time.Time{}, true, fmt.Errorf("transport token command returned a JWT with invalid exp claim: %w", err)
	}
	if !ok || sec <= 0 {
		return time.Time{}, true, errors.New("transport token command returned a JWT with non-positive exp claim")
	}
	expTime := time.Unix(sec, 0).UTC()
	if !expTime.After(now) {
		return time.Time{}, true, errors.New("transport token command returned an expired JWT")
	}
	return expTime, true, nil
}

// SetToken replaces the cached token and expiry.
func (s *CommandSource) SetToken(token string, expiry time.Time) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.token = token
	s.expiresAt = expiry
	if !expiry.IsZero() {
		s.refreshAt = computeRefreshAt(s.now(), expiry)
	} else {
		s.refreshAt = time.Time{}
	}
}

// Expiry returns the cached token's expiry (zero before first fetch).
func (s *CommandSource) Expiry() time.Time {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.expiresAt
}

// Command returns the configured command string.
func (s *CommandSource) Command() string { return s.raw }

func (s *CommandSource) failClosed() bool { return true }
