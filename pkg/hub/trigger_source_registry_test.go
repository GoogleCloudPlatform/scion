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
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/GoogleCloudPlatform/scion/pkg/api"
	"github.com/GoogleCloudPlatform/scion/pkg/experiments"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/hubfire"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/trigger"
	triglifecycle "github.com/GoogleCloudPlatform/scion/pkg/hub/trigger/lifecycle"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/trigger/source"
	"github.com/GoogleCloudPlatform/scion/pkg/messaging"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/GoogleCloudPlatform/scion/pkg/triggerrule"
)

func testDummyAuthorizerA(context.Context, *Server, *store.TriggerEvent) (bool, error) {
	return true, nil
}

func testDummyAuthorizerB(context.Context, *Server, *store.TriggerEvent) (bool, error) {
	return false, nil
}

func testDummySettingsHandler(*Server, http.ResponseWriter, *http.Request, string) {}

func testDummyPostEnqueueHookA(context.Context, *Server, *store.TriggerEvent) {}

func testDummyPostEnqueueHookB(context.Context, *Server, *store.TriggerEvent) {}

func TestTriggerSourceHubRegistry_LookupConflictAndTestCleanup(t *testing.T) {
	_, ok := LookupTriggerSourceHub("unregistered-hub-source-kind")
	assert.False(t, ok)

	const kind = "test-hub-registry-kind"
	reg := TriggerSourceHubRegistration{
		Authorizer:      testDummyAuthorizerA,
		PostEnqueueHook: testDummyPostEnqueueHookA,
		SettingsHandler: testDummySettingsHandler,
		Dispatch: &TriggerSourceDispatchHooks{
			DefaultCredentialModeOnAuthoring: "mode_a",
			DefaultCredentialModeAtRuntime:   "mode_a",
		},
	}
	RegisterTestTriggerSourceHub(t, kind, reg)

	got, ok := LookupTriggerSourceHub(kind)
	require.True(t, ok)
	assert.NotNil(t, got.Authorizer)
	assert.NotNil(t, got.PostEnqueueHook)
	assert.NotNil(t, got.SettingsHandler)
	require.NotNil(t, got.Dispatch)
	assert.Equal(t, "mode_a", got.Dispatch.DefaultCredentialModeOnAuthoring)

	// Identical re-registration is a no-op.
	assert.NotPanics(t, func() {
		RegisterTriggerSourceHub(kind, reg)
	})

	// Conflicting authorizer panics.
	conflictAuth := reg
	conflictAuth.Authorizer = testDummyAuthorizerB
	assert.Panics(t, func() {
		RegisterTriggerSourceHub(kind, conflictAuth)
	})

	// Conflicting post-enqueue hook panics.
	conflictPostEnqueue := reg
	conflictPostEnqueue.PostEnqueueHook = testDummyPostEnqueueHookB
	assert.Panics(t, func() {
		RegisterTriggerSourceHub(kind, conflictPostEnqueue)
	})

	// Conflicting dispatch credential mode panics.
	conflictDispatch := reg
	conflictDispatch.Dispatch = &TriggerSourceDispatchHooks{
		DefaultCredentialModeOnAuthoring: "mode_b",
		DefaultCredentialModeAtRuntime:   "mode_a",
	}
	assert.Panics(t, func() {
		RegisterTriggerSourceHub(kind, conflictDispatch)
	})
}

func TestGitHubTriggerSourceRegistration_PreservesBehaviour(t *testing.T) {
	// Idempotent re-registration from registerGitHubTriggerSource must not panic.
	assert.NotPanics(t, registerGitHubTriggerSource)

	policy, ok := trigger.LookupSourceKind(store.TriggerSourceKindGitHub)
	require.True(t, ok)
	assert.Equal(t, experiments.GitHubTriggers, policy.ExperimentName)
	assert.Equal(t, []string{experiments.Triggers, experiments.GitHubTriggers}, policy.RequiredExperiments)
	assert.True(t, policy.RequiresAssociationAuth)
	assert.True(t, policy.MatchesAnySourceID)
	assert.True(t, policy.ReplayProtected)
	assert.True(t, policy.AuthoringSupported)
	assert.Equal(t, store.TriggerSourceKindGitHub, policy.MetricsLabel)
	assert.Equal(t, "GitHub", policy.DisplayName)
	assert.Equal(t, "GitHub App", policy.FrameSourceLabel)
	assert.True(t, policy.AgentCallerSelfTargetOnly)
	assert.Equal(t,
		"GitHub triggers require the hub.github_triggers experiment to be enabled",
		policy.ExperimentDisabledMessage(store.TriggerSourceKindGitHub),
	)

	// Authoring order is deterministic registration order: built-in "webhook",
	// followed by package init order ("chat" in chat_source_registration.go,
	// "github" in github_source_registration.go, then "jira" in
	// jira_source_registration.go). Chat registration does not alter GitHub's
	// policy, ordering relative to webhook, or hooks.
	assert.Equal(t,
		[]string{
			store.TriggerSourceKindWebhook,
			store.TriggerSourceKindChat,
			store.TriggerSourceKindGitHub,
			store.TriggerSourceKindJira,
			store.TriggerSourceKindAgentLifecycle,
			store.TriggerSourceKindUserPresence,
		},
		trigger.SupportedAuthoringSourceKinds(),
	)

	// Metrics labels stay closed and identical.
	assert.Equal(t, store.TriggerSourceKindWebhook, normalizeTriggerSourceKindLabel(store.TriggerSourceKindWebhook))
	assert.Equal(t, store.TriggerSourceKindGitHub, normalizeTriggerSourceKindLabel(store.TriggerSourceKindGitHub))
	assert.Equal(t, triggerMetricLabelOther, normalizeTriggerSourceKindLabel("unknown-provider"))

	// Verified label hook preserves GitHub and webhook behaviour.
	assert.Equal(t,
		messaging.ExternalVerifiedGitHubHMACSHA256Projected,
		verifiedLabelForFireEvent(&hubfire.FireEvent{SourceKind: store.TriggerSourceKindGitHub}),
	)
	assert.Equal(t,
		messaging.ExternalVerifiedScionV1,
		verifiedLabelForFireEvent(&hubfire.FireEvent{
			SourceKind: store.TriggerSourceKindWebhook,
			Attributes: map[string]string{"signature_mode": store.WebhookSignatureModeScionV1},
		}),
	)
	assert.Equal(t,
		messaging.ExternalVerifiedUnverified,
		verifiedLabelForFireEvent(&hubfire.FireEvent{SourceKind: "unknown"}),
	)

	// Dispatch credential-mode defaults and frame label preserve GitHub behaviour.
	assert.Equal(t,
		DispatchAgentGitHubTokenInstallation,
		resolveEffectiveDispatchGitHubToken("", store.TriggerSourceKindGitHub),
	)
	assert.Equal(t,
		DispatchAgentGitHubTokenUserPreferred,
		resolveEffectiveDispatchGitHubToken("", store.TriggerSourceKindWebhook),
	)
	assert.Equal(t,
		"GitHub App",
		buildDispatchFrameContext(store.TriggerSourceKindGitHub, "", "", "ev-1", false).Source,
	)
	assert.Equal(t,
		"",
		buildDispatchFrameContext(store.TriggerSourceKindWebhook, "ep", "", "ev-1", false).Source,
	)

	// Active-trigger limit messages stay identical.
	assert.Contains(t, triggerSourceLimitMessage(triggerDeps{s: &Server{}}, store.TriggerSourceKindGitHub), "GitHub trigger source has reached the maximum")
	assert.Contains(t, triggerSourceLimitMessage(triggerDeps{s: &Server{}}, store.TriggerSourceKindWebhook), "webhook endpoint has reached the maximum")

	// Hub registration populates every expected hook.
	reg, ok := LookupTriggerSourceHub(store.TriggerSourceKindGitHub)
	require.True(t, ok)
	assert.NotNil(t, reg.Authorizer)
	assert.NotNil(t, reg.PostEvalHook)
	assert.NotNil(t, reg.PostEnqueueHook)
	assert.NotNil(t, reg.Authoring)
	assert.NotNil(t, reg.AckComment)
	assert.NotNil(t, reg.Dispatch)
	assert.NotNil(t, reg.Presets)
	assert.NotNil(t, reg.Presets.Catalog)
	assert.NotNil(t, reg.Presets.Compile)
	assert.NotNil(t, reg.SettingsHandler)
}

func TestLifecycleTriggerSourceRegistration_PreservesBehaviour(t *testing.T) {
	assert.NotPanics(t, registerLifecycleTriggerSource)

	policy, ok := trigger.LookupSourceKind(store.TriggerSourceKindAgentLifecycle)
	require.True(t, ok)
	assert.Equal(t, experiments.LifecycleTriggers, policy.ExperimentName)
	assert.Equal(t, []string{experiments.Triggers, experiments.LifecycleTriggers}, policy.RequiredExperiments)
	assert.True(t, policy.RequiresAssociationAuth)
	assert.False(t, policy.MatchesAnySourceID)
	assert.True(t, policy.ReplayProtected)
	assert.True(t, policy.AuthoringSupported)
	assert.Equal(t, store.TriggerSourceKindAgentLifecycle, policy.MetricsLabel)
	assert.Equal(t, "Agent lifecycle", policy.DisplayName)
	assert.Equal(t, "Agent", policy.FrameSourceLabel)
	assert.True(t, policy.AgentCallerSelfTargetOnly)

	reg, ok := LookupTriggerSourceHub(store.TriggerSourceKindAgentLifecycle)
	require.True(t, ok)
	assert.NotNil(t, reg.Authorizer)
	require.NotNil(t, reg.Authoring)
	assert.NotNil(t, reg.Authoring.ValidateCreate)
	assert.NotNil(t, reg.Authoring.AuthorizeCreate)
	assert.NotNil(t, reg.Authoring.ValidateAndAuthorizeUpdate)
	assert.NotNil(t, reg.Authoring.ReauthorizeStored)
	assert.NotNil(t, reg.Authoring.AuthorizeResume)
	assert.NotNil(t, reg.Authoring.SourceLimitMessage)
	assert.NotNil(t, reg.Presets, "agent_lifecycle presets are registered")
}

func TestTriggerSourceEventSink_ValidationErrors(t *testing.T) {
	ctx := context.Background()

	var nilSink *triggerSourceEventSink
	_, err := nilSink.EnqueueForTargets(ctx, source.Event{SourceKind: "custom"}, "sha", nil)
	assert.ErrorIs(t, err, source.ErrUnavailable)

	emptyServerSink := &triggerSourceEventSink{srv: &Server{}}
	_, err = emptyServerSink.EnqueueForTargets(ctx, source.Event{SourceKind: "custom"}, "sha", nil)
	assert.ErrorIs(t, err, source.ErrUnavailable)
}

// TestProjectTriggerSourcesRoutes_GateOffMatchesBaseRouteNotFound verifies O1:
// when no registered trigger-source settings kind is enabled, all paths under
// /trigger-sources (including bare /trigger-sources and unknown kinds like
// /trigger-sources/gitlab) return 404 "route not found", matching base
// requireGitHubTriggers behaviour and avoiding route-existence leaks.
func TestProjectTriggerSourcesRoutes_GateOffMatchesBaseRouteNotFound(t *testing.T) {
	srv := &Server{} // experiments all off
	for _, subPath := range []string{"trigger-sources", "trigger-sources/gitlab", "trigger-sources/github"} {
		t.Run(subPath, func(t *testing.T) {
			rec := httptest.NewRecorder()
			req := httptest.NewRequest(http.MethodGet, "/api/v1/projects/proj-1/"+subPath, nil)
			srv.handleProjectTriggerSourcesRoutes(rec, req, "proj-1", subPath)
			assert.Equal(t, http.StatusNotFound, rec.Code)
			assert.Contains(t, rec.Body.String(), "route not found")
		})
	}
}

type testDisabledPresetCatalog struct{}

func (testDisabledPresetCatalog) List() []source.Preset {
	return []source.Preset{{ID: "disabledsrc.example", Source: "disabledsrc", Version: 1, Title: "Example"}}
}

func (testDisabledPresetCatalog) Compile(source.Preset, map[string]any) (source.CompiledMatch, source.SuggestedAction, error) {
	return source.CompiledMatch{}, source.SuggestedAction{}, nil
}

func testDisabledPresetCompile(string, map[string]any) (any, *TriggerPresetCompileError) {
	return map[string]any{"compiled": true}, nil
}

// TestTriggerPresets_PerKindExperimentGate verifies O3: a registered preset
// provider whose SourceKindPolicy is disabled is omitted from
// GET /api/v1/trigger-presets (both filtered and unfiltered) and returns
// unknown_preset on POST /api/v1/trigger-presets/compile.
func TestTriggerPresets_PerKindExperimentGate(t *testing.T) {
	const disabledKind = "disabledsrc"
	enabled := false
	trigger.RegisterTestSourceKind(t, disabledKind, trigger.SourceKindPolicy{
		Enabled: func(context.Context) bool { return enabled },
	})
	RegisterTestTriggerSourceHub(t, disabledKind, TriggerSourceHubRegistration{
		Presets: &TriggerSourcePresetProvider{
			Catalog: testDisabledPresetCatalog{},
			Compile: testDisabledPresetCompile,
		},
	})

	srv := &Server{} // GitHub triggers off too, so only our test kind's Enabled matters.

	// Disabled: filtered list returns empty array.
	rec := httptest.NewRecorder()
	srv.handleListTriggerPresets(rec, httptest.NewRequest(http.MethodGet, "/api/v1/trigger-presets?source="+disabledKind, nil))
	require.Equal(t, http.StatusOK, rec.Code)
	var listed []source.Preset
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &listed))
	assert.Empty(t, listed)

	// Disabled: unfiltered list skips disabled kind.
	rec = httptest.NewRecorder()
	srv.handleListTriggerPresets(rec, httptest.NewRequest(http.MethodGet, "/api/v1/trigger-presets", nil))
	require.Equal(t, http.StatusOK, rec.Code)
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &listed))
	for _, p := range listed {
		assert.NotEqual(t, disabledKind, p.Source)
	}

	// Disabled: compile returns 400 unknown_preset.
	body := bytes.NewBufferString(`{"preset":"disabledsrc.example"}`)
	rec = httptest.NewRecorder()
	srv.handleCompileTriggerPreset(rec, httptest.NewRequest(http.MethodPost, "/api/v1/trigger-presets/compile", body))
	assert.Equal(t, http.StatusBadRequest, rec.Code)
	assert.Contains(t, rec.Body.String(), "unknown_preset")

	// Enabled: list returns the preset and compile succeeds.
	enabled = true
	rec = httptest.NewRecorder()
	srv.handleListTriggerPresets(rec, httptest.NewRequest(http.MethodGet, "/api/v1/trigger-presets?source="+disabledKind, nil))
	require.Equal(t, http.StatusOK, rec.Code)
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &listed))
	require.Len(t, listed, 1)
	assert.Equal(t, "disabledsrc.example", listed[0].ID)

	body = bytes.NewBufferString(`{"preset":"disabledsrc.example"}`)
	rec = httptest.NewRecorder()
	srv.handleCompileTriggerPreset(rec, httptest.NewRequest(http.MethodPost, "/api/v1/trigger-presets/compile", body))
	assert.Equal(t, http.StatusOK, rec.Code)
	assert.Contains(t, rec.Body.String(), `"compiled":true`)
}

// TestServerTriggerCore_AuthorizeEventSourceFailsClosedWithoutAuthorizer proves
// that a source kind declaring SourceKindPolicy.RequiresAssociationAuth=true
// without a registered hub Authorizer fails closed (returns false, nil), while
// the positive control with RequiresAssociationAuth=false returns (true, nil).
func TestServerTriggerCore_AuthorizeEventSourceFailsClosedWithoutAuthorizer(t *testing.T) {
	ctx := context.Background()
	core := serverTriggerCore{}

	t.Run("RequiresAssociationAuth without hub authorizer fails closed", func(t *testing.T) {
		trigger.RegisterTestSourceKind(t, "x-test", trigger.SourceKindPolicy{
			RequiresAssociationAuth: true,
		})
		allowed, err := core.AuthorizeEventSource(ctx, &store.TriggerEvent{SourceKind: "x-test"})
		require.NoError(t, err)
		assert.False(t, allowed, "source kind with RequiresAssociationAuth=true and no hub Authorizer must fail closed")
	})

	t.Run("without RequiresAssociationAuth allows", func(t *testing.T) {
		trigger.RegisterTestSourceKind(t, "x-test", trigger.SourceKindPolicy{
			RequiresAssociationAuth: false,
		})
		allowed, err := core.AuthorizeEventSource(ctx, &store.TriggerEvent{SourceKind: "x-test"})
		require.NoError(t, err)
		assert.True(t, allowed, "source kind without RequiresAssociationAuth should allow when no Authorizer is registered")
	})
}

func TestLifecycleTriggerSourceAuthorization_FailClosed(t *testing.T) {
	ctx := context.Background()
	srv := &Server{}
	var active []experiments.Experiment
	for _, e := range srv.experimentRegistry().All() {
		if e.Name == experiments.Triggers || e.Name == experiments.LifecycleTriggers {
			e.Default = true
		}
		active = append(active, e)
	}
	reg, err := experiments.NewRegistry(active, nil)
	require.NoError(t, err)
	srv.experiments = reg

	const projID = "11111111-1111-4111-8111-111111111111"
	const otherProjID = "22222222-2222-4222-8222-222222222222"

	t.Run("authorizeLifecycleEventSource fails closed on nil event", func(t *testing.T) {
		allowed, authErr := authorizeLifecycleEventSource(ctx, srv, nil)
		require.NoError(t, authErr)
		assert.False(t, allowed)
	})

	t.Run("authorizeLifecycleEventSource enforces same project", func(t *testing.T) {
		allowed, authErr := authorizeLifecycleEventSource(ctx, srv, &store.TriggerEvent{
			SourceKind: store.TriggerSourceKindAgentLifecycle,
			ProjectID:  "",
			SourceID:   "",
		})
		require.NoError(t, authErr)
		assert.False(t, allowed)

		allowed, authErr = authorizeLifecycleEventSource(ctx, srv, &store.TriggerEvent{
			SourceKind: store.TriggerSourceKindAgentLifecycle,
			ProjectID:  projID,
			SourceID:   otherProjID,
		})
		require.NoError(t, authErr)
		assert.False(t, allowed)

		allowed, authErr = authorizeLifecycleEventSource(ctx, srv, &store.TriggerEvent{
			SourceKind: store.TriggerSourceKindAgentLifecycle,
			ProjectID:  projID,
			SourceID:   projID,
		})
		require.NoError(t, authErr)
		assert.True(t, allowed)
	})

	t.Run("authorizeLifecycleTriggerSource rejects empty projectID", func(t *testing.T) {
		for _, badProj := range []string{"", "   "} {
			rec := httptest.NewRecorder()
			resolved, ok := authorizeLifecycleTriggerSource(rec, srv, badProj, "")
			assert.False(t, ok)
			assert.Empty(t, resolved)
			assert.Equal(t, http.StatusBadRequest, rec.Code)
			assert.Contains(t, rec.Body.String(), "project is required for agent_lifecycle triggers")
		}
	})

	t.Run("reauthorizeLifecycleTriggerStored rejects nil or empty stored source_id", func(t *testing.T) {
		req := httptest.NewRequest(http.MethodPatch, "/api/v1/projects/"+projID+"/triggers/t1", nil)
		for _, tc := range []struct {
			name string
			tr   *store.Trigger
		}{
			{name: "nil trigger", tr: nil},
			{name: "empty source_id", tr: &store.Trigger{SourceID: ""}},
			{name: "whitespace source_id", tr: &store.Trigger{SourceID: "   "}},
		} {
			t.Run(tc.name, func(t *testing.T) {
				rec := httptest.NewRecorder()
				assert.False(t, reauthorizeLifecycleTriggerStored(rec, req, srv, projID, tc.tr))
				assert.Equal(t, http.StatusBadRequest, rec.Code)
				assert.Contains(t, rec.Body.String(), "source.id for agent_lifecycle triggers must match the project ID")
			})
		}

		rec := httptest.NewRecorder()
		assert.True(t, reauthorizeLifecycleTriggerStored(rec, req, srv, projID, &store.Trigger{SourceID: projID}))
	})

	t.Run("authorizeLifecycleTriggerResume rejects nil or empty stored source_id", func(t *testing.T) {
		req := httptest.NewRequest(http.MethodPost, "/api/v1/projects/"+projID+"/triggers/t1/resume", nil)
		for _, tc := range []struct {
			name string
			tr   *store.Trigger
		}{
			{name: "nil trigger", tr: nil},
			{name: "empty source_id", tr: &store.Trigger{SourceID: ""}},
			{name: "whitespace source_id", tr: &store.Trigger{SourceID: "   "}},
		} {
			t.Run(tc.name, func(t *testing.T) {
				rec := httptest.NewRecorder()
				assert.False(t, authorizeLifecycleTriggerResume(rec, req, srv, projID, tc.tr))
				assert.Equal(t, http.StatusBadRequest, rec.Code)
				assert.Contains(t, rec.Body.String(), "source.id for agent_lifecycle triggers must match the project ID")
			})
		}

		rec := httptest.NewRecorder()
		assert.True(t, authorizeLifecycleTriggerResume(rec, req, srv, projID, &store.Trigger{SourceID: projID}))
	})
}

func TestLifecycleTriggerSourceRegistration_Presets(t *testing.T) {
	reg, ok := LookupTriggerSourceHub(store.TriggerSourceKindAgentLifecycle)
	require.True(t, ok, "agent_lifecycle hub registration must exist")
	require.NotNil(t, reg.Presets, "agent_lifecycle must register a PresetProvider")
	require.NotNil(t, reg.Presets.Catalog)
	require.NotNil(t, reg.Presets.Compile)

	// C1: pin triglifecycle.IsValidAgentSlug and MaxAgentSlugBytes against
	// pkg/api.Slugify and pkg/api.MaxSlugLength so the leaf validator never
	// drifts from canonical agent slug validation.
	assert.Equal(t, api.MaxSlugLength, triglifecycle.MaxAgentSlugBytes)
	slugCorpus := []string{
		"",
		"a",
		"0",
		"worker-1",
		"lead-dev-01",
		strings.Repeat("a", api.MaxSlugLength),
		strings.Repeat("a", api.MaxSlugLength+1),
		"Worker-1",
		"worker_1",
		"worker.1",
		"worker--1",
		"-worker",
		"worker-",
		"worker 1",
		"café",
		"a\nb",
	}
	for _, s := range slugCorpus {
		wantCanonical := s != "" && len(s) <= api.MaxSlugLength && api.Slugify(s) == s
		assert.Equal(t, wantCanonical, triglifecycle.IsValidAgentSlug(s), "slug parity mismatch for %q", s)
	}

	// Verify every registered preset compiles and its emitted CEL parses cleanly
	// in the real triggerrule engine.
	eng, cel, err := newRuleEngine()
	require.NoError(t, err)
	srv := &Server{rules: eng, celDialect: cel}
	require.NoError(t, srv.registerSystemOneRules())
	require.NoError(t, srv.registerTriggerRules())
	rules := srv.triggerRules

	catalog := reg.Presets.Catalog.List()
	require.Len(t, catalog, 3)
	for _, p := range catalog {
		for _, fields := range []map[string]any{
			nil,
			{"agent_slug": "worker-1"},
			{"label": "team=triggers"},
			{"agent_slug": "worker-1", "label": `note=a"b\c`},
		} {
			raw, cErr := reg.Presets.Compile(p.ID, fields)
			require.Nil(t, cErr, "preset=%s fields=%v", p.ID, fields)
			compiled, isCompiled := raw.(*triglifecycle.CompiledPreset)
			require.True(t, isCompiled)
			require.Len(t, compiled.Match.Rules, 1)
			vErr := rules.CompileMatch(context.Background(), triggerrule.Rule{
				Dialect: compiled.Match.Rules[0].Dialect,
				Expr:    compiled.Match.Rules[0].Expr,
			})
			require.NoError(t, vErr, "preset=%s expr=%q", p.ID, compiled.Match.Rules[0].Expr)
		}
	}
}

func TestUserPresenceTriggerSourceRegistration_PolicyAndHooks(t *testing.T) {
	assert.NotPanics(t, registerUserPresenceTriggerSource)

	policy, ok := trigger.LookupSourceKind(store.TriggerSourceKindUserPresence)
	require.True(t, ok)
	assert.Equal(t, experiments.PresenceTriggers, policy.ExperimentName)
	assert.Equal(t, []string{experiments.Triggers, experiments.UserPresence, experiments.PresenceTriggers}, policy.RequiredExperiments)
	assert.True(t, policy.RequiresAssociationAuth)
	assert.True(t, policy.AlwaysCheckRecordedAuthority)
	assert.False(t, policy.MatchesAnySourceID)
	assert.False(t, policy.ReplayProtected)
	assert.True(t, policy.AuthoringSupported)
	assert.True(t, policy.AgentCallerSelfTargetOnly)
	assert.True(t, policy.NonDispatchMessageOnly)
	assert.True(t, policy.HideStoredEvents)
	assert.Equal(t, store.TriggerSourceKindUserPresence, policy.MetricsLabel)
	assert.Equal(t, "User presence", policy.DisplayName)
	assert.Equal(t,
		"User presence triggers require the hub.presence_triggers experiment to be enabled",
		policy.ExperimentDisabledMessage(store.TriggerSourceKindUserPresence),
	)

	reg, ok := LookupTriggerSourceHub(store.TriggerSourceKindUserPresence)
	require.True(t, ok)
	assert.NotNil(t, reg.Authorizer)
	assert.NotNil(t, reg.RecordedAuthorityChecker)
	require.NotNil(t, reg.Authoring)
	assert.NotNil(t, reg.Authoring.ValidateCreate)
	assert.NotNil(t, reg.Authoring.AuthorizeCreate)
	assert.NotNil(t, reg.Authoring.ValidateAndAuthorizeUpdate)
	assert.NotNil(t, reg.Authoring.ReauthorizeStored)
	assert.NotNil(t, reg.Authoring.ValidateSourceChangeWithoutActions)
	assert.NotNil(t, reg.Authoring.AuthorizeResume)
	assert.NotNil(t, reg.Authoring.SourceLimitMessage)
}

type testDummyTesterA struct{}

func (testDummyTesterA) Samples(context.Context, source.Instance) ([]source.Sample, error) {
	return nil, nil
}
func (testDummyTesterA) Synthesize(context.Context, source.Instance, source.Sample) (*hubfire.FireEvent, error) {
	return &hubfire.FireEvent{}, nil
}
func (testDummyTesterA) Live(source.Instance) bool { return false }

type testDummyTesterB struct{}

func (testDummyTesterB) Samples(context.Context, source.Instance) ([]source.Sample, error) {
	return nil, nil
}
func (testDummyTesterB) Synthesize(context.Context, source.Instance, source.Sample) (*hubfire.FireEvent, error) {
	return &hubfire.FireEvent{}, nil
}
func (testDummyTesterB) Live(source.Instance) bool { return false }

func testDummyResolveInstanceA(context.Context, *Server, store.Store, string, string) (source.Instance, *TriggerSourceSimulateError, error) {
	return source.Instance{}, nil, nil
}

func testDummyResolveInstanceB(context.Context, *Server, store.Store, string, string) (source.Instance, *TriggerSourceSimulateError, error) {
	return source.Instance{}, nil, nil
}

func testDummyMapErrorA(error) *TriggerSourceSimulateError {
	return &TriggerSourceSimulateError{Status: http.StatusBadRequest, Code: ErrCodeValidationError, Message: "a"}
}

func testDummyMapErrorB(error) *TriggerSourceSimulateError {
	return &TriggerSourceSimulateError{Status: http.StatusBadRequest, Code: ErrCodeValidationError, Message: "b"}
}

func TestRegisterTriggerSourceHub_TesterCompletenessAndEquality(t *testing.T) {
	// R2: complete-or-absent invariant — panic if reg.Tester != nil and any of
	// Tester, ResolveInstance, or MapError is nil.
	incompleteCases := []struct {
		name     string
		provider *TriggerSourceTesterProvider
	}{
		{
			name: "nil Tester",
			provider: &TriggerSourceTesterProvider{
				ResolveInstance: testDummyResolveInstanceA,
				MapError:        testDummyMapErrorA,
			},
		},
		{
			name: "nil ResolveInstance",
			provider: &TriggerSourceTesterProvider{
				Tester:   testDummyTesterA{},
				MapError: testDummyMapErrorA,
			},
		},
		{
			name: "nil MapError",
			provider: &TriggerSourceTesterProvider{
				Tester:          testDummyTesterA{},
				ResolveInstance: testDummyResolveInstanceA,
			},
		},
	}
	for _, tc := range incompleteCases {
		t.Run("incomplete/"+tc.name, func(t *testing.T) {
			assert.Panics(t, func() {
				RegisterTriggerSourceHub("incomplete-tester-"+tc.name, TriggerSourceHubRegistration{
					Tester: tc.provider,
				})
			})
		})
	}

	const kind = "test-hub-tester-equality-kind"
	base := TriggerSourceHubRegistration{
		Tester: &TriggerSourceTesterProvider{
			Tester:          testDummyTesterA{},
			ResolveInstance: testDummyResolveInstanceA,
			MapError:        testDummyMapErrorA,
		},
	}
	RegisterTestTriggerSourceHub(t, kind, base)

	// Identical re-registration is a no-op.
	assert.NotPanics(t, func() {
		RegisterTriggerSourceHub(kind, base)
	})

	// Conflicting Tester dynamic type panics.
	conflictTester := TriggerSourceHubRegistration{
		Tester: &TriggerSourceTesterProvider{
			Tester:          testDummyTesterB{},
			ResolveInstance: testDummyResolveInstanceA,
			MapError:        testDummyMapErrorA,
		},
	}
	assert.Panics(t, func() {
		RegisterTriggerSourceHub(kind, conflictTester)
	})

	// Conflicting ResolveInstance panics.
	conflictResolve := TriggerSourceHubRegistration{
		Tester: &TriggerSourceTesterProvider{
			Tester:          testDummyTesterA{},
			ResolveInstance: testDummyResolveInstanceB,
			MapError:        testDummyMapErrorA,
		},
	}
	assert.Panics(t, func() {
		RegisterTriggerSourceHub(kind, conflictResolve)
	})

	// Conflicting MapError panics.
	conflictMapErr := TriggerSourceHubRegistration{
		Tester: &TriggerSourceTesterProvider{
			Tester:          testDummyTesterA{},
			ResolveInstance: testDummyResolveInstanceA,
			MapError:        testDummyMapErrorB,
		},
	}
	assert.Panics(t, func() {
		RegisterTriggerSourceHub(kind, conflictMapErr)
	})
}
