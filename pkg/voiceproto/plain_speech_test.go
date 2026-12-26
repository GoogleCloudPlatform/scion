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
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"
)

// speechRecorder wraps SimProvider and records the exact text handed to
// SynthesizeSpeech.
type speechRecorder struct {
	*SimProvider
	mu    sync.Mutex
	texts map[string][]string
}

func (r *speechRecorder) SynthesizeSpeech(ctx context.Context, refID, text string, f AudioFormat, n int) ([][]byte, error) {
	r.mu.Lock()
	if r.texts == nil {
		r.texts = map[string][]string{}
	}
	r.texts[refID] = append(r.texts[refID], text)
	r.mu.Unlock()
	return r.SimProvider.SynthesizeSpeech(ctx, refID, text, f, n)
}

func (r *speechRecorder) spokenFor(id string) []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]string(nil), r.texts[id]...)
}

const (
	plainUUID = "3f2a9c1e-8b4d-4e6f-9a7b-1c2d3e4f5a6b"
	plainTS   = "2026-12-22T03:06:35Z"
)

func newRecordingSession(t *testing.T) (*Session, *speechRecorder, uint64, *fakeClock) {
	t.Helper()
	clk := newFakeClock()
	rec := &speechRecorder{SimProvider: NewSimProvider()}
	sess := NewSession(rec, NewSimDispatcher(defaultTestAgents()), SessionConfig{
		SessionID:          "vs_plain_01",
		CreditWindowFrames: DefaultCreditWindowFrames,
		IdleTimeout:        30 * time.Second,
		Clock:              clk.Now,
	})
	ready, err := sess.HandleHello(context.Background(), SessionHelloMessage{
		V: ProtocolVersion, Type: TypeSessionHello, ClientKind: ClientKindWeb,
		Audio: DefaultAudioFormat(), RequestedCreditWindow: DefaultCreditWindowFrames,
	})
	if err != nil {
		t.Fatalf("HandleHello: %v", err)
	}
	return sess, rec, ready.Epoch, clk
}

func replyCaptions(sess *Session) []string {
	var out []string
	for _, m := range sess.OutboundMessages() {
		if c, ok := m.(CaptionUpdateMessage); ok {
			out = append(out, c.Text)
		}
	}
	return out
}

func assertPlain(t *testing.T, what, s string) {
	t.Helper()
	for _, bad := range []string{plainUUID, "3f2a9c1e", "8b4d", "1c2d3e4f", plainTS, "03:06", "2026-12-22"} {
		if strings.Contains(s, bad) {
			t.Errorf("%s contains %q: %q", what, bad, s)
		}
	}
}

// TestPlainSpeech0306UTCRegression: the written card keeps the exact UUID and
// timestamp while speech and caption omit them.
func TestPlainSpeech0306UTCRegression(t *testing.T) {
	ctx := context.Background()
	sess, prov, _, _ := newRecordingSession(t)
	summary := "Job " + plainUUID + " finished at " + plainTS + " with no errors."
	in := IncomingReply{
		MessageID: "msg_plain_1", Sender: "build-red", Project: plainUUID,
		Summary: summary, FrameCount: 4,
	}
	if err := sess.DeliverDelayedReply(ctx, in); err != nil {
		t.Fatalf("DeliverDelayedReply: %v", err)
	}

	texts := prov.spokenFor("msg_plain_1")
	if len(texts) != 1 {
		t.Fatalf("spoken texts = %v", texts)
	}
	assertPlain(t, "spoken", texts[0])
	if want := "New message from build red. Job the ID on the card finished at the time on the card with no errors."; texts[0] != want {
		t.Errorf("spoken = %q want %q", texts[0], want)
	}
	caps := replyCaptions(sess)
	if len(caps) == 0 {
		t.Fatal("no captions emitted")
	}
	for _, c := range caps {
		assertPlain(t, "caption", c)
		if c != texts[0] {
			t.Errorf("caption %q != spoken %q", c, texts[0])
		}
	}

	// Written card is byte-identical: stored record and emitted card message.
	rec, ok := sess.Reply("msg_plain_1")
	if !ok {
		t.Fatal("reply record missing")
	}
	if rec.Summary != summary || rec.Project != plainUUID || rec.Sender != "build-red" {
		t.Errorf("stored record altered: %+v", rec.IncomingReply)
	}
	var cards int
	for _, m := range sess.OutboundMessages() {
		if c, ok := m.(ReplyCardMessage); ok {
			cards++
			if c.Summary != summary || c.Project != plainUUID {
				t.Errorf("card message altered: %+v", c)
			}
		}
	}
	if cards == 0 {
		t.Fatal("no card emitted")
	}
}

// TestPlainSpeechReplayIdentical: explicit replay sanitizes identically and
// leaves the card untouched.
func TestPlainSpeechReplayIdentical(t *testing.T) {
	ctx := context.Background()
	sess, prov, epoch, clk := newRecordingSession(t)
	summary := "See /home/me/work/pkg/x.go and commit a8b4c9d, id " + plainUUID + " at " + plainTS
	if err := sess.DeliverDelayedReply(ctx, IncomingReply{
		MessageID: "msg_plain_2", Sender: "designer-3f9a1c", Project: "voice",
		Summary: summary, FrameCount: 4,
	}); err != nil {
		t.Fatalf("DeliverDelayedReply: %v", err)
	}
	var pb PlaybackStartMessage
	for _, m := range sess.OutboundMessages() {
		if p, ok := m.(PlaybackStartMessage); ok && p.Kind == PlaybackKindReply {
			pb = p
		}
	}
	clk.Advance(100 * time.Millisecond)
	if err := sess.HandlePlaybackAck(ctx, PlaybackAckMessage{
		V: ProtocolVersion, Type: TypePlaybackAck, Epoch: epoch,
		PlaybackID: pb.PlaybackID, Generation: pb.Generation, Seq: 3, Status: PlaybackAckCompleted,
	}); err != nil {
		t.Fatalf("ack: %v", err)
	}
	for i := 0; i < 2; i++ {
		if err := sess.HandleCardAction(ctx, CardActionMessage{
			V: ProtocolVersion, Type: TypeCardAction, Epoch: epoch,
			MessageID: "msg_plain_2", Action: CardActionSelected,
		}); err != nil {
			t.Fatalf("replay %d: %v", i, err)
		}
		var rp PlaybackStartMessage
		for _, m := range sess.OutboundMessages() {
			if p, ok := m.(PlaybackStartMessage); ok && p.Kind == PlaybackKindReply {
				rp = p
			}
		}
		clk.Advance(100 * time.Millisecond)
		if err := sess.HandlePlaybackAck(ctx, PlaybackAckMessage{
			V: ProtocolVersion, Type: TypePlaybackAck, Epoch: epoch,
			PlaybackID: rp.PlaybackID, Generation: rp.Generation, Seq: 3, Status: PlaybackAckCompleted,
		}); err != nil {
			t.Fatalf("replay ack %d: %v", i, err)
		}
	}

	texts := prov.spokenFor("msg_plain_2")
	if len(texts) != 3 {
		t.Fatalf("expected 3 playbacks (arrival + 2 replays), got %d: %v", len(texts), texts)
	}
	const body = " See a file path on the card and commit a hash on the card, id the ID on the card at the time on the card"
	for i, s := range texts {
		want := "Here's what an agent said." + body
		if i == 0 {
			want = "New message from an agent." + body
		}
		if s != want {
			t.Errorf("playback %d = %q want %q", i, s, want)
		}
		assertPlain(t, "spoken", s)
	}
	for _, c := range replyCaptions(sess) {
		assertPlain(t, "caption", c)
		if strings.Contains(c, "/home/me") || strings.Contains(c, "a8b4c9d") {
			t.Errorf("caption leaks dense token: %q", c)
		}
	}
	rec, _ := sess.Reply("msg_plain_2")
	if rec.Summary != summary || rec.Sender != "designer-3f9a1c" {
		t.Errorf("stored record altered after replay: %+v", rec.IncomingReply)
	}
	for _, m := range sess.OutboundMessages() {
		if c, ok := m.(ReplyCardMessage); ok && c.Summary != summary {
			t.Errorf("card message altered: %q", c.Summary)
		}
	}
}

// TestReplyIntroAndPlainSpeechConverge: a verified linked request plus a UUID
// in the reply body yields one introduction, a sanitized body, and an intact
// written card.
func TestReplyIntroAndPlainSpeechConverge(t *testing.T) {
	ctx := context.Background()
	sess, prov, _, _ := newRecordingSession(t)
	noteSent(sess, plainUUID, "voice-mode-designer", "voice", "Tell me a joke")
	summary := "Job " + plainUUID + " finished at " + plainTS + ". Why did the chicken cross the road?"
	in := IncomingReply{
		MessageID: "msg_conv_1", ReplyToMessageID: plainUUID, Sender: "voice-mode-designer", Project: "voice",
		Summary: summary, Link: "/projects/voice/dm/x#msg_conv_1", FrameCount: 4,
	}
	if err := sess.DeliverDelayedReply(ctx, in); err != nil {
		t.Fatalf("DeliverDelayedReply: %v", err)
	}
	texts := prov.spokenFor("msg_conv_1")
	if len(texts) != 1 {
		t.Fatalf("spoken texts = %v", texts)
	}
	const intro = `Here's what voice mode designer said about your request, "Tell me a joke". `
	if !strings.HasPrefix(texts[0], intro) {
		t.Fatalf("spoken = %q, want prefix %q", texts[0], intro)
	}
	if n := strings.Count(texts[0], "Here's what") + strings.Count(texts[0], "Reply from") + strings.Count(texts[0], "earlier request"); n != 1 {
		t.Fatalf("stacked introductions (%d) in %q", n, texts[0])
	}
	assertPlain(t, "spoken", texts[0])
	if long := regexp.MustCompile(`\d{8,}|[0-9a-f]{8}-[0-9a-f]{4}`); long.MatchString(strings.ReplaceAll(texts[0], " ", "")) {
		t.Errorf("spoken has dense digits: %q", texts[0])
	}
	caps := replyCaptions(sess)
	if len(caps) == 0 {
		t.Fatal("no captions emitted")
	}
	for _, c := range caps {
		if c != texts[0] {
			t.Errorf("caption %q != spoken %q", c, texts[0])
		}
	}
	rec, ok := sess.Reply("msg_conv_1")
	if !ok || rec.Summary != summary || rec.Link != in.Link || rec.IncomingReply != in {
		t.Errorf("written content altered: %+v", rec)
	}
}
