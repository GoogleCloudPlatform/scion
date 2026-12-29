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

package hub

import (
	"testing"

	"github.com/GoogleCloudPlatform/scion/pkg/experiments"
)

// testExperiment returns a minimally valid experiment for registry
// construction in tests.
func testExperiment(name string, def bool, layers ...experiments.Layer) experiments.Experiment {
	return experiments.Experiment{
		Name:        name,
		Title:       "Test experiment",
		Description: "Used only in pkg/hub tests.",
		Default:     def,
		Layers:      layers,
		Stage:       experiments.StageBeta,
		Issue:       "ptone/scion#2217",
		Owner:       "test",
		ReviewBy:    "2026-12-31",
	}
}

// routeRegistrationExperiments returns the production definitions of the
// experiments whose routes are gated by requireExperiment when New()
// registers them. requireExperiment panics on a name the server's registry
// does not hold, so every registry a test passes to New() must contain
// these; append them to a test registry's list.
func routeRegistrationExperiments(t *testing.T) []experiments.Experiment {
	t.Helper()
	var out []experiments.Experiment
	for _, name := range []string{experiments.FederationProjectVisitors, experiments.SecretRotation, experiments.WelcomeProject, experiments.GitHubTriggers, experiments.JiraIntegration, experiments.SCIMProvisioning, experiments.EffectivePermissions, experiments.AccessConstraints, experiments.ProjectTemplateBundles, experiments.ProjectApplications, experiments.SCMMultiProvider, experiments.WorkspaceMigration, experiments.VoiceMode, experiments.HubCLIReleases, experiments.UserPresence, experiments.MessagePolicies, experiments.ArtifactBuildPacks} {
		exp, ok := experiments.Default().Lookup(name)
		if !ok {
			t.Fatalf("experiment %q is not in the production registry", name)
		}
		out = append(out, exp)
	}
	return out
}

// testRegistry returns a registry with hub.test_gate (server+web, default
// on), web.only_thing (web-only, default on), and hub.server_only
// (server-only, default on, so a test asserting web-layer filtering has a
// name that must NOT appear in a web-facing result), per ptone/scion#2217,
// plus routeRegistrationExperiments (the production definitions, default
// off; federation.project_visitors, hub.welcome_project,
// hub.github_triggers, and hub.effective_permissions have both layers,
// server.secret_rotation the server layer only) so a server built by New()
// with this registry can register its routes.
func testRegistry(t *testing.T) *experiments.Registry {
	t.Helper()
	reg, err := experiments.NewRegistry(append([]experiments.Experiment{
		testExperiment("hub.test_gate", true, experiments.LayerServer, experiments.LayerWeb),
		testExperiment("web.only_thing", true, experiments.LayerWeb),
		testExperiment("hub.server_only", true, experiments.LayerServer),
	}, routeRegistrationExperiments(t)...), nil)
	if err != nil {
		t.Fatalf("NewRegistry: %v", err)
	}
	return reg
}

// fixtureWebDefaultOn is a web-only, default-on experiment that exists only
// in tests. The generic experiments API tests use it instead of a production
// experiment, so retiring a production experiment never touches them.
const fixtureWebDefaultOn = "web.fixture_default_on"

// productionRegistryWithFixture returns the production registry (every
// active and retired name) plus fixtureWebDefaultOn.
func productionRegistryWithFixture(t *testing.T) *experiments.Registry {
	t.Helper()
	prod := experiments.Default()
	active := append(prod.All(), testExperiment(fixtureWebDefaultOn, true, experiments.LayerWeb))
	reg, err := experiments.NewRegistry(active, prod.Retired())
	if err != nil {
		t.Fatalf("NewRegistry: %v", err)
	}
	return reg
}

// setServerExperimentDefault flips one experiment's compiled default on srv's
// registry via setExperimentRegistry without touching OperationalSettings.
func setServerExperimentDefault(t *testing.T, srv *Server, name string, on bool) {
	t.Helper()
	cur := srv.experimentRegistry()
	var active []experiments.Experiment
	for _, e := range cur.All() {
		if e.Name == name {
			e.Default = on
		}
		active = append(active, e)
	}
	reg, err := experiments.NewRegistry(active, cur.Retired())
	if err != nil {
		t.Fatalf("NewRegistry: %v", err)
	}
	srv.setExperimentRegistry(reg)
}
