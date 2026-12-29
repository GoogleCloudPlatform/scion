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
	"testing"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/voiceproto/recall"
)

const pendingRouteRecap = "The garden planner picked basil for the window, mint for the patio, and thyme for the border."

// clearInbox is a complete Inbox read with nothing pending.
func clearInbox() recall.Facts {
	ok := func(n int) recall.InboxSource { return recall.InboxSource{State: "ok", Count: n} }
	sum := recall.ProjectInbox(recall.InboxRaw{
		GeneratedAt: time.Date(2026, 12, 24, 22, 14, 3, 0, time.UTC),
		Sources: map[string]recall.InboxSource{
			recall.InboxSrcDecisions: ok(0), recall.InboxSrcAgentSecrets: ok(0), recall.InboxSrcAgentExecutions: ok(0),
			recall.InboxSrcWaiting: ok(0), recall.InboxSrcPendingSecrets: ok(0), recall.InboxSrcChat: ok(0),
			recall.InboxSrcReviews: {State: "ok", HasToAddress: true, HasRequested: true},
		},
	})
	return recall.Facts{Status: recall.StatusOK, AsOf: sum.GeneratedAt, Inbox: &sum}
}

// newPendingRouteRig builds an Inbox-only recall session whose provider also
// synthesizes grouped catch-up recaps, with three pending Live replies queued
// while the transport was away (held until the user speaks).
func newPendingRouteRig(t *testing.T, queue bool) (*inboxRig, *fakeRecapProvider) {
	t.Helper()
	prov := newFakeRecapProvider(pendingRouteRecap)
	script := InboxReadScript()
	for _, q := range []string{
		"catch me up", "summarize my pending messages", "summarize my pending replies",
		"check my scion inbox", "summarize my inbox", "what's waiting for me",
	} {
		prov.RegisterReadRoute(q, script)
	}
	disp := NewSimDispatcher([]DirectoryAgent{{AgentID: "agent_gp", Project: "yard", Allowed: true}})
	sess := NewSession(prov, disp, SessionConfig{SessionID: "vs_pending_route", FeedCorrelation: true})
	sess.SetReplyRenderer(prov.renderer(), "pr-user", true)
	sess.SetExtSubprotocol(true)
	rec := &inboxRecaller{facts: clearInbox(), allow: true}
	sess.SetRecall(rec, true)
	sess.SetReadKinds([]recall.Kind{recall.KindInbox})
	sess.SetRecallTuning(0, time.Hour, 0)
	if queue {
		sess.BeginTransportConnect()
	}
	ready, err := sess.HandleHello(context.Background(), SessionHelloMessage{
		V: ProtocolVersion, Type: TypeSessionHello, ClientKind: ClientKindWeb, Audio: DefaultAudioFormat(),
		Capabilities: []string{CapabilityRecall, CapabilityInboxReadV1, CapabilityCatchupRecapV1, CapabilityOfferStatusV1},
	})
	if err != nil {
		t.Fatal(err)
	}
	sess.DrainOutbound()
	r := &inboxRig{sess: sess, rec: rec, sim: prov.SimProvider, disp: disp, epoch: ready.Epoch, ready: ready}
	if queue {
		// Hold the backlog while the output is busy so nothing speaks before
		// the user asks.
		sess.mu.Lock()
		sess.activeSynthID = 0
		sess.inFlightTurnID = 0
		sess.mu.Unlock()
		hold(t, sess, gardenBacklogReplies(time.Date(2026, 12, 23, 12, 0, 0, 0, time.UTC)))
		if got := len(sess.PendingReplyIDs()); got != 3 {
			t.Fatalf("setup: %d pending, want 3", got)
		}
	}
	return r, prov
}

// hold registers backlog replies as pending without letting them speak.
func hold(t *testing.T, s *Session, replies []IncomingReply) {
	t.Helper()
	s.mu.Lock()
	s.connected = false
	s.mu.Unlock()
	if err := s.DeliverInitialBacklog(context.Background(), replies); err != nil {
		t.Fatal(err)
	}
	s.mu.Lock()
	s.connected = true
	s.mu.Unlock()
	s.DrainOutbound()
}

func recapStarted(msgs []Message) bool {
	for _, m := range msgs {
		if p, ok := m.(PlaybackStartMessage); ok && p.Kind == PlaybackKindCatchupRecap {
			return true
		}
	}
	return false
}

func TestPendingRoute_CatchUpAsksSpeakLiveRecapNotEmptyInbox(t *testing.T) {
	for _, q := range []string{"catch me up", "Catch me up.", "summarize my pending messages", "summarize my pending replies"} {
		t.Run(q, func(t *testing.T) {
			r, prov := newPendingRouteRig(t, true)
			msgs, frames := r.ask(t, q)
			assertNoWrites(t, r, msgs)
			if r.rec.reads != 0 {
				t.Fatalf("inbox reads = %d, want 0", r.rec.reads)
			}
			for _, a := range answerSources(msgs) {
				if a.AnswerKind == AnswerKindInbox || a.Inbox != nil {
					t.Fatalf("empty-Inbox answer leaked: %+v", a)
				}
			}
			if !recapStarted(msgs) || prov.recapCalls != 1 || len(frames) == 0 {
				t.Fatalf("recap started=%v calls=%d frames=%d", recapStarted(msgs), prov.recapCalls, len(frames))
			}
			// Unplayed until the client acks playback.
			if n := len(r.sess.PendingReplyIDs()); n != 3 {
				t.Fatalf("pending = %d, want 3", n)
			}
			if n := len(r.disp.SentDMs()); n != 0 {
				t.Fatalf("sends = %d", n)
			}
		})
	}
}

func TestPendingRoute_ExplicitInboxStillReadsInbox(t *testing.T) {
	for _, q := range []string{"check my Scion inbox", "summarize my inbox"} {
		t.Run(q, func(t *testing.T) {
			r, prov := newPendingRouteRig(t, true)
			msgs, _ := r.ask(t, q)
			assertNoWrites(t, r, msgs)
			if r.rec.reads != 1 || prov.recapCalls != 0 || recapStarted(msgs) {
				t.Fatalf("reads=%d recaps=%d", r.rec.reads, prov.recapCalls)
			}
			a := answerSources(msgs)
			if len(a) != 1 || a[0].AnswerKind != AnswerKindInbox || a[0].State != AnswerSourceVerified {
				t.Fatalf("answer.source = %+v", a)
			}
			if n := len(r.sess.PendingReplyIDs()); n != 3 {
				t.Fatalf("pending = %d, want 3", n)
			}
		})
	}
}

func TestPendingRoute_AmbiguousAskClarifiesAloud(t *testing.T) {
	r, prov := newPendingRouteRig(t, true)
	msgs, _ := r.ask(t, "what's waiting for me?")
	assertNoWrites(t, r, msgs)
	a := answerSources(msgs)
	if len(a) != 1 || a[0].State != AnswerSourceAmbiguous {
		t.Fatalf("answer.source = %+v", a)
	}
	if r.rec.reads != 0 || prov.recapCalls != 0 || len(r.sess.PendingReplyIDs()) != 3 {
		t.Fatalf("reads=%d recaps=%d", r.rec.reads, prov.recapCalls)
	}
}

func TestPendingRoute_MissingTranscriptIsSafe(t *testing.T) {
	r, prov := newPendingRouteRig(t, true)
	msgs, _ := r.ask(t, "")
	assertNoWrites(t, r, msgs)
	if prov.recapCalls != 0 || len(r.sess.PendingReplyIDs()) != 3 {
		t.Fatalf("recaps=%d pending=%d", prov.recapCalls, len(r.sess.PendingReplyIDs()))
	}
	// Without a trusted transcript nothing is re-routed; any Inbox answer is
	// labelled as the Inbox.
	for _, a := range answerSources(msgs) {
		if a.State == AnswerSourceVerified && a.AnswerKind != AnswerKindInbox {
			t.Fatalf("mislabelled answer: %+v", a)
		}
	}
}

func TestPendingRoute_NoPendingRepliesKeepsInboxRead(t *testing.T) {
	r, _ := newPendingRouteRig(t, false)
	msgs, _ := r.ask(t, "catch me up")
	assertNoWrites(t, r, msgs)
	if r.rec.reads != 1 {
		t.Fatalf("reads = %d, want the Inbox read when nothing is pending", r.rec.reads)
	}
}

func TestPendingRoute_NoRecapAvailableSaysSoWithoutInboxRead(t *testing.T) {
	r, prov := newPendingRouteRig(t, true)
	r.sess.mu.Lock()
	r.sess.catchupRecapV1 = false
	r.sess.mu.Unlock()
	msgs, _ := r.ask(t, "catch me up")
	assertNoWrites(t, r, msgs)
	a := answerSources(msgs)
	if r.rec.reads != 0 || prov.recapCalls != 0 || len(a) != 1 || a[0].State != AnswerSourceUnavailableHere || a[0].Inbox != nil {
		t.Fatalf("reads=%d recaps=%d answer.source=%+v", r.rec.reads, prov.recapCalls, a)
	}
	if caps := assistantCaptions(msgs); len(caps) != 1 || caps[0] != InboxReplyQueueText {
		t.Fatalf("captions = %q", caps)
	}
}
