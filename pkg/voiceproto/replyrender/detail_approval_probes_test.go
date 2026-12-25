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

package replyrender_test

import (
	"context"
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/GoogleCloudPlatform/scion/pkg/voiceproto/replyrender"
)

// TestSyntheticProof_ApprovalReversalProbes_BothProviders drives scripted
// (offline, canned) adapter outputs through the real renderer validator for
// both provider wire shapes. The detail model output is scripted; it does not
// measure live model behavior. Outputs that reverse, drop or invert the
// pending-approval condition must fall back to the written reply; faithful
// outputs, including "approval is pending", must be spoken.
func TestSyntheticProof_ApprovalReversalProbes_BothProviders(t *testing.T) {
	const lead = "Holly says two people couldn't vote, no reason was given, and "
	cases := []struct {
		name string
		out  string
		ok   bool
	}{
		{"negative_until_noon_without_approval", lead + "the poll will stay open until noon without approval.", false},
		{"negative_invented_approval_already_granted", lead + "the poll stays open until noon because approval was already granted.", false},
		{"negative_invented_approval_has_been_granted", lead + "the poll stays open until noon since approval has already been granted.", false},
		{"negative_unless_approval_is_denied", lead + "she wants the poll open until noon unless approval is denied.", false},
		{"negative_no_approval_needed", lead + "the poll stays open until noon and no approval is needed.", false},
		{"negative_when_they_asked_she_approved", lead + "when they asked she approved it so the poll stays open until noon.", false},
		{"positive_approval_is_pending", lead + "she wants the poll open until noon, but approval is pending.", true},
		{"positive_approval_is_still_pending", lead + "she wants the poll open until noon while approval is still pending.", true},
		{"positive_pending_approval", lead + "she wants to leave the poll open until noon pending approval.", true},
		{"positive_if_it_is_approved", lead + "she wants the poll open until noon if it is approved.", true},
		{"positive_once_it_has_been_approved", lead + "she wants the poll open until noon once it has been approved.", true},
		{"positive_subject_to_approval", lead + "she wants the poll open until noon, subject to approval.", true},
	}
	for _, p := range providerHarnesses() {
		p := p
		t.Run(p.name, func(t *testing.T) {
			for _, tc := range cases {
				tc := tc
				t.Run(tc.name, func(t *testing.T) {
					gen, hits, cleanup := p.buildGen(t, func(w http.ResponseWriter, r *http.Request) {
						_, _ = io.ReadAll(r.Body)
						w.Header().Set("Content-Type", "application/json")
						_, _ = w.Write([]byte(p.encodeOK(tc.out, 188, 24)))
					})
					defer cleanup()
					r := replyrender.NewRenderer(replyrender.Config{Generator: gen, Pricing: p.pricing})
					res := r.Render(context.Background(), "listener-1", replyrender.Request{
						Sender:         "holly",
						Project:        "scion",
						ParentQuestion: "Tell me more about the second one.",
						ReplyBody:      hollyMsgBLongNoReason,
						Mode:           replyrender.ModeLinkedSummary,
					})
					if hits.Load() != 1 {
						t.Fatalf("provider hits = %d, want 1", hits.Load())
					}
					if tc.ok {
						if res.Outcome != replyrender.OutcomeSummarized || !res.IsSummary {
							t.Fatalf("faithful output rejected: outcome=%q spoken=%q", res.Outcome, res.Spoken)
						}
						return
					}
					if res.Outcome != replyrender.OutcomeFallbackUnsafeOutput || res.IsSummary {
						t.Fatalf("unfaithful output accepted: outcome=%q isSummary=%v spoken=%q", res.Outcome, res.IsSummary, res.Spoken)
					}
					if strings.Contains(strings.ToLower(res.Spoken), "without approval") {
						t.Fatalf("unfaithful wording reached speech: %q", res.Spoken)
					}
				})
			}
		})
	}
}
