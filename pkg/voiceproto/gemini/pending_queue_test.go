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

package gemini

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/gorilla/websocket"

	"github.com/GoogleCloudPlatform/scion/pkg/voiceproto"
	"github.com/GoogleCloudPlatform/scion/pkg/voiceproto/catalog"
	"github.com/GoogleCloudPlatform/scion/pkg/voiceproto/recall"
)

const (
	geminiOneOverview  = "You have 1 reply waiting from garden planner in the yard project."
	geminiManyOverview = "You have 3 replies waiting from garden planner and deploy bot."
)

// startGeminiPendingQueueServer is an offline Gemini Live mock. On a planning
// turn (activity end) it proposes the scripted tool: "inbox", "replies" or
// "none" (turn complete with no tool and no audio). On a synthesis turn it
// echoes whichever approved phrase the prompt carries.
func startGeminiPendingQueueServer(t *testing.T, action string, phrases []string) string {
	t.Helper()
	upgrader := websocket.Upgrader{CheckOrigin: func(*http.Request) bool { return true }}
	pcm := makeDeterministicPCM(0xCAFE0201, voiceproto.DefaultAudioFormat(), 2)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := upgrader.Upgrade(w, r, nil)
		if err != nil {
			return
		}
		defer func() { _ = conn.Close() }()
		for {
			var raw map[string]json.RawMessage
			if err := conn.ReadJSON(&raw); err != nil {
				return
			}
			if _, ok := raw["setup"]; ok {
				_ = conn.WriteJSON(map[string]any{"setupComplete": map[string]any{}})
				continue
			}
			if _, ok := raw["toolResponse"]; ok {
				_ = conn.WriteJSON(audioChunkMsg(pcm, recall.InboxSpeech(seededGeminiInboxFacts().Inbox), true))
				continue
			}
			if ccRaw, ok := raw["clientContent"]; ok {
				var cc clientContentPayload
				if err := json.Unmarshal(ccRaw, &cc); err != nil {
					return
				}
				var text string
				for _, turn := range cc.Turns {
					for _, p := range turn.Parts {
						text += p.Text
					}
				}
				for _, phrase := range phrases {
					if strings.Contains(text, phrase) {
						_ = conn.WriteJSON(audioChunkMsg(pcm, phrase, true))
						break
					}
				}
				continue
			}
			rtRaw, ok := raw["realtimeInput"]
			if !ok {
				continue
			}
			var rt realtimeInputPayload
			if err := json.Unmarshal(rtRaw, &rt); err != nil {
				return
			}
			if rt.ActivityEnd == nil {
				continue
			}
			switch action {
			case "none":
				_ = conn.WriteJSON(audioChunkMsg(nil, "", true))
			default:
				fact := map[string]any{"kind": action}
				if action == "replies" {
					fact["target_hint"] = "garden-planner"
				}
				_ = conn.WriteJSON(map[string]any{"toolCall": map[string]any{"functionCalls": []map[string]any{{
					"id": "fc_gem_pq", "name": recall.ToolName, "args": map[string]any{"facts": []map[string]any{fact}},
				}}}})
			}
		}
	}))
	t.Cleanup(srv.Close)
	return "ws" + strings.TrimPrefix(srv.URL, "http")
}

func geminiPendingReplies(n int) []voiceproto.IncomingReply {
	base := time.Date(2026, 12, 23, 12, 0, 0, 0, time.UTC)
	all := []voiceproto.IncomingReply{
		{MessageID: "m1", ReplyToMessageID: "q1", Sender: "garden-planner", SenderAgentID: "agent_gp", Project: "yard", ProjectID: "proj_yard", Summary: "Synthetic one.", CreatedAt: base.Add(-3 * time.Minute)},
		{MessageID: "m2", ReplyToMessageID: "q2", Sender: "garden-planner", SenderAgentID: "agent_gp", Project: "yard", ProjectID: "proj_yard", Summary: "Synthetic two.", CreatedAt: base.Add(-2 * time.Minute)},
		{MessageID: "m3", ReplyToMessageID: "q3", Sender: "deploy-bot", SenderAgentID: "agent_db", Project: "ops", ProjectID: "proj_ops", Summary: "Synthetic three.", CreatedAt: base.Add(-time.Minute)},
	}
	return all[:n]
}

// TestGeminiPendingQueue_SpokenMatrix drives the scripted Gemini Live adapter
// through plural and bare pending asks with a wrong replies tool, a wrong Inbox
// tool and no tool, for 0, 1 and many pending replies from mixed senders. Each
// answer is spoken, acknowledged through completion, and sends, reads and marks
// nothing heard.
func TestGeminiPendingQueue_SpokenMatrix(t *testing.T) {
	dir := []voiceproto.DirectoryAgent{{AgentID: "agent_gp", Project: "yard", DisplayName: "Garden Planner", Allowed: true}}
	pcm := makeDeterministicPCM(0x42420002, voiceproto.DefaultAudioFormat(), 2)
	bpf := voiceproto.DefaultAudioFormat().BytesPerFrame()
	phrases := []string{
		catalog.CanonicalPendingClarifyText, catalog.CanonicalMessagesClarifyText, voiceproto.NoPendingRepliesText, geminiOneOverview, geminiManyOverview,
		recall.InboxSpeech(seededGeminiInboxFacts().Inbox),
	}

	type rig struct {
		sess  *voiceproto.Session
		epoch uint64
		rec   *geminiInboxRecaller
		disp  *voiceproto.SimDispatcher
		diags *[]voiceproto.TurnDiagEvent
	}
	newRig := func(t *testing.T, action string, pending int) rig {
		t.Helper()
		adapter, err := NewAdapter(Config{
			EndpointURL: startGeminiPendingQueueServer(t, action, phrases), CredentialLookup: StaticCredentialLookup("test-key"),
			Directory: dir, RecallEnabled: true, ReadKinds: []recall.Kind{recall.KindInbox, recall.KindReplies},
		})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = adapter.Close() })
		disp := voiceproto.NewSimDispatcher(dir)
		sess := voiceproto.NewSession(adapter, disp, voiceproto.SessionConfig{
			SessionID: "vs_gem_pending_queue", DiagProvider: "gemini", Directory: dir, FeedCorrelation: true,
		})
		sess.SetExtSubprotocol(true)
		rec := &geminiInboxRecaller{facts: seededGeminiInboxFacts()}
		sess.SetRecall(rec, true)
		sess.SetReadKinds([]recall.Kind{recall.KindInbox, recall.KindReplies})
		sess.SetRecallTuning(0, time.Hour, 0)
		diags := &[]voiceproto.TurnDiagEvent{}
		sess.SetOnTurnDiag(func(ev voiceproto.TurnDiagEvent) {
			if ev.Stage == voiceproto.TurnDiagStageComplete {
				*diags = append(*diags, ev)
			}
		})
		ready, err := sess.HandleHello(t.Context(), voiceproto.SessionHelloMessage{
			V: voiceproto.ProtocolVersion, Type: voiceproto.TypeSessionHello, ClientKind: voiceproto.ClientKindWeb,
			Audio:        voiceproto.DefaultAudioFormat(),
			Capabilities: []string{voiceproto.CapabilityRecall, voiceproto.CapabilityInboxReadV1, voiceproto.CapabilityDirectAnswers},
		})
		if err != nil {
			t.Fatal(err)
		}
		sess.DrainOutbound()
		if pending > 0 {
			if err := sess.DeliverInitialBacklog(t.Context(), geminiPendingReplies(pending)); err != nil {
				t.Fatal(err)
			}
			sess.DrainOutbound()
			if got := len(sess.PendingReplyIDs()); got != pending {
				t.Fatalf("setup: %d pending, want %d", got, pending)
			}
		}
		return rig{sess, ready.Epoch, rec, disp, diags}
	}

	ask := func(t *testing.T, r rig, transcript string) ([]voiceproto.Message, []voiceproto.AudioFrame) {
		t.Helper()
		utt := "u_gem_pq"
		if err := r.sess.HandleInputStart(voiceproto.InputStartMessage{
			V: voiceproto.ProtocolVersion, Type: voiceproto.TypeInputStart, Epoch: r.epoch,
			UtteranceID: utt, StreamID: 1, Trigger: voiceproto.TriggerPTT, Audio: voiceproto.DefaultAudioFormat(),
		}, "req_"+utt, transcript); err != nil {
			t.Fatal(err)
		}
		for i := range 2 {
			if err := r.sess.HandleInputFrame(voiceproto.AudioFrame{
				Version: voiceproto.ProtocolVersion, Kind: voiceproto.FrameKindInput, StreamID: 1, Epoch: r.epoch,
				Sequence: uint64(i), Payload: pcm[i*bpf : (i+1)*bpf],
			}); err != nil {
				t.Fatal(err)
			}
		}
		if err := r.sess.HandleInputEnd(t.Context(), voiceproto.InputEndMessage{
			V: voiceproto.ProtocolVersion, Type: voiceproto.TypeInputEnd, Epoch: r.epoch,
			UtteranceID: utt, StreamID: 1, Disposition: voiceproto.InputDispositionCommit, Reason: voiceproto.InputEndRelease,
		}); err != nil {
			t.Fatal(err)
		}
		return r.sess.DrainOutbound()
	}

	captions := func(msgs []voiceproto.Message) (out []string) {
		for _, m := range msgs {
			if c, ok := m.(voiceproto.CaptionUpdateMessage); ok && c.Speaker == voiceproto.CaptionSpeakerAssistant {
				out = append(out, c.Text)
			}
		}
		return
	}
	complete := func(t *testing.T, r rig, msgs []voiceproto.Message) voiceproto.PlaybackStartMessage {
		t.Helper()
		var starts []voiceproto.PlaybackStartMessage
		for _, m := range msgs {
			if ps, ok := m.(voiceproto.PlaybackStartMessage); ok && ps.Kind != voiceproto.PlaybackKindCue {
				starts = append(starts, ps)
			}
		}
		if len(starts) != 1 || starts[0].Kind == voiceproto.PlaybackKindReply {
			t.Fatalf("playback starts = %+v, want one non-reply playback", starts)
		}
		last := int64(starts[0].TotalFrames - 1)
		for _, st := range []voiceproto.PlaybackAckStatus{voiceproto.PlaybackAckProgress, voiceproto.PlaybackAckCompleted} {
			if err := r.sess.HandlePlaybackAck(t.Context(), voiceproto.PlaybackAckMessage{
				V: voiceproto.ProtocolVersion, Type: voiceproto.TypePlaybackAck, Epoch: r.epoch,
				PlaybackID: starts[0].PlaybackID, Generation: starts[0].Generation, Seq: last, Status: st,
			}); err != nil {
				t.Fatalf("ack %s: %v", st, err)
			}
		}
		return starts[0]
	}

	cases := []struct {
		name       string
		transcript string
		pending    int
		want       string
		kind       voiceproto.PlaybackKind
	}{
		{"plural_zero", "What are my pending agent messages?", 0, voiceproto.NoPendingRepliesText, voiceproto.PlaybackKindReceipt},
		{"plural_one", "What are my pending agent messages?", 1, geminiOneOverview, voiceproto.PlaybackKindReceipt},
		{"plural_many_mixed", "What are my pending agent messages?", 3, geminiManyOverview, voiceproto.PlaybackKindReceipt},
		{"bare_zero_clarifies", "pending", 0, catalog.CanonicalPendingClarifyText, voiceproto.PlaybackKindClarification},
		{"bare_many_mixed", "pending", 3, geminiManyOverview, voiceproto.PlaybackKindReceipt},
		{"literal_messages_zero_clarifies", "Do I have messages?", 0, catalog.CanonicalMessagesClarifyText, voiceproto.PlaybackKindClarification},
		{"literal_any_messages_zero_clarifies", "Do I have any messages?", 0, catalog.CanonicalMessagesClarifyText, voiceproto.PlaybackKindClarification},
		{"literal_messages_one", "Do I have messages?", 1, geminiOneOverview, voiceproto.PlaybackKindReceipt},
		{"literal_any_messages_many_mixed", "Do I have any messages?", 3, geminiManyOverview, voiceproto.PlaybackKindReceipt},
	}
	for _, tool := range []struct{ name, action string }{
		{"wrong_inbox_tool", "inbox"}, {"wrong_replies_tool", "replies"}, {"no_tool", "none"},
	} {
		for _, tc := range cases {
			t.Run(tool.name+"/"+tc.name, func(t *testing.T) {
				r := newRig(t, tool.action, tc.pending)
				msgs, frames := ask(t, r, tc.transcript)
				if r.rec.reads != 0 || r.rec.accessCalls != 0 || len(r.disp.SentDMs()) != 0 {
					t.Fatalf("reads=%d access=%d sends=%d, want 0/0/0", r.rec.reads, r.rec.accessCalls, len(r.disp.SentDMs()))
				}
				if caps := captions(msgs); len(caps) != 1 || caps[0] != tc.want {
					t.Fatalf("captions = %q, want [%q]", caps, tc.want)
				}
				if len(frames) == 0 {
					t.Fatal("expected spoken audio frames")
				}
				if ps := complete(t, r, msgs); ps.Kind != tc.kind {
					t.Fatalf("playback kind = %q, want %q", ps.Kind, tc.kind)
				}
				if got := len(r.sess.PendingReplyIDs()); got != tc.pending {
					t.Fatalf("pending after playback = %d, want %d (fallback must not mark originals heard)", got, tc.pending)
				}
				if len(*r.diags) != 1 || (*r.diags)[0].ExecutedOp != voiceproto.TurnOpNone {
					t.Fatalf("diag = %+v", *r.diags)
				}
			})
		}
	}

	t.Run("explicit_inbox_still_reads_inbox", func(t *testing.T) {
		r := newRig(t, "inbox", 3)
		msgs, frames := ask(t, r, "what's in my scion inbox")
		if r.rec.reads != 1 || len(r.disp.SentDMs()) != 0 || len(frames) == 0 {
			t.Fatalf("reads=%d sends=%d frames=%d", r.rec.reads, len(r.disp.SentDMs()), len(frames))
		}
		if caps := captions(msgs); len(caps) != 1 || caps[0] != recall.InboxSpeech(seededGeminiInboxFacts().Inbox) {
			t.Fatalf("captions = %q", caps)
		}
		if got := len(r.sess.PendingReplyIDs()); got != 3 {
			t.Fatalf("pending = %d, want 3", got)
		}
	})

	for _, tool := range []struct{ name, action string }{
		{"wrong_inbox_tool", "inbox"}, {"wrong_replies_tool", "replies"}, {"no_tool", "none"},
	} {
		t.Run(tool.name+"/literal_messages_competing_updates_clarifies", func(t *testing.T) {
			r := newRig(t, tool.action, 3)
			r.sess.SetProactiveAllowed(true)
			ready, err := r.sess.HandleHello(t.Context(), voiceproto.SessionHelloMessage{
				V: voiceproto.ProtocolVersion, Type: voiceproto.TypeSessionHello, ClientKind: voiceproto.ClientKindWeb,
				Audio: voiceproto.DefaultAudioFormat(),
				Capabilities: []string{
					voiceproto.CapabilityRecall, voiceproto.CapabilityInboxReadV1,
					voiceproto.CapabilityDirectAnswers, voiceproto.CapabilityProactive,
				},
			})
			if err != nil {
				t.Fatal(err)
			}
			r.epoch = ready.Epoch
			r.sess.DrainOutbound()
			r.sess.SetUnreadUpdatesCounter(func(context.Context) (voiceproto.UnreadUpdatesCount, error) {
				return voiceproto.UnreadUpdatesCount{Count: 2, Complete: true}, nil
			})
			msgs, frames := ask(t, r, "Do I have messages?")
			if r.rec.reads != 0 || r.rec.accessCalls != 0 || len(r.disp.SentDMs()) != 0 {
				t.Fatalf("reads=%d access=%d sends=%d, want 0/0/0", r.rec.reads, r.rec.accessCalls, len(r.disp.SentDMs()))
			}
			if caps := captions(msgs); len(caps) != 1 || caps[0] != catalog.CanonicalMessagesClarifyText {
				t.Fatalf("captions = %q, want [%q]", caps, catalog.CanonicalMessagesClarifyText)
			}
			if len(frames) == 0 {
				t.Fatal("expected spoken audio frames")
			}
			if ps := complete(t, r, msgs); ps.Kind != voiceproto.PlaybackKindClarification {
				t.Fatalf("playback kind = %q, want clarification", ps.Kind)
			}
			if got := len(r.sess.PendingReplyIDs()); got != 3 {
				t.Fatalf("pending = %d, want 3", got)
			}
		})
	}
}
