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

package stagedsecrets

import (
	"encoding/base64"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

func TestWriteGitSSH_FilesModesAndMemoryOnly(t *testing.T) {
	keyBody := "-----BEGIN OPENSSH PRIVATE KEY-----\ntest-key-material-do-not-leak\n-----END OPENSSH PRIVATE KEY-----"
	khBody := "github.com ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAITestHostKey"
	remote := "git@github.com:org/repo.git"

	g := &GitSSH{
		Key:        base64.StdEncoding.EncodeToString([]byte(keyBody)),
		KnownHosts: base64.StdEncoding.EncodeToString([]byte(khBody)),
		Remote:     remote,
	}

	t.Run("writes_expected_files_and_modes", func(t *testing.T) {
		defer SetCheckRootTmpfsForTest(func(string) error { return nil })()

		root := t.TempDir()
		dir := filepath.Join(root, "harness-secrets", "git-ssh")

		if err := writeGitSSHAs(root, dir, g, os.Getuid(), os.Getgid()); err != nil {
			t.Fatalf("writeGitSSHAs failed: %v", err)
		}

		// Directory mode 0700
		di, err := os.Stat(dir)
		if err != nil {
			t.Fatalf("stat dir: %v", err)
		}
		if got := di.Mode().Perm(); got != 0o700 {
			t.Errorf("dir perm = %04o, want 0700", got)
		}

		// id mode 0400 with trailing newline
		idPath := filepath.Join(dir, GitSSHKeyFile)
		idInfo, err := os.Stat(idPath)
		if err != nil {
			t.Fatalf("stat id: %v", err)
		}
		if got := idInfo.Mode().Perm(); got != 0o400 {
			t.Errorf("id perm = %04o, want 0400", got)
		}
		idBytes, err := os.ReadFile(idPath)
		if err != nil {
			t.Fatalf("read id: %v", err)
		}
		if string(idBytes) != keyBody+"\n" {
			t.Errorf("id content mismatch (len=%d)", len(idBytes))
		}

		// known_hosts mode 0444 with trailing newline
		khPath := filepath.Join(dir, GitSSHKnownHostsFile)
		khInfo, err := os.Stat(khPath)
		if err != nil {
			t.Fatalf("stat known_hosts: %v", err)
		}
		if got := khInfo.Mode().Perm(); got != 0o444 {
			t.Errorf("known_hosts perm = %04o, want 0444", got)
		}
		khBytes, err := os.ReadFile(khPath)
		if err != nil {
			t.Fatalf("read known_hosts: %v", err)
		}
		if string(khBytes) != khBody+"\n" {
			t.Errorf("known_hosts content = %q, want %q", string(khBytes), khBody+"\n")
		}

		// remote mode 0444
		remPath := filepath.Join(dir, GitSSHRemoteFile)
		remInfo, err := os.Stat(remPath)
		if err != nil {
			t.Fatalf("stat remote: %v", err)
		}
		if got := remInfo.Mode().Perm(); got != 0o444 {
			t.Errorf("remote perm = %04o, want 0444", got)
		}
		remBytes, err := os.ReadFile(remPath)
		if err != nil {
			t.Fatalf("read remote: %v", err)
		}
		if string(remBytes) != remote+"\n" {
			t.Errorf("remote content = %q, want %q", string(remBytes), remote+"\n")
		}
	})

	t.Run("refuses_non_tmpfs_root", func(t *testing.T) {
		root := t.TempDir()
		if runtime.GOOS == "linux" && checkRootIsTmpfs(root) == nil {
			t.Skip("t.TempDir() is already mounted on tmpfs in this environment")
		}
		dir := filepath.Join(root, "harness-secrets", "git-ssh")
		err := writeGitSSHAs(root, dir, g, os.Getuid(), os.Getgid())
		if !errors.Is(err, ErrNonTmpfsGitSSHRoot) {
			t.Fatalf("err = %v, want ErrNonTmpfsGitSSHRoot", err)
		}
		entries, _ := os.ReadDir(root)
		if len(entries) != 0 {
			t.Errorf("expected nothing written to non-tmpfs root, got %d entries", len(entries))
		}
	})

	t.Run("empty_dir_refuses_with_ErrNoHarnessSecretsDir", func(t *testing.T) {
		root := t.TempDir()
		err := writeGitSSHAs(root, "", g, os.Getuid(), os.Getgid())
		if !errors.Is(err, ErrNoHarnessSecretsDir) {
			t.Fatalf("err = %v, want ErrNoHarnessSecretsDir", err)
		}
		entries, _ := os.ReadDir(root)
		if len(entries) != 0 {
			t.Errorf("expected nothing written to root, got %d entries", len(entries))
		}
	})

	t.Run("dir_outside_root_refused", func(t *testing.T) {
		defer SetCheckRootTmpfsForTest(func(string) error { return nil })()
		root := t.TempDir()
		outside := filepath.Join(t.TempDir(), "git-ssh")
		err := writeGitSSHAs(root, outside, g, os.Getuid(), os.Getgid())
		if err == nil {
			t.Fatal("expected error when dir is outside root")
		}
		if _, statErr := os.Stat(outside); !errors.Is(statErr, os.ErrNotExist) {
			t.Errorf("expected nothing written outside root, stat err = %v", statErr)
		}
	})

	t.Run("nil_git_ssh_is_noop_even_without_dir", func(t *testing.T) {
		if err := writeGitSSHAs(t.TempDir(), "", nil, os.Getuid(), os.Getgid()); err != nil {
			t.Fatalf("nil GitSSH should be no-op, got: %v", err)
		}
	})

	t.Run("string_redacts_key_material", func(t *testing.T) {
		for _, formatted := range []string{g.String(), g.GoString()} {
			if strings.Contains(formatted, "test-key-material") || strings.Contains(formatted, g.Key) {
				t.Errorf("formatted string leaked key material: %s", formatted)
			}
		}
	})
}
