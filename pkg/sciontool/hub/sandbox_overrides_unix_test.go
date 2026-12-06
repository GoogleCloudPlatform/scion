//go:build unix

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

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestTokenHome_UnixRemovalAndHandoffHelpersUnderOverride(t *testing.T) {
	scrubHubEnv(t)

	defaultHome := defaultTokenHome()

	t.Run("allowed when SCION_TOKEN_HOME isolates token home", func(t *testing.T) {
		sandboxDir := t.TempDir()
		t.Setenv(EnvTokenHome, sandboxDir)

		require.Equal(t, filepath.Join(sandboxDir, ".scion", TokenFile), TokenFilePath())
		require.True(t, TokenHomeIsolated())

		// RemoveUnreadableRegularTokenFile
		require.NoError(t, WriteTokenFile("unreadable-token", 0, 0))
		require.NoError(t, RemoveUnreadableRegularTokenFile())
		_, err := os.Stat(TokenFilePath())
		assert.ErrorIs(t, err, os.ErrNotExist)

		// TakeHandoffToken + RemoveStaleHandoffTmpFile + VerifyHandoffTokenAbsent
		require.NoError(t, WriteTokenFile("handoff-token", 0, 0))
		require.NoError(t, os.WriteFile(HandoffTokenTmpFilePath(), []byte("tmp"), 0600))
		tok, err := TakeHandoffToken()
		require.NoError(t, err)
		assert.Equal(t, "handoff-token", tok)
		require.NoError(t, RemoveStaleHandoffTmpFile())
		require.NoError(t, VerifyHandoffTokenAbsent())

		// TakeHandoffTransportToken + RemoveStaleHandoffTransportTmpFile + VerifyHandoffTransportTokenAbsent
		require.NoError(t, WriteTransportTokenFile("handoff-transport", 0, 0))
		require.NoError(t, os.WriteFile(HandoffTransportTokenTmpFilePath(), []byte("tmp"), 0600))
		ttok, err := TakeHandoffTransportToken()
		require.NoError(t, err)
		assert.Equal(t, "handoff-transport", ttok)
		require.NoError(t, RemoveStaleHandoffTransportTmpFile())
		require.NoError(t, VerifyHandoffTransportTokenAbsent())
	})

	t.Run("guarded when SCION_TOKEN_HOME points at default home", func(t *testing.T) {
		t.Setenv(EnvTokenHome, defaultHome)
		require.False(t, TokenHomeIsolated())

		assert.Panics(t, func() { _ = RemoveUnreadableRegularTokenFile() })
		assert.Panics(t, func() { _, _ = TakeHandoffToken() })
		assert.Panics(t, func() { _ = RemoveStaleHandoffTmpFile() })
		assert.Panics(t, func() { _ = VerifyHandoffTokenAbsent() })
		assert.Panics(t, func() { _, _ = TakeHandoffTransportToken() })
		assert.Panics(t, func() { _ = RemoveStaleHandoffTransportTmpFile() })
		assert.Panics(t, func() { _ = VerifyHandoffTransportTokenAbsent() })
	})
}
