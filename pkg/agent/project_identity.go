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
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strings"

	"github.com/GoogleCloudPlatform/scion/pkg/api"
	"github.com/GoogleCloudPlatform/scion/pkg/config"
	"github.com/GoogleCloudPlatform/scion/pkg/projectkeys"
	"github.com/GoogleCloudPlatform/scion/pkg/util/pathcanon"
)

// This file holds the one rule every project-scoped operation uses to
// decide whether a runtime entry stands for an agent of a project, so that
// the broker's lookups and this package's message, keys, stop and delete
// resolution treat entries without a project identity the same way.

// HasNoProjectIdentity reports whether an entry carries no project ID in
// either labels or fields (a container that predates project labels).
func HasNoProjectIdentity(a api.AgentInfo) bool {
	return projectkeys.ProjectIDFromLabels(a.Labels) == "" && a.ProjectID == ""
}

// InProjectStrict reports whether an entry is positively identified as
// belonging to projectID (label first, then the ProjectID field). An entry
// with no project identity does not match.
func InProjectStrict(a api.AgentInfo, projectID string) bool {
	if labelProjectID := projectkeys.ProjectIDFromLabels(a.Labels); labelProjectID != "" {
		return labelProjectID == projectID
	}
	return a.ProjectID != "" && a.ProjectID == projectID
}

// LegacyEntryInProject reports whether an entry with no project identity
// may stand for an agent of projectID: it must be a container (ContainerID
// set) whose recorded project path positively identifies as projectID
// (PathIdentifiesAs). Every project-scoped operation accepts such entries
// by this one rule, so they all resolve the same instance.
func LegacyEntryInProject(a api.AgentInfo, projectID string) bool {
	return a.ContainerID != "" && HasNoProjectIdentity(a) &&
		PathIdentifiesAs(a.ProjectPath, projectID)
}

// EntryInProject reports whether an entry may stand for an agent of
// projectID: positively identified as belonging to it (InProjectStrict), or
// an entry with no project identity accepted by LegacyEntryInProject.
func EntryInProject(a api.AgentInfo, projectID string) bool {
	return InProjectStrict(a, projectID) || LegacyEntryInProject(a, projectID)
}

// ScionEntry returns the .scion entry for path, which may be the project root
// or the .scion entry itself.
func ScionEntry(path string) string {
	abs, err := filepath.Abs(path)
	if err != nil {
		return ""
	}
	if filepath.Base(abs) == config.DotScion {
		return abs
	}
	return filepath.Join(abs, config.DotScion)
}

// readProjectIDStrict reads <entry>/project-id without following symlinks on
// entry itself or symlinks escaping entry. It distinguishes a missing
// directory/file (exists=false, err=nil) from a present valid project-id
// (exists=true, err=nil) and a present unreadable/invalid/escaping project-id
// or symlinked .scion entry (exists=true, err!=nil).
func readProjectIDStrict(entry string) (id string, exists bool, err error) {
	if entry == "" {
		return "", false, nil
	}
	info, lerr := os.Lstat(entry)
	if lerr != nil {
		if errors.Is(lerr, fs.ErrNotExist) {
			return "", false, nil
		}
		return "", true, lerr
	}
	if info.Mode()&os.ModeSymlink != 0 {
		return "", true, errors.New("project .scion entry is a symlink")
	}
	if !info.IsDir() {
		return "", false, nil
	}
	root, rerr := os.OpenRoot(entry)
	if rerr != nil {
		return "", true, rerr
	}
	defer func() { _ = root.Close() }()
	data, rerr := root.ReadFile(projectkeys.ProjectIDFile)
	if rerr != nil {
		if errors.Is(rerr, fs.ErrNotExist) {
			return "", false, nil
		}
		return "", true, rerr
	}
	trimmed := strings.TrimSpace(string(data))
	if verr := config.ValidateProjectID(trimmed); verr != nil {
		return "", true, verr
	}
	return trimmed, true, nil
}

// ProjectIDAtPath returns the project identity recorded at path, or "".
// For a .scion directory it is the project-id file (read without following
// symlinks on .scion or symlinks escaping .scion). For a local-backend
// hub-managed project workspace (~/.scion/projects/<slug>) without a .scion
// directory, it is the broker-private record in ~/.scion/broker-workspaces/<slug>.
// If path is a project's external config dir, which has no project-id file,
// the result is "".
func ProjectIDAtPath(path string) string {
	if path == "" {
		return ""
	}
	entry := ScionEntry(path)
	if entry == "" {
		return ""
	}
	if info, err := os.Lstat(entry); err == nil {
		if info.Mode()&os.ModeSymlink != 0 {
			return ""
		}
		if info.IsDir() {
			id, exists, rerr := readProjectIDStrict(entry)
			if exists && rerr == nil {
				return id
			}
			return ""
		}
	} else if !errors.Is(err, fs.ErrNotExist) {
		return ""
	}
	if id, ok := config.BrokerWorkspaceProjectID(path); ok {
		return id
	}
	return ""
}

// PathIdentifiesAs reports whether the project at path verifiably belongs to
// projectID: either its recorded identity (ProjectIDAtPath) equals projectID,
// or path is the project's external config dir
// ~/.scion/project-configs/<slug>__<short-id>/.scion, whose name encodes the
// project ID (non-git linked projects record that dir as the agent's project
// path). A projectID outside the project ID format never matches.
//
// When a project-id file or broker-workspace record is present at path, it is
// authoritative: a mismatch or an unreadable/invalid project-id file never
// falls through to short-ID matching.
func PathIdentifiesAs(path, projectID string) bool {
	if path == "" || config.ValidateProjectID(projectID) != nil {
		return false
	}
	entry := ScionEntry(path)
	if id, exists, err := readProjectIDStrict(entry); err != nil {
		return false
	} else if exists {
		return id == projectID
	}
	if id, ok := config.BrokerWorkspaceProjectID(path); ok {
		return id == projectID
	}
	slug, short, ok := externalConfigDirParts(path)
	if !ok || short != (config.ProjectMarker{ProjectID: projectID}).ShortUUID() {
		return false
	}
	// If a sibling hub-managed workspace or broker-workspace record exists
	// for this slug and records a different project ID, refuse the short-ID
	// match (two distinct projects can share an 8-character short ID prefix).
	if globalDir, err := config.GetGlobalDir(); err == nil {
		wsPath := filepath.Join(globalDir, config.ProjectsDir, slug)
		if recID, ok := config.BrokerWorkspaceProjectID(wsPath); ok && recID != projectID {
			return false
		}
		if projID, exists, err := readProjectIDStrict(filepath.Join(wsPath, config.DotScion)); err != nil || (exists && projID != projectID) {
			return false
		}
	}
	return true
}

// ExternalConfigShortID returns the short project ID encoded in path if path
// is an external project config dir ~/.scion/project-configs/<slug>__<short-id>/.scion.
// path is resolved through symlinks before it is split, so a path reached
// through a pre-rename entry (config.MigrateLegacyGlobalLayout leaves a
// symlink at each individual entry it moves, e.g.
// ~/.scion/grove-configs/<name> -> ../project-configs/<name>, while the
// legacy root itself stays a real directory) still identifies as this
// project's external config dir.
//
// The resolved directory must be a real directory strictly inside
// <globalDir>/project-configs (no symlinks below project-configs), have a
// canonical <slug>__<short-id> name, and contain scion external-config
// structure (agents/, settings.yaml, templates/, or project-id).
func ExternalConfigShortID(path string) (string, bool) {
	_, short, ok := externalConfigDirParts(path)
	return short, ok
}

func externalConfigDirParts(path string) (slug, short string, ok bool) {
	rawAbs, err := filepath.Abs(path)
	if err != nil {
		return "", "", false
	}
	if filepath.Base(rawAbs) != config.DotScion {
		return "", "", false
	}
	globalDir, err := config.GetGlobalDir()
	if err != nil {
		return "", "", false
	}
	configsDir := filepath.Join(globalDir, config.ProjectConfigsDir)

	// Verify pre-resolution containment inside globalDir before dereferencing
	// symlinks, so a symlink located outside globalDir pointing into
	// <globalDir>/project-configs/<name> is rejected. Allow both
	// <globalDir>/project-configs/<name>/.scion and pre-migration
	// <globalDir>/grove-configs/<name>/.scion.
	rawProjectDir := filepath.Dir(rawAbs)
	rawParent := filepath.Dir(rawProjectDir)
	rawGrandparent := filepath.Dir(rawParent)
	if withinGlobal, gerr := pathcanon.Within(globalDir, rawParent); gerr != nil || !withinGlobal {
		return "", "", false
	}
	if !projectkeys.ResolvedPathEqual(rawGrandparent, globalDir) {
		return "", "", false
	}
	// Reject a symlinked .scion component before resolution.
	if info, lerr := os.Lstat(rawAbs); lerr != nil || info.Mode()&os.ModeSymlink != 0 || !info.IsDir() {
		return "", "", false
	}
	// When already under project-configs, reject symlinks on <slug>__<short-id>
	// before resolution (even if the symlink target lies inside project-configs).
	if projectkeys.ResolvedPathEqual(rawParent, configsDir) {
		if info, lerr := os.Lstat(rawProjectDir); lerr != nil || info.Mode()&os.ModeSymlink != 0 || !info.IsDir() {
			return "", "", false
		}
	}

	abs := projectkeys.ResolvePathForCompare(rawAbs)
	if filepath.Base(abs) != config.DotScion {
		return "", "", false
	}
	within, err := pathcanon.Within(configsDir, abs)
	if err != nil || !within {
		return "", "", false
	}
	projectDir := filepath.Dir(abs)
	parent := filepath.Dir(projectDir)
	if !projectkeys.ResolvedPathEqual(parent, configsDir) {
		return "", "", false
	}
	// Both <slug>__<short-id> and its .scion child must be real directories,
	// not symlinks below project-configs.
	if info, err := os.Lstat(projectDir); err != nil || info.Mode()&os.ModeSymlink != 0 || !info.IsDir() {
		return "", "", false
	}
	if info, err := os.Lstat(abs); err != nil || info.Mode()&os.ModeSymlink != 0 || !info.IsDir() {
		return "", "", false
	}
	name := filepath.Base(projectDir)
	i := strings.LastIndex(name, "__")
	if i <= 0 || i+2 >= len(name) {
		return "", "", false
	}
	slug, short = name[:i], name[i+2:]
	if slug == "." || strings.Contains(slug, "..") || strings.ContainsAny(slug, "/\\\x00") {
		return "", "", false
	}
	if !isValidShortID(short) {
		return "", "", false
	}
	if !hasExternalConfigContent(abs) {
		return "", "", false
	}
	return slug, short, true
}

// isValidShortID reports whether s matches the grammar of ProjectMarker.ShortUUID
// for a valid project ID: 1 to 8 ASCII letters or digits.
func isValidShortID(s string) bool {
	if len(s) == 0 || len(s) > 8 {
		return false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		isLetter := (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z')
		isDigit := c >= '0' && c <= '9'
		if !isLetter && !isDigit {
			return false
		}
	}
	return true
}

// hasExternalConfigContent reports whether scionDir contains at least one
// expected scion external-config entry (agents/, templates/, settings.yaml, or
// project-id), checked through os.Root so symlinks escaping scionDir are not
// accepted.
func hasExternalConfigContent(scionDir string) bool {
	root, err := os.OpenRoot(scionDir)
	if err != nil {
		return false
	}
	defer func() { _ = root.Close() }()
	for _, dirName := range []string{"agents", "templates"} {
		if info, err := root.Lstat(dirName); err == nil && info.Mode()&os.ModeSymlink == 0 && info.IsDir() {
			return true
		}
	}
	for _, fileName := range []string{"settings.yaml", projectkeys.ProjectIDFile} {
		if info, err := root.Lstat(fileName); err == nil && info.Mode()&os.ModeSymlink == 0 && info.Mode().IsRegular() {
			return true
		}
	}
	return false
}
