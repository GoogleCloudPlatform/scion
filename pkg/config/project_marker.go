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
	"regexp"
	"strings"

	"github.com/GoogleCloudPlatform/scion/pkg/api"
	"github.com/GoogleCloudPlatform/scion/pkg/projectkeys"
	"github.com/GoogleCloudPlatform/scion/pkg/scionfs"
)

// ProjectMarker holds the project identity fields used to derive a project's
// external project-config directory name (<slug>__<short-uuid>) under
// ~/.scion/project-configs/.
type ProjectMarker struct {
	ProjectID   string `yaml:"project-id"`
	ProjectName string `yaml:"project-name"`
	ProjectSlug string `yaml:"project-slug"`
	Type        string `yaml:"type,omitempty"` // legacy field retained only for dir-name/compat structs
}

// ErrInvalidProjectID reports a project ID that does not match the project
// ID format accepted by ValidateProjectID.
var ErrInvalidProjectID = errors.New("invalid project ID")

// projectIDPattern is the project ID format. GenerateProjectID produces
// canonical UUIDs, which match it; it also admits other tokens of up to 128
// letters, digits, '.', '_' and '-' that start with a letter or digit. Every
// matching ID is a single, non-special path element.
var projectIDPattern = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,127}$`)

// ValidateProjectID returns an error wrapping ErrInvalidProjectID unless id
// matches the project ID format.
func ValidateProjectID(id string) error {
	if !projectIDPattern.MatchString(id) {
		return fmt.Errorf("%w: %q", ErrInvalidProjectID, id)
	}
	return nil
}

// invalidShortID is the ShortUUID of a project ID that fails
// ValidateProjectID. It contains a '-', which never appears in the short form
// of a valid ID, so it cannot coincide with one.
const invalidShortID = "invalid-id"

// ShortUUID returns a short form of the project ID for use in directory names.
// The result is always a single path element: an ID that fails
// ValidateProjectID yields a fixed placeholder.
func (m ProjectMarker) ShortUUID() string {
	if ValidateProjectID(m.ProjectID) != nil {
		return invalidShortID
	}
	id := strings.ReplaceAll(m.ProjectID, "-", "")
	if len(id) > 8 {
		return id[:8]
	}
	return id
}

// DirName returns the directory name used under ~/.scion/project-configs/.
// The result is always a single path element: a slug containing a path
// separator or NUL is replaced by its slugified form.
func (m ProjectMarker) DirName() string {
	slug := m.ProjectSlug
	if strings.ContainsAny(slug, "/\\\x00") {
		slug = api.Slugify(slug)
	}
	return fmt.Sprintf("%s__%s", slug, m.ShortUUID())
}

// projectDirSlugPattern is the grammar api.Slugify produces: lowercase
// letters, digits and inner dashes, at most api.MaxSlugLength characters.
var projectDirSlugPattern = regexp.MustCompile(`^[a-z0-9](?:[a-z0-9-]{0,61}[a-z0-9])?$`)

// projectShortIDPattern is the grammar of ShortUUID for a valid project ID:
// up to eight letters or digits.
var projectShortIDPattern = regexp.MustCompile(`^[A-Za-z0-9]{1,8}$`)

// HasCanonicalDirName reports whether DirName is built from a slug in the
// api.Slugify grammar and the short form of a valid project ID. Callers
// that derive a project's external config dir from trusted inputs use
// only such a name as a path component.
func (m ProjectMarker) HasCanonicalDirName() bool {
	return projectDirSlugPattern.MatchString(m.ProjectSlug) && projectShortIDPattern.MatchString(m.ShortUUID())
}

// ExternalProjectPath returns the absolute path to the external project config
// directory: ~/.scion/project-configs/<project-slug>__<short-uuid>/.scion/
// It returns an error if the project ID does not match the project ID format.
func (m ProjectMarker) ExternalProjectPath() (string, error) {
	if err := ValidateProjectID(m.ProjectID); err != nil {
		return "", err
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return "", err
	}

	return filepath.Join(home, GlobalDir, ProjectConfigsDir, m.DirName(), DotScion), nil
}

// IsHubContext returns true if hub context environment variables are available,
// indicating the CLI is running inside a hub-connected agent container where
// project data should be accessed via the Hub API rather than the local filesystem.
// Checks SCION_HUB_ENDPOINT (primary), SCION_HUB_URL (legacy), and
// SCION_PROJECT_ID (always set for broker-dispatched agents).
func IsHubContext() bool {
	return os.Getenv("SCION_HUB_ENDPOINT") != "" ||
		os.Getenv("SCION_HUB_URL") != "" ||
		os.Getenv(projectkeys.EnvProjectID) != ""
}

// ExtractSlugFromExternalDir extracts the project slug from an external
// project-config directory name in the format "slug__shortuuid".
func ExtractSlugFromExternalDir(dirName string) string {
	if parts := strings.SplitN(dirName, "__", 2); len(parts) == 2 {
		return parts[0]
	}
	return ""
}

// MaxProjectIDFileBytes is the uniform upper bound on bytes read from a
// .scion/project-id file (far above the 128-byte ValidateProjectID maximum,
// matching pkg/hub's project-id read bound). Files exceeding this limit fail
// closed with ErrProjectIDFileTooLarge rather than returning a partial read.
const MaxProjectIDFileBytes int64 = 4 << 10

// ErrProjectIDFileTooLarge reports a .scion/project-id file whose size
// exceeds MaxProjectIDFileBytes.
var ErrProjectIDFileTooLarge = errors.New("project-id file exceeds size limit")

// ReadProjectID reads the project-id file from a git project's .scion
// directory via ReadProjectIDStrict: it refuses symlinks and Windows reparse
// points on projectDir or project-id, requires projectDir to be a directory
// and project-id to be a regular file, enforces MaxProjectIDFileBytes (failing
// closed with ErrProjectIDFileTooLarge), and validates the trimmed ID with
// ValidateProjectID (returning an error wrapping ErrInvalidProjectID on
// mismatch).
func ReadProjectID(projectDir string) (string, error) {
	return ReadProjectIDStrict(projectDir)
}

// ReadProjectIDStrict reads <projectDir>/project-id through scionfs without
// following symlinks or Windows reparse points on projectDir or on project-id
// itself, requires projectDir to be a directory and project-id to be a regular
// file, enforces MaxProjectIDFileBytes (failing closed with
// ErrProjectIDFileTooLarge), and validates the trimmed ID with
// ValidateProjectID.
//
// Missing projectDir or project-id returns an error matching fs.ErrNotExist.
// Non-directory projectDir returns an error wrapping scionfs.ErrNotDirectory;
// symlinked or reparse-point projectDir or project-id returns an error
// wrapping scionfs.ErrSymlink; non-regular project-id returns an error
// wrapping scionfs.ErrNotRegular.
func ReadProjectIDStrict(projectDir string) (string, error) {
	if projectDir == "" {
		return "", fs.ErrNotExist
	}
	dir, err := scionfs.Open(projectDir, scionfs.Options{
		MaxReadBytes: MaxProjectIDFileBytes,
	})
	if err != nil {
		if sentinel := scionfsSentinel(err); sentinel != nil {
			return "", &fs.PathError{Op: "open", Path: projectDir, Err: sentinel}
		}
		return "", err
	}
	defer func() { _ = dir.Close() }()

	filePath := filepath.Join(projectDir, projectkeys.ProjectIDFile)
	data, err := dir.ReadFile(projectkeys.ProjectIDFile)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return "", err
		}
		if errors.Is(err, scionfs.ErrTooLarge) {
			return "", &fs.PathError{
				Op:   "read",
				Path: projectkeys.ProjectIDFile,
				Err:  fmt.Errorf("%w: exceeds %d bytes", ErrProjectIDFileTooLarge, MaxProjectIDFileBytes),
			}
		}
		if sentinel := scionfsSentinel(err); sentinel != nil {
			return "", &fs.PathError{Op: "open", Path: projectkeys.ProjectIDFile, Err: sentinel}
		}
		var pe *fs.PathError
		if errors.As(err, &pe) {
			if pe.Path == projectkeys.ProjectIDFile {
				return "", err
			}
			return "", &fs.PathError{Op: pe.Op, Path: projectkeys.ProjectIDFile, Err: pe.Err}
		}
		return "", &fs.PathError{Op: "open", Path: projectkeys.ProjectIDFile, Err: err}
	}
	return checkedProjectID(filePath, strings.TrimSpace(string(data)))
}

// scionfsSentinel returns the matched scionfs sentinel error so *fs.PathError
// wrappers carry a path-free cause in Err (leaving the path only in Path).
func scionfsSentinel(err error) error {
	for _, sentinel := range []error{
		scionfs.ErrSymlink,
		scionfs.ErrNotRegular,
		scionfs.ErrNotDirectory,
		scionfs.ErrModeTooOpen,
		scionfs.ErrOwnership,
		scionfs.ErrHardLinked,
		scionfs.ErrEscape,
		scionfs.ErrTooLarge,
	} {
		if errors.Is(err, sentinel) {
			return sentinel
		}
	}
	return nil
}

// readProjectIDInDir is ReadProjectIDStrict for project setup and shared-config
// identity checks inside pkg/config.
func readProjectIDInDir(projectDir string) (string, error) {
	return ReadProjectIDStrict(projectDir)
}

// checkedProjectID returns id if it matches the project ID format, and
// otherwise an error naming the file it was read from.
func checkedProjectID(path, id string) (string, error) {
	if err := ValidateProjectID(id); err != nil {
		return "", fmt.Errorf("project-id at %s: %w", path, err)
	}
	return id, nil
}

// mkdirUnderProjectConfigs creates dir and any missing parents under
// ~/.scion/project-configs through scionfs.OpenCreate under PolicyPrivateState,
// refusing symlinks and group/world-writable directories at every component.
func mkdirUnderProjectConfigs(dir string, perm os.FileMode) error {
	globalDir, err := GetGlobalDir()
	if err != nil {
		return err
	}
	cleanGlobal := filepath.Clean(globalDir)
	parent := filepath.Join(cleanGlobal, ProjectConfigsDir)
	rel, err := filepath.Rel(parent, filepath.Clean(dir))
	if err != nil || rel == "." || !filepath.IsLocal(rel) {
		return fmt.Errorf("directory %s is not below %s", dir, parent)
	}
	d, err := scionfs.OpenCreate(
		filepath.Dir(cleanGlobal),
		path.Join(filepath.Base(cleanGlobal), ProjectConfigsDir, filepath.ToSlash(rel)),
		perm,
		scionfs.Options{Policy: scionfs.PolicyPrivateState},
	)
	if err != nil {
		return err
	}
	return d.Close()
}

// WriteProjectID writes a project-id file to a git project's .scion directory
// through scionfs without following symlinks or Windows reparse points on
// projectDir or on project-id itself, refusing non-regular targets.
func WriteProjectID(projectDir string, projectID string) error {
	dir, err := scionfs.Open(projectDir, scionfs.Options{})
	if err != nil {
		if sentinel := scionfsSentinel(err); sentinel != nil {
			return &fs.PathError{Op: "open", Path: projectDir, Err: sentinel}
		}
		return err
	}
	defer func() { _ = dir.Close() }()

	if err := dir.WriteFileAtomic(projectkeys.ProjectIDFile, []byte(projectID+"\n"), 0644); err != nil {
		if sentinel := scionfsSentinel(err); sentinel != nil {
			return &fs.PathError{Op: "write", Path: projectkeys.ProjectIDFile, Err: sentinel}
		}
		return err
	}
	return nil
}

// WriteProjectIDStrict writes <projectDir>/project-id as a regular file through
// scionfs without following symlinks or Windows reparse points on projectDir or
// on project-id itself. projectID must satisfy ValidateProjectID.
func WriteProjectIDStrict(projectDir string, projectID string) error {
	if err := ValidateProjectID(projectID); err != nil {
		return err
	}
	if projectDir == "" {
		return fs.ErrNotExist
	}
	dir, err := scionfs.Open(projectDir, scionfs.Options{})
	if err != nil {
		return err
	}
	defer func() { _ = dir.Close() }()
	return dir.WriteFileAtomic(projectkeys.ProjectIDFile, []byte(projectID+"\n"), 0o644)
}

// writeProjectIDInDir is WriteProjectID for project setup: the file is
// written through an os.Root opened on projectDir, so a project-id entry
// that is a symbolic link leading out of projectDir is refused rather than
// followed.
func writeProjectIDInDir(projectDir string, projectID string) error {
	root, err := os.OpenRoot(projectDir)
	if err != nil {
		return err
	}
	defer func() { _ = root.Close() }()
	return root.WriteFile(projectkeys.ProjectIDFile, []byte(projectID+"\n"), 0644)
}

// readFileInDir reads the file name inside dir through an os.Root opened on
// dir, so an entry that is a symbolic link leading out of dir is refused
// rather than followed. A missing dir or file reports an error for which
// os.IsNotExist is true.
func readFileInDir(dir, name string) ([]byte, error) {
	root, err := os.OpenRoot(dir)
	if err != nil {
		return nil, err
	}
	defer func() { _ = root.Close() }()
	return root.ReadFile(name)
}

// mkdirAllInDir creates the directory name, and any missing parents, inside
// dir through an os.Root opened on dir, so an existing entry that is a
// symbolic link leading out of dir is refused rather than followed.
func mkdirAllInDir(dir, name string, perm os.FileMode) error {
	root, err := os.OpenRoot(dir)
	if err != nil {
		return err
	}
	defer func() { _ = root.Close() }()
	return root.MkdirAll(name, perm)
}

// GetGitProjectExternalConfigDir returns the external config directory for a git project.
// Git projects store settings and templates externally at ~/.scion/project-configs/<slug>__<uuid>/.scion/
// while keeping worktrees in-repo.
// Returns ("", nil) if the project-id file does not exist (not yet initialized for split storage).
func GetGitProjectExternalConfigDir(projectDir string) (string, error) {
	if IsSharedProjectConfigDir(projectDir) {
		// A shared project configuration is its own config dir.
		return "", nil
	}
	projectID, err := ReadProjectID(projectDir)
	if err != nil {
		if os.IsNotExist(err) {
			return "", nil
		}
		return "", err
	}

	projectName := GetProjectName(projectDir)
	projectSlug := api.Slugify(projectName)
	marker := &ProjectMarker{
		ProjectID:   projectID,
		ProjectName: projectName,
		ProjectSlug: projectSlug,
	}

	return marker.ExternalProjectPath()
}

// GetGitProjectExternalAgentsDir returns the external agents directory for a git project.
// Git projects store agent homes externally at ~/.scion/project-configs/<slug>__<uuid>/.scion/agents/
// while keeping worktrees in-repo.
// Returns ("", nil) if the project-id file does not exist (not yet initialized for split storage).
func GetGitProjectExternalAgentsDir(projectDir string) (string, error) {
	projectID, err := ReadProjectID(projectDir)
	if err != nil {
		if os.IsNotExist(err) {
			return "", nil
		}
		return "", err
	}

	projectName := GetProjectName(projectDir)
	projectSlug := api.Slugify(projectName)
	marker := &ProjectMarker{
		ProjectID:   projectID,
		ProjectName: projectName,
		ProjectSlug: projectSlug,
	}

	extPath, err := marker.ExternalProjectPath()
	if err != nil {
		return "", err
	}
	return filepath.Join(extPath, "agents"), nil
}

// GetAgentHomePath returns the correct home directory path for an agent.
// For git projects with split storage (project-id file exists), this returns
// the external path under ~/.scion/project-configs/.
// For non-git projects (projectDir already resolved to external via marker),
// or git projects without split storage, returns the in-repo path.
func GetAgentHomePath(projectDir, agentName string) string {
	if externalDir, err := GetGitProjectExternalAgentsDir(projectDir); err == nil && externalDir != "" {
		return filepath.Join(externalDir, agentName, "home")
	}
	return filepath.Join(projectDir, "agents", agentName, "home")
}

// SelectAgentsRoot returns the directory GetAgentDir addresses a given
// agent's directory under, for the same (projectDir, sharedWorkspace)
// inputs: the external agents directory when sharedWorkspace is true and one
// is configured, otherwise <projectDir>/agents. GetAgentDir is defined in
// terms of this function so the two can never select different roots; a
// caller that needs to confirm a computed agent directory is still under
// the intended root (for example, before a directory removal) should
// recompute the root with this function rather than assuming
// <projectDir>/agents.
func SelectAgentsRoot(projectDir string, sharedWorkspace bool) string {
	// A shared project configuration keeps every agent's state in the
	// broker-local external root, whatever the sharing mode.
	if root, ok, _ := sharedProjectExternalAgentsDir(projectDir); ok {
		// Never the in-project agents root, which is on the share; on an
		// error root is the unused empty-slug broker-local root.
		return root
	}
	if sharedWorkspace {
		if externalDir, err := GetGitProjectExternalAgentsDir(projectDir); err == nil && externalDir != "" {
			return externalDir
		}
	}
	return filepath.Join(projectDir, "agents")
}

// GetAgentDir returns the broker-side directory for an agent's per-agent state
// files (prompt.md, scion-agent.json, and — in worktree mode — the workspace
// subdir).
//
// For shared-workspace git projects (sharedWorkspace == true and a project-id
// marker exists), this returns the external path under
// ~/.scion/project-configs/<slug>__<uuid>/.scion/agents/<name>/ so that sibling
// agents do not see each other's state via the shared /workspace mount. See
// .design/hub-shared-workspace-isolation.md for the threat model.
//
// For all other modes (worktree mode, non-git projects, or shared-workspace
// projects without an initialized project-id), this returns the in-project path
// <projectDir>/agents/<name>/ — preserving the worktree-relative layout that
// git's worktree pointers depend on.
func GetAgentDir(projectDir, agentName string, sharedWorkspace bool) string {
	if dir, ok, _ := sharedProjectAgentDir(projectDir, agentName); ok {
		return dir
	}
	return filepath.Join(SelectAgentsRoot(projectDir, sharedWorkspace), agentName)
}

// ResolveAgentDir returns the broker-side per-agent state directory when the
// shared-workspace mode is not known to the caller. It probes the external
// path first (used by shared-workspace projects), then falls back to the
// in-project path. A read-time companion to GetAgentDir, used by code paths
// that look up an existing agent by name without carrying the
// sharedWorkspace flag through the call stack.
//
// Returns the external path only when a project-id marker exists *and* the
// external per-agent directory contains scion-agent.json (which never lives
// external in worktree mode — only home/ does). Otherwise returns the
// in-project path.
func ResolveAgentDir(projectDir, agentName string) string {
	if dir, ok, _ := sharedProjectAgentDir(projectDir, agentName); ok {
		return dir
	}
	if externalDir, err := GetGitProjectExternalAgentsDir(projectDir); err == nil && externalDir != "" {
		ext := filepath.Join(externalDir, agentName)
		if _, err := os.Stat(filepath.Join(ext, "scion-agent.json")); err == nil {
			return ext
		}
	}
	return filepath.Join(projectDir, "agents", agentName)
}

// HarnessInputsRecordDirName is the directory, inside an agent's directory
// (config.ResolveAgentDir / GetAgentDir), where the control plane records
// the per-agent inputs it stages for a container-script harness. It sits
// outside every container mount scion computes for the agent; see
// pkg/runtime's TestHarnessInputsRecordOutsideScionMounts.
const HarnessInputsRecordDirName = "harness-inputs"

// HarnessSecretsRecordDirName is the directory, inside an agent's directory
// next to HarnessInputsRecordDirName, where the control plane records the
// secret files it staged for a container-script harness (mode 0700, files
// 0600), so they can be restored on later starts. It sits outside every
// container mount scion computes for the agent; see pkg/runtime's
// TestHarnessInputsRecordOutsideScionMounts.
const HarnessSecretsRecordDirName = "harness-secrets"

// RerenderRecordFileName is the broker-side file, inside an agent's
// directory next to scion-agent.json, where the start-time re-render of
// provision-rendered files (pkg/agent's rerender record) keeps a
// fingerprint of what it last rendered. It sits outside every container
// mount scion computes for the agent; see pkg/runtime's
// TestHarnessInputsRecordOutsideScionMounts.
const RerenderRecordFileName = "rerender-record.json"

// ImageProvenanceFileName is the broker-side file, inside an agent's
// directory next to scion-agent.json, where ProvisionAgent records each image
// input it saw (pkg/agent's image provenance). It sits outside every
// container mount scion computes for the agent; see pkg/runtime's
// TestHarnessInputsRecordOutsideScionMounts.
const ImageProvenanceFileName = "image-provenance.json"

// ErrAgentStateDirUnavailable reports that an agent's broker-side state
// directory cannot be used for a shared-workspace agent: the external agents
// root cannot be determined (no Hub project ID and no project-id marker), or
// (wrapped by callers) the external agent dir a restart needs is absent.
// Agent state for such a project is never placed in, or read from, the
// in-project agents root, which sits inside the shared workspace mount.
// Brokers map it to 409 (re-provision); see IsAgentStateConflict.
var ErrAgentStateDirUnavailable = errors.New("agent state directory unavailable")

// ErrAgentStateConflict reports that an agent's broker-side state exists but
// cannot be used as recorded (for example an unusable image-provenance
// record). Like ErrAgentStateDirUnavailable, the remedy is to re-provision the
// agent, and brokers map it to 409; IsAgentStateConflict matches both.
var ErrAgentStateConflict = errors.New("agent state conflict")

// IsAgentStateConflict reports whether err is one of the agent-state errors a
// broker answers with 409 (re-provision): ErrAgentStateDirUnavailable or
// ErrAgentStateConflict.
func IsAgentStateConflict(err error) bool {
	return errors.Is(err, ErrAgentStateDirUnavailable) || errors.Is(err, ErrAgentStateConflict)
}

// AgentsRootForProject returns the agents root a start, restart or provision
// addresses an agent's broker-side state under:
//
//   - not shared: <projectDir>/agents;
//   - shared, with a Hub-supplied project ID: the external root
//     ~/.scion/project-configs/<slug>__<id>/.scion/agents derived from that ID
//     (the same naming GetGitProjectExternalAgentsDir uses); the project-id
//     marker inside projectDir does not affect it;
//   - shared, without a Hub project ID (a local CLI start): the external root
//     from the project-id marker, as GetGitProjectExternalAgentsDir;
//   - shared, but no external root can be determined: ErrAgentStateDirUnavailable,
//     never <projectDir>/agents.
//
// It does not check existence; callers decide whether the agent's dir must
// already exist.
func AgentsRootForProject(projectDir string, sharedWorkspace bool, hubProjectID string) (string, error) {
	// A shared project configuration: the broker-local external root, for
	// every sharing mode, and only for the project it names.
	if id, ok := sharedProjectConfigID(projectDir); ok {
		if hubProjectID != "" && hubProjectID != id {
			return "", fmt.Errorf("%w: the shared project configuration names another project", ErrAgentStateDirUnavailable)
		}
		root, _, err := sharedProjectExternalAgentsDir(projectDir)
		if err != nil {
			return "", fmt.Errorf("%w: %v", ErrAgentStateDirUnavailable, err)
		}
		return root, nil
	}
	if !sharedWorkspace {
		return filepath.Join(projectDir, "agents"), nil
	}
	if hubProjectID != "" {
		projectName := GetProjectName(projectDir)
		marker := &ProjectMarker{
			ProjectID:   hubProjectID,
			ProjectName: projectName,
			ProjectSlug: api.Slugify(projectName),
		}
		extPath, err := marker.ExternalProjectPath()
		if err != nil {
			return "", err
		}
		return filepath.Join(extPath, "agents"), nil
	}
	ext, err := GetGitProjectExternalAgentsDir(projectDir)
	if err != nil {
		return "", err
	}
	if ext == "" {
		return "", fmt.Errorf("%w: shared-workspace project has no external agents root", ErrAgentStateDirUnavailable)
	}
	return ext, nil
}

// AgentDirForProject is filepath.Join(AgentsRootForProject(...), agentName),
// after checking that agentName is a single clean path element under that
// root.
func AgentDirForProject(projectDir, agentName string, sharedWorkspace bool, hubProjectID string) (string, error) {
	root, err := AgentsRootForProject(projectDir, sharedWorkspace, hubProjectID)
	if err != nil {
		return "", err
	}
	root = filepath.Clean(root)
	dir := filepath.Clean(filepath.Join(root, agentName))
	if filepath.Dir(dir) != root || filepath.Base(dir) != agentName {
		return "", fmt.Errorf("agent %q is not a single path element under %s", agentName, root)
	}
	if IsSharedProjectConfigDir(projectDir) {
		// An agent provisioned before its project's configuration moved to
		// the project root keeps its in-project state (look-up fallback).
		if resolved, ok, err := sharedProjectAgentDir(projectDir, agentName); ok && err == nil {
			return resolved, nil
		}
	}
	return dir, nil
}
