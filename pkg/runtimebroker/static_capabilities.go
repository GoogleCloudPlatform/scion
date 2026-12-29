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
	"github.com/GoogleCloudPlatform/scion/pkg/agent"
	"github.com/GoogleCloudPlatform/scion/pkg/hubclient"
	scionrt "github.com/GoogleCloudPlatform/scion/pkg/runtime"
	"github.com/GoogleCloudPlatform/scion/pkg/scm"
)

// StaticCapabilities are the capabilities this broker binary reports for a
// default runtime rt. They are fixed by the binary and the runtime, so a
// broker sends them at registration (StaticCapabilityNames, on the
// registration and join) as well as on every heartbeat: the Hub then knows
// them before the first heartbeat and does not refuse a create with a
// spurious 412 in between (ptone/scion#2918).
//
// StartsInFlight is set only when the heartbeat actually carries the
// starts-in-flight list, so it is not part of this static set.
//
// nodeImageRegistry is the broker's SCION_IMAGE_REGISTRY
// (config.ImageRegistryFromEnv); it is a node configuration value carried
// with the capabilities, not a feature flag (ptone/scion#3916).
func StaticCapabilities(rt scionrt.Runtime, nodeImageRegistry string) *hubclient.BrokerCapabilities {
	return &hubclient.BrokerCapabilities{
		NodeImageRegistry:      nodeImageRegistry,
		WebPTY:                 webPTYSupported(rt),
		Sync:                   true,
		Attach:                 scionrt.HasAttachSupport(rt),
		Reprovision:            true,
		AsyncLaunch:            true,
		AsyncStart:             true, // async start of existing agents (ptone/scion#4669)
		EmptyPerAgentWorkspace: scionrt.HasEmptyPerAgentSupport(rt),
		EphemeralPersistence:   scionrt.HasEphemeralPersistenceSupport(rt),
		// This broker honours localOnly deletes and confirms a moved
		// agent's NFS workspace before provisioning it (agent move).
		AgentMove: true,
		// This broker can be the target of a forced move: it confirms it
		// has no files for the agent before provisioning it with a fresh
		// workspace (ptone/scion#5441).
		AgentMoveRecreate: true,
		// This broker implements the portable workspace+$HOME bundle move
		// endpoints (precheck, export, import) and WorkspaceSource="move-bundle"
		// provision (ptone/scion#8960), advertised only when a supported
		// runtime is configured.
		AgentMoveBundle: moveBundleSupported(rt),
		// This broker's reprovision reuses an empty-per-agent workspace in
		// place (miller79/scion#167).
		ReprovisionEmptyPerAgent: true,
		// This broker's reprovision resets an agent home on the advertised
		// runtimes (ptone/scion#7757).
		ReprovisionResetHomeRuntimes: ReprovisionResetHomeRuntimes(),
		RestartingRuntimes:           RestartingRuntimes(),
		// This broker re-renders the provision-rendered keys the hub lists
		// in changed_fields at start (ptone/scion#3982).
		ChangedFields: true,
		// This broker applies cleared_fields at start (ptone/scion#4890).
		ClearedFields: true,
		// This broker honours an explicit count limit of 0 as "no limit"
		// (ptone/scion#5605).
		UnlimitedCountLimits: true,
		// This broker enforces Hub-supplied LimitCeilings and echoes
		// effective limits back to the Hub (ptone/scion#9371).
		LimitCeilings: true,
		// This broker refuses a start whose resolved resource request
		// exceeds the Hub's shared-budget ceiling (ptone/scion#12807).
		ResourceCeiling: true,
		// This broker applies the resources sub-field entries of
		// cleared_fields at start (ptone/scion#5676).
		ClearedResourceSubfields: true,
		// This broker redeems attachment delivery capabilities and writes
		// the files into the agent's home (ptone/scion#4596).
		AttachmentDelivery: true,
		// This broker writes create-time HomeFiles entries into the newly
		// provisioned agent's home directory (ptone/scion#8058).
		HomeFiles: true,
		// This broker honours githubTokenInstallationOnly by refusing host-env
		// passthrough and non-Hub config injection for blocked GitHub token
		// keys (ptone/scion#8058).
		GitHubTokenInstallationOnly: true,
		// This broker sets githubCredentialRef on Hub-resolved gh:// skills so
		// PAT-resolved skills download with the broker's GH_* chain
		// (ptone/scion#9549).
		HubGHCredentialRef: true,
		// This broker can realize immutable Scion Application snapshots via
		// broker-local cache bind mounts (mode M1) on supported container
		// runtimes (ptone/scion#11027).
		AppSnapshots: appSnapshotsSupported(rt),
		// This broker implements POST /api/v1/agents/{agent}/app-reference and
		// the Conduit-only deliver-app-reference callback (ptone/scion#12159).
		ArtifactAppReferenceV1: true,
		// This broker accepts ProvisionGitSSH over dispatch for SSH project
		// remotes without host SSH fallback (ptone/scion#1421).
		GitSSHKey: true,
		// This broker resolves non-GitHub SCM skill refs directly via
		// SCMSkillResolver for the listed providers (ptone/scion#1421).
		SCMSkillProviders: SCMSkillProviders(),
		// This broker honours captureHold on delete by running pre-delete
		// trajectory harvest and returning 409 capture_pending while retaining
		// files when unshipped capture remains (ptone/scion#10610).
		CaptureHold: true,
		// This broker supports live env-gather evaluation on POST /start and
		// POST /restart (ptone/scion#6101, ptone/scion#6109).
		StartEnvGather: true,
		// Default workload sets are agent-only until a flat instance explicitly
		// declares desktop support and local opt-in (ptone/scion#12795).
		SupportedWorkloads: []string{"agents"},
		EnabledWorkloads:   []string{"agents"},
	}
}

// webPTYSupported reports whether this broker's web terminal (the WebSocket
// PTY attach in pty_handlers.go, reached directly or over the control
// channel) can open a session on agents of runtime rt. It is the single
// source for the WebPTY capability, used by both StaticCapabilities and the
// info handler.
//
// It is an allow-list of the runtime implementations the PTY path is known
// to serve, so a runtime added later reports false until it is added here:
//   - docker, podman and the Apple container runtime: "<name> exec -it ...
//     tmux attach-session" under a local PTY (startDockerExec), the same
//     command each runtime's own Attach runs;
//   - kubernetes: the client-go SPDY exec bridged to the WebSocket
//     (runK8sExec);
//   - cloudrun-sandbox: the sandbox binary's exec under a local PTY
//     (startCloudRunSandboxExec);
//   - substrate: the control server's /scion/v1/pty WebSocket bridged
//     through SubstrateRuntime.DialPTY (runPTYDialer).
//
// Everything else reports false, including a nil rt, a degraded
// *ErrorRuntime placeholder, and cloudrun (its instances are reached through
// the Cloud Run exec connector, which the PTY path does not use). The type
// check is on the runtime implementation itself, so profile aliases (k8s,
// remote, local) resolve to the same answer as the runtime they construct.
func webPTYSupported(rt scionrt.Runtime) bool {
	switch rt.(type) {
	case *scionrt.DockerRuntime, *scionrt.PodmanRuntime, *scionrt.AppleContainerRuntime,
		*scionrt.KubernetesRuntime, *scionrt.CloudRunSandboxRuntime, *scionrt.SubstrateRuntime:
		// None of these opts out of attach today; the check keeps the
		// answer right in case a listed runtime later does.
		return scionrt.HasAttachSupport(rt)
	default:
		return false
	}
}

// appSnapshotsSupported reports whether runtime rt supports Scion Application
// snapshots — either via broker-local read-only bind mounts (mode M1: Docker,
// Podman, Apple Container) or Hub-materialized shared-backend mounts (mode M2:
// Kubernetes, Cloud Run, which refuse with app_mount_unsupported when no
// supported shared backend is configured).
func appSnapshotsSupported(rt scionrt.Runtime) bool {
	switch rt.(type) {
	case *scionrt.DockerRuntime, *scionrt.PodmanRuntime, *scionrt.AppleContainerRuntime,
		*scionrt.KubernetesRuntime, *scionrt.CloudRunRuntime:
		return true
	default:
		return false
	}
}

// moveBundleSupported reports whether rt is a runtime for which this broker
// supports portable workspace+$HOME bundle moves (ptone/scion#8960).
//
// Dispatches through the single agent.MoveBundleRuntimeConfigured registry
// keyed by runtime name, while explicitly excluding nil runtimes and degraded
// *ErrorRuntime placeholders.
func moveBundleSupported(rt scionrt.Runtime) bool {
	if rt == nil {
		return false
	}
	if _, isErr := rt.(*scionrt.ErrorRuntime); isErr {
		return false
	}
	return agent.MoveBundleRuntimeConfigured(rt.Name())
}

// StaticCapabilityNames is StaticCapabilities as the capability names the
// registration and join requests carry (the names the Hub's
// capabilitiesFromStrings accepts).
func StaticCapabilityNames(rt scionrt.Runtime) []string {
	c := StaticCapabilities(rt, "")
	var names []string
	add := func(on bool, name string) {
		if on {
			names = append(names, name)
		}
	}
	add(c.WebPTY, "webPty")
	add(c.Sync, "sync")
	add(c.Attach, "attach")
	add(c.Reprovision, "reprovision")
	add(c.AsyncLaunch, "asyncLaunch")
	add(c.AsyncStart, "asyncStart")
	add(c.EmptyPerAgentWorkspace, "emptyPerAgentWorkspace")
	add(c.EphemeralPersistence, "ephemeralPersistence")
	add(c.AgentMove, "agentMove")
	add(c.AgentMoveRecreate, "agentMoveRecreate")
	add(c.AgentMoveBundle, "agentMoveBundle")
	add(c.ReprovisionEmptyPerAgent, "reprovisionEmptyPerAgent")
	for _, rt := range c.ReprovisionResetHomeRuntimes {
		names = append(names, ReprovisionResetHomeCapabilityPrefix+rt)
	}
	for _, rt := range c.RestartingRuntimes {
		names = append(names, RestartingRuntimeCapabilityPrefix+rt)
	}
	add(c.ChangedFields, "changedFields")
	add(c.ClearedFields, "clearedFields")
	add(c.UnlimitedCountLimits, "unlimitedCountLimits")
	add(c.LimitCeilings, "limitCeilings")
	add(c.ResourceCeiling, "resourceCeiling")
	add(c.ClearedResourceSubfields, "clearedResourceSubfields")
	add(c.AttachmentDelivery, "attachmentDelivery")
	add(c.HomeFiles, "homeFiles")
	add(c.GitHubTokenInstallationOnly, "githubTokenInstallationOnly")
	add(c.HubGHCredentialRef, "hubGhCredentialRef")
	add(c.AppSnapshots, "appSnapshots")
	add(c.ArtifactAppReferenceV1, "artifact_app_reference_v1")
	add(c.GitSSHKey, "gitSshKey")
	for _, p := range c.SCMSkillProviders {
		names = append(names, SCMSkillProviderCapabilityPrefix+p)
	}
	add(c.CaptureHold, "captureHold")
	add(c.StartEnvGather, "startEnvGather")
	if c.SupportedWorkloads != nil || c.EnabledWorkloads != nil {
		names = append(names, WorkloadsDeclaredCapabilityName)
	}
	for _, w := range c.SupportedWorkloads {
		names = append(names, SupportedWorkloadCapabilityPrefix+w)
	}
	for _, w := range c.EnabledWorkloads {
		names = append(names, EnabledWorkloadCapabilityPrefix+w)
	}
	return names
}

// WorkloadCapabilityNames encodes SupportedWorkloads and EnabledWorkloads into
// registration capability names, emitting WorkloadsDeclaredCapabilityName when
// either slice is non-nil so an explicit empty set survives registration.
func WorkloadCapabilityNames(supported, enabled []string) []string {
	var names []string
	if supported != nil || enabled != nil {
		names = append(names, WorkloadsDeclaredCapabilityName)
	}
	for _, w := range supported {
		names = append(names, SupportedWorkloadCapabilityPrefix+w)
	}
	for _, w := range enabled {
		names = append(names, EnabledWorkloadCapabilityPrefix+w)
	}
	return names
}

// ReprovisionResetHomeCapabilityPrefix starts the registration capability
// name of each runtime in ReprovisionResetHomeRuntimes
// ("reprovisionResetHome:docker").
const ReprovisionResetHomeCapabilityPrefix = "reprovisionResetHome:"

// ReprovisionResetHomeRuntimes returns the runtimes on which this broker's
// reprovision resets an agent home completely: both the broker directory
// and any runtime home leaf (ptone/scion#7757). Runtimes that keep a
// copy of the home elsewhere (an NFS leaf) are added once they clear it.
func ReprovisionResetHomeRuntimes() []string {
	return []string{"docker", "podman", "container", "cloudrun", "cloudrun-instances", "kubernetes"}
}

// RestartingRuntimeCapabilityPrefix starts the registration capability name
// of each runtime in RestartingRuntimes ("restartingRuntime:cloudrun").
const RestartingRuntimeCapabilityPrefix = "restartingRuntime:"

// RestartingRuntimes returns the runtimes on which the platform may restart
// an agent container that exited: Cloud Run Instances run under the
// platform-default restart policy (ptone/scion#5141). Docker, Podman and
// Kubernetes agents are never restarted (no restart policy, or Never).
func RestartingRuntimes() []string {
	return []string{"cloudrun", "cloudrun-instances"}
}

// SCMSkillProviderCapabilityPrefix starts the registration capability name of
// each provider in SCMSkillProviders ("scmSkillProvider:gitlab").
const SCMSkillProviderCapabilityPrefix = "scmSkillProvider:"

// SCMSkillProviders returns the non-GitHub SCM providers whose skill refs this
// broker resolves directly via SCMSkillResolver (ptone/scion#1421).
func SCMSkillProviders() []string {
	return []string{string(scm.GitLab), string(scm.AzureDevOps), string(scm.Bitbucket)}
}

// WorkloadsDeclaredCapabilityName signals that the registering broker
// explicitly declared its workload sets (distinguishing an explicit empty set
// from a legacy broker that omitted workload declarations).
const WorkloadsDeclaredCapabilityName = "workloads_declared"

// SupportedWorkloadCapabilityPrefix starts the registration capability name of
// each workload in SupportedWorkloads ("supported_workload:desktops").
const SupportedWorkloadCapabilityPrefix = "supported_workload:"

// EnabledWorkloadCapabilityPrefix starts the registration capability name of
// each workload in EnabledWorkloads ("enabled_workload:desktops").
const EnabledWorkloadCapabilityPrefix = "enabled_workload:"
