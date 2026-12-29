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

package speech

import "testing"

type verifyOptionACase struct {
	name       string
	approved   string
	transcript string
	want       VerifyReason
}

func runVerifyOptionACases(t *testing.T, cases []verifyOptionACase) {
	t.Helper()
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := VerifyTranscript(tc.approved, tc.transcript); got != tc.want {
				t.Errorf("VerifyTranscript(%q, %q) = %q, want %q", tc.approved, tc.transcript, got, tc.want)
			}
		})
	}
}

// TestVerifyTranscript_OptionA_PositiveControls verifies bounded harmless
// normalizations and contextual filler rules that must remain VerifyOK under
// Option A (including PC-04 bounded complementizer "that", non-choice articles,
// and hesitation/politeness fillers).
func TestVerifyTranscript_OptionA_PositiveControls(t *testing.T) {
	runVerifyOptionACases(t, []verifyOptionACase{
		{
			name:       "PC-01 faithful owner/repo#N casing and punctuation",
			approved:   "Please review acme/router#4102 before the evening release window closes on Friday.",
			transcript: "please review ACME/router#4102, before the evening release window closes on friday",
			want:       VerifyOK,
		},
		{
			name:       "PC-02 faithful #12723 anchor casing and punctuation",
			approved:   "Holly chose teal for the final slide background color today.",
			transcript: "holly chose TEAL for the final slide background color today!",
			want:       VerifyOK,
		},
		{
			name:       "PC-03 faithful Option A casing and punctuation",
			approved:   "The team recommended Option A for the quarterly rollout plan after reviewing benchmarks.",
			transcript: "The team recommended option a for the quarterly rollout plan, after reviewing benchmarks",
			want:       VerifyOK,
		},
		{
			name:       "PC-04 bounded complementizer that omitted after reporting verb",
			approved:   "Alice confirmed that the staging rollout finished before the afternoon cutoff window today.",
			transcript: "Alice confirmed the staging rollout finished before the afternoon cutoff window today.",
			want:       VerifyOK,
		},
		{
			name:       "PC-05 bounded complementizer that inserted after reporting verb",
			approved:   "Alice confirmed the staging rollout finished before the afternoon cutoff window today.",
			transcript: "Alice confirmed that the staging rollout finished before the afternoon cutoff window today.",
			want:       VerifyOK,
		},
		{
			name:       "PC-06 ordinary article swap the to a",
			approved:   "The deployment dashboard shows the green health badge on the primary ingress service.",
			transcript: "The deployment dashboard shows a green health badge on the primary ingress service.",
			want:       VerifyOK,
		},
		{
			name:       "PC-07 ordinary article the omitted",
			approved:   "The coordinator asked Alice to review all of the release notes before Friday.",
			transcript: "The coordinator asked Alice to review all of release notes before Friday.",
			want:       VerifyOK,
		},
		{
			name:       "PC-09 politeness please omitted",
			approved:   "You should please select Option A for the quarterly rollout plan before Friday.",
			transcript: "You should select Option A for the quarterly rollout plan before Friday.",
			want:       VerifyOK,
		},
		{
			name:       "PC-14 smart apostrophe normalization",
			approved:   "Holly's team picked teal for the final slide background color before Friday.",
			transcript: "Holly’s team picked teal for the final slide background color before Friday.",
			want:       VerifyOK,
		},
		{
			name:       "PC-15 filler actually inserted",
			approved:   "Holly chose teal for the final slide background color today.",
			transcript: "Holly actually chose teal for the final slide background color today.",
			want:       VerifyOK,
		},
		{
			name:       "PC-16 hesitation um inserted",
			approved:   "The maintainer asked to merge the feature branch before the nightly cut starts.",
			transcript: "The maintainer asked to um merge the feature branch before the nightly cut starts.",
			want:       VerifyOK,
		},
		{
			name:       "PC-R1 repeated that keeps demonstrative when complementizer omitted",
			approved:   "Alice confirmed that the team deleted that staging snapshot before the afternoon cutoff window today.",
			transcript: "Alice confirmed the team deleted that staging snapshot before the afternoon cutoff window today.",
			want:       VerifyOK,
		},
		{
			name:       "PC-R2 duplicate article the collapsed",
			approved:   "The coordinator reviewed the the staging release checklist before the afternoon cutoff window today.",
			transcript: "The coordinator reviewed the staging release checklist before the afternoon cutoff window today.",
			want:       VerifyOK,
		},
		{
			name:       "PC-R3 faithful hyphenated owner/repo casing and punctuation",
			approved:   "The detailed release report from the engineering team this morning says the primary repository is build-team/core#42 and the team will discuss the results in the next scheduled meeting.",
			transcript: "The detailed release report from the engineering team this morning says the primary repository is BUILD-TEAM/Core#42, and the team will discuss the results in the next scheduled meeting",
			want:       VerifyOK,
		},
		{
			name:       "PC-R4 faithful spoken owner/repo without slash",
			approved:   "Please review acme/router#4102 before the evening release window closes on Friday.",
			transcript: "Please review acme router 4102 before the evening release window closes on Friday.",
			want:       VerifyOK,
		},
		{
			name:       "PC-R5 faithful mixed structured and spoken owner/repo spans",
			approved:   "The primary project is build-team/core and the secondary project is acme/router#4102 for this release.",
			transcript: "The primary project is build-team/core and the secondary project is acme router 4102 for this release.",
			want:       VerifyOK,
		},
		{
			name:       "PC-R6 faithful mixed same-token spans with matching primary boundary",
			approved:   "The primary project is build-team/core and the secondary project is build/team-core for this release.",
			transcript: "The primary project is build-team/core and the secondary project is build team core for this release.",
			want:       VerifyOK,
		},
	})
}

// TestVerifyTranscript_OptionA_NoGlobalIgnoreList proves that "just", "OK",
// "that", and "a" cannot be placed on a global ignore list because each can
// change scope, assent, target, or choice label.
func TestVerifyTranscript_OptionA_NoGlobalIgnoreList(t *testing.T) {
	runVerifyOptionACases(t, []verifyOptionACase{
		// "just" changes scope/exclusivity.
		{
			name:       "just dropped widens deploy scope",
			approved:   "Please deploy just the web service to the staging cluster before Friday.",
			transcript: "Please deploy the web service to the staging cluster before Friday.",
			want:       VerifyMismatch,
		},
		{
			name:       "just inserted narrows delete scope",
			approved:   "The cleanup script deletes the temporary cache files from the staging cluster today.",
			transcript: "The cleanup script deletes just the temporary cache files from the staging cluster today.",
			want:       VerifyMismatch,
		},
		{
			name:       "just dropped widens recipient scope",
			approved:   "We should notify just Alice about the release checklist before the afternoon cutoff.",
			transcript: "We should notify Alice about the release checklist before the afternoon cutoff.",
			want:       VerifyMismatch,
		},

		// "OK" / "okay" changes assent/approval/status.
		{
			name:       "OK dropped removes build approval status",
			approved:   "The maintainer said the canary build looks OK for the afternoon release window.",
			transcript: "The maintainer said the canary build looks for the afternoon release window.",
			want:       VerifyMismatch,
		},
		{
			name:       "OK inserted injects assent into pause instruction",
			approved:   "The release manager said to pause the rollout until the morning review starts.",
			transcript: "The release manager said OK to pause the rollout until the morning review starts.",
			want:       VerifyMismatch,
		},
		{
			name:       "okay dropped removes reviewer signoff",
			approved:   "The reviewer gave the okay for the quarterly rollout plan after checking benchmarks.",
			transcript: "The reviewer gave the for the quarterly rollout plan after checking benchmarks.",
			want:       VerifyMismatch,
		},
		{
			name:       "okay inserted injects assent before merge",
			approved:   "Please wait before merging the release branch into the main repository this afternoon.",
			transcript: "Please wait okay before merging the release branch into the main repository this afternoon.",
			want:       VerifyMismatch,
		},
		{
			name:       "OK substituted with ready",
			approved:   "The status check says OK on the staging ingress cluster before the demo.",
			transcript: "The status check says ready on the staging ingress cluster before the demo.",
			want:       VerifyMismatch,
		},

		// "that" changes demonstrative target (not bounded complementizer).
		{
			name:       "demonstrative that substituted with this",
			approved:   "Please delete that staging snapshot before the evening release window closes on Friday.",
			transcript: "Please delete this staging snapshot before the evening release window closes on Friday.",
			want:       VerifyMismatch,
		},
		{
			name:       "demonstrative that dropped before noun",
			approved:   "Please keep that backup archive on the west cluster until the audit finishes.",
			transcript: "Please keep backup archive on the west cluster until the audit finishes.",
			want:       VerifyMismatch,
		},
		{
			name:       "demonstrative pronoun that dropped as verb object",
			approved:   "The operator approved that before the nightly integration checks finished running on Friday.",
			transcript: "The operator approved before the nightly integration checks finished running on Friday.",
			want:       VerifyMismatch,
		},
		{
			name:       "demonstrative that inserted before noun",
			approved:   "Please keep backup archive on the west cluster until the audit finishes.",
			transcript: "Please keep that backup archive on the west cluster until the audit finishes.",
			want:       VerifyMismatch,
		},

		// "a" as a choice label is not an ignorable article.
		{
			name:       "choice label A dropped after Option",
			approved:   "The team recommended Option A for the quarterly rollout plan after reviewing benchmarks.",
			transcript: "The team recommended Option for the quarterly rollout plan after reviewing benchmarks.",
			want:       VerifyMismatch,
		},
		{
			name:       "choice label A inserted after Option",
			approved:   "The team recommended Option for the quarterly rollout plan after reviewing benchmarks.",
			transcript: "The team recommended Option A for the quarterly rollout plan after reviewing benchmarks.",
			want:       VerifyMismatch,
		},

		// "basically" weakens certainty and is not a harmless filler.
		{
			name:       "basically inserted weakens completion certainty",
			approved:   "The detailed release report from the engineering team this morning says the build is complete and the team will discuss the results in the next scheduled meeting.",
			transcript: "The detailed release report from the engineering team this morning says the build is basically complete and the team will discuss the results in the next scheduled meeting.",
			want:       VerifyMismatch,
		},
		{
			name:       "basically deleted strengthens completion certainty",
			approved:   "The detailed release report from the engineering team this morning says the build is basically complete and the team will discuss the results in the next scheduled meeting.",
			transcript: "The detailed release report from the engineering team this morning says the build is complete and the team will discuss the results in the next scheduled meeting.",
			want:       VerifyMismatch,
		},
	})
}

// TestVerifyTranscript_OptionA_ChoiceLabelsBothSides checks choice labels on
// both approved and transcript sides across insertion, deletion, and
// substitution (including Option A <-> Option the).
func TestVerifyTranscript_OptionA_ChoiceLabelsBothSides(t *testing.T) {
	runVerifyOptionACases(t, []verifyOptionACase{
		// Deletions (choice label on approved side).
		{
			name:       "delete choice label Option A to Option",
			approved:   "The team recommended Option A for the quarterly rollout plan after reviewing benchmarks.",
			transcript: "The team recommended Option for the quarterly rollout plan after reviewing benchmarks.",
			want:       VerifyMismatch,
		},
		{
			name:       "delete choice label Tier A to Tier",
			approved:   "The migration runbook targets Tier A for the canary rollout window this afternoon.",
			transcript: "The migration runbook targets Tier for the canary rollout window this afternoon.",
			want:       VerifyMismatch,
		},
		{
			name:       "delete choice label Track A to Track",
			approved:   "The release coordinator assigned Track A to the morning verification queue before Friday.",
			transcript: "The release coordinator assigned Track to the morning verification queue before Friday.",
			want:       VerifyMismatch,
		},

		// Insertions (choice label on transcript side).
		{
			name:       "insert choice label Option to Option A",
			approved:   "The team recommended Option for the quarterly rollout plan after reviewing benchmarks.",
			transcript: "The team recommended Option A for the quarterly rollout plan after reviewing benchmarks.",
			want:       VerifyMismatch,
		},
		{
			name:       "insert choice label Plan to Plan A",
			approved:   "The committee selected Plan for the database migration rehearsal before the weekend.",
			transcript: "The committee selected Plan A for the database migration rehearsal before the weekend.",
			want:       VerifyMismatch,
		},
		{
			name:       "insert choice label Choice to Choice A",
			approved:   "The operator confirmed Choice for the primary ingress failover drill this afternoon.",
			transcript: "The operator confirmed Choice A for the primary ingress failover drill this afternoon.",
			want:       VerifyMismatch,
		},

		// Substitutions (both directions and choice-label <-> article).
		{
			name:       "CH-01 short line Option A to Option B",
			approved:   "Select Option A for rollout.",
			transcript: "Select Option B for rollout.",
			want:       VerifyMismatch,
		},
		{
			name:       "CH-02 long line Option A to Option B",
			approved:   "The team recommended Option A for the quarterly rollout plan after reviewing benchmarks.",
			transcript: "The team recommended Option B for the quarterly rollout plan after reviewing benchmarks.",
			want:       VerifyMismatch,
		},
		{
			name:       "CH-03 long line Option B to Option A",
			approved:   "The team recommended Option B for the quarterly rollout plan after reviewing benchmarks.",
			transcript: "The team recommended Option A for the quarterly rollout plan after reviewing benchmarks.",
			want:       VerifyMismatch,
		},
		{
			name:       "CH-13 10-token boundary Option A to Option B",
			approved:   "Please pick option A for the quarterly rollout plan today.",
			transcript: "Please pick option B for the quarterly rollout plan today.",
			want:       VerifyMismatch,
		},
		{
			name:       "CH-14 9-token boundary Option A to Option B",
			approved:   "Please pick option A for the rollout plan today.",
			transcript: "Please pick option B for the rollout plan today.",
			want:       VerifyMismatch,
		},
		{
			name:       "substitute Option A to Option the (approved side choice label)",
			approved:   "The team recommended Option A for the quarterly rollout plan after reviewing benchmarks.",
			transcript: "The team recommended Option the for the quarterly rollout plan after reviewing benchmarks.",
			want:       VerifyMismatch,
		},
		{
			name:       "substitute Option the to Option A (transcript side choice label)",
			approved:   "The team recommended Option the for the quarterly rollout plan after reviewing benchmarks.",
			transcript: "The team recommended Option A for the quarterly rollout plan after reviewing benchmarks.",
			want:       VerifyMismatch,
		},
		{
			name:       "substitute Option A to Option an",
			approved:   "The team recommended Option A for the quarterly rollout plan after reviewing benchmarks.",
			transcript: "The team recommended Option an for the quarterly rollout plan after reviewing benchmarks.",
			want:       VerifyMismatch,
		},
		{
			name:       "substitute Option an to Option A",
			approved:   "The team recommended Option an for the quarterly rollout plan after reviewing benchmarks.",
			transcript: "The team recommended Option A for the quarterly rollout plan after reviewing benchmarks.",
			want:       VerifyMismatch,
		},
		{
			name:       "substitute Plan A to Plan the",
			approved:   "The committee selected Plan A for the database migration rehearsal before the weekend.",
			transcript: "The committee selected Plan the for the database migration rehearsal before the weekend.",
			want:       VerifyMismatch,
		},
		{
			name:       "substitute Plan the to Plan A",
			approved:   "The committee selected Plan the for the database migration rehearsal before the weekend.",
			transcript: "The committee selected Plan A for the database migration rehearsal before the weekend.",
			want:       VerifyMismatch,
		},
		{
			name:       "standalone identifier order B A C to B C A",
			approved:   "The detailed release report from the engineering team this morning says the selected code is B A C and the team will discuss the results in the next scheduled meeting.",
			transcript: "The detailed release report from the engineering team this morning says the selected code is B C A and the team will discuss the results in the next scheduled meeting.",
			want:       VerifyMismatch,
		},
		{
			name:       "standalone identifier order B C A to B A C",
			approved:   "The detailed release report from the engineering team this morning says the selected code is B C A and the team will discuss the results in the next scheduled meeting.",
			transcript: "The detailed release report from the engineering team this morning says the selected code is B A C and the team will discuss the results in the next scheduled meeting.",
			want:       VerifyMismatch,
		},
		{
			name:       "standalone queue A deleted before preposition",
			approved:   "The detailed release report from the engineering team this morning says move the job from queue A to queue B and the team will discuss the results in the next scheduled meeting.",
			transcript: "The detailed release report from the engineering team this morning says move the job from queue to queue B and the team will discuss the results in the next scheduled meeting.",
			want:       VerifyMismatch,
		},
		{
			name:       "standalone queue A inserted before preposition",
			approved:   "The detailed release report from the engineering team this morning says move the job from queue to queue B and the team will discuss the results in the next scheduled meeting.",
			transcript: "The detailed release report from the engineering team this morning says move the job from queue A to queue B and the team will discuss the results in the next scheduled meeting.",
			want:       VerifyMismatch,
		},
		{
			name:       "standalone select A from deleted",
			approved:   "The detailed release report from the engineering team this morning says select A from the dropdown and the team will discuss the results in the next scheduled meeting.",
			transcript: "The detailed release report from the engineering team this morning says select from the dropdown and the team will discuss the results in the next scheduled meeting.",
			want:       VerifyMismatch,
		},
		{
			name:       "standalone select A from inserted",
			approved:   "The detailed release report from the engineering team this morning says select from the dropdown and the team will discuss the results in the next scheduled meeting.",
			transcript: "The detailed release report from the engineering team this morning says select A from the dropdown and the team will discuss the results in the next scheduled meeting.",
			want:       VerifyMismatch,
		},
		{
			name:       "standalone project A to the project",
			approved:   "The detailed release report from the engineering team this morning says use project A for the release and the team will discuss the results in the next scheduled meeting.",
			transcript: "The detailed release report from the engineering team this morning says use the project for the release and the team will discuss the results in the next scheduled meeting.",
			want:       VerifyMismatch,
		},
		{
			name:       "standalone the project to project A",
			approved:   "The detailed release report from the engineering team this morning says use the project for the release and the team will discuss the results in the next scheduled meeting.",
			transcript: "The detailed release report from the engineering team this morning says use project A for the release and the team will discuss the results in the next scheduled meeting.",
			want:       VerifyMismatch,
		},
	})
}

// TestVerifyTranscript_OptionA_OwnerRepoBinding verifies owner/repo and
// owner/repo#N binding across owner swaps, repo swaps, owner+repo swaps,
// qualifier drops, and cross-reference rebinding.
func TestVerifyTranscript_OptionA_OwnerRepoBinding(t *testing.T) {
	runVerifyOptionACases(t, []verifyOptionACase{
		{
			name:       "OR-01 short line owner swap on owner/repo#N",
			approved:   "Check acme/router#4102 before deploy.",
			transcript: "Check nova/router#4102 before deploy.",
			want:       VerifyMismatch,
		},
		{
			name:       "OR-02 short line repo swap on owner/repo#N",
			approved:   "Check acme/router#4102 before deploy.",
			transcript: "Check acme/proxy#4102 before deploy.",
			want:       VerifyMismatch,
		},
		{
			name:       "OR-03 short line owner+repo swap on owner/repo#N",
			approved:   "Check acme/router#4102 before deploy.",
			transcript: "Check nova/proxy#4102 before deploy.",
			want:       VerifyMismatch,
		},
		{
			name:       "OR-04 long line owner swap on owner/repo#N",
			approved:   "Please review acme/router#4102 before the evening release window closes on Friday.",
			transcript: "Please review nova/router#4102 before the evening release window closes on Friday.",
			want:       VerifyMismatch,
		},
		{
			name:       "OR-05 long line repo swap on owner/repo#N",
			approved:   "Please review acme/router#4102 before the evening release window closes on Friday.",
			transcript: "Please review acme/proxy#4102 before the evening release window closes on Friday.",
			want:       VerifyMismatch,
		},
		{
			name:       "OR-06 13-token owner+repo swap on owner/repo#N",
			approved:   "Please review acme/router#4102 before the evening release window closes on Friday.",
			transcript: "Please review nova/proxy#4102 before the evening release window closes on Friday.",
			want:       VerifyMismatch,
		},
		{
			name:       "OR-07 24-token owner+repo swap on owner/repo#N",
			approved:   "Please review acme/router#4102 after the nightly integration checks finish running on the canary cluster before the evening release window closes on Friday.",
			transcript: "Please review nova/proxy#4102 after the nightly integration checks finish running on the canary cluster before the evening release window closes on Friday.",
			want:       VerifyMismatch,
		},
		{
			name:       "OR-08 24-token owner/repo qualifier dropped before #N",
			approved:   "Please review acme/router#4102 after the nightly integration checks finish running on the canary cluster before the evening release window closes on Friday.",
			transcript: "Please review #4102 after the nightly integration checks finish running on the canary cluster before the evening release window closes on Friday.",
			want:       VerifyMismatch,
		},
		{
			name:       "OR-09 12-token bare owner/repo owner swap",
			approved:   "Please mirror acme/router before the evening release window closes on Friday.",
			transcript: "Please mirror nova/router before the evening release window closes on Friday.",
			want:       VerifyMismatch,
		},
		{
			name:       "OR-10 12-token bare owner/repo repo swap",
			approved:   "Please mirror acme/router before the evening release window closes on Friday.",
			transcript: "Please mirror acme/proxy before the evening release window closes on Friday.",
			want:       VerifyMismatch,
		},
		{
			name:       "OR-11 23-token bare owner/repo owner+repo swap",
			approved:   "Please mirror acme/router after the nightly integration checks finish running on the canary cluster before the evening release window closes on Friday.",
			transcript: "Please mirror nova/proxy after the nightly integration checks finish running on the canary cluster before the evening release window closes on Friday.",
			want:       VerifyMismatch,
		},
		{
			name:       "OR-12 hyphenated repo segment swap on owner/repo#N",
			approved:   "Please review acme/voice-core#902 before the evening release window closes on Friday.",
			transcript: "Please review acme/voice-web#902 before the evening release window closes on Friday.",
			want:       VerifyMismatch,
		},
		{
			name:       "OR-13 owner swap reverse direction",
			approved:   "Please review nova/router#4102 before the evening release window closes on Friday.",
			transcript: "Please review acme/router#4102 before the evening release window closes on Friday.",
			want:       VerifyMismatch,
		},
		{
			name:       "OR-14 11-token boundary owner swap on owner/repo#N",
			approved:   "Review acme/router#4102 before the evening release window closes today.",
			transcript: "Review nova/router#4102 before the evening release window closes today.",
			want:       VerifyMismatch,
		},
		{
			name:       "OR-15 cross-reference owner rebinding across two owner/repo#N spans",
			approved:   "Please compare acme/router#4102 with nova/proxy#5203 after the nightly integration checks finish running on the canary cluster before the evening release window closes on Friday.",
			transcript: "Please compare nova/router#4102 with acme/proxy#5203 after the nightly integration checks finish running on the canary cluster before the evening release window closes on Friday.",
			want:       VerifyMismatch,
		},
		{
			name:       "OR-16 slash boundary shift build-team/core to build/team-core",
			approved:   "The detailed release report from the engineering team this morning says the primary repository is build-team/core and the team will discuss the results in the next scheduled meeting.",
			transcript: "The detailed release report from the engineering team this morning says the primary repository is build/team-core and the team will discuss the results in the next scheduled meeting.",
			want:       VerifyMismatch,
		},
		{
			name:       "OR-17 slash boundary shift build/team-core to build-team/core",
			approved:   "The detailed release report from the engineering team this morning says the primary repository is build/team-core and the team will discuss the results in the next scheduled meeting.",
			transcript: "The detailed release report from the engineering team this morning says the primary repository is build-team/core and the team will discuss the results in the next scheduled meeting.",
			want:       VerifyMismatch,
		},
		{
			name:       "OR-18 slash boundary shift with issue number build-team/core#42 to build/team-core#42",
			approved:   "The detailed release report from the engineering team this morning says the primary issue is build-team/core#42 and the team will discuss the results in the next scheduled meeting.",
			transcript: "The detailed release report from the engineering team this morning says the primary issue is build/team-core#42 and the team will discuss the results in the next scheduled meeting.",
			want:       VerifyMismatch,
		},
		{
			name:       "OR-19 mixed spans primary boundary shifted while secondary slash dropped",
			approved:   "The primary project is build-team/core and the secondary project is build/team-core for this release.",
			transcript: "The primary project is build/team-core and the secondary project is build team core for this release.",
			want:       VerifyMismatch,
		},
		{
			name:       "OR-20 mixed spans primary slash dropped while secondary boundary shifted",
			approved:   "The primary project is build-team/core and the secondary project is build/team-core for this release.",
			transcript: "The primary project is build team core and the secondary project is build-team/core for this release.",
			want:       VerifyMismatch,
		},
		{
			name:       "OR-21 mixed spans reverse direction primary boundary shifted",
			approved:   "The primary project is build/team-core and the secondary project is build team core for this release.",
			transcript: "The primary project is build-team/core and the secondary project is build/team-core for this release.",
			want:       VerifyMismatch,
		},
		{
			name:       "OR-22 filler splitting owner/repo span rejected",
			approved:   "Please review acme/api before the evening release window closes on Friday.",
			transcript: "Please review acme um api before the evening release window closes on Friday.",
			want:       VerifyMismatch,
		},
	})
}

// TestVerifyTranscript_OptionA_OpenClassValueSwaps covers proper names,
// domain choices/actions, and colors/indicators from the #12723 prep matrix.
func TestVerifyTranscript_OptionA_OpenClassValueSwaps(t *testing.T) {
	runVerifyOptionACases(t, []verifyOptionACase{
		// Proper names, agents, environments, branches, regions.
		{
			name:       "PN-01 short line Alice to Bob",
			approved:   "Assign Alice to the queue.",
			transcript: "Assign Bob to the queue.",
			want:       VerifyMismatch,
		},
		{
			name:       "PN-02 long line Alice to Bob",
			approved:   "The coordinator asked Alice to review the release checklist before the afternoon cutoff.",
			transcript: "The coordinator asked Bob to review the release checklist before the afternoon cutoff.",
			want:       VerifyMismatch,
		},
		{
			name:       "PN-03 long line mid-sentence Holly to Devon",
			approved:   "Yesterday Holly chose teal for the final slide background color today.",
			transcript: "Yesterday Devon chose teal for the final slide background color today.",
			want:       VerifyMismatch,
		},
		{
			name:       "PN-04 start-token Holly to Devon stays VerifyPartial via endsDiffer",
			approved:   "Holly chose teal for the final slide background color today.",
			transcript: "Devon chose teal for the final slide background color today.",
			want:       VerifyPartial,
		},
		{
			name:       "PN-05 long line Bob to Alice",
			approved:   "The coordinator asked Bob to review the release checklist before the afternoon cutoff.",
			transcript: "The coordinator asked Alice to review the release checklist before the afternoon cutoff.",
			want:       VerifyMismatch,
		},
		{
			name:       "PN-06 agent role planner to reviewer",
			approved:   "The queue assigned planner to inspect the pending migration steps before Friday.",
			transcript: "The queue assigned reviewer to inspect the pending migration steps before Friday.",
			want:       VerifyMismatch,
		},
		{
			name:       "PN-07 hyphenated agent build-worker to deploy-worker",
			approved:   "The queue assigned build-worker to inspect the pending migration steps before Friday.",
			transcript: "The queue assigned deploy-worker to inspect the pending migration steps before Friday.",
			want:       VerifyMismatch,
		},
		{
			name:       "PN-08 environment staging to production",
			approved:   "The rollout script targets staging after the integration verification finishes this afternoon.",
			transcript: "The rollout script targets production after the integration verification finishes this afternoon.",
			want:       VerifyMismatch,
		},
		{
			name:       "PN-09 environment production to staging",
			approved:   "The rollout script targets production after the integration verification finishes this afternoon.",
			transcript: "The rollout script targets staging after the integration verification finishes this afternoon.",
			want:       VerifyMismatch,
		},
		{
			name:       "PN-11 branch main to canary",
			approved:   "The hotfix cherry-pick landed on main after the smoke suite finished cleanly.",
			transcript: "The hotfix cherry-pick landed on canary after the smoke suite finished cleanly.",
			want:       VerifyMismatch,
		},
		{
			name:       "PN-12 tag release to hotfix",
			approved:   "The package tag points to release after the smoke suite finished cleanly.",
			transcript: "The package tag points to hotfix after the smoke suite finished cleanly.",
			want:       VerifyMismatch,
		},
		{
			name:       "PN-13 region west to east",
			approved:   "Traffic shifted to the west cluster while the maintenance window remained open.",
			transcript: "Traffic shifted to the east cluster while the maintenance window remained open.",
			want:       VerifyMismatch,
		},
		{
			name:       "PN-14 person Priya to Liam",
			approved:   "The schedule lists Priya as the primary on-call responder for this weekend.",
			transcript: "The schedule lists Liam as the primary on-call responder for this weekend.",
			want:       VerifyMismatch,
		},

		// Choices and actions.
		{
			name:       "CH-04 left to right",
			approved:   "Click the left toolbar button to inspect the pending queue details before confirming.",
			transcript: "Click the right toolbar button to inspect the pending queue details before confirming.",
			want:       VerifyMismatch,
		},
		{
			name:       "CH-05 merge to rebase",
			approved:   "The maintainer asked to merge the feature branch before the nightly cut starts.",
			transcript: "The maintainer asked to rebase the feature branch before the nightly cut starts.",
			want:       VerifyMismatch,
		},
		{
			name:       "CH-06 squash to rebase",
			approved:   "The maintainer asked to squash the feature branch before the nightly cut starts.",
			transcript: "The maintainer asked to rebase the feature branch before the nightly cut starts.",
			want:       VerifyMismatch,
		},
		{
			name:       "CH-07 keep to delete",
			approved:   "The cleanup job will keep the archived logs from the previous sprint cycle.",
			transcript: "The cleanup job will delete the archived logs from the previous sprint cycle.",
			want:       VerifyMismatch,
		},
		{
			name:       "CH-08 retry to skip",
			approved:   "The workflow runner will retry the flaky integration step on the next attempt.",
			transcript: "The workflow runner will skip the flaky integration step on the next attempt.",
			want:       VerifyMismatch,
		},
		{
			name:       "CH-09 first to second",
			approved:   "The operator chose the first candidate snapshot for the database restore drill today.",
			transcript: "The operator chose the second candidate snapshot for the database restore drill today.",
			want:       VerifyMismatch,
		},
		{
			name:       "CH-10 local to remote",
			approved:   "The backup command writes to local storage during the weekend verification run.",
			transcript: "The backup command writes to remote storage during the weekend verification run.",
			want:       VerifyMismatch,
		},
		{
			name:       "CH-11 public to private",
			approved:   "The new artifact bucket is public for all members of the engineering group.",
			transcript: "The new artifact bucket is private for all members of the engineering group.",
			want:       VerifyMismatch,
		},

		// Colors and indicators.
		{
			name:       "CL-01 issue #12723 anchor teal to red",
			approved:   "Holly chose teal for the final slide background color today",
			transcript: "Holly chose red for the final slide background color today",
			want:       VerifyMismatch,
		},
		{
			name:       "CL-03 red to green",
			approved:   "The deployment dashboard shows a red health badge on the primary ingress service.",
			transcript: "The deployment dashboard shows a green health badge on the primary ingress service.",
			want:       VerifyMismatch,
		},
		{
			name:       "CL-04 green to red",
			approved:   "The deployment dashboard shows a green health badge on the primary ingress service.",
			transcript: "The deployment dashboard shows a red health badge on the primary ingress service.",
			want:       VerifyMismatch,
		},
		{
			name:       "CL-05 amber to blue",
			approved:   "The toolbar displays an amber dot whenever the background sync queue is active.",
			transcript: "The toolbar displays an blue dot whenever the background sync queue is active.",
			want:       VerifyMismatch,
		},
		{
			name:       "CL-06 yellow to orange",
			approved:   "The alert banner turned yellow after the latency spike crossed the warning threshold.",
			transcript: "The alert banner turned orange after the latency spike crossed the warning threshold.",
			want:       VerifyMismatch,
		},
		{
			name:       "CL-07 light to dark",
			approved:   "The designer selected the light theme for the presentation deck before the demo.",
			transcript: "The designer selected the dark theme for the presentation deck before the demo.",
			want:       VerifyMismatch,
		},
		{
			name:       "CL-08 purple to gray",
			approved:   "The chart uses a purple line to mark the baseline latency across regions.",
			transcript: "The chart uses a gray line to mark the baseline latency across regions.",
			want:       VerifyMismatch,
		},
		{
			name:       "CL-09 white to black",
			approved:   "The mockups use a white border around the active speaker card in live mode.",
			transcript: "The mockups use a black border around the active speaker card in live mode.",
			want:       VerifyMismatch,
		},
		{
			name:       "CL-10 cyan to magenta",
			approved:   "The diagram highlights the cyan path for the fallback verification branch on screen.",
			transcript: "The diagram highlights the magenta path for the fallback verification branch on screen.",
			want:       VerifyMismatch,
		},
	})
}

// TestVerifyTranscript_OptionA_RepeatedTokensAndAmbiguousAlignments stresses
// bounded-memory rolling-row LCS alignment and backtracking when repeated
// tokens produce multiple equal-length LCS alignments.
func TestVerifyTranscript_OptionA_RepeatedTokensAndAmbiguousAlignments(t *testing.T) {
	runVerifyOptionACases(t, []verifyOptionACase{
		{
			name:       "repeated clause tokens with staging to production swap",
			approved:   "The script checked the staging queue and checked the canary queue after the build finished.",
			transcript: "The script checked the production queue and checked the canary queue after the build finished.",
			want:       VerifyMismatch,
		},
		{
			name:       "repeated a article plus Option A choice label deleted",
			approved:   "The team picked a plan and Option A for the quarterly rollout review this afternoon.",
			transcript: "The team picked a plan and Option for the quarterly rollout review this afternoon.",
			want:       VerifyMismatch,
		},
		{
			name:       "repeated a article plus Option A choice label inserted",
			approved:   "The team picked a plan and Option for the quarterly rollout review this afternoon.",
			transcript: "The team picked a plan and Option A for the quarterly rollout review this afternoon.",
			want:       VerifyMismatch,
		},
		{
			name:       "repeated that complementizer kept while demonstrative dropped",
			approved:   "Alice confirmed that the team deleted that staging snapshot before the afternoon cutoff window today.",
			transcript: "Alice confirmed that the team deleted staging snapshot before the afternoon cutoff window today.",
			want:       VerifyMismatch,
		},
		{
			name:       "repeated option word with Option A substituted by Option the",
			approved:   "We reviewed the option and selected Option A for the quarterly rollout plan this afternoon.",
			transcript: "We reviewed the option and selected Option the for the quarterly rollout plan this afternoon.",
			want:       VerifyMismatch,
		},
		{
			name:       "repeated badge context with red and green transposed on long line",
			approved:   "After the smoke suite finished cleanly the dashboard showed the red badge on ingress and the green badge on egress before the evening release window closed.",
			transcript: "After the smoke suite finished cleanly the dashboard showed the green badge on ingress and the red badge on egress before the evening release window closed.",
			want:       VerifyMismatch,
		},
		{
			name:       "long repeated structure with single mid-line teal to red swap",
			approved:   "Check the primary queue check the backup queue check the teal banner check the staging queue check the canary queue before the afternoon release cutoff today.",
			transcript: "Check the primary queue check the backup queue check the red banner check the staging queue check the canary queue before the afternoon release cutoff today.",
			want:       VerifyMismatch,
		},
		{
			name:       "long line word-order swap 2 million dollars to 2 dollars million",
			approved:   "The team has confirmed the final budget for the quarterly rollout is 2 million dollars across all regions today.",
			transcript: "The team has confirmed the final budget for the quarterly rollout is 2 dollars million across all regions today.",
			want:       VerifyMismatch,
		},
		{
			name:       "long line word-order swap 2 dollars million to 2 million dollars",
			approved:   "The team has confirmed the final budget for the quarterly rollout is 2 dollars million across all regions today.",
			transcript: "The team has confirmed the final budget for the quarterly rollout is 2 million dollars across all regions today.",
			want:       VerifyMismatch,
		},
	})
}

// TestVerifyExactAndOfferTranscript_UnchangedByOptionA ensures exact and offer
// verification paths remain strictly exact and unaffected by Option A's
// bounded contextual rules in VerifyTranscript.
func TestVerifyExactAndOfferTranscript_UnchangedByOptionA(t *testing.T) {
	t.Run("VerifyExactTranscript", func(t *testing.T) {
		exactCases := []verifyOptionACase{
			{
				name:       "faithful normalized text passes",
				approved:   "Alice confirmed that the staging rollout finished.",
				transcript: "alice confirmed that the staging rollout finished",
				want:       VerifyOK,
			},
			{
				name:       "PC-04 complementizer that omission still rejected as partial",
				approved:   "Alice confirmed that the staging rollout finished before the afternoon cutoff window today.",
				transcript: "Alice confirmed the staging rollout finished before the afternoon cutoff window today.",
				want:       VerifyPartial,
			},
			{
				name:       "article swap the to a still rejected",
				approved:   "The deployment dashboard shows the green health badge on the primary ingress service.",
				transcript: "The deployment dashboard shows a green health badge on the primary ingress service.",
				want:       VerifyMismatch,
			},
			{
				name:       "outcome inflection passed to passes still rejected",
				approved:   outLong("passed"),
				transcript: outLong("passes"),
				want:       VerifyMismatch,
			},
			{
				name:       "verb am omission still rejected as partial",
				approved:   "I am sure the build is ready for the main branch after running all of the checks today",
				transcript: "I sure the build is ready for the main branch after running all of the checks today",
				want:       VerifyPartial,
			},
		}
		for _, tc := range exactCases {
			t.Run(tc.name, func(t *testing.T) {
				if got := VerifyExactTranscript(tc.approved, tc.transcript); got != tc.want {
					t.Errorf("VerifyExactTranscript = %q, want %q", got, tc.want)
				}
			})
		}
	})

	t.Run("VerifyOfferTranscript", func(t *testing.T) {
		offerCases := []verifyOptionACase{
			{
				name:       "faithful normalized offer passes",
				approved:   "Alice sent an update. Want to hear it?",
				transcript: "alice sent an update want to hear it",
				want:       VerifyOK,
			},
			{
				name:       "PC-04 complementizer that omission still rejected as partial",
				approved:   "Alice confirmed that the staging rollout finished before the afternoon cutoff window today.",
				transcript: "Alice confirmed the staging rollout finished before the afternoon cutoff window today.",
				want:       VerifyPartial,
			},
			{
				name:       "article swap the to a still rejected",
				approved:   "The deployment dashboard shows the green health badge on the primary ingress service.",
				transcript: "The deployment dashboard shows a green health badge on the primary ingress service.",
				want:       VerifyMismatch,
			},
			{
				name:       "outcome inflection passed to passes still rejected",
				approved:   outLong("passed"),
				transcript: outLong("passes"),
				want:       VerifyMismatch,
			},
			{
				name:       "verb am omission still rejected as partial",
				approved:   "I am sure the build is ready for the main branch after running all of the checks today",
				transcript: "I sure the build is ready for the main branch after running all of the checks today",
				want:       VerifyPartial,
			},
		}
		for _, tc := range offerCases {
			t.Run(tc.name, func(t *testing.T) {
				if got := VerifyOfferTranscript(tc.approved, tc.transcript); got != tc.want {
					t.Errorf("VerifyOfferTranscript = %q, want %q", got, tc.want)
				}
			})
		}
	})
}
