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
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/voiceproto/catalog"
	"github.com/GoogleCloudPlatform/scion/pkg/voiceproto/recall"
)

// pendingQueueTool is the tool the scripted provider proposes for a
// pending-queue ask.
type pendingQueueTool string

const (
	toolInbox   pendingQueueTool = "inbox"
	toolReplies pendingQueueTool = "replies"
	toolNone    pendingQueueTool = "none"
)

var pendingQueueBase = time.Date(2026, 12, 23, 12, 0, 0, 0, time.UTC)

func pendingReply(id, sender, agentID, project string, linked bool) IncomingReply {
	return IncomingReply{
		MessageID: id, SourceKey: "message:" + id, ReplyToMessageID: "req_" + id, Sender: sender, SenderAgentID: agentID,
		Project: project, ProjectID: "proj_" + project, Summary: "Synthetic body for " + id + ".",
		ParentVerified: linked, ParentLabel: id, SensitivityChecked: linked, CreatedAt: pendingQueueBase.Add(-time.Minute),
	}
}

// newPendingQueueRig builds a session with both read kinds enabled whose
// provider proposes tool for every probed utterance, with replies held pending.
func newPendingQueueRig(t *testing.T, tool pendingQueueTool, replies []IncomingReply, recapNegotiated bool) (*inboxRig, *fakeRecapProvider) {
	t.Helper()
	prov := newFakeRecapProvider(pendingRouteRecap)
	var script ReadScript
	switch tool {
	case toolInbox:
		script = InboxReadScript()
	case toolReplies:
		script = ReadScript{Args: recall.ReadArgs{Facts: []recall.FactRequest{{Kind: recall.KindReplies, TargetHint: "garden-planner"}}}}
	}
	if tool != toolNone {
		for _, q := range []string{"pending", "check my scion inbox", "what's in my scion inbox"} {
			prov.RegisterReadRoute(q, script)
		}
	}
	disp := NewSimDispatcher([]DirectoryAgent{{AgentID: "agent_gp", Project: "yard", Allowed: true}})
	sess := NewSession(prov, disp, SessionConfig{SessionID: "vs_pending_queue", FeedCorrelation: true})
	sess.SetReplyRenderer(prov.renderer(), "pq-user", true)
	sess.SetExtSubprotocol(true)
	rec := &inboxRecaller{facts: clearInbox(), allow: true}
	sess.SetRecall(rec, true)
	sess.SetReadKinds([]recall.Kind{recall.KindInbox, recall.KindReplies})
	sess.SetRecallTuning(0, time.Hour, 0)
	sess.BeginTransportConnect()
	caps := []string{CapabilityRecall, CapabilityInboxReadV1, CapabilityOfferStatusV1, CapabilityDirectAnswers}
	if recapNegotiated {
		caps = append(caps, CapabilityCatchupRecapV1)
	}
	ready, err := sess.HandleHello(context.Background(), SessionHelloMessage{
		V: ProtocolVersion, Type: TypeSessionHello, ClientKind: ClientKindWeb, Audio: DefaultAudioFormat(), Capabilities: caps,
	})
	if err != nil {
		t.Fatal(err)
	}
	sess.DrainOutbound()
	r := &inboxRig{sess: sess, rec: rec, sim: prov.SimProvider, disp: disp, epoch: ready.Epoch, ready: ready}
	if len(replies) > 0 {
		sess.mu.Lock()
		sess.activeSynthID = 0
		sess.inFlightTurnID = 0
		sess.mu.Unlock()
		hold(t, sess, replies)
		if got := len(sess.PendingReplyIDs()); got != len(replies) {
			t.Fatalf("setup: %d pending, want %d", got, len(replies))
		}
	}
	return r, prov
}

type pendingQueueCase struct {
	name        string
	replies     []IncomingReply
	want        string // exact spoken text; empty when the grouped recap speaks
	wantPending int
}

func pendingQueueCases() []pendingQueueCase {
	one := []IncomingReply{pendingReply("m1", "garden-planner", "agent_gp", "yard", false)}
	many := []IncomingReply{
		pendingReply("m1", "garden-planner", "agent_gp", "yard", false),
		pendingReply("m2", "garden-planner", "agent_gp", "yard", false),
		pendingReply("m3", "deploy-bot", "agent_db", "ops", false),
	}
	return []pendingQueueCase{
		{name: "zero", want: NoPendingRepliesText},
		{name: "one", replies: one, want: "You have 1 reply waiting from garden planner in the yard project.", wantPending: 1},
		{name: "many_mixed_senders", replies: many, want: "You have 3 replies waiting from garden planner and deploy bot.", wantPending: 3},
	}
}

func TestPendingQueue_PluralAsk_AllToolPaths(t *testing.T) {
	for _, tool := range []pendingQueueTool{toolInbox, toolReplies, toolNone} {
		for _, tc := range pendingQueueCases() {
			t.Run(string(tool)+"/"+tc.name, func(t *testing.T) {
				r, prov := newPendingQueueRig(t, tool, tc.replies, true)
				if tool != toolNone {
					r.sim.RegisterReadRoute("pending agent messages", map[pendingQueueTool]ReadScript{
						toolInbox:   InboxReadScript(),
						toolReplies: {Args: recall.ReadArgs{Facts: []recall.FactRequest{{Kind: recall.KindReplies, TargetHint: "garden-planner"}}}},
					}[tool])
				}
				msgs, frames := r.ask(t, "What are my pending agent messages?")
				assertNoWrites(t, r, msgs)
				if r.rec.reads != 0 || prov.recapCalls != 0 || len(r.disp.SentDMs()) != 0 {
					t.Fatalf("reads=%d recaps=%d sends=%d", r.rec.reads, prov.recapCalls, len(r.disp.SentDMs()))
				}
				if caps := assistantCaptions(msgs); len(caps) != 1 || caps[0] != tc.want {
					t.Fatalf("captions = %q, want [%q]", caps, tc.want)
				}
				starts := playbackStarts(msgs)
				if len(starts) != 1 || starts[0].Kind != PlaybackKindClarification && starts[0].Kind != PlaybackKindReceipt || len(frames) == 0 {
					t.Fatalf("starts=%+v frames=%d", starts, len(frames))
				}
				if tool != toolNone {
					for _, a := range answerSources(msgs) {
						if a.AnswerKind == AnswerKindInbox || a.Inbox != nil || a.State == AnswerSourceVerified {
							t.Fatalf("source answer leaked: %+v", a)
						}
					}
				}
				completePlayback(t, r.sess, r.epoch, starts[0])
				// A fixed overview is never an original: nothing is marked heard.
				if n := len(r.sess.PendingReplyIDs()); n != tc.wantPending {
					t.Fatalf("pending after playback = %d, want %d", n, tc.wantPending)
				}
				if n := len(r.disp.SentDMs()); n != 0 {
					t.Fatalf("sends = %d", n)
				}
			})
		}
	}
}

func TestPendingQueue_PluralAsk_ManyLinkedSpeaksGroupedRecap(t *testing.T) {
	for _, tool := range []pendingQueueTool{toolInbox, toolReplies, toolNone} {
		t.Run(string(tool), func(t *testing.T) {
			many := []IncomingReply{
				pendingReply("m1", "garden-planner", "agent_gp", "yard", true),
				pendingReply("m2", "garden-planner", "agent_gp", "yard", true),
				pendingReply("m3", "deploy-bot", "agent_db", "ops", true),
			}
			many[0].Summary, many[0].ParentLabel = "Basil for the window.", ""
			many[1].Summary, many[1].ParentLabel = "Mint for the patio.", ""
			many[2].Summary, many[2].ParentLabel = "Staging is green.", ""
			r, prov := newPendingQueueRig(t, tool, many, true)
			prov.recapTranscript = "Garden planner said basil for the window and mint for the patio. Deploy bot said staging is green."
			if tool != toolNone {
				script := InboxReadScript()
				if tool == toolReplies {
					script = ReadScript{Args: recall.ReadArgs{Facts: []recall.FactRequest{{Kind: recall.KindReplies}}}}
				}
				r.sim.RegisterReadRoute("pending agent messages", script)
			}
			msgs, frames := r.ask(t, "do I have any pending agent messages")
			assertNoWrites(t, r, msgs)
			if !recapStarted(msgs) || prov.recapCalls != 1 || len(frames) == 0 || r.rec.reads != 0 {
				t.Fatalf("recap=%v calls=%d frames=%d reads=%d", recapStarted(msgs), prov.recapCalls, len(frames), r.rec.reads)
			}
			if got := len(prov.lastRecapReq.Groups); got != 2 {
				t.Fatalf("recap groups = %d, want 2 mixed senders", got)
			}
			if n := len(r.sess.PendingReplyIDs()); n != 3 {
				t.Fatalf("pending before ack = %d, want 3", n)
			}
			var recapStart PlaybackStartMessage
			for _, ps := range playbackStarts(msgs) {
				if ps.Kind == PlaybackKindCatchupRecap {
					recapStart = ps
				}
			}
			completePlayback(t, r.sess, r.epoch, recapStart)
			acks := r.sess.DrainReplyRecapAcks()
			if len(acks) != 1 || acks[0].Outcome != "completed" || len(acks[0].MessageIDs) != 3 {
				t.Fatalf("recap acks = %+v", acks)
			}
			if n := len(r.disp.SentDMs()); n != 0 {
				t.Fatalf("sends = %d", n)
			}
		})
	}
}

func TestPendingQueue_BarePending(t *testing.T) {
	for _, tool := range []pendingQueueTool{toolInbox, toolReplies, toolNone} {
		t.Run(string(tool)+"/none_pending_clarifies_aloud", func(t *testing.T) {
			r, prov := newPendingQueueRig(t, tool, nil, true)
			msgs, frames := r.ask(t, "pending")
			assertNoWrites(t, r, msgs)
			if r.rec.reads != 0 || prov.recapCalls != 0 {
				t.Fatalf("reads=%d recaps=%d", r.rec.reads, prov.recapCalls)
			}
			if caps := assistantCaptions(msgs); len(caps) != 1 || caps[0] != catalog.CanonicalPendingClarifyText {
				t.Fatalf("captions = %q", caps)
			}
			starts := playbackStarts(msgs)
			if len(starts) != 1 || starts[0].Kind != PlaybackKindClarification || len(frames) == 0 {
				t.Fatalf("starts=%+v frames=%d", starts, len(frames))
			}
			if tool != toolNone {
				if a := answerSources(msgs); len(a) != 1 || a[0].State != AnswerSourceAmbiguous {
					t.Fatalf("answer.source = %+v", a)
				}
			}
			completePlayback(t, r.sess, r.epoch, starts[0])
		})
		t.Run(string(tool)+"/many_senders_speaks_queue_not_one_sender", func(t *testing.T) {
			many := []IncomingReply{
				pendingReply("m1", "garden-planner", "agent_gp", "yard", false),
				pendingReply("m2", "deploy-bot", "agent_db", "ops", false),
			}
			r, _ := newPendingQueueRig(t, tool, many, true)
			msgs, frames := r.ask(t, "what's pending")
			assertNoWrites(t, r, msgs)
			want := "You have 2 replies waiting from garden planner and deploy bot."
			if caps := assistantCaptions(msgs); len(caps) != 1 || caps[0] != want || len(frames) == 0 || r.rec.reads != 0 {
				t.Fatalf("captions=%q frames=%d reads=%d", caps, len(frames), r.rec.reads)
			}
			if n := len(r.sess.PendingReplyIDs()); n != 2 {
				t.Fatalf("pending = %d", n)
			}
		})
	}
}

func TestPendingQueue_ExplicitInboxStillReadsInbox(t *testing.T) {
	many := []IncomingReply{
		pendingReply("m1", "garden-planner", "agent_gp", "yard", true),
		pendingReply("m2", "deploy-bot", "agent_db", "ops", true),
	}
	for _, q := range []string{"check my scion inbox", "what's in my scion inbox"} {
		t.Run(q, func(t *testing.T) {
			r, prov := newPendingQueueRig(t, toolInbox, many, true)
			msgs, _ := r.ask(t, q)
			assertNoWrites(t, r, msgs)
			a := answerSources(msgs)
			if r.rec.reads != 1 || prov.recapCalls != 0 || len(a) != 1 || a[0].AnswerKind != AnswerKindInbox {
				t.Fatalf("reads=%d recaps=%d answers=%+v", r.rec.reads, prov.recapCalls, a)
			}
		})
	}
}

func TestPendingQueue_RevokedSenderIsNeitherCountedNorNamed(t *testing.T) {
	many := []IncomingReply{
		pendingReply("m1", "garden-planner", "agent_gp", "yard", false),
		pendingReply("m2", "deploy-bot", "agent_db", "ops", false),
	}
	r, _ := newPendingQueueRig(t, toolNone, many, true)
	r.sess.SetAccessChecker(func(_ context.Context, id string) bool { return id == "agent_gp" })
	msgs, _ := r.ask(t, "any pending replies")
	assertNoWrites(t, r, msgs)
	caps := assistantCaptions(msgs)
	if len(caps) != 1 || strings.Contains(caps[0], "deploy-bot") || !strings.Contains(caps[0], "You have 1 reply waiting from garden planner") {
		t.Fatalf("captions = %q", caps)
	}
}

// A grouped recap is only the whole answer when it covers every authorized
// pending reply; otherwise the complete count overview is spoken and no sender
// is left out.
func TestPendingQueue_PartialRecapEligibilitySpeaksCompleteOverview(t *testing.T) {
	capped := make([]IncomingReply, 0, 13)
	for i := range 13 {
		capped = append(capped, pendingReply("c"+string(rune('a'+i)), "garden-planner", "agent_gp", "yard", true))
	}
	cases := []struct {
		name    string
		replies []IncomingReply
		want    string
	}{
		{"two_linked_one_unlinked", []IncomingReply{
			pendingReply("m1", "garden-planner", "agent_gp", "yard", true),
			pendingReply("m2", "garden-planner", "agent_gp", "yard", true),
			pendingReply("m3", "deploy-bot", "agent_db", "ops", false),
		}, "You have 3 replies waiting from garden planner and deploy bot."},
		{"queue_over_recap_cap", capped, "You have 13 replies waiting from garden planner in the yard project."},
	}
	for _, tool := range []pendingQueueTool{toolInbox, toolReplies, toolNone} {
		for _, tc := range cases {
			t.Run(string(tool)+"/"+tc.name, func(t *testing.T) {
				r, prov := newPendingQueueRig(t, tool, tc.replies, true)
				if tool != toolNone {
					script := InboxReadScript()
					if tool == toolReplies {
						script = ReadScript{Args: recall.ReadArgs{Facts: []recall.FactRequest{{Kind: recall.KindReplies}}}}
					}
					r.sim.RegisterReadRoute("pending agent messages", script)
				}
				msgs, frames := r.ask(t, "What are my pending agent messages?")
				assertNoWrites(t, r, msgs)
				if caps := assistantCaptions(msgs); len(caps) != 1 || caps[0] != tc.want || strings.Contains(caps[0], "Select a reply") {
					t.Fatalf("captions = %q, want [%q]", caps, tc.want)
				}
				if prov.recapCalls != 0 || recapStarted(msgs) || len(frames) == 0 || r.rec.reads != 0 {
					t.Fatalf("recaps=%d started=%v frames=%d reads=%d", prov.recapCalls, recapStarted(msgs), len(frames), r.rec.reads)
				}
				var starts []PlaybackStartMessage
				for _, ps := range playbackStarts(msgs) {
					if ps.Kind != PlaybackKindCue {
						starts = append(starts, ps)
					}
				}
				if len(starts) != 1 || starts[0].Kind != PlaybackKindReceipt {
					t.Fatalf("starts = %+v", starts)
				}
				completePlayback(t, r.sess, r.epoch, starts[0])
				if n := len(r.sess.PendingReplyIDs()); n != len(tc.replies) {
					t.Fatalf("pending = %d, want %d", n, len(tc.replies))
				}
			})
		}
	}
}

func TestPendingQueue_LiteralMessagesQuery(t *testing.T) {
	registerTool := func(r *inboxRig, tool pendingQueueTool) {
		if tool == toolNone {
			return
		}
		script := InboxReadScript()
		if tool == toolReplies {
			script = ReadScript{Args: recall.ReadArgs{Facts: []recall.FactRequest{{Kind: recall.KindReplies, TargetHint: "garden-planner"}}}}
		}
		for _, q := range []string{"do i have messages", "do i have any messages", "pending agent messages"} {
			r.sim.RegisterReadRoute(q, script)
		}
	}
	enableProactive := func(s *Session, counter UnreadUpdatesCounter) {
		s.mu.Lock()
		s.proactiveAllowed = true
		s.proactiveNegotiated = true
		s.mu.Unlock()
		s.SetUnreadUpdatesCounter(counter)
	}
	assertClarified := func(t *testing.T, r *inboxRig, prov *fakeRecapProvider, tool pendingQueueTool, msgs []Message, frames []AudioFrame, wantPending int) {
		t.Helper()
		assertNoWrites(t, r, msgs)
		if r.rec.reads != 0 || prov.recapCalls != 0 || recapStarted(msgs) || len(r.disp.SentDMs()) != 0 {
			t.Fatalf("reads=%d recaps=%d started=%v sends=%d, want 0/0/false/0", r.rec.reads, prov.recapCalls, recapStarted(msgs), len(r.disp.SentDMs()))
		}
		if caps := assistantCaptions(msgs); len(caps) != 1 || caps[0] != catalog.CanonicalMessagesClarifyText {
			t.Fatalf("captions = %q, want [%q]", caps, catalog.CanonicalMessagesClarifyText)
		}
		var starts []PlaybackStartMessage
		for _, ps := range playbackStarts(msgs) {
			if ps.Kind != PlaybackKindCue {
				starts = append(starts, ps)
			}
		}
		if len(starts) != 1 || starts[0].Kind != PlaybackKindClarification || len(frames) == 0 {
			t.Fatalf("starts=%+v frames=%d", starts, len(frames))
		}
		if tool != toolNone {
			if a := answerSources(msgs); len(a) != 1 || a[0].State != AnswerSourceAmbiguous {
				t.Fatalf("answer.source = %+v", a)
			}
		}
		if n := len(r.sess.PendingReplyIDs()); n != wantPending {
			t.Fatalf("pending = %d, want %d", n, wantPending)
		}
		completePlayback(t, r.sess, r.epoch, starts[0])
	}

	for _, tool := range []pendingQueueTool{toolInbox, toolReplies, toolNone} {
		for _, q := range []string{"Do I have messages?", "Do I have any messages?"} {
			t.Run(string(tool)+"/zero_clarifies/"+q, func(t *testing.T) {
				r, prov := newPendingQueueRig(t, tool, nil, true)
				registerTool(r, tool)
				msgs, frames := r.ask(t, q)
				assertClarified(t, r, prov, tool, msgs, frames, 0)
			})
		}

		t.Run(string(tool)+"/one_pending_speaks_count_only", func(t *testing.T) {
			one := []IncomingReply{pendingReply("m1", "garden-planner", "agent_gp", "yard", false)}
			r, prov := newPendingQueueRig(t, tool, one, true)
			registerTool(r, tool)
			msgs, frames := r.ask(t, "Do I have messages?")
			assertNoWrites(t, r, msgs)
			want := "You have 1 reply waiting from garden planner in the yard project."
			if caps := assistantCaptions(msgs); len(caps) != 1 || caps[0] != want {
				t.Fatalf("captions = %q, want [%q]", caps, want)
			}
			if r.rec.reads != 0 || prov.recapCalls != 0 || recapStarted(msgs) || len(frames) == 0 || len(r.disp.SentDMs()) != 0 {
				t.Fatalf("reads=%d recaps=%d started=%v frames=%d sends=%d", r.rec.reads, prov.recapCalls, recapStarted(msgs), len(frames), len(r.disp.SentDMs()))
			}
			if n := len(r.sess.PendingReplyIDs()); n != 1 {
				t.Fatalf("pending = %d, want 1", n)
			}
		})

		t.Run(string(tool)+"/many_linked_known_zero_updates_speaks_count_only_not_recap", func(t *testing.T) {
			many := []IncomingReply{
				pendingReply("m1", "garden-planner", "agent_gp", "yard", true),
				pendingReply("m2", "deploy-bot", "agent_db", "ops", true),
			}
			many[0].Summary, many[0].ParentLabel = "Basil for the window.", ""
			many[1].Summary, many[1].ParentLabel = "Staging is green.", ""
			r, prov := newPendingQueueRig(t, tool, many, true)
			prov.recapTranscript = "Garden planner said basil for the window. Deploy bot said staging is green."
			registerTool(r, tool)
			enableProactive(r.sess, func(context.Context) (UnreadUpdatesCount, error) {
				return UnreadUpdatesCount{Count: 0, Complete: true}, nil
			})
			msgs, frames := r.ask(t, "Do I have any messages?")
			assertNoWrites(t, r, msgs)
			want := "You have 2 replies waiting from garden planner and deploy bot."
			if caps := assistantCaptions(msgs); len(caps) != 1 || caps[0] != want {
				t.Fatalf("captions = %q, want [%q]", caps, want)
			}
			if recapStarted(msgs) || prov.recapCalls != 0 || len(frames) == 0 || r.rec.reads != 0 || len(r.disp.SentDMs()) != 0 {
				t.Fatalf("recap=%v calls=%d frames=%d reads=%d sends=%d", recapStarted(msgs), prov.recapCalls, len(frames), r.rec.reads, len(r.disp.SentDMs()))
			}
			if n := len(r.sess.PendingReplyIDs()); n != 2 {
				t.Fatalf("pending = %d, want 2", n)
			}
		})

		t.Run(string(tool)+"/mixed_competing_sources_clarifies_without_recap", func(t *testing.T) {
			many := []IncomingReply{
				pendingReply("m1", "garden-planner", "agent_gp", "yard", true),
				pendingReply("m2", "deploy-bot", "agent_db", "ops", true),
			}
			many[0].Summary, many[0].ParentLabel = "Basil for the window.", ""
			many[1].Summary, many[1].ParentLabel = "Staging is green.", ""
			r, prov := newPendingQueueRig(t, tool, many, true)
			prov.recapTranscript = "Garden planner said basil for the window. Deploy bot said staging is green."
			registerTool(r, tool)
			enableProactive(r.sess, func(context.Context) (UnreadUpdatesCount, error) {
				return UnreadUpdatesCount{Count: 2, Complete: true}, nil
			})
			msgs, frames := r.ask(t, "Do I have messages?")
			assertClarified(t, r, prov, tool, msgs, frames, 2)
			r.sess.mu.Lock()
			fenced := r.sess.spokenPresented.Fenced
			r.sess.mu.Unlock()
			if !fenced {
				t.Fatal("expected spokenPresented to be fenced after competing-source clarification")
			}
		})

		unknownCases := []struct {
			name    string
			counter UnreadUpdatesCounter
		}{
			{"nil_counter", nil},
			{"counter_error", func(context.Context) (UnreadUpdatesCount, error) { return UnreadUpdatesCount{}, errors.New("boom") }},
			{"incomplete_zero", func(context.Context) (UnreadUpdatesCount, error) {
				return UnreadUpdatesCount{Count: 0, Complete: false}, nil
			}},
		}
		for _, uc := range unknownCases {
			t.Run(string(tool)+"/unknown_updates_"+uc.name+"_clarifies", func(t *testing.T) {
				many := []IncomingReply{
					pendingReply("m1", "garden-planner", "agent_gp", "yard", true),
					pendingReply("m2", "deploy-bot", "agent_db", "ops", true),
				}
				r, prov := newPendingQueueRig(t, tool, many, true)
				registerTool(r, tool)
				enableProactive(r.sess, uc.counter)
				msgs, frames := r.ask(t, "Do I have messages?")
				assertClarified(t, r, prov, tool, msgs, frames, 2)
			})
		}

		t.Run(string(tool)+"/all_pending_revoked_clarifies", func(t *testing.T) {
			one := []IncomingReply{pendingReply("m1", "deploy-bot", "agent_db", "ops", false)}
			r, prov := newPendingQueueRig(t, tool, one, true)
			registerTool(r, tool)
			r.sess.SetAccessChecker(func(_ context.Context, _ string) bool { return false })
			msgs, frames := r.ask(t, "Do I have messages?")
			assertClarified(t, r, prov, tool, msgs, frames, 1)
			if caps := assistantCaptions(msgs); strings.Contains(caps[0], "deploy") {
				t.Fatalf("revoked sender leaked: %q", caps)
			}
		})

		t.Run(string(tool)+"/partial_revocation_speaks_authorized_count_only", func(t *testing.T) {
			many := []IncomingReply{
				pendingReply("m1", "garden-planner", "agent_gp", "yard", false),
				pendingReply("m2", "deploy-bot", "agent_db", "ops", false),
			}
			r, prov := newPendingQueueRig(t, tool, many, true)
			registerTool(r, tool)
			r.sess.SetAccessChecker(func(_ context.Context, id string) bool { return id == "agent_gp" })
			msgs, frames := r.ask(t, "Do I have any messages?")
			assertNoWrites(t, r, msgs)
			want := "You have 1 reply waiting from garden planner in the yard project."
			if caps := assistantCaptions(msgs); len(caps) != 1 || caps[0] != want || strings.Contains(caps[0], "deploy") {
				t.Fatalf("captions = %q, want [%q]", caps, want)
			}
			if r.rec.reads != 0 || prov.recapCalls != 0 || len(frames) == 0 || len(r.disp.SentDMs()) != 0 {
				t.Fatalf("reads=%d recaps=%d frames=%d sends=%d", r.rec.reads, prov.recapCalls, len(frames), len(r.disp.SentDMs()))
			}
		})

		t.Run(string(tool)+"/explicit_recap_still_speaks_grouped_recap", func(t *testing.T) {
			many := []IncomingReply{
				pendingReply("m1", "garden-planner", "agent_gp", "yard", true),
				pendingReply("m2", "deploy-bot", "agent_db", "ops", true),
			}
			many[0].Summary, many[0].ParentLabel = "Basil for the window.", ""
			many[1].Summary, many[1].ParentLabel = "Staging is green.", ""
			r, prov := newPendingQueueRig(t, tool, many, true)
			prov.recapTranscript = "Garden planner said basil for the window. Deploy bot said staging is green."
			registerTool(r, tool)
			msgs, frames := r.ask(t, "do I have any pending agent messages")
			assertNoWrites(t, r, msgs)
			if !recapStarted(msgs) || prov.recapCalls != 1 || len(frames) == 0 || r.rec.reads != 0 || len(r.disp.SentDMs()) != 0 {
				t.Fatalf("recap=%v calls=%d frames=%d reads=%d sends=%d", recapStarted(msgs), prov.recapCalls, len(frames), r.rec.reads, len(r.disp.SentDMs()))
			}
		})
	}
}
