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
	"strings"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/api"
	"github.com/GoogleCloudPlatform/scion/pkg/config"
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
	OwnerGID         int
}

// Mover performs filesystem inspection, atomic move, and rollback for a
// workspace migration.
type Mover interface {
	DirExists(path string) (bool, error)
	SameFilesystem(src, dstParent string) (bool, error)
	CountIrregularPermissions(src string, gid int) (int, error)
	// Move renames paths.Source to paths.Dest and applies the backend contract.
	// moved reports whether the rename itself occurred; callers must only roll
	// back when moved is true.
	Move(ctx context.Context, paths Paths) (moved bool, err error)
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

// Deps are the injected dependencies of Service.
type Deps struct {
	Projects                  ProjectReader
	Agents                    AgentLister
	Migrations                store.ProjectWorkspaceMigrationStore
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
// verified to survive an in-place workspace rename while running (§3) when no
// storage configuration is positively identified.
//
// Default-deny: this set stays empty unless the hub positively identifies a
// verified runtime + storage configuration via SupportedRunningRuntimesForStorage.
// Docker, Podman, Cloud Run, Apple, Filestore CSI (gke-shared-volume), and
// NFSv4.x remain denied until verified.
func DefaultSupportedRunningRuntimes() map[string]bool {
	return map[string]bool{}
}

// SupportedRunningRuntimesForStorage returns the allowlist of agent runtimes
// permitted to remain running across an in-place workspace rename for the
// given hub project storage configuration.
//
// Only Kubernetes on a positively identified claim-backed shared NFSv3 subPath
// backend is allowed for v1 (verified on Linux NFSv3 subPath; no ESTALE and
// clean continuation into orig-workspace). Every share in ps.NFS.Shares must
// carry a non-empty PVName (claim-backed PVC subPath mount; inline NFS shares
// do not mount via PVC subPath and kubelet mounts them with kernel defaults),
// and transitional legacy split flags (LegacySharedDirsNFS, LegacySharedDirsLocal)
// must be absent.
//
// Config-trust boundary: the hub has no Kubernetes API client to inspect the
// cluster PV's spec.mountOptions directly, so this gate trusts
// server.project_storage.nfs.mount_options (empty built-in default "vers=3,..."
// or explicit vers=3/nfsvers=3) to match the PV backing pv_name.
//
// Every other runtime (docker, podman, cloudrun, apple, container, unknown)
// and every other storage configuration (nil, local, cloudrun-volume,
// gke-shared-volume / Filestore CSI, inline NFS without PVName, legacy split
// flags, NFSv4.x, custom mount_options omitting vers=3/nfsvers=3, or empty
// NFS share declarations) fails closed to an empty set.
func SupportedRunningRuntimesForStorage(ps *config.V1ProjectStorageConfig) map[string]bool {
	if ps == nil {
		return map[string]bool{}
	}
	if ps.LegacySharedDirsNFS != nil || ps.LegacySharedDirsLocal {
		return map[string]bool{}
	}
	if strings.ToLower(strings.TrimSpace(ps.Backend)) != "nfs" {
		return map[string]bool{}
	}
	if ps.NFS == nil || len(ps.NFS.Shares) == 0 {
		return map[string]bool{}
	}
	for _, sh := range ps.NFS.Shares {
		if strings.TrimSpace(sh.PVName) == "" {
			return map[string]bool{}
		}
	}
	if !nfsMountOptionsAreV3(ps.NFS.MountOptions) {
		return map[string]bool{}
	}
	return map[string]bool{
		"kubernetes": true,
	}
}

// nfsMountOptionsAreV3 reports whether mount_options selects NFSv3.
// Only an exactly empty string ("") uses Scion's built-in default
// ("vers=3,hard,nconnect=4,_netdev"); whitespace-only strings fail closed.
// Non-empty custom mount_options must explicitly contain vers=3 or nfsvers=3
// (with whitespace trimmed around '=') and must not specify any other NFS
// version (since Linux mount.nfs defaults to NFSv4.2 when vers/nfsvers is
// omitted).
func nfsMountOptionsAreV3(opts string) bool {
	if opts == "" {
		return true
	}
	sawV3 := false
	for _, part := range strings.Split(opts, ",") {
		tok := strings.ToLower(strings.TrimSpace(part))
		if tok == "" {
			continue
		}
		key, val, ok := strings.Cut(tok, "=")
		if !ok {
			continue
		}
		key = strings.TrimSpace(key)
		val = strings.TrimSpace(val)
		if key == "vers" || key == "nfsvers" {
			if val != "3" {
				return false
			}
			sawV3 = true
		}
	}
	return sawV3
}
