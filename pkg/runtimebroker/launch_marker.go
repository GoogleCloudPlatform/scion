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

package runtimebroker

import (
	"errors"
	"path"
	"path/filepath"
	"strings"

	"github.com/GoogleCloudPlatform/scion/pkg/config"
	"github.com/GoogleCloudPlatform/scion/pkg/scionfs"
)

// errNoLaunchMarkerProject is returned by launchMarkersDir for an empty project
// path.
var (
	errNoLaunchMarkerProject      = errors.New("launch marker: no project path")
	errInvalidLaunchMarkerProject = errors.New("launch marker: invalid project config root")
)

// launchMarkersDir returns "<project .scion dir>/launch-markers" (design
// t1-async-create-v11.md §3.8.2 step 5.2, F5): a sibling of the agents root
// config.SelectAgentsRoot computes, so a launch marker sits on the same
// storage as the agent files it guards (replicas that share agent files
// share the marker too), but outside agents/, where provisioning and resume
// probes never look.
//
// projectPath is resolved through config.GetResolvedProjectDir first, the
// same way ProvisionAgent and DeleteAgentFiles resolve their project
// directory, so the marker lands next to the agents/ directory those
// functions actually use (the project's .scion dir, or the external
// project-configs dir for a shared-workspace project) rather than under the
// unresolved project root.
//
// sharedWorkspace mirrors the flag GetAgentDir/SelectAgentsRoot use: for a
// shared-workspace git project, the agents root (and so the marker root) is
// the external per-project directory, not a path under the resolved project
// dir.
// An empty projectPath is refused (errNoLaunchMarkerProject): resolving it
// would fall back to the broker process's working directory or the global
// project, which is never a launch's project. Every writer already skips an
// empty path, so this keeps a read or removal from reaching another
// project's markers (ptone/scion#5186 review).
func launchMarkersDir(projectPath string, sharedWorkspace bool) (string, error) {
	return launchMarkersDirForProject(projectPath, "", sharedWorkspace)
}

// launchMarkersDirForProject is launchMarkersDir with an explicit Hub project
// ID. When projectPath is a local-backend hub-managed workspace
// (~/.scion/projects/<slug>) without a .scion directory (for example before an
// async workspace bootstrap writes ~/.scion/broker-workspaces/<slug>), it
// resolves directly to ~/.scion/project-configs/<slug>__<id8>/.scion/launch-markers
// so launch markers never land inside the workspace directory.
func launchMarkersDirForProject(projectPath, projectID string, sharedWorkspace bool) (string, error) {
	if projectPath == "" {
		return "", errNoLaunchMarkerProject
	}
	if projectID != "" && isHubManagedProjectPath(projectPath) {
		scionDir, err := scionfs.OpenBelow(projectPath, config.DotScion, scionfs.Options{Policy: scionfs.PolicyProjectReadOnly})
		if err != nil {
			slug := filepath.Base(filepath.Clean(projectPath))
			extRoot, ok := config.ConfinedProjectConfigRoot(slug, projectID)
			if !ok {
				return "", errInvalidLaunchMarkerProject
			}
			return filepath.Join(extRoot, config.DotScion, "launch-markers"), nil
		}
		_ = scionDir.Close()
	}
	projectDir, err := config.GetResolvedProjectDir(projectPath)
	if err != nil {
		return "", err
	}
	agentsRoot := config.SelectAgentsRoot(projectDir, sharedWorkspace)
	return filepath.Join(filepath.Dir(agentsRoot), "launch-markers"), nil
}

// openLaunchMarkersDir opens dir as a confined scionfs.Dir handle under
// PolicyPrivateState, optionally creating missing directory components without
// following symlinks.
func openLaunchMarkersDir(dir string, create bool) (*scionfs.Dir, error) {
	opts := scionfs.Options{Policy: scionfs.PolicyPrivateState}
	cleanDir := filepath.Clean(dir)
	if globalDir, err := config.GetGlobalDir(); err == nil && globalDir != "" {
		cleanGlobal := filepath.Clean(globalDir)
		pcPrefix := filepath.Join(cleanGlobal, config.ProjectConfigsDir) + string(filepath.Separator)
		if strings.HasPrefix(cleanDir, pcPrefix) {
			rel := strings.TrimPrefix(cleanDir, cleanGlobal+string(filepath.Separator))
			if create {
				return scionfs.OpenCreate(
					filepath.Dir(cleanGlobal),
					path.Join(filepath.Base(cleanGlobal), filepath.ToSlash(rel)),
					0o755,
					opts,
				)
			}
			return scionfs.OpenBelow(cleanGlobal, filepath.ToSlash(rel), opts)
		}
	}
	parent := filepath.Dir(cleanDir)
	base := filepath.Base(cleanDir)
	if create && filepath.Base(parent) == config.DotScion {
		return scionfs.OpenCreate(filepath.Dir(parent), path.Join(config.DotScion, base), 0o755, opts)
	}
	pDir, err := scionfs.Open(parent, opts)
	if err != nil {
		return nil, err
	}
	defer func() { _ = pDir.Close() }()
	if create {
		if err := pDir.MkdirAll(base, 0o755); err != nil {
			return nil, err
		}
	}
	return pDir.OpenDir(base)
}

// writeLaunchMarker writes launchID as the marker for slug, atomically
// (write-then-rename via scionfs.WriteFileAtomic), overwriting any previous
// holder. A newer launch's marker write always wins over an older launch that
// is about to check or delete files, because the check-then-delete window
// matches the accepted N-7 residual (design §3.8.4).
func writeLaunchMarker(projectPath string, sharedWorkspace bool, slug, launchID string) error {
	return writeLaunchMarkerForProject(projectPath, "", sharedWorkspace, slug, launchID)
}

func writeLaunchMarkerForProject(projectPath, projectID string, sharedWorkspace bool, slug, launchID string) error {
	dir, err := launchMarkersDirForProject(projectPath, projectID, sharedWorkspace)
	if err != nil {
		return err
	}
	mDir, err := openLaunchMarkersDir(dir, true)
	if err != nil {
		return err
	}
	defer func() { _ = mDir.Close() }()
	return mDir.WriteFileAtomic(slug, []byte(launchID), 0o644)
}

// readLaunchMarker returns the launch ID currently recorded for slug, or ""
// if there is no marker (e.g. a synchronous create, one from before T1, or
// the project path cannot be resolved).
func readLaunchMarker(projectPath string, sharedWorkspace bool, slug string) string {
	return readLaunchMarkerForProject(projectPath, "", sharedWorkspace, slug)
}

func readLaunchMarkerForProject(projectPath, projectID string, sharedWorkspace bool, slug string) string {
	dir, err := launchMarkersDirForProject(projectPath, projectID, sharedWorkspace)
	if err != nil {
		return ""
	}
	mDir, err := openLaunchMarkersDir(dir, false)
	if err != nil {
		return ""
	}
	defer func() { _ = mDir.Close() }()
	data, err := mDir.ReadFile(slug)
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(data))
}

// launchMarkerMatches reports whether slug's marker still holds launchID
// (design §3.8.4): file deletion for a create launch proceeds only when this
// is true. A newer launch's marker write, on any replica sharing the
// storage, makes this false for the older launch, so it keeps the newer
// launch's files.
func launchMarkerMatches(projectPath string, sharedWorkspace bool, slug, launchID string) bool {
	return launchMarkerMatchesForProject(projectPath, "", sharedWorkspace, slug, launchID)
}

func launchMarkerMatchesForProject(projectPath, projectID string, sharedWorkspace bool, slug, launchID string) bool {
	return launchID != "" && readLaunchMarkerForProject(projectPath, projectID, sharedWorkspace, slug) == launchID
}

// removeLaunchMarkerIfMatches deletes slug's marker if it still holds
// launchID (design §3.8.4: "The launch removes the marker when it ends, if
// it still holds L"). A newer launch's marker is left untouched.
func removeLaunchMarkerIfMatches(projectPath string, sharedWorkspace bool, slug, launchID string) {
	removeLaunchMarkerIfMatchesForProject(projectPath, "", sharedWorkspace, slug, launchID)
}

func removeLaunchMarkerIfMatchesForProject(projectPath, projectID string, sharedWorkspace bool, slug, launchID string) {
	if launchID == "" {
		return
	}
	dir, err := launchMarkersDirForProject(projectPath, projectID, sharedWorkspace)
	if err != nil {
		return
	}
	mDir, err := openLaunchMarkersDir(dir, false)
	if err != nil {
		return
	}
	defer func() { _ = mDir.Close() }()
	data, err := mDir.ReadFile(slug)
	if err != nil || strings.TrimSpace(string(data)) != launchID {
		return
	}
	_ = mDir.Remove(slug)
}
