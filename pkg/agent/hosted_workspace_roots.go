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

package agent

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"

	"github.com/GoogleCloudPlatform/scion/pkg/api"
	"github.com/GoogleCloudPlatform/scion/pkg/config"
	"github.com/GoogleCloudPlatform/scion/pkg/projectfs"
	"github.com/GoogleCloudPlatform/scion/pkg/projectkeys"
	"github.com/GoogleCloudPlatform/scion/pkg/runtime"
	"github.com/GoogleCloudPlatform/scion/pkg/scionfs"
	"github.com/GoogleCloudPlatform/scion/pkg/util/pathcanon"
)

// hostedExplicitWorkspaceRoots returns the containment roots permitted for an
// explicit workspace on a hosted Runtime Broker, scoped strictly to the target
// project named by projectPath/projectDir. Every root comes exclusively from
// broker-global or structural provider sources (never from project-level
// settings.yaml):
//   - for the global project (~/.scion): ~/.scion/workspace only;
//   - for a hub-managed local project under ~/.scion/projects/<slug>: that
//     single project's directory (~/.scion/projects/<slug>) and, if split
//     storage is configured for it, its own ~/.scion/project-configs/<dir>;
//   - for an externalized project config under ~/.scion/project-configs/<dir>:
//     that single project's directory (~/.scion/project-configs/<dir>);
//   - for a shared-storage project under <HostBase>/<SubPathRoot>/<projectID>
//     (loaded via config.LoadGlobalSettingsWithOverlayFor, ignoring
//     project-level server.* overrides): that single project's root
//     (<HostBase>/<SubPathRoot>/<projectID>);
//   - for a structural initialized project directory (.scion directory on disk,
//     ignoring project-level workspace_path overrides): the parent directory of
//     .scion and, if split storage is configured for it, its own
//     ~/.scion/project-configs/<dir>.
//
// It fails closed (returns a non-nil error) whenever the target project is
// missing, ambiguous, or yields no usable containment root.
func hostedExplicitWorkspaceRoots(ctx context.Context, projectPath, projectDir string) ([]string, error) {
	globalSettings, _, err := config.LoadGlobalSettingsWithOverlayFor(ctx)
	if err != nil {
		return nil, fmt.Errorf("load global settings for hosted workspace validation: %w", err)
	}
	return hostedExplicitWorkspaceRootsFromGlobal(globalSettings, projectPath, projectDir)
}

var resolveHostedGlobalDir = config.GetGlobalDir

func hostedExplicitWorkspaceRootsFromGlobal(globalSettings *config.VersionedSettings, projectPath, projectDir string) ([]string, error) {
	globalDir, err := resolveHostedGlobalDir()
	if err != nil {
		return nil, fmt.Errorf("resolve global scion dir for hosted workspace validation: %w", err)
	}
	if globalDir == "" {
		return nil, errors.New("resolve global scion dir for hosted workspace validation: empty global directory")
	}

	if projectPath == "" && projectDir == "" {
		return nil, errors.New("hosted workspace validation: target project is not specified")
	}

	// Global project: strictly scoped to ~/.scion/workspace.
	if isHostedGlobalProject(projectPath, projectDir, globalDir) {
		return []string{filepath.Join(globalDir, "workspace")}, nil
	}

	projectsBase := filepath.Join(globalDir, projectkeys.ProjectsDir)
	projectConfigsBase := filepath.Join(globalDir, projectkeys.ProjectConfigsDir)

	var sharedBase string
	var srv *config.V1ServerConfig
	if globalSettings != nil {
		srv = globalSettings.Server
	}
	if ps, _, err := config.ResolveProjectStorage(srv); err != nil {
		slog.Warn("hosted workspace validation: failed to resolve global project storage; shared storage root omitted", "error", err)
	} else if layout, layoutErr := config.ProjectStorageLayout(ps, config.DefaultVolumeMountBase); layoutErr != nil {
		slog.Warn("hosted workspace validation: failed to build global project storage layout; shared storage root omitted", "error", layoutErr)
	} else if layout.Backend.Shared() && layout.HostBase != "" {
		subPathRoot := layout.SubPathRoot
		if subPathRoot == "" {
			subPathRoot = projectfs.DefaultSubPathRoot
		}
		sharedBase = filepath.Join(layout.HostBase, subPathRoot)
	}

	isAncestorOrSame := func(cand, base string) bool {
		if base == "" {
			return false
		}
		ok, err := pathcanon.Within(cand, base)
		return err != nil || ok
	}

	var roots []string
	addRoot := func(candidate string) {
		if candidate == "" || !isUsableHostedProjectRoot(candidate, globalDir) {
			return
		}
		if isAncestorOrSame(candidate, projectsBase) ||
			isAncestorOrSame(candidate, projectConfigsBase) ||
			isAncestorOrSame(candidate, sharedBase) {
			return
		}
		for _, existing := range roots {
			if sameCanonicalPath(existing, candidate) {
				return
			}
		}
		roots = append(roots, candidate)
	}

	// 1. Direct single-project roots under broker-global storage bases.
	for _, cand := range []string{projectDir, projectPath} {
		if cand == "" {
			continue
		}
		if root, ok := directChildProjectRoot(projectsBase, cand); ok {
			addRoot(root)
		}
		if root, ok := directChildProjectRoot(projectConfigsBase, cand); ok {
			addRoot(root)
		}
		if sharedBase != "" {
			if root, ok := directChildProjectRoot(sharedBase, cand); ok {
				addRoot(root)
			}
		}
	}

	// 2. Structural initialized project directory (.scion directory on disk).
	for _, cand := range structuralScionCandidates(projectPath, projectDir) {
		if config.IsGlobalProjectDir(cand) {
			continue
		}
		if fi, statErr := os.Lstat(cand); statErr == nil && !scionfs.IsSymlinkOrReparse(fi.Mode()) && fi.IsDir() {
			addRoot(filepath.Dir(cand))
		}
	}

	// 3. Project's own externalized config dir under ~/.scion/project-configs/<dir>
	// (local hub-managed projects via broker-private records, and split-storage
	// linked git projects via a regular, non-symlink .scion/project-id file).
	if projectDir != "" && !config.IsGlobalProjectDir(projectDir) {
		if extDir := hostedExternalProjectConfigDir(projectDir, projectsBase); extDir != "" && !sameCanonicalPath(extDir, projectDir) {
			if root, ok := directChildProjectRoot(projectConfigsBase, extDir); ok {
				addRoot(root)
			}
		}
	}

	if len(roots) == 0 {
		return nil, errors.New("hosted workspace validation: unable to resolve permitted workspace root for target project")
	}

	return roots, nil
}

// hostedExternalProjectConfigDir resolves the externalized project-config
// directory for projectDir. Broker-private workspace records under
// ~/.scion/broker-workspaces/<slug> take precedence over in-workspace files;
// local hub-managed projects under projectsBase rely exclusively on those
// records. Linked git projects outside projectsBase read .scion/project-id
// through an os.Root confined to projectDir, refusing symlinks.
func hostedExternalProjectConfigDir(projectDir, projectsBase string) string {
	if extDir, ok := config.ResolveBrokerWorkspaceConfigDir(projectDir); ok {
		return extDir
	}
	if _, isHubManaged := directChildProjectRoot(projectsBase, projectDir); isHubManaged {
		return ""
	}
	if config.IsSharedProjectConfigDir(projectDir) {
		return ""
	}
	projectID, err := config.ReadProjectIDStrict(projectDir)
	if err != nil {
		return ""
	}
	projectName := config.GetProjectName(projectDir)
	marker := &config.ProjectMarker{
		ProjectID:   projectID,
		ProjectName: projectName,
		ProjectSlug: api.Slugify(projectName),
	}
	extDir, err := marker.ExternalProjectPath()
	if err != nil {
		return ""
	}
	return extDir
}

// isHostedGlobalProject reports whether projectPath/projectDir designates the
// broker's global project (~/.scion).
func isHostedGlobalProject(projectPath, projectDir, globalDir string) bool {
	if projectDir != "" {
		return config.IsGlobalProjectDir(projectDir) || sameCanonicalPath(projectDir, globalDir)
	}
	if projectPath == "global" || projectPath == "home" {
		return true
	}
	return projectPath != "" && sameCanonicalPath(projectPath, globalDir)
}

// structuralScionCandidates returns candidate .scion directory paths derived
// from projectDir and projectPath.
func structuralScionCandidates(projectPath, projectDir string) []string {
	var out []string
	add := func(p string) {
		if p != "" && filepath.IsAbs(p) && filepath.Base(filepath.Clean(p)) == config.DotScion {
			out = append(out, filepath.Clean(p))
		}
	}
	add(projectDir)
	if projectPath != "" && filepath.IsAbs(projectPath) {
		cleaned := filepath.Clean(projectPath)
		if filepath.Base(cleaned) == config.DotScion {
			add(cleaned)
		} else {
			add(filepath.Join(cleaned, config.DotScion))
		}
	}
	return out
}

// directChildProjectRoot returns the canonical single-project root directly
// below baseDir if candidate names either <baseDir>/<segment> or
// <baseDir>/<segment>/.scion, where <segment> is a single valid path component.
// Both paths are canonicalized via pathcanon.Resolve and checked with
// pathcanon.Within so symlinks, ".." segments, case, and separator differences
// are handled consistently across platforms.
func directChildProjectRoot(baseDir, candidate string) (string, bool) {
	if baseDir == "" || candidate == "" || !filepath.IsAbs(candidate) {
		return "", false
	}
	if err := pathcanon.ValidInputPath(candidate); err != nil {
		return "", false
	}
	// Refuse a symbolic link at a trailing .scion component, matching
	// config.resolveProjectDirCandidate.
	if filepath.Base(filepath.Clean(candidate)) == config.DotScion {
		if fi, err := os.Lstat(candidate); err == nil && scionfs.IsSymlinkOrReparse(fi.Mode()) {
			return "", false
		}
	}
	ok, err := pathcanon.Within(baseDir, candidate)
	if err != nil || !ok {
		return "", false
	}
	resolvedBase, err := pathcanon.Resolve(baseDir)
	if err != nil {
		return "", false
	}
	resolvedCand, err := pathcanon.Resolve(candidate)
	if err != nil {
		return "", false
	}
	if sameCanonicalPath(resolvedBase, resolvedCand) {
		return "", false
	}
	if filepath.Base(resolvedCand) == config.DotScion {
		resolvedCand = filepath.Dir(resolvedCand)
		if sameCanonicalPath(resolvedBase, resolvedCand) {
			return "", false
		}
		if ok, err := pathcanon.Within(resolvedBase, resolvedCand); err != nil || !ok {
			return "", false
		}
	}
	if !sameCanonicalPath(filepath.Dir(resolvedCand), resolvedBase) {
		return "", false
	}
	segment := filepath.Base(resolvedCand)
	if segment == config.DotScion || pathcanon.ValidName(segment) != nil {
		return "", false
	}
	return resolvedCand, true
}

// sameCanonicalPath reports whether a and b resolve to the same canonical path
// using pathcanon.Within in both directions (case-insensitive on Windows, exact
// on Unix).
func sameCanonicalPath(a, b string) bool {
	if a == "" || b == "" {
		return false
	}
	ab, err := pathcanon.Within(a, b)
	if err != nil || !ab {
		return false
	}
	ba, err := pathcanon.Within(b, a)
	return err == nil && ba
}

// isUsableHostedProjectRoot reports whether candidate can be added to the
// hosted explicit-workspace root list without tripping ValidateWorkspaceSource's
// root floors (filesystem root, $HOME, or ~/.scion itself).
func isUsableHostedProjectRoot(candidate, globalDir string) bool {
	if candidate == "" || !filepath.IsAbs(candidate) {
		return false
	}
	cleaned := filepath.Clean(candidate)
	if filepath.Dir(cleaned) == cleaned {
		return false
	}
	if samePath(cleaned, globalDir) || sameCanonicalPath(cleaned, globalDir) {
		return false
	}
	if home, err := os.UserHomeDir(); err == nil && home != "" && (samePath(cleaned, home) || sameCanonicalPath(cleaned, home)) {
		return false
	}
	return true
}

// ValidateHostedAbsoluteWorkspace validates a caller-supplied absolute
// workspace against the hosted broker's containment roots for projectPath
// before any filesystem side effects (such as launch-marker creation).
// Empty or relative workspaces return nil.
func ValidateHostedAbsoluteWorkspace(ctx context.Context, projectPath, workspace string) error {
	if workspace == "" || !filepath.IsAbs(workspace) {
		return nil
	}
	if projectPath == "" {
		return newWorkspaceNotPermittedError(api.WorkspaceNotPermittedReasonProjectPathUnresolved, errors.New("hosted workspace validation: target project is not specified"))
	}
	projectDir, err := config.GetResolvedProjectDir(projectPath)
	if err != nil {
		return newWorkspaceNotPermittedError(api.WorkspaceNotPermittedReasonProjectPathUnresolved, fmt.Errorf("resolve project path for hosted workspace validation: %w", err))
	}
	return validateHostedAbsoluteWorkspace(ctx, projectPath, projectDir, workspace)
}

// validateHostedAbsoluteWorkspace validates a caller-supplied absolute
// workspace against the hosted broker's containment roots before any
// filesystem side effects or existence probes.
func validateHostedAbsoluteWorkspace(ctx context.Context, projectPath, projectDir, workspace string) error {
	_, err := validateAndResolveHostedAbsoluteWorkspace(ctx, projectPath, projectDir, workspace)
	return err
}

// validateAndResolveHostedAbsoluteWorkspace validates an explicit workspace
// against the hosted broker's per-project containment roots and returns the
// canonical resolved workspace path from runtime.ValidateWorkspaceSource.
func validateAndResolveHostedAbsoluteWorkspace(ctx context.Context, projectPath, projectDir, workspace string) (string, error) {
	if err := pathcanon.ValidInputPath(workspace); err != nil {
		return "", newWorkspaceNotPermittedError(api.WorkspaceNotPermittedReasonInvalidSource, err)
	}
	absWorkspace, err := filepath.Abs(workspace)
	if err != nil {
		return "", newWorkspaceNotPermittedError(api.WorkspaceNotPermittedReasonInvalidSource, fmt.Errorf("failed to resolve absolute path for workspace %s: %w", workspace, err))
	}
	roots, err := hostedExplicitWorkspaceRoots(ctx, projectPath, projectDir)
	if err != nil {
		return "", newWorkspaceNotPermittedError(api.WorkspaceNotPermittedReasonRootsUnresolved, err)
	}
	contained := false
	for _, root := range roots {
		ok, werr := pathcanon.Within(root, absWorkspace)
		if werr != nil {
			return "", newWorkspaceNotPermittedError(api.WorkspaceNotPermittedReasonInvalidSource, werr)
		}
		if ok {
			contained = true
			break
		}
	}
	if !contained {
		return "", newWorkspaceNotPermittedError(api.WorkspaceNotPermittedReasonOutsidePermittedRoots, fmt.Errorf("workspace %q is outside the permitted project workspace root", workspace))
	}
	resolved, err := runtime.ValidateWorkspaceSource(absWorkspace, roots...)
	if err != nil {
		return "", newWorkspaceNotPermittedError(api.WorkspaceNotPermittedReasonInvalidSource, err)
	}
	return resolved, nil
}

// newWorkspaceNotPermittedError wraps a hosted explicit-workspace refusal as a
// typed LaunchFailure carrying a safe reason code so launches report
// workspace_not_permitted with fixed public text and never leak broker host
// paths.
func newWorkspaceNotPermittedError(reason string, err error) error {
	return &runtime.LaunchFailure{
		Code:   api.LaunchCodeWorkspaceNotPermitted,
		Step:   api.LaunchStepLaunching,
		Reason: reason,
		Err:    err,
	}
}
