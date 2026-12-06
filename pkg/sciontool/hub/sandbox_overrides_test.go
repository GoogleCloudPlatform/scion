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

package hub

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/GoogleCloudPlatform/scion/pkg/transportauth"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestTokenPrecedence_DefaultsUnchanged(t *testing.T) {
	tests := []struct {
		name          string
		precedenceEnv string
		fileToken     string
		envToken      string
		wantToken     string
		wantNilClient bool
	}{
		{
			name:          "unset: file wins over env",
			precedenceEnv: "",
			fileToken:     "file-token",
			envToken:      "env-token",
			wantToken:     "file-token",
		},
		{
			name:          "unset: file used when env empty",
			precedenceEnv: "",
			fileToken:     "file-token",
			envToken:      "",
			wantToken:     "file-token",
		},
		{
			name:          "unset: env used when file absent",
			precedenceEnv: "",
			fileToken:     "",
			envToken:      "env-token",
			wantToken:     "env-token",
		},
		{
			name:          "unset: nil client when both absent",
			precedenceEnv: "",
			fileToken:     "",
			envToken:      "",
			wantNilClient: true,
		},
		{
			name:          "explicit file: file wins over env",
			precedenceEnv: TokenPrecedenceFile,
			fileToken:     "file-token",
			envToken:      "env-token",
			wantToken:     "file-token",
		},
		{
			name:          "unrecognized value keeps default file-first precedence",
			precedenceEnv: "bogus",
			fileToken:     "file-token",
			envToken:      "env-token",
			wantToken:     "file-token",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			scrubHubEnv(t)
			t.Cleanup(SetTokenHome(t.TempDir()))

			t.Setenv(EnvHubEndpoint, "http://127.0.0.1:8080")
			t.Setenv(EnvAgentID, "agent-sandbox-test")
			t.Setenv(EnvTokenPrecedence, tc.precedenceEnv)
			t.Setenv(EnvHubToken, tc.envToken)

			if tc.fileToken != "" {
				require.NoError(t, WriteTokenFile(tc.fileToken, 0, 0))
			}

			c := NewClient()
			if tc.wantNilClient {
				assert.Nil(t, c)
				return
			}
			require.NotNil(t, c)
			assert.Equal(t, tc.wantToken, c.token)
		})
	}
}

func TestTokenPrecedence_Override(t *testing.T) {
	tests := []struct {
		name          string
		precedenceEnv string
		fileToken     string
		envToken      string
		wantToken     string
		wantNilClient bool
	}{
		{
			name:          "env: SCION_AUTH_TOKEN wins over token file",
			precedenceEnv: TokenPrecedenceEnv,
			fileToken:     "file-token",
			envToken:      "env-token",
			wantToken:     "env-token",
		},
		{
			name:          "env: case-insensitive and trimmed",
			precedenceEnv: "  ENV  ",
			fileToken:     "file-token",
			envToken:      "env-token",
			wantToken:     "env-token",
		},
		{
			name:          "env: falls back to token file when SCION_AUTH_TOKEN empty",
			precedenceEnv: TokenPrecedenceEnv,
			fileToken:     "file-token",
			envToken:      "",
			wantToken:     "file-token",
		},
		{
			name:          "env-only: SCION_AUTH_TOKEN wins over token file",
			precedenceEnv: TokenPrecedenceEnvOnly,
			fileToken:     "file-token",
			envToken:      "env-token",
			wantToken:     "env-token",
		},
		{
			name:          "env-only: ignores token file when SCION_AUTH_TOKEN empty",
			precedenceEnv: TokenPrecedenceEnvOnly,
			fileToken:     "file-token",
			envToken:      "",
			wantNilClient: true,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			scrubHubEnv(t)
			t.Cleanup(SetTokenHome(t.TempDir()))

			t.Setenv(EnvHubEndpoint, "http://127.0.0.1:8080")
			t.Setenv(EnvAgentID, "agent-sandbox-test")
			t.Setenv(EnvTokenPrecedence, tc.precedenceEnv)
			t.Setenv(EnvHubToken, tc.envToken)

			if tc.fileToken != "" {
				require.NoError(t, WriteTokenFile(tc.fileToken, 0, 0))
			}

			c := NewClient()
			if tc.wantNilClient {
				assert.Nil(t, c)
				return
			}
			require.NotNil(t, c)
			assert.Equal(t, tc.wantToken, c.token)
		})
	}
}

func TestTokenHome_OverrideAndFallback(t *testing.T) {
	scrubHubEnv(t)

	defaultHome := defaultTokenHome()
	defaultTokenPath := filepath.Join(defaultHome, ".scion", TokenFile)

	// Record the state of the default token path (if any) before exercising
	// the override, so we can prove WriteTokenFile never touches it.
	defaultBeforeInfo, defaultBeforeErr := os.Stat(defaultTokenPath)

	t.Run("unset falls back to default token home", func(t *testing.T) {
		t.Setenv(EnvTokenHome, "")
		assert.Equal(t, defaultTokenPath, TokenFilePath())
		assert.Equal(t, filepath.Join(defaultHome, ".scion", transportauth.TransportTokenFileName), TransportTokenFilePath())
		assert.False(t, TokenHomeIsolated())
	})

	t.Run("whitespace-only falls back to default token home", func(t *testing.T) {
		t.Setenv(EnvTokenHome, "   ")
		assert.Equal(t, defaultTokenPath, TokenFilePath())
		assert.False(t, TokenHomeIsolated())
	})

	t.Run("override redirects paths and writes without touching default location", func(t *testing.T) {
		sandboxDir := t.TempDir()
		t.Setenv(EnvTokenHome, sandboxDir)

		wantTokenPath := filepath.Join(sandboxDir, ".scion", TokenFile)
		require.Equal(t, wantTokenPath, TokenFilePath())
		require.Equal(t, filepath.Join(sandboxDir, ".scion", transportauth.TransportTokenFileName), TransportTokenFilePath())
		require.Equal(t, wantTokenPath, HandoffTokenFilePath())
		require.True(t, TokenHomeIsolated())

		require.NoError(t, WriteTokenFile("sandbox-token-value", 0, 0))
		assert.Equal(t, "sandbox-token-value", ReadTokenFile())

		// Verify the token was written at the sandbox path.
		raw, err := os.ReadFile(wantTokenPath)
		require.NoError(t, err)
		assert.Equal(t, "sandbox-token-value", string(raw))

		// Verify the default location was not created or modified.
		defaultAfterInfo, defaultAfterErr := os.Stat(defaultTokenPath)
		if defaultBeforeErr != nil {
			assert.Error(t, defaultAfterErr, "default token file must not be created under SCION_TOKEN_HOME override")
		} else {
			require.NoError(t, defaultAfterErr)
			assert.Equal(t, defaultBeforeInfo.ModTime(), defaultAfterInfo.ModTime(), "default token file must not be modified under SCION_TOKEN_HOME override")
			assert.Equal(t, defaultBeforeInfo.Size(), defaultAfterInfo.Size(), "default token file size must not change under SCION_TOKEN_HOME override")
		}

		// Verify NewClient picks up the sandboxed token file.
		t.Setenv(EnvHubEndpoint, "http://127.0.0.1:8080")
		t.Setenv(EnvAgentID, "agent-sandbox-test")
		c := NewClient()
		require.NotNil(t, c)
		assert.Equal(t, "sandbox-token-value", c.token)
	})

	t.Run("override allows removal helpers without SetTokenHome", func(t *testing.T) {
		sandboxDir := t.TempDir()
		t.Setenv(EnvTokenHome, sandboxDir)

		require.Equal(t, filepath.Join(sandboxDir, ".scion", TokenFile), TokenFilePath())
		require.Equal(t, filepath.Join(sandboxDir, ".scion", transportauth.TransportTokenFileName), TransportTokenFilePath())
		require.True(t, TokenHomeIsolated())

		require.NoError(t, WriteTokenFile("sandbox-token-value", 0, 0))
		require.NoError(t, RemoveTokenFile())
		_, err := os.Stat(TokenFilePath())
		assert.ErrorIs(t, err, os.ErrNotExist)

		require.NoError(t, WriteTransportTokenFile("sandbox-transport-token", 0, 0))
		removed, err := RemoveTransportTokenFile()
		require.NoError(t, err)
		assert.True(t, removed)
		_, err = os.Stat(TransportTokenFilePath())
		assert.ErrorIs(t, err, os.ErrNotExist)
	})

	t.Run("override pointing at default home is still guarded under go test", func(t *testing.T) {
		t.Setenv(EnvTokenHome, defaultHome)
		require.False(t, TokenHomeIsolated())
		assert.Panics(t, func() {
			_ = WriteTokenFile("must-not-write", 0, 0)
		})
		assert.Panics(t, func() {
			_ = RemoveTokenFile()
		})
		assert.Panics(t, func() {
			_, _ = RemoveTransportTokenFile()
		})
	})

	t.Run("relative alias of default home is still guarded under go test", func(t *testing.T) {
		cwd, err := os.Getwd()
		require.NoError(t, err)
		rel, err := filepath.Rel(cwd, defaultHome)
		require.NoError(t, err)
		require.False(t, filepath.IsAbs(rel), "expected relative path to default home, got %q", rel)

		t.Setenv(EnvTokenHome, rel)
		require.False(t, TokenHomeIsolated())
		assert.Panics(t, func() {
			_ = WriteTokenFile("must-not-write", 0, 0)
		})
	})
}

func TestHubClientUnconfiguredReason_EnvOnlyPrecedence(t *testing.T) {
	scrubHubEnv(t)
	t.Cleanup(SetTokenHome(t.TempDir()))

	t.Setenv(EnvAgentID, "agent-sandbox-test")
	t.Setenv(EnvTokenPrecedence, TokenPrecedenceEnvOnly)
	require.NoError(t, WriteTokenFile("file-token", 0, 0))

	// With env-only precedence, a present token file does not satisfy NewClient
	// when SCION_AUTH_TOKEN is unset.
	t.Setenv(EnvHubToken, "")
	reason := HubClientUnconfiguredReason()
	assert.Contains(t, reason, EnvHubToken)
	assert.Contains(t, reason, TokenPrecedenceEnvOnly)
	assert.NotContains(t, reason, "file-token")

	// When SCION_AUTH_TOKEN is set, nothing required is missing.
	t.Setenv(EnvHubToken, "env-token")
	assert.Empty(t, HubClientUnconfiguredReason())
}
