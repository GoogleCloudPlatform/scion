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

package provision

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"golang.org/x/crypto/ssh"

	"github.com/GoogleCloudPlatform/scion/pkg/api"
	"github.com/GoogleCloudPlatform/scion/pkg/testutil/fakesshd"
	"github.com/GoogleCloudPlatform/scion/pkg/util"
)

func TestRunGitClone_SSHIdentityBindingAndTransportSeparation(t *testing.T) {
	if _, err := exec.LookPath("ssh"); err != nil {
		t.Skipf("ssh binary not available: %v", err)
	}
	runtimeDir := t.TempDir()
	t.Setenv("XDG_RUNTIME_DIR", runtimeDir)

	bare := fakesshd.InitBareRepoWithCommit(t, map[string]string{"README.md": "shared-backend-ssh\n"})
	projectKey := fakesshd.GenerateEd25519Key(t)
	srv := fakesshd.New(t, fakesshd.Config{
		AuthorizedKeys: []ssh.PublicKey{projectKey.PublicKey},
		Repos:          map[string]string{"org/repo.git": bare},
	})
	remoteURL := srv.RepoURL("org/repo.git")
	ident := &util.SSHIdentity{
		PrivateKey: projectKey.PrivateKeyPEM,
		KnownHosts: []byte(srv.KnownHostsLine() + "\n"),
	}

	t.Run("bound_remote_succeeds_and_offers_only_project_key", func(t *testing.T) {
		srv.ResetOfferedKeys()
		ws := filepath.Join(t.TempDir(), "ws")
		err := runGitClone(context.Background(), ProvisionInput{
			Resolved:         ResolvedWorkspace{HostPath: ws},
			GitClone:         &api.GitCloneConfig{URL: remoteURL, Branch: "main"},
			HostGitHardened:  true,
			CloneToken:       "ghp_must_never_be_offered_on_ssh",
			CloneTokenRemote: remoteURL,
			CloneSSHIdentity: ident,
			CloneSSHRemote:   remoteURL,
		})
		require.NoError(t, err)
		data, err := os.ReadFile(filepath.Join(ws, "README.md"))
		require.NoError(t, err)
		assert.Equal(t, "shared-backend-ssh\n", string(data))
		assert.Equal(t, []string{projectKey.Fingerprint}, srv.OfferedFingerprints())

		entries, err := os.ReadDir(runtimeDir)
		require.NoError(t, err)
		for _, e := range entries {
			assert.False(t, strings.HasPrefix(e.Name(), "scion-ssh-"), "leftover temp dir %s", e.Name())
		}
	})

	t.Run("mismatched_remote_fails_closed_with_nothing_offered", func(t *testing.T) {
		srv.ResetOfferedKeys()
		ws := filepath.Join(t.TempDir(), "ws")
		err := runGitClone(context.Background(), ProvisionInput{
			Resolved:         ResolvedWorkspace{HostPath: ws},
			GitClone:         &api.GitCloneConfig{URL: remoteURL, Branch: "main"},
			HostGitHardened:  true,
			CloneSSHIdentity: ident,
			CloneSSHRemote:   "ssh://git@other.example/org/repo.git",
		})
		require.Error(t, err)
		assert.Empty(t, srv.OfferedKeys())
	})

	t.Run("empty_CloneSSHRemote_fails_closed_with_nothing_offered", func(t *testing.T) {
		srv.ResetOfferedKeys()
		ws := filepath.Join(t.TempDir(), "ws")
		err := runGitClone(context.Background(), ProvisionInput{
			Resolved:         ResolvedWorkspace{HostPath: ws},
			GitClone:         &api.GitCloneConfig{URL: remoteURL, Branch: "main"},
			HostGitHardened:  true,
			CloneSSHIdentity: ident,
			CloneSSHRemote:   "",
		})
		require.Error(t, err)
		assert.Empty(t, srv.OfferedKeys())
	})
}
