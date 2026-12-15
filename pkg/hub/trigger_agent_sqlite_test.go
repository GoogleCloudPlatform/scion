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

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/GoogleCloudPlatform/scion/pkg/celengine"
	"github.com/GoogleCloudPlatform/scion/pkg/experiments"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/hubfire"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/trigger"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/triggerhandlers"
	"github.com/GoogleCloudPlatform/scion/pkg/ruleengine"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/GoogleCloudPlatform/scion/pkg/triggerrule"
)

// TestTriggerValidateEndpoint_TriggerAgentScope verifies G8 (ptone/scion#11882):
//   - POST /triggers/validate with sourceKind=agent_lifecycle and event.agent.stage -> 200;
//   - same rule with sourceKind=webhook -> 400 with the G4 message;
//   - subject rule authoring with sourceKind=agent_lifecycle -> ok; webhook -> 400 with G4 message.
func TestTriggerValidateEndpoint_TriggerAgentScope(t *testing.T) {
	f := setupTriggersTestFixture(t)
	setTriggerValidateExperiments(t, f.srv, map[string]bool{
		experiments.Triggers:          true,
		experiments.LifecycleTriggers: true,
	})
	f.srv.SetTriggerSimulateRateWindow(-1)
	t.Cleanup(func() { f.srv.SetTriggerSimulateRateWindow(0) })

	matchSpec := &triggerhandlers.TriggerMatchSpec{
		Types: []string{"agent.stopped"},
		Rules: []triggerhandlers.TriggerMatchRuleSpec{
			{Dialect: ruleengine.DialectCEL, Expr: `event.agent.stage == "stopped" && event.cause.depth < 2`},
		},
	}

	// 1. agent_lifecycle validate -> 200 OK.
	okRec := f.doTrigger(t, f.ownerAuth, "validate", http.MethodPost, triggerhandlers.ValidateTriggerMatchRequest{
		SourceKind: store.TriggerSourceKindAgentLifecycle,
		Match:      matchSpec,
	})
	require.Equal(t, http.StatusOK, okRec.Code, "body=%s", okRec.Body.String())

	// 2. webhook validate with same rule -> 400 with G4 wording (never naming trigger_chat).
	badRec := f.doTrigger(t, f.ownerAuth, "validate", http.MethodPost, triggerhandlers.ValidateTriggerMatchRequest{
		SourceKind: store.TriggerSourceKindWebhook,
		Match:      matchSpec,
	})
	require.Equal(t, http.StatusBadRequest, badRec.Code, "body=%s", badRec.Body.String())
	assert.Contains(t, badRec.Body.String(), "event.agent is only available on agent_lifecycle triggers (trigger_agent)")
	assert.NotContains(t, badRec.Body.String(), "trigger_chat")

	// 3. Subject compile helper: agent_lifecycle succeeds, webhook fails with G4 wording.
	ctx := context.Background()
	subjSpec := &triggerhandlers.TriggerSubjectSpec{
		Dialect: ruleengine.DialectCEL,
		Expr:    `"agent:" + event.agent.slug`,
		Mode:    store.TriggerSubjectModeReuse,
	}
	wOK := httptest.NewRecorder()
	_, _, _, _, ok := f.srv.triggerSvc().WriteAndValidateTriggerSubject(wOK, ctx, store.TriggerSourceKindAgentLifecycle, subjSpec, true)
	require.True(t, ok, "subject validate failed for agent_lifecycle: %s", wOK.Body.String())

	wBad := httptest.NewRecorder()
	_, _, _, _, ok = f.srv.triggerSvc().WriteAndValidateTriggerSubject(wBad, ctx, store.TriggerSourceKindWebhook, subjSpec, true)
	require.False(t, ok)
	assert.Equal(t, http.StatusBadRequest, wBad.Code)
	assert.Contains(t, wBad.Body.String(), "event.agent is only available on agent_lifecycle triggers (trigger_agent)")
	assert.NotContains(t, wBad.Body.String(), "trigger_chat")
}

// TestTriggerSubjectAuthoring_TriggerAgentHTTP verifies G8 (ptone/scion#11882)
// through the HTTP trigger endpoints: create, PATCH (post-merge source kind),
// source-change (new source kind), and resume (stored source kind).
func TestTriggerSubjectAuthoring_TriggerAgentHTTP(t *testing.T) {
	f := setupTriggersTestFixture(t)
	setTriggerValidateExperiments(t, f.srv, map[string]bool{
		experiments.Triggers:          true,
		experiments.LifecycleTriggers: true,
	})
	ep := f.mustCreateEndpoint(t, f.ownerAuth, "ep-agent-subj")
	const wantG4 = "event.agent is only available on agent_lifecycle triggers (trigger_agent)"

	// 1. Create agent_lifecycle trigger with subject using event.agent.slug -> 201 Created.
	createRec := f.doTrigger(t, f.ownerAuth, "", http.MethodPost, map[string]any{
		"name": "lifecycle-with-agent-subject",
		"source": map[string]any{
			"kind": store.TriggerSourceKindAgentLifecycle,
		},
		"match": map[string]any{
			"types": []string{"agent.stopped"},
			"rules": []map[string]any{
				{"dialect": ruleengine.DialectCEL, "expr": `event.agent.stage == "stopped"`},
			},
		},
		"subject": map[string]any{
			"dialect": ruleengine.DialectCEL,
			"expr":    `event.agent.slug`,
			"mode":    store.TriggerSubjectModeSkip,
		},
		"action": map[string]any{
			"type":    store.TriggerActionMessage,
			"agentId": f.targetAgent.ID,
			"message": "Agent stopped",
		},
	})
	require.Equal(t, http.StatusCreated, createRec.Code, "create lifecycle subject body=%s", createRec.Body.String())
	var created struct {
		ID string `json:"id"`
	}
	require.NoError(t, json.Unmarshal(createRec.Body.Bytes(), &created))
	require.NotEmpty(t, created.ID)

	// 2. PATCH agent_lifecycle trigger updating subject -> 200 OK.
	patchRec := f.doTrigger(t, f.ownerAuth, created.ID, http.MethodPatch, map[string]any{
		"subject": map[string]any{
			"dialect": ruleengine.DialectCEL,
			"expr":    `"agent:" + event.agent.slug`,
		},
	})
	require.Equal(t, http.StatusOK, patchRec.Code, "patch lifecycle subject body=%s", patchRec.Body.String())

	// 3. Pause then resume agent_lifecycle trigger (stored kind) -> 200 OK.
	pauseRec := f.doTrigger(t, f.ownerAuth, created.ID+"/pause", http.MethodPost, nil)
	require.Equal(t, http.StatusOK, pauseRec.Code, "pause body=%s", pauseRec.Body.String())
	resumeRec := f.doTrigger(t, f.ownerAuth, created.ID+"/resume", http.MethodPost, nil)
	require.Equal(t, http.StatusOK, resumeRec.Code, "resume body=%s", resumeRec.Body.String())

	// 4. PATCH changing source from agent_lifecycle -> webhook without updating subject
	// re-validates the stored subject against the NEW source kind -> 400 with G4 message.
	sourceChangeRec := f.doTrigger(t, f.ownerAuth, created.ID, http.MethodPatch, map[string]any{
		"source": map[string]any{
			"kind": store.TriggerSourceKindWebhook,
			"id":   ep.ID,
		},
		"match": map[string]any{
			"types": []string{"webhook.event"},
			"rules": []map[string]any{
				{"dialect": ruleengine.DialectCEL, "expr": `true`},
			},
		},
	})
	require.Equal(t, http.StatusBadRequest, sourceChangeRec.Code, "source-change body=%s", sourceChangeRec.Body.String())
	assert.Contains(t, sourceChangeRec.Body.String(), wantG4)
	assert.NotContains(t, sourceChangeRec.Body.String(), "trigger_chat")

	// 5. Create webhook trigger with subject event.agent.slug -> 400 with G4 message.
	webhookBadCreate := f.doTrigger(t, f.ownerAuth, "", http.MethodPost, map[string]any{
		"name": "webhook-with-agent-subject",
		"source": map[string]any{
			"kind": store.TriggerSourceKindWebhook,
			"id":   ep.ID,
		},
		"match": map[string]any{
			"types": []string{"webhook.event"},
		},
		"subject": map[string]any{
			"dialect": ruleengine.DialectCEL,
			"expr":    `event.agent.slug`,
			"mode":    store.TriggerSubjectModeSkip,
		},
		"action": map[string]any{
			"type":    store.TriggerActionMessage,
			"agentId": f.targetAgent.ID,
			"message": "Webhook fired",
		},
	})
	require.Equal(t, http.StatusBadRequest, webhookBadCreate.Code, "webhook create body=%s", webhookBadCreate.Body.String())
	assert.Contains(t, webhookBadCreate.Body.String(), wantG4)
	assert.NotContains(t, webhookBadCreate.Body.String(), "trigger_chat")

	// 6. Create valid webhook trigger, then PATCH subject to event.agent.slug -> 400 with G4 message;
	// PATCH source to agent_lifecycle AND subject to event.agent.slug together -> 200 OK (post-merge source kind).
	webhookOK := f.doTrigger(t, f.ownerAuth, "", http.MethodPost, map[string]any{
		"name": "webhook-valid",
		"source": map[string]any{
			"kind": store.TriggerSourceKindWebhook,
			"id":   ep.ID,
		},
		"match": map[string]any{
			"types": []string{"webhook.event"},
		},
		"action": map[string]any{
			"type":    store.TriggerActionMessage,
			"agentId": f.targetAgent.ID,
			"message": "Webhook fired",
		},
	})
	require.Equal(t, http.StatusCreated, webhookOK.Code, "webhook valid create body=%s", webhookOK.Body.String())
	var whCreated struct {
		ID string `json:"id"`
	}
	require.NoError(t, json.Unmarshal(webhookOK.Body.Bytes(), &whCreated))

	whPatchBad := f.doTrigger(t, f.ownerAuth, whCreated.ID, http.MethodPatch, map[string]any{
		"subject": map[string]any{
			"dialect": ruleengine.DialectCEL,
			"expr":    `event.agent.slug`,
			"mode":    store.TriggerSubjectModeSkip,
		},
	})
	require.Equal(t, http.StatusBadRequest, whPatchBad.Code, "webhook patch bad body=%s", whPatchBad.Body.String())
	assert.Contains(t, whPatchBad.Body.String(), wantG4)
	assert.NotContains(t, whPatchBad.Body.String(), "trigger_chat")

	whPatchPostMergeOK := f.doTrigger(t, f.ownerAuth, whCreated.ID, http.MethodPatch, map[string]any{
		"source": map[string]any{
			"kind": store.TriggerSourceKindAgentLifecycle,
		},
		"match": map[string]any{
			"types": []string{"agent.stopped"},
		},
		"subject": map[string]any{
			"dialect": ruleengine.DialectCEL,
			"expr":    `event.agent.slug`,
			"mode":    store.TriggerSubjectModeSkip,
		},
	})
	require.Equal(t, http.StatusOK, whPatchPostMergeOK.Code, "webhook->lifecycle post-merge patch body=%s", whPatchPostMergeOK.Body.String())
}

// TestTriggerAgent_EquivalenceLiveSimulateAndSynthetic verifies G11 (ptone/scion#11882):
// `event.agent.stage == "stopped" && event.cause.depth < 2` produces identical
// match outcomes across:
//   - live trigger evaluation (trigger.EvaluateEvent on stored event row),
//   - HTTP `POST /triggers/simulate` with stored `event_id` (`trigger simulate --event`),
//   - synthetic in-memory input (triggerrule.NewEventActivation + MatchAllWithTrace),
//
// including cause_depth == "1" (matched), absent cause_depth (0 -> matched),
// and cause_depth == "2" (false).
func TestTriggerAgent_EquivalenceLiveSimulateAndSynthetic(t *testing.T) {
	f := setupTriggersTestFixture(t)
	setTriggerValidateExperiments(t, f.srv, map[string]bool{
		experiments.Triggers:          true,
		experiments.LifecycleTriggers: true,
	})
	f.srv.SetTriggerSimulateRateWindow(-1)
	t.Cleanup(func() { f.srv.SetTriggerSimulateRateWindow(0) })

	ctx := context.Background()
	now := time.Now().UTC().Truncate(time.Second)

	// Author an active agent_lifecycle trigger using typed event.agent.stage and event.cause.depth.
	tr := &store.Trigger{
		ID:          uuid.NewString(),
		ProjectID:   f.projectID,
		Name:        "stopped-low-depth",
		Status:      store.TriggerStatusActive,
		SourceKind:  store.TriggerSourceKindAgentLifecycle,
		SourceID:    f.projectID,
		MatchTypes:  []string{"agent.stopped"},
		MatchRules:  []store.TriggerMatchRule{{Dialect: ruleengine.DialectCEL, Expr: `event.agent.stage == "stopped" && event.cause.depth < 2`}},
		SubjectMode: store.TriggerSubjectModeReuse,
		Actions: []store.TriggerAction{
			{
				Type:    store.TriggerActionMessage,
				Payload: `{"target":"` + f.agentA.ID + `","body":"Agent stopped"}`,
			},
		},
		Revision:  1,
		CreatedBy: f.owner.ID,
		CreatedAt: now,
		UpdatedAt: now,
	}
	require.NoError(t, f.store.CreateTrigger(ctx, tr))

	cases := []struct {
		name      string
		attrs     map[string]string
		wantMatch bool
	}{
		{
			name: "depth_1_matches",
			attrs: map[string]string{
				"agent_id":    f.agentA.ID,
				"agent_slug":  f.agentA.Slug,
				"stage":       "stopped",
				"cause_depth": "1",
			},
			wantMatch: true,
		},
		{
			name: "depth_absent_defaults_zero_and_matches",
			attrs: map[string]string{
				"agent_id":   f.agentA.ID,
				"agent_slug": f.agentA.Slug,
				"stage":      "stopped",
			},
			wantMatch: true,
		},
		{
			name: "depth_2_does_not_match",
			attrs: map[string]string{
				"agent_id":    f.agentA.ID,
				"agent_slug":  f.agentA.Slug,
				"stage":       "stopped",
				"cause_depth": "2",
			},
			wantMatch: false,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			evID := uuid.NewString()
			storedEv := &store.TriggerEvent{
				ID:         evID,
				ProjectID:  f.projectID,
				SourceKind: store.TriggerSourceKindAgentLifecycle,
				SourceID:   f.projectID,
				Type:       "agent.stopped",
				Subject:    "agent:" + f.agentA.ID,
				DedupKey:   "dedup-" + evID,
				OccurredAt: now,
				ReceivedAt: now,
				Attributes: tc.attrs,
				Facts:      "", // pre-Q2-A and Q2-A rows keep Facts empty
				Status:     store.TriggerEventStatusPending,
			}
			require.NoError(t, f.store.CreateTriggerEvent(ctx, storedEv))

			// Path 1: Live evaluation engine (same trigger.Evaluate used by Dispatcher).
			liveRes, err := trigger.Evaluate(ctx, trigger.EvalInput{
				Event:       trigger.FireEventFromStored(storedEv, nil),
				StoredEvent: storedEv,
				Triggers:    []*store.Trigger{tr},
				Mode:        trigger.EvalLive,
			}, trigger.EvalDeps{
				Rules:            f.srv.TriggerRules(),
				Store:            f.store,
				Now:              func() time.Time { return now },
				SourceAuthorizer: serverTriggerCore{srv: f.srv},
			})
			require.NoError(t, err)
			require.Len(t, liveRes.Candidates, 1)
			liveMatched := liveRes.Candidates[0].Outcome == trigger.CandidateOutcomeMatched
			assert.Equal(t, tc.wantMatch, liveMatched, "live dispatch mismatch (outcome=%s)", liveRes.Candidates[0].Outcome)

			// Path 2: HTTP `trigger simulate --event <id>` (POST /triggers/simulate).
			simRec := f.doTrigger(t, f.ownerAuth, "simulate", http.MethodPost, triggerhandlers.SimulateTriggersRequest{
				EventID:    evID,
				TriggerIDs: []string{tr.ID},
			})
			require.Equal(t, http.StatusOK, simRec.Code, "simulate body=%s", simRec.Body.String())
			var simResp struct {
				Candidates []struct {
					Outcome string `json:"outcome"`
				} `json:"candidates"`
			}
			require.NoError(t, json.Unmarshal(simRec.Body.Bytes(), &simResp))
			require.Len(t, simResp.Candidates, 1)
			simMatched := simResp.Candidates[0].Outcome == trigger.CandidateOutcomeMatched
			assert.Equal(t, tc.wantMatch, simMatched, "simulate --event mismatch (outcome=%s)", simResp.Candidates[0].Outcome)

			// Path 3: Synthetic in-memory input (no DB row).
			synthEv := hubfire.FireEvent{
				ID:         "synth-" + evID,
				ProjectID:  f.projectID,
				SourceKind: store.TriggerSourceKindAgentLifecycle,
				SourceID:   f.projectID,
				Type:       "agent.stopped",
				Subject:    "agent:" + f.agentA.ID,
				OccurredAt: now,
				ReceivedAt: now,
				Attributes: tc.attrs,
			}
			act, err := triggerrule.NewEventActivation(synthEv)
			require.NoError(t, err)
			synthRes, _, err := f.srv.TriggerRules().MatchAllWithTrace(ctx, celengine.CacheScope{
				ProjectID: f.projectID,
				ID:        tr.ID,
				Revision:  int64(tr.Revision),
			}, []triggerrule.Rule{
				{Dialect: ruleengine.DialectCEL, Expr: tr.MatchRules[0].Expr},
			}, act)
			require.NoError(t, err)
			assert.Equal(t, tc.wantMatch, synthRes.Matched, "synthetic input mismatch")

			// All three paths agree.
			assert.Equal(t, liveMatched, simMatched)
			assert.Equal(t, liveMatched, synthRes.Matched)
		})
	}
}
