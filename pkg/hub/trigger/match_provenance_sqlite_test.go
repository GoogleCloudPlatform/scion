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

package trigger_test

import (
	"context"
	"encoding/json"
	"strconv"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/GoogleCloudPlatform/scion/pkg/durablequeue"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/hubfire"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/trigger"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/GoogleCloudPlatform/scion/pkg/store/entadapter"
	"github.com/GoogleCloudPlatform/scion/pkg/store/enttest"
	"github.com/GoogleCloudPlatform/scion/pkg/systemone/provider"
	"github.com/GoogleCloudPlatform/scion/pkg/systemone/spec"
	"github.com/GoogleCloudPlatform/scion/pkg/triggerrule"
)

func makeChoiceSystemOneRule(instance, qID, inputs string, optionsJSON, matchJSON string) string {
	return `{"inputs":` + inputs + `,"spec":{"version":1,"binding":{"instance":"` + instance + `"},"questions":[{"id":"` + qID + `","type":"choice","instructions":"Classify input.","options":` + optionsJSON + `}],"output":{"question":"` + qID + `","match":` + matchJSON + `}}}`
}

// TestDispatcher_MatchProvenanceParityWithPersistedRuleTrace verifies that for
// a fired candidate, FireRequest.Match.Answer, Match.PTop, and Match.Class
// match the values decoded from the persisted trigger_fires.rule_trace row in
// SQLite for the deciding element index, and that CEL-only rules yield nil.
func TestDispatcher_MatchProvenanceParityWithPersistedRuleTrace(t *testing.T) {
	ctx := context.Background()
	cs := entadapter.NewCompositeStore(enttest.NewClient(t))
	projID := seedProjectForDispatch(t, cs)
	epID := uuid.NewString()

	var (
		mu       sync.Mutex
		captured = make(map[string]*hubfire.MatchProvenance)
	)
	core := &fakeCore{}
	core.enabled.Store(true)
	core.fireFn = func(_ context.Context, req hubfire.FireRequest) hubfire.FireOutcome {
		mu.Lock()
		captured[req.Authority.DefinitionID] = req.Match
		mu.Unlock()
		return hubfire.FireOutcome{
			Status:    hubfire.FireStatusFired,
			ResultRef: "msg-" + req.Authority.DefinitionID,
		}
	}

	h := newSystemOneTestHarness(t, func(cfg *trigger.DispatcherConfig) {
		cfg.Store = cs
		cfg.Core = core
	})
	h.setAllowed(projID, "primary")

	// Configure adapter to return distinct answers and p_top values per question
	// so multi-element System One chains prove the LAST deciding element wins.
	h.adapter.invokeFn = func(_ context.Context, _ provider.Transport, inst provider.InstanceView, req provider.ModelRequest) (provider.ModelResult, error) {
		q := req.Rule.Questions[0]
		switch q.ID {
		case "q_gate_bin":
			bTrue := true
			return provider.ModelResult{
				ResolvedModel: inst.Model,
				Answers: map[string]provider.Answer{
					q.ID: {
						QuestionID:   q.ID,
						Primitive:    spec.PrimitiveBinary,
						Status:       provider.AnswerStatusAnswered,
						Bool:         &bTrue,
						Distribution: map[string]float64{"true": 0.81, "false": 0.19},
					},
				},
			}, nil
		case "q_route_choice":
			choice := "bug"
			return provider.ModelResult{
				ResolvedModel: inst.Model,
				Answers: map[string]provider.Answer{
					q.ID: {
						QuestionID:   q.ID,
						Primitive:    spec.PrimitiveChoice,
						Status:       provider.AnswerStatusAnswered,
						Choice:       &choice,
						Distribution: map[string]float64{"bug": 0.94, "feature": 0.04, "other": 0.02},
					},
				},
			}, nil
		case "q_only_bin":
			bTrue := true
			return provider.ModelResult{
				ResolvedModel: inst.Model,
				Answers: map[string]provider.Answer{
					q.ID: {
						QuestionID:   q.ID,
						Primitive:    spec.PrimitiveBinary,
						Status:       provider.AnswerStatusAnswered,
						Bool:         &bTrue,
						Distribution: map[string]float64{"true": 0.87, "false": 0.13},
					},
				},
			}, nil
		default:
			t.Fatalf("unexpected question id: %s", q.ID)
			return provider.ModelResult{}, nil
		}
	}

	optsJSON := `[{"id":"bug","description":"Bug report"},{"id":"feature","description":"Feature request"},{"id":"other","description":"Other"}]`

	trMultiChoice := makeUserTrigger(projID, epID, []store.TriggerMatchRule{
		{Dialect: "cel", Expr: `event.type == "webhook.received"`},
		{Dialect: "system_one", Expr: makeBinarySystemOneRule("primary", "q_gate_bin", `["event.subject"]`, "")},
		{Dialect: "system_one", Expr: makeChoiceSystemOneRule("primary", "q_route_choice", `["event.subject"]`, optsJSON, `["bug","feature"]`)},
	})
	trMultiChoice.Name = "tr-multi-choice"

	trBinary := makeUserTrigger(projID, epID, []store.TriggerMatchRule{
		{Dialect: "system_one", Expr: makeBinarySystemOneRule("primary", "q_only_bin", `["event.subject"]`, "")},
	})
	trBinary.Name = "tr-binary"

	trCELOnly := makeUserTrigger(projID, epID, []store.TriggerMatchRule{
		{Dialect: "cel", Expr: `event.type == "webhook.received"`},
	})
	trCELOnly.Name = "tr-cel-only"

	for _, tr := range []*store.Trigger{trMultiChoice, trBinary, trCELOnly} {
		require.NoError(t, cs.CreateTrigger(ctx, tr))
	}

	now := time.Date(2026, 12, 19, 6, 40, 0, 0, time.UTC)
	ev := &store.TriggerEvent{
		ID:         uuid.NewString(),
		ProjectID:  projID,
		SourceKind: store.TriggerSourceKindWebhook,
		SourceID:   epID,
		Type:       "webhook.received",
		Subject:    "crash on startup",
		DedupKey:   "match-prov-parity-1",
		Payload:    `{}`,
		OccurredAt: now,
		ReceivedAt: now,
		Status:     store.TriggerEventStatusPending,
	}
	require.NoError(t, cs.CreateTriggerEvent(ctx, ev))

	payload, err := json.Marshal(trigger.EventQueuePayload{
		Version: trigger.EventQueuePayloadVersion,
		EventID: ev.ID,
	})
	require.NoError(t, err)
	res := h.disp.HandleItem(ctx, durablequeue.Item{
		Kind:     trigger.EventQueueKind,
		DedupKey: ev.ID,
		Payload:  payload,
		Attempts: 1,
	}, nopLease{})
	require.True(t, res.Done, "dispatch result: %+v", res)

	assertPersistedParity := func(t *testing.T, trID string, wantElemIdx int, wantClass, wantAnswer string, wantPTop float64) {
		t.Helper()
		mu.Lock()
		gotMatch := captured[trID]
		mu.Unlock()
		require.NotNil(t, gotMatch, "FireRequest.Match must be populated for trigger %s", trID)

		fires, err := cs.ListTriggerFires(ctx, store.TriggerFireFilter{
			ProjectID: projID,
			TriggerID: trID,
			EventID:   ev.ID,
		}, store.ListOptions{Limit: 10})
		require.NoError(t, err)
		require.Len(t, fires.Items, 1)
		fire := fires.Items[0]
		require.Equal(t, store.TriggerFireStatusFired, fire.Status)
		require.Equal(t, fire.DecidedDialect, gotMatch.Dialect)

		var persistedTrace triggerrule.RuleTrace
		require.NoError(t, json.Unmarshal([]byte(fire.RuleTrace), &persistedTrace))

		var persistedElem *triggerrule.RuleTraceElement
		for i := range persistedTrace.Elements {
			if persistedTrace.Elements[i].Index == gotMatch.ElementIndex {
				persistedElem = &persistedTrace.Elements[i]
				break
			}
		}
		require.NotNil(t, persistedElem, "persisted rule_trace must contain element index %d", gotMatch.ElementIndex)
		require.NotEmpty(t, persistedElem.ProvenanceData)

		// Verify exact expected deciding element (catches first-vs-last bugs).
		assert.Equal(t, wantElemIdx, gotMatch.ElementIndex)
		assert.Equal(t, "system_one", gotMatch.Dialect)
		assert.Equal(t, wantClass, gotMatch.Class)
		assert.Equal(t, wantAnswer, gotMatch.Answer)
		require.NotNil(t, gotMatch.PTop)
		assert.InDelta(t, wantPTop, *gotMatch.PTop, 1e-9)

		// Verify exact parity with the persisted trigger_fires.rule_trace JSON.
		assert.Equal(t, persistedElem.ProvenanceData["class"], gotMatch.Class)
		switch rawAns := persistedElem.ProvenanceData["answer"].(type) {
		case string:
			assert.Equal(t, rawAns, gotMatch.Answer)
		case bool:
			assert.Equal(t, strconv.FormatBool(rawAns), gotMatch.Answer)
		default:
			t.Fatalf("unexpected persisted answer type %T", rawAns)
		}
		persistedPTop, ok := persistedElem.ProvenanceData["p_top"].(float64)
		require.True(t, ok, "persisted provenance p_top must decode as float64")
		assert.InDelta(t, persistedPTop, *gotMatch.PTop, 1e-9)

		// Verify retry/redrive reconstruction from the persisted row matches
		// the live FireRequest.Match exactly.
		fromStored := trigger.MatchProvenanceFromStoredTrace(fire.RuleTrace, fire.DecidedDialect)
		require.NotNil(t, fromStored)
		assert.Equal(t, gotMatch.Dialect, fromStored.Dialect)
		assert.Equal(t, gotMatch.ElementIndex, fromStored.ElementIndex)
		assert.Equal(t, gotMatch.Class, fromStored.Class)
		assert.Equal(t, gotMatch.Answer, fromStored.Answer)
		require.NotNil(t, fromStored.PTop)
		assert.InDelta(t, *gotMatch.PTop, *fromStored.PTop, 1e-9)
	}

	t.Run("choice_multi_element_picks_last_and_matches_persisted_trace", func(t *testing.T) {
		assertPersistedParity(t, trMultiChoice.ID, 3, "success", "bug", 0.94)
	})

	t.Run("binary_matches_persisted_trace", func(t *testing.T) {
		assertPersistedParity(t, trBinary.ID, 1, "success", "true", 0.87)
	})

	t.Run("cel_only_yields_nil_match", func(t *testing.T) {
		mu.Lock()
		gotMatch, seen := captured[trCELOnly.ID]
		mu.Unlock()
		require.True(t, seen, "CEL-only trigger must have fired")
		assert.Nil(t, gotMatch)

		fires, err := cs.ListTriggerFires(ctx, store.TriggerFireFilter{
			ProjectID: projID,
			TriggerID: trCELOnly.ID,
			EventID:   ev.ID,
		}, store.ListOptions{Limit: 10})
		require.NoError(t, err)
		require.Len(t, fires.Items, 1)
		assert.Equal(t, "cel", fires.Items[0].DecidedDialect)
		assert.Nil(t, trigger.MatchProvenanceFromStoredTrace(fires.Items[0].RuleTrace, fires.Items[0].DecidedDialect))
	})
}

// TestHandleFireRetryItem_PopulatesMatchFromStoredTrace verifies that the
// retry drainer populates FireRequest.Match from the persisted trigger_fires
// row's RuleTrace and DecidedDialect, and honours DecidedDialect when it does
// not match any element in the stored trace.
func TestHandleFireRetryItem_PopulatesMatchFromStoredTrace(t *testing.T) {
	ctx := context.Background()
	cs, projID, epID := setupRealFireRetryStore(t)
	t0 := time.Date(2026, 12, 19, 9, 45, 0, 0, time.UTC)
	clock := func() time.Time { return t0 }

	storedTrace := triggerrule.EncodeRuleTrace(triggerrule.RuleTrace{
		Elements: []triggerrule.RuleTraceElement{
			{
				Index:   1,
				Dialect: "cel",
				Class:   triggerrule.MatchClassMatched,
			},
			{
				Index:          2,
				Dialect:        "system_one",
				Class:          triggerrule.MatchClassMatched,
				ProvenanceData: map[string]any{"class": "success", "answer": true, "p_top": 0.81},
			},
			{
				Index:          3,
				Dialect:        "system_one",
				Class:          triggerrule.MatchClassMatched,
				ProvenanceData: map[string]any{"class": "success", "answer": "bug", "p_top": 0.94},
			},
		},
	})

	runRetryWithRow := func(t *testing.T, name, decidedDialect string) (*store.TriggerFire, hubfire.FireRequest) {
		t.Helper()
		targetID := uuid.NewString()
		tr := &store.Trigger{
			ID:             uuid.NewString(),
			ProjectID:      projID,
			Name:           "retry-match-" + name,
			SourceKind:     store.TriggerSourceKindWebhook,
			SourceID:       epID,
			MatchTypes:     []string{"webhook.received"},
			ActionType:     store.TriggerActionMessage,
			ActionPayload:  `{"agentId":"` + targetID + `","message":"hello","offline":"queue"}`,
			SubjectDialect: store.TriggerDialectCEL,
			SubjectMode:    store.TriggerSubjectModeNew,
			Status:         store.TriggerStatusActive,
			CreatedAt:      t0,
			UpdatedAt:      t0,
		}
		require.NoError(t, cs.CreateTrigger(ctx, tr))

		ev := &store.TriggerEvent{
			ID:         uuid.NewString(),
			ProjectID:  projID,
			SourceKind: store.TriggerSourceKindWebhook,
			SourceID:   epID,
			Type:       "webhook.received",
			Subject:    "crash on startup",
			DedupKey:   "retry-match-" + name + "-" + uuid.NewString(),
			Payload:    `{}`,
			Status:     store.TriggerEventStatusPending,
			OccurredAt: t0,
			ReceivedAt: t0,
			CreatedAt:  t0,
		}
		require.NoError(t, cs.CreateTriggerEvent(ctx, ev))

		fire := &store.TriggerFire{
			ID:             uuid.NewString(),
			ProjectID:      projID,
			TriggerID:      tr.ID,
			EventID:        ev.ID,
			Subject:        "crash on startup",
			ActionType:     store.TriggerActionMessage,
			DecidedDialect: decidedDialect,
			RuleTrace:      storedTrace,
			LeaseUntil:     t0.Add(10 * time.Minute),
			StartedAt:      t0,
			CreatedAt:      t0,
		}
		claimed, _, err := cs.ClaimTriggerFire(ctx, fire)
		require.NoError(t, err)
		require.True(t, claimed)

		parked, capHit, err := cs.ParkTriggerFireWaiting(ctx, fire.ID, projID, targetID, "target not running", t0.Add(time.Hour), 100, 1000)
		require.NoError(t, err)
		require.True(t, parked)
		require.False(t, capHit)

		row, err := cs.GetTriggerFire(ctx, fire.ID)
		require.NoError(t, err)
		require.Equal(t, storedTrace, row.RuleTrace)
		require.Equal(t, decidedDialect, row.DecidedDialect)

		var (
			mu          sync.Mutex
			capturedReq hubfire.FireRequest
			seen        bool
		)
		core := &fakeRetryCore{
			fireFn: func(_ context.Context, req hubfire.FireRequest) hubfire.FireOutcome {
				mu.Lock()
				capturedReq = req
				seen = true
				mu.Unlock()
				return hubfire.FireOutcome{
					Status:        hubfire.FireStatusFired,
					ResultRef:     "msg-" + fire.ID,
					TargetAgentID: targetID,
				}
			},
		}
		disp, err := trigger.NewDispatcher(trigger.DispatcherConfig{
			Core:  core,
			Store: cs,
			Now:   clock,
		})
		require.NoError(t, err)

		payloadBytes, err := json.Marshal(trigger.FireRetryQueuePayload{
			Version: trigger.FireRetryQueuePayloadVersion,
			FireID:  fire.ID,
		})
		require.NoError(t, err)

		res := disp.HandleFireRetryItem(ctx, durablequeue.Item{
			Seq:      1,
			Kind:     trigger.FireRetryQueueKind,
			DedupKey: trigger.FireRetryDedupPrefix + fire.ID,
			Payload:  payloadBytes,
			Attempts: 1,
		}, nil)
		require.True(t, res.Done, "retry dispatch result: %+v", res)
		require.Equal(t, int32(1), core.fireCalls.Load())

		mu.Lock()
		defer mu.Unlock()
		require.True(t, seen, "recording core must receive FireRequest")
		return row, capturedReq
	}

	t.Run("deciding_system_one_element_populates_match", func(t *testing.T) {
		row, req := runRetryWithRow(t, "deciding", "system_one")

		want := trigger.MatchProvenanceFromStoredTrace(row.RuleTrace, row.DecidedDialect)
		require.NotNil(t, want)
		require.NotNil(t, req.Match)
		assert.Equal(t, want, req.Match)
		assert.Equal(t, "system_one", req.Match.Dialect)
		assert.Equal(t, 3, req.Match.ElementIndex)
		assert.Equal(t, "success", req.Match.Class)
		assert.Equal(t, "bug", req.Match.Answer)
		require.NotNil(t, req.Match.PTop)
		assert.InDelta(t, 0.94, *req.Match.PTop, 1e-9)
	})

	t.Run("mismatched_decided_dialect_yields_nil_match", func(t *testing.T) {
		row, req := runRetryWithRow(t, "mismatched-dialect", "unmatched_dialect")

		assert.Nil(t, trigger.MatchProvenanceFromStoredTrace(row.RuleTrace, row.DecidedDialect))
		assert.Nil(t, req.Match)
	})
}
