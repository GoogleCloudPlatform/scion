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

package runtimebroker

import (
	"bytes"
	"encoding/json"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"golang.org/x/crypto/ssh"

	"github.com/GoogleCloudPlatform/scion/pkg/api"
	"github.com/GoogleCloudPlatform/scion/pkg/testutil/fakesshd"
)

func TestStaticCapabilities_AdvertisesGitSSHKey(t *testing.T) {
	caps := StaticCapabilities(nil, "")
	require.True(t, caps.GitSSHKey, "StaticCapabilities.GitSSHKey must be true")
	names := StaticCapabilityNames(nil)
	assert.True(t, slices.Contains(names, "gitSshKey"), "StaticCapabilityNames must include gitSshKey, got %v", names)
}

func TestBrokerSharedWorkspaceClone_GitSSH(t *testing.T) {
	if _, err := exec.LookPath("ssh"); err != nil {
		t.Skipf("ssh binary not available: %v", err)
	}

	bare := fakesshd.InitBareRepoWithCommit(t, map[string]string{"README.md": "broker-host-ssh\n"})
	projectKey := fakesshd.GenerateEd25519Key(t)
	hostDecoyKey := fakesshd.GenerateEd25519Key(t)
	sshd := fakesshd.New(t, fakesshd.Config{
		AuthorizedKeys: []ssh.PublicKey{projectKey.PublicKey},
		Repos:          map[string]string{"org/repo.git": bare},
	})
	remoteURL := sshd.RepoURL("org/repo.git")
	knownHosts := sshd.KnownHostsLine() + "\n"
	keyPEM := string(projectKey.PrivateKeyPEM)
	// A distinctive substring from the middle of the PEM body (not headers) to
	// assert the private key never leaks into logs or error responses.
	pemLines := strings.Split(strings.TrimSpace(keyPEM), "\n")
	require.Greater(t, len(pemLines), 2)
	keyBodyFragment := pemLines[1]
	require.NotEmpty(t, keyBodyFragment)

	// Plant a decoy host ~/.ssh/id_ed25519 and fake SSH_AUTH_SOCK to prove
	// the broker never falls back to host SSH identity.
	plantHostSSHDecoys := func(t *testing.T) {
		t.Helper()
		homeDir := t.TempDir()
		sshDir := filepath.Join(homeDir, ".ssh")
		require.NoError(t, os.MkdirAll(sshDir, 0o700))
		require.NoError(t, os.WriteFile(filepath.Join(sshDir, "id_ed25519"), hostDecoyKey.PrivateKeyPEM, 0o600))
		t.Setenv("HOME", homeDir)
		t.Setenv("SSH_AUTH_SOCK", filepath.Join(homeDir, "nonexistent-agent.sock"))
	}

	sendCreate := func(t *testing.T, f *sharedRootFixture, cloneURL string, gitSSH *api.ProvisionGitSSH) *httptest.ResponseRecorder {
		t.Helper()
		payload := map[string]any{
			"name":        "a1",
			"id":          "agent-uuid-a1",
			"slug":        "a1",
			"projectId":   sharedRootProjectID,
			"projectSlug": "web",
			"config": map[string]any{
				"template":        "claude",
				"sharedWorkspace": true,
				"gitClone":        map[string]any{"url": cloneURL, "branch": "main"},
			},
		}
		if gitSSH != nil {
			payload["git_ssh"] = gitSSH
		}
		raw, err := json.Marshal(payload)
		require.NoError(t, err)
		req := httptest.NewRequest(http.MethodPost, "/api/v1/agents", bytes.NewReader(raw))
		req.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()
		f.srv.Handler().ServeHTTP(w, req)
		return w
	}

	assertNoLeftoverSSHTempDirs := func(t *testing.T, runtimeDir string) {
		t.Helper()
		entries, err := os.ReadDir(runtimeDir)
		require.NoError(t, err)
		for _, e := range entries {
			assert.False(t, strings.HasPrefix(e.Name(), "scion-ssh-"), "leftover temp dir %s", e.Name())
		}
	}

	t.Run("bound_remote_succeeds_and_offers_only_project_key", func(t *testing.T) {
		runtimeDir := t.TempDir()
		t.Setenv("XDG_RUNTIME_DIR", runtimeDir)
		f := newSharedRootFixture(t, true)
		plantHostSSHDecoys(t)

		var logBuf bytes.Buffer
		f.srv.agentLifecycleLog = slog.New(slog.NewTextHandler(&logBuf, &slog.HandlerOptions{Level: slog.LevelDebug}))

		sshd.ResetOfferedKeys()
		w := sendCreate(t, f, remoteURL, &api.ProvisionGitSSH{
			Key:        keyPEM,
			KnownHosts: knownHosts,
			Remote:     remoteURL,
			Version:    2,
		})
		require.Less(t, w.Code, 300, "create failed: status=%d body=%s", w.Code, w.Body.String())

		// Workspace was cloned on the shared root.
		wsReadme := filepath.Join(f.root, "workspace", "README.md")
		data, err := os.ReadFile(wsReadme)
		require.NoError(t, err)
		assert.Equal(t, "broker-host-ssh\n", string(data))

		// Only the project key was offered (never the planted host decoy key).
		assert.Equal(t, []string{projectKey.Fingerprint}, sshd.OfferedFingerprints())

		// Temp dir cleaned up; no key bytes in logs or HTTP response.
		assertNoLeftoverSSHTempDirs(t, runtimeDir)
		assert.NotContains(t, logBuf.String(), keyBodyFragment, "private key leaked into broker logs")
		assert.NotContains(t, w.Body.String(), keyBodyFragment, "private key leaked into HTTP response")

		// GitSSH is preserved on StartOptions for downstream runtime/staging (slice C).
		require.NotNil(t, f.mgr.lastOpts.GitSSH, "StartOptions.GitSSH must be populated for downstream runtime/staging")
		assert.Equal(t, 2, f.mgr.lastOpts.GitSSH.Version)
		assert.Equal(t, knownHosts, f.mgr.lastOpts.GitSSH.KnownHosts)
		assert.Equal(t, remoteURL, f.mgr.lastOpts.GitSSH.Remote)
	})

	t.Run("unbound_remote_offers_nothing_and_no_key_in_logs", func(t *testing.T) {
		runtimeDir := t.TempDir()
		t.Setenv("XDG_RUNTIME_DIR", runtimeDir)
		f := newSharedRootFixture(t, true)
		plantHostSSHDecoys(t)

		var logBuf bytes.Buffer
		f.srv.agentLifecycleLog = slog.New(slog.NewTextHandler(&logBuf, &slog.HandlerOptions{Level: slog.LevelDebug}))

		sshd.ResetOfferedKeys()
		w := sendCreate(t, f, remoteURL, &api.ProvisionGitSSH{
			Key:        keyPEM,
			KnownHosts: knownHosts,
			Remote:     "ssh://git@other.example/org/repo.git",
			Version:    2,
		})
		require.GreaterOrEqual(t, w.Code, 400, "unbound SSH clone must fail closed")
		assert.Empty(t, sshd.OfferedKeys(), "unbound remote must offer no SSH key")
		assertNoLeftoverSSHTempDirs(t, runtimeDir)
		assert.NotContains(t, logBuf.String(), keyBodyFragment, "private key leaked into broker logs")
		assert.NotContains(t, w.Body.String(), keyBodyFragment, "private key leaked into HTTP response")
	})

	t.Run("empty_remote_with_key_fails_closed_with_nothing_offered", func(t *testing.T) {
		runtimeDir := t.TempDir()
		t.Setenv("XDG_RUNTIME_DIR", runtimeDir)
		f := newSharedRootFixture(t, true)
		plantHostSSHDecoys(t)

		var logBuf bytes.Buffer
		f.srv.agentLifecycleLog = slog.New(slog.NewTextHandler(&logBuf, &slog.HandlerOptions{Level: slog.LevelDebug}))

		sshd.ResetOfferedKeys()
		w := sendCreate(t, f, remoteURL, &api.ProvisionGitSSH{
			Key:        keyPEM,
			KnownHosts: knownHosts,
			Remote:     "",
			Version:    2,
		})
		require.GreaterOrEqual(t, w.Code, 400, "empty Remote with key present must fail closed")
		assert.Empty(t, sshd.OfferedKeys(), "empty Remote must offer no SSH key")
		assertNoLeftoverSSHTempDirs(t, runtimeDir)
		assert.NotContains(t, logBuf.String(), keyBodyFragment, "private key leaked into broker logs")
		assert.NotContains(t, w.Body.String(), keyBodyFragment, "private key leaked into HTTP response")
	})

	t.Run("no_git_ssh_keeps_anonymous_behaviour_with_no_host_fallback", func(t *testing.T) {
		runtimeDir := t.TempDir()
		t.Setenv("XDG_RUNTIME_DIR", runtimeDir)
		f := newSharedRootFixture(t, true)
		plantHostSSHDecoys(t)

		sshd.ResetOfferedKeys()
		w := sendCreate(t, f, remoteURL, nil)
		require.GreaterOrEqual(t, w.Code, 400, "anonymous SSH clone against auth-only server must fail")
		assert.Empty(t, sshd.OfferedKeys(), "without GitSSH, broker must not fall back to host SSH keys")
		assertNoLeftoverSSHTempDirs(t, runtimeDir)
	})
}

func TestGitSSH_RelayedOnStartAndRestart(t *testing.T) {
	const fakeKey = "-----BEGIN OPENSSH PRIVATE KEY-----\nRELAY-SECRET-KEY-BODY\n-----END OPENSSH PRIVATE KEY-----\n"
	const fakeKH = "github.com ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAITest\n"
	gitSSHJSON, err := json.Marshal(&api.ProvisionGitSSH{
		Key:        fakeKey,
		KnownHosts: fakeKH,
		Version:    4,
	})
	require.NoError(t, err)

	t.Run("start", func(t *testing.T) {
		t.Setenv("HOME", t.TempDir())
		srv := newTestServer(t)
		mgr := srv.manager.(*mockManager)
		serveTokenRemote(t, srv, "/api/v1/agents/relay-ssh-agent/start",
			`{"git_ssh": `+string(gitSSHJSON)+`}`, http.StatusAccepted)
		require.NotNil(t, mgr.lastStartOpts.GitSSH)
		assert.Equal(t, fakeKey, mgr.lastStartOpts.GitSSH.Key)
		assert.Equal(t, fakeKH, mgr.lastStartOpts.GitSSH.KnownHosts)
		assert.Equal(t, 4, mgr.lastStartOpts.GitSSH.Version)
	})

	t.Run("restart", func(t *testing.T) {
		t.Setenv("HOME", t.TempDir())
		srv := newTestServer(t)
		mgr := srv.manager.(*mockManager)
		projectDir := filepath.Join(t.TempDir(), ".scion")
		require.NoError(t, os.MkdirAll(projectDir, 0o755))
		serveTokenRemote(t, srv, "/api/v1/agents/gone-ssh-agent/restart", `{
			"resolvedEnv": {"SCION_AGENT_ID": "agent-uuid-relay"},
			"projectPath": "`+projectDir+`",
			"harnessConfig": "claude",
			"git_ssh": `+string(gitSSHJSON)+`
		}`, http.StatusAccepted)
		require.Equal(t, 1, mgr.startCalls)
		require.NotNil(t, mgr.lastStartOpts.GitSSH)
		assert.Equal(t, fakeKey, mgr.lastStartOpts.GitSSH.Key)
		assert.Equal(t, fakeKH, mgr.lastStartOpts.GitSSH.KnownHosts)
		assert.Equal(t, 4, mgr.lastStartOpts.GitSSH.Version)
	})
}
