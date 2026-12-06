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
	"bytes"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"path"
	"path/filepath"

	"github.com/GoogleCloudPlatform/scion/pkg/scionfs"
)

// provisionerOwnedFiles are the bundled provisioner scripts that belong to the
// harness bundle rather than the operator. capture_auth.py is included
// because it calls into the vendored scion_harness.py and must stay in step
// with it. agent-plugins.yaml (AgentPluginsSidecarFile) is included because it
// declares what the bundled provision.py can install and must not drift from
// it. no-auth-env.yaml (NoAuthEnvSidecarFile) is included for the same
// reason as config.yaml: a fix to it must reach existing nodes. usage.yaml
// (UsageSidecarFile) is included so live usage metering declarations stay in
// step with the bundle's provisioner and telemetry wiring on upgrade. Like
// config.yaml, these files are refreshed from the bundled
// copy during non-force seeding so that provisioner fixes reach existing
// nodes. Other user files are preserved.
var provisionerOwnedFiles = map[string]bool{
	"provision.py":                      true,
	"scion_harness.py":                  true,
	"capture_auth.py":                   true,
	AgentPluginsSidecarFile:             true,
	NoAuthEnvSidecarFile:                true,
	UsageSidecarFile:                    true,
	ModelAliasThinkingLevelsSidecarFile: true,
}

// isProvisionerOwnedFile reports whether relPath, relative to the
// harness-config root, is a bundled provisioner script.
func isProvisionerOwnedFile(relPath string) bool {
	return provisionerOwnedFiles[filepath.ToSlash(filepath.Clean(relPath))]
}

// provisionerScriptRefresh describes the outcome of refreshProvisionerScript.
type provisionerScriptRefresh int

const (
	// provisionerScriptUnchanged means the target already matches the bundle.
	provisionerScriptUnchanged provisionerScriptRefresh = iota
	// provisionerScriptCreated means the target did not exist.
	provisionerScriptCreated
	// provisionerScriptReplaced means an existing regular file differed from
	// the bundle.
	provisionerScriptReplaced
	// provisionerScriptUserManaged means the target is a symlink or another
	// non-regular file. It is left untouched.
	provisionerScriptUserManaged
)

// inspectProvisionerScript compares targetPath with the bundled data without
// writing anything. Symlinks are never followed.
func inspectProvisionerScript(targetPath string, data []byte) (provisionerScriptRefresh, error) {
	parentDir := filepath.Dir(targetPath)
	leaf := filepath.Base(targetPath)

	d, err := scionfs.Open(parentDir, scionfs.Options{Policy: scionfs.PolicyProjectReadOnly})
	if errors.Is(err, fs.ErrNotExist) {
		return provisionerScriptCreated, nil
	}
	if err != nil {
		return 0, fmt.Errorf("open %s: %w", parentDir, err)
	}
	defer func() { _ = d.Close() }()

	info, err := d.Lstat(leaf)
	if errors.Is(err, fs.ErrNotExist) {
		return provisionerScriptCreated, nil
	}
	if err != nil {
		return 0, fmt.Errorf("stat %s: %w", targetPath, err)
	}
	if !info.Mode().IsRegular() {
		return provisionerScriptUserManaged, nil
	}
	current, err := d.ReadFile(leaf)
	if err != nil {
		if errors.Is(err, scionfs.ErrSymlink) || errors.Is(err, scionfs.ErrNotRegular) {
			return provisionerScriptUserManaged, nil
		}
		return 0, fmt.Errorf("read %s: %w", targetPath, err)
	}
	if bytes.Equal(current, data) {
		return provisionerScriptUnchanged, nil
	}
	return provisionerScriptReplaced, nil
}

// refreshProvisionerScript makes targetPath match the bundled data. A
// symlinked or otherwise non-regular target is treated as user-managed and
// left alone; the link is neither replaced nor written through.
func refreshProvisionerScript(targetPath string, data []byte) (provisionerScriptRefresh, error) {
	result, err := inspectProvisionerScript(targetPath, data)
	if err != nil {
		return 0, err
	}
	switch result {
	case provisionerScriptCreated, provisionerScriptReplaced:
		parentDir := filepath.Dir(targetPath)
		leaf := filepath.Base(targetPath)
		d, err := scionfs.OpenCreate(filepath.Dir(parentDir), filepath.Base(parentDir), 0o755, scionfs.Options{Policy: scionfs.PolicyProjectReadOnly, ExplicitMode: true})
		if err != nil {
			return 0, err
		}
		defer func() { _ = d.Close() }()
		mode := fs.FileMode(0o644)
		if info, statErr := d.Lstat(leaf); statErr == nil && info.Mode().IsRegular() {
			mode = info.Mode().Perm()
		}
		if err := d.WriteFileAtomic(leaf, data, mode); err != nil {
			return 0, err
		}
	}
	return result, nil
}

// seedHarnessConfigFile seeds one non-config.yaml file of a harness-config.
// With force, every file is overwritten. Without force, provisioner-owned
// scripts are refreshed from the bundle and other existing files are kept.
func seedHarnessConfigFile(srcFS fs.FS, basePath, relPath, targetPath string, force bool) error {
	if force || !isProvisionerOwnedFile(relPath) {
		return seedFileFromGenericFS(srcFS, basePath, relPath, targetPath, force, false)
	}
	data, err := fs.ReadFile(srcFS, path.Join(filepath.ToSlash(basePath), filepath.ToSlash(relPath)))
	if errors.Is(err, fs.ErrNotExist) {
		return nil // not in the bundle; nothing to seed
	}
	if err != nil {
		return fmt.Errorf("read bundled %s: %w", relPath, err)
	}
	result, err := refreshProvisionerScript(targetPath, data)
	if err != nil {
		return err
	}
	if result == provisionerScriptUserManaged {
		slog.Warn("Skipping refresh of user-managed provisioner script (symlink or non-regular file)",
			"path", targetPath)
	}
	return nil
}
