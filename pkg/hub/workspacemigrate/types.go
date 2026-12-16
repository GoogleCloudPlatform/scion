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

// Default values and scope constants for migration requests and worker leases.
const (
	DefaultPreserveAs = "orig-workspace"
	DefaultBranch     = "main"

	ReincarnateScopeNone    = "none"
	ReincarnateScopeRunning = "running"
	ReincarnateScopeAll     = "all"
	DefaultReincarnate      = ReincarnateScopeNone

	// DefaultReincarnateConcurrency caps concurrent post-commit agent
	// reincarnations (design §1 step 5).
	DefaultReincarnateConcurrency = 4

	// DefaultReincarnateStaleAfter is the age after which a row left in
	// "reincarnating" without an updated_at bump (e.g. after a hub crash) is
	// considered abandoned and eligible for takeover by a new batch. Exceeds
	// the per-agent reincarnation wait timeout (10m) plus margin.
	DefaultReincarnateStaleAfter = 11 * time.Minute

	DefaultLeaseTTL           = 30 * time.Second
	DefaultLeaseRenewInterval = 10 * time.Second

	// DefaultReconcileBatchLimit caps expired migration rows fetched per
	// Reconcile sweep.
	DefaultReconcileBatchLimit = 50
	// DefaultReconcileRowTimeout bounds how long Reconcile spends resuming one
	// expired migration row so a stalled row does not starve remaining rows.
	DefaultReconcileRowTimeout = 15 * time.Second
	// DefaultExecutePreCommitTimeout bounds the pre-commit migration phases
	// (claimed -> moving -> committing / rollback) without cutting off
	// legitimate post-commit step 5 batch reincarnations.
	DefaultExecutePreCommitTimeout = 5 * time.Minute
	// DefaultReincarnateBatchTimeout is the upper ceiling on a single
	// post-commit batch reincarnation run (per-agent timeout is 10m).
	DefaultReincarnateBatchTimeout = 60 * time.Minute
)

// Actions accepted by POST /api/v1/projects/{id}/workspace-migrations/{mid}/resolve.
const (
	ResolveActionRetry   = "retry"
	ResolveActionAbandon = "abandon"
)

// MoveState describes the observed on-disk state of a workspace move across
// both shared and local backends.
type MoveState string

const (
	// MoveStateNotStarted means the workspace is still at Source and Dest does
	// not exist.
	MoveStateNotStarted MoveState = "not_started"
	// MoveStateCompleted means Dest exists and Source is either absent (shared
	// backend or pre-.scion-restore local backend) or contains only .scion
	// (completed local backend move).
	MoveStateCompleted MoveState = "completed"
	// MoveStateAmbiguous means disk state matches neither NotStarted nor
	// Completed (e.g. both Source with user files and Dest exist, or both are
	// missing).
	MoveStateAmbiguous MoveState = "ambiguous"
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
	CheckAgentsTransitioning       = "agents_transitioning"
	CheckRunningUnsupportedRuntime = "running_unsupported_runtime"
	CheckRemoteInvalid             = "remote_invalid"
	CheckRemoteUnreachable         = "remote_unreachable"
	CheckBranchMissing             = "branch_missing"
	CheckPreserveDirConflict       = "preserve_dir_conflict"
	CheckCrossFilesystem           = "cross_filesystem"
	CheckSourceMissing             = "source_missing"
	CheckStorageMigrationRunning   = "storage_migration_running"
	CheckMigrationActive           = "migration_active"

	CheckUncommittedChanges         = "uncommitted_changes"
	CheckUnpushedCommits            = "unpushed_commits"
	CheckWorkspaceGitInspectSkipped = "workspace_git_inspect_skipped"
	CheckCredentialsUnverified      = "credentials_unverified"
	CheckRunningAgents              = "running_agents"
	CheckLocalBackendSingleBroker   = "local_backend_single_broker"
	CheckPermissionsIrregular       = "permissions_irregular"
)

// Sentinel errors returned by Service methods.
var (
	ErrInvalidRequest          = errors.New("invalid workspace migration request")
	ErrPreflightBlocked        = errors.New("workspace migration preflight blocked")
	ErrInvalidState            = errors.New("workspace migration is not in a valid state for this operation")
	ErrMigrationNotCommitted   = errors.New("workspace migration has not committed")
	ErrReincarnationInProgress = errors.New("batch reincarnation is already in progress for this migration")
)

// ResolveRequest is the input to
// POST /api/v1/projects/{id}/workspace-migrations/{mid}/resolve.
type ResolveRequest struct {
	Action string `json:"action"`
}

// ReincarnateRequest is the input to
// POST /api/v1/projects/{id}/workspace-migrations/{mid}/reincarnate.
type ReincarnateRequest struct {
	Scope string `json:"scope,omitempty"`
}

// ReincarnateResult is the terminal outcome of reincarnating one agent during
// a workspace migration batch step.
type ReincarnateResult struct {
	ReincarnationID string
	Outcome         string
	Detail          string
}

// AgentReincarnator invokes the hub's agent reincarnation service for one
// agent with the migration handoff note and returns its terminal outcome from
// the reincarnation record.
type AgentReincarnator interface {
	ReincarnateAgent(ctx context.Context, agent store.Agent, handoff string) ReincarnateResult
}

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
	Checks                []PreflightCheck `json:"checks"`
	Blocked               bool             `json:"-"`
	BlockCode             string           `json:"-"`
	ResolvedGitRemote     string           `json:"-"`
	ResolvedRawRemote     string           `json:"-"`
	ResolvedDefaultBranch string           `json:"-"`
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
	// InspectMoveState inspects paths on disk to determine whether the
	// workspace move has not started, has completed (accounting for local
	// backend .scion restoration), or is ambiguous.
	InspectMoveState(ctx context.Context, paths Paths) (MoveState, error)
	// Move renames paths.Source to paths.Dest and applies the backend contract.
	// moved reports whether the rename itself occurred; callers must only roll
	// back when moved is true.
	Move(ctx context.Context, paths Paths) (moved bool, err error)
	// FinalizeMove completes the post-rename backend contract (shared-dir leaf
	// permissions or local-backend .scion copy-and-leave) for a move whose
	// rename has already completed on disk. Unlike Move, FinalizeMove never
	// renames paths.Source to paths.Dest and succeeds idempotently even after
	// localFinalizeMarker has already been removed.
	FinalizeMove(ctx context.Context, paths Paths) error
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

// RemoteProbeInput describes the remote reachability probe request.
type RemoteProbeInput struct {
	Project          *store.Project
	InitiatorID      string
	RemoteURL        string
	NormalizedRemote string
	// Branch is the explicitly requested branch, or "" when omitted
	// (the probe resolves default branch from ls-remote HEAD, falling back to DefaultBranch).
	Branch string
	// DryRun is true when invoked from Service.DryRun or Service.Preflight so
	// the probe avoids persistent side effects such as updating
	// project.GitHubAppStatus or emitting project-updated events.
	DryRun bool
}

// RemoteProbeResult is the outcome of probing a git remote via ls-remote.
type RemoteProbeResult struct {
	Reachable             bool
	BranchExists          bool
	ResolvedBranch        string
	CredentialsUnverified bool
	Detail                string
	// RawStderr holds bounded raw stderr from git ls-remote for internal
	// error classification (never returned directly in API responses).
	RawStderr string
}

// WorkspaceGitStatus holds read-only git status counts for a shared workspace.
type WorkspaceGitStatus struct {
	IsGitRepo            bool
	UncommittedChanges   int
	UnpushedCommits      int
	InspectSkippedReason string
}

// GitProbe performs read-only remote reachability checks and local workspace
// git inspection for workspace migration preflight (§2).
type GitProbe interface {
	ProbeRemote(ctx context.Context, in RemoteProbeInput) (RemoteProbeResult, error)
	InspectWorkspace(ctx context.Context, workspaceDir string) (WorkspaceGitStatus, error)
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
	GitProbe                  GitProbe
	// Reincarnator invokes the hub's agent reincarnation service during the
	// post-commit reincarnating step and POST .../{mid}/reincarnate.
	Reincarnator AgentReincarnator
	// ReincarnateConcurrency caps concurrent agent reincarnations; defaults to
	// DefaultReincarnateConcurrency (4) when <= 0.
	ReincarnateConcurrency int
	// ReincarnateStaleAfter is the age after which a row stuck in "reincarnating"
	// is treated as abandoned for CAS takeover; defaults to
	// DefaultReincarnateStaleAfter (11m) when <= 0.
	ReincarnateStaleAfter time.Duration
	// SupportedRunningRuntimes is the allowlist of agent runtimes verified to
	// survive an in-place directory rename while running (§3). If nil,
	// DefaultSupportedRunningRuntimes() is used.
	SupportedRunningRuntimes map[string]bool
	// BrokerOS returns the host OS (runtime.GOOS, e.g. "linux", "darwin") of
	// the broker running an agent, or "" when unknown. Runtimes that depend on
	// host OS rename/mount semantics (docker, podman) fail closed unless
	// BrokerOS returns "linux".
	BrokerOS func(brokerID string) string
	// SupportedRunningRuntimesFn optionally resolves the allowlist dynamically
	// on each evaluation (e.g. when ProjectStorageConfig changes at runtime or
	// in tests).
	SupportedRunningRuntimesFn func() map[string]bool
	// Now returns the current UTC time; defaults to time.Now.
	Now func() time.Time
	// LeaseOwner identifies this hub replica when recording and renewing
	// migration leases. Defaults to a freshly generated UUID when empty.
	LeaseOwner string
	// LeaseTTL is the duration of a worker lease; defaults to DefaultLeaseTTL.
	LeaseTTL time.Duration
	// LeaseRenewInterval is how often an active worker renews its lease;
	// defaults to DefaultLeaseRenewInterval (clamped below LeaseTTL).
	LeaseRenewInterval time.Duration
	// ReconcileBatchLimit caps expired rows fetched per Reconcile sweep;
	// defaults to DefaultReconcileBatchLimit when <= 0.
	ReconcileBatchLimit int
	// ReconcileRowTimeout bounds per-row resume execution in Reconcile;
	// defaults to DefaultReconcileRowTimeout when <= 0.
	ReconcileRowTimeout time.Duration
	// ExecutePreCommitTimeout bounds the pre-commit phases of execute
	// (claimed -> moving -> committing / rollback); defaults to
	// DefaultExecutePreCommitTimeout when <= 0.
	ExecutePreCommitTimeout time.Duration
	// ReincarnateBatchTimeout caps a single post-commit batch reincarnation
	// run; defaults to DefaultReincarnateBatchTimeout (60m) when <= 0.
	ReincarnateBatchTimeout time.Duration
	// SyncExecution runs Execute synchronously inside Start (intended for tests).
	SyncExecution bool
	// SyncExecutionFn optionally overrides SyncExecution dynamically.
	SyncExecutionFn func() bool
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
// permitted by the given hub project storage configuration to remain running
// across an in-place workspace rename (design §3, ptone/scion#11012 §3):
//
//   - local (nil, empty backend, or "local", with no legacy split flags):
//     allows "docker" and "podman" (subject to BrokerOS == "linux" in
//     classifyAgents; macOS/darwin and unknown/remote brokers fail closed).
//   - nfs (with no legacy split flags, at least one valid share, and NFSv3
//     positively identified by nfsMountOptionsAreV3):
//   - allows "docker" and "podman" when MountRoot is non-empty (subject to
//     BrokerOS == "linux" in classifyAgents);
//   - allows "kubernetes" only when every share carries a non-empty PVName
//     (claim-backed PVC subPath mount; unchanged from slice 1).
//
// Config-trust boundary: the hub has no Kubernetes API client to inspect the
// cluster PV's spec.mountOptions directly, so this gate trusts
// server.project_storage.nfs.mount_options (empty built-in default "vers=3,..."
// or explicit vers=3/nfsvers=3) to match the PV backing pv_name.
//
// Every other runtime (cloudrun, apple, container, unknown) and every other
// storage configuration (cloudrun-volume, gke-shared-volume / Filestore CSI,
// legacy split flags, NFSv4.x, custom mount_options omitting vers=3/nfsvers=3,
// empty NFS share declarations, or incomplete shares) fails closed.
func SupportedRunningRuntimesForStorage(ps *config.V1ProjectStorageConfig) map[string]bool {
	if ps != nil && (ps.LegacySharedDirsNFS != nil || ps.LegacySharedDirsLocal) {
		return map[string]bool{}
	}
	backend := ""
	if ps != nil {
		backend = strings.ToLower(strings.TrimSpace(ps.Backend))
	}
	switch backend {
	case "", config.WorkspaceStorageBackendLocal:
		return map[string]bool{
			"docker": true,
			"podman": true,
		}
	case config.WorkspaceStorageBackendNFS:
		if ps.NFS == nil || len(ps.NFS.Shares) == 0 {
			return map[string]bool{}
		}
		if !nfsMountOptionsAreV3(ps.NFS.MountOptions) {
			return map[string]bool{}
		}
		allHavePVName := true
		for _, sh := range ps.NFS.Shares {
			hasPV := strings.TrimSpace(sh.PVName) != ""
			hasInline := strings.TrimSpace(sh.Server) != "" && strings.TrimSpace(sh.Export) != ""
			if !hasPV {
				allHavePVName = false
			}
			if !hasPV && !hasInline {
				return map[string]bool{}
			}
		}
		allowed := map[string]bool{}
		if strings.TrimSpace(ps.NFS.MountRoot) != "" {
			allowed["docker"] = true
			allowed["podman"] = true
		}
		if allHavePVName {
			allowed["kubernetes"] = true
		}
		return allowed
	default:
		return map[string]bool{}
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
