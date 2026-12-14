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
	"testing"

	"github.com/GoogleCloudPlatform/scion/pkg/api"
	"github.com/GoogleCloudPlatform/scion/pkg/config"
	"github.com/GoogleCloudPlatform/scion/pkg/experiments"
)

func TestResolveEffectiveSubstrateSourceTag(t *testing.T) {
	settings := &config.VersionedSettings{
		Runtimes: map[string]config.V1RuntimeConfig{
			"substrate": {
				Type: "substrate",
				Substrate: &config.V1SubstrateConfig{
					SourceTag: "runtime-default",
				},
			},
		},
		Profiles: map[string]config.V1ProfileConfig{
			"warm": {
				Runtime:            "substrate",
				SubstrateSourceTag: "profile-default",
			},
			"plain": {
				Runtime: "substrate",
			},
		},
	}

	cases := []struct {
		name        string
		profile     string
		cfg         *api.ScionConfig
		optTag      string
		runtimeName string
		want        string
		wantErr     bool
	}{
		{
			name:        "runtime_default",
			profile:     "plain",
			runtimeName: "substrate",
			want:        "runtime-default",
		},
		{
			name:        "profile_overrides_runtime",
			profile:     "warm",
			runtimeName: "substrate",
			want:        "profile-default",
		},
		{
			name:        "agent_config_overrides_profile",
			profile:     "warm",
			cfg:         &api.ScionConfig{Substrate: &api.SubstrateConfig{SourceTag: "shared-ns/agent-tag"}},
			runtimeName: "substrate",
			want:        "shared-ns/agent-tag",
		},
		{
			name:        "start_option_overrides_all",
			profile:     "warm",
			cfg:         &api.ScionConfig{Substrate: &api.SubstrateConfig{SourceTag: "agent-tag"}},
			optTag:      "cli-override",
			runtimeName: "substrate",
			want:        "cli-override",
		},
		{
			name:        "invalid_tag_rejected_on_substrate",
			profile:     "plain",
			optTag:      "../bad/tag",
			runtimeName: "substrate",
			wantErr:     true,
		},
		{
			name:        "non_substrate_runtime_skips_tag",
			profile:     "warm",
			cfg:         &api.ScionConfig{Substrate: &api.SubstrateConfig{SourceTag: "agent-tag"}},
			runtimeName: "docker",
			want:        "",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, err := resolveEffectiveSubstrateSourceTag(settings, tc.profile, tc.cfg, tc.optTag, tc.runtimeName)
			if tc.wantErr {
				if err == nil {
					t.Fatalf("expected error, got nil (tag=%q)", got)
				}
				return
			}
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if got != tc.want {
				t.Fatalf("got %q, want %q", got, tc.want)
			}
		})
	}
}

func TestCheckSubstrateSourceTagExperiment(t *testing.T) {
	soloCtx := context.Background()
	brokerOffCtx := api.ContextWithBrokerMode(context.Background())
	brokerOtherCtx := api.ContextWithHubAgentDefaults(
		api.ContextWithBrokerMode(context.Background()),
		&api.HubAgentDefaults{Experiments: []string{experiments.AgentPlugins}},
	)
	brokerOnCtx := api.ContextWithHubAgentDefaults(
		api.ContextWithBrokerMode(context.Background()),
		&api.HubAgentDefaults{Experiments: []string{experiments.SubstrateSnapshots}},
	)

	if err := checkSubstrateSourceTagExperiment(soloCtx, "warm-main"); err == nil {
		t.Fatal("missing hub defaults must reject source_tag even without ContextWithBrokerMode")
	}
	if err := checkSubstrateSourceTagExperiment(brokerOffCtx, ""); err != nil {
		t.Fatalf("empty source_tag should always pass: %v", err)
	}
	if err := checkSubstrateSourceTagExperiment(brokerOffCtx, "warm-main"); err == nil {
		t.Fatal("broker mode without hub defaults must reject source_tag")
	}
	if err := checkSubstrateSourceTagExperiment(brokerOtherCtx, "warm-main"); err == nil {
		t.Fatal("broker mode without hub.substrate_snapshots must reject source_tag")
	}
	if err := checkSubstrateSourceTagExperiment(brokerOnCtx, "warm-main"); err != nil {
		t.Fatalf("broker mode with hub.substrate_snapshots should allow source_tag: %v", err)
	}
}
