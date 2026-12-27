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
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/gorilla/websocket"

	"github.com/GoogleCloudPlatform/scion/pkg/voiceproto"
	"github.com/GoogleCloudPlatform/scion/pkg/voiceproto/spoken"
)

// spokenMock is an offline OpenAI Realtime server for the spoken-confirmation
// flow. Main connections receive audio and answer with scripted input
// transcription and tool calls; isolated synthesis connections (no audio)
// answer with real PCM and a scripted output transcript.
type spokenMock struct {
	mu sync.Mutex
	// turns scripts each committed utterance in order.
	turns []spokenMockTurn
	next  int
	// synthTranscript maps the text the Hub asked to be spoken to the output
	// transcript the "model" reports (default: faithful).
	synthTranscript func(text string) string
	synthRequests   []string
	synthFrames     int
}

type spokenMockTurn struct {
	evidence string // input_audio_transcription.completed text
	tool     *struct{ Target, Project, Body string }
}

func startSpokenMock(t *testing.T, m *spokenMock) string {
	t.Helper()
	up := websocket.Upgrader{CheckOrigin: func(*http.Request) bool { return true }}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := up.Upgrade(w, r, nil)
		if err != nil {
			return
		}
		defer func() { _ = conn.Close() }()
		_ = conn.WriteJSON(map[string]any{"type": "session.created", "session": map[string]any{"type": "realtime"}})
		var audioSeen bool
		var userText string
		var itemID string
		var turn spokenMockTurn
		seq := 0
		for {
			var raw map[string]json.RawMessage
			if err := conn.ReadJSON(&raw); err != nil {
				return
			}
			var typ string
			_ = json.Unmarshal(raw["type"], &typ)
			switch typ {
			case "session.update":
				_ = conn.WriteJSON(map[string]any{"type": "session.updated", "session": map[string]any{
					"type": "realtime",
					"audio": map[string]any{"input": map[string]any{
						"format": map[string]any{"type": "audio/pcm", "rate": 24000}, "turn_detection": nil}},
				}})
			case "input_audio_buffer.append":
				audioSeen = true
			case "input_audio_buffer.commit":
				audioSeen = true
				m.mu.Lock()
				if m.next < len(m.turns) {
					turn = m.turns[m.next]
				}
				m.next++
				seq++
				itemID = fmt.Sprintf("item_spoken_%04d", m.next)
				m.mu.Unlock()
				_ = conn.WriteJSON(map[string]any{"type": "input_audio_buffer.committed", "item_id": itemID})
				if turn.evidence != "" {
					_ = conn.WriteJSON(map[string]any{"type": "conversation.item.input_audio_transcription.completed", "item_id": itemID, "transcript": turn.evidence})
				}
			case "conversation.item.create":
				var ci conversationItemCreateEvent
				if err := json.Unmarshal(mustMarshal(raw), &ci); err == nil {
					for _, c := range ci.Item.Content {
						if c.Text != "" {
							userText = c.Text
						}
					}
				}
			case "response.create":
				respID := fmt.Sprintf("resp_sp_%d", time.Now().UnixNano())
				_ = conn.WriteJSON(map[string]any{"type": "response.created", "response": map[string]any{"id": respID}})
				if !audioSeen {
					// Isolated synthesis: speak (and report) what was asked.
					m.mu.Lock()
					m.synthRequests = append(m.synthRequests, userText)
					tr := userText
					if m.synthTranscript != nil {
						tr = m.synthTranscript(userText)
					}
					frames := m.synthFrames
					m.mu.Unlock()
					if frames <= 0 {
						frames = 3
					}
					pcm := makeDeterministicPCM(0xBEEF0001, voiceproto.DefaultAudioFormat(), frames)
					_ = conn.WriteJSON(map[string]any{"type": "response.output_audio.delta", "response_id": respID, "delta": base64.StdEncoding.EncodeToString(pcm)})
					if tr != "" {
						_ = conn.WriteJSON(map[string]any{"type": "response.output_audio_transcript.done", "response_id": respID, "transcript": tr})
					}
					_ = conn.WriteJSON(map[string]any{"type": "response.done", "response": map[string]any{"id": respID, "status": "completed"}})
					continue
				}
				if turn.tool != nil {
					callID := fmt.Sprintf("call_sp_%d", seq)
					args := fmt.Sprintf(`{"target_hint":%q,"project_hint":%q,"body":%q}`, turn.tool.Target, turn.tool.Project, turn.tool.Body)
					_ = conn.WriteJSON(map[string]any{"type": "response.done", "response": map[string]any{
						"id": respID, "status": "completed",
						"output": []map[string]any{{"id": "item_" + callID, "type": "function_call", "call_id": callID, "name": sendAgentMessageToolName, "arguments": args}},
					}})
					continue
				}
				_ = conn.WriteJSON(map[string]any{"type": "response.done", "response": map[string]any{"id": respID, "status": "completed"}})
			}
		}
	}))
	t.Cleanup(srv.Close)
	return "ws" + strings.TrimPrefix(srv.URL, "http")
}

type fixedAuthority struct{ t spoken.Triple }

func (a fixedAuthority) ReadTriple(context.Context, string) (spoken.Triple, error) { return a.t, nil }

type spokenAdapterRig struct {
	t     *testing.T
	sess  *voiceproto.Session
	disp  *voiceproto.SimDispatcher
	mock  *spokenMock
	epoch uint64
	now   time.Time
	mu    sync.Mutex
	utt   int
}

func newSpokenAdapterRig(t *testing.T, mode spoken.Mode, m *spokenMock) *spokenAdapterRig {
	t.Helper()
	dir := []voiceproto.DirectoryAgent{{AgentID: "scout-atlas", Project: "Atlas", DisplayName: "Scout", Role: "scout", Allowed: true}}
	adapter, err := NewAdapter(Config{
		EndpointURL: startSpokenMock(t, m), CredentialLookup: StaticCredentialLookup("test-key"),
		Directory: dir, EvidenceWaitTimeout: 200 * time.Millisecond,
	})
	if err != nil {
		t.Fatalf("NewAdapter: %v", err)
	}
	t.Cleanup(func() { _ = adapter.Close() })
	r := &spokenAdapterRig{t: t, mock: m, disp: voiceproto.NewSimDispatcher(dir), now: time.Unix(1_800_000_000, 0)}
	r.sess = voiceproto.NewSession(adapter, r.disp, voiceproto.SessionConfig{
		SessionID: "vs_openai_spoken", UserID: "u1", Directory: dir,
		Clock: func() time.Time { r.mu.Lock(); defer r.mu.Unlock(); return r.now },
		SpokenConfirm: &voiceproto.SpokenConfirmConfig{
			Authority: fixedAuthority{spoken.Triple{Mode: mode, PrefRev: 1, PolicyRev: 1}},
		},
	})
	ready, err := r.sess.HandleHello(context.Background(), voiceproto.SessionHelloMessage{
		V: voiceproto.ProtocolVersion, Type: voiceproto.TypeSessionHello, ClientKind: voiceproto.ClientKindWeb,
		Audio: voiceproto.DefaultAudioFormat(), Capabilities: []string{voiceproto.CapabilitySpokenConfirmV1},
	})
	if err != nil {
		t.Fatalf("HandleHello: %v", err)
	}
	r.epoch = ready.Epoch
	r.sess.DrainOutbound()
	return r
}

func (r *spokenAdapterRig) advance(d time.Duration) { r.mu.Lock(); r.now = r.now.Add(d); r.mu.Unlock() }

// speak sends one utterance of real PCM frames through the Session and runs the turn.
func (r *spokenAdapterRig) speak() {
	r.t.Helper()
	r.utt++
	id := fmt.Sprintf("u_sp_%d", r.utt)
	stream := uint32(r.utt)
	if err := r.sess.HandleInputStart(voiceproto.InputStartMessage{
		V: voiceproto.ProtocolVersion, Type: voiceproto.TypeInputStart, Epoch: r.epoch,
		UtteranceID: id, StreamID: stream, Trigger: voiceproto.TriggerToggle, Audio: voiceproto.DefaultAudioFormat(),
	}, "req_"+id, ""); err != nil {
		r.t.Fatalf("HandleInputStart: %v", err)
	}
	pcm := makeDeterministicPCM(0xAABB0000+uint32(r.utt), voiceproto.DefaultAudioFormat(), 3)
	bpf := voiceproto.DefaultAudioFormat().BytesPerFrame()
	for i := range 3 {
		if err := r.sess.HandleInputFrame(voiceproto.AudioFrame{
			Version: voiceproto.ProtocolVersion, Kind: voiceproto.FrameKindInput, StreamID: stream,
			Epoch: r.epoch, Sequence: uint64(i + 1), Payload: pcm[i*bpf : (i+1)*bpf],
		}); err != nil {
			r.t.Fatalf("HandleInputFrame: %v", err)
		}
	}
	r.advance(300 * time.Millisecond)
	if _, err := r.sess.AdmitCommit(context.Background(), voiceproto.InputEndMessage{
		V: voiceproto.ProtocolVersion, Type: voiceproto.TypeInputEnd, Epoch: r.epoch,
		UtteranceID: id, StreamID: stream, Disposition: voiceproto.InputDispositionCommit, Reason: voiceproto.InputEndEOF,
	}); err != nil {
		r.t.Fatalf("AdmitCommit: %v", err)
	}
	r.sess.RunQueuedTurns(context.Background(), nil, nil)
}

// playOut acknowledges the active playback in (fake) real time and returns the caption.
func (r *spokenAdapterRig) playOut() string {
	r.t.Helper()
	var start *voiceproto.PlaybackStartMessage
	caption := ""
	for _, m := range r.sess.OutboundMessages() {
		switch v := m.(type) {
		case voiceproto.PlaybackStartMessage:
			c := v
			start = &c
		case voiceproto.CaptionUpdateMessage:
			if v.Speaker == voiceproto.CaptionSpeakerAssistant {
				caption = v.Text
			}
		}
	}
	r.sess.DrainOutbound()
	if start == nil {
		return caption
	}
	fd := time.Duration(voiceproto.DefaultAudioFormat().FrameDurationMs) * time.Millisecond
	for i := 0; i < start.TotalFrames; i++ {
		r.advance(fd)
		st := voiceproto.PlaybackAckProgress
		if i == start.TotalFrames-1 {
			st = voiceproto.PlaybackAckCompleted
		}
		if err := r.sess.HandlePlaybackAck(context.Background(), voiceproto.PlaybackAckMessage{
			V: voiceproto.ProtocolVersion, Type: voiceproto.TypePlaybackAck, Epoch: r.epoch,
			PlaybackID: start.PlaybackID, Generation: start.Generation, Seq: int64(i), Status: st,
		}); err != nil {
			r.t.Fatalf("ack: %v", err)
		}
	}
	return caption
}

const adapterSpokenRequest = "Tell Scout in Atlas the build passed"

var adapterTool = &struct{ Target, Project, Body string }{"scout", "atlas", "the build passed"}

// Through the real OpenAI adapter (scripted WebSocket audio, transcription and
// synthesis events): the readback is released only with a matching output
// transcript, and only a verified whole-answer confirmation sends, once.
func TestOpenAISpokenConfirm_OnModeReadbackAndConfirm(t *testing.T) {
	m := &spokenMock{turns: []spokenMockTurn{
		{evidence: adapterSpokenRequest, tool: adapterTool},
		{evidence: "send it"},
	}}
	r := newSpokenAdapterRig(t, spoken.ModeOn, m)
	r.speak()
	if len(r.disp.SentDMs()) != 0 {
		t.Fatalf("dispatched before confirmation: %d", len(r.disp.SentDMs()))
	}
	if got := r.playOut(); !strings.Contains(got, "the build passed") || !strings.Contains(got, "Say send it") {
		t.Fatalf("readback = %q", got)
	}
	m.mu.Lock()
	asked := append([]string(nil), m.synthRequests...)
	m.mu.Unlock()
	if len(asked) != 1 || !strings.Contains(asked[0], "To Scout in Atlas") {
		t.Fatalf("synthesis requests = %q", asked)
	}
	r.advance(spoken.DefaultConfig().EchoTail + 50*time.Millisecond)
	r.speak()
	if n := len(r.disp.SentDMs()); n != 1 {
		t.Fatalf("dispatches = %d, want 1", n)
	}
	if body := r.disp.SentDMs()[0].Body; body != "the build passed" {
		t.Fatalf("body = %q", body)
	}
}

func TestOpenAISpokenConfirm_AlteredOutputTranscriptNeverArmsOrSends(t *testing.T) {
	muts := map[string]func(string) string{
		"missing":   func(string) string { return "" },
		"truncated": func(s string) string { return s[:len(s)/2] },
		"swapped":   func(s string) string { return strings.Replace(s, "Scout", "Orbit", 1) },
		"body":      func(s string) string { return strings.Replace(s, "passed", "failed", 1) },
	}
	for name, mut := range muts {
		t.Run(name, func(t *testing.T) {
			m := &spokenMock{turns: []spokenMockTurn{
				{evidence: adapterSpokenRequest, tool: adapterTool},
				{evidence: "send it"},
			}, synthTranscript: mut}
			r := newSpokenAdapterRig(t, spoken.ModeOn, m)
			r.speak()
			if r.sess.SpokenPending() {
				t.Fatal("pending must be withdrawn")
			}
			if got := r.playOut(); got != voiceproto.SpokenReadbackUnavailableText {
				t.Fatalf("spoken = %q", got)
			}
			r.advance(spoken.DefaultConfig().EchoTail + 50*time.Millisecond)
			r.speak()
			if n := len(r.disp.SentDMs()); n != 0 {
				t.Fatalf("dispatches = %d", n)
			}
		})
	}
}

func TestOpenAISpokenConfirm_OffModeSingleVerifiedTurnSendsOnce(t *testing.T) {
	m := &spokenMock{turns: []spokenMockTurn{{evidence: adapterSpokenRequest, tool: adapterTool}}}
	r := newSpokenAdapterRig(t, spoken.ModeOff, m)
	r.speak()
	if n := len(r.disp.SentDMs()); n != 1 {
		t.Fatalf("dispatches = %d, want 1", n)
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, s := range m.synthRequests {
		if strings.Contains(s, "Say send it") {
			t.Fatalf("off mode must not read back: %q", s)
		}
	}
	if r.sess.SpokenPending() {
		t.Fatal("off mode leaves nothing pending")
	}
}

func TestOpenAISpokenConfirm_NoTranscriptEvidenceNeverSends(t *testing.T) {
	for _, mode := range []spoken.Mode{spoken.ModeOn, spoken.ModeOff} {
		t.Run(string(mode), func(t *testing.T) {
			m := &spokenMock{turns: []spokenMockTurn{{evidence: "", tool: adapterTool}}}
			r := newSpokenAdapterRig(t, mode, m)
			r.speak()
			if n := len(r.disp.SentDMs()); n != 0 || r.sess.SpokenPending() {
				t.Fatalf("dispatches=%d pending=%v", n, r.sess.SpokenPending())
			}
		})
	}
}
