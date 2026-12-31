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

// Private offline F1 rehearsal R3 additions (overlay only; never committed):
// a follow-up that names a position and carries a confirmed speaker or project
// hint selects the slot at that position in the presented order, and every
// confirmed hint must agree with that slot. The ledger is never filtered or
// renumbered by hint, a matching speaker in another slot is never substituted,
// and the turn never widens to an unbound read. Unconfirmed model hints are
// ignored and non-positional confirmed hints keep their existing path.

import (
	"context"
	"fmt"
	"strings"
	"testing"

	"github.com/GoogleCloudPlatform/scion/pkg/voiceproto/recall"
)

// f1r3Hint re-registers both scripted read routes so the model call carries
// the given hints, as a real provider would after hearing a named speaker or
// project.
func f1r3Hint(e *probeEnv, target, project string) {
	answer := func(f recall.Facts) (SpokenResponse, error) {
		if len(f.Facts) == 1 {
			return SpokenResponse{Text: fmt.Sprintf("The %s agent said %s", f.Facts[0].Speaker, f.Facts[0].QuotedText), FrameCount: 3}, nil
		}
		return SpokenResponse{Text: "I am not sure which one.", FrameCount: 3}, nil
	}
	req := recall.FactRequest{Kind: recall.KindReplies, Limit: 1, TargetHint: target, ProjectHint: project}
	exact := req
	exact.Exact = true
	e.prov.RegisterReadRoute("tell me more", ReadScript{Args: recall.ReadArgs{Facts: []recall.FactRequest{req}}, Answer: answer})
	e.prov.RegisterReadRoute("exactly", ReadScript{Args: recall.ReadArgs{Facts: []recall.FactRequest{exact}}, Answer: answer})
}

// f1r3Utt phrases a positional follow-up with a trailing qualifier ("from
// Bob", "in yard") as an exact or a detail turn.
func f1r3Utt(exact bool, pos, qual string) string {
	if exact {
		return "what exactly did the " + pos + " one " + qual + " say"
	}
	return "tell me more about the " + pos + " one " + qual
}

func f1r3Caption(exact bool) string {
	if exact {
		return "The original reply is unavailable."
	}
	return "I don't have a reply I can share for that."
}

// f1r3AssertTerminal checks a hinted ordinal ended with the unavailable copy
// and touched nothing: no Hub read, no binding, no quote, no audio, ledger
// unchanged.
func f1r3AssertTerminal(t *testing.T, e *probeEnv, r f1Turn, exact bool, ledgerBefore string) {
	t.Helper()
	if len(r.newQueries) != 0 {
		t.Errorf("RED: hinted ordinal reached the Hub (%d reads, bound %v): %s", len(r.newQueries), r.boundTo(), r)
	}
	if r.verified() {
		t.Errorf("RED: hinted ordinal produced a verified answer: %s", r)
	}
	f1AssertNoQuote(t, r, "A1", "A2", "B1", "D")
	if r.frames != 0 {
		t.Errorf("RED: %d audio frames for a terminal hinted ordinal (want 0): %s", r.frames, r)
	}
	if !r.captionHas(f1r3Caption(exact)) {
		t.Errorf("caption: want %q: %s", f1r3Caption(exact), r)
	}
	if got := strings.Join(e.f1LedgerSlots(), ","); got != ledgerBefore {
		t.Errorf("ledger changed: %q, want %q", got, ledgerBefore)
	}
}

// f1r3AssertBinds checks a hinted ordinal bound exactly the slot it named and
// quoted only that slot.
func f1r3AssertBinds(t *testing.T, r f1Turn, want string) {
	t.Helper()
	if got := r.boundTo(); len(got) != 1 || got[0] != want || !r.verified() || !r.captionHas(f1Quotes[want]) || r.frames == 0 {
		t.Errorf("want %s bound, verified, quoted, with audio: %s", want, r)
	}
	var others []string
	for _, id := range []string{"A1", "A2", "B1", "D"} {
		if id != want {
			others = append(others, id)
		}
	}
	f1AssertNoQuote(t, r, others...)
}

func TestVM12717F1R3_HintedOrdinal(t *testing.T) {
	for _, exact := range []bool{true, false} {
		route := "detail"
		if exact {
			route = "exact"
		}
		// Ledger after withRecap: A1@Ann, A2@Cam, B1@Bob, all project yard.
		binds := []struct {
			name, target, project, pos, qual, want string
		}{
			{"speaker_third_bob", "Bob", "", "third", "from Bob", "B1"},
			{"speaker_last_bob", "Bob", "", "last", "from Bob", "B1"},
			{"speaker_first_ann", "Ann", "", "first", "from Ann", "A1"},
			{"speaker_second_cam", "Cam", "", "second", "from Cam", "A2"},
			{"project_only_second_yard", "", "yard", "second", "in yard", "A2"},
			{"speaker_and_project_third", "Bob", "yard", "third", "from Bob in yard", "B1"},
		}
		for _, c := range binds {
			t.Run("binds/"+c.name+"/"+route, func(t *testing.T) {
				e := newF1Env(t)
				e.withRecap()
				f1r3Hint(e, c.target, c.project)
				f1r3AssertBinds(t, e.f1Say(f1r3Utt(exact, c.pos, c.qual)), c.want)
				e.noSends()
			})
		}
		// Duplicate-speaker ledger established via production explicit-list
		// presentation ("any replies" -> A1@Ann, B1@Bob, A2@Ann) after a
		// grouped same-sender recap that leaves ordinals unbound.
		withDupAnnList := func(t *testing.T) *probeEnv {
			e := newF1Env(t)
			f := e.rec.byMsgID["A2"]
			f.Speaker, f.AgentID = "Ann", "agent_ann"
			e.rec.byMsgID["A2"] = f
			e.prov.recapTranscript = "Ann picked basil for the window and thyme for the border. Bob picked mint for the patio."
			if err := e.s.DeliverInitialBacklog(context.Background(), []IncomingReply{
				probeIncoming("A1", "Ann", "agent_ann", "Basil.", 3),
				probeIncoming("B1", "Bob", "agent_bob", "Mint.", 2),
				probeIncoming("A2", "Ann", "agent_ann", "Thyme.", 1),
			}); err != nil {
				t.Fatal(err)
			}
			var recap f1Turn
			e.f1Drain(&recap)
			if got := e.s.FocusedAnswerSources(); len(got) != 0 {
				t.Fatalf("grouped same-sender recap must stay unbound, got %+v", got)
			}
			e.turn("transcript", "any replies", &SpokenPlayIntent{Kind: SpokenPlayList})
			return e
		}
		for _, c := range []struct{ name, pos, want string }{
			{"duplicate_speaker_first_ann", "first", "A1"},
			{"duplicate_speaker_third_ann", "third", "A2"},
		} {
			t.Run("binds/"+c.name+"/"+route, func(t *testing.T) {
				e := withDupAnnList(t)
				f1r3Hint(e, "Ann", "")
				f1r3AssertBinds(t, e.f1Say(f1r3Utt(exact, c.pos, "from Ann")), c.want)
				e.noSends()
			})
		}
		t.Run("terminal/duplicate_speaker_second_ann/"+route, func(t *testing.T) {
			e := withDupAnnList(t)
			f1r3Hint(e, "Ann", "")
			before := strings.Join(e.f1LedgerSlots(), ",")
			f1r3AssertTerminal(t, e, e.f1Say(f1r3Utt(exact, "second", "from Ann")), exact, before)
			e.noSends()
		})
		terminal := []struct {
			name, target, project, pos, qual string
		}{
			// The slot at the position belongs to someone else: never
			// substitute the hinted speaker's other slot.
			{"mismatch_second_bob", "Bob", "", "second", "from Bob"},
			{"mismatch_first_bob", "Bob", "", "first", "from Bob"},
			{"mismatch_third_ann", "Ann", "", "third", "from Ann"},
			{"out_of_range_fourth_bob", "Bob", "", "fourth", "from Bob"},
			{"out_of_range_fourth_ann", "Ann", "", "fourth", "from Ann"},
			{"project_only_mismatch_garden", "", "garden", "second", "in garden"},
			{"project_out_of_range_yard", "", "yard", "fifth", "in yard"},
			{"speaker_ok_project_mismatch", "Bob", "garden", "third", "from Bob in garden"},
		}
		for _, c := range terminal {
			t.Run("terminal/"+c.name+"/"+route, func(t *testing.T) {
				e := newF1Env(t)
				e.withRecap()
				f1r3Hint(e, c.target, c.project)
				before := strings.Join(e.f1LedgerSlots(), ",")
				f1r3AssertTerminal(t, e, e.f1Say(f1r3Utt(exact, c.pos, c.qual)), exact, before)
				e.noSends()
			})
		}
		t.Run("terminal/missing_ledger_after_reconnect/"+route, func(t *testing.T) {
			e := newF1Env(t)
			e.withRecap()
			e.f1Reconnect()
			if slots := e.f1LedgerSlots(); len(slots) != 0 {
				t.Fatalf("ledger survived reconnect: %q", slots)
			}
			f1r3Hint(e, "Ann", "")
			f1r3AssertTerminal(t, e, e.f1Say(f1r3Utt(exact, "second", "from Ann")), exact, "")
			e.noSends()
		})
		// Mid-recap access loss on confirmed recap leaves [A1,x,B1]: positions hold.
		pruned := func(t *testing.T) *probeEnv {
			e := newF1Env(t)
			e.f1WithLiveRecap()
			e.f1Revoke("agent_cam")
			e.s.InterruptRecapOnAccessLoss("agent_cam")
			var d f1Turn
			e.f1Drain(&d)
			want := "A1|agent_ann|Ann|yard,|||,B1|agent_bob|Bob|yard"
			if got := strings.Join(e.f1LedgerSlots(), ","); got != want {
				t.Fatalf("pruned slots %q, want %q", got, want)
			}
			return e
		}
		t.Run("pruned/third_bob_binds/"+route, func(t *testing.T) {
			e := pruned(t)
			f1r3Hint(e, "Bob", "")
			f1r3AssertBinds(t, e.f1Say(f1r3Utt(exact, "third", "from Bob")), "B1")
		})
		for _, c := range []struct{ name, target, pos, qual string }{
			{"second_cam_unavailable_slot", "Cam", "second", "from Cam"},
			{"second_bob_unavailable_slot", "Bob", "second", "from Bob"},
			{"fourth_bob_out_of_range", "Bob", "fourth", "from Bob"},
		} {
			t.Run("pruned/"+c.name+"/"+route, func(t *testing.T) {
				e := pruned(t)
				f1r3Hint(e, c.target, "")
				before := strings.Join(e.f1LedgerSlots(), ",")
				f1r3AssertTerminal(t, e, e.f1Say(f1r3Utt(exact, c.pos, c.qual)), exact, before)
				e.noSends()
			})
		}
		// After a refused explicit focus (Ann & Cam revoked, focus A2 refused),
		// an explicit position whose hint agrees recovers; one whose hint
		// disagrees stays terminal and does not block a later agreeing turn.
		refused := func(t *testing.T) *probeEnv {
			e := newF1Env(t)
			e.withRecap()
			e.f1Revoke("agent_ann")
			e.f1Revoke("agent_cam")
			if fr := e.f1CardAction(CardActionFocus, "A2"); len(fr.errors) == 0 || fr.errors[0].Code != ErrCodeFocusUnavailable {
				t.Fatalf("want focus_unavailable, got %s", fr)
			}
			return e
		}
		t.Run("refused_focus/third_bob_recovers/"+route, func(t *testing.T) {
			e := refused(t)
			f1r3Hint(e, "Bob", "")
			f1r3AssertBinds(t, e.f1Say(f1r3Utt(exact, "third", "from Bob")), "B1")
			e.noSends()
		})
		t.Run("refused_focus/mismatch_second_bob_terminal/"+route, func(t *testing.T) {
			e := refused(t)
			f1r3Hint(e, "Bob", "")
			before := strings.Join(e.f1LedgerSlots(), ",")
			f1r3AssertTerminal(t, e, e.f1Say(f1r3Utt(exact, "second", "from Bob")), exact, before)
			e.noSends()
		})
		t.Run("refused_focus/mismatch_then_matching_recovers/"+route, func(t *testing.T) {
			e := refused(t)
			f1r3Hint(e, "Bob", "")
			before := strings.Join(e.f1LedgerSlots(), ",")
			f1r3AssertTerminal(t, e, e.f1Say(f1r3Utt(exact, "first", "from Bob")), exact, before)
			f1r3AssertBinds(t, e.f1Say(f1r3Utt(exact, "third", "from Bob")), "B1")
			e.noSends()
		})
		t.Run("refused_focus/matching_revoked_slot_not_quoted/"+route, func(t *testing.T) {
			// Position and hint agree on A2, but Cam lost access: the bound
			// read is re-authorized and nothing is quoted or verified.
			e := refused(t)
			f1r3Hint(e, "Cam", "")
			r := e.f1Say(f1r3Utt(exact, "second", "from Cam"))
			if got := r.boundTo(); len(got) > 1 || (len(got) == 1 && got[0] != "A2") {
				t.Errorf("RED: bound %v, want at most A2: %s", got, r)
			}
			if r.verified() || r.frames != 0 {
				t.Errorf("RED: revoked slot verified or spoke: %s", r)
			}
			f1AssertNoQuote(t, r, "A1", "A2", "B1", "D")
			e.noSends()
		})
		// An unconfirmed model hint is ignored: the plain ordinal rules apply.
		t.Run("unconfirmed_hint/second_binds_by_position/"+route, func(t *testing.T) {
			e := newF1Env(t)
			e.withRecap()
			f1r3Hint(e, "Bob", "")
			f1r3AssertBinds(t, e.f1Say(f1r3Utt(exact, "second", "")), "A2")
		})
		t.Run("unconfirmed_hint/fourth_terminal/"+route, func(t *testing.T) {
			e := newF1Env(t)
			e.withRecap()
			f1r3Hint(e, "Bob", "")
			before := strings.Join(e.f1LedgerSlots(), ",")
			f1r3AssertTerminal(t, e, e.f1Say(f1r3Utt(exact, "fourth", "")), exact, before)
			e.noSends()
		})
	}

	// Non-positional confirmed hints keep their existing path.
	t.Run("non_positional/exact_bob_binds_by_speaker", func(t *testing.T) {
		e := newF1Env(t)
		e.withRecap()
		f1r3Hint(e, "Bob", "")
		f1r3AssertBinds(t, e.f1Say("what exactly did Bob say"), "B1")
	})
	t.Run("non_positional/exact_ann_duplicate_clarifies", func(t *testing.T) {
		e := newF1Env(t)
		f := e.rec.byMsgID["A2"]
		f.Speaker, f.AgentID = "Ann", "agent_ann"
		e.rec.byMsgID["A2"] = f
		e.withAwayArrivals()
		e.turn("transcript", "any replies", &SpokenPlayIntent{Kind: SpokenPlayList})
		f1r3Hint(e, "Ann", "")
		r := e.f1Say("what exactly did Ann say")
		if len(r.boundTo()) != 0 || r.verified() {
			t.Errorf("two Ann slots without a position must not bind one: %s", r)
		}
		f1AssertNoQuote(t, r, "A1", "A2", "B1")
	})
	t.Run("non_positional/detail_bob_hinted_read", func(t *testing.T) {
		e := newF1Env(t)
		e.withRecap()
		f1r3Hint(e, "Bob", "")
		r := e.f1Say("tell me more about Bob")
		if len(r.newQueries) != 1 || r.newQueries[0].SourceRef != nil {
			t.Fatalf("want one hint-driven read, got %s", r)
		}
		if reqs := r.newQueries[0].Requests; len(reqs) != 1 || reqs[0].TargetHint != "Bob" {
			t.Errorf("hinted read lost its target hint: %+v", reqs)
		}
	})
}

// threadBindProjectFacts is a three-slot ledger with a repeated project.
func threadBindProjectFacts() []recall.Fact {
	var f []recall.Fact
	for _, c := range []struct{ id, project string }{{"A", "alpha"}, {"B", "beta"}, {"C", "alpha"}} {
		f = append(f, recall.Fact{Kind: recall.FactReply, MessageID: c.id, AgentID: "agent-" + c.id, Verified: true, Speaker: "Agent" + c.id, Project: c.project})
	}
	return f
}

// TestVM12717F1R3_HintedOrdinalQuery pins the query builder directly,
// including the designer scenario: "third one from AgentC" binds C, any other
// position with that hint is terminal.
func TestVM12717F1R3_HintedOrdinalQuery(t *testing.T) {
	cases := []struct {
		name, target, project, pos, qual string
		facts                            func() []recall.Fact
		want                             string // "" = terminal unavailable
	}{
		{"agentc_third", "AgentC", "", "third", "from AgentC", threadBindFacts, "C"},
		{"agentc_last", "AgentC", "", "last", "from AgentC", threadBindFacts, "C"},
		{"agentc_second", "AgentC", "", "second", "from AgentC", threadBindFacts, ""},
		{"agentc_first", "AgentC", "", "first", "from AgentC", threadBindFacts, ""},
		{"agentc_fourth", "AgentC", "", "fourth", "from AgentC", threadBindFacts, ""},
		{"project_beta_second", "", "beta", "second", "in beta", threadBindProjectFacts, "B"},
		{"project_alpha_first", "", "alpha", "first", "in alpha", threadBindProjectFacts, "A"},
		{"project_alpha_third", "", "alpha", "third", "in alpha", threadBindProjectFacts, "C"},
		{"project_beta_third", "", "beta", "third", "in beta", threadBindProjectFacts, ""},
		{"project_alpha_second", "", "alpha", "second", "in alpha", threadBindProjectFacts, ""},
		{"speaker_and_project_agree", "AgentB", "beta", "second", "from AgentB in beta", threadBindProjectFacts, "B"},
		{"speaker_agrees_project_not", "AgentC", "beta", "third", "from AgentC in beta", threadBindProjectFacts, ""},
	}
	for _, exact := range []bool{true, false} {
		route := "detail"
		if exact {
			route = "exact"
		}
		for _, c := range cases {
			t.Run(c.name+"/"+route, func(t *testing.T) {
				s, _ := s5SetupSession(t, NewSimProvider(), NewSimDispatcher(nil), &s5TestRecaller{})
				s.mu.Lock()
				defer s.mu.Unlock()
				s.recordFocusedSourcesLocked("u", c.facts())
				call := &recall.ReadCall{Args: recall.ReadArgs{Facts: []recall.FactRequest{{Kind: recall.KindReplies, TargetHint: c.target, ProjectHint: c.project}}}}
				q, pre, reason, cands := s.buildRecallQueryLocked(call, exact, f1r3Utt(exact, c.pos, c.qual))
				if len(cands) != 0 {
					t.Fatalf("hinted ordinal returned candidates %v", cands)
				}
				if c.want == "" {
					if q.SourceRef != nil || pre == nil || pre.Status != recall.StatusEmpty || reason != recall.FallbackReasonOriginalUnavailable {
						t.Errorf("want terminal unavailable, got ref=%+v pre=%+v reason=%q", q.SourceRef, pre, reason)
					}
					return
				}
				if pre != nil || q.SourceRef == nil || q.SourceRef.MessageID != c.want || q.SourceRef.AgentID != "agent-"+c.want {
					t.Errorf("want bound %s, got ref=%+v pre=%+v reason=%q", c.want, q.SourceRef, pre, reason)
				}
			})
		}
	}
	// No ledger at all (reconnect): terminal, never an unbound read.
	for _, exact := range []bool{true, false} {
		t.Run("missing_ledger/"+map[bool]string{true: "exact", false: "detail"}[exact], func(t *testing.T) {
			s, _ := s5SetupSession(t, NewSimProvider(), NewSimDispatcher(nil), &s5TestRecaller{})
			s.mu.Lock()
			defer s.mu.Unlock()
			call := &recall.ReadCall{Args: recall.ReadArgs{Facts: []recall.FactRequest{{Kind: recall.KindReplies, TargetHint: "AgentC"}}}}
			q, pre, _, cands := s.buildRecallQueryLocked(call, exact, f1r3Utt(exact, "third", "from AgentC"))
			if q.SourceRef != nil || pre == nil || pre.Status != recall.StatusEmpty || len(cands) != 0 {
				t.Errorf("want terminal unavailable, got ref=%+v pre=%+v cands=%v", q.SourceRef, pre, cands)
			}
		})
	}
}
