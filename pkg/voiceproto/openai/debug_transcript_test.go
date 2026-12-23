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

package openai

import (
	"context"
	"encoding/base64"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/gorilla/websocket"

	"github.com/GoogleCloudPlatform/scion/pkg/voiceproto"
)

type openaiDebugSink struct {
	mu     sync.Mutex
	active bool
	events []voiceproto.TurnCaptureEvent
}

func (s *openaiDebugSink) Active() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.active
}

func (s *openaiDebugSink) RecordTurn(ev voiceproto.TurnCaptureEvent) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.active {
		return
	}
	s.events = append(s.events, ev)
}

func (s *openaiDebugSink) UpdatePlaybackStatus(string, voiceproto.PlaybackStatus) {}

// Scenario (a) with real OpenAI Realtime loopback server: intended "Want to
// hear 2 more replies?", provider output audio transcript "Sure, go ahead." ->
// VerifyMismatch, cue_playback == ok, speech_playback == skipped
// (verify_rejected), and zero caption inference.
func TestOpenAI_ScenarioA_OfferAnsweredInsteadOfReadAloud(t *testing.T) {
	const (
		intended = "Want to hear 2 more replies?"
		spoken   = "Sure, go ahead."
	)
	var mu sync.Mutex
	var synthConns int
	upgrader := websocket.Upgrader{CheckOrigin: func(*http.Request) bool { return true }}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := upgrader.Upgrade(w, r, nil)
		if err != nil {
			return
		}
		defer func() { _ = conn.Close() }()
		mu.Lock()
		synthConns++
		mu.Unlock()

		_ = conn.WriteJSON(map[string]any{"type": "session.created", "session": map[string]any{"id": "sess_synth"}})
		var update map[string]any
		if err := conn.ReadJSON(&update); err != nil {
			return
		}
		_ = conn.WriteJSON(map[string]any{"type": "session.updated"})
		var item map[string]any
		if err := conn.ReadJSON(&item); err != nil {
			return
		}
		var create map[string]any
		if err := conn.ReadJSON(&create); err != nil {
			return
		}

		pcm := make([]byte, voiceproto.DefaultAudioFormat().BytesPerFrame()*3)
		for i := range pcm {
			pcm[i] = byte(i%250 + 1)
		}
		_ = conn.WriteJSON(map[string]any{"type": "response.created", "response": map[string]any{"id": "resp_synth_1"}})
		_ = conn.WriteJSON(map[string]any{"type": "response.output_audio.delta", "response_id": "resp_synth_1", "delta": base64.StdEncoding.EncodeToString(pcm)})
		_ = conn.WriteJSON(map[string]any{"type": "response.output_audio_transcript.done", "response_id": "resp_synth_1", "transcript": spoken})
		_ = conn.WriteJSON(map[string]any{"type": "response.done", "response": map[string]any{"id": "resp_synth_1", "status": "completed"}})
		_, _, _ = conn.ReadMessage()
	}))
	defer srv.Close()

	adapter, err := NewAdapter(Config{
		EndpointURL:      "ws" + strings.TrimPrefix(srv.URL, "http"),
		CredentialLookup: StaticCredentialLookup("test-openai-key"),
	})
	if err != nil {
		t.Fatalf("NewAdapter: %v", err)
	}
	defer func() { _ = adapter.Close() }()

	sess := voiceproto.NewSession(adapter, voiceproto.NewSimDispatcher([]voiceproto.DirectoryAgent{
		{AgentID: "build-red", Project: "red", DisplayName: "Build Agent (Red)", Role: "build", Allowed: true},
	}), voiceproto.SessionConfig{
		SessionID:          "vs_openai_a",
		CreditWindowFrames: voiceproto.DefaultCreditWindowFrames,
		IdleTimeout:        30 * time.Second,
	})
	if _, err := sess.HandleHello(context.Background(), voiceproto.SessionHelloMessage{
		V: voiceproto.ProtocolVersion, Type: voiceproto.TypeSessionHello,
		ClientKind: voiceproto.ClientKindWeb, Audio: voiceproto.DefaultAudioFormat(),
		RequestedCreditWindow: voiceproto.DefaultCreditWindowFrames,
	}); err != nil {
		t.Fatalf("HandleHello: %v", err)
	}
	if err := sess.HandleActivityUpdate(context.Background(), voiceproto.ActivityUpdateMessage{
		V: voiceproto.ProtocolVersion, Type: voiceproto.TypeActivityUpdate,
		Epoch: sess.Epoch(), Presence: voiceproto.PresenceActive,
	}); err != nil {
		t.Fatalf("HandleActivityUpdate: %v", err)
	}

	sink := &openaiDebugSink{active: true}
	sess.SetDebugTranscriptSink(sink, func(reqID, msgID string) voiceproto.DebugTranscriptRefs {
		return voiceproto.DebugTranscriptRefs{
			ConnRef:  "vref-openai0000000000000000",
			ReplyRef: "vr-openai0000000000000000",
		}
	})

	if err := sess.DeliverDelayedReply(context.Background(), voiceproto.IncomingReply{
		MessageID: "msg_openai_offer_a", Sender: "build-red", Project: "red", Summary: intended, FrameCount: 4,
	}); err != nil {
		t.Fatalf("DeliverDelayedReply: %v", err)
	}

	sink.mu.Lock()
	defer sink.mu.Unlock()
	if len(sink.events) != 1 {
		t.Fatalf("captured %d events, want 1", len(sink.events))
	}
	ev := sink.events[0]
	if ev.IntendedSpeech.Status != voiceproto.TaggedStatusOK || ev.IntendedSpeech.Text == nil || !strings.Contains(*ev.IntendedSpeech.Text, intended) {
		t.Errorf("IntendedSpeech = %+v, want ok containing %q", ev.IntendedSpeech, intended)
	}
	if ev.ProviderOutputTranscript.Status != voiceproto.TaggedStatusOK || ev.ProviderOutputTranscript.Text == nil || *ev.ProviderOutputTranscript.Text != spoken {
		t.Errorf("ProviderOutputTranscript = %+v, want ok text %q", ev.ProviderOutputTranscript, spoken)
	}
	if ev.ProviderOutputTranscript.VerifyOutcome != voiceproto.VerifyOutcomeMismatch {
		t.Errorf("VerifyOutcome = %q, want %q", ev.ProviderOutputTranscript.VerifyOutcome, voiceproto.VerifyOutcomeMismatch)
	}
	if ev.ProviderOutputTranscript.ProviderFamily != "openai" {
		t.Errorf("ProviderFamily = %q, want openai", ev.ProviderOutputTranscript.ProviderFamily)
	}
	if ev.BrowserPlaybackStatus.CuePlayback.Status != voiceproto.PlaybackStatusOK {
		t.Errorf("CuePlayback = %+v, want ok", ev.BrowserPlaybackStatus.CuePlayback)
	}
	if ev.BrowserPlaybackStatus.SpeechPlayback.Status != voiceproto.PlaybackStatusSkipped || ev.BrowserPlaybackStatus.SpeechPlayback.Reason != voiceproto.DebugReasonVerifyRejected {
		t.Errorf("SpeechPlayback = %+v, want skipped (verify_rejected)", ev.BrowserPlaybackStatus.SpeechPlayback)
	}
	mu.Lock()
	if synthConns != 1 {
		t.Errorf("synthConns = %d, want 1 ($0 incremental cost)", synthConns)
	}
	mu.Unlock()
}

// Verify cached receipt/recall audio preserves raw provider output transcript
// on SynthesizeSpeechWithTranscript with zero extra network calls.
func TestOpenAI_CachedAudioPreservesTranscriptAtZeroIncrementalCost(t *testing.T) {
	adapter, err := NewAdapter(Config{
		EndpointURL:      "ws://127.0.0.1:1/unused",
		CredentialLookup: StaticCredentialLookup("test-openai-key"),
	})
	if err != nil {
		t.Fatalf("NewAdapter: %v", err)
	}
	defer func() { _ = adapter.Close() }()

	pcm := make([]byte, voiceproto.DefaultAudioFormat().BytesPerFrame()*2)
	pcm[0] = 1
	adapter.putCachedAudioWithTranscript("req_openai_cached_1", pcm, "Sent to build-red.")

	frames, tr, err := adapter.SynthesizeSpeechWithTranscript(
		voiceproto.WithSynthesisPurpose(context.Background(), voiceproto.SynthesisPurposeReceipt),
		"req_openai_cached_1",
		"Sent to build-red.",
		voiceproto.DefaultAudioFormat(),
		2,
	)
	if err != nil {
		t.Fatalf("SynthesizeSpeechWithTranscript: %v", err)
	}
	if len(frames) != 2 {
		t.Fatalf("frames = %d, want 2", len(frames))
	}
	if tr != "Sent to build-red." {
		t.Fatalf("transcript = %q, want %q", tr, "Sent to build-red.")
	}
}
