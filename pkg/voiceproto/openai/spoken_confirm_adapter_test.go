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
	"encoding/binary"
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
	// synthTags records the PCM marker of each synthesized utterance (index
	// matches synthRequests), so tests can tell exactly whose audio was heard.
	synthTags []uint32
	// receiptTags records the PCM marker of each model-spoken receipt on the
	// main connection (the legacy tool-result narration path).
	receiptTags []uint32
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
		var awaitingReceipt bool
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
					if ci.Item.Type == "function_call_output" {
						awaitingReceipt = true
					}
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
					m.mu.Lock()
					tag := 0xBEEF0000 + uint32(len(m.synthRequests))
					m.synthTags = append(m.synthTags, tag)
					m.mu.Unlock()
					pcm := makeDeterministicPCM(tag, voiceproto.DefaultAudioFormat(), frames)
					_ = conn.WriteJSON(map[string]any{"type": "response.output_audio.delta", "response_id": respID, "delta": base64.StdEncoding.EncodeToString(pcm)})
					if tr != "" {
						_ = conn.WriteJSON(map[string]any{"type": "response.output_audio_transcript.done", "response_id": respID, "transcript": tr})
					}
					_ = conn.WriteJSON(map[string]any{"type": "response.done", "response": map[string]any{"id": respID, "status": "completed"}})
					continue
				}
				if awaitingReceipt {
					awaitingReceipt = false
					m.mu.Lock()
					tag := 0xCAFE0000 + uint32(len(m.receiptTags)+1)
					m.receiptTags = append(m.receiptTags, tag)
					m.mu.Unlock()
					pcm := makeDeterministicPCM(tag, voiceproto.DefaultAudioFormat(), 3)
					_ = conn.WriteJSON(map[string]any{"type": "response.output_audio.delta", "response_id": respID, "delta": base64.StdEncoding.EncodeToString(pcm)})
					_ = conn.WriteJSON(map[string]any{"type": "response.output_audio_transcript.delta", "response_id": respID, "delta": "Sent to Scout in project Atlas."})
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

// heard is what the client actually received for one playback.
type heard struct {
	caption string
	frames  [][]byte
	total   int
}

// pull drains outbound items, recording any playback start, caption and frames.
func (r *spokenAdapterRig) pull(h *heard, start **voiceproto.PlaybackStartMessage) {
	msgs, frames := r.sess.DrainOutbound()
	for _, m := range msgs {
		switch v := m.(type) {
		case voiceproto.PlaybackStartMessage:
			c := v
			*start = &c
		case voiceproto.CaptionUpdateMessage:
			if v.Speaker == voiceproto.CaptionSpeakerAssistant {
				h.caption = v.Text
			}
		}
	}
	for _, f := range frames {
		h.frames = append(h.frames, append([]byte(nil), f.Payload...))
	}
}

// listen plays the active playback out like a client: it acknowledges only
// frames it actually received, in fake real time, and fails if the advertised
// frame count and the emitted frames disagree. ok is false when no playback
// started (a caption-only outcome).
func (r *spokenAdapterRig) listen() (heard, bool) {
	r.t.Helper()
	var h heard
	var start *voiceproto.PlaybackStartMessage
	r.pull(&h, &start)
	if start == nil {
		return h, false
	}
	h.total = start.TotalFrames
	fd := time.Duration(voiceproto.DefaultAudioFormat().FrameDurationMs) * time.Millisecond
	for i := 0; i < start.TotalFrames; i++ {
		if i >= len(h.frames) {
			r.pull(&h, &start)
		}
		if i >= len(h.frames) {
			r.t.Fatalf("playback advertises %d frames but only %d were emitted", start.TotalFrames, len(h.frames))
		}
		r.advance(fd)
		st := voiceproto.PlaybackAckProgress
		if i == start.TotalFrames-1 {
			st = voiceproto.PlaybackAckCompleted
		}
		if err := r.sess.HandlePlaybackAck(context.Background(), voiceproto.PlaybackAckMessage{
			V: voiceproto.ProtocolVersion, Type: voiceproto.TypePlaybackAck, Epoch: r.epoch,
			PlaybackID: start.PlaybackID, Generation: start.Generation, Seq: int64(i), Status: st,
		}); err != nil {
			r.t.Fatalf("ack %d: %v", i, err)
		}
	}
	r.pull(&h, &start)
	if len(h.frames) != start.TotalFrames {
		r.t.Fatalf("emitted %d frames, advertised %d", len(h.frames), start.TotalFrames)
	}
	return h, true
}

// speakWith scripts one more committed turn and speaks it.
func (r *spokenAdapterRig) speakWith(turn spokenMockTurn) {
	r.t.Helper()
	r.mock.mu.Lock()
	r.mock.turns = append(r.mock.turns, turn)
	r.mock.mu.Unlock()
	r.advance(spoken.DefaultConfig().EchoTail + 50*time.Millisecond)
	r.speak()
}

// playOut requires an audible playback.
func (r *spokenAdapterRig) playOut() heard {
	r.t.Helper()
	h, ok := r.listen()
	if !ok {
		r.t.Fatalf("no playback started (caption=%q)", h.caption)
	}
	return h
}

// synth returns the n-th (1-based) synthesis request text and PCM marker.
func (r *spokenAdapterRig) synth(n int) (string, uint32) {
	r.t.Helper()
	r.mock.mu.Lock()
	defer r.mock.mu.Unlock()
	if n < 1 || n > len(r.mock.synthRequests) || n > len(r.mock.synthTags) {
		r.t.Fatalf("synthesis #%d not requested (have %d)", n, len(r.mock.synthRequests))
	}
	return r.mock.synthRequests[n-1], r.mock.synthTags[n-1]
}

func (r *spokenAdapterRig) synthCount() int {
	r.mock.mu.Lock()
	defer r.mock.mu.Unlock()
	return len(r.mock.synthRequests)
}

// assertAudio requires every received frame to carry the marker of the expected
// synthesis, in order.
func assertAudio(t *testing.T, h heard, tag uint32) {
	t.Helper()
	if len(h.frames) == 0 {
		t.Fatal("no audio frames were heard")
	}
	for i, f := range h.frames {
		if len(f) < 8 || binary.BigEndian.Uint32(f[:4]) != tag {
			t.Fatalf("frame %d does not carry marker %#x", i, tag)
		}
		if got := binary.BigEndian.Uint32(f[4:8]); got != uint32(i+1) {
			t.Fatalf("frame %d out of order (counter %d)", i, got)
		}
	}
}

// assertBundled requires audible frames that carry none of the provider markers:
// the trusted bundled speech, never provider audio.
func assertBundled(t *testing.T, h heard) {
	t.Helper()
	if len(h.frames) == 0 {
		t.Fatal("no bundled audio was heard")
	}
	for i, f := range h.frames {
		if len(f) >= 4 {
			if p := binary.BigEndian.Uint32(f[:4]) >> 16; p == 0xBEEF || p == 0xCAFE {
				t.Fatalf("frame %d is provider audio", i)
			}
		}
	}
}

func (r *spokenAdapterRig) onlyTarget(body string) {
	r.t.Helper()
	dms := r.disp.SentDMs()
	if len(dms) != 1 || dms[0].Recipient != "scout-atlas" || dms[0].Body != body {
		r.t.Fatalf("sent = %+v, want exactly one DM to scout-atlas with %q", dms, body)
	}
}

const adapterSpokenRequest = "Tell Scout in Atlas the build passed"

var adapterTool = &struct{ Target, Project, Body string }{"scout", "atlas", "the build passed"}

// readbackOnly applies a transcript mutation to the readback utterance only.
func readbackOnly(mut func(string) string) func(string) string {
	return func(s string) string {
		if strings.Contains(s, voiceproto.SpokenInstructionsText) {
			return mut(s)
		}
		return s
	}
}

// Through the real OpenAI adapter (scripted WebSocket audio, transcription and
// synthesis events): the readback and the receipt are heard with the right
// markers, and only a verified whole-answer confirmation sends, once.
func TestOpenAISpokenConfirm_OnModeReadbackConfirmAndReceiptAudio(t *testing.T) {
	m := &spokenMock{turns: []spokenMockTurn{
		{evidence: adapterSpokenRequest, tool: adapterTool},
		{evidence: "send it"},
	}}
	r := newSpokenAdapterRig(t, spoken.ModeOn, m)
	r.speak()
	if len(r.disp.SentDMs()) != 0 {
		t.Fatalf("dispatched before confirmation: %d", len(r.disp.SentDMs()))
	}
	rb := r.playOut()
	text, tag := r.synth(1)
	if !strings.HasPrefix(text, "To Scout in Atlas. Message — the build passed.") || !strings.HasSuffix(text, voiceproto.SpokenInstructionsText) {
		t.Fatalf("readback text = %q", text)
	}
	assertAudio(t, rb, tag)
	if rb.total != len(rb.frames) {
		t.Fatalf("heard %d of %d frames", len(rb.frames), rb.total)
	}

	r.advance(spoken.DefaultConfig().EchoTail + 50*time.Millisecond)
	r.speak()
	r.onlyTarget("the build passed")
	rc := r.playOut()
	rtext, rtag := r.synth(2)
	if !strings.HasPrefix(rtext, "Sent to Scout in Atlas") {
		t.Fatalf("receipt text = %q", rtext)
	}
	assertAudio(t, rc, rtag)
	if rtag == tag {
		t.Fatal("receipt must be its own synthesis")
	}
	if n := r.synthCount(); n != 2 {
		t.Fatalf("synthesis requests = %d, want readback and receipt only", n)
	}
	// A repeated confirmation sends nothing more.
	r.speakWith(spokenMockTurn{evidence: "send it"})
	r.onlyTarget("the build passed")
}

func TestOpenAISpokenConfirm_AlteredReadbackNeverArmsSpeaksRefusalAndSendsNothing(t *testing.T) {
	muts := map[string]func(string) string{
		"missing":   func(string) string { return "" },
		"truncated": func(s string) string { return s[:len(s)/2] },
		"swapped":   func(s string) string { return strings.Replace(s, "Scout", "Orbit", 1) },
		"body":      func(s string) string { return strings.Replace(s, "passed", "failed", 1) },
		"reversed": func(s string) string {
			w := strings.Fields(s)
			for i, j := 0, len(w)-1; i < j; i, j = i+1, j-1 {
				w[i], w[j] = w[j], w[i]
			}
			return strings.Join(w, " ")
		},
	}
	for name, mut := range muts {
		t.Run(name, func(t *testing.T) {
			m := &spokenMock{turns: []spokenMockTurn{
				{evidence: adapterSpokenRequest, tool: adapterTool},
				{evidence: "send it"},
			}, synthTranscript: readbackOnly(mut)}
			r := newSpokenAdapterRig(t, spoken.ModeOn, m)
			r.speak()
			if r.sess.SpokenPending() {
				t.Fatal("pending must be withdrawn")
			}
			refusal := r.playOut()
			readbackText, readbackTag := r.synth(1)
			if !strings.Contains(readbackText, voiceproto.SpokenInstructionsText) {
				t.Fatalf("first synthesis was not the readback: %q", readbackText)
			}
			if refusal.caption != voiceproto.SpokenReadbackUnavailableText {
				t.Fatalf("refusal caption = %q", refusal.caption)
			}
			_, refusalTag := r.synth(2)
			assertAudio(t, refusal, refusalTag)
			for _, f := range refusal.frames {
				if binary.BigEndian.Uint32(f[:4]) == readbackTag {
					t.Fatal("rejected readback audio reached the client")
				}
			}
			r.advance(spoken.DefaultConfig().EchoTail + 50*time.Millisecond)
			r.speak()
			if n := len(r.disp.SentDMs()); n != 0 {
				t.Fatalf("dispatches = %d", n)
			}
			// The readback, the verified refusal, then the selected provider's
			// spoken no-dispatch line for the later "send it" turn (nothing
			// pending to send).
			if n := r.synthCount(); n != 3 {
				t.Fatalf("synthesis requests = %d, want the readback, the refusal and the no-dispatch line", n)
			}
			if text, _ := r.synth(3); text != voiceproto.NoDispatchUnsupportedText {
				t.Fatalf("third synthesis = %q, want the no-dispatch line", text)
			}
		})
	}
}

// Symbols and units are part of the authorized message: audio that drops them
// is rejected at the adapter, with no arming and no send after "send it".
func TestOpenAISpokenConfirm_ReadbackDroppingSymbolsIsRejected(t *testing.T) {
	cases := []struct {
		name, say, body string
		mut             func(string) string
	}{
		{"sign", "Tell Scout in Atlas set the offset to -5", "set the offset to -5", func(s string) string { return strings.Replace(s, "-5", "5", 1) }},
		{"percent", "Tell Scout in Atlas set the threshold to 5%", "set the threshold to 5%", func(s string) string { return strings.Replace(s, "5%", "5", 1) }},
		// Leading decimals and operators such as "!=" are covered at the verifier:
		// the grounding stage asks for the message again before such a body can
		// reach a readback, so no readback exists to alter.
		{"plus plus", "Tell Scout in Atlas use C++", "use C++", func(s string) string { return strings.Replace(s, "C++", "C", 1) }},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			tool := &struct{ Target, Project, Body string }{"scout", "atlas", tc.body}
			m := &spokenMock{turns: []spokenMockTurn{{evidence: tc.say, tool: tool}, {evidence: "send it"}}, synthTranscript: readbackOnly(tc.mut)}
			r := newSpokenAdapterRig(t, spoken.ModeOn, m)
			r.speak()
			if r.sess.SpokenPending() {
				t.Fatal("an altered readback must not leave a pending request")
			}
			text, _ := r.synth(1)
			if !strings.Contains(text, tc.body) {
				t.Skipf("body was not carried into the readback (%q); grounding changed it", text)
			}
			r.playOut()
			r.advance(spoken.DefaultConfig().EchoTail + 50*time.Millisecond)
			r.speak()
			if n := len(r.disp.SentDMs()); n != 0 {
				t.Fatalf("dispatches = %d", n)
			}
		})
	}
}

// A provider that verifies nothing gets one attempt for the readback and one
// for the refusal; nothing unverified is heard and the refusal is captioned as
// unspoken.
func TestOpenAISpokenConfirm_RefusalAfterRejectedReadbackWithUnverifiableProviderIsCaptionOnly(t *testing.T) {
	m := &spokenMock{turns: []spokenMockTurn{{evidence: adapterSpokenRequest, tool: adapterTool}},
		synthTranscript: func(string) string { return "" }}
	r := newSpokenAdapterRig(t, spoken.ModeOn, m)
	r.speak()
	h, ok := r.listen()
	if ok || len(h.frames) != 0 {
		t.Fatalf("no audio may play (started=%v frames=%d)", ok, len(h.frames))
	}
	if want := voiceproto.SpokenReadbackUnavailableText + " " + voiceproto.SpokenAudioUnavailableCaption; h.caption != want {
		t.Fatalf("caption = %q, want %q", h.caption, want)
	}
	if n := r.synthCount(); n != 2 || len(r.disp.SentDMs()) != 0 {
		t.Fatalf("synthesis=%d dispatches=%d, want two attempts and no send", n, len(r.disp.SentDMs()))
	}
}

// A receipt the provider cannot verify is replaced by the matching bundled
// line; the send still happened exactly once.
func TestOpenAISpokenConfirm_UnverifiableReceiptUsesBundledAcceptedLine(t *testing.T) {
	m := &spokenMock{turns: []spokenMockTurn{
		{evidence: adapterSpokenRequest, tool: adapterTool},
		{evidence: "send it"},
	}, synthTranscript: func(s string) string {
		if strings.HasPrefix(s, "Sent to") {
			return "I did not send that."
		}
		return s
	}}
	r := newSpokenAdapterRig(t, spoken.ModeOn, m)
	r.speak()
	r.playOut()
	r.advance(spoken.DefaultConfig().EchoTail + 50*time.Millisecond)
	r.speak()
	r.onlyTarget("the build passed")
	h, ok := r.listen()
	if !ok {
		t.Fatal("expected the bundled receipt to play")
	}
	assertBundled(t, h)
	if h.caption != voiceproto.ReceiptFallbackSpokenText {
		t.Fatalf("caption = %q", h.caption)
	}
}

func TestOpenAISpokenConfirm_OffModeSingleVerifiedTurnSendsOnceWithReceiptAudio(t *testing.T) {
	m := &spokenMock{turns: []spokenMockTurn{{evidence: adapterSpokenRequest, tool: adapterTool}}}
	r := newSpokenAdapterRig(t, spoken.ModeOff, m)
	r.speak()
	r.onlyTarget("the build passed")
	rc := r.playOut()
	m.mu.Lock()
	receipts := append([]uint32(nil), m.receiptTags...)
	m.mu.Unlock()
	if len(receipts) != 1 {
		t.Fatalf("receipt narrations = %d, want 1", len(receipts))
	}
	assertAudio(t, rc, receipts[0])
	if n := r.synthCount(); n != 0 {
		t.Fatalf("off mode must not synthesize a readback or prompt (%d syntheses)", n)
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
			// The refusal is spoken once, by the selected provider only.
			h, ok := r.listen()
			if !ok {
				t.Fatal("a missing-evidence send must be refused aloud")
			}
			text, tag := r.synth(1)
			if text != voiceproto.SpokenUnverifiedText || r.synthCount() != 1 {
				t.Fatalf("synthesis text=%q count=%d, want one refusal", text, r.synthCount())
			}
			assertAudio(t, h, tag)
		})
	}
}

// Positive control: a faithful readback that speaks the symbols in words is
// accepted and the confirmed send carries the symbols exactly.
func TestOpenAISpokenConfirm_ReadbackSpeakingSymbolsAsWordsIsAccepted(t *testing.T) {
	tool := &struct{ Target, Project, Body string }{"scout", "atlas", "use C++ at 5%"}
	m := &spokenMock{turns: []spokenMockTurn{
		{evidence: "Tell Scout in Atlas use C++ at 5%", tool: tool},
		{evidence: "send it"},
	}, synthTranscript: readbackOnly(func(s string) string {
		return strings.NewReplacer("C++", "C plus plus", "5%", "5 percent").Replace(s)
	})}
	r := newSpokenAdapterRig(t, spoken.ModeOn, m)
	r.speak()
	if !r.sess.SpokenPending() {
		t.Fatal("a faithful readback must arm the confirmation")
	}
	text, tag := r.synth(1)
	assertAudio(t, r.playOut(), tag)
	if !strings.Contains(text, "use C++ at 5%") {
		t.Fatalf("readback text = %q", text)
	}
	r.advance(spoken.DefaultConfig().EchoTail + 50*time.Millisecond)
	r.speak()
	r.onlyTarget("use C++ at 5%")
}
