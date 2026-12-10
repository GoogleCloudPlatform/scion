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
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/agent/state"
	"github.com/GoogleCloudPlatform/scion/pkg/api"
	"github.com/GoogleCloudPlatform/scion/pkg/experiments"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/apierr"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/internal/hubtestutil"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/internal/principal"
	"github.com/GoogleCloudPlatform/scion/pkg/ruleengine"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/GoogleCloudPlatform/scion/pkg/store/entadapter"
	"github.com/GoogleCloudPlatform/scion/pkg/systemone"
	"github.com/GoogleCloudPlatform/scion/pkg/triggerrule"
	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestTriggersAuthoring_CELValidRulesCreatePatchResume(t *testing.T) {
	f := setupTriggersTestFixture(t)
	ctx := context.Background()

	ep := f.seedWebhookEndpoint(t, f.ownerAuth, "cel-valid-ep")

	matchExpr := `has(event.attributes.subject) && event.attributes.subject.matches("^release/") && has(event.payload) && has(event.payload.status) && event.payload.status == "ok"`
	subjExpr := `(has(event.payload) && has(event.payload.service) ? string(event.payload.service) : string(event.subject)) + ":" + string(trigger.name)`

	createRec := f.doTrigger(t, f.ownerAuth, "", http.MethodPost, CreateTriggerRequest{
		Name:   "cel-valid-tr",
		Source: TriggerSourceSpec{Kind: store.TriggerSourceKindWebhook, ID: ep.ID},
		Match: &TriggerMatchSpec{
			Types: []string{"webhook.deploy.*"},
			Expr:  matchExpr,
		},
		Subject: &TriggerSubjectSpec{
			Expr: subjExpr,
		},
		Action: TriggerActionSpec{Type: "message", AgentID: f.targetAgent.ID, Message: "deploy ready"},
	})
	require.Equal(t, http.StatusCreated, createRec.Code, createRec.Body.String())
	var created TriggerResponse
	require.NoError(t, json.Unmarshal(createRec.Body.Bytes(), &created))
	assert.Equal(t, "cel", created.Match.Dialect)
	assert.Equal(t, matchExpr, created.Match.Expr)
	assert.Equal(t, []TriggerMatchRuleSpec{{Dialect: "cel", Expr: matchExpr}}, created.Match.Rules)
	assert.Equal(t, "cel", created.Subject.Dialect)
	assert.Equal(t, subjExpr, created.Subject.Expr)

	stored, err := f.store.GetTrigger(ctx, created.ID)
	require.NoError(t, err)
	assert.Empty(t, stored.MatchDialect)
	assert.Empty(t, stored.MatchRule)
	assert.Equal(t, []store.TriggerMatchRule{{Dialect: "cel", Expr: matchExpr}}, stored.MatchRules)
	assert.Equal(t, "cel", stored.SubjectDialect)
	assert.Equal(t, subjExpr, stored.SubjectRule)

	// Update rules via PATCH and then clear subject back to empty string (fallback subject).
	updatedMatch := `event.type == "webhook.deploy.finished"`
	emptyExpr := ""
	patchRec := f.doTrigger(t, f.ownerAuth, created.ID, http.MethodPatch, UpdateTriggerRequest{
		Match:   &TriggerMatchPatchSpec{Expr: &updatedMatch},
		Subject: &TriggerSubjectPatchSpec{Expr: &emptyExpr},
	})
	require.Equal(t, http.StatusOK, patchRec.Code, patchRec.Body.String())
	var updated TriggerResponse
	require.NoError(t, json.Unmarshal(patchRec.Body.Bytes(), &updated))
	assert.Equal(t, updatedMatch, updated.Match.Expr)
	assert.Empty(t, updated.Subject.Expr)

	// PATCH setting non-empty dialect alongside empty expr is also refused 400.
	celName := "cel"
	badEmptyExprDialectPatch := f.doTrigger(t, f.ownerAuth, created.ID, http.MethodPatch, UpdateTriggerRequest{
		Subject: &TriggerSubjectPatchSpec{Dialect: &celName, Expr: &emptyExpr},
	})
	require.Equal(t, http.StatusBadRequest, badEmptyExprDialectPatch.Code, badEmptyExprDialectPatch.Body.String())

	// Restore non-empty subject rule, pause, and resume -> re-compiles stored rules cleanly.
	restoredSubj := `event.subject`
	patchSubjRec := f.doTrigger(t, f.ownerAuth, created.ID, http.MethodPatch, UpdateTriggerRequest{
		Subject: &TriggerSubjectPatchSpec{Expr: &restoredSubj},
	})
	require.Equal(t, http.StatusOK, patchSubjRec.Code, patchSubjRec.Body.String())
	require.Equal(t, http.StatusOK, f.doTrigger(t, f.ownerAuth, created.ID+"/pause", http.MethodPost, nil).Code)
	resumeRec := f.doTrigger(t, f.ownerAuth, created.ID+"/resume", http.MethodPost, nil)
	require.Equal(t, http.StatusOK, resumeRec.Code, resumeRec.Body.String())
}

func TestTriggersAuthoring_CELResultTypeMismatchRejected(t *testing.T) {
	f := setupTriggersTestFixture(t)

	ep := f.seedWebhookEndpoint(t, f.ownerAuth, "cel-type-ep")

	// 1. Static string-typed and int-typed match rules -> 400 invalid_rule (category=result_type).
	// (Note: event.* and trigger.* index map(string, dyn) and therefore have static type dyn;
	// string(...), literals, and size(...) have static non-bool types.)
	for i, expr := range []string{`"not-a-bool"`, `string(event.subject)`, `size(trigger.id)`} {
		strMatchRec := f.doTrigger(t, f.ownerAuth, "", http.MethodPost, CreateTriggerRequest{
			Name:   fmt.Sprintf("bad-str-match-%d", i),
			Source: TriggerSourceSpec{Kind: store.TriggerSourceKindWebhook, ID: ep.ID},
			Match:  &TriggerMatchSpec{Expr: expr},
			Action: TriggerActionSpec{Type: "message", AgentID: f.targetAgent.ID, Message: "hi"},
		})
		require.Equal(t, http.StatusBadRequest, strMatchRec.Code, "expr=%q body=%s", expr, strMatchRec.Body.String())
		errBody := decodeTriggerRuleError(t, strMatchRec)
		assert.Equal(t, apierr.ErrCodeInvalidRule, errBody.Code)
		assert.Equal(t, "match", errBody.Details["field"])
		assert.Equal(t, "filter", errBody.Details["kind"])
		assert.Equal(t, "result_type", errBody.Details["category"])
		assert.GreaterOrEqual(t, errBody.Details["line"].(float64), float64(1))
		assert.GreaterOrEqual(t, errBody.Details["column"].(float64), float64(1))
	}

	// 2. Bool-typed and int-typed subject rules -> 400 invalid_rule (category=result_type).
	for i, expr := range []string{`event.type == "webhook.received"`, `size(event.subject)`} {
		rec := f.doTrigger(t, f.ownerAuth, "", http.MethodPost, CreateTriggerRequest{
			Name:    fmt.Sprintf("bad-subj-type-%d", i),
			Source:  TriggerSourceSpec{Kind: store.TriggerSourceKindWebhook, ID: ep.ID},
			Subject: &TriggerSubjectSpec{Expr: expr},
			Action:  TriggerActionSpec{Type: "message", AgentID: f.targetAgent.ID, Message: "hi"},
		})
		require.Equal(t, http.StatusBadRequest, rec.Code, rec.Body.String())
		eb := decodeTriggerRuleError(t, rec)
		assert.Equal(t, apierr.ErrCodeInvalidRule, eb.Code)
		assert.Equal(t, "subject", eb.Details["field"])
		assert.Equal(t, "subject", eb.Details["kind"])
		assert.Equal(t, "result_type", eb.Details["category"])
		assert.GreaterOrEqual(t, eb.Details["line"].(float64), float64(1))
		assert.GreaterOrEqual(t, eb.Details["column"].(float64), float64(1))
	}

	// 3. PATCH into wrong result type is also rejected 400 without mutating stored trigger.
	okRec := f.doTrigger(t, f.ownerAuth, "", http.MethodPost, CreateTriggerRequest{
		Name:   "patch-type-guard",
		Source: TriggerSourceSpec{Kind: store.TriggerSourceKindWebhook, ID: ep.ID},
		Action: TriggerActionSpec{Type: "message", AgentID: f.targetAgent.ID, Message: "hi"},
	})
	require.Equal(t, http.StatusCreated, okRec.Code)
	var okTr TriggerResponse
	require.NoError(t, json.Unmarshal(okRec.Body.Bytes(), &okTr))

	badMatch := `string(trigger.id)`
	patchBad := f.doTrigger(t, f.ownerAuth, okTr.ID, http.MethodPatch, UpdateTriggerRequest{
		Match: &TriggerMatchPatchSpec{Expr: &badMatch},
	})
	require.Equal(t, http.StatusBadRequest, patchBad.Code, patchBad.Body.String())
	assert.Equal(t, "result_type", decodeTriggerRuleError(t, patchBad).Details["category"])
}

func TestTriggersAuthoring_CELNonLiteralMatchesRejected(t *testing.T) {
	f := setupTriggersTestFixture(t)

	ep := f.seedWebhookEndpoint(t, f.ownerAuth, "cel-regex-ep")

	matchRec := f.doTrigger(t, f.ownerAuth, "", http.MethodPost, CreateTriggerRequest{
		Name:   "dyn-regex-match",
		Source: TriggerSourceSpec{Kind: store.TriggerSourceKindWebhook, ID: ep.ID},
		Match:  &TriggerMatchSpec{Expr: `event.subject.matches(event.id)`},
		Action: TriggerActionSpec{Type: "message", AgentID: f.targetAgent.ID, Message: "hi"},
	})
	require.Equal(t, http.StatusBadRequest, matchRec.Code, matchRec.Body.String())
	matchErr := decodeTriggerRuleError(t, matchRec)
	assert.Equal(t, apierr.ErrCodeInvalidRule, matchErr.Code)
	assert.Equal(t, "match", matchErr.Details["field"])
	assert.Equal(t, "regex_literal_required", matchErr.Details["category"])
	assert.Equal(t, float64(1), matchErr.Details["line"])
	assert.Greater(t, matchErr.Details["column"].(float64), float64(1))

	subjRec := f.doTrigger(t, f.ownerAuth, "", http.MethodPost, CreateTriggerRequest{
		Name:    "dyn-regex-subj",
		Source:  TriggerSourceSpec{Kind: store.TriggerSourceKindWebhook, ID: ep.ID},
		Subject: &TriggerSubjectSpec{Expr: `event.subject.matches(event.type) ? "a" : "b"`},
		Action:  TriggerActionSpec{Type: "message", AgentID: f.targetAgent.ID, Message: "hi"},
	})
	require.Equal(t, http.StatusBadRequest, subjRec.Code, subjRec.Body.String())
	subjErr := decodeTriggerRuleError(t, subjRec)
	assert.Equal(t, apierr.ErrCodeInvalidRule, subjErr.Code)
	assert.Equal(t, "subject", subjErr.Details["field"])
	assert.Equal(t, "regex_literal_required", subjErr.Details["category"])
}

func TestTriggersAuthoring_CELOversizeRulesRejected(t *testing.T) {
	f := setupTriggersTestFixture(t)

	ep := f.seedWebhookEndpoint(t, f.ownerAuth, "cel-size-ep")

	// Exact boundary (4096 B match, 1024 B subject) succeeds.
	exactMatch := "true" + strings.Repeat(" ", 4096-len("true"))
	exactSubj := `"s"` + strings.Repeat(" ", 1024-len(`"s"`))
	exactRec := f.doTrigger(t, f.ownerAuth, "", http.MethodPost, CreateTriggerRequest{
		Name:    "exact-cap-rules",
		Source:  TriggerSourceSpec{Kind: store.TriggerSourceKindWebhook, ID: ep.ID},
		Match:   &TriggerMatchSpec{Expr: exactMatch},
		Subject: &TriggerSubjectSpec{Expr: exactSubj},
		Action:  TriggerActionSpec{Type: "message", AgentID: f.targetAgent.ID, Message: "hi"},
	})
	require.Equal(t, http.StatusCreated, exactRec.Code, exactRec.Body.String())

	// Oversize match (4097 B) -> 400 invalid_rule (category=size).
	overMatchRec := f.doTrigger(t, f.ownerAuth, "", http.MethodPost, CreateTriggerRequest{
		Name:   "oversize-match",
		Source: TriggerSourceSpec{Kind: store.TriggerSourceKindWebhook, ID: ep.ID},
		Match:  &TriggerMatchSpec{Expr: exactMatch + " "},
		Action: TriggerActionSpec{Type: "message", AgentID: f.targetAgent.ID, Message: "hi"},
	})
	require.Equal(t, http.StatusBadRequest, overMatchRec.Code, overMatchRec.Body.String())
	overMatchErr := decodeTriggerRuleError(t, overMatchRec)
	assert.Equal(t, apierr.ErrCodeInvalidRule, overMatchErr.Code)
	assert.Equal(t, "match", overMatchErr.Details["field"])
	assert.Equal(t, "size", overMatchErr.Details["category"])
	assert.Equal(t, float64(1), overMatchErr.Details["line"])
	assert.Equal(t, float64(1), overMatchErr.Details["column"])

	// Oversize subject (1025 B) -> 400 invalid_rule (category=size).
	overSubjRec := f.doTrigger(t, f.ownerAuth, "", http.MethodPost, CreateTriggerRequest{
		Name:    "oversize-subj",
		Source:  TriggerSourceSpec{Kind: store.TriggerSourceKindWebhook, ID: ep.ID},
		Subject: &TriggerSubjectSpec{Expr: exactSubj + " "},
		Action:  TriggerActionSpec{Type: "message", AgentID: f.targetAgent.ID, Message: "hi"},
	})
	require.Equal(t, http.StatusBadRequest, overSubjRec.Code, overSubjRec.Body.String())
	overSubjErr := decodeTriggerRuleError(t, overSubjRec)
	assert.Equal(t, apierr.ErrCodeInvalidRule, overSubjErr.Code)
	assert.Equal(t, "subject", overSubjErr.Details["field"])
	assert.Equal(t, "size", overSubjErr.Details["category"])

	// Over-long regex literal (> 512 B) inside <= 4096 B match rule -> 400 category=size.
	overRegexRec := f.doTrigger(t, f.ownerAuth, "", http.MethodPost, CreateTriggerRequest{
		Name:   "oversize-regex",
		Source: TriggerSourceSpec{Kind: store.TriggerSourceKindWebhook, ID: ep.ID},
		Match:  &TriggerMatchSpec{Expr: `event.subject.matches("` + strings.Repeat("a", 513) + `")`},
		Action: TriggerActionSpec{Type: "message", AgentID: f.targetAgent.ID, Message: "hi"},
	})
	require.Equal(t, http.StatusBadRequest, overRegexRec.Code, overRegexRec.Body.String())
	assert.Equal(t, "size", decodeTriggerRuleError(t, overRegexRec).Details["category"])
}

func TestTriggersAuthoring_CELSyntaxAndUnknownVariableWithPosition(t *testing.T) {
	f := setupTriggersTestFixture(t)

	ep := f.seedWebhookEndpoint(t, f.ownerAuth, "cel-pos-ep")

	// 1. Multiline syntax error reports line 2 and column > 1 (preserving leading whitespace).
	syntaxRec := f.doTrigger(t, f.ownerAuth, "", http.MethodPost, CreateTriggerRequest{
		Name:   "syntax-pos",
		Source: TriggerSourceSpec{Kind: store.TriggerSourceKindWebhook, ID: ep.ID},
		Match:  &TriggerMatchSpec{Expr: "event.type == \"ok\" &&\n    ("},
		Action: TriggerActionSpec{Type: "message", AgentID: f.targetAgent.ID, Message: "hi"},
	})
	require.Equal(t, http.StatusBadRequest, syntaxRec.Code, syntaxRec.Body.String())
	syntaxErr := decodeTriggerRuleError(t, syntaxRec)
	assert.Equal(t, apierr.ErrCodeInvalidRule, syntaxErr.Code)
	assert.Equal(t, "syntax", syntaxErr.Details["category"])
	assert.Equal(t, float64(2), syntaxErr.Details["line"])
	assert.GreaterOrEqual(t, syntaxErr.Details["column"].(float64), float64(5))
	assert.Contains(t, syntaxErr.Message, "line 2, column")

	// 2. Multiline unknown variable reports exact line 2, column 3 and names the variable.
	unknownVarRec := f.doTrigger(t, f.ownerAuth, "", http.MethodPost, CreateTriggerRequest{
		Name:   "unknown-var-pos",
		Source: TriggerSourceSpec{Kind: store.TriggerSourceKindWebhook, ID: ep.ID},
		Match:  &TriggerMatchSpec{Expr: "\n  unknown_var == 1"},
		Action: TriggerActionSpec{Type: "message", AgentID: f.targetAgent.ID, Message: "hi"},
	})
	require.Equal(t, http.StatusBadRequest, unknownVarRec.Code, unknownVarRec.Body.String())
	uvErr := decodeTriggerRuleError(t, unknownVarRec)
	assert.Equal(t, apierr.ErrCodeInvalidRule, uvErr.Code)
	assert.Equal(t, "unknown_variable", uvErr.Details["category"])
	assert.Equal(t, float64(2), uvErr.Details["line"])
	assert.Equal(t, float64(3), uvErr.Details["column"])
	assert.Contains(t, uvErr.Details["message"].(string), "unknown_var")

	// 3. Unknown function -> category=unknown_function.
	unknownFnRec := f.doTrigger(t, f.ownerAuth, "", http.MethodPost, CreateTriggerRequest{
		Name:    "unknown-fn-pos",
		Source:  TriggerSourceSpec{Kind: store.TriggerSourceKindWebhook, ID: ep.ID},
		Subject: &TriggerSubjectSpec{Expr: "bogusFunc(event.id)"},
		Action:  TriggerActionSpec{Type: "message", AgentID: f.targetAgent.ID, Message: "hi"},
	})
	require.Equal(t, http.StatusBadRequest, unknownFnRec.Code, unknownFnRec.Body.String())
	ufErr := decodeTriggerRuleError(t, unknownFnRec)
	assert.Equal(t, apierr.ErrCodeInvalidRule, ufErr.Code)
	assert.Equal(t, "unknown_function", ufErr.Details["category"])
}

func TestTriggersAuthoring_UnsupportedDialectReturns400Never500(t *testing.T) {
	f := setupTriggersTestFixture(t)
	ctx := context.Background()

	ep := f.seedWebhookEndpoint(t, f.ownerAuth, "dialect-ep")

	// Create with unknown ("rego") and experiment-off ("system_one") dialects on match and subject,
	// with both empty and non-empty expr -> always 400 apierr.ErrCodeInvalidRule, never 500.
	for i, tc := range []struct {
		slot       string
		dialect    string
		expr       string
		wantReason string
	}{
		{"match", "rego", "", ruleengine.ReasonDialectNotAllowed},
		{"match", "rego", "true", ruleengine.ReasonDialectNotAllowed},
		{"match", "system_one", "check deploy", ruleengine.ReasonUnknownDialect},
		{"subject", "rego", "", ruleengine.ReasonDialectNotAllowed},
		{"subject", "system_one", "derive subject", ruleengine.ReasonUnknownDialect},
	} {
		req := CreateTriggerRequest{
			Name:   fmt.Sprintf("bad-dialect-%d", i),
			Source: TriggerSourceSpec{Kind: store.TriggerSourceKindWebhook, ID: ep.ID},
			Action: TriggerActionSpec{Type: "message", AgentID: f.targetAgent.ID, Message: "hi"},
		}
		if tc.slot == "match" {
			req.Match = &TriggerMatchSpec{Dialect: tc.dialect, Expr: tc.expr}
		} else {
			req.Subject = &TriggerSubjectSpec{Dialect: tc.dialect, Expr: tc.expr}
		}
		rec := f.doTrigger(t, f.ownerAuth, "", http.MethodPost, req)
		require.Equal(t, http.StatusBadRequest, rec.Code, "case %d (%+v): %s", i, tc, rec.Body.String())
		eb := decodeTriggerRuleError(t, rec)
		assert.Equal(t, apierr.ErrCodeInvalidRule, eb.Code)
		assert.Equal(t, tc.slot, eb.Details["field"])
		assert.Equal(t, tc.dialect, eb.Details["dialect"])
		assert.Equal(t, "trigger", eb.Details["consumer"])
		assert.Equal(t, tc.wantReason, eb.Details["reason"])
		assert.Contains(t, eb.Message, tc.wantReason)
	}

	// PATCH into unsupported dialect -> 400 apierr.ErrCodeInvalidRule with ReasonDialectNotAllowed.
	okRec := f.doTrigger(t, f.ownerAuth, "", http.MethodPost, CreateTriggerRequest{
		Name:   "dialect-patch-base",
		Source: TriggerSourceSpec{Kind: store.TriggerSourceKindWebhook, ID: ep.ID},
		Action: TriggerActionSpec{Type: "message", AgentID: f.targetAgent.ID, Message: "hi"},
	})
	require.Equal(t, http.StatusCreated, okRec.Code)
	var okTr TriggerResponse
	require.NoError(t, json.Unmarshal(okRec.Body.Bytes(), &okTr))

	regoDialect := "rego"
	patchRec := f.doTrigger(t, f.ownerAuth, okTr.ID, http.MethodPatch, UpdateTriggerRequest{
		Match: &TriggerMatchPatchSpec{Dialect: &regoDialect},
	})
	require.Equal(t, http.StatusBadRequest, patchRec.Code, patchRec.Body.String())
	patchErr := decodeTriggerRuleError(t, patchRec)
	assert.Equal(t, apierr.ErrCodeInvalidRule, patchErr.Code)
	assert.Equal(t, ruleengine.ReasonDialectNotAllowed, patchErr.Details["reason"])

	// Resume on a stored paused trigger with a disallowed/disabled dialect or broken rule -> 400 (never 500), stays paused.
	now := time.Now().UTC()
	pausedBadDialectID := api.NewUUID()
	require.NoError(t, f.store.CreateTrigger(ctx, &store.Trigger{
		ID:             pausedBadDialectID,
		ProjectID:      f.projectID,
		Name:           "stored-bad-dialect",
		Status:         store.TriggerStatusPaused,
		SourceKind:     store.TriggerSourceKindWebhook,
		SourceID:       ep.ID,
		MatchTypes:     []string{"webhook.received"},
		MatchDialect:   "system_one",
		MatchRule:      "admit event",
		ActionType:     "message",
		ActionPayload:  `{"agentId":"` + f.targetAgent.ID + `","message":"hi"}`,
		SubjectDialect: "cel",
		SubjectMode:    store.TriggerSubjectModeNew,
		CreatedBy:      f.owner.ID,
		InitiatorAttribution: store.InitiatorAttribution{
			InitiatorPrincipalKind:  "user",
			InitiatorPrincipalID:    f.owner.ID,
			InitiatorCredentialKind: store.InitiatorCredentialKindSession,
			AttributionVersion:      1,
			AuthorizationRevision:   1,
		},
		CreatedAt: now,
		UpdatedAt: now,
	}))
	resumeBadDialect := f.doTrigger(t, f.ownerAuth, pausedBadDialectID+"/resume", http.MethodPost, nil)
	require.Equal(t, http.StatusBadRequest, resumeBadDialect.Code, resumeBadDialect.Body.String())
	resumeErr := decodeTriggerRuleError(t, resumeBadDialect)
	assert.Equal(t, apierr.ErrCodeInvalidRule, resumeErr.Code)
	assert.Equal(t, "system_one", resumeErr.Details["dialect"])
	assert.Equal(t, ruleengine.ReasonUnknownDialect, resumeErr.Details["reason"])

	stillPaused, err := f.store.GetTrigger(ctx, pausedBadDialectID)
	require.NoError(t, err)
	assert.Equal(t, store.TriggerStatusPaused, stillPaused.Status)

	// Ungranted consumer on a bare rule engine -> 400 apierr.ErrCodeInvalidRule with ReasonConsumerNotRegistered (never 500).
	bareEng := newBareTestRuleEngine(t)
	origRules, origTriggerRules := f.deps.ruleEngine, f.deps.trigRules
	f.deps.ruleEngine = bareEng
	f.deps.trigRules = nil
	t.Cleanup(func() {
		f.deps.ruleEngine = origRules
		f.deps.trigRules = origTriggerRules
	})
	ungrantedRec := f.doTrigger(t, f.ownerAuth, "", http.MethodPost, CreateTriggerRequest{
		Name:   "ungranted-consumer",
		Source: TriggerSourceSpec{Kind: store.TriggerSourceKindWebhook, ID: ep.ID},
		Match:  &TriggerMatchSpec{Expr: "true"},
		Action: TriggerActionSpec{Type: "message", AgentID: f.targetAgent.ID, Message: "hi"},
	})
	require.Equal(t, http.StatusBadRequest, ungrantedRec.Code, ungrantedRec.Body.String())
	ungrantedErr := decodeTriggerRuleError(t, ungrantedRec)
	assert.Equal(t, apierr.ErrCodeInvalidRule, ungrantedErr.Code)
	assert.Equal(t, ruleengine.ReasonConsumerNotRegistered, ungrantedErr.Details["reason"])
	assert.Contains(t, ungrantedErr.Message, ruleengine.ReasonConsumerNotRegistered)
	f.deps.ruleEngine = origRules
	f.deps.trigRules = origTriggerRules
}

func TestTriggersAuthoring_RulePatchBumpsAuthorizationRevision(t *testing.T) {
	f := setupTriggersTestFixture(t)
	ctx := context.Background()

	ep := f.seedWebhookEndpoint(t, f.ownerAuth, "rev-bump-ep")

	createRec := f.doTrigger(t, f.ownerAuth, "", http.MethodPost, CreateTriggerRequest{
		Name:   "rev-bump-rules",
		Source: TriggerSourceSpec{Kind: store.TriggerSourceKindWebhook, ID: ep.ID},
		Action: TriggerActionSpec{Type: "message", AgentID: f.targetAgent.ID, Message: "v1"},
	})
	require.Equal(t, http.StatusCreated, createRec.Code)
	var tr TriggerResponse
	require.NoError(t, json.Unmarshal(createRec.Body.Bytes(), &tr))
	require.Equal(t, 1, tr.AuthorizationRevision)

	celDialect := "cel"
	matchExpr := `event.type == "webhook.received"`
	subjExpr := `event.subject`

	steps := []struct {
		actor   principal.Identity
		actorID string
		patch   UpdateTriggerRequest
		wantRev int
	}{
		{
			actor:   f.adminAuth,
			actorID: f.admin.ID,
			patch:   UpdateTriggerRequest{Match: &TriggerMatchPatchSpec{Expr: &matchExpr}},
			wantRev: 2,
		},
		{
			actor:   f.ownerAuth,
			actorID: f.owner.ID,
			patch:   UpdateTriggerRequest{Match: &TriggerMatchPatchSpec{Dialect: &celDialect}},
			wantRev: 3,
		},
		{
			actor:   f.adminAuth,
			actorID: f.admin.ID,
			patch:   UpdateTriggerRequest{Subject: &TriggerSubjectPatchSpec{Expr: &subjExpr}},
			wantRev: 4,
		},
		{
			actor:   f.ownerAuth,
			actorID: f.owner.ID,
			patch:   UpdateTriggerRequest{Subject: &TriggerSubjectPatchSpec{Dialect: &celDialect}},
			wantRev: 5,
		},
	}

	for i, st := range steps {
		rec := f.doTrigger(t, st.actor, tr.ID, http.MethodPatch, st.patch)
		require.Equal(t, http.StatusOK, rec.Code, "step %d: %s", i, rec.Body.String())
		assert.Equal(t, fmt.Sprintf("%q", fmt.Sprintf("%d", st.wantRev)), rec.Header().Get("ETag"))
		stored, err := f.store.GetTrigger(ctx, tr.ID)
		require.NoError(t, err)
		assert.Equal(t, st.wantRev, stored.AuthorizationRevision, "step %d", i)
		assert.Equal(t, st.actorID, stored.InitiatorPrincipalID, "step %d", i)
	}
}

func TestTriggersAuthoring_AgentParityWithUserAuthoring(t *testing.T) {
	f := setupTriggersTestFixture(t)

	ep := f.seedWebhookEndpoint(t, f.agentAAuth, "agent-cel-ep")

	// Valid CEL authoring by agent succeeds identically to user authoring.
	okRec := f.doTrigger(t, f.agentAAuth, "", http.MethodPost, CreateTriggerRequest{
		Name:   "agent-cel-ok",
		Source: TriggerSourceSpec{Kind: store.TriggerSourceKindWebhook, ID: ep.ID},
		Match:  &TriggerMatchSpec{Expr: `has(event.payload) && has(event.payload.ok) && event.payload.ok == true`},
		Subject: &TriggerSubjectSpec{
			Expr: `has(event.payload) && has(event.payload.pr) ? string(event.payload.pr) : string(event.subject)`,
		},
		Action: TriggerActionSpec{Type: "message", AgentID: f.targetAgent.ID, Message: "pr event"},
	})
	require.Equal(t, http.StatusCreated, okRec.Code, okRec.Body.String())
	var tr TriggerResponse
	require.NoError(t, json.Unmarshal(okRec.Body.Bytes(), &tr))
	assert.Equal(t, 1, tr.AuthorizationRevision)

	// Agent pause + resume re-compiles stored CEL rules and bumps revision to 2
	// (while PATCH by an agent remains 403 per Stage 1 trigger edit policy).
	nextExpr := `has(event.attributes.event) && event.attributes.event == "deploy.finished"`
	patchRec := f.doTrigger(t, f.agentAAuth, tr.ID, http.MethodPatch, UpdateTriggerRequest{
		Match: &TriggerMatchPatchSpec{Expr: &nextExpr},
	})
	require.Equal(t, http.StatusForbidden, patchRec.Code, patchRec.Body.String())

	require.Equal(t, http.StatusOK, f.doTrigger(t, f.agentAAuth, tr.ID+"/pause", http.MethodPost, nil).Code)
	resumeRec := f.doTrigger(t, f.agentAAuth, tr.ID+"/resume", http.MethodPost, nil)
	require.Equal(t, http.StatusOK, resumeRec.Code, resumeRec.Body.String())
	require.NoError(t, json.Unmarshal(resumeRec.Body.Bytes(), &tr))
	assert.Equal(t, 2, tr.AuthorizationRevision)

	// Agent invalid CEL and unsupported dialect return identical 400 structured errors to user authoring.
	ownerEp := f.seedWebhookEndpoint(t, f.ownerAuth, "owner-cel-parity-ep")

	agentBadCEL := f.doTrigger(t, f.agentAAuth, "", http.MethodPost, CreateTriggerRequest{
		Name:   "agent-cel-bad",
		Source: TriggerSourceSpec{Kind: store.TriggerSourceKindWebhook, ID: ep.ID},
		Match:  &TriggerMatchSpec{Expr: `string(event.subject)`},
		Action: TriggerActionSpec{Type: "message", AgentID: f.targetAgent.ID, Message: "hi"},
	})
	ownerBadCEL := f.doTrigger(t, f.ownerAuth, "", http.MethodPost, CreateTriggerRequest{
		Name:   "owner-cel-bad",
		Source: TriggerSourceSpec{Kind: store.TriggerSourceKindWebhook, ID: ownerEp.ID},
		Match:  &TriggerMatchSpec{Expr: `string(event.subject)`},
		Action: TriggerActionSpec{Type: "message", AgentID: f.targetAgent.ID, Message: "hi"},
	})
	require.Equal(t, http.StatusBadRequest, agentBadCEL.Code, agentBadCEL.Body.String())
	require.Equal(t, http.StatusBadRequest, ownerBadCEL.Code, ownerBadCEL.Body.String())
	assert.Equal(t, decodeTriggerRuleError(t, ownerBadCEL), decodeTriggerRuleError(t, agentBadCEL))

	agentBadDialect := f.doTrigger(t, f.agentAAuth, "", http.MethodPost, CreateTriggerRequest{
		Name:   "agent-dialect-bad",
		Source: TriggerSourceSpec{Kind: store.TriggerSourceKindWebhook, ID: ep.ID},
		Match:  &TriggerMatchSpec{Dialect: "rego", Expr: "true"},
		Action: TriggerActionSpec{Type: "message", AgentID: f.targetAgent.ID, Message: "hi"},
	})
	ownerBadDialect := f.doTrigger(t, f.ownerAuth, "", http.MethodPost, CreateTriggerRequest{
		Name:   "owner-dialect-bad",
		Source: TriggerSourceSpec{Kind: store.TriggerSourceKindWebhook, ID: ownerEp.ID},
		Match:  &TriggerMatchSpec{Dialect: "rego", Expr: "true"},
		Action: TriggerActionSpec{Type: "message", AgentID: f.targetAgent.ID, Message: "hi"},
	})
	require.Equal(t, http.StatusBadRequest, agentBadDialect.Code, agentBadDialect.Body.String())
	require.Equal(t, http.StatusBadRequest, ownerBadDialect.Code, ownerBadDialect.Body.String())
	assert.Equal(t, decodeTriggerRuleError(t, ownerBadDialect), decodeTriggerRuleError(t, agentBadDialect))
}

func TestTriggersAuthoring_PatchDispatchFieldOverBrokenStoredRuleRejected(t *testing.T) {
	f := setupTriggersTestFixture(t)
	ctx := context.Background()

	ep := f.seedWebhookEndpoint(t, f.ownerAuth, "stored-broken-rule-ep")

	now := time.Now().UTC()
	origPayload := `{"agentId":"` + f.targetAgent.ID + `","message":"original message"}`

	for _, tc := range []struct {
		name        string
		matchRule   string
		subjectRule string
		wantField   string
	}{
		{
			name:        "stored_broken_match_rule",
			matchRule:   `string(event.subject)`,
			subjectRule: "",
			wantField:   "match",
		},
		{
			name:        "stored_broken_subject_rule",
			matchRule:   `true`,
			subjectRule: `event.type == "webhook.received"`,
			wantField:   "subject",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			trID := api.NewUUID()
			require.NoError(t, f.store.CreateTrigger(ctx, &store.Trigger{
				ID:             trID,
				ProjectID:      f.projectID,
				Name:           "broken-" + tc.wantField + "-" + trID[:8],
				Status:         store.TriggerStatusActive,
				SourceKind:     store.TriggerSourceKindWebhook,
				SourceID:       ep.ID,
				MatchTypes:     []string{"webhook.received"},
				MatchDialect:   "cel",
				MatchRule:      tc.matchRule,
				ActionType:     "message",
				ActionPayload:  origPayload,
				SubjectDialect: "cel",
				SubjectRule:    tc.subjectRule,
				SubjectMode:    store.TriggerSubjectModeNew,
				CreatedBy:      f.owner.ID,
				InitiatorAttribution: store.InitiatorAttribution{
					InitiatorPrincipalKind:  "user",
					InitiatorPrincipalID:    f.owner.ID,
					InitiatorCredentialKind: store.InitiatorCredentialKindSession,
					AttributionVersion:      1,
					AuthorizationRevision:   1,
				},
				CreatedAt: now,
				UpdatedAt: now,
			}))

			patchRec := f.doTrigger(t, f.adminAuth, trID, http.MethodPatch, UpdateTriggerRequest{
				Action: &TriggerActionSpec{
					Type:    "message",
					AgentID: f.targetAgent.ID,
					Message: "updated message",
				},
			})
			require.Equal(t, http.StatusBadRequest, patchRec.Code, patchRec.Body.String())
			eb := decodeTriggerRuleError(t, patchRec)
			assert.Equal(t, apierr.ErrCodeInvalidRule, eb.Code)
			assert.Equal(t, tc.wantField, eb.Details["field"])
			assert.Equal(t, "result_type", eb.Details["category"])

			stored, err := f.store.GetTrigger(ctx, trID)
			require.NoError(t, err)
			assert.Equal(t, origPayload, stored.ActionPayload, "stored action payload must remain unchanged")
			assert.Equal(t, 1, stored.AuthorizationRevision, "authorization revision must remain unchanged")
			assert.Equal(t, f.owner.ID, stored.InitiatorPrincipalID, "initiator attribution must remain unchanged")
			assert.Equal(t, tc.matchRule, stored.MatchRule)
			assert.Equal(t, tc.subjectRule, stored.SubjectRule)
		})
	}
}

func TestTriggersAuthoring_RejectControlAndFormatCharactersInRules(t *testing.T) {
	badExprs := []struct {
		label string
		expr  string
	}{
		{"nul", "event.type == \"\x00\""},
		{"bel_osc", "event.type == \"\x1b]0;pwned\x07\x1b[2J\""},
		{"ansi_comment", "true // \x1b[31mred"},
		{"vt", "true\x0b"},
		{"ff", "true\x0c"},
		{"del", "event.type == \"a\x7fb\""},
		{"c1_csi", "event.type == \"a\u009b2Jb\""},
		{"bidi_rlo_cf", "event.type == \"a\u202eb\""},
		{"bidi_lri_cf", "event.type == \"a\u2066b\""},
		{"zwsp_cf", "event.type == \"a\u200bb\""},
		{"bom_cf", "\ufefftrue"},
		{"line_sep_zl", "true // \u2028next"},
		{"para_sep_zp", "true // \u2029next"},
		{"lone_cr", "true // benign\r1/1 [cel] forged"},
		{"crlf", "event.type == \"webhook.received\" &&\r\ntrue"},
		{"invalid_utf8", "event.type == \"\xff\""},
	}
	for _, tc := range badExprs {
		t.Run("unit_"+tc.label, func(t *testing.T) {
			assert.Error(t, ValidateTriggerRuleExpr("match.expr", tc.expr))
			assert.Error(t, ValidateTriggerRuleExpr("subject.expr", tc.expr))
		})
	}
	require.NoError(t, ValidateTriggerRuleExpr("match.expr", "event.type == \"webhook.received\" &&\n\ttrue"))

	f := setupTriggersTestFixture(t)
	ctx := context.Background()

	ep := f.seedWebhookEndpoint(t, f.ownerAuth, "ctrl-rule-ep")

	// Multiline rules with \n and \t remain valid at authoring; \r is refused.
	multilineMatch := "event.type == \"webhook.received\" &&\n\thas(event.attributes.subject)"
	multilineSubj := "has(event.subject) ?\n\tstring(event.subject) : \"default\""
	validRec := f.doTrigger(t, f.ownerAuth, "", http.MethodPost, CreateTriggerRequest{
		Name:    "multiline-valid-tr",
		Source:  TriggerSourceSpec{Kind: store.TriggerSourceKindWebhook, ID: ep.ID},
		Match:   &TriggerMatchSpec{Expr: multilineMatch},
		Subject: &TriggerSubjectSpec{Expr: multilineSubj},
		Action:  TriggerActionSpec{Type: "message", AgentID: f.targetAgent.ID, Message: "hi"},
	})
	require.Equal(t, http.StatusCreated, validRec.Code, validRec.Body.String())
	var validTr TriggerResponse
	require.NoError(t, json.Unmarshal(validRec.Body.Bytes(), &validTr))

	// Create and PATCH reject C0 control (including \r) and Unicode Cf characters in match.expr and subject.expr (400).
	for i, bad := range []struct {
		matchExpr string
		subjExpr  string
	}{
		{matchExpr: "event.type == \"\x1b]0;pwned\x07\x1b[2J\"", subjExpr: "\"\x1b[31msubj\""},
		{matchExpr: "event.type == \"a\u202eb\"", subjExpr: "\"subj\u202e\""},
		{matchExpr: "true // \x1b[31mred", subjExpr: "\"subj\" // \u200bzwsp"},
		{matchExpr: "true // \r1/1 [cel] spoof", subjExpr: "\"subj\rspoof\""},
		{matchExpr: "true &&\r\nevent.subject != \"\"", subjExpr: "\"a\" +\r\n\"b\""},
	} {
		badMatchCreate := f.doTrigger(t, f.ownerAuth, "", http.MethodPost, CreateTriggerRequest{
			Name:   fmt.Sprintf("bad-match-ctrl-%d", i),
			Source: TriggerSourceSpec{Kind: store.TriggerSourceKindWebhook, ID: ep.ID},
			Match:  &TriggerMatchSpec{Expr: bad.matchExpr},
			Action: TriggerActionSpec{Type: "message", AgentID: f.targetAgent.ID, Message: "hi"},
		})
		require.Equal(t, http.StatusBadRequest, badMatchCreate.Code, badMatchCreate.Body.String())
		matchErr := decodeTriggerRuleError(t, badMatchCreate)
		assert.Equal(t, apierr.ErrCodeInvalidRule, matchErr.Code)
		assert.Contains(t, matchErr.Message, "match.expr must not contain control or format characters")

		badSubjCreate := f.doTrigger(t, f.ownerAuth, "", http.MethodPost, CreateTriggerRequest{
			Name:    fmt.Sprintf("bad-subj-ctrl-%d", i),
			Source:  TriggerSourceSpec{Kind: store.TriggerSourceKindWebhook, ID: ep.ID},
			Subject: &TriggerSubjectSpec{Expr: bad.subjExpr},
			Action:  TriggerActionSpec{Type: "message", AgentID: f.targetAgent.ID, Message: "hi"},
		})
		require.Equal(t, http.StatusBadRequest, badSubjCreate.Code, badSubjCreate.Body.String())
		subjErr := decodeTriggerRuleError(t, badSubjCreate)
		assert.Equal(t, apierr.ErrCodeValidationError, subjErr.Code)
		assert.Contains(t, subjErr.Message, "subject.expr must not contain control or format characters")

		matchCopy := bad.matchExpr
		patchMatchRec := f.doTrigger(t, f.ownerAuth, validTr.ID, http.MethodPatch, UpdateTriggerRequest{
			Match: &TriggerMatchPatchSpec{Expr: &matchCopy},
		})
		require.Equal(t, http.StatusBadRequest, patchMatchRec.Code, patchMatchRec.Body.String())
		assert.Contains(t, decodeTriggerRuleError(t, patchMatchRec).Message, "match.expr must not contain control or format characters")

		subjCopy := bad.subjExpr
		patchSubjRec := f.doTrigger(t, f.ownerAuth, validTr.ID, http.MethodPatch, UpdateTriggerRequest{
			Subject: &TriggerSubjectPatchSpec{Expr: &subjCopy},
		})
		require.Equal(t, http.StatusBadRequest, patchSubjRec.Code, patchSubjRec.Body.String())
		assert.Contains(t, decodeTriggerRuleError(t, patchSubjRec).Message, "subject.expr must not contain control or format characters")
	}

	// Stored paused trigger with bidi/control characters in MatchRule or SubjectRule is rejected 400 on resume and dispatch PATCH.
	now := time.Now().UTC()
	for _, tc := range []struct {
		name      string
		matchRule string
		subjRule  string
		wantField string
	}{
		{"stored_bidi_match", "event.type == \"a\u202eb\"", "", "match.expr"},
		{"stored_esc_subject", "true", "\"\x1b[2J\"", "subject.expr"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			trID := api.NewUUID()
			require.NoError(t, f.store.CreateTrigger(ctx, &store.Trigger{
				ID:             trID,
				ProjectID:      f.projectID,
				Name:           "paused-ctrl-" + trID[:8],
				Status:         store.TriggerStatusPaused,
				SourceKind:     store.TriggerSourceKindWebhook,
				SourceID:       ep.ID,
				MatchTypes:     []string{"webhook.received"},
				MatchDialect:   "cel",
				MatchRule:      tc.matchRule,
				ActionType:     "message",
				ActionPayload:  `{"agentId":"` + f.targetAgent.ID + `","message":"hi"}`,
				SubjectDialect: "cel",
				SubjectRule:    tc.subjRule,
				SubjectMode:    store.TriggerSubjectModeNew,
				CreatedBy:      f.owner.ID,
				InitiatorAttribution: store.InitiatorAttribution{
					InitiatorPrincipalKind:  "user",
					InitiatorPrincipalID:    f.owner.ID,
					InitiatorCredentialKind: store.InitiatorCredentialKindSession,
					AttributionVersion:      1,
					AuthorizationRevision:   1,
				},
				CreatedAt: now,
				UpdatedAt: now,
			}))

			resumeRec := f.doTrigger(t, f.ownerAuth, trID+"/resume", http.MethodPost, nil)
			require.Equal(t, http.StatusBadRequest, resumeRec.Code, resumeRec.Body.String())
			assert.Contains(t, decodeTriggerRuleError(t, resumeRec).Message, tc.wantField+" must not contain control or format characters")

			dispatchPatchRec := f.doTrigger(t, f.ownerAuth, trID, http.MethodPatch, UpdateTriggerRequest{
				Action: &TriggerActionSpec{Type: "message", AgentID: f.targetAgent.ID, Message: "updated"},
			})
			require.Equal(t, http.StatusBadRequest, dispatchPatchRec.Code, dispatchPatchRec.Body.String())
			assert.Contains(t, decodeTriggerRuleError(t, dispatchPatchRec).Message, tc.wantField+" must not contain control or format characters")

			stored, err := f.store.GetTrigger(ctx, trID)
			require.NoError(t, err)
			assert.Equal(t, store.TriggerStatusPaused, stored.Status)
			assert.Equal(t, 1, stored.AuthorizationRevision)
		})
	}
}

func TestTriggersAuthoring_UninitializedRuleEngineReturnsGeneric500(t *testing.T) {
	f := setupTriggersTestFixture(t)

	ep := f.seedWebhookEndpoint(t, f.ownerAuth, "uninit-engine-ep")

	baseRec := f.doTrigger(t, f.ownerAuth, "", http.MethodPost, CreateTriggerRequest{
		Name:   "uninit-base-tr",
		Source: TriggerSourceSpec{Kind: store.TriggerSourceKindWebhook, ID: ep.ID},
		Match:  &TriggerMatchSpec{Expr: "true"},
		Action: TriggerActionSpec{Type: "message", AgentID: f.targetAgent.ID, Message: "hi"},
	})
	require.Equal(t, http.StatusCreated, baseRec.Code, baseRec.Body.String())
	var baseTr TriggerResponse
	require.NoError(t, json.Unmarshal(baseRec.Body.Bytes(), &baseTr))
	require.Equal(t, http.StatusOK, f.doTrigger(t, f.ownerAuth, baseTr.ID+"/pause", http.MethodPost, nil).Code)

	origRules, origTriggerRules := f.deps.ruleEngine, f.deps.trigRules
	t.Cleanup(func() {
		f.deps.ruleEngine = origRules
		f.deps.trigRules = origTriggerRules
	})

	assertGeneric500 := func(t *testing.T, rec *httptest.ResponseRecorder) {
		t.Helper()
		require.Equal(t, http.StatusInternalServerError, rec.Code, rec.Body.String())
		eb := decodeTriggerRuleError(t, rec)
		assert.Equal(t, apierr.ErrCodeInternalError, eb.Code)
		assert.Equal(t, "Internal server error", eb.Message)
		assert.Empty(t, eb.Details)
		assert.NotContains(t, rec.Body.String(), "not initialized")
		assert.NotContains(t, rec.Body.String(), "unknown CEL environment")
		assert.NotContains(t, rec.Body.String(), apierr.ErrCodeInvalidRule)
	}

	// 1. Nil rule engine state -> 500 Internal server error (never 400 invalid_rule or internal text).
	f.deps.ruleEngine = nil
	f.deps.trigRules = nil

	assertGeneric500(t, f.doTrigger(t, f.ownerAuth, "", http.MethodPost, CreateTriggerRequest{
		Name:   "uninit-create",
		Source: TriggerSourceSpec{Kind: store.TriggerSourceKindWebhook, ID: ep.ID},
		Match:  &TriggerMatchSpec{Expr: "true"},
		Action: TriggerActionSpec{Type: "message", AgentID: f.targetAgent.ID, Message: "hi"},
	}))

	newExpr := `event.type == "webhook.received"`
	assertGeneric500(t, f.doTrigger(t, f.ownerAuth, baseTr.ID, http.MethodPatch, UpdateTriggerRequest{
		Match: &TriggerMatchPatchSpec{Expr: &newExpr},
	}))

	assertGeneric500(t, f.doTrigger(t, f.ownerAuth, baseTr.ID+"/resume", http.MethodPost, nil))

	// 2. Half-initialized state (s.rules grants "trigger" but s.triggerRules is nil) -> generic 500.
	misEng := newBareTestRuleEngine(t)
	require.NoError(t, misEng.AllowConsumerDialects(triggerrule.ConsumerName, ruleengine.Grant(ruleengine.DialectCEL)))
	f.deps.ruleEngine = misEng
	f.deps.trigRules = nil

	assertGeneric500(t, f.doTrigger(t, f.ownerAuth, "", http.MethodPost, CreateTriggerRequest{
		Name:   "misconfig-create",
		Source: TriggerSourceSpec{Kind: store.TriggerSourceKindWebhook, ID: ep.ID},
		Match:  &TriggerMatchSpec{Expr: "true"},
		Action: TriggerActionSpec{Type: "message", AgentID: f.targetAgent.ID, Message: "hi"},
	}))

	// 3. Direct writeTriggerRuleError check on an arbitrary unexpected internal error -> generic 500, no text leak.
	rec := httptest.NewRecorder()
	WriteTriggerRuleError(rec, "match", fmt.Errorf("ruleengine: unknown CEL environment %q", "trigger"))
	assertGeneric500(t, rec)
}

func TestTriggersAuthoring_MatchRulesArrayAndScalarSugarMirrorAndAmbiguousMatch(t *testing.T) {
	f := setupTriggersTestFixture(t)
	ctx := context.Background()

	// 1. Read normalization helper triggerMatchRules (§2.1, R1 fail-closed):
	//    - MatchRulesCorrupt returns ErrCorruptTriggerMatchRules (never falls open to MatchRule or nil)
	//    - non-empty MatchRules wins over legacy scalar columns and defaults empty dialect to "cel"
	//    - defensive non-empty MatchRule normalizes to 1-element slice
	//    - empty returns (nil, nil)
	corruptNorm, corruptErr := TriggerMatchRules(store.Trigger{
		MatchRule:         "true",
		MatchRulesCorrupt: true,
	})
	assert.Nil(t, corruptNorm)
	require.ErrorIs(t, corruptErr, triggerrule.ErrCorruptMatchRules)
	reason, isSkip := triggerrule.SkipReason(corruptErr)
	assert.True(t, isSkip)
	assert.Equal(t, triggerrule.SkipReasonEvalFailed, reason)

	normMulti, err := TriggerMatchRules(store.Trigger{
		MatchDialect: "cel",
		MatchRule:    "legacy-ignored",
		MatchRules: []store.TriggerMatchRule{
			{Dialect: "", Expr: "a"},
			{Dialect: "system_one", Expr: "b"},
		},
	})
	require.NoError(t, err)
	assert.Equal(t, []triggerrule.Rule{
		{Dialect: "cel", Expr: "a"},
		{Dialect: "system_one", Expr: "b"},
	}, normMulti)

	normScalar, err := TriggerMatchRules(store.Trigger{
		MatchRule: "event.type == 'webhook.received'",
	})
	require.NoError(t, err)
	assert.Equal(t, []triggerrule.Rule{
		{Dialect: "cel", Expr: "event.type == 'webhook.received'"},
	}, normScalar)

	normEmpty, err := TriggerMatchRules(store.Trigger{})
	require.NoError(t, err)
	assert.Nil(t, normEmpty)

	ep := f.seedWebhookEndpoint(t, f.ownerAuth, "rules-array-ep")

	// 2. Multi-element rules[] create -> preserves order, defaults dialect to "cel", omits scalar mirror.
	multiRec := f.doTrigger(t, f.ownerAuth, "", http.MethodPost, CreateTriggerRequest{
		Name:   "multi-rule-tr",
		Source: TriggerSourceSpec{Kind: store.TriggerSourceKindWebhook, ID: ep.ID},
		Match: &TriggerMatchSpec{
			Types: []string{"webhook.received"},
			Rules: []TriggerMatchRuleSpec{
				{Expr: `event.attributes["branch"] == "main"`},
				{Dialect: "cel", Expr: `has(event.payload.pr)`},
			},
		},
		Action: TriggerActionSpec{Type: "message", AgentID: f.targetAgent.ID, Message: "ship it"},
	})
	require.Equal(t, http.StatusCreated, multiRec.Code, multiRec.Body.String())
	var multiResp TriggerResponse
	require.NoError(t, json.Unmarshal(multiRec.Body.Bytes(), &multiResp))
	wantMultiRules := []TriggerMatchRuleSpec{
		{Dialect: "cel", Expr: `event.attributes["branch"] == "main"`},
		{Dialect: "cel", Expr: `has(event.payload.pr)`},
	}
	assert.Equal(t, wantMultiRules, multiResp.Match.Rules)
	assert.Empty(t, multiResp.Match.Dialect)
	assert.Empty(t, multiResp.Match.Expr)

	var rawMulti map[string]any
	require.NoError(t, json.Unmarshal(multiRec.Body.Bytes(), &rawMulti))
	rawMultiMatch := rawMulti["match"].(map[string]any)
	assert.NotContains(t, rawMultiMatch, "dialect")
	assert.NotContains(t, rawMultiMatch, "expr")

	getMultiRec := f.doTrigger(t, f.ownerAuth, multiResp.ID, http.MethodGet, nil)
	require.Equal(t, http.StatusOK, getMultiRec.Code)
	var getMultiResp TriggerResponse
	require.NoError(t, json.Unmarshal(getMultiRec.Body.Bytes(), &getMultiResp))
	assert.Equal(t, wantMultiRules, getMultiResp.Match.Rules)
	assert.Empty(t, getMultiResp.Match.Dialect)
	assert.Empty(t, getMultiResp.Match.Expr)

	// 3. Scalar sugar create -> stored as 1-element MatchRules, response carries rules[] AND mirrors dialect/expr.
	scalarExpr := `event.attributes["env"] == "prod"`
	scalarRec := f.doTrigger(t, f.ownerAuth, "", http.MethodPost, CreateTriggerRequest{
		Name:   "scalar-sugar-tr",
		Source: TriggerSourceSpec{Kind: store.TriggerSourceKindWebhook, ID: ep.ID},
		Match:  &TriggerMatchSpec{Expr: scalarExpr},
		Action: TriggerActionSpec{Type: "message", AgentID: f.targetAgent.ID, Message: "prod"},
	})
	require.Equal(t, http.StatusCreated, scalarRec.Code, scalarRec.Body.String())
	var scalarResp TriggerResponse
	require.NoError(t, json.Unmarshal(scalarRec.Body.Bytes(), &scalarResp))
	assert.Equal(t, []TriggerMatchRuleSpec{{Dialect: "cel", Expr: scalarExpr}}, scalarResp.Match.Rules)
	assert.Equal(t, "cel", scalarResp.Match.Dialect)
	assert.Equal(t, scalarExpr, scalarResp.Match.Expr)

	// 4. Empty rules: [] + empty expr -> Types-only trigger with non-null rules: [] and no scalar mirror.
	emptyRulesRec := f.doTrigger(t, f.ownerAuth, "", http.MethodPost, CreateTriggerRequest{
		Name:   "empty-rules-tr",
		Source: TriggerSourceSpec{Kind: store.TriggerSourceKindWebhook, ID: ep.ID},
		Match: &TriggerMatchSpec{
			Types: []string{"webhook.received"},
			Rules: []TriggerMatchRuleSpec{},
		},
		Action: TriggerActionSpec{Type: "message", AgentID: f.targetAgent.ID, Message: "types-only"},
	})
	require.Equal(t, http.StatusCreated, emptyRulesRec.Code, emptyRulesRec.Body.String())
	var rawEmpty map[string]any
	require.NoError(t, json.Unmarshal(emptyRulesRec.Body.Bytes(), &rawEmpty))
	rawEmptyMatch := rawEmpty["match"].(map[string]any)
	assert.Equal(t, []any{}, rawEmptyMatch["rules"])
	assert.NotContains(t, rawEmptyMatch, "dialect")
	assert.NotContains(t, rawEmptyMatch, "expr")

	// 5. Defensive legacy row read via GET /triggers/{id} mirrors 1-element rule.
	legacyID := api.NewUUID()
	now := time.Now().UTC()
	require.NoError(t, f.store.CreateTrigger(ctx, &store.Trigger{
		ID:            legacyID,
		ProjectID:     f.projectID,
		Name:          "defensive-legacy-tr",
		Status:        store.TriggerStatusPaused,
		SourceKind:    store.TriggerSourceKindWebhook,
		SourceID:      ep.ID,
		MatchTypes:    []string{"webhook.received"},
		MatchRule:     "true",
		ActionType:    "message",
		ActionPayload: `{"agentId":"` + f.targetAgent.ID + `","message":"hi"}`,
		SubjectMode:   store.TriggerSubjectModeNew,
		CreatedBy:     f.owner.ID,
		InitiatorAttribution: store.InitiatorAttribution{
			InitiatorPrincipalKind:  "user",
			InitiatorPrincipalID:    f.owner.ID,
			InitiatorCredentialKind: store.InitiatorCredentialKindSession,
			AttributionVersion:      1,
			AuthorizationRevision:   1,
		},
		CreatedAt: now,
		UpdatedAt: now,
	}))
	legacyGetRec := f.doTrigger(t, f.ownerAuth, legacyID, http.MethodGet, nil)
	require.Equal(t, http.StatusOK, legacyGetRec.Code, legacyGetRec.Body.String())
	var legacyResp TriggerResponse
	require.NoError(t, json.Unmarshal(legacyGetRec.Body.Bytes(), &legacyResp))
	assert.Equal(t, []TriggerMatchRuleSpec{{Dialect: "cel", Expr: "true"}}, legacyResp.Match.Rules)
	assert.Equal(t, "cel", legacyResp.Match.Dialect)
	assert.Equal(t, "true", legacyResp.Match.Expr)

	// 6. Ambiguous match requests (mixing rules[] and scalar dialect/expr) -> 400 invalid_rule {category: ambiguous_match}.
	sendRawTrigger := func(method, triggerPath, rawJSON string) *httptest.ResponseRecorder {
		path := "/api/v1/projects/" + f.projectID + "/triggers"
		if triggerPath != "" {
			path += "/" + triggerPath
		}
		req := httptest.NewRequest(method, path, strings.NewReader(rawJSON))
		req.Header.Set("Content-Type", "application/json")
		reqCtx := f.deps.env.Callers.WithContext(req.Context(), f.ownerAuth)
		rec := httptest.NewRecorder()
		f.svc.HandleTriggers(rec, req.WithContext(reqCtx), f.projectID, triggerPath)
		return rec
	}

	assertAmbiguous := func(t *testing.T, rec *httptest.ResponseRecorder) {
		t.Helper()
		require.Equal(t, http.StatusBadRequest, rec.Code, rec.Body.String())
		eb := decodeTriggerRuleError(t, rec)
		assert.Equal(t, apierr.ErrCodeInvalidRule, eb.Code)
		assert.Equal(t, "match", eb.Details["field"])
		assert.Equal(t, "ambiguous_match", eb.Details["category"])
	}

	for _, rawCreate := range []string{
		`{"name":"ambig-1","source":{"kind":"webhook","id":"` + ep.ID + `"},"match":{"expr":"true","rules":[{"dialect":"cel","expr":"true"}]},"action":{"type":"message","agentId":"` + f.targetAgent.ID + `","message":"hi"}}`,
		`{"name":"ambig-2","source":{"kind":"webhook","id":"` + ep.ID + `"},"match":{"expr":"true","rules":[]},"action":{"type":"message","agentId":"` + f.targetAgent.ID + `","message":"hi"}}`,
		`{"name":"ambig-3","source":{"kind":"webhook","id":"` + ep.ID + `"},"match":{"dialect":"cel","rules":[{"expr":"true"}]},"action":{"type":"message","agentId":"` + f.targetAgent.ID + `","message":"hi"}}`,
	} {
		assertAmbiguous(t, sendRawTrigger(http.MethodPost, "", rawCreate))
	}

	for _, rawPatch := range []string{
		`{"match":{"expr":"true","rules":[{"dialect":"cel","expr":"true"}]}}`,
		`{"match":{"dialect":"cel","rules":[{"dialect":"cel","expr":"true"}]}}`,
		`{"match":{"dialect":"cel"}}`, // scalar dialect-only patch over a 2-element trigger
	} {
		assertAmbiguous(t, sendRawTrigger(http.MethodPatch, multiResp.ID, rawPatch))
	}

	// 7. Empty or whitespace-only scalar fields alongside rules[] behave identically on create and PATCH (O4).
	sameMatchCreateRec := sendRawTrigger(http.MethodPost, "", `{"name":"trimmed-scalar-with-rules","source":{"kind":"webhook","id":"`+ep.ID+`"},"match":{"dialect":"","expr":"   ","rules":[{"dialect":"cel","expr":"true"}]},"action":{"type":"message","agentId":"`+f.targetAgent.ID+`","message":"hi"}}`)
	require.Equal(t, http.StatusCreated, sameMatchCreateRec.Code, sameMatchCreateRec.Body.String())
	var sameMatchCreated TriggerResponse
	require.NoError(t, json.Unmarshal(sameMatchCreateRec.Body.Bytes(), &sameMatchCreated))
	assert.Equal(t, []TriggerMatchRuleSpec{{Dialect: "cel", Expr: "true"}}, sameMatchCreated.Match.Rules)

	sameMatchPatchRec := sendRawTrigger(http.MethodPatch, multiResp.ID, `{"match":{"dialect":"","expr":"   ","rules":[{"dialect":"cel","expr":"true"}]}}`)
	require.Equal(t, http.StatusOK, sameMatchPatchRec.Code, sameMatchPatchRec.Body.String())
}

func TestTriggersAuthoring_CorruptStoredMatchRulesFailsClosed(t *testing.T) {
	f := setupTriggersTestFixture(t)
	ctx := context.Background()

	ep := f.seedWebhookEndpoint(t, f.ownerAuth, "corrupt-rules-ep")

	createRec := f.doTrigger(t, f.ownerAuth, "", http.MethodPost, CreateTriggerRequest{
		Name:   "corrupt-stored-tr",
		Source: TriggerSourceSpec{Kind: store.TriggerSourceKindWebhook, ID: ep.ID},
		Match: &TriggerMatchSpec{
			Rules: []TriggerMatchRuleSpec{
				{Dialect: "cel", Expr: `event.attributes["env"] == "prod"`},
			},
		},
		Action: TriggerActionSpec{Type: "message", AgentID: f.targetAgent.ID, Message: "prod-only"},
	})
	require.Equal(t, http.StatusCreated, createRec.Code, createRec.Body.String())
	var created TriggerResponse
	require.NoError(t, json.Unmarshal(createRec.Body.Bytes(), &created))

	// Corrupt match_rules directly in SQL storage to simulate DB-level corruption
	// (including empty-object and renamed-field JSON arrays alongside malformed JSON).
	cs := f.store.(*entadapter.CompositeStore)
	setRawMatchRules := func(raw string) {
		t.Helper()
		if cs.Dialect() == "postgres" {
			_, err := cs.DB().ExecContext(ctx, "UPDATE triggers SET match_rules = $1 WHERE id = $2", raw, created.ID)
			require.NoError(t, err)
		} else {
			_, err := cs.DB().ExecContext(ctx, "UPDATE triggers SET match_rules = ? WHERE id = ?", raw, created.ID)
			require.NoError(t, err)
		}
	}
	for _, probeRaw := range []string{`[{}]`, `[{"dialect":"cel","expression":"x"}]`} {
		setRawMatchRules(probeRaw)
		probeStored, gErr := f.store.GetTrigger(ctx, created.ID)
		require.NoError(t, gErr)
		assert.True(t, probeStored.MatchRulesCorrupt, "probe payload %s must be marked corrupt", probeRaw)
		assert.Nil(t, probeStored.MatchRules)
		pNorm, pErr := TriggerMatchRules(*probeStored)
		assert.Nil(t, pNorm)
		require.ErrorIs(t, pErr, triggerrule.ErrCorruptMatchRules)
	}
	const secretCorruptPayload = "{corrupt-unparseable-raw-db-secret"
	setRawMatchRules(secretCorruptPayload)

	storedCorrupt, err := f.store.GetTrigger(ctx, created.ID)
	require.NoError(t, err)
	assert.True(t, storedCorrupt.MatchRulesCorrupt)
	assert.Nil(t, storedCorrupt.MatchRules)
	normRules, normErr := TriggerMatchRules(*storedCorrupt)
	assert.Nil(t, normRules)
	require.ErrorIs(t, normErr, triggerrule.ErrCorruptMatchRules)

	// 1. GET /triggers/{id} and GET /triggers surface a content-free broken-rule state (never raw DB bytes, never healthy Types-only).
	getRec := f.doTrigger(t, f.ownerAuth, created.ID, http.MethodGet, nil)
	require.Equal(t, http.StatusOK, getRec.Code, getRec.Body.String())
	assert.NotContains(t, getRec.Body.String(), "corrupt-unparseable-raw-db-secret")
	var getResp TriggerResponse
	require.NoError(t, json.Unmarshal(getRec.Body.Bytes(), &getResp))
	assert.True(t, getResp.Match.RulesBroken)
	assert.Empty(t, getResp.Match.Rules)
	assert.Empty(t, getResp.Match.Dialect)
	assert.Empty(t, getResp.Match.Expr)

	listRec := f.doTrigger(t, f.ownerAuth, "", http.MethodGet, nil)
	require.Equal(t, http.StatusOK, listRec.Code, listRec.Body.String())
	assert.NotContains(t, listRec.Body.String(), "corrupt-unparseable-raw-db-secret")
	var listResp ListTriggersResponse
	require.NoError(t, json.Unmarshal(listRec.Body.Bytes(), &listResp))
	require.Len(t, listResp.Triggers, 1)
	assert.True(t, listResp.Triggers[0].Match.RulesBroken)

	assertCorruptRefusal := func(t *testing.T, rec *httptest.ResponseRecorder) {
		t.Helper()
		require.Equal(t, http.StatusBadRequest, rec.Code, rec.Body.String())
		assert.NotContains(t, rec.Body.String(), "corrupt-unparseable-raw-db-secret")
		eb := decodeTriggerRuleError(t, rec)
		assert.Equal(t, apierr.ErrCodeInvalidRule, eb.Code)
		assert.Contains(t, eb.Message, "[element 1]")
		elems, ok := eb.Details["elements"].([]any)
		require.True(t, ok)
		require.Len(t, elems, 1)
		e1 := elems[0].(map[string]any)
		assert.Equal(t, float64(1), e1["element"])
		assert.Equal(t, "corrupt_storage", e1["category"])
		assert.NotContains(t, eb.Details, "line", "corrupt_storage details must omit placeholder line (ptone/scion#11120)")
		assert.NotContains(t, eb.Details, "column", "corrupt_storage details must omit placeholder column (ptone/scion#11120)")
		assert.NotContains(t, e1, "line", "corrupt_storage element must omit placeholder line (ptone/scion#11120)")
		assert.NotContains(t, e1, "column", "corrupt_storage element must omit placeholder column (ptone/scion#11120)")
	}

	// 2. Dispatch-relevant PATCHes without replacing match.rules are refused 400 invalid_rule.
	newTypes := []string{"webhook.deploy.*"}
	celDialect := "cel"
	newSubj := `event.subject`
	assertCorruptRefusal(t, f.doTrigger(t, f.adminAuth, created.ID, http.MethodPatch, UpdateTriggerRequest{
		Action: &TriggerActionSpec{Type: "message", AgentID: f.targetAgent.ID, Message: "must-refuse"},
	}))
	assertCorruptRefusal(t, f.doTrigger(t, f.adminAuth, created.ID, http.MethodPatch, UpdateTriggerRequest{
		Match: &TriggerMatchPatchSpec{Types: &newTypes},
	}))
	assertCorruptRefusal(t, f.doTrigger(t, f.adminAuth, created.ID, http.MethodPatch, UpdateTriggerRequest{
		Match: &TriggerMatchPatchSpec{Dialect: &celDialect},
	}))
	assertCorruptRefusal(t, f.doTrigger(t, f.adminAuth, created.ID, http.MethodPatch, UpdateTriggerRequest{
		Subject: &TriggerSubjectPatchSpec{Expr: &newSubj},
	}))

	// 3. Metadata-only PATCH and pause succeed so operators can quarantine; resume is refused while still corrupt.
	desc := "quarantined corrupt rule"
	metaRec := f.doTrigger(t, f.ownerAuth, created.ID, http.MethodPatch, UpdateTriggerRequest{Description: &desc})
	require.Equal(t, http.StatusOK, metaRec.Code, metaRec.Body.String())
	pauseRec := f.doTrigger(t, f.ownerAuth, created.ID+"/pause", http.MethodPost, nil)
	require.Equal(t, http.StatusOK, pauseRec.Code, pauseRec.Body.String())
	assertCorruptRefusal(t, f.doTrigger(t, f.ownerAuth, created.ID+"/resume", http.MethodPost, nil))

	// 4. Replacing match.rules via PATCH repairs storage, clears rulesBroken, and allows resume.
	repairedRules := []TriggerMatchRuleSpec{{Dialect: "cel", Expr: `event.attributes["env"] == "prod"`}}
	repairRec := f.doTrigger(t, f.ownerAuth, created.ID, http.MethodPatch, UpdateTriggerRequest{
		Match: &TriggerMatchPatchSpec{Rules: &repairedRules},
	})
	require.Equal(t, http.StatusOK, repairRec.Code, repairRec.Body.String())
	var repairedResp TriggerResponse
	require.NoError(t, json.Unmarshal(repairRec.Body.Bytes(), &repairedResp))
	assert.False(t, repairedResp.Match.RulesBroken)
	assert.Equal(t, repairedRules, repairedResp.Match.Rules)

	resumeOKRec := f.doTrigger(t, f.ownerAuth, created.ID+"/resume", http.MethodPost, nil)
	require.Equal(t, http.StatusOK, resumeOKRec.Code, resumeOKRec.Body.String())
}

// TestWriteCorruptTriggerMatchRulesError_OmitsPositionKeys verifies ptone/scion#11120:
// storage-corruption match-rules errors must not emit placeholder line/column
// position keys in details or details.elements[0].
func TestWriteCorruptTriggerMatchRulesError_OmitsPositionKeys(t *testing.T) {
	rec := httptest.NewRecorder()
	WriteCorruptTriggerMatchRulesError(rec)

	require.Equal(t, http.StatusBadRequest, rec.Code, rec.Body.String())
	eb := decodeTriggerRuleError(t, rec)
	assert.Equal(t, apierr.ErrCodeInvalidRule, eb.Code)
	assert.Equal(t, "corrupt_storage", eb.Details["category"])
	assert.NotContains(t, eb.Details, "line")
	assert.NotContains(t, eb.Details, "column")

	elems, ok := eb.Details["elements"].([]any)
	require.True(t, ok)
	require.Len(t, elems, 1)
	e1, ok := elems[0].(map[string]any)
	require.True(t, ok)
	assert.Equal(t, float64(1), e1["element"])
	assert.Equal(t, "corrupt_storage", e1["category"])
	assert.NotContains(t, e1, "line")
	assert.NotContains(t, e1, "column")
}

func TestTriggersAuthoring_MatchRulesCompileAllFailingElementsAndCaps(t *testing.T) {
	f := setupTriggersTestFixture(t)
	ctx := context.Background()

	ep := f.seedWebhookEndpoint(t, f.ownerAuth, "compile-all-ep")

	mixedBadRules := []TriggerMatchRuleSpec{
		{Dialect: "cel", Expr: `event.type == "webhook.received"`},                             // element 1: valid
		{Dialect: "cel", Expr: "true &&\nstring(event.subject)"},                               // element 2: non-bool type error on multiline expr
		{Dialect: "system_one", Expr: "Does this PR touch authentication?"},                    // element 3: ungranted dialect -> dialect_not_allowed
		{Dialect: "cel", Expr: "event.type == \"a\u202eb\""},                                   // element 4: bidi format character
		{Dialect: "Bad-Dialect", Expr: "true"},                                                 // element 5: invalid dialect identifier
		{Dialect: "cel", Expr: `"` + strings.Repeat("x", triggerrule.MaxMatchRuleBytes) + `"`}, // element 6: > 4096 bytes
	}

	assertAllElementsReported := func(t *testing.T, rec *httptest.ResponseRecorder) {
		t.Helper()
		require.Equal(t, http.StatusBadRequest, rec.Code, rec.Body.String())
		eb := decodeTriggerRuleError(t, rec)
		assert.Equal(t, apierr.ErrCodeInvalidRule, eb.Code)
		assert.Equal(t, "match", eb.Details["field"])
		assert.Contains(t, eb.Message, "[element 2]")
		assert.Contains(t, eb.Message, "[element 3]")
		assert.NotContains(t, eb.Message, "[element 0]")

		rawElems, ok := eb.Details["elements"].([]any)
		require.True(t, ok, "details.elements must be a JSON array: %v", eb.Details)
		require.Len(t, rawElems, 5, "all 5 failing elements (1-based indices 2..6) must be reported together")

		e1 := rawElems[0].(map[string]any)
		assert.Equal(t, float64(2), e1["element"])
		assert.Equal(t, "type", e1["category"])
		assert.NotEmpty(t, e1["message"])
		assert.GreaterOrEqual(t, e1["line"].(float64), float64(1))
		assert.GreaterOrEqual(t, e1["column"].(float64), float64(1))

		e2 := rawElems[1].(map[string]any)
		assert.Equal(t, float64(3), e2["element"])
		assert.Equal(t, "system_one", e2["dialect"])
		assert.Equal(t, ruleengine.ReasonUnknownDialect, e2["reason"])

		e3 := rawElems[2].(map[string]any)
		assert.Equal(t, float64(4), e3["element"])
		assert.Equal(t, "control_characters", e3["category"])
		assert.Contains(t, e3["message"], "control or format characters")

		e4 := rawElems[3].(map[string]any)
		assert.Equal(t, float64(5), e4["element"])
		assert.Equal(t, "dialect", e4["category"])

		e5 := rawElems[4].(map[string]any)
		assert.Equal(t, float64(6), e5["element"])
		assert.Equal(t, "size", e5["category"])
	}

	// 1. Create reports ALL failing elements in one 400 invalid_rule response.
	badCreateRec := f.doTrigger(t, f.ownerAuth, "", http.MethodPost, CreateTriggerRequest{
		Name:   "all-bad-create",
		Source: TriggerSourceSpec{Kind: store.TriggerSourceKindWebhook, ID: ep.ID},
		Match:  &TriggerMatchSpec{Rules: mixedBadRules},
		Action: TriggerActionSpec{Type: "message", AgentID: f.targetAgent.ID, Message: "hi"},
	})
	assertAllElementsReported(t, badCreateRec)

	// 2. PATCH reports ALL failing elements and leaves stored trigger untouched.
	eightValid := make([]TriggerMatchRuleSpec, triggerrule.MaxMatchRules)
	for i := range eightValid {
		eightValid[i] = TriggerMatchRuleSpec{
			Dialect: "cel",
			Expr:    fmt.Sprintf(`event.attributes["k%d"] != "drop"`, i),
		}
	}
	okEightRec := f.doTrigger(t, f.ownerAuth, "", http.MethodPost, CreateTriggerRequest{
		Name:   "eight-rules-ok",
		Source: TriggerSourceSpec{Kind: store.TriggerSourceKindWebhook, ID: ep.ID},
		Match:  &TriggerMatchSpec{Rules: eightValid},
		Action: TriggerActionSpec{Type: "message", AgentID: f.targetAgent.ID, Message: "hi"},
	})
	require.Equal(t, http.StatusCreated, okEightRec.Code, okEightRec.Body.String())
	var okEightTr TriggerResponse
	require.NoError(t, json.Unmarshal(okEightRec.Body.Bytes(), &okEightTr))
	assert.Len(t, okEightTr.Match.Rules, triggerrule.MaxMatchRules)

	badPatchRec := f.doTrigger(t, f.ownerAuth, okEightTr.ID, http.MethodPatch, UpdateTriggerRequest{
		Match: &TriggerMatchPatchSpec{Rules: &mixedBadRules},
	})
	assertAllElementsReported(t, badPatchRec)

	// 3. Resume on a paused trigger with multiple failing stored elements reports ALL failing elements.
	pausedBadID := api.NewUUID()
	now := time.Now().UTC()
	storedBadRules := make([]store.TriggerMatchRule, len(mixedBadRules))
	for i, r := range mixedBadRules {
		storedBadRules[i] = store.TriggerMatchRule{Dialect: r.Dialect, Expr: r.Expr}
	}
	require.NoError(t, f.store.CreateTrigger(ctx, &store.Trigger{
		ID:            pausedBadID,
		ProjectID:     f.projectID,
		Name:          "paused-multi-bad",
		Status:        store.TriggerStatusPaused,
		SourceKind:    store.TriggerSourceKindWebhook,
		SourceID:      ep.ID,
		MatchTypes:    []string{"webhook.received"},
		MatchRules:    storedBadRules,
		ActionType:    "message",
		ActionPayload: `{"agentId":"` + f.targetAgent.ID + `","message":"hi"}`,
		SubjectMode:   store.TriggerSubjectModeNew,
		CreatedBy:     f.owner.ID,
		InitiatorAttribution: store.InitiatorAttribution{
			InitiatorPrincipalKind:  "user",
			InitiatorPrincipalID:    f.owner.ID,
			InitiatorCredentialKind: store.InitiatorCredentialKindSession,
			AttributionVersion:      1,
			AuthorizationRevision:   1,
		},
		CreatedAt: now,
		UpdatedAt: now,
	}))
	assertAllElementsReported(t, f.doTrigger(t, f.ownerAuth, pausedBadID+"/resume", http.MethodPost, nil))

	// 4. Nine elements -> 400 invalid_rule with category == "size".
	nineRules := make([]TriggerMatchRuleSpec, triggerrule.MaxMatchRules+1)
	for i := range nineRules {
		nineRules[i] = TriggerMatchRuleSpec{Dialect: "cel", Expr: "true"}
	}
	nineRec := f.doTrigger(t, f.ownerAuth, "", http.MethodPost, CreateTriggerRequest{
		Name:   "nine-rules-bad",
		Source: TriggerSourceSpec{Kind: store.TriggerSourceKindWebhook, ID: ep.ID},
		Match:  &TriggerMatchSpec{Rules: nineRules},
		Action: TriggerActionSpec{Type: "message", AgentID: f.targetAgent.ID, Message: "hi"},
	})
	require.Equal(t, http.StatusBadRequest, nineRec.Code, nineRec.Body.String())
	nineErr := decodeTriggerRuleError(t, nineRec)
	assert.Equal(t, apierr.ErrCodeInvalidRule, nineErr.Code)
	assert.Equal(t, "size", nineErr.Details["category"])
	assert.Equal(t, float64(triggerrule.MaxMatchRules+1), nineErr.Details["count"])

	// 5. Encoded JSON list > 16 KiB across <= 8 valid <= 4096-byte elements -> 400 invalid_rule {category: "size"}.
	bigValidExpr := fmt.Sprintf(`event.subject != "%s"`, strings.Repeat("z", 3600))
	require.LessOrEqual(t, len(bigValidExpr), triggerrule.MaxMatchRuleBytes)
	fiveBigRules := make([]TriggerMatchRuleSpec, 5)
	for i := range fiveBigRules {
		fiveBigRules[i] = TriggerMatchRuleSpec{Dialect: "cel", Expr: bigValidExpr}
	}
	over16KiBRec := f.doTrigger(t, f.ownerAuth, "", http.MethodPost, CreateTriggerRequest{
		Name:   "over-16kib-rules",
		Source: TriggerSourceSpec{Kind: store.TriggerSourceKindWebhook, ID: ep.ID},
		Match:  &TriggerMatchSpec{Rules: fiveBigRules},
		Action: TriggerActionSpec{Type: "message", AgentID: f.targetAgent.ID, Message: "hi"},
	})
	require.Equal(t, http.StatusBadRequest, over16KiBRec.Code, over16KiBRec.Body.String())
	over16Err := decodeTriggerRuleError(t, over16KiBRec)
	assert.Equal(t, apierr.ErrCodeInvalidRule, over16Err.Code)
	assert.Equal(t, "size", over16Err.Details["category"])
}

func TestTriggersAuthoring_MatchRulesRevisionBumpAndBrokenElementGuard(t *testing.T) {
	f := setupTriggersTestFixture(t)
	ctx := context.Background()

	ep := f.seedWebhookEndpoint(t, f.ownerAuth, "rev-bump-ep")

	ruleA := TriggerMatchRuleSpec{Dialect: "cel", Expr: `event.attributes["branch"] == "main"`}
	ruleB := TriggerMatchRuleSpec{Dialect: "cel", Expr: `has(event.payload.pr)`}

	createRec := f.doTrigger(t, f.ownerAuth, "", http.MethodPost, CreateTriggerRequest{
		Name:   "rev-array-tr",
		Source: TriggerSourceSpec{Kind: store.TriggerSourceKindWebhook, ID: ep.ID},
		Match:  &TriggerMatchSpec{Rules: []TriggerMatchRuleSpec{ruleA, ruleB}},
		Action: TriggerActionSpec{Type: "message", AgentID: f.targetAgent.ID, Message: "v1"},
	})
	require.Equal(t, http.StatusCreated, createRec.Code, createRec.Body.String())
	var created TriggerResponse
	require.NoError(t, json.Unmarshal(createRec.Body.Bytes(), &created))
	assert.Equal(t, 1, created.AuthorizationRevision)

	// 1. Reordering [A, B] -> [B, A] bumps authorization_revision and re-attributes initiator to admin.
	reordered := []TriggerMatchRuleSpec{ruleB, ruleA}
	reorderRec := f.doTrigger(t, f.adminAuth, created.ID, http.MethodPatch, UpdateTriggerRequest{
		Match: &TriggerMatchPatchSpec{Rules: &reordered},
	})
	require.Equal(t, http.StatusOK, reorderRec.Code, reorderRec.Body.String())
	storedAfterReorder, err := f.store.GetTrigger(ctx, created.ID)
	require.NoError(t, err)
	assert.Equal(t, 2, storedAfterReorder.AuthorizationRevision)
	assert.Equal(t, f.admin.ID, storedAfterReorder.InitiatorPrincipalID)
	assert.Equal(t, []store.TriggerMatchRule{
		{Dialect: "cel", Expr: ruleB.Expr},
		{Dialect: "cel", Expr: ruleA.Expr},
	}, storedAfterReorder.MatchRules)

	// 2. Editing element text bumps authorization_revision and re-attributes initiator back to owner.
	editedText := []TriggerMatchRuleSpec{
		ruleB,
		{Dialect: "cel", Expr: `event.attributes["branch"] == "release"`},
	}
	editTextRec := f.doTrigger(t, f.ownerAuth, created.ID, http.MethodPatch, UpdateTriggerRequest{
		Match: &TriggerMatchPatchSpec{Rules: &editedText},
	})
	require.Equal(t, http.StatusOK, editTextRec.Code, editTextRec.Body.String())
	storedAfterText, err := f.store.GetTrigger(ctx, created.ID)
	require.NoError(t, err)
	assert.Equal(t, 3, storedAfterText.AuthorizationRevision)
	assert.Equal(t, f.owner.ID, storedAfterText.InitiatorPrincipalID)

	// 3. Adding a third element bumps authorization_revision and re-attributes initiator to admin.
	threeRules := append(append([]TriggerMatchRuleSpec{}, editedText...), TriggerMatchRuleSpec{
		Dialect: "cel",
		Expr:    `event.subject != ""`,
	})
	addElemRec := f.doTrigger(t, f.adminAuth, created.ID, http.MethodPatch, UpdateTriggerRequest{
		Match: &TriggerMatchPatchSpec{Rules: &threeRules},
	})
	require.Equal(t, http.StatusOK, addElemRec.Code, addElemRec.Body.String())
	storedAfterAdd, err := f.store.GetTrigger(ctx, created.ID)
	require.NoError(t, err)
	assert.Equal(t, 4, storedAfterAdd.AuthorizationRevision)
	assert.Equal(t, f.admin.ID, storedAfterAdd.InitiatorPrincipalID)

	// 4. PATCH of a dispatch-relevant field over a stored non-compiling element (1-based element 2) -> 400, trigger unchanged.
	brokenID := api.NewUUID()
	now := time.Now().UTC()
	origPayload := `{"agentId":"` + f.targetAgent.ID + `","message":"keep-me"}`
	require.NoError(t, f.store.CreateTrigger(ctx, &store.Trigger{
		ID:         brokenID,
		ProjectID:  f.projectID,
		Name:       "broken-elem-tr",
		Status:     store.TriggerStatusActive,
		SourceKind: store.TriggerSourceKindWebhook,
		SourceID:   ep.ID,
		MatchTypes: []string{"webhook.received"},
		MatchRules: []store.TriggerMatchRule{
			{Dialect: "cel", Expr: "true"},
			{Dialect: "cel", Expr: "string(event.subject)"}, // non-bool element 2
		},
		ActionType:    "message",
		ActionPayload: origPayload,
		SubjectMode:   store.TriggerSubjectModeNew,
		CreatedBy:     f.owner.ID,
		InitiatorAttribution: store.InitiatorAttribution{
			InitiatorPrincipalKind:  "user",
			InitiatorPrincipalID:    f.owner.ID,
			InitiatorCredentialKind: store.InitiatorCredentialKindSession,
			AttributionVersion:      1,
			AuthorizationRevision:   5,
		},
		CreatedAt: now,
		UpdatedAt: now,
	}))

	actionPatchRec := f.doTrigger(t, f.adminAuth, brokenID, http.MethodPatch, UpdateTriggerRequest{
		Action: &TriggerActionSpec{Type: "message", AgentID: f.targetAgent.ID, Message: "should-not-save"},
	})
	require.Equal(t, http.StatusBadRequest, actionPatchRec.Code, actionPatchRec.Body.String())
	actionPatchErr := decodeTriggerRuleError(t, actionPatchRec)
	assert.Equal(t, apierr.ErrCodeInvalidRule, actionPatchErr.Code)
	assert.Contains(t, actionPatchErr.Message, "[element 2]")
	elems, ok := actionPatchErr.Details["elements"].([]any)
	require.True(t, ok)
	require.Len(t, elems, 1)
	assert.Equal(t, float64(2), elems[0].(map[string]any)["element"])

	newTypes := []string{"webhook.deploy.*"}
	typesPatchRec := f.doTrigger(t, f.adminAuth, brokenID, http.MethodPatch, UpdateTriggerRequest{
		Match: &TriggerMatchPatchSpec{Types: &newTypes},
	})
	require.Equal(t, http.StatusBadRequest, typesPatchRec.Code, typesPatchRec.Body.String())

	storedBroken, err := f.store.GetTrigger(ctx, brokenID)
	require.NoError(t, err)
	assert.Equal(t, origPayload, storedBroken.ActionPayload)
	assert.Equal(t, []string{"webhook.received"}, storedBroken.MatchTypes)
	assert.Equal(t, 5, storedBroken.AuthorizationRevision)
	assert.Equal(t, f.owner.ID, storedBroken.InitiatorPrincipalID)
}

func TestTriggersAuthoring_SubjectModeSkipCreatePatchAndResume(t *testing.T) {
	f := setupTriggersTestFixture(t)
	ctx := context.Background()

	ep := f.seedWebhookEndpoint(t, f.ownerAuth, "skip-auth-ep")

	// Create with subject.mode = "skip" (and CEL subject.expr via 3b-1).
	createRec := f.doTrigger(t, f.ownerAuth, "", http.MethodPost, CreateTriggerRequest{
		Name:    "skip-trigger",
		Source:  TriggerSourceSpec{Kind: store.TriggerSourceKindWebhook, ID: ep.ID},
		Subject: &TriggerSubjectSpec{Expr: "event.subject", Mode: store.TriggerSubjectModeSkip},
		Action:  TriggerActionSpec{Type: "message", AgentID: f.targetAgent.ID, Message: "on-hook", Wake: true},
	})
	require.Equal(t, http.StatusCreated, createRec.Code, createRec.Body.String())
	var created TriggerResponse
	require.NoError(t, json.Unmarshal(createRec.Body.Bytes(), &created))
	assert.Equal(t, store.TriggerSubjectModeSkip, created.Subject.Mode)
	assert.Equal(t, "cel", created.Subject.Dialect)
	assert.Equal(t, "event.subject", created.Subject.Expr)
	assert.Equal(t, 1, created.AuthorizationRevision)

	// PATCH unsupported mode or non-cel dialect -> 400.
	bogusMode := "bogus"
	badModeRec := f.doTrigger(t, f.adminAuth, created.ID, http.MethodPatch, UpdateTriggerRequest{
		Subject: &TriggerSubjectPatchSpec{Mode: &bogusMode},
	})
	assert.Equal(t, http.StatusBadRequest, badModeRec.Code, badModeRec.Body.String())

	regoDialect := "rego"
	badDialectRec := f.doTrigger(t, f.adminAuth, created.ID, http.MethodPatch, UpdateTriggerRequest{
		Subject: &TriggerSubjectPatchSpec{Dialect: &regoDialect},
	})
	assert.Equal(t, http.StatusBadRequest, badDialectRec.Code, badDialectRec.Body.String())

	// PATCH subject.mode -> "new" bumps authorizationRevision and re-attributes.
	newMode := store.TriggerSubjectModeNew
	toNewRec := f.doTrigger(t, f.adminAuth, created.ID, http.MethodPatch, UpdateTriggerRequest{
		Subject: &TriggerSubjectPatchSpec{Mode: &newMode},
	})
	require.Equal(t, http.StatusOK, toNewRec.Code, toNewRec.Body.String())
	var patchedNew TriggerResponse
	require.NoError(t, json.Unmarshal(toNewRec.Body.Bytes(), &patchedNew))
	assert.Equal(t, store.TriggerSubjectModeNew, patchedNew.Subject.Mode)
	assert.Equal(t, 2, patchedNew.AuthorizationRevision)

	// PATCH subject.mode -> "skip" bumps authorizationRevision=3.
	skipMode := store.TriggerSubjectModeSkip
	toSkipRec := f.doTrigger(t, f.ownerAuth, created.ID, http.MethodPatch, UpdateTriggerRequest{
		Subject: &TriggerSubjectPatchSpec{Mode: &skipMode},
	})
	require.Equal(t, http.StatusOK, toSkipRec.Code, toSkipRec.Body.String())
	var patchedSkip TriggerResponse
	require.NoError(t, json.Unmarshal(toSkipRec.Body.Bytes(), &patchedSkip))
	assert.Equal(t, store.TriggerSubjectModeSkip, patchedSkip.Subject.Mode)
	assert.Equal(t, 3, patchedSkip.AuthorizationRevision)

	// Pause + resume preserves subject.mode = "skip".
	pauseRec := f.doTrigger(t, f.ownerAuth, created.ID+"/pause", http.MethodPost, nil)
	require.Equal(t, http.StatusOK, pauseRec.Code, pauseRec.Body.String())
	resumeRec := f.doTrigger(t, f.ownerAuth, created.ID+"/resume", http.MethodPost, nil)
	require.Equal(t, http.StatusOK, resumeRec.Code, resumeRec.Body.String())
	var resumed TriggerResponse
	require.NoError(t, json.Unmarshal(resumeRec.Body.Bytes(), &resumed))
	assert.Equal(t, store.TriggerSubjectModeSkip, resumed.Subject.Mode)

	stored, err := f.store.GetTrigger(ctx, created.ID)
	require.NoError(t, err)
	assert.Equal(t, store.TriggerSubjectModeSkip, stored.SubjectMode)
}

func TestTriggerDialects_ReasonsAndClosedShape(t *testing.T) {
	f := setupTriggersTestFixture(t)
	ctx := context.Background()

	// 1. Default hub configuration: cel is granted/admitted; system_one is granted
	//    to consumer "trigger" (T2) with hub.system_one OFF by default -> experiment_off.
	rec := f.doTrigger(t, f.ownerAuth, "dialects", http.MethodGet, nil)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	caps := assertClosedTriggerDialectShape(t, rec.Body.Bytes())
	assert.Equal(t, []TriggerDialectCapability{
		{Dialect: ruleengine.DialectCEL, Admitted: true},
		{Dialect: systemone.DialectName, Admitted: false, Reason: TriggerDialectReasonExperimentOff},
	}, caps)

	// 1b. Ungranted dialect on consumer "trigger" -> not_granted.
	origRules := f.deps.ruleEngine
	ungrantedEng := newBareTestRuleEngine(t)
	require.NoError(t, ungrantedEng.Register(systemone.NewDialect(systemone.DialectConfig{})))
	require.NoError(t, ungrantedEng.AllowConsumerDialects(triggerrule.ConsumerName, ruleengine.Grant(ruleengine.DialectCEL)))
	f.deps.ruleEngine = ungrantedEng
	recNotGranted := f.doTrigger(t, f.ownerAuth, "dialects", http.MethodGet, nil)
	f.deps.ruleEngine = origRules
	require.Equal(t, http.StatusOK, recNotGranted.Code, recNotGranted.Body.String())
	capsNotGranted := assertClosedTriggerDialectShape(t, recNotGranted.Body.Bytes())
	assert.Equal(t, []TriggerDialectCapability{
		{Dialect: ruleengine.DialectCEL, Admitted: true},
		{Dialect: systemone.DialectName, Admitted: false, Reason: TriggerDialectReasonNotGranted},
	}, capsNotGranted)

	// Seed an enabled and a disabled System One instance in the store.
	require.NoError(t, f.store.CreateSystemOneInstance(ctx, &store.SystemOneInstance{
		ID:       uuid.NewString(),
		Name:     "s1-enabled",
		Adapter:  "typesafe",
		Model:    "jev-1.14.0",
		Endpoint: "https://api.typesafe.ai",
		Auth:     store.SystemOneInstanceAuth{Kind: store.SystemOneAuthKindAPIKey, SecretName: "systemone.instance.enabled"},
		Enabled:  true,
	}))
	require.NoError(t, f.store.CreateSystemOneInstance(ctx, &store.SystemOneInstance{
		ID:       uuid.NewString(),
		Name:     "s1-disabled",
		Adapter:  "typesafe",
		Model:    "jev-1.14.0",
		Endpoint: "https://api.typesafe.ai",
		Auth:     store.SystemOneInstanceAuth{Kind: store.SystemOneAuthKindAPIKey, SecretName: "systemone.instance.disabled"},
		Enabled:  false,
	}))

	// Grant system_one (with IO) to consumer "trigger" and allowlist the enabled instance.
	require.NoError(t, f.deps.ruleEngine.AllowConsumerDialects(
		triggerrule.ConsumerName,
		ruleengine.Grant(ruleengine.DialectCEL),
		ruleengine.GrantIO(systemone.DialectName),
	))
	_, _, err := f.store.SetProjectSystemOneInstances(ctx, f.projectID, []string{"s1-enabled"})
	require.NoError(t, err)

	// 2. Granted + usable instance present, but hub.system_one experiment OFF -> experiment_off.
	f.deps.experiments[experiments.SystemOne] = false
	recExpOff := f.doTrigger(t, f.ownerAuth, "dialects", http.MethodGet, nil)
	require.Equal(t, http.StatusOK, recExpOff.Code, recExpOff.Body.String())
	capsExpOff := assertClosedTriggerDialectShape(t, recExpOff.Body.Bytes())
	assert.Equal(t, []TriggerDialectCapability{
		{Dialect: ruleengine.DialectCEL, Admitted: true},
		{Dialect: systemone.DialectName, Admitted: false, Reason: TriggerDialectReasonExperimentOff},
	}, capsExpOff)

	// 3. Granted + hub.system_one ON + empty project allowlist -> no_usable_instance.
	f.deps.experiments[experiments.SystemOne] = true
	_, _, err = f.store.SetProjectSystemOneInstances(ctx, f.projectID, []string{})
	require.NoError(t, err)
	recNoInst := f.doTrigger(t, f.ownerAuth, "dialects", http.MethodGet, nil)
	require.Equal(t, http.StatusOK, recNoInst.Code, recNoInst.Body.String())
	capsNoInst := assertClosedTriggerDialectShape(t, recNoInst.Body.Bytes())
	assert.Equal(t, []TriggerDialectCapability{
		{Dialect: ruleengine.DialectCEL, Admitted: true},
		{Dialect: systemone.DialectName, Admitted: false, Reason: TriggerDialectReasonNoUsableInstance},
	}, capsNoInst)

	// 4. Granted + hub.system_one ON + only disabled instance allowlisted -> no_usable_instance.
	_, _, err = f.store.SetProjectSystemOneInstances(ctx, f.projectID, []string{"s1-disabled"})
	require.NoError(t, err)
	recDisabledInst := f.doTrigger(t, f.ownerAuth, "dialects", http.MethodGet, nil)
	require.Equal(t, http.StatusOK, recDisabledInst.Code, recDisabledInst.Body.String())
	capsDisabledInst := assertClosedTriggerDialectShape(t, recDisabledInst.Body.Bytes())
	assert.Equal(t, []TriggerDialectCapability{
		{Dialect: ruleengine.DialectCEL, Admitted: true},
		{Dialect: systemone.DialectName, Admitted: false, Reason: TriggerDialectReasonNoUsableInstance},
	}, capsDisabledInst)

	// 5. Granted + hub.system_one ON + enabled instance allowlisted -> admitted: true (no reason).
	_, _, err = f.store.SetProjectSystemOneInstances(ctx, f.projectID, []string{"s1-disabled", "s1-enabled"})
	require.NoError(t, err)
	recAdmitted := f.doTrigger(t, f.ownerAuth, "dialects", http.MethodGet, nil)
	require.Equal(t, http.StatusOK, recAdmitted.Code, recAdmitted.Body.String())
	capsAdmitted := assertClosedTriggerDialectShape(t, recAdmitted.Body.Bytes())
	assert.Equal(t, []TriggerDialectCapability{
		{Dialect: ruleengine.DialectCEL, Admitted: true},
		{Dialect: systemone.DialectName, Admitted: true},
	}, capsAdmitted)
}

func TestTriggerDialects_AuthzAndExperimentGate(t *testing.T) {
	f := setupTriggersTestFixture(t)
	ctx := context.Background()

	// Unauthenticated -> 401.
	reqUnauth := httptest.NewRequest(http.MethodGet, "/api/v1/projects/"+f.projectID+"/triggers/dialects", nil)
	recUnauth := httptest.NewRecorder()
	newTriggerTestHandler(f.deps, f.svc).ServeHTTP(recUnauth, reqUnauth)
	assert.Equal(t, http.StatusUnauthorized, recUnauth.Code)

	// Method not allowed -> 405.
	assert.Equal(t, http.StatusMethodNotAllowed, f.doTrigger(t, f.ownerAuth, "dialects", http.MethodPost, nil).Code)

	// Project roles: owner, admin, member have trigger.read -> 200; viewer lacks it -> 403.
	assert.Equal(t, http.StatusOK, f.doTrigger(t, f.ownerAuth, "dialects", http.MethodGet, nil).Code)
	assert.Equal(t, http.StatusOK, f.doTrigger(t, f.adminAuth, "dialects", http.MethodGet, nil).Code)
	assert.Equal(t, http.StatusOK, f.doTrigger(t, f.memberAuth, "dialects", http.MethodGet, nil).Code)
	assert.Equal(t, http.StatusForbidden, f.doTrigger(t, f.viewerAuth, "dialects", http.MethodGet, nil).Code)

	// Scoped UATs.
	projBoundary := principal.TokenBoundary{Kind: principal.BoundaryKindProject, ProjectID: f.projectID}
	wrongProjBoundary := principal.TokenBoundary{Kind: principal.BoundaryKindProject, ProjectID: f.otherProjID}
	readUAT := triggerTestUAT(t, f.ownerAuth, projBoundary, "trigger:read")
	noTriggerUAT := triggerTestUAT(t, f.ownerAuth, projBoundary, "project:read")
	wrongProjUAT := triggerTestUAT(t, f.ownerAuth, wrongProjBoundary, "trigger:read")
	assert.Equal(t, http.StatusOK, f.doTrigger(t, readUAT, "dialects", http.MethodGet, nil).Code)
	assert.Equal(t, http.StatusForbidden, f.doTrigger(t, noTriggerUAT, "dialects", http.MethodGet, nil).Code)
	assert.Equal(t, http.StatusForbidden, f.doTrigger(t, wrongProjUAT, "dialects", http.MethodGet, nil).Code)

	// Agent in project with project:read -> 200; agent without project:read -> 403; cross-project agent -> 403.
	assert.Equal(t, http.StatusOK, f.doTrigger(t, f.agentAAuth, "dialects", http.MethodGet, nil).Code)
	assert.Equal(t, http.StatusForbidden, f.doTrigger(t, f.agentNoneJWT, "dialects", http.MethodGet, nil).Code)

	otherAgent := &store.Agent{
		ID:        hubtestutil.TID("trig-agent-other-proj"),
		Slug:      "other-proj-agent",
		Name:      "other-proj-agent",
		ProjectID: f.otherProjID,
		Phase:     string(state.PhaseRunning),
		Created:   time.Now().UTC(),
		Updated:   time.Now().UTC(),
	}
	require.NoError(t, f.store.CreateAgent(ctx, otherAgent))
	otherAgentAuth := &fakeAgentIdentity{
		id:        otherAgent.ID,
		projectID: f.otherProjID,
		scopes:    []principal.AgentTokenScope{principal.ScopeProjectRead},
	}
	assert.Equal(t, http.StatusForbidden, f.doTrigger(t, otherAgentAuth, "dialects", http.MethodGet, nil).Code)

	// hub.triggers experiment OFF -> 404.
	f.deps.experiments[experiments.Triggers] = false
	assert.Equal(t, http.StatusNotFound, f.doTrigger(t, f.ownerAuth, "dialects", http.MethodGet, nil).Code)
}

type fakeUnpublishedTriggerDialect struct {
	name string
}

func (d fakeUnpublishedTriggerDialect) Name() string { return d.name }

func (d fakeUnpublishedTriggerDialect) Compile(_ context.Context, rule string, kind ruleengine.Kind, env ruleengine.EnvironmentRef) (ruleengine.Compiled, error) {
	return ruleengine.NewCompiled(env.Name, d.name, kind, rule), nil
}

func (d fakeUnpublishedTriggerDialect) Evaluate(_ context.Context, _ ruleengine.Compiled, _ ruleengine.Input, _ ruleengine.Budget) (ruleengine.Decision, error) {
	return ruleengine.Decision{Kind: ruleengine.KindFilter, Bool: true}, nil
}

func (d fakeUnpublishedTriggerDialect) Declares() ruleengine.Capabilities {
	return ruleengine.Capabilities{MaxEvalTime: time.Second}
}

func TestTriggerDialects_OmitsUnpublishedRegisteredDialects(t *testing.T) {
	f := setupTriggersTestFixture(t)
	ctx := context.Background()

	const (
		syntheticDialect   = "system_one_synthetic"
		unpublishedDialect = "test_unpublished_dialect"
	)
	require.NoError(t, f.deps.ruleEngine.Register(fakeUnpublishedTriggerDialect{name: syntheticDialect}))
	require.NoError(t, f.deps.ruleEngine.Register(fakeUnpublishedTriggerDialect{name: unpublishedDialect}))
	require.NoError(t, f.deps.ruleEngine.AllowConsumerDialects(
		"test_unpublished_consumer",
		ruleengine.Grant(unpublishedDialect),
	))
	require.Contains(t, f.deps.ruleEngine.Dialects(), syntheticDialect)
	require.Contains(t, f.deps.ruleEngine.Dialects(), unpublishedDialect)

	// Default hub state: both unpublished dialects are omitted; published set reports cel admitted, system_one experiment_off (T2).
	rec := f.doTrigger(t, f.ownerAuth, "dialects", http.MethodGet, nil)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	assert.NotContains(t, rec.Body.String(), syntheticDialect)
	assert.NotContains(t, rec.Body.String(), unpublishedDialect)
	caps := assertClosedTriggerDialectShape(t, rec.Body.Bytes())
	assert.Equal(t, []TriggerDialectCapability{
		{Dialect: ruleengine.DialectCEL, Admitted: true},
		{Dialect: systemone.DialectName, Admitted: false, Reason: TriggerDialectReasonExperimentOff},
	}, caps)

	// Admitted system_one state: both unpublished dialects remain omitted; cel and system_one are both admitted.
	require.NoError(t, f.store.CreateSystemOneInstance(ctx, &store.SystemOneInstance{
		ID:       uuid.NewString(),
		Name:     "s1-enabled",
		Adapter:  "typesafe",
		Model:    "jev-1.14.0",
		Endpoint: "https://api.typesafe.ai",
		Auth:     store.SystemOneInstanceAuth{Kind: store.SystemOneAuthKindAPIKey, SecretName: "systemone.instance.enabled"},
		Enabled:  true,
	}))
	require.NoError(t, f.deps.ruleEngine.AllowConsumerDialects(
		triggerrule.ConsumerName,
		ruleengine.Grant(ruleengine.DialectCEL),
		ruleengine.GrantIO(systemone.DialectName),
	))
	_, _, err := f.store.SetProjectSystemOneInstances(ctx, f.projectID, []string{"s1-enabled"})
	require.NoError(t, err)
	f.deps.experiments[experiments.SystemOne] = true

	recAdmitted := f.doTrigger(t, f.ownerAuth, "dialects", http.MethodGet, nil)
	require.Equal(t, http.StatusOK, recAdmitted.Code, recAdmitted.Body.String())
	assert.NotContains(t, recAdmitted.Body.String(), syntheticDialect)
	assert.NotContains(t, recAdmitted.Body.String(), unpublishedDialect)
	capsAdmitted := assertClosedTriggerDialectShape(t, recAdmitted.Body.Bytes())
	assert.Equal(t, []TriggerDialectCapability{
		{Dialect: ruleengine.DialectCEL, Admitted: true},
		{Dialect: systemone.DialectName, Admitted: true},
	}, capsAdmitted)
}

func TestTriggerAuthoring_V3ScopeNamingAndDynAdvisoryWarnings(t *testing.T) {
	f := setupTriggersTestFixture(t)
	ep := f.seedWebhookEndpoint(t, f.ownerAuth, "v3-ux")

	// 1. Scope-naming 400 invalid_rule with line/column/path for match rule.
	badMatchRec := f.doTrigger(t, f.ownerAuth, "", http.MethodPost, CreateTriggerRequest{
		Name:   "scope-invisible-match",
		Source: TriggerSourceSpec{Kind: store.TriggerSourceKindWebhook, ID: ep.ID},
		Match: &TriggerMatchSpec{
			Rules: []TriggerMatchRuleSpec{
				{Dialect: ruleengine.DialectCEL, Expr: `"alice" in event.message.context.conversation.unmentioned_agent_slugs`},
			},
		},
		Action: TriggerActionSpec{Type: "message", AgentID: f.targetAgent.ID, Message: "hi"},
	})
	require.Equal(t, http.StatusBadRequest, badMatchRec.Code, badMatchRec.Body.String())
	eb := decodeTriggerRuleError(t, badMatchRec)
	assert.Equal(t, apierr.ErrCodeInvalidRule, eb.Code)
	elems, ok := eb.Details["elements"].([]any)
	require.True(t, ok, "expected elements array in details: %+v", eb.Details)
	require.Len(t, elems, 1)
	el0, ok := elems[0].(map[string]any)
	require.True(t, ok)
	assert.Equal(t, float64(1), el0["element"])
	assert.Equal(t, float64(1), el0["line"])
	assert.Greater(t, el0["column"], float64(1))
	assert.Equal(t, "event.message.context.conversation.unmentioned_agent_slugs", el0["path"])
	assert.Equal(t, "event.message.context.conversation.unmentioned_agent_slugs is not visible in trigger_chat (content-only field)", el0["message"])

	// 2. Scope-naming 400 invalid_rule with line/column/path for subject rule.
	badSubjRec := f.doTrigger(t, f.ownerAuth, "", http.MethodPost, CreateTriggerRequest{
		Name:    "scope-invisible-subject",
		Source:  TriggerSourceSpec{Kind: store.TriggerSourceKindWebhook, ID: ep.ID},
		Subject: &TriggerSubjectSpec{Dialect: ruleengine.DialectCEL, Expr: `event.message.context.conversation.unmentioned_agent_slugs[0]`},
		Action:  TriggerActionSpec{Type: "message", AgentID: f.targetAgent.ID, Message: "hi"},
	})
	require.Equal(t, http.StatusBadRequest, badSubjRec.Code, badSubjRec.Body.String())
	sb := decodeTriggerRuleError(t, badSubjRec)
	assert.Equal(t, apierr.ErrCodeInvalidRule, sb.Code)
	assert.Equal(t, "subject", sb.Details["field"])
	assert.Equal(t, float64(1), sb.Details["line"])
	assert.Greater(t, sb.Details["column"], float64(1))
	assert.Equal(t, "event.message.context.conversation.unmentioned_agent_slugs", sb.Details["path"])
	assert.Contains(t, sb.Details["message"], "is not visible in trigger_chat")

	// 2b. Invalid subject dialect omits placeholder line/column position keys.
	badSubjDialectRec := f.doTrigger(t, f.ownerAuth, "", http.MethodPost, CreateTriggerRequest{
		Name:    "invalid-subject-dialect",
		Source:  TriggerSourceSpec{Kind: store.TriggerSourceKindWebhook, ID: ep.ID},
		Subject: &TriggerSubjectSpec{Dialect: "bad dialect!", Expr: `event.subject`},
		Action:  TriggerActionSpec{Type: "message", AgentID: f.targetAgent.ID, Message: "hi"},
	})
	require.Equal(t, http.StatusBadRequest, badSubjDialectRec.Code, badSubjDialectRec.Body.String())
	sbd := decodeTriggerRuleError(t, badSubjDialectRec)
	assert.Equal(t, apierr.ErrCodeInvalidRule, sbd.Code)
	assert.Equal(t, "subject", sbd.Details["field"])
	assert.Equal(t, "dialect", sbd.Details["category"])
	assert.NotContains(t, sbd.Details, "line")
	assert.NotContains(t, sbd.Details, "column")

	// 2c. Invalid match-rule dialect omits placeholder line/column position keys.
	badMatchDialectRec := f.doTrigger(t, f.ownerAuth, "", http.MethodPost, CreateTriggerRequest{
		Name:   "invalid-match-dialect",
		Source: TriggerSourceSpec{Kind: store.TriggerSourceKindWebhook, ID: ep.ID},
		Match: &TriggerMatchSpec{
			Rules: []TriggerMatchRuleSpec{
				{Dialect: "bad dialect!", Expr: `event.type == "webhook.received"`},
			},
		},
		Action: TriggerActionSpec{Type: "message", AgentID: f.targetAgent.ID, Message: "hi"},
	})
	require.Equal(t, http.StatusBadRequest, badMatchDialectRec.Code, badMatchDialectRec.Body.String())
	mbd := decodeTriggerRuleError(t, badMatchDialectRec)
	assert.Equal(t, apierr.ErrCodeInvalidRule, mbd.Code)
	mbdElems, ok := mbd.Details["elements"].([]any)
	require.True(t, ok, "expected elements array in details: %+v", mbd.Details)
	require.Len(t, mbdElems, 1)
	mbd0, ok := mbdElems[0].(map[string]any)
	require.True(t, ok)
	assert.Equal(t, float64(1), mbd0["element"])
	assert.Equal(t, "dialect", mbd0["category"])
	assert.NotContains(t, mbd0, "line")
	assert.NotContains(t, mbd0, "column")

	// 3. dyn() on declared object type returns HTTP 201 (advisory, NOT 400) with warnings[].
	dynRec := f.doTrigger(t, f.ownerAuth, "", http.MethodPost, CreateTriggerRequest{
		Name:   "dyn-advisory-create",
		Source: TriggerSourceSpec{Kind: store.TriggerSourceKindWebhook, ID: ep.ID},
		Match: &TriggerMatchSpec{
			Rules: []TriggerMatchRuleSpec{
				{Dialect: ruleengine.DialectCEL, Expr: `dyn(event.message).kind == "text"`},
			},
		},
		Action: TriggerActionSpec{Type: "message", AgentID: f.targetAgent.ID, Message: "hi"},
	})
	require.Equal(t, http.StatusCreated, dynRec.Code, dynRec.Body.String())
	var created TriggerResponse
	require.NoError(t, json.Unmarshal(dynRec.Body.Bytes(), &created))
	require.Len(t, created.Warnings, 1)
	assert.Equal(t, "match", created.Warnings[0].Slot)
	assert.Equal(t, 1, created.Warnings[0].Element)
	assert.Equal(t, "dyn_on_declared_object", created.Warnings[0].Code)
	assert.Equal(t, 1, created.Warnings[0].Line)
	assert.GreaterOrEqual(t, created.Warnings[0].Column, 1)
	assert.Contains(t, created.Warnings[0].Message, "static field checking is lost")

	// 3b. GET /triggers/{id} on the saved dyn() trigger omits the warnings key (save-only).
	getRec := f.doTrigger(t, f.ownerAuth, created.ID, http.MethodGet, nil)
	require.Equal(t, http.StatusOK, getRec.Code, getRec.Body.String())
	var rawGet map[string]any
	require.NoError(t, json.Unmarshal(getRec.Body.Bytes(), &rawGet))
	assert.NotContains(t, rawGet, "warnings", "GET /triggers/{id} must not emit advisory warnings")

	// 4. PATCH removing dyn() returns HTTP 200 with no warnings.
	cleanRules := []TriggerMatchRuleSpec{
		{Dialect: ruleengine.DialectCEL, Expr: `event.message.kind == "text"`},
	}
	patchRec := f.doTrigger(t, f.ownerAuth, created.ID, http.MethodPatch, UpdateTriggerRequest{
		Match: &TriggerMatchPatchSpec{Rules: &cleanRules},
	})
	require.Equal(t, http.StatusOK, patchRec.Code, patchRec.Body.String())
	var patched TriggerResponse
	require.NoError(t, json.Unmarshal(patchRec.Body.Bytes(), &patched))
	assert.Empty(t, patched.Warnings)
}

// TestTriggersRevision_AC2_TwoNameOnlyUpdatesSameIfMatch verifies AC 2:
// two name-only PATCHes carrying the same If-Match result in 200 for the first
// and 409 revision_conflict with currentRevision for the second.
func TestTriggersRevision_AC2_TwoNameOnlyUpdatesSameIfMatch(t *testing.T) {
	f := setupTriggersTestFixture(t)
	ep := f.seedWebhookEndpoint(t, f.ownerAuth, "ac2-ep")

	createRec := f.doTrigger(t, f.ownerAuth, "", http.MethodPost, CreateTriggerRequest{
		Name:   "ac2-orig",
		Source: TriggerSourceSpec{Kind: store.TriggerSourceKindWebhook, ID: ep.ID},
		Action: TriggerActionSpec{Type: "message", AgentID: f.targetAgent.ID, Message: "hi"},
	})
	require.Equal(t, http.StatusCreated, createRec.Code, createRec.Body.String())
	var created TriggerResponse
	require.NoError(t, json.Unmarshal(createRec.Body.Bytes(), &created))
	assert.Equal(t, int64(1), created.Revision)
	assert.Equal(t, `"1"`, createRec.Header().Get("ETag"))

	// First name-only update with If-Match: "1" succeeds -> revision 2, authz 1.
	name1 := "ac2-first"
	rec1 := f.doTriggerWithHeaders(t, f.ownerAuth, created.ID, http.MethodPatch,
		UpdateTriggerRequest{Name: &name1}, map[string]string{"If-Match": `"1"`})
	require.Equal(t, http.StatusOK, rec1.Code, rec1.Body.String())
	assert.Equal(t, `"2"`, rec1.Header().Get("ETag"))
	var resp1 TriggerResponse
	require.NoError(t, json.Unmarshal(rec1.Body.Bytes(), &resp1))
	assert.Equal(t, int64(2), resp1.Revision)
	assert.Equal(t, 1, resp1.AuthorizationRevision)

	// Second name-only update with the same If-Match: "1" -> 409 revision_conflict with currentRevision=2.
	name2 := "ac2-second"
	rec2 := f.doTriggerWithHeaders(t, f.ownerAuth, created.ID, http.MethodPatch,
		UpdateTriggerRequest{Name: &name2}, map[string]string{"If-Match": `"1"`})
	require.Equal(t, http.StatusConflict, rec2.Code, rec2.Body.String())
	code, curRev, hasCur := decodeRevisionConflictDetails(t, rec2.Body.Bytes())
	assert.Equal(t, apierr.ErrCodeRevisionConflict, code)
	require.True(t, hasCur, "409 body must include details.currentRevision: %s", rec2.Body.String())
	assert.Equal(t, int64(2), curRev)
}

// TestTriggersRevision_AC4_ETagAndAuthzLineage verifies AC 4: ETag equals
// "<revision>" on create/get/update/pause/resume (never pre-write value), and
// authorizationRevision is unchanged on name-only edits and bumped on
// dispatch-relevant edits.
func TestTriggersRevision_AC4_ETagAndAuthzLineage(t *testing.T) {
	f := setupTriggersTestFixture(t)
	ep := f.seedWebhookEndpoint(t, f.ownerAuth, "ac4-ep")

	// Create -> ETag "1", revision 1, authz 1.
	createRec := f.doTrigger(t, f.ownerAuth, "", http.MethodPost, CreateTriggerRequest{
		Name:   "ac4-tr",
		Source: TriggerSourceSpec{Kind: store.TriggerSourceKindWebhook, ID: ep.ID},
		Action: TriggerActionSpec{Type: "message", AgentID: f.targetAgent.ID, Message: "v1"},
	})
	require.Equal(t, http.StatusCreated, createRec.Code, createRec.Body.String())
	assert.Equal(t, `"1"`, createRec.Header().Get("ETag"))
	var tr TriggerResponse
	require.NoError(t, json.Unmarshal(createRec.Body.Bytes(), &tr))
	assert.Equal(t, int64(1), tr.Revision)
	assert.Equal(t, 1, tr.AuthorizationRevision)

	// GET -> ETag "1", revision 1.
	getRec := f.doTrigger(t, f.ownerAuth, tr.ID, http.MethodGet, nil)
	require.Equal(t, http.StatusOK, getRec.Code, getRec.Body.String())
	assert.Equal(t, `"1"`, getRec.Header().Get("ETag"))

	// Name-only PATCH -> ETag "2", revision 2, authz still 1.
	renamed := "ac4-tr-renamed"
	patchMetaRec := f.doTriggerWithHeaders(t, f.ownerAuth, tr.ID, http.MethodPatch,
		UpdateTriggerRequest{Name: &renamed}, map[string]string{"If-Match": `"1"`})
	require.Equal(t, http.StatusOK, patchMetaRec.Code, patchMetaRec.Body.String())
	assert.Equal(t, `"2"`, patchMetaRec.Header().Get("ETag"))
	var afterMeta TriggerResponse
	require.NoError(t, json.Unmarshal(patchMetaRec.Body.Bytes(), &afterMeta))
	assert.Equal(t, int64(2), afterMeta.Revision)
	assert.Equal(t, 1, afterMeta.AuthorizationRevision)

	// Dispatch-relevant PATCH -> ETag "3", revision 3, authz bumped to 2.
	types := []string{"webhook.release.*"}
	patchDispatchRec := f.doTriggerWithHeaders(t, f.ownerAuth, tr.ID, http.MethodPatch,
		UpdateTriggerRequest{Match: &TriggerMatchPatchSpec{Types: &types}},
		map[string]string{"If-Match": `"2"`})
	require.Equal(t, http.StatusOK, patchDispatchRec.Code, patchDispatchRec.Body.String())
	assert.Equal(t, `"3"`, patchDispatchRec.Header().Get("ETag"))
	var afterDispatch TriggerResponse
	require.NoError(t, json.Unmarshal(patchDispatchRec.Body.Bytes(), &afterDispatch))
	assert.Equal(t, int64(3), afterDispatch.Revision)
	assert.Equal(t, 2, afterDispatch.AuthorizationRevision)

	// Pause -> ETag "4", revision 4, authz still 2.
	pauseRec := f.doTrigger(t, f.ownerAuth, tr.ID+"/pause", http.MethodPost, nil)
	require.Equal(t, http.StatusOK, pauseRec.Code, pauseRec.Body.String())
	assert.Equal(t, `"4"`, pauseRec.Header().Get("ETag"))
	var afterPause TriggerResponse
	require.NoError(t, json.Unmarshal(pauseRec.Body.Bytes(), &afterPause))
	assert.Equal(t, int64(4), afterPause.Revision)
	assert.Equal(t, 2, afterPause.AuthorizationRevision)

	// Resume -> ETag "5", revision 5, authz bumped to 3.
	resumeRec := f.doTrigger(t, f.ownerAuth, tr.ID+"/resume", http.MethodPost, nil)
	require.Equal(t, http.StatusOK, resumeRec.Code, resumeRec.Body.String())
	assert.Equal(t, `"5"`, resumeRec.Header().Get("ETag"))
	var afterResume TriggerResponse
	require.NoError(t, json.Unmarshal(resumeRec.Body.Bytes(), &afterResume))
	assert.Equal(t, int64(5), afterResume.Revision)
	assert.Equal(t, 3, afterResume.AuthorizationRevision)
}

// TestTriggersRevision_R6_PostRollbackCurrentRevision verifies R-6 (and kills
// mutant c): when an in-tx CAS fails because a concurrent writer advanced the
// row after the handler's initial read, 409 revision_conflict reports
// currentRevision from a post-rollback re-read, never the stale pre-tx value.
func TestTriggersRevision_R6_PostRollbackCurrentRevision(t *testing.T) {
	f := setupTriggersTestFixture(t)
	ctx := context.Background()
	ep := f.seedWebhookEndpoint(t, f.ownerAuth, "r6-ep")

	createRec := f.doTrigger(t, f.ownerAuth, "", http.MethodPost, CreateTriggerRequest{
		Name:   "r6-tr",
		Source: TriggerSourceSpec{Kind: store.TriggerSourceKindWebhook, ID: ep.ID},
		Action: TriggerActionSpec{Type: "message", AgentID: f.targetAgent.ID, Message: "hi"},
	})
	require.Equal(t, http.StatusCreated, createRec.Code, createRec.Body.String())
	var created TriggerResponse
	require.NoError(t, json.Unmarshal(createRec.Body.Bytes(), &created))

	// Load the trigger at revision 1, then simulate two concurrent writes before
	// the core's transaction executes so the DB is at revision 3 while tr.Revision is 1.
	tr, err := f.store.GetTrigger(ctx, created.ID)
	require.NoError(t, err)
	require.Equal(t, int64(1), tr.Revision)

	advanceRowToRev3 := func(ctx context.Context) {
		cur, gErr := f.store.GetTrigger(ctx, created.ID)
		require.NoError(t, gErr)
		cur.Description = "concurrent-1"
		require.NoError(t, f.store.UpdateTrigger(ctx, cur, store.TriggerFieldMask{Description: true}, cur.Revision, nil))
		cur.Description = "concurrent-2"
		require.NoError(t, f.store.UpdateTrigger(ctx, cur, store.TriggerFieldMask{Description: true}, cur.Revision, nil))
		require.Equal(t, int64(3), cur.Revision)
	}

	newDesc := "losing-writer"
	req := httptest.NewRequest(http.MethodPatch, "/api/v1/projects/"+f.projectID+"/triggers/"+created.ID, nil)
	req = req.WithContext(f.deps.env.Callers.WithContext(req.Context(), f.ownerAuth))
	rec := httptest.NewRecorder()

	_, ok := f.svc.UpdateTriggerCore(rec, req, f.projectID, tr, &UpdateTriggerRequest{Description: &newDesc}, tr.Revision, &TriggerTxHooks{
		BeforeTx: advanceRowToRev3,
	})
	require.False(t, ok)
	require.Equal(t, http.StatusConflict, rec.Code, rec.Body.String())
	code, curRev, hasCur := decodeRevisionConflictDetails(t, rec.Body.Bytes())
	assert.Equal(t, apierr.ErrCodeRevisionConflict, code)
	require.True(t, hasCur, "409 body must include details.currentRevision: %s", rec.Body.String())
	assert.Equal(t, int64(3), curRev, "currentRevision must come from post-rollback re-read (3), not pre-tx tr.Revision (1)")

	// Same post-rollback re-read check on pauseTriggerCore when row is deleted concurrently -> 404.
	trAt3, err := f.store.GetTrigger(ctx, created.ID)
	require.NoError(t, err)
	reqPause := httptest.NewRequest(http.MethodPost, "/api/v1/projects/"+f.projectID+"/triggers/"+created.ID+"/pause", nil)
	reqPause = reqPause.WithContext(f.deps.env.Callers.WithContext(reqPause.Context(), f.ownerAuth))
	recPause := httptest.NewRecorder()
	_, ok = f.svc.PauseTriggerCore(recPause, reqPause, f.projectID, trAt3, trAt3.Revision, &TriggerTxHooks{
		BeforeTx: func(ctx context.Context) {
			require.NoError(t, f.store.DeleteTrigger(ctx, created.ID, 0))
		},
	})
	require.False(t, ok)
	assert.Equal(t, http.StatusNotFound, recPause.Code, recPause.Body.String())
}

// TestTriggersRevision_AC10_CLIEditThenWebEditAndFormDetach verifies AC 10 (C-1)
// at the Hub API layer: after a CLI name-only edit (revision=2, authz=1),
// subsequent web edit and form-detach PATCHes carrying expectedRevision=revision
// both return 200, while sending authorizationRevision returns 409.
func TestTriggersRevision_AC10_CLIEditThenWebEditAndFormDetach(t *testing.T) {
	f := setupTriggersTestFixture(t)
	ep := f.seedWebhookEndpoint(t, f.ownerAuth, "ac10-ep")

	// Create trigger with a match.form preset -> revision 1, authz 1.
	createRec := f.doTrigger(t, f.ownerAuth, "", http.MethodPost, CreateTriggerRequest{
		Name:   "ac10-preset",
		Source: TriggerSourceSpec{Kind: store.TriggerSourceKindWebhook, ID: ep.ID},
		Match: &TriggerMatchSpec{
			Types: []string{"webhook.received"},
			Form:  json.RawMessage(`{"preset":"webhook.any"}`),
		},
		Action: TriggerActionSpec{Type: "message", AgentID: f.targetAgent.ID, Message: "hi"},
	})
	require.Equal(t, http.StatusCreated, createRec.Code, createRec.Body.String())
	var created TriggerResponse
	require.NoError(t, json.Unmarshal(createRec.Body.Bytes(), &created))
	require.Equal(t, int64(1), created.Revision)
	require.Equal(t, 1, created.AuthorizationRevision)

	// Step 1: CLI name-only edit -> revision 2, authz still 1.
	newName := "ac10-preset-cli-renamed"
	rev1 := created.Revision
	cliRec := f.doTrigger(t, f.ownerAuth, created.ID, http.MethodPatch, UpdateTriggerRequest{
		Name:             &newName,
		ExpectedRevision: &rev1,
	})
	require.Equal(t, http.StatusOK, cliRec.Code, cliRec.Body.String())
	var afterCLI TriggerResponse
	require.NoError(t, json.Unmarshal(cliRec.Body.Bytes(), &afterCLI))
	require.Equal(t, int64(2), afterCLI.Revision)
	require.Equal(t, 1, afterCLI.AuthorizationRevision)

	// Negative control: sending authorizationRevision (1) instead of revision (2) -> 409.
	staleAuthz := int64(afterCLI.AuthorizationRevision)
	badDesc := "stale-authz-edit"
	badRec := f.doTrigger(t, f.ownerAuth, created.ID, http.MethodPatch, UpdateTriggerRequest{
		Description:      &badDesc,
		ExpectedRevision: &staleAuthz,
	})
	require.Equal(t, http.StatusConflict, badRec.Code, badRec.Body.String())
	code, curRev, hasCur := decodeRevisionConflictDetails(t, badRec.Body.Bytes())
	assert.Equal(t, apierr.ErrCodeRevisionConflict, code)
	require.True(t, hasCur)
	assert.Equal(t, int64(2), curRev)

	// Step 2: Web edit sending expectedRevision = revision (2) -> 200, revision 3.
	webDesc := "edited-in-web"
	rev2 := afterCLI.Revision
	webEditRec := f.doTrigger(t, f.ownerAuth, created.ID, http.MethodPatch, UpdateTriggerRequest{
		Description:      &webDesc,
		ExpectedRevision: &rev2,
	})
	require.Equal(t, http.StatusOK, webEditRec.Code, webEditRec.Body.String())
	var afterWebEdit TriggerResponse
	require.NoError(t, json.Unmarshal(webEditRec.Body.Bytes(), &afterWebEdit))
	assert.Equal(t, int64(3), afterWebEdit.Revision)

	// Step 3: Web form-detach sending expectedRevision = revision (3) and match.form = null -> 200, revision 4.
	detachBody := map[string]any{
		"match":            map[string]any{"form": nil},
		"expectedRevision": afterWebEdit.Revision,
	}
	detachRec := f.doTrigger(t, f.ownerAuth, created.ID, http.MethodPatch, detachBody)
	require.Equal(t, http.StatusOK, detachRec.Code, detachRec.Body.String())
	var afterDetach TriggerResponse
	require.NoError(t, json.Unmarshal(detachRec.Body.Bytes(), &afterDetach))
	assert.Equal(t, int64(4), afterDetach.Revision)
	assert.Empty(t, afterDetach.Match.Form)
}

// TestTriggersRevision_WriteConflict_ProjectScopeAndReadAccess verifies LOW-2
// (§11.3): writeTriggerRevisionConflict enforces project scope on the re-read
// (mismatch -> 404 without leaking currentRevision) and re-applies the read
// access decision (denied -> 409 revision_conflict WITHOUT currentRevision;
// allowed -> 409 revision_conflict WITH currentRevision).
func TestTriggersRevision_WriteConflict_ProjectScopeAndReadAccess(t *testing.T) {
	f := setupTriggersTestFixture(t)
	ctx := context.Background()
	ep := f.seedWebhookEndpoint(t, f.ownerAuth, "low2-ep")

	// Create an agent-held trigger in f.projectID.
	tr := &store.Trigger{
		ID:             api.NewUUID(),
		ProjectID:      f.projectID,
		Name:           "low2-agent-tr",
		SourceKind:     store.TriggerSourceKindWebhook,
		SourceID:       ep.ID,
		MatchTypes:     []string{"webhook.received"},
		MatchDialect:   store.TriggerDialectCEL,
		ActionType:     store.TriggerActionMessage,
		ActionPayload:  `{"agentId":"` + f.targetAgent.ID + `","agentName":"` + f.targetAgent.Slug + `","message":"hi"}`,
		SubjectDialect: store.TriggerDialectCEL,
		SubjectMode:    store.TriggerSubjectModeNew,
		Status:         store.TriggerStatusActive,
		CreatedBy:      f.agentA.ID,
		InitiatorAttribution: store.InitiatorAttribution{
			AttributionVersion:      1,
			InitiatorPrincipalKind:  store.DelegationPrincipalAgent,
			InitiatorPrincipalID:    f.agentA.ID,
			InitiatorCredentialKind: store.InitiatorCredentialKindAgent,
			AuthorizationRevision:   1,
		},
		AuthorityCeiling: store.EffectCeiling{
			Version: 1,
			Kind:    store.EffectCeilingPrincipal,
		},
	}
	require.NoError(t, f.store.CreateTrigger(ctx, tr))

	// 1. Project-scope mismatch on re-read -> 404 Not Found (never 409 / no currentRevision).
	ownerCtx := f.deps.env.Callers.WithContext(ctx, f.ownerAuth)
	recMismatch := httptest.NewRecorder()
	f.svc.WriteTriggerRevisionConflict(recMismatch, ownerCtx, f.otherProjID, tr.ID, "conflict")
	require.Equal(t, http.StatusNotFound, recMismatch.Code, recMismatch.Body.String())
	assert.NotContains(t, recMismatch.Body.String(), "currentRevision")

	// 2. Control: agent still holds the trigger after a concurrent metadata-only edit ->
	//    pauseTriggerCore returns 409 revision_conflict WITH currentRevision=2.
	trRev1, err := f.store.GetTrigger(ctx, tr.ID)
	require.NoError(t, err)
	reqControl := httptest.NewRequest(http.MethodPost, "/api/v1/projects/"+f.projectID+"/triggers/"+tr.ID+"/pause", nil)
	reqControl = reqControl.WithContext(f.deps.env.Callers.WithContext(reqControl.Context(), f.agentAAuth))
	recControl := httptest.NewRecorder()
	_, ok := f.svc.PauseTriggerCore(recControl, reqControl, f.projectID, trRev1, trRev1.Revision, &TriggerTxHooks{
		BeforeTx: func(hookCtx context.Context) {
			cur, gErr := f.store.GetTrigger(hookCtx, tr.ID)
			require.NoError(t, gErr)
			cur.Description = "meta-edit-same-holder"
			require.NoError(t, f.store.UpdateTrigger(hookCtx, cur, store.TriggerFieldMask{Description: true}, cur.Revision, nil))
		},
	})
	require.False(t, ok)
	require.Equal(t, http.StatusConflict, recControl.Code, recControl.Body.String())
	code, curRev, hasCur := decodeRevisionConflictDetails(t, recControl.Body.Bytes())
	assert.Equal(t, apierr.ErrCodeRevisionConflict, code)
	require.True(t, hasCur, "allowed reader must receive currentRevision: %s", recControl.Body.String())
	assert.Equal(t, int64(2), curRev)

	// 3. Read access lost concurrently: trigger is re-attributed to f.owner while
	//    agentA's pauseTriggerCore is in flight -> 409 revision_conflict WITHOUT currentRevision.
	trRev2, err := f.store.GetTrigger(ctx, tr.ID)
	require.NoError(t, err)
	reqLost := httptest.NewRequest(http.MethodPost, "/api/v1/projects/"+f.projectID+"/triggers/"+tr.ID+"/pause", nil)
	reqLost = reqLost.WithContext(f.deps.env.Callers.WithContext(reqLost.Context(), f.agentAAuth))
	recLost := httptest.NewRecorder()
	_, ok = f.svc.PauseTriggerCore(recLost, reqLost, f.projectID, trRev2, trRev2.Revision, &TriggerTxHooks{
		BeforeTx: func(hookCtx context.Context) {
			cur, gErr := f.store.GetTrigger(hookCtx, tr.ID)
			require.NoError(t, gErr)
			ownerAttr := store.InitiatorAttribution{
				AttributionVersion:      1,
				InitiatorPrincipalKind:  store.DelegationPrincipalUser,
				InitiatorPrincipalID:    f.owner.ID,
				InitiatorCredentialKind: store.InitiatorCredentialKindSession,
				AuthorizationRevision:   cur.InitiatorAttribution.AuthorizationRevision + 1,
			}
			require.NoError(t, f.store.UpdateTrigger(hookCtx, cur, store.TriggerFieldMask{}, cur.Revision, &ownerAttr))
		},
	})
	require.False(t, ok)
	require.Equal(t, http.StatusConflict, recLost.Code, recLost.Body.String())
	code, _, hasCur = decodeRevisionConflictDetails(t, recLost.Body.Bytes())
	assert.Equal(t, apierr.ErrCodeRevisionConflict, code)
	assert.False(t, hasCur, "caller that lost read access must NOT receive currentRevision: %s", recLost.Body.String())

	// 4. Caller with no identity / no read permission -> 409 revision_conflict WITHOUT currentRevision.
	recNoAuth := httptest.NewRecorder()
	f.svc.WriteTriggerRevisionConflict(recNoAuth, ctx, f.projectID, tr.ID, "conflict")
	require.Equal(t, http.StatusConflict, recNoAuth.Code, recNoAuth.Body.String())
	code, _, hasCur = decodeRevisionConflictDetails(t, recNoAuth.Body.Bytes())
	assert.Equal(t, apierr.ErrCodeRevisionConflict, code)
	assert.False(t, hasCur, "unauthenticated context must NOT receive currentRevision: %s", recNoAuth.Body.String())
}

// TestTriggersRevision_AC3_PauseResumeDeleteIfMatch verifies AC 3 and AC 4 on
// pause, resume, and delete: stale If-Match returns 409 revision_conflict with
// currentRevision and leaves the row unchanged; malformed If-Match returns 400;
// matching If-Match succeeds with ETag equal to the new revision; absent
// If-Match succeeds against the current row.
func TestTriggersRevision_AC3_PauseResumeDeleteIfMatch(t *testing.T) {
	f := setupTriggersTestFixture(t)
	ctx := context.Background()
	ep := f.seedWebhookEndpoint(t, f.ownerAuth, "ac3-ep")

	createRec := f.doTrigger(t, f.ownerAuth, "", http.MethodPost, CreateTriggerRequest{
		Name:   "ac3-tr",
		Source: TriggerSourceSpec{Kind: store.TriggerSourceKindWebhook, ID: ep.ID},
		Action: TriggerActionSpec{Type: "message", AgentID: f.targetAgent.ID, Message: "hi"},
	})
	require.Equal(t, http.StatusCreated, createRec.Code, createRec.Body.String())
	var created TriggerResponse
	require.NoError(t, json.Unmarshal(createRec.Body.Bytes(), &created))
	require.Equal(t, int64(1), created.Revision)

	// Advance to revision 2 via a name-only PATCH so rev 1 is stale.
	renamed := "ac3-tr-v2"
	patchRec := f.doTriggerWithHeaders(t, f.ownerAuth, created.ID, http.MethodPatch,
		UpdateTriggerRequest{Name: &renamed}, map[string]string{"If-Match": `"1"`})
	require.Equal(t, http.StatusOK, patchRec.Code, patchRec.Body.String())
	require.Equal(t, `"2"`, patchRec.Header().Get("ETag"))

	// --- Pause ---
	for _, bad := range []string{`"not-a-rev"`, `"0"`, `"-1"`, `"*"`} {
		rec := f.doTriggerWithHeaders(t, f.ownerAuth, created.ID+"/pause", http.MethodPost, nil,
			map[string]string{"If-Match": bad})
		require.Equal(t, http.StatusBadRequest, rec.Code, "bad If-Match=%s body=%s", bad, rec.Body.String())
		assert.NotContains(t, rec.Body.String(), created.ID)
		assert.NotContains(t, rec.Body.String(), renamed)
		assert.NotContains(t, rec.Body.String(), "currentRevision")
		assert.NotContains(t, rec.Body.String(), "not-a-rev")
	}
	row, err := f.store.GetTrigger(ctx, created.ID)
	require.NoError(t, err)
	assert.Equal(t, store.TriggerStatusActive, row.Status)
	assert.Equal(t, int64(2), row.Revision)

	// Stale If-Match on pause -> 409 revision_conflict with currentRevision=2; row unchanged.
	stalePause := f.doTriggerWithHeaders(t, f.ownerAuth, created.ID+"/pause", http.MethodPost, nil,
		map[string]string{"If-Match": `"1"`})
	require.Equal(t, http.StatusConflict, stalePause.Code, stalePause.Body.String())
	code, curRev, hasCur := decodeRevisionConflictDetails(t, stalePause.Body.Bytes())
	assert.Equal(t, apierr.ErrCodeRevisionConflict, code)
	require.True(t, hasCur, "409 body must include details.currentRevision: %s", stalePause.Body.String())
	assert.Equal(t, int64(2), curRev)
	row, err = f.store.GetTrigger(ctx, created.ID)
	require.NoError(t, err)
	assert.Equal(t, store.TriggerStatusActive, row.Status)
	assert.Equal(t, int64(2), row.Revision)

	// Matching If-Match on pause -> 200 OK, ETag "3", revision 3, status paused.
	okPause := f.doTriggerWithHeaders(t, f.ownerAuth, created.ID+"/pause", http.MethodPost, nil,
		map[string]string{"If-Match": `"2"`})
	require.Equal(t, http.StatusOK, okPause.Code, okPause.Body.String())
	assert.Equal(t, `"3"`, okPause.Header().Get("ETag"))
	var pausedResp TriggerResponse
	require.NoError(t, json.Unmarshal(okPause.Body.Bytes(), &pausedResp))
	assert.Equal(t, store.TriggerStatusPaused, pausedResp.Status)
	assert.Equal(t, int64(3), pausedResp.Revision)

	// Stale If-Match on already-paused trigger -> 409 revision_conflict (not 400); row unchanged.
	stalePauseAfter := f.doTriggerWithHeaders(t, f.ownerAuth, created.ID+"/pause", http.MethodPost, nil,
		map[string]string{"If-Match": `"2"`})
	require.Equal(t, http.StatusConflict, stalePauseAfter.Code, stalePauseAfter.Body.String())
	code, curRev, hasCur = decodeRevisionConflictDetails(t, stalePauseAfter.Body.Bytes())
	assert.Equal(t, apierr.ErrCodeRevisionConflict, code)
	require.True(t, hasCur)
	assert.Equal(t, int64(3), curRev)
	row, err = f.store.GetTrigger(ctx, created.ID)
	require.NoError(t, err)
	assert.Equal(t, store.TriggerStatusPaused, row.Status)
	assert.Equal(t, int64(3), row.Revision)

	// Matching and absent If-Match on already-paused trigger -> 400 validation error; row unchanged.
	alreadyPaused := f.doTriggerWithHeaders(t, f.ownerAuth, created.ID+"/pause", http.MethodPost, nil,
		map[string]string{"If-Match": `"3"`})
	require.Equal(t, http.StatusBadRequest, alreadyPaused.Code, alreadyPaused.Body.String())
	alreadyPausedNoHdr := f.doTrigger(t, f.ownerAuth, created.ID+"/pause", http.MethodPost, nil)
	require.Equal(t, http.StatusBadRequest, alreadyPausedNoHdr.Code, alreadyPausedNoHdr.Body.String())
	row, err = f.store.GetTrigger(ctx, created.ID)
	require.NoError(t, err)
	assert.Equal(t, store.TriggerStatusPaused, row.Status)
	assert.Equal(t, int64(3), row.Revision)

	// --- Resume ---
	for _, bad := range []string{`"bogus"`, `"0"`, `"-2"`, `"*"`} {
		rec := f.doTriggerWithHeaders(t, f.ownerAuth, created.ID+"/resume", http.MethodPost, nil,
			map[string]string{"If-Match": bad})
		require.Equal(t, http.StatusBadRequest, rec.Code, "bad If-Match=%s body=%s", bad, rec.Body.String())
		assert.NotContains(t, rec.Body.String(), created.ID)
		assert.NotContains(t, rec.Body.String(), renamed)
		assert.NotContains(t, rec.Body.String(), "currentRevision")
		assert.NotContains(t, rec.Body.String(), "bogus")
	}
	row, err = f.store.GetTrigger(ctx, created.ID)
	require.NoError(t, err)
	assert.Equal(t, store.TriggerStatusPaused, row.Status)
	assert.Equal(t, int64(3), row.Revision)

	// Stale If-Match on resume -> 409 revision_conflict with currentRevision=3; row unchanged.
	staleResume := f.doTriggerWithHeaders(t, f.ownerAuth, created.ID+"/resume", http.MethodPost, nil,
		map[string]string{"If-Match": `"2"`})
	require.Equal(t, http.StatusConflict, staleResume.Code, staleResume.Body.String())
	code, curRev, hasCur = decodeRevisionConflictDetails(t, staleResume.Body.Bytes())
	assert.Equal(t, apierr.ErrCodeRevisionConflict, code)
	require.True(t, hasCur, "409 body must include details.currentRevision: %s", staleResume.Body.String())
	assert.Equal(t, int64(3), curRev)
	row, err = f.store.GetTrigger(ctx, created.ID)
	require.NoError(t, err)
	assert.Equal(t, store.TriggerStatusPaused, row.Status)
	assert.Equal(t, int64(3), row.Revision)

	// Matching If-Match on resume -> 200 OK, ETag "4" (new revision, never pre-write "3"), status active.
	okResume := f.doTriggerWithHeaders(t, f.ownerAuth, created.ID+"/resume", http.MethodPost, nil,
		map[string]string{"If-Match": `"3"`})
	require.Equal(t, http.StatusOK, okResume.Code, okResume.Body.String())
	assert.Equal(t, `"4"`, okResume.Header().Get("ETag"))
	var resumedResp TriggerResponse
	require.NoError(t, json.Unmarshal(okResume.Body.Bytes(), &resumedResp))
	assert.Equal(t, store.TriggerStatusActive, resumedResp.Status)
	assert.Equal(t, int64(4), resumedResp.Revision)

	// Stale If-Match on already-active trigger -> 409 revision_conflict (not 400); row unchanged.
	staleResumeAfter := f.doTriggerWithHeaders(t, f.ownerAuth, created.ID+"/resume", http.MethodPost, nil,
		map[string]string{"If-Match": `"3"`})
	require.Equal(t, http.StatusConflict, staleResumeAfter.Code, staleResumeAfter.Body.String())
	code, curRev, hasCur = decodeRevisionConflictDetails(t, staleResumeAfter.Body.Bytes())
	assert.Equal(t, apierr.ErrCodeRevisionConflict, code)
	require.True(t, hasCur)
	assert.Equal(t, int64(4), curRev)
	row, err = f.store.GetTrigger(ctx, created.ID)
	require.NoError(t, err)
	assert.Equal(t, store.TriggerStatusActive, row.Status)
	assert.Equal(t, int64(4), row.Revision)

	// Matching and absent If-Match on already-active trigger -> 400 validation error; row unchanged.
	alreadyActive := f.doTriggerWithHeaders(t, f.ownerAuth, created.ID+"/resume", http.MethodPost, nil,
		map[string]string{"If-Match": `"4"`})
	require.Equal(t, http.StatusBadRequest, alreadyActive.Code, alreadyActive.Body.String())
	alreadyActiveNoHdr := f.doTrigger(t, f.ownerAuth, created.ID+"/resume", http.MethodPost, nil)
	require.Equal(t, http.StatusBadRequest, alreadyActiveNoHdr.Code, alreadyActiveNoHdr.Body.String())
	row, err = f.store.GetTrigger(ctx, created.ID)
	require.NoError(t, err)
	assert.Equal(t, store.TriggerStatusActive, row.Status)
	assert.Equal(t, int64(4), row.Revision)

	// Absent If-Match on pause and resume -> succeed against current row with updated ETags.
	noHdrPause := f.doTrigger(t, f.ownerAuth, created.ID+"/pause", http.MethodPost, nil)
	require.Equal(t, http.StatusOK, noHdrPause.Code, noHdrPause.Body.String())
	assert.Equal(t, `"5"`, noHdrPause.Header().Get("ETag"))

	noHdrResume := f.doTrigger(t, f.ownerAuth, created.ID+"/resume", http.MethodPost, nil)
	require.Equal(t, http.StatusOK, noHdrResume.Code, noHdrResume.Body.String())
	assert.Equal(t, `"6"`, noHdrResume.Header().Get("ETag"))

	// --- Delete ---
	for _, bad := range []string{`"nope"`, `"0"`, `"-1"`, `"*"`} {
		rec := f.doTriggerWithHeaders(t, f.ownerAuth, created.ID, http.MethodDelete, nil,
			map[string]string{"If-Match": bad})
		require.Equal(t, http.StatusBadRequest, rec.Code, "bad If-Match=%s body=%s", bad, rec.Body.String())
		assert.NotContains(t, rec.Body.String(), created.ID)
		assert.NotContains(t, rec.Body.String(), renamed)
		assert.NotContains(t, rec.Body.String(), "currentRevision")
		assert.NotContains(t, rec.Body.String(), "nope")
	}
	row, err = f.store.GetTrigger(ctx, created.ID)
	require.NoError(t, err)
	assert.Equal(t, store.TriggerStatusActive, row.Status)
	assert.Equal(t, int64(6), row.Revision)

	// Stale If-Match on delete -> 409 revision_conflict with currentRevision=6; row still exists.
	staleDelete := f.doTriggerWithHeaders(t, f.ownerAuth, created.ID, http.MethodDelete, nil,
		map[string]string{"If-Match": `"5"`})
	require.Equal(t, http.StatusConflict, staleDelete.Code, staleDelete.Body.String())
	code, curRev, hasCur = decodeRevisionConflictDetails(t, staleDelete.Body.Bytes())
	assert.Equal(t, apierr.ErrCodeRevisionConflict, code)
	require.True(t, hasCur, "409 body must include details.currentRevision: %s", staleDelete.Body.String())
	assert.Equal(t, int64(6), curRev)
	row, err = f.store.GetTrigger(ctx, created.ID)
	require.NoError(t, err)
	assert.Equal(t, int64(6), row.Revision)

	// Matching If-Match on delete -> 204 No Content; row deleted.
	okDelete := f.doTriggerWithHeaders(t, f.ownerAuth, created.ID, http.MethodDelete, nil,
		map[string]string{"If-Match": `"6"`})
	require.Equal(t, http.StatusNoContent, okDelete.Code, okDelete.Body.String())
	_, err = f.store.GetTrigger(ctx, created.ID)
	assert.ErrorIs(t, err, store.ErrNotFound)

	// Absent If-Match on delete -> 204 No Content against current row.
	createRec2 := f.doTrigger(t, f.ownerAuth, "", http.MethodPost, CreateTriggerRequest{
		Name:   "ac3-tr-uncond-del",
		Source: TriggerSourceSpec{Kind: store.TriggerSourceKindWebhook, ID: ep.ID},
		Action: TriggerActionSpec{Type: "message", AgentID: f.targetAgent.ID, Message: "hi"},
	})
	require.Equal(t, http.StatusCreated, createRec2.Code, createRec2.Body.String())
	var created2 TriggerResponse
	require.NoError(t, json.Unmarshal(createRec2.Body.Bytes(), &created2))

	noHdrDelete := f.doTrigger(t, f.ownerAuth, created2.ID, http.MethodDelete, nil)
	require.Equal(t, http.StatusNoContent, noHdrDelete.Code, noHdrDelete.Body.String())
	_, err = f.store.GetTrigger(ctx, created2.ID)
	assert.ErrorIs(t, err, store.ErrNotFound)
}

// TestTriggersRevision_AC3_ConflictDetailGatingPauseResumeDelete verifies
// authz-before-If-Match ordering and conflict detail gating across pause,
// resume, and delete: cross-project (404) and unauthorized (403) callers
// sending stale, matching, or malformed If-Match receive their authz outcome
// with no currentRevision or header echo and the row unchanged; callers that
// lose read access concurrently receive 409 revision_conflict without
// currentRevision.
func TestTriggersRevision_AC3_ConflictDetailGatingPauseResumeDelete(t *testing.T) {
	f := setupTriggersTestFixture(t)
	ctx := context.Background()
	ep := f.seedWebhookEndpoint(t, f.agentAAuth, "ac3-gate-ep")

	makeAgentTrigger := func(name, status string) *store.Trigger {
		tr := &store.Trigger{
			ID:             api.NewUUID(),
			ProjectID:      f.projectID,
			Name:           name,
			SourceKind:     store.TriggerSourceKindWebhook,
			SourceID:       ep.ID,
			MatchTypes:     []string{"webhook.received"},
			MatchDialect:   store.TriggerDialectCEL,
			ActionType:     store.TriggerActionMessage,
			ActionPayload:  `{"agentId":"` + f.targetAgent.ID + `","agentName":"` + f.targetAgent.Slug + `","message":"hi"}`,
			SubjectDialect: store.TriggerDialectCEL,
			SubjectMode:    store.TriggerSubjectModeNew,
			Status:         status,
			CreatedBy:      f.agentA.ID,
			InitiatorAttribution: store.InitiatorAttribution{
				AttributionVersion:      1,
				InitiatorPrincipalKind:  store.DelegationPrincipalAgent,
				InitiatorPrincipalID:    f.agentA.ID,
				InitiatorCredentialKind: store.InitiatorCredentialKindAgent,
				AuthorizationRevision:   1,
			},
			AuthorityCeiling: store.EffectCeiling{
				Version: 1,
				Kind:    store.EffectCeilingPrincipal,
			},
		}
		require.NoError(t, f.store.CreateTrigger(ctx, tr))
		got, err := f.store.GetTrigger(ctx, tr.ID)
		require.NoError(t, err)
		return got
	}

	// 1. Cross-project and unauthorized callers with stale, matching, and
	// malformed If-Match on pause/resume/delete must receive the authz outcome
	// (404 for cross-project, 403 for unauthorized), never 400 or 409, with
	// no currentRevision/header echo and the row unchanged.
	activeTr := makeAgentTrigger("ac3-authz-active-tr", store.TriggerStatusActive)
	pausedTr := makeAgentTrigger("ac3-authz-paused-tr", store.TriggerStatusPaused)
	headers := []struct {
		name  string
		value string
	}{
		{"stale", `"99"`},
		{"matching", `"1"`},
		{"malformed", `not-a-rev`},
	}
	verbs := []struct {
		name    string
		method  string
		trigger *store.Trigger
		suffix  string
	}{
		{"pause", http.MethodPost, activeTr, activeTr.ID + "/pause"},
		{"resume", http.MethodPost, pausedTr, pausedTr.ID + "/resume"},
		{"delete", http.MethodDelete, activeTr, activeTr.ID},
	}
	callers := []struct {
		name       string
		auth       principal.Identity
		projectID  string
		wantStatus int
	}{
		{"cross-project", f.ownerAuth, f.otherProjID, http.StatusNotFound},
		{"unauthorized-agent", f.agentBAuth, f.projectID, http.StatusForbidden},
		{"unauthorized-viewer", f.viewerAuth, f.projectID, http.StatusForbidden},
	}
	for _, caller := range callers {
		for _, verb := range verbs {
			for _, hdr := range headers {
				t.Run(caller.name+"/"+verb.name+"/"+hdr.name, func(t *testing.T) {
					req := f.deps.env.Request(verb.method, "/api/v1/projects/"+caller.projectID+"/triggers/"+verb.suffix, nil, caller.auth)
					req.Header.Set("If-Match", hdr.value)
					rec := httptest.NewRecorder()
					f.svc.HandleTriggers(rec, req, caller.projectID, verb.suffix)
					require.Equal(t, caller.wantStatus, rec.Code, rec.Body.String())
					assert.NotContains(t, rec.Body.String(), "currentRevision")
					assert.NotContains(t, rec.Body.String(), "not-a-rev")

					after, gErr := f.store.GetTrigger(ctx, verb.trigger.ID)
					require.NoError(t, gErr, "trigger row must still exist after rejected %s", verb.name)
					assert.Equal(t, verb.trigger.Status, after.Status)
					assert.Equal(t, verb.trigger.Revision, after.Revision)
				})
			}
		}
	}

	reattributeToOwner := func(hookCtx context.Context, triggerID string) {
		cur, gErr := f.store.GetTrigger(hookCtx, triggerID)
		require.NoError(t, gErr)
		ownerAttr := store.InitiatorAttribution{
			AttributionVersion:      1,
			InitiatorPrincipalKind:  store.DelegationPrincipalUser,
			InitiatorPrincipalID:    f.owner.ID,
			InitiatorCredentialKind: store.InitiatorCredentialKindSession,
			AuthorizationRevision:   cur.InitiatorAttribution.AuthorizationRevision + 1,
		}
		require.NoError(t, f.store.UpdateTrigger(hookCtx, cur, store.TriggerFieldMask{}, cur.Revision, &ownerAttr))
	}

	// 2. Concurrent read-access loss on pause, resume, delete -> 409 WITHOUT currentRevision.
	t.Run("no-read-access/pause", func(t *testing.T) {
		tr := makeAgentTrigger("ac3-noread-pause", store.TriggerStatusActive)
		req := httptest.NewRequest(http.MethodPost, "/api/v1/projects/"+f.projectID+"/triggers/"+tr.ID+"/pause", nil)
		req = req.WithContext(f.deps.env.Callers.WithContext(req.Context(), f.agentAAuth))
		rec := httptest.NewRecorder()
		_, ok := f.svc.PauseTriggerCore(rec, req, f.projectID, tr, tr.Revision, &TriggerTxHooks{
			BeforeTx: func(hookCtx context.Context) { reattributeToOwner(hookCtx, tr.ID) },
		})
		require.False(t, ok)
		require.Equal(t, http.StatusConflict, rec.Code, rec.Body.String())
		code, _, hasCur := decodeRevisionConflictDetails(t, rec.Body.Bytes())
		assert.Equal(t, apierr.ErrCodeRevisionConflict, code)
		assert.False(t, hasCur, "lost read access on pause must omit currentRevision: %s", rec.Body.String())
	})

	t.Run("no-read-access/resume", func(t *testing.T) {
		tr := makeAgentTrigger("ac3-noread-resume", store.TriggerStatusPaused)
		req := httptest.NewRequest(http.MethodPost, "/api/v1/projects/"+f.projectID+"/triggers/"+tr.ID+"/resume", nil)
		req = req.WithContext(f.deps.env.Callers.WithContext(req.Context(), f.agentAAuth))
		rec := httptest.NewRecorder()
		_, ok := f.svc.ResumeTriggerCore(rec, req, f.projectID, tr, tr.Revision, &TriggerTxHooks{
			BeforeTx: func(hookCtx context.Context) { reattributeToOwner(hookCtx, tr.ID) },
		})
		require.False(t, ok)
		require.Equal(t, http.StatusConflict, rec.Code, rec.Body.String())
		code, _, hasCur := decodeRevisionConflictDetails(t, rec.Body.Bytes())
		assert.Equal(t, apierr.ErrCodeRevisionConflict, code)
		assert.False(t, hasCur, "lost read access on resume must omit currentRevision: %s", rec.Body.String())
	})

	t.Run("no-read-access/delete", func(t *testing.T) {
		tr := makeAgentTrigger("ac3-noread-delete", store.TriggerStatusActive)
		req := httptest.NewRequest(http.MethodDelete, "/api/v1/projects/"+f.projectID+"/triggers/"+tr.ID, nil)
		req = req.WithContext(f.deps.env.Callers.WithContext(req.Context(), f.agentAAuth))
		rec := httptest.NewRecorder()
		ok := f.svc.DeleteTriggerCore(rec, req, f.projectID, tr, tr.Revision, &TriggerTxHooks{
			BeforeTx: func(hookCtx context.Context) { reattributeToOwner(hookCtx, tr.ID) },
		})
		require.False(t, ok)
		require.Equal(t, http.StatusConflict, rec.Code, rec.Body.String())
		code, _, hasCur := decodeRevisionConflictDetails(t, rec.Body.Bytes())
		assert.Equal(t, apierr.ErrCodeRevisionConflict, code)
		assert.False(t, hasCur, "lost read access on delete must omit currentRevision: %s", rec.Body.String())
	})
}

// TestTriggersRevision_UpdateHeaderAndBodyPrecedence verifies that PATCH checks
// the If-Match header before the body expectedRevision field and requires both
// to match when both are supplied:
//   - stale If-Match + current body expectedRevision -> 409, row unchanged
//   - current If-Match + stale body expectedRevision -> 409, row unchanged
//   - current If-Match + current body expectedRevision -> 200 with new ETag
func TestTriggersRevision_UpdateHeaderAndBodyPrecedence(t *testing.T) {
	f := setupTriggersTestFixture(t)
	ctx := context.Background()
	ep := f.seedWebhookEndpoint(t, f.ownerAuth, "prec-ep")

	createRec := f.doTrigger(t, f.ownerAuth, "", http.MethodPost, CreateTriggerRequest{
		Name:   "prec-v1",
		Source: TriggerSourceSpec{Kind: store.TriggerSourceKindWebhook, ID: ep.ID},
		Action: TriggerActionSpec{Type: "message", AgentID: f.targetAgent.ID, Message: "hi"},
	})
	require.Equal(t, http.StatusCreated, createRec.Code, createRec.Body.String())
	var created TriggerResponse
	require.NoError(t, json.Unmarshal(createRec.Body.Bytes(), &created))
	require.Equal(t, int64(1), created.Revision)

	// Advance to revision 2 so both stale (1) and current (2) are positive revisions.
	nameV2 := "prec-v2"
	advRec := f.doTriggerWithHeaders(t, f.ownerAuth, created.ID, http.MethodPatch,
		UpdateTriggerRequest{Name: &nameV2}, map[string]string{"If-Match": `"1"`})
	require.Equal(t, http.StatusOK, advRec.Code, advRec.Body.String())
	assert.Equal(t, `"2"`, advRec.Header().Get("ETag"))

	staleRev := int64(1)
	curRev := int64(2)

	// 1. Header stale + body current -> 409 revision_conflict; row unchanged.
	staleHdrName := "prec-stale-header"
	recStaleHdr := f.doTriggerWithHeaders(t, f.ownerAuth, created.ID, http.MethodPatch,
		UpdateTriggerRequest{Name: &staleHdrName, ExpectedRevision: &curRev},
		map[string]string{"If-Match": `"1"`})
	require.Equal(t, http.StatusConflict, recStaleHdr.Code, recStaleHdr.Body.String())
	code, reportedRev, hasCur := decodeRevisionConflictDetails(t, recStaleHdr.Body.Bytes())
	assert.Equal(t, apierr.ErrCodeRevisionConflict, code)
	require.True(t, hasCur, "409 body must include details.currentRevision: %s", recStaleHdr.Body.String())
	assert.Equal(t, int64(2), reportedRev)

	rowAfterStaleHdr, err := f.store.GetTrigger(ctx, created.ID)
	require.NoError(t, err)
	assert.Equal(t, "prec-v2", rowAfterStaleHdr.Name)
	assert.Equal(t, int64(2), rowAfterStaleHdr.Revision)

	// 2. Header current + body stale -> 409 revision_conflict; row unchanged.
	staleBodyName := "prec-stale-body"
	recStaleBody := f.doTriggerWithHeaders(t, f.ownerAuth, created.ID, http.MethodPatch,
		UpdateTriggerRequest{Name: &staleBodyName, ExpectedRevision: &staleRev},
		map[string]string{"If-Match": `"2"`})
	require.Equal(t, http.StatusConflict, recStaleBody.Code, recStaleBody.Body.String())
	code, reportedRev, hasCur = decodeRevisionConflictDetails(t, recStaleBody.Body.Bytes())
	assert.Equal(t, apierr.ErrCodeRevisionConflict, code)
	require.True(t, hasCur, "409 body must include details.currentRevision: %s", recStaleBody.Body.String())
	assert.Equal(t, int64(2), reportedRev)

	rowAfterStaleBody, err := f.store.GetTrigger(ctx, created.ID)
	require.NoError(t, err)
	assert.Equal(t, "prec-v2", rowAfterStaleBody.Name)
	assert.Equal(t, int64(2), rowAfterStaleBody.Revision)

	// 3. Both current -> 200 OK with new ETag "3" and persisted row updated.
	nameV3 := "prec-v3"
	recBothCur := f.doTriggerWithHeaders(t, f.ownerAuth, created.ID, http.MethodPatch,
		UpdateTriggerRequest{Name: &nameV3, ExpectedRevision: &curRev},
		map[string]string{"If-Match": `"2"`})
	require.Equal(t, http.StatusOK, recBothCur.Code, recBothCur.Body.String())
	assert.Equal(t, `"3"`, recBothCur.Header().Get("ETag"))
	var afterBoth TriggerResponse
	require.NoError(t, json.Unmarshal(recBothCur.Body.Bytes(), &afterBoth))
	assert.Equal(t, int64(3), afterBoth.Revision)
	assert.Equal(t, "prec-v3", afterBoth.Name)

	rowAfterBoth, err := f.store.GetTrigger(ctx, created.ID)
	require.NoError(t, err)
	assert.Equal(t, "prec-v3", rowAfterBoth.Name)
	assert.Equal(t, int64(3), rowAfterBoth.Revision)
}
