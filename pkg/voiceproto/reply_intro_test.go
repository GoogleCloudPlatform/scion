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
	"regexp"
	"strings"
	"testing"
)

const (
	testJokeID    = "11111111-2222-3333-4444-555555555555"
	testRiddleID  = "66666666-7777-8888-9999-aaaaaaaaaaaa"
	testUUIDShape = `[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}`
)

func replyCaptionFor(t *testing.T, sess *Session, messageID string) string {
	t.Helper()
	var pbID string
	var text string
	msgs, _ := sess.DrainOutbound()
	for _, m := range msgs {
		switch msg := m.(type) {
		case PlaybackStartMessage:
			if msg.Kind == PlaybackKindReply {
				pbID = msg.PlaybackID
			}
		case CaptionUpdateMessage:
			if pbID != "" && msg.PlaybackID == pbID {
				text = msg.Text
			}
		}
	}
	if text == "" {
		t.Fatalf("no reply caption emitted for %s", messageID)
	}
	return text
}

func finishReplyPlayback(t *testing.T, sess *Session, epoch uint64) {
	t.Helper()
	sess.mu.Lock()
	pb := sess.activePlayback
	sess.mu.Unlock()
	if pb == nil {
		return
	}
	if err := sess.HandlePlaybackAck(context.Background(), PlaybackAckMessage{
		V: ProtocolVersion, Type: TypePlaybackAck, Epoch: epoch,
		PlaybackID: pb.PlaybackID, Generation: pb.Generation, Seq: pb.LastSentSeq, Status: PlaybackAckCompleted,
	}); err != nil {
		t.Fatalf("ack: %v", err)
	}
	sess.DrainOutbound()
}

func noteSent(sess *Session, id, recipient, project, body string) {
	sess.mu.Lock()
	sess.noteSentRequestLocked(DispatchReceipt{Outcome: ToolOutcomeAccepted, MessageID: id, Recipient: recipient, Project: project}, body)
	sess.mu.Unlock()
}

func activeSession(t *testing.T) (*Session, uint64) {
	t.Helper()
	sess, _, _, epoch := newConnectedSimSession(t, newFakeClock())
	if err := sess.HandleActivityUpdate(context.Background(), ActivityUpdateMessage{
		V: ProtocolVersion, Type: TypeActivityUpdate, Epoch: epoch, Presence: PresenceActive,
	}); err != nil {
		t.Fatalf("active: %v", err)
	}
	sess.DrainOutbound()
	return sess, epoch
}

func TestReplyIntro_SoloJokeInOrderSingleInlineIntro(t *testing.T) {
	sess, _ := activeSession(t)
	noteSent(sess, testJokeID, "voice-mode-designer", "voice", "Ask for a joke.")
	const body = "Why did the chicken cross the road?"
	if err := sess.DeliverDelayedReply(context.Background(), IncomingReply{
		MessageID: "m_joke", ReplyToMessageID: testJokeID, Sender: "voice-mode-designer", Project: "voice", Summary: body, FrameCount: 2,
	}); err != nil {
		t.Fatal(err)
	}
	got := replyCaptionFor(t, sess, "m_joke")
	want := `Here's what voice mode designer said about your request, "Ask for a joke". ` + body
	if got != want {
		t.Fatalf("caption = %q, want %q", got, want)
	}
	if strings.Contains(got, "Reply from") || strings.Contains(got, "earlier request") {
		t.Fatalf("stacked or formal announcement: %q", got)
	}
	if rec := sess.replies["m_joke"]; rec.Summary != body {
		t.Fatalf("written summary changed: %q", rec.Summary)
	}
}

func TestReplyIntro_ReversedRiddleJokePairNamesLinkedRequest(t *testing.T) {
	sess, epoch := activeSession(t)
	noteSent(sess, testJokeID, "designer", "voice", "Tell me a joke")
	noteSent(sess, testRiddleID, "designer", "voice", "Tell me a riddle")
	ctx := context.Background()

	if err := sess.DeliverDelayedReply(ctx, IncomingReply{
		MessageID: "m_riddle", ReplyToMessageID: testRiddleID, Sender: "designer", Project: "voice", Summary: "What has keys but no locks?", FrameCount: 2,
	}); err != nil {
		t.Fatal(err)
	}
	riddle := replyCaptionFor(t, sess, "m_riddle")
	wantRiddle := `This is designer's answer to your earlier request, "Tell me a riddle". What has keys but no locks?`
	if riddle != wantRiddle {
		t.Fatalf("riddle caption = %q, want %q", riddle, wantRiddle)
	}
	finishReplyPlayback(t, sess, epoch)

	if err := sess.DeliverDelayedReply(ctx, IncomingReply{
		MessageID: "m_joke", ReplyToMessageID: testJokeID, Sender: "designer", Project: "voice", Summary: "A piano.", FrameCount: 2,
	}); err != nil {
		t.Fatal(err)
	}
	joke := replyCaptionFor(t, sess, "m_joke")
	if !strings.Contains(joke, `"Tell me a joke"`) || strings.Contains(joke, "riddle") || strings.Count(joke, "designer") != 1 {
		t.Fatalf("joke caption = %q", joke)
	}
}

func TestReplyIntro_MissingOrUnverifiableLinkFallsBackToSender(t *testing.T) {
	cases := map[string]IncomingReply{
		"no link":         {MessageID: "m1", Sender: "designer", Project: "voice", Summary: "Hi."},
		"unknown link":    {MessageID: "m2", ReplyToMessageID: "never-sent", Sender: "designer", Project: "voice", Summary: "Hi."},
		"other recipient": {MessageID: "m3", ReplyToMessageID: testJokeID, Sender: "someone-else", Project: "voice", Summary: "Hi."},
	}
	for name, reply := range cases {
		t.Run(name, func(t *testing.T) {
			sess, _ := activeSession(t)
			noteSent(sess, testJokeID, "designer", "voice", "Tell me a joke")
			reply.FrameCount = 2
			if err := sess.DeliverDelayedReply(context.Background(), reply); err != nil {
				t.Fatal(err)
			}
			got := replyCaptionFor(t, sess, reply.MessageID)
			if strings.Contains(got, "request") || strings.Contains(got, "joke") || !strings.HasSuffix(got, ". Hi.") {
				t.Fatalf("caption = %q, want sender-only intro", got)
			}
		})
	}
}

func TestReplyIntro_NoRawIdentifiersSpoken(t *testing.T) {
	sess, _ := activeSession(t)
	noteSent(sess, testJokeID, "agent-"+testJokeID, "voice", "Look at "+testRiddleID+" please")
	if err := sess.DeliverDelayedReply(context.Background(), IncomingReply{
		MessageID: "m_id", ReplyToMessageID: testJokeID, Sender: "agent-" + testJokeID, Project: "voice", Summary: "Card text.", Link: "/projects/voice/dm/x#m_id", FrameCount: 2,
	}); err != nil {
		t.Fatal(err)
	}
	got := replyCaptionFor(t, sess, "m_id")
	intro := strings.TrimSuffix(got, "Card text.")
	if regexp.MustCompile(testUUIDShape).MatchString(intro) || strings.Contains(intro, "m_id") || strings.Contains(intro, "/projects") {
		t.Fatalf("intro leaks identifiers: %q", intro)
	}
	if rec := sess.replies["m_id"]; rec.Summary != "Card text." || rec.Link != "/projects/voice/dm/x#m_id" || rec.MessageID != "m_id" {
		t.Fatalf("written card changed: %+v", rec.IncomingReply)
	}
}

func TestBuildReplyIntro_ProjectOnlyWhenSenderNamesCollide(t *testing.T) {
	plain := buildReplyIntro(replyIntroInput{Sender: "builder", Project: "red"})
	if plain != "Here's what builder said." {
		t.Fatalf("unambiguous = %q", plain)
	}
	collide := buildReplyIntro(replyIntroInput{Sender: "builder", Project: "red", SenderCollides: true})
	if collide != "Here's what builder in the red project said." {
		t.Fatalf("collision = %q", collide)
	}

	sess, _ := activeSession(t)
	ctx := context.Background()
	if err := sess.DeliverDelayedReply(ctx, IncomingReply{MessageID: "m_blue", Sender: "builder", Project: "blue", Summary: "One.", FrameCount: 2}); err != nil {
		t.Fatal(err)
	}
	if got := replyCaptionFor(t, sess, "m_blue"); strings.Contains(got, "blue") {
		t.Fatalf("project spoken without collision: %q", got)
	}
	sess.mu.Lock()
	rec := &ReplyRecord{IncomingReply: IncomingReply{MessageID: "m_red", Sender: "builder", Project: "red"}}
	got := sess.replyIntroLocked(rec)
	sess.mu.Unlock()
	if !strings.Contains(got, "in the red project") {
		t.Fatalf("collision intro = %q", got)
	}
}

func TestReplyIntro_EmbeddedUUIDsNeverSpoken(t *testing.T) {
	long := regexp.MustCompile(`\d{8,}|[0-9a-f]{12,}`)
	intro := buildReplyIntro(replyIntroInput{Sender: "agent-" + testJokeID, Project: "p"})
	if intro != "Here's what an agent said." {
		t.Fatalf("sender intro = %q", intro)
	}
	if got := requestLabel("ask agent-" + testJokeID + " now"); got != "" {
		t.Fatalf("label = %q, want dropped", got)
	}
	spaced := buildReplyIntro(replyIntroInput{Sender: "agent-" + testJokeID})
	if long.MatchString(strings.ReplaceAll(spaced, " ", "")) || strings.Contains(spaced, "2222") {
		t.Fatalf("intro leaks digits: %q", spaced)
	}
}

func TestReplyIntro_SentRequestsBounded(t *testing.T) {
	sess, _ := activeSession(t)
	for i := 0; i < 3*maxSentRequests; i++ {
		noteSent(sess, fmt.Sprintf("m%d", i), "a", "p", "b")
	}
	sess.mu.Lock()
	n := len(sess.sentRequests)
	sess.mu.Unlock()
	if n != maxSentRequests {
		t.Fatalf("len = %d, want %d", n, maxSentRequests)
	}
	noteSent(sess, "newest", "a", "p", "b")
	sess.mu.Lock()
	last := sess.sentRequests[len(sess.sentRequests)-1].MessageID
	sess.mu.Unlock()
	if last != "newest" {
		t.Fatalf("newest dropped: %q", last)
	}
}

func TestReplyIntro_OutOfOrderOnlyForSameRecipient(t *testing.T) {
	sess, _ := activeSession(t)
	noteSent(sess, "a1", "agent-a", "p", "background job")
	noteSent(sess, "b1", "agent-b", "p", "tell joke")
	sess.mu.Lock()
	got := sess.replyIntroLocked(&ReplyRecord{IncomingReply: IncomingReply{MessageID: "r", ReplyToMessageID: "b1", Sender: "agent-b", Project: "p"}})
	sess.mu.Unlock()
	if strings.Contains(got, "earlier request") {
		t.Fatalf("cross-recipient request marked out of order: %q", got)
	}
}

func TestReplyIntro_DenseRequestLabelFallsBackToSenderOnly(t *testing.T) {
	cases := []struct{ name, request, dense string }{
		{"short hash", "Please check 4fbeb6db", "4fbeb6db"},
		{"absolute path", "Please check /scion-volumes/scratchpad/projects/voice-mode/live", "/scion-volumes"},
		{"iso timestamp", "Please check 2026-12-22T11:35:40Z", "2026-12-22"},
		{"url", "Please check https://github.com/ptone/scion/issues/12540", "github.com"},
		{"uuid control", "Please check " + testJokeID, "11111111"},
	}
	const body = "All clean, nothing to report."
	const wantIntro = "Here's what designer said. "
	for _, tc := range cases {
		for _, mode := range []string{"initial", "replay"} {
			t.Run(tc.name+"/"+mode, func(t *testing.T) {
				sess, epoch := activeSession(t)
				noteSent(sess, testJokeID, "designer", "voice", tc.request)
				reply := IncomingReply{
					MessageID: "m_dense", ReplyToMessageID: testJokeID, Sender: "designer", Project: "voice", Summary: body, FrameCount: 2,
				}
				if err := sess.DeliverDelayedReply(context.Background(), reply); err != nil {
					t.Fatal(err)
				}
				caption := replyCaptionFor(t, sess, "m_dense")
				if mode == "replay" {
					finishReplyPlayback(t, sess, epoch)
					if err := sess.HandleCardAction(context.Background(), CardActionMessage{
						V: ProtocolVersion, Type: TypeCardAction, Epoch: epoch, MessageID: "m_dense", Action: CardActionSelected,
					}); err != nil {
						t.Fatal(err)
					}
					caption = replyCaptionFor(t, sess, "m_dense")
				}
				if want := wantIntro + body; caption != want {
					t.Fatalf("caption = %q, want %q", caption, want)
				}
				if strings.Contains(caption, tc.dense) || strings.Contains(caption, "request") {
					t.Fatalf("caption quotes dense request: %q", caption)
				}
				rec := sess.replies["m_dense"]
				if rec.IncomingReply != reply {
					t.Fatalf("written card changed: %+v", rec.IncomingReply)
				}
			})
		}
	}
}

func TestRequestLabel_RejectsDenseAndKeepsOrdinary(t *testing.T) {
	if got := requestLabel("Please check https://example.com/a/b now"); got != "" {
		t.Fatalf("url label = %q", got)
	}
	if got := requestLabel("Tell me a joke"); got != "Tell me a joke" {
		t.Fatalf("label = %q", got)
	}
}
