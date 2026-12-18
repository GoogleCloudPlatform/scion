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
	"strings"
	"testing"

	"github.com/GoogleCloudPlatform/scion/pkg/mcpauth"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestClaudeMCPAuthAdapter_VersionAndArgv(t *testing.T) {
	a := NewClaudeMCPAuthAdapter()

	for _, good := range []string{
		"2.1.332 (Claude Code)\n",
		"\x1b[32m2.1.332 (Claude Code)\x1b[0m",
		"2.1.337 (Claude Code)\n",
		"2.2.0 (Claude Code)",
		"2.10.5 (Claude Code)",
	} {
		require.NoError(t, a.ValidateVersion(good), "expected %q to be accepted", good)
	}

	for _, bad := range []string{
		"2.1.331 (Claude Code)",
		"1.9.0 (Claude Code)",
		"3.0.0 (Claude Code)",
		"3.1.0 (Claude Code)",
		"",
		"unknown",
	} {
		err := a.ValidateVersion(bad)
		require.Error(t, err, "expected %q to be rejected", bad)
		var be *mcpauth.BrokerError
		require.ErrorAs(t, err, &be)
		assert.Equal(t, mcpauth.ErrUnsupportedClient, be.ErrorCode)
	}

	for _, validName := range []string{"auth-probe", "scion-hub", "my_mcp_1", "a"} {
		argv, err := a.LoginCommandArgv(validName)
		require.NoError(t, err, "valid server name %q", validName)
		assert.Equal(t, []string{"claude", "mcp", "login", validName, "--no-browser"}, argv)

		getArgv, err := a.HealthCheckCommandArgv(validName)
		require.NoError(t, err, "valid server name %q", validName)
		assert.Equal(t, []string{"claude", "mcp", "get", validName}, getArgv)
	}

	for _, invalidName := range []string{"", "-v", "--no-browser", "foo bar", "../x", "foo-", "_bar", "a;id", strings.Repeat("a", 129)} {
		_, err := a.LoginCommandArgv(invalidName)
		require.Error(t, err, "expected invalid server name %q to be rejected", invalidName)
		var be *mcpauth.BrokerError
		require.ErrorAs(t, err, &be)
		assert.Equal(t, mcpauth.ErrConfigurationMismatch, be.ErrorCode)

		_, err = a.HealthCheckCommandArgv(invalidName)
		require.Error(t, err, "expected invalid server name %q to be rejected by HealthCheckCommandArgv", invalidName)
	}
}

func TestClaudeMCPAuthAdapter_ExtractAuthURLAndLoginExit(t *testing.T) {
	a := NewClaudeMCPAuthAdapter()

	fullURL := "https://auth.example.test/auth/authorize?response_type=code&client_id=scion-mcp-auth-test&redirect_uri=http%3A%2F%2Flocalhost%3A18541%2Fcallback&code_challenge=E9Melhoa2OwvFrEMTJguCHaoeK1t8URWbuGJSstw-cM&code_challenge_method=S256&scope=probe%3Aread&state=xyz789"
	raw := "\x1b[1mOpen this URL in your browser:\x1b[0m\r\n" +
		fullURL + "\r\n" +
		"Waiting for authorization… (^C to cancel)\r\n"
	parsed, ok := a.ExtractAuthorizationURL(raw, 18541)
	require.True(t, ok)
	assert.Equal(t, fullURL, parsed.URL)
	assert.Equal(t, "auth.example.test", parsed.AuthHost)
	assert.Equal(t, "probe:read", parsed.RequestedScope)
	assert.Equal(t, 18541, parsed.CallbackPort)

	// Ephemeral callback port (expectedCallbackPort == 0) accepts any valid loopback port.
	ephemeralURL := "https://hub.example.test/oauth/authorize?response_type=code&client_id=dcr-client&redirect_uri=http%3A%2F%2Flocalhost%3A54321%2Fcallback&code_challenge=E9Melhoa2OwvFrEMTJguCHaoeK1t8URWbuGJSstw-cM&code_challenge_method=S256&scope=mcp%3Aread&state=abc123"
	parsedEphemeral, ok := a.ExtractAuthorizationURL("Open:\r\n"+ephemeralURL+"\r\n", 0)
	require.True(t, ok)
	assert.Equal(t, ephemeralURL, parsedEphemeral.URL)
	assert.Equal(t, "hub.example.test", parsedEphemeral.AuthHost)
	assert.Equal(t, 54321, parsedEphemeral.CallbackPort)

	// Non-OAuth URLs are ignored.
	_, ok = a.ExtractAuthorizationURL("See docs at https://docs.example.test/help\r\n", 18541)
	assert.False(t, ok)

	// Unterminated URL at EOF is rejected during streaming, accepted only with AllowEOF.
	_, ok = a.ExtractAuthorizationURL("Open:\r\n"+fullURL, 18541)
	assert.False(t, ok, "unterminated URL must not be accepted during streaming")
	parsedEOF, ok := a.ExtractAuthorizationURLWithOptions("Open:\r\n"+fullURL, ExtractAuthURLOptions{
		ExpectedCallbackPort: 18541,
		AllowEOF:             true,
	})
	require.True(t, ok)
	assert.Equal(t, fullURL, parsedEOF.URL)

	// Login exit 0 -> authorized, NEVER ready.
	st, ec := a.ClassifyLoginExit(0, true, raw)
	assert.Equal(t, mcpauth.StateAuthorized, st)
	assert.Nil(t, ec)

	// Non-zero exit without URL -> url_parse_failed.
	st, ec = a.ClassifyLoginExit(1, false, "some error")
	assert.Equal(t, mcpauth.StateFailed, st)
	require.NotNil(t, ec)
	assert.Equal(t, mcpauth.ErrURLParseFailed, *ec)

	// Missing server -> configuration_mismatch.
	st, ec = a.ClassifyLoginExit(1, false, "No MCP server found with name: auth-probe")
	assert.Equal(t, mcpauth.StateFailed, st)
	require.NotNil(t, ec)
	assert.Equal(t, mcpauth.ErrConfigurationMismatch, *ec)
}

func wrapAtColumns(s string, cols int) string {
	var parts []string
	for len(s) > cols {
		parts = append(parts, s[:cols])
		s = s[cols:]
	}
	if len(s) > 0 {
		parts = append(parts, s)
	}
	return strings.Join(parts, "\r\n")
}

func TestClaudeMCPAuthAdapter_ExtractAuthURL_ByteOffsetsAnd80ColWrap(t *testing.T) {
	a := NewClaudeMCPAuthAdapter()

	fullURL := "https://auth.example.test/auth/authorize?response_type=code&client_id=scion-mcp-auth-test&redirect_uri=http%3A%2F%2Flocalhost%3A18541%2Fcallback&code_challenge=E9Melhoa2OwvFrEMTJguCHaoeK1t8URWbuGJSstw-cM&code_challenge_method=S256&state=xyz789&scope=probe%3Aread"

	t.Run("unwrapped split at every byte offset", func(t *testing.T) {
		raw := "Open this URL in your browser:\r\n" + fullURL + "\r\nWaiting for authorization...\r\n"
		matched := false
		for i := 0; i <= len(raw); i++ {
			parsed, ok := a.ExtractAuthorizationURL(raw[:i], 18541)
			if ok {
				matched = true
				assert.Equal(t, fullURL, parsed.URL, "offset %d yielded truncated/corrupt URL", i)
				assert.Equal(t, 18541, parsed.CallbackPort)
				assert.Equal(t, "probe:read", parsed.RequestedScope)
			}
		}
		assert.True(t, matched, "expected full URL to match once terminated")
	})

	t.Run("80-column CRLF wrap split at every byte offset", func(t *testing.T) {
		wrapped := wrapAtColumns(fullURL, 80)
		raw := "Open this URL in your browser:\r\n" + wrapped + "\r\nWaiting for authorization...\r\n"
		matched := false
		for i := 0; i <= len(raw); i++ {
			parsed, ok := a.ExtractAuthorizationURL(raw[:i], 18541)
			if ok {
				matched = true
				assert.Equal(t, fullURL, parsed.URL, "offset %d yielded truncated/corrupt URL", i)
				assert.Equal(t, 18541, parsed.CallbackPort)
				assert.Equal(t, "probe:read", parsed.RequestedScope)
			}
		}
		assert.True(t, matched, "expected 80-col wrapped URL to match once terminated")
	})

	t.Run("80-column wrap where required params appear before final wrap line", func(t *testing.T) {
		// Place state & PKCE early so line 2 already has all required params, while line 3 continues scope.
		urlEarlyState := "https://auth.example.test/auth/authorize?response_type=code&code_challenge_method=S256&code_challenge=abc123def456&state=xyz789&redirect_uri=http%3A%2F%2Flocalhost%3A18541%2Fcallback&scope=probe%3Aread"
		wrapped := wrapAtColumns(urlEarlyState, 80)
		raw := "Open:\r\n" + wrapped + "\r\nWaiting for authorization...\r\n"
		matched := false
		for i := 0; i <= len(raw); i++ {
			parsed, ok := a.ExtractAuthorizationURL(raw[:i], 18541)
			if ok {
				matched = true
				assert.Equal(t, urlEarlyState, parsed.URL, "offset %d latched onto premature prefix", i)
			}
		}
		assert.True(t, matched)
	})
}

func TestClaudeMCPAuthAdapter_ExtractAuthURL_ParamValidation(t *testing.T) {
	a := NewClaudeMCPAuthAdapter()

	validBase := "https://auth.example.test/auth/authorize?response_type=code&code_challenge=abc123&code_challenge_method=S256&state=st1&redirect_uri=http%3A%2F%2Flocalhost%3A18541%2Fcallback\r\n"
	parsed, ok := a.ExtractAuthorizationURL(validBase, 18541)
	require.True(t, ok)
	assert.Equal(t, 18541, parsed.CallbackPort)

	// Localhost http fixture is explicitly allowed.
	localHTTP := "http://127.0.0.1:19000/auth/authorize?response_type=code&code_challenge=abc123&code_challenge_method=S256&state=st1&redirect_uri=http%3A%2F%2F127.0.0.1%3A18541%2Fcallback\r\n"
	parsed, ok = a.ExtractAuthorizationURL(localHTTP, 18541)
	require.True(t, ok)
	assert.Equal(t, "127.0.0.1:19000", parsed.AuthHost)

	badCases := []struct {
		name string
		url  string
		port int
	}{
		{"non-loopback http auth host", "http://auth.example.test/auth/authorize?response_type=code&code_challenge=abc&code_challenge_method=S256&state=s&redirect_uri=http%3A%2F%2Flocalhost%3A18541%2Fcallback\r\n", 18541},
		{"wrong response_type", "https://auth.example.test/auth/authorize?response_type=token&code_challenge=abc&code_challenge_method=S256&state=s&redirect_uri=http%3A%2F%2Flocalhost%3A18541%2Fcallback\r\n", 18541},
		{"missing code_challenge", "https://auth.example.test/auth/authorize?response_type=code&code_challenge_method=S256&state=s&redirect_uri=http%3A%2F%2Flocalhost%3A18541%2Fcallback\r\n", 18541},
		{"wrong code_challenge_method", "https://auth.example.test/auth/authorize?response_type=code&code_challenge=abc&code_challenge_method=plain&state=s&redirect_uri=http%3A%2F%2Flocalhost%3A18541%2Fcallback\r\n", 18541},
		{"missing state", "https://auth.example.test/auth/authorize?response_type=code&code_challenge=abc&code_challenge_method=S256&redirect_uri=http%3A%2F%2Flocalhost%3A18541%2Fcallback\r\n", 18541},
		{"non-loopback redirect_uri", "https://auth.example.test/auth/authorize?response_type=code&code_challenge=abc&code_challenge_method=S256&state=s&redirect_uri=https%3A%2F%2Fevil.example%2Fcallback\r\n", 18541},
		{"mismatched callback port", "https://auth.example.test/auth/authorize?response_type=code&code_challenge=abc&code_challenge_method=S256&state=s&redirect_uri=http%3A%2F%2Flocalhost%3A19999%2Fcallback\r\n", 18541},
	}
	for _, tc := range badCases {
		t.Run(tc.name, func(t *testing.T) {
			_, ok := a.ExtractAuthorizationURL(tc.url, tc.port)
			assert.False(t, ok, "expected %s to be rejected", tc.name)
		})
	}
}

func TestClaudeMCPAuthAdapter_ClassifyHealthCheck(t *testing.T) {
	a := NewClaudeMCPAuthAdapter()
	expectedURL := "https://fixture.example.test/mcp"

	// Connected + matching URL -> ready.
	okOut := "auth-probe:\n  Scope: User config\n  Status: ✓ Connected\n  Type: http\n  URL: https://fixture.example.test/mcp\n"
	res := a.ClassifyHealthCheck(0, okOut, expectedURL)
	assert.Equal(t, mcpauth.StateReady, res.State)
	assert.Nil(t, res.ErrorCode)

	// URL mismatch -> configuration_mismatch.
	mismatchOut := "auth-probe:\n  Status: ✓ Connected\n  URL: https://other.example.test/mcp\n"
	res = a.ClassifyHealthCheck(0, mismatchOut, expectedURL)
	assert.Equal(t, mcpauth.StateFailed, res.State)
	require.NotNil(t, res.ErrorCode)
	assert.Equal(t, mcpauth.ErrConfigurationMismatch, *res.ErrorCode)

	// Needs authentication -> login_required.
	unauthOut := "auth-probe:\n  Status: ⚠ Needs authentication\n  URL: https://fixture.example.test/mcp\n"
	res = a.ClassifyHealthCheck(0, unauthOut, expectedURL)
	assert.Equal(t, mcpauth.StateFailed, res.State)
	require.NotNil(t, res.ErrorCode)
	assert.Equal(t, mcpauth.ErrLoginRequired, *res.ErrorCode)

	// Unknown output -> verification_failed (never guessed ready).
	res = a.ClassifyHealthCheck(0, "auth-probe:\n  URL: https://fixture.example.test/mcp\n  Some new output\n", expectedURL)
	assert.Equal(t, mcpauth.StateVerificationFailed, res.State)
	require.NotNil(t, res.ErrorCode)
	assert.Equal(t, mcpauth.ErrVerificationFailed, *res.ErrorCode)

	// Port or timestamp containing "401" must NOT trigger spurious login_required.
	port401URL := "https://127.0.0.1:14010/mcp"
	port401Out := "auth-probe:\n  Status: ✓ Connected\n  URL: https://127.0.0.1:14010/mcp\n  Latency: 401ms\n"
	res = a.ClassifyHealthCheck(0, port401Out, port401URL)
	assert.Equal(t, mcpauth.StateReady, res.State)
	assert.Nil(t, res.ErrorCode)

	// Explicit HTTP 401 phrases still trigger login_required.
	for _, phrase := range []string{"HTTP 401", "HTTP/1.1 401", "status: 401", "status code 401", "401 Unauthorized"} {
		res = a.ClassifyHealthCheck(1, "auth-probe:\n  Error: "+phrase+"\n  URL: "+expectedURL+"\n", expectedURL)
		assert.Equal(t, mcpauth.StateFailed, res.State, "phrase %q", phrase)
		require.NotNil(t, res.ErrorCode, "phrase %q", phrase)
		assert.Equal(t, mcpauth.ErrLoginRequired, *res.ErrorCode, "phrase %q", phrase)
	}

	// Ambiguous / disconnected / pending-approval outputs must NEVER reach ready.
	for _, tc := range []struct {
		name   string
		exit   int
		output string
	}{
		{"disconnected", 0, "auth-probe:\n  Status: Disconnected\n  URL: " + expectedURL + "\n"},
		{"failed_to_connect", 0, "auth-probe:\n  Status: Connected (failed to connect)\n  URL: " + expectedURL + "\n"},
		{"pending_approval", 0, "auth-probe:\n  Status: Connected - pending approval\n  URL: " + expectedURL + "\n"},
		{"nonzero_exit_with_connected", 1, "auth-probe:\n  Status: ✓ Connected\n  URL: " + expectedURL + "\n"},
		{"empty_output", 0, ""},
	} {
		res = a.ClassifyHealthCheck(tc.exit, tc.output, expectedURL)
		assert.Equal(t, mcpauth.StateVerificationFailed, res.State, tc.name)
		require.NotNil(t, res.ErrorCode, tc.name)
		assert.Equal(t, mcpauth.ErrVerificationFailed, *res.ErrorCode, tc.name)
	}

	// Connected output missing URL when expectedServerURL is provided -> configuration_mismatch.
	res = a.ClassifyHealthCheck(0, "auth-probe:\n  Status: ✓ Connected\n", expectedURL)
	assert.Equal(t, mcpauth.StateFailed, res.State)
	require.NotNil(t, res.ErrorCode)
	assert.Equal(t, mcpauth.ErrConfigurationMismatch, *res.ErrorCode)
}

func TestClaudeMCPAuthAdapter_UnknownVersionAndUnknownLoginOutput(t *testing.T) {
	a := NewClaudeMCPAuthAdapter()

	for _, badVer := range []string{"", "1.9.9 (Claude Code)", "2.1.331 (Claude Code)", "3.0.0", "claude: command not found"} {
		err := a.ValidateVersion(badVer)
		var be *mcpauth.BrokerError
		require.ErrorAs(t, err, &be, "version %q", badVer)
		assert.Equal(t, mcpauth.ErrUnsupportedClient, be.ErrorCode, "version %q", badVer)
	}

	// Exit 0 without URL and without any auth confirmation -> url_parse_failed (never authorized/ready).
	st, ec := a.ClassifyLoginExit(0, false, "unexpected claude output")
	assert.Equal(t, mcpauth.StateFailed, st)
	require.NotNil(t, ec)
	assert.Equal(t, mcpauth.ErrURLParseFailed, *ec)

	// Non-zero exit without URL -> url_parse_failed.
	st, ec = a.ClassifyLoginExit(1, false, "some error")
	assert.Equal(t, mcpauth.StateFailed, st)
	require.NotNil(t, ec)
	assert.Equal(t, mcpauth.ErrURLParseFailed, *ec)

	// Non-zero exit after URL -> login_failed.
	st, ec = a.ClassifyLoginExit(1, true, "callback timeout")
	assert.Equal(t, mcpauth.StateFailed, st)
	require.NotNil(t, ec)
	assert.Equal(t, mcpauth.ErrLoginFailed, *ec)
}
