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
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/GoogleCloudPlatform/scion/pkg/sciontool/dirfd"
)

const (
	// EnvSecretsDirEnv names the container mount path of the host-staged
	// directory carrying EnvSecretsFile for local container runtimes (Docker,
	// Podman, Apple Container). It carries only the fixed mount path (never a
	// secret value) and is reserved so no caller or secret may supply it.
	// sciontool init reads and immediately unlinks EnvSecretsFile, unsets this
	// variable, and injects the entries only into the harness process.
	EnvSecretsDirEnv = "SCION_STAGED_ENV_DIR"

	// EnvSecretsFile is the JSON file inside EnvSecretsDirEnv carrying
	// environment-type resolved secrets.
	EnvSecretsFile = "env-secrets.json"

	// HostEnvSecretsDirPrefix is the directory name prefix used by
	// StageHostEnvSecretsDir and verified by RemoveHostEnvSecretsDir.
	HostEnvSecretsDirPrefix = "scion-env-secrets-"

	// maxEnvSecretsFileBytes bounds EnvSecretsFile on both write (broker side)
	// and read (sciontool init side).
	maxEnvSecretsFileBytes = 512 * 1024
)

// envSecretsPayload is the JSON schema written to EnvSecretsFile.
type envSecretsPayload struct {
	Env map[string]string `json:"env"`
}

// devShmDir is the Linux shared-memory tmpfs candidate directory; overridable
// in tests.
var devShmDir = "/dev/shm"

// StageHostEnvSecretsDir creates a fresh 0700 host directory (preferring a
// memory-backed tmpfs at $XDG_RUNTIME_DIR or sticky /dev/shm, falling back to
// os.TempDir() on platforms without host tmpfs such as macOS) and writes
// EnvSecretsFile (mode 0600, O_CREAT|O_EXCL|O_NOFOLLOW) containing env.
// Returned paths are canonicalized (symlinks resolved) so callers and
// dirfd.OpenDirNoFollow never encounter ELOOP on platforms with symlinked temp
// ancestors (such as macOS /var -> /private/var or /tmp -> /private/tmp).
// Returns "" and nil error when env is empty. Errors never include secret
// values.
func StageHostEnvSecretsDir(env map[string]string) (string, error) {
	if len(env) == 0 {
		return "", nil
	}
	dir, err := createHostEnvSecretsDir()
	if err != nil {
		return "", fmt.Errorf("failed to create host env secrets staging directory: %w", err)
	}
	if err := WriteEnvSecretsFile(dir, env); err != nil {
		_ = os.RemoveAll(dir)
		return "", err
	}
	return dir, nil
}

func canonicalDir(dir string) (string, error) {
	if dir == "" {
		return "", fmt.Errorf("empty directory path")
	}
	resolved, err := filepath.EvalSymlinks(dir)
	if err != nil {
		return "", err
	}
	abs, err := filepath.Abs(resolved)
	if err != nil {
		return "", err
	}
	return filepath.Clean(abs), nil
}

func createHostEnvSecretsDir() (string, error) {
	if runtimeDir := os.Getenv("XDG_RUNTIME_DIR"); runtimeDir != "" {
		if canon, err := canonicalDir(runtimeDir); err == nil && isRealTmpfsHostDir(canon) {
			if dir, err := os.MkdirTemp(canon, HostEnvSecretsDirPrefix); err == nil {
				return canonicalDir(dir)
			}
		}
	}
	if devShmDir != "" {
		if canon, err := canonicalDir(devShmDir); err == nil && isSafeStickyTmpfsHostDir(canon) {
			if dir, err := os.MkdirTemp(canon, HostEnvSecretsDirPrefix); err == nil {
				return canonicalDir(dir)
			}
		}
	}
	tmpRoot, err := canonicalDir(os.TempDir())
	if err != nil {
		return "", err
	}
	dir, err := os.MkdirTemp(tmpRoot, HostEnvSecretsDirPrefix)
	if err != nil {
		return "", err
	}
	return canonicalDir(dir)
}

func isRealTmpfsHostDir(dir string) bool {
	fi, err := os.Lstat(dir)
	if err != nil || !fi.Mode().IsDir() || fi.Mode()&os.ModeSymlink != 0 {
		return false
	}
	return checkRootTmpfsFn(dir) == nil
}

func isSafeStickyTmpfsHostDir(dir string) bool {
	fi, err := os.Lstat(dir)
	if err != nil || !fi.Mode().IsDir() || fi.Mode()&os.ModeSymlink != 0 {
		return false
	}
	if fi.Mode()&os.ModeSticky == 0 {
		return false
	}
	return checkRootTmpfsFn(dir) == nil
}

type allowedStagingRoot struct {
	path         string
	requireTmpfs bool
}

// allowedHostEnvSecretsRoots returns the canonicalized parent directories
// under which StageHostEnvSecretsDir may create staging directories.
func allowedHostEnvSecretsRoots() []allowedStagingRoot {
	var roots []allowedStagingRoot
	seen := make(map[string]struct{}, 3)
	add := func(p string, requireTmpfs bool) {
		if p == "" {
			return
		}
		if _, dup := seen[p]; dup {
			return
		}
		seen[p] = struct{}{}
		roots = append(roots, allowedStagingRoot{path: p, requireTmpfs: requireTmpfs})
	}
	if runtimeDir := os.Getenv("XDG_RUNTIME_DIR"); runtimeDir != "" {
		if canon, err := canonicalDir(runtimeDir); err == nil && isRealTmpfsHostDir(canon) {
			add(canon, true)
		}
	}
	if devShmDir != "" {
		if canon, err := canonicalDir(devShmDir); err == nil && isSafeStickyTmpfsHostDir(canon) {
			add(canon, true)
		}
	}
	if tmpRoot, err := canonicalDir(os.TempDir()); err == nil {
		add(tmpRoot, false)
	}
	return roots
}

// RemoveHostEnvSecretsDir safely removes a host staging directory created by
// StageHostEnvSecretsDir (for example, looked up from container mount/label
// inspection after a broker restart). It enforces strict path confinement:
//   - clean absolute path whose basename starts with HostEnvSecretsDirPrefix;
//   - parent directory must match one of the canonicalized allowed staging
//     roots ($XDG_RUNTIME_DIR on tmpfs, sticky /dev/shm on tmpfs, or
//     os.TempDir());
//   - no symlink at any ancestor or leaf component (verified via
//     dirfd.OpenDirNoFollow);
//   - directory mode strictly 0700 and owned by the current effective UID;
//   - tmpfs residency verified when under a tmpfs staging root.
func RemoveHostEnvSecretsDir(dir string) {
	if dir == "" {
		return
	}
	clean := filepath.Clean(dir)
	if !filepath.IsAbs(clean) || !strings.HasPrefix(filepath.Base(clean), HostEnvSecretsDirPrefix) {
		return
	}
	parent := filepath.Dir(clean)
	matched := false
	requireTmpfs := false
	for _, root := range allowedHostEnvSecretsRoots() {
		if parent == root.path {
			matched = true
			requireTmpfs = root.requireTmpfs
			break
		}
	}
	if !matched {
		return
	}
	d, err := dirfd.OpenDirNoFollow(clean)
	if err != nil {
		return
	}
	fi, statErr := d.Stat()
	_ = d.Close()
	if statErr != nil || !fi.IsDir() || fi.Mode().Perm() != 0o700 {
		return
	}
	if !isOwnedByCurrentUID(fi) {
		return
	}
	if requireTmpfs && checkRootTmpfsFn(clean) != nil {
		return
	}
	_ = os.RemoveAll(clean)
}

// WriteEnvSecretsFile writes env as JSON to EnvSecretsFile inside dir.
// dir is opened O_DIRECTORY|O_NOFOLLOW and the file is created
// O_CREAT|O_EXCL|O_NOFOLLOW with mode 0600, written, and fsynced. Fails fast
// if the serialized payload exceeds maxEnvSecretsFileBytes. Any error unlinks
// the partial file and never includes secret values.
func WriteEnvSecretsFile(dir string, env map[string]string) (err error) {
	if len(env) == 0 {
		return nil
	}
	d, err := openEnvSecretsDir(dir)
	if err != nil {
		return err
	}
	defer func() { _ = d.Close() }()

	data, err := json.Marshal(envSecretsPayload{Env: env})
	if err != nil {
		return fmt.Errorf("failed to encode staged environment secrets")
	}
	if len(data) > maxEnvSecretsFileBytes {
		return fmt.Errorf("staged environment secrets payload (%d bytes) exceeds %d-byte limit", len(data), maxEnvSecretsFileBytes)
	}

	path := filepath.Join(dir, EnvSecretsFile)
	fd := int(d.Fd())
	f, err := dirfd.CreateExclAt(fd, EnvSecretsFile, 0o600)
	if err != nil {
		return fmt.Errorf("failed to create %s: %w", path, err)
	}
	defer func() {
		if cerr := f.Close(); cerr != nil && err == nil {
			err = fmt.Errorf("failed to close %s: %w", path, cerr)
		}
		if err != nil {
			_ = dirfd.UnlinkAt(fd, EnvSecretsFile)
		}
	}()
	if _, err := f.Write(data); err != nil {
		return fmt.Errorf("failed to write %s: %w", path, err)
	}
	if err := f.Sync(); err != nil {
		return fmt.Errorf("failed to sync %s: %w", path, err)
	}
	return nil
}

// TakeEnvSecrets reads EnvSecretsFile from dir and unlinks it on every return
// path once dir is open, so the secret file never outlives this call.
// Returns nil, nil when dir is empty. Returns an error wrapping os.ErrNotExist
// when dir or EnvSecretsFile does not exist so callers can log a clear warning
// (e.g. on manual container restart after first-boot unlink) while treating it
// distinctly from tampering errors. The file is opened O_NOFOLLOW and must be
// a single-link regular file of at most maxEnvSecretsFileBytes. Callers filter
// the returned entries with ExportableResolvedAuthEnv before use. Errors never
// carry secret values.
func TakeEnvSecrets(dir string) (env map[string]string, err error) {
	if dir == "" {
		return nil, nil
	}
	d, err := openEnvSecretsDir(dir)
	if err != nil {
		return nil, err
	}
	defer func() { _ = d.Close() }()

	path := filepath.Join(dir, EnvSecretsFile)
	fd := int(d.Fd())
	defer func() {
		if uerr := dirfd.UnlinkAt(fd, EnvSecretsFile); uerr != nil && !errors.Is(uerr, os.ErrNotExist) && err == nil {
			env, err = nil, fmt.Errorf("failed to remove %s: %w", path, uerr)
		}
	}()

	data, _, err := dirfd.ReadAtNoFollowStat(fd, EnvSecretsFile, maxEnvSecretsFileBytes)
	if err != nil {
		return nil, fmt.Errorf("refusing %s: %w", path, err)
	}
	var payload envSecretsPayload
	if err := json.Unmarshal(data, &payload); err != nil {
		return nil, fmt.Errorf("failed to decode %s", path)
	}
	if len(payload.Env) == 0 {
		return nil, nil
	}
	return payload.Env, nil
}

func openEnvSecretsDir(dir string) (*os.File, error) {
	if dir == "" || !filepath.IsAbs(dir) || filepath.Clean(dir) != dir {
		return nil, fmt.Errorf("staged environment secrets directory %q is not an absolute clean path", dir)
	}
	d, err := dirfd.OpenDirNoFollow(dir)
	if err != nil {
		return nil, fmt.Errorf("failed to open staged environment secrets directory %s: %w", dir, err)
	}
	return d, nil
}
