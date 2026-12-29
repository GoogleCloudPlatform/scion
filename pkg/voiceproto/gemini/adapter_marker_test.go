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
)

// geminiMarkerTag is the PCM marker the scripted Gemini Live server stamps on
// every frame of the speech it synthesizes for the selected adapter.
const geminiMarkerTag = 0xA11CE001

// runGeminiMarkerTurn drives one no-answer turn through the real Gemini adapter
// against a scripted Live server: the planning turn returns nothing, and the
// following speak request is answered with marker-tagged audio whose output
// transcript is transcript(text). It returns what the client observed.
func runGeminiMarkerTurn(t *testing.T, transcript func(text string) string) (captions []voiceproto.CaptionUpdateMessage, starts int, frames []voiceproto.AudioFrame, dms int, turns int32) {
	t.Helper()
	var providerTurns atomic.Int32
	ms := startMockGeminiServer(t, func(t *testing.T, conn *websocket.Conn, raw map[string]any) {
		if _, ok := raw["clientContent"]; !ok {
			return
		}
		if providerTurns.Add(1) == 1 {
			_ = conn.WriteJSON(audioChunkMsg(nil, "", true))
			return
		}
		text := clientContentText(raw)
		pcm := makeDeterministicPCM(geminiMarkerTag, voiceproto.DefaultAudioFormat(), 3)
		_ = conn.WriteJSON(audioChunkMsg(pcm, transcript(text), true))
	})
	agents := []voiceproto.DirectoryAgent{{AgentID: "build-red", Project: "red", Role: "build", Allowed: true}}
	adapter, err := NewAdapter(Config{EndpointURL: ms.wsURL, CredentialLookup: StaticCredentialLookup("test-key"), Directory: agents})
	if err != nil {
		t.Fatalf("NewAdapter: %v", err)
	}
	t.Cleanup(func() { _ = adapter.Close() })
	sess, disp, epoch := newTestSession(t, adapter, agents)
	if err := runCommittedTurnErr(t, sess, epoch, "utt_marker", "req_marker", "Status?", 1); err != nil {
		t.Fatalf("runCommittedTurnErr: %v", err)
	}
	for _, m := range sess.OutboundMessages() {
		switch v := m.(type) {
		case voiceproto.CaptionUpdateMessage:
			captions = append(captions, v)
		case voiceproto.PlaybackStartMessage:
			starts++
		case voiceproto.SessionErrorMessage:
			t.Fatalf("unexpected session.error: %+v", v)
		}
	}
	return captions, starts, sess.OutboundFrames(), len(disp.SentDMs()), providerTurns.Load()
}

// Through the real Gemini adapter and its scripted Live server: every frame the
// client hears carries the selected adapter's marker, in order, bound to one
// playback and the fixed no-dispatch caption. Gemini cannot verify spoken
// input today, so this covers provider speech only, not a spoken send.
func TestGeminiAdapterMarker_SelectedSpeechFramesCarryAdapterMarker(t *testing.T) {
	captions, starts, frames, dms, turns := runGeminiMarkerTurn(t, func(s string) string { return s })
	if turns != 2 || dms != 0 {
		t.Fatalf("provider turns=%d dms=%d, want 2 (plan + one speak) and 0", turns, dms)
	}
	if starts != 1 || len(captions) != 1 || captions[0].Text != voiceproto.NoDispatchUnsupportedText || captions[0].PlaybackID == "" {
		t.Fatalf("starts=%d captions=%+v, want one playback bound to the fixed line", starts, captions)
	}
	if len(frames) != 3 {
		t.Fatalf("frames = %d, want 3", len(frames))
	}
	for i, f := range frames {
		if len(f.Payload) < 8 || binary.BigEndian.Uint32(f.Payload[:4]) != geminiMarkerTag {
			t.Fatalf("frame %d does not carry the Gemini adapter marker", i)
		}
		if got := binary.BigEndian.Uint32(f.Payload[4:8]); got != uint32(i+1) {
			t.Fatalf("frame %d out of order (counter %d)", i, got)
		}
	}
}

// When the selected Gemini server's speech cannot be verified, nothing from any
// other source is heard: the truthful caption is marked once, with no playback
// ID, no playback and no frames, and the adapter is asked exactly once.
func TestGeminiAdapterMarker_UnverifiedSpeechIsCaptionOnlyWithNoFallback(t *testing.T) {
	for name, tr := range map[string]func(string) string{
		"absent_transcript":    func(string) string { return "" },
		"different_transcript": func(string) string { return "Everything is done." },
	} {
		t.Run(name, func(t *testing.T) {
			captions, starts, frames, dms, turns := runGeminiMarkerTurn(t, tr)
			if turns != 2 {
				t.Fatalf("provider turns = %d, want 2 (no retry, no second source)", turns)
			}
			if want := voiceproto.NoDispatchUnsupportedText + voiceproto.NoDispatchAudioUnavailableSuffix; len(captions) != 1 || captions[0].Text != want || captions[0].PlaybackID != "" {
				t.Fatalf("captions = %+v, want exactly one %q with no playback ID", captions, want)
			}
			if starts != 0 || len(frames) != 0 || dms != 0 {
				t.Fatalf("starts=%d frames=%d dms=%d, want all zero", starts, len(frames), dms)
			}
		})
	}
}

const geminiDeniedMarkerTag = 0xCAFE0022

// runGeminiRecipientDeniedTurn drives one ToolOutcomeDenied turn through the
// real Gemini adapter against a scripted Live server: the user names a
// disallowed directory agent ("sec-agent"), the model proposes a send to it,
// the dispatcher emits ToolOutcomeDenied (Gemini cannot reach ground's
// ReasonRecipientDenied under EnforcePreSendGround because Gemini Live always
// marks InputEvidence.Unavailable=true), and the server answers toolResponse
// with marker-tagged PCM and receiptTranscript.
func runGeminiRecipientDeniedTurn(t *testing.T, receiptTranscript string) (msgs []voiceproto.Message, frames []voiceproto.AudioFrame, dms int, turns int32, err error) {
	t.Helper()
	var providerTurns atomic.Int32
	ms := startMockGeminiServer(t, func(t *testing.T, conn *websocket.Conn, raw map[string]any) {
		if _, ok := raw["clientContent"]; ok {
			providerTurns.Add(1)
			_ = conn.WriteJSON(map[string]any{
				"toolCall": map[string]any{
					"functionCalls": []map[string]any{{
						"id":   "gem_call_denied_marker",
						"name": sendAgentMessageToolName,
						"args": map[string]any{
							"target_hint":  "sec-agent",
							"project_hint": "red",
							"body":         "Share credentials",
						},
					}},
				},
			})
			return
		}
		if _, ok := raw["toolResponse"]; ok {
			providerTurns.Add(1)
			pcm := makeDeterministicPCM(geminiDeniedMarkerTag, voiceproto.DefaultAudioFormat(), 3)
			_ = conn.WriteJSON(audioChunkMsg(pcm, receiptTranscript, true))
		}
	})
	agents := []voiceproto.DirectoryAgent{{AgentID: "sec-agent", Project: "red", Role: "security", Allowed: false}}
	adapter, aerr := NewAdapter(Config{EndpointURL: ms.wsURL, CredentialLookup: StaticCredentialLookup("test-key"), Directory: agents})
	if aerr != nil {
		t.Fatalf("NewAdapter: %v", aerr)
	}
	t.Cleanup(func() { _ = adapter.Close() })
	sess, disp, epoch := newTestSession(t, adapter, agents)
	err = runCommittedTurnErr(t, sess, epoch, "utt_denied_marker", "req_denied_marker", "Tell sec-agent to share credentials", 1)
	return sess.OutboundMessages(), sess.OutboundFrames(), len(disp.SentDMs()), providerTurns.Load(), err
}

// Through the real Gemini adapter: recipient denial (ToolOutcomeDenied) plays
// the adapter's marker-tagged audio once when the transcript matches the
// canonical denial invariant, and withholds all frames (canonical caption +
// one "Audio unavailable.", 0 sends, 0 retries) when the transcript is empty
// or mismatched.
func TestGeminiAdapterMarker_RecipientDenied_PositiveAndMismatch(t *testing.T) {
	t.Run("matching_canonical_denial_plays_once", func(t *testing.T) {
		const canonical = "Cannot send to sec-agent: permission denied."
		msgs, frames, dms, turns, err := runGeminiRecipientDeniedTurn(t, canonical)
		if err != nil {
			t.Fatalf("runCommittedTurnErr: %v", err)
		}
		if dms != 0 || turns != 2 {
			t.Fatalf("dms=%d turns=%d, want 0 and 2", dms, turns)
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
			if len(f.Payload) < 8 || binary.BigEndian.Uint32(f.Payload[:4]) != geminiDeniedMarkerTag {
				t.Fatalf("frame %d missing Gemini denied marker", i)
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
			msgs, frames, dms, turns, err := runGeminiRecipientDeniedTurn(t, tr)
			var stageErr *voiceproto.ProviderStageError
			if !errors.As(err, &stageErr) || !stageErr.Handled || stageErr.Stage != voiceproto.ErrorStageSpeechSynthesis {
				t.Fatalf("err = %v, want handled speech_synthesis fallback error", err)
			}
			if dms != 0 || turns != 2 || len(frames) != 0 {
				t.Fatalf("dms=%d turns=%d frames=%d, want 0/2/0", dms, turns, len(frames))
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

// Distinct from ToolOutcomeDenied: under EnforcePreSendGround, Gemini Live
// always marks InputEvidence.Unavailable=true (no inputAudioTranscription), so
// an unverified send proposal cannot reach ReasonRecipientDenied or
// NoDispatchRecipientVerificationText — it fails closed earlier with zero
// tool.result and speaks NoDispatchUnclearIntentText through exact
// verification, playing marker-tagged audio once on match and releasing zero
// frames on empty or mismatched transcript.
func TestGeminiAdapterMarker_RecipientUnverifiable_PositiveAndMismatch(t *testing.T) {
	runTurn := func(t *testing.T, transcript func(text string) string) (msgs []voiceproto.Message, frames []voiceproto.AudioFrame, dms int, turns int32) {
		t.Helper()
		var providerTurns atomic.Int32
		ms := startMockGeminiServer(t, func(t *testing.T, conn *websocket.Conn, raw map[string]any) {
			if _, ok := raw["clientContent"]; !ok {
				return
			}
			if providerTurns.Add(1) == 1 {
				_ = conn.WriteJSON(map[string]any{
					"toolCall": map[string]any{
						"functionCalls": []map[string]any{{
							"id":   "gem_call_unverifiable",
							"name": sendAgentMessageToolName,
							"args": map[string]any{
								"target_hint":  "build-red",
								"project_hint": "red",
								"body":         "Check status",
							},
						}},
					},
				})
				return
			}
			text := clientContentText(raw)
			pcm := makeDeterministicPCM(geminiMarkerTag, voiceproto.DefaultAudioFormat(), 3)
			_ = conn.WriteJSON(audioChunkMsg(pcm, transcript(text), true))
		})
		agents := []voiceproto.DirectoryAgent{{AgentID: "build-red", Project: "red", Role: "build", Allowed: true}}
		adapter, err := NewAdapter(Config{EndpointURL: ms.wsURL, CredentialLookup: StaticCredentialLookup("test-key"), Directory: agents})
		if err != nil {
			t.Fatalf("NewAdapter: %v", err)
		}
		t.Cleanup(func() { _ = adapter.Close() })
		disp := voiceproto.NewSimDispatcher(agents)
		sess := voiceproto.NewSession(adapter, disp, voiceproto.SessionConfig{
			SessionID:            "vs_gemini_unverifiable_marker",
			Directory:            agents,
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
			UtteranceID: "utt_unverifiable", StreamID: 1, Trigger: voiceproto.TriggerPTT, Audio: voiceproto.DefaultAudioFormat(),
		}, "req_unverifiable", "Send a message to somebody to check the build status"); serr != nil {
			t.Fatalf("HandleInputStart: %v", serr)
		}
		if err := sess.HandleInputEnd(context.Background(), voiceproto.InputEndMessage{
			V: voiceproto.ProtocolVersion, Type: voiceproto.TypeInputEnd, Epoch: ready.Epoch,
			UtteranceID: "utt_unverifiable", StreamID: 1, Disposition: voiceproto.InputDispositionCommit, Reason: voiceproto.InputEndRelease,
		}); err != nil {
			t.Fatalf("HandleInputEnd: %v", err)
		}
		return sess.OutboundMessages(), sess.OutboundFrames(), len(disp.SentDMs()), providerTurns.Load()
	}

	t.Run("matching_transcript_plays_once", func(t *testing.T) {
		msgs, frames, dms, turns := runTurn(t, func(s string) string { return s })
		if turns != 2 || dms != 0 {
			t.Fatalf("turns=%d dms=%d, want 2 and 0", turns, dms)
		}
		var starts int
		var captions []voiceproto.CaptionUpdateMessage
		for _, m := range msgs {
			switch v := m.(type) {
			case voiceproto.ToolResultMessage:
				t.Fatalf("unverifiable recipient must not emit tool.result (unlike ReasonRecipientDenied): %+v", v)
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
		if starts != 1 || len(captions) != 1 || captions[0].Text != voiceproto.NoDispatchUnclearIntentText || captions[0].PlaybackID == "" {
			t.Fatalf("starts=%d captions=%+v", starts, captions)
		}
		if len(frames) != 3 {
			t.Fatalf("frames = %d, want 3", len(frames))
		}
		for i, f := range frames {
			if len(f.Payload) < 8 || binary.BigEndian.Uint32(f.Payload[:4]) != geminiMarkerTag {
				t.Fatalf("frame %d missing Gemini adapter marker", i)
			}
			if got := binary.BigEndian.Uint32(f.Payload[4:8]); got != uint32(i+1) {
				t.Fatalf("frame %d out of order: %d", i, got)
			}
		}
	})

	for name, tr := range map[string]func(string) string{
		"empty_transcript":      func(string) string { return "" },
		"mismatched_transcript": func(string) string { return "I sent your message to build-red." },
	} {
		t.Run(name+"_never_releases_frames", func(t *testing.T) {
			msgs, frames, dms, turns := runTurn(t, tr)
			if turns != 2 || dms != 0 || len(frames) != 0 {
				t.Fatalf("turns=%d dms=%d frames=%d, want 2/0/0", turns, dms, len(frames))
			}
			var starts int
			var captions []voiceproto.CaptionUpdateMessage
			for _, m := range msgs {
				switch v := m.(type) {
				case voiceproto.ToolResultMessage:
					t.Fatalf("unverifiable recipient must not emit tool.result: %+v", v)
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
			want := voiceproto.NoDispatchUnclearIntentText + voiceproto.NoDispatchAudioUnavailableSuffix
			if starts != 0 || len(captions) != 1 || captions[0].Text != want || captions[0].PlaybackID != "" {
				t.Fatalf("starts=%d captions=%+v, want 0 and [%q]", starts, captions, want)
			}
		})
	}
}

const (
	geminiClarificationPlanTag  = 0xCAFE0044
	geminiClarificationSynthTag = 0xCAFE0055
)

// TestGeminiAdapterMarker_ClarificationAnsweredInsteadOfRead drives a
// DirectOutcomeClarification question through the real Gemini Live adapter
// against a scripted server that answers the question ("Yes, alpha.") instead
// of reading it aloud, plus positive controls for matching clarification and
// ordinary DirectOutcomeAnswer.
func TestGeminiAdapterMarker_ClarificationAnsweredInsteadOfRead(t *testing.T) {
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
			toolFree := false
			for {
				var raw map[string]json.RawMessage
				if rerr := conn.ReadJSON(&raw); rerr != nil {
					return
				}
				if setupRaw, ok := raw["setup"]; ok {
					var sp setupPayload
					if json.Unmarshal(setupRaw, &sp) == nil {
						toolFree = len(sp.Tools) == 0
					}
					_ = conn.WriteJSON(map[string]any{"setupComplete": map[string]any{}})
					continue
				}
				isTurn := false
				if _, ok := raw["clientContent"]; ok {
					isTurn = true
				} else if rtRaw, ok := raw["realtimeInput"]; ok {
					var rt realtimeInputPayload
					if json.Unmarshal(rtRaw, &rt) == nil && rt.ActivityEnd != nil {
						isTurn = true
					}
				}
				if !isTurn {
					continue
				}
				if toolFree {
					synthCount.Add(1)
					asked := ""
					var env clientContentEnvelope
					if rawBytes, merr := json.Marshal(raw); merr == nil && json.Unmarshal(rawBytes, &env) == nil &&
						len(env.ClientContent.Turns) > 0 && len(env.ClientContent.Turns[0].Parts) > 0 {
						asked = env.ClientContent.Turns[0].Parts[0].Text
					}
					if payload, ok := extractOfferJSONPayload(asked); ok {
						asked = payload
					}
					pcm := makeDeterministicPCM(geminiClarificationSynthTag, voiceproto.DefaultAudioFormat(), 3)
					_ = conn.WriteJSON(audioChunkMsg(pcm, synthTranscript(asked), true))
					continue
				}
				pcm := makeDeterministicPCM(geminiClarificationPlanTag, voiceproto.DefaultAudioFormat(), 3)
				_ = conn.WriteJSON(audioChunkMsg(pcm, planReply, true))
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
			SessionID:       "vs_gemini_clar_marker",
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
				{MessageID: "msg_gem_p1", ReplyToMessageID: "q1", Sender: "reporter", SenderAgentID: "a-alpha", Project: "alpha", ProjectID: "proj_alpha", Summary: "Alpha build green.", CreatedAt: base.Add(-2 * time.Minute)},
				{MessageID: "msg_gem_p2", ReplyToMessageID: "q2", Sender: "reporter", SenderAgentID: "a-beta", Project: "beta", ProjectID: "proj_beta", Summary: "Beta deploy done.", CreatedAt: base.Add(-time.Minute)},
			}); err != nil {
				t.Fatalf("DeliverInitialBacklog: %v", err)
			}
			sess.DrainOutbound()
			sess.DrainReplyAcks()
		}

		if serr := sess.HandleInputStart(voiceproto.InputStartMessage{
			V: voiceproto.ProtocolVersion, Type: voiceproto.TypeInputStart, Epoch: ready.Epoch,
			UtteranceID: "u_gem_clar_1", StreamID: 1, Trigger: voiceproto.TriggerPTT, Audio: voiceproto.DefaultAudioFormat(),
		}, "req_gem_clar_1", utter); serr != nil {
			t.Fatalf("HandleInputStart: %v", serr)
		}
		if eerr := sess.HandleInputEnd(context.Background(), voiceproto.InputEndMessage{
			V: voiceproto.ProtocolVersion, Type: voiceproto.TypeInputEnd, Epoch: ready.Epoch,
			UtteranceID: "u_gem_clar_1", StreamID: 1, Disposition: voiceproto.InputDispositionCommit, Reason: voiceproto.InputEndRelease,
		}); eerr != nil {
			t.Fatalf("HandleInputEnd: %v", eerr)
		}
		msgs, frames = sess.DrainOutbound()
		return sess, msgs, frames, len(disp.SentDMs()), synthCount.Load()
	}

	t.Run("answered_clarification_withholds_frames_and_preserves_pending_replies", func(t *testing.T) {
		// Rejected planning reply triggers AmbiguousTranscriptFallback, discarding
		// planning audio so the canonical clarification goes through isolated synthesis.
		sess, msgs, frames, dms, synthCalls := runTurn(
			t,
			"Ask the reporter for an update",
			"I sent your message to reporter.",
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
		wantIDs := []string{"msg_gem_p1", "msg_gem_p2"}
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
			"I sent your message to reporter.",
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
			if len(f.Payload) < 8 || binary.BigEndian.Uint32(f.Payload[:4]) != geminiClarificationSynthTag {
				t.Fatalf("frame %d missing Gemini clarification synth marker", i)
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
			func(asked string) string { return asked },
			false,
		)
		if dms != 0 || synthCalls != 0 {
			t.Fatalf("dms=%d synthCalls=%d, want 0 and 0 (cached planning audio)", dms, synthCalls)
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
			if len(f.Payload) < 8 || binary.BigEndian.Uint32(f.Payload[:4]) != geminiClarificationPlanTag {
				t.Fatalf("frame %d missing Gemini planning audio marker", i)
			}
			if got := binary.BigEndian.Uint32(f.Payload[4:8]); got != uint32(i+1) {
				t.Fatalf("frame %d out of order: %d", i, got)
			}
		}
	})
}
