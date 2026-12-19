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
	"strings"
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

func TestMatchProvenanceFromTrace_AnswerOptionIDFormat(t *testing.T) {
	cases := []struct {
		name string
		raw  any
		want string
	}{
		{name: "valid_simple", raw: "bug", want: "bug"},
		{name: "valid_with_digits_dash_underscore", raw: "0_opt-9", want: "0_opt-9"},
		{name: "valid_64_chars", raw: strings.Repeat("a", 64), want: strings.Repeat("a", 64)},
		{name: "valid_string_true", raw: "true", want: "true"},
		{name: "valid_string_false", raw: "false", want: "false"},
		{name: "valid_bool_true", raw: true, want: "true"},
		{name: "valid_bool_false", raw: false, want: "false"},
		{name: "reject_free_text_with_spaces", raw: "Free Text, with spaces", want: ""},
		{name: "reject_upper_and_dot", raw: "UPPER.case", want: ""},
		{name: "reject_65_chars", raw: strings.Repeat("a", 65), want: ""},
		{name: "reject_leading_dash", raw: "-bad", want: ""},
		{name: "reject_leading_underscore", raw: "_bad", want: ""},
		{name: "reject_empty", raw: "", want: ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			elems := []triggerrule.RuleTraceElement{{
				Index:          1,
				Dialect:        "system_one",
				ProvenanceData: map[string]any{"class": "success", "answer": tc.raw},
			}}
			got := trigger.MatchProvenanceFromTrace(elems, "system_one")
			require.NotNil(t, got)
			assert.Equal(t, tc.want, got.Answer)
		})
	}
}

func TestMatchProvenanceFromTrace_PTopRangeAndFiniteness(t *testing.T) {
	invalid := []struct {
		name string
		raw  any
	}{
		{name: "negative_float", raw: -0.01},
		{name: "above_one_float", raw: 1.01},
		{name: "large_float", raw: 7.0},
		{name: "nan", raw: math.NaN()},
		{name: "pos_inf", raw: math.Inf(1)},
		{name: "neg_inf", raw: math.Inf(-1)},
		{name: "negative_json_number", raw: json.Number("-0.0001")},
		{name: "above_one_json_number", raw: json.Number("1.0001")},
		{name: "non_numeric_json_number", raw: json.Number("NaN")},
	}
	for _, tc := range invalid {
		t.Run("reject_"+tc.name, func(t *testing.T) {
			elems := []triggerrule.RuleTraceElement{{
				Index:          1,
				Dialect:        "system_one",
				ProvenanceData: map[string]any{"class": "success", "answer": "bug", "p_top": tc.raw},
			}}
			got := trigger.MatchProvenanceFromTrace(elems, "system_one")
			require.NotNil(t, got)
			assert.Nil(t, got.PTop)
		})
	}

	valid := []struct {
		name string
		raw  any
		want float64
	}{
		{name: "zero_float", raw: 0.0, want: 0.0},
		{name: "one_float", raw: 1.0, want: 1.0},
		{name: "mid_float", raw: 0.5, want: 0.5},
		{name: "zero_json_number", raw: json.Number("0"), want: 0.0},
		{name: "one_json_number", raw: json.Number("1"), want: 1.0},
	}
	for _, tc := range valid {
		t.Run("accept_"+tc.name, func(t *testing.T) {
			elems := []triggerrule.RuleTraceElement{{
				Index:          1,
				Dialect:        "system_one",
				ProvenanceData: map[string]any{"class": "success", "answer": "bug", "p_top": tc.raw},
			}}
			got := trigger.MatchProvenanceFromTrace(elems, "system_one")
			require.NotNil(t, got)
			require.NotNil(t, got.PTop)
			assert.InDelta(t, tc.want, *got.PTop, 1e-9)
		})
	}
}

func TestMatchProvenanceFromStoredTrace(t *testing.T) {
	t.Run("empty_json_returns_nil", func(t *testing.T) {
		assert.Nil(t, trigger.MatchProvenanceFromStoredTrace("", "system_one"))
	})

	t.Run("empty_dialect_returns_nil", func(t *testing.T) {
		raw := triggerrule.EncodeRuleTrace(triggerrule.RuleTrace{
			Elements: []triggerrule.RuleTraceElement{{
				Index:          1,
				Dialect:        "system_one",
				Class:          triggerrule.MatchClassMatched,
				ProvenanceData: map[string]any{"class": "success", "answer": "bug", "p_top": 0.9},
			}},
		})
		assert.Nil(t, trigger.MatchProvenanceFromStoredTrace(raw, ""))
	})

	t.Run("corrupt_json_returns_nil", func(t *testing.T) {
		assert.Nil(t, trigger.MatchProvenanceFromStoredTrace("{not valid json", "system_one"))
		assert.Nil(t, trigger.MatchProvenanceFromStoredTrace("[]", "system_one"))
	})

	t.Run("trimmed_trace_without_provenance_returns_nil", func(t *testing.T) {
		raw := triggerrule.EncodeRuleTrace(triggerrule.RuleTrace{
			Elements: []triggerrule.RuleTraceElement{{
				Index:   1,
				Dialect: "system_one",
				Class:   triggerrule.MatchClassMatched,
			}},
		})
		assert.Nil(t, trigger.MatchProvenanceFromStoredTrace(raw, "system_one"))
	})

	t.Run("valid_stored_trace_decodes_last_matching_element", func(t *testing.T) {
		raw := triggerrule.EncodeRuleTrace(triggerrule.RuleTrace{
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
					ProvenanceData: map[string]any{"class": "success", "answer": true, "p_top": 0.8},
				},
				{
					Index:          3,
					Dialect:        "system_one",
					Class:          triggerrule.MatchClassMatched,
					ProvenanceData: map[string]any{"class": "success", "answer": "bug", "p_top": 0.95},
				},
			},
		})
		got := trigger.MatchProvenanceFromStoredTrace(raw, "system_one")
		require.NotNil(t, got)
		assert.Equal(t, "system_one", got.Dialect)
		assert.Equal(t, 3, got.ElementIndex)
		assert.Equal(t, "success", got.Class)
		assert.Equal(t, "bug", got.Answer)
		require.NotNil(t, got.PTop)
		assert.InDelta(t, 0.95, *got.PTop, 1e-9)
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
