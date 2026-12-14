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
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/GoogleCloudPlatform/scion/pkg/api"
	"github.com/GoogleCloudPlatform/scion/pkg/experiments"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/trigger"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
)

func seedProcessedEventWithNoMatch(t *testing.T, f *triggersTestFixture, epID string, summary []byte) string {
	t.Helper()
	ctx := context.Background()
	now := time.Date(2026, 12, 13, 15, 0, 0, 0, time.UTC)
	evID := api.NewUUID()
	require.NoError(t, f.store.CreateTriggerEvent(ctx, &store.TriggerEvent{
		ID:         evID,
		ProjectID:  f.projectID,
		SourceKind: store.TriggerSourceKindWebhook,
		SourceID:   epID,
		Type:       "webhook.received",
		Subject:    "webhook:" + epID,
		DedupKey:   "deliv-" + evID,
		OccurredAt: now,
		ReceivedAt: now,
		Payload:    `{"ok":true}`,
		Status:     store.TriggerEventStatusPending,
		CreatedAt:  now,
	}))
	var opts []store.EventProcessedOption
	if len(summary) > 0 {
		opts = []store.EventProcessedOption{{NoMatchSummary: summary}}
	}
	require.NoError(t, f.store.MarkTriggerEventProcessed(ctx, evID, now.Add(time.Second), 0, 0, opts...))
	return evID
}

func TestGetTriggerEvent_NoMatch_UserSeesAllCandidates(t *testing.T) {
	f := setupTriggersTestFixture(t)
	f.deps.experiments[experiments.TriggerNoMatchTrace] = true
	ep := f.seedWebhookEndpoint(t, f.ownerAuth, "nm-user-ep")

	summary := []byte(`{"v":1,"evaluated":2,"candidates":[{"trigger_id":"` + api.NewUUID() + `","revision":1,"outcome":"no_match","reason":"element_false","types":{"match":true},"rejected_by":{"i":1,"class":"false"}},{"trigger_id":"` + api.NewUUID() + `","revision":2,"outcome":"no_match","reason":"types","types":{"match":false}}]}`)
	evID := seedProcessedEventWithNoMatch(t, f, ep.ID, summary)

	rec := f.doTriggerEvents(t, f.ownerAuth, evID, http.MethodGet, nil)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())

	var detail TriggerEventDetailResponse
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &detail))
	require.NotNil(t, detail.NoMatch)
	assert.Equal(t, 1, detail.NoMatch.Version)
	assert.Equal(t, 2, detail.NoMatch.Evaluated)
	assert.Equal(t, 0, detail.NoMatch.HiddenCount)
	require.Len(t, detail.NoMatch.Candidates, 2)
	assert.NotContains(t, rec.Body.String(), `"hiddenCount"`)
}

func TestGetTriggerEvent_NoMatch_FlagOffOmitsFieldEvenWhenStored(t *testing.T) {
	f := setupTriggersTestFixture(t)
	f.deps.experiments[experiments.TriggerNoMatchTrace] = false
	ep := f.seedWebhookEndpoint(t, f.ownerAuth, "nm-off-ep")

	summary := []byte(`{"v":1,"evaluated":1,"candidates":[{"trigger_id":"` + api.NewUUID() + `","revision":1,"outcome":"no_match","reason":"types","types":{"match":false}}]}`)
	evID := seedProcessedEventWithNoMatch(t, f, ep.ID, summary)

	rec := f.doTriggerEvents(t, f.ownerAuth, evID, http.MethodGet, nil)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	assert.NotContains(t, rec.Body.String(), `"noMatch"`)

	var detail TriggerEventDetailResponse
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &detail))
	assert.Nil(t, detail.NoMatch)
}

func TestGetTriggerEvent_NoMatch_AgentSeesOnlyHeldAndTargetReadableWithHiddenCount(t *testing.T) {
	f := setupTriggersTestFixture(t)
	f.deps.experiments[experiments.TriggerNoMatchTrace] = true
	ep := f.seedWebhookEndpoint(t, f.agentAAuth, "nm-agent-ep")

	// 1. Trigger held by the calling agent (f.agentAAuth -> f.agentA).
	recHeld := f.doTrigger(t, f.agentAAuth, "", http.MethodPost, CreateTriggerRequest{
		Name:   "agent-held-tr",
		Source: TriggerSourceSpec{Kind: store.TriggerSourceKindWebhook, ID: ep.ID},
		Action: TriggerActionSpec{Type: "message", AgentID: f.agentA.ID, Message: "hi"},
	})
	require.Equal(t, http.StatusCreated, recHeld.Code, recHeld.Body.String())
	var trHeld TriggerResponse
	require.NoError(t, json.Unmarshal(recHeld.Body.Bytes(), &trHeld))

	// 2. Trigger held by owner, targeting f.agentA via message action.
	recTarget := f.doTrigger(t, f.ownerAuth, "", http.MethodPost, CreateTriggerRequest{
		Name:   "owner-targets-agent-tr",
		Source: TriggerSourceSpec{Kind: store.TriggerSourceKindWebhook, ID: ep.ID},
		Action: TriggerActionSpec{Type: "message", AgentID: f.agentA.ID, Message: "hi"},
	})
	require.Equal(t, http.StatusCreated, recTarget.Code, recTarget.Body.String())
	var trTarget TriggerResponse
	require.NoError(t, json.Unmarshal(recTarget.Body.Bytes(), &trTarget))

	// 3. Trigger held by owner, targeting a different agent (agentB).
	recOther := f.doTrigger(t, f.ownerAuth, "", http.MethodPost, CreateTriggerRequest{
		Name:   "owner-other-agent-tr",
		Source: TriggerSourceSpec{Kind: store.TriggerSourceKindWebhook, ID: ep.ID},
		Action: TriggerActionSpec{Type: "message", AgentID: f.agentB.ID, Message: "hi"},
	})
	require.Equal(t, http.StatusCreated, recOther.Code, recOther.Body.String())
	var trOther TriggerResponse
	require.NoError(t, json.Unmarshal(recOther.Body.Bytes(), &trOther))

	rawSummary, err := json.Marshal(trigger.NoMatchSummary{
		Version:   1,
		Evaluated: 3,
		Candidates: []trigger.NoMatchCandidate{
			{TriggerID: trHeld.ID, Revision: 1, Outcome: trigger.CandidateOutcomeNoMatch, Reason: trigger.CandidateReasonElementFalse, Types: trigger.CandidateTypesResult{Match: true}},
			{TriggerID: trTarget.ID, Revision: 1, Outcome: trigger.CandidateOutcomeNoMatch, Reason: trigger.CandidateReasonTypes},
			{TriggerID: trOther.ID, Revision: 1, Outcome: trigger.CandidateOutcomeNoMatch, Reason: trigger.CandidateReasonTypes},
		},
	})
	require.NoError(t, err)
	evID := seedProcessedEventWithNoMatch(t, f, ep.ID, rawSummary)

	// With hub.triggers_target_agent_read OFF: agent sees only trHeld; 2 hidden.
	f.deps.experiments[experiments.TriggersTargetAgentRead] = false
	rec := f.doTriggerEvents(t, f.agentAAuth, evID, http.MethodGet, nil)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	var detailOff TriggerEventDetailResponse
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &detailOff))
	require.NotNil(t, detailOff.NoMatch)
	require.Len(t, detailOff.NoMatch.Candidates, 1)
	assert.Equal(t, trHeld.ID, detailOff.NoMatch.Candidates[0].TriggerID)
	assert.Equal(t, 2, detailOff.NoMatch.HiddenCount)

	// With hub.triggers_target_agent_read ON: agent sees trHeld and trTarget; 1 hidden (trOther).
	f.deps.experiments[experiments.TriggersTargetAgentRead] = true
	rec = f.doTriggerEvents(t, f.agentAAuth, evID, http.MethodGet, nil)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	var detailOn TriggerEventDetailResponse
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &detailOn))
	require.NotNil(t, detailOn.NoMatch)
	require.Len(t, detailOn.NoMatch.Candidates, 2)
	assert.Equal(t, []string{trHeld.ID, trTarget.ID}, []string{
		detailOn.NoMatch.Candidates[0].TriggerID,
		detailOn.NoMatch.Candidates[1].TriggerID,
	})
	assert.Equal(t, 1, detailOn.NoMatch.HiddenCount)
}

func TestGetTriggerEvent_NoMatch_AgentHidesDeletedOrCrossProjectTrigger(t *testing.T) {
	f := setupTriggersTestFixture(t)
	f.deps.experiments[experiments.TriggerNoMatchTrace] = true
	f.deps.experiments[experiments.TriggersTargetAgentRead] = true
	ep := f.seedWebhookEndpoint(t, f.agentAAuth, "nm-agent-del-ep")

	ctx := context.Background()
	epOther := &store.WebhookEndpoint{
		ID:                  api.NewUUID(),
		ProjectID:           f.otherProjID,
		Name:                "nm-other-proj-ep",
		OwnerPrincipalKind:  store.DelegationPrincipalUser,
		OwnerPrincipalID:    f.owner.ID,
		OwnerCredentialKind: store.InitiatorCredentialKindSession,
		SecretVersion:       1,
		SignatureMode:       store.WebhookSignatureModeScionV1,
		Status:              store.WebhookEndpointStatusActive,
		CreatedBy:           f.owner.ID,
	}
	require.NoError(t, f.store.CreateWebhookEndpoint(ctx, epOther))

	// Seed a real trigger in a second project that would otherwise be readable
	// by agentA (authored by and targeting agentA) if the project check were absent.
	trCrossProj := &store.Trigger{
		ID:             api.NewUUID(),
		ProjectID:      f.otherProjID,
		Name:           "nm-cross-project-tr",
		SourceKind:     store.TriggerSourceKindWebhook,
		SourceID:       epOther.ID,
		MatchTypes:     []string{"webhook.received"},
		MatchDialect:   store.TriggerDialectCEL,
		ActionType:     store.TriggerActionMessage,
		ActionPayload:  `{"agentId":"` + f.agentA.ID + `","agentName":"` + f.agentA.Slug + `","message":"hi"}`,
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
	require.NoError(t, f.store.CreateTrigger(ctx, trCrossProj))

	deletedID := api.NewUUID()
	rawSummary, err := json.Marshal(trigger.NoMatchSummary{
		Version:   1,
		Evaluated: 2,
		Candidates: []trigger.NoMatchCandidate{
			{TriggerID: deletedID, Revision: 1, Outcome: trigger.CandidateOutcomeNoMatch, Reason: trigger.CandidateReasonTypes},
			{TriggerID: trCrossProj.ID, Revision: 1, Outcome: trigger.CandidateOutcomeNoMatch, Reason: trigger.CandidateReasonTypes},
		},
	})
	require.NoError(t, err)
	evID := seedProcessedEventWithNoMatch(t, f, ep.ID, rawSummary)

	rec := f.doTriggerEvents(t, f.agentAAuth, evID, http.MethodGet, nil)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	assert.NotContains(t, rec.Body.String(), deletedID)
	assert.NotContains(t, rec.Body.String(), trCrossProj.ID)

	var detail TriggerEventDetailResponse
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &detail))
	require.NotNil(t, detail.NoMatch)
	assert.Empty(t, detail.NoMatch.Candidates)
	assert.Equal(t, 2, detail.NoMatch.HiddenCount)
}

func TestGetTriggerEvent_NoMatch_CorruptJSONOmittedGracefully(t *testing.T) {
	f := setupTriggersTestFixture(t)
	f.deps.experiments[experiments.TriggerNoMatchTrace] = true
	ep := f.seedWebhookEndpoint(t, f.ownerAuth, "nm-corrupt-ep")

	evID := seedProcessedEventWithNoMatch(t, f, ep.ID, []byte(`{not-valid-json`))

	rec := f.doTriggerEvents(t, f.ownerAuth, evID, http.MethodGet, nil)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	var detail TriggerEventDetailResponse
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &detail))
	assert.Nil(t, detail.NoMatch)
}
