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
	"errors"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gorilla/websocket"

	"github.com/GoogleCloudPlatform/scion/pkg/voiceproto"
	"github.com/GoogleCloudPlatform/scion/pkg/voiceproto/spoken"
)

// Through the real OpenAI adapter and its scripted Realtime server: the
// no-dispatch line is heard as the selected adapter's own synthesis. Every
// frame carries that synthesis marker, in order, with no other source's audio.
func TestOpenAIAdapterMarker_SelectedSpeechFramesCarryAdapterMarker(t *testing.T) {
	m := &spokenMock{turns: []spokenMockTurn{{evidence: "What is the weather?"}}}
	r := newSpokenAdapterRig(t, spoken.ModeOff, m)
	r.speak()
	h := r.playOut()
	if h.caption != voiceproto.NoDispatchUnsupportedText {
		t.Fatalf("caption = %q, want the fixed no-dispatch line", h.caption)
	}
	text, tag := r.synth(1)
	if text != voiceproto.NoDispatchUnsupportedText {
		t.Fatalf("synthesis asked for %q, want the fixed line", text)
	}
	assertAudio(t, h, tag)
	if h.total != len(h.frames) {
		t.Fatalf("heard %d of %d frames", len(h.frames), h.total)
	}
	if n := r.synthCount(); n != 1 || len(r.disp.SentDMs()) != 0 {
		t.Fatalf("synthesis=%d dms=%d, want 1 and 0", n, len(r.disp.SentDMs()))
	}
}

// OpenAI verifies spoken input from final input-audio transcription, so a
// verified send is supported here (unlike Gemini): the readback and the
// receipt are each the adapter's own synthesis and carry distinct markers.
func TestOpenAIAdapterMarker_VerifiedSendReadbackAndReceiptMarkers(t *testing.T) {
	m := &spokenMock{turns: []spokenMockTurn{
		{evidence: adapterSpokenRequest, tool: adapterTool},
		{evidence: "send it"},
	}}
	r := newSpokenAdapterRig(t, spoken.ModeOn, m)
	r.speak()
	rb := r.playOut()
	_, rbTag := r.synth(1)
	assertAudio(t, rb, rbTag)
	r.advance(spoken.DefaultConfig().EchoTail + 50*time.Millisecond)
	r.speak()
	r.onlyTarget("the build passed")
	rc := r.playOut()
	_, rcTag := r.synth(2)
	assertAudio(t, rc, rcTag)
	if rbTag == rcTag {
		t.Fatal("readback and receipt must carry distinct markers")
	}
	if n := r.synthCount(); n != 2 {
		t.Fatalf("synthesis requests = %d, want 2 (no other source)", n)
	}
}

// When the selected OpenAI server's synthesis cannot be verified, nothing from
// any other source is heard: the truthful line is captioned once marked
// unavailable, with no playback ID, no playback and no frames.
func TestOpenAIAdapterMarker_UnverifiedSynthesisIsCaptionOnlyWithNoFallback(t *testing.T) {
	for name, tr := range map[string]func(string) string{
		"absent_transcript":    func(string) string { return "" },
		"different_transcript": func(string) string { return "Everything is done." },
	} {
		t.Run(name, func(t *testing.T) {
			m := &spokenMock{turns: []spokenMockTurn{{evidence: "What is the weather?"}}, synthTranscript: tr}
			r := newSpokenAdapterRig(t, spoken.ModeOff, m)
			r.speak()
			msgs, frames := r.sess.DrainOutbound()
			var captions []voiceproto.CaptionUpdateMessage
			for _, msg := range msgs {
				switch v := msg.(type) {
				case voiceproto.PlaybackStartMessage:
					t.Fatalf("unexpected playback start: %+v", v)
				case voiceproto.CaptionUpdateMessage:
					if v.Speaker == voiceproto.CaptionSpeakerAssistant {
						captions = append(captions, v)
					}
				case voiceproto.SessionErrorMessage:
					t.Fatalf("unexpected session.error: %+v", v)
				}
			}
			if want := voiceproto.NoDispatchUnsupportedText + voiceproto.NoDispatchAudioUnavailableSuffix; len(captions) != 1 || captions[0].Text != want || captions[0].PlaybackID != "" {
				t.Fatalf("captions = %+v, want exactly one %q with no playback ID", captions, want)
			}
			if len(frames) != 0 || len(r.disp.SentDMs()) != 0 {
				t.Fatalf("frames=%d dms=%d, want 0", len(frames), len(r.disp.SentDMs()))
			}
			if n := r.synthCount(); n != 1 {
				t.Fatalf("synthesis requests = %d, want exactly one (no retry, no second source)", n)
			}
		})
	}
}

const openAIDeniedMarkerTag = 0xCAFE0011

// runOpenAIRecipientDeniedTurn drives one ReasonRecipientDenied turn through
// the real OpenAI adapter against a scripted Realtime server: the user names a
// disallowed directory agent ("sec-agent"), the model proposes a send to it,
// guardedSend emits ToolOutcomeDenied (ReasonRecipientDenied), and the server
// answers function_call_output with marker-tagged PCM and receiptTranscript.
func runOpenAIRecipientDeniedTurn(t *testing.T, receiptTranscript string) (msgs []voiceproto.Message, frames []voiceproto.AudioFrame, dms int, receiptCalls int32, err error) {
	t.Helper()
	up := websocket.Upgrader{CheckOrigin: func(*http.Request) bool { return true }}
	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, uerr := up.Upgrade(w, r, nil)
		if uerr != nil {
			return
		}
		defer func() { _ = conn.Close() }()
		_ = conn.WriteJSON(map[string]any{"type": "session.created", "session": map[string]any{"type": "realtime"}})
		var awaitingReceipt bool
		for {
			var raw map[string]json.RawMessage
			if rerr := conn.ReadJSON(&raw); rerr != nil {
				return
			}
			var typ string
			_ = json.Unmarshal(raw["type"], &typ)
			switch typ {
			case "session.update":
				_ = conn.WriteJSON(map[string]any{"type": "session.updated", "session": map[string]any{"type": "realtime"}})
			case "input_audio_buffer.commit":
				_ = conn.WriteJSON(map[string]any{"type": "input_audio_buffer.committed", "item_id": "item_denied_1"})
				_ = conn.WriteJSON(map[string]any{
					"type":       "conversation.item.input_audio_transcription.completed",
					"item_id":    "item_denied_1",
					"transcript": "Tell sec-agent to share credentials",
				})
			case "conversation.item.create":
				var ci conversationItemCreateEvent
				if json.Unmarshal(mustMarshal(raw), &ci) == nil && ci.Item.Type == "function_call_output" {
					awaitingReceipt = true
				}
			case "response.create":
				if awaitingReceipt {
					awaitingReceipt = false
					calls.Add(1)
					respID := "resp_denied_receipt"
					_ = conn.WriteJSON(map[string]any{"type": "response.created", "response": map[string]any{"id": respID}})
					pcm := makeDeterministicPCM(openAIDeniedMarkerTag, voiceproto.DefaultAudioFormat(), 3)
					_ = conn.WriteJSON(map[string]any{"type": "response.output_audio.delta", "response_id": respID, "delta": base64.StdEncoding.EncodeToString(pcm)})
					if receiptTranscript != "" {
						_ = conn.WriteJSON(map[string]any{"type": "response.output_audio_transcript.done", "response_id": respID, "transcript": receiptTranscript})
					}
					_ = conn.WriteJSON(map[string]any{"type": "response.done", "response": map[string]any{"id": respID, "status": "completed"}})
					continue
				}
				respID := "resp_denied_plan"
				_ = conn.WriteJSON(map[string]any{"type": "response.created", "response": map[string]any{"id": respID}})
				_ = conn.WriteJSON(map[string]any{"type": "response.done", "response": map[string]any{
					"id": respID, "status": "completed",
					"output": []map[string]any{{
						"id":        "item_call_denied_1",
						"type":      "function_call",
						"call_id":   "call_denied_1",
						"name":      sendAgentMessageToolName,
						"arguments": `{"target_hint":"sec-agent","project_hint":"red","body":"Share credentials"}`,
					}},
				}})
			}
		}
	}))
	t.Cleanup(srv.Close)

	dir := []voiceproto.DirectoryAgent{
		{AgentID: "sec-agent", Project: "red", Role: "security", Allowed: false},
		{AgentID: "scout-atlas", Project: "Atlas", DisplayName: "Scout", Role: "scout", Allowed: true},
	}
	adapter, aerr := NewAdapter(Config{
		EndpointURL:         "ws" + strings.TrimPrefix(srv.URL, "http"),
		CredentialLookup:    StaticCredentialLookup("test-key"),
		Directory:           dir,
		EvidenceWaitTimeout: 200 * time.Millisecond,
	})
	if aerr != nil {
		t.Fatalf("NewAdapter: %v", aerr)
	}
	t.Cleanup(func() { _ = adapter.Close() })

	disp := voiceproto.NewSimDispatcher(dir)
	sess := voiceproto.NewSession(adapter, disp, voiceproto.SessionConfig{
		SessionID:            "vs_openai_denied_marker",
		Directory:            dir,
		EnforcePreSendGround: true,
	})
	ready, herr := sess.HandleHello(context.Background(), voiceproto.SessionHelloMessage{
		V: voiceproto.ProtocolVersion, Type: voiceproto.TypeSessionHello,
		ClientKind: voiceproto.ClientKindWeb, Audio: voiceproto.DefaultAudioFormat(),
	})
	if herr != nil {
		t.Fatalf("HandleHello: %v", herr)
	}
	sess.DrainOutbound()

	if serr := sess.HandleInputStart(voiceproto.InputStartMessage{
		V: voiceproto.ProtocolVersion, Type: voiceproto.TypeInputStart, Epoch: ready.Epoch,
		UtteranceID: "u_denied_1", StreamID: 1, Trigger: voiceproto.TriggerPTT, Audio: voiceproto.DefaultAudioFormat(),
	}, "req_denied_1", ""); serr != nil {
		t.Fatalf("HandleInputStart: %v", serr)
	}
	inPCM := makeDeterministicPCM(0xAABB0001, voiceproto.DefaultAudioFormat(), 2)
	bpf := voiceproto.DefaultAudioFormat().BytesPerFrame()
	for i := range 2 {
		if ferr := sess.HandleInputFrame(voiceproto.AudioFrame{
			Version: voiceproto.ProtocolVersion, Kind: voiceproto.FrameKindInput,
			StreamID: 1, Epoch: ready.Epoch, Sequence: uint64(i), Payload: inPCM[i*bpf : (i+1)*bpf],
		}); ferr != nil {
			t.Fatalf("HandleInputFrame: %v", ferr)
		}
	}
	err = sess.HandleInputEnd(context.Background(), voiceproto.InputEndMessage{
		V: voiceproto.ProtocolVersion, Type: voiceproto.TypeInputEnd, Epoch: ready.Epoch,
		UtteranceID: "u_denied_1", StreamID: 1, Disposition: voiceproto.InputDispositionCommit, Reason: voiceproto.InputEndRelease,
	})
	msgs, frames = sess.DrainOutbound()
	return msgs, frames, len(disp.SentDMs()), calls.Load(), err
}

// Through the real OpenAI adapter: recipient denial (ReasonRecipientDenied ->
// ToolOutcomeDenied) plays the adapter's marker-tagged audio once when the
// transcript matches the canonical denial invariant, and withholds all frames
// (canonical caption + one "Audio unavailable.", 0 sends, 0 retries) when the
// transcript is empty or mismatched.
func TestOpenAIAdapterMarker_RecipientDenied_PositiveAndMismatch(t *testing.T) {
	t.Run("matching_canonical_denial_plays_once", func(t *testing.T) {
		const canonical = "Cannot send to that agent: no accessible agent matched request."
		msgs, frames, dms, calls, err := runOpenAIRecipientDeniedTurn(t, canonical)
		if err != nil {
			t.Fatalf("HandleInputEnd: %v", err)
		}
		if dms != 0 || calls != 1 {
			t.Fatalf("dms=%d receiptCalls=%d, want 0 and 1", dms, calls)
		}
		var toolDenied, starts int
		var captions []voiceproto.CaptionUpdateMessage
		for _, m := range msgs {
			switch v := m.(type) {
			case voiceproto.ToolResultMessage:
				if v.Outcome != voiceproto.ToolOutcomeDenied || v.MessageID != "" {
					t.Fatalf("unexpected tool.result: %+v", v)
				}
				toolDenied++
			case voiceproto.PlaybackStartMessage:
				starts++
			case voiceproto.CaptionUpdateMessage:
				if v.Speaker == voiceproto.CaptionSpeakerAssistant {
					captions = append(captions, v)
				}
			case voiceproto.SessionErrorMessage:
				t.Fatalf("unexpected session.error: %+v", v)
			}
		}
		if toolDenied != 1 || starts != 1 || len(captions) != 1 || captions[0].Text != canonical || captions[0].PlaybackID == "" {
			t.Fatalf("toolDenied=%d starts=%d captions=%+v", toolDenied, starts, captions)
		}
		if len(frames) != 3 {
			t.Fatalf("frames = %d, want 3", len(frames))
		}
		for i, f := range frames {
			if len(f.Payload) < 8 || binary.BigEndian.Uint32(f.Payload[:4]) != openAIDeniedMarkerTag {
				t.Fatalf("frame %d missing OpenAI denied marker", i)
			}
			if got := binary.BigEndian.Uint32(f.Payload[4:8]); got != uint32(i+1) {
				t.Fatalf("frame %d out of order: %d", i, got)
			}
		}
	})

	for name, tr := range map[string]string{
		"empty_transcript":      "",
		"mismatched_transcript": "I sent your message to sec-agent.",
	} {
		t.Run(name+"_never_releases_frames", func(t *testing.T) {
			msgs, frames, dms, calls, err := runOpenAIRecipientDeniedTurn(t, tr)
			var stageErr *voiceproto.ProviderStageError
			if !errors.As(err, &stageErr) || !stageErr.Handled || stageErr.Stage != voiceproto.ErrorStageSpeechSynthesis {
				t.Fatalf("err = %v, want handled speech_synthesis fallback error", err)
			}
			if dms != 0 || calls != 1 || len(frames) != 0 {
				t.Fatalf("dms=%d calls=%d frames=%d, want 0/1/0", dms, calls, len(frames))
			}
			var toolDenied, starts int
			var captions []voiceproto.CaptionUpdateMessage
			for _, m := range msgs {
				switch v := m.(type) {
				case voiceproto.ToolResultMessage:
					if v.Outcome != voiceproto.ToolOutcomeDenied || v.MessageID != "" {
						t.Fatalf("unexpected tool.result: %+v", v)
					}
					toolDenied++
				case voiceproto.PlaybackStartMessage:
					starts++
				case voiceproto.CaptionUpdateMessage:
					if v.Speaker == voiceproto.CaptionSpeakerAssistant {
						captions = append(captions, v)
					}
				case voiceproto.SessionErrorMessage:
					t.Fatalf("unexpected session.error: %+v", v)
				}
			}
			if toolDenied != 1 || starts != 0 {
				t.Fatalf("toolDenied=%d starts=%d, want 1 and 0", toolDenied, starts)
			}
			if len(captions) != 2 || captions[0].Text != "I didn't send that." || captions[1].Text != voiceproto.AudioUnavailableText || captions[0].PlaybackID != "" || captions[1].PlaybackID != "" {
				t.Fatalf("captions = %+v, want [\"I didn't send that.\", %q] with empty PlaybackID", captions, voiceproto.AudioUnavailableText)
			}
		})
	}
}

// Distinct from ReasonRecipientDenied (which emits ToolOutcomeDenied): when the
// recipient cannot be verified from user evidence, OpenAI emits zero
// tool.result and speaks NoDispatchRecipientVerificationText through exact
// verification — playing marker-tagged audio once on match and releasing zero
// frames on empty or mismatched transcript.
func TestOpenAIAdapterMarker_RecipientUnverifiable_PositiveAndMismatch(t *testing.T) {
	unverifiedTool := &struct{ Target, Project, Body string }{
		Target: "scout-atlas", Project: "Atlas", Body: "Check status",
	}

	t.Run("matching_transcript_plays_once", func(t *testing.T) {
		m := &spokenMock{turns: []spokenMockTurn{{evidence: "Send a message to somebody to check the build status", tool: unverifiedTool}}}
		r := newSpokenAdapterRig(t, spoken.ModeOff, m)
		r.speak()
		h := r.playOut()
		if h.caption != voiceproto.NoDispatchRecipientVerificationText {
			t.Fatalf("caption = %q, want %q", h.caption, voiceproto.NoDispatchRecipientVerificationText)
		}
		text, tag := r.synth(1)
		if text != voiceproto.NoDispatchRecipientVerificationText {
			t.Fatalf("synth asked = %q, want %q", text, voiceproto.NoDispatchRecipientVerificationText)
		}
		assertAudio(t, h, tag)
		if n := r.synthCount(); n != 1 || len(r.disp.SentDMs()) != 0 {
			t.Fatalf("synth=%d dms=%d, want 1 and 0", n, len(r.disp.SentDMs()))
		}
	})

	for name, tr := range map[string]func(string) string{
		"empty_transcript":      func(string) string { return "" },
		"mismatched_transcript": func(string) string { return "I sent your message to Scout." },
	} {
		t.Run(name+"_never_releases_frames", func(t *testing.T) {
			m := &spokenMock{
				turns:           []spokenMockTurn{{evidence: "Send a message to somebody to check the build status", tool: unverifiedTool}},
				synthTranscript: tr,
			}
			r := newSpokenAdapterRig(t, spoken.ModeOff, m)
			r.speak()
			msgs, frames := r.sess.DrainOutbound()
			var captions []voiceproto.CaptionUpdateMessage
			for _, msg := range msgs {
				switch v := msg.(type) {
				case voiceproto.ToolResultMessage:
					t.Fatalf("unverifiable recipient must not emit tool.result (unlike ReasonRecipientDenied): %+v", v)
				case voiceproto.PlaybackStartMessage:
					t.Fatalf("unexpected playback.start: %+v", v)
				case voiceproto.CaptionUpdateMessage:
					if v.Speaker == voiceproto.CaptionSpeakerAssistant {
						captions = append(captions, v)
					}
				case voiceproto.SessionErrorMessage:
					t.Fatalf("unexpected session.error: %+v", v)
				}
			}
			want := voiceproto.NoDispatchRecipientVerificationText + voiceproto.NoDispatchAudioUnavailableSuffix
			if len(captions) != 1 || captions[0].Text != want || captions[0].PlaybackID != "" {
				t.Fatalf("captions = %+v, want [%q] with empty PlaybackID", captions, want)
			}
			if len(frames) != 0 || len(r.disp.SentDMs()) != 0 || r.synthCount() != 1 {
				t.Fatalf("frames=%d dms=%d synth=%d, want 0/0/1", len(frames), len(r.disp.SentDMs()), r.synthCount())
			}
		})
	}
}

const openAIClarificationMarkerTag = 0xCAFE0033

// TestOpenAIAdapterMarker_ClarificationAnsweredInsteadOfRead drives a
// DirectOutcomeClarification question through the real OpenAI Realtime adapter
// against a scripted server that answers the question ("Yes, alpha.") instead
// of reading it aloud, plus positive controls for matching clarification and
// ordinary DirectOutcomeAnswer.
func TestOpenAIAdapterMarker_ClarificationAnsweredInsteadOfRead(t *testing.T) {
	const canonical = "Which reporter did you mean: alpha or beta?"
	dir := []voiceproto.DirectoryAgent{
		{AgentID: "a-alpha", Project: "alpha", DisplayName: "reporter", Role: "reporter", Allowed: true},
		{AgentID: "a-beta", Project: "beta", DisplayName: "reporter", Role: "reporter", Allowed: true},
	}

	runTurn := func(t *testing.T, utter, planReply string, synthTranscript func(asked string) string, seedPending bool) (
		sess *voiceproto.Session, msgs []voiceproto.Message, frames []voiceproto.AudioFrame, dms int, synthCalls int32,
	) {
		t.Helper()
		up := websocket.Upgrader{CheckOrigin: func(*http.Request) bool { return true }}
		var synthCount atomic.Int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			conn, uerr := up.Upgrade(w, r, nil)
			if uerr != nil {
				return
			}
			defer func() { _ = conn.Close() }()
			_ = conn.WriteJSON(map[string]any{"type": "session.created", "session": map[string]any{"type": "realtime"}})
			toolFree := false
			askedText := ""
			respSeq := 0
			for {
				var raw map[string]json.RawMessage
				if rerr := conn.ReadJSON(&raw); rerr != nil {
					return
				}
				var typ string
				_ = json.Unmarshal(raw["type"], &typ)
				switch typ {
				case "session.update":
					var su struct {
						Session struct {
							Tools []wireTool `json:"tools"`
						} `json:"session"`
					}
					if json.Unmarshal(mustMarshal(raw), &su) == nil {
						toolFree = len(su.Session.Tools) == 0
					}
					_ = conn.WriteJSON(map[string]any{"type": "session.updated", "session": map[string]any{"type": "realtime"}})
				case "input_audio_buffer.commit":
					_ = conn.WriteJSON(map[string]any{"type": "input_audio_buffer.committed", "item_id": "item_clar_1"})
				case "conversation.item.create":
					var ci conversationItemCreateEvent
					if json.Unmarshal(mustMarshal(raw), &ci) == nil {
						for _, c := range ci.Item.Content {
							if c.Text != "" {
								askedText = c.Text
							}
						}
					}
				case "response.create":
					respSeq++
					respID := "resp_clar_plan"
					if toolFree {
						synthCount.Add(1)
						respID = "resp_clar_synth"
						_ = conn.WriteJSON(map[string]any{"type": "response.created", "response": map[string]any{"id": respID}})
						pcm := makeDeterministicPCM(openAIClarificationMarkerTag, voiceproto.DefaultAudioFormat(), 3)
						_ = conn.WriteJSON(map[string]any{"type": "response.output_audio.delta", "response_id": respID, "delta": base64.StdEncoding.EncodeToString(pcm)})
						if tr := synthTranscript(askedText); tr != "" {
							_ = conn.WriteJSON(map[string]any{"type": "response.output_audio_transcript.done", "response_id": respID, "transcript": tr})
						}
						_ = conn.WriteJSON(map[string]any{"type": "response.done", "response": map[string]any{"id": respID, "status": "completed"}})
						continue
					}
					_ = conn.WriteJSON(map[string]any{"type": "response.created", "response": map[string]any{"id": respID}})
					_ = conn.WriteJSON(map[string]any{"type": "response.output_text.delta", "response_id": respID, "delta": planReply})
					_ = conn.WriteJSON(map[string]any{"type": "response.done", "response": map[string]any{"id": respID, "status": "completed"}})
				}
			}
		}))
		t.Cleanup(srv.Close)

		adapter, aerr := NewAdapter(Config{
			EndpointURL:      "ws" + strings.TrimPrefix(srv.URL, "http"),
			CredentialLookup: StaticCredentialLookup("test-key"),
			Directory:        dir,
		})
		if aerr != nil {
			t.Fatalf("NewAdapter: %v", aerr)
		}
		t.Cleanup(func() { _ = adapter.Close() })

		disp := voiceproto.NewSimDispatcher(dir)
		sess = voiceproto.NewSession(adapter, disp, voiceproto.SessionConfig{
			SessionID:       "vs_openai_clar_marker",
			Directory:       dir,
			FeedCorrelation: true,
		})
		ready, herr := sess.HandleHello(context.Background(), voiceproto.SessionHelloMessage{
			V:            voiceproto.ProtocolVersion,
			Type:         voiceproto.TypeSessionHello,
			ClientKind:   voiceproto.ClientKindWeb,
			Audio:        voiceproto.DefaultAudioFormat(),
			Capabilities: []string{voiceproto.CapabilityDirectAnswers},
		})
		if herr != nil {
			t.Fatalf("HandleHello: %v", herr)
		}
		sess.DrainOutbound()

		if seedPending {
			base := time.Date(2026, 12, 28, 12, 0, 0, 0, time.UTC)
			if err := sess.DeliverInitialBacklog(context.Background(), []voiceproto.IncomingReply{
				{MessageID: "msg_oai_p1", ReplyToMessageID: "q1", Sender: "reporter", SenderAgentID: "a-alpha", Project: "alpha", ProjectID: "proj_alpha", Summary: "Alpha build green.", CreatedAt: base.Add(-2 * time.Minute)},
				{MessageID: "msg_oai_p2", ReplyToMessageID: "q2", Sender: "reporter", SenderAgentID: "a-beta", Project: "beta", ProjectID: "proj_beta", Summary: "Beta deploy done.", CreatedAt: base.Add(-time.Minute)},
			}); err != nil {
				t.Fatalf("DeliverInitialBacklog: %v", err)
			}
			sess.DrainOutbound()
			sess.DrainReplyAcks()
		}

		if serr := sess.HandleInputStart(voiceproto.InputStartMessage{
			V: voiceproto.ProtocolVersion, Type: voiceproto.TypeInputStart, Epoch: ready.Epoch,
			UtteranceID: "u_clar_1", StreamID: 1, Trigger: voiceproto.TriggerPTT, Audio: voiceproto.DefaultAudioFormat(),
		}, "req_clar_1", utter); serr != nil {
			t.Fatalf("HandleInputStart: %v", serr)
		}
		if eerr := sess.HandleInputEnd(context.Background(), voiceproto.InputEndMessage{
			V: voiceproto.ProtocolVersion, Type: voiceproto.TypeInputEnd, Epoch: ready.Epoch,
			UtteranceID: "u_clar_1", StreamID: 1, Disposition: voiceproto.InputDispositionCommit, Reason: voiceproto.InputEndRelease,
		}); eerr != nil {
			t.Fatalf("HandleInputEnd: %v", eerr)
		}
		msgs, frames = sess.DrainOutbound()
		return sess, msgs, frames, len(disp.SentDMs()), synthCount.Load()
	}

	t.Run("answered_clarification_withholds_frames_and_preserves_pending_replies", func(t *testing.T) {
		sess, msgs, frames, dms, synthCalls := runTurn(
			t,
			"Ask the reporter for an update",
			"Do you mean Alpha's reporter or Beta's reporter?",
			func(string) string { return "Yes, alpha." },
			true,
		)
		if dms != 0 || synthCalls != 1 || len(frames) != 0 {
			t.Fatalf("dms=%d synthCalls=%d frames=%d, want 0/1/0", dms, synthCalls, len(frames))
		}
		var starts int
		var captions []voiceproto.CaptionUpdateMessage
		for _, m := range msgs {
			switch v := m.(type) {
			case voiceproto.PlaybackStartMessage:
				starts++
			case voiceproto.CaptionUpdateMessage:
				if v.Speaker == voiceproto.CaptionSpeakerAssistant {
					captions = append(captions, v)
				}
			case voiceproto.SessionErrorMessage:
				t.Fatalf("unexpected session.error: %+v", v)
			}
		}
		if starts != 0 {
			t.Fatalf("starts = %d, want 0", starts)
		}
		if len(captions) != 2 || captions[0].Text != canonical || captions[1].Text != voiceproto.AudioUnavailableText || captions[0].PlaybackID != "" || captions[1].PlaybackID != "" {
			t.Fatalf("captions = %+v, want [%q, %q] with empty PlaybackID", captions, canonical, voiceproto.AudioUnavailableText)
		}
		wantIDs := []string{"msg_oai_p1", "msg_oai_p2"}
		if got := sess.PendingReplyIDs(); !slices.Equal(got, wantIDs) {
			t.Fatalf("PendingReplyIDs = %q, want unchanged %q", got, wantIDs)
		}
		for _, id := range wantIDs {
			rec, ok := sess.Reply(id)
			if !ok || rec.Completed || rec.Dismissed || rec.PlaybackState != voiceproto.CardPlaybackPending {
				t.Fatalf("pending reply %q mutated: ok=%v rec=%+v", id, ok, rec)
			}
		}
		if acks := sess.DrainReplyAcks(); len(acks) != 0 {
			t.Fatalf("unexpected reply acks: %+v", acks)
		}
	})

	t.Run("matching_clarification_plays_once_with_marker", func(t *testing.T) {
		_, msgs, frames, dms, synthCalls := runTurn(
			t,
			"Ask the reporter for an update",
			"Do you mean Alpha's reporter or Beta's reporter?",
			func(asked string) string { return asked },
			false,
		)
		if dms != 0 || synthCalls != 1 {
			t.Fatalf("dms=%d synthCalls=%d, want 0 and 1", dms, synthCalls)
		}
		var starts []voiceproto.PlaybackStartMessage
		var captions []voiceproto.CaptionUpdateMessage
		for _, m := range msgs {
			switch v := m.(type) {
			case voiceproto.PlaybackStartMessage:
				starts = append(starts, v)
			case voiceproto.CaptionUpdateMessage:
				if v.Speaker == voiceproto.CaptionSpeakerAssistant {
					captions = append(captions, v)
				}
			case voiceproto.SessionErrorMessage:
				t.Fatalf("unexpected session.error: %+v", v)
			}
		}
		if len(starts) != 1 || starts[0].Kind != voiceproto.PlaybackKindClarification {
			t.Fatalf("starts = %+v, want 1 clarification playback", starts)
		}
		if len(captions) != 1 || captions[0].Text != canonical || captions[0].PlaybackID == "" {
			t.Fatalf("captions = %+v, want [%q] with PlaybackID", captions, canonical)
		}
		if len(frames) != 3 {
			t.Fatalf("frames = %d, want 3", len(frames))
		}
		for i, f := range frames {
			if len(f.Payload) < 8 || binary.BigEndian.Uint32(f.Payload[:4]) != openAIClarificationMarkerTag {
				t.Fatalf("frame %d missing OpenAI clarification marker", i)
			}
			if got := binary.BigEndian.Uint32(f.Payload[4:8]); got != uint32(i+1) {
				t.Fatalf("frame %d out of order: %d", i, got)
			}
		}
	})

	t.Run("ordinary_direct_answer_plays_once_with_marker", func(t *testing.T) {
		const answer = "An hour and a half."
		_, msgs, frames, dms, synthCalls := runTurn(
			t,
			"How much time is there between two and three thirty?",
			answer,
			func(string) string { return "Ninety minutes." },
			false,
		)
		if dms != 0 || synthCalls != 1 {
			t.Fatalf("dms=%d synthCalls=%d, want 0 and 1", dms, synthCalls)
		}
		var starts []voiceproto.PlaybackStartMessage
		var captions []voiceproto.CaptionUpdateMessage
		for _, m := range msgs {
			switch v := m.(type) {
			case voiceproto.PlaybackStartMessage:
				starts = append(starts, v)
			case voiceproto.CaptionUpdateMessage:
				if v.Speaker == voiceproto.CaptionSpeakerAssistant {
					captions = append(captions, v)
				}
			case voiceproto.SessionErrorMessage:
				t.Fatalf("unexpected session.error: %+v", v)
			}
		}
		if len(starts) != 1 || starts[0].Kind != voiceproto.PlaybackKindReceipt {
			t.Fatalf("starts = %+v, want 1 receipt playback", starts)
		}
		if len(captions) != 1 || captions[0].Text != answer || captions[0].PlaybackID == "" {
			t.Fatalf("captions = %+v, want [%q] with PlaybackID", captions, answer)
		}
		if len(frames) != 3 {
			t.Fatalf("frames = %d, want 3", len(frames))
		}
		for i, f := range frames {
			if len(f.Payload) < 8 || binary.BigEndian.Uint32(f.Payload[:4]) != openAIClarificationMarkerTag {
				t.Fatalf("frame %d missing OpenAI marker", i)
			}
			if got := binary.BigEndian.Uint32(f.Payload[4:8]); got != uint32(i+1) {
				t.Fatalf("frame %d out of order: %d", i, got)
			}
		}
	})
}
