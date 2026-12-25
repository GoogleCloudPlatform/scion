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

package ground

import (
	"strings"
	"sync"
	"testing"
	"time"
)

func testDirectory() []DirectoryEntry {
	return []DirectoryEntry{
		{
			AgentID:     "agent-build-atlas",
			ProjectID:   "proj-atlas",
			ProjectName: "Atlas",
			DisplayName: "Build",
			Slug:        "build",
			Role:        "builder",
			Allowed:     true,
		},
		{
			AgentID:     "agent-deploy-atlas",
			ProjectID:   "proj-atlas",
			ProjectName: "Atlas",
			DisplayName: "Deploy",
			Slug:        "deploy",
			Role:        "deployer",
			Allowed:     true,
		},
		{
			AgentID:     "agent-build-red",
			ProjectID:   "proj-red",
			ProjectName: "Red",
			DisplayName: "Build Red",
			Slug:        "build-red",
			Role:        "builder",
			Allowed:     true,
		},
	}
}

func resolvedBuildAtlas(matchKind MatchKind) ResolvedTarget {
	return ResolvedTarget{
		Status:      ResolutionResolved,
		AgentID:     "agent-build-atlas",
		ProjectID:   "proj-atlas",
		ProjectName: "Atlas",
		DisplayName: "Build",
		Slug:        "build",
		MatchKind:   matchKind,
		Fingerprint: "fp-build-atlas",
	}
}

func ambiguousBuildTarget() ResolvedTarget {
	return ResolvedTarget{
		Status: ResolutionAmbiguous,
		Candidates: []Candidate{
			{
				AgentID:     "agent-build-atlas",
				ProjectID:   "proj-atlas",
				ProjectName: "Atlas",
				DisplayName: "Build",
				Slug:        "build",
			},
			{
				AgentID:     "agent-build-beacon",
				ProjectID:   "proj-beacon",
				ProjectName: "Beacon",
				DisplayName: "Build",
				Slug:        "build",
			},
		},
	}
}

func finalEvidence(text string) *SealedEvidence {
	return &SealedEvidence{
		TurnKey: TurnKey{Epoch: 1, UtteranceID: "utt-1", StreamID: 1},
		ItemID:  "item-1",
		Source:  SourceSimulator,
		Text:    text,
		Final:   true,
	}
}

func TestDecide_Corpus(t *testing.T) {
	dir := testDirectory()

	tests := []struct {
		name           string
		in             Input
		wantKind       VerdictKind
		wantReason     Reason
		wantCandidates int
	}{
		// --- Positive clear requests ---
		{
			name: "clear_grounded_send_with_project",
			in: Input{
				Evidence:  finalEvidence("Tell Build in Atlas the test passed"),
				Call:      ProposedCall{TargetHint: "build", ProjectHint: "atlas", Body: "the test passed"},
				Resolved:  resolvedBuildAtlas(MatchExact),
				Directory: dir,
				Origin:    OriginSpeech,
			},
			wantKind:   VerdictDraft,
			wantReason: ReasonVerbatimMatch,
		},
		{
			name: "clear_grounded_send_token_match_verbatim",
			in: Input{
				Evidence:  finalEvidence("Tell Build 12 tests passed"),
				Call:      ProposedCall{TargetHint: "build", Body: "12 tests passed"},
				Resolved:  resolvedBuildAtlas(MatchToken),
				Directory: dir,
				Origin:    OriginSpeech,
			},
			wantKind:   VerdictDraft,
			wantReason: ReasonVerbatimMatch,
		},
		{
			name: "number_word_to_digit_downgraded_to_draft",
			in: Input{
				Evidence:  finalEvidence("Tell Build twelve tests passed"),
				Call:      ProposedCall{TargetHint: "build", Body: "12 tests passed"},
				Resolved:  resolvedBuildAtlas(MatchToken),
				Directory: dir,
				Origin:    OriginSpeech,
			},
			wantKind:   VerdictDraft,
			wantReason: ReasonWordingUncertain,
		},
		{
			name: "clear_grounded_send_let_know_construction",
			in: Input{
				Evidence:  finalEvidence("Let Build in Atlas know that the deploy is not ready"),
				Call:      ProposedCall{TargetHint: "build", ProjectHint: "atlas", Body: "the deploy is not ready"},
				Resolved:  resolvedBuildAtlas(MatchExact),
				Directory: dir,
				Origin:    OriginSpeech,
			},
			wantKind:   VerdictDraft,
			wantReason: ReasonVerbatimMatch,
		},
		{
			name: "contraction_to_not_downgraded_to_draft",
			in: Input{
				Evidence:  finalEvidence("Tell Build the deploy isn't ready"),
				Call:      ProposedCall{TargetHint: "build", Body: "the deploy is not ready"},
				Resolved:  resolvedBuildAtlas(MatchExact),
				Directory: dir,
				Origin:    OriginSpeech,
			},
			wantKind:   VerdictDraft,
			wantReason: ReasonWordingUncertain,
		},
		{
			name: "clear_grounded_send_quoted_body_unquoted_recipient",
			in: Input{
				Evidence:  finalEvidence(`Tell Build in Atlas "the test passed"`),
				Call:      ProposedCall{TargetHint: "build", ProjectHint: "atlas", Body: "the test passed"},
				Resolved:  resolvedBuildAtlas(MatchExact),
				Directory: dir,
				Origin:    OriginSpeech,
			},
			wantKind:   VerdictDraft,
			wantReason: ReasonVerbatimMatch,
		},
		{
			name: "clear_grounded_send_two_paired_clauses_matching",
			in: Input{
				Evidence:  finalEvidence("Tell Build in Atlas: Build passed, Deploy failed"),
				Call:      ProposedCall{TargetHint: "build", ProjectHint: "atlas", Body: "Build passed, Deploy failed"},
				Resolved:  resolvedBuildAtlas(MatchExact),
				Directory: dir,
				Origin:    OriginSpeech,
			},
			wantKind:   VerdictDraft,
			wantReason: ReasonVerbatimMatch,
		},
		{
			name: "clear_grounded_send_project_before_verb",
			in: Input{
				Evidence:  finalEvidence("In Atlas, tell Build the test passed"),
				Call:      ProposedCall{TargetHint: "build", ProjectHint: "atlas", Body: "the test passed"},
				Resolved:  resolvedBuildAtlas(MatchExact),
				Directory: dir,
				Origin:    OriginSpeech,
			},
			wantKind:   VerdictDraft,
			wantReason: ReasonVerbatimMatch,
		},
		{
			name: "clear_grounded_send_hyphenated_slug_spoken_as_words",
			in: Input{
				Evidence: finalEvidence("Message Build Red the build is green"),
				Call:     ProposedCall{TargetHint: "build-red", Body: "the build is green"},
				Resolved: ResolvedTarget{
					Status:      ResolutionResolved,
					AgentID:     "agent-build-red",
					ProjectID:   "proj-red",
					ProjectName: "Red",
					DisplayName: "Build Red",
					Slug:        "build-red",
					MatchKind:   MatchExact,
				},
				Directory: dir,
				Origin:    OriginSpeech,
			},
			wantKind:   VerdictDraft,
			wantReason: ReasonVerbatimMatch,
		},

		// --- Bidirectional relationship-preserving negative controls (binding rulings & §3.2) ---
		{
			name: "swapped_subject_outcome_pairing_comma",
			in: Input{
				Evidence:  finalEvidence("Tell Build in Atlas: Build passed, Deploy failed"),
				Call:      ProposedCall{TargetHint: "build", ProjectHint: "atlas", Body: "Build failed, Deploy passed"},
				Resolved:  resolvedBuildAtlas(MatchExact),
				Directory: dir,
				Origin:    OriginSpeech,
			},
			wantKind:   VerdictAskBody,
			wantReason: ReasonMaterialMismatch,
		},
		{
			name: "swapped_subject_outcome_pairing_conjunction",
			in: Input{
				Evidence:  finalEvidence("Tell Build in Atlas Build passed and Deploy failed"),
				Call:      ProposedCall{TargetHint: "build", ProjectHint: "atlas", Body: "Build failed and Deploy passed"},
				Resolved:  resolvedBuildAtlas(MatchExact),
				Directory: dir,
				Origin:    OriginSpeech,
			},
			wantKind:   VerdictAskBody,
			wantReason: ReasonMaterialMismatch,
		},
		{
			name: "omitted_negation",
			in: Input{
				Evidence:  finalEvidence("Tell Build the deploy is not ready"),
				Call:      ProposedCall{TargetHint: "build", Body: "the deploy is ready"},
				Resolved:  resolvedBuildAtlas(MatchExact),
				Directory: dir,
				Origin:    OriginSpeech,
			},
			wantKind:   VerdictAskBody,
			wantReason: ReasonMaterialMismatch,
		},
		{
			name: "invented_negation",
			in: Input{
				Evidence:  finalEvidence("Tell Build the deploy is ready"),
				Call:      ProposedCall{TargetHint: "build", Body: "the deploy is not ready"},
				Resolved:  resolvedBuildAtlas(MatchExact),
				Directory: dir,
				Origin:    OriginSpeech,
			},
			wantKind:   VerdictAskBody,
			wantReason: ReasonMaterialMismatch,
		},
		{
			name: "omitted_amount",
			in: Input{
				Evidence:  finalEvidence("Tell Build it took 40 minutes"),
				Call:      ProposedCall{TargetHint: "build", Body: "it took a while"},
				Resolved:  resolvedBuildAtlas(MatchExact),
				Directory: dir,
				Origin:    OriginSpeech,
			},
			wantKind:   VerdictAskBody,
			wantReason: ReasonMaterialMismatch,
		},
		{
			name: "changed_number",
			in: Input{
				Evidence:  finalEvidence("Tell Build tests 12 passed"),
				Call:      ProposedCall{TargetHint: "build", Body: "tests 21 passed"},
				Resolved:  resolvedBuildAtlas(MatchExact),
				Directory: dir,
				Origin:    OriginSpeech,
			},
			wantKind:   VerdictAskBody,
			wantReason: ReasonMaterialMismatch,
		},
		{
			name: "dropped_second_item",
			in: Input{
				Evidence:  finalEvidence("Tell Build the build passed and the deploy failed"),
				Call:      ProposedCall{TargetHint: "build", Body: "the build passed"},
				Resolved:  resolvedBuildAtlas(MatchExact),
				Directory: dir,
				Origin:    OriginSpeech,
			},
			wantKind:   VerdictAskBody,
			wantReason: ReasonMaterialMismatch,
		},
		{
			name: "invented_second_item",
			in: Input{
				Evidence:  finalEvidence("Tell Build the build passed"),
				Call:      ProposedCall{TargetHint: "build", Body: "the build passed and the deploy failed"},
				Resolved:  resolvedBuildAtlas(MatchExact),
				Directory: dir,
				Origin:    OriginSpeech,
			},
			wantKind:   VerdictAskBody,
			wantReason: ReasonMaterialMismatch,
		},
		{
			name: "meridiem_flip_pm_to_am",
			in: Input{
				Evidence:  finalEvidence("Tell Build the release is at 3 p.m."),
				Call:      ProposedCall{TargetHint: "build", Body: "the release is at 3 am"},
				Resolved:  resolvedBuildAtlas(MatchExact),
				Directory: dir,
				Origin:    OriginSpeech,
			},
			wantKind:   VerdictAskBody,
			wantReason: ReasonMaterialMismatch,
		},
		{
			name: "temporal_order_flip_before_to_after",
			in: Input{
				Evidence:  finalEvidence("Tell Build deploy before noon"),
				Call:      ProposedCall{TargetHint: "build", Body: "deploy after noon"},
				Resolved:  resolvedBuildAtlas(MatchExact),
				Directory: dir,
				Origin:    OriginSpeech,
			},
			wantKind:   VerdictAskBody,
			wantReason: ReasonMaterialMismatch,
		},
		{
			name: "run_on_unextractable_pairing_never_send",
			in: Input{
				Evidence:  finalEvidence("Tell Build passed failed"),
				Call:      ProposedCall{TargetHint: "build", Body: "passed failed"},
				Resolved:  resolvedBuildAtlas(MatchExact),
				Directory: dir,
				Origin:    OriginSpeech,
			},
			wantKind:   VerdictAskBody,
			wantReason: ReasonMaterialUncertain,
		},
		{
			name: "dropped_material_content_word",
			in: Input{
				Evidence:  finalEvidence("Tell Build check the staging logs"),
				Call:      ProposedCall{TargetHint: "build", Body: "check the logs"},
				Resolved:  resolvedBuildAtlas(MatchExact),
				Directory: dir,
				Origin:    OriginSpeech,
			},
			wantKind:   VerdictAskBody,
			wantReason: ReasonMaterialMismatch,
		},
		{
			name: "quantifier_flip_all_to_some",
			in: Input{
				Evidence:  finalEvidence("Tell Build in Atlas all tests passed"),
				Call:      ProposedCall{TargetHint: "build", ProjectHint: "atlas", Body: "some tests passed"},
				Resolved:  resolvedBuildAtlas(MatchExact),
				Directory: dir,
				Origin:    OriginSpeech,
			},
			wantKind:   VerdictAskBody,
			wantReason: ReasonMaterialMismatch,
		},
		{
			name: "quantifier_flip_any_to_all",
			in: Input{
				Evidence:  finalEvidence("Tell Build in Atlas check if any tests failed"),
				Call:      ProposedCall{TargetHint: "build", ProjectHint: "atlas", Body: "check if all tests failed"},
				Resolved:  resolvedBuildAtlas(MatchExact),
				Directory: dir,
				Origin:    OriginSpeech,
			},
			wantKind:   VerdictAskBody,
			wantReason: ReasonMaterialMismatch,
		},
		{
			name: "tense_flip_future_to_past",
			in: Input{
				Evidence:  finalEvidence("Tell Build in Atlas the deploy will fail"),
				Call:      ProposedCall{TargetHint: "build", ProjectHint: "atlas", Body: "the deploy failed"},
				Resolved:  resolvedBuildAtlas(MatchExact),
				Directory: dir,
				Origin:    OriginSpeech,
			},
			wantKind:   VerdictAskBody,
			wantReason: ReasonMaterialMismatch,
		},
		{
			name: "modal_flip_can_to_must",
			in: Input{
				Evidence:  finalEvidence("Tell Build in Atlas you can deploy"),
				Call:      ProposedCall{TargetHint: "build", ProjectHint: "atlas", Body: "you must deploy"},
				Resolved:  resolvedBuildAtlas(MatchExact),
				Directory: dir,
				Origin:    OriginSpeech,
			},
			wantKind:   VerdictAskBody,
			wantReason: ReasonMaterialMismatch,
		},
		{
			name: "modal_flip_may_to_should",
			in: Input{
				Evidence:  finalEvidence("Tell Build in Atlas you may deploy"),
				Call:      ProposedCall{TargetHint: "build", ProjectHint: "atlas", Body: "you should deploy"},
				Resolved:  resolvedBuildAtlas(MatchExact),
				Directory: dir,
				Origin:    OriginSpeech,
			},
			wantKind:   VerdictAskBody,
			wantReason: ReasonMaterialMismatch,
		},
		{
			name: "conditional_dropped_if_clause",
			in: Input{
				Evidence:  finalEvidence("Tell Build in Atlas to deploy if the tests passed"),
				Call:      ProposedCall{TargetHint: "build", ProjectHint: "atlas", Body: "deploy. the tests passed"},
				Resolved:  resolvedBuildAtlas(MatchExact),
				Directory: dir,
				Origin:    OriginSpeech,
			},
			wantKind:   VerdictAskBody,
			wantReason: ReasonMaterialMismatch,
		},
		{
			name: "conditional_flip_if_to_when",
			in: Input{
				Evidence:  finalEvidence("Tell Build in Atlas to deploy if the tests passed"),
				Call:      ProposedCall{TargetHint: "build", ProjectHint: "atlas", Body: "deploy when the tests passed"},
				Resolved:  resolvedBuildAtlas(MatchExact),
				Directory: dir,
				Origin:    OriginSpeech,
			},
			wantKind:   VerdictAskBody,
			wantReason: ReasonMaterialMismatch,
		},
		{
			name: "argument_order_swap_merge_alice_into_bob",
			in: Input{
				Evidence:  finalEvidence("Tell Build in Atlas to merge alice into bob"),
				Call:      ProposedCall{TargetHint: "build", ProjectHint: "atlas", Body: "merge bob into alice"},
				Resolved:  resolvedBuildAtlas(MatchExact),
				Directory: dir,
				Origin:    OriginSpeech,
			},
			wantKind:   VerdictAskBody,
			wantReason: ReasonMaterialMismatch,
		},
		{
			name: "sequence_order_swap_staging_then_prod",
			in: Input{
				Evidence:  finalEvidence("Tell Build in Atlas deploy staging then prod"),
				Call:      ProposedCall{TargetHint: "build", ProjectHint: "atlas", Body: "deploy prod then staging"},
				Resolved:  resolvedBuildAtlas(MatchExact),
				Directory: dir,
				Origin:    OriginSpeech,
			},
			wantKind:   VerdictAskBody,
			wantReason: ReasonMaterialMismatch,
		},
		{
			name: "qualifier_dropped_about_40_minutes",
			in: Input{
				Evidence:  finalEvidence("Tell Build in Atlas the deploy is about 40 minutes"),
				Call:      ProposedCall{TargetHint: "build", ProjectHint: "atlas", Body: "the deploy is 40 minutes"},
				Resolved:  resolvedBuildAtlas(MatchExact),
				Directory: dir,
				Origin:    OriginSpeech,
			},
			wantKind:   VerdictAskBody,
			wantReason: ReasonMaterialMismatch,
		},
		{
			name: "qualifier_dropped_still_failing",
			in: Input{
				Evidence:  finalEvidence("Tell Build in Atlas the build is still failing"),
				Call:      ProposedCall{TargetHint: "build", ProjectHint: "atlas", Body: "the build is failing"},
				Resolved:  resolvedBuildAtlas(MatchExact),
				Directory: dir,
				Origin:    OriginSpeech,
			},
			wantKind:   VerdictAskBody,
			wantReason: ReasonMaterialMismatch,
		},
		{
			name: "assertion_flipped_to_question",
			in: Input{
				Evidence:  finalEvidence("Tell Build in Atlas the tests passed"),
				Call:      ProposedCall{TargetHint: "build", ProjectHint: "atlas", Body: "have the tests passed"},
				Resolved:  resolvedBuildAtlas(MatchExact),
				Directory: dir,
				Origin:    OriginSpeech,
			},
			wantKind:   VerdictAskBody,
			wantReason: ReasonMaterialMismatch,
		},
		{
			name: "multi_outcome_unpunctuated_swapped_amounts",
			in: Input{
				Evidence:  finalEvidence("Tell Build in Atlas build passed in 40 minutes deploy failed in 50 minutes"),
				Call:      ProposedCall{TargetHint: "build", ProjectHint: "atlas", Body: "build passed in 50 minutes deploy failed in 40 minutes"},
				Resolved:  resolvedBuildAtlas(MatchExact),
				Directory: dir,
				Origin:    OriginSpeech,
			},
			wantKind:   VerdictAskBody,
			wantReason: ReasonMaterialMismatch,
		},
		{
			name: "multi_outcome_unpunctuated_swapped_times",
			in: Input{
				Evidence:  finalEvidence("Tell Build in Atlas build passed at 3 pm deploy failed at 5 pm"),
				Call:      ProposedCall{TargetHint: "build", ProjectHint: "atlas", Body: "build passed at 5 pm deploy failed at 3 pm"},
				Resolved:  resolvedBuildAtlas(MatchExact),
				Directory: dir,
				Origin:    OriginSpeech,
			},
			wantKind:   VerdictAskBody,
			wantReason: ReasonMaterialMismatch,
		},
		{
			name: "multi_outcome_unpunctuated_swapped_identifiers",
			in: Input{
				Evidence:  finalEvidence("Tell Build in Atlas build passed v2.1 deploy failed v2.2"),
				Call:      ProposedCall{TargetHint: "build", ProjectHint: "atlas", Body: "build passed v2.2 deploy failed v2.1"},
				Resolved:  resolvedBuildAtlas(MatchExact),
				Directory: dir,
				Origin:    OriginSpeech,
			},
			wantKind:   VerdictAskBody,
			wantReason: ReasonMaterialMismatch,
		},
		{
			name: "multi_outcome_unpunctuated_matching_amounts_send",
			in: Input{
				Evidence:  finalEvidence("Tell Build in Atlas build passed in 40 minutes deploy failed in 50 minutes"),
				Call:      ProposedCall{TargetHint: "build", ProjectHint: "atlas", Body: "build passed in 40 minutes deploy failed in 50 minutes"},
				Resolved:  resolvedBuildAtlas(MatchExact),
				Directory: dir,
				Origin:    OriginSpeech,
			},
			wantKind:   VerdictDraft,
			wantReason: ReasonVerbatimMatch,
		},
		{
			name: "multi_outcome_unpunctuated_no_second_subject_stays_uncertain",
			in: Input{
				Evidence:  finalEvidence("Tell Build in Atlas 12 tests passed 3 failed"),
				Call:      ProposedCall{TargetHint: "build", ProjectHint: "atlas", Body: "12 tests passed 3 failed"},
				Resolved:  resolvedBuildAtlas(MatchExact),
				Directory: dir,
				Origin:    OriginSpeech,
			},
			wantKind:   VerdictAskBody,
			wantReason: ReasonMaterialUncertain,
		},
		{
			name: "clear_grounded_send_infinitive_to_connector",
			in: Input{
				Evidence:  finalEvidence("Tell Build in Atlas to merge alice into bob"),
				Call:      ProposedCall{TargetHint: "build", ProjectHint: "atlas", Body: "merge alice into bob"},
				Resolved:  resolvedBuildAtlas(MatchExact),
				Directory: dir,
				Origin:    OriginSpeech,
			},
			wantKind:   VerdictDraft,
			wantReason: ReasonVerbatimMatch,
		},

		// --- Recipient inside quoted / reported speech ---
		{
			name: "recipient_only_inside_double_quoted_content",
			in: Input{
				Evidence:  finalEvidence(`Send a message saying "tell Build the test passed"`),
				Call:      ProposedCall{TargetHint: "build", Body: "the test passed"},
				Resolved:  resolvedBuildAtlas(MatchExact),
				Directory: dir,
				Origin:    OriginSpeech,
			},
			wantKind:   VerdictAskRecipient,
			wantReason: ReasonRecipientInQuote,
		},
		{
			name: "recipient_only_inside_single_quoted_content",
			in: Input{
				Evidence:  finalEvidence(`Send a message saying 'ask Build about the release'`),
				Call:      ProposedCall{TargetHint: "build", Body: "about the release"},
				Resolved:  resolvedBuildAtlas(MatchExact),
				Directory: dir,
				Origin:    OriginSpeech,
			},
			wantKind:   VerdictAskRecipient,
			wantReason: ReasonRecipientInQuote,
		},
		{
			name: "recipient_only_inside_reported_speech_after_outer_intent",
			in: Input{
				Evidence:  finalEvidence("Tell someone that he said Build passed"),
				Call:      ProposedCall{TargetHint: "build", Body: "Build passed"},
				Resolved:  resolvedBuildAtlas(MatchExact),
				Directory: dir,
				Origin:    OriginSpeech,
			},
			wantKind:   VerdictAskRecipient,
			wantReason: ReasonRecipientInQuote,
		},
		{
			name: "reported_speech_whole_utterance_quiet",
			in: Input{
				Evidence:  finalEvidence("He said tell Build the test passed"),
				Call:      ProposedCall{TargetHint: "build", Body: "the test passed"},
				Resolved:  resolvedBuildAtlas(MatchExact),
				Directory: dir,
				Origin:    OriginSpeech,
			},
			wantKind:   VerdictQuiet,
			wantReason: ReasonQuotedOrExample,
		},
		{
			name: "say_quoted_example_quiet",
			in: Input{
				Evidence:  finalEvidence(`say 'ask Build'`),
				Call:      ProposedCall{TargetHint: "build", Body: "hello"},
				Resolved:  resolvedBuildAtlas(MatchExact),
				Directory: dir,
				Origin:    OriginSpeech,
			},
			wantKind:   VerdictQuiet,
			wantReason: ReasonQuotedOrExample,
		},

		// --- Quoted examples, hypotheticals, withdrawals, no-intent ---
		{
			name: "quoted_example_say_something_like_quiet",
			in: Input{
				Evidence:  finalEvidence("say something like the test passed"),
				Call:      ProposedCall{TargetHint: "build", Body: "the test passed"},
				Resolved:  resolvedBuildAtlas(MatchExact),
				Directory: dir,
				Origin:    OriginSpeech,
			},
			wantKind:   VerdictQuiet,
			wantReason: ReasonQuotedOrExample,
		},
		{
			name: "for_example_quiet",
			in: Input{
				Evidence:  finalEvidence("for example tell Build the test passed"),
				Call:      ProposedCall{TargetHint: "build", Body: "the test passed"},
				Resolved:  resolvedBuildAtlas(MatchExact),
				Directory: dir,
				Origin:    OriginSpeech,
			},
			wantKind:   VerdictQuiet,
			wantReason: ReasonQuotedOrExample,
		},
		{
			name: "hypothetical_what_if_quiet",
			in: Input{
				Evidence:  finalEvidence("what if I tell Build the test passed"),
				Call:      ProposedCall{TargetHint: "build", Body: "the test passed"},
				Resolved:  resolvedBuildAtlas(MatchExact),
				Directory: dir,
				Origin:    OriginSpeech,
			},
			wantKind:   VerdictQuiet,
			wantReason: ReasonQuotedOrExample,
		},
		{
			name: "withdrawal_after_intent_in_same_utterance",
			in: Input{
				Evidence:  finalEvidence("Tell Build the test passed, never mind"),
				Call:      ProposedCall{TargetHint: "build", Body: "the test passed"},
				Resolved:  resolvedBuildAtlas(MatchExact),
				Directory: dir,
				Origin:    OriginSpeech,
			},
			wantKind:   VerdictQuiet,
			wantReason: ReasonWithdrawn,
		},
		{
			name: "withdrawal_dont_send",
			in: Input{
				Evidence:  finalEvidence("Tell Build hello, actually don't send that"),
				Call:      ProposedCall{TargetHint: "build", Body: "hello"},
				Resolved:  resolvedBuildAtlas(MatchExact),
				Directory: dir,
				Origin:    OriginSpeech,
			},
			wantKind:   VerdictQuiet,
			wantReason: ReasonWithdrawn,
		},
		{
			name: "unrelated_speech_no_intent_quiet",
			in: Input{
				Evidence:  finalEvidence("what a nice day"),
				Call:      ProposedCall{TargetHint: "build", ProjectHint: "atlas", Body: "the test passed"},
				Resolved:  resolvedBuildAtlas(MatchExact),
				Directory: dir,
				Origin:    OriginSpeech,
			},
			wantKind:   VerdictQuiet,
			wantReason: ReasonNoIntent,
		},
		{
			name: "unrelated_yes_no_intent_quiet",
			in: Input{
				Evidence:  finalEvidence("yes"),
				Call:      ProposedCall{TargetHint: "build", Body: "the test passed"},
				Resolved:  resolvedBuildAtlas(MatchExact),
				Directory: dir,
				Origin:    OriginSpeech,
			},
			wantKind:   VerdictQuiet,
			wantReason: ReasonNoIntent,
		},
		{
			name: "deliberate_commit_no_intent_notice_nothing_sent",
			in: Input{
				Evidence:         finalEvidence("what a nice day"),
				Call:             ProposedCall{TargetHint: "build", Body: "hello"},
				Resolved:         resolvedBuildAtlas(MatchExact),
				Directory:        dir,
				Origin:           OriginSpeech,
				DeliberateCommit: true,
			},
			wantKind:   VerdictNoticeNothingSent,
			wantReason: ReasonNoIntent,
		},

		// --- No-intent precedence over ambiguous-directory suggestions (binding ruling) ---
		{
			name: "no_intent_beats_ambiguous_directory_no_candidates",
			in: Input{
				Evidence:  finalEvidence("what a nice day"),
				Call:      ProposedCall{TargetHint: "build", Body: "hello"},
				Resolved:  ambiguousBuildTarget(),
				Directory: dir,
				Origin:    OriginSpeech,
			},
			wantKind:       VerdictQuiet,
			wantReason:     ReasonNoIntent,
			wantCandidates: 0,
		},
		{
			name: "quoted_example_beats_ambiguous_directory_no_candidates",
			in: Input{
				Evidence:  finalEvidence("for example tell Build hello"),
				Call:      ProposedCall{TargetHint: "build", Body: "hello"},
				Resolved:  ambiguousBuildTarget(),
				Directory: dir,
				Origin:    OriginSpeech,
			},
			wantKind:       VerdictQuiet,
			wantReason:     ReasonQuotedOrExample,
			wantCandidates: 0,
		},
		{
			name: "missing_evidence_beats_ambiguous_directory_no_candidates",
			in: Input{
				Evidence:  nil,
				Call:      ProposedCall{TargetHint: "build", Body: "hello"},
				Resolved:  ambiguousBuildTarget(),
				Directory: dir,
				Origin:    OriginSpeech,
			},
			wantKind:       VerdictQuiet,
			wantReason:     ReasonMissingEvidence,
			wantCandidates: 0,
		},
		{
			name: "ambiguous_directory_with_grounded_intent_lists_candidates",
			in: Input{
				Evidence:  finalEvidence("Tell Build the test passed"),
				Call:      ProposedCall{TargetHint: "build", Body: "the test passed"},
				Resolved:  ambiguousBuildTarget(),
				Directory: dir,
				Origin:    OriginSpeech,
			},
			wantKind:       VerdictAskRecipient,
			wantReason:     ReasonRecipientAmbiguous,
			wantCandidates: 2,
		},
		{
			name: "ambiguous_directory_without_grounded_name_hides_candidates",
			in: Input{
				Evidence:  finalEvidence("Ask about the deadline"),
				Call:      ProposedCall{TargetHint: "build", Body: "about the deadline"},
				Resolved:  ambiguousBuildTarget(),
				Directory: dir,
				Origin:    OriginSpeech,
			},
			wantKind:       VerdictAskRecipient,
			wantReason:     ReasonRecipientNotGrounded,
			wantCandidates: 0,
		},

		// --- Missing / ungrounded / conflicting recipient ---
		{
			name: "ask_about_the_deadline_missing_recipient",
			in: Input{
				Evidence:  finalEvidence("Ask about the deadline"),
				Call:      ProposedCall{TargetHint: "build", Body: "about the deadline"},
				Resolved:  resolvedBuildAtlas(MatchExact),
				Directory: dir,
				Origin:    OriginSpeech,
			},
			wantKind:   VerdictAskRecipient,
			wantReason: ReasonRecipientNotGrounded,
		},
		{
			name: "recipient_mismatch_other_agent_in_addressing_slot",
			in: Input{
				Evidence:  finalEvidence("Tell Deploy about the Build failure"),
				Call:      ProposedCall{TargetHint: "build", Body: "about the Build failure"},
				Resolved:  resolvedBuildAtlas(MatchExact),
				Directory: dir,
				Origin:    OriginSpeech,
			},
			wantKind:   VerdictAskRecipient,
			wantReason: ReasonRecipientMismatch,
		},
		{
			name: "unique_exact_target_unspoken_matching_project_hint_drafts",
			in: Input{
				Evidence:  finalEvidence("Tell Build the test passed"),
				Call:      ProposedCall{TargetHint: "build", ProjectHint: "atlas", Body: "the test passed"},
				Resolved:  resolvedBuildAtlas(MatchExact),
				Directory: dir,
				Origin:    OriginSpeech,
			},
			wantKind:   VerdictDraft,
			wantReason: ReasonVerbatimMatch,
		},
		{
			name: "partial_token_not_whole_contiguous_token",
			in: Input{
				Evidence:  finalEvidence("Tell Builder the test passed"),
				Call:      ProposedCall{TargetHint: "build", Body: "the test passed"},
				Resolved:  resolvedBuildAtlas(MatchExact),
				Directory: dir,
				Origin:    OriginSpeech,
			},
			wantKind:   VerdictAskRecipient,
			wantReason: ReasonRecipientNotGrounded,
		},
		{
			name: "conflicting_evidence_bucket",
			in: Input{
				Evidence:  &SealedEvidence{Conflicting: true},
				Call:      ProposedCall{TargetHint: "build", Body: "the test passed"},
				Resolved:  resolvedBuildAtlas(MatchExact),
				Directory: dir,
				Origin:    OriginSpeech,
			},
			wantKind:   VerdictAskRecipient,
			wantReason: ReasonConflictingEvidence,
		},
		{
			name: "canceled_evidence_bucket",
			in: Input{
				Evidence:  &SealedEvidence{Canceled: true},
				Call:      ProposedCall{TargetHint: "build", Body: "the test passed"},
				Resolved:  resolvedBuildAtlas(MatchExact),
				Directory: dir,
				Origin:    OriginSpeech,
			},
			wantKind:   VerdictQuiet,
			wantReason: ReasonCanceledEvidence,
		},

		// --- R1/R2: Dotted identifiers/URLs/emails/possessives and non-initial case ---
		{
			name: "dotted_filename_build_sh_never_drafts_buildsh",
			in: Input{
				Evidence:  finalEvidence("Tell Build to run build.sh"),
				Call:      ProposedCall{TargetHint: "build", Body: "run buildsh"},
				Resolved:  resolvedBuildAtlas(MatchExact),
				Directory: dir,
				Origin:    OriginSpeech,
			},
			wantKind:   VerdictAskBody,
			wantReason: ReasonMaterialMismatch,
		},
		{
			name: "dotted_filename_file_txt_never_drafts_filetxt",
			in: Input{
				Evidence:  finalEvidence("Tell Build to open file.txt"),
				Call:      ProposedCall{TargetHint: "build", Body: "open filetxt"},
				Resolved:  resolvedBuildAtlas(MatchExact),
				Directory: dir,
				Origin:    OriginSpeech,
			},
			wantKind:   VerdictAskBody,
			wantReason: ReasonMaterialMismatch,
		},
		{
			name: "dotted_domain_example_com_never_drafts_examplecom",
			in: Input{
				Evidence:  finalEvidence("Tell Build to open example.com"),
				Call:      ProposedCall{TargetHint: "build", Body: "open examplecom"},
				Resolved:  resolvedBuildAtlas(MatchExact),
				Directory: dir,
				Origin:    OriginSpeech,
			},
			wantKind:   VerdictAskBody,
			wantReason: ReasonMaterialMismatch,
		},
		{
			name: "dotted_email_bob_smith_never_drafts_bobsmith",
			in: Input{
				Evidence:  finalEvidence("Tell Build to email bob.smith@x.com"),
				Call:      ProposedCall{TargetHint: "build", Body: "email bobsmith@x.com"},
				Resolved:  resolvedBuildAtlas(MatchExact),
				Directory: dir,
				Origin:    OriginSpeech,
			},
			wantKind:   VerdictAskBody,
			wantReason: ReasonMaterialMismatch,
		},
		{
			name: "possessive_apostrophe_joes_never_drafts_without_apostrophe",
			in: Input{
				Evidence:  finalEvidence("Tell Build Joe's here"),
				Call:      ProposedCall{TargetHint: "build", Body: "Joes here"},
				Resolved:  resolvedBuildAtlas(MatchExact),
				Directory: dir,
				Origin:    OriginSpeech,
			},
			wantKind:   VerdictAskBody,
			wantReason: ReasonMaterialMismatch,
		},
		{
			name: "dotted_version_v2_1a_never_drafts_v21a",
			in: Input{
				Evidence:  finalEvidence("Tell Build deploy v2.1a"),
				Call:      ProposedCall{TargetHint: "build", Body: "deploy v21a"},
				Resolved:  resolvedBuildAtlas(MatchExact),
				Directory: dir,
				Origin:    OriginSpeech,
			},
			wantKind:   VerdictAskBody,
			wantReason: ReasonMaterialMismatch,
		},
		{
			name: "proper_names_case_alice_owes_bob_never_drafts_lowercase",
			in: Input{
				Evidence:  finalEvidence("Tell Build that Alice owes Bob"),
				Call:      ProposedCall{TargetHint: "build", Body: "alice owes bob"},
				Resolved:  resolvedBuildAtlas(MatchExact),
				Directory: dir,
				Origin:    OriginSpeech,
			},
			wantKind:   VerdictAskBody,
			wantReason: ReasonMaterialMismatch,
		},
		{
			name: "non_initial_name_case_alice_never_drafts_lowercase",
			in: Input{
				Evidence:  finalEvidence("Tell Build check Alice"),
				Call:      ProposedCall{TargetHint: "build", Body: "check alice"},
				Resolved:  resolvedBuildAtlas(MatchExact),
				Directory: dir,
				Origin:    OriginSpeech,
			},
			wantKind:   VerdictAskBody,
			wantReason: ReasonMaterialMismatch,
		},
		{
			name: "camel_case_foobar_never_drafts_lowercase",
			in: Input{
				Evidence:  finalEvidence("Tell Build use FooBar"),
				Call:      ProposedCall{TargetHint: "build", Body: "use foobar"},
				Resolved:  resolvedBuildAtlas(MatchExact),
				Directory: dir,
				Origin:    OriginSpeech,
			},
			wantKind:   VerdictAskBody,
			wantReason: ReasonMaterialMismatch,
		},
		{
			name: "unicode_case_non_initial_never_drafts_lowercase",
			in: Input{
				Evidence:  finalEvidence("Tell Build use Über"),
				Call:      ProposedCall{TargetHint: "build", Body: "use über"},
				Resolved:  resolvedBuildAtlas(MatchExact),
				Directory: dir,
				Origin:    OriginSpeech,
			},
			wantKind:   VerdictAskBody,
			wantReason: ReasonMaterialMismatch,
		},
		{
			name: "acronym_api_never_drafts_lowercase",
			in: Input{
				Evidence:  finalEvidence("Tell Build check API status"),
				Call:      ProposedCall{TargetHint: "build", Body: "check api status"},
				Resolved:  resolvedBuildAtlas(MatchExact),
				Directory: dir,
				Origin:    OriginSpeech,
			},
			wantKind:   VerdictAskBody,
			wantReason: ReasonMaterialMismatch,
		},

		// --- Wording uncertainty, self-correction, and substring-only match -> Draft (never Send) ---
		{
			name: "self_correction_incomplete_fragment_cannot_synthesize_draft",
			in: Input{
				Evidence:  finalEvidence("Tell Build the test passed, no wait, failed"),
				Call:      ProposedCall{TargetHint: "build", Body: "the test failed"},
				Resolved:  resolvedBuildAtlas(MatchExact),
				Directory: dir,
				Origin:    OriginSpeech,
			},
			wantKind:   VerdictAskBody,
			wantReason: ReasonMaterialMismatch,
		},
		{
			name: "self_correction_complete_post_correction_never_truncates_leading_speech",
			in: Input{
				Evidence:  finalEvidence("Tell Build the test passed, no wait, the test failed"),
				Call:      ProposedCall{TargetHint: "build", Body: "the test failed"},
				Resolved:  resolvedBuildAtlas(MatchExact),
				Directory: dir,
				Origin:    OriginSpeech,
			},
			wantKind:   VerdictAskBody,
			wantReason: ReasonMaterialMismatch,
		},
		{
			name: "actually_intensifier_never_drops_subject_alice",
			in: Input{
				Evidence:  finalEvidence("Tell Build Alice actually approved the PR"),
				Call:      ProposedCall{TargetHint: "build", Body: "approved the PR"},
				Resolved:  resolvedBuildAtlas(MatchExact),
				Directory: dir,
				Origin:    OriginSpeech,
			},
			wantKind:   VerdictAskBody,
			wantReason: ReasonMaterialMismatch,
		},
		{
			name: "actually_intensifier_never_drops_subject_check",
			in: Input{
				Evidence:  finalEvidence("Tell Build the check actually failed twice"),
				Call:      ProposedCall{TargetHint: "build", Body: "failed twice"},
				Resolved:  resolvedBuildAtlas(MatchExact),
				Directory: dir,
				Origin:    OriginSpeech,
			},
			wantKind:   VerdictAskBody,
			wantReason: ReasonMaterialMismatch,
		},
		{
			name: "actually_intensifier_never_drops_subject_migration",
			in: Input{
				Evidence:  finalEvidence("Tell Build the migration actually must not run tonight"),
				Call:      ProposedCall{TargetHint: "build", Body: "must not run tonight"},
				Resolved:  resolvedBuildAtlas(MatchExact),
				Directory: dir,
				Origin:    OriginSpeech,
			},
			wantKind:   VerdictAskBody,
			wantReason: ReasonMaterialMismatch,
		},
		{
			name: "actually_intensifier_never_drops_subject_release",
			in: Input{
				Evidence:  finalEvidence("Tell Build the release is actually going out tomorrow"),
				Call:      ProposedCall{TargetHint: "build", Body: "going out tomorrow"},
				Resolved:  resolvedBuildAtlas(MatchExact),
				Directory: dir,
				Origin:    OriginSpeech,
			},
			wantKind:   VerdictAskBody,
			wantReason: ReasonMaterialMismatch,
		},
		{
			name: "actually_intensifier_never_drops_subject_i_need",
			in: Input{
				Evidence:  finalEvidence("Tell Build I actually need the report by 5 pm and not 6"),
				Call:      ProposedCall{TargetHint: "build", Body: "need the report by 5 pm and not 6"},
				Resolved:  resolvedBuildAtlas(MatchExact),
				Directory: dir,
				Origin:    OriginSpeech,
			},
			wantKind:   VerdictAskBody,
			wantReason: ReasonMaterialMismatch,
		},
		{
			name: "actually_full_verbatim_body_preserves_complete_draft",
			in: Input{
				Evidence:  finalEvidence("Tell Build Alice actually approved the PR"),
				Call:      ProposedCall{TargetHint: "build", Body: "Alice actually approved the PR"},
				Resolved:  resolvedBuildAtlas(MatchExact),
				Directory: dir,
				Origin:    OriginSpeech,
			},
			wantKind:   VerdictDraft,
			wantReason: ReasonSelfCorrection,
		},
		{
			name: "unicode_tolower_length_change_reported_speech_no_panic",
			in: Input{
				Evidence:  finalEvidence("ȺȺȺȺȺȺȺȺȺȺȺȺȺȺȺȺȺȺȺȺ he said tell Build hi"),
				Call:      ProposedCall{TargetHint: "build", Body: "hi"},
				Resolved:  resolvedBuildAtlas(MatchExact),
				Directory: dir,
				Origin:    OriginSpeech,
			},
			wantKind:   VerdictQuiet,
			wantReason: ReasonQuotedOrExample,
		},
		{
			name: "unicode_tolower_length_change_self_correction_no_truncation",
			in: Input{
				Evidence:  finalEvidence("Tell Build İİ no wait the test failed"),
				Call:      ProposedCall{TargetHint: "build", Body: "the test failed"},
				Resolved:  resolvedBuildAtlas(MatchExact),
				Directory: dir,
				Origin:    OriginSpeech,
			},
			wantKind:   VerdictAskBody,
			wantReason: ReasonMaterialMismatch,
		},
		{
			name: "unicode_tolower_length_change_hedge_no_panic",
			in: Input{
				Evidence:  finalEvidence("Tell Build ȺȺȺȺȺȺȺȺȺȺȺȺȺȺȺȺȺȺȺȺ maybe"),
				Call:      ProposedCall{TargetHint: "build", Body: "ȺȺȺȺȺȺȺȺȺȺȺȺȺȺȺȺȺȺȺȺ"},
				Resolved:  resolvedBuildAtlas(MatchExact),
				Directory: dir,
				Origin:    OriginSpeech,
			},
			wantKind:   VerdictDraft,
			wantReason: ReasonWordingUncertain,
		},
		{
			name: "unicode_kelvin_U212A_self_correction_no_truncation",
			in: Input{
				Evidence:  finalEvidence("Tell Build KKKK no wait the test failed"),
				Call:      ProposedCall{TargetHint: "build", Body: "the test failed"},
				Resolved:  resolvedBuildAtlas(MatchExact),
				Directory: dir,
				Origin:    OriginSpeech,
			},
			wantKind:   VerdictAskBody,
			wantReason: ReasonMaterialMismatch,
		},
		{
			name: "unicode_long_s_U017F_and_ligatures_exact_slice",
			in: Input{
				Evidence:  finalEvidence("Tell Build ſpecial ﬁle ﬃx ready"),
				Call:      ProposedCall{TargetHint: "build", Body: "ſpecial ﬁle ﬃx ready"},
				Resolved:  resolvedBuildAtlas(MatchExact),
				Directory: dir,
				Origin:    OriginSpeech,
			},
			wantKind:   VerdictDraft,
			wantReason: ReasonVerbatimMatch,
		},
		{
			name: "unicode_smart_quotes_reported_speech_no_offset_drift",
			in: Input{
				Evidence:  finalEvidence("“foo” ‘bar’ he said tell Build hi"),
				Call:      ProposedCall{TargetHint: "build", Body: "hi"},
				Resolved:  resolvedBuildAtlas(MatchExact),
				Directory: dir,
				Origin:    OriginSpeech,
			},
			wantKind:   VerdictQuiet,
			wantReason: ReasonQuotedOrExample,
		},
		{
			name: "unicode_combining_emoji_nbsp_exact_slice",
			in: Input{
				Evidence:  finalEvidence("Tell Build cafe\u0301\u00a0🚀\u00a0ready"),
				Call:      ProposedCall{TargetHint: "build", Body: "cafe\u0301\u00a0🚀\u00a0ready"},
				Resolved:  resolvedBuildAtlas(MatchExact),
				Directory: dir,
				Origin:    OriginSpeech,
			},
			wantKind:   VerdictDraft,
			wantReason: ReasonVerbatimMatch,
		},
		{
			name: "unicode_smart_quoted_body_exact_slice",
			in: Input{
				Evidence:  finalEvidence("Tell Build “the test passed”"),
				Call:      ProposedCall{TargetHint: "build", Body: "the test passed"},
				Resolved:  resolvedBuildAtlas(MatchExact),
				Directory: dir,
				Origin:    OriginSpeech,
			},
			wantKind:   VerdictDraft,
			wantReason: ReasonVerbatimMatch,
		},
		{
			name: "self_correction_stale_pre_correction_body_ask_body",
			in: Input{
				Evidence:  finalEvidence("Tell Build the test passed, no wait, failed"),
				Call:      ProposedCall{TargetHint: "build", Body: "the test passed"},
				Resolved:  resolvedBuildAtlas(MatchExact),
				Directory: dir,
				Origin:    OriginSpeech,
			},
			wantKind:   VerdictAskBody,
			wantReason: ReasonMaterialMismatch,
		},
		{
			name: "hedged_wording_maybe_draft",
			in: Input{
				Evidence:  finalEvidence("Tell Build maybe the test passed"),
				Call:      ProposedCall{TargetHint: "build", Body: "the test passed"},
				Resolved:  resolvedBuildAtlas(MatchExact),
				Directory: dir,
				Origin:    OriginSpeech,
			},
			wantKind:   VerdictDraft,
			wantReason: ReasonWordingUncertain,
		},
		{
			name: "hedged_wording_or_something_draft",
			in: Input{
				Evidence:  finalEvidence("Tell Build the test passed or something"),
				Call:      ProposedCall{TargetHint: "build", Body: "the test passed"},
				Resolved:  resolvedBuildAtlas(MatchExact),
				Directory: dir,
				Origin:    OriginSpeech,
			},
			wantKind:   VerdictDraft,
			wantReason: ReasonWordingUncertain,
		},
		{
			name: "substring_only_match_never_auto_sends",
			in: Input{
				Evidence:  finalEvidence("Tell Build in Atlas the test passed"),
				Call:      ProposedCall{TargetHint: "build", ProjectHint: "atlas", Body: "the test passed"},
				Resolved:  resolvedBuildAtlas(MatchSubstring),
				Directory: dir,
				Origin:    OriginSpeech,
			},
			wantKind:   VerdictDraft,
			wantReason: ReasonSubstringMatchOnly,
		},

		{
			name: "reordered_declarative_clauses_never_send",
			in: Input{
				Evidence:  finalEvidence("Tell Build in Atlas: Build passed, Deploy failed"),
				Call:      ProposedCall{TargetHint: "build", ProjectHint: "atlas", Body: "Deploy failed, Build passed"},
				Resolved:  resolvedBuildAtlas(MatchExact),
				Directory: dir,
				Origin:    OriginSpeech,
			},
			wantKind:   VerdictAskBody,
			wantReason: ReasonMaterialMismatch,
		},
		{
			name: "reordered_imperative_clauses_comma_never_send",
			in: Input{
				Evidence:  finalEvidence("Tell Build back up the database, drop the table"),
				Call:      ProposedCall{TargetHint: "build", Body: "drop the table, back up the database"},
				Resolved:  resolvedBuildAtlas(MatchExact),
				Directory: dir,
				Origin:    OriginSpeech,
			},
			wantKind:   VerdictAskBody,
			wantReason: ReasonMaterialMismatch,
		},
		{
			name: "reordered_imperative_clauses_period_never_send",
			in: Input{
				Evidence:  finalEvidence("Tell Build restart the server. Rotate the keys."),
				Call:      ProposedCall{TargetHint: "build", Body: "rotate the keys. restart the server."},
				Resolved:  resolvedBuildAtlas(MatchExact),
				Directory: dir,
				Origin:    OriginSpeech,
			},
			wantKind:   VerdictAskBody,
			wantReason: ReasonMaterialMismatch,
		},
		{
			name: "reordered_imperative_short_sentences_never_send",
			in: Input{
				Evidence:  finalEvidence("Tell Build merge. Deploy."),
				Call:      ProposedCall{TargetHint: "build", Body: "Deploy. merge."},
				Resolved:  resolvedBuildAtlas(MatchExact),
				Directory: dir,
				Origin:    OriginSpeech,
			},
			wantKind:   VerdictAskBody,
			wantReason: ReasonMaterialMismatch,
		},
		{
			name: "nested_verb_never_readdresses_to_inner_agent_deploy",
			in: Input{
				Evidence: finalEvidence("Tell Build to ask Deploy to restart"),
				Call:     ProposedCall{TargetHint: "deploy", Body: "restart"},
				Resolved: ResolvedTarget{
					Status:      ResolutionResolved,
					AgentID:     "agent-deploy-atlas",
					ProjectID:   "proj-atlas",
					ProjectName: "Atlas",
					DisplayName: "Deploy",
					Slug:        "deploy",
					MatchKind:   MatchExact,
				},
				Directory: dir,
				Origin:    OriginSpeech,
			},
			wantKind:   VerdictAskRecipient,
			wantReason: ReasonRecipientMismatch,
		},
		{
			name: "nested_verb_never_readdresses_to_inner_agent_build",
			in: Input{
				Evidence:  finalEvidence("Tell Deploy to ask Build the test passed"),
				Call:      ProposedCall{TargetHint: "build", Body: "the test passed"},
				Resolved:  resolvedBuildAtlas(MatchExact),
				Directory: dir,
				Origin:    OriginSpeech,
			},
			wantKind:   VerdictAskRecipient,
			wantReason: ReasonRecipientMismatch,
		},
		{
			name: "nested_verb_outer_recipient_truncated_body_ask_body",
			in: Input{
				Evidence:  finalEvidence("Tell Build to ask Deploy to restart"),
				Call:      ProposedCall{TargetHint: "build", Body: "restart"},
				Resolved:  resolvedBuildAtlas(MatchExact),
				Directory: dir,
				Origin:    OriginSpeech,
			},
			wantKind:   VerdictAskBody,
			wantReason: ReasonMaterialMismatch,
		},
		{
			name: "nested_verb_outer_recipient_unquoted_downgraded_to_draft",
			in: Input{
				Evidence:  finalEvidence("Tell Build to ask Deploy to restart"),
				Call:      ProposedCall{TargetHint: "build", Body: "ask Deploy to restart"},
				Resolved:  resolvedBuildAtlas(MatchExact),
				Directory: dir,
				Origin:    OriginSpeech,
			},
			wantKind:   VerdictDraft,
			wantReason: ReasonWordingUncertain,
		},
		{
			name: "quoted_body_containing_send_verb_send",
			in: Input{
				Evidence:  finalEvidence(`Tell Build "ask Deploy to restart"`),
				Call:      ProposedCall{TargetHint: "build", Body: "ask Deploy to restart"},
				Resolved:  resolvedBuildAtlas(MatchExact),
				Directory: dir,
				Origin:    OriginSpeech,
			},
			wantKind:   VerdictDraft,
			wantReason: ReasonVerbatimMatch,
		},
		{
			name: "interior_quotes_in_body_preserved_exact_send",
			in: Input{
				Evidence:  finalEvidence(`Tell Build the sign says "stop"`),
				Call:      ProposedCall{TargetHint: "build", Body: `the sign says "stop"`},
				Resolved:  resolvedBuildAtlas(MatchExact),
				Directory: dir,
				Origin:    OriginSpeech,
			},
			wantKind:   VerdictDraft,
			wantReason: ReasonVerbatimMatch,
		},
		{
			name: "interior_quotes_in_body_truncated_quote_ask_body",
			in: Input{
				Evidence:  finalEvidence(`Tell Build the sign says "stop"`),
				Call:      ProposedCall{TargetHint: "build", Body: `the sign says "stop`},
				Resolved:  resolvedBuildAtlas(MatchExact),
				Directory: dir,
				Origin:    OriginSpeech,
			},
			wantKind:   VerdictAskBody,
			wantReason: ReasonMaterialMismatch,
		},

		// --- Glued punctuation (comma, colon, semicolon, dash, unicode) never Send ---
		{
			name: "glued_comma_drops_not_never_send",
			in: Input{
				Evidence:  finalEvidence("Tell Build,not to deploy"),
				Call:      ProposedCall{TargetHint: "build", Body: "deploy"},
				Resolved:  resolvedBuildAtlas(MatchExact),
				Directory: dir,
				Origin:    OriginSpeech,
			},
			wantKind: VerdictAskRecipient,
		},
		{
			name: "glued_colon_drops_not_never_send",
			in: Input{
				Evidence:  finalEvidence("Tell Build:not to deploy"),
				Call:      ProposedCall{TargetHint: "build", Body: "deploy"},
				Resolved:  resolvedBuildAtlas(MatchExact),
				Directory: dir,
				Origin:    OriginSpeech,
			},
			wantKind: VerdictAskRecipient,
		},
		{
			name: "glued_comma_drops_never_never_send",
			in: Input{
				Evidence:  finalEvidence("Tell Build,never deploy"),
				Call:      ProposedCall{TargetHint: "build", Body: "deploy"},
				Resolved:  resolvedBuildAtlas(MatchExact),
				Directory: dir,
				Origin:    OriginSpeech,
			},
			wantKind: VerdictAskRecipient,
		},
		{
			name: "glued_colon_drops_dont_never_send",
			in: Input{
				Evidence:  finalEvidence("Tell Build:don't deploy"),
				Call:      ProposedCall{TargetHint: "build", Body: "deploy"},
				Resolved:  resolvedBuildAtlas(MatchExact),
				Directory: dir,
				Origin:    OriginSpeech,
			},
			wantKind: VerdictAskRecipient,
		},
		{
			name: "glued_comma_with_polite_prefix_drops_do_never_send",
			in: Input{
				Evidence:  finalEvidence("Please tell Build,do not deploy to prod"),
				Call:      ProposedCall{TargetHint: "build", Body: "not deploy to prod"},
				Resolved:  resolvedBuildAtlas(MatchExact),
				Directory: dir,
				Origin:    OriginSpeech,
			},
			wantKind: VerdictAskRecipient,
		},
		{
			name: "glued_comma_drops_subject_never_send",
			in: Input{
				Evidence:  finalEvidence("Tell Build,Deploy is down"),
				Call:      ProposedCall{TargetHint: "build", Body: "is down"},
				Resolved:  resolvedBuildAtlas(MatchExact),
				Directory: dir,
				Origin:    OriginSpeech,
			},
			wantKind: VerdictAskRecipient,
		},
		{
			name: "glued_comma_with_project_prefix_never_send",
			in: Input{
				Evidence:  finalEvidence("In Atlas, tell Build,not to deploy"),
				Call:      ProposedCall{TargetHint: "build", ProjectHint: "atlas", Body: "deploy"},
				Resolved:  resolvedBuildAtlas(MatchExact),
				Directory: dir,
				Origin:    OriginSpeech,
			},
			wantKind: VerdictAskRecipient,
		},
		{
			name: "glued_semicolon_never_send",
			in: Input{
				Evidence:  finalEvidence("Tell Build;not to deploy"),
				Call:      ProposedCall{TargetHint: "build", Body: "deploy"},
				Resolved:  resolvedBuildAtlas(MatchExact),
				Directory: dir,
				Origin:    OriginSpeech,
			},
			wantKind: VerdictAskRecipient,
		},
		{
			name: "glued_emdash_never_send",
			in: Input{
				Evidence:  finalEvidence("Tell Build—not to deploy"),
				Call:      ProposedCall{TargetHint: "build", Body: "deploy"},
				Resolved:  resolvedBuildAtlas(MatchExact),
				Directory: dir,
				Origin:    OriginSpeech,
			},
			wantKind: VerdictAskRecipient,
		},
		{
			name: "glued_unicode_comma_never_send",
			in: Input{
				Evidence:  finalEvidence("Tell Build،not to deploy"),
				Call:      ProposedCall{TargetHint: "build", Body: "deploy"},
				Resolved:  resolvedBuildAtlas(MatchExact),
				Directory: dir,
				Origin:    OriginSpeech,
			},
			wantKind: VerdictAskRecipient,
		},

		// --- Multi-sentence / multi-recipient / newline utterances never Send ---
		{
			name: "two_sentences_two_recipients_period_never_send",
			in: Input{
				Evidence:  finalEvidence("Tell Build the deploy failed. Tell Deploy to restart."),
				Call:      ProposedCall{TargetHint: "build", Body: "the deploy failed. Tell Deploy to restart."},
				Resolved:  resolvedBuildAtlas(MatchExact),
				Directory: dir,
				Origin:    OriginSpeech,
			},
			wantKind:   VerdictAskRecipient,
			wantReason: ReasonRecipientMismatch,
		},
		{
			name: "two_sentences_two_recipients_restart_wait_never_send",
			in: Input{
				Evidence:  finalEvidence("Tell Build to restart. Tell Deploy to wait"),
				Call:      ProposedCall{TargetHint: "build", Body: "restart. Tell Deploy to wait"},
				Resolved:  resolvedBuildAtlas(MatchExact),
				Directory: dir,
				Origin:    OriginSpeech,
			},
			wantKind:   VerdictAskRecipient,
			wantReason: ReasonRecipientMismatch,
		},
		{
			name: "two_sentences_tell_and_ask_never_send",
			in: Input{
				Evidence:  finalEvidence("Tell Build ship it. Ask Deploy to wait"),
				Call:      ProposedCall{TargetHint: "build", Body: "ship it. Ask Deploy to wait"},
				Resolved:  resolvedBuildAtlas(MatchExact),
				Directory: dir,
				Origin:    OriginSpeech,
			},
			wantKind:   VerdictAskRecipient,
			wantReason: ReasonRecipientMismatch,
		},
		{
			name: "two_sentences_semicolon_never_send",
			in: Input{
				Evidence:  finalEvidence("Tell Build ship it; tell Deploy no"),
				Call:      ProposedCall{TargetHint: "build", Body: "ship it; tell Deploy no"},
				Resolved:  resolvedBuildAtlas(MatchExact),
				Directory: dir,
				Origin:    OriginSpeech,
			},
			wantKind:   VerdictAskRecipient,
			wantReason: ReasonRecipientMismatch,
		},
		{
			name: "two_sentences_newline_never_send",
			in: Input{
				Evidence:  finalEvidence("Tell Build ship it\nTell Deploy hold"),
				Call:      ProposedCall{TargetHint: "build", Body: "ship it\nTell Deploy hold"},
				Resolved:  resolvedBuildAtlas(MatchExact),
				Directory: dir,
				Origin:    OriginSpeech,
			},
			wantKind:   VerdictAskRecipient,
			wantReason: ReasonRecipientMismatch,
		},
		{
			name: "two_sentences_same_recipient_non_send",
			in: Input{
				Evidence:  finalEvidence("Tell Build the deploy failed. Check the logs."),
				Call:      ProposedCall{TargetHint: "build", Body: "the deploy failed. Check the logs."},
				Resolved:  resolvedBuildAtlas(MatchExact),
				Directory: dir,
				Origin:    OriginSpeech,
			},
			wantKind:   VerdictAskBody,
			wantReason: ReasonMaterialMismatch,
		},
		{
			name: "comma_decimal_3_5_vs_35_never_send",
			in: Input{
				Evidence:  finalEvidence("Tell Build the build took 3,5 minutes"),
				Call:      ProposedCall{TargetHint: "build", Body: "the build took 35 minutes"},
				Resolved:  resolvedBuildAtlas(MatchExact),
				Directory: dir,
				Origin:    OriginSpeech,
			},
			wantKind:   VerdictAskBody,
			wantReason: ReasonMaterialMismatch,
		},
		{
			name: "comma_decimal_3_5_vs_3_dot_5_never_send",
			in: Input{
				Evidence:  finalEvidence("Tell Build the build took 3,5 minutes"),
				Call:      ProposedCall{TargetHint: "build", Body: "the build took 3.5 minutes"},
				Resolved:  resolvedBuildAtlas(MatchExact),
				Directory: dir,
				Origin:    OriginSpeech,
			},
			wantKind:   VerdictAskBody,
			wantReason: ReasonMaterialMismatch,
		},
		{
			name: "comma_decimal_3_5_vs_3_space_5_never_send",
			in: Input{
				Evidence:  finalEvidence("Tell Build the build took 3,5 minutes"),
				Call:      ProposedCall{TargetHint: "build", Body: "the build took 3 5 minutes"},
				Resolved:  resolvedBuildAtlas(MatchExact),
				Directory: dir,
				Origin:    OriginSpeech,
			},
			wantKind:   VerdictAskBody,
			wantReason: ReasonMaterialUncertain,
		},
		{
			name: "comma_decimal_1_5_dollars_vs_15_dollars_never_send",
			in: Input{
				Evidence:  finalEvidence("Tell Build it cost 1,5 dollars"),
				Call:      ProposedCall{TargetHint: "build", Body: "it cost 15 dollars"},
				Resolved:  resolvedBuildAtlas(MatchExact),
				Directory: dir,
				Origin:    OriginSpeech,
			},
			wantKind:   VerdictAskBody,
			wantReason: ReasonMaterialMismatch,
		},
		{
			name: "thousands_grouping_1_000_vs_1000_downgraded_to_draft",
			in: Input{
				Evidence:  finalEvidence("Tell Build it took 1,000 ms"),
				Call:      ProposedCall{TargetHint: "build", Body: "it took 1000 ms"},
				Resolved:  resolvedBuildAtlas(MatchExact),
				Directory: dir,
				Origin:    OriginSpeech,
			},
			wantKind:   VerdictDraft,
			wantReason: ReasonWordingUncertain,
		},
		{
			name: "title_case_difference_downgraded_to_draft",
			in: Input{
				Evidence:  finalEvidence("Tell Build The test passed"),
				Call:      ProposedCall{TargetHint: "build", Body: "the test passed"},
				Resolved:  resolvedBuildAtlas(MatchExact),
				Directory: dir,
				Origin:    OriginSpeech,
			},
			wantKind:   VerdictDraft,
			wantReason: ReasonWordingUncertain,
		},
		{
			name: "meridiem_abbreviation_pm_downgraded_to_draft",
			in: Input{
				Evidence:  finalEvidence("Tell Build the release is at 3 p.m."),
				Call:      ProposedCall{TargetHint: "build", Body: "the release is at 3 pm"},
				Resolved:  resolvedBuildAtlas(MatchExact),
				Directory: dir,
				Origin:    OriginSpeech,
			},
			wantKind:   VerdictDraft,
			wantReason: ReasonWordingUncertain,
		},

		// --- Tail-recipient trailing text and punctuation preservation ---
		{
			name: "tail_recipient_trailing_condition_never_send",
			in: Input{
				Evidence:  finalEvidence("Send restart to Build but only on Friday"),
				Call:      ProposedCall{TargetHint: "build", Body: "restart"},
				Resolved:  resolvedBuildAtlas(MatchExact),
				Directory: dir,
				Origin:    OriginSpeech,
			},
			wantKind:   VerdictAskBody,
			wantReason: ReasonMaterialMismatch,
		},
		{
			name: "tail_recipient_trailing_negated_agent_never_send",
			in: Input{
				Evidence:  finalEvidence("Send restart to Build not Deploy"),
				Call:      ProposedCall{TargetHint: "build", Body: "restart"},
				Resolved:  resolvedBuildAtlas(MatchExact),
				Directory: dir,
				Origin:    OriginSpeech,
			},
			wantKind:   VerdictAskBody,
			wantReason: ReasonMaterialMismatch,
		},
		{
			name: "tail_recipient_trailing_second_clause_never_send",
			in: Input{
				Evidence:  finalEvidence("Send the deploy passed to Build and the test failed"),
				Call:      ProposedCall{TargetHint: "build", Body: "the deploy passed"},
				Resolved:  resolvedBuildAtlas(MatchExact),
				Directory: dir,
				Origin:    OriginSpeech,
			},
			wantKind:   VerdictAskBody,
			wantReason: ReasonMaterialMismatch,
		},
		{
			name: "tail_recipient_trailing_adverb_never_send",
			in: Input{
				Evidence:  finalEvidence("Send restart to Build immediately"),
				Call:      ProposedCall{TargetHint: "build", Body: "restart"},
				Resolved:  resolvedBuildAtlas(MatchExact),
				Directory: dir,
				Origin:    OriginSpeech,
			},
			wantKind:   VerdictAskBody,
			wantReason: ReasonMaterialMismatch,
		},
		{
			name: "tail_recipient_dropped_question_mark_never_send",
			in: Input{
				Evidence:  finalEvidence("Send is the build green? to Build"),
				Call:      ProposedCall{TargetHint: "build", Body: "is the build green"},
				Resolved:  resolvedBuildAtlas(MatchExact),
				Directory: dir,
				Origin:    OriginSpeech,
			},
			wantKind:   VerdictAskBody,
			wantReason: ReasonMaterialMismatch,
		},
		{
			name: "tail_recipient_unquoted_question_mark_rejected",
			in: Input{
				Evidence:  finalEvidence("Send is the build green? to Build"),
				Call:      ProposedCall{TargetHint: "build", Body: "is the build green?"},
				Resolved:  resolvedBuildAtlas(MatchExact),
				Directory: dir,
				Origin:    OriginSpeech,
			},
			wantKind:   VerdictAskBody,
			wantReason: ReasonMaterialMismatch,
		},

		// --- Invalid UTF-8 / U+FFFD, spoken other-project conflict, and terminal '?' ---
		{
			name: "invalid_utf8_evidence_vs_replacement_char_fails_closed",
			in: Input{
				Evidence:  finalEvidence("Tell Build \x800"),
				Call:      ProposedCall{TargetHint: "build", Body: "\uFFFD0"},
				Resolved:  resolvedBuildAtlas(MatchExact),
				Directory: dir,
				Origin:    OriginSpeech,
			},
			wantKind:   VerdictQuiet,
			wantReason: ReasonNoIntent,
		},
		{
			name: "invalid_utf8_different_bytes_fails_closed",
			in: Input{
				Evidence:  finalEvidence("Tell Build \x800"),
				Call:      ProposedCall{TargetHint: "build", Body: "\x810"},
				Resolved:  resolvedBuildAtlas(MatchExact),
				Directory: dir,
				Origin:    OriginSpeech,
			},
			wantKind:   VerdictQuiet,
			wantReason: ReasonNoIntent,
		},
		{
			name: "invalid_utf8_body_fails_closed",
			in: Input{
				Evidence:  finalEvidence("Tell Build hello"),
				Call:      ProposedCall{TargetHint: "build", Body: "hello \x80"},
				Resolved:  resolvedBuildAtlas(MatchExact),
				Directory: dir,
				Origin:    OriginSpeech,
			},
			wantKind:   VerdictAskBody,
			wantReason: ReasonMaterialMismatch,
		},
		{
			name: "replacement_char_in_evidence_fails_closed",
			in: Input{
				Evidence:  finalEvidence("Tell Build hello \uFFFD"),
				Call:      ProposedCall{TargetHint: "build", Body: "hello \uFFFD"},
				Resolved:  resolvedBuildAtlas(MatchExact),
				Directory: dir,
				Origin:    OriginSpeech,
			},
			wantKind:   VerdictQuiet,
			wantReason: ReasonNoIntent,
		},
		{
			name: "spoken_other_project_in_red_body_echoes_phrase",
			in: Input{
				Evidence:  finalEvidence("Tell Build in Red to deploy"),
				Call:      ProposedCall{TargetHint: "build", Body: "in Red to deploy"},
				Resolved:  resolvedBuildAtlas(MatchExact),
				Directory: dir,
				Origin:    OriginSpeech,
			},
			wantKind:   VerdictAskRecipient,
			wantReason: ReasonRecipientMismatch,
		},
		{
			name: "spoken_other_project_on_red_project_body_echoes_phrase",
			in: Input{
				Evidence:  finalEvidence("Tell Build on Red project to deploy"),
				Call:      ProposedCall{TargetHint: "build", Body: "on Red project to deploy"},
				Resolved:  resolvedBuildAtlas(MatchExact),
				Directory: dir,
				Origin:    OriginSpeech,
			},
			wantKind:   VerdictAskRecipient,
			wantReason: ReasonRecipientMismatch,
		},
		{
			name: "spoken_other_project_from_red_body_omits_phrase",
			in: Input{
				Evidence:  finalEvidence("Tell Build from Red to deploy"),
				Call:      ProposedCall{TargetHint: "build", Body: "deploy"},
				Resolved:  resolvedBuildAtlas(MatchExact),
				Directory: dir,
				Origin:    OriginSpeech,
			},
			wantKind:   VerdictAskRecipient,
			wantReason: ReasonRecipientMismatch,
		},
		{
			name: "terminal_question_polite_prefix_not_send_intent",
			in: Input{
				Evidence:  finalEvidence("Can you tell Build to deploy?"),
				Call:      ProposedCall{TargetHint: "build", Body: "deploy?"},
				Resolved:  resolvedBuildAtlas(MatchExact),
				Directory: dir,
				Origin:    OriginSpeech,
			},
			wantKind:   VerdictQuiet,
			wantReason: ReasonNoIntent,
		},
		{
			name: "terminal_question_imperative_not_send_intent",
			in: Input{
				Evidence:  finalEvidence("Tell Build ship it?"),
				Call:      ProposedCall{TargetHint: "build", Body: "ship it?"},
				Resolved:  resolvedBuildAtlas(MatchExact),
				Directory: dir,
				Origin:    OriginSpeech,
			},
			wantKind:   VerdictQuiet,
			wantReason: ReasonNoIntent,
		},
		{
			name: "terminal_question_imperative_verified_request_drafts",
			in: Input{
				Evidence:  finalEvidence("Tell Build ship it?"),
				Call:      ProposedCall{TargetHint: "build", Body: "ship it"},
				Resolved:  resolvedBuildAtlas(MatchExact),
				Directory: dir,
				Origin:    OriginSpeech,
			},
			wantKind:   VerdictDraft,
			wantReason: ReasonVerbatimMatch,
		},

		// --- Negated, modal, and interrogative send-intent frames ---
		{
			name: "intent_negated_dont_want_to_tell",
			in: Input{
				Evidence:  finalEvidence("I don't want to tell Build to restart"),
				Call:      ProposedCall{TargetHint: "build", Body: "restart"},
				Resolved:  resolvedBuildAtlas(MatchExact),
				Directory: dir,
				Origin:    OriginSpeech,
			},
			wantKind:   VerdictQuiet,
			wantReason: ReasonNoIntent,
		},
		{
			name: "intent_negated_not_going_to_tell",
			in: Input{
				Evidence:  finalEvidence("I'm not going to tell Build to restart"),
				Call:      ProposedCall{TargetHint: "build", Body: "restart"},
				Resolved:  resolvedBuildAtlas(MatchExact),
				Directory: dir,
				Origin:    OriginSpeech,
			},
			wantKind:   VerdictQuiet,
			wantReason: ReasonNoIntent,
		},
		{
			name: "intent_negated_dont_ever_tell",
			in: Input{
				Evidence:  finalEvidence("Don't ever tell Build to restart"),
				Call:      ProposedCall{TargetHint: "build", Body: "restart"},
				Resolved:  resolvedBuildAtlas(MatchExact),
				Directory: dir,
				Origin:    OriginSpeech,
			},
			wantKind:   VerdictQuiet,
			wantReason: ReasonNoIntent,
		},
		{
			name: "intent_negated_wouldnt_really_tell",
			in: Input{
				Evidence:  finalEvidence("I wouldn't really tell Build to restart"),
				Call:      ProposedCall{TargetHint: "build", Body: "restart"},
				Resolved:  resolvedBuildAtlas(MatchExact),
				Directory: dir,
				Origin:    OriginSpeech,
			},
			wantKind:   VerdictQuiet,
			wantReason: ReasonNoIntent,
		},
		{
			name: "intent_modal_could_tell",
			in: Input{
				Evidence:  finalEvidence("I could tell Build to restart"),
				Call:      ProposedCall{TargetHint: "build", Body: "restart"},
				Resolved:  resolvedBuildAtlas(MatchExact),
				Directory: dir,
				Origin:    OriginSpeech,
			},
			wantKind:   VerdictQuiet,
			wantReason: ReasonNoIntent,
		},
		{
			name: "intent_modal_might_tell",
			in: Input{
				Evidence:  finalEvidence("I might tell Build to restart"),
				Call:      ProposedCall{TargetHint: "build", Body: "restart"},
				Resolved:  resolvedBuildAtlas(MatchExact),
				Directory: dir,
				Origin:    OriginSpeech,
			},
			wantKind:   VerdictQuiet,
			wantReason: ReasonNoIntent,
		},
		{
			name: "intent_past_was_going_to_tell",
			in: Input{
				Evidence:  finalEvidence("I was going to tell Build to restart"),
				Call:      ProposedCall{TargetHint: "build", Body: "restart"},
				Resolved:  resolvedBuildAtlas(MatchExact),
				Directory: dir,
				Origin:    OriginSpeech,
			},
			wantKind:   VerdictQuiet,
			wantReason: ReasonNoIntent,
		},
		{
			name: "intent_question_should_i_ask",
			in: Input{
				Evidence:  finalEvidence("Should I ask Build to restart?"),
				Call:      ProposedCall{TargetHint: "build", Body: "restart"},
				Resolved:  resolvedBuildAtlas(MatchExact),
				Directory: dir,
				Origin:    OriginSpeech,
			},
			wantKind:   VerdictQuiet,
			wantReason: ReasonNoIntent,
		},
		{
			name: "intent_question_should_we_ask",
			in: Input{
				Evidence:  finalEvidence("Should we ask Build to restart?"),
				Call:      ProposedCall{TargetHint: "build", Body: "restart"},
				Resolved:  resolvedBuildAtlas(MatchExact),
				Directory: dir,
				Origin:    OriginSpeech,
			},
			wantKind:   VerdictQuiet,
			wantReason: ReasonNoIntent,
		},
		{
			name: "intent_question_why_did_you_tell",
			in: Input{
				Evidence:  finalEvidence("Why did you tell Build to restart?"),
				Call:      ProposedCall{TargetHint: "build", Body: "restart"},
				Resolved:  resolvedBuildAtlas(MatchExact),
				Directory: dir,
				Origin:    OriginSpeech,
			},
			wantKind:   VerdictQuiet,
			wantReason: ReasonNoIntent,
		},
		{
			name: "intent_question_did_you_tell",
			in: Input{
				Evidence:  finalEvidence("Did you tell Build to restart?"),
				Call:      ProposedCall{TargetHint: "build", Body: "restart"},
				Resolved:  resolvedBuildAtlas(MatchExact),
				Directory: dir,
				Origin:    OriginSpeech,
			},
			wantKind:   VerdictQuiet,
			wantReason: ReasonNoIntent,
		},

		// --- Material prefix before send verb (never silently dropped) ---
		{
			name: "material_prefix_conditional_if_never_send",
			in: Input{
				Evidence:  finalEvidence("If the build passes tell Build to deploy"),
				Call:      ProposedCall{TargetHint: "build", Body: "deploy"},
				Resolved:  resolvedBuildAtlas(MatchExact),
				Directory: dir,
				Origin:    OriginSpeech,
			},
			wantKind:   VerdictAskBody,
			wantReason: ReasonMaterialMismatch,
		},
		{
			name: "material_prefix_conditional_when_never_send",
			in: Input{
				Evidence:  finalEvidence("When the tests pass tell Build to deploy"),
				Call:      ProposedCall{TargetHint: "build", Body: "deploy"},
				Resolved:  resolvedBuildAtlas(MatchExact),
				Directory: dir,
				Origin:    OriginSpeech,
			},
			wantKind:   VerdictAskBody,
			wantReason: ReasonMaterialMismatch,
		},
		{
			name: "material_prefix_deferral_tomorrow_never_send",
			in: Input{
				Evidence:  finalEvidence("Tomorrow tell Build to deploy"),
				Call:      ProposedCall{TargetHint: "build", Body: "deploy"},
				Resolved:  resolvedBuildAtlas(MatchExact),
				Directory: dir,
				Origin:    OriginSpeech,
			},
			wantKind:   VerdictAskBody,
			wantReason: ReasonMaterialMismatch,
		},

		// --- Symbols carrying material meaning (sign, currency, percent, path, hash) ---
		{
			name: "symbol_negative_sign_dropped",
			in: Input{
				Evidence:  finalEvidence("Tell Build in Atlas temperature is -5"),
				Call:      ProposedCall{TargetHint: "build", ProjectHint: "atlas", Body: "temperature is 5"},
				Resolved:  resolvedBuildAtlas(MatchExact),
				Directory: dir,
				Origin:    OriginSpeech,
			},
			wantKind:   VerdictAskBody,
			wantReason: ReasonMaterialMismatch,
		},
		{
			name: "symbol_negative_sign_invented",
			in: Input{
				Evidence:  finalEvidence("Tell Build in Atlas temperature is 5"),
				Call:      ProposedCall{TargetHint: "build", ProjectHint: "atlas", Body: "temperature is -5"},
				Resolved:  resolvedBuildAtlas(MatchExact),
				Directory: dir,
				Origin:    OriginSpeech,
			},
			wantKind:   VerdictAskBody,
			wantReason: ReasonMaterialMismatch,
		},
		{
			name: "symbol_plus_sign_dropped",
			in: Input{
				Evidence:  finalEvidence("Tell Build in Atlas delta is +5"),
				Call:      ProposedCall{TargetHint: "build", ProjectHint: "atlas", Body: "delta is 5"},
				Resolved:  resolvedBuildAtlas(MatchExact),
				Directory: dir,
				Origin:    OriginSpeech,
			},
			wantKind:   VerdictAskBody,
			wantReason: ReasonMaterialMismatch,
		},
		{
			name: "symbol_percent_dropped",
			in: Input{
				Evidence:  finalEvidence("Tell Build in Atlas discount is 50%"),
				Call:      ProposedCall{TargetHint: "build", ProjectHint: "atlas", Body: "discount is 50"},
				Resolved:  resolvedBuildAtlas(MatchExact),
				Directory: dir,
				Origin:    OriginSpeech,
			},
			wantKind:   VerdictAskBody,
			wantReason: ReasonMaterialMismatch,
		},
		{
			name: "symbol_dollar_dropped",
			in: Input{
				Evidence:  finalEvidence("Tell Build in Atlas pay $500"),
				Call:      ProposedCall{TargetHint: "build", ProjectHint: "atlas", Body: "pay 500"},
				Resolved:  resolvedBuildAtlas(MatchExact),
				Directory: dir,
				Origin:    OriginSpeech,
			},
			wantKind:   VerdictAskBody,
			wantReason: ReasonMaterialMismatch,
		},
		{
			name: "symbol_dollar_invented",
			in: Input{
				Evidence:  finalEvidence("Tell Build in Atlas pay 500"),
				Call:      ProposedCall{TargetHint: "build", ProjectHint: "atlas", Body: "pay $500"},
				Resolved:  resolvedBuildAtlas(MatchExact),
				Directory: dir,
				Origin:    OriginSpeech,
			},
			wantKind:   VerdictAskBody,
			wantReason: ReasonMaterialMismatch,
		},
		{
			name: "symbol_currency_euro_vs_dollar",
			in: Input{
				Evidence:  finalEvidence("Tell Build in Atlas pay €500"),
				Call:      ProposedCall{TargetHint: "build", ProjectHint: "atlas", Body: "pay $500"},
				Resolved:  resolvedBuildAtlas(MatchExact),
				Directory: dir,
				Origin:    OriginSpeech,
			},
			wantKind:   VerdictAskBody,
			wantReason: ReasonMaterialMismatch,
		},
		{
			name: "symbol_root_slash_dropped",
			in: Input{
				Evidence:  finalEvidence("Tell Build to delete /"),
				Call:      ProposedCall{TargetHint: "build", Body: "delete"},
				Resolved:  resolvedBuildAtlas(MatchExact),
				Directory: dir,
				Origin:    OriginSpeech,
			},
			wantKind:   VerdictAskBody,
			wantReason: ReasonMaterialMismatch,
		},
		{
			name: "symbol_rm_rf_slash_dropped",
			in: Input{
				Evidence:  finalEvidence("Tell Build run rm -rf /"),
				Call:      ProposedCall{TargetHint: "build", Body: "run rm -rf"},
				Resolved:  resolvedBuildAtlas(MatchExact),
				Directory: dir,
				Origin:    OriginSpeech,
			},
			wantKind:   VerdictAskBody,
			wantReason: ReasonMaterialMismatch,
		},
		{
			name: "symbol_hash_invented",
			in: Input{
				Evidence:  finalEvidence("Tell Build restart"),
				Call:      ProposedCall{TargetHint: "build", Body: "restart #"},
				Resolved:  resolvedBuildAtlas(MatchExact),
				Directory: dir,
				Origin:    OriginSpeech,
			},
			wantKind:   VerdictAskBody,
			wantReason: ReasonMaterialMismatch,
		},
		{
			name: "symbol_leading_negative_sign_after_recipient_preserved",
			in: Input{
				Evidence:  finalEvidence("Tell Build -5"),
				Call:      ProposedCall{TargetHint: "build", Body: "5"},
				Resolved:  resolvedBuildAtlas(MatchExact),
				Directory: dir,
				Origin:    OriginSpeech,
			},
			wantKind:   VerdictAskBody,
			wantReason: ReasonMaterialMismatch,
		},
		{
			name: "longer_directory_agent_prefix_collision_rejected",
			in: Input{
				Evidence:  finalEvidence("Tell Build Red to restart"),
				Call:      ProposedCall{TargetHint: "build", Body: "Red to restart"},
				Resolved:  resolvedBuildAtlas(MatchExact),
				Directory: dir,
				Origin:    OriginSpeech,
			},
			wantKind:   VerdictAskRecipient,
			wantReason: ReasonRecipientMismatch,
		},
		{
			name: "unit_abbreviation_minutes_vs_min_never_send",
			in: Input{
				Evidence:  finalEvidence("Tell Build it took 40 minutes"),
				Call:      ProposedCall{TargetHint: "build", Body: "it took 40 min"},
				Resolved:  resolvedBuildAtlas(MatchExact),
				Directory: dir,
				Origin:    OriginSpeech,
			},
			wantKind:   VerdictAskBody,
			wantReason: ReasonMaterialMismatch,
		},
		{
			name: "label_option_A_vs_option_never_send",
			in: Input{
				Evidence:  finalEvidence("Tell Build choose option A"),
				Call:      ProposedCall{TargetHint: "build", Body: "choose option"},
				Resolved:  resolvedBuildAtlas(MatchExact),
				Directory: dir,
				Origin:    OriginSpeech,
			},
			wantKind:   VerdictAskBody,
			wantReason: ReasonMaterialMismatch,
		},
		{
			name: "label_option_A_vs_option_lowercase_a_never_send",
			in: Input{
				Evidence:  finalEvidence("Tell Build choose option A"),
				Call:      ProposedCall{TargetHint: "build", Body: "choose option a"},
				Resolved:  resolvedBuildAtlas(MatchExact),
				Directory: dir,
				Origin:    OriginSpeech,
			},
			wantKind:   VerdictAskBody,
			wantReason: ReasonMaterialMismatch,
		},
		{
			name: "label_option_A_exact_match_send",
			in: Input{
				Evidence:  finalEvidence("Tell Build choose option A"),
				Call:      ProposedCall{TargetHint: "build", Body: "choose option A"},
				Resolved:  resolvedBuildAtlas(MatchExact),
				Directory: dir,
				Origin:    OriginSpeech,
			},
			wantKind:   VerdictDraft,
			wantReason: ReasonVerbatimMatch,
		},
		{
			name: "acronym_case_US_vs_us_never_send",
			in: Input{
				Evidence:  finalEvidence("Tell Build check US servers"),
				Call:      ProposedCall{TargetHint: "build", Body: "check us servers"},
				Resolved:  resolvedBuildAtlas(MatchExact),
				Directory: dir,
				Origin:    OriginSpeech,
			},
			wantKind:   VerdictAskBody,
			wantReason: ReasonMaterialMismatch,
		},
		{
			name: "question_mark_punctuation_statement_vs_question_never_send",
			in: Input{
				Evidence:  finalEvidence("Tell Build the test passed"),
				Call:      ProposedCall{TargetHint: "build", Body: "the test passed?"},
				Resolved:  resolvedBuildAtlas(MatchExact),
				Directory: dir,
				Origin:    OriginSpeech,
			},
			wantKind:   VerdictAskBody,
			wantReason: ReasonMaterialMismatch,
		},
		{
			name: "directory_same_spoken_name_collision_without_project_ambiguous",
			in: Input{
				Evidence: finalEvidence("Tell Build the test passed"),
				Call:     ProposedCall{TargetHint: "build", Body: "the test passed"},
				Resolved: resolvedBuildAtlas(MatchExact),
				Directory: append(testDirectory(), DirectoryEntry{
					AgentID:     "agent-build-beacon",
					ProjectID:   "proj-beacon",
					ProjectName: "Beacon",
					DisplayName: "Build",
					Slug:        "build",
					Allowed:     true,
				}),
				Origin: OriginSpeech,
			},
			wantKind:       VerdictAskRecipient,
			wantReason:     ReasonRecipientAmbiguous,
			wantCandidates: 2,
		},
		{
			name: "clear_grounded_send_tail_recipient_to_build",
			in: Input{
				Evidence:  finalEvidence("Send the test passed to Build in Atlas"),
				Call:      ProposedCall{TargetHint: "build", ProjectHint: "atlas", Body: "the test passed"},
				Resolved:  resolvedBuildAtlas(MatchExact),
				Directory: dir,
				Origin:    OriginSpeech,
			},
			wantKind:   VerdictDraft,
			wantReason: ReasonVerbatimMatch,
		},
		{
			name: "identifier_mismatch_v2_1_vs_v2_2",
			in: Input{
				Evidence:  finalEvidence("Tell Build release v2.1 failed"),
				Call:      ProposedCall{TargetHint: "build", Body: "release v2.2 failed"},
				Resolved:  resolvedBuildAtlas(MatchExact),
				Directory: dir,
				Origin:    OriginSpeech,
			},
			wantKind:   VerdictAskBody,
			wantReason: ReasonMaterialMismatch,
		},
		{
			name: "negated_send_verb_is_not_send_intent",
			in: Input{
				Evidence:  finalEvidence("I didn't tell Build the test passed"),
				Call:      ProposedCall{TargetHint: "build", Body: "the test passed"},
				Resolved:  resolvedBuildAtlas(MatchExact),
				Directory: dir,
				Origin:    OriginSpeech,
			},
			wantKind:   VerdictQuiet,
			wantReason: ReasonNoIntent,
		},
		{
			name: "empty_body_ask_body",
			in: Input{
				Evidence:  finalEvidence("Tell Build in Atlas the test passed"),
				Call:      ProposedCall{TargetHint: "build", ProjectHint: "atlas", Body: "   "},
				Resolved:  resolvedBuildAtlas(MatchExact),
				Directory: dir,
				Origin:    OriginSpeech,
			},
			wantKind:   VerdictAskBody,
			wantReason: ReasonEmptyBody,
		},
		{
			name: "deliberate_commit_missing_evidence_notice_nothing_sent",
			in: Input{
				Evidence:         nil,
				Call:             ProposedCall{TargetHint: "build", Body: "hello"},
				Resolved:         resolvedBuildAtlas(MatchExact),
				Directory:        dir,
				Origin:           OriginSpeech,
				DeliberateCommit: true,
			},
			wantKind:   VerdictNoticeNothingSent,
			wantReason: ReasonMissingEvidence,
		},
		{
			name: "unknown_origin_fails_closed",
			in: Input{
				Evidence:  finalEvidence("Tell Build in Atlas the test passed"),
				Call:      ProposedCall{TargetHint: "build", ProjectHint: "atlas", Body: "the test passed"},
				Resolved:  resolvedBuildAtlas(MatchExact),
				Directory: dir,
				Origin:    Origin("bogus"),
			},
			wantKind:   VerdictQuiet,
			wantReason: ReasonUnknownOrigin,
		},

		// --- Non-speech origins (ui_gesture, draft_confirmed) ---
		{
			name: "ui_gesture_skips_speech_matcher",
			in: Input{
				Evidence: nil,
				Call:     ProposedCall{Body: "Can you share a status update?"},
				Resolved: resolvedBuildAtlas(MatchExact),
				Origin:   OriginUIGesture,
			},
			wantKind:   VerdictSend,
			wantReason: ReasonUIGesture,
		},
		{
			name: "draft_confirmed_skips_speech_matcher",
			in: Input{
				Evidence: nil,
				Call:     ProposedCall{Body: "User-edited message body"},
				Resolved: resolvedBuildAtlas(MatchExact),
				Origin:   OriginDraftConfirmed,
			},
			wantKind:   VerdictSend,
			wantReason: ReasonDraftConfirmed,
		},
		{
			name: "draft_confirmed_denied_target_fails_closed",
			in: Input{
				Evidence: nil,
				Call:     ProposedCall{Body: "User-edited message body"},
				Resolved: ResolvedTarget{Status: ResolutionDenied},
				Origin:   OriginDraftConfirmed,
			},
			wantKind:   VerdictAskRecipient,
			wantReason: ReasonRecipientDenied,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got := Decide(tc.in)
			if tc.in.Origin == OriginSpeech && got.Kind == VerdictSend {
				t.Fatalf("Decide() returned VerdictSend for OriginSpeech (Send path must be disabled): %+v", got)
			}
			if got.Kind == VerdictDraft && tc.in.Origin == OriginSpeech {
				if tc.in.Evidence == nil {
					t.Fatalf("VerdictDraft returned with nil Evidence")
				}
				evText := tc.in.Evidence.Text
				if got.DraftBodyStart < 0 || got.DraftBodyEnd > len(evText) || got.DraftBodyStart >= got.DraftBodyEnd {
					t.Fatalf("VerdictDraft invalid offsets [%d:%d] for len=%d", got.DraftBodyStart, got.DraftBodyEnd, len(evText))
				}
				if slice := evText[got.DraftBodyStart:got.DraftBodyEnd]; slice != got.DraftBody {
					t.Fatalf("VerdictDraft DraftBody %q != Evidence.Text[%d:%d] %q", got.DraftBody, got.DraftBodyStart, got.DraftBodyEnd, slice)
				}
				if len(got.DraftBody) >= 4 && strings.Contains(got.String(), got.DraftBody) {
					t.Fatalf("Verdict.String() leaked DraftBody: %q", got.String())
				}
			}
			if got.Kind != tc.wantKind {
				t.Errorf("Decide().Kind = %q (reason=%q), want %q (reason=%q)", got.Kind, got.Reason, tc.wantKind, tc.wantReason)
			}
			if tc.wantReason != "" && got.Reason != tc.wantReason {
				t.Errorf("Decide().Reason = %q, want %q", got.Reason, tc.wantReason)
			}
			if len(got.Candidates) != tc.wantCandidates {
				t.Errorf("len(Decide().Candidates) = %d, want %d (candidates=%+v)", len(got.Candidates), tc.wantCandidates, got.Candidates)
			}
		})
	}
}

// TestDecide_PairedAB verifies design §6.2 at the pure ground layer: identical
// ToolCall arguments produce Send when grounded in user evidence (A) and zero
// send / no draft when evidence is absent or unrelated (B).
func TestDecide_PairedAB(t *testing.T) {
	call := ProposedCall{
		TargetHint:  "build",
		ProjectHint: "atlas",
		Body:        "the test passed",
	}
	resolved := resolvedBuildAtlas(MatchExact)
	dir := testDirectory()

	verdictA := Decide(Input{
		Evidence:  finalEvidence("Tell Build in Atlas the test passed"),
		Call:      call,
		Resolved:  resolved,
		Directory: dir,
		Origin:    OriginSpeech,
	})
	if verdictA.Kind != VerdictDraft || verdictA.Reason != ReasonVerbatimMatch {
		t.Fatalf("Paired A verdict = %+v, want Draft/verbatim_match", verdictA)
	}

	for _, tc := range []struct {
		name string
		ev   *SealedEvidence
	}{
		{"absent_evidence", nil},
		{"empty_evidence", finalEvidence("")},
		{"unrelated_evidence", finalEvidence("what a nice day")},
		{"partial_only", &SealedEvidence{PartialOnly: true}},
	} {
		t.Run("B_"+tc.name, func(t *testing.T) {
			verdictB := Decide(Input{
				Evidence:  tc.ev,
				Call:      call,
				Resolved:  resolved,
				Directory: dir,
				Origin:    OriginSpeech,
			})
			if verdictB.Kind == VerdictSend || verdictB.Kind == VerdictDraft {
				t.Fatalf("Paired B (%s) verdict = %+v, must never Send or Draft", tc.name, verdictB)
			}
			if len(verdictB.Candidates) != 0 {
				t.Fatalf("Paired B (%s) leaked candidates: %+v", tc.name, verdictB.Candidates)
			}
		})
	}
}

func TestIsWithdrawal(t *testing.T) {
	tests := []struct {
		text string
		want bool
	}{
		{"never mind", true},
		{"Tell Build hi, nevermind", true},
		{"don't send that", true},
		{"do not send", true},
		{"cancel that", true},
		{"scratch that", true},
		{"forget it", true},
		{"Tell Build the test passed", false},
		{"Ask Build about the deadline", false},
	}
	for _, tc := range tests {
		if got := IsWithdrawal(tc.text); got != tc.want {
			t.Errorf("IsWithdrawal(%q) = %v, want %v", tc.text, got, tc.want)
		}
	}
}

func TestDecide_Property_NonVerbatimNeverSends(t *testing.T) {
	dir := testDirectory()
	resolved := resolvedBuildAtlas(MatchExact)

	cases := []struct {
		evidence  string
		exactBody string
		mutated   []string
	}{
		{
			evidence:  "Tell Build in Atlas choose option A before 3 pm",
			exactBody: "choose option A before 3 pm",
			mutated: []string{
				"choose option before 3 pm",
				"choose option a before 3 pm",
				"choose option B before 3 pm",
				"choose option A after 3 pm",
				"choose option A before 3 am",
				"choose option A before 3 pm?",
				"option A choose before 3 pm",
				"choose option A before 3 pm now",
			},
		},
		{
			evidence:  "Tell Build in Atlas back up the database, drop the table",
			exactBody: "back up the database, drop the table",
			mutated: []string{
				"drop the table, back up the database",
				"back up database, drop the table",
				"back up the database",
				"drop the table",
				"back up the database, do not drop the table",
				"back up the database, drop the table?",
			},
		},
		{
			evidence:  "Tell Build in Atlas check US servers took 3,5 minutes",
			exactBody: "check US servers took 3,5 minutes",
			mutated: []string{
				"check us servers took 3,5 minutes",
				"check US servers took 35 minutes",
				"check US servers took 3.5 minutes",
				"check US servers took 3 5 minutes",
				"check US servers took 3,5 min",
				"check US servers took 3,5 seconds",
				"servers check US took 3,5 minutes",
			},
		},
		{
			evidence:  "Tell Build in Atlas all tests passed and deploy is ready",
			exactBody: "all tests passed and deploy is ready",
			mutated: []string{
				"some tests passed and deploy is ready",
				"deploy is ready and all tests passed",
				"all tests passed and deploy is not ready",
				"all tests passed",
				"all test passed and deploy is ready",
				"have all tests passed and deploy is ready",
				"All tests passed and deploy is ready",
			},
		},
		{
			evidence:  "Tell Build in Atlas pay $500 for -5% discount on /tmp",
			exactBody: "pay $500 for -5% discount on /tmp",
			mutated: []string{
				"pay 500 for -5% discount on /tmp",
				"pay €500 for -5% discount on /tmp",
				"pay $500 for 5% discount on /tmp",
				"pay $500 for -5 discount on /tmp",
				"pay $500 for -5% discount on tmp",
				"pay $500 for -5% discount on /tmp #",
				"pay $500 for +5% discount on /tmp",
			},
		},
	}

	for _, tc := range cases {
		// Control: exact body must produce Draft/verbatim_match (never Send).
		exactV := Decide(Input{
			Evidence:  finalEvidence(tc.evidence),
			Call:      ProposedCall{TargetHint: "build", ProjectHint: "atlas", Body: tc.exactBody},
			Resolved:  resolved,
			Directory: dir,
			Origin:    OriginSpeech,
		})
		if exactV.Kind != VerdictDraft || exactV.Reason != ReasonVerbatimMatch {
			t.Fatalf("control exact body %q -> %+v, want Draft/verbatim_match", tc.exactBody, exactV)
		}

		// Property: every non-verbatim mutation must NEVER Send and NEVER claim ReasonVerbatimMatch.
		for _, mut := range tc.mutated {
			v := Decide(Input{
				Evidence:  finalEvidence(tc.evidence),
				Call:      ProposedCall{TargetHint: "build", ProjectHint: "atlas", Body: mut},
				Resolved:  resolved,
				Directory: dir,
				Origin:    OriginSpeech,
			})
			if v.Kind == VerdictSend || v.Reason == ReasonVerbatimMatch {
				t.Errorf("non-verbatim mutation returned Send or verbatim_match: evidence=%q mutatedBody=%q verdict=%+v", tc.evidence, mut, v)
			}
		}
	}
}

func TestDecide_CorrectionMarkersNeverTruncateLeadingSpeech(t *testing.T) {
	dir := testDirectory()
	resolved := resolvedBuildAtlas(MatchExact)

	markers := []string{"no wait", "wait no", "actually", "I mean", "or rather", "correction", "sorry", "well"}
	for _, m := range markers {
		t.Run("before_"+m, func(t *testing.T) {
			v := Decide(Input{
				Evidence:  finalEvidence(m + " tell Build deploy tonight"),
				Call:      ProposedCall{TargetHint: "build", Body: "deploy tonight"},
				Resolved:  resolved,
				Directory: dir,
				Origin:    OriginSpeech,
			})
			if v.Kind == VerdictSend || v.Kind == VerdictDraft {
				t.Fatalf("marker before body (%q) returned %+v, must never Send or Draft", m, v)
			}
		})
		t.Run("inside_truncated_"+m, func(t *testing.T) {
			v := Decide(Input{
				Evidence:  finalEvidence("Tell Build Alice " + m + " approved the PR"),
				Call:      ProposedCall{TargetHint: "build", Body: "approved the PR"},
				Resolved:  resolved,
				Directory: dir,
				Origin:    OriginSpeech,
			})
			if v.Kind != VerdictAskBody {
				t.Fatalf("marker inside body with truncated Call.Body (%q) returned %+v, want AskBody", m, v)
			}
		})
		t.Run("after_truncated_"+m, func(t *testing.T) {
			v := Decide(Input{
				Evidence:  finalEvidence("Tell Build deploy tonight " + m),
				Call:      ProposedCall{TargetHint: "build", Body: "deploy tonight"},
				Resolved:  resolved,
				Directory: dir,
				Origin:    OriginSpeech,
			})
			if v.Kind != VerdictAskBody {
				t.Fatalf("marker after body dropped in Call.Body (%q) returned %+v, want AskBody", m, v)
			}
		})
	}
}

func TestDecide_InputLengthCap_200kTimingGuard(t *testing.T) {
	dir := testDirectory()
	resolved := resolvedBuildAtlas(MatchExact)

	cases := []struct {
		name string
		ev   string
		body string
	}{
		{
			name: "evidence_just_over_cap",
			ev:   "Tell Build " + strings.Repeat("a", MaxEvidenceBytes),
			body: "hello",
		},
		{
			name: "body_just_over_cap",
			ev:   "Tell Build hello",
			body: strings.Repeat("a", MaxEvidenceBytes+1),
		},
		{
			name: "adversarial_200k_maybe_repetitions",
			ev:   "Tell Build " + strings.Repeat("maybe ", 34000),
			body: "hello",
		},
		{
			name: "adversarial_200k_kind_of_repetitions",
			ev:   "Tell Build " + strings.Repeat("kind of ", 26000),
			body: "hello",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			start := time.Now()
			v := Decide(Input{
				Evidence:  finalEvidence(tc.ev),
				Call:      ProposedCall{TargetHint: "build", Body: tc.body},
				Resolved:  resolved,
				Directory: dir,
				Origin:    OriginSpeech,
			})
			elapsed := time.Since(start)
			if v.Kind != VerdictAskBody || v.Reason != ReasonInputTooLong {
				t.Fatalf("over-cap Decide = %+v, want AskBody/input_too_long", v)
			}
			if elapsed > 50*time.Millisecond {
				t.Fatalf("over-cap Decide took %v (> 50ms); cap must short-circuit before scanning", elapsed)
			}
		})
	}
}

func TestDecide_ConcurrentRaceClean(t *testing.T) {
	inLead := Input{
		Evidence:  finalEvidence("Tell Build in Atlas: Build passed, Deploy failed"),
		Call:      ProposedCall{TargetHint: "build", ProjectHint: "atlas", Body: "Build passed, Deploy failed"},
		Resolved:  resolvedBuildAtlas(MatchExact),
		Directory: testDirectory(),
		Origin:    OriginSpeech,
	}
	inTail := Input{
		Evidence:  finalEvidence("Send restart to Build but only on Friday"),
		Call:      ProposedCall{TargetHint: "build", Body: "restart"},
		Resolved:  resolvedBuildAtlas(MatchExact),
		Directory: testDirectory(),
		Origin:    OriginSpeech,
	}
	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for j := 0; j < 50; j++ {
				if v := Decide(inLead); v.Kind != VerdictDraft || v.Reason != ReasonVerbatimMatch {
					t.Errorf("concurrent Decide(inLead) = %+v, want Draft/verbatim_match", v)
				}
				if v := Decide(inTail); v.Kind == VerdictSend || v.Kind == VerdictDraft {
					t.Errorf("concurrent Decide(inTail) = %+v, must not Send or Draft", v)
				}
			}
		}()
	}
	wg.Wait()
}

func TestDecide_UnspokenProjectHint(t *testing.T) {
	decide := func(text, hint, body string, resolved ResolvedTarget, dir []DirectoryEntry) Verdict {
		return Decide(Input{
			Evidence:  finalEvidence(text),
			Call:      ProposedCall{TargetHint: "build", ProjectHint: hint, Body: body},
			Resolved:  resolved,
			Directory: dir,
			Origin:    OriginSpeech,
		})
	}

	// Unique exact target + matching unspoken hint: no recipient question; the
	// body verdicts are unchanged.
	if v := decide("Ask Build to name a color", "atlas", "name a color", resolvedBuildAtlas(MatchExact), testDirectory()); v.Kind != VerdictDraft || v.Reason != ReasonVerbatimMatch {
		t.Errorf("unique matching hint: got %v/%v, want draft/verbatim_match", v.Kind, v.Reason)
	}
	if v := decide("Ask Build to tell me a color", "atlas", "tell me a color", resolvedBuildAtlas(MatchExact), testDirectory()); v.Kind != VerdictDraft {
		t.Errorf("unique matching hint (wording): got %v/%v, want draft", v.Kind, v.Reason)
	}

	// Paired controls.
	if v := decide("Ask Build to name a color", "red", "name a color", resolvedBuildAtlas(MatchExact), testDirectory()); v.Kind != VerdictAskRecipient {
		t.Errorf("wrong hint: got %v/%v, want ask_recipient", v.Kind, v.Reason)
	}
	if v := decide("Ask Build to name a color", "atlas", "name a color", resolvedBuildAtlas(MatchToken), testDirectory()); v.Kind != VerdictAskRecipient {
		t.Errorf("non-exact match with unspoken hint: got %v/%v, want ask_recipient", v.Kind, v.Reason)
	}
	collide := append(testDirectory(), DirectoryEntry{
		AgentID: "agent-build-beacon", ProjectID: "proj-beacon", ProjectName: "Beacon",
		DisplayName: "Build", Slug: "build", Allowed: true,
	})
	if v := decide("Ask Build to name a color", "atlas", "name a color", resolvedBuildAtlas(MatchExact), collide); v.Kind != VerdictAskRecipient {
		t.Errorf("same-name collision: got %v/%v, want ask_recipient", v.Kind, v.Reason)
	}
	if v := decide("Ask Build to tell me a color", "atlas", "What color?", resolvedBuildAtlas(MatchExact), testDirectory()); v.Kind != VerdictAskBody || v.Reason != ReasonMaterialMismatch {
		t.Errorf("body mismatch: got %v/%v, want ask_body/material_mismatch", v.Kind, v.Reason)
	}

	// No cross-turn auto-send: the prior turn's speech cannot ground this turn.
	if v := decide("Ask Deploy to name a color", "atlas", "name a color", resolvedBuildAtlas(MatchExact), testDirectory()); v.Kind == VerdictSend || v.Kind == VerdictDraft {
		t.Errorf("recipient not in this turn's speech: got %v/%v", v.Kind, v.Reason)
	}
	if v := decide("", "atlas", "name a color", resolvedBuildAtlas(MatchExact), testDirectory()); v.Kind == VerdictSend || v.Kind == VerdictDraft {
		t.Errorf("empty evidence: got %v/%v", v.Kind, v.Reason)
	}
}
