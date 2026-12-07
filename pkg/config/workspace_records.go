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
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/GoogleCloudPlatform/scion/pkg/api"
	"github.com/GoogleCloudPlatform/scion/pkg/scionfs"
)

// Broker workspace records name the hub-managed project workspaces
// (~/.scion/projects/<slug>) a runtime broker populated from a workspace
// upload. Each record is a file named after the project slug, holding
// exactly the hub project ID. The record directory sits directly in the
// global directory, outside every workspace tree.
const (
	// BrokerWorkspacesDir holds records written by a runtime broker for
	// the workspaces it populated from a workspace upload.
	BrokerWorkspacesDir = "broker-workspaces"
)

// BrokerWorkspaceRecordPath returns <globalDir>/broker-workspaces/<slug>.
func BrokerWorkspaceRecordPath(slug string) (string, error) {
	return workspaceRecordPath(BrokerWorkspacesDir, slug)
}

func workspaceRecordPath(dir, slug string) (string, error) {
	if !isSinglePathElement(slug) {
		return "", fmt.Errorf("invalid project slug for workspace record")
	}
	globalDir, err := GetGlobalDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(globalDir, dir, slug), nil
}

// WriteWorkspaceRecord atomically writes projectID, exactly, as the record at
// recordPath through scionfs under PolicyPrivateState.
func WriteWorkspaceRecord(recordPath, projectID string) error {
	clean := filepath.Clean(recordPath)
	parent := filepath.Dir(clean)
	name := filepath.Base(clean)
	d, ok, err := openCreatePrivateStateDir(parent, 0o755)
	if err != nil {
		return err
	}
	if !ok {
		d, err = openCreateScionDir(parent, 0o755, scionfs.Options{Policy: scionfs.PolicyPrivateState})
		if err != nil {
			return err
		}
	}
	defer func() { _ = d.Close() }()
	return d.WriteFileAtomic(name, []byte(projectID), 0o644)
}

// ReadWorkspaceRecord returns the exact content of the record at path.
func ReadWorkspaceRecord(path string) (string, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return "", err
	}
	return string(data), nil
}

// BrokerWorkspaceProjectID returns the hub project ID recorded in
// <globalDir>/broker-workspaces/<slug> when projectPath is a local-backend
// hub-managed project workspace (<globalDir>/projects/<slug> or
// <globalDir>/projects/<slug>/.scion). Returns ("", false) when projectPath
// is not a direct child of <globalDir>/projects, when no broker workspace
// record exists, or when the recorded project ID is invalid.
func BrokerWorkspaceProjectID(projectPath string) (string, bool) {
	slug, ok := brokerWorkspaceSlug(projectPath)
	if !ok {
		return "", false
	}
	recordPath, err := BrokerWorkspaceRecordPath(slug)
	if err != nil {
		return "", false
	}
	projectID, err := ReadWorkspaceRecord(recordPath)
	if err != nil {
		return "", false
	}
	projectID = strings.TrimSpace(projectID)
	if projectID == "" || ValidateProjectID(projectID) != nil {
		return "", false
	}
	return projectID, true
}

// ResolveBrokerWorkspaceConfigDir returns the external project-config .scion
// directory (<globalDir>/project-configs/<slug>__<id8>/.scion) for a
// local-backend hub-managed project workspace (<globalDir>/projects/<slug> or
// <globalDir>/projects/<slug>/.scion) identified by its broker-private record
// in <globalDir>/broker-workspaces/<slug>.
func ResolveBrokerWorkspaceConfigDir(projectPath string) (string, bool) {
	slug, ok := brokerWorkspaceSlug(projectPath)
	if !ok {
		return "", false
	}
	projectID, ok := BrokerWorkspaceProjectID(projectPath)
	if !ok {
		return "", false
	}
	extPath, err := (ProjectMarker{ProjectID: projectID, ProjectSlug: slug}).ExternalProjectPath()
	if err != nil || extPath == "" {
		return "", false
	}
	return extPath, true
}

// brokerWorkspaceSlug extracts <slug> when projectPath is
// <globalDir>/projects/<slug> or <globalDir>/projects/<slug>/.scion.
func brokerWorkspaceSlug(projectPath string) (string, bool) {
	if projectPath == "" {
		return "", false
	}
	abs, err := filepath.Abs(projectPath)
	if err != nil {
		return "", false
	}
	if filepath.Base(abs) == DotScion {
		abs = filepath.Dir(abs)
	}
	globalDir, err := GetGlobalDir()
	if err != nil {
		return "", false
	}
	projectsDir := filepath.Join(globalDir, ProjectsDir)
	if resolvePathForComparison(filepath.Dir(abs)) != resolvePathForComparison(projectsDir) {
		return "", false
	}
	slug := filepath.Base(abs)
	if !isSinglePathElement(slug) {
		return "", false
	}
	return slug, true
}

// ConfinedProjectConfigRoot returns the project config directory
// ~/.scion/project-configs/<slug>__<id8> for slug and projectID. ok is false
// unless slug and projectID are single path elements (non-empty, not ".",
// no "..", no path separator, no NUL byte; this includes the hub's project
// slug rules)
// and the result is a direct child of the project-configs directory named
// exactly <slug>__<id8>. Callers apply the project ID grammar themselves.
func ConfinedProjectConfigRoot(slug, projectID string) (root string, ok bool) {
	if !isSinglePathElement(slug) || !isSinglePathElement(projectID) {
		return "", false
	}
	globalDir, err := GetGlobalDir()
	if err != nil {
		return "", false
	}
	marker := ProjectMarker{ProjectID: projectID, ProjectSlug: slug}
	configsDir := filepath.Join(globalDir, ProjectConfigsDir)
	root = filepath.Join(configsDir, marker.DirName())
	if filepath.Dir(root) != configsDir || filepath.Base(root) != marker.DirName() {
		return "", false
	}
	return root, true
}

// isSinglePathElement reports whether s is a single clean path element: a
// non-empty component other than "." that contains no "..", no path
// separator and no NUL byte.
func isSinglePathElement(s string) bool {
	return s != "" && s != "." && !strings.Contains(s, "..") && !strings.ContainsAny(s, "/\\\x00")
}

// WorkspaceIdentity is the project identity recorded in a workspace's .scion
// directory.
type WorkspaceIdentity struct {
	// ScionPath is <workspace>/.scion.
	ScionPath string
	// ID is the recorded project ID; empty for a directory without a
	// project-id file.
	ID string
	// Slug is the slug derived from the workspace directory name.
	Slug string
}

// ReadWorkspaceIdentity reads the project identity of the workspace at
// workspacePath. It returns (nil, nil) when the workspace has no .scion
// entry, and an error for a .scion entry that is not a directory.
func ReadWorkspaceIdentity(workspacePath string) (*WorkspaceIdentity, error) {
	scionPath := filepath.Join(workspacePath, DotScion)
	info, err := os.Lstat(scionPath)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, nil
		}
		return nil, err
	}
	if !info.IsDir() {
		return nil, fmt.Errorf("unsupported .scion entry type")
	}
	id, err := ReadProjectID(scionPath)
	if err != nil && !os.IsNotExist(err) {
		return nil, err
	}
	return &WorkspaceIdentity{ScionPath: scionPath, ID: id, Slug: api.Slugify(GetProjectName(scionPath))}, nil
}

// Matches reports whether the identity already is projectID.
// The slug of a directory identity follows from the workspace path and is
// not compared.
func (w *WorkspaceIdentity) Matches(_ string, projectID string) bool {
	return w.ID == projectID
}

// Write records projectID in the workspace's .scion directory.
func (w *WorkspaceIdentity) Write(_ string, projectID string) error {
	return WriteProjectID(w.ScionPath, projectID)
}
