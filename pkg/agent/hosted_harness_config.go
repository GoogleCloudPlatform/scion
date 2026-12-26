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
	"fmt"

	"github.com/GoogleCloudPlatform/scion/pkg/api"
	"github.com/GoogleCloudPlatform/scion/pkg/config"
	"github.com/GoogleCloudPlatform/scion/pkg/hostedguard"
)

// CheckHostedHarnessConfig refuses, on a hosted Runtime Broker, volumes,
// env and reserved env_template names (hostedguard) in a harness config
// written by project members: one bundled in a template, or one in the
// project's own harness-configs directory. The global harness-configs
// directory and settings harness_configs are operator content, and a
// hub-hydrated copy was checked by the Hub when it was stored; neither is
// checked. runtimeKind is the runtime that will run the agent, or "" when
// not known. It returns nil or a *hostedguard.RefusalError.
func CheckHostedHarnessConfig(hosted bool, hcDir *config.HarnessConfigDir, runtimeKind string) error {
	if !hosted || hcDir == nil || (len(hcDir.Config.Volumes) == 0 && len(hcDir.Config.Env) == 0 && len(hcDir.Config.EnvTemplate) == 0) {
		return nil
	}
	if hcDir.Source != config.HarnessConfigSourceTemplateBundled && !hcDir.FromProjectTier() {
		return nil
	}
	origin := hostedguard.Origin{Kind: hostedguard.OriginHarnessConfig, Name: hcDir.Name}
	if err := hostedguard.CheckMemberConfig(&api.ScionConfig{Volumes: hcDir.Config.Volumes, Env: hcDir.Config.Env}, origin, runtimeKind); err != nil {
		return err
	}
	return hostedguard.CheckMemberEnvTemplate(hcDir.Config.EnvTemplate, origin)
}

// resolveHostedSettingsVolumes returns settings volumes from operator-controlled
// tiers only (global settings, Hub overlay, and flat instance defaults),
// ignoring project-tier .scion/settings.yaml.
func resolveHostedSettingsVolumes(ctx context.Context, profileName, harnessConfigName string) ([]api.VolumeMount, error) {
	opSettings, _, err := config.LoadGlobalSettingsWithOverlayFor(ctx)
	if err != nil {
		return nil, fmt.Errorf("loading operator settings for hosted volumes: %w", err)
	}
	if opSettings == nil {
		return nil, nil
	}
	opHC, err := opSettings.ResolveHarnessConfig(profileName, harnessConfigName)
	if err != nil { // if error, operator tier defines no usable harness config
		return nil, nil
	}
	return opHC.Volumes, nil
}
