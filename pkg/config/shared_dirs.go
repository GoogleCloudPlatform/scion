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
	"path/filepath"

	"github.com/GoogleCloudPlatform/scion/pkg/api"
	"github.com/GoogleCloudPlatform/scion/pkg/projectfs"
	"github.com/GoogleCloudPlatform/scion/pkg/scionfs"
)

// SharedDirsSubdir is the subdirectory name under project-configs for shared directories.
const SharedDirsSubdir = "shared-dirs"

// GetSharedDirsBasePath returns the host-side base directory for shared dirs
// for the given project. For non-git projects (where projectDir is already the
// external project-config path), this is <projectDir>/../shared-dirs/.
// For git projects with split storage, this is
// ~/.scion/project-configs/<slug>__<uuid>/shared-dirs/.
func GetSharedDirsBasePath(projectDir string) (string, error) {
	// Check if this is a git project with split storage (has project-id file)
	if externalAgentsDir, err := GetGitProjectExternalAgentsDir(projectDir); err == nil && externalAgentsDir != "" {
		// externalAgentsDir is ~/.scion/project-configs/<slug>__<uuid>/.scion/agents
		// We want ~/.scion/project-configs/<slug>__<uuid>/shared-dirs
		// Go up past "agents" and ".scion" to reach the project-config root
		projectConfigRoot := filepath.Dir(filepath.Dir(externalAgentsDir))
		return filepath.Join(projectConfigRoot, SharedDirsSubdir), nil
	}

	// For non-git projects, projectDir is already resolved to
	// ~/.scion/project-configs/<slug>__<uuid>/.scion/
	// Go up one level to get the project-config root, then into shared-dirs
	parent := filepath.Dir(projectDir)
	return filepath.Join(parent, SharedDirsSubdir), nil
}

// GetSharedDirPath returns the host-side directory path for a specific shared
// dir on the local backend. It finds the project-config root from the
// project's on-disk marker (GetSharedDirsBasePath) and leaves the leaf, and
// the validation of name, to the layout authority (pkg/projectfs).
func GetSharedDirPath(projectDir, name string) (string, error) {
	basePath, err := GetSharedDirsBasePath(projectDir)
	if err != nil {
		return "", err
	}
	res, err := projectfs.Layout{Backend: projectfs.BackendLocal}.Resolve(
		projectfs.Project{ConfigRoot: filepath.Dir(basePath)}, "",
		projectfs.SharedDirMount(api.SharedDir{Name: name}, ""))
	if err != nil {
		return "", err
	}
	return res.HostPath, nil
}

// EnsureSharedDirs creates the host-side directories for all declared shared
// dirs. Every name is checked with api.ValidateSharedDirs first; if any fails,
// it returns that error and creates nothing.
func EnsureSharedDirs(projectDir string, dirs []api.SharedDir) error {
	if len(dirs) == 0 {
		return nil
	}
	if err := api.ValidateSharedDirs(dirs); err != nil {
		return fmt.Errorf("shared dirs: %w", err)
	}

	basePath, err := GetSharedDirsBasePath(projectDir)
	if err != nil {
		return fmt.Errorf("failed to resolve shared dirs base path: %w", err)
	}

	baseDir, err := openCreateScionDir(basePath, 0o755, scionfs.Options{Policy: scionfs.PolicyPrivateState})
	if err != nil {
		return fmt.Errorf("failed to create shared dirs base path %s: %w", basePath, err)
	}
	defer func() { _ = baseDir.Close() }()

	for _, d := range dirs {
		if err := baseDir.MkdirAll(d.Name, 0o755); err != nil {
			return fmt.Errorf("failed to create shared dir %q at %s: %w", d.Name, filepath.Join(basePath, d.Name), err)
		}
	}
	return nil
}

// SharedDirsToVolumeMounts converts shared dir declarations into VolumeMount
// entries suitable for injection into a RunConfig. Each shared dir becomes a
// bind mount at either /scion-volumes/<name> or <containerWorkspace>/.scion-volumes/<name>.
// The containerWorkspace parameter specifies the container-side workspace path
// (e.g., /workspace or /repo-root/.scion/agents/foo/workspace for git worktrees).
func SharedDirsToVolumeMounts(projectDir string, dirs []api.SharedDir, containerWorkspace string) ([]api.VolumeMount, error) {
	if len(dirs) == 0 {
		return nil, nil
	}

	if containerWorkspace == "" {
		containerWorkspace = "/workspace"
	}

	var mounts []api.VolumeMount
	for _, d := range dirs {
		hostPath, err := GetSharedDirPath(projectDir, d.Name)
		if err != nil {
			return nil, fmt.Errorf("failed to resolve path for shared dir %q: %w", d.Name, err)
		}

		target := projectfs.SharedDirTarget(d.Name, d.InWorkspace, containerWorkspace)

		mounts = append(mounts, api.VolumeMount{
			Source:   hostPath,
			Target:   target,
			ReadOnly: d.ReadOnly,
		})
	}
	return mounts, nil
}

// RemoveSharedDir removes the host-side directory for a shared dir safely.
func RemoveSharedDir(projectDir, name string) error {
	dirPath, err := GetSharedDirPath(projectDir, name)
	if err != nil {
		return err
	}
	baseDir, err := scionfs.Open(filepath.Dir(dirPath), scionfs.Options{Policy: scionfs.PolicyBrokerDelete})
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return nil
		}
		return err
	}
	defer func() { _ = baseDir.Close() }()
	return baseDir.RemoveAll(filepath.Base(dirPath))
}

// ListSharedDirInfo returns information about each shared dir on disk.
type SharedDirInfo struct {
	Name        string `json:"name"`
	ReadOnly    bool   `json:"read_only"`
	InWorkspace bool   `json:"in_workspace"`
	HostPath    string `json:"host_path"`
	Exists      bool   `json:"exists"`
}

// GetSharedDirInfos returns info for each declared shared dir.
func GetSharedDirInfos(projectDir string, dirs []api.SharedDir) ([]SharedDirInfo, error) {
	var infos []SharedDirInfo
	for _, d := range dirs {
		hostPath, err := GetSharedDirPath(projectDir, d.Name)
		if err != nil {
			return nil, err
		}
		exists := false
		if baseDir, openErr := scionfs.Open(filepath.Dir(hostPath), scionfs.Options{Policy: scionfs.PolicyProjectReadOnly}); openErr == nil {
			if info, statErr := baseDir.Lstat(filepath.Base(hostPath)); statErr == nil && !scionfs.IsSymlinkOrReparse(info.Mode()) && info.IsDir() {
				exists = true
			}
			_ = baseDir.Close()
		}
		infos = append(infos, SharedDirInfo{
			Name:        d.Name,
			ReadOnly:    d.ReadOnly,
			InWorkspace: d.InWorkspace,
			HostPath:    hostPath,
			Exists:      exists,
		})
	}
	return infos, nil
}

// SharedDirHostPath computes the host-side directory path for a shared
// directory given the user's home directory, the project slug, project ID,
// and shared dir name, without requiring access to the project's .scion
// marker file.
//
// This is the local-backend layout only. Host-process plugins (Telegram,
// Discord) must use runtime.ResolveSharedDirHostPath instead, which picks
// the nfs mount path when the shared dir uses the nfs backend.
//
// The returned path is under ~/.scion/project-configs/<slug>__<shortUUID>/shared-dirs/<name>.
func SharedDirHostPath(home, slug, projectID, sharedDirName string) string {
	dirName := projectfs.LocalConfigDirName(slug, projectID)
	return filepath.Join(home, GlobalDir, ProjectConfigsDir, dirName, SharedDirsSubdir, sharedDirName)
}
