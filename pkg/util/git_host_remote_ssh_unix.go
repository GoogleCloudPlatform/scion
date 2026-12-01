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
	"bytes"
	"fmt"
	"os"
	"path/filepath"
	"sync"

	"github.com/GoogleCloudPlatform/scion/pkg/util/privatefs"
)

// writeHostGitSSHFiles creates an ephemeral 0700 directory under the preferred
// private runtime directory ($XDG_RUNTIME_DIR when available and writable,
// otherwise os.TempDir) and writes the private key and known_hosts files with
// mode 0600 and O_EXCL via privatefs.
func writeHostGitSSHFiles(ident *SSHIdentity) (idPath, khPath string, cleanup func(), err error) {
	dir, err := createPrivateSSHRuntimeDir()
	if err != nil {
		return "", "", noopSSHCleanup, fmt.Errorf("host-side ssh git: create temp dir: %w", err)
	}

	var once sync.Once
	rmDir := func() {
		once.Do(func() {
			_ = os.RemoveAll(dir)
		})
	}

	tree, err := privatefs.OpenTree(dir, privatefs.TreeOptions{})
	if err != nil {
		rmDir()
		return "", "", noopSSHCleanup, fmt.Errorf("host-side ssh git: open private dir: %w", err)
	}
	defer func() { _ = tree.Close() }()

	if err := writePrivateFileExcl(tree, "id", ensureTrailingNewline(ident.PrivateKey)); err != nil {
		rmDir()
		return "", "", noopSSHCleanup, fmt.Errorf("host-side ssh git: write identity file: %w", err)
	}
	if err := writePrivateFileExcl(tree, "kh", ensureTrailingNewline(ident.KnownHosts)); err != nil {
		rmDir()
		return "", "", noopSSHCleanup, fmt.Errorf("host-side ssh git: write known_hosts file: %w", err)
	}

	return filepath.Join(dir, "id"), filepath.Join(dir, "kh"), rmDir, nil
}

// createPrivateSSHRuntimeDir creates a 0700 temp dir preferring
// $XDG_RUNTIME_DIR (typically tmpfs) and falling back to os.TempDir().
func createPrivateSSHRuntimeDir() (string, error) {
	if runtimeDir := os.Getenv("XDG_RUNTIME_DIR"); runtimeDir != "" {
		if fi, err := os.Stat(runtimeDir); err == nil && fi.IsDir() {
			if dir, err := os.MkdirTemp(runtimeDir, "scion-ssh-"); err == nil {
				return dir, nil
			}
		}
	}
	return os.MkdirTemp("", "scion-ssh-")
}

func writePrivateFileExcl(tree *privatefs.Tree, name string, data []byte) error {
	f, err := tree.Create(name, true, privatefs.Private)
	if err != nil {
		return err
	}
	if _, err := f.Write(data); err != nil {
		_ = f.Close()
		return err
	}
	return f.Close()
}

func ensureTrailingNewline(b []byte) []byte {
	if len(b) == 0 || bytes.HasSuffix(b, []byte("\n")) {
		return b
	}
	out := make([]byte, len(b)+1)
	copy(out, b)
	out[len(b)] = '\n'
	return out
}
