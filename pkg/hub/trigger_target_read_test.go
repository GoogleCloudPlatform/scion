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

package hub

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/experiments"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/triggerhandlers"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func createApproverHeldMessageTrigger(t *testing.T, f *triggersTestFixture, epID, name, targetAgentID string) triggerhandlers.TriggerResponse {
	t.Helper()
	rec := f.doTrigger(t, f.ownerAuth, "", http.MethodPost, triggerhandlers.CreateTriggerRequest{
		Name: name,
		Source: triggerhandlers.TriggerSourceSpec{
			Kind: store.TriggerSourceKindWebhook,
			ID:   epID,
		},
		Match: &triggerhandlers.TriggerMatchSpec{
			Types: []string{"deploy.started"},
		},
		Action: triggerhandlers.TriggerActionSpec{
			Type:    store.TriggerActionMessage,
			AgentID: targetAgentID,
			Message: "deploy fired",
		},
	})
	require.Equal(t, http.StatusCreated, rec.Code, rec.Body.String())
	var tr triggerhandlers.TriggerResponse
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &tr))
	return tr
}

func seedTriggerFireForTargetReadTest(t *testing.T, f *triggersTestFixture, triggerID, eventID, targetAgentID string) *store.TriggerFire {
	t.Helper()
	ctx := context.Background()
	now := time.Now().UTC().Truncate(time.Second)
	finished := now.Add(250 * time.Millisecond)
	fire := &store.TriggerFire{
		ID:             tid("fire-" + triggerID),
		TriggerID:      triggerID,
		EventID:        eventID,
		ProjectID:      f.projectID,
		ActionIndex:    0,
		Subject:        "deploy.started",
		ActionType:     store.TriggerActionMessage,
		Status:         store.TriggerFireStatusFired,
		ResultRef:      "msg-123",
		DeliveredVia:   "conduit",
		TargetAgentID:  targetAgentID,
		Attempts:       1,
		MatchedThrough: "cel",
		DecidedDialect: "cel",
		RuleTrace:      `{"elements":[{"i":0,"dialect":"cel","class":"match","duration_ms":3}]}`,
		StartedAt:      now,
		FinishedAt:     &finished,
		LeaseUntil:     now.Add(time.Minute),
	}
	claimed, _, err := f.store.ClaimTriggerFire(ctx, fire)
	require.NoError(t, err)
	require.True(t, claimed)
	return fire
}

func TestTriggerTargetRead_ApproverHeldOracles(t *testing.T) {
	f := setupTriggersTestFixture(t)
	ep := f.mustCreateEndpoint(t, f.ownerAuth, "target-read-ep")
	tr := createApproverHeldMessageTrigger(t, f, ep.ID, "approver-held-msg-a", f.agentA.ID)
	seedTriggerFireForTargetReadTest(t, f, tr.ID, tid("ev-1"), f.agentA.ID)

	// Capture baseline (experiment OFF) denial shapes for comparison.
	setExperimentDefaultForTest(t, f.srv, experiments.TriggersTargetAgentRead, false)
	baselineGet := f.doTrigger(t, f.agentBAuth, tr.ID, http.MethodGet, nil)
	baselineHist := f.doTrigger(t, f.agentBAuth, tr.ID+"/history", http.MethodGet, nil)
	require.Equal(t, http.StatusForbidden, baselineGet.Code, baselineGet.Body.String())
	require.Equal(t, http.StatusForbidden, baselineHist.Code, baselineHist.Body.String())

	// Enable TriggersTargetAgentRead.
	setExperimentDefaultForTest(t, f.srv, experiments.TriggersTargetAgentRead, true)

	// Agent A (target) GET => 200.
	getA := f.doTrigger(t, f.agentAAuth, tr.ID, http.MethodGet, nil)
	require.Equal(t, http.StatusOK, getA.Code, getA.Body.String())
	var gotTr triggerhandlers.TriggerResponse
	require.NoError(t, json.Unmarshal(getA.Body.Bytes(), &gotTr))
	assert.Equal(t, tr.ID, gotTr.ID)
	assert.Equal(t, tr.Name, gotTr.Name)

	// Agent A (target) HISTORY => 200 with fire row.
	histA := f.doTrigger(t, f.agentAAuth, tr.ID+"/history", http.MethodGet, nil)
	require.Equal(t, http.StatusOK, histA.Code, histA.Body.String())
	var gotHist triggerhandlers.ListTriggerFiresResponse
	require.NoError(t, json.Unmarshal(histA.Body.Bytes(), &gotHist))
	require.Len(t, gotHist.Fires, 1)
	assert.Equal(t, tr.ID, gotHist.Fires[0].TriggerID)

	// Agent B (same project, not target) GET & HISTORY => same denial shape as today.
	getB := f.doTrigger(t, f.agentBAuth, tr.ID, http.MethodGet, nil)
	assert.Equal(t, baselineGet.Code, getB.Code)
	assert.Equal(t, baselineGet.Body.String(), getB.Body.String())

	histB := f.doTrigger(t, f.agentBAuth, tr.ID+"/history", http.MethodGet, nil)
	assert.Equal(t, baselineHist.Code, histB.Code)
	assert.Equal(t, baselineHist.Body.String(), histB.Body.String())

	// Agent A mutations => denied (same as today).
	desc := "mutated"
	pauseA := f.doTrigger(t, f.agentAAuth, tr.ID+"/pause", http.MethodPost, nil)
	assert.Equal(t, http.StatusForbidden, pauseA.Code, pauseA.Body.String())

	resumeA := f.doTrigger(t, f.agentAAuth, tr.ID+"/resume", http.MethodPost, nil)
	assert.Equal(t, http.StatusForbidden, resumeA.Code, resumeA.Body.String())

	updateA := f.doTrigger(t, f.agentAAuth, tr.ID, http.MethodPatch, triggerhandlers.UpdateTriggerRequest{Description: &desc})
	assert.Equal(t, http.StatusForbidden, updateA.Code, updateA.Body.String())

	deleteA := f.doTrigger(t, f.agentAAuth, tr.ID, http.MethodDelete, nil)
	assert.Equal(t, http.StatusForbidden, deleteA.Code, deleteA.Body.String())

	// Agent A LIST excludes the approver-held row.
	listA := f.doTrigger(t, f.agentAAuth, "", http.MethodGet, nil)
	require.Equal(t, http.StatusOK, listA.Code, listA.Body.String())
	var gotList triggerhandlers.ListTriggersResponse
	require.NoError(t, json.Unmarshal(listA.Body.Bytes(), &gotList))
	for _, item := range gotList.Triggers {
		assert.NotEqual(t, tr.ID, item.ID, "list must not include approver-held target trigger")
	}
}

func TestTriggerTargetRead_ExperimentOffIdenticalToToday(t *testing.T) {
	f := setupTriggersTestFixture(t)
	ep := f.mustCreateEndpoint(t, f.ownerAuth, "exp-off-ep")
	tr := createApproverHeldMessageTrigger(t, f, ep.ID, "exp-off-tr", f.agentA.ID)

	// Explicitly off (the compiled default).
	assert.False(t, f.srv.experimentEnabled(experiments.TriggersTargetAgentRead))

	getA := f.doTrigger(t, f.agentAAuth, tr.ID, http.MethodGet, nil)
	assert.Equal(t, http.StatusForbidden, getA.Code, getA.Body.String())
	assert.Contains(t, getA.Body.String(), "not visible to this agent")

	histA := f.doTrigger(t, f.agentAAuth, tr.ID+"/history", http.MethodGet, nil)
	assert.Equal(t, http.StatusForbidden, histA.Code, histA.Body.String())
	assert.Contains(t, histA.Body.String(), "not visible to this agent")
}

func TestTriggerTargetRead_CrossProjectIdentical404(t *testing.T) {
	f := setupTriggersTestFixture(t)
	setExperimentDefaultForTest(t, f.srv, experiments.TriggersTargetAgentRead, true)

	ctx := context.Background()
	now := time.Now().UTC()
	otherTr := &store.Trigger{
		ID:            tid("other-proj-tr"),
		ProjectID:     f.otherProjID,
		Name:          "other-proj-msg-a",
		SourceKind:    store.TriggerSourceKindWebhook,
		SourceID:      tid("other-ep"),
		MatchTypes:    []string{"deploy.started"},
		ActionType:    store.TriggerActionMessage,
		ActionPayload: `{"agentId":"` + f.agentA.ID + `","message":"cross-project"}`,
		Status:        store.TriggerStatusActive,
		InitiatorAttribution: store.InitiatorAttribution{
			InitiatorPrincipalKind: "user",
			InitiatorPrincipalID:   f.owner.ID,
		},
		CreatedBy: f.owner.ID,
		CreatedAt: now,
		UpdatedAt: now,
	}
	require.NoError(t, f.store.CreateTrigger(ctx, otherTr))

	// Compare cross-project trigger lookup against a nonexistent trigger ID in A's project.
	missingGet := f.doTrigger(t, f.agentAAuth, tid("does-not-exist"), http.MethodGet, nil)
	crossGet := f.doTrigger(t, f.agentAAuth, otherTr.ID, http.MethodGet, nil)
	assert.Equal(t, http.StatusNotFound, missingGet.Code)
	assert.Equal(t, missingGet.Code, crossGet.Code)
	assert.Equal(t, missingGet.Body.String(), crossGet.Body.String())

	missingHist := f.doTrigger(t, f.agentAAuth, tid("does-not-exist")+"/history", http.MethodGet, nil)
	crossHist := f.doTrigger(t, f.agentAAuth, otherTr.ID+"/history", http.MethodGet, nil)
	assert.Equal(t, http.StatusNotFound, missingHist.Code)
	assert.Equal(t, missingHist.Code, crossHist.Code)
	assert.Equal(t, missingHist.Body.String(), crossHist.Body.String())

	// Even if addressed directly under otherProjID at the handler seam,
	// HandleTriggers enforces same-project scope on agent identities and refuses with 403.
	req := authoredRequest(t, f.agentAAuth, http.MethodGet, "/api/v1/projects/"+f.otherProjID+"/triggers/"+otherTr.ID, nil)
	rec := httptest.NewRecorder()
	f.srv.handleTriggers(rec, req, f.otherProjID, otherTr.ID)
	assert.Equal(t, http.StatusForbidden, rec.Code, rec.Body.String())
}

func TestTriggerTargetRead_NonMessageActionsDenied(t *testing.T) {
	f := setupTriggersTestFixture(t)
	setExperimentDefaultForTest(t, f.srv, experiments.TriggersTargetAgentRead, true)

	ctx := context.Background()
	now := time.Now().UTC()

	execTr := &store.Trigger{
		ID:            tid("exec-tr"),
		ProjectID:     f.projectID,
		Name:          "exec-targeting-a",
		SourceKind:    store.TriggerSourceKindWebhook,
		SourceID:      tid("ep-exec"),
		MatchTypes:    []string{"deploy.started"},
		ActionType:    store.TriggerActionExec,
		ActionPayload: `{"agentId":"` + f.agentA.ID + `","command":["echo","hi"]}`,
		Status:        store.TriggerStatusActive,
		InitiatorAttribution: store.InitiatorAttribution{
			InitiatorPrincipalKind: "user",
			InitiatorPrincipalID:   f.owner.ID,
		},
		CreatedBy: f.owner.ID,
		CreatedAt: now,
		UpdatedAt: now,
	}
	require.NoError(t, f.store.CreateTrigger(ctx, execTr))

	dispatchTr := &store.Trigger{
		ID:            tid("dispatch-tr"),
		ProjectID:     f.projectID,
		Name:          "dispatch-naming-a",
		SourceKind:    store.TriggerSourceKindWebhook,
		SourceID:      tid("ep-dispatch"),
		MatchTypes:    []string{"deploy.started"},
		ActionType:    store.TriggerActionDispatchAgent,
		ActionPayload: `{"agentName":"` + f.agentA.Name + `","template":"dev","task":"run"}`,
		Status:        store.TriggerStatusActive,
		InitiatorAttribution: store.InitiatorAttribution{
			InitiatorPrincipalKind: "user",
			InitiatorPrincipalID:   f.owner.ID,
		},
		CreatedBy: f.owner.ID,
		CreatedAt: now,
		UpdatedAt: now,
	}
	require.NoError(t, f.store.CreateTrigger(ctx, dispatchTr))

	for _, tc := range []struct {
		name string
		id   string
	}{
		{"exec", execTr.ID},
		{"dispatch_agent", dispatchTr.ID},
	} {
		t.Run(tc.name, func(t *testing.T) {
			getRec := f.doTrigger(t, f.agentAAuth, tc.id, http.MethodGet, nil)
			assert.Equal(t, http.StatusForbidden, getRec.Code, getRec.Body.String())

			histRec := f.doTrigger(t, f.agentAAuth, tc.id+"/history", http.MethodGet, nil)
			assert.Equal(t, http.StatusForbidden, histRec.Code, histRec.Body.String())
		})
	}
}

func TestTriggerTargetRead_AgentNameDoesNotQualify(t *testing.T) {
	f := setupTriggersTestFixture(t)
	setExperimentDefaultForTest(t, f.srv, experiments.TriggersTargetAgentRead, true)

	ctx := context.Background()
	now := time.Now().UTC()

	// Stored AgentName matches agentA.Name, but stored AgentID is agentB.ID.
	nameMatchDiffID := &store.Trigger{
		ID:            tid("name-diff-id"),
		ProjectID:     f.projectID,
		Name:          "msg-name-a-id-b",
		SourceKind:    store.TriggerSourceKindWebhook,
		SourceID:      tid("ep-name"),
		MatchTypes:    []string{"deploy.started"},
		ActionType:    store.TriggerActionMessage,
		ActionPayload: `{"agentId":"` + f.agentB.ID + `","agentName":"` + f.agentA.Name + `","message":"hi"}`,
		Status:        store.TriggerStatusActive,
		InitiatorAttribution: store.InitiatorAttribution{
			InitiatorPrincipalKind: "user",
			InitiatorPrincipalID:   f.owner.ID,
		},
		CreatedBy: f.owner.ID,
		CreatedAt: now,
		UpdatedAt: now,
	}
	require.NoError(t, f.store.CreateTrigger(ctx, nameMatchDiffID))

	getA := f.doTrigger(t, f.agentAAuth, nameMatchDiffID.ID, http.MethodGet, nil)
	assert.Equal(t, http.StatusForbidden, getA.Code, getA.Body.String())

	histA := f.doTrigger(t, f.agentAAuth, nameMatchDiffID.ID+"/history", http.MethodGet, nil)
	assert.Equal(t, http.StatusForbidden, histA.Code, histA.Body.String())

	// Agent B (the actual stored AgentID) IS admitted.
	getB := f.doTrigger(t, f.agentBAuth, nameMatchDiffID.ID, http.MethodGet, nil)
	assert.Equal(t, http.StatusOK, getB.Code, getB.Body.String())
}

func TestTriggerTargetRead_OtherActionReadEndpointsUnchanged(t *testing.T) {
	f := setupTriggersTestFixture(t)
	setExperimentDefaultForTest(t, f.srv, experiments.TriggersTargetAgentRead, true)

	ep := f.mustCreateEndpoint(t, f.ownerAuth, "other-read-ep")
	tr := createApproverHeldMessageTrigger(t, f, ep.ID, "other-read-tr", f.agentA.ID)

	// Seed a trigger event on the owner's webhook endpoint (for events oracle)
	// and a trigger event on an agent-A-owned webhook endpoint (so render and
	// simulate reach the trigger row gate rather than failing on the event gate).
	ctx := context.Background()
	ownerEv := &store.TriggerEvent{
		ID:         tid("ev-other-read-owner"),
		ProjectID:  f.projectID,
		SourceKind: store.TriggerSourceKindWebhook,
		SourceID:   ep.ID,
		Type:       "deploy.started",
		Subject:    "deploy.started",
		DedupKey:   "dedup-owner-ev",
		Status:     store.TriggerEventStatusPending,
		Payload:    `{"type":"deploy.started"}`,
		ReceivedAt: time.Now().UTC(),
	}
	require.NoError(t, f.store.CreateTriggerEvent(ctx, ownerEv))

	agentEp := f.mustCreateEndpoint(t, f.agentAAuth, "other-read-agent-ep")
	agentEv := &store.TriggerEvent{
		ID:         tid("ev-other-read-agent"),
		ProjectID:  f.projectID,
		SourceKind: store.TriggerSourceKindWebhook,
		SourceID:   agentEp.ID,
		Type:       "deploy.started",
		Subject:    "deploy.started",
		DedupKey:   "dedup-agent-ev",
		Status:     store.TriggerEventStatusPending,
		Payload:    `{"type":"deploy.started"}`,
		ReceivedAt: time.Now().UTC(),
	}
	require.NoError(t, f.store.CreateTriggerEvent(ctx, agentEv))

	// 1. Render endpoint: POST /triggers/{id}/render?eventId={agentEv.ID} => 403.
	renderRec := f.doTrigger(t, f.agentAAuth, tr.ID+"/render?eventId="+agentEv.ID, http.MethodPost, nil)
	assert.Equal(t, http.StatusForbidden, renderRec.Code, renderRec.Body.String())

	// 2. Simulate endpoint (targeted): POST /triggers/simulate with triggerIds => 403.
	f.srv.SetTriggerSimulateRateWindow(-1)
	simTargeted := f.doTrigger(t, f.agentAAuth, "simulate", http.MethodPost, triggerhandlers.SimulateTriggersRequest{
		EventID:    agentEv.ID,
		TriggerIDs: []string{tr.ID},
	})
	assert.Equal(t, http.StatusForbidden, simTargeted.Code, simTargeted.Body.String())

	// 2b. Simulate endpoint (untargeted scan): does not include approver-held trigger.
	simAll := f.doTrigger(t, f.agentAAuth, "simulate", http.MethodPost, triggerhandlers.SimulateTriggersRequest{
		EventID: agentEv.ID,
	})
	require.Equal(t, http.StatusOK, simAll.Code, simAll.Body.String())
	var simResp triggerhandlers.SimulateTriggersResponse
	require.NoError(t, json.Unmarshal(simAll.Body.Bytes(), &simResp))
	for _, c := range simResp.Candidates {
		assert.NotEqual(t, tr.ID, c.Trigger.ID, "simulate scan must not expose approver-held target trigger")
	}

	// 3. Events endpoint: GET /trigger-events/{ownerEv.ID} => denied (not widened by target-agent read).
	evRec := f.doTriggerEvents(t, f.agentAAuth, ownerEv.ID, http.MethodGet, nil)
	assert.NotEqual(t, http.StatusOK, evRec.Code, "events endpoint must not be widened for message-target agent: %s", evRec.Body.String())
}

func TestTriggerTargetRead_HistoryProjectionSnapshot(t *testing.T) {
	f := setupTriggersTestFixture(t)
	setExperimentDefaultForTest(t, f.srv, experiments.TriggersTargetAgentRead, true)

	// 1. Approver-held trigger targeting agent A.
	ownerEp := f.mustCreateEndpoint(t, f.ownerAuth, "snap-owner-ep")
	approverTr := createApproverHeldMessageTrigger(t, f, ownerEp.ID, "snap-approver-tr", f.agentA.ID)

	// 2. Agent-A-held trigger targeting agent A.
	agentEp := f.mustCreateEndpoint(t, f.agentAAuth, "snap-agent-ep")
	heldRec := f.doTrigger(t, f.agentAAuth, "", http.MethodPost, triggerhandlers.CreateTriggerRequest{
		Name: "snap-held-tr",
		Source: triggerhandlers.TriggerSourceSpec{
			Kind: store.TriggerSourceKindWebhook,
			ID:   agentEp.ID,
		},
		Match: &triggerhandlers.TriggerMatchSpec{
			Types: []string{"deploy.started"},
		},
		Action: triggerhandlers.TriggerActionSpec{
			Type:    store.TriggerActionMessage,
			AgentID: f.agentA.ID,
			Message: "deploy fired",
		},
	})
	require.Equal(t, http.StatusCreated, heldRec.Code, heldRec.Body.String())
	var heldTr triggerhandlers.TriggerResponse
	require.NoError(t, json.Unmarshal(heldRec.Body.Bytes(), &heldTr))

	// Seed identical fire records on both triggers.
	evID := tid("ev-snap")
	seedTriggerFireForTargetReadTest(t, f, approverTr.ID, evID, f.agentA.ID)
	seedTriggerFireForTargetReadTest(t, f, heldTr.ID, evID, f.agentA.ID)

	targetHistRec := f.doTrigger(t, f.agentAAuth, approverTr.ID+"/history", http.MethodGet, nil)
	require.Equal(t, http.StatusOK, targetHistRec.Code, targetHistRec.Body.String())
	heldHistRec := f.doTrigger(t, f.agentAAuth, heldTr.ID+"/history", http.MethodGet, nil)
	require.Equal(t, http.StatusOK, heldHistRec.Code, heldHistRec.Body.String())

	var targetHist, heldHist triggerhandlers.ListTriggerFiresResponse
	require.NoError(t, json.Unmarshal(targetHistRec.Body.Bytes(), &targetHist))
	require.NoError(t, json.Unmarshal(heldHistRec.Body.Bytes(), &heldHist))
	require.Len(t, targetHist.Fires, 1)
	require.Len(t, heldHist.Fires, 1)

	// Normalize per-row identifiers and timestamps, then assert exact projection equality.
	norm := func(fr triggerhandlers.TriggerFireResponse) triggerhandlers.TriggerFireResponse {
		fr.ID = ""
		fr.TriggerID = ""
		fr.StartedAt = time.Time{}
		fr.FinishedAt = nil
		return fr
	}
	assert.Equal(t, norm(heldHist.Fires[0]), norm(targetHist.Fires[0]), "history projection for target-agent read must match held-agent read")
}

func TestTriggerTargetRead_SystemOneAuthoringExclusionUntouched(t *testing.T) {
	f := setupTriggersTestFixture(t)
	setExperimentDefaultForTest(t, f.srv, experiments.TriggersTargetAgentRead, true)
	setExperimentDefaultForTest(t, f.srv, experiments.SystemOne, true)
	setExperimentDefaultForTest(t, f.srv, experiments.RuleProposals, false)

	agentEp := f.mustCreateEndpoint(t, f.agentAAuth, "s1-agent-ep")
	rec := f.doTrigger(t, f.agentAAuth, "", http.MethodPost, triggerhandlers.CreateTriggerRequest{
		Name: "agent-s1-attempt",
		Source: triggerhandlers.TriggerSourceSpec{
			Kind: store.TriggerSourceKindWebhook,
			ID:   agentEp.ID,
		},
		Match: &triggerhandlers.TriggerMatchSpec{
			Dialect: "system_one",
			Expr:    "is this a production deploy?",
		},
		Action: triggerhandlers.TriggerActionSpec{
			Type:    store.TriggerActionMessage,
			AgentID: f.agentA.ID,
			Message: "deploy",
		},
	})
	assert.Equal(t, http.StatusBadRequest, rec.Code, "D2 System One authoring exclusion must remain enforced: %s", rec.Body.String())
	errBody := decodeTriggerRuleError(t, rec)
	assert.Equal(t, "invalid_rule", errBody.Code)
	assert.Equal(t, "agent_not_allowed", errBody.Details["reason"])
}

func TestTriggerTargetRead_TOCTOUActionEditedAway(t *testing.T) {
	f := setupTriggersTestFixture(t)
	setExperimentDefaultForTest(t, f.srv, experiments.TriggersTargetAgentRead, true)

	ep := f.mustCreateEndpoint(t, f.ownerAuth, "toctou-ep")
	tr := createApproverHeldMessageTrigger(t, f, ep.ID, "toctou-tr", f.agentA.ID)
	seedTriggerFireForTargetReadTest(t, f, tr.ID, tid("ev-toctou"), f.agentA.ID)

	// Capture standard denial shapes for a same-project non-target agent.
	baselineGet := f.doTrigger(t, f.agentBAuth, tr.ID, http.MethodGet, nil)
	baselineHist := f.doTrigger(t, f.agentBAuth, tr.ID+"/history", http.MethodGet, nil)
	require.Equal(t, http.StatusForbidden, baselineGet.Code, baselineGet.Body.String())
	require.Equal(t, http.StatusForbidden, baselineHist.Code, baselineHist.Body.String())

	// Agent A (current message target) GET and HISTORY => 200.
	getA := f.doTrigger(t, f.agentAAuth, tr.ID, http.MethodGet, nil)
	require.Equal(t, http.StatusOK, getA.Code, getA.Body.String())
	histA := f.doTrigger(t, f.agentAAuth, tr.ID+"/history", http.MethodGet, nil)
	require.Equal(t, http.StatusOK, histA.Code, histA.Body.String())

	// Holder PATCHes the trigger to retarget the message action to agent B.
	patchRec := f.doTrigger(t, f.ownerAuth, tr.ID, http.MethodPatch, triggerhandlers.UpdateTriggerRequest{
		Action: &triggerhandlers.TriggerActionSpec{
			Type:    store.TriggerActionMessage,
			AgentID: f.agentB.ID,
			Message: "retargeted",
		},
	})
	require.Equal(t, http.StatusOK, patchRec.Code, patchRec.Body.String())

	// Former target A must immediately receive the standard denial on GET and HISTORY.
	getAAfter := f.doTrigger(t, f.agentAAuth, tr.ID, http.MethodGet, nil)
	assert.Equal(t, baselineGet.Code, getAAfter.Code)
	assert.Equal(t, baselineGet.Body.String(), getAAfter.Body.String())

	histAAfter := f.doTrigger(t, f.agentAAuth, tr.ID+"/history", http.MethodGet, nil)
	assert.Equal(t, baselineHist.Code, histAAfter.Code)
	assert.Equal(t, baselineHist.Body.String(), histAAfter.Body.String())

	// New target B is now admitted for GET and HISTORY.
	getBAfter := f.doTrigger(t, f.agentBAuth, tr.ID, http.MethodGet, nil)
	assert.Equal(t, http.StatusOK, getBAfter.Code, getBAfter.Body.String())
	histBAfter := f.doTrigger(t, f.agentBAuth, tr.ID+"/history", http.MethodGet, nil)
	assert.Equal(t, http.StatusOK, histBAfter.Code, histBAfter.Body.String())
}

func TestTriggerTargetRead_MultiActionExecArgvRedacted(t *testing.T) {
	f := setupTriggersTestFixture(t)
	setExperimentDefaultForTest(t, f.srv, experiments.TriggersTargetAgentRead, true)
	setExperimentDefaultForTest(t, f.srv, experiments.ExecSchedules, true)

	epRec := f.doWebhookEndpoint(t, f.ownerAuth, "", http.MethodPost, CreateWebhookEndpointRequest{
		Name:          "target-read-multi-exec-ep",
		SignatureMode: store.WebhookSignatureModeScionV1,
	})
	require.Equal(t, http.StatusCreated, epRec.Code, epRec.Body.String())
	var ep triggerhandlers.WebhookEndpointCreatedResponse
	require.NoError(t, json.Unmarshal(epRec.Body.Bytes(), &ep))

	execCmd := []string{"sh", "-c", "echo secret-argv-token"}
	actions := []triggerhandlers.TriggerActionSpec{
		{
			Type:    store.TriggerActionMessage,
			AgentID: f.agentA.ID,
			Message: "deploy fired",
		},
		{
			Type:    store.TriggerActionExec,
			AgentID: f.agentB.ID,
			Command: execCmd,
		},
	}
	createRec := f.doTrigger(t, f.ownerAuth, "", http.MethodPost, triggerhandlers.CreateTriggerRequest{
		Name: "approver-held-msg-and-exec",
		Source: triggerhandlers.TriggerSourceSpec{
			Kind: store.TriggerSourceKindWebhook,
			ID:   ep.ID,
		},
		Match: &triggerhandlers.TriggerMatchSpec{
			Types: []string{"deploy.started"},
		},
		Actions: &actions,
	})
	require.Equal(t, http.StatusCreated, createRec.Code, createRec.Body.String())
	var created triggerhandlers.TriggerResponse
	require.NoError(t, json.Unmarshal(createRec.Body.Bytes(), &created))
	require.Len(t, created.Actions, 2)

	// Agent A (message target) GET => 200, with the exec action's argv redacted.
	getA := f.doTrigger(t, f.agentAAuth, created.ID, http.MethodGet, nil)
	require.Equal(t, http.StatusOK, getA.Code, getA.Body.String())
	assert.NotContains(t, getA.Body.String(), "secret-argv-token")

	var got triggerhandlers.TriggerResponse
	require.NoError(t, json.Unmarshal(getA.Body.Bytes(), &got))
	require.Len(t, got.Actions, 2)
	assert.Equal(t, store.TriggerActionMessage, got.Actions[0].Type)
	assert.Equal(t, f.agentA.ID, got.Actions[0].AgentID)

	assert.Equal(t, store.TriggerActionExec, got.Actions[1].Type)
	assert.Equal(t, f.agentB.ID, got.Actions[1].AgentID)
	assert.True(t, got.Actions[1].CommandRedacted)
	assert.Empty(t, got.Actions[1].Command)
	assert.Equal(t, len(execCmd), got.Actions[1].Argc)
	assert.NotEmpty(t, got.Actions[1].CommandSHA256)
}
