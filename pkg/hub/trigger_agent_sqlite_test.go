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
	_, _, _, _, ok := f.srv.triggerSvc().WriteAndValidateTriggerSubjectForSource(wOK, ctx, store.TriggerSourceKindAgentLifecycle, subjSpec, true)
	require.True(t, ok, "subject validate failed for agent_lifecycle: %s", wOK.Body.String())

	wBad := httptest.NewRecorder()
	_, _, _, _, ok = f.srv.triggerSvc().WriteAndValidateTriggerSubjectForSource(wBad, ctx, store.TriggerSourceKindWebhook, subjSpec, true)
	require.False(t, ok)
	assert.Equal(t, http.StatusBadRequest, wBad.Code)
	assert.Contains(t, wBad.Body.String(), "event.agent is only available on agent_lifecycle triggers (trigger_agent)")
	assert.NotContains(t, wBad.Body.String(), "trigger_chat")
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
				Rules: f.srv.TriggerRules(),
				Store: f.store,
				Now:   func() time.Time { return now },
			})
			require.NoError(t, err)
			require.Len(t, liveRes.Candidates, 1)
			liveMatched := liveRes.Candidates[0].Outcome == trigger.CandidateOutcomeMatched
			assert.Equal(t, tc.wantMatch, liveMatched, "live dispatch mismatch (outcome=%s)", liveRes.Candidates[0].Outcome)

			// Path 2: HTTP `trigger simulate --event <id>` (POST /triggers/simulate).
			simRec := f.doTrigger(t, f.ownerAuth, "simulate", http.MethodPost, map[string]any{
				"event_id":    evID,
				"trigger_ids": []string{tr.ID},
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
