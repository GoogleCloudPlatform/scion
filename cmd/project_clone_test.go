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

package cmd

import (
	"bytes"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/GoogleCloudPlatform/scion/pkg/util/privatefs"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestProjectCloneCmd_Flags(t *testing.T) {
	assert.NotNil(t, projectCloneCmd.Flags().Lookup("git-token-file"), "project clone must expose --git-token-file")
	assert.Nil(t, projectCloneCmd.Flags().Lookup("github-token"), "token must never be accepted via command-line argument flag")
	assert.Nil(t, projectCloneCmd.Flags().Lookup("git-token"), "token must never be accepted via command-line argument flag")
}

func TestResolveCloneGitToken(t *testing.T) {
	t.Run("empty flag returns empty token", func(t *testing.T) {
		var stderr bytes.Buffer
		tok, err := resolveCloneGitToken("", "", strings.NewReader(""), &stderr)
		require.NoError(t, err)
		assert.Empty(t, tok)
		assert.Empty(t, stderr.String())
	})

	t.Run("requires git-remote", func(t *testing.T) {
		var stderr bytes.Buffer
		_, err := resolveCloneGitToken("-", "", strings.NewReader("ghp_tok"), &stderr)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "--git-remote")
		assert.NotContains(t, err.Error(), "ghp_tok")
	})

	t.Run("reads and trims from stdin", func(t *testing.T) {
		var stderr bytes.Buffer
		tok, err := resolveCloneGitToken("-", "https://github.com/org/repo.git", strings.NewReader("  ghp_stdin_token_123 \n"), &stderr)
		require.NoError(t, err)
		assert.Equal(t, "ghp_stdin_token_123", tok)
		assert.Empty(t, stderr.String())
	})

	t.Run("reads and trims from private file without warning", func(t *testing.T) {
		dir := t.TempDir()
		tree, err := privatefs.OpenTree(dir, privatefs.TreeOptions{CreateAnchor: true})
		require.NoError(t, err)
		require.NoError(t, tree.WriteFile("token.txt", []byte("  ghp_file_token_456\n"), privatefs.Private))

		var stderr bytes.Buffer
		tok, err := resolveCloneGitToken(filepath.Join(dir, "token.txt"), "https://github.com/org/repo.git", strings.NewReader(""), &stderr)
		require.NoError(t, err)
		assert.Equal(t, "ghp_file_token_456", tok)
		assert.Empty(t, stderr.String())
	})

	t.Run("warns on non-private file on unix", func(t *testing.T) {
		if runtime.GOOS == "windows" {
			t.Skip("unix mode bits")
		}
		path := filepath.Join(t.TempDir(), "loose-token.txt")
		require.NoError(t, os.WriteFile(path, []byte("ghp_loose_789\n"), 0o644)) //nolint:gosec // intentionally loose permissions for test

		var stderr bytes.Buffer
		tok, err := resolveCloneGitToken(path, "https://github.com/org/repo.git", strings.NewReader(""), &stderr)
		require.NoError(t, err)
		assert.Equal(t, "ghp_loose_789", tok)
		assert.Contains(t, stderr.String(), "Warning:")
		assert.NotContains(t, stderr.String(), "ghp_loose_789")
	})

	t.Run("rejects blank stdin", func(t *testing.T) {
		var stderr bytes.Buffer
		_, err := resolveCloneGitToken("-", "https://github.com/org/repo.git", strings.NewReader("   \n\t "), &stderr)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "empty")
	})

	t.Run("rejects overlong token without echoing it", func(t *testing.T) {
		overlong := strings.Repeat("x", maxCloneGitTokenLen+1)
		var stderr bytes.Buffer
		_, err := resolveCloneGitToken("-", "https://github.com/org/repo.git", strings.NewReader(overlong), &stderr)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "maximum length")
		assert.NotContains(t, err.Error(), overlong)
	})

	t.Run("rejects oversized input without echoing it", func(t *testing.T) {
		huge := strings.Repeat("y", maxCloneGitTokenInput+10)
		var stderr bytes.Buffer
		_, err := resolveCloneGitToken("-", "https://github.com/org/repo.git", strings.NewReader(huge), &stderr)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "larger than")
		assert.NotContains(t, err.Error(), huge)
	})

	t.Run("missing file returns error", func(t *testing.T) {
		var stderr bytes.Buffer
		_, err := resolveCloneGitToken(filepath.Join(t.TempDir(), "does-not-exist"), "https://github.com/org/repo.git", strings.NewReader(""), &stderr)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "failed to read git token file")
	})
}
