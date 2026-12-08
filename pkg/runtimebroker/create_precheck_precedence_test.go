// Copyright 2026 Google LLC
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//      http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

package runtimebroker

import (
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/GoogleCloudPlatform/scion/pkg/config"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
)

// These tests pin how createAgent's admission steps compose: the
// shared-layout project root and the removed-storage-override refusal both
// run before the gather-env profile pre-check (ptone/scion#4888).

// sharedRootProfile is the active profile named only by the shared project
// root's own settings. The hub's stored profiles define it with a runtime
// they lack, so the pre-check reports it by name only when it reads the
// settings at the Layout's project root.
const sharedRootProfile = "shared-root"

// On a shared Layout a gather-env create reaches the profile pre-check with
// req.ProjectPath already set to the Layout's project root, so the
// pre-check resolves the profile from that root's settings: it reports the
// shared root's active profile, before any env check and before Provision.
// Any other settings source (the broker's working directory, a broker-local
// project directory, the global settings) names active profile "local",
// which the stored profiles lack, and gives a different refusal.
func TestCreateAgent_GatherEnvSharedLayoutPreCheckReadsProjectRoot(t *testing.T) {
	f := newSharedRootFixture(t, true)
	// No ForceRuntime: the pre-check must resolve the profile from settings.
	f.srv.config.ForceRuntime = ""
	if err := os.WriteFile(filepath.Join(f.scionDir, "settings.yaml"),
		[]byte("schema_version: \"1\"\nactive_profile: "+sharedRootProfile+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	installOverlayProfiles(t, map[string]config.V1ProfileConfig{
		lifecycleK8sProfile: {Runtime: "kubernetes"},
		sharedRootProfile:   {Runtime: "gke"},
	})

	w := lifecyclePost(t, f.srv, "/api/v1/agents", map[string]any{
		"name":        "gather-shared",
		"slug":        "gather-shared",
		"id":          "agent-uuid-gather-shared",
		"projectId":   sharedRootProjectID,
		"projectSlug": "web",
		"gatherEnv":   true,
		"config":      map[string]any{"template": "claude", "sharedWorkspace": true},
	})
	assertDispatchRefused(t, w, "runtime profile's runtime cannot be resolved",
		`runtime "gke" not found for profile "`+sharedRootProfile+`"`)
	assertProfileUnresolvedDetails(t, w, sharedRootProfile)
	if f.mgr.provisionCalled {
		t.Error("Provision must not run after the pre-check refusal")
	}
}

// A create whose stored profile both carries a removed storage override and
// names a runtime the stored settings lack is refused by the storage check
// (422 storage_migration_required, ptone/scion#6371), which runs before the
// gather-env profile pre-check; the pre-check's 503 is not reached. The
// control case shows the same runtime fault alone gives the pre-check's 503.
func TestCreateAgent_StorageRefusalWinsOverUnresolvableProfileRuntime(t *testing.T) {
	const (
		bothFaults   = "nfs-dangling"
		runtimeFault = "dangling-only"
	)
	for _, tc := range []struct {
		name, profile string
		want422       bool
	}{
		{name: "storage override and missing runtime", profile: bothFaults, want422: true},
		{name: "missing runtime only (control)", profile: runtimeFault},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newLifecycleFixture(t)
			installOverlayProfiles(t, map[string]config.V1ProfileConfig{
				lifecycleK8sProfile: {Runtime: "kubernetes"},
				bothFaults:          {Runtime: "gke", SharedDirStorageBackend: "nfs"},
				runtimeFault:        {Runtime: "gke"},
			})
			w := lifecyclePost(t, f.srv, "/api/v1/agents", map[string]any{
				"name":        "precedence-agent",
				"slug":        "precedence-agent",
				"id":          "agent-uuid-precedence",
				"projectPath": f.projectPath,
				"gatherEnv":   true,
				"config":      map[string]any{"template": "claude", "profile": tc.profile},
			})
			if !tc.want422 {
				assertDispatchRefused(t, w, `runtime "gke" not found for profile "`+runtimeFault+`"`)
				assertProfileUnresolvedDetails(t, w, runtimeFault)
				f.assertNoRuntimeUsed(t)
				return
			}
			if w.Code != http.StatusUnprocessableEntity {
				t.Fatalf("status = %d, want %d (the storage refusal wins): %s", w.Code, http.StatusUnprocessableEntity, w.Body.String())
			}
			var resp ErrorResponse
			if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
				t.Fatalf("decode body: %v: %s", err, w.Body.String())
			}
			if resp.Error.Code != ErrCodeStorageMigrationRequired {
				t.Errorf("code = %q, want %q", resp.Error.Code, ErrCodeStorageMigrationRequired)
			}
			if !strings.Contains(w.Body.String(), "profiles."+bothFaults+".shared_dir_storage_backend") {
				t.Errorf("body does not name the removed override key: %s", w.Body.String())
			}
			if strings.Contains(w.Body.String(), ErrCodeRuntimeUnavailable) || strings.Contains(w.Body.String(), `runtime "gke" not found`) {
				t.Errorf("the pre-check's runtime refusal was reached: %s", w.Body.String())
			}
			f.assertNoRuntimeUsed(t)
		})
	}
}

// TestCreateAgent_ProfilePreCheckPrecedenceConsistentAcrossGatherAndNonGather
// verifies ptone/scion#5687: when a create triggers both an unresolvable
// profile and any of the post-gather refusals (multi-hub global-project 409,
// harness-config policy 403, NFS 503, or worktree-per-agent reprovision 409),
// gather-env and non-gather creates return the exact same first refusal (503
// runtime_unavailable / profile_unresolved) with identical status code and
// response body. Control sub-checks with a valid profile confirm each
// secondary refusal still fires unchanged.
func TestCreateAgent_ProfilePreCheckPrecedenceConsistentAcrossGatherAndNonGather(t *testing.T) {
	const (
		badProfile  = "no-such-profile"
		goodProfile = "local"
	)

	// assertDualAndControl posts the request for both gatherEnv=false and
	// gatherEnv=true with badProfile (expecting identical 503 profile refusal)
	// and with goodProfile (expecting checkControl to pass for both).
	assertDualAndControl := func(
		t *testing.T,
		srv *Server,
		buildPayload func(profile string, gatherEnv bool) map[string]any,
		checkControl func(t *testing.T, code int, body string),
	) {
		t.Helper()

		// Control: valid profile -> secondary refusal fires unchanged.
		for _, gatherEnv := range []bool{false, true} {
			w := lifecyclePost(t, srv, "/api/v1/agents", buildPayload(goodProfile, gatherEnv))
			checkControl(t, w.Code, w.Body.String())
		}

		// Dual refusal: unresolvable profile + secondary refusal -> gather and
		// non-gather return the exact same first refusal (503 profile_unresolved).
		nonGather := lifecyclePost(t, srv, "/api/v1/agents", buildPayload(badProfile, false))
		gather := lifecyclePost(t, srv, "/api/v1/agents", buildPayload(badProfile, true))

		assertDispatchRefused(t, nonGather,
			"requested runtime profile cannot be resolved",
			`profile "`+badProfile+`" not found`,
		)
		assertProfileUnresolvedDetails(t, nonGather, badProfile)

		assertDispatchRefused(t, gather,
			"requested runtime profile cannot be resolved",
			`profile "`+badProfile+`" not found`,
		)
		assertProfileUnresolvedDetails(t, gather, badProfile)

		if nonGather.Code != gather.Code {
			t.Fatalf("status mismatch: non-gather=%d, gather=%d", nonGather.Code, gather.Code)
		}
		if nonGather.Body.String() != gather.Body.String() {
			t.Fatalf("body mismatch:\nnon-gather: %s\ngather:     %s", nonGather.Body.String(), gather.Body.String())
		}
	}

	t.Run("multi-hub global-project 409", func(t *testing.T) {
		f := newLifecycleFixture(t)
		creds1 := makeTestCreds("local", "broker-1", "http://localhost:8080")
		creds2 := makeTestCreds("hub-prod", "broker-2", "https://hub.prod.example.com")
		conn1, err := f.srv.createHubConnection("local", creds1)
		if err != nil {
			t.Fatal(err)
		}
		conn2, err := f.srv.createHubConnection("hub-prod", creds2)
		if err != nil {
			t.Fatal(err)
		}
		f.srv.hubMu.Lock()
		f.srv.hubConnections = map[string]*HubConnection{
			"local":    conn1,
			"hub-prod": conn2,
		}
		f.srv.hubMu.Unlock()
		if !f.srv.isMultiHubMode() {
			t.Fatal("expected multi-hub mode")
		}

		assertDualAndControl(t, f.srv,
			func(profile string, gatherEnv bool) map[string]any {
				return map[string]any{
					"name":        "global-dual",
					"slug":        "global-dual",
					"id":          "agent-uuid-global-dual",
					"gatherEnv":   gatherEnv,
					"resolvedEnv": map[string]string{"ANTHROPIC_API_KEY": "test-fake-key-not-real"},
					"config":      map[string]any{"template": "claude", "profile": profile},
				}
			},
			func(t *testing.T, code int, body string) {
				t.Helper()
				if code != http.StatusConflict || !strings.Contains(body, "global_project_disabled") {
					t.Fatalf("control got %d %s, want 409 global_project_disabled", code, body)
				}
			},
		)
	})

	t.Run("harness-config policy 403", func(t *testing.T) {
		srv, mgr, dotScion := dispatchTestEnv(t, false)
		srv.config.ForceRuntime = ""
		writeLifecycleProject(t, dotScion, "schema_version: \"1\"\n"+
			"active_profile: local\n"+
			"profiles:\n"+
			"    local:\n"+
			"        runtime: docker\n"+
			"runtimes:\n"+
			"    docker:\n"+
			"        type: docker\n")
		writeHarnessConfig(t, dotScion, "scripted-hc", scriptedHarnessYAML)

		assertDualAndControl(t, srv,
			func(profile string, gatherEnv bool) map[string]any {
				return map[string]any{
					"name":          "policy-dual",
					"slug":          "policy-dual",
					"id":            "agent-uuid-policy-dual",
					"projectPath":   dotScion,
					"provisionOnly": true,
					"gatherEnv":     gatherEnv,
					"resolvedEnv":   map[string]string{"ANTHROPIC_API_KEY": "test-fake-key-not-real"},
					"config":        map[string]any{"harnessConfig": "scripted-hc", "profile": profile},
				}
			},
			func(t *testing.T, code int, body string) {
				t.Helper()
				if code != http.StatusForbidden || !strings.Contains(body, ErrCodeForbidden) {
					t.Fatalf("control got %d %s, want 403 %s", code, body, ErrCodeForbidden)
				}
			},
		)
		if mgr.provisionCalled {
			t.Error("Provision must not run on refused creates")
		}
	})

	t.Run("NFS unavailable 503", func(t *testing.T) {
		srv, _ := gateTestServer(t, true, "mock")
		srv.config.ForceRuntime = ""
		projectRoot := writeSettings(t, t.TempDir(), "schema_version: \"1\"\n"+
			"active_profile: local\n"+
			"profiles:\n"+
			"    local:\n"+
			"        runtime: docker\n"+
			"runtimes:\n"+
			"    docker:\n"+
			"        type: docker\n")
		dotScion := filepath.Join(projectRoot, ".scion")

		assertDualAndControl(t, srv,
			func(profile string, gatherEnv bool) map[string]any {
				return map[string]any{
					"name":        "nfs-dual",
					"slug":        "nfs-dual",
					"id":          "agent-uuid-nfs-dual",
					"projectPath": dotScion,
					"gatherEnv":   gatherEnv,
					"resolvedEnv": map[string]string{"ANTHROPIC_API_KEY": "test-fake-key-not-real"},
					"config":      map[string]any{"template": "claude", "profile": profile},
				}
			},
			func(t *testing.T, code int, body string) {
				t.Helper()
				if code != http.StatusServiceUnavailable || !strings.Contains(body, "nfs_unavailable") {
					t.Fatalf("control got %d %s, want 503 nfs_unavailable", code, body)
				}
			},
		)
	})

	t.Run("worktree-per-agent reprovision 409", func(t *testing.T) {
		f := newLifecycleFixture(t)

		assertDualAndControl(t, f.srv,
			func(profile string, gatherEnv bool) map[string]any {
				return map[string]any{
					"name":          "reprov-dual",
					"slug":          "reprov-dual",
					"id":            "agent-uuid-reprov-dual",
					"projectPath":   f.projectPath,
					"provisionOnly": true,
					"reprovision":   true,
					"workspaceMode": store.WorkspaceModeWorktreePerAgent,
					"gatherEnv":     gatherEnv,
					"resolvedEnv":   map[string]string{"ANTHROPIC_API_KEY": "test-fake-key-not-real"},
					"config":        map[string]any{"template": "claude", "profile": profile},
				}
			},
			func(t *testing.T, code int, body string) {
				t.Helper()
				if code != http.StatusConflict || !strings.Contains(body, "reprovision refused: worktree-per-agent workspaces are not supported by reincarnate") {
					t.Fatalf("control got %d %s, want 409 worktree-per-agent reprovision refusal", code, body)
				}
			},
		)
	})
}
