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

func TestVerifyTranscript_ApostropheHomographGuards(t *testing.T) {
	bidirectionalRejects := []struct {
		name string
		a, b string
	}{
		// All 7 FC-26 audit homograph pairs (straight apostrophe).
		{
			name: "its vs it's",
			a:    "The cluster renewed its lease before the maintenance window closed today.",
			b:    "The cluster renewed it's lease before the maintenance window closed today.",
		},
		{
			name: "well vs we'll",
			a:    "The nightly rollout went well on the staging cluster today.",
			b:    "The nightly rollout went we'll on the staging cluster today.",
		},
		{
			name: "were vs we're",
			a:    "The archived logs were kept on the staging cluster today.",
			b:    "The archived logs we're kept on the staging cluster today.",
		},
		{
			name: "shell vs she'll",
			a:    "The container opened a shell on the staging cluster today.",
			b:    "The container opened a she'll on the staging cluster today.",
		},
		{
			name: "lets vs let's",
			a:    "The policy lets operators approve the staging rollout today.",
			b:    "The policy let's operators approve the staging rollout today.",
		},
		{
			name: "ID vs I'd",
			a:    "Please check the ID before starting the staging rollout today.",
			b:    "Please check the I'd before starting the staging rollout today.",
		},
		{
			name: "I.D. vs I'd",
			a:    "Please check the I.D. before starting the staging rollout today.",
			b:    "Please check the I'd before starting the staging rollout today.",
		},
		{
			name: "ill vs I'll",
			a:    "The worker looked ill after the memory spike today.",
			b:    "The worker looked I'll after the memory spike today.",
		},

		// Additional required homograph pairs: cant/can't and wont/won't.
		{
			name: "cant vs can't",
			a:    "The release notes avoided empty cant during the staging review today.",
			b:    "The release notes avoided empty can't during the staging review today.",
		},
		{
			name: "wont vs won't",
			a:    "As was their usual wont, the team reviewed the staging logs today.",
			b:    "As was their usual won't, the team reviewed the staging logs today.",
		},

		// Curly apostrophe (\u2019) variants must also be rejected against plain words.
		{
			name: "its vs it's curly",
			a:    "The cluster renewed its lease before the maintenance window closed today.",
			b:    "The cluster renewed it\u2019s lease before the maintenance window closed today.",
		},
		{
			name: "well vs we'll curly",
			a:    "The nightly rollout went well on the staging cluster today.",
			b:    "The nightly rollout went we\u2019ll on the staging cluster today.",
		},
		{
			name: "cant vs can't curly",
			a:    "The release notes avoided empty cant during the staging review today.",
			b:    "The release notes avoided empty can\u2019t during the staging review today.",
		},
		{
			name: "wont vs won't curly",
			a:    "As was their usual wont, the team reviewed the staging logs today.",
			b:    "As was their usual won\u2019t, the team reviewed the staging logs today.",
		},

		// Short sentences and boundary positions (utterance-initial / utterance-final).
		{
			name: "utterance-initial it's vs its",
			a:    "It's ready for review.",
			b:    "Its ready for review.",
		},
		{
			name: "utterance-final well vs we'll",
			a:    "The rollout went well.",
			b:    "The rollout went we'll.",
		},
		{
			name: "short ID vs I'd",
			a:    "Check the ID.",
			b:    "Check the I'd.",
		},

		// Repeated words with the apostrophe moved (per-occurrence alignment; no cross-occurrence vouching).
		{
			name: "repeated moved apostrophe it's/its",
			a:    "It's clear the cluster renewed its lease before the cutoff today.",
			b:    "Its clear the cluster renewed it's lease before the cutoff today.",
		},
		{
			name: "repeated moved apostrophe we'll/well",
			a:    "We'll make sure the nightly rollout goes well on staging today.",
			b:    "Well make sure the nightly rollout goes we'll on staging today.",
		},
		{
			name: "repeated moved apostrophe we're/were",
			a:    "We're checking where the archived logs were kept on staging today.",
			b:    "Were checking where the archived logs we're kept on staging today.",
		},
		{
			name: "repeated moved apostrophe she'll/shell",
			a:    "She'll open a shell on the staging cluster after checks today.",
			b:    "Shell open a she'll on the staging cluster after checks today.",
		},
		{
			name: "repeated moved apostrophe let's/lets",
			a:    "Let's check what the policy lets operators approve on staging today.",
			b:    "Lets check what the policy let's operators approve on staging today.",
		},
		{
			name: "repeated moved apostrophe I'd/ID",
			a:    "I'd check the ID before starting the staging rollout today.",
			b:    "ID check the I'd before starting the staging rollout today.",
		},
		{
			name: "repeated moved apostrophe I'll/ill",
			a:    "I'll check whether the worker looked ill after the spike today.",
			b:    "Ill check whether the worker looked I'll after the spike today.",
		},
		{
			name: "repeated moved apostrophe can't/cant",
			a:    "We can't leave empty cant in the release notes today.",
			b:    "We cant leave empty can't in the release notes today.",
		},
		{
			name: "repeated moved apostrophe won't/wont",
			a:    "They won't break their usual wont during the staging rollout today.",
			b:    "They wont break their usual won't during the staging rollout today.",
		},
		{
			name: "repeated moved apostrophe with filler between",
			a:    "It's um its lease on the staging cluster today.",
			b:    "Its um it's lease on the staging cluster today.",
		},
	}

	for _, tc := range bidirectionalRejects {
		t.Run(tc.name+" forward", func(t *testing.T) {
			if got := VerifyTranscript(tc.a, tc.b); got != VerifyMismatch {
				t.Errorf("VerifyTranscript(%q, %q) = %q, want %q", tc.a, tc.b, got, VerifyMismatch)
			}
		})
		t.Run(tc.name+" reverse", func(t *testing.T) {
			if got := VerifyTranscript(tc.b, tc.a); got != VerifyMismatch {
				t.Errorf("VerifyTranscript(%q, %q) = %q, want %q", tc.b, tc.a, got, VerifyMismatch)
			}
		})
	}
}

func TestVerifyTranscript_ApostropheHomographControls(t *testing.T) {
	controls := []struct {
		name       string
		approved   string
		transcript string
		want       VerifyReason
	}{
		// Straight vs curly apostrophe faithful matches across all 9 homograph contractions.
		{"faithful it's straight vs curly", "It's ready for the staging rollout today.", "It\u2019s ready for the staging rollout today.", VerifyOK},
		{"faithful we'll straight vs curly", "We'll review the staging checklist today.", "We\u2019ll review the staging checklist today.", VerifyOK},
		{"faithful we're straight vs curly", "We're moving the staging rollout today.", "We\u2019re moving the staging rollout today.", VerifyOK},
		{"faithful she'll straight vs curly", "She'll open the staging terminal today.", "She\u2019ll open the staging terminal today.", VerifyOK},
		{"faithful let's straight vs curly", "Let's check the staging policy today.", "Let\u2019s check the staging policy today.", VerifyOK},
		{"faithful I'd straight vs curly", "I'd verify the staging queue today.", "I\u2019d verify the staging queue today.", VerifyOK},
		{"faithful I'll straight vs curly", "I'll review the release checklist today.", "I\u2019ll review the release checklist today.", VerifyOK},
		{"faithful can't straight vs curly", "The agent can't reach staging right now.", "The agent can\u2019t reach staging right now.", VerifyOK},
		{"faithful won't straight vs curly", "The script won't overwrite active config.", "The script won\u2019t overwrite active config.", VerifyOK},

		// Faithful plain-word matches (casing and punctuation normalized).
		{"faithful its", "The cluster renewed its lease today.", "the cluster renewed ITS lease today", VerifyOK},
		{"faithful well", "The nightly rollout went well today.", "The nightly rollout went WELL today!", VerifyOK},
		{"faithful were", "The archived logs were kept today.", "The archived logs were kept today.", VerifyOK},
		{"faithful shell", "The container opened a shell today.", "The container opened a shell today.", VerifyOK},
		{"faithful lets", "The policy lets operators approve today.", "The policy lets operators approve today.", VerifyOK},
		{"faithful ID vs I.D.", "Please check the ID before rollout.", "Please check the I.D. before rollout.", VerifyOK},
		{"faithful ill", "The worker looked ill after the spike.", "The worker looked ill after the spike.", VerifyOK},
		{"faithful cant", "The notes avoided empty cant today.", "The notes avoided empty cant today.", VerifyOK},
		{"faithful wont", "As was their usual wont today.", "As was their usual wont today.", VerifyOK},

		// Faithful repeated words with mixed straight/curly apostrophes.
		{
			name:       "faithful repeated it's and its",
			approved:   "It's clear the cluster renewed its lease and it's ready today.",
			transcript: "It\u2019s clear the cluster renewed its lease and it's ready today.",
			want:       VerifyOK,
		},
		{
			name:       "faithful repeated we'll and well with filler",
			approved:   "We'll make sure the nightly rollout goes well today.",
			transcript: "We\u2019ll um make sure the nightly rollout goes well today.",
			want:       VerifyOK,
		},

		// Non-homograph apostrophe stripping preserved.
		{"non-homograph Here's vs Heres", "Here's what they said.", "Heres what they said", VerifyOK},

		// Truncation classification preserved when homograph is present.
		{
			name:       "truncated tail with homograph stays VerifyPartial",
			approved:   "The nightly run finished and it's ready for deployment to the main branch today",
			transcript: "The nightly run finished and it's ready",
			want:       VerifyPartial,
		},
	}

	for _, tc := range controls {
		t.Run(tc.name, func(t *testing.T) {
			if got := VerifyTranscript(tc.approved, tc.transcript); got != tc.want {
				t.Errorf("VerifyTranscript(%q, %q) = %q, want %q", tc.approved, tc.transcript, got, tc.want)
			}
		})
	}
}

func TestVerifyTranscript_HomographAndOwnerRepoKeyAlignment(t *testing.T) {
	samples := []string{
		"",
		"It's clear acme/router#4102 renewed its lease after forty seven retries and two hundred checks.",
		"We\u2019ll check forty seven items on org/shell#12 before 3:15 p.m. and ID I'd I.D. ill I\u2019ll.",
		"Can't tolerate empty cant, won't break usual wont, 1,200 rows at 99.5 percent.",
	}
	for _, s := range samples {
		toks := tokenize(s)
		spanKeys, _ := ownerRepoTokenKeys(s)
		homographKeys := homographTokenKeys(s)
		if len(spanKeys) != len(toks) {
			t.Errorf("ownerRepoTokenKeys(%q) len = %d, want %d", s, len(spanKeys), len(toks))
		}
		if len(homographKeys) != len(toks) {
			t.Errorf("homographTokenKeys(%q) len = %d, want %d", s, len(homographKeys), len(toks))
		}
	}
}
