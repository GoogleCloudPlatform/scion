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

package api

// Async launch vocabulary shared by the runtimes, the runtime broker, the
// store and the clients (design wave 3 §3 E-a, ptone/scion#4670).
//
// A launch step names where a launch is: the runtime reports it through
// StartOptions.Checkpoint (before a resource-creating call) or
// StartOptions.Progress (a non-blocking update), and the hub records the
// latest one as the launch's step. A launch code names why a launch failed.
//
// The values are wire strings: they are stored and shown to clients, so they
// must never change. Clients render a label keyed on the step or code alone.
const (
	// LaunchStepClaim: the broker is claiming the launch from the hub.
	LaunchStepClaim = "claim"
	// LaunchStepPreClean: deleting a stale resource left by an earlier agent
	// of the same name.
	LaunchStepPreClean = "pre_clean"
	// LaunchStepSecrets: creating the agent's secrets.
	LaunchStepSecrets = "secrets"
	// LaunchStepPodCreate: creating the agent's pod.
	LaunchStepPodCreate = "pod_create"
	// LaunchStepScheduling: the pod is waiting to be scheduled.
	LaunchStepScheduling = "scheduling"
	// LaunchStepAwaitingCapacity: the pod is unschedulable on GKE, where the
	// cluster provisions node capacity and the launch keeps waiting.
	LaunchStepAwaitingCapacity = "awaiting_capacity"
	// LaunchStepInitContainers: the pod's init containers are running.
	LaunchStepInitContainers = "init_containers"
	// LaunchStepContainerCreate: the main container is being created, which
	// covers both the image pull and the volume mounts (pod status cannot
	// tell them apart).
	LaunchStepContainerCreate = "container_create"
	// LaunchStepImagePull: pulling the agent image before starting the
	// container (local container runtimes: Docker, Podman, Apple Container).
	LaunchStepImagePull = "image_pull"
	// LaunchStepContainerStart: the main container is running and the
	// runtime is waiting for it to accept commands.
	LaunchStepContainerStart = "container_start"
	// LaunchStepHomeSync: copying the agent home into the container.
	LaunchStepHomeSync = "home_sync"
	// LaunchStepWorkspaceSync: copying the workspace into the container.
	LaunchStepWorkspaceSync = "workspace_sync"
	// LaunchStepStartupGate: releasing the container's startup gate so the
	// agent starts.
	LaunchStepStartupGate = "startup_gate"
	// LaunchStepLaunching: the generic step of runtimes that report no
	// finer steps (container runtimes).
	LaunchStepLaunching = "launching"
	// LaunchStepSandboxLayout: the cloudrun-sandbox runtime is preparing
	// the agent's host directory layout, before its Starting entry and
	// `sandbox run` (which use LaunchStepLaunching).
	LaunchStepSandboxLayout = "sandbox_layout"
	// LaunchStepWorkspaceProvision: the Cloud Run Instances runtime is
	// provisioning the agent's NFS workspace and agent directories.
	LaunchStepWorkspaceProvision = "workspace_provision"
	// LaunchStepInstanceStart: the Cloud Run Instances runtime is starting
	// an existing instance (StartInstance).
	LaunchStepInstanceStart = "instance_start"
	// LaunchStepInstanceCreate: the Cloud Run Instances runtime is creating
	// the agent's instance (CreateInstance).
	LaunchStepInstanceCreate = "instance_create"
	// LaunchStepActorTemplate: the Substrate runtime is building or waiting
	// for the content-addressed ActorTemplate's golden snapshot.
	LaunchStepActorTemplate = "actor_template"
	// LaunchStepActorCreate: the Substrate runtime is creating the agent's
	// actor (CreateActor).
	LaunchStepActorCreate = "actor_create"
)

// Launch failure codes.
const (
	LaunchCodeLaunchTimeout         = "launch_timeout"
	LaunchCodeBrokerLost            = "broker_lost"
	LaunchCodeHubUnreachable        = "hub_unreachable"
	LaunchCodeNameInUse             = "name_in_use"
	LaunchCodeTemplateNotFound      = "template_not_found"
	LaunchCodeRuntimeError          = "runtime_error"
	LaunchCodeLaunchStopped         = "launch_stopped"
	LaunchCodeAgentError            = "agent_error"
	LaunchCodeHarnessConfigPolicy   = "harness_config_policy"
	LaunchCodeHarnessConfigUnusable = BrokerErrCodeHarnessConfigUnusable
	LaunchCodeAgentStateUnavailable = "agent_state_unavailable"
	LaunchCodeAgentStateConflict    = "agent_state_conflict"
	// LaunchCodeProjectPathNotInitialized: the project path on the broker
	// holds no .scion directory or marker (BrokerErrCodeProjectPathNotInitialized).
	LaunchCodeProjectPathNotInitialized = BrokerErrCodeProjectPathNotInitialized
	// LaunchCodeGitConfigRefused: the repository's git config sets keys
	// agents may not be given. The broker's synchronous refusal uses the
	// same value (BrokerErrCodeGitConfigRefused).
	LaunchCodeGitConfigRefused = "git_config_refused"
	// LaunchCodeHostedConfigRefused: a hosted broker refused config written
	// by project members (a harness config's volumes). The synchronous
	// refusal uses the same value (pkg/hostedguard.ErrorCode).
	LaunchCodeHostedConfigRefused = "hosted_config_refused"
	// LaunchCodeAgentPolicyRefused: the broker's operator agent_policy
	// refused the agent's configuration (for example an image outside
	// allowed_image_prefixes or resources above max_resources).
	LaunchCodeAgentPolicyRefused = "agent_policy_refused"
	// LaunchCodeWorkspaceNotPermitted: the agent's workspace path is not
	// permitted on this hosted server or runtime broker.
	LaunchCodeWorkspaceNotPermitted = "workspace_not_permitted"
	// LaunchCodeLimitCeilingsUnsupported: the Hub has agent_limits ceilings
	// configured, but the target runtime broker does not advertise the
	// limitCeilings capability.
	LaunchCodeLimitCeilingsUnsupported = "limit_ceilings_unsupported"
	// LaunchCodeTelemetryEnforcementUnsupported: the hub enforces telemetry
	// fleet-wide, but the target runtime broker does not report the
	// templateTiers capability required to apply TelemetryPolicy.
	LaunchCodeTelemetryEnforcementUnsupported = "telemetry_enforcement_unsupported"
	// LaunchCodeGitSSHUnsupportedByBroker: the Hub would send a project's SSH
	// git key for an SSH remote, but the target runtime broker does not
	// advertise the gitSshKey capability (design §3.9.3, §9).
	LaunchCodeGitSSHUnsupportedByBroker = "git_ssh_unsupported_by_broker"
	// LaunchCodeGitSSHUnsupportedByRuntime: the broker received a project's
	// SSH git key, but the target container runtime cannot deliver it to
	// in-memory storage (design §3.9.4, D10(a)).
	LaunchCodeGitSSHUnsupportedByRuntime = "git_ssh_unsupported_by_runtime"

	// LaunchCodeImagePullFailed: the agent image could not be pulled
	// (Kubernetes ImagePullBackOff or ErrImagePull, or a failed local
	// container runtime pull).
	LaunchCodeImagePullFailed = "image_pull_failed"
	// LaunchCodeInvalidImage: the image reference is not valid
	// (Kubernetes InvalidImageName, or a malformed container image reference).
	LaunchCodeInvalidImage = "invalid_image"
	// LaunchCodeImageDigestRequired: the target runtime requires a digest-pinned
	// image (@sha256:...) and either the supplied image was not pinned by digest
	// (with tag resolution disabled or no registry host) or tag-to-digest
	// resolution failed.
	LaunchCodeImageDigestRequired = "image_digest_required"
	// LaunchCodeRuntimeUnavailable: the local container runtime daemon or
	// service is not running or could not be reached.
	LaunchCodeRuntimeUnavailable = "runtime_unavailable"
	// LaunchCodeImageLacksNetnsSetup: the agent image does not support the
	// `sciontool netns-setup` sidecar required by the broker for
	// runtime-managed metadata interception (broker/image version skew).
	LaunchCodeImageLacksNetnsSetup = "image_lacks_netns_setup"
	// LaunchCodeFirewallRequiresMetadataInterception: SCION_INIT_FIREWALL was
	// requested on Docker or Podman without runtime-managed metadata
	// interception (block or assign mode).
	LaunchCodeFirewallRequiresMetadataInterception = "firewall_requires_metadata_interception"
	// LaunchCodePodmanHostGatewayUnsupported: the host's Podman version is
	// older than 4.7 and cannot accept --add-host <host>:host-gateway.
	LaunchCodePodmanHostGatewayUnsupported = "podman_host_gateway_unsupported"
	// LaunchCodeContainerConfig: the runtime refused the agent container's
	// configuration, e.g. a missing secret or volume (Kubernetes
	// CreateContainerConfigError), or CPU and memory limits outside what
	// Cloud Run offers (runtime.ResourceLimitsError).
	LaunchCodeContainerConfig = "container_config"
	// LaunchCodeCrashLoop: the main container keeps crashing on start
	// (Kubernetes CrashLoopBackOff).
	LaunchCodeCrashLoop = "crash_loop"
	// LaunchCodeInitContainerFailed: an init container exited non-zero or
	// could not start.
	LaunchCodeInitContainerFailed = "init_container_failed"
	// LaunchCodeVolumeMountFailed: an NFS or image volume of the agent pod could
	// not be mounted (Kubernetes FailedMount or FailedAttachVolume).
	LaunchCodeVolumeMountFailed = "volume_mount_failed"
	// LaunchCodeVolumeUnhealthy: an NFS volume of the agent pod mounted
	// but is not usable from the agent container (not mounted there,
	// read-only, unreadable, not writable, or not answering).
	LaunchCodeVolumeUnhealthy = "volume_unhealthy"
	// LaunchCodeUnsupportedVolumeType: a configured volume uses a type that
	// the target runtime cannot realize (for example cloudrun-volume or
	// gke-shared-volume on a bind runtime).
	LaunchCodeUnsupportedVolumeType = "unsupported_volume_type"
	// LaunchCodeUnschedulable: the pod cannot be scheduled and the cluster
	// will not add capacity for it (not GKE).
	LaunchCodeUnschedulable = "unschedulable"
	// LaunchCodePodDisrupted: the pod was preempted, evicted or deleted
	// while the launch waited for it to become ready.
	LaunchCodePodDisrupted = "pod_disrupted"
	// LaunchCodeBrokerRestarted: the broker restarted while the launch was
	// in flight.
	LaunchCodeBrokerRestarted = "broker_restarted"
	// LaunchCodeDispatchFailed: the runtime broker did not accept the
	// launch. The hub's send failed with a known outcome (the broker
	// refused it or could not be reached), or the broker acknowledged a
	// different launch. The launch ends not_launched with this code.
	LaunchCodeDispatchFailed = "dispatch_failed"
	// LaunchCodeBudgetExhausted: a usage budget (tokens, estimated USD cost,
	// or weighted operational quota) covering the agent's project, billing
	// user, user-project, group, or agent scope is exhausted with a blocking
	// action (pause_new, suspend_and_pause, or stop_and_pause).
	LaunchCodeBudgetExhausted = "budget_exhausted"
	// LaunchCodeBudgetUnmeasured: the project sets usage.unmeasured_policy
	// to deny while an active non-zero usage budget cap applies (tokens or
	// estimated USD cost), and either the agent's harness does not report live
	// token usage (unmeasured, unknown, or calls_only) or an active blocking
	// USD cost budget has unpriced usage in the current window.
	LaunchCodeBudgetUnmeasured = "budget_unmeasured"
	// LaunchCodeInvalidMaxDuration: the agent's resolved max_duration (from
	// agent config, template, project default, or hub default) failed strict
	// duration parsing on the runtime broker.
	LaunchCodeInvalidMaxDuration = "invalid_max_duration"
	// LaunchCodeSkillSchemeUnsupportedByBroker: the agent's merged skill
	// references include a multi-provider SCM skill scheme (gl://, ado://, or
	// bb://, or its web URL) that the target runtime broker does not advertise
	// in Capabilities.SCMSkillProviders (ptone/scion#1421).
	LaunchCodeSkillSchemeUnsupportedByBroker = "skill_scheme_unsupported_by_broker"
	// LaunchCodeAppMountNameConflict: a bound Scion Application's mountName
	// collides with a configured shared directory name on the broker (ptone/scion#11027).
	LaunchCodeAppMountNameConflict = "app_mount_name_conflict"
	// LaunchCodeAppMountUnsupported: the broker's runtime and shared-dir
	// backend cannot realize an immutable read-only application snapshot mount.
	LaunchCodeAppMountUnsupported = "app_mount_unsupported"
	// LaunchCodeAppCacheFull: the broker-local application snapshot cache
	// cannot fit the requested snapshot after evicting all unleased entries.
	LaunchCodeAppCacheFull = "app_cache_full"
	// LaunchCodeRetiredProjectLayout: the project directory on the runtime
	// broker still holds a retired regular-file .scion marker (ptone/scion#11151).
	LaunchCodeRetiredProjectLayout = "retired_project_layout"
	// LaunchCodePrivateStatePermissions: broker private-state directories are
	// group- or world-writable and fail scionfs.PolicyPrivateState (ptone/scion#11152).
	LaunchCodePrivateStatePermissions = "private_state_permissions"
	// LaunchCodePreviousPodUnconfirmed: the previous pod of an NFS-home agent
	// has not finished terminating within the configured bound (retryable).
	LaunchCodePreviousPodUnconfirmed = "previous_pod_unconfirmed"
	// LaunchCodeSharedDirStorageUnconfigured: a Kubernetes agent launch declares
	// a shared directory whose PVC does not exist, and neither shared project
	// storage (NFS) nor shared_dir_storage_class is configured.
	LaunchCodeSharedDirStorageUnconfigured = "shared_dir_storage_unconfigured"
	// LaunchCodeResourceCeilingUnsupported: the Hub charged the launch
	// against its Runtime Broker's shared budget but the broker does not
	// advertise the resourceCeiling capability, so it cannot be trusted to
	// refuse a resolved request above the charge (ptone/scion#12807).
	LaunchCodeResourceCeilingUnsupported = "resource_ceiling_unsupported"
	// LaunchCodeResourceCeilingExceeded: the resource request the broker
	// resolved at start exceeds, or cannot be measured against, the CPU and
	// memory the Hub charged for the launch (HubAgentDefaults.ResourceCeiling);
	// refused before anything runs (ptone/scion#12807).
	LaunchCodeResourceCeilingExceeded = "resource_ceiling_exceeded"
)

// Image volume reasons refine existing launch codes without changing client labels.
const (
	ImageVolumeRejected    = "ImageVolumeRejected"
	ImageVolumeMountFailed = "ImageVolumeMountFailed"
	ImageVolumePullFailed  = "ImageVolumePullFailed"
)

// ImageVolumeFailureHint returns fixed operator guidance for a known image
// volume launch code and reason, or "" otherwise.
func ImageVolumeFailureHint(code, reason string) string {
	switch {
	case code == LaunchCodeContainerConfig && reason == ImageVolumeRejected:
		return "Kubernetes rejected an image volume; check cluster version and admission policies"
	case code == LaunchCodeVolumeMountFailed && reason == ImageVolumePullFailed:
		return "the image volume could not be pulled; check the image reference, pull policy and registry access (imagePullSecrets)"
	case code == LaunchCodeVolumeMountFailed && reason == ImageVolumeMountFailed:
		return "the image volume could not be mounted; check node runtime support and Pod events"
	default:
		return ""
	}
}
