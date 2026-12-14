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

var errDockerCheckProfile = errors.New("Docker check profiles require a restricted launch through the workstation Hub")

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

// Only the fixed user and the bundled template's inert instructions filename
// can accompany the image and duration. No instructions file is opened.
func dockerCheckTemplate(c *api.ScionConfig, image, duration string) bool {
	return c != nil && (c.User == "" || c.User == "1000:1000") &&
		(c.AgentInstructions == "" || c.AgentInstructions == "agents.md") &&
		reflect.DeepEqual(*c, api.ScionConfig{Image: image, MaxDuration: duration, User: c.User, AgentInstructions: c.AgentInstructions})
}

func dockerCheckHarness(h config.HarnessConfigEntry, image string) bool {
	return h.Harness != "" && h.Harness != config.ShellHarnessConfigName &&
		(h.Image == "" || h.Image == image) && (h.User == "" || h.User == "1000:1000") &&
		reflect.DeepEqual(h, config.HarnessConfigEntry{Name: h.Name, Harness: h.Harness, Image: h.Image, User: h.User})
}

// startDockerCheck runs before normal provisioning. In particular, it never
// materializes a workspace, agent home, token, prompt, or harness hooks.
func (m *AgentManager) startDockerCheck(ctx context.Context, opts api.StartOptions) (*api.AgentInfo, error) {
	docker, ok := m.Runtime.(*runtime.DockerRuntime)
	check := opts.DockerCheck
	if !ok || !opts.BrokerMode || opts.HostedMode || !opts.FreshProvision || opts.Resume || opts.Detached == nil || !*opts.Detached ||
		check.AgentID == "" || check.BrokerID == "" || opts.RunID == "" || opts.HubProjectID == "" || opts.Profile == "" ||
		opts.HarnessConfigPath == "" || opts.HarnessConfigContentHash != check.HarnessConfigHash || !opts.InlineConfig.IsDockerCheckConfig() || opts.InlineConfig.Image != opts.Image ||
		opts.Workspace != "" || opts.SharedWorkspace || opts.Task != "" || opts.GitSSH != nil || opts.HostCredentialFiles ||
		len(opts.ResolvedSecrets)+len(opts.HomeFiles)+len(opts.Env) != 0 || opts.HubIssuedToken != "" {
		return nil, errors.New("incompatible Docker check launch")
	}

	// Keep template/harness admission, operator ceilings and image policy. Do
	// not execute the resolved harness's interactive provisioning pipeline.
	resolved, _, profile, settings, err := preflightResolveDetails(ctx, opts)
	if err != nil {
		return nil, err
	}
	hc := resolved.HarnessConfigDir
	pins, err := dockerCheckProfile(ctx, settings, profile)
	if err != nil || pins == nil || pins.ImageID != opts.Image || pins.HarnessConfigHash != check.HarnessConfigHash {
		return nil, errors.New("Docker check profile changed during resolution")
	}
	if profile != opts.Profile || hc == nil || hc.Path != opts.HarnessConfigPath || resolved.HarnessConfigName != opts.HarnessConfig ||
		!dockerCheckHarness(hc.Config, opts.Image) {
		return nil, errors.New("incompatible Docker check harness-config")
	}
	c := resolved.Config
	if !dockerCheckTemplate(c, opts.Image, opts.InlineConfig.MaxDuration) {
		return nil, errors.New("incompatible Docker check template")
	}
	clamped := applyDefaultLimits(ctx, c, settings)
	d, err := c.ParseMaxDuration()
	if err != nil || d < time.Second {
		return nil, errors.New("Docker check requires max_duration of at least one second")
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
		return nil, errors.New("Docker check must use the pinned image")
	}
	revision := config.ComputeHarnessConfigRevision(hc.Path)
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
