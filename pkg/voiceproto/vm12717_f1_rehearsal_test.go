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

// Private offline F1 rehearsal additions for #12717 (overlay only; never
// committed). Extends the archived red proof with design e910e418 items:
// C3 (no substitution after a refused explicit focus), late prior-epoch write
// fencing, and unavailable positions without reindexing. Expectations are
// spec literals; nothing here calls the code under test to compute them.

import (
	"context"
	"fmt"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/voiceproto/recall"
)

// stallRecaller wraps the probe recaller and parks exactly one armed call
// until released, so a turn from epoch N can be made to return after a
// reconnect has advanced the session to epoch N+1.
type stallRecaller struct {
	inner       *s5TestRecaller
	armRead     atomic.Bool
	armCheck    atomic.Bool
	entered     chan struct{}
	release     chan struct{}
	checkResult bool
}

func newStallRecaller(inner *s5TestRecaller) *stallRecaller {
	return &stallRecaller{inner: inner, entered: make(chan struct{}), release: make(chan struct{})}
}

func (r *stallRecaller) Read(ctx context.Context, q recall.Query) (recall.Facts, error) {
	if r.armRead.CompareAndSwap(true, false) {
		close(r.entered)
		<-r.release
	}
	return r.inner.Read(ctx, q)
}

func (r *stallRecaller) CheckAccess(ctx context.Context, facts []recall.Fact) (bool, error) {
	if r.armCheck.CompareAndSwap(true, false) {
		close(r.entered)
		<-r.release
		return r.checkResult, nil
	}
	return r.inner.CheckAccess(ctx, facts)
}

func (r *stallRecaller) waitEntered(t *testing.T) {
	t.Helper()
	select {
	case <-r.entered:
	case <-time.After(5 * time.Second):
		t.Fatal("stalled call never entered")
	}
}

// f1StartTurn admits a trusted-transcript turn and runs its commit in a
// goroutine. The returned channel closes when HandleInputEnd returns.
func (e *probeEnv) f1StartTurn(text string) <-chan error {
	e.t.Helper()
	e.n++
	uid := fmt.Sprintf("f1late%d", e.n)
	epoch := e.epoch
	if err := e.s.HandleInputStart(InputStartMessage{V: ProtocolVersion, Type: TypeInputStart, Epoch: epoch,
		UtteranceID: uid, StreamID: uint32(300 + e.n), Trigger: TriggerPTT, Audio: DefaultAudioFormat()}, "req_"+uid, text); err != nil {
		e.t.Fatalf("HandleInputStart: %v", err)
	}
	done := make(chan error, 1)
	go func() {
		done <- e.s.HandleInputEnd(context.Background(), InputEndMessage{V: ProtocolVersion, Type: TypeInputEnd, Epoch: epoch,
			UtteranceID: uid, StreamID: uint32(300 + e.n), Disposition: InputDispositionCommit, Reason: InputEndRelease})
	}()
	return done
}

func f1Await(t *testing.T, done <-chan error) {
	t.Helper()
	select {
	case err := <-done:
		if err != nil {
			t.Logf("stale turn returned: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("stale turn never returned")
	}
}

// f1LedgerSlots renders every focus position, including unavailable ones, so
// tests can check that positions are kept and that no content is retained.
func (e *probeEnv) f1LedgerSlots() []string {
	e.s.mu.Lock()
	defer e.s.mu.Unlock()
	if e.s.recall.focus == nil {
		return nil
	}
	var out []string
	for _, src := range e.s.recall.focus.Sources {
		out = append(out, fmt.Sprintf("%s|%s|%s|%s", src.MessageID, src.AgentID, src.Speaker, src.Project))
	}
	return out
}

func f1AssertNoQuote(t *testing.T, r f1Turn, ids ...string) {
	t.Helper()
	for _, id := range ids {
		if r.captionHas(f1Quotes[id]) {
			t.Errorf("RED: caption quotes %s (%q): %s", id, f1Quotes[id], r)
		}
	}
}

// C3: after an explicit focus refusal, an unqualified follow-up never quotes
// another item.
func TestVM12717F1R_C3_RefusedFocusNoSubstitution(t *testing.T) {
	refused := func(t *testing.T) *probeEnv {
		e := newF1Env(t)
		e.withRecap() // A1(Ann), A2(Cam), B1(Bob)
		e.f1Revoke("agent_ann")
		e.f1Revoke("agent_cam")
		fr := e.f1CardAction(CardActionFocus, "A2")
		if len(fr.errors) == 0 || fr.errors[0].Code != ErrCodeFocusUnavailable {
			t.Fatalf("want focus_unavailable, got %s", fr)
		}
		return e
	}
	for _, utt := range []string{"what exactly did it say", "tell me more", "tell me more about it"} {
		t.Run("unqualified/"+strings.ReplaceAll(utt, " ", "_"), func(t *testing.T) {
			e := refused(t)
			r := e.f1Say(utt)
			if got := r.boundTo(); len(got) != 0 {
				t.Errorf("RED: unqualified follow-up after refused focus bound %v (want no item)", got)
			}
			if r.verified() {
				t.Errorf("RED: verified answer after refused focus: %s", r)
			}
			f1AssertNoQuote(t, r, "A1", "A2", "B1")
			if r.frames != 0 {
				t.Errorf("RED: %d audio frames after refused focus (want 0): %s", r.frames, r)
			}
			if len(r.captions) == 0 {
				t.Errorf("no unavailable/clarification caption: %s", r)
			}
			e.noSends()
		})
	}
	t.Run("positive/fresh_card_select_B1_then_exact", func(t *testing.T) {
		e := refused(t)
		e.f1CardAction(CardActionSelected, "B1")
		r := e.f1Say("what exactly did it say")
		if got := r.boundTo(); len(got) != 1 || got[0] != "B1" || !r.verified() || !r.captionHas(f1Quotes["B1"]) || r.frames == 0 {
			t.Errorf("fresh explicit selection after refusal should proceed: %s", r)
		}
	})
	t.Run("positive/fresh_card_focus_B1_then_exact", func(t *testing.T) {
		e := refused(t)
		e.f1CardAction(CardActionFocus, "B1")
		r := e.f1Say("what exactly did it say")
		if got := r.boundTo(); len(got) != 1 || got[0] != "B1" || !r.verified() || !r.captionHas(f1Quotes["B1"]) || r.frames == 0 {
			t.Errorf("fresh explicit focus after refusal should proceed: %s", r)
		}
	})
	t.Run("positive/ordinal_third_is_qualified", func(t *testing.T) {
		e := refused(t)
		r := e.f1Say("what exactly did the third one say")
		if got := r.boundTo(); len(got) != 1 || got[0] != "B1" || !r.verified() || !r.captionHas(f1Quotes["B1"]) {
			t.Errorf("positional selection after refusal should bind the heard third item B1: %s", r)
		}
	})
	t.Run("positive/no_refusal_survivor_retained", func(t *testing.T) {
		// Ordinary multi-source survivor behaviour with no failed explicit
		// selection: the sole authorized recap item is still bound.
		e := newF1Env(t)
		e.withRecap()
		e.f1Revoke("agent_ann")
		e.f1Revoke("agent_cam")
		r := e.f1Say("what exactly did it say")
		if got := r.boundTo(); len(got) != 1 || got[0] != "B1" || !r.verified() || !r.captionHas(f1Quotes["B1"]) {
			t.Errorf("survivor rule without a refused selection should bind B1: %s", r)
		}
		f1AssertNoQuote(t, r, "A1", "A2")
	})
	t.Run("refusal_scoped_to_epoch", func(t *testing.T) {
		e := refused(t)
		e.f1Reconnect()
		e.f1CardAction(CardActionSelected, "B1")
		r := e.f1Say("what exactly did it say")
		if got := r.boundTo(); len(got) != 1 || got[0] != "B1" || !r.verified() {
			t.Errorf("explicit selection in the new epoch should proceed: %s", r)
		}
	})
}

// Revocation leaves unavailable positions: no retained content, no reindexing.
func TestVM12717F1R_UnavailableSlotsNoReindex(t *testing.T) {
	t.Run("ambiguous_recheck_then_last_one_not_A2", func(t *testing.T) {
		// Revoking Bob leaves two authorized recap items, so the access
		// recheck clarifies (no fresh answer re-focuses) and only prunes.
		e := newF1Env(t)
		e.withRecap() // A1, A2, B1
		e.f1Revoke("agent_bob")
		if r := e.f1Say("what exactly did it say"); len(r.boundTo()) != 0 || r.verified() {
			t.Fatalf("setup ambiguous recheck: %s", r)
		}
		slots := e.f1LedgerSlots()
		t.Logf("ledger slots after access recheck: %q", slots)
		want := []string{"A1|agent_ann|Ann|yard", "A2|agent_cam|Cam|yard", "|||"}
		if strings.Join(slots, ",") != strings.Join(want, ",") {
			t.Errorf("RED: ledger slots %q, want %q (positions kept, revoked content cleared)", slots, want)
		}
		for _, utt := range []string{"what exactly did the last one say", "tell me more about the third one"} {
			r := e.f1Say(utt)
			for _, b := range r.boundTo() {
				if b != "B1" {
					t.Errorf("RED: %q shifted onto %s after revoking the third item: %s", utt, b, r)
				}
			}
			if r.verified() {
				t.Errorf("RED: %q verified after revocation: %s", utt, r)
			}
			f1AssertNoQuote(t, r, "A1", "A2", "B1")
		}
		if r := e.f1Say("what exactly did the second one say"); len(r.boundTo()) != 1 || r.boundTo()[0] != "A2" || !r.verified() {
			t.Errorf("second position (A2) should stay addressable: %s", r)
		}
	})
	t.Run("mid_recap_access_loss_slots", func(t *testing.T) {
		e := newF1Env(t)
		e.f1WithLiveRecap()
		e.f1Revoke("agent_cam")
		e.s.InterruptRecapOnAccessLoss("agent_cam")
		var r f1Turn
		e.f1Drain(&r)
		slots := e.f1LedgerSlots()
		t.Logf("ledger slots after InterruptRecapOnAccessLoss: %q", slots)
		want := []string{"A1|agent_ann|Ann|yard", "|||", "B1|agent_bob|Bob|yard"}
		if strings.Join(slots, ",") != strings.Join(want, ",") {
			t.Errorf("RED: ledger slots %q, want %q (positions kept, revoked content cleared)", slots, want)
		}
	})
}

// Late prior-epoch writes are fenced.
func TestVM12717F1R_LatePriorEpochWrites(t *testing.T) {
	t.Run("late_multi_candidate_recheck_does_not_touch_new_epoch_focus", func(t *testing.T) {
		e := newF1Env(t)
		e.withRecap() // epoch N focus A1, A2, B1
		sr := newStallRecaller(e.rec)
		sr.checkResult = false // the parked epoch-N check reports agent_ann revoked
		e.s.SetRecall(sr, true)
		sr.armCheck.Store(true)
		done := e.f1StartTurn("what exactly did it say")
		sr.waitEntered(t)
		e.f1Reconnect()
		e.f1CardAction(CardActionSelected, "A2") // explicit current selection, epoch N+1
		before := e.f1Focus()
		close(sr.release)
		f1Await(t, done)
		var late f1Turn
		e.f1Drain(&late)
		t.Logf("epoch N+1 focus before=[%s] after late epoch-N recheck=[%s]; late outbound: %s", before, e.f1Focus(), late)
		if got := e.f1Focus(); got != "A2@agent_cam" {
			t.Errorf("RED: late epoch-N access recheck rewrote the epoch N+1 focus: [%s], want [A2@agent_cam]", got)
		}
		if late.verified() || len(late.starts) > 0 {
			t.Errorf("RED: late epoch-N turn emitted on epoch N+1: %s", late)
		}
		r := e.f1Say("what exactly did it say")
		if got := r.boundTo(); len(got) != 1 || got[0] != "A2" || !r.verified() {
			t.Errorf("epoch N+1 explicit selection should still bind A2: %s", r)
		}
	})
	t.Run("late_recall_answer_does_not_repopulate", func(t *testing.T) {
		e := newF1Env(t)
		e.withRecap()
		sr := newStallRecaller(e.rec)
		e.s.SetRecall(sr, true)
		sr.armRead.Store(true)
		done := e.f1StartTurn("tell me more about the second one")
		sr.waitEntered(t)
		e.f1Reconnect()
		close(sr.release)
		f1Await(t, done)
		var late f1Turn
		e.f1Drain(&late)
		if got := e.f1Focus(); got != "" {
			t.Errorf("RED: late epoch-N recall answer repopulated focus at epoch N+1: [%s]", got)
		}
		if late.verified() || late.frames > 0 {
			t.Errorf("RED: late epoch-N recall answer emitted on epoch N+1: %s", late)
		}
		r := e.f1Say("what exactly did it say")
		f1NoStaleBinding(t, r, "A1", "A2", "B1")
	})
	t.Run("late_durable_focus_action_does_not_repopulate", func(t *testing.T) {
		e := newF1Env(t)
		sr := newStallRecaller(e.rec)
		e.s.SetRecall(sr, true)
		sr.armRead.Store(true)
		epochN := e.epoch
		done := make(chan error, 1)
		go func() {
			// "D" is not a live card, so focus resolves durably via Recaller.Read.
			done <- e.s.HandleFocusCardAction(context.Background(), CardActionMessage{V: ProtocolVersion, Type: TypeCardAction,
				Epoch: epochN, MessageID: "D", Action: CardActionFocus})
		}()
		sr.waitEntered(t)
		e.f1Reconnect()
		close(sr.release)
		f1Await(t, done)
		if got := e.f1Focus(); got != "" {
			t.Errorf("RED: late epoch-N durable focus action repopulated focus at epoch N+1: [%s]", got)
		}
	})
}
