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
	"bytes"
	"context"
	"log"
	"log/slog"
	"os"
	"strings"
	"sync"
	"testing"
	"time"
)

// transcriptProvider is a SimProvider whose synthesis also reports a
// transcript chosen by the test. It counts every synthesis call.
type transcriptProvider struct {
	*SimProvider
	mu         sync.Mutex
	transcript func(text string) string
	plain      int
	withTrans  int
}

func (p *transcriptProvider) SynthesizeSpeech(ctx context.Context, refID, text string, f AudioFormat, n int) ([][]byte, error) {
	p.mu.Lock()
	p.plain++
	p.mu.Unlock()
	return p.SimProvider.SynthesizeSpeech(ctx, refID, text, f, n)
}

func (p *transcriptProvider) SynthesizeSpeechWithTranscript(ctx context.Context, refID, text string, f AudioFormat, n int) ([][]byte, string, error) {
	p.mu.Lock()
	p.withTrans++
	p.mu.Unlock()
	frames, err := p.SimProvider.SynthesizeSpeech(ctx, refID, text, f, n)
	return frames, p.transcript(text), err
}

func (p *transcriptProvider) calls() int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.plain + p.withTrans
}

func newTranscriptSession(t *testing.T, tr func(string) string) (*Session, *transcriptProvider) {
	t.Helper()
	prov := &transcriptProvider{SimProvider: NewSimProvider(), transcript: tr}
	sess := NewSession(prov, NewSimDispatcher(defaultTestAgents()), SessionConfig{
		SessionID:          "vs_verify_01",
		CreditWindowFrames: DefaultCreditWindowFrames,
		IdleTimeout:        30 * time.Second,
		Clock:              newFakeClock().Now,
	})
	if _, err := sess.HandleHello(context.Background(), SessionHelloMessage{
		V: ProtocolVersion, Type: TypeSessionHello, ClientKind: ClientKindWeb,
		Audio: DefaultAudioFormat(), RequestedCreditWindow: DefaultCreditWindowFrames,
	}); err != nil {
		t.Fatalf("HandleHello: %v", err)
	}
	return sess, prov
}

func verifyOutcome(sess *Session) (cues, replyStarts, replyFrames int, card ReplyCardMessage) {
	for _, m := range sess.OutboundMessages() {
		switch msg := m.(type) {
		case PlaybackStartMessage:
			switch msg.Kind {
			case PlaybackKindCue:
				cues++
			case PlaybackKindReply:
				replyStarts++
			}
		case ReplyCardMessage:
			card = msg
		}
	}
	for _, f := range sess.OutboundFrames() {
		if f.Flags&FrameFlagCue == 0 {
			replyFrames++
		}
	}
	return
}

func TestTranscriptVerificationFallsBackToCueAndCard(t *testing.T) {
	const summary = "Commit a8b4c9d passed 47 of 48 tests. Review by 3:15 PM."
	tests := []struct {
		name string
		tr   func(string) string
	}{
		{"missing", func(string) string { return "" }},
		{"partial", func(s string) string { return s[:len(s)/2] }},
		{"dense uuid", func(s string) string { return s + " 3f2a9c1e-8b4d-4e6f-9a7b-1c2d3e4f5a6b" }},
		{"dense path", func(s string) string { return s + " /workspace/projects/report.pdf" }},
		{"dense url", func(s string) string { return s + " https://example.com/x/y" }},
		{"dense timestamp", func(s string) string { return s + " 2026-12-22T03:06:35Z" }},
		{"mismatch", func(string) string { return "Everything failed and the upload was deleted entirely." }},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			var logs bytes.Buffer
			log.SetOutput(&logs)
			prevSlog := slog.Default()
			slog.SetDefault(slog.New(slog.NewTextHandler(&logs, nil)))
			defer func() { log.SetOutput(os.Stderr); slog.SetDefault(prevSlog) }()

			sess, prov := newTranscriptSession(t, tc.tr)
			err := sess.DeliverDelayedReply(context.Background(), IncomingReply{
				MessageID: "msg_v1", Sender: "build-red", Project: "red", Summary: summary, FrameCount: 4,
			})
			if err != nil {
				t.Fatalf("DeliverDelayedReply: %v", err)
			}
			cues, starts, frames, card := verifyOutcome(sess)
			if starts != 0 || frames != 0 {
				t.Errorf("reply audio released: starts=%d frames=%d", starts, frames)
			}
			if cues != 1 {
				t.Errorf("cues = %d, want 1 local cue", cues)
			}
			if card.Summary != summary {
				t.Errorf("card summary = %q, want byte-identical %q", card.Summary, summary)
			}
			if card.PlaybackState != CardPlaybackSpeechFailed {
				t.Errorf("card state = %q", card.PlaybackState)
			}
			rec, _ := sess.Reply("msg_v1")
			if rec.Summary != summary || !rec.CardPreserved {
				t.Errorf("record not preserved: %+v", rec)
			}
			// One cue synthesis + one reply synthesis; nothing more.
			if prov.calls() != 2 || prov.withTrans != 1 {
				t.Errorf("provider calls = %d (with transcript %d), want 2 and 1", prov.calls(), prov.withTrans)
			}
			// Nothing retries on later scheduling passes.
			sess.mu.Lock()
			sess.maybeStartNextPendingReplyLocked(context.Background())
			sess.mu.Unlock()
			if prov.calls() != 2 {
				t.Errorf("provider calls after reschedule = %d, want 2", prov.calls())
			}
			// Timeline carries a fixed reason code only; no transcript is logged.
			var reasons []string
			for _, e := range sess.Timeline() {
				if e.Kind == TimelineSpeechFailed {
					reasons = append(reasons, e.Detail)
				}
			}
			if len(reasons) != 1 || !strings.HasPrefix(reasons[0], "transcript_") {
				t.Errorf("timeline reasons = %v", reasons)
			}
			if logs.Len() != 0 {
				t.Errorf("unexpected logging: %q", logs.String())
			}
		})
	}
}

func TestTranscriptVerificationPassesFaithfulAndMeaningfulNumbers(t *testing.T) {
	tests := []struct {
		name    string
		summary string
		tr      func(string) string
	}{
		{"exact", "The build passed.", func(s string) string { return s }},
		{"casing punctuation whitespace", "The build passed.", func(s string) string { return strings.ToUpper(strings.ReplaceAll(s, ".", "")) + "  \n" }},
		{"47 of 48", "47 of 48 tests passed.", func(s string) string { return s }},
		{"47 of 48 spoken", "47 of 48 tests passed.", func(s string) string {
			return strings.NewReplacer("47", "forty seven", "48", "forty eight").Replace(s)
		}},
		{"clock", "Review by 3:15 PM.", func(s string) string { return s }},
		{"clock spoken", "Review by 3:15 PM.", func(s string) string { return strings.Replace(s, "3:15 PM", "three fifteen p.m.", 1) }},
		{"count", "There are 15 pending replies.", func(s string) string { return strings.Replace(s, "15", "fifteen", 1) }},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			sess, prov := newTranscriptSession(t, tc.tr)
			if err := sess.DeliverDelayedReply(context.Background(), IncomingReply{
				MessageID: "msg_ok", Sender: "build-red", Project: "red", Summary: tc.summary, FrameCount: 4,
			}); err != nil {
				t.Fatalf("DeliverDelayedReply: %v", err)
			}
			_, starts, frames, card := verifyOutcome(sess)
			if starts != 1 || frames == 0 {
				t.Errorf("reply audio suppressed: starts=%d frames=%d", starts, frames)
			}
			if card.Summary != tc.summary || card.PlaybackState != CardPlaybackPlaying {
				t.Errorf("card = %+v", card)
			}
			if prov.withTrans != 1 {
				t.Errorf("withTrans = %d", prov.withTrans)
			}
		})
	}
}

// A provider that reports no transcripts is not checked.
func TestTranscriptVerificationSkippedWithoutTranscriptProvider(t *testing.T) {
	sess, _, _, _ := newRecordingSession(t)
	if err := sess.DeliverDelayedReply(context.Background(), IncomingReply{
		MessageID: "msg_np", Sender: "build-red", Project: "red", Summary: "The build passed.", FrameCount: 4,
	}); err != nil {
		t.Fatal(err)
	}
	if _, starts, _, _ := verifyOutcome(sess); starts != 1 {
		t.Errorf("reply starts = %d, want 1", starts)
	}
}
