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
	"testing"

	"github.com/GoogleCloudPlatform/scion/pkg/mcpauth"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestClaudeMCPAuthAdapter_VersionAndArgv(t *testing.T) {
	a := NewClaudeMCPAuthAdapter()

	require.NoError(t, a.ValidateVersion("2.1.332 (Claude Code)\n"))
	require.NoError(t, a.ValidateVersion("\x1b[32m2.1.332 (Claude Code)\x1b[0m"))

	for _, bad := range []string{"2.1.331 (Claude Code)", "2.2.0 (Claude Code)", "", "unknown"} {
		err := a.ValidateVersion(bad)
		require.Error(t, err)
		var be *mcpauth.BrokerError
		require.ErrorAs(t, err, &be)
		assert.Equal(t, mcpauth.ErrUnsupportedClient, be.ErrorCode)
	}

	argv, err := a.LoginCommandArgv("auth-probe")
	require.NoError(t, err)
	assert.Equal(t, []string{"claude", "mcp", "login", "auth-probe", "--no-browser"}, argv)

	_, err = a.LoginCommandArgv("other-server")
	require.Error(t, err)
	var be *mcpauth.BrokerError
	require.ErrorAs(t, err, &be)
	assert.Equal(t, mcpauth.ErrConfigurationMismatch, be.ErrorCode)

	getArgv, err := a.HealthCheckCommandArgv("auth-probe")
	require.NoError(t, err)
	assert.Equal(t, []string{"claude", "mcp", "get", "auth-probe"}, getArgv)
}

func TestClaudeMCPAuthAdapter_ExtractAuthURLAndLoginExit(t *testing.T) {
	a := NewClaudeMCPAuthAdapter()

	raw := "\x1b[1mOpen this URL in your browser:\x1b[0m\r\n" +
		"https://auth.example.test/auth/authorize?response_type=code&client_id=scion-mcp-auth-test&redirect_uri=http%3A%2F%2Flocalhost%3A18541%2Fcallback&scope=probe%3Aread&state=xyz\r\n" +
		"Waiting for authorization… (^C to cancel)\r\n"
	parsed, ok := a.ExtractAuthorizationURL(raw)
	require.True(t, ok)
	assert.Equal(t, "auth.example.test", parsed.AuthHost)
	assert.Equal(t, "probe:read", parsed.RequestedScope)
	assert.Equal(t, 18541, parsed.CallbackPort)
	assert.Contains(t, parsed.URL, "response_type=code")

	// Non-OAuth URLs are ignored.
	_, ok = a.ExtractAuthorizationURL("See docs at https://docs.example.test/help")
	assert.False(t, ok)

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
}
