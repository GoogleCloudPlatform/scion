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

// Private offline F1 rehearsal R2 additions (overlay only; never committed):
// an ordinal resolves against the full current ledger, unavailable slots
// included, and a position outside it ends the turn as unavailable. It never
// yields candidates for a sole-survivor fallback and never reaches an unbound
// newest read.

import (
	"strings"
	"testing"
)

var f1r2OutOfRange = []struct {
	name, utt, caption string
}{
	{"exact", "what exactly did the fourth one say", "The original reply is unavailable."},
	{"detail", "tell me more about the fourth one", "I don't have a reply I can share for that."},
}

// f1r2AssertTerminal checks an out-of-range ordinal ended with the unavailable
// copy and touched nothing: no Hub read, no binding, no quote, no audio.
func f1r2AssertTerminal(t *testing.T, r f1Turn, caption string) {
	t.Helper()
	if len(r.newQueries) != 0 {
		t.Errorf("RED: out-of-range ordinal reached the Hub (%d reads, bound %v): %s", len(r.newQueries), r.boundTo(), r)
	}
	if r.verified() {
		t.Errorf("RED: out-of-range ordinal produced a verified answer: %s", r)
	}
	f1AssertNoQuote(t, r, "A1", "A2", "B1", "D")
	if r.frames != 0 {
		t.Errorf("RED: %d audio frames for an out-of-range ordinal (want 0): %s", r.frames, r)
	}
	if !r.captionHas(caption) {
		t.Errorf("caption: want %q: %s", caption, r)
	}
}

func TestVM12717F1R2_OutOfRangeOrdinal(t *testing.T) {
	for _, c := range f1r2OutOfRange {
		t.Run("refused_focus/"+c.name, func(t *testing.T) {
			e := newF1Env(t)
			e.withRecap() // A1(Ann), A2(Cam), B1(Bob)
			e.f1Revoke("agent_ann")
			e.f1Revoke("agent_cam")
			if fr := e.f1CardAction(CardActionFocus, "A2"); len(fr.errors) == 0 || fr.errors[0].Code != ErrCodeFocusUnavailable {
				t.Fatalf("want focus_unavailable, got %s", fr)
			}
			f1r2AssertTerminal(t, e.f1Say(c.utt), c.caption)
			e.noSends()
		})
		t.Run("no_refusal_one_survivor/"+c.name, func(t *testing.T) {
			// Ledger still holds three available slots; the recheck would
			// leave Bob as the sole survivor.
			e := newF1Env(t)
			e.withRecap()
			e.f1Revoke("agent_ann")
			e.f1Revoke("agent_cam")
			f1r2AssertTerminal(t, e.f1Say(c.utt), c.caption)
			e.noSends()
		})
		t.Run("no_refusal_no_revocation/"+c.name, func(t *testing.T) {
			e := newF1Env(t)
			e.withRecap()
			f1r2AssertTerminal(t, e.f1Say(c.utt), c.caption)
			e.noSends()
		})
		t.Run("missing_ledger_after_reconnect/"+c.name, func(t *testing.T) {
			e := newF1Env(t)
			e.withRecap()
			e.f1Reconnect()
			if slots := e.f1LedgerSlots(); len(slots) != 0 {
				t.Fatalf("ledger survived reconnect: %q", slots)
			}
			f1r2AssertTerminal(t, e.f1Say(c.utt), c.caption)
			e.noSends()
		})
		t.Run("already_pruned_slots_recheck/"+c.name, func(t *testing.T) {
			e := newF1Env(t)
			e.withRecap()
			e.f1Revoke("agent_bob")
			if r := e.f1Say("what exactly did it say"); len(r.boundTo()) != 0 || r.verified() {
				t.Fatalf("setup ambiguous recheck: %s", r)
			}
			want := "A1|agent_ann|Ann|yard,A2|agent_cam|Cam|yard,|||"
			if got := strings.Join(e.f1LedgerSlots(), ","); got != want {
				t.Fatalf("pruned slots %q, want %q", got, want)
			}
			f1r2AssertTerminal(t, e.f1Say(c.utt), c.caption)
			e.noSends()
		})
		t.Run("already_pruned_slots_mid_recap/"+c.name, func(t *testing.T) {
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
			f1r2AssertTerminal(t, e.f1Say(c.utt), c.caption)
			e.noSends()
		})
	}

	// Positive controls: a valid position still binds the heard item.
	third := func(t *testing.T, e *probeEnv, utt string) {
		t.Helper()
		r := e.f1Say(utt)
		if got := r.boundTo(); len(got) != 1 || got[0] != "B1" || !r.verified() || !r.captionHas(f1Quotes["B1"]) || r.frames == 0 {
			t.Errorf("valid third position should bind B1 with audio: %s", r)
		}
		f1AssertNoQuote(t, r, "A1", "A2")
	}
	for _, utt := range []string{"what exactly did the third one say", "tell me more about the third one"} {
		name := strings.ReplaceAll(utt, " ", "_")
		t.Run("positive/refused_focus/"+name, func(t *testing.T) {
			e := newF1Env(t)
			e.withRecap()
			e.f1Revoke("agent_ann")
			e.f1Revoke("agent_cam")
			e.f1CardAction(CardActionFocus, "A2")
			third(t, e, utt)
		})
		t.Run("positive/no_refusal/"+name, func(t *testing.T) {
			e := newF1Env(t)
			e.withRecap()
			e.f1Revoke("agent_ann")
			e.f1Revoke("agent_cam")
			third(t, e, utt)
		})
		t.Run("positive/pruned_slots/"+name, func(t *testing.T) {
			e := newF1Env(t)
			e.f1WithLiveRecap()
			e.f1Revoke("agent_cam")
			e.s.InterruptRecapOnAccessLoss("agent_cam")
			var d f1Turn
			e.f1Drain(&d)
			third(t, e, utt)
		})
	}
	t.Run("positive/no_refusal_unqualified_survivor", func(t *testing.T) {
		e := newF1Env(t)
		e.withRecap()
		e.f1Revoke("agent_ann")
		e.f1Revoke("agent_cam")
		r := e.f1Say("tell me more")
		if got := r.boundTo(); len(got) != 1 || got[0] != "B1" || !r.verified() {
			t.Errorf("unqualified detail without refusal should keep the survivor rule (B1): %s", r)
		}
		f1AssertNoQuote(t, r, "A1", "A2")
	})
}
