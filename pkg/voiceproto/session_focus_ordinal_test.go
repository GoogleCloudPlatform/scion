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

package voiceproto

import (
	"context"
	"fmt"
	"testing"

	"github.com/GoogleCloudPlatform/scion/pkg/voiceproto/recall"
)

var focusOrdinalWords = []string{
	"first", "second", "third", "fourth", "fifth", "sixth",
	"seventh", "eighth", "ninth", "tenth", "eleventh", "twelfth",
}

func TestFocusOrdinal_ThroughMaxRecapItems(t *testing.T) {
	if len(focusOrdinalWords) != maxCatchupRecapItems {
		t.Fatalf("test words cover %d ordinals, want %d", len(focusOrdinalWords), maxCatchupRecapItems)
	}
	for i, w := range focusOrdinalWords {
		idx, found := focusOrdinal("tell me more about the "+w+" one", maxCatchupRecapItems)
		if !found || idx != i {
			t.Errorf("%s: idx=%d found=%v, want %d", w, idx, found, i)
		}
	}
	if idx, found := focusOrdinal("the thirteenth one", 12); found {
		t.Errorf("thirteenth must not parse as an ordinal, got idx=%d", idx)
	}
}

func focusLedgerFacts(n int) []recall.Fact {
	f := make([]recall.Fact, 0, n)
	for i := 0; i < n; i++ {
		id := fmt.Sprintf("M%02d", i+1)
		f = append(f, recall.Fact{Kind: recall.FactReply, MessageID: id, AgentID: "agent-" + id, Verified: true, Speaker: "Agent" + id})
	}
	return f
}

// TestBuildRecallQuery_FocusOrdinalLargeLedgers pins ordinals 6-12 for detail
// and exact follow-ups after a new arrival, plus out-of-range clarification.
func TestBuildRecallQuery_FocusOrdinalLargeLedgers(t *testing.T) {
	repliesCall := &recall.ReadCall{Args: recall.ReadArgs{Facts: []recall.FactRequest{{Kind: recall.KindReplies}}}}
	for _, n := range []int{6, 12} {
		for _, exact := range []bool{false, true} {
			for i := 0; i < n; i++ {
				w := focusOrdinalWords[i]
				name := fmt.Sprintf("n%d_exact%v_%s", n, exact, w)
				t.Run(name, func(t *testing.T) {
					d := NewSimDispatcher(nil)
					s, _ := s5SetupSession(t, NewSimProvider(), d, &s5TestRecaller{})
					s.mu.Lock()
					s.recordFocusedSourcesLocked("u", focusLedgerFacts(n))
					s.mu.Unlock()
					if err := s.DeliverDelayedReply(context.Background(), IncomingReply{
						MessageID: "NEW", Sender: "AgentNew", SenderAgentID: "agent-NEW", Project: "p", Summary: "Build finished.", ParentVerified: true,
					}); err != nil {
						t.Fatal(err)
					}
					s.mu.Lock()
					defer s.mu.Unlock()
					utt := "tell me more about the " + w + " one"
					if exact {
						utt = "what exactly did the " + w + " one say?"
					}
					q, pre, _, cands := s.buildRecallQueryLocked(repliesCall, exact, utt)
					want := fmt.Sprintf("M%02d", i+1)
					if q.SourceRef == nil || q.SourceRef.MessageID != want || pre != nil || len(cands) != 0 {
						t.Fatalf("ref=%+v pre=%v cands=%d, want bound %s", q.SourceRef, pre, len(cands), want)
					}
					if len(d.SentDMs()) != 0 {
						t.Fatal("unexpected send")
					}
				})
			}
		}
	}

	outOfRange := []struct {
		n   int
		utt string
	}{
		{6, "tell me more about the seventh one"},
		{6, "tell me more about the twelfth one"},
		{12, "tell me more about the thirteenth one"},
	}
	for _, tc := range outOfRange {
		for _, exact := range []bool{false, true} {
			t.Run(fmt.Sprintf("out_of_range_n%d_exact%v_%s", tc.n, exact, tc.utt), func(t *testing.T) {
				s, _ := s5SetupSession(t, NewSimProvider(), NewSimDispatcher(nil), &s5TestRecaller{})
				s.mu.Lock()
				defer s.mu.Unlock()
				s.recordFocusedSourcesLocked("u", focusLedgerFacts(tc.n))
				q, pre, _, cands := s.buildRecallQueryLocked(repliesCall, exact, tc.utt)
				if q.SourceRef != nil {
					t.Fatalf("out-of-range ordinal bound %+v", q.SourceRef)
				}
				if pre == nil && len(cands) == 0 {
					t.Fatal("out-of-range ordinal must ask for clarification")
				}
			})
		}
	}
}
