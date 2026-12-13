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

package trigger

import (
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/GoogleCloudPlatform/scion/pkg/triggerrule"
)

func TestBuildNoMatchSummary_EmptyReturnsFalse(t *testing.T) {
	b, ok := BuildNoMatchSummary(nil, DefaultNoMatchCandidateLimit, DefaultNoMatchSummaryCapBytes)
	assert.False(t, ok)
	assert.Nil(t, b)

	b, ok = BuildNoMatchSummary([]CandidateTrace{}, 5, 2048)
	assert.False(t, ok)
	assert.Nil(t, b)
}

func TestBuildNoMatchSummary_OrderingAndLimit(t *testing.T) {
	cands := []CandidateTrace{
		{
			Trigger: CandidateTriggerRef{ID: "t-types-1", Revision: 1},
			Types:   CandidateTypesResult{Match: false},
			Outcome: CandidateOutcomeNoMatch,
			Reason:  CandidateReasonTypes,
		},
		{
			Trigger: CandidateTriggerRef{ID: "t-paused", Revision: 2},
			Types:   CandidateTypesResult{Match: true},
			Outcome: CandidateOutcomeSkipped,
			Reason:  CandidateReasonPaused,
		},
		{
			Trigger: CandidateTriggerRef{ID: "t-budget", Revision: 3},
			Types:   CandidateTypesResult{Match: true},
			Outcome: CandidateOutcomeSkipped,
			Reason:  CandidateReasonBudget,
		},
		{
			Trigger: CandidateTriggerRef{ID: "t-elem-1", Revision: 4},
			Types:   CandidateTypesResult{Match: true},
			Outcome: CandidateOutcomeNoMatch,
			Reason:  CandidateReasonElementFalse,
			Elements: []triggerrule.RuleTraceElement{
				{Index: 1, Dialect: "cel", Class: triggerrule.MatchClassMatched},
				{Index: 2, Dialect: "cel", Class: triggerrule.MatchClassFalse, Reason: "false"},
			},
		},
		{
			Trigger: CandidateTriggerRef{ID: "t-uncertain", Revision: 5},
			Types:   CandidateTypesResult{Match: true},
			Outcome: CandidateOutcomeSkipped,
			Reason:  CandidateReasonUncertain,
		},
		{
			Trigger: CandidateTriggerRef{ID: "t-elem-2", Revision: 6},
			Types:   CandidateTypesResult{Match: true},
			Outcome: CandidateOutcomeNoMatch,
			Reason:  CandidateReasonElementFalse,
			Elements: []triggerrule.RuleTraceElement{
				{Index: 1, Dialect: "cel", Class: triggerrule.MatchClassFalse},
			},
		},
		{
			Trigger: CandidateTriggerRef{ID: "t-types-2", Revision: 7},
			Types:   CandidateTypesResult{Match: false},
			Outcome: CandidateOutcomeNoMatch,
			Reason:  CandidateReasonTypes,
		},
	}

	raw, ok := BuildNoMatchSummary(cands, DefaultNoMatchCandidateLimit, DefaultNoMatchSummaryCapBytes)
	require.True(t, ok)
	require.LessOrEqual(t, len(raw), DefaultNoMatchSummaryCapBytes)
	assert.NotContains(t, string(raw), "hiddenCount", "builder must never emit hiddenCount")

	var got NoMatchSummary
	require.NoError(t, json.Unmarshal(raw, &got))
	assert.Equal(t, NoMatchSummaryVersion, got.Version)
	assert.Equal(t, 7, got.Evaluated)
	assert.True(t, got.Truncated)
	assert.False(t, got.Sampled)
	require.Len(t, got.Candidates, 5)

	// Expected closeness order (stable within rank):
	// Rank 0: t-elem-1, t-elem-2
	// Rank 1: t-budget, t-uncertain
	// Rank 2: t-paused
	// (t-types-1 and t-types-2 truncated)
	wantIDs := []string{"t-elem-1", "t-elem-2", "t-budget", "t-uncertain", "t-paused"}
	gotIDs := make([]string, len(got.Candidates))
	for i, c := range got.Candidates {
		gotIDs[i] = c.TriggerID
	}
	assert.Equal(t, wantIDs, gotIDs)

	require.NotNil(t, got.Candidates[0].RejectedBy)
	assert.Equal(t, 2, got.Candidates[0].RejectedBy.Index)
	assert.Equal(t, triggerrule.MatchClassFalse, got.Candidates[0].RejectedBy.Class)
	assert.Equal(t, "false", got.Candidates[0].RejectedBy.Reason)
}

func TestBuildNoMatchSummary_RejectedByOmittedOnTypesMismatch(t *testing.T) {
	cands := []CandidateTrace{
		{
			Trigger: CandidateTriggerRef{ID: "t-types", Revision: 9},
			Types:   CandidateTypesResult{Match: false},
			Outcome: CandidateOutcomeNoMatch,
			Reason:  CandidateReasonTypes,
			// Even if Elements were somehow populated, rejected_by must be omitted on types mismatch.
			Elements: []triggerrule.RuleTraceElement{
				{Index: 1, Dialect: "cel", Class: triggerrule.MatchClassFalse, Reason: "false"},
			},
		},
	}
	raw, ok := BuildNoMatchSummary(cands, 5, 2048)
	require.True(t, ok)
	var got NoMatchSummary
	require.NoError(t, json.Unmarshal(raw, &got))
	require.Len(t, got.Candidates, 1)
	assert.False(t, got.Candidates[0].Types.Match)
	assert.Nil(t, got.Candidates[0].RejectedBy)
}

func TestBuildNoMatchSummary_HardCap2KiB_DropsRejectedByThenTail(t *testing.T) {
	// Build 5 candidates with long IDs so full payload exceeds a tight cap,
	// forcing rejected_by drop first and then tail candidate dropping.
	cands := make([]CandidateTrace, 5)
	for i := range cands {
		cands[i] = CandidateTrace{
			Trigger: CandidateTriggerRef{
				ID:       fmt.Sprintf("trigger-%d-%s", i, strings.Repeat("a", 80)),
				Revision: i + 1,
			},
			Types:   CandidateTypesResult{Match: true},
			Outcome: CandidateOutcomeNoMatch,
			Reason:  CandidateReasonElementFalse,
			Elements: []triggerrule.RuleTraceElement{
				{Index: 1, Dialect: "cel", Class: triggerrule.MatchClassFalse, Reason: triggerrule.MatchReasonEvalFailed},
			},
		}
	}

	fullRaw, ok := BuildNoMatchSummary(cands, 5, 2048)
	require.True(t, ok)
	require.LessOrEqual(t, len(fullRaw), 2048)

	// Cap just below full size so dropping rejected_by alone fits all 5 candidates.
	noRejCap := len(fullRaw) - 10
	step1Raw, ok := BuildNoMatchSummary(cands, 5, noRejCap)
	require.True(t, ok)
	require.LessOrEqual(t, len(step1Raw), noRejCap)
	var step1 NoMatchSummary
	require.NoError(t, json.Unmarshal(step1Raw, &step1))
	assert.Len(t, step1.Candidates, 5, "should keep all 5 candidates after dropping rejected_by")
	for _, c := range step1.Candidates {
		assert.Nil(t, c.RejectedBy, "rejected_by must be dropped first under cap pressure")
	}

	// Tighter cap forces dropping candidates from the tail and setting truncated=true.
	tailCap := 350
	step2Raw, ok := BuildNoMatchSummary(cands, 5, tailCap)
	require.True(t, ok)
	require.LessOrEqual(t, len(step2Raw), tailCap)
	var step2 NoMatchSummary
	require.NoError(t, json.Unmarshal(step2Raw, &step2))
	assert.True(t, step2.Truncated)
	assert.Less(t, len(step2.Candidates), 5)
	assert.GreaterOrEqual(t, len(step2.Candidates), 1)
	assert.Equal(t, cands[0].Trigger.ID, step2.Candidates[0].TriggerID, "head candidates must be preserved")
}

func TestBuildNoMatchSummary_ContentFreeCanary(t *testing.T) {
	const (
		canaryTriggerName    = "CANARY_TRIGGER_NAME_9780"
		canarySubjectVal     = "CANARY_SUBJECT_VALUE_9780"
		canaryProvenanceStr  = "CANARY_PROVENANCE_STR_9780"
		canaryProvenanceKey  = "CANARY_PROVENANCE_KEY_9780"
		canaryProvenanceVal  = "CANARY_PROVENANCE_VAL_9780"
		canaryActionNote     = "CANARY_ACTION_NOTE_9780"
		canarySkipReason     = "CANARY_SKIP_REASON_9780"
		canaryAuditReason    = "CANARY_AUDIT_REASON_9780"
		canaryRuleTraceJSON  = "CANARY_RULE_TRACE_JSON_9780"
		canaryTriggerObjName = "CANARY_TRIGGER_OBJ_NAME_9780"
		canaryTriggerObjDesc = "CANARY_TRIGGER_OBJ_DESC_9780"
		canaryEvalErr        = "CANARY_EVAL_ERR_9780"
		canaryFireSubject    = "CANARY_FIRE_SUBJECT_9780"
		canaryResolvedActPay = "CANARY_RESOLVED_ACTION_PAYLOAD_9780"
	)

	cands := []CandidateTrace{
		{
			Trigger: CandidateTriggerRef{
				ID:       "00000000-0000-0000-0000-000000000001",
				Name:     canaryTriggerName,
				Revision: 12,
				Status:   "active",
			},
			Types:   CandidateTypesResult{Match: true},
			Outcome: CandidateOutcomeNoMatch,
			Reason:  CandidateReasonElementFalse,
			Elements: []triggerrule.RuleTraceElement{
				{
					Index:      1,
					Dialect:    "cel",
					Class:      triggerrule.MatchClassFalse,
					Reason:     "false",
					Provenance: canaryProvenanceStr,
					ProvenanceData: map[string]any{
						canaryProvenanceKey: canaryProvenanceVal,
					},
				},
			},
			Subject: &CandidateSubjectTrace{
				Value:   canarySubjectVal,
				Mode:    "single",
				Preview: SubjectPreviewFree,
			},
			Actions: []CandidateActionTrace{
				{Index: 0, Type: "message", Validate: ActionCheckOK, Note: canaryActionNote},
			},
			TriggerObj:    &store.Trigger{Name: canaryTriggerObjName, Description: canaryTriggerObjDesc},
			EvalErr:       errors.New(canaryEvalErr),
			FireSubject:   canaryFireSubject,
			ResolvedActs:  []store.TriggerAction{{Type: store.TriggerActionMessage, Payload: `{"message":"` + canaryResolvedActPay + `"}`}},
			RuleTraceJSON: canaryRuleTraceJSON,
			SkipReason:    canarySkipReason,
			AuditReason:   canaryAuditReason,
		},
	}

	raw, ok := BuildNoMatchSummary(cands, DefaultNoMatchCandidateLimit, DefaultNoMatchSummaryCapBytes)
	require.True(t, ok)
	s := string(raw)

	for _, canary := range []string{
		canaryTriggerName,
		canarySubjectVal,
		canaryProvenanceStr,
		canaryProvenanceKey,
		canaryProvenanceVal,
		canaryActionNote,
		canarySkipReason,
		canaryAuditReason,
		canaryRuleTraceJSON,
		canaryTriggerObjName,
		canaryTriggerObjDesc,
		canaryEvalErr,
		canaryFireSubject,
		canaryResolvedActPay,
		"hiddenCount",
	} {
		assert.NotContains(t, s, canary, "serialized no_match_summary must never contain %q", canary)
	}
}
