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
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/GoogleCloudPlatform/scion/pkg/experiments"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/hubfire"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/trigger"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/trigger/source"
	"github.com/GoogleCloudPlatform/scion/pkg/messaging"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/GoogleCloudPlatform/scion/pkg/triggertemplate"
)

func TestJiraTriggerSourceRegistration(t *testing.T) {
	// Idempotent re-registration from registerJiraTriggerSource must not panic.
	assert.NotPanics(t, registerJiraTriggerSource)

	policy, ok := trigger.LookupSourceKind(store.TriggerSourceKindJira)
	require.True(t, ok)
	assert.Equal(t, experiments.JiraTriggers, policy.ExperimentName)
	assert.Equal(t,
		[]string{experiments.Triggers, experiments.JiraIntegration, experiments.JiraTriggers},
		policy.RequiredExperiments,
	)
	assert.True(t, policy.RequiresAssociationAuth)
	assert.True(t, policy.MatchesAnySourceID)
	assert.True(t, policy.ReplayProtected)
	assert.True(t, policy.AuthoringSupported)
	assert.Equal(t, store.TriggerSourceKindJira, policy.MetricsLabel)
	assert.Equal(t, "Jira", policy.DisplayName)
	assert.Equal(t, "Jira Cloud", policy.FrameSourceLabel)
	assert.True(t, policy.AgentCallerSelfTargetOnly)
	assert.Equal(t,
		"Jira triggers require the hub.jira_triggers experiment to be enabled",
		policy.ExperimentDisabledMessage(store.TriggerSourceKindJira),
	)

	// OTel closed-set metrics label.
	assert.Equal(t, store.TriggerSourceKindJira, normalizeTriggerSourceKindLabel(store.TriggerSourceKindJira))

	// Verified label hook.
	assert.Equal(t,
		messaging.ExternalVerifiedJiraHMACSHA256,
		verifiedLabelForFireEvent(&hubfire.FireEvent{SourceKind: store.TriggerSourceKindJira}),
	)

	// Dispatch prompt frame label.
	assert.Equal(t,
		"Jira Cloud",
		buildDispatchFrameContext(store.TriggerSourceKindJira, "", "", "ev-1", false).Source,
	)

	// Active-trigger limit message.
	assert.Contains(t, triggerSourceLimitMessage(triggerDeps{s: &Server{}}, store.TriggerSourceKindJira), "Jira trigger source has reached the maximum")

	// Hub registration populates only the expected Jira hooks.
	reg, ok := LookupTriggerSourceHub(store.TriggerSourceKindJira)
	require.True(t, ok)
	assert.NotNil(t, reg.Authorizer)
	assert.Nil(t, reg.PostEvalHook)
	require.NotNil(t, reg.Authoring)
	assert.NotNil(t, reg.Authoring.ValidateCreate)
	assert.NotNil(t, reg.Authoring.AuthorizeCreate)
	assert.NotNil(t, reg.Authoring.ValidateAndAuthorizeUpdate)
	assert.NotNil(t, reg.Authoring.ReauthorizeStored)
	assert.Nil(t, reg.Authoring.ValidateSourceChangeWithoutActions)
	assert.NotNil(t, reg.Authoring.AuthorizeResume)
	assert.NotNil(t, reg.Authoring.SourceLimitMessage)
	assert.Nil(t, reg.AckComment)
	assert.Nil(t, reg.Dispatch)
	require.NotNil(t, reg.Presets)
	assert.NotNil(t, reg.Presets.Catalog)
	assert.NotNil(t, reg.Presets.Compile)
	assert.NotNil(t, reg.Presets.ResolveFields)
	require.NotNil(t, reg.Tester)
	assert.NotNil(t, reg.Tester.Tester)
	assert.NotNil(t, reg.Tester.ResolveInstance)
	assert.NotNil(t, reg.Tester.MapError)
	assert.NotNil(t, reg.SettingsHandler)
}

func testAckParsePayload(*DispatchAgentAckComment) (*triggertemplate.Template, error) {
	return nil, nil
}

func testAckAuthorizeAuthoring(http.ResponseWriter, *http.Request, *Server, string) bool {
	return true
}

func testAckAfterRecord(*Server, hubfire.FireRequest, *dispatchAgentAuthorized, *store.Agent) func(context.Context) {
	return nil
}

func TestRegisterTriggerSourceHub_PanicsOnIncompleteAckComment(t *testing.T) {
	cases := []struct {
		name string
		hook *TriggerSourceAckCommentHook
	}{
		{
			name: "nil ParsePayload",
			hook: &TriggerSourceAckCommentHook{
				AuthorizeAuthoring: testAckAuthorizeAuthoring,
				AfterRecord:        testAckAfterRecord,
			},
		},
		{
			name: "nil AuthorizeAuthoring",
			hook: &TriggerSourceAckCommentHook{
				ParsePayload: testAckParsePayload,
				AfterRecord:  testAckAfterRecord,
			},
		},
		{
			name: "nil AfterRecord",
			hook: &TriggerSourceAckCommentHook{
				ParsePayload:       testAckParsePayload,
				AuthorizeAuthoring: testAckAuthorizeAuthoring,
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			assert.Panics(t, func() {
				RegisterTriggerSourceHub("incomplete-ack-"+tc.name, TriggerSourceHubRegistration{
					AckComment: tc.hook,
				})
			})
		})
	}
}

func TestMissingSourceKindPolicy_FailsClosedInSettingsAndPresets(t *testing.T) {
	const orphanKind = "orphan-no-policy"
	RegisterTestTriggerSourceHub(t, orphanKind, TriggerSourceHubRegistration{
		SettingsHandler: testDummySettingsHandler,
		Presets: &TriggerSourcePresetProvider{
			Catalog: testOrphanPresetCatalog{},
			Compile: testOrphanPresetCompile,
		},
	})

	srv := &Server{}

	// Settings & Presets: orphan kind without a SourceKindPolicy must not count as enabled.
	assert.False(t, srv.anyTriggerSourceSettingsEnabled(context.Background()))
	assert.False(t, srv.anyTriggerSourcePresetsEnabled(context.Background()))
	rec := httptest.NewRecorder()
	srv.handleProjectTriggerSourcesRoutes(rec, httptest.NewRequest(http.MethodGet, "/api/v1/projects/p1/trigger-sources/"+orphanKind, nil), "p1", "trigger-sources/"+orphanKind)
	assert.Equal(t, http.StatusNotFound, rec.Code)

	// Presets list (filtered and unfiltered) must omit a kind with no SourceKindPolicy.
	rec = httptest.NewRecorder()
	srv.handleListTriggerPresets(rec, httptest.NewRequest(http.MethodGet, "/api/v1/trigger-presets?source="+orphanKind, nil))
	require.Equal(t, http.StatusOK, rec.Code)
	var listed []source.Preset
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &listed))
	assert.Empty(t, listed)

	rec = httptest.NewRecorder()
	srv.handleListTriggerPresets(rec, httptest.NewRequest(http.MethodGet, "/api/v1/trigger-presets", nil))
	require.Equal(t, http.StatusOK, rec.Code)
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &listed))
	for _, p := range listed {
		assert.NotEqual(t, orphanKind, p.Source)
	}

	// Presets compile must reject a kind with no SourceKindPolicy.
	rec = httptest.NewRecorder()
	srv.handleCompileTriggerPreset(rec, httptest.NewRequest(http.MethodPost, "/api/v1/trigger-presets/compile", bytes.NewBufferString(`{"preset":"orphan-no-policy.example"}`)))
	assert.Equal(t, http.StatusBadRequest, rec.Code)
	assert.Contains(t, rec.Body.String(), "unknown_preset")
}

type testOrphanPresetCatalog struct{}

func (testOrphanPresetCatalog) List() []source.Preset {
	return []source.Preset{{ID: "orphan-no-policy.example", Source: "orphan-no-policy", Version: 1, Title: "Orphan"}}
}

func (testOrphanPresetCatalog) Compile(source.Preset, map[string]any) (source.CompiledMatch, source.SuggestedAction, error) {
	return source.CompiledMatch{}, source.SuggestedAction{}, nil
}

func testOrphanPresetCompile(string, map[string]any) (any, *TriggerPresetCompileError) {
	return map[string]any{"compiled": true}, nil
}

// TestProjectTriggerSourcesRoutes_404Branches pins both 404 branches for
// /api/v1/projects/{id}/trigger-sources/{kind}:
//  1. When no settings kind is enabled, all paths return 404 "route not found".
//  2. When at least one settings kind is enabled (e.g. GitHub on, Jira off),
//     a disabled registered kind (jira) and an unknown kind (gitlab) return the
//     exact same 404 body ("Trigger source not found").
func TestProjectTriggerSourcesRoutes_404Branches(t *testing.T) {
	t.Run("no settings kind enabled returns route not found", func(t *testing.T) {
		srv := &Server{}
		for _, subPath := range []string{"trigger-sources/jira", "trigger-sources/github", "trigger-sources/gitlab"} {
			rec := httptest.NewRecorder()
			req := httptest.NewRequest(http.MethodGet, "/api/v1/projects/p1/"+subPath, nil)
			srv.handleProjectTriggerSourcesRoutes(rec, req, "p1", subPath)
			assert.Equal(t, http.StatusNotFound, rec.Code)
			assert.Contains(t, rec.Body.String(), "route not found")
		}
	})

	t.Run("one settings kind enabled makes disabled kind indistinguishable from unknown kind", func(t *testing.T) {
		srv := &Server{}
		fakeStore := newFakeHubSettingStore()
		fakeStore.seed("experiments", json.RawMessage(`{"overrides":{"hub.triggers":true,"hub.github_triggers":true}}`))
		ops := NewOperationalSettings(fakeStore, emptyKoanf(), emptyKoanf())
		_, err := ops.Refresh(context.Background())
		require.NoError(t, err)
		srv.SetOperationalSettings(ops)

		recDisabled := httptest.NewRecorder()
		srv.handleProjectTriggerSourcesRoutes(recDisabled, httptest.NewRequest(http.MethodGet, "/api/v1/projects/p1/trigger-sources/jira", nil), "p1", "trigger-sources/jira")

		recUnknown := httptest.NewRecorder()
		srv.handleProjectTriggerSourcesRoutes(recUnknown, httptest.NewRequest(http.MethodGet, "/api/v1/projects/p1/trigger-sources/gitlab", nil), "p1", "trigger-sources/gitlab")

		assert.Equal(t, http.StatusNotFound, recDisabled.Code)
		assert.Equal(t, http.StatusNotFound, recUnknown.Code)
		assert.Equal(t, recUnknown.Body.String(), recDisabled.Body.String(),
			"disabled kind 404 body must match unknown kind 404 body")
		assert.Contains(t, recDisabled.Body.String(), "Trigger source not found")
	})
}

func TestIsJiraBindingEligibleForTriggers(t *testing.T) {
	okLink := &store.JiraProjectLink{
		ProjectID:        "proj-1",
		ServiceAccountID: "asa-1",
		TriggersEnabled:  true,
	}
	okASA := &store.JiraServiceAccount{
		ID:     "asa-1",
		Status: store.JiraServiceAccountStatus{State: store.JiraASAStateOK},
	}
	okBinding := store.JiraProjectBinding{
		ProjectID:                "proj-1",
		CloudID:                  "cloud-1",
		JiraProjectID:            "10001",
		JiraProjectKey:           "ENG",
		VerifiedServiceAccountID: "asa-1",
	}

	assert.True(t, isJiraBindingEligibleForTriggers(okBinding, okLink, okASA, "cloud-1"))

	// Empty currentCloudID -> false.
	assert.False(t, isJiraBindingEligibleForTriggers(okBinding, okLink, okASA, ""))

	// Nil link or triggers disabled -> false.
	assert.False(t, isJiraBindingEligibleForTriggers(okBinding, nil, okASA, "cloud-1"))
	disabledLink := *okLink
	disabledLink.TriggersEnabled = false
	assert.False(t, isJiraBindingEligibleForTriggers(okBinding, &disabledLink, okASA, "cloud-1"))

	// Nil ASA or non-ok ASA -> false.
	assert.False(t, isJiraBindingEligibleForTriggers(okBinding, okLink, nil, "cloud-1"))
	failedASA := *okASA
	failedASA.Status.State = store.JiraASAStateAuthFailed
	assert.False(t, isJiraBindingEligibleForTriggers(okBinding, okLink, &failedASA, "cloud-1"))
	unverifiedASA := *okASA
	unverifiedASA.Status.State = store.JiraASAStateUnverified
	assert.False(t, isJiraBindingEligibleForTriggers(okBinding, okLink, &unverifiedASA, "cloud-1"))

	// Derived site_mismatch (binding.CloudID != currentCloudID) -> false.
	assert.False(t, isJiraBindingEligibleForTriggers(okBinding, okLink, okASA, "cloud-2"))

	// Derived reproof_required (binding.VerifiedServiceAccountID != link.ServiceAccountID) -> false.
	reproofBinding := okBinding
	reproofBinding.VerifiedServiceAccountID = "asa-other"
	assert.False(t, isJiraBindingEligibleForTriggers(reproofBinding, okLink, okASA, "cloud-1"))

	// Derived proof_failed (binding.LastErrorCode != "") -> false.
	errBinding := okBinding
	errBinding.LastErrorCode = "jira_project_not_visible"
	assert.False(t, isJiraBindingEligibleForTriggers(errBinding, okLink, okASA, "cloud-1"))
}
