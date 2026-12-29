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

import (
	"strings"
	"testing"
)

// TestLaunchVocabularyValues pins the wire values of the launch steps and
// codes: they are stored by the hub and shown to clients, and the existing
// ones must match the strings the broker and store already use.
func TestLaunchVocabularyValues(t *testing.T) {
	for _, c := range []struct{ got, want string }{
		{LaunchStepClaim, "claim"},
		{LaunchStepPreClean, "pre_clean"},
		{LaunchStepSecrets, "secrets"},
		{LaunchStepPodCreate, "pod_create"},
		{LaunchStepScheduling, "scheduling"},
		{LaunchStepAwaitingCapacity, "awaiting_capacity"},
		{LaunchStepInitContainers, "init_containers"},
		{LaunchStepContainerCreate, "container_create"},
		{LaunchStepImagePull, "image_pull"},
		{LaunchStepContainerStart, "container_start"},
		{LaunchStepHomeSync, "home_sync"},
		{LaunchStepWorkspaceSync, "workspace_sync"},
		{LaunchStepStartupGate, "startup_gate"},
		{LaunchStepLaunching, "launching"},
		{LaunchStepSandboxLayout, "sandbox_layout"},
		{LaunchStepWorkspaceProvision, "workspace_provision"},
		{LaunchStepInstanceStart, "instance_start"},
		{LaunchStepInstanceCreate, "instance_create"},
		{LaunchStepActorTemplate, "actor_template"},
		{LaunchStepActorCreate, "actor_create"},

		{LaunchCodeLaunchTimeout, "launch_timeout"},
		{LaunchCodeBrokerLost, "broker_lost"},
		{LaunchCodeHubUnreachable, "hub_unreachable"},
		{LaunchCodeNameInUse, "name_in_use"},
		{LaunchCodeTemplateNotFound, "template_not_found"},
		{LaunchCodeRuntimeError, "runtime_error"},
		{LaunchCodeLaunchStopped, "launch_stopped"},
		{LaunchCodeAgentError, "agent_error"},
		{LaunchCodeHarnessConfigPolicy, "harness_config_policy"},
		{LaunchCodeHarnessConfigUnusable, "harness_config_unusable"},
		{LaunchCodeAgentStateUnavailable, "agent_state_unavailable"},
		{LaunchCodeAgentStateConflict, "agent_state_conflict"},
		{LaunchCodeGitConfigRefused, "git_config_refused"},
		{LaunchCodeHostedConfigRefused, "hosted_config_refused"},
		{LaunchCodeAgentPolicyRefused, "agent_policy_refused"},
		{LaunchCodeWorkspaceNotPermitted, "workspace_not_permitted"},
		{LaunchCodeLimitCeilingsUnsupported, "limit_ceilings_unsupported"},
		{LaunchCodeTelemetryEnforcementUnsupported, "telemetry_enforcement_unsupported"},
		{LaunchCodeGitSSHUnsupportedByBroker, "git_ssh_unsupported_by_broker"},
		{LaunchCodeGitSSHUnsupportedByRuntime, "git_ssh_unsupported_by_runtime"},
		{LaunchCodeImagePullFailed, "image_pull_failed"},
		{LaunchCodeInvalidImage, "invalid_image"},
		{LaunchCodeImageDigestRequired, "image_digest_required"},
		{LaunchCodeRuntimeUnavailable, "runtime_unavailable"},
		{LaunchCodeImageLacksNetnsSetup, "image_lacks_netns_setup"},
		{LaunchCodeFirewallRequiresMetadataInterception, "firewall_requires_metadata_interception"},
		{LaunchCodePodmanHostGatewayUnsupported, "podman_host_gateway_unsupported"},
		{LaunchCodeContainerConfig, "container_config"},
		{LaunchCodeCrashLoop, "crash_loop"},
		{LaunchCodeInitContainerFailed, "init_container_failed"},
		{LaunchCodeVolumeMountFailed, "volume_mount_failed"},
		{LaunchCodeVolumeUnhealthy, "volume_unhealthy"},
		{LaunchCodeUnsupportedVolumeType, "unsupported_volume_type"},
		{LaunchCodeUnschedulable, "unschedulable"},
		{LaunchCodeBrokerRestarted, "broker_restarted"},
		{LaunchCodeDispatchFailed, "dispatch_failed"},
		{LaunchCodePodDisrupted, "pod_disrupted"},
		{LaunchCodeBudgetExhausted, "budget_exhausted"},
		{LaunchCodeBudgetUnmeasured, "budget_unmeasured"},
		{LaunchCodeInvalidMaxDuration, "invalid_max_duration"},
		{LaunchCodeSkillSchemeUnsupportedByBroker, "skill_scheme_unsupported_by_broker"},
		{LaunchCodeAppMountNameConflict, "app_mount_name_conflict"},
		{LaunchCodeAppMountUnsupported, "app_mount_unsupported"},
		{LaunchCodeAppCacheFull, "app_cache_full"},
		{LaunchCodeRetiredProjectLayout, "retired_project_layout"},
		{LaunchCodePrivateStatePermissions, "private_state_permissions"},
		{LaunchCodePreviousPodUnconfirmed, "previous_pod_unconfirmed"},
		{LaunchCodeSharedDirStorageUnconfigured, "shared_dir_storage_unconfigured"},
		{LaunchCodeResourceCeilingUnsupported, "resource_ceiling_unsupported"},
		{LaunchCodeResourceCeilingExceeded, "resource_ceiling_exceeded"},
	} {
		if c.got != c.want {
			t.Errorf("constant value %q, want %q", c.got, c.want)
		}
	}
}

func TestWorkspaceNotPermittedReasons(t *testing.T) {
	reasons := []struct {
		got  string
		want string
	}{
		{WorkspaceNotPermittedReasonProjectPathUnresolved, "project_path_unresolved"},
		{WorkspaceNotPermittedReasonRootsUnresolved, "roots_unresolved"},
		{WorkspaceNotPermittedReasonOutsidePermittedRoots, "outside_permitted_roots"},
		{WorkspaceNotPermittedReasonInvalidSource, "invalid_source"},
	}
	seenMessages := make(map[string]string, len(reasons))
	for _, r := range reasons {
		if r.got != r.want {
			t.Errorf("constant = %q, want %q", r.got, r.want)
		}
		if norm := NormalizeWorkspaceNotPermittedReason(r.got); norm != r.got {
			t.Errorf("NormalizeWorkspaceNotPermittedReason(%q) = %q, want %q", r.got, norm, r.got)
		}
		msg := WorkspaceNotPermittedMessage(r.got)
		if msg == "" {
			t.Errorf("WorkspaceNotPermittedMessage(%q) returned empty string", r.got)
		}
		if strings.ContainsAny(msg, `/\`) {
			t.Errorf("WorkspaceNotPermittedMessage(%q) = %q must not contain path separators", r.got, msg)
		}
		if prev, dup := seenMessages[msg]; dup {
			t.Errorf("WorkspaceNotPermittedMessage(%q) duplicates message for %q: %q", r.got, prev, msg)
		}
		seenMessages[msg] = r.got
	}

	// Unrecognized or path-bearing reasons normalize to "" and fall back to the generic message.
	for _, bad := range []string{"", "unknown_reason", "/home/scion/.scion/projects/foo", "outside_permitted_roots\n"} {
		if norm := NormalizeWorkspaceNotPermittedReason(bad); norm != "" {
			t.Errorf("NormalizeWorkspaceNotPermittedReason(%q) = %q, want empty", bad, norm)
		}
		msg := WorkspaceNotPermittedMessage(bad)
		if msg != WorkspaceNotPermittedMessage("") {
			t.Errorf("WorkspaceNotPermittedMessage(%q) = %q, want generic fallback", bad, msg)
		}
		if strings.ContainsAny(msg, `/\`) {
			t.Errorf("generic fallback message %q must not contain path separators", msg)
		}
	}
}
