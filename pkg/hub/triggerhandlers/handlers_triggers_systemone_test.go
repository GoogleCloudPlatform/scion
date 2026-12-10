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

//go:build !no_sqlite

package triggerhandlers

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/GoogleCloudPlatform/scion/pkg/experiments"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/apierr"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/internal/hubtestutil"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/internal/principal"
	"github.com/GoogleCloudPlatform/scion/pkg/ruleengine"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/GoogleCloudPlatform/scion/pkg/systemone"
	"github.com/GoogleCloudPlatform/scion/pkg/triggerrule"
)

func TestTriggerAuthoring_SystemOneD1AllowlistAndD2AgentExclusion(t *testing.T) {
	f := setupTriggersTestFixture(t)
	ctx := context.Background()

	ep := f.seedWebhookEndpoint(t, f.ownerAuth, "so-auth-ep")

	// Create an enabled System One instance in the hub store.
	now := time.Now().UTC()
	inst := &store.SystemOneInstance{
		ID:        hubtestutil.TID("so-inst-1"),
		Name:      "hub-judge",
		Adapter:   "typesafe",
		Model:     "jev-v1",
		Endpoint:  "https://judge.example.com",
		Auth:      store.SystemOneInstanceAuth{Kind: "api_key"},
		Enabled:   true,
		Revision:  1,
		CreatedAt: now,
		UpdatedAt: now,
	}
	require.NoError(t, f.store.CreateSystemOneInstance(ctx, inst))

	soExpr := `{"inputs":["event.subject"],"spec":{"version":1,"binding":{"instance":"hub-judge"},"questions":[{"id":"q1","type":"binary","instructions":"Is this urgent?"}],"output":{"question":"q1"}}}`

	// 1. With hub.system_one OFF: authoring a system_one element is refused (400 invalid_rule, unknown_dialect).
	recOff := f.doTrigger(t, f.ownerAuth, "", http.MethodPost, CreateTriggerRequest{
		Name:   "so-exp-off",
		Source: TriggerSourceSpec{Kind: store.TriggerSourceKindWebhook, ID: ep.ID},
		Match: &TriggerMatchSpec{
			Rules: []TriggerMatchRuleSpec{
				{Dialect: "cel", Expr: `event.type == "webhook.received"`},
				{Dialect: "system_one", Expr: soExpr},
			},
		},
		Action: TriggerActionSpec{Type: "message", AgentID: f.targetAgent.ID, Message: "hi"},
	})
	require.Equal(t, http.StatusBadRequest, recOff.Code, recOff.Body.String())
	ebOff := decodeTriggerRuleError(t, recOff)
	assert.Equal(t, apierr.ErrCodeInvalidRule, ebOff.Code)
	assert.Equal(t, ruleengine.ReasonUnknownDialect, ebOff.Details["reason"])

	// Enable hub.system_one experiment.
	f.deps.experiments[experiments.SystemOne] = true

	// 2. D1: Project instance allowlist is EMPTY by default -> 400 invalid_rule (binding error).
	recNoAllow := f.doTrigger(t, f.ownerAuth, "", http.MethodPost, CreateTriggerRequest{
		Name:   "so-not-allowlisted",
		Source: TriggerSourceSpec{Kind: store.TriggerSourceKindWebhook, ID: ep.ID},
		Match: &TriggerMatchSpec{
			Rules: []TriggerMatchRuleSpec{
				{Dialect: "system_one", Expr: soExpr},
			},
		},
		Action: TriggerActionSpec{Type: "message", AgentID: f.targetAgent.ID, Message: "hi"},
	})
	require.Equal(t, http.StatusBadRequest, recNoAllow.Code, recNoAllow.Body.String())
	ebNoAllow := decodeTriggerRuleError(t, recNoAllow)
	assert.Equal(t, apierr.ErrCodeInvalidRule, ebNoAllow.Code)
	assert.Equal(t, "binding", ebNoAllow.Details["category"])

	// Opt the project into "hub-judge" (D1 explicit opt-in).
	_, _, err := f.store.SetProjectSystemOneInstances(ctx, f.projectID, []string{"hub-judge"})
	require.NoError(t, err)

	// 3. D2: Agent caller may NOT author System One elements -> 400 invalid_rule {reason: agent_not_allowed}.
	recAgentSO := f.doTrigger(t, f.agentAAuth, "", http.MethodPost, CreateTriggerRequest{
		Name:   "so-agent-denied",
		Source: TriggerSourceSpec{Kind: store.TriggerSourceKindWebhook, ID: ep.ID},
		Match: &TriggerMatchSpec{
			Rules: []TriggerMatchRuleSpec{
				{Dialect: "cel", Expr: `event.type == "webhook.received"`},
				{Dialect: "system_one", Expr: soExpr},
			},
		},
		Action: TriggerActionSpec{Type: "message", AgentID: f.agentA.ID, Message: "hi"},
	})
	require.Equal(t, http.StatusBadRequest, recAgentSO.Code, recAgentSO.Body.String())
	ebAgent := decodeTriggerRuleError(t, recAgentSO)
	assert.Equal(t, apierr.ErrCodeInvalidRule, ebAgent.Code)
	assert.Equal(t, "agent_not_allowed", ebAgent.Details["reason"])

	// 3b. O3: Legacy scalar match.dialect: "system_one" is also refused for agent callers.
	recAgentLegacySO := f.doTrigger(t, f.agentAAuth, "", http.MethodPost, CreateTriggerRequest{
		Name:   "so-agent-denied-legacy-scalar",
		Source: TriggerSourceSpec{Kind: store.TriggerSourceKindWebhook, ID: ep.ID},
		Match: &TriggerMatchSpec{
			Dialect: "system_one",
			Expr:    soExpr,
		},
		Action: TriggerActionSpec{Type: "message", AgentID: f.agentA.ID, Message: "hi"},
	})
	require.Equal(t, http.StatusBadRequest, recAgentLegacySO.Code, recAgentLegacySO.Body.String())
	ebAgentLegacy := decodeTriggerRuleError(t, recAgentLegacySO)
	assert.Equal(t, apierr.ErrCodeInvalidRule, ebAgentLegacy.Code)
	assert.Equal(t, "agent_not_allowed", ebAgentLegacy.Details["reason"])

	// 4. User caller with allowlisted instance succeeds (201 Created).
	recOK := f.doTrigger(t, f.ownerAuth, "", http.MethodPost, CreateTriggerRequest{
		Name:   "so-owner-ok",
		Source: TriggerSourceSpec{Kind: store.TriggerSourceKindWebhook, ID: ep.ID},
		Match: &TriggerMatchSpec{
			Rules: []TriggerMatchRuleSpec{
				{Dialect: "cel", Expr: `event.type == "webhook.received"`},
				{Dialect: "system_one", Expr: soExpr},
			},
		},
		Action: TriggerActionSpec{Type: "message", AgentID: f.targetAgent.ID, Message: "hi"},
	})
	require.Equal(t, http.StatusCreated, recOK.Code, recOK.Body.String())

	// 4b. R4: Malformed / non-dotted payload_paths (e.g. RFC 6901 "/pull_request/title")
	// are refused at authoring (400 invalid_rule, category: input) so they never silently
	// narrow to "{}".
	badPathExpr := `{"inputs":["event.payload"],"payload_paths":["/pull_request/title"],"spec":{"version":1,"binding":{"instance":"hub-judge"},"questions":[{"id":"q1","type":"binary","instructions":"Is this urgent?"}],"output":{"question":"q1"}}}`
	recBadPath := f.doTrigger(t, f.ownerAuth, "", http.MethodPost, CreateTriggerRequest{
		Name:   "so-bad-payload-path",
		Source: TriggerSourceSpec{Kind: store.TriggerSourceKindWebhook, ID: ep.ID},
		Match: &TriggerMatchSpec{
			Rules: []TriggerMatchRuleSpec{
				{Dialect: "system_one", Expr: badPathExpr},
			},
		},
		Action: TriggerActionSpec{Type: "message", AgentID: f.targetAgent.ID, Message: "hi"},
	})
	require.Equal(t, http.StatusBadRequest, recBadPath.Code, recBadPath.Body.String())
	ebBadPath := decodeTriggerRuleError(t, recBadPath)
	assert.Equal(t, apierr.ErrCodeInvalidRule, ebBadPath.Code)
	assert.Equal(t, "input", ebBadPath.Details["category"])

	// 5. Removing the instance from the project allowlist refuses subsequent resume (400 invalid_rule).
	var created TriggerResponse
	require.NoError(t, json.Unmarshal(recOK.Body.Bytes(), &created))
	_, _, err = f.store.SetProjectSystemOneInstances(ctx, f.projectID, nil)
	require.NoError(t, err)
	pauseRec := f.doTrigger(t, f.ownerAuth, created.ID+"/pause", http.MethodPost, nil)
	require.Equal(t, http.StatusOK, pauseRec.Code, pauseRec.Body.String())

	resumeRec := f.doTrigger(t, f.ownerAuth, created.ID+"/resume", http.MethodPost, nil)
	require.Equal(t, http.StatusBadRequest, resumeRec.Code, resumeRec.Body.String())
	ebResume := decodeTriggerRuleError(t, resumeRec)
	assert.Equal(t, apierr.ErrCodeInvalidRule, ebResume.Code)
	assert.Equal(t, "binding", ebResume.Details["category"])
}

// TestTriggerDialects_AdmittedMatchesSystemOneAuthoring verifies the DIAL
// contract (ptone/scion#9930): GET /triggers/dialects reports
// system_one.admitted == true iff a System One element compiles and succeeds
// authoring under the exact same experiment and D1 allowlist configuration.
func TestTriggerDialects_AdmittedMatchesSystemOneAuthoring(t *testing.T) {
	f := setupTriggersTestFixture(t)
	ctx := context.Background()

	ep := f.seedWebhookEndpoint(t, f.ownerAuth, "dial-parity-ep")

	now := time.Now().UTC()
	require.NoError(t, f.store.CreateSystemOneInstance(ctx, &store.SystemOneInstance{
		ID: hubtestutil.TID("dial-inst-en"), Name: "dial-enabled", Adapter: "typesafe", Model: "jev-v1",
		Endpoint: "https://judge.example.com", Auth: store.SystemOneInstanceAuth{Kind: "api_key"},
		Enabled: true, Revision: 1, CreatedAt: now, UpdatedAt: now,
	}))
	require.NoError(t, f.store.CreateSystemOneInstance(ctx, &store.SystemOneInstance{
		ID: hubtestutil.TID("dial-inst-dis"), Name: "dial-disabled", Adapter: "typesafe", Model: "jev-v1",
		Endpoint: "https://judge.example.com", Auth: store.SystemOneInstanceAuth{Kind: "api_key"},
		Enabled: false, Revision: 1, CreatedAt: now, UpdatedAt: now,
	}))

	getSystemOneCap := func() TriggerDialectCapability {
		t.Helper()
		rec := f.doTrigger(t, f.ownerAuth, "dialects", http.MethodGet, nil)
		require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
		caps := assertClosedTriggerDialectShape(t, rec.Body.Bytes())
		for _, c := range caps {
			if c.Dialect == systemone.DialectName {
				return c
			}
		}
		t.Fatalf("system_one missing from /triggers/dialects response: %+v", caps)
		return TriggerDialectCapability{}
	}

	tryAuthor := func(name, instName string) *httptest.ResponseRecorder {
		soExpr := `{"inputs":["event.subject"],"spec":{"version":1,"binding":{"instance":"` + instName + `"},"questions":[{"id":"q1","type":"binary","instructions":"Urgent?"}],"output":{"question":"q1"}}}`
		return f.doTrigger(t, f.ownerAuth, "", http.MethodPost, CreateTriggerRequest{
			Name:   name,
			Source: TriggerSourceSpec{Kind: store.TriggerSourceKindWebhook, ID: ep.ID},
			Match:  &TriggerMatchSpec{Rules: []TriggerMatchRuleSpec{{Dialect: "system_one", Expr: soExpr}}},
			Action: TriggerActionSpec{Type: "message", AgentID: f.targetAgent.ID, Message: "hi"},
		})
	}

	// 1. Experiment OFF (even with enabled allowlisted instance) -> admitted=false (experiment_off) & authoring 400.
	_, _, err := f.store.SetProjectSystemOneInstances(ctx, f.projectID, []string{"dial-enabled"})
	require.NoError(t, err)
	f.deps.experiments[experiments.SystemOne] = false
	capOff := getSystemOneCap()
	assert.False(t, capOff.Admitted)
	assert.Equal(t, TriggerDialectReasonExperimentOff, capOff.Reason)
	assert.Equal(t, http.StatusBadRequest, tryAuthor("dial-off", "dial-enabled").Code)

	// 2. Experiment ON + empty allowlist -> admitted=false (no_usable_instance) & authoring 400.
	f.deps.experiments[experiments.SystemOne] = true
	_, _, err = f.store.SetProjectSystemOneInstances(ctx, f.projectID, nil)
	require.NoError(t, err)
	capEmpty := getSystemOneCap()
	assert.False(t, capEmpty.Admitted)
	assert.Equal(t, TriggerDialectReasonNoUsableInstance, capEmpty.Reason)
	assert.Equal(t, http.StatusBadRequest, tryAuthor("dial-empty", "dial-enabled").Code)

	// 3. Experiment ON + only disabled instance allowlisted -> admitted=false (no_usable_instance) & authoring 400.
	_, _, err = f.store.SetProjectSystemOneInstances(ctx, f.projectID, []string{"dial-disabled"})
	require.NoError(t, err)
	capDis := getSystemOneCap()
	assert.False(t, capDis.Admitted)
	assert.Equal(t, TriggerDialectReasonNoUsableInstance, capDis.Reason)
	assert.Equal(t, http.StatusBadRequest, tryAuthor("dial-dis", "dial-disabled").Code)

	// 4. Experiment ON + enabled instance allowlisted -> admitted=true (no reason) & authoring 201.
	_, _, err = f.store.SetProjectSystemOneInstances(ctx, f.projectID, []string{"dial-enabled"})
	require.NoError(t, err)
	capOK := getSystemOneCap()
	assert.True(t, capOK.Admitted)
	assert.Empty(t, capOK.Reason)
	recOK := tryAuthor("dial-ok", "dial-enabled")
	assert.Equal(t, http.StatusCreated, recOK.Code, recOK.Body.String())
}

// TestTriggerAuthoring_9916AndT2D1D2Composition verifies that T2's real
// system_one authoring (D1 allowlist, D2 agent exclusion) composes cleanly with
// #9916's unchanged-element skip, byte-identical agent prefix, and §11.6
// re-attribution authority rules without double or contradictory errors.
func TestTriggerAuthoring_9916AndT2D1D2Composition(t *testing.T) {
	f := setupTriggersTestFixture(t)
	ctx := context.Background()
	f.deps.experiments[experiments.SystemOne] = true

	now := time.Now().UTC()
	require.NoError(t, f.store.CreateSystemOneInstance(ctx, &store.SystemOneInstance{
		ID: hubtestutil.TID("comp-inst"), Name: "comp-judge", Adapter: "typesafe", Model: "jev-v1",
		Endpoint: "https://judge.example.com", Auth: store.SystemOneInstanceAuth{Kind: "api_key"},
		Enabled: true, Revision: 1, CreatedAt: now, UpdatedAt: now,
	}))
	_, _, err := f.store.SetProjectSystemOneInstances(ctx, f.projectID, []string{"comp-judge"})
	require.NoError(t, err)

	ep := f.seedWebhookEndpoint(t, f.ownerAuth, "comp-ep")

	const (
		celA    = `event.type == "webhook.received"`
		celB    = `event.subject != ""`
		soExpr1 = `{"inputs":["event.subject"],"spec":{"version":1,"binding":{"instance":"comp-judge"},"questions":[{"id":"q1","type":"binary","instructions":"Urgent?"}],"output":{"question":"q1"}}}`
		soExpr2 = `{"inputs":["event.subject"],"spec":{"version":1,"binding":{"instance":"comp-judge"},"questions":[{"id":"q1","type":"binary","instructions":"Critical?"}],"output":{"question":"q1"}}}`
	)

	// Author a real mixed [celA, soExpr1, celB] trigger as owner.
	createRec := f.doTrigger(t, f.ownerAuth, "", http.MethodPost, CreateTriggerRequest{
		Name:   "comp-mixed",
		Source: TriggerSourceSpec{Kind: store.TriggerSourceKindWebhook, ID: ep.ID},
		Match: &TriggerMatchSpec{Rules: []TriggerMatchRuleSpec{
			{Dialect: "cel", Expr: celA},
			{Dialect: "system_one", Expr: soExpr1},
			{Dialect: "cel", Expr: celB},
		}},
		Action: TriggerActionSpec{Type: "message", AgentID: f.targetAgent.ID, Message: "hi"},
	})
	require.Equal(t, http.StatusCreated, createRec.Code, createRec.Body.String())
	var created TriggerResponse
	require.NoError(t, json.Unmarshal(createRec.Body.Bytes(), &created))

	// 1. Agent D2 + #9916 prefix check composition (no double/contradictory errors):
	stored := []triggerrule.Rule{
		{Dialect: "cel", Expr: celA},
		{Dialect: "system_one", Expr: soExpr1},
		{Dialect: "cel", Expr: celB},
	}
	agentCtx := f.deps.env.Callers.WithContext(ctx, f.agentAAuth)

	// 1a. Agent changes CEL before system_one -> single agent_system_one_prefix_changed error.
	recPrefix := httptest.NewRecorder()
	_, _, okPrefix := f.svc.WriteAndValidateTriggerMatch(recPrefix, agentCtx, f.projectID, &TriggerMatchSpec{
		Types: []string{"webhook.received"},
		Rules: []TriggerMatchRuleSpec{
			{Dialect: "cel", Expr: "true"},
			{Dialect: "system_one", Expr: soExpr1},
			{Dialect: "cel", Expr: celB},
		},
	}, TriggerMatchValidationOpts{AllowStoredAdmissionSkip: true, StoredRules: stored})
	assert.False(t, okPrefix)
	require.Equal(t, http.StatusBadRequest, recPrefix.Code)
	ebPrefix := decodeTriggerRuleError(t, recPrefix)
	assert.Equal(t, TriggerCategoryAgentSystemOnePrefixChanged, ebPrefix.Details["category"])
	assert.Equal(t, TriggerReasonAgentNotAllowed, ebPrefix.Details["reason"])
	assert.Len(t, ebPrefix.Details["elements"], 1, "must not emit duplicate errors on prefix mutation")

	// 1b. Agent edits system_one element -> single agent_not_allowed error (not double-reported by prefix guard).
	recEditS1 := httptest.NewRecorder()
	_, _, okEditS1 := f.svc.WriteAndValidateTriggerMatch(recEditS1, agentCtx, f.projectID, &TriggerMatchSpec{
		Types: []string{"webhook.received"},
		Rules: []TriggerMatchRuleSpec{
			{Dialect: "cel", Expr: celA},
			{Dialect: "system_one", Expr: soExpr2},
			{Dialect: "cel", Expr: celB},
		},
	}, TriggerMatchValidationOpts{AllowStoredAdmissionSkip: true, StoredRules: stored})
	assert.False(t, okEditS1)
	require.Equal(t, http.StatusBadRequest, recEditS1.Code)
	ebEditS1 := decodeTriggerRuleError(t, recEditS1)
	assert.Equal(t, TriggerReasonAgentNotAllowed, ebEditS1.Details["category"])
	assert.Equal(t, TriggerReasonAgentNotAllowed, ebEditS1.Details["reason"])
	assert.Len(t, ebEditS1.Details["elements"], 1, "must not emit duplicate errors when agent edits system_one")

	// 1c. Agent re-attribution of a System One trigger is refused at authoring (agent_not_allowed).
	recReattrAgent := httptest.NewRecorder()
	assert.False(t, f.svc.AuthorizeTriggerSystemOneReattribution(recReattrAgent, agentCtx, f.projectID, stored))
	require.Equal(t, http.StatusBadRequest, recReattrAgent.Code)
	ebReattrAgent := decodeTriggerRuleError(t, recReattrAgent)
	assert.Equal(t, TriggerReasonAgentNotAllowed, ebReattrAgent.Details["reason"])

	// 2. Re-attribution to a ceiling lacking trigger.create (trigger:update-only UAT) -> 400 system_one_authority.
	uatUpdateOnly := triggerTestUAT(
		t,
		f.ownerAuth,
		principal.TokenBoundary{Kind: principal.BoundaryKindProject, ProjectID: f.projectID},
		"trigger:update", "trigger:read", "webhook_endpoint:read", "agent:message",
	)
	newRulesAfterS1 := []TriggerMatchRuleSpec{
		{Dialect: "cel", Expr: celA},
		{Dialect: "system_one", Expr: soExpr1},
		{Dialect: "cel", Expr: "true"},
	}
	patchUATRec := f.doTrigger(t, uatUpdateOnly, created.ID, http.MethodPatch, UpdateTriggerRequest{
		Match: &TriggerMatchPatchSpec{Rules: &newRulesAfterS1},
	})
	require.Equal(t, http.StatusBadRequest, patchUATRec.Code, patchUATRec.Body.String())
	ebUAT := decodeTriggerRuleError(t, patchUATRec)
	assert.Equal(t, apierr.ErrCodeInvalidRule, ebUAT.Code)
	assert.Equal(t, TriggerCategorySystemOneAuthority, ebUAT.Details["category"])

	// 3. D1 + #9916: removing instance from project allowlist still permits PATCH that keeps
	//    the stored system_one element byte-identical, while editing system_one is refused (binding).
	_, _, err = f.store.SetProjectSystemOneInstances(ctx, f.projectID, nil)
	require.NoError(t, err)
	keepS1Rec := f.doTrigger(t, f.ownerAuth, created.ID, http.MethodPatch, UpdateTriggerRequest{
		Match: &TriggerMatchPatchSpec{Rules: &newRulesAfterS1},
	})
	assert.Equal(t, http.StatusOK, keepS1Rec.Code, keepS1Rec.Body.String())

	editS1AfterD1 := []TriggerMatchRuleSpec{
		{Dialect: "cel", Expr: celA},
		{Dialect: "system_one", Expr: soExpr2},
	}
	editS1D1Rec := f.doTrigger(t, f.ownerAuth, created.ID, http.MethodPatch, UpdateTriggerRequest{
		Match: &TriggerMatchPatchSpec{Rules: &editS1AfterD1},
	})
	require.Equal(t, http.StatusBadRequest, editS1D1Rec.Code, editS1D1Rec.Body.String())
	assert.Equal(t, "binding", decodeTriggerRuleError(t, editS1D1Rec).Details["category"])
}
