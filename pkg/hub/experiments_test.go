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
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/config/opsettings"
	"github.com/GoogleCloudPlatform/scion/pkg/experiments"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
)

// serverWithExperimentsDoc builds a Server wired to a test registry and an
// OperationalSettings instance whose "experiments" row is raw (skip seeding
// when raw == "").
func serverWithExperimentsDoc(t *testing.T, raw string) (*Server, *fakeHubSettingStore) {
	t.Helper()
	fakeStore := newFakeHubSettingStore()
	if raw != "" {
		fakeStore.seed("experiments", json.RawMessage(raw))
	}
	ops := NewOperationalSettings(fakeStore, emptyKoanf(), emptyKoanf())
	if _, err := ops.Refresh(context.Background()); err != nil {
		t.Fatalf("Refresh: %v", err)
	}
	srv := &Server{experiments: testRegistry(t)}
	srv.SetOperationalSettings(ops)
	return srv, fakeStore
}

func TestExperimentRegistry_ZeroValueServerFallsBackToDefault(t *testing.T) {
	srv := &Server{}
	if srv.experimentRegistry() != experiments.Default() {
		t.Error("experimentRegistry() on a zero-value Server must return experiments.Default()")
	}
	// ptone/scion#2217: a zero-value &Server{} (no New()) must resolve every
	// compiled experiment to its default without panicking.
	for _, exp := range experiments.Default().All() {
		if got := srv.experimentEnabled(exp.Name); got != exp.Default {
			t.Errorf("zero-value Server: %s = %v, want its default %v", exp.Name, got, exp.Default)
		}
	}
}

// TestConduitDeploymentDefault_PrecedenceAndAdminResponse verifies that
// SetConduitDeploymentDefault overrides the compiled default of hub.conduit
// for both resolution and the admin experiments response, while stored
// overrides and malformed documents keep precedence, and that the early-resolve
// guard panics if hub.conduit is resolved before the setter runs.
func TestConduitDeploymentDefault_PrecedenceAndAdminResponse(t *testing.T) {
	srv := &Server{}
	exp, ok := srv.experimentRegistry().Lookup(conduitExperiment)
	if !ok {
		t.Fatalf("%q not registered", conduitExperiment)
	}
	if !exp.Default {
		t.Fatalf("compiled default for %q = false, want true", conduitExperiment)
	}

	// Early-resolve guard panics before SetConduitDeploymentDefault.
	srv.SetConduitEarlyResolveGuardForTest(true)
	func() {
		defer func() {
			if r := recover(); r == nil {
				t.Fatal("expected panic when hub.conduit is resolved before SetConduitDeploymentDefault")
			}
		}()
		_ = srv.experimentEnabled(conduitExperiment)
	}()

	// Before setter (disarmed): compiled default true applies.
	srv.SetConduitEarlyResolveGuardForTest(false)
	if !srv.experimentEnabled(conduitExperiment) || !srv.experimentDefault(exp) {
		t.Fatal("before SetConduitDeploymentDefault, hub.conduit must resolve to compiled default true")
	}

	// Set deployment default off (hosted HA missing a prerequisite).
	srv.SetConduitEarlyResolveGuardForTest(true)
	srv.SetConduitDeploymentDefault(false, "no_at_rest_key")
	if srv.ConduitDeploymentDefaultReason() != "no_at_rest_key" {
		t.Fatalf("reason = %q, want no_at_rest_key", srv.ConduitDeploymentDefaultReason())
	}
	if srv.experimentEnabled(conduitExperiment) {
		t.Fatal("after SetConduitDeploymentDefault(false), hub.conduit must resolve off")
	}
	if srv.experimentDefault(exp) {
		t.Fatal("experimentDefault must reflect deployment default false")
	}

	findConduit := func(resp adminExperimentsResponse) adminExperimentEntry {
		for _, e := range resp.Experiments {
			if e.Name == conduitExperiment {
				return e
			}
		}
		t.Fatalf("%q missing from admin experiments response", conduitExperiment)
		return adminExperimentEntry{}
	}

	// Admin API response with no override shows default=false, override=nil, enabled=false.
	entry := findConduit(srv.buildAdminExperimentsResponse(map[string]bool{}, 0, false, false, time.Time{}, ""))
	if entry.Default || entry.Override != nil || entry.Enabled {
		t.Fatalf("admin entry (deployment default off, no override) = %+v, want default=false override=nil enabled=false", entry)
	}

	// Stored override true beats deployment default false.
	entry = findConduit(srv.buildAdminExperimentsResponse(map[string]bool{conduitExperiment: true}, 1, false, true, testUpdatedAt, "admin@example.com"))
	if entry.Default || entry.Override == nil || !*entry.Override || !entry.Enabled {
		t.Fatalf("admin entry (override true) = %+v, want default=false override=true enabled=true", entry)
	}

	// Deployment default on (hosted HA prerequisites met): admin API shows default=true, override=nil, enabled=true, reason="".
	srvOn := &Server{}
	srvOn.SetConduitDeploymentDefault(true, "")
	if srvOn.ConduitDeploymentDefaultReason() != "" {
		t.Fatalf("reason = %q, want empty", srvOn.ConduitDeploymentDefaultReason())
	}
	if !srvOn.experimentEnabled(conduitExperiment) || !srvOn.experimentDefault(exp) {
		t.Fatal("after SetConduitDeploymentDefault(true), hub.conduit must resolve on")
	}
	entry = findConduit(srvOn.buildAdminExperimentsResponse(map[string]bool{}, 0, false, false, time.Time{}, ""))
	if !entry.Default || entry.Override != nil || !entry.Enabled {
		t.Fatalf("admin entry (deployment default on, no override) = %+v, want default=true override=nil enabled=true", entry)
	}
	// Stored override false beats deployment default true.
	entry = findConduit(srvOn.buildAdminExperimentsResponse(map[string]bool{conduitExperiment: false}, 1, false, true, testUpdatedAt, "admin@example.com"))
	if !entry.Default || entry.Override == nil || *entry.Override || entry.Enabled {
		t.Fatalf("admin entry (override false) = %+v, want default=true override=false enabled=false", entry)
	}
	// Malformed document forces hub.conduit off even when deployment default is true.
	if srvOn.experimentEnabledIn(ExperimentsSnapshot{Malformed: true, Overrides: map[string]bool{}}, conduitExperiment) {
		t.Fatal("malformed document must force hub.conduit off even with deployment default true")
	}
}

func TestExperimentEnabledIn_Resolution(t *testing.T) {
	srv := &Server{experiments: testRegistry(t)}
	tests := []struct {
		name string
		snap ExperimentsSnapshot
		exp  string
		want bool
	}{
		{"unknown is always off", ExperimentsSnapshot{Overrides: map[string]bool{}}, "hub.does_not_exist", false},
		{"override beats default", ExperimentsSnapshot{Overrides: map[string]bool{"hub.test_gate": false}}, "hub.test_gate", false},
		{"no override uses default", ExperimentsSnapshot{Overrides: map[string]bool{}}, "hub.test_gate", true},
		{"malformed: server-layer resolves off", ExperimentsSnapshot{Malformed: true, Overrides: map[string]bool{}}, "hub.test_gate", false},
		{"malformed: web-only resolves to default", ExperimentsSnapshot{Malformed: true, Overrides: map[string]bool{}}, "web.only_thing", true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := srv.experimentEnabledIn(tt.snap, tt.exp); got != tt.want {
				t.Errorf("experimentEnabledIn(%q) = %v, want %v", tt.exp, got, tt.want)
			}
		})
	}
}

func TestResolvedExperiments_WebLayerOnlyFromOneSnapshot(t *testing.T) {
	srv, _ := serverWithExperimentsDoc(t, `{"overrides":{"hub.test_gate":false}}`)

	got := srv.resolvedExperiments()
	// testRegistry also holds the production federation.project_visitors,
	// hub.welcome_project, hub.github_triggers, and hub.effective_permissions
	// (both layers), so they are in the web-facing map with their defaults.
	want := map[string]bool{
		"hub.test_gate":                       false,
		"web.only_thing":                      true,
		experiments.FederationProjectVisitors: true,
		experiments.WelcomeProject:            false,
		experiments.GitHubTriggers:            false,
		experiments.JiraIntegration:           false,
		experiments.SCIMProvisioning:          false,
		experiments.EffectivePermissions:      true,
		experiments.AccessConstraints:         false,
		experiments.ProjectApplications:       false,
		experiments.ProjectTemplateBundles:    false,
		experiments.SCMMultiProvider:          false,
		experiments.WorkspaceMigration:        false,
		experiments.VoiceMode:                 false,
		experiments.HubCLIReleases:            false,
		experiments.UserPresence:              false,
		experiments.MessagePolicies:           false,
		experiments.ArtifactBuildPacks:        false,
	}
	if len(got) != len(want) {
		t.Fatalf("resolvedExperiments() = %v, want %v", got, want)
	}
	for name, v := range want {
		if got[name] != v {
			t.Errorf("resolvedExperiments()[%q] = %v, want %v", name, got[name], v)
		}
	}
	// hub.server_only has no LayerWeb: it must never appear in a map meant
	// for the web-facing /api/v1/experiments response (1a-ii).
	if _, present := got["hub.server_only"]; present {
		t.Error("resolvedExperiments() must exclude server-only experiments")
	}
}

// TestResolvedExperiments_IncludesProjectVisitors: the browser reads
// GET /api/v1/experiments to gate the project Visitors tab and the admin
// visitor access switch, so federation.project_visitors must be in the
// resolved map with the production registry, with its effective value.
func TestResolvedExperiments_IncludesProjectVisitors(t *testing.T) {
	srv := &Server{}
	got := srv.resolvedExperiments()
	if v, ok := got[experiments.FederationProjectVisitors]; !ok || !v {
		t.Errorf("resolvedExperiments()[%q] = %v (present=%v), want true and present", experiments.FederationProjectVisitors, v, ok)
	}

	fakeStore := newFakeHubSettingStore()
	fakeStore.seed("experiments", json.RawMessage(`{"overrides":{"federation.project_visitors":false}}`))
	ops := NewOperationalSettings(fakeStore, emptyKoanf(), emptyKoanf())
	if _, err := ops.Refresh(context.Background()); err != nil {
		t.Fatalf("Refresh: %v", err)
	}
	off := &Server{}
	off.SetOperationalSettings(ops)
	if v, ok := off.resolvedExperiments()[experiments.FederationProjectVisitors]; !ok || v {
		t.Errorf("with the override off: resolvedExperiments()[%q] = %v (present=%v), want false", experiments.FederationProjectVisitors, v, ok)
	}
}

// TestResolvedExperiments_IncludesMessagePolicies: the browser reads
// GET /api/v1/experiments to gate the project Message Policies UI, so
// hub.message_policies must appear in the resolved web-layer map with its
// effective value (off by default, true when overridden on).
func TestResolvedExperiments_IncludesMessagePolicies(t *testing.T) {
	srv := &Server{}
	got := srv.resolvedExperiments()
	if v, ok := got[experiments.MessagePolicies]; !ok || v {
		t.Errorf("resolvedExperiments()[%q] = %v (present=%v), want false and present", experiments.MessagePolicies, v, ok)
	}

	fakeStore := newFakeHubSettingStore()
	fakeStore.seed("experiments", json.RawMessage(`{"overrides":{"hub.message_policies":true}}`))
	ops := NewOperationalSettings(fakeStore, emptyKoanf(), emptyKoanf())
	if _, err := ops.Refresh(context.Background()); err != nil {
		t.Fatalf("Refresh: %v", err)
	}
	on := &Server{}
	on.SetOperationalSettings(ops)
	if v, ok := on.resolvedExperiments()[experiments.MessagePolicies]; !ok || !v {
		t.Errorf("with the override on: resolvedExperiments()[%q] = %v (present=%v), want true", experiments.MessagePolicies, v, ok)
	}
}

// --- requireExperiment ---

func TestRequireExperiment_OffReturns404(t *testing.T) {
	srv, _ := serverWithExperimentsDoc(t, `{"overrides":{"hub.test_gate":false}}`)
	called := false
	handler := srv.requireExperiment("hub.test_gate", func(w http.ResponseWriter, r *http.Request) {
		called = true
	})

	rr := httptest.NewRecorder()
	handler(rr, httptest.NewRequest(http.MethodGet, "/x", nil))

	if rr.Code != http.StatusNotFound {
		t.Fatalf("status = %d, want 404", rr.Code)
	}
	if called {
		t.Error("handler must not run when the experiment is off")
	}
	var body ErrorResponse
	if err := json.Unmarshal(rr.Body.Bytes(), &body); err != nil {
		t.Fatalf("response body is not JSON: %v", err)
	}
	if body.Error.Code != ErrCodeNotFound {
		t.Errorf("response error.code = %q, want %q", body.Error.Code, ErrCodeNotFound)
	}
}

func TestRequireExperiment_OnRunsHandler(t *testing.T) {
	srv, _ := serverWithExperimentsDoc(t, "")
	called := false
	handler := srv.requireExperiment("hub.test_gate", func(w http.ResponseWriter, r *http.Request) {
		called = true
		w.WriteHeader(http.StatusOK)
	})

	rr := httptest.NewRecorder()
	handler(rr, httptest.NewRequest(http.MethodGet, "/x", nil))

	if rr.Code != http.StatusOK || !called {
		t.Fatalf("status = %d, called = %v; want 200 and called", rr.Code, called)
	}
}

func TestRequireExperiment_FlipsWithoutReregistering(t *testing.T) {
	srv, fakeStore := serverWithExperimentsDoc(t, "")
	ops := srv.GetOperationalSettings()
	handler := srv.requireExperiment("hub.test_gate", func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	})

	// On by default (no row yet).
	rr := httptest.NewRecorder()
	handler(rr, httptest.NewRequest(http.MethodGet, "/x", nil))
	if rr.Code != http.StatusOK {
		t.Fatalf("before override: status = %d, want 200", rr.Code)
	}

	// Flip to off via the store, without re-registering the route.
	fakeStore.seed("experiments", json.RawMessage(`{"overrides":{"hub.test_gate":false}}`))
	if _, err := ops.Refresh(context.Background()); err != nil {
		t.Fatalf("Refresh: %v", err)
	}

	rr = httptest.NewRecorder()
	handler(rr, httptest.NewRequest(http.MethodGet, "/x", nil))
	if rr.Code != http.StatusNotFound {
		t.Fatalf("after override: status = %d, want 404", rr.Code)
	}
}

func TestRequireExperiment_PanicsAtRegistration(t *testing.T) {
	tests := []struct {
		name string
		exp  string
	}{
		{"unregistered name", "hub.does_not_exist"},
		{"web-only experiment", "web.only_thing"},
	}
	srv := &Server{experiments: testRegistry(t)}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			defer func() {
				if recover() == nil {
					t.Errorf("expected requireExperiment to panic for %q", tt.exp)
				}
			}()
			srv.requireExperiment(tt.exp, func(w http.ResponseWriter, r *http.Request) {})
		})
	}
}

// TestRefreshMalformedPredicateMatchesParseExperimentsDoc proves that the
// real Refresh ingest path -- not a second, in-test copy of the predicate --
// agrees with opsettings.ParseExperimentsDoc on the shared document table
// ("ParseExperimentsDoc applies exactly the Refresh/Update predicate";
// ptone/scion#2217). It reads the cached sectionState.Malformed directly:
// that field is set once at ingest time, and ExperimentsSnapshot only
// forwards it, so reading it here is reading the same ingest-time value
// ExperimentsSnapshot would report.
//
// Only the Refresh side needs this table: Update rejects a schema-invalid
// document (including a non-boolean override value) in opsettings.Validate
// before writing, so its post-write sec.New() check never sees one.
func TestRefreshMalformedPredicateMatchesParseExperimentsDoc(t *testing.T) {
	tests := []struct {
		name string
		raw  string
	}{
		{"valid with overrides", `{"overrides":{"hub.test_gate":false}}`},
		{"valid empty object", `{}`},
		{"invalid json", `not json`},
		{"non-boolean override value", `{"overrides":{"hub.test_gate":"nope"}}`},
		{"parseable doc with extra top-level key", `{"overrides":{},"unexpected":true}`},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			fakeStore := newFakeHubSettingStore()
			fakeStore.seed("experiments", json.RawMessage(tt.raw))
			ops := NewOperationalSettings(fakeStore, emptyKoanf(), emptyKoanf())
			if _, err := ops.Refresh(context.Background()); err != nil {
				t.Fatalf("Refresh: %v", err)
			}

			ops.mu.RLock()
			cachedMalformed := ops.cache["experiments"].Malformed
			ops.mu.RUnlock()

			_, wantMalformed := opsettings.ParseExperimentsDoc(json.RawMessage(tt.raw))
			if cachedMalformed != wantMalformed {
				t.Errorf("Refresh cached Malformed=%v, opsettings.ParseExperimentsDoc malformed=%v", cachedMalformed, wantMalformed)
			}
		})
	}
}

// TestExperimentEnabled_NonBooleanOverrideValueResolvesOff exercises the real
// Refresh path (not a synthetic ExperimentsSnapshot) with a row whose bytes
// are valid JSON but whose override value is not a boolean. Refresh's
// sec.New() type check catches this and caches the section as malformed;
// hub.test_gate has LayerServer, so the malformed-row policy resolves it OFF.
func TestExperimentEnabled_NonBooleanOverrideValueResolvesOff(t *testing.T) {
	srv, _ := serverWithExperimentsDoc(t, `{"overrides":{"hub.test_gate":"nope"}}`)
	if srv.experimentEnabled("hub.test_gate") {
		t.Error("hub.test_gate must resolve OFF when the stored row has a non-boolean override value")
	}
}

// --- ExperimentsSnapshot / ReadAuthoritativeExperiments ---

// testUpdatedAt is a fixed, non-zero timestamp used to prove that
// ExperimentsSnapshot/ReadAuthoritativeExperiments propagate every metadata
// field from a single seeded row, not just Present/Malformed.
var testUpdatedAt = time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)

func TestExperimentsSnapshot(t *testing.T) {
	tests := []struct {
		name          string
		seed          bool
		raw           string
		wantPresent   bool
		wantMalformed bool
		wantRevision  int64
		wantUpdatedAt time.Time
		wantUpdatedBy string
		wantOverrides map[string]bool
	}{
		{
			name: "absent row", seed: false,
			wantPresent: false, wantMalformed: false, wantRevision: 0,
			wantUpdatedAt: time.Time{}, wantUpdatedBy: "", wantOverrides: map[string]bool{},
		},
		{
			name: "valid row", seed: true, raw: `{"overrides":{"hub.test_gate":false}}`,
			wantPresent: true, wantMalformed: false, wantRevision: 7,
			wantUpdatedAt: testUpdatedAt, wantUpdatedBy: "admin@example.com",
			wantOverrides: map[string]bool{"hub.test_gate": false},
		},
		{
			name: "malformed row", seed: true, raw: `not json`,
			wantPresent: true, wantMalformed: true, wantRevision: 7,
			wantUpdatedAt: testUpdatedAt, wantUpdatedBy: "admin@example.com",
			wantOverrides: map[string]bool{},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			fakeStore := newFakeHubSettingStore()
			if tt.seed {
				fakeStore.settings["experiments"] = &store.HubSetting{
					ID: "experiments", Section: "experiments", Value: json.RawMessage(tt.raw),
					Revision: 7, UpdatedBy: "admin@example.com", UpdatedAt: testUpdatedAt,
				}
			}
			ops := NewOperationalSettings(fakeStore, emptyKoanf(), emptyKoanf())
			if _, err := ops.Refresh(context.Background()); err != nil {
				t.Fatalf("Refresh: %v", err)
			}
			snap := ops.ExperimentsSnapshot()
			if snap.Present != tt.wantPresent || snap.Malformed != tt.wantMalformed ||
				snap.Revision != tt.wantRevision || !snap.UpdatedAt.Equal(tt.wantUpdatedAt) ||
				snap.UpdatedBy != tt.wantUpdatedBy {
				t.Fatalf("snap = %+v, want Present=%v Malformed=%v Revision=%d UpdatedAt=%v UpdatedBy=%q",
					snap, tt.wantPresent, tt.wantMalformed, tt.wantRevision, tt.wantUpdatedAt, tt.wantUpdatedBy)
			}
			assertOverrides(t, snap.Overrides, tt.wantOverrides)
		})
	}
}

// TestExperimentsSnapshot_MutatingResultDoesNotAffectNextCall proves
// ExperimentsSnapshot hands out an independent copy of the cached overrides:
// mutating one call's map must not change what the next call returns, and
// must not change the resolved value of an untouched name.
func TestExperimentsSnapshot_MutatingResultDoesNotAffectNextCall(t *testing.T) {
	fakeStore := newFakeHubSettingStore()
	fakeStore.seed("experiments", json.RawMessage(`{"overrides":{"hub.test_gate":false}}`))
	ops := NewOperationalSettings(fakeStore, emptyKoanf(), emptyKoanf())
	if _, err := ops.Refresh(context.Background()); err != nil {
		t.Fatalf("Refresh: %v", err)
	}

	first := ops.ExperimentsSnapshot()
	first.Overrides["hub.test_gate"] = true
	first.Overrides["hub.injected"] = true

	second := ops.ExperimentsSnapshot()
	if v, ok := second.Overrides["hub.test_gate"]; !ok || v != false {
		t.Errorf("second snapshot Overrides[hub.test_gate] = %v, %v; want false, true (unaffected by the first mutation)", v, ok)
	}
	if _, ok := second.Overrides["hub.injected"]; ok {
		t.Error("second snapshot must not see a key injected into the first snapshot's map")
	}
}

// TestExperimentsSnapshot_UpdateReplacesOverrides proves the Update write
// path keeps the cached overrides in step with the stored document, the same
// way Refresh does. Before the parsed-overrides cache existed,
// ExperimentsSnapshot parsed state.Value directly on every call, so Update
// could never go stale; this guards the write path the cache added.
func TestExperimentsSnapshot_UpdateReplacesOverrides(t *testing.T) {
	fakeStore := newFakeHubSettingStore()
	fakeStore.seed("experiments", json.RawMessage(`{"overrides":{"hub.test_gate":false}}`))
	ops := NewOperationalSettings(fakeStore, emptyKoanf(), emptyKoanf())
	if _, err := ops.Refresh(context.Background()); err != nil {
		t.Fatalf("Refresh: %v", err)
	}
	rev := ops.ExperimentsSnapshot().Revision

	newRev, err := ops.Update(context.Background(), "experiments",
		json.RawMessage(`{"overrides":{"hub.other":true}}`), "admin@example.com", rev, "managed")
	if err != nil {
		t.Fatalf("Update: %v", err)
	}

	snap := ops.ExperimentsSnapshot()
	if snap.Revision != newRev {
		t.Errorf("Revision = %d, want %d", snap.Revision, newRev)
	}
	assertOverrides(t, snap.Overrides, map[string]bool{"hub.other": true})
}

// TestExperimentsSnapshot_UpdateToEmptyDocClearsOverrides proves Update to an
// empty (but non-nil) overrides document is reflected immediately: the
// previous override is gone, and Overrides is empty rather than nil.
func TestExperimentsSnapshot_UpdateToEmptyDocClearsOverrides(t *testing.T) {
	fakeStore := newFakeHubSettingStore()
	fakeStore.seed("experiments", json.RawMessage(`{"overrides":{"hub.test_gate":false}}`))
	ops := NewOperationalSettings(fakeStore, emptyKoanf(), emptyKoanf())
	if _, err := ops.Refresh(context.Background()); err != nil {
		t.Fatalf("Refresh: %v", err)
	}
	rev := ops.ExperimentsSnapshot().Revision

	if _, err := ops.Update(context.Background(), "experiments", json.RawMessage(`{}`), "admin@example.com", rev, "managed"); err != nil {
		t.Fatalf("Update: %v", err)
	}

	assertOverrides(t, ops.ExperimentsSnapshot().Overrides, map[string]bool{})
}

// TestExperimentsSnapshot_DeleteSectionClearsOverrides proves DeleteSection
// leaves no stale parsed overrides behind: the cache entry, and everything
// it carries (including the parsed overrides), is removed as one unit. A
// snapshot taken right after reports absent with an empty map, and a row
// written afterward is reflected from scratch rather than merged with
// anything the delete should have discarded.
func TestExperimentsSnapshot_DeleteSectionClearsOverrides(t *testing.T) {
	fakeStore := newFakeHubSettingStore()
	fakeStore.seed("experiments", json.RawMessage(`{"overrides":{"hub.test_gate":false}}`))
	ops := NewOperationalSettings(fakeStore, emptyKoanf(), emptyKoanf())
	if _, err := ops.Refresh(context.Background()); err != nil {
		t.Fatalf("Refresh: %v", err)
	}

	if err := ops.DeleteSection(context.Background(), "experiments"); err != nil {
		t.Fatalf("DeleteSection: %v", err)
	}

	snap := ops.ExperimentsSnapshot()
	if snap.Present {
		t.Error("Present = true after DeleteSection, want false")
	}
	assertOverrides(t, snap.Overrides, map[string]bool{})

	fakeStore.seed("experiments", json.RawMessage(`{"overrides":{"hub.other":true}}`))
	if _, err := ops.Refresh(context.Background()); err != nil {
		t.Fatalf("Refresh: %v", err)
	}
	assertOverrides(t, ops.ExperimentsSnapshot().Overrides, map[string]bool{"hub.other": true})
}

func TestReadAuthoritativeExperiments(t *testing.T) {
	tests := []struct {
		name          string
		seed          bool
		raw           string
		wantRevision  int64
		wantMalformed bool
		wantOverrides map[string]bool
	}{
		{"absent row", false, "", 0, false, map[string]bool{}},
		{"valid row", true, `{"overrides":{"hub.test_gate":true}}`, 1, false, map[string]bool{"hub.test_gate": true}},
		{"malformed row", true, `not json`, 1, true, map[string]bool{}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			fakeStore := newFakeHubSettingStore()
			if tt.seed {
				fakeStore.seed("experiments", json.RawMessage(tt.raw))
			}
			ops := NewOperationalSettings(fakeStore, emptyKoanf(), emptyKoanf())
			res := ops.ReadAuthoritativeExperiments(context.Background())
			if res.Err != nil || res.Malformed != tt.wantMalformed || res.Revision != tt.wantRevision {
				t.Fatalf("res = %+v, want revision=%d malformed=%v err=nil", res, tt.wantRevision, tt.wantMalformed)
			}
			assertOverrides(t, res.Overrides, tt.wantOverrides)
		})
	}
}

// overridesMatch reports whether got holds exactly the entries of want. It
// uses the comma-ok form so a key absent from got is never mistaken for a
// present zero-value (false) match: a plain got[k] read cannot distinguish
// "absent" from "present and false".
func overridesMatch(got, want map[string]bool) bool {
	if len(got) != len(want) {
		return false
	}
	for k, v := range want {
		gotVal, ok := got[k]
		if !ok || gotVal != v {
			return false
		}
	}
	return true
}

// TestOverridesMatch_DetectsMissingKeyWantedFalse proves overridesMatch
// fails when got is missing a key that want expects to be false. Same
// length as want, so the length check alone cannot catch this: got is
// missing "hub.test_gate" (wanted false) and has an unrelated key instead.
// A plain got[k] read would return the zero value (false) for the missing
// key, which equals the wanted false and would wrongly report a match.
func TestOverridesMatch_DetectsMissingKeyWantedFalse(t *testing.T) {
	got := map[string]bool{"other.flag": true}
	want := map[string]bool{"hub.test_gate": false}
	if overridesMatch(got, want) {
		t.Fatal("overridesMatch must report false when got is missing a key wanted as false")
	}
}

// assertOverrides checks that got is non-nil and holds exactly the entries
// of want. Every caller in this file expects a non-nil map (absent or
// malformed still means "{}", not nil; ptone/scion#2217), because 1a-ii's
// PUT merges the request onto ReadAuthoritativeExperiments().Overrides and a
// nil map there panics on the first write to a hub with no row.
func assertOverrides(t *testing.T, got, want map[string]bool) {
	t.Helper()
	if got == nil {
		t.Fatalf("Overrides is nil, want non-nil map %v", want)
	}
	if !overridesMatch(got, want) {
		t.Fatalf("Overrides = %v, want %v", got, want)
	}
}

// getFailingHubSettingStore stands in for a DB outage on reads.
type getFailingHubSettingStore struct {
	*fakeHubSettingStore
}

func (f *getFailingHubSettingStore) GetHubSetting(context.Context, string) (*store.HubSetting, error) {
	return nil, errors.New("db unavailable")
}

func TestReadAuthoritativeExperiments_StoreError(t *testing.T) {
	failing := &getFailingHubSettingStore{newFakeHubSettingStore()}
	ops := NewOperationalSettings(failing, emptyKoanf(), emptyKoanf())
	res := ops.ReadAuthoritativeExperiments(context.Background())
	if res.Err == nil {
		t.Fatal("expected a store error to be propagated")
	}
}
