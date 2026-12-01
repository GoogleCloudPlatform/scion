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

package fakesshd

import (
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"testing"

	"golang.org/x/crypto/ssh"
)

func TestServer_CloneAndPush(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git binary not available")
	}
	if _, err := exec.LookPath("ssh"); err != nil {
		t.Skip("ssh binary not available")
	}

	bare := InitBareRepoWithCommit(t, map[string]string{"hello.txt": "world\n"})
	clientKey := GenerateEd25519Key(t)
	wrongKey := GenerateEd25519Key(t)

	srv := New(t, Config{
		AuthorizedKeys: []ssh.PublicKey{clientKey.PublicKey},
		Repos:          map[string]string{"org/repo.git": bare},
	})

	dir := t.TempDir()
	keyPath := filepath.Join(dir, "id")
	khPath := filepath.Join(dir, "kh")
	if err := os.WriteFile(keyPath, clientKey.PrivateKeyPEM, 0o600); err != nil {
		t.Fatalf("write key: %v", err)
	}
	if err := os.WriteFile(khPath, []byte(srv.KnownHostsLine()+"\n"), 0o600); err != nil {
		t.Fatalf("write kh: %v", err)
	}

	sshCmd := "ssh -F " + os.DevNull +
		" -o BatchMode=yes -o IdentityAgent=none -o IdentitiesOnly=yes" +
		" -o IdentityFile='" + keyPath + "'" +
		" -o StrictHostKeyChecking=yes -o UserKnownHostsFile='" + khPath + "'" +
		" -o GlobalKnownHostsFile=" + os.DevNull

	// Clone (git-upload-pack)
	dest := filepath.Join(dir, "clone")
	cmd := exec.Command("git", "clone", srv.RepoURL("org/repo.git"), dest)
	cmd.Env = append(os.Environ(), "GIT_SSH_COMMAND="+sshCmd, "GIT_TERMINAL_PROMPT=0")
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("git clone failed: %v\n%s", err, string(out))
	}
	data, err := os.ReadFile(filepath.Join(dest, "hello.txt"))
	if err != nil || string(data) != "world\n" {
		t.Fatalf("cloned file = %q, err=%v", string(data), err)
	}
	if fps := srv.OfferedFingerprints(); !slices.Equal(fps, []string{clientKey.Fingerprint}) {
		t.Fatalf("offered fingerprints = %v, want [%s]", fps, clientKey.Fingerprint)
	}

	// Push (git-receive-pack)
	runGit(t, dest, "config", "user.email", "test@scion.local")
	runGit(t, dest, "config", "user.name", "Scion Test")
	if err := os.WriteFile(filepath.Join(dest, "pushed.txt"), []byte("ok\n"), 0o644); err != nil {
		t.Fatalf("write pushed.txt: %v", err)
	}
	runGit(t, dest, "add", "pushed.txt")
	runGit(t, dest, "commit", "-m", "push test")
	pushCmd := exec.Command("git", "-C", dest, "push", "origin", "main")
	pushCmd.Env = append(os.Environ(), "GIT_SSH_COMMAND="+sshCmd, "GIT_TERMINAL_PROMPT=0")
	if out, err := pushCmd.CombinedOutput(); err != nil {
		t.Fatalf("git push failed: %v\n%s", err, string(out))
	}

	// Unauthorized key is recorded as rejected.
	srv.ResetOfferedKeys()
	wrongKeyPath := filepath.Join(dir, "wrong")
	if err := os.WriteFile(wrongKeyPath, wrongKey.PrivateKeyPEM, 0o600); err != nil {
		t.Fatalf("write wrong key: %v", err)
	}
	wrongSSHCmd := "ssh -F " + os.DevNull +
		" -o BatchMode=yes -o IdentityAgent=none -o IdentitiesOnly=yes" +
		" -o IdentityFile='" + wrongKeyPath + "'" +
		" -o StrictHostKeyChecking=yes -o UserKnownHostsFile='" + khPath + "'" +
		" -o GlobalKnownHostsFile=" + os.DevNull
	badCmd := exec.Command("git", "ls-remote", srv.RepoURL("org/repo.git"))
	badCmd.Env = append(os.Environ(), "GIT_SSH_COMMAND="+wrongSSHCmd, "GIT_TERMINAL_PROMPT=0")
	if err := badCmd.Run(); err == nil {
		t.Fatalf("expected unauthorized key to fail")
	}
	offered := srv.OfferedKeys()
	if len(offered) == 0 || offered[0].Fingerprint != wrongKey.Fingerprint || offered[0].Accepted {
		t.Fatalf("unexpected offered log for rejected key: %+v", offered)
	}
}
