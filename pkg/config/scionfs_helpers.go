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

package config

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path"
	"path/filepath"

	"github.com/GoogleCloudPlatform/scion/pkg/scionfs"
)

// openCreatePrivateStateDir opens or creates targetDir through
// scionfs.OpenCreate under PolicyPrivateState when targetDir is the global
// scion directory or lies beneath it. It returns (dir, true, nil) on success,
// (nil, false, nil) when targetDir is outside the global scion directory, and
// (nil, true, err) if targetDir is inside the global scion directory and
// scionfs refused or failed to create it.
func openCreatePrivateStateDir(targetDir string, perm fs.FileMode) (*scionfs.Dir, bool, error) {
	globalDir, err := GetGlobalDir()
	if err != nil || globalDir == "" {
		return nil, false, nil
	}
	cleanGlobal := filepath.Clean(globalDir)
	cleanTarget := filepath.Clean(targetDir)
	trustedBase := filepath.Dir(cleanGlobal)
	ensureTrustedBase := func() error {
		if _, statErr := os.Lstat(trustedBase); errors.Is(statErr, fs.ErrNotExist) {
			return os.MkdirAll(trustedBase, 0o755)
		}
		return nil
	}
	if cleanTarget == cleanGlobal {
		if err := ensureTrustedBase(); err != nil {
			return nil, true, err
		}
		d, err := scionfs.OpenCreate(
			trustedBase,
			filepath.Base(cleanGlobal),
			perm,
			scionfs.Options{Policy: scionfs.PolicyPrivateState},
		)
		return d, true, err
	}
	rel, relErr := filepath.Rel(cleanGlobal, cleanTarget)
	if relErr != nil || rel == "." || !filepath.IsLocal(rel) {
		return nil, false, nil
	}
	if err := ensureTrustedBase(); err != nil {
		return nil, true, err
	}
	d, err := scionfs.OpenCreate(
		trustedBase,
		path.Join(filepath.Base(cleanGlobal), filepath.ToSlash(rel)),
		perm,
		scionfs.Options{Policy: scionfs.PolicyPrivateState},
	)
	return d, true, err
}

// EnsurePrivateStateDir creates targetDir (and any missing parents below the
// global scion directory's parent) through scionfs.OpenCreate under
// PolicyPrivateState when targetDir is the global scion directory or lies
// beneath it. Returns (true, err) when targetDir is within the global scion
// directory, or (false, nil) when targetDir is outside it (for example an
// in-repo .scion directory or shared NFS storage).
func EnsurePrivateStateDir(targetDir string, perm fs.FileMode) (bool, error) {
	d, ok, err := openCreatePrivateStateDir(targetDir, perm)
	if err != nil || !ok {
		return ok, err
	}
	return true, d.Close()
}

// openCreateScionDir opens dirPath as a confined *scionfs.Dir, creating any
// missing trailing components below the deepest existing ancestor without
// following symbolic links at or below that ancestor.
func openCreateScionDir(dirPath string, perm fs.FileMode, opts scionfs.Options) (*scionfs.Dir, error) {
	clean := filepath.Clean(dirPath)
	if d, err := scionfs.Open(clean, opts); err == nil {
		return d, nil
	} else if !errors.Is(err, fs.ErrNotExist) {
		return nil, err
	}

	var missing []string
	cur := clean
	for {
		parent := filepath.Dir(cur)
		base := filepath.Base(cur)
		if parent == cur {
			return nil, fmt.Errorf("cannot locate existing ancestor for %s", dirPath)
		}
		missing = append([]string{base}, missing...)
		cur = parent
		info, err := os.Lstat(cur)
		if err == nil {
			if scionfs.IsSymlinkOrReparse(info.Mode()) {
				return nil, fmt.Errorf("%w: %s", scionfs.ErrSymlink, cur)
			}
			if !info.IsDir() {
				return nil, fmt.Errorf("%w: %s", scionfs.ErrNotDirectory, cur)
			}
			break
		}
		if !errors.Is(err, fs.ErrNotExist) {
			return nil, err
		}
	}
	return scionfs.OpenCreate(cur, path.Join(missing...), perm, opts)
}

// readSettingsFileSafe reads a settings file at settingsPath inside dir.
// For project-tier directories (everything other than the global ~/.scion
// directory entry), it reads through an anchored scionfs.Dir so symlinks, hard
// links, FIFOs, and oversized files are refused. For the global ~/.scion
// directory, intentional dotfile-manager symlinks remain supported while
// non-symlinked files still go through scionfs.
func readSettingsFileSafe(dir, settingsPath string) ([]byte, error) {
	if !isGlobalDirEntry(dir) {
		d, err := scionfs.Open(dir, scionfs.Options{Policy: scionfs.PolicyProjectReadOnly})
		if err != nil {
			return nil, err
		}
		defer func() { _ = d.Close() }()
		return d.ReadFile(filepath.Base(settingsPath))
	}

	// Global ~/.scion: support dotfile-manager symlinks at ~/.scion or settings.yaml,
	// while using scionfs when neither is a symlink.
	if info, err := os.Lstat(settingsPath); err == nil && !scionfs.IsSymlinkOrReparse(info.Mode()) {
		if d, openErr := scionfs.Open(dir, scionfs.Options{Policy: scionfs.PolicyProjectReadOnly}); openErr == nil {
			defer func() { _ = d.Close() }()
			return d.ReadFile(filepath.Base(settingsPath))
		}
	}
	return os.ReadFile(settingsPath)
}

// checkProjectSettingsNoSymlink verifies that for a non-global directory, dir
// itself and any settings.{yaml,yml,json} entry inside it are not symbolic
// links (including dangling symlinks that os.Stat would treat as absent).
func checkProjectSettingsNoSymlink(dir string) error {
	if dir == "" || isGlobalDirEntry(dir) {
		return nil
	}
	d, err := scionfs.Open(dir, scionfs.Options{Policy: scionfs.PolicyProjectReadOnly})
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return nil
		}
		return err
	}
	defer func() { _ = d.Close() }()

	for _, name := range []string{"settings.yaml", "settings.yml", "settings.json"} {
		info, statErr := d.Lstat(name)
		if statErr != nil {
			if errors.Is(statErr, fs.ErrNotExist) {
				continue
			}
			return statErr
		}
		if scionfs.IsSymlinkOrReparse(info.Mode()) {
			return fmt.Errorf("%w: %s", scionfs.ErrSymlink, filepath.Join(dir, name))
		}
		if !info.Mode().IsRegular() {
			return fmt.Errorf("%w: %s", scionfs.ErrNotRegular, filepath.Join(dir, name))
		}
	}
	return nil
}
