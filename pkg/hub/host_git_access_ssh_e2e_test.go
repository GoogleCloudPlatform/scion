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

//go:build !no_sqlite

package hub

import (
	"bytes"
	"context"
	"encoding/json"
	"log/slog"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"golang.org/x/crypto/ssh"

	"github.com/GoogleCloudPlatform/scion/pkg/api"
	"github.com/GoogleCloudPlatform/scion/pkg/experiments"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/internal/hubstorefakes"
	"github.com/GoogleCloudPlatform/scion/pkg/provision"
	"github.com/GoogleCloudPlatform/scion/pkg/secret"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/GoogleCloudPlatform/scion/pkg/testutil/fakesshd"
	"github.com/GoogleCloudPlatform/scion/pkg/util"
)

func sshE2EEnableExperiment(t *testing.T, srv *Server, st store.Store, on bool) secret.SecretBackend {
	t.Helper()
	backend := secret.NewLocalBackend(st, "ssh-e2e-hub", "ssh-e2e-secret")
	srv.SetSecretBackend(backend)
	setServerExperimentDefault(t, srv, experiments.ProjectSSHKey, on)
	require.Equal(t, on, srv.experimentEnabled(experiments.ProjectSSHKey))
	return backend
}

func sshE2ECreateProject(t *testing.T, st store.Store, slug, gitRemote, cloneURLLabel string) *store.Project {
	t.Helper()
	p := &store.Project{
		ID:        api.NewUUID(),
		Name:      slug,
		Slug:      slug,
		GitRemote: gitRemote,
		OwnerID:   DevUserID,
		CreatedBy: DevUserID,
		Labels:    map[string]string{store.LabelWorkspaceMode: store.WorkspaceModeShared},
	}
	if cloneURLLabel != "" {
		p.Labels[store.LabelCloneURL] = cloneURLLabel
	}
	require.NoError(t, st.CreateProject(context.Background(), p))
	return p
}

func sshE2EGenerateKeyViaAPI(t *testing.T, srv *Server, projectID string) (pubKey ssh.PublicKey, fingerprint string, version int) {
	t.Helper()
	rec := doRequest(t, srv, http.MethodPut, "/api/v1/projects/"+projectID+"/git/ssh-key", map[string]any{
		"generate":         true,
		"expected_version": 0,
	})
	require.Equal(t, http.StatusCreated, rec.Code, "PUT ssh-key: %s", rec.Body.String())
	var resp struct {
		PublicKey   string `json:"public_key"`
		Fingerprint string `json:"fingerprint"`
		Version     int    `json:"version"`
	}
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &resp))
	parsed, _, _, _, err := ssh.ParseAuthorizedKey([]byte(resp.PublicKey))
	require.NoError(t, err)
	return parsed, resp.Fingerprint, resp.Version
}

func sshE2EPinHostViaAPI(t *testing.T, srv *Server, projectID, knownHostsLine string, expectedVersion int) {
	t.Helper()
	rec := doRequest(t, srv, http.MethodPut, "/api/v1/projects/"+projectID+"/git/ssh-known-hosts", map[string]any{
		"known_hosts":      knownHostsLine,
		"source":           store.SSHKnownHostsSourcePinned,
		"expected_version": expectedVersion,
	})
	require.Equal(t, http.StatusOK, rec.Code, "PUT ssh-known-hosts: %s", rec.Body.String())
}

func sshE2EPull(t *testing.T, srv *Server, projectID string) (int, string) {
	t.Helper()
	rec := doRequest(t, srv, http.MethodPost, "/api/v1/projects/"+projectID+"/workspace/pull", nil)
	return rec.Code, rec.Body.String()
}

func sshE2EAssertNoTempDirs(t *testing.T, runtimeDir string) {
	t.Helper()
	entries, err := os.ReadDir(runtimeDir)
	require.NoError(t, err)
	for _, e := range entries {
		assert.False(t, strings.HasPrefix(e.Name(), "scion-ssh-"), "leftover SSH temp dir: %s", e.Name())
	}
}

func sshE2ELoadRawPrivateKey(t *testing.T, backend secret.SecretBackend, projectID string) string {
	t.Helper()
	sec, err := backend.Get(context.Background(), store.ProjectGitSSHKeySecretName, store.ScopeProject, projectID)
	require.NoError(t, err)
	var env projectSSHKeyEnvelope
	require.NoError(t, json.Unmarshal([]byte(sec.Value), &env))
	require.NotEmpty(t, env.Key)
	return env.Key
}

func sshE2EPushCommitToBare(t *testing.T, barePath, relFile, content, msg string) {
	t.Helper()
	work := t.TempDir()
	run := func(dir string, args ...string) {
		cmd := exec.Command("git", args...)
		cmd.Dir = dir
		cmd.Env = append(os.Environ(),
			"GIT_CONFIG_GLOBAL="+os.DevNull,
			"GIT_CONFIG_NOSYSTEM=1",
			"GIT_TERMINAL_PROMPT=0",
		)
		out, err := cmd.CombinedOutput()
		require.NoError(t, err, "git %v: %s", args, string(out))
	}
	run("", "clone", barePath, work)
	run(work, "config", "user.email", "test@scion.local")
	run(work, "config", "user.name", "Scion Test")
	require.NoError(t, os.WriteFile(filepath.Join(work, relFile), []byte(content), 0o644))
	run(work, "add", relFile)
	run(work, "commit", "-m", msg)
	run(work, "push", "origin", "main")
}

// sshE2ESpySecretBackend wraps a SecretBackend and counts reads of SCION_GIT_SSH_KEY.
type sshE2ESpySecretBackend struct {
	secret.SecretBackend
	sshKeyReads atomic.Int32
}

func (b *sshE2ESpySecretBackend) Get(ctx context.Context, key, scope, scopeID string) (*secret.SecretWithValue, error) {
	if key == store.ProjectGitSSHKeySecretName {
		b.sshKeyReads.Add(1)
	}
	return b.SecretBackend.Get(ctx, key, scope, scopeID)
}

func TestHostGitAccess_SSHCloneAndPullEndToEnd(t *testing.T) {
	if _, err := exec.LookPath("ssh"); err != nil {
		t.Skipf("ssh binary not available: %v", err)
	}
	identityTestHome(t)
	runtimeDir := t.TempDir()
	t.Setenv("XDG_RUNTIME_DIR", runtimeDir)

	var logBuf bytes.Buffer
	prevLogger := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&logBuf, &slog.HandlerOptions{Level: slog.LevelDebug})))
	t.Cleanup(func() { slog.SetDefault(prevLogger) })

	srv, st := testServer(t)
	require.False(t, srv.workspaceBackendShared())
	backend := sshE2EEnableExperiment(t, srv, st, true)

	bare := fakesshd.InitBareRepoWithCommit(t, map[string]string{"README.md": "initial-ssh-e2e\n"})
	p := sshE2ECreateProject(t, st, "ssh-e2e-proj", "ssh://git@127.0.0.1:22/org/repo.git", "")

	pubKey, fp, ver := sshE2EGenerateKeyViaAPI(t, srv, p.ID)
	rawKey := sshE2ELoadRawPrivateKey(t, backend, p.ID)
	keyBodyLine := strings.Split(strings.TrimSpace(rawKey), "\n")[1]

	sshSrv := fakesshd.New(t, fakesshd.Config{
		AuthorizedKeys: []ssh.PublicKey{pubKey},
		Repos:          map[string]string{"org/repo.git": bare},
	})
	p.GitRemote = sshSrv.RepoURL("org/repo.git")
	require.NoError(t, st.UpdateProject(context.Background(), p))
	sshE2EPinHostViaAPI(t, srv, p.ID, sshSrv.KnownHostsLine(), ver)

	// 1. Hub-side shared-workspace initial clone succeeds over SSH.
	require.NoError(t, srv.cloneSharedWorkspaceProject(context.Background(), p))

	wsPath, err := localProjectPath(p.Slug)
	require.NoError(t, err)
	readme, err := os.ReadFile(filepath.Join(wsPath, "README.md"))
	require.NoError(t, err)
	assert.Equal(t, "initial-ssh-e2e\n", string(readme))

	// Only the project key was offered.
	fps := sshSrv.OfferedFingerprints()
	require.NotEmpty(t, fps)
	for _, offered := range fps {
		assert.Equal(t, fp, offered, "only the project SSH key may be offered")
	}

	// .git/config has no private key bytes and no core.sshCommand.
	gitConfigBytes, err := os.ReadFile(filepath.Join(wsPath, ".git", "config"))
	require.NoError(t, err)
	assert.NotContains(t, string(gitConfigBytes), keyBodyLine)
	assert.NotContains(t, string(gitConfigBytes), "sshCommand")
	assert.NotContains(t, logBuf.String(), keyBodyLine)
	sshE2EAssertNoTempDirs(t, runtimeDir)

	// 2. Push a new commit to the bare repo and pull via the Hub HTTP API.
	sshE2EPushCommitToBare(t, bare, "SECOND.txt", "pulled-over-ssh\n", "second commit")
	sshSrv.ResetOfferedKeys()

	code, body := sshE2EPull(t, srv, p.ID)
	require.Equal(t, http.StatusOK, code, "pull response: %s", body)
	var pullResp struct {
		Status  string                `json:"status"`
		Updated bool                  `json:"updated"`
		Commits []util.PullCommitInfo `json:"commits"`
	}
	require.NoError(t, json.Unmarshal([]byte(body), &pullResp))
	assert.True(t, pullResp.Updated)
	require.Len(t, pullResp.Commits, 1)
	assert.Equal(t, "second commit", pullResp.Commits[0].Subject)

	second, err := os.ReadFile(filepath.Join(wsPath, "SECOND.txt"))
	require.NoError(t, err)
	assert.Equal(t, "pulled-over-ssh\n", string(second))

	pullFPs := sshSrv.OfferedFingerprints()
	require.NotEmpty(t, pullFPs)
	for _, offered := range pullFPs {
		assert.Equal(t, fp, offered, "pull must offer only the project SSH key")
	}
	assert.NotContains(t, body, keyBodyLine)
	assert.NotContains(t, logBuf.String(), keyBodyLine)
	sshE2EAssertNoTempDirs(t, runtimeDir)
}

func TestHostGitAccess_SSHRefusalCases_ExperimentOn(t *testing.T) {
	if _, err := exec.LookPath("ssh"); err != nil {
		t.Skipf("ssh binary not available: %v", err)
	}
	identityTestHome(t)
	runtimeDir := t.TempDir()
	t.Setenv("XDG_RUNTIME_DIR", runtimeDir)

	t.Run("no_key_row", func(t *testing.T) {
		srv, st := testServer(t)
		sshE2EEnableExperiment(t, srv, st, true)
		bare := fakesshd.InitBareRepoWithCommit(t, nil)
		sshSrv := fakesshd.New(t, fakesshd.Config{Repos: map[string]string{"org/repo.git": bare}})
		p := sshE2ECreateProject(t, st, "ssh-no-key", sshSrv.RepoURL("org/repo.git"), "")

		err := srv.cloneSharedWorkspaceProject(context.Background(), p)
		require.ErrorIs(t, err, errSSHCloneURLNoKey)
		assert.Equal(t, "an ssh repository URL needs a project ssh key", err.Error())
		assert.Empty(t, sshSrv.OfferedKeys())
		sshE2EAssertNoTempDirs(t, runtimeDir)
	})

	t.Run("no_key_row_with_https_token_reworded", func(t *testing.T) {
		srv, st := testServer(t)
		backend := sshE2EEnableExperiment(t, srv, st, true)
		bare := fakesshd.InitBareRepoWithCommit(t, nil)
		sshSrv := fakesshd.New(t, fakesshd.Config{Repos: map[string]string{"org/repo.git": bare}})
		p := sshE2ECreateProject(t, st, "ssh-no-key-with-token", sshSrv.RepoURL("org/repo.git"), "")
		_, _, err := backend.Set(context.Background(), &secret.SetSecretInput{
			Name: "GITHUB_TOKEN", Value: "tok-123", SecretType: store.SecretTypeEnvironment,
			Target: "GITHUB_TOKEN", Scope: store.ScopeProject, ScopeID: p.ID,
			CreatedBy: DevUserID, UpdatedBy: DevUserID,
		})
		require.NoError(t, err)

		err = srv.cloneSharedWorkspaceProject(context.Background(), p)
		require.ErrorIs(t, err, errSSHCloneURLProjectTokenHTTPSOnly)
		assert.Equal(t, "a project git token authenticates https only; add a project ssh key or use an https URL", err.Error())
		assert.Empty(t, sshSrv.OfferedKeys())
	})

	t.Run("non_bundled_host_unpinned", func(t *testing.T) {
		srv, st := testServer(t)
		sshE2EEnableExperiment(t, srv, st, true)
		bare := fakesshd.InitBareRepoWithCommit(t, nil)
		p := sshE2ECreateProject(t, st, "ssh-unpinned", "ssh://git@127.0.0.1:22/org/repo.git", "")
		pubKey, _, _ := sshE2EGenerateKeyViaAPI(t, srv, p.ID)
		sshSrv := fakesshd.New(t, fakesshd.Config{
			AuthorizedKeys: []ssh.PublicKey{pubKey},
			Repos:          map[string]string{"org/repo.git": bare},
		})
		p.GitRemote = sshSrv.RepoURL("org/repo.git")
		require.NoError(t, st.UpdateProject(context.Background(), p))

		err := srv.cloneSharedWorkspaceProject(context.Background(), p)
		require.ErrorIs(t, err, errSSHHostKeyUnpinned)
		assert.Equal(t, "no pinned host key for 127.0.0.1; pin one in project git settings", err.Error())
		assert.NotContains(t, err.Error(), "org/repo")
		assert.NotContains(t, err.Error(), "git@")
		assert.Empty(t, sshSrv.OfferedKeys())
		sshE2EAssertNoTempDirs(t, runtimeDir)
	})

	t.Run("bundled_host_allowed_without_pin", func(t *testing.T) {
		srv, st := testServer(t)
		sshE2EEnableExperiment(t, srv, st, true)
		p := sshE2ECreateProject(t, st, "ssh-bundled-github", "ssh://git@github.com/org/repo.git", "")
		sshE2EGenerateKeyViaAPI(t, srv, p.ID)

		assert.NoError(t, srv.refuseSSHCloneURL(context.Background(), p, "ssh://git@github.com/org/repo.git"))
		assert.NoError(t, srv.refuseSSHCloneURL(context.Background(), p, "git@github.com:org/repo.git"))
	})

	t.Run("isSSHCloneURL_and_CloneSSHKeyBound_agreement", func(t *testing.T) {
		srv, st := testServer(t)
		sshE2EEnableExperiment(t, srv, st, true)
		p := sshE2ECreateProject(t, st, "ssh-agreement", "ssh://git@github.com/org/repo.git", "")
		sshE2EGenerateKeyViaAPI(t, srv, p.ID)

		// Every URL that CloneSSHKeyBound accepts must also be SSH per isSSHCloneURL
		// (including ssh://, git+ssh://, ssh+git://, case-insensitive schemes, and scp).
		for _, u := range []string{
			"ssh://git@github.com/org/repo.git",
			"git+ssh://git@github.com/org/repo.git",
			"ssh+git://git@github.com/org/repo.git",
			"SSH://git@github.com/org/repo.git",
			"git@github.com:org/repo.git",
			"ssh://git@github.com:22/org/repo",
		} {
			assert.True(t, provision.CloneSSHKeyBound(p.GitRemote, u), u)
			assert.True(t, isSSHCloneURL(u), u)
		}

		// URLs that isSSHCloneURL considers SSH but CloneSSHKeyBound rejects must be refused.
		for _, u := range []string{
			"ssh://git@github.com/other/repo.git",
			"ssh://git@github.com:2222/org/repo.git",
			"git@other.example:org/repo.git",
			"git+ssh://git@github.com/other/repo.git",
		} {
			assert.True(t, isSSHCloneURL(u), "expected isSSHCloneURL(%q)==true", u)
			assert.False(t, provision.CloneSSHKeyBound(p.GitRemote, u), "expected CloneSSHKeyBound(%q)==false", u)
			err := srv.refuseSSHCloneURL(context.Background(), p, u)
			require.ErrorIs(t, err, errSSHCloneURLNoKey, "URL %q must be refused", u)
		}
	})

	t.Run("ipv6_port22_known_hosts_roundtrip", func(t *testing.T) {
		hostKey := fakesshd.GenerateEd25519Key(t)
		pubLine := strings.TrimSpace(string(ssh.MarshalAuthorizedKey(hostKey.PublicKey)))
		bareLine := "::1 " + pubLine

		// Bare IPv6 for port 22 is accepted and preserved.
		norm, err := validateAndNormalizeKnownHosts(bareLine)
		require.NoError(t, err)
		assert.Equal(t, bareLine, norm)

		// Bracketed [::1]:22 normalizes to the bare port-22 form OpenSSH expects.
		normFromBracket, err := validateAndNormalizeKnownHosts("[::1]:22 " + pubLine)
		require.NoError(t, err)
		assert.Equal(t, bareLine, normFromBracket)

		resolved, ok := resolveSSHKnownHosts(norm, "::1", 22)
		require.True(t, ok)
		assert.Equal(t, bareLine+"\n", string(resolved))

		// Verify real OpenSSH (ssh-keygen -F ::1) matches the stored bare line.
		if _, err := exec.LookPath("ssh-keygen"); err == nil {
			khFile := filepath.Join(t.TempDir(), "known_hosts")
			require.NoError(t, os.WriteFile(khFile, resolved, 0o600))
			cmd := exec.Command("ssh-keygen", "-F", "::1", "-f", khFile)
			out, cmdErr := cmd.CombinedOutput()
			require.NoError(t, cmdErr, "ssh-keygen -F ::1 must match bare IPv6 port-22 line: %s", string(out))
			assert.Contains(t, string(out), pubLine)
		}
	})
}

func TestHostGitAccess_SSHChangedHostKeyFailsBeforeKeyOffered(t *testing.T) {
	if _, err := exec.LookPath("ssh"); err != nil {
		t.Skipf("ssh binary not available: %v", err)
	}
	identityTestHome(t)
	runtimeDir := t.TempDir()
	t.Setenv("XDG_RUNTIME_DIR", runtimeDir)

	var logBuf bytes.Buffer
	prevLogger := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&logBuf, &slog.HandlerOptions{Level: slog.LevelDebug})))
	t.Cleanup(func() { slog.SetDefault(prevLogger) })

	srv, st := testServer(t)
	backend := sshE2EEnableExperiment(t, srv, st, true)
	bare := fakesshd.InitBareRepoWithCommit(t, map[string]string{"README.md": "v1\n"})
	p := sshE2ECreateProject(t, st, "ssh-changed-hostkey", "ssh://git@127.0.0.1:22/org/repo.git", "")
	pubKey, _, ver := sshE2EGenerateKeyViaAPI(t, srv, p.ID)
	rawKey := sshE2ELoadRawPrivateKey(t, backend, p.ID)
	keyBodyLine := strings.Split(strings.TrimSpace(rawKey), "\n")[1]

	sshSrv := fakesshd.New(t, fakesshd.Config{
		AuthorizedKeys: []ssh.PublicKey{pubKey},
		Repos:          map[string]string{"org/repo.git": bare},
	})
	p.GitRemote = sshSrv.RepoURL("org/repo.git")
	require.NoError(t, st.UpdateProject(context.Background(), p))
	sshE2EPinHostViaAPI(t, srv, p.ID, sshSrv.KnownHostsLine(), ver)

	// Clone succeeds first so we can test pull after host key rotation too.
	require.NoError(t, srv.cloneSharedWorkspaceProject(context.Background(), p))
	sshSrv.ResetOfferedKeys()

	// Rotate the server host key without updating the project's pin.
	newHostKey := fakesshd.GenerateEd25519Key(t)
	sshSrv.SetHostKey(newHostKey.Signer)

	// Pull fails and never offers the project key.
	code, body := sshE2EPull(t, srv, p.ID)
	assert.NotEqual(t, http.StatusOK, code, "pull must fail on changed host key")
	assert.Empty(t, sshSrv.OfferedKeys(), "project key must never be offered when host key mismatches")
	assert.NotContains(t, body, keyBodyLine)
	assert.NotContains(t, logBuf.String(), keyBodyLine)
	sshE2EAssertNoTempDirs(t, runtimeDir)

	// Fresh clone also fails and never offers the project key.
	p2 := sshE2ECreateProject(t, st, "ssh-changed-hostkey-clone", sshSrv.RepoURL("org/repo.git"), "")
	_, _, ver2 := sshE2EGenerateKeyViaAPI(t, srv, p2.ID)
	// Pin the old host key (wrong now) on p2.
	oldHostKey := fakesshd.GenerateEd25519Key(t)
	oldLine := sshSrv.KnownHostsLine()
	parts := strings.SplitN(oldLine, " ", 2)
	wrongLine := parts[0] + " " + strings.TrimSpace(string(ssh.MarshalAuthorizedKey(oldHostKey.PublicKey)))
	sshE2EPinHostViaAPI(t, srv, p2.ID, wrongLine, ver2)

	err := srv.cloneSharedWorkspaceProject(context.Background(), p2)
	require.Error(t, err)
	assert.Empty(t, sshSrv.OfferedKeys(), "clone must never offer key on host key mismatch")
	assert.NotContains(t, err.Error(), keyBodyLine)
	sshE2EAssertNoTempDirs(t, runtimeDir)
}

func TestHostGitAccess_SSHTornRotationRefuses(t *testing.T) {
	if _, err := exec.LookPath("ssh"); err != nil {
		t.Skipf("ssh binary not available: %v", err)
	}
	identityTestHome(t)
	runtimeDir := t.TempDir()
	t.Setenv("XDG_RUNTIME_DIR", runtimeDir)

	var logBuf bytes.Buffer
	prevLogger := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&logBuf, &slog.HandlerOptions{Level: slog.LevelDebug})))
	t.Cleanup(func() { slog.SetDefault(prevLogger) })

	srv, st := testServer(t)
	backend := sshE2EEnableExperiment(t, srv, st, true)
	bare := fakesshd.InitBareRepoWithCommit(t, map[string]string{"README.md": "v1\n"})
	p := sshE2ECreateProject(t, st, "ssh-torn-rotation", "ssh://git@127.0.0.1:22/org/repo.git", "")
	pubKey, _, ver := sshE2EGenerateKeyViaAPI(t, srv, p.ID)
	rawKey := sshE2ELoadRawPrivateKey(t, backend, p.ID)
	keyBodyLine := strings.Split(strings.TrimSpace(rawKey), "\n")[1]

	sshSrv := fakesshd.New(t, fakesshd.Config{
		AuthorizedKeys: []ssh.PublicKey{pubKey},
		Repos:          map[string]string{"org/repo.git": bare},
	})
	p.GitRemote = sshSrv.RepoURL("org/repo.git")
	require.NoError(t, st.UpdateProject(context.Background(), p))
	sshE2EPinHostViaAPI(t, srv, p.ID, sshSrv.KnownHostsLine(), ver)

	// Clone first so we have a workspace to pull into, then simulate a torn rotation.
	require.NoError(t, srv.cloneSharedWorkspaceProject(context.Background(), p))
	sshSrv.ResetOfferedKeys()

	// Overwrite secret envelope with mismatched version (v=999 vs row.key_version=1).
	tornEnv, err := json.Marshal(projectSSHKeyEnvelope{Version: 999, Key: rawKey})
	require.NoError(t, err)
	_, _, err = backend.Set(context.Background(), &secret.SetSecretInput{
		Name:       store.ProjectGitSSHKeySecretName,
		Value:      string(tornEnv),
		SecretType: store.SecretTypeInternal,
		Scope:      store.ScopeProject,
		ScopeID:    p.ID,
		CreatedBy:  DevUserID,
		UpdatedBy:  DevUserID,
	})
	require.NoError(t, err)

	// Pull returns 409 with the fixed rotation error and offers nothing.
	code, body := sshE2EPull(t, srv, p.ID)
	require.Equal(t, http.StatusConflict, code, "pull body: %s", body)
	assert.Equal(t, ErrProjectSSHKeyRotating.Error(), decodeAPIError(t, []byte(body)).Error.Message)
	assert.Empty(t, sshSrv.OfferedKeys())
	assert.NotContains(t, body, keyBodyLine)
	assert.NotContains(t, logBuf.String(), keyBodyLine)
	sshE2EAssertNoTempDirs(t, runtimeDir)

	// Clone on another workspace dir also returns ErrProjectSSHKeyRotating and offers nothing.
	wsPath, err := localProjectPath(p.Slug)
	require.NoError(t, err)
	require.NoError(t, os.RemoveAll(wsPath))
	err = srv.cloneSharedWorkspaceProject(context.Background(), p)
	require.ErrorIs(t, err, ErrProjectSSHKeyRotating)
	assert.Empty(t, sshSrv.OfferedKeys())
	sshE2EAssertNoTempDirs(t, runtimeDir)
}

func TestHostGitAccess_D11TransportSeparation(t *testing.T) {
	if _, err := exec.LookPath("ssh"); err != nil {
		t.Skipf("ssh binary not available: %v", err)
	}
	identityTestHome(t)
	runtimeDir := t.TempDir()
	t.Setenv("XDG_RUNTIME_DIR", runtimeDir)

	t.Run("ssh_with_token_and_key_never_exposes_token", func(t *testing.T) {
		srv, st := testServer(t)
		backend := sshE2EEnableExperiment(t, srv, st, true)
		bare := fakesshd.InitBareRepoWithCommit(t, map[string]string{"README.md": "d11-ssh\n"})
		p := sshE2ECreateProject(t, st, "ssh-d11-both", "ssh://git@127.0.0.1:22/org/repo.git", "")
		pubKey, fp, ver := sshE2EGenerateKeyViaAPI(t, srv, p.ID)

		const secretToken = "ghp_never_in_ssh_env_secret_value"
		_, _, err := backend.Set(context.Background(), &secret.SetSecretInput{
			Name: "GITHUB_TOKEN", Value: secretToken, SecretType: store.SecretTypeEnvironment,
			Target: "GITHUB_TOKEN", Scope: store.ScopeProject, ScopeID: p.ID,
			CreatedBy: DevUserID, UpdatedBy: DevUserID,
		})
		require.NoError(t, err)

		sshSrv := fakesshd.New(t, fakesshd.Config{
			AuthorizedKeys: []ssh.PublicKey{pubKey},
			Repos:          map[string]string{"org/repo.git": bare},
		})
		p.GitRemote = sshSrv.RepoURL("org/repo.git")
		require.NoError(t, st.UpdateProject(context.Background(), p))
		sshE2EPinHostViaAPI(t, srv, p.ID, sshSrv.KnownHostsLine(), ver)

		// Verify resolveHostGitAccess returns empty token and SSH identity.
		tok, hardening, err := srv.resolveHostGitAccess(context.Background(), p, p.GitRemote)
		require.NoError(t, err)
		assert.Empty(t, tok, "SSH URL must never receive HTTPS token")
		assert.True(t, hardening.NoCredentialHelpers)
		require.NotNil(t, hardening.SSHIdentity)

		// Verify HostGitRemoteEnvSSH environment never contains the token.
		env, cleanup, err := util.HostGitRemoteEnvSSH(os.Environ(), p.GitRemote, hardening.SSHIdentity)
		require.NoError(t, err)
		for _, kv := range env {
			assert.NotContains(t, kv, secretToken)
		}
		cleanup()

		// End-to-end clone succeeds using the SSH key.
		require.NoError(t, srv.cloneSharedWorkspaceProject(context.Background(), p))
		require.NotEmpty(t, sshSrv.OfferedFingerprints())
		assert.Equal(t, fp, sshSrv.OfferedFingerprints()[0])
		sshE2EAssertNoTempDirs(t, runtimeDir)
	})

	t.Run("https_with_ssh_key_never_loads_key", func(t *testing.T) {
		srv, st := testServer(t)
		baseBackend := sshE2EEnableExperiment(t, srv, st, true)
		spy := &sshE2ESpySecretBackend{SecretBackend: baseBackend}
		srv.SetSecretBackend(spy)

		const httpsRemote = "https://github.com/org/repo.git"
		p := sshE2ECreateProject(t, st, "https-d11-with-key", httpsRemote, "")
		sshE2EGenerateKeyViaAPI(t, srv, p.ID)

		const httpsTok = "ghp_https_only_token"
		_, _, err := baseBackend.Set(context.Background(), &secret.SetSecretInput{
			Name: "GITHUB_TOKEN", Value: httpsTok, SecretType: store.SecretTypeEnvironment,
			Target: "GITHUB_TOKEN", Scope: store.ScopeProject, ScopeID: p.ID,
			CreatedBy: DevUserID, UpdatedBy: DevUserID,
		})
		require.NoError(t, err)

		spy.sshKeyReads.Store(0)
		require.NoError(t, srv.refuseSSHCloneURL(context.Background(), p, httpsRemote))
		tok, hardening, err := srv.resolveHostGitAccess(context.Background(), p, httpsRemote)
		require.NoError(t, err)
		assert.Equal(t, httpsTok, tok)
		assert.Nil(t, hardening.SSHIdentity, "HTTPS URL must never attach SSH identity")
		assert.Equal(t, int32(0), spy.sshKeyReads.Load(), "HTTPS URL must never load SCION_GIT_SSH_KEY")
	})
}

func TestHostGitAccess_ExperimentOffByteIdenticalToUpstream(t *testing.T) {
	identityTestHome(t)
	srv, st := testServer(t)
	backend := sshE2EEnableExperiment(t, srv, st, true)

	bare := fakesshd.InitBareRepoWithCommit(t, nil)
	p := sshE2ECreateProject(t, st, "ssh-exp-off", "ssh://git@127.0.0.1:22/org/repo.git", "")
	pubKey, _, ver := sshE2EGenerateKeyViaAPI(t, srv, p.ID)
	sshSrv := fakesshd.New(t, fakesshd.Config{
		AuthorizedKeys: []ssh.PublicKey{pubKey},
		Repos:          map[string]string{"org/repo.git": bare},
	})
	p.GitRemote = sshSrv.RepoURL("org/repo.git")
	require.NoError(t, st.UpdateProject(context.Background(), p))
	sshE2EPinHostViaAPI(t, srv, p.ID, sshSrv.KnownHostsLine(), ver)

	// Turn the experiment OFF — even with a key row + pin present, behaviour must
	// match upstream byte-for-byte (including the old HTTPS-only wording).
	setServerExperimentDefault(t, srv, experiments.ProjectSSHKey, false)
	require.False(t, srv.experimentEnabled(experiments.ProjectSSHKey))

	// Without token: old unsupported message.
	err := srv.cloneSharedWorkspaceProject(context.Background(), p)
	require.ErrorIs(t, err, errSSHCloneURLUnsupported)
	assert.Equal(t, "an ssh repository URL is not supported for hub-side git; use an https repository URL", err.Error())
	assert.Empty(t, sshSrv.OfferedKeys())

	// With token: old HTTPS-only message ("a project git secret authenticates https only; use an https repository URL").
	_, _, err = backend.Set(context.Background(), &secret.SetSecretInput{
		Name: "GITHUB_TOKEN", Value: "tok-exp-off", SecretType: store.SecretTypeEnvironment,
		Target: "GITHUB_TOKEN", Scope: store.ScopeProject, ScopeID: p.ID,
		CreatedBy: DevUserID, UpdatedBy: DevUserID,
	})
	require.NoError(t, err)

	err = srv.cloneSharedWorkspaceProject(context.Background(), p)
	require.ErrorIs(t, err, errSSHCloneURLProjectSecretHTTPSOnly)
	assert.Equal(t, "a project git secret authenticates https only; use an https repository URL", err.Error())
	assert.Empty(t, sshSrv.OfferedKeys())
}

func TestHostGitAccess_PullStoreErrorReturns500NoInternalText(t *testing.T) {
	identityTestHome(t)
	srv, st, _, fault := testServerWithStoreFault(t, func(inner store.Store, f *storeFaultSwitch) *hubstorefakes.HookStore {
		return &hubstorefakes.HookStore{
			Store: inner,
			Fault: f,
			OnGetProjectGitSSHKey: func(ctx context.Context, projectID string) (*store.ProjectGitSSHKey, error) {
				return nil, &os.PathError{Op: "query", Path: "/var/lib/scion/hub.db", Err: os.ErrPermission}
			},
		}
	})
	sshE2EEnableExperiment(t, srv, st, true)

	p := sshE2ECreateProject(t, st, "ssh-pull-store-err", "ssh://git@github.com/org/repo.git", "")
	// Create a minimal workspace directory so pull reaches refuseSSHCloneURL.
	wsPath, err := localProjectPath(p.Slug)
	require.NoError(t, err)
	require.NoError(t, os.MkdirAll(wsPath, 0o755))

	fault.Arm()
	code, body := sshE2EPull(t, srv, p.ID)
	require.Equal(t, http.StatusInternalServerError, code, "non-sentinel store error must return 500, not 422: %s", body)
	assert.NotContains(t, body, "/var/lib/scion/hub.db")
	assert.NotContains(t, body, "permission denied")
}
