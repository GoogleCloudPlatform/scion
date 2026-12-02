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

package stagedsecrets

import (
	"bytes"
	"encoding/base64"
	"errors"
	"fmt"
	"path/filepath"
	"strings"

	"github.com/GoogleCloudPlatform/scion/pkg/sciontool/dirfd"
)

const (
	// GitSSHDirEnv names the in-memory directory where project SSH git
	// key material (id, known_hosts, remote) is staged inside the container.
	// Reserved so user/template/secret env cannot spoof it.
	GitSSHDirEnv = "SCION_GIT_SSH_DIR"

	// GitSSHSourceDirEnv names the read-only host-tmpfs bind-mount path inside
	// Docker/Podman containers from which sciontool init copies key material
	// into the container's in-memory tmpfs (SCION_GIT_SSH_DIR). Reserved so
	// user/template/secret env cannot spoof it.
	GitSSHSourceDirEnv = "SCION_GIT_SSH_SOURCE_DIR"

	// GitSSHKeyFile is the staged OpenSSH private key file name (mode 0400).
	GitSSHKeyFile = "id"
	// GitSSHKnownHostsFile is the staged pinned known_hosts file name (mode 0444).
	GitSSHKnownHostsFile = "known_hosts"
	// GitSSHRemoteFile is the staged bound project remote file name (mode 0444).
	GitSSHRemoteFile = "remote"
)

// ErrNonTmpfsGitSSHRoot is returned by WriteGitSSH when root does not reside
// on a memory-backed tmpfs or ramfs filesystem.
var ErrNonTmpfsGitSSHRoot = errors.New("git ssh staging root is not a memory-backed tmpfs/ramfs filesystem")

// Overridable in tests whose TempDir is not on tmpfs.
var checkRootTmpfsFn = checkRootIsTmpfs

// SetCheckRootTmpfsForTest overrides the tmpfs root check in tests and returns
// a restore function. For tests only.
func SetCheckRootTmpfsForTest(fn func(string) error) func() {
	prev := checkRootTmpfsFn
	checkRootTmpfsFn = fn
	return func() { checkRootTmpfsFn = prev }
}

// GitSSH carries a project's SSH git key material in the staged blob
// (design §3.9.4, D10(a)). Key and KnownHosts are base64-encoded.
// Remote is the bound project git remote URL (non-secret).
type GitSSH struct {
	Key        string `json:"key"`
	KnownHosts string `json:"known_hosts"`
	Remote     string `json:"remote,omitempty"`
}

// String withholds key and known_hosts contents so formatting never leaks material.
func (g GitSSH) String() string {
	return fmt.Sprintf("stagedsecrets.GitSSH{key:%t known_hosts:%t remote:%t}",
		g.Key != "", g.KnownHosts != "", g.Remote != "")
}

// GoString is String, for %#v.
func (g GitSSH) GoString() string { return g.String() }

// WriteGitSSH writes g into dir (an in-memory directory strictly below root,
// e.g. /run/scion/mem/harness-secrets/git-ssh). Nothing is written when g is
// nil. With a non-nil g and an empty dir, it fails with ErrNoHarnessSecretsDir
// rather than falling back to non-memory storage.
//
// dir is created component by component below root without following a link
// (dirfd.EnsureDirNoFollowUnderRoot), mode 0700, owned by workload uid:gid
// when init runs as root. id is written 0400, known_hosts 0444, and remote
// (when non-empty) 0444 through the no-follow leaf writer, refusing symlinks
// or non-regular entries. Errors name the step and file name only, never key
// material.
func WriteGitSSH(root, dir string, g *GitSSH) error {
	uid, gid := workloadIDs()
	return writeGitSSHAs(root, dir, g, uid, gid)
}

func writeGitSSHAs(root, dir string, g *GitSSH, uid, gid int) error {
	if g == nil {
		return nil
	}
	if dir == "" {
		return ErrNoHarnessSecretsDir
	}
	if err := checkBelowRoot(root, dir); err != nil {
		return err
	}
	if err := checkRootTmpfsFn(root); err != nil {
		return err
	}
	keyData, err := base64.StdEncoding.DecodeString(g.Key)
	if err != nil {
		return fmt.Errorf("failed to base64-decode git ssh %s", GitSSHKeyFile)
	}
	if len(bytes.TrimSpace(keyData)) == 0 {
		return fmt.Errorf("git ssh %s is empty", GitSSHKeyFile)
	}
	khData, err := base64.StdEncoding.DecodeString(g.KnownHosts)
	if err != nil {
		return fmt.Errorf("failed to base64-decode git ssh %s", GitSSHKnownHostsFile)
	}
	if len(bytes.TrimSpace(khData)) == 0 {
		return fmt.Errorf("git ssh %s is empty", GitSSHKnownHostsFile)
	}
	keyData = ensureNewline(keyData)
	khData = ensureNewline(khData)

	dirFd, under, err := dirfd.EnsureDirNoFollowUnderRoot(root, dir, 0o700, uid, gid)
	if err != nil {
		return fmt.Errorf("failed to create the git ssh directory: %w", err)
	}
	defer func() { _ = dirfd.Close(dirFd) }()
	if !under {
		return fmt.Errorf("git ssh directory %s is not below %s", dir, root)
	}

	if err := dirfd.WriteAtNoFollowWithChown(dirFd, GitSSHKeyFile, filepath.Join(dir, GitSSHKeyFile), keyData, 0o400, uid, gid, dirfd.RefuseSymlink, dirfd.Fchown); err != nil {
		return fmt.Errorf("failed to write git ssh %s: %w", GitSSHKeyFile, err)
	}
	if err := dirfd.WriteAtNoFollowWithChown(dirFd, GitSSHKnownHostsFile, filepath.Join(dir, GitSSHKnownHostsFile), khData, 0o444, uid, gid, dirfd.RefuseSymlink, dirfd.Fchown); err != nil {
		return fmt.Errorf("failed to write git ssh %s: %w", GitSSHKnownHostsFile, err)
	}
	if remote := strings.TrimSpace(g.Remote); remote != "" {
		if err := dirfd.WriteAtNoFollowWithChown(dirFd, GitSSHRemoteFile, filepath.Join(dir, GitSSHRemoteFile), []byte(remote+"\n"), 0o444, uid, gid, dirfd.RefuseSymlink, dirfd.Fchown); err != nil {
			return fmt.Errorf("failed to write git ssh %s: %w", GitSSHRemoteFile, err)
		}
	}
	return nil
}

func ensureNewline(b []byte) []byte {
	if len(b) == 0 || b[len(b)-1] == '\n' {
		return b
	}
	out := make([]byte, len(b)+1)
	copy(out, b)
	out[len(b)] = '\n'
	return out
}
