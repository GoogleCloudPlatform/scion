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

//go:build unix

package commands

import (
	"context"
	"encoding/base64"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/GoogleCloudPlatform/scion/pkg/api"
	"github.com/GoogleCloudPlatform/scion/pkg/provision"
	"github.com/GoogleCloudPlatform/scion/pkg/sciontool/initenv"
	"github.com/GoogleCloudPlatform/scion/pkg/stagedsecrets"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/GoogleCloudPlatform/scion/pkg/testutil/fakesshd"
	"github.com/GoogleCloudPlatform/scion/pkg/util"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"golang.org/x/crypto/ssh"
)

func TestConfigureGitSSH_GlobalGitconfigAndReconciliation(t *testing.T) {
	defer stagedsecrets.SetCheckRootTmpfsForTest(func(string) error { return nil })()

	t.Run("writes_exact_core_sshCommand_to_global_gitconfig_only", func(t *testing.T) {
		root := t.TempDir()
		sshDir := filepath.Join(root, "harness-secrets", "git-ssh")
		agentHome := t.TempDir()
		repoDir := t.TempDir()

		initCmd := exec.Command("git", "init", repoDir)
		out, err := initCmd.CombinedOutput()
		require.NoError(t, err, "git init: %s", string(out))

		err = stagedsecrets.WriteGitSSH(root, sshDir, &stagedsecrets.GitSSH{
			Key:        base64.StdEncoding.EncodeToString([]byte("-----BEGIN OPENSSH PRIVATE KEY-----\ntest\n-----END OPENSSH PRIVATE KEY-----\n")),
			KnownHosts: base64.StdEncoding.EncodeToString([]byte("github.com ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAITest\n")),
			Remote:     "git@github.com:org/repo.git",
		})
		require.NoError(t, err)

		t.Setenv(stagedsecrets.GitSSHDirEnv, sshDir)

		err = configureGitSSHWithPolicy(agentHome, 0, 0, false, initenv.Policy{})
		require.NoError(t, err)

		idPath := filepath.Join(sshDir, stagedsecrets.GitSSHKeyFile)
		khPath := filepath.Join(sshDir, stagedsecrets.GitSSHKnownHostsFile)
		wantCmd := "ssh -F /dev/null -i '" + idPath + "' -o IdentitiesOnly=yes -o IdentityAgent=none -o UserKnownHostsFile='" + khPath + "' -o GlobalKnownHostsFile=/dev/null -o StrictHostKeyChecking=yes -o BatchMode=yes"

		cfgCmd := exec.Command("git", "config", "--file", filepath.Join(agentHome, ".gitconfig"), "--get", "core.sshCommand")
		gotOut, err := cfgCmd.CombinedOutput()
		require.NoError(t, err, "git config --get: %s", string(gotOut))
		assert.Equal(t, wantCmd, strings.TrimSpace(string(gotOut)))

		repoCfgCmd := exec.Command("git", "config", "--file", filepath.Join(repoDir, ".git", "config"), "--get", "core.sshCommand")
		_, err = repoCfgCmd.CombinedOutput()
		assert.Error(t, err, "repo .git/config must not have core.sshCommand")
	})

	t.Run("absent_when_no_staged_key", func(t *testing.T) {
		agentHome := t.TempDir()
		t.Setenv(stagedsecrets.GitSSHDirEnv, "")

		err := configureGitSSHWithPolicy(agentHome, 0, 0, false, initenv.Policy{})
		require.NoError(t, err)

		_, statErr := os.Stat(filepath.Join(agentHome, ".gitconfig"))
		assert.True(t, os.IsNotExist(statErr), "expected no .gitconfig when no key is staged")
	})

	t.Run("unkeyed_restart_removes_stale_scion_sshCommand_and_preserves_user_value", func(t *testing.T) {
		agentHome := t.TempDir()
		gitconfigPath := filepath.Join(agentHome, ".gitconfig")

		// Seed a Scion-generated core.sshCommand (as left by an earlier keyed start).
		scionCmd := buildInContainerGitSSHCommand(
			filepath.Join(knownScionGitSSHDirs[0], stagedsecrets.GitSSHKeyFile),
			filepath.Join(knownScionGitSSHDirs[0], stagedsecrets.GitSSHKnownHostsFile),
		)
		setCmd := exec.Command("git", "config", "--file", gitconfigPath, "core.sshCommand", scionCmd)
		out, err := setCmd.CombinedOutput()
		require.NoError(t, err, "seed scion core.sshCommand: %s", string(out))

		// Unkeyed restart (SCION_GIT_SSH_DIR unset) must remove it.
		t.Setenv(stagedsecrets.GitSSHDirEnv, "")
		require.NoError(t, configureGitSSHWithPolicy(agentHome, 0, 0, false, initenv.Policy{}))

		getCmd := exec.Command("git", "config", "--file", gitconfigPath, "--get", "core.sshCommand")
		_, err = getCmd.CombinedOutput()
		assert.Error(t, err, "stale Scion core.sshCommand must be removed on unkeyed restart")

		// Pre-seeded user-configured core.sshCommand MUST survive unkeyed restart.
		userCmd := "ssh -i /home/scion/.ssh/custom_key -o IdentitiesOnly=yes"
		setUserCmd := exec.Command("git", "config", "--file", gitconfigPath, "core.sshCommand", userCmd)
		out, err = setUserCmd.CombinedOutput()
		require.NoError(t, err, "seed user core.sshCommand: %s", string(out))

		require.NoError(t, configureGitSSHWithPolicy(agentHome, 0, 0, false, initenv.Policy{}))

		getUserCmd := exec.Command("git", "config", "--file", gitconfigPath, "--get", "core.sshCommand")
		gotOut, err := getUserCmd.CombinedOutput()
		require.NoError(t, err, "user core.sshCommand must survive unkeyed restart: %s", string(gotOut))
		assert.Equal(t, userCmd, strings.TrimSpace(string(gotOut)))
	})
}

func TestConfigureGitSSH_PrivilegeDropMatrix(t *testing.T) {
	const w = 4242
	if os.Getuid() == w {
		t.Skip("test process uid collides with workload uid used here")
	}
	defer stagedsecrets.SetCheckRootTmpfsForTest(func(string) error { return nil })()
	origGetuid := configureGitCommandGetuid
	configureGitCommandGetuid = func() int { return 0 }
	t.Cleanup(func() { configureGitCommandGetuid = origGetuid })

	root := t.TempDir()
	sshDir := filepath.Join(root, "harness-secrets", "git-ssh")
	require.NoError(t, stagedsecrets.WriteGitSSH(root, sshDir, &stagedsecrets.GitSSH{
		Key:        base64.StdEncoding.EncodeToString([]byte("-----BEGIN OPENSSH PRIVATE KEY-----\ntest\n-----END OPENSSH PRIVATE KEY-----\n")),
		KnownHosts: base64.StdEncoding.EncodeToString([]byte("github.com ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAITest\n")),
		Remote:     "git@github.com:org/repo.git",
	}))
	t.Setenv(stagedsecrets.GitSSHDirEnv, sshDir)

	tests := []struct {
		name     string
		uid, gid int
		wantDrop bool
	}{
		{name: "both positive", uid: w, gid: w, wantDrop: true},
		{name: "min positive boundary", uid: 1, gid: 1, wantDrop: true},
		{name: "both zero", uid: 0, gid: 0, wantDrop: false},
		{name: "uid positive gid zero", uid: w, gid: 0, wantDrop: false},
		{name: "uid zero gid positive", uid: 0, gid: w, wantDrop: false},
		{name: "uid negative gid positive", uid: -1, gid: w, wantDrop: false},
		{name: "uid positive gid negative", uid: w, gid: -1, wantDrop: false},
		{name: "both negative", uid: -1, gid: -1, wantDrop: false},
		{name: "uid negative gid zero", uid: -1, gid: 0, wantDrop: false},
		{name: "uid zero gid negative", uid: 0, gid: -1, wantDrop: false},
	}

	for _, tt := range tests {
		t.Run(tt.name+"/enforced", func(t *testing.T) {
			home := t.TempDir()
			err := configureGitSSHWithPolicy(home, tt.uid, tt.gid, true, initenv.Policy{})
			if !tt.wantDrop {
				assert.ErrorIs(t, err, errGitSSHPrivilegeDropRequired)
				_, statErr := os.Stat(filepath.Join(home, ".gitconfig"))
				assert.True(t, os.IsNotExist(statErr), ".gitconfig must not be created when refused")
				return
			}
			assert.NotErrorIs(t, err, errGitSSHPrivilegeDropRequired)
			// Dropped child cannot start (non-root) or cannot write into 0700 TempDir (root).
			assert.Error(t, err, "expected dropped git command to fail on 0700 TempDir")
		})

		t.Run(tt.name+"/unenforced", func(t *testing.T) {
			home := t.TempDir()
			err := configureGitSSHWithPolicy(home, tt.uid, tt.gid, false, initenv.Policy{})
			if !tt.wantDrop {
				require.NoError(t, err)
				_, statErr := os.Stat(filepath.Join(home, ".gitconfig"))
				assert.NoError(t, statErr, "expected .gitconfig to be created for unenforced non-drop")
				return
			}
			assert.Error(t, err, "expected dropped git command to fail on 0700 TempDir")
		})
	}
}

func TestStageGitSSHFromSourceMount(t *testing.T) {
	defer stagedsecrets.SetCheckRootTmpfsForTest(func(string) error { return nil })()

	srcDir := t.TempDir()
	keyPEM := "-----BEGIN OPENSSH PRIVATE KEY-----\nsource-mount-key\n-----END OPENSSH PRIVATE KEY-----\n"
	kh := "github.com ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAITest\n"
	remote := "git@github.com:org/repo.git\n"
	require.NoError(t, os.WriteFile(filepath.Join(srcDir, stagedsecrets.GitSSHKeyFile), []byte(keyPEM), 0o400))
	require.NoError(t, os.WriteFile(filepath.Join(srcDir, stagedsecrets.GitSSHKnownHostsFile), []byte(kh), 0o444))
	require.NoError(t, os.WriteFile(filepath.Join(srcDir, stagedsecrets.GitSSHRemoteFile), []byte(remote), 0o444))

	memRoot := t.TempDir()
	targetDir := filepath.Join(memRoot, "harness-secrets", "git-ssh")

	require.NoError(t, stageGitSSHFromSourceMount(memRoot, srcDir, targetDir))

	idInfo, err := os.Stat(filepath.Join(targetDir, stagedsecrets.GitSSHKeyFile))
	require.NoError(t, err)
	assert.Equal(t, os.FileMode(0o400), idInfo.Mode().Perm())

	khInfo, err := os.Stat(filepath.Join(targetDir, stagedsecrets.GitSSHKnownHostsFile))
	require.NoError(t, err)
	assert.Equal(t, os.FileMode(0o444), khInfo.Mode().Perm())

	remBytes, err := os.ReadFile(filepath.Join(targetDir, stagedsecrets.GitSSHRemoteFile))
	require.NoError(t, err)
	assert.Equal(t, remote, string(remBytes))
}

func TestGitCloneWorkspace_SSHBindingAndTokenSuppression(t *testing.T) {
	if _, err := exec.LookPath("ssh"); err != nil {
		t.Skipf("ssh binary not available: %v", err)
	}
	defer stagedsecrets.SetCheckRootTmpfsForTest(func(string) error { return nil })()

	bare := fakesshd.InitBareRepoWithCommit(t, map[string]string{"README.md": "init-clone-ssh\n"})
	projectKey := fakesshd.GenerateEd25519Key(t)
	sshd := fakesshd.New(t, fakesshd.Config{
		AuthorizedKeys: []ssh.PublicKey{projectKey.PublicKey},
		Repos:          map[string]string{"org/repo.git": bare},
	})
	remoteURL := sshd.RepoURL("org/repo.git")
	knownHosts := sshd.KnownHostsLine() + "\n"

	memRoot := t.TempDir()
	sshDir := filepath.Join(memRoot, "harness-secrets", "git-ssh")
	require.NoError(t, stagedsecrets.WriteGitSSH(memRoot, sshDir, &stagedsecrets.GitSSH{
		Key:        base64.StdEncoding.EncodeToString(projectKey.PrivateKeyPEM),
		KnownHosts: base64.StdEncoding.EncodeToString([]byte(knownHosts)),
		Remote:     remoteURL,
	}))

	t.Run("bound_ssh_clone_uses_key_and_detects_default_branch", func(t *testing.T) {
		sshd.ResetOfferedKeys()
		ws := t.TempDir()
		agentHome := t.TempDir()

		t.Setenv("SCION_GIT_CLONE_URL", remoteURL)
		t.Setenv("SCION_WORKSPACE_PATH", ws)
		// Deliberately request a nonexistent branch so detectDefaultBranchWithSSH runs.
		t.Setenv("SCION_GIT_BRANCH", "nonexistent-branch")
		t.Setenv("SCION_GIT_DEPTH", "1")
		t.Setenv("SCION_AGENT_NAME", "test-ssh-agent")
		t.Setenv("SCION_AGENT_BRANCH", "")
		t.Setenv(stagedsecrets.GitSSHDirEnv, sshDir)
		// Plant an HTTPS token + token remote to verify D11 suppression.
		t.Setenv("GITHUB_TOKEN", "ghp_must_never_be_configured_for_ssh")
		t.Setenv(api.EnvGitTokenRemote, remoteURL)

		err := gitCloneWorkspaceWithPolicy(0, 0, agentHome, false, initenv.Policy{})
		require.NoError(t, err)

		data, err := os.ReadFile(filepath.Join(ws, "README.md"))
		require.NoError(t, err)
		assert.Equal(t, "init-clone-ssh\n", string(data))
		assert.Contains(t, sshd.OfferedFingerprints(), projectKey.Fingerprint)

		// Ensure no HTTPS credential helper was written to $HOME/.gitconfig.
		gitconfigBytes, _ := os.ReadFile(filepath.Join(agentHome, ".gitconfig"))
		assert.NotContains(t, string(gitconfigBytes), "GITHUB_TOKEN")
	})

	t.Run("unbound_ssh_clone_offers_no_key", func(t *testing.T) {
		sshd.ResetOfferedKeys()
		ws := t.TempDir()
		agentHome := t.TempDir()

		// Stage key bound to a DIFFERENT remote than SCION_GIT_CLONE_URL.
		unboundRoot := t.TempDir()
		unboundDir := filepath.Join(unboundRoot, "harness-secrets", "git-ssh")
		require.NoError(t, stagedsecrets.WriteGitSSH(unboundRoot, unboundDir, &stagedsecrets.GitSSH{
			Key:        base64.StdEncoding.EncodeToString(projectKey.PrivateKeyPEM),
			KnownHosts: base64.StdEncoding.EncodeToString([]byte(knownHosts)),
			Remote:     "ssh://git@other.example/other/repo.git",
		}))

		// Configure non-interactive anonymous ssh in agentHome/.gitconfig so git
		// connects without blocking on /dev/tty and we prove gitCloneWorkspaceWithPolicy
		// does NOT override core.sshCommand with the unbound staged project key.
		seedCmd := exec.Command("git", "config", "--file", filepath.Join(agentHome, ".gitconfig"),
			"core.sshCommand", "ssh -F /dev/null -o BatchMode=yes -o StrictHostKeyChecking=no -o UserKnownHostsFile=/dev/null -o IdentityAgent=none -o IdentitiesOnly=yes")
		seedOut, seedErr := seedCmd.CombinedOutput()
		require.NoError(t, seedErr, "seed non-interactive sshCommand: %s", string(seedOut))

		t.Setenv("SCION_GIT_CLONE_URL", remoteURL)
		t.Setenv("SCION_WORKSPACE_PATH", ws)
		t.Setenv("SCION_GIT_BRANCH", "main")
		t.Setenv("SCION_GIT_DEPTH", "1")
		t.Setenv("SCION_AGENT_NAME", "test-ssh-unbound")
		t.Setenv("SCION_AGENT_BRANCH", "")
		t.Setenv(stagedsecrets.GitSSHDirEnv, unboundDir)
		t.Setenv("SSH_AUTH_SOCK", "")

		err := gitCloneWorkspaceWithPolicy(os.Getuid(), os.Getgid(), agentHome, false, initenv.Policy{})
		require.Error(t, err, "unbound SSH clone should fail without offering project key")
		assert.NotContains(t, sshd.OfferedFingerprints(), projectKey.Fingerprint)
	})
}

func TestProvisionCloneSSH_Binding(t *testing.T) {
	if _, err := exec.LookPath("ssh"); err != nil {
		t.Skipf("ssh binary not available: %v", err)
	}
	defer stagedsecrets.SetCheckRootTmpfsForTest(func(string) error { return nil })()

	bare := fakesshd.InitBareRepoWithCommit(t, map[string]string{"README.md": "provision-ssh-clone\n"})
	projectKey := fakesshd.GenerateEd25519Key(t)
	sshd := fakesshd.New(t, fakesshd.Config{
		AuthorizedKeys: []ssh.PublicKey{projectKey.PublicKey},
		Repos:          map[string]string{"org/repo.git": bare},
	})
	remoteURL := sshd.RepoURL("org/repo.git")
	knownHosts := sshd.KnownHostsLine() + "\n"

	root := t.TempDir()
	sshDir := filepath.Join(root, "harness-secrets", "git-ssh")
	err := stagedsecrets.WriteGitSSH(root, sshDir, &stagedsecrets.GitSSH{
		Key:        base64.StdEncoding.EncodeToString(projectKey.PrivateKeyPEM),
		KnownHosts: base64.StdEncoding.EncodeToString([]byte(knownHosts)),
		Remote:     remoteURL,
	})
	require.NoError(t, err)

	t.Run("bound_remote_uses_staged_key", func(t *testing.T) {
		sshd.ResetOfferedKeys()
		gc := &api.GitCloneConfig{URL: remoteURL, Branch: "main"}
		ident, remote := provisionCloneSSH(gc, sshDir)
		require.NotNil(t, ident)
		assert.Equal(t, remoteURL, remote)

		ws := filepath.Join(t.TempDir(), "ws")
		sentinelDir := t.TempDir()
		err := provision.ProvisionShared(provision.ProvisionInput{
			Ctx:                 context.Background(),
			Resolved:            provision.ResolvedWorkspace{HostPath: ws},
			ProjectID:           "proj-ssh-bound",
			Mode:                store.SharingModeSharedPlain,
			GitClone:            gc,
			CloneSSHIdentity:    ident,
			CloneSSHRemote:      remote,
			HostGitHardened:     true,
			SentinelDir:         sentinelDir,
			RequireChownSuccess: false,
		})
		require.NoError(t, err)
		data, err := os.ReadFile(filepath.Join(ws, "README.md"))
		require.NoError(t, err)
		assert.Equal(t, "provision-ssh-clone\n", string(data))
		assert.Equal(t, []string{projectKey.Fingerprint}, sshd.OfferedFingerprints())
	})

	t.Run("unbound_remote_does_not_use_staged_key", func(t *testing.T) {
		sshd.ResetOfferedKeys()
		gc := &api.GitCloneConfig{URL: sshd.RepoURL("other/repo.git"), Branch: "main"}
		ident, remote := provisionCloneSSH(gc, sshDir)
		assert.Nil(t, ident)
		assert.Empty(t, remote)
		assert.Empty(t, sshd.OfferedKeys())
	})

	t.Run("missing_remote_file_fails_closed", func(t *testing.T) {
		noRemoteRoot := t.TempDir()
		noRemoteDir := filepath.Join(noRemoteRoot, "harness-secrets", "git-ssh")
		err := stagedsecrets.WriteGitSSH(noRemoteRoot, noRemoteDir, &stagedsecrets.GitSSH{
			Key:        base64.StdEncoding.EncodeToString(projectKey.PrivateKeyPEM),
			KnownHosts: base64.StdEncoding.EncodeToString([]byte(knownHosts)),
			Remote:     "",
		})
		require.NoError(t, err)

		gc := &api.GitCloneConfig{URL: remoteURL, Branch: "main"}
		ident, remote := provisionCloneSSH(gc, noRemoteDir)
		assert.Nil(t, ident)
		assert.Empty(t, remote)
	})

	t.Run("refuses_when_no_tmpfs_available_and_writes_nothing_under_tmp", func(t *testing.T) {
		sshd.ResetOfferedKeys()
		fakeTmp := t.TempDir()
		t.Setenv("TMPDIR", fakeTmp)
		t.Setenv("XDG_RUNTIME_DIR", "")
		defer util.SetHostGitSSHTmpfsHooksForTest("", func(string) bool { return false })()

		gc := &api.GitCloneConfig{URL: remoteURL, Branch: "main"}
		ident, remote := provisionCloneSSH(gc, sshDir)
		require.NotNil(t, ident)
		require.True(t, ident.StrictTmpfs, "in-container provisionCloneSSH must enforce StrictTmpfs")

		ws := filepath.Join(t.TempDir(), "ws")
		sentinelDir := t.TempDir()
		err := provision.ProvisionShared(provision.ProvisionInput{
			Ctx:                 context.Background(),
			Resolved:            provision.ResolvedWorkspace{HostPath: ws},
			ProjectID:           "proj-ssh-no-tmpfs",
			Mode:                store.SharingModeSharedPlain,
			GitClone:            gc,
			CloneSSHIdentity:    ident,
			CloneSSHRemote:      remote,
			HostGitHardened:     true,
			SentinelDir:         sentinelDir,
			RequireChownSuccess: false,
		})
		require.Error(t, err)
		assert.ErrorIs(t, err, util.ErrNoHostTmpfs)
		assert.Empty(t, sshd.OfferedKeys())

		entries, readErr := os.ReadDir(fakeTmp)
		require.NoError(t, readErr)
		assert.Empty(t, entries, "nothing may be written under TMPDIR when no tmpfs is available")
	})
}

func TestInContainerGitSSH_FetchPushBoundAndRefuseUnboundHost(t *testing.T) {
	if _, err := exec.LookPath("ssh"); err != nil {
		t.Skipf("ssh binary not available: %v", err)
	}
	defer stagedsecrets.SetCheckRootTmpfsForTest(func(string) error { return nil })()

	bare1 := fakesshd.InitBareRepoWithCommit(t, map[string]string{"README.md": "bound-initial\n"})
	bare2 := fakesshd.InitBareRepoWithCommit(t, map[string]string{"README.md": "other-host\n"})

	projectKey := fakesshd.GenerateEd25519Key(t)
	hostDecoyKey := fakesshd.GenerateEd25519Key(t)

	srv1 := fakesshd.New(t, fakesshd.Config{
		AuthorizedKeys: []ssh.PublicKey{projectKey.PublicKey, hostDecoyKey.PublicKey},
		Repos:          map[string]string{"org/repo.git": bare1},
	})
	srv2 := fakesshd.New(t, fakesshd.Config{
		AuthorizedKeys: []ssh.PublicKey{projectKey.PublicKey, hostDecoyKey.PublicKey},
		Repos:          map[string]string{"org/other.git": bare2},
	})

	boundURL := srv1.RepoURL("org/repo.git")
	unboundURL := srv2.RepoURL("org/other.git")

	memRoot := t.TempDir()
	sshDir := filepath.Join(memRoot, "harness-secrets", "git-ssh")
	require.NoError(t, stagedsecrets.WriteGitSSH(memRoot, sshDir, &stagedsecrets.GitSSH{
		Key:        base64.StdEncoding.EncodeToString(projectKey.PrivateKeyPEM),
		KnownHosts: base64.StdEncoding.EncodeToString([]byte(srv1.KnownHostsLine() + "\n")),
		Remote:     boundURL,
	}))

	agentHome := t.TempDir()
	t.Setenv(stagedsecrets.GitSSHDirEnv, sshDir)
	require.NoError(t, configureGitSSHWithPolicy(agentHome, 0, 0, false, initenv.Policy{}))

	dotSSH := filepath.Join(agentHome, ".ssh")
	require.NoError(t, os.MkdirAll(dotSSH, 0o700))
	require.NoError(t, os.WriteFile(filepath.Join(dotSSH, "id_ed25519"), hostDecoyKey.PrivateKeyPEM, 0o600))

	agentGitEnv := []string{
		"HOME=" + agentHome,
		"PATH=" + os.Getenv("PATH"),
		"GIT_CONFIG_NOSYSTEM=1",
		"SSH_AUTH_SOCK=" + filepath.Join(t.TempDir(), "nonexistent-agent.sock"),
	}

	runGit := func(dir string, args ...string) (string, error) {
		cmd := exec.Command("git", args...)
		cmd.Dir = dir
		cmd.Env = agentGitEnv
		out, err := cmd.CombinedOutput()
		return string(out), err
	}

	workDir := filepath.Join(t.TempDir(), "work")
	srv1.ResetOfferedKeys()
	out, err := runGit(t.TempDir(), "clone", "--branch", "main", boundURL, workDir)
	require.NoError(t, err, "git clone bound remote failed: %s", out)
	assert.Equal(t, []string{projectKey.Fingerprint}, srv1.OfferedFingerprints(), "only staged project key may be offered")

	srv1.ResetOfferedKeys()
	out, err = runGit(workDir, "fetch", "origin")
	require.NoError(t, err, "git fetch bound remote failed: %s", out)
	assert.Equal(t, []string{projectKey.Fingerprint}, srv1.OfferedFingerprints())

	require.NoError(t, os.WriteFile(filepath.Join(workDir, "pushed.txt"), []byte("agent-push-ok\n"), 0o644))
	out, err = runGit(workDir, "config", "user.name", "Scion Agent")
	require.NoError(t, err, "git config user.name: %s", out)
	out, err = runGit(workDir, "config", "user.email", "agent@scion.dev")
	require.NoError(t, err, "git config user.email: %s", out)
	out, err = runGit(workDir, "add", "pushed.txt")
	require.NoError(t, err, "git add: %s", out)
	out, err = runGit(workDir, "commit", "-m", "agent ssh push test")
	require.NoError(t, err, "git commit: %s", out)

	srv1.ResetOfferedKeys()
	out, err = runGit(workDir, "push", "origin", "main")
	require.NoError(t, err, "git push bound remote failed: %s", out)
	assert.Equal(t, []string{projectKey.Fingerprint}, srv1.OfferedFingerprints())

	verifyCmd := exec.Command("git", "--git-dir", bare1, "show", "main:pushed.txt")
	verifyOut, err := verifyCmd.CombinedOutput()
	require.NoError(t, err, "git show on bare1: %s", string(verifyOut))
	assert.Equal(t, "agent-push-ok\n", string(verifyOut))

	srv2.ResetOfferedKeys()
	out, err = runGit(workDir, "fetch", unboundURL)
	require.Error(t, err, "expected fetch against unpinned host to fail, output: %s", out)
	assert.Empty(t, srv2.OfferedKeys(), "no key may be offered to an unpinned host")
}
