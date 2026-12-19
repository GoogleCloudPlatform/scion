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

package trigger_test

import (
	"context"
	"encoding/json"
	"math"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/GoogleCloudPlatform/scion/pkg/hub/hubfire"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/trigger"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/GoogleCloudPlatform/scion/pkg/triggerrule"
)

func TestMatchProvenanceFromTrace(t *testing.T) {
	t.Run("empty_decided_dialect_returns_nil", func(t *testing.T) {
		elems := []triggerrule.RuleTraceElement{{
			Index:          1,
			Dialect:        "system_one",
			ProvenanceData: map[string]any{"class": "success", "answer": "bug", "p_top": 0.91},
		}}
		assert.Nil(t, trigger.MatchProvenanceFromTrace(elems, ""))
	})

	t.Run("empty_elements_returns_nil", func(t *testing.T) {
		assert.Nil(t, trigger.MatchProvenanceFromTrace(nil, "system_one"))
		assert.Nil(t, trigger.MatchProvenanceFromTrace([]triggerrule.RuleTraceElement{}, "system_one"))
	})

	t.Run("cel_only_rule_returns_nil", func(t *testing.T) {
		elems := []triggerrule.RuleTraceElement{{
			Index:   1,
			Dialect: "cel",
			Class:   triggerrule.MatchClassMatched,
		}}
		assert.Nil(t, trigger.MatchProvenanceFromTrace(elems, "cel"))
	})

	t.Run("no_matching_dialect_returns_nil", func(t *testing.T) {
		elems := []triggerrule.RuleTraceElement{{
			Index:          1,
			Dialect:        "system_one",
			ProvenanceData: map[string]any{"class": "success", "answer": true, "p_top": 0.92},
		}}
		assert.Nil(t, trigger.MatchProvenanceFromTrace(elems, "cel"))
	})

	t.Run("last_matching_dialect_element_without_provenance_returns_nil", func(t *testing.T) {
		elems := []triggerrule.RuleTraceElement{
			{
				Index:          1,
				Dialect:        "system_one",
				ProvenanceData: map[string]any{"class": "success", "answer": "bug", "p_top": 0.88},
			},
			{
				Index:   2,
				Dialect: "system_one",
				Class:   triggerrule.MatchClassNotEvaluated,
			},
		}
		assert.Nil(t, trigger.MatchProvenanceFromTrace(elems, "system_one"))
	})

	t.Run("picks_last_element_matching_decided_dialect", func(t *testing.T) {
		elems := []triggerrule.RuleTraceElement{
			{
				Index:   1,
				Dialect: "cel",
				Class:   triggerrule.MatchClassMatched,
			},
			{
				Index:          2,
				Dialect:        "system_one",
				ProvenanceData: map[string]any{"class": "success", "answer": true, "p_top": 0.81},
			},
			{
				Index:          3,
				Dialect:        "system_one",
				ProvenanceData: map[string]any{"class": "success", "answer": "feature", "p_top": 0.94},
			},
		}
		got := trigger.MatchProvenanceFromTrace(elems, "system_one")
		require.NotNil(t, got)
		assert.Equal(t, "system_one", got.Dialect)
		assert.Equal(t, 3, got.ElementIndex)
		assert.Equal(t, "success", got.Class)
		assert.Equal(t, "feature", got.Answer)
		require.NotNil(t, got.PTop)
		assert.InDelta(t, 0.94, *got.PTop, 1e-9)
	})

	t.Run("binary_answers_and_optional_p_top", func(t *testing.T) {
		elemsTrue := []triggerrule.RuleTraceElement{{
			Index:          1,
			Dialect:        "system_one",
			ProvenanceData: map[string]any{"class": "success", "answer": true, "p_top": json.Number("0.875")},
		}}
		gotTrue := trigger.MatchProvenanceFromTrace(elemsTrue, "system_one")
		require.NotNil(t, gotTrue)
		assert.Equal(t, "true", gotTrue.Answer)
		require.NotNil(t, gotTrue.PTop)
		assert.InDelta(t, 0.875, *gotTrue.PTop, 1e-9)

		elemsFalse := []triggerrule.RuleTraceElement{{
			Index:          2,
			Dialect:        "system_one",
			ProvenanceData: map[string]any{"class": "uncertain", "answer": false},
		}}
		gotFalse := trigger.MatchProvenanceFromTrace(elemsFalse, "system_one")
		require.NotNil(t, gotFalse)
		assert.Equal(t, "uncertain", gotFalse.Class)
		assert.Equal(t, "false", gotFalse.Answer)
		assert.Nil(t, gotFalse.PTop)

		elemsNaN := []triggerrule.RuleTraceElement{{
			Index:          3,
			Dialect:        "system_one",
			ProvenanceData: map[string]any{"class": "failed", "p_top": math.NaN()},
		}}
		gotNaN := trigger.MatchProvenanceFromTrace(elemsNaN, "system_one")
		require.NotNil(t, gotNaN)
		assert.Equal(t, "failed", gotNaN.Class)
		assert.Equal(t, "", gotNaN.Answer)
		assert.Nil(t, gotNaN.PTop)
	})
}

func TestMatchProvenanceFromTrace_DryRunYieldsNil(t *testing.T) {
	h := newSystemOneTestHarness(t, nil)
	projID := "proj-dryrun-prov"
	h.setAllowed(projID, "primary")

	tr := makeUserTrigger(projID, "src-dryrun", []store.TriggerMatchRule{
		{Dialect: "cel", Expr: `event.type == "webhook.received"`},
		{Dialect: "system_one", Expr: makeBinarySystemOneRule("primary", "q_dry", `["event.subject"]`, "")},
	})

	ev := &hubfire.FireEvent{
		ID:         uuid.NewString(),
		ProjectID:  projID,
		SourceKind: store.TriggerSourceKindWebhook,
		SourceID:   "src-dryrun",
		Type:       "webhook.received",
		Subject:    "deploy prod",
		OccurredAt: time.Now().UTC(),
		ReceivedAt: time.Now().UTC(),
	}

	evalRes, err := trigger.Evaluate(context.Background(), trigger.EvalInput{
		Event:    ev,
		Triggers: []*store.Trigger{tr},
		Budget:   5 * time.Second,
		Mode:     trigger.EvalDryRun,
	}, trigger.EvalDeps{
		Rules:                    h.rules,
		RecordedAuthorityChecker: h.core,
	})
	require.NoError(t, err)
	require.Len(t, evalRes.Candidates, 1)
	cand := evalRes.Candidates[0]
	assert.Equal(t, trigger.CandidateOutcomeUndetermined, cand.Outcome)
	assert.Equal(t, trigger.CandidateReasonNotEvaluated, cand.Reason)
	assert.Equal(t, "system_one", cand.DecidedDialect)
	assert.Nil(t, trigger.MatchProvenanceFromTrace(cand.Elements, cand.DecidedDialect))
}
