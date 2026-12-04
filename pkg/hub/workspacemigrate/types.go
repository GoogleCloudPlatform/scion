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

// Package workspacemigrate implements the in-place project workspace-mode
// migration state machine, preflight checks, and filesystem mover
// (ptone/scion#10857).
package workspacemigrate

import (
	"context"
	"errors"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/api"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
)

// Default values for migration requests.
const (
	DefaultPreserveAs  = "orig-workspace"
	DefaultBranch      = "main"
	DefaultReincarnate = "none"
)

// Preflight check status values.
type CheckStatus string

const (
	CheckStatusOK    CheckStatus = "ok"
	CheckStatusWarn  CheckStatus = "warn"
	CheckStatusBlock CheckStatus = "block"
)

// Preflight check codes (design §1).
const (
	CheckNotSharedWorkspace        = "not_shared_workspace"
	CheckLinkedProject             = "linked_project"
	CheckGitSharedUnsupported      = "git_shared_unsupported"
	CheckAgentsTransitioning       = "agents_transitioning"
	CheckRunningUnsupportedRuntime = "running_unsupported_runtime"
	CheckRemoteInvalid             = "remote_invalid"
	CheckPreserveDirConflict       = "preserve_dir_conflict"
	CheckCrossFilesystem           = "cross_filesystem"
	CheckSourceMissing             = "source_missing"
	CheckStorageMigrationRunning   = "storage_migration_running"
	CheckMigrationActive           = "migration_active"

	CheckRunningAgents            = "running_agents"
	CheckLocalBackendSingleBroker = "local_backend_single_broker"
	CheckPermissionsIrregular     = "permissions_irregular"
)

// Sentinel errors returned by Service methods.
var (
	ErrInvalidRequest   = errors.New("invalid workspace migration request")
	ErrPreflightBlocked = errors.New("workspace migration preflight blocked")
)

// Request is the input to POST /api/v1/projects/{id}/workspace-migrations.
type Request struct {
	TargetMode    string `json:"targetMode"`
	GitRemote     string `json:"gitRemote,omitempty"`
	DefaultBranch string `json:"defaultBranch,omitempty"`
	PreserveAs    string `json:"preserveAs,omitempty"`
	Reincarnate   string `json:"reincarnate,omitempty"`
	DryRun        bool   `json:"dryRun,omitempty"`
}

// PreflightCheck is one evaluated preflight item.
type PreflightCheck struct {
	Check  string      `json:"check"`
	Status CheckStatus `json:"status"`
	Detail string      `json:"detail,omitempty"`
	Agents []string    `json:"agents,omitempty"`
}

// PreflightResult summarizes all preflight checks for a migration request.
type PreflightResult struct {
	Checks    []PreflightCheck `json:"checks"`
	Blocked   bool             `json:"-"`
	BlockCode string           `json:"-"`
}

// DryRunResult is returned by Service.DryRun.
type DryRunResult struct {
	Migration *store.ProjectWorkspaceMigration `json:"migration"`
	Preflight []PreflightCheck                 `json:"preflight"`
}

// StartResult is returned by Service.Start.
type StartResult struct {
	Migration *store.ProjectWorkspaceMigration
	Replay    bool
	Preflight PreflightResult
}

// Paths holds the resolved on-disk paths and ownership contract for one
// project's workspace move.
type Paths struct {
	Source           string
	Dest             string
	SharedDirsParent string
	LocalBackend     bool
	CrossFSSplit     bool
	OwnerUID         int
	OwnerGID         int
}

// Mover performs filesystem inspection, atomic move, and rollback for a
// workspace migration.
type Mover interface {
	DirExists(path string) (bool, error)
	SameFilesystem(src, dstParent string) (bool, error)
	CountIrregularPermissions(src string, gid int) (int, error)
	Move(ctx context.Context, paths Paths) error
	Rollback(ctx context.Context, paths Paths) error
}

// ProjectReader reads project records.
type ProjectReader interface {
	GetProject(ctx context.Context, id string) (*store.Project, error)
}

// AgentLister lists agents for a project.
type AgentLister interface {
	ListAgents(ctx context.Context, filter store.AgentFilter, opts store.ListOptions) (*store.ListResult[store.Agent], error)
}

// ReincarnationChecker optionally reports whether an agent has an active
// in-flight reincarnation.
type ReincarnationChecker interface {
	HasActiveAgentReincarnation(ctx context.Context, projectID string) ([]string, error)
}

// Deps are the injected dependencies of Service.
type Deps struct {
	Projects                  ProjectReader
	Agents                    AgentLister
	Migrations                store.ProjectWorkspaceMigrationStore
	Reincarnations            ReincarnationChecker
	ResolvePaths              func(ctx context.Context, p *store.Project, preserveAs string) (Paths, error)
	ValidateGitRemote         func(remote string) string
	DeriveGitConfig           func(gitRemote, defaultBranch string) (normalizedRemote string, labels map[string]string, cloneCfg *api.GitCloneConfig)
	WithProvisionLock         func(ctx context.Context, p *store.Project, fn func(context.Context) error) error
	IsStorageMigrationRunning func(ctx context.Context) (bool, error)
	PublishProjectUpdated     func(ctx context.Context, p *store.Project)
	Mover                     Mover
	// SupportedRunningRuntimes is the allowlist of agent runtimes verified to
	// survive an in-place directory rename while running (§3). If nil,
	// DefaultSupportedRunningRuntimes() is used.
	SupportedRunningRuntimes map[string]bool
	// Now returns the current UTC time; defaults to time.Now.
	Now func() time.Time
	// SyncExecution runs Execute synchronously inside Start (intended for tests).
	SyncExecution bool
}

// DefaultSupportedRunningRuntimes returns the allowlist of agent runtimes
// verified to survive an in-place workspace rename while running (§3).
//
// Default-deny: the default set is empty until each runtime (docker, podman,
// apple, kubernetes, cloudrun, etc.) passes a live running-container mount
// verification test confirming reads and writes across rename(2) succeed
// without ESTALE and land in orig-workspace (ptone/scion#10857). Add a runtime
// key here only after recording its verification evidence.
func DefaultSupportedRunningRuntimes() map[string]bool {
	return map[string]bool{}
}
