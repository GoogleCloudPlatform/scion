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

package agent

import (
	"context"
	"errors"
	"maps"
	"reflect"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/agent/state"
	"github.com/GoogleCloudPlatform/scion/pkg/api"
	"github.com/GoogleCloudPlatform/scion/pkg/config"
	"github.com/GoogleCloudPlatform/scion/pkg/projectkeys"
	"github.com/GoogleCloudPlatform/scion/pkg/runtime"
)

var errDockerCheckProfile = errors.New("restricted Docker check profiles can only be launched through the Hub")

// Project settings can select a profile but cannot reserve or release a
// check name. Compare both views even when launching an existing home.
func dockerCheckProfile(ctx context.Context, settings *config.VersionedSettings, profile string) (*config.DockerCheckProfile, error) {
	operator, _, err := config.LoadGlobalSettingsWithOverlayFor(ctx)
	if err != nil || operator == nil {
		if !config.DockerCheckProfilesAbsent() {
			return nil, errors.New("operator profile settings unavailable")
		}
		operator = &config.VersionedSettings{} // Still reject any effective check pins.
	}
	if profile == "" {
		profile = operator.ActiveProfile
		if settings != nil {
			profile = settings.ActiveProfile
		}
	}
	pins := operator.Profiles[profile].DockerCheck
	if settings != nil && !reflect.DeepEqual(pins, settings.Profiles[profile].DockerCheck) {
		return nil, errDockerCheckProfile
	}
	return pins, nil
}

func dockerCheckHarness(h config.HarnessConfigEntry, image string) bool {
	return h.Harness != "" && h.Harness != config.ShellHarnessConfigName &&
		(h.Image == "" || h.Image == image) && (h.User == "" || h.User == "1000:1000") &&
		reflect.DeepEqual(h, config.HarnessConfigEntry{Name: h.Name, Harness: h.Harness, Image: h.Image, User: h.User})
}

// A check always requests its own duration. It has no turn or model-call
// accounting, so those defaults and ceilings must not appear in the result.
func clampDockerCheckDuration(cfg *api.ScionConfig, defaults *api.HubAgentDefaults) []string {
	if defaults == nil || defaults.LimitCeilings == nil {
		return nil
	}
	return config.ClampLimits(cfg, &api.LimitCeilings{MaxDuration: defaults.LimitCeilings.MaxDuration})
}

// startDockerCheck runs before normal provisioning. In particular, it never
// materializes a workspace, agent home, token, prompt, or harness hooks.
func (m *AgentManager) startDockerCheck(ctx context.Context, opts api.StartOptions) (*api.AgentInfo, error) {
	docker, ok := m.Runtime.(*runtime.DockerRuntime)
	check := opts.DockerCheck
	if !ok || check == nil || (opts.Template != "" && opts.Template != "default") || opts.TemplateContentHash != "" || !opts.BrokerMode || opts.HostedMode || !opts.FreshProvision || opts.Resume || opts.Detached == nil || !*opts.Detached ||
		check.AgentID == "" || check.BrokerID == "" || opts.RunID == "" || opts.HubProjectID == "" || opts.Profile == "" ||
		opts.HarnessConfigPath == "" || opts.HarnessConfigContentHash != check.HarnessConfigHash ||
		opts.InlineConfig == nil || !opts.InlineConfig.IsDockerCheckConfig() || opts.InlineConfig.Image != opts.Image ||
		opts.Workspace != "" || opts.SharedWorkspace || opts.Task != "" || opts.GitSSH != nil || opts.HostCredentialFiles ||
		len(opts.ResolvedSecrets)+len(opts.HomeFiles)+len(opts.Env) != 0 || opts.HubIssuedToken != "" {
		return nil, errors.New("incompatible Docker check launch")
	}

	// Resolve only the pinned file and the operator's profile. The normal
	// template pipeline can consult project defaults and fetch remote files.
	settings, _, err := config.LoadGlobalSettingsWithOverlayFor(ctx)
	if err != nil || settings == nil {
		return nil, errors.New("cannot load operator settings for the Docker check")
	}
	profile := opts.Profile
	p := settings.Profiles[profile]
	if p.DockerCheck == nil || p.DockerCheck.ImageID != opts.Image || p.DockerCheck.HarnessConfigHash != check.HarnessConfigHash || p.DefaultHarnessConfig != opts.HarnessConfig {
		return nil, errors.New("the Docker check profile changed during resolution")
	}
	hc, revision, err := config.LoadDockerCheckHarness(opts.HarnessConfigPath, check.HarnessConfigHash)
	if err != nil || !dockerCheckHarness(hc.Config, opts.Image) {
		return nil, errors.New("incompatible Docker check harness-config")
	}
	if err := CheckHarnessConfigPolicy(ctx, opts.HarnessConfig, hc.Config); err != nil {
		return nil, err
	}
	c := *opts.InlineConfig
	clamped := clampDockerCheckDuration(&c, api.HubAgentDefaultsFromContext(ctx))
	d, err := c.ParseMaxDuration()
	if err != nil || d < time.Second {
		return nil, errors.New("a Docker check requires max_duration of at least one second")
	}
	deadline := time.Now().UTC().Add(d)
	slug := api.Slugify(opts.Name)
	labels := map[string]string{
		"scion.agent": "true", "scion.name": slug, api.LabelAgentID: check.AgentID, api.LabelRunID: opts.RunID,
		"scion.harness_config": opts.HarnessConfig, "scion.dev/harness-config-hash": check.HarnessConfigHash,
		"scion.dev/check-profile": profile, "scion.dev/check-broker": check.BrokerID,
	}
	maps.Copy(labels, projectkeys.ProjectIDLabels(opts.HubProjectID))
	maps.Copy(labels, projectkeys.ProjectNameLabels(opts.HubProjectID))
	maps.Copy(labels, m.ownerLabels())
	cfg := runtime.RunConfig{
		Name: "scion-check-" + check.AgentID, Image: opts.Image, Labels: labels, RunDeadline: deadline,
		InitFirewall: opts.InitFirewall, Checkpoint: opts.Checkpoint, ObserveResourceCreated: opts.ObserveResourceCreated,
		Resources: &api.ResourceSpec{Limits: api.ResourceList{CPU: "500m", Memory: "512Mi"}},
	}
	policy, err := loadStartAgentPolicy(opts.Name)
	if err != nil {
		return nil, err
	}
	if err := enforceAgentPolicy(policy, opts.Name, docker.Name(), &cfg); err != nil {
		return nil, err
	}
	if cfg.Image != opts.Image {
		return nil, errors.New("a Docker check must use the pinned image")
	}
	id, err := docker.RunDockerCheck(ctx, cfg)
	if err != nil {
		return nil, err
	}
	return &api.AgentInfo{
		ID: check.AgentID, RunID: opts.RunID, ContainerID: id, Slug: slug, Name: slug, ProjectID: opts.HubProjectID,
		Runtime: docker.Name(), Phase: string(state.PhaseRunning), Profile: profile, Image: opts.Image,
		HarnessConfig: opts.HarnessConfig, Harness: hc.Config.Harness, HarnessConfigRevision: revision,
		HarnessConfigContentHash: check.HarnessConfigHash, ConfigResolved: true, DockerCheck: true,
		EffectiveMaxDuration: c.MaxDuration, EffectiveRunDeadline: deadline.Format(time.RFC3339Nano), LimitsClampedBy: clamped,
	}, nil
}
