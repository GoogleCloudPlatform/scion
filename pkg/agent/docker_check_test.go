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
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/GoogleCloudPlatform/scion/pkg/api"
	"github.com/GoogleCloudPlatform/scion/pkg/config"
	"github.com/GoogleCloudPlatform/scion/pkg/runtime"
	"github.com/GoogleCloudPlatform/scion/pkg/transfer"
)

func TestDockerCheckConfigAndHarness(t *testing.T) {
	const image, duration = "fixture", "1.25s"
	c := api.ScionConfig{Image: image, MaxDuration: duration}
	h := config.HarnessConfigEntry{Harness: "pi"}
	if !c.IsDockerCheckConfig() || (*api.ScionConfig)(nil).IsDockerCheckConfig() || !dockerCheckHarness(h, image) {
		t.Fatal("unexpected inline config or harness decision")
	}
	if longest := (api.ScionConfig{Image: image, MaxDuration: "1h"}); !longest.IsDockerCheckConfig() {
		t.Fatal("one-hour check refused")
	}
	for _, mutate := range []func(*api.ScionConfig){
		func(c *api.ScionConfig) { c.MaxDuration = "1h0m1s" },
		func(c *api.ScionConfig) { c.MaxDuration = "2000000h" },
		func(c *api.ScionConfig) { c.User = "other" },
		func(c *api.ScionConfig) { c.SystemPrompt = "test" },
		func(c *api.ScionConfig) { c.AgentInstructions = "another.md" },
		func(c *api.ScionConfig) { c.Skills = []api.SkillReference{{}} },
		func(c *api.ScionConfig) { c.AgentPlugins = []api.AgentPluginReference{{}} },
		func(c *api.ScionConfig) { c.Telemetry = &api.TelemetryConfig{} },
		func(c *api.ScionConfig) { c.AuthSelectedType = "other" },
		func(c *api.ScionConfig) { c.Model = "other" },
	} {
		bad := c
		mutate(&bad)
		if bad.IsDockerCheckConfig() {
			t.Fatal("unexpected inline setting accepted")
		}
	}
	for _, mutate := range []func(*config.HarnessConfigEntry){
		func(h *config.HarnessConfigEntry) { h.User = "other" },
		func(h *config.HarnessConfigEntry) { h.Model = "other" },
		func(h *config.HarnessConfigEntry) { h.AuthSelectedType = "other" },
		func(h *config.HarnessConfigEntry) { h.Args = []string{"unexpected"} },
	} {
		bad := h
		mutate(&bad)
		if dockerCheckHarness(bad, image) {
			t.Fatal("unexpected harness setting accepted")
		}
	}
}

func TestDockerCheckPinnedHarness(t *testing.T) {
	const body = "harness: pi\n"
	pin := transfer.ComputeContentHashV2([]transfer.FileInfo{{Path: "config.yaml", Hash: transfer.HashBytes([]byte(body))}})
	dir := t.TempDir()
	file := filepath.Join(dir, "config.yaml")
	write := func(data string) {
		t.Helper()
		if err := os.WriteFile(file, []byte(data), 0600); err != nil {
			t.Fatal(err)
		}
	}
	reject := func(path string) {
		t.Helper()
		if _, _, err := config.LoadDockerCheckHarness(path, pin); err == nil {
			t.Fatal("accepted unpinned directory")
		}
	}
	for _, data := range []string{body, "harness: pi\r\n"} {
		write(data)
		hc, rev, err := config.LoadDockerCheckHarness(dir, pin)
		if err != nil || hc.Config.Harness != "pi" || rev == "" || rev != config.ComputeHarnessConfigRevision(dir) {
			t.Fatalf("wrong harness or revision: %v", err)
		}
	}
	write("harness: other\n")
	reject(dir)
	write(body)
	for _, extra := range []string{".git", "README.md", "sidecar.yaml"} {
		path := filepath.Join(dir, extra)
		if err := os.WriteFile(path, nil, 0600); err != nil {
			t.Fatal(err)
		}
		reject(dir)
		if err := os.Remove(path); err != nil {
			t.Fatal(err)
		}
	}
	other := t.TempDir()
	alias := filepath.Join(other, "config.yaml")
	if err := os.Link(file, alias); err != nil {
		t.Fatal(err)
	}
	reject(dir)
	reject(other)
	if err := os.Remove(alias); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(file, alias); err != nil {
		t.Fatal(err)
	}
	reject(other)
	if err := os.Symlink(alias, filepath.Join(dir, "extra")); err != nil {
		t.Fatal(err)
	}
	reject(dir)
}

func TestDockerCheckOperatorProfile(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	old := config.GetGlobalSettingsOverlay()
	t.Cleanup(func() { config.SetGlobalSettingsOverlay(old) })
	overlay := config.NewSettingsOverlay()
	config.SetGlobalSettingsOverlay(overlay)
	pin := config.DockerCheckProfile{ImageID: "operator", HarnessConfigHash: "pinned"}
	overlay.Update(nil, map[string]config.V1ProfileConfig{"checks": {Runtime: "docker", DockerCheck: &pin}}, nil)
	settings := &config.VersionedSettings{ActiveProfile: "checks"}
	if _, err := dockerCheckProfile(t.Context(), settings, ""); !errors.Is(err, errDockerCheckProfile) {
		t.Fatal("an effective profile cleared the operator's reservation")
	}
	settings.Profiles = map[string]config.V1ProfileConfig{"checks": {Runtime: "docker", DockerCheck: &pin}}
	if got, err := dockerCheckProfile(t.Context(), settings, "checks"); err != nil || got == nil || *got != pin {
		t.Fatal("database pins did not match")
	}
	overlay.Update(nil, map[string]config.V1ProfileConfig{"checks": {Runtime: "docker"}}, nil)
	if _, err := dockerCheckProfile(t.Context(), settings, "checks"); !errors.Is(err, errDockerCheckProfile) {
		t.Fatal("stale check profile accepted")
	}
}

func TestDockerCheckMalformedSettings(t *testing.T) {
	const unrelated = "schema_version: \"1\"\nserver: [\n"
	refusalGlobalHome(t, unrelated, nil)
	if pins, err := dockerCheckProfile(t.Context(), nil, "local"); err != nil || pins != nil {
		t.Fatal("unrelated syntax error changed ordinary profile handling")
	}
	settings := &config.VersionedSettings{Profiles: map[string]config.V1ProfileConfig{"checks": {DockerCheck: &config.DockerCheckProfile{}}}}
	if _, err := dockerCheckProfile(t.Context(), settings, "checks"); err == nil {
		t.Fatal("stale effective pins accepted")
	}
	path := filepath.Join(os.Getenv("HOME"), ".scion", "settings.yaml")
	if err := os.WriteFile(path, []byte(unrelated+"docker_check: [\n"), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := dockerCheckProfile(t.Context(), nil, "local"); err == nil {
		t.Fatal("unreadable check policy ignored")
	}
	if err := os.WriteFile(path, []byte(unrelated), 0600); err != nil {
		t.Fatal(err)
	}
	overlay := config.NewSettingsOverlay()
	overlay.Update(nil, settings.Profiles, nil)
	config.SetGlobalSettingsOverlay(overlay)
	if _, err := dockerCheckProfile(t.Context(), nil, "checks"); err == nil {
		t.Fatal("database operator policy ignored")
	}
}

func TestDockerCheckDurationLimits(t *testing.T) {
	defaults := &api.HubAgentDefaults{MaxTurns: 50, MaxModelCalls: 100,
		LimitCeilings: &api.LimitCeilings{MaxTurns: 5, MaxModelCalls: 10, MaxDuration: "1m"}}
	cfg := api.ScionConfig{MaxDuration: "2m"}
	got := clampDockerCheckDuration(&cfg, defaults)
	if len(got) != 1 || got[0] != "max_duration" || cfg.MaxDuration != "1m" || cfg.MaxTurns != nil || cfg.MaxModelCalls != nil {
		t.Fatalf("expected only a duration clamp, got %v", got)
	}
	if len(clampDockerCheckDuration(&cfg, defaults)) != 0 || len(clampDockerCheckDuration(&cfg, nil)) != 0 {
		t.Fatal("reported a clamp without a duration change")
	}
}

func TestDockerCheckLaunchPolicy(t *testing.T) {
	image := "sha256:" + strings.Repeat("a", 64)
	hash := transfer.ComputeContentHashV2([]transfer.FileInfo{{Path: "config.yaml", Hash: transfer.HashBytes([]byte("harness: pi\n"))}})
	refusalGlobalHome(t, `schema_version: "1"
active_profile: checks
runtimes:
  docker:
    type: docker
profiles:
  checks:
    runtime: docker
    default_harness_config: check
    docker_check:
      image_id: `+image+`
      harness_config_hash: `+hash+`
agent_policy:
  allowed_image_prefixes: [other.example]
`, nil)
	hc := t.TempDir()
	if err := os.WriteFile(filepath.Join(hc, "config.yaml"), []byte("harness: pi\n"), 0600); err != nil {
		t.Fatal(err)
	}
	project := t.TempDir()
	detached := true
	opts := api.StartOptions{
		Name: "test-check", DockerCheck: &api.DockerCheckStart{AgentID: "agent", BrokerID: "broker", HarnessConfigHash: hash},
		BrokerMode: true, FreshProvision: true, Detached: &detached, RunID: "run", HubProjectID: "project", ProjectPath: project,
		Profile: "checks", Image: image, HarnessConfig: "check", HarnessConfigPath: hc, HarnessConfigContentHash: hash,
		InlineConfig: &api.ScionConfig{Image: image, MaxDuration: "2m"},
	}
	mgr := NewManager(&runtime.DockerRuntime{Command: filepath.Join(project, "no-docker")})
	missing := opts
	missing.InlineConfig = nil
	if _, err := mgr.Start(t.Context(), missing); err == nil || !strings.Contains(err.Error(), "incompatible Docker check launch") {
		t.Fatalf("missing inline config: %v", err)
	}
	for _, limit := range []string{"999ms", "1m"} {
		ctx := api.ContextWithHubAgentDefaults(t.Context(), &api.HubAgentDefaults{LimitCeilings: &api.LimitCeilings{MaxDuration: limit}})
		_, err := mgr.Start(ctx, opts)
		var policy *AgentPolicyError
		if limit == "999ms" {
			if err == nil || !strings.Contains(err.Error(), "at least one second") {
				t.Fatalf("post-clamp duration: %v", err)
			}
		} else if !errors.As(err, &policy) || policy.Field != "image" {
			t.Fatalf("image policy: %v", err)
		}
	}
	if opts.InlineConfig.MaxDuration != "2m" {
		t.Fatal("limits mutated the dispatch")
	}
	if entries, err := os.ReadDir(project); err != nil || len(entries) != 0 {
		t.Fatal("refused launch modified the project")
	}
	// A broken project template must be irrelevant, including when the
	// project selects it as its default. The operator's policy still wins.
	opts.ProjectPath = filepath.Join(project, ".scion")
	if err := os.Mkdir(opts.ProjectPath, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(opts.ProjectPath, "settings.yaml"), []byte("schema_version: \"1\"\ndefault_template: missing\n"), 0600); err != nil {
		t.Fatal(err)
	}
	_, err := mgr.Start(t.Context(), opts)
	var policy *AgentPolicyError
	if !errors.As(err, &policy) || policy.Field != "image" {
		t.Fatalf("project template affected check: %v", err)
	}
	if err := os.WriteFile(filepath.Join(hc, "config.yaml"), []byte("harness: other\n"), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := mgr.Start(t.Context(), opts); err == nil || !strings.Contains(err.Error(), "incompatible Docker check harness-config") {
		t.Fatalf("changed harness: %v", err)
	}
}

func TestDockerCheckRefusesOrdinaryProvision(t *testing.T) {
	refusalGlobalHome(t, `schema_version: "1"
active_profile: checks
runtimes:
  docker:
    type: docker
profiles:
  checks:
    runtime: docker
    default_harness_config: check
    docker_check:
      image_id: sha256:`+strings.Repeat("a", 64)+`
      harness_config_hash: sha256:`+strings.Repeat("b", 64)+"\n", nil)
	for _, profile := range []string{"checks", ""} {
		project := filepath.Join(t.TempDir(), ".scion")
		if err := os.Mkdir(project, 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(project, "settings.yaml"), []byte("schema_version: \"1\"\nprofiles:\n  checks:\n    docker_check: null\n"), 0600); err != nil {
			t.Fatal(err)
		}
		mgr := NewManager(&runtime.DockerRuntime{Command: filepath.Join(project, "no-docker")})
		_, err := mgr.Start(t.Context(), api.StartOptions{Name: "ordinary", ProjectPath: project, Profile: profile})
		if !errors.Is(err, errDockerCheckProfile) {
			t.Fatalf("profile %q: expected restricted profile refusal, got %v", profile, err)
		}
		if _, err := os.Lstat(filepath.Join(project, "agents", "ordinary", "home")); !os.IsNotExist(err) {
			t.Fatalf("profile %q: unexpected agent home", profile)
		}
	}
}
