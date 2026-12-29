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
	"fmt"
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

func newTranscriptSessionWithCaps(t *testing.T, tr func(string) string, caps ...string) (*Session, *transcriptProvider, uint64) {
	t.Helper()
	prov := &transcriptProvider{SimProvider: NewSimProvider(), transcript: tr}
	sess := NewSession(prov, NewSimDispatcher(defaultTestAgents()), SessionConfig{
		SessionID:          "vs_verify_caps",
		CreditWindowFrames: DefaultCreditWindowFrames,
		IdleTimeout:        30 * time.Second,
		Clock:              newFakeClock().Now,
	})
	ready, err := sess.HandleHello(context.Background(), SessionHelloMessage{
		V: ProtocolVersion, Type: TypeSessionHello, ClientKind: ClientKindWeb,
		Audio: DefaultAudioFormat(), RequestedCreditWindow: DefaultCreditWindowFrames,
		Capabilities: caps,
	})
	if err != nil {
		t.Fatalf("HandleHello: %v", err)
	}
	sess.DrainOutboundOrdered()
	return sess, prov, ready.Epoch
}

func TestTranscriptRejection_NoPriorArrivalCueAndEmitsSpeechFailedError(t *testing.T) {
	const (
		intended   = "Tests passed."
		mismatched = "Tests failed."
	)

	t.Run("automatic_delayed_reply_without_diag_v1", func(t *testing.T) {
		sess, _, _ := newTranscriptSessionWithCaps(t, func(string) string { return mismatched })
		if err := sess.DeliverDelayedReply(context.Background(), IncomingReply{
			MessageID: "msg_rej_1", Sender: "build-red", Project: "red", Summary: intended, FrameCount: 4,
		}); err != nil {
			t.Fatalf("DeliverDelayedReply: %v", err)
		}

		cues := cueStreams(sess)
		if len(cues) != 1 {
			t.Fatalf("cue streams = %d, want 1 local speech-unavailable failure cue", len(cues))
		}
		if cues[0].start.TotalFrames != 68 || len(cues[0].frames) != 68 {
			t.Fatalf("cue frames = total %d / emitted %d, want 68-frame local failure cue (not 1-frame arrival cue)", cues[0].start.TotalFrames, len(cues[0].frames))
		}

		var gotErr *SessionErrorMessage
		var gotCard *ReplyCardMessage
		for _, m := range sess.OutboundMessages() {
			switch v := m.(type) {
			case PlaybackStartMessage:
				if v.Kind == PlaybackKindReply {
					t.Fatalf("unexpected reply playback.start on rejected transcript: %+v", v)
				}
			case SessionErrorMessage:
				vc := v
				gotErr = &vc
			case ReplyCardMessage:
				vc := v
				gotCard = &vc
			}
		}
		if gotErr == nil {
			t.Fatal("expected session.error(speech_failed) on transcript rejection, got none")
		}
		if gotErr.Code != ErrCodeSpeechFailed || !gotErr.Recoverable {
			t.Fatalf("session.error = %+v, want code=speech_failed recoverable=true", gotErr)
		}
		if gotErr.SpeechFailedReason != "" || gotErr.Stage != "" || gotErr.MessageID != "" || gotErr.AttemptID != "" {
			t.Fatalf("unexpected capability-gated fields without diag_v1/play_retry_v1: %+v", gotErr)
		}
		if strings.Contains(gotErr.Message, intended) || strings.Contains(gotErr.Message, mismatched) {
			t.Fatalf("session.error message leaked content: %q", gotErr.Message)
		}
		if gotCard == nil || gotCard.PlaybackState != CardPlaybackSpeechFailed || gotCard.Summary != intended {
			t.Fatalf("reply.card = %+v, want speech_failed with preserved summary", gotCard)
		}
	})

	t.Run("automatic_delayed_reply_with_diag_v1_orders_verify_before_cue", func(t *testing.T) {
		sess, _, _ := newTranscriptSessionWithCaps(t, func(string) string { return mismatched }, CapabilityDiagnosticsV1)
		var diagEvents []ReplyDiagEvent
		sess.SetOnReplyDiag(func(ev ReplyDiagEvent) {
			diagEvents = append(diagEvents, ev)
		})

		if err := sess.DeliverDelayedReply(context.Background(), IncomingReply{
			MessageID: "msg_rej_diag", Sender: "build-red", Project: "red", Summary: intended, FrameCount: 4,
		}); err != nil {
			t.Fatalf("DeliverDelayedReply: %v", err)
		}

		verifyIdx, cueIdx := -1, -1
		for i, ev := range diagEvents {
			if ev.Stage == "reply.transcript_verify" && ev.Outcome == "failed" && ev.SpeechFailedReason == "transcript_mismatch" {
				verifyIdx = i
			}
			if ev.Stage == "reply.cue_emitted" && ev.Outcome == "ok" {
				cueIdx = i
			}
		}
		if verifyIdx < 0 || cueIdx < 0 || verifyIdx >= cueIdx {
			t.Fatalf("diag order invalid: verifyIdx=%d cueIdx=%d events=%+v", verifyIdx, cueIdx, diagEvents)
		}

		var gotErr *SessionErrorMessage
		for _, m := range sess.OutboundMessages() {
			if v, ok := m.(SessionErrorMessage); ok {
				vc := v
				gotErr = &vc
			}
		}
		if gotErr == nil || gotErr.Code != ErrCodeSpeechFailed || gotErr.SpeechFailedReason != "transcript_mismatch" || !gotErr.Recoverable {
			t.Fatalf("session.error = %+v, want speech_failed with reason=transcript_mismatch", gotErr)
		}
	})

	t.Run("manual_play_without_play_retry_v1_emits_speech_failed_and_no_cue", func(t *testing.T) {
		sess, _, ep := newTranscriptSessionWithCaps(t, func(string) string { return mismatched }, CapabilityDiagnosticsV1)
		if err := sess.DeliverDelayedReply(context.Background(), IncomingReply{
			MessageID: "msg_manual_1", Sender: "build-red", Project: "red", Summary: intended, FrameCount: 4,
		}); err != nil {
			t.Fatalf("DeliverDelayedReply: %v", err)
		}
		sess.DrainOutboundOrdered()

		if err := sess.HandleCardAction(context.Background(), CardActionMessage{
			V: ProtocolVersion, Type: TypeCardAction, Epoch: ep,
			MessageID: "msg_manual_1", Action: CardActionSelected,
		}); err != nil {
			t.Fatalf("HandleCardAction: %v", err)
		}

		if cues := cueStreams(sess); len(cues) != 0 {
			t.Fatalf("manual Play must not emit any cue, got %d", len(cues))
		}
		var gotErr *SessionErrorMessage
		for _, m := range sess.OutboundMessages() {
			if v, ok := m.(SessionErrorMessage); ok {
				vc := v
				gotErr = &vc
			}
		}
		if gotErr == nil || gotErr.Code != ErrCodeSpeechFailed || gotErr.SpeechFailedReason != "transcript_mismatch" || !gotErr.Recoverable {
			t.Fatalf("manual Play session.error = %+v, want speech_failed/transcript_mismatch", gotErr)
		}
		if gotErr.Stage != "" || gotErr.MessageID != "" || gotErr.AttemptID != "" {
			t.Fatalf("play_retry_v1 fields leaked without capability: %+v", gotErr)
		}
	})

	t.Run("manual_play_with_play_retry_v1_and_diag_v1_preserves_all_fields", func(t *testing.T) {
		sess, _, ep := newTranscriptSessionWithCaps(t, func(string) string { return mismatched }, CapabilityDiagnosticsV1, CapabilityPlayRetryV1)
		if err := sess.DeliverDelayedReply(context.Background(), IncomingReply{
			MessageID: "msg_manual_2", Sender: "build-red", Project: "red", Summary: intended, FrameCount: 4,
		}); err != nil {
			t.Fatalf("DeliverDelayedReply: %v", err)
		}
		sess.DrainOutboundOrdered()

		if err := sess.HandleCardAction(context.Background(), CardActionMessage{
			V: ProtocolVersion, Type: TypeCardAction, Epoch: ep,
			MessageID: "msg_manual_2", Action: CardActionSelected, AttemptID: "pa-rej-2",
		}); err != nil {
			t.Fatalf("HandleCardAction: %v", err)
		}

		if cues := cueStreams(sess); len(cues) != 0 {
			t.Fatalf("manual Play must not emit any cue, got %d", len(cues))
		}
		var gotErr *SessionErrorMessage
		for _, m := range sess.OutboundMessages() {
			if v, ok := m.(SessionErrorMessage); ok {
				vc := v
				gotErr = &vc
			}
		}
		if gotErr == nil ||
			gotErr.Code != ErrCodeSpeechFailed ||
			gotErr.SpeechFailedReason != "transcript_mismatch" ||
			gotErr.Stage != ErrorStageSpeechSynthesis ||
			gotErr.MessageID != "msg_manual_2" ||
			gotErr.AttemptID != "pa-rej-2" {
			t.Fatalf("manual Play session.error = %+v, want full diag_v1 + play_retry_v1 fields", gotErr)
		}
	})

	t.Run("accepted_transcript_emits_arrival_cue_after_verify_and_before_reply", func(t *testing.T) {
		sess, _, _ := newTranscriptSessionWithCaps(t, func(s string) string { return s }, CapabilityDiagnosticsV1)
		var diagEvents []ReplyDiagEvent
		sess.SetOnReplyDiag(func(ev ReplyDiagEvent) {
			diagEvents = append(diagEvents, ev)
		})

		if err := sess.DeliverDelayedReply(context.Background(), IncomingReply{
			MessageID: "msg_ok_order", Sender: "build-red", Project: "red", Summary: intended, FrameCount: 4,
		}); err != nil {
			t.Fatalf("DeliverDelayedReply: %v", err)
		}

		verifyIdx, cueIdx, startIdx := -1, -1, -1
		for i, ev := range diagEvents {
			switch ev.Stage {
			case "reply.transcript_verify":
				if ev.Outcome == "ok" {
					verifyIdx = i
				}
			case "reply.cue_emitted":
				if ev.Outcome == "ok" {
					cueIdx = i
				}
			case "reply.playback_start":
				if ev.Outcome == "ok" {
					startIdx = i
				}
			}
		}
		if verifyIdx < 0 || cueIdx < 0 || startIdx < 0 || verifyIdx >= cueIdx || cueIdx >= startIdx {
			t.Fatalf("diag order invalid: verify=%d cue=%d start=%d events=%+v", verifyIdx, cueIdx, startIdx, diagEvents)
		}

		cues := cueStreams(sess)
		if len(cues) != 1 || cues[0].start.TotalFrames != 1 {
			t.Fatalf("accepted reply cue = %+v, want 1-frame arrival cue", cues)
		}
		cueStartIdx, replyStartIdx := -1, -1
		for i, m := range sess.OutboundMessages() {
			if _, ok := m.(SessionErrorMessage); ok {
				t.Fatalf("unexpected session.error on accepted transcript: %+v", m)
			}
			if pb, ok := m.(PlaybackStartMessage); ok {
				if pb.Kind == PlaybackKindCue && cueStartIdx < 0 {
					cueStartIdx = i
				}
				if pb.Kind == PlaybackKindReply && replyStartIdx < 0 {
					replyStartIdx = i
				}
			}
		}
		if cueStartIdx < 0 || replyStartIdx < 0 || cueStartIdx >= replyStartIdx {
			t.Fatalf("wire order invalid: cueStartIdx=%d replyStartIdx=%d", cueStartIdx, replyStartIdx)
		}
	})
}

// TestTranscriptRejection_DiagCarriesSubreasonAndFeedbackElapsed checks that a
// mismatch rejection reports a fixed content-free subreason and the elapsed
// time to card feedback, and that neither diagnostic carries any of the text.
func TestTranscriptRejection_DiagCarriesSubreasonAndFeedbackElapsed(t *testing.T) {
	const intended = "Check #85 and #12 on @main now."
	// The provider speaks the full approved text (reply intro included) but
	// reads unsupported hash and at symbols aloud.
	sess, _, _ := newTranscriptSessionWithCaps(t, func(text string) string {
		s := strings.ReplaceAll(text, "#", "hash ")
		return strings.ReplaceAll(s, "@", "at ")
	})
	var mu sync.Mutex
	var evs []ReplyDiagEvent
	sess.SetOnReplyDiag(func(ev ReplyDiagEvent) {
		mu.Lock()
		evs = append(evs, ev)
		mu.Unlock()
	})
	if err := sess.DeliverDelayedReply(context.Background(), IncomingReply{
		MessageID: "msg_sub_1", Sender: "build-red", Project: "red", Summary: intended, FrameCount: 4,
	}); err != nil {
		t.Fatalf("DeliverDelayedReply: %v", err)
	}
	mu.Lock()
	defer mu.Unlock()
	var verify, feedback *ReplyDiagEvent
	for i := range evs {
		switch evs[i].Stage {
		case "reply.transcript_verify":
			if evs[i].Outcome == "failed" {
				verify = &evs[i]
			}
		case "reply.speech_feedback":
			feedback = &evs[i]
		}
	}
	if verify == nil || verify.SpeechFailedReason != "transcript_mismatch" || verify.MismatchSubreason != "spoken_symbols" {
		t.Fatalf("verify event = %+v, want transcript_mismatch/spoken_symbols", verify)
	}
	if feedback == nil || feedback.DurationState != "ok" || feedback.DurationMs < 0 || feedback.MismatchSubreason != "spoken_symbols" {
		t.Fatalf("feedback event = %+v, want ok duration and subreason", feedback)
	}
	for _, ev := range evs {
		if strings.Contains(fmt.Sprintf("%+v", ev), "hash") || strings.Contains(fmt.Sprintf("%+v", ev), "Check") {
			t.Fatalf("diag event leaked content: %+v", ev)
		}
	}
}

// TestTranscriptRejection_FeedbackPrecedesNextSynthesis proves, offline, that
// the speech-failed error and card for a rejected reply are written before the
// session starts synthesizing the next queued reply, so the next synthesis is
// not what delays recoverable feedback.
func TestTranscriptRejection_FeedbackPrecedesNextSynthesis(t *testing.T) {
	var mu sync.Mutex
	var order []string
	sess, _, _ := newTranscriptSessionWithCaps(t, func(string) string {
		mu.Lock()
		order = append(order, "synth")
		mu.Unlock()
		return "Quokka nimbus zephyr."
	})
	sess.SetOnReplyDiag(func(ev ReplyDiagEvent) {
		if ev.Stage == "reply.speech_feedback" {
			mu.Lock()
			order = append(order, "feedback:"+ev.SpeechFailedReason)
			mu.Unlock()
		}
	})
	for _, id := range []string{"msg_q_1", "msg_q_2"} {
		if err := sess.DeliverDelayedReply(context.Background(), IncomingReply{
			MessageID: id, Sender: "build-red", Project: "red", Summary: "Tests are green on the release branch.", FrameCount: 4,
		}); err != nil {
			t.Fatalf("DeliverDelayedReply: %v", err)
		}
	}
	mu.Lock()
	defer mu.Unlock()
	if len(order) < 3 {
		t.Fatalf("order = %v, want synth, feedback, synth, ...", order)
	}
	if order[0] != "synth" || order[1] != "feedback:transcript_mismatch" || order[2] != "synth" {
		t.Fatalf("order = %v, want feedback for the first reply before the next synthesis", order)
	}
}

// TestTranscriptVerification_ApostropheHomographPlaybackControls exercises
// offline synthetic playback through Session.DeliverDelayedReply for faithful
// homograph transcripts (audio released) versus altered-meaning homograph
// transcripts (audio withheld, local cue + preserved card fallback).
func TestTranscriptVerification_ApostropheHomographPlaybackControls(t *testing.T) {
	tests := []struct {
		name         string
		summary      string
		transform    func(spoken string) string
		wantReleased bool
	}{
		{
			name:    "faithful straight to curly apostrophe releases audio",
			summary: "It's clear the cluster renewed its lease before the cutoff today.",
			transform: func(s string) string {
				return strings.ReplaceAll(s, "'", "\u2019")
			},
			wantReleased: true,
		},
		{
			name:    "faithful plain homograph releases audio",
			summary: "The nightly rollout went well on the staging cluster today.",
			transform: func(s string) string {
				return s
			},
			wantReleased: true,
		},
		{
			name:    "faithful can't straight to curly releases audio",
			summary: "The agent can't reach the staging cluster right now.",
			transform: func(s string) string {
				return strings.ReplaceAll(s, "'", "\u2019")
			},
			wantReleased: true,
		},
		{
			name:    "altered its to it's withholds audio",
			summary: "The cluster renewed its lease before the cutoff today.",
			transform: func(s string) string {
				return strings.Replace(s, " its ", " it's ", 1)
			},
			wantReleased: false,
		},
		{
			name:    "altered well to we'll withholds audio",
			summary: "The nightly rollout went well on the staging cluster today.",
			transform: func(s string) string {
				return strings.Replace(s, " well ", " we'll ", 1)
			},
			wantReleased: false,
		},
		{
			name:    "altered ID to I'd withholds audio",
			summary: "Please check the ID before starting the staging rollout today.",
			transform: func(s string) string {
				return strings.Replace(s, " ID ", " I'd ", 1)
			},
			wantReleased: false,
		},
		{
			name:    "altered can't to cant withholds audio",
			summary: "The agent can't reach the staging cluster right now.",
			transform: func(s string) string {
				return strings.Replace(s, " can't ", " cant ", 1)
			},
			wantReleased: false,
		},
		{
			name:    "altered repeated word with moved apostrophe withholds audio",
			summary: "It's clear the cluster renewed its lease before the cutoff today.",
			transform: func(s string) string {
				s = strings.Replace(s, "It's ", "Its ", 1)
				return strings.Replace(s, " its ", " it's ", 1)
			},
			wantReleased: false,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			sess, _ := newTranscriptSession(t, tc.transform)
			err := sess.DeliverDelayedReply(context.Background(), IncomingReply{
				MessageID: "msg_homograph", Sender: "build-red", Project: "red", Summary: tc.summary, FrameCount: 4,
			})
			if err != nil {
				t.Fatalf("DeliverDelayedReply: %v", err)
			}
			cues, starts, frames, card := verifyOutcome(sess)
			if card.Summary != tc.summary {
				t.Errorf("card summary = %q, want byte-identical %q", card.Summary, tc.summary)
			}
			if tc.wantReleased {
				if starts != 1 || frames != 4 || cues != 1 {
					t.Errorf("faithful playback: starts=%d frames=%d cues=%d, want 1/4/1", starts, frames, cues)
				}
				if card.PlaybackState != CardPlaybackPlaying {
					t.Errorf("card state = %q, want %q", card.PlaybackState, CardPlaybackPlaying)
				}
			} else {
				if starts != 0 || frames != 0 || cues != 1 {
					t.Errorf("rejected playback: starts=%d frames=%d cues=%d, want 0/0/1", starts, frames, cues)
				}
				if card.PlaybackState != CardPlaybackSpeechFailed {
					t.Errorf("card state = %q, want %q", card.PlaybackState, CardPlaybackSpeechFailed)
				}
			}
		})
	}
}

// TestTranscriptVerification_NumericSignPlaybackControls exercises offline
// synthetic playback through both Session.DeliverDelayedReply and manual
// Session.HandleCardAction(CardActionSelected) for faithful numeric-sign
// controls versus dropped/flipped/moved-sign transcripts.
func TestTranscriptVerification_NumericSignPlaybackControls(t *testing.T) {
	tests := []struct {
		name         string
		summary      string
		transform    func(spoken string) string
		wantReleased bool
	}{
		{
			name:    "faithful unicode minus to ASCII minus releases audio",
			summary: "Latency changed by \u22125% across all services today.",
			transform: func(s string) string {
				return strings.ReplaceAll(s, "\u2212", "-")
			},
			wantReleased: true,
		},
		{
			name:    "faithful range hyphen to en-dash releases audio",
			summary: "Expect 5-10 minutes for the staging rollout.",
			transform: func(s string) string {
				return strings.Replace(s, "5-10", "5\u201310", 1)
			},
			wantReleased: true,
		},
		{
			name:    "faithful hyphenated ID releases audio",
			summary: "Agent build-team-1 finished the staging check.",
			transform: func(s string) string {
				return strings.Replace(s, "build-team-1", "build team 1", 1)
			},
			wantReleased: true,
		},
		{
			name:    "dropped minus on percent withholds audio",
			summary: "Latency changed by -5% across all services today.",
			transform: func(s string) string {
				return strings.Replace(s, "-5%", "5%", 1)
			},
			wantReleased: false,
		},
		{
			name:    "flipped sign on percent withholds audio",
			summary: "Latency changed by -5% across all services today.",
			transform: func(s string) string {
				return strings.Replace(s, "-5%", "+5%", 1)
			},
			wantReleased: false,
		},
		{
			name:    "moved sign across repeated equal values withholds audio",
			summary: "The two deltas were -5 and 5 across the staging nodes.",
			transform: func(s string) string {
				return strings.Replace(s, "-5 and 5", "5 and -5", 1)
			},
			wantReleased: false,
		},
	}

	for _, tc := range tests {
		t.Run("reply_summary/"+tc.name, func(t *testing.T) {
			sess, _ := newTranscriptSession(t, tc.transform)
			err := sess.DeliverDelayedReply(context.Background(), IncomingReply{
				MessageID: "msg_sign", Sender: "build-red", Project: "red", Summary: tc.summary, FrameCount: 4,
			})
			if err != nil {
				t.Fatalf("DeliverDelayedReply: %v", err)
			}
			cues, starts, frames, card := verifyOutcome(sess)
			if card.Summary != tc.summary {
				t.Errorf("card summary = %q, want byte-identical %q", card.Summary, tc.summary)
			}
			if tc.wantReleased {
				if starts != 1 || frames != 4 || cues != 1 {
					t.Errorf("faithful playback: starts=%d frames=%d cues=%d, want 1/4/1", starts, frames, cues)
				}
				if card.PlaybackState != CardPlaybackPlaying {
					t.Errorf("card state = %q, want %q", card.PlaybackState, CardPlaybackPlaying)
				}
			} else {
				if starts != 0 || frames != 0 || cues != 1 {
					t.Errorf("rejected playback: starts=%d frames=%d cues=%d, want 0/0/1", starts, frames, cues)
				}
				if card.PlaybackState != CardPlaybackSpeechFailed {
					t.Errorf("card state = %q, want %q", card.PlaybackState, CardPlaybackSpeechFailed)
				}
			}
		})

		t.Run("reply_card_manual_play/"+tc.name, func(t *testing.T) {
			sess, _, ep := newTranscriptSessionWithCaps(t, tc.transform, CapabilityDiagnosticsV1)
			if err := sess.DeliverDelayedReply(context.Background(), IncomingReply{
				MessageID: "msg_sign_manual", Sender: "build-red", Project: "red", Summary: tc.summary, FrameCount: 4,
			}); err != nil {
				t.Fatalf("DeliverDelayedReply: %v", err)
			}
			sess.DrainOutboundOrdered()

			if err := sess.HandleCardAction(context.Background(), CardActionMessage{
				V: ProtocolVersion, Type: TypeCardAction, Epoch: ep,
				MessageID: "msg_sign_manual", Action: CardActionSelected,
			}); err != nil {
				t.Fatalf("HandleCardAction: %v", err)
			}
			cues, starts, frames, card := verifyOutcome(sess)
			if cues != 0 {
				t.Errorf("manual Play emitted %d cues, want 0", cues)
			}
			if tc.wantReleased {
				if starts != 1 || frames != 4 {
					t.Errorf("manual Play faithful: starts=%d frames=%d, want 1/4", starts, frames)
				}
				if card.PlaybackState != CardPlaybackPlaying {
					t.Errorf("manual Play card state = %q, want %q", card.PlaybackState, CardPlaybackPlaying)
				}
			} else {
				if starts != 0 || frames != 0 {
					t.Errorf("manual Play rejected: starts=%d frames=%d, want 0/0", starts, frames)
				}
				if card.PlaybackState != CardPlaybackSpeechFailed || card.SpeechFailedReason != "transcript_mismatch" {
					t.Errorf("manual Play card = (%q, %q), want (%q, %q)", card.PlaybackState, card.SpeechFailedReason, CardPlaybackSpeechFailed, "transcript_mismatch")
				}
			}
		})
	}
}
