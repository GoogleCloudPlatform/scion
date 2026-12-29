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

package cmd

import (
	"strings"

	"github.com/GoogleCloudPlatform/scion/pkg/api"
)

// Labels for the launch steps and failure codes a Hub reports on an agent's
// launch (design wave 3 §3 E-e, ptone/scion#4670). The texts are shared with
// the web agent page: keep the two tables identical. Labels are lower case
// with no final period so they can be embedded: "provisioning (waiting to
// be scheduled)" and "did not start (image_pull_failed: the agent image
// could not be pulled)". The code texts match the broker's fixed failure
// texts (pkg/runtimebroker/run_launch.go), which start the agent's message.

// launchStepLabels maps a launch step to its label.
var launchStepLabels = map[string]string{
	api.LaunchStepClaim:              "claiming the launch",
	api.LaunchStepPreClean:           "removing a leftover from an earlier agent",
	api.LaunchStepSecrets:            "creating secrets",
	api.LaunchStepPodCreate:          "creating the pod",
	api.LaunchStepScheduling:         "waiting to be scheduled",
	api.LaunchStepAwaitingCapacity:   "waiting for node capacity",
	api.LaunchStepInitContainers:     "running init containers",
	api.LaunchStepContainerCreate:    "preparing the container (image pull, volume mounts)",
	api.LaunchStepImagePull:          "pulling the image",
	api.LaunchStepContainerStart:     "starting the container",
	api.LaunchStepHomeSync:           "copying the agent home",
	api.LaunchStepWorkspaceSync:      "copying the workspace",
	api.LaunchStepStartupGate:        "starting the agent",
	api.LaunchStepLaunching:          "launching",
	api.LaunchStepSandboxLayout:      "preparing the sandbox",
	api.LaunchStepWorkspaceProvision: "provisioning the workspace",
	api.LaunchStepInstanceStart:      "starting the instance",
	api.LaunchStepInstanceCreate:     "creating the instance",
	api.LaunchStepActorTemplate:      "preparing the actor template",
	api.LaunchStepActorCreate:        "creating the actor",
}

// launchCodeLabels maps a launch failure code to its label.
var launchCodeLabels = map[string]string{
	api.LaunchCodeLaunchTimeout:                        "the launch timed out",
	api.LaunchCodeBrokerLost:                           "the runtime broker stopped responding",
	api.LaunchCodeHubUnreachable:                       "the runtime broker could not reach the hub",
	api.LaunchCodeNameInUse:                            "another agent or run holds the name",
	api.LaunchCodeTemplateNotFound:                     "the template or harness config was not found",
	api.LaunchCodeRuntimeError:                         "the runtime could not start the agent",
	api.LaunchCodeLaunchStopped:                        "the launch was stopped",
	api.LaunchCodeAgentError:                           "the agent failed to start",
	api.LaunchCodeHarnessConfigPolicy:                  "the harness config is not allowed by policy",
	api.LaunchCodeHarnessConfigUnusable:                "the harness config cannot be used",
	api.LaunchCodeAgentStateUnavailable:                "the agent's state on the broker is unavailable",
	api.LaunchCodeAgentStateConflict:                   "the agent's state on the broker cannot be used",
	api.LaunchCodeProjectPathNotInitialized:            "the project path on the runtime broker is not initialized as a project",
	api.LaunchCodeGitConfigRefused:                     "the repository's git config sets keys agents may not be given",
	api.LaunchCodeHostedConfigRefused:                  "the hosted server does not allow this member-written config",
	api.LaunchCodeAgentPolicyRefused:                   "the broker's agent policy refused this configuration",
	api.LaunchCodeWorkspaceNotPermitted:                "the agent workspace path is not permitted",
	api.LaunchCodeLimitCeilingsUnsupported:             "the runtime broker does not support hub agent limit ceilings",
	api.LaunchCodeTelemetryEnforcementUnsupported:      "the runtime broker does not support enforced telemetry; upgrade the broker",
	api.LaunchCodeGitSSHUnsupportedByBroker:            "the runtime broker does not support project ssh git keys; upgrade the broker",
	api.LaunchCodeGitSSHUnsupportedByRuntime:           "this runtime does not support project ssh git keys",
	api.BrokerErrCodeSkillResolution:                   "a required skill could not be resolved",
	api.BrokerErrCodeStorageMigrationRequired:          "the agent's storage settings must be migrated first",
	api.LaunchCodeImagePullFailed:                      "the agent image could not be pulled",
	api.LaunchCodeInvalidImage:                         "the agent image reference is not valid",
	api.LaunchCodeImageDigestRequired:                  "the runtime requires an agent image pinned by sha256 digest",
	api.LaunchCodeRuntimeUnavailable:                   "the container runtime is not running or could not be reached; start the container runtime and retry",
	api.LaunchCodeImageLacksNetnsSetup:                 "the agent image does not support runtime-managed metadata interception required by this broker; update the agent image to match the broker, or set the metadata mode to passthrough",
	api.LaunchCodeFirewallRequiresMetadataInterception: "the init firewall (SCION_INIT_FIREWALL) requires metadata mode block or assign on Docker/Podman (firewall-only mode is not supported)",
	api.LaunchCodePodmanHostGatewayUnsupported:         "podman does not support --add-host host-gateway; upgrade to Podman 4.7 or newer",
	api.LaunchCodeContainerConfig:                      "the agent container could not be configured",
	api.LaunchCodeCrashLoop:                            "the agent container keeps crashing on start",
	api.LaunchCodeInitContainerFailed:                  "an init container of the agent pod failed",
	api.LaunchCodeVolumeMountFailed:                    "an agent volume could not be mounted",
	api.LaunchCodeVolumeUnhealthy:                      "an agent volume is mounted but not usable",
	api.LaunchCodeUnsupportedVolumeType:                "an agent volume uses a type not supported by this runtime",
	api.LaunchCodeUnschedulable:                        "the agent pod cannot be scheduled",
	api.LaunchCodePodDisrupted:                         "the agent pod was preempted, evicted or deleted while starting",
	api.LaunchCodeBrokerRestarted:                      "the runtime broker restarted during the launch",
	api.LaunchCodeDispatchFailed:                       "the runtime broker did not accept the launch",
	api.LaunchCodeBudgetExhausted:                      "the usage budget has been exhausted",
	api.LaunchCodeBudgetUnmeasured:                     "usage is not measured or priced under this project's policy",
	api.LaunchCodeInvalidMaxDuration:                   "invalid max_duration: must be a non-negative duration such as 30m or 2h (check the agent, template, project or hub default)",
	api.LaunchCodeSkillSchemeUnsupportedByBroker:       "the runtime broker does not support the skill provider; upgrade the broker",
	api.LaunchCodeAppMountNameConflict:                 "the bound application mount name collides with a shared directory",
	api.LaunchCodeAppMountUnsupported:                  "this runtime and storage backend cannot mount an application snapshot",
	api.LaunchCodeAppCacheFull:                         "the runtime broker application snapshot cache is full",
	api.LaunchCodeRetiredProjectLayout:                 "the project directory on this broker uses a retired layout; run scion doctor on the broker host",
	api.LaunchCodePrivateStatePermissions:              "broker state directories are group or world writable; run scion doctor on the broker host",
	api.LaunchCodePreviousPodUnconfirmed:               "the previous agent pod has not finished terminating; retry later",
	api.LaunchCodeSharedDirStorageUnconfigured:         "shared directory storage is not configured: set shared_dir_storage_class to a ReadWriteMany storage class, configure NFS project storage, or disable default_scratchpad and remove the project's shared directories",
	api.LaunchCodeResourceCeilingUnsupported:           "the runtime broker does not enforce shared budget resource ceilings; upgrade the runtime broker",
	api.LaunchCodeResourceCeilingExceeded:              "the agent's resolved resource request exceeds the shared budget charge admitted for it",
}

// launchStepLabel returns the label for a launch step. A step this CLI does
// not know (a newer Hub or runtime) is shown with "_" as a space.
func launchStepLabel(step string) string {
	return launchLabel(launchStepLabels, step)
}

// launchCodeLabel returns the label for a launch failure code, with the same
// fallback as launchStepLabel.
func launchCodeLabel(code string) string {
	return launchLabel(launchCodeLabels, code)
}

func launchLabel(labels map[string]string, key string) string {
	if l, ok := labels[key]; ok {
		return l
	}
	return strings.ReplaceAll(key, "_", " ")
}
