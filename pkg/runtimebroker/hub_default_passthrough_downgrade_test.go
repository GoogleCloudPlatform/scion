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
	"context"
	"encoding/json"
	"maps"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/GoogleCloudPlatform/scion/pkg/api"
	"github.com/GoogleCloudPlatform/scion/pkg/config"
	"github.com/GoogleCloudPlatform/scion/pkg/runtime"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/GoogleCloudPlatform/scion/pkg/testutil"
)

// newTestServerForRuntimeRemap builds a server whose broker-default runtime
// reports "docker" (matching hubDefaultPassthroughRuntimeTypes) but whose
// ForceRuntime is deliberately left unset, so resolveManagerForOpts always
// consults project settings instead of short-circuiting to the default
// manager — the same trick TestResolveManagerForOpts_ProfileWithDifferentRuntime
// uses. Tests write their own settings.yaml under a per-test project dir and
// pass its path as opts.ProjectPath / the request's "projectPath", so one
// broker fixture can serve both the "matches broker default" and "remapped"
// cases.
func newTestServerForRuntimeRemap(t *testing.T) (*Server, *mockManager) {
	t.Helper()
	// Isolate both halves of resolveManagerForOpts's settings read: HOME
	// (so "global settings" never sees a real ~/.scion) and every ambient
	// SCION_* variable (so koanf's env provider never merges a colliding
	// process var into VersionedSettings — e.g. SCION_AUTO_EXPOSE_PORTS
	// maps to the struct-typed "auto_expose_ports" key and makes
	// LoadEffectiveSettings fail to decode, which resolveManagerForOpts
	// silently treats as "no settings" and falls back to the broker's own
	// default runtime instead of this test's remap). See clearSCIONEnv.
	clearSCIONEnv(t)
	t.Setenv("HOME", t.TempDir())
	// Point KUBECONFIG at a path that does not exist, so a test that
	// forgets to pin srv.resolveAuxiliaryRuntime can never reach a real
	// cluster from the ambient kubeconfig (ptone/scion#2680).
	t.Setenv("KUBECONFIG", filepath.Join(t.TempDir(), "absent"))

	cfg := DefaultServerConfig()
	cfg.BrokerID = "test-broker-id"
	cfg.BrokerName = "test-host"
	// Deliberately NOT set to "mock"/"docker": an empty ForceRuntime means
	// resolveManagerForOpts never takes its early-return branch and always
	// resolves against project-effective settings, exactly like a real
	// broker with no forced runtime override.

	mgr := &mockManager{}
	rt := &runtime.MockRuntime{NameFunc: func() string { return "docker" }}
	return New(cfg, mgr, rt, config.RuntimeBuildRecord{}), mgr
}

// writeRemapSettings writes a minimal settings.yaml under dir/.scion whose
// "local" profile (and active_profile) resolves to runtimeType, so a test
// can set the resolved runtime type for this dispatch independently of
// whatever type the hub's own default-passthrough gate assumed.
func writeRemapSettings(t *testing.T, runtimeType string) string {
	t.Helper()
	dir := t.TempDir()
	dotScion := filepath.Join(dir, ".scion")
	if err := os.MkdirAll(dotScion, 0755); err != nil {
		t.Fatal(err)
	}
	settingsYAML := "schema_version: \"1\"\n" +
		"active_profile: local\n" +
		"profiles:\n" +
		"    local:\n" +
		"        runtime: " + runtimeType + "\n" +
		"runtimes:\n" +
		"    " + runtimeType + ":\n" +
		"        type: " + runtimeType + "\n"
	if err := os.WriteFile(filepath.Join(dotScion, "settings.yaml"), []byte(settingsYAML), 0644); err != nil {
		t.Fatal(err)
	}
	return dotScion
}

// TestBuildStartContext_HubDefaultPassthroughDowngradedOnRuntimeRemap covers
// the create path: a passthrough grant flagged as RequireLocalRuntime, where
// this dispatch's project-effective settings resolve the profile to a
// runtime that is neither a local-container runtime nor Kubernetes, must
// downgrade to block. srv.resolveAuxiliaryRuntime is overridden (the same pattern
// newTestServerForSavedProfileRemap uses) to a fictitious runtime name
// ("other") rather than "kubernetes": Kubernetes is excluded from this
// downgrade, since its runtime default is passthrough (see
// TestBuildStartContext_HubDefaultPassthroughKeptOnKubernetesRemap below), so
// a real remap to Kubernetes would no longer exercise the downgrade path this
// test is pinning.
func TestBuildStartContext_HubDefaultPassthroughDowngradedOnRuntimeRemap(t *testing.T) {
	srv, _ := newTestServerForRuntimeRemap(t)
	projectPath := writeRemapSettings(t, "other")
	srv.resolveAuxiliaryRuntime = withoutRecord(func(projectPath, agentName, profileFlag string) runtime.Runtime {
		return &runtime.MockRuntime{NameFunc: func() string { return "other" }}
	})

	r := httptest.NewRequest("POST", "/api/v1/agents", nil)
	sc, err := srv.buildStartContext(context.Background(), startContextInputs{
		Name:        "agent-remap-downgrade",
		ProjectPath: projectPath,
		Config: &CreateAgentConfig{
			GCPIdentity: &GCPIdentityConfig{
				MetadataMode:        "passthrough",
				RequireLocalRuntime: true,
			},
		},
		HTTPRequest: r,
		Operation:   opCreate,
	})
	if err != nil {
		t.Fatal(err)
	}

	if sc.Opts.Env["SCION_METADATA_MODE"] != "block" {
		t.Errorf("expected SCION_METADATA_MODE='block' after the runtime remap, got %q", sc.Opts.Env["SCION_METADATA_MODE"])
	}
	if sc.Opts.Env["GCE_METADATA_HOST"] != "localhost:18380" {
		t.Errorf("expected GCE_METADATA_HOST='localhost:18380' once downgraded, got %q", sc.Opts.Env["GCE_METADATA_HOST"])
	}
	if sc.Opts.Env["GCE_METADATA_ROOT"] != "localhost:18380" {
		t.Errorf("expected GCE_METADATA_ROOT='localhost:18380' once downgraded, got %q", sc.Opts.Env["GCE_METADATA_ROOT"])
	}
}

// TestBuildStartContext_HubDefaultPassthroughKeptOnKubernetesRemap: a
// hub-default passthrough grant (RequireLocalRuntime) dispatched to a
// profile that resolves to Kubernetes must NOT downgrade to block. Block is
// not offered on Kubernetes (ptone/scion#2328) — Kubernetes could not accept
// this downgrade's explicit "block" even if it produced one — and the
// broker's own runtime-aware default for Kubernetes is already "passthrough"
// anyway, so keeping the grant's passthrough unchanged produces the
// identical outcome a downgrade-to-unset would. This is reconciled with
// upstream's RequireLocalRuntime downgrade mechanism (main #2186).
// srv.resolveAuxiliaryRuntime is overridden so settings resolving to "kubernetes"
// returns a mock runtime rather than attempting a real cluster client (see
// TestExtractRequiredEnvKeys_KubernetesImplicitPassthroughSkipsADC for the
// same need in a different test file).
func TestBuildStartContext_HubDefaultPassthroughKeptOnKubernetesRemap(t *testing.T) {
	srv, _ := newTestServerForRuntimeRemap(t)
	projectPath := writeRemapSettings(t, "kubernetes")
	srv.resolveAuxiliaryRuntime = withoutRecord(func(projectPath, agentName, profileFlag string) runtime.Runtime {
		return &runtime.MockRuntime{NameFunc: func() string { return "kubernetes" }}
	})

	r := httptest.NewRequest("POST", "/api/v1/agents", nil)
	sc, err := srv.buildStartContext(context.Background(), startContextInputs{
		Name:        "agent-remap-kubernetes-kept",
		ProjectPath: projectPath,
		Config: &CreateAgentConfig{
			GCPIdentity: &GCPIdentityConfig{
				MetadataMode:        "passthrough",
				RequireLocalRuntime: true,
			},
		},
		HTTPRequest: r,
		Operation:   opCreate,
	})
	if err != nil {
		t.Fatal(err)
	}

	if sc.Opts.Env["SCION_METADATA_MODE"] != "passthrough" {
		t.Errorf("expected SCION_METADATA_MODE='passthrough' to survive a remap to Kubernetes unchanged, got %q", sc.Opts.Env["SCION_METADATA_MODE"])
	}
	if sc.Opts.Env["GCE_METADATA_HOST"] != "" {
		t.Errorf("expected no GCE_METADATA_HOST redirect for a kept Kubernetes passthrough, got %q", sc.Opts.Env["GCE_METADATA_HOST"])
	}
}

// TestBuildStartContext_HubDefaultPassthroughKeptWhenRuntimeMatches is the
// control case: the same flagged grant, but this dispatch's project-effective
// settings resolve the profile to the same local container runtime the hub
// believed it would — passthrough must survive unchanged.
//
// The profile matches the broker default, so resolveManagerForOpts normally
// returns at its settings-level pre-check without resolving. The resolver is
// still pinned to a mock "docker" runtime so the test cannot reach a real
// runtime if that shortcut changes.
func TestBuildStartContext_HubDefaultPassthroughKeptWhenRuntimeMatches(t *testing.T) {
	srv, _ := newTestServerForRuntimeRemap(t)
	projectPath := writeRemapSettings(t, "docker")
	srv.resolveAuxiliaryRuntime = withoutRecord(func(projectPath, agentName, profileFlag string) runtime.Runtime {
		return &runtime.MockRuntime{NameFunc: func() string { return "docker" }}
	})

	r := httptest.NewRequest("POST", "/api/v1/agents", nil)
	sc, err := srv.buildStartContext(context.Background(), startContextInputs{
		Name:        "agent-remap-kept",
		ProjectPath: projectPath,
		Config: &CreateAgentConfig{
			GCPIdentity: &GCPIdentityConfig{
				MetadataMode:        "passthrough",
				RequireLocalRuntime: true,
			},
		},
		HTTPRequest: r,
		Operation:   opCreate,
	})
	if err != nil {
		t.Fatal(err)
	}

	if sc.Opts.Env["SCION_METADATA_MODE"] != "passthrough" {
		t.Errorf("expected SCION_METADATA_MODE='passthrough' when the runtime matches, got %q", sc.Opts.Env["SCION_METADATA_MODE"])
	}
	if sc.Opts.Env["GCE_METADATA_HOST"] != "" {
		t.Errorf("expected no GCE_METADATA_HOST redirect for a kept passthrough, got %q", sc.Opts.Env["GCE_METADATA_HOST"])
	}
}

// TestBuildStartContext_UnflaggedPassthroughUnaffectedByRuntimeRemap covers
// the scope boundary explicitly: a passthrough grant that is NOT flagged
// (explicit request or project-level default, never the hub-default rung)
// must survive a runtime remap completely unaffected — the broker-side
// re-check is scoped to the hub-default rung only, by construction.
//
// The remap targets a fictitious "other" runtime, as in
// TestBuildStartContext_HubDefaultPassthroughDowngradedOnRuntimeRemap: the
// target must be one where a FLAGGED grant would downgrade, or this test
// cannot tell the flag gate apart from no gate at all. Kubernetes keeps
// passthrough for every grant, flagged or not, so it would make this test
// vacuous. srv.resolveAuxiliaryRuntime is pinned so the remap never builds
// a real runtime client from the ambient environment (ptone/scion#2680).
func TestBuildStartContext_UnflaggedPassthroughUnaffectedByRuntimeRemap(t *testing.T) {
	srv, _ := newTestServerForRuntimeRemap(t)
	projectPath := writeRemapSettings(t, "other")
	srv.resolveAuxiliaryRuntime = withoutRecord(func(projectPath, agentName, profileFlag string) runtime.Runtime {
		return &runtime.MockRuntime{NameFunc: func() string { return "other" }}
	})

	r := httptest.NewRequest("POST", "/api/v1/agents", nil)
	sc, err := srv.buildStartContext(context.Background(), startContextInputs{
		Name:        "agent-unflagged-passthrough",
		ProjectPath: projectPath,
		Config: &CreateAgentConfig{
			GCPIdentity: &GCPIdentityConfig{
				MetadataMode: "passthrough",
				// RequireLocalRuntime deliberately left false/unset.
			},
		},
		HTTPRequest: r,
		Operation:   opCreate,
	})
	if err != nil {
		t.Fatal(err)
	}

	if sc.Opts.Env["SCION_METADATA_MODE"] != "passthrough" {
		t.Errorf("expected an unflagged passthrough to survive a runtime remap unchanged, got %q", sc.Opts.Env["SCION_METADATA_MODE"])
	}
	if sc.Opts.Env["GCE_METADATA_HOST"] != "" {
		t.Errorf("expected no GCE_METADATA_HOST redirect for an unflagged passthrough, got %q", sc.Opts.Env["GCE_METADATA_HOST"])
	}
}

// TestBuildStartContext_HubDefaultPassthroughDowngradedOnUnresolvableRuntime
// covers the resolved.Name() == "error" branch of resolveManagerForOpts:
// the profile names Kubernetes, but the runtime cannot be built (e.g. the
// cluster is unreachable), so the resolver returns an ErrorRuntime. A
// flagged passthrough must downgrade to block, and the failed runtime must
// not be registered as an auxiliary runtime. srv.resolveAuxiliaryRuntime is
// pinned to a mock named "error" so the test never depends on whether a
// real cluster is reachable (ptone/scion#2680).
func TestBuildStartContext_HubDefaultPassthroughDowngradedOnUnresolvableRuntime(t *testing.T) {
	srv, _ := newTestServerForRuntimeRemap(t)
	projectPath := writeRemapSettings(t, "kubernetes")
	srv.resolveAuxiliaryRuntime = withoutRecord(func(projectPath, agentName, profileFlag string) runtime.Runtime {
		return &runtime.MockRuntime{NameFunc: func() string { return "error" }}
	})

	r := httptest.NewRequest("POST", "/api/v1/agents", nil)
	sc, err := srv.buildStartContext(context.Background(), startContextInputs{
		Name:        "agent-remap-unresolvable",
		ProjectPath: projectPath,
		Config: &CreateAgentConfig{
			GCPIdentity: &GCPIdentityConfig{
				MetadataMode:        "passthrough",
				RequireLocalRuntime: true,
			},
		},
		HTTPRequest: r,
		Operation:   opCreate,
	})
	if err != nil {
		t.Fatal(err)
	}

	if sc.Opts.Env["SCION_METADATA_MODE"] != "block" {
		t.Errorf("expected SCION_METADATA_MODE='block' when the runtime cannot be resolved, got %q", sc.Opts.Env["SCION_METADATA_MODE"])
	}
	if sc.Opts.Env["GCE_METADATA_HOST"] != "localhost:18380" {
		t.Errorf("expected GCE_METADATA_HOST='localhost:18380' once downgraded, got %q", sc.Opts.Env["GCE_METADATA_HOST"])
	}
	if sc.Manager == srv.manager {
		t.Error("expected a dedicated manager for the unresolvable runtime, got the broker's default manager")
	}
	srv.auxiliaryRuntimesMu.Lock()
	n := len(srv.auxiliaryRuntimes)
	srv.auxiliaryRuntimesMu.Unlock()
	if n != 0 {
		t.Errorf("expected the unresolvable runtime not to be registered as an auxiliary runtime, got %d entries", n)
	}
}

// TestBuildStartContext_HubDefaultPassthroughDowngradedFromEnvFlag covers the
// start/restart shape directly: no Config struct at all (Config is nil on
// these paths), the flag and mode arrive as resolvedEnv values instead — the
// same struct-or-env precedence SCION_METADATA_MODE itself already has.
// Operation is opHTTPStart, as startAgent passes, so buildStartContext also
// runs its saved-profile lookup (none is saved here, so the project's
// active profile applies). The Kubernetes branch is covered by
// TestBuildStartContext_HubDefaultPassthroughKeptOnKubernetesFromEnvFlag.
func TestBuildStartContext_HubDefaultPassthroughDowngradedFromEnvFlag(t *testing.T) {
	srv, _ := newTestServerForRuntimeRemap(t)
	// Remap to a fictitious non-local, non-Kubernetes runtime with a mock
	// resolver, as TestBuildStartContext_HubDefaultPassthroughDowngradedOnRuntimeRemap
	// does. "kubernetes" no longer exercises the downgrade (block is not
	// offered on Kubernetes, ptone/scion#2328), and without the override the
	// resolver builds a real cluster client: where one is reachable the
	// dispatch resolves to Kubernetes and keeps passthrough.
	projectPath := writeRemapSettings(t, "other")
	srv.resolveAuxiliaryRuntime = withoutRecord(func(projectPath, agentName, profileFlag string) runtime.Runtime {
		return &runtime.MockRuntime{NameFunc: func() string { return "other" }}
	})

	r := httptest.NewRequest("POST", "/api/v1/agents", nil)
	sc, err := srv.buildStartContext(context.Background(), startContextInputs{
		Name:        "agent-env-flag-downgrade",
		ProjectPath: projectPath,
		ResolvedEnv: map[string]string{
			"SCION_METADATA_MODE":                  "passthrough",
			"SCION_METADATA_MODE_SOURCE":           "hub",
			"SCION_METADATA_REQUIRE_LOCAL_RUNTIME": "true",
		},
		HTTPRequest: r,
		Operation:   opHTTPStart,
	})
	if err != nil {
		t.Fatal(err)
	}

	if sc.Opts.Env["SCION_METADATA_MODE"] != "block" {
		t.Errorf("expected the env-carried flag to downgrade to block after the remap, got %q", sc.Opts.Env["SCION_METADATA_MODE"])
	}
}

// TestBuildStartContext_HubDefaultPassthroughKeptOnKubernetesFromEnvFlag is
// the env-carried counterpart of
// TestBuildStartContext_HubDefaultPassthroughKeptOnKubernetesRemap: on the
// start/restart shape (nil Config, flag and mode in resolvedEnv), a remap to
// a verified Kubernetes runtime must keep passthrough rather than downgrade
// to block. srv.resolveAuxiliaryRuntime returns a mock "kubernetes" runtime
// so the outcome never depends on ambient cluster reachability.
//
// Like every env-carried fixture in this file, resolvedEnv includes
// SCION_METADATA_MODE_SOURCE=hub, as the hub sends on real start/restart
// dispatches. Without it, effectiveGCPMetadataMode treats the elevated mode
// as unattributed and lowers it to block before the downgrade logic runs:
// here that is rejected on Kubernetes, and the "downgraded" tests would pass
// without exercising downgradeUnverifiedHubDefaultPassthrough at all.
func TestBuildStartContext_HubDefaultPassthroughKeptOnKubernetesFromEnvFlag(t *testing.T) {
	srv, _ := newTestServerForRuntimeRemap(t)
	projectPath := writeRemapSettings(t, "kubernetes")
	srv.resolveAuxiliaryRuntime = withoutRecord(func(projectPath, agentName, profileFlag string) runtime.Runtime {
		return &runtime.MockRuntime{NameFunc: func() string { return "kubernetes" }}
	})

	r := httptest.NewRequest("POST", "/api/v1/agents", nil)
	sc, err := srv.buildStartContext(context.Background(), startContextInputs{
		Name:        "agent-env-flag-kubernetes-kept",
		ProjectPath: projectPath,
		ResolvedEnv: map[string]string{
			"SCION_METADATA_MODE":                  "passthrough",
			"SCION_METADATA_MODE_SOURCE":           "hub",
			"SCION_METADATA_REQUIRE_LOCAL_RUNTIME": "true",
		},
		HTTPRequest: r,
		Operation:   opHTTPStart,
	})
	if err != nil {
		t.Fatal(err)
	}

	if sc.Opts.Env["SCION_METADATA_MODE"] != "passthrough" {
		t.Errorf("expected the env-carried flag to keep passthrough on a Kubernetes remap, got %q", sc.Opts.Env["SCION_METADATA_MODE"])
	}
	if sc.Opts.Env["GCE_METADATA_HOST"] != "" {
		t.Errorf("expected no GCE_METADATA_HOST redirect for a kept Kubernetes passthrough, got %q", sc.Opts.Env["GCE_METADATA_HOST"])
	}
}

// newTestServerForSavedProfileRemap builds a full HTTP-routable server
// (mockManager as the broker's default, so a dispatch that never remaps
// runtime is captured without exercising a real container runtime) whose
// broker-default runtime is "docker", matching its project's active profile
// — following newTestServer's own recipe (cwd-relative .scion) for the
// template/harness-config scaffolding startAgent/restartAgent need. A
// second profile, "local", is mapped to remapRuntimeName and set as
// agentName's provisioned profile (image provenance). Callers pass "kubernetes"
// to exercise the carve-out that keeps passthrough rather than downgrading
// it (the Kubernetes runtime default is passthrough) or a
// non-local/non-Kubernetes name like "other" to exercise the ordinary
// downgrade-to-block path.
//
// No ForceRuntime is set, so both resolveManagerForOpts calls in
// startAgent/restartAgent consult settings for real: the first (before the
// saved-profile lookup, inside buildStartContext) sees the empty profile
// and falls back to the active one, matching the broker's own default; the
// second (after it, in the handler itself) sees the agent's saved profile
// and does not. Production always constructs a fresh agent.Manager around a
// freshly resolved runtime for that second resolution; this fixture
// overrides srv.resolveAuxiliaryRuntime so that resolution returns this test's own
// mock runtime (remapRuntime, returned to the caller) instead of attempting
// a real cluster client, without changing what resolveManagerForOpts does
// for any real dispatch or how its result is wired up afterward. The
// second resolution's Start() call therefore runs for real against
// remapRuntime; tests assert on the env its RunFunc observes, not on the
// outer mockManager (which only ever sees a dispatch that keeps the
// broker's default runtime).
func newTestServerForSavedProfileRemap(t *testing.T, agentName, remapRuntimeName string) (*Server, *mockManager, *runtime.MockRuntime) {
	t.Helper()
	// See the comment in newTestServerForRuntimeRemap: isolate HOME and every
	// ambient SCION_* variable before either of this fixture's two
	// resolveManagerForOpts calls reads settings.
	clearSCIONEnv(t)
	t.Setenv("HOME", t.TempDir())
	// Point KUBECONFIG at a path that does not exist, so a test that
	// forgets to pin srv.resolveAuxiliaryRuntime can never reach a real
	// cluster from the ambient kubeconfig (ptone/scion#2680).
	t.Setenv("KUBECONFIG", filepath.Join(t.TempDir(), "absent"))

	origWd, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	tmpDir := t.TempDir()
	if err := os.Chdir(tmpDir); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chdir(origWd) })

	dotScion := filepath.Join(tmpDir, ".scion")
	if err := os.MkdirAll(dotScion, 0755); err != nil {
		t.Fatal(err)
	}
	settingsYAML := "schema_version: \"1\"\n" +
		"active_profile: other\n" +
		"profiles:\n" +
		"    other:\n" +
		"        runtime: docker\n" +
		"    local:\n" +
		"        runtime: " + remapRuntimeName + "\n" +
		"runtimes:\n" +
		"    docker:\n" +
		"        type: docker\n" +
		"    " + remapRuntimeName + ":\n" +
		"        type: " + remapRuntimeName + "\n"
	if err := os.WriteFile(filepath.Join(dotScion, "settings.yaml"), []byte(settingsYAML), 0644); err != nil {
		t.Fatal(err)
	}
	for _, tpl := range []string{"default", "claude"} {
		tplDir := filepath.Join(dotScion, "templates", tpl)
		if err := os.MkdirAll(tplDir, 0755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(tplDir, "scion-agent.yaml"), []byte("harness_config: "+tpl+"\n"), 0644); err != nil {
			t.Fatal(err)
		}
	}
	for _, hc := range []string{"default", "claude"} {
		hcDir := filepath.Join(dotScion, "harness-configs", hc)
		if err := os.MkdirAll(hcDir, 0755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(hcDir, "config.yaml"), []byte("harness: "+hc+"\nimage: test-image:"+hc+"\n"), 0644); err != nil {
			t.Fatal(err)
		}
	}

	// agentName's own (provisioned) profile is "local" — different from
	// the project's active profile ("other").
	writeMinimalAgentConfig(t, dotScion, agentName, "default")
	agentHome := config.GetAgentHomePath(dotScion, agentName)
	if err := os.MkdirAll(agentHome, 0755); err != nil {
		t.Fatal(err)
	}
	infoData, err := json.Marshal(api.AgentInfo{Profile: "local", HarnessConfig: "default"})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(agentHome, "agent-info.json"), infoData, 0644); err != nil {
		t.Fatal(err)
	}
	writeProvisionedProfile(t, dotScion, agentName, "local")

	cfg := testServerConfig()
	cfg.BrokerID = "test-broker-id"
	cfg.BrokerName = "test-host"
	// No ForceRuntime: see the doc comment above.

	mgr := &mockManager{
		agents: []api.AgentInfo{
			{ID: agentName, Name: agentName, ProjectPath: dotScion, Phase: "running"},
		},
	}
	rt := &runtime.MockRuntime{NameFunc: func() string { return "docker" }}
	srv := New(cfg, mgr, rt, config.RuntimeBuildRecord{})
	remapRuntime := &runtime.MockRuntime{NameFunc: func() string { return remapRuntimeName }}
	srv.resolveAuxiliaryRuntime = withoutRecord(func(projectPath, agentName, profileFlag string) runtime.Runtime {
		return remapRuntime
	})
	return srv, mgr, remapRuntime
}

// TestStartAgent_HubDefaultPassthroughDowngradedWhenSavedProfileDiffers
// covers the start path end to end when the agent's saved profile resolves
// to a runtime that is neither a local-container runtime nor Kubernetes
// ("other" — see
// TestStartAgent_HubDefaultPassthroughKeptWhenSavedProfileResolvesToKubernetes
// below for the Kubernetes carve-out): the env the runtime actually starts
// with must carry block. The project's active profile resolves to docker,
// matching the broker's own default.
//
// Both downgrade call sites see the saved profile here. buildStartContext
// reads it itself on non-create operations and downgrades, and startAgent's
// later re-check (recheckHubDefaultPassthrough, handlers.go) resolves the
// same profile. So this test fails only if both call sites are removed; it
// does not pin either one alone. The re-check is pinned on its own by
// TestRecheckHubDefaultPassthrough below.
func TestStartAgent_HubDefaultPassthroughDowngradedWhenSavedProfileDiffers(t *testing.T) {
	srv, _, remapRuntime := newTestServerForSavedProfileRemap(t, "test-agent-1", "other")
	var capturedEnv []string
	remapRuntime.RunFunc = func(ctx context.Context, config runtime.RunConfig) (string, error) {
		capturedEnv = config.Env
		return "mock-id", nil
	}

	body, err := json.Marshal(map[string]any{
		"resolvedEnv": map[string]string{
			"SCION_METADATA_MODE":                  "passthrough",
			"SCION_METADATA_MODE_SOURCE":           "hub",
			"SCION_METADATA_REQUIRE_LOCAL_RUNTIME": "true",
		},
	})
	if err != nil {
		t.Fatal(err)
	}

	req := httptest.NewRequest(http.MethodPost, "/api/v1/agents/test-agent-1/start", strings.NewReader(string(body)))
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	srv.Handler().ServeHTTP(w, req)

	if w.Code != http.StatusAccepted {
		t.Fatalf("expected status %d, got %d: %s", http.StatusAccepted, w.Code, w.Body.String())
	}
	if !slices.Contains(capturedEnv, "SCION_METADATA_MODE=block") {
		t.Errorf("expected the saved-profile resolution to downgrade to block, got env %s", testutil.FormatEnvSlice(capturedEnv))
	}
}

// TestStartAgent_HubDefaultPassthroughKeptWhenSavedProfileResolvesToKubernetes
// pins the same carve-out as
// TestBuildStartContext_HubDefaultPassthroughKeptOnKubernetesRemap above, one
// resolution later: at the startAgent late-recheck layer, not just
// buildStartContext's own earlier one. When the agent's own saved profile
// resolves to Kubernetes rather than docker, the re-check that runs after
// that second, authoritative resolution must NOT downgrade to block —
// Kubernetes keeps its own runtime-aware default of passthrough instead.
// The request body includes SCION_METADATA_MODE_SOURCE=hub, matching what a
// real hub dispatch always sends alongside an elevated mode; without it this
// resolvedEnv would be treated as untrusted and downgraded before the
// Kubernetes carve-out is ever reached.
func TestStartAgent_HubDefaultPassthroughKeptWhenSavedProfileResolvesToKubernetes(t *testing.T) {
	srv, _, remapRuntime := newTestServerForSavedProfileRemap(t, "test-agent-1", "kubernetes")
	var capturedEnv []string
	remapRuntime.RunFunc = func(ctx context.Context, config runtime.RunConfig) (string, error) {
		capturedEnv = config.Env
		return "mock-id", nil
	}

	body, err := json.Marshal(map[string]any{
		"resolvedEnv": map[string]string{
			"SCION_METADATA_MODE":                  "passthrough",
			"SCION_METADATA_MODE_SOURCE":           "hub",
			"SCION_METADATA_REQUIRE_LOCAL_RUNTIME": "true",
		},
	})
	if err != nil {
		t.Fatal(err)
	}

	req := httptest.NewRequest(http.MethodPost, "/api/v1/agents/test-agent-1/start", strings.NewReader(string(body)))
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	srv.Handler().ServeHTTP(w, req)

	if w.Code != http.StatusAccepted {
		t.Fatalf("expected status %d, got %d: %s", http.StatusAccepted, w.Code, w.Body.String())
	}
	if !slices.Contains(capturedEnv, "SCION_METADATA_MODE=passthrough") {
		t.Errorf("expected the saved-profile resolution to Kubernetes to keep passthrough, got env %s", testutil.FormatEnvSlice(capturedEnv))
	}
	if slices.ContainsFunc(capturedEnv, func(e string) bool { return strings.HasPrefix(e, "SCION_METADATA_MODE=block") }) {
		t.Errorf("expected no block mode once resolved to Kubernetes, got env %s", testutil.FormatEnvSlice(capturedEnv))
	}
}

// TestDowngradeUnverifiedHubDefaultPassthrough_NilEnv proves a nil env does
// not panic even when every other condition would otherwise trigger the
// write-the-block-bundle path (requireLocalRuntime true, mode passthrough,
// and a non-local-container resolved runtime type). No production call site
// currently passes a nil env — buildStartContext always allocates one — but
// the function is meant to degrade safely rather than rely on that.
func TestDowngradeUnverifiedHubDefaultPassthrough_NilEnv(t *testing.T) {
	downgradeUnverifiedHubDefaultPassthrough(nil, nil, store.GCPMetadataModePassthrough, true, "other")
}

// TestRecheckHubDefaultPassthrough pins the handler-side re-check
// (recheckHubDefaultPassthrough, handlers.go) on its own. startAgent and
// restartAgent call it after their own manager resolution, and it reads
// the mode and the RequireLocalRuntime flag from env, not from arguments.
// The SavedProfileDiffers tests cannot isolate it, because
// buildStartContext already downgrades for those fixtures; this test calls
// it directly, so making the re-check a no-op fails the "downgrade" cases.
func TestRecheckHubDefaultPassthrough(t *testing.T) {
	blockBundle := map[string]string{
		"SCION_METADATA_MODE": store.GCPMetadataModeBlock,
		"SCION_METADATA_PORT": "18380",
		"GCE_METADATA_HOST":   "localhost:18380",
		"GCE_METADATA_ROOT":   "localhost:18380",
	}
	flagged := func() map[string]string {
		return map[string]string{
			"SCION_METADATA_MODE":                  store.GCPMetadataModePassthrough,
			"SCION_METADATA_REQUIRE_LOCAL_RUNTIME": "true",
		}
	}

	tests := []struct {
		name          string
		env           map[string]string
		withCls       bool
		runtimeType   string
		wantDowngrade bool
	}{
		{name: "flagged on other runtime downgrades", env: flagged(), withCls: true, runtimeType: "other", wantDowngrade: true},
		{name: "flagged on error runtime downgrades", env: flagged(), withCls: true, runtimeType: "error", wantDowngrade: true},
		{name: "flagged with nil classifications downgrades", env: flagged(), runtimeType: "other", wantDowngrade: true},
		{name: "flagged on docker kept", env: flagged(), withCls: true, runtimeType: "docker"},
		{name: "flagged on podman kept", env: flagged(), withCls: true, runtimeType: "podman"},
		{name: "flagged on kubernetes kept", env: flagged(), withCls: true, runtimeType: "kubernetes"},
		{
			name: "unflagged passthrough kept",
			env: map[string]string{
				"SCION_METADATA_MODE": store.GCPMetadataModePassthrough,
			},
			withCls:     true,
			runtimeType: "other",
		},
		{
			name: "flag not exactly true kept",
			env: map[string]string{
				"SCION_METADATA_MODE":                  store.GCPMetadataModePassthrough,
				"SCION_METADATA_REQUIRE_LOCAL_RUNTIME": "false",
			},
			withCls:     true,
			runtimeType: "other",
		},
		{
			name: "flagged non-passthrough mode kept",
			env: map[string]string{
				"SCION_METADATA_MODE":                  store.GCPMetadataModeAssign,
				"SCION_METADATA_REQUIRE_LOCAL_RUNTIME": "true",
			},
			withCls:     true,
			runtimeType: "other",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			before := maps.Clone(tt.env)
			var envCls map[string]api.EnvKind
			if tt.withCls {
				envCls = map[string]api.EnvKind{}
			}

			recheckHubDefaultPassthrough(tt.env, envCls, tt.runtimeType)

			if !tt.wantDowngrade {
				if !maps.Equal(tt.env, before) {
					t.Errorf("expected env unchanged, got %v (was %v)", tt.env, before)
				}
				if len(envCls) != 0 {
					t.Errorf("expected no classifications written, got %v", envCls)
				}
				return
			}
			for key, want := range blockBundle {
				if got := tt.env[key]; got != want {
					t.Errorf("env[%s] = %q, want %q", key, got, want)
				}
				if envCls != nil && envCls[key] != api.EnvKindPlain {
					t.Errorf("envCls[%s] = %q, want %q", key, envCls[key], api.EnvKindPlain)
				}
			}
		})
	}
}

// TestRestartAgent_HubDefaultPassthroughDowngradedWhenSavedProfileDiffers is
// the restart-path twin of
// TestStartAgent_HubDefaultPassthroughDowngradedWhenSavedProfileDiffers,
// with the same coverage: buildStartContext and restartAgent's re-check
// both downgrade here, so the test fails only if both are removed.
// TestRecheckHubDefaultPassthrough pins the re-check on its own.
func TestRestartAgent_HubDefaultPassthroughDowngradedWhenSavedProfileDiffers(t *testing.T) {
	srv, _, remapRuntime := newTestServerForSavedProfileRemap(t, "test-agent-1", "other")
	var capturedEnv []string
	remapRuntime.RunFunc = func(ctx context.Context, config runtime.RunConfig) (string, error) {
		capturedEnv = config.Env
		return "mock-id", nil
	}

	body, err := json.Marshal(map[string]any{
		"resolvedEnv": map[string]string{
			"SCION_METADATA_MODE":                  "passthrough",
			"SCION_METADATA_MODE_SOURCE":           "hub",
			"SCION_METADATA_REQUIRE_LOCAL_RUNTIME": "true",
		},
	})
	if err != nil {
		t.Fatal(err)
	}

	req := httptest.NewRequest(http.MethodPost, "/api/v1/agents/test-agent-1/restart", strings.NewReader(string(body)))
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	srv.Handler().ServeHTTP(w, req)

	if w.Code != http.StatusAccepted {
		t.Fatalf("expected status %d, got %d: %s", http.StatusAccepted, w.Code, w.Body.String())
	}
	if !slices.Contains(capturedEnv, "SCION_METADATA_MODE=block") {
		t.Errorf("expected the saved-profile resolution to downgrade to block, got env %s", testutil.FormatEnvSlice(capturedEnv))
	}
}

// TestRestartAgent_HubDefaultPassthroughKeptWhenSavedProfileResolvesToKubernetes
// is the restart-path twin of
// TestStartAgent_HubDefaultPassthroughKeptWhenSavedProfileResolvesToKubernetes
// above, including the same SCION_METADATA_MODE_SOURCE=hub marker and the
// same reason for it.
func TestRestartAgent_HubDefaultPassthroughKeptWhenSavedProfileResolvesToKubernetes(t *testing.T) {
	srv, _, remapRuntime := newTestServerForSavedProfileRemap(t, "test-agent-1", "kubernetes")
	var capturedEnv []string
	remapRuntime.RunFunc = func(ctx context.Context, config runtime.RunConfig) (string, error) {
		capturedEnv = config.Env
		return "mock-id", nil
	}

	body, err := json.Marshal(map[string]any{
		"resolvedEnv": map[string]string{
			"SCION_METADATA_MODE":                  "passthrough",
			"SCION_METADATA_MODE_SOURCE":           "hub",
			"SCION_METADATA_REQUIRE_LOCAL_RUNTIME": "true",
		},
	})
	if err != nil {
		t.Fatal(err)
	}

	req := httptest.NewRequest(http.MethodPost, "/api/v1/agents/test-agent-1/restart", strings.NewReader(string(body)))
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	srv.Handler().ServeHTTP(w, req)

	if w.Code != http.StatusAccepted {
		t.Fatalf("expected status %d, got %d: %s", http.StatusAccepted, w.Code, w.Body.String())
	}
	if !slices.Contains(capturedEnv, "SCION_METADATA_MODE=passthrough") {
		t.Errorf("expected the saved-profile resolution to Kubernetes to keep passthrough, got env %s", testutil.FormatEnvSlice(capturedEnv))
	}
	if slices.ContainsFunc(capturedEnv, func(e string) bool { return strings.HasPrefix(e, "SCION_METADATA_MODE=block") }) {
		t.Errorf("expected no block mode once resolved to Kubernetes, got env %s", testutil.FormatEnvSlice(capturedEnv))
	}
}

// newTestServerForLateCheckOrdering builds a server for pinning that the
// start/restart handlers' later, authoritative resolution — not just
// buildStartContext's own earlier one — is what the Kubernetes consistency
// checks (rejectKubernetesBlockRuntimeChange and friends) run against:
//
//   - The project's active profile ("other") resolves to docker; "local"
//     resolves to remapRuntimeName (Kubernetes).
//   - The mock agent record's Name is agentName, but its ContainerID and
//     scion.name label are urlID — a different string. The HTTP request
//     addresses the agent by urlID.
//   - The agent's provisioned profile is "local", recorded under both
//     names: start reads the agent dir named by the URL id, restart the one
//     named by the record (agentName), on both of its lookups.
//
// A restart test makes the two lookups disagree with
// changeLocalProfileAfterFirstLoad, as a settings change between them would.
func newTestServerForLateCheckOrdering(t *testing.T, agentName, urlID, remapRuntimeName string) (*Server, *mockManager, *runtime.MockRuntime) {
	t.Helper()
	// Isolate HOME and every ambient SCION_* variable, as
	// newTestServerForSavedProfileRemap does. Deliberately no os.Chdir: see
	// the doc comment above for why the start-path test depends on this
	// fixture's working directory not matching the project directory below.
	clearSCIONEnv(t)
	t.Setenv("HOME", t.TempDir())
	// Point KUBECONFIG at a path that does not exist, so a test that
	// forgets to pin srv.resolveAuxiliaryRuntime can never reach a real
	// cluster from the ambient kubeconfig (ptone/scion#2680).
	t.Setenv("KUBECONFIG", filepath.Join(t.TempDir(), "absent"))

	tmpDir := t.TempDir()
	dotScion := filepath.Join(tmpDir, ".scion")
	if err := os.MkdirAll(dotScion, 0755); err != nil {
		t.Fatal(err)
	}
	settingsYAML := "schema_version: \"1\"\n" +
		"active_profile: other\n" +
		"profiles:\n" +
		"    other:\n" +
		"        runtime: docker\n" +
		"    local:\n" +
		"        runtime: " + remapRuntimeName + "\n" +
		"runtimes:\n" +
		"    docker:\n" +
		"        type: docker\n" +
		"    " + remapRuntimeName + ":\n" +
		"        type: " + remapRuntimeName + "\n"
	if err := os.WriteFile(filepath.Join(dotScion, "settings.yaml"), []byte(settingsYAML), 0644); err != nil {
		t.Fatal(err)
	}
	for _, tpl := range []string{"default", "claude"} {
		tplDir := filepath.Join(dotScion, "templates", tpl)
		if err := os.MkdirAll(tplDir, 0755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(tplDir, "scion-agent.yaml"), []byte("harness_config: "+tpl+"\n"), 0644); err != nil {
			t.Fatal(err)
		}
	}
	for _, hc := range []string{"default", "claude"} {
		hcDir := filepath.Join(dotScion, "harness-configs", hc)
		if err := os.MkdirAll(hcDir, 0755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(hcDir, "config.yaml"), []byte("harness: "+hc+"\nimage: test-image:"+hc+"\n"), 0644); err != nil {
			t.Fatal(err)
		}
	}

	writeSavedAgentProfile(t, dotScion, urlID, "local")
	writeSavedAgentProfile(t, dotScion, agentName, "local")

	cfg := testServerConfig()
	cfg.BrokerID = "test-broker-id"
	cfg.BrokerName = "test-host"

	// The scion.name label carries urlID, as a runtime labels a container
	// with the slug the hub addresses it by; the broker's agent lookup
	// filters on that label.
	mgr := &mockManager{
		agents: []api.AgentInfo{
			{ID: agentName, Name: agentName, ContainerID: urlID, ProjectPath: dotScion, Phase: "running",
				Labels: map[string]string{"scion.name": urlID}},
		},
	}
	rt := &runtime.MockRuntime{NameFunc: func() string { return "docker" }}
	srv := New(cfg, mgr, rt, config.RuntimeBuildRecord{})
	remapRuntime := &runtime.MockRuntime{NameFunc: func() string { return remapRuntimeName }}
	srv.resolveAuxiliaryRuntime = withoutRecord(func(projectPath, agentName, profileFlag string) runtime.Runtime {
		return remapRuntime
	})
	return srv, mgr, remapRuntime
}

// changeProfileRuntimeBetweenLoads changes the runtime profile maps to
// between runtime-settings loads, as a settings change between them would:
// the first load (buildStartContext's preliminary classification) sees
// first, every later load (the handler's authoritative resolution) sees
// later; "" keeps the settings file's value.
func changeProfileRuntimeBetweenLoads(srv *Server, profile, first, later string) {
	var loads atomic.Int32
	srv.loadSettings = func(projectDir string) (*config.VersionedSettings, []string, error) {
		vs, warnings, err := config.LoadEffectiveSettings(projectDir)
		if err != nil || vs == nil {
			return vs, warnings, err
		}
		runtime := later
		if loads.Add(1) == 1 {
			runtime = first
		}
		if p, ok := vs.Profiles[profile]; ok && runtime != "" {
			p.Runtime = runtime
			vs.Profiles[profile] = p
		}
		return vs, warnings, err
	}
}

// changeLocalProfileAfterFirstLoad makes only the first runtime-settings
// load see profile "local" on docker; later loads see the settings file
// (local on the remapped runtime).
func changeLocalProfileAfterFirstLoad(srv *Server) {
	changeProfileRuntimeBetweenLoads(srv, "local", "docker", "")
}

// TestStartAgent_KubernetesBlockSavedProfileReachesRunConfig covers a start
// of an existing agent whose saved profile resolves to Kubernetes, with a
// hub-supplied "block" (ptone/scion#4034): the start is accepted, and the
// RunConfig the Kubernetes runtime receives, built by the real agent
// manager, is marked for the block pod settings and runs as the namespace's
// default ServiceAccount (none is configured). See
// newTestServerForLateCheckOrdering for the fixture.
func TestStartAgent_KubernetesBlockSavedProfileReachesRunConfig(t *testing.T) {
	srv, _, remapRuntime := newTestServerForLateCheckOrdering(t, "actual-agent-name", "url-id", "kubernetes")
	var got *runtime.RunConfig
	remapRuntime.RunFunc = func(ctx context.Context, config runtime.RunConfig) (string, error) {
		got = &config
		return "", nil
	}

	body := `{"resolvedEnv": {"SCION_METADATA_MODE": "block", "SCION_METADATA_MODE_SOURCE": "hub"}}`
	req := httptest.NewRequest(http.MethodPost, "/api/v1/agents/url-id/start", strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	srv.Handler().ServeHTTP(w, req)

	if w.Code < 200 || w.Code > 299 {
		t.Fatalf("expected a 2xx status, got %d: %s", w.Code, w.Body.String())
	}
	if got == nil {
		t.Fatal("expected the Kubernetes runtime to be started")
	}
	if !got.KubernetesBlockIdentity {
		t.Errorf("expected RunConfig.KubernetesBlockIdentity to be set")
	}
	if got.Kubernetes != nil && got.Kubernetes.ServiceAccountName != "" {
		t.Errorf("expected the namespace default ServiceAccount (empty), got %q", got.Kubernetes.ServiceAccountName)
	}
}

// TestRestartAgent_LateKubernetesBlockRejectionRunsBeforeStop pins the
// ordering of the restart path's later resolution, and that the rejection
// runs before the agent is stopped: changeLocalProfileAfterFirstLoad makes
// only the later resolution see Kubernetes. A "block" without resolved Kubernetes block settings must be
// refused with 409 before Stop is ever called.
func TestRestartAgent_LateKubernetesBlockRejectionRunsBeforeStop(t *testing.T) {
	srv, mgr, remapRuntime := newTestServerForLateCheckOrdering(t, "actual-agent-name", "url-id", "kubernetes")
	changeLocalProfileAfterFirstLoad(srv)
	remapRuntime.RunFunc = func(ctx context.Context, config runtime.RunConfig) (string, error) {
		t.Fatal("Start must not run once the late Kubernetes/block rejection fires")
		return "", nil
	}

	body, err := json.Marshal(map[string]any{
		"resolvedEnv": map[string]string{
			"SCION_METADATA_MODE": "block",
		},
	})
	if err != nil {
		t.Fatal(err)
	}

	req := httptest.NewRequest(http.MethodPost, "/api/v1/agents/url-id/restart", strings.NewReader(string(body)))
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	srv.Handler().ServeHTTP(w, req)

	if w.Code != http.StatusConflict {
		t.Fatalf("expected status %d, got %d: %s", http.StatusConflict, w.Code, w.Body.String())
	}
	if !strings.Contains(w.Body.String(), "non-Kubernetes runtime") {
		t.Errorf("expected the block runtime-change message, got %s", w.Body.String())
	}
	if mgr.stopCalls != 0 {
		t.Errorf("expected the agent not to be stopped once the late rejection fires before the stop, got %d stop calls", mgr.stopCalls)
	}
}
