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

package runtime

import (
	"context"
	"errors"
	"io"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/api"
	"github.com/GoogleCloudPlatform/scion/pkg/projectfs"
	"github.com/GoogleCloudPlatform/scion/pkg/sciontool/firewallpolicy"
)

type RunConfig struct {
	Name               string
	Template           string
	UnixUsername       string
	Image              string
	HomeDir            string
	Workspace          string
	RepoRoot           string
	ContainerWorkspace string // The container-side workspace path (e.g., /workspace or /repo-root/.scion/agents/foo/workspace)
	Env                []string
	// HookWithheldEnv lists environment variable names in Env whose broker-side
	// winning value came from a harness-config layer (bundle env, settings/profile
	// harness_configs.<name>.env, no-auth-env.yaml, or legacy bundle keys), plus
	// any explicit withheld names. Each runtime tracks these together with
	// Harness.GetEnv() and all non-harness-config layers during its own container
	// env assembly and emits the final winning withheld set authoritatively via
	// envpolicy.HookWithheldEnvVar.
	HookWithheldEnv []string
	ResolvedSecrets []api.ResolvedSecret
	Volumes         []api.VolumeMount
	Labels          map[string]string
	Annotations     map[string]string
	// RunDeadline is the absolute UTC deadline for the broker-side max_duration
	// backstop (ptone/scion#9372). Zero when the backstop is not enabled for
	// this launch or no positive effective max_duration applies.
	RunDeadline time.Time
	// RunDeadlineDuration is the total wall-clock budget (effective
	// max_duration + api.DurationBackstopTotalGrace) used to set Kubernetes
	// pod.Spec.ActiveDeadlineSeconds when RunDeadline is set.
	RunDeadlineDuration time.Duration
	ResolvedAuth        *api.ResolvedAuth
	Harness             api.Harness
	Task                string
	CommandArgs         []string
	Resume              bool
	Persistence         api.Persistence // from the dispatch; ephemeral only where HasEphemeralPersistenceSupport (ptone/scion#7780)
	TelemetryEnabled    bool
	Resources           *api.ResourceSpec
	Kubernetes          *api.KubernetesConfig
	GitClone            *api.GitCloneConfig
	// AgentOwnWorkspace marks Workspace as the agent's own directory
	// (<agent dir>/workspace: its worktree or private checkout), as the
	// broker decided from its own paths. That workspace's .scion is the
	// agent's branch checkout, which stays writable; any other workspace's
	// .scion is project configuration and is mounted read-only.
	AgentOwnWorkspace bool
	// ProjectConfigPath is the broker-side path of the project's .scion
	// entry (a directory or marker file). When it lies in a SUBDIRECTORY of
	// the bound workspace (not at <workspace>/.scion), that nested entry is
	// bound read-only — with its agents/ masked when it exists — in the
	// shared-plain, config-Workspace-only, non-own worktree, and registered
	// outside-root fallback layouts.
	ProjectConfigPath string
	// TrustedHubEndpoint is the hub endpoint Substrate's egress allowlist
	// trusts. In broker mode, this field arrives already resolved by the
	// runtime broker from operator-controlled tiers only — the request's
	// HubEndpoint field, the hub connection endpoint, or the broker's own
	// configured HubEndpoint (see api.StartOptions.TrustedHubEndpoint and
	// runtimebroker's resolveEffectiveHubEndpoint) — with project settings
	// and the resolved env excluded from this egress-trust path, even
	// though either may still supply the agent's own delivered hub
	// endpoint. Outside broker mode, it is instead the caller-provided
	// opts.Env's own SCION_HUB_ENDPOINT, captured at the top of Start
	// before anything can override it, falling back to the project
	// settings file when that is empty — a legitimate trusted source on
	// this path, since there is no broker-side operator resolution to
	// defer to. Neither the agent-level Hub config nor an agent/template
	// config's own SCION_HUB_ENDPOINT env entry ever feeds this field
	// (pkg/agent/run.go): both are creator-controlled and are applied only
	// to the final agent env, after this value is captured or resolved.
	// Every runtime except Substrate ignores this field; base
	// env-resolution behaviour for every other runtime is unchanged.
	// Substrate uses it as the one egress-allowlisted hub host, independent
	// of whatever SCION_HUB_ENDPOINT/SCION_HUB_URL end up in the final
	// agent env (see substrateEgressHostnames) — an agent/template env
	// override can point the *agent's own* hub calls at a different value,
	// but must never widen the egress allowlist to match it.
	TrustedHubEndpoint string
	// InitFirewall is the operator-authoritative egress firewall policy
	// (extra allowed domains and SSH opt-in) passed only into the
	// netns-setup container's argv when SCION_INIT_FIREWALL is effective.
	// Set only from operator-controlled broker/hub configuration, never
	// from Env, templates, harness-configs, or secrets.
	InitFirewall firewallpolicy.Policy
	SharedDirs   []api.SharedDir
	// SharedDirStorage holds the resolved shared-dir mounts when the
	// broker's shared-dir Layout is on a shared backend (nfs,
	// gke-shared-volume or cloudrun-volume; design fs-cleanup §P2): every
	// shared dir is then mounted from that one volume by subPath. It is
	// independent of WorkspaceBackendName/NFS* above, which describe
	// workspace storage only. Nil means the local backend: shared dirs use
	// the local layout (on Kubernetes, one claim per shared dir).
	SharedDirStorage *SharedDirRealization
	// AppSnapshot carries the bound Scion Application snapshot for Mode M2
	// shared-backend mounts (Kubernetes and Cloud Run; design §4.5).
	AppSnapshot *api.AppSnapshotMount
	// AppSnapshotStorage describes the shared storage backend holding the
	// Hub-materialized M2 snapshot tree ([<subPathRoot>/]apps/sha256-<hex>).
	AppSnapshotStorage *SharedDirRealization
	BrokerMode         bool
	// OnMemoryRestored, when non-nil, is invoked by a runtime's Run(Resume=true)
	// branch when it restores a checkpointed guest's memory snapshot in place
	// without restarting the harness process (e.g. SubstrateRuntime with
	// healthz == running). AgentManager.Start uses this to skip queuing a
	// harness-restart deferred resume instruction on WakeForMessage wakes.
	OnMemoryRestored func() `json:"-"`
	// SourceTag names a Substrate Tag ("<tag>" in the project's atespace or
	// "<atespace>/<tag>" for a published cross-atespace tag) to seed a fresh
	// Substrate actor from instead of booting from the blank ActorTemplate
	// golden snapshot. Ignored on non-Substrate runtimes and when Resume is true.
	SourceTag string
	// GitHubTokenInstallationOnly mirrors api.StartOptions.GitHubTokenInstallationOnly:
	// when true, host-env ${VAR} expansion in agent-visible runtime paths (such as
	// volume sources and targets) refuses blocked GitHub token env keys in addition
	// to server-reserved names.
	GitHubTokenInstallationOnly bool
	// GitSSH carries the project's verified SSH key and pinned known_hosts from
	// api.StartOptions.GitSSH for in-container staging (host tmpfs bind-mount /
	// Kubernetes Secret volume; design §3.9.4). Held in memory only.
	GitSSH               *api.ProvisionGitSSH `json:"-"`
	NoAuth               bool
	NoAuthMessage        string
	NoAuthCommand        string
	Debug                bool
	MetadataInterception bool     // Configure runtime-managed iptables metadata server interception via netns-setup sidecar
	ExtraHosts           []string // Extra /etc/hosts entries (e.g. "host.docker.internal:host-gateway")
	NetworkMode          string   // Container network mode (e.g. "host" for --network=host)
	Project              string   // Project name (e.g., "global" or "my-project")
	ProjectID            string   // Project ID (e.g., "550e8400-e29b-41d4-a716-446655440000")

	// PrivateGitConfigSource is the host path to the per-agent private copy of
	// the repository's .git/config, seeded by the broker into the agent's
	// (broker-owned, agent-scoped) state dir. For git-backed worktree and
	// shared-plain layouts on docker/podman it is bound as a single file,
	// read-only, over the container's .git/config, so in-container git reads a
	// credential-stripped config and never writes the host repository's or a
	// sibling agent's config. The copy is pre-seeded with the agent's own branch
	// upstream and push.autoSetupRemote so a bare `git push` finds the upstream
	// already set and exits 0 without a config write; `git push -u` also exits 0
	// but cannot persist the upstream and prints an error. Immediately before the
	// bind the source is re-checked (regular file, not a symlink, link count 1,
	// broker-owned); a missing or unsafe source refuses the start. The broker
	// never reads this file back as configuration. Empty when the layout does not
	// use a private config (clone-per-agent, empty-per-agent). On Apple it is
	// seeded but not bound (the Apple read-only-.git layout cannot bind single
	// files).
	PrivateGitConfigSource string

	// RuntimeName is set by the calling runtime adapter (docker/podman/apple)
	// before invoking buildCommonRunArgs, e.g. via runtime.Name(). It gates
	// runtime-specific choices in buildCommonRunArgs that cannot yet be
	// applied uniformly across adapters, such as the --cap-drop NET_RAW drop
	// and the form and condition of the shared workspace .scion/agents mask
	// for Apple ("container"). Because the NET_RAW drop applies only when
	// RuntimeName is "docker" or "podman", every adapter that calls
	// buildCommonRunArgs must set it.
	RuntimeName string

	// Hardened enables opt-in hardened container mode on runtimes that support
	// it (Docker): launches the container with
	// --security-opt no-new-privileges, --cap-drop ALL plus only the minimal
	// capabilities sciontool init needs before dropping privileges, and
	// SCION_HARDENED=1 so init removes /etc/sudoers.d grants and strips sudo's
	// setuid bit. Set by the runtime adapter from operator runtime config,
	// never from templates or project settings.
	Hardened bool

	// WorkspaceBackendName is the name of the backend chosen by the workspace
	// backend selector: "local", "nfs", "cloudrun-volume" or
	// "gke-shared-volume". Used to branch UID/GID injection and skip per-start
	// chown when NFS (N1-5); the branches below key on "nfs" only.
	WorkspaceBackendName string
	// HomeStorageBackend selects where the agent home lives on the
	// Kubernetes runtime. Empty (or "local") keeps the home in the pod and
	// the pod spec unchanged. HomeStorageNFS builds an NFS-home pod (see
	// k8s_nfs_home.go); HomeStorage then describes the home.
	HomeStorageBackend string
	// HomeStorage describes the NFS agent home. Set exactly when
	// HomeStorageBackend is HomeStorageNFS.
	HomeStorage *HomeStorageRealization
	// HomeResetID is the latest home reset ID from home-reset.json, empty
	// when none. NFS-home runtimes compare it to their persistent leaf.
	HomeResetID string
	// NFSUID and NFSGID are the stable, node-independent UID/GID for NFS-backed
	// workspaces. Advertised as SCION_HOST_UID/GID when WorkspaceBackendName is "nfs"
	// instead of os.Getuid()/os.Getgid(). Default 1000:1000 (design §9.1).
	NFSUID int
	NFSGID int

	// NFSPVClaimName is the K8s PVC name for the NFS-backed workspace volume.
	// Set when WorkspaceBackendName is "nfs". The PVC references a static RWX PV
	// bound to the Filestore/NFS export. Empty for local backend.
	NFSPVClaimName string
	// NFSSubPath is the subPath within the NFS PVC that isolates this project's
	// workspace (e.g. "projects/<pid>/workspace"). Used by K8s buildPod to scope
	// the volume mount — pod sees only its project subtree (design §9.4).
	NFSSubPath string
	// NFSSubPathRoot is workspace_storage.nfs.subpath_root, set when
	// WorkspaceBackendName is "nfs". Empty means
	// config.DefaultWorkspaceSubPathRoot. The Cloud Run runtime builds its
	// NFS export and host paths from it (via config.ResolveSubPathRoot).
	NFSSubPathRoot string
	// NFSShareServer and NFSShareExport are the server and export of
	// workspace_storage.nfs.shares[0], set when WorkspaceBackendName is
	// "nfs". The broker provisions the workspace on that share, so the Cloud
	// Run runtime mounts the same server and export (see
	// resolveCloudRunNFSTarget).
	NFSShareServer string
	NFSShareExport string
	// NFSWorkspacePreCreated is true when, before the pod was built, the
	// broker either created the NFSSubPath directory (and the directory of
	// each shared dir served from the same claim) on its own mount of the
	// export, or found it there with setgid and group write. Only then does
	// the provisioning init container treat a failed chown as a warning
	// (SCION_PROVISION_CHOWN_BEST_EFFORT), since access to those directories
	// comes from their setgid group.
	NFSWorkspacePreCreated bool
	// NFSWorktreeName is set to the agent's slug for worktree-per-agent git
	// projects on the NFS backend. NFSSubPath then names the project's
	// shared checkout, and the agent gets its own worktree at
	// NFSSubPath/worktrees/<agent name>: the provisioning init container
	// adds it, and the agent container mounts it with the shared .git at
	// /repo-root (NFSWorktreeContainerPath). Empty keeps every agent on the
	// shared checkout at /workspace.
	NFSWorktreeName string
	// NFSWorktreeBranch is the branch the agent's worktree is created on.
	// Only used with NFSWorktreeName.
	NFSWorktreeBranch string
	// NFSAgentDirName is set to the agent's slug for clone-per-agent git
	// projects on the NFS backend. NFSSubPath still names the project's
	// workspace path, and the agent gets its own directory next to it at
	// <project>/agents/<agent name> (NFSAgentDirSubPath): the provisioning
	// init container mounts that directory and prepares its workspace/
	// directory without cloning, and the agent container mounts
	// <project>/agents/<agent name>/workspace at /workspace and clones the
	// repository into it, as on the local runtimes.
	NFSAgentDirName string
	// NFSAgentBranch is the branch the agent's workspace is created for,
	// recorded by the init container. Only used with NFSAgentDirName.
	NFSAgentBranch string
	// NFSAgentDirEmpty marks an NFSAgentDirName agent of an empty-per-agent
	// project: the mounts are the same, but the init container prepares an
	// empty workspace with no branch record (SCION_WORKSPACE_MODE
	// empty-per-agent) and nothing clones into it. NFSAgentBranch is unused.
	NFSAgentDirEmpty bool
	// NFSStorageClass is the K8s StorageClass for NFS-backed PVCs.
	// Used when creating shared-dir PVCs on NFS. Empty uses cluster default.
	NFSStorageClass string

	// GitCloneForInit holds git clone configuration for NFS init-container
	// workspace provisioning (N2-2). When set, buildPod adds an init container
	// that clones/provisions the workspace before the main container starts.
	GitCloneForInit *api.GitCloneConfig

	// Checkpoint and OnResourceCreated are an async launch's runtime hooks
	// (design t1-async-create-v11.md §3.8.3, §3.8.4), copied from
	// api.StartOptions. Runtimes call them through launchHooks, whose
	// checkpoint and created methods are no-ops when the hook is nil (the
	// synchronous path).
	//
	// OnResourceCreated also selects who cleans up a start that fails or is
	// cancelled. When it is set, the runtime skips its own start cleanup and
	// leaves every created resource to the caller, which deletes the
	// reported handles (the async launch's CleanupLaunch). When it is nil,
	// the runtime cleans up as on the synchronous path, whether or not
	// Checkpoint is set. Callers set both hooks together.
	//
	// A runtime whose identity is known before the create may report the
	// handle before issuing it, provided its DeleteResource never treats a
	// not-yet-materialised create as gone (see the runtime's notes; the
	// cloudrun-sandbox runtime reports after its Starting state entry is
	// written and before `sandbox run`; the Cloud Run Instances runtime
	// reports before CreateInstance and keeps the create "in doubt" until
	// it is observed).
	Checkpoint        func(ctx context.Context, step string) error
	OnResourceCreated func(api.ResourceHandle)
	// Progress is an async launch's non-blocking step hook (design wave 3
	// §3 E-b), copied from api.StartOptions. Runtimes call it through
	// launchHooks.progress, which is a no-op when it is nil.
	Progress func(step, message string)

	// ObserveResourceCreated, when set, is called after each true create of
	// a launch resource, after OnResourceCreated, on both the synchronous
	// and the async path. It only observes: setting it never changes who
	// cleans up a failed start (see launchHooks.active). It runs
	// synchronously on the launch path, so it must be fast and
	// non-blocking and must not call back into the runtime; it has no
	// error return, so an observer's own failure must never fail or slow
	// the start (a flat instance latches it for its Checkpoint). It also
	// fires for resources created before a later failure. Honoured by the
	// runtimes that create resources through launchHooks: Docker, Podman,
	// Apple container, Kubernetes, cloudrun-sandbox, Cloud Run Instances,
	// and Substrate.
	ObserveResourceCreated func(api.ResourceHandle)
	// KubernetesBlockIdentity marks a pod whose GCP identity mode is
	// "block" (ptone/scion#4034). The Kubernetes runtime then adds the
	// Workload Identity node selector (KubernetesWorkloadIdentityNodeLabel).
	// automountServiceAccountToken is false on every agent pod, in every
	// GCP identity mode, not only under block. The ServiceAccount
	// itself comes from Kubernetes.ServiceAccountName, which the agent
	// manager has already set to the block ServiceAccount or cleared.
	// Ignored by other runtimes.
	KubernetesBlockIdentity bool
	// CloudRunIdentity is the broker-resolved Cloud Run instance identity
	// for this dispatch (api.StartOptions.CloudRunIdentity). Nil: the Cloud
	// Run runtime uses its configured service account, as before. Non-nil:
	// the instance runs as its ServiceAccount, an empty ServiceAccount is
	// refused before any create, and an existing instance is never started
	// in place. Ignored by other runtimes.
	CloudRunIdentity *api.CloudRunIdentity

	// FallbackEnv is the template env layer (ptone/scion#4524): every
	// runtime applies it with FallbackEnvEntries as the LAST step of its
	// container env assembly, so a key is set only when no other source
	// emitted it. Values are literal. Consumers: buildCommonRunArgs
	// (docker/podman/apple), the kubernetes buildPod, buildCloudRunInstance,
	// the Cloud Run sandbox runtime and the substrate bootstrap env. A new
	// runtime must call it too (forgetting drops template env, never lets
	// it win).
	FallbackEnv map[string]string
	// SuppressedFallbackKeys are keys FallbackEnv may never set (the
	// harness-config's auth-candidate keys), even when nothing else set
	// them.
	SuppressedFallbackKeys []string

	// Internal runtime-only staging fields (not part of the caller contract).
	// gitSSHHostStagingDir is the broker-host tmpfs directory populated by
	// Docker/Podman Run and bind-mounted read-only into the container so the
	// private key never enters argv or container env.
	gitSSHHostStagingDir string
	// envSecretsHostStagingDir is the broker-host staging directory populated
	// by Docker/Podman/Apple Run and bind-mounted into the container so
	// environment-type secret values never enter argv or container Config.Env.
	envSecretsHostStagingDir string
}

// Checkpoint step names a runtime passes to RunConfig.Checkpoint (design
// §3.9's step names; container runtimes keep the generic "launching" step).
// They are the shared api.LaunchStep* values.
const (
	CheckpointStepSecrets   = api.LaunchStepSecrets
	CheckpointStepPodCreate = api.LaunchStepPodCreate
	CheckpointStepLaunching = api.LaunchStepLaunching
	// CheckpointStepSandboxLayout precedes the cloudrun-sandbox runtime's
	// host directory layout (prepareScionLayout).
	CheckpointStepSandboxLayout = api.LaunchStepSandboxLayout
	// CheckpointStepPreClean precedes a name-based delete of a stale
	// resource left by an earlier agent of the same name.
	CheckpointStepPreClean = api.LaunchStepPreClean
	// CheckpointStepWorkspaceProvision, CheckpointStepInstanceStart and
	// CheckpointStepInstanceCreate precede the Cloud Run Instances
	// runtime's NFS provisioning, StartInstance and CreateInstance.
	CheckpointStepWorkspaceProvision = api.LaunchStepWorkspaceProvision
	CheckpointStepInstanceStart      = api.LaunchStepInstanceStart
	CheckpointStepInstanceCreate     = api.LaunchStepInstanceCreate
	// CheckpointStepActorTemplate and CheckpointStepActorCreate precede the
	// Substrate runtime's CreateActorTemplate and CreateActor.
	CheckpointStepActorTemplate = api.LaunchStepActorTemplate
	CheckpointStepActorCreate   = api.LaunchStepActorCreate
)

// launchStepMessage returns the fixed text a runtime sends with each
// progress step (RunConfig.Progress), or "" for a step without one. It never
// carries runtime detail such as an image reference, pod name or namespace.
func launchStepMessage(step string) string {
	switch step {
	case api.LaunchStepScheduling:
		return "waiting to be scheduled"
	case api.LaunchStepAwaitingCapacity:
		return "waiting for node capacity"
	case api.LaunchStepInitContainers:
		return "running init containers"
	case api.LaunchStepContainerCreate:
		return "preparing the container (image pull, volume mounts)"
	case api.LaunchStepImagePull:
		return "pulling the image"
	case api.LaunchStepContainerStart:
		return "starting the container"
	case api.LaunchStepHomeSync:
		return "syncing the agent home"
	case api.LaunchStepWorkspaceSync:
		return "syncing the workspace"
	case api.LaunchStepStartupGate:
		return "starting the agent"
	case api.LaunchStepActorTemplate:
		return "preparing the actor template"
	default:
		return ""
	}
}

// LaunchFailure is a runtime start failure the runtime could classify
// (design wave 3 §3 E-d): Code is an api.LaunchCode* value, Step the
// api.LaunchStep* value the launch failed in, and Reason the runtime's own
// reason enum (e.g. the Kubernetes waiting reason "ImagePullBackOff"), never
// free text, an image reference or an object name. Err is the full error;
// Error returns its text unchanged, so callers that print or match the
// error see exactly what they saw before the error was typed.
type LaunchFailure struct {
	Code   string
	Step   string
	Reason string
	Err    error
}

// Error returns the wrapped error's text.
func (f *LaunchFailure) Error() string {
	if f.Err == nil {
		return f.Code
	}
	return f.Err.Error()
}

// Unwrap returns the wrapped error.
func (f *LaunchFailure) Unwrap() error { return f.Err }

// newLaunchFailure wraps err as a LaunchFailure, or returns nil when err is
// nil.
func newLaunchFailure(code, step, reason string, err error) error {
	if err == nil {
		return nil
	}
	return &LaunchFailure{Code: code, Step: step, Reason: reason, Err: err}
}

// launchHooks carries RunConfig's async-launch hooks into the helpers that
// make the resource-creating calls. Its zero value (every hook nil, the
// synchronous path) makes every method a no-op.
type launchHooks struct {
	checkpointFn func(ctx context.Context, step string) error
	createdFn    func(api.ResourceHandle)
	progressFn   func(step, message string)
	observedFn   func(api.ResourceHandle)
	// recordFn, when set, also receives every created handle. Unlike
	// createdFn it does not make the hooks active: the Kubernetes runtime
	// uses it to remember the objects a start created (verifyStartObjects).
	recordFn func(api.ResourceHandle)
}

// launchHooks returns config's async-launch hooks.
func (config *RunConfig) launchHooks() launchHooks {
	return launchHooks{checkpointFn: config.Checkpoint, createdFn: config.OnResourceCreated, progressFn: config.Progress, observedFn: config.ObserveResourceCreated}
}

// progress reports that the launch reached step, with the step's fixed
// message. It must not block, and is a no-op when the hook is nil.
func (h launchHooks) progress(step string) {
	if h.progressFn == nil {
		return
	}
	h.progressFn(step, launchStepMessage(step))
}

type launchProgressKey struct{}

// WithLaunchProgress attaches an async launch's Progress hook to ctx so
// runtime calls made before Run (such as PullImage) can report launch steps.
// A nil fn returns ctx unchanged.
func WithLaunchProgress(ctx context.Context, fn func(step, message string)) context.Context {
	if fn == nil {
		return ctx
	}
	return context.WithValue(ctx, launchProgressKey{}, fn)
}

// reportLaunchProgress reports step with its fixed launchStepMessage to the
// Progress hook carried on ctx, if any.
func reportLaunchProgress(ctx context.Context, step string) {
	fn, _ := ctx.Value(launchProgressKey{}).(func(string, string))
	if fn == nil {
		return
	}
	fn(step, launchStepMessage(step))
}

// checkpoint is called immediately before a resource-creating call. A
// non-nil error means the launch is over and the resource must not be
// created.
func (h launchHooks) checkpoint(ctx context.Context, step string) error {
	if h.checkpointFn == nil {
		return nil
	}
	return h.checkpointFn(ctx, step)
}

// active reports whether these are an async launch's hooks (a resource
// handle is being recorded), as opposed to the synchronous path. It is keyed
// on OnResourceCreated alone: it selects the cleanup owner (see
// RunConfig.OnResourceCreated), and only a caller that records handles can
// clean up what the runtime leaves.
func (h launchHooks) active() bool {
	// Keyed on createdFn only, never observedFn: an observer records
	// handles but does not take over cleanup, so a synchronous start with
	// only an observer keeps the runtime's own cleanup.
	return h.createdFn != nil
}

// created is called after a true create of a launch-owned resource.
func (h launchHooks) created(handle api.ResourceHandle) {
	if h.recordFn != nil {
		h.recordFn(handle)
	}
	if h.createdFn != nil {
		h.createdFn(handle)
	}
	if h.observedFn != nil {
		h.observedFn(handle)
	}
}

// HomeStorageRealization describes the NFS agent home of one start: the
// agent's home directory <SubPathRoot>/<ProjectID>/agents/<AgentSlug>/home-<AgentID>
// on the claim PVClaimName (see NFSHomeSubPaths). Computed in pkg/agent
// from the agent's recorded home storage and consumed by the Kubernetes
// runtime.
type HomeStorageRealization struct {
	PVClaimName string
	SubPathRoot string
	ProjectID   string
	AgentSlug   string
	AgentID     string
	// Leaf is "pod" (the home-leaf init container creates the home
	// directory) or "broker" (the broker created it before Run).
	Leaf string
	// GID is the export's group, which owns the agent and home directories.
	GID int
	// StopGraceSeconds is the pod's termination grace period;
	// TerminationWaitSeconds the extra time a start waits for the previous
	// pod to stop.
	StopGraceSeconds       int
	TerminationWaitSeconds int
	// SkeletonMaxBytes caps the image home copied into a new home.
	SkeletonMaxBytes int64
}

// SharedDirRealization holds the resolved mounts of a project's shared
// directories on a shared backend: the broker's shared-dir Layout
// (projectfs.Layout.SharedDirLayout), resolved once per start in
// pkg/agent.resolveSharedDirs. The Kubernetes runtime's buildPod mounts
// PVClaimName by each dir's subPath; Docker/Podman/Apple bind-mount the
// resolved host paths, carried in the start's volume mounts, and read only
// SupplementalGroups from it.
type SharedDirRealization struct {
	// Backend is the shared-dir Layout's backend ("nfs",
	// "gke-shared-volume" or "cloudrun-volume"); never "local".
	Backend string
	// PVClaimName is the claim holding the share (the nfs share's pv_name,
	// or the gke-shared-volume pv_claim_name). Empty means the share has no
	// claim; buildPod must then mount the dirs inline (Server, Export) or
	// fail closed rather than fall back to per-dir claims or an EmptyDir
	// (design G5).
	PVClaimName string
	// Server, Export and SubPathRoot are the nfs share's, set only when the
	// shared dirs are on the Layout's own nfs share (not the transitional
	// split). With no PVClaimName, buildPod then mounts each shared dir as
	// an inline NFS volume of its server path; without them it fails
	// closed.
	Server      string
	Export      string
	SubPathRoot string
	// ProjectID is the hub project ID the subPaths were resolved for;
	// buildPod checks every subPath's project component against it.
	ProjectID string
	// SubPaths maps every shared dir name to its subPath within
	// PVClaimName, "<subpath root>/<project ID>/shared-dirs/<name>".
	// buildPod fails closed when one is missing.
	SubPaths map[string]string
	// SupplementalGroups are the owning group ids of the shared-dir leaves,
	// read from each leaf at every start (pkg/agent.sharedDirLeafGroups)
	// and filtered by its guard. Kubernetes adds them to the pod's
	// supplementalGroups; Docker and rootful Podman pass them as
	// --group-add. Empty means no extra group (ptone/scion#3155).
	SupplementalGroups []int64
}

// Shared reports whether r places the shared dirs on a shared backend. It
// is false for a nil r (the local backend).
func (r *SharedDirRealization) Shared() bool {
	return r != nil && projectfs.Backend(r.Backend).Shared()
}

// RunRef identifies the runtime entry a Stop or Delete targets. ID is the
// backend handle returned by Run or reported by List (a container ID on
// Docker, Podman and Apple; a pod or instance name on k8s, Cloud Run and
// Sandbox). RunID is the scion.run_id label of the run the caller intends
// to stop or remove; it is empty for legacy entries created before run IDs
// existed.
//
// StopTimeout bounds how long Stop lets the entry shut down before it is
// killed; zero means the backend's default (30s on Docker and Podman).
// Backends without a stop timeout ignore it, and Delete ignores it.
//
// The signature change is deliberate (ptone/scion#2550): every backend must
// decide how it honours RunID, rather than silently falling back to name
// semantics through an optional side interface.
type RunRef struct {
	ID          string
	RunID       string
	StopTimeout time.Duration
}

// ErrRunMismatch is returned (wrapped) by a Delete whose RunRef names a run
// when the entry holding ref.ID belongs to a different run: nothing was
// deleted, and the run the caller meant is already gone. Callers treat it
// like the broker's own run mismatch (ptone/scion#2550): not found, touch
// nothing.
var ErrRunMismatch = errors.New("runtime entry belongs to a different run")

// ErrRunConflict is returned (wrapped) by Run when an object it must
// replace belongs to another run that is still live (a Kubernetes pod of
// another run that is Pending or Running, or a per-agent Secret created by
// a concurrent start). Run deletes nothing of that run and fails; the
// start can be retried once the other run is gone.
var ErrRunConflict = errors.New("agent name is held by another live run")

type Runtime interface {
	Name() string
	Run(ctx context.Context, config RunConfig) (string, error)
	Stop(ctx context.Context, ref RunRef) error
	Delete(ctx context.Context, ref RunRef) error
	List(ctx context.Context, labelFilter map[string]string) ([]api.AgentInfo, error)
	GetLogs(ctx context.Context, id string) (string, error)
	Attach(ctx context.Context, id string) error
	ImageExists(ctx context.Context, image string) (bool, error)
	ImageID(ctx context.Context, image string) (string, error)
	RemoveImage(ctx context.Context, image string) error
	PullImage(ctx context.Context, image string) error
	// Exec runs cmd inside the agent container and returns its combined
	// stdout+stderr output on both exit 0 and non-zero exit (where err also
	// carries the exit status so the runtime broker can populate ExecResponse).
	Exec(ctx context.Context, id string, cmd []string) (string, error)
	// ExecWithStdin runs cmd with stdin piped from the given reader, instead
	// of embedding data in the command's argv. Callers delivering secrets
	// (e.g. a token) into a container MUST use this instead of interpolating
	// the secret into cmd: argv (including heredoc bodies passed via `sh -c`)
	// becomes part of the outer host process's command line and is readable
	// via /proc/<pid>/cmdline for the lifetime of the exec, even though a
	// heredoc keeps the secret out of the *inner* command's argv. See #1355.
	ExecWithStdin(ctx context.Context, id string, cmd []string, stdin io.Reader) (string, error)
	// GetWorkspacePath returns the host path to the container's /workspace mount.
	// This is used for workspace sync operations.
	GetWorkspacePath(ctx context.Context, id string) (string, error)
	// ExecUser returns the container user for exec/attach commands.
	// All runtimes return "scion" — the tmux session runs under the scion
	// user after sciontool init sets up the environment.
	ExecUser() string
}

const (
	// LegacyAgentPhaseEnded is the historical terminal phase returned by some
	// runtime list implementations before Scion standardized on stopped/error.
	LegacyAgentPhaseEnded = "ended"
)
