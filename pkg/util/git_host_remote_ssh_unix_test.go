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

package util

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/netip"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/testutil/fakesshd"
	"golang.org/x/crypto/ssh"
)

func requireSSHAndGit(t *testing.T) {
	t.Helper()
	if _, err := exec.LookPath("git"); err != nil {
		t.Skipf("git binary not available: %v", err)
	}
	if _, err := exec.LookPath("ssh"); err != nil {
		t.Skipf("ssh binary not available: %v", err)
	}
}

// extractSSHIdentityDir parses the shell-quoted IdentityFile path from
// GIT_SSH_COMMAND in env and returns its parent temp directory.
func extractSSHIdentityDir(t *testing.T, env []string) string {
	t.Helper()
	vals := envValues(env, "GIT_SSH_COMMAND")
	if len(vals) != 1 {
		t.Fatalf("GIT_SSH_COMMAND count = %d, want 1", len(vals))
	}
	const prefix = "-o IdentityFile='"
	idx := strings.Index(vals[0], prefix)
	if idx < 0 {
		t.Fatalf("IdentityFile not found in GIT_SSH_COMMAND: %q", vals[0])
	}
	rest := vals[0][idx+len(prefix):]
	end := strings.Index(rest, "'")
	if end < 0 {
		t.Fatalf("unterminated IdentityFile quote in GIT_SSH_COMMAND: %q", vals[0])
	}
	idPath := rest[:end]
	return filepath.Dir(idPath)
}

// Verifies the env layer, file modes (0700 dir, 0600 files), XDG_RUNTIME_DIR
// preference + fallback, and idempotent cleanup.
func TestHostGitRemoteEnvSSH_EnvLayerAndFilePermissions(t *testing.T) {
	key := fakesshd.GenerateEd25519Key(t)
	ident := &SSHIdentity{
		PrivateKey: key.PrivateKeyPEM,
		KnownHosts: []byte("github.com ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAIOMqqnkVzrm0SdG6UOoqKLsabgH5C9okWi0dh2l9GKJl\n"),
	}

	xdg := t.TempDir()
	t.Setenv("XDG_RUNTIME_DIR", xdg)

	base := append(hostAuthEnv(), scopedGitCredentialEnv+"=inherited")
	env, cleanup, err := HostGitRemoteEnvSSH(base, "ssh://git@github.com/org/repo.git", ident)
	if err != nil {
		t.Fatalf("HostGitRemoteEnvSSH error: %v", err)
	}
	defer cleanup()

	// Dir lives under XDG_RUNTIME_DIR with mode 0700; id and kh are 0600.
	sshDir := extractSSHIdentityDir(t, env)
	if filepath.Dir(sshDir) != xdg {
		t.Errorf("temp dir %q not under XDG_RUNTIME_DIR %q", sshDir, xdg)
	}
	if fi, err := os.Stat(sshDir); err != nil {
		t.Fatalf("stat temp dir: %v", err)
	} else if perm := fi.Mode().Perm(); perm != 0o700 {
		t.Errorf("temp dir perm = %04o, want 0700", perm)
	}
	for _, name := range []string{"id", "kh"} {
		p := filepath.Join(sshDir, name)
		fi, err := os.Stat(p)
		if err != nil {
			t.Fatalf("stat %s: %v", name, err)
		}
		if perm := fi.Mode().Perm(); perm != 0o600 {
			t.Errorf("%s perm = %04o, want 0600", name, perm)
		}
	}

	// All HostGitRemoteEnv drops/sets apply, SSH_AUTH_SOCK is dropped, no token helper.
	for _, k := range []string{
		"GIT_CONFIG_SYSTEM", "SSH_ASKPASS", "GIT_SSH", "SSH_AUTH_SOCK",
		"GSS_USE_PROXY", "GITHUB_TOKEN", scopedGitCredentialEnv,
	} {
		if got := envValues(env, k); len(got) != 0 {
			t.Errorf("%s is present; want it absent", k)
		}
	}
	if helpers := effectiveHelpers(t, env); len(helpers) != 0 {
		t.Errorf("credential helpers = %v, want none", helpers)
	}

	// Cleanup removes the directory and is idempotent.
	cleanup()
	cleanup()
	if _, err := os.Stat(sshDir); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("temp dir still exists after cleanup: err=%v", err)
	}

	// Fallback to os.TempDir() when XDG_RUNTIME_DIR is unusable.
	t.Setenv("XDG_RUNTIME_DIR", filepath.Join(t.TempDir(), "does-not-exist"))
	env2, cleanup2, err := HostGitRemoteEnvSSH(hostAuthEnv(), "git@github.com:org/repo.git", ident)
	if err != nil {
		t.Fatalf("HostGitRemoteEnvSSH fallback error: %v", err)
	}
	sshDir2 := extractSSHIdentityDir(t, env2)
	cleanup2()
	if _, err := os.Stat(sshDir2); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("fallback temp dir still exists after cleanup: err=%v", err)
	}
}

// Item (1): real git clone and git fetch succeed against fakesshd using the
// project key under HostGitRemoteEnvSSH.
func TestHostGitRemoteEnvSSH_CloneAndFetchSucceeds(t *testing.T) {
	requireSSHAndGit(t)

	bare := fakesshd.InitBareRepoWithCommit(t, map[string]string{"README.md": "project-key-ok\n"})
	projectKey := fakesshd.GenerateEd25519Key(t)
	srv := fakesshd.New(t, fakesshd.Config{
		AuthorizedKeys: []ssh.PublicKey{projectKey.PublicKey},
		Repos:          map[string]string{"org/repo.git": bare},
	})
	remoteURL := srv.RepoURL("org/repo.git")
	ident := &SSHIdentity{
		PrivateKey: projectKey.PrivateKeyPEM,
		KnownHosts: []byte(srv.KnownHostsLine() + "\n"),
	}

	env, cleanup, err := HostGitRemoteEnvSSH(os.Environ(), remoteURL, ident)
	if err != nil {
		t.Fatalf("HostGitRemoteEnvSSH: %v", err)
	}
	defer cleanup()

	dest := filepath.Join(t.TempDir(), "clone")
	cloneCmd := exec.Command("git", "clone", "--", remoteURL, dest)
	cloneCmd.Env = env
	if out, err := cloneCmd.CombinedOutput(); err != nil {
		t.Fatalf("git clone failed: %v\n%s", err, string(out))
	}

	data, err := os.ReadFile(filepath.Join(dest, "README.md"))
	if err != nil || string(data) != "project-key-ok\n" {
		t.Fatalf("cloned README.md = %q (err=%v), want %q", string(data), err, "project-key-ok\n")
	}
	if fps := srv.OfferedFingerprints(); !slices.Equal(fps, []string{projectKey.Fingerprint}) {
		t.Errorf("offered fingerprints = %v, want [%s]", fps, projectKey.Fingerprint)
	}

	// git fetch also succeeds with the project key.
	srv.ResetOfferedKeys()
	fetchCmd := exec.Command("git", "-C", dest, "fetch", "origin")
	fetchCmd.Env = env
	if out, err := fetchCmd.CombinedOutput(); err != nil {
		t.Fatalf("git fetch failed: %v\n%s", err, string(out))
	}
	if fps := srv.OfferedFingerprints(); !slices.Equal(fps, []string{projectKey.Fingerprint}) {
		t.Errorf("fetch offered fingerprints = %v, want [%s]", fps, projectKey.Fingerprint)
	}
}

// Item (2) / §3.9.3 invariant 1: a planted ~/.ssh/id_ed25519 + ~/.ssh/config
// in a temp HOME and a live SSH_AUTH_SOCK agent holding another key are NEVER
// offered to the server.
//
// Note on passwd limit: OpenSSH resolves the default ~/.ssh/id_* path from the
// current user's passwd entry rather than $HOME, so setting HOME to a temp
// directory tests HOME-honoring lookups while -F /dev/null, IdentitiesOnly=yes,
// IdentityAgent=none, and dropping SSH_AUTH_SOCK block both passwd-resolved
// host keys and any running ssh-agent.
// Note on limits: OpenSSH resolves `~` from the passwd database rather than
// $HOME, and -F /dev/null ignores user config files, so planting keys under a
// temporary HOME does not by itself prove passwd-home keys are suppressed; the
// effective-config test (TestHostGitRemoteEnvSSH_EffectiveConfigViaSSHG) and
// the command string pin (TestHostGitKeyedSSHCommand) carry that invariant.
func TestHostGitRemoteEnvSSH_NoHostIdentityOrAgentOffered(t *testing.T) {
	requireSSHAndGit(t)
	if _, err := exec.LookPath("ssh-agent"); err != nil {
		t.Skipf("ssh-agent binary not available: %v", err)
	}
	if _, err := exec.LookPath("ssh-add"); err != nil {
		t.Skipf("ssh-add binary not available: %v", err)
	}

	bare := fakesshd.InitBareRepoWithCommit(t, nil)
	projectKey := fakesshd.GenerateEd25519Key(t)
	plantedHomeKey := fakesshd.GenerateEd25519Key(t)
	agentKey := fakesshd.GenerateEd25519Key(t)

	// Plant ~/.ssh/id_ed25519 and ~/.ssh/config in a temp HOME.
	fakeHome := t.TempDir()
	dotSSH := filepath.Join(fakeHome, ".ssh")
	if err := os.MkdirAll(dotSSH, 0o700); err != nil {
		t.Fatalf("mkdir .ssh: %v", err)
	}
	plantedKeyPath := filepath.Join(dotSSH, "id_ed25519")
	if err := os.WriteFile(plantedKeyPath, plantedHomeKey.PrivateKeyPEM, 0o600); err != nil {
		t.Fatalf("write planted key: %v", err)
	}
	if err := os.WriteFile(filepath.Join(dotSSH, "config"), []byte("Host *\n  IdentityFile "+plantedKeyPath+"\n"), 0o600); err != nil {
		t.Fatalf("write planted config: %v", err)
	}

	// Start a live ssh-agent bound to a temp socket and load agentKey.
	sockPath := filepath.Join(t.TempDir(), "agent.sock")
	agentCtx, agentCancel := context.WithCancel(context.Background())
	agentCmd := exec.CommandContext(agentCtx, "ssh-agent", "-D", "-a", sockPath)
	if err := agentCmd.Start(); err != nil {
		agentCancel()
		t.Fatalf("start ssh-agent: %v", err)
	}
	t.Cleanup(func() {
		agentCancel()
		_ = agentCmd.Wait()
	})
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if _, err := os.Stat(sockPath); err == nil {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	if _, err := os.Stat(sockPath); err != nil {
		t.Fatalf("ssh-agent socket did not appear: %v", err)
	}

	agentKeyFile := filepath.Join(t.TempDir(), "agent_id")
	if err := os.WriteFile(agentKeyFile, agentKey.PrivateKeyPEM, 0o600); err != nil {
		t.Fatalf("write agent key: %v", err)
	}
	addCmd := exec.Command("ssh-add", agentKeyFile)
	addCmd.Env = append(os.Environ(), "SSH_AUTH_SOCK="+sockPath)
	if out, err := addCmd.CombinedOutput(); err != nil {
		t.Fatalf("ssh-add failed: %v\n%s", err, string(out))
	}

	// Configure fakesshd to authorize ONLY the planted and agent keys, NOT the
	// project key. If OpenSSH fell back to either host identity, ls-remote
	// would succeed instead of failing!
	srv := fakesshd.New(t, fakesshd.Config{
		AuthorizedKeys: []ssh.PublicKey{plantedHomeKey.PublicKey, agentKey.PublicKey},
		Repos:          map[string]string{"org/repo.git": bare},
	})
	remoteURL := srv.RepoURL("org/repo.git")
	ident := &SSHIdentity{
		PrivateKey: projectKey.PrivateKeyPEM,
		KnownHosts: []byte(srv.KnownHostsLine() + "\n"),
	}

	baseEnv := append(os.Environ(),
		"HOME="+fakeHome,
		"SSH_AUTH_SOCK="+sockPath,
	)
	env, cleanup, err := HostGitRemoteEnvSSH(baseEnv, remoteURL, ident)
	if err != nil {
		t.Fatalf("HostGitRemoteEnvSSH: %v", err)
	}
	defer cleanup()

	cmd := exec.Command("git", "ls-remote", remoteURL)
	cmd.Env = env
	if err := cmd.Run(); err == nil {
		t.Fatalf("git ls-remote succeeded unexpectedly — a host/agent key was offered!")
	}

	fps := srv.OfferedFingerprints()
	if !slices.Equal(fps, []string{projectKey.Fingerprint}) {
		t.Errorf("offered fingerprints = %v, want ONLY project key [%s] (planted=%s, agent=%s)",
			fps, projectKey.Fingerprint, plantedHomeKey.Fingerprint, agentKey.Fingerprint)
	}
}

// TestHostGitRemoteEnvSSH_EffectiveConfigViaSSHG runs real OpenSSH with `-G`
// and the exact options emitted in GIT_SSH_COMMAND against a target host, then
// asserts OpenSSH's own resolved effective configuration: identityfile is
// strictly the Scion temp key, identitiesonly is yes, identityagent is none,
// and certificatefile/proxycommand/controlpath are disabled.
func TestHostGitRemoteEnvSSH_EffectiveConfigViaSSHG(t *testing.T) {
	requireSSHAndGit(t)
	projectKey := fakesshd.GenerateEd25519Key(t)
	ident := &SSHIdentity{
		PrivateKey: projectKey.PrivateKeyPEM,
		KnownHosts: []byte("git.example.test ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAIOMqqnkVzrm0SdG6UOoqKLsabgH5C9okWi0dh2l9GKJl\n"),
	}
	env, cleanup, err := HostGitRemoteEnvSSH(os.Environ(), "ssh://git@git.example.test/org/repo.git", ident)
	if err != nil {
		t.Fatalf("HostGitRemoteEnvSSH: %v", err)
	}
	defer cleanup()

	var sshCmd string
	for _, kv := range env {
		if strings.HasPrefix(kv, "GIT_SSH_COMMAND=") {
			sshCmd = strings.TrimPrefix(kv, "GIT_SSH_COMMAND=")
			break
		}
	}
	if sshCmd == "" {
		t.Fatalf("GIT_SSH_COMMAND missing from env")
	}

	// Parse GIT_SSH_COMMAND via sh -c so shell quoting matches git's execution
	// of GIT_SSH_COMMAND, then ask ssh -G for its effective config.
	cmd := exec.Command("sh", "-c", sshCmd+" -G git@git.example.test")
	cmd.Env = env
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("ssh -G failed: %v\n%s", err, string(out))
	}

	effective := make(map[string][]string)
	for _, line := range strings.Split(string(out), "\n") {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		k, v, ok := strings.Cut(line, " ")
		if !ok {
			continue
		}
		effective[strings.ToLower(k)] = append(effective[strings.ToLower(k)], strings.TrimSpace(v))
	}

	idFiles := effective["identityfile"]
	if len(idFiles) != 1 || !strings.HasSuffix(idFiles[0], "/id") || !strings.Contains(idFiles[0], "scion-ssh-") {
		t.Errorf("effective identityfile = %v, want single Scion temp key path", idFiles)
	}
	if got := effective["identitiesonly"]; !slices.Equal(got, []string{"yes"}) {
		t.Errorf("effective identitiesonly = %v, want [yes]", got)
	}
	if got := effective["identityagent"]; !slices.Equal(got, []string{"none"}) {
		t.Errorf("effective identityagent = %v, want [none]", got)
	}
	if got := effective["certificatefile"]; len(got) > 0 && !slices.Equal(got, []string{"none"}) {
		t.Errorf("effective certificatefile = %v, want empty or [none]", got)
	}
	if got := effective["proxycommand"]; len(got) > 0 && !slices.Equal(got, []string{"none"}) {
		t.Errorf("effective proxycommand = %v, want empty or [none]", got)
	}
	if got := effective["controlpath"]; len(got) > 0 && !slices.Equal(got, []string{"none"}) {
		t.Errorf("effective controlpath = %v, want empty or [none]", got)
	}
}

func TestHostGitRemoteEnvSSH_PinnedHostIPEffectiveConfigViaSSHG(t *testing.T) {
	requireSSHAndGit(t)
	projectKey := fakesshd.GenerateEd25519Key(t)
	ident := &SSHIdentity{
		PrivateKey: projectKey.PrivateKeyPEM,
		KnownHosts: []byte("git.example.test ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAIOMqqnkVzrm0SdG6UOoqKLsabgH5C9okWi0dh2l9GKJl\n"),
		PinnedHost: "git.example.test",
		PinnedIP:   netip.MustParseAddr("93.184.216.34"),
	}
	env, cleanup, err := HostGitRemoteEnvSSH(os.Environ(), "ssh://git@git.example.test/org/repo.git", ident)
	if err != nil {
		t.Fatalf("HostGitRemoteEnvSSH: %v", err)
	}
	defer cleanup()

	var sshCmd string
	for _, kv := range env {
		if strings.HasPrefix(kv, "GIT_SSH_COMMAND=") {
			sshCmd = strings.TrimPrefix(kv, "GIT_SSH_COMMAND=")
			break
		}
	}
	cmd := exec.Command("sh", "-c", sshCmd+" -G git@git.example.test")
	cmd.Env = env
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("ssh -G failed: %v\n%s", err, string(out))
	}

	effective := make(map[string][]string)
	for _, line := range strings.Split(string(out), "\n") {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		k, v, ok := strings.Cut(line, " ")
		if !ok {
			continue
		}
		effective[strings.ToLower(k)] = append(effective[strings.ToLower(k)], strings.TrimSpace(v))
	}

	if got := effective["hostname"]; !slices.Equal(got, []string{"93.184.216.34"}) {
		t.Errorf("effective hostname = %v, want [93.184.216.34]", got)
	}
	if got := effective["hostkeyalias"]; !slices.Equal(got, []string{"git.example.test"}) {
		t.Errorf("effective hostkeyalias = %v, want [git.example.test]", got)
	}
	if got := effective["stricthostkeychecking"]; !slices.Equal(got, []string{"yes"}) && !slices.Equal(got, []string{"true"}) {
		t.Errorf("effective stricthostkeychecking = %v, want [yes] or [true]", got)
	}
	if got := effective["proxycommand"]; len(got) > 0 && !slices.Equal(got, []string{"none"}) {
		t.Errorf("effective proxycommand = %v, want empty or [none]", got)
	}
}

// TestHostGitRemoteEnvSSH_PinnedNonDefaultPortE2E verifies end-to-end against
// real OpenSSH and fakesshd on a non-22 port that PinnedHost/PinnedPort/PinnedIP
// dials the pinned IP without DNS lookup while matching OpenSSH's bracketed
// [host]:port known_hosts entry under StrictHostKeyChecking=yes.
func TestHostGitRemoteEnvSSH_PinnedNonDefaultPortE2E(t *testing.T) {
	requireSSHAndGit(t)

	bare := fakesshd.InitBareRepoWithCommit(t, map[string]string{"README.md": "pinned-port-ok\n"})
	projectKey := fakesshd.GenerateEd25519Key(t)
	srv := fakesshd.New(t, fakesshd.Config{
		AuthorizedKeys: []ssh.PublicKey{projectKey.PublicKey},
		Repos:          map[string]string{"org/repo.git": bare},
	})
	hostStr, portStr, err := net.SplitHostPort(srv.Addr())
	if err != nil {
		t.Fatalf("SplitHostPort(%q): %v", srv.Addr(), err)
	}
	portNum, err := strconv.Atoi(portStr)
	if err != nil {
		t.Fatalf("Atoi(%q): %v", portStr, err)
	}
	pinnedIP := netip.MustParseAddr(hostStr)

	const unresolvableHost = "git.pinned-port.invalid"
	// Re-key fakesshd's known_hosts line from [127.0.0.1]:<port> to [git.pinned-port.invalid]:<port>.
	khFields := strings.Fields(srv.KnownHostsLine())
	if len(khFields) < 3 {
		t.Fatalf("unexpected KnownHostsLine: %q", srv.KnownHostsLine())
	}
	aliasKnownHosts := fmt.Sprintf("[%s]:%d %s\n", unresolvableHost, portNum, strings.Join(khFields[1:], " "))
	remoteURL := fmt.Sprintf("ssh://git@%s:%d/org/repo.git", unresolvableHost, portNum)

	// 1. Valid pinned non-22 port succeeds with real git ls-remote.
	env, cleanup, err := HostGitRemoteEnvSSH(os.Environ(), remoteURL, &SSHIdentity{
		PrivateKey: projectKey.PrivateKeyPEM,
		KnownHosts: []byte(aliasKnownHosts),
		PinnedHost: unresolvableHost,
		PinnedPort: portNum,
		PinnedIP:   pinnedIP,
	})
	if err != nil {
		t.Fatalf("HostGitRemoteEnvSSH: %v", err)
	}
	defer cleanup()

	cmd := exec.Command("git", "ls-remote", "--", remoteURL, "HEAD")
	cmd.Env = env
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git ls-remote on pinned non-22 port failed: %v\n%s", err, string(out))
	}
	if !strings.Contains(string(out), "HEAD") {
		t.Fatalf("git ls-remote output missing HEAD: %q", string(out))
	}
	if fps := srv.OfferedFingerprints(); !slices.Equal(fps, []string{projectKey.Fingerprint}) {
		t.Errorf("offered fingerprints = %v, want [%s]", fps, projectKey.Fingerprint)
	}

	// 2. Wrong host key for [git.pinned-port.invalid]:<port> fails before offering client key.
	srv.ResetOfferedKeys()
	wrongHostKey := fakesshd.GenerateEd25519Key(t)
	wrongKH := fmt.Sprintf("[%s]:%d %s", unresolvableHost, portNum, strings.TrimSpace(string(ssh.MarshalAuthorizedKey(wrongHostKey.PublicKey)))) + "\n"
	badEnv, badCleanup, err := HostGitRemoteEnvSSH(os.Environ(), remoteURL, &SSHIdentity{
		PrivateKey: projectKey.PrivateKeyPEM,
		KnownHosts: []byte(wrongKH),
		PinnedHost: unresolvableHost,
		PinnedPort: portNum,
		PinnedIP:   pinnedIP,
	})
	if err != nil {
		t.Fatalf("HostGitRemoteEnvSSH (wrong key): %v", err)
	}
	defer badCleanup()

	badCmd := exec.Command("git", "ls-remote", "--", remoteURL, "HEAD")
	badCmd.Env = badEnv
	if badOut, badErr := badCmd.CombinedOutput(); badErr == nil {
		t.Fatalf("expected git ls-remote with wrong host key to fail, got:\n%s", string(badOut))
	}
	if fps := srv.OfferedFingerprints(); len(fps) != 0 {
		t.Fatalf("client key offered despite mismatched host key: %v", fps)
	}
}

// Item (3) / §3.9.3 invariant 2: unpinned host key and changed host key both
// fail BEFORE any client public key is offered (offered-key log is empty).
func TestHostGitRemoteEnvSSH_UnpinnedAndChangedHostKeyFailBeforeKeyOffered(t *testing.T) {
	requireSSHAndGit(t)

	bare := fakesshd.InitBareRepoWithCommit(t, nil)
	projectKey := fakesshd.GenerateEd25519Key(t)
	srv := fakesshd.New(t, fakesshd.Config{
		AuthorizedKeys: []ssh.PublicKey{projectKey.PublicKey},
		Repos:          map[string]string{"org/repo.git": bare},
	})
	remoteURL := srv.RepoURL("org/repo.git")

	t.Run("unpinned-host-key", func(t *testing.T) {
		srv.ResetOfferedKeys()
		otherHostKey := fakesshd.GenerateEd25519Key(t)
		// Pin a different host/port, leaving srv unpinned.
		unpinnedKH := "[127.0.0.1]:1 " + strings.TrimSpace(string(ssh.MarshalAuthorizedKey(otherHostKey.PublicKey))) + "\n"
		env, cleanup, err := HostGitRemoteEnvSSH(os.Environ(), remoteURL, &SSHIdentity{
			PrivateKey: projectKey.PrivateKeyPEM,
			KnownHosts: []byte(unpinnedKH),
		})
		if err != nil {
			t.Fatalf("HostGitRemoteEnvSSH: %v", err)
		}
		defer cleanup()

		cmd := exec.Command("git", "ls-remote", remoteURL)
		cmd.Env = env
		if err := cmd.Run(); err == nil {
			t.Fatalf("expected unpinned host to fail")
		}
		if offered := srv.OfferedKeys(); len(offered) != 0 {
			t.Errorf("expected zero keys offered to unpinned host, got %+v", offered)
		}
	})

	t.Run("changed-host-key", func(t *testing.T) {
		oldKH := srv.KnownHostsLine() + "\n"
		// Rotate server host key on the same host:port.
		newHostKey := fakesshd.GenerateEd25519Key(t)
		srv.SetHostKey(newHostKey.Signer)
		srv.ResetOfferedKeys()

		env, cleanup, err := HostGitRemoteEnvSSH(os.Environ(), remoteURL, &SSHIdentity{
			PrivateKey: projectKey.PrivateKeyPEM,
			KnownHosts: []byte(oldKH),
		})
		if err != nil {
			t.Fatalf("HostGitRemoteEnvSSH: %v", err)
		}
		defer cleanup()

		cmd := exec.Command("git", "ls-remote", remoteURL)
		cmd.Env = env
		if err := cmd.Run(); err == nil {
			t.Fatalf("expected changed host key to fail")
		}
		if offered := srv.OfferedKeys(); len(offered) != 0 {
			t.Errorf("expected zero keys offered after host key change, got %+v", offered)
		}
	})
}

// Item (4) / §3.9.3 invariant 2: a submodule on another host/port is never
// offered the project key — both under default clone (submodule.recurse=false)
// and even if git attempts to fetch the submodule under the same env.
func TestHostGitRemoteEnvSSH_SubmoduleOtherHostNeverOfferedKey(t *testing.T) {
	requireSSHAndGit(t)

	projectKey := fakesshd.GenerateEd25519Key(t)

	// Submodule server on a distinct loopback port (NOT pinned in KnownHosts).
	subBare := fakesshd.InitBareRepoWithCommit(t, map[string]string{"sub.txt": "sub\n"})
	subSrv := fakesshd.New(t, fakesshd.Config{
		AuthorizedKeys: []ssh.PublicKey{projectKey.PublicKey},
		Repos:          map[string]string{"other/sub.git": subBare},
	})

	// Primary repo containing a .gitmodules pointing at subSrv.
	primaryBare := fakesshd.InitBareRepoWithCommit(t, map[string]string{
		"README.md": "main repo\n",
		".gitmodules": "[submodule \"sub\"]\n" +
			"\tpath = sub\n" +
			"\turl = " + subSrv.RepoURL("other/sub.git") + "\n",
	})
	primarySrv := fakesshd.New(t, fakesshd.Config{
		AuthorizedKeys: []ssh.PublicKey{projectKey.PublicKey},
		Repos:          map[string]string{"org/main.git": primaryBare},
	})

	remoteURL := primarySrv.RepoURL("org/main.git")
	ident := &SSHIdentity{
		PrivateKey: projectKey.PrivateKeyPEM,
		KnownHosts: []byte(primarySrv.KnownHostsLine() + "\n"),
	}
	env, cleanup, err := HostGitRemoteEnvSSH(os.Environ(), remoteURL, ident)
	if err != nil {
		t.Fatalf("HostGitRemoteEnvSSH: %v", err)
	}
	defer cleanup()

	// Clone primary repo (with submodule.recurse=false as in HostGitArgs).
	dest := filepath.Join(t.TempDir(), "clone")
	args := append(HostGitArgs(), "clone", "--", remoteURL, dest)
	cloneCmd := exec.Command("git", args...)
	cloneCmd.Env = env
	if out, err := cloneCmd.CombinedOutput(); err != nil {
		t.Fatalf("primary clone failed: %v\n%s", err, string(out))
	}
	if offered := subSrv.OfferedKeys(); len(offered) != 0 {
		t.Errorf("submodule server received offered keys during clone: %+v", offered)
	}

	// Even if git directly attempts to contact the submodule host under the
	// same HostGitRemoteEnvSSH environment, StrictHostKeyChecking rejects
	// subSrv before any client key is offered.
	subCmd := exec.Command("git", "ls-remote", subSrv.RepoURL("other/sub.git"))
	subCmd.Env = env
	if err := subCmd.Run(); err == nil {
		t.Fatalf("expected fetch from unpinned submodule server to fail")
	}
	if offered := subSrv.OfferedKeys(); len(offered) != 0 {
		t.Errorf("submodule server must never be offered the project key, got %+v", offered)
	}
}

// Item (5) / §3.9.3 invariant 3: temp dir is removed after success, failure,
// and context cancellation (exec.CommandContext kill).
func TestHostGitRemoteEnvSSH_TempDirCleanedOnSuccessFailureAndCancel(t *testing.T) {
	requireSSHAndGit(t)

	bare := fakesshd.InitBareRepoWithCommit(t, nil)
	projectKey := fakesshd.GenerateEd25519Key(t)
	srv := fakesshd.New(t, fakesshd.Config{
		AuthorizedKeys: []ssh.PublicKey{projectKey.PublicKey},
		Repos:          map[string]string{"org/repo.git": bare},
	})
	remoteURL := srv.RepoURL("org/repo.git")
	ident := &SSHIdentity{
		PrivateKey: projectKey.PrivateKeyPEM,
		KnownHosts: []byte(srv.KnownHostsLine() + "\n"),
	}

	t.Run("success", func(t *testing.T) {
		var sshDir string
		func() {
			env, cleanup, err := HostGitRemoteEnvSSH(os.Environ(), remoteURL, ident)
			if err != nil {
				t.Fatalf("HostGitRemoteEnvSSH: %v", err)
			}
			defer cleanup()
			sshDir = extractSSHIdentityDir(t, env)
			cmd := exec.Command("git", "ls-remote", remoteURL)
			cmd.Env = env
			if out, err := cmd.CombinedOutput(); err != nil {
				t.Fatalf("git ls-remote failed: %v\n%s", err, string(out))
			}
		}()
		if _, err := os.Stat(sshDir); !errors.Is(err, os.ErrNotExist) {
			t.Errorf("temp dir %q still exists after success: %v", sshDir, err)
		}
	})

	t.Run("failure", func(t *testing.T) {
		var sshDir string
		func() {
			env, cleanup, err := HostGitRemoteEnvSSH(os.Environ(), remoteURL, ident)
			if err != nil {
				t.Fatalf("HostGitRemoteEnvSSH: %v", err)
			}
			defer cleanup()
			sshDir = extractSSHIdentityDir(t, env)
			cmd := exec.Command("git", "ls-remote", srv.RepoURL("org/missing.git"))
			cmd.Env = env
			if err := cmd.Run(); err == nil {
				t.Fatalf("expected missing repo to fail")
			}
		}()
		if _, err := os.Stat(sshDir); !errors.Is(err, os.ErrNotExist) {
			t.Errorf("temp dir %q still exists after failure: %v", sshDir, err)
		}
	})

	t.Run("context-cancel", func(t *testing.T) {
		var sshDir string
		func() {
			env, cleanup, err := HostGitRemoteEnvSSH(os.Environ(), remoteURL, ident)
			if err != nil {
				t.Fatalf("HostGitRemoteEnvSSH: %v", err)
			}
			defer cleanup()
			sshDir = extractSSHIdentityDir(t, env)

			ctx, cancel := context.WithCancel(context.Background())
			// Run a command under the SSH env and cancel its context while running.
			cmd := exec.CommandContext(ctx, "sh", "-c", "sleep 30")
			cmd.Env = env
			if err := cmd.Start(); err != nil {
				cancel()
				t.Fatalf("start command: %v", err)
			}
			cancel()
			if err := cmd.Wait(); err == nil {
				t.Errorf("expected canceled command to fail")
			}
		}()
		if _, err := os.Stat(sshDir); !errors.Is(err, os.ErrNotExist) {
			t.Errorf("temp dir %q still exists after context cancel: %v", sshDir, err)
		}
	})
}

// Item (6) / §3.9.3 invariant 3 & 4: private key bytes never appear in argv,
// env values, returned errors, or captured command logs.
func TestHostGitRemoteEnvSSH_NoKeyBytesLeaked(t *testing.T) {
	requireSSHAndGit(t)

	bare := fakesshd.InitBareRepoWithCommit(t, nil)
	projectKey := fakesshd.GenerateEd25519Key(t)
	srv := fakesshd.New(t, fakesshd.Config{
		AuthorizedKeys: nil, // force an auth failure to inspect error/stderr logs too
		Repos:          map[string]string{"org/repo.git": bare},
	})
	remoteURL := srv.RepoURL("org/repo.git")
	ident := &SSHIdentity{
		PrivateKey: projectKey.PrivateKeyPEM,
		KnownHosts: []byte(srv.KnownHostsLine() + "\n"),
	}

	// Pick the first non-header base64 line of the OpenSSH private key PEM.
	var keyBodyLine string
	for _, line := range strings.Split(string(projectKey.PrivateKeyPEM), "\n") {
		line = strings.TrimSpace(line)
		if line != "" && !strings.HasPrefix(line, "-----") {
			keyBodyLine = line
			break
		}
	}
	if len(keyBodyLine) < 16 {
		t.Fatalf("could not extract key body line from PEM")
	}

	env, cleanup, err := HostGitRemoteEnvSSH(os.Environ(), remoteURL, ident)
	if err != nil {
		t.Fatalf("HostGitRemoteEnvSSH: %v", err)
	}
	defer cleanup()

	// Check every env entry.
	for _, kv := range env {
		if strings.Contains(kv, keyBodyLine) || strings.Contains(kv, "BEGIN OPENSSH PRIVATE KEY") {
			t.Errorf("private key material leaked into env entry")
		}
	}

	// Run a failing git command and check argv, error text, and combined output.
	cmd := exec.Command("git", "ls-remote", remoteURL)
	cmd.Env = env
	for _, arg := range cmd.Args {
		if strings.Contains(arg, keyBodyLine) || strings.Contains(arg, "BEGIN OPENSSH PRIVATE KEY") {
			t.Errorf("private key material leaked into argv")
		}
	}
	out, runErr := cmd.CombinedOutput()
	if runErr == nil {
		t.Fatalf("expected auth failure")
	}
	if strings.Contains(runErr.Error(), keyBodyLine) || strings.Contains(runErr.Error(), "BEGIN OPENSSH PRIVATE KEY") {
		t.Errorf("private key material leaked into error")
	}
	if strings.Contains(string(out), keyBodyLine) || strings.Contains(string(out), "BEGIN OPENSSH PRIVATE KEY") {
		t.Errorf("private key material leaked into command output")
	}
}

func TestHostGitCommand_SSHRemoteCleanupOnCancelAndRedaction(t *testing.T) {
	requireSSHAndGit(t)
	runtimeDir := t.TempDir()
	t.Setenv("XDG_RUNTIME_DIR", runtimeDir)

	bare := fakesshd.InitBareRepoWithCommit(t, map[string]string{"README.md": "ok\n"})
	projectKey := fakesshd.GenerateEd25519Key(t)
	srv := fakesshd.New(t, fakesshd.Config{
		AuthorizedKeys: []ssh.PublicKey{projectKey.PublicKey},
		Repos:          map[string]string{"org/repo.git": bare},
	})
	remoteURL := srv.RepoURL("org/repo.git")
	ident := &SSHIdentity{
		PrivateKey: projectKey.PrivateKeyPEM,
		KnownHosts: []byte(srv.KnownHostsLine() + "\n"),
	}

	// HostGitRemote redaction never exposes SSH private key material.
	rem := NewHostGitRemoteSSH(remoteURL, ident)
	if strings.Contains(rem.String(), "BEGIN OPENSSH") {
		t.Fatalf("HostGitRemote.String leaked private key: %s", rem.String())
	}

	// CloneSharedWorkspaceHardened + PullSharedWorkspaceHardened succeed and leave no temp dirs.
	ws := filepath.Join(t.TempDir(), "ws")
	h := HostGitHardening{
		NoCredentialHelpers: true,
		SSHIdentity:         ident,
	}
	if err := CloneSharedWorkspaceHardened(ws, remoteURL, "main", "ignored-token", h); err != nil {
		t.Fatalf("CloneSharedWorkspaceHardened: %v", err)
	}
	entries, err := os.ReadDir(runtimeDir)
	if err != nil {
		t.Fatalf("ReadDir: %v", err)
	}
	for _, e := range entries {
		if strings.HasPrefix(e.Name(), "scion-ssh-") {
			t.Fatalf("leftover temp dir after clone: %s", e.Name())
		}
	}

	if _, err := PullSharedWorkspaceHardened(ws, remoteURL, "ignored-token", h); err != nil {
		t.Fatalf("PullSharedWorkspaceHardened: %v", err)
	}

	// Context cancel during HostGitCommand cleans up the SSH temp dir.
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	cmd, err := HostGitCommand(ctx, ws, HostGitOptions{
		Network: true,
		Remote:  NewHostGitRemoteSSH(remoteURL, ident),
	}, "fetch", "--no-tags", "--", remoteURL)
	if err == nil {
		defer cmd.Close()
		_, _ = cmd.CombinedOutput()
	}
	entries, err = os.ReadDir(runtimeDir)
	if err != nil {
		t.Fatalf("ReadDir: %v", err)
	}
	for _, e := range entries {
		if strings.HasPrefix(e.Name(), "scion-ssh-") {
			t.Fatalf("leftover temp dir after cancel: %s", e.Name())
		}
	}
}

func TestHostGitCommand_SSHAutoCleanupViaCombinedOutputOnly(t *testing.T) {
	requireSSHAndGit(t)
	runtimeDir := t.TempDir()
	t.Setenv("XDG_RUNTIME_DIR", runtimeDir)

	bare := fakesshd.InitBareRepoWithCommit(t, map[string]string{"README.md": "ok\n"})
	projectKey := fakesshd.GenerateEd25519Key(t)
	srv := fakesshd.New(t, fakesshd.Config{
		AuthorizedKeys: []ssh.PublicKey{projectKey.PublicKey},
		Repos:          map[string]string{"org/repo.git": bare},
	})
	remoteURL := srv.RepoURL("org/repo.git")
	ident := &SSHIdentity{
		PrivateKey: projectKey.PrivateKeyPEM,
		KnownHosts: []byte(srv.KnownHostsLine() + "\n"),
	}

	ws := filepath.Join(t.TempDir(), "ws")
	if err := CloneSharedWorkspaceHardened(ws, remoteURL, "main", "", HostGitHardening{
		NoCredentialHelpers: true,
		SSHIdentity:         ident,
	}); err != nil {
		t.Fatalf("CloneSharedWorkspaceHardened: %v", err)
	}

	// Build a HostGitCommand with SSH identity and call ONLY CombinedOutput()
	// (no explicit Close) to pin the automatic cleanup in HostGitCmd.after.
	cmd, err := HostGitCommand(context.Background(), ws, HostGitOptions{
		Network: true,
		Remote:  NewHostGitRemoteSSH(remoteURL, ident),
	}, "fetch", "--no-tags", "--", remoteURL)
	if err != nil {
		t.Fatalf("HostGitCommand: %v", err)
	}
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("CombinedOutput failed: %v\n%s", err, string(out))
	}

	entries, err := os.ReadDir(runtimeDir)
	if err != nil {
		t.Fatalf("ReadDir: %v", err)
	}
	for _, e := range entries {
		if strings.HasPrefix(e.Name(), "scion-ssh-") {
			t.Fatalf("leftover temp dir after CombinedOutput without Close: %s", e.Name())
		}
	}
}

func TestHostGitRemoteEnvSSH_DevShmPreferenceAndFallback(t *testing.T) {
	key := fakesshd.GenerateEd25519Key(t)
	ident := &SSHIdentity{
		PrivateKey: key.PrivateKeyPEM,
		KnownHosts: []byte("github.com ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAIOMqqnkVzrm0SdG6UOoqKLsabgH5C9okWi0dh2l9GKJl\n"),
	}

	origDevShm := devShmCandidateDir
	origIsTmpfs := isTmpfsDirFn
	t.Cleanup(func() {
		devShmCandidateDir = origDevShm
		isTmpfsDirFn = origIsTmpfs
	})

	t.Setenv("XDG_RUNTIME_DIR", "")

	t.Run("prefers-sticky-tmpfs-devshm", func(t *testing.T) {
		fakeShm := t.TempDir()
		if err := os.Chmod(fakeShm, 0o777|os.ModeSticky); err != nil {
			t.Fatalf("chmod sticky: %v", err)
		}
		devShmCandidateDir = fakeShm
		isTmpfsDirFn = func(dir string) bool { return dir == fakeShm }

		env, cleanup, err := HostGitRemoteEnvSSH(hostAuthEnv(), "git@github.com:org/repo.git", ident)
		if err != nil {
			t.Fatalf("HostGitRemoteEnvSSH: %v", err)
		}
		defer cleanup()

		sshDir := extractSSHIdentityDir(t, env)
		if filepath.Dir(sshDir) != fakeShm {
			t.Errorf("temp dir %q not under sticky tmpfs %q", sshDir, fakeShm)
		}
	})

	t.Run("skips-non-sticky-devshm", func(t *testing.T) {
		fakeShm := t.TempDir()
		if err := os.Chmod(fakeShm, 0o755); err != nil {
			t.Fatalf("chmod: %v", err)
		}
		devShmCandidateDir = fakeShm
		isTmpfsDirFn = func(string) bool { return true }

		env, cleanup, err := HostGitRemoteEnvSSH(hostAuthEnv(), "git@github.com:org/repo.git", ident)
		if err != nil {
			t.Fatalf("HostGitRemoteEnvSSH: %v", err)
		}
		defer cleanup()

		sshDir := extractSSHIdentityDir(t, env)
		if filepath.Dir(sshDir) == fakeShm {
			t.Errorf("should not use non-sticky dir %q", fakeShm)
		}
	})

	t.Run("skips-symlink-devshm", func(t *testing.T) {
		target := t.TempDir()
		if err := os.Chmod(target, 0o777|os.ModeSticky); err != nil {
			t.Fatalf("chmod sticky: %v", err)
		}
		link := filepath.Join(t.TempDir(), "shm-link")
		if err := os.Symlink(target, link); err != nil {
			t.Fatalf("symlink: %v", err)
		}
		devShmCandidateDir = link
		isTmpfsDirFn = func(string) bool { return true }

		env, cleanup, err := HostGitRemoteEnvSSH(hostAuthEnv(), "git@github.com:org/repo.git", ident)
		if err != nil {
			t.Fatalf("HostGitRemoteEnvSSH: %v", err)
		}
		defer cleanup()

		sshDir := extractSSHIdentityDir(t, env)
		if filepath.Dir(sshDir) == link || filepath.Dir(sshDir) == target {
			t.Errorf("should not follow symlinked /dev/shm %q", sshDir)
		}
	})

	t.Run("skips-non-tmpfs-devshm", func(t *testing.T) {
		fakeShm := t.TempDir()
		if err := os.Chmod(fakeShm, 0o777|os.ModeSticky); err != nil {
			t.Fatalf("chmod sticky: %v", err)
		}
		devShmCandidateDir = fakeShm
		isTmpfsDirFn = func(string) bool { return false }

		env, cleanup, err := HostGitRemoteEnvSSH(hostAuthEnv(), "git@github.com:org/repo.git", ident)
		if err != nil {
			t.Fatalf("HostGitRemoteEnvSSH: %v", err)
		}
		defer cleanup()

		sshDir := extractSSHIdentityDir(t, env)
		if filepath.Dir(sshDir) == fakeShm {
			t.Errorf("should not use non-tmpfs dir %q", fakeShm)
		}
	})
}

func TestSweepStaleHostGitSSHDirs(t *testing.T) {
	root := t.TempDir()
	now := time.Now()
	staleTime := now.Add(-15 * time.Minute)
	freshTime := now.Add(-30 * time.Second)

	// 1. Stale 0700 dir owned by current uid -> MUST be removed.
	staleDir := filepath.Join(root, "scion-ssh-stale1")
	if err := os.Mkdir(staleDir, 0o700); err != nil {
		t.Fatalf("mkdir stale: %v", err)
	}
	if err := os.WriteFile(filepath.Join(staleDir, "id"), []byte("dummy"), 0o600); err != nil {
		t.Fatalf("write dummy id: %v", err)
	}
	if err := os.Chtimes(staleDir, staleTime, staleTime); err != nil {
		t.Fatalf("chtimes stale: %v", err)
	}

	// 2. Fresh 0700 dir -> MUST be preserved.
	freshDir := filepath.Join(root, "scion-ssh-fresh1")
	if err := os.Mkdir(freshDir, 0o700); err != nil {
		t.Fatalf("mkdir fresh: %v", err)
	}
	if err := os.Chtimes(freshDir, freshTime, freshTime); err != nil {
		t.Fatalf("chtimes fresh: %v", err)
	}

	// 3. Symlink named scion-ssh-* pointing to a real 0700 dir -> neither symlink nor target touched.
	victimDir := t.TempDir()
	if err := os.Chmod(victimDir, 0o700); err != nil {
		t.Fatalf("chmod victim: %v", err)
	}
	symlinkPath := filepath.Join(root, "scion-ssh-symlink")
	if err := os.Symlink(victimDir, symlinkPath); err != nil {
		t.Fatalf("symlink: %v", err)
	}

	// 4. Stale dir with non-0700 mode (0755) -> MUST be preserved.
	wideDir := filepath.Join(root, "scion-ssh-wide")
	if err := os.Mkdir(wideDir, 0o755); err != nil {
		t.Fatalf("mkdir wide: %v", err)
	}
	if err := os.Chmod(wideDir, 0o755); err != nil {
		t.Fatalf("chmod wide: %v", err)
	}
	if err := os.Chtimes(wideDir, staleTime, staleTime); err != nil {
		t.Fatalf("chtimes wide: %v", err)
	}

	// 5. Stale regular file with scion-ssh- prefix -> MUST be preserved.
	regFile := filepath.Join(root, "scion-ssh-file")
	if err := os.WriteFile(regFile, []byte("x"), 0o600); err != nil {
		t.Fatalf("write file: %v", err)
	}
	if err := os.Chtimes(regFile, staleTime, staleTime); err != nil {
		t.Fatalf("chtimes file: %v", err)
	}

	// 6. Unrelated stale 0700 dir -> MUST be preserved.
	otherDir := filepath.Join(root, "other-dir")
	if err := os.Mkdir(otherDir, 0o700); err != nil {
		t.Fatalf("mkdir other: %v", err)
	}
	if err := os.Chtimes(otherDir, staleTime, staleTime); err != nil {
		t.Fatalf("chtimes other: %v", err)
	}

	// First pass with a DIFFERENT uid must remove nothing.
	otherUID := uint32(os.Getuid()) + 1
	removed, failed := sweepStaleSSHDirsInRoots([]string{root, root}, 5*time.Minute, now, otherUID)
	if removed != 0 || failed != 0 {
		t.Fatalf("other-uid sweep = (%d, %d), want (0, 0)", removed, failed)
	}
	if _, err := os.Lstat(staleDir); err != nil {
		t.Fatalf("other-uid sweep removed staleDir: %v", err)
	}

	// Second pass with current uid removes ONLY staleDir.
	removed, failed = sweepStaleSSHDirsInRoots([]string{root, root}, 5*time.Minute, now, uint32(os.Getuid()))
	if removed != 1 || failed != 0 {
		t.Fatalf("current-uid sweep = (%d, %d), want (1, 0)", removed, failed)
	}
	if _, err := os.Lstat(staleDir); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("staleDir should have been removed: err=%v", err)
	}
	for _, keep := range []string{freshDir, symlinkPath, victimDir, wideDir, regFile, otherDir} {
		if _, err := os.Lstat(keep); err != nil {
			t.Errorf("expected %q to be preserved, got err=%v", keep, err)
		}
	}
}

func TestWriteHostTmpfsGitSSHDir_StrictTmpfsAndSweep(t *testing.T) {
	origDevShm := devShmCandidateDir
	origIsTmpfs := isTmpfsDirFn
	t.Cleanup(func() {
		devShmCandidateDir = origDevShm
		isTmpfsDirFn = origIsTmpfs
	})

	keyPEM := "-----BEGIN OPENSSH PRIVATE KEY-----\ntest-key\n-----END OPENSSH PRIVATE KEY-----\n"
	kh := "github.com ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAITest\n"
	remote := "git@github.com:org/repo.git"

	t.Run("fails_closed_when_no_tmpfs_available", func(t *testing.T) {
		nonTmpfs := t.TempDir()
		t.Setenv("XDG_RUNTIME_DIR", nonTmpfs)
		devShmCandidateDir = t.TempDir()
		isTmpfsDirFn = func(string) bool { return false }

		dir, err := WriteHostTmpfsGitSSHDir(keyPEM, kh, remote)
		if !errors.Is(err, ErrNoHostTmpfs) {
			t.Fatalf("err = %v, want ErrNoHostTmpfs (dir=%q)", err, dir)
		}
		if entries, _ := os.ReadDir(nonTmpfs); len(entries) != 0 {
			t.Errorf("expected nothing written to non-tmpfs XDG_RUNTIME_DIR, got %d entries", len(entries))
		}
	})

	t.Run("writes_to_verified_tmpfs_and_covered_by_sweep", func(t *testing.T) {
		tmpfsRoot := t.TempDir()
		t.Setenv("XDG_RUNTIME_DIR", tmpfsRoot)
		devShmCandidateDir = ""
		isTmpfsDirFn = func(p string) bool { return filepath.Clean(p) == filepath.Clean(tmpfsRoot) }

		dir, err := WriteHostTmpfsGitSSHDir(keyPEM, kh, remote)
		if err != nil {
			t.Fatalf("WriteHostTmpfsGitSSHDir: %v", err)
		}
		if !strings.HasPrefix(filepath.Base(dir), containerSSHStageDirPrefix) {
			t.Errorf("base dir = %q, want prefix %q", filepath.Base(dir), containerSSHStageDirPrefix)
		}
		idInfo, err := os.Stat(filepath.Join(dir, "id"))
		if err != nil || idInfo.Mode().Perm() != 0o400 {
			t.Fatalf("id stat = (%v, %v), want perm 0400", idInfo, err)
		}
		khInfo, err := os.Stat(filepath.Join(dir, "known_hosts"))
		if err != nil || khInfo.Mode().Perm() != 0o444 {
			t.Fatalf("known_hosts stat = (%v, %v), want perm 0444", khInfo, err)
		}
		remInfo, err := os.Stat(filepath.Join(dir, "remote"))
		if err != nil || remInfo.Mode().Perm() != 0o444 {
			t.Fatalf("remote stat = (%v, %v), want perm 0444", remInfo, err)
		}

		// Age the directory and confirm SweepStaleHostGitSSHDirs covers it.
		oldTime := time.Now().Add(-10 * time.Minute)
		if err := os.Chtimes(dir, oldTime, oldTime); err != nil {
			t.Fatalf("chtimes: %v", err)
		}
		removed, failed := sweepStaleSSHDirsInRoots([]string{tmpfsRoot}, 5*time.Minute, time.Now(), uint32(os.Getuid()))
		if removed != 1 || failed != 0 {
			t.Fatalf("sweep = (%d, %d), want (1, 0)", removed, failed)
		}
		if _, err := os.Lstat(dir); !errors.Is(err, os.ErrNotExist) {
			t.Errorf("expected swept dir to be removed, got err=%v", err)
		}
	})
}

func TestRemoveHostTmpfsGitSSHDir_Guards(t *testing.T) {
	// Locate a real tmpfs root on the host so the production statfs check runs
	// unmocked. Skip cleanly where no tmpfs is available.
	var tmpfsBase string
	for _, candidate := range []string{os.Getenv("XDG_RUNTIME_DIR"), "/dev/shm"} {
		if candidate != "" && isRealTmpfsDir(candidate) {
			tmpfsBase = candidate
			break
		}
	}
	if tmpfsBase == "" {
		t.Skip("no host tmpfs directory available")
	}

	tmpfsSandbox, err := os.MkdirTemp(tmpfsBase, "scion-remove-guard-test-")
	if err != nil {
		t.Fatalf("MkdirTemp in %s: %v", tmpfsBase, err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(tmpfsSandbox) })

	nonTmpfsRoot := t.TempDir()

	type testCase struct {
		name         string
		setup        func(t *testing.T) (argPath string, checkPaths []string)
		expectRemove bool
	}

	cases := []testCase{
		{
			name: "dir_without_prefix_survives",
			setup: func(t *testing.T) (string, []string) {
				d := filepath.Join(tmpfsSandbox, "other-dir-0700")
				if err := os.Mkdir(d, 0o700); err != nil {
					t.Fatalf("mkdir: %v", err)
				}
				return d, []string{d}
			},
			expectRemove: false,
		},
		{
			name: "prefixed_symlink_to_victim_dir_both_survive",
			setup: func(t *testing.T) (string, []string) {
				victim := filepath.Join(tmpfsSandbox, "victim-dir")
				if err := os.Mkdir(victim, 0o700); err != nil {
					t.Fatalf("mkdir victim: %v", err)
				}
				if err := os.WriteFile(filepath.Join(victim, "keep.txt"), []byte("keep"), 0o600); err != nil {
					t.Fatalf("write victim file: %v", err)
				}
				link := filepath.Join(tmpfsSandbox, containerSSHStageDirPrefix+"symlink")
				if err := os.Symlink(victim, link); err != nil {
					t.Fatalf("symlink: %v", err)
				}
				return link, []string{link, victim, filepath.Join(victim, "keep.txt")}
			},
			expectRemove: false,
		},
		{
			name: "dir_mode_0755_survives",
			setup: func(t *testing.T) (string, []string) {
				d := filepath.Join(tmpfsSandbox, containerSSHStageDirPrefix+"wide-0755")
				if err := os.Mkdir(d, 0o755); err != nil {
					t.Fatalf("mkdir: %v", err)
				}
				if err := os.Chmod(d, 0o755); err != nil {
					t.Fatalf("chmod: %v", err)
				}
				return d, []string{d}
			},
			expectRemove: false,
		},
		{
			name: "non_tmpfs_dir_survives",
			setup: func(t *testing.T) (string, []string) {
				if isTmpfsDirFn(nonTmpfsRoot) {
					t.Skip("temp dir is on tmpfs; cannot test non-tmpfs rejection without a non-tmpfs mount")
				}
				d := filepath.Join(nonTmpfsRoot, containerSSHStageDirPrefix+"disk")
				if err := os.Mkdir(d, 0o700); err != nil {
					t.Fatalf("mkdir: %v", err)
				}
				return d, []string{d}
			},
			expectRemove: false,
		},
		{
			name: "dotdot_traversal_survives",
			setup: func(t *testing.T) (string, []string) {
				victim := filepath.Join(tmpfsSandbox, "traversal-victim")
				if err := os.Mkdir(victim, 0o700); err != nil {
					t.Fatalf("mkdir victim: %v", err)
				}
				// Uncleaned path with a prefixed segment followed by ../victim.
				arg := tmpfsSandbox + "/" + containerSSHStageDirPrefix + "x/../traversal-victim"
				return arg, []string{victim}
			},
			expectRemove: false,
		},
		{
			name: "valid_staging_dir_removed",
			setup: func(t *testing.T) (string, []string) {
				d := filepath.Join(tmpfsSandbox, containerSSHStageDirPrefix+"valid")
				if err := os.Mkdir(d, 0o700); err != nil {
					t.Fatalf("mkdir: %v", err)
				}
				if err := os.WriteFile(filepath.Join(d, "id"), []byte("dummy"), 0o400); err != nil {
					t.Fatalf("write id: %v", err)
				}
				return d, []string{d}
			},
			expectRemove: true,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			argPath, checkPaths := tc.setup(t)
			RemoveHostTmpfsGitSSHDir(argPath)
			for _, p := range checkPaths {
				_, err := os.Lstat(p)
				if tc.expectRemove {
					if !errors.Is(err, os.ErrNotExist) {
						t.Errorf("expected %q to be removed, got Lstat err=%v", p, err)
					}
				} else {
					if err != nil {
						t.Errorf("expected %q to survive RemoveHostTmpfsGitSSHDir(%q), got Lstat err=%v", p, argPath, err)
					}
				}
			}
		})
	}
}
