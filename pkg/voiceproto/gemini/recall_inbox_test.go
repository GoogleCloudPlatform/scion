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
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/gorilla/websocket"

	"github.com/GoogleCloudPlatform/scion/pkg/voiceproto"
	"github.com/GoogleCloudPlatform/scion/pkg/voiceproto/catalog"
	"github.com/GoogleCloudPlatform/scion/pkg/voiceproto/providertest"
	"github.com/GoogleCloudPlatform/scion/pkg/voiceproto/recall"
)

func inboxAdapter(t *testing.T, wsURL string, enabled bool, kinds []recall.Kind) *Adapter {
	t.Helper()
	a, err := NewAdapter(Config{
		EndpointURL: wsURL, CredentialLookup: StaticCredentialLookup("test-key"),
		Directory: providertest.Directory(), RecallEnabled: enabled, ReadKinds: kinds,
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = a.Close() })
	return a
}

func planInbox(t *testing.T, a *Adapter) (voiceproto.ProviderPlan, error) {
	t.Helper()
	return a.PlanUtterance(t.Context(), voiceproto.UtteranceRequest{
		UtteranceID: "u1", RequestID: "r1",
		AudioPCM16:  providertest.UtteranceAudio(providertest.TagRecallInbox, 6),
		AudioFormat: voiceproto.DefaultAudioFormat(),
	})
}

func TestGeminiInboxKindDeclaredOnlyWhenListed(t *testing.T) {
	for name, tc := range map[string]struct {
		kinds     []recall.Kind
		inbox     bool
		legacy    bool
		hintProps bool
	}{
		"legacy default": {nil, false, true, true},
		"inbox only":     {[]recall.Kind{recall.KindInbox}, true, false, false},
		"legacy + inbox": {recall.CanonicalKinds(), true, true, true},
	} {
		t.Run(name, func(t *testing.T) {
			rs, wsURL := startRecallServer(t, providertest.InboxScripts())
			a := inboxAdapter(t, wsURL, true, tc.kinds)
			if err := a.Connect(t.Context()); err != nil {
				t.Fatal(err)
			}
			raw, _ := json.Marshal(rs.setups[0])
			sys := string(raw)
			if tc.inbox != strings.Contains(sys, `"inbox"`) {
				t.Fatalf("inbox declared=%v want %v: %s", strings.Contains(sys, `"inbox"`), tc.inbox, sys)
			}
			if tc.legacy != strings.Contains(sys, `"replies"`) {
				t.Fatalf("legacy declared=%v want %v", strings.Contains(sys, `"replies"`), tc.legacy)
			}
			if tc.hintProps != strings.Contains(sys, `"limit"`) {
				t.Fatalf("hint properties declared=%v want %v", strings.Contains(sys, `"limit"`), tc.hintProps)
			}
			if tc.inbox != strings.Contains(sys, `kind \"inbox\"`) {
				t.Fatalf("instruction mentions inbox = %v want %v", strings.Contains(sys, `kind \"inbox\"`), tc.inbox)
			}
			if strings.Contains(sys, `"type":"object"`) {
				t.Fatalf("schema types must be upper-case: %s", sys)
			}
		})
	}
}

func TestGeminiInboxPlanAndDisabledReads(t *testing.T) {
	t.Run("allowed solo inbox plans a closed read", func(t *testing.T) {
		_, wsURL := startRecallServer(t, providertest.InboxScripts())
		a := inboxAdapter(t, wsURL, true, []recall.Kind{recall.KindInbox})
		plan, err := planInbox(t, a)
		if err != nil || plan.ReadCall == nil {
			t.Fatalf("plan = %+v err = %v", plan, err)
		}
		if f := plan.ReadCall.Args.Facts; len(f) != 1 || f[0] != (recall.FactRequest{Kind: recall.KindInbox}) {
			t.Fatalf("args = %+v", f)
		}
	})
	t.Run("kind not declared is read-disabled, not an invalid response", func(t *testing.T) {
		_, wsURL := startRecallServer(t, providertest.InboxScripts())
		a := inboxAdapter(t, wsURL, true, nil)
		_, err := planInbox(t, a)
		var rd *voiceproto.ReadDisabledError
		if !errors.Is(err, voiceproto.ErrReadDisabled) || errors.Is(err, voiceproto.ErrInvalidProviderResponse) || !errors.As(err, &rd) || rd.Kind != recall.KindInbox {
			t.Fatalf("err = %v", err)
		}
	})
	t.Run("recall not enabled at all is read-disabled", func(t *testing.T) {
		_, wsURL := startRecallServer(t, providertest.InboxScripts())
		a := inboxAdapter(t, wsURL, false, nil)
		if _, err := planInbox(t, a); !errors.Is(err, voiceproto.ErrReadDisabled) {
			t.Fatalf("err = %v", err)
		}
	})
}

type geminiInboxRecaller struct {
	mu          sync.Mutex
	facts       recall.Facts
	reads       int
	accessCalls int
}

func (r *geminiInboxRecaller) Read(_ context.Context, _ recall.Query) (recall.Facts, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.reads++
	return r.facts, nil
}

func (r *geminiInboxRecaller) CheckAccess(_ context.Context, _ []recall.Fact) (bool, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.accessCalls++
	return true, nil
}

func seededGeminiInboxFacts() recall.Facts {
	ok := func(n int) recall.InboxSource { return recall.InboxSource{State: "ok", Count: n} }
	sum := recall.ProjectInbox(recall.InboxRaw{
		GeneratedAt: time.Date(2026, 12, 24, 22, 14, 3, 0, time.UTC),
		Total:       7,
		Sources: map[string]recall.InboxSource{
			recall.InboxSrcDecisions: ok(2), recall.InboxSrcAgentSecrets: ok(0), recall.InboxSrcAgentExecutions: ok(0),
			recall.InboxSrcWaiting: ok(0), recall.InboxSrcPendingSecrets: ok(0), recall.InboxSrcChat: ok(3),
			recall.InboxSrcReviews: {State: "ok", HasToAddress: true, ToAddress: 1, HasRequested: true, Requested: 1},
		},
	})
	return recall.Facts{Status: recall.StatusOK, AsOf: sum.GeneratedAt, Inbox: &sum}
}

// startGeminiInboxConfirmServer runs an offline Gemini Live mock that replays
// scripted audio-only actions ("inbox", "send", or "direct:<text>"; defaults to
// "inbox") on planning turns and echoes the requested text on synthesis turns.
func startGeminiInboxConfirmServer(t *testing.T, audioActions ...string) (string, *bool) {
	t.Helper()
	var sawInputTranscribe bool
	var mu sync.Mutex
	audioTurnIdx := 0
	inboxSpeech := recall.InboxSpeech(seededGeminiInboxFacts().Inbox)
	upgrader := websocket.Upgrader{CheckOrigin: func(*http.Request) bool { return true }}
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
			if setupRaw, ok := raw["setup"]; ok {
				var rawSetup map[string]json.RawMessage
				if err := json.Unmarshal(setupRaw, &rawSetup); err == nil {
					if _, has := rawSetup["inputAudioTranscription"]; has {
						mu.Lock()
						sawInputTranscribe = true
						mu.Unlock()
					}
				}
				_ = conn.WriteJSON(map[string]any{"setupComplete": map[string]any{}})
				continue
			}
			if _, ok := raw["toolResponse"]; ok {
				_ = conn.WriteJSON(audioChunkMsg(makeDeterministicPCM(0xCAFE0101, voiceproto.DefaultAudioFormat(), 2), inboxSpeech, true))
				continue
			}
			if ccRaw, ok := raw["clientContent"]; ok {
				var cc clientContentPayload
				if err := json.Unmarshal(ccRaw, &cc); err == nil {
					var text string
					for _, turn := range cc.Turns {
						for _, p := range turn.Parts {
							if p.Text != "" {
								text += p.Text
							}
						}
					}
					for _, phrase := range []string{
						voiceproto.InboxConfirmPromptText,
						voiceproto.InboxConfirmDeclinedText,
						voiceproto.InboxConfirmUnverifiableText,
						voiceproto.InboxUnverifiedRequestText,
						inboxSpeech,
					} {
						if strings.Contains(text, phrase) {
							_ = conn.WriteJSON(audioChunkMsg(makeDeterministicPCM(0xCAFE0102, voiceproto.DefaultAudioFormat(), 2), phrase, true))
							goto nextMsg
						}
					}
					if strings.EqualFold(strings.TrimSpace(text), "yes") {
						_ = conn.WriteJSON(audioChunkMsg(makeDeterministicPCM(0xCAFE0103, voiceproto.DefaultAudioFormat(), 2), "Which agent did you mean?", true))
						goto nextMsg
					}
					_ = conn.WriteJSON(map[string]any{"toolCall": map[string]any{"functionCalls": []map[string]any{{
						"id":   "fc_gem_txt",
						"name": recall.ToolName,
						"args": map[string]any{"facts": []map[string]any{{"kind": "inbox"}}},
					}}}})
				}
			nextMsg:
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
			mu.Lock()
			action := "inbox"
			if audioTurnIdx < len(audioActions) {
				action = audioActions[audioTurnIdx]
				audioTurnIdx++
			}
			mu.Unlock()
			switch {
			case strings.HasPrefix(action, "direct:"):
				_ = conn.WriteJSON(audioChunkMsg(makeDeterministicPCM(0xCAFE0103, voiceproto.DefaultAudioFormat(), 2), strings.TrimPrefix(action, "direct:"), true))
			case action == "send":
				_ = conn.WriteJSON(map[string]any{"toolCall": map[string]any{"functionCalls": []map[string]any{{
					"id":   "fc_gem_send",
					"name": sendAgentMessageToolName,
					"args": map[string]any{"target_hint": "build", "project_hint": "atlas", "body": "hello"},
				}}}})
			default:
				_ = conn.WriteJSON(map[string]any{"toolCall": map[string]any{"functionCalls": []map[string]any{{
					"id":   "fc_gem_aud",
					"name": recall.ToolName,
					"args": map[string]any{"facts": []map[string]any{{"kind": "inbox"}}},
				}}}})
			}
		}
	}))
	t.Cleanup(srv.Close)
	return "ws" + strings.TrimPrefix(srv.URL, "http"), &sawInputTranscribe
}

// TestGeminiInboxConfirm_OfflineEvidenceMatrix verifies the offline Gemini
// adapter evidence matrix: absent audio-only Inbox proposals skip the
// unanswerable confirmation prompt and speak InboxUnverifiedRequestText once
// with no pending confirmation (0 reads, 0 access checks, 0 DMs,
// executed_op=none), next unrelated turns and stale "Yes" turns stay clean,
// verified send_shaped stays refused, explicit Inbox control reads directly,
// and non-Inbox audio-only turns are not blocked.
func TestGeminiInboxConfirm_OfflineEvidenceMatrix(t *testing.T) {
	dir := []voiceproto.DirectoryAgent{{AgentID: "build", Project: "atlas", DisplayName: "Build", Allowed: true}}
	pcm := makeDeterministicPCM(0x42420001, voiceproto.DefaultAudioFormat(), 2)
	bpf := voiceproto.DefaultAudioFormat().BytesPerFrame()

	newSession := func(t *testing.T, audioActions ...string) (*voiceproto.Session, uint64, *geminiInboxRecaller, *voiceproto.SimDispatcher, *[]voiceproto.TurnDiagEvent, *bool) {
		t.Helper()
		wsURL, sawInput := startGeminiInboxConfirmServer(t, audioActions...)
		adapter, err := NewAdapter(Config{
			EndpointURL:      wsURL,
			CredentialLookup: StaticCredentialLookup("test-key"),
			Directory:        dir,
			RecallEnabled:    true,
			ReadKinds:        []recall.Kind{recall.KindInbox},
		})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = adapter.Close() })
		disp := voiceproto.NewSimDispatcher(dir)
		sess := voiceproto.NewSession(adapter, disp, voiceproto.SessionConfig{
			SessionID:            "vs_gem_inbox_confirm",
			DiagProvider:         "gemini",
			Directory:            dir,
			EnforcePreSendGround: true,
			FeedCorrelation:      true,
		})
		sess.SetExtSubprotocol(true)
		rec := &geminiInboxRecaller{facts: seededGeminiInboxFacts()}
		sess.SetRecall(rec, true)
		sess.SetReadKinds([]recall.Kind{recall.KindInbox})
		sess.SetRecallTuning(0, time.Hour, 0)
		var diags []voiceproto.TurnDiagEvent
		sess.SetOnTurnDiag(func(ev voiceproto.TurnDiagEvent) {
			if ev.Stage == voiceproto.TurnDiagStageComplete {
				diags = append(diags, ev)
			}
		})
		ready, err := sess.HandleHello(t.Context(), voiceproto.SessionHelloMessage{
			V:            voiceproto.ProtocolVersion,
			Type:         voiceproto.TypeSessionHello,
			ClientKind:   voiceproto.ClientKindWeb,
			Audio:        voiceproto.DefaultAudioFormat(),
			Capabilities: []string{voiceproto.CapabilityRecall, voiceproto.CapabilityInboxReadV1, voiceproto.CapabilityDirectAnswers},
		})
		if err != nil {
			t.Fatal(err)
		}
		sess.DrainOutbound()
		return sess, ready.Epoch, rec, disp, &diags, sawInput
	}

	runTurn := func(t *testing.T, sess *voiceproto.Session, epoch uint64, seq uint32, transcript string, sendAudio bool) ([]voiceproto.Message, []voiceproto.AudioFrame) {
		t.Helper()
		utt := "u_gem_" + string(rune('a'+seq))
		if err := sess.HandleInputStart(voiceproto.InputStartMessage{
			V: voiceproto.ProtocolVersion, Type: voiceproto.TypeInputStart, Epoch: epoch,
			UtteranceID: utt, StreamID: seq, Trigger: voiceproto.TriggerPTT, Audio: voiceproto.DefaultAudioFormat(),
		}, "req_"+utt, transcript); err != nil {
			t.Fatal(err)
		}
		if sendAudio {
			for i := range 2 {
				if err := sess.HandleInputFrame(voiceproto.AudioFrame{
					Version: voiceproto.ProtocolVersion, Kind: voiceproto.FrameKindInput,
					StreamID: seq, Epoch: epoch, Sequence: uint64(i),
					Payload: pcm[i*bpf : (i+1)*bpf],
				}); err != nil {
					t.Fatal(err)
				}
			}
		}
		if err := sess.HandleInputEnd(t.Context(), voiceproto.InputEndMessage{
			V: voiceproto.ProtocolVersion, Type: voiceproto.TypeInputEnd, Epoch: epoch,
			UtteranceID: utt, StreamID: seq, Disposition: voiceproto.InputDispositionCommit, Reason: voiceproto.InputEndRelease,
		}); err != nil {
			t.Fatal(err)
		}
		return sess.DrainOutbound()
	}

	captions := func(msgs []voiceproto.Message) []string {
		var out []string
		for _, m := range msgs {
			if c, ok := m.(voiceproto.CaptionUpdateMessage); ok && c.Speaker == voiceproto.CaptionSpeakerAssistant {
				out = append(out, c.Text)
			}
		}
		return out
	}

	t.Run("absent_audio_only_skips_prompt_and_speaks_limitation_once", func(t *testing.T) {
		sess, epoch, rec, disp, diags, sawInput := newSession(t, "inbox")
		msgs1, frames1 := runTurn(t, sess, epoch, 1, "", true)
		if *sawInput {
			t.Fatal("Gemini must not enable inputAudioTranscription")
		}
		if rec.reads != 0 || rec.accessCalls != 0 || len(disp.SentDMs()) != 0 {
			t.Fatalf("turn 1: reads=%d access=%d dms=%d, want 0/0/0", rec.reads, rec.accessCalls, len(disp.SentDMs()))
		}
		if caps := captions(msgs1); len(caps) != 1 || caps[0] != voiceproto.InboxUnverifiedRequestText {
			t.Fatalf("turn 1 captions = %q, want [%q]", caps, voiceproto.InboxUnverifiedRequestText)
		}
		if len(frames1) == 0 {
			t.Fatal("expected spoken limitation on Gemini")
		}
		if len(*diags) != 1 || (*diags)[0].InputCategory != voiceproto.TurnInputAbsent || (*diags)[0].ExecutedOp != voiceproto.TurnOpNone {
			t.Fatalf("turn 1 diag = %+v", *diags)
		}

		// Stale trusted "Yes" after the limitation must NOT read or send because
		// no pending confirmation was recorded.
		runTurn(t, sess, epoch, 2, "Yes", false)
		if rec.reads != 0 || rec.accessCalls != 0 || len(disp.SentDMs()) != 0 {
			t.Fatalf("turn 2 stale yes: reads=%d access=%d dms=%d, want 0/0/0", rec.reads, rec.accessCalls, len(disp.SentDMs()))
		}
	})

	t.Run("next_unrelated_turn_after_limitation_works_normally", func(t *testing.T) {
		sess, epoch, rec, disp, diags, sawInput := newSession(t, "inbox", "direct:Which agent did you mean?")
		msgs1, frames1 := runTurn(t, sess, epoch, 1, "", true)
		if *sawInput {
			t.Fatal("Gemini must not enable inputAudioTranscription")
		}
		if rec.reads != 0 || rec.accessCalls != 0 || len(disp.SentDMs()) != 0 {
			t.Fatalf("turn 1: reads=%d access=%d dms=%d, want 0/0/0", rec.reads, rec.accessCalls, len(disp.SentDMs()))
		}
		if caps := captions(msgs1); len(caps) != 1 || caps[0] != voiceproto.InboxUnverifiedRequestText {
			t.Fatalf("turn 1 captions = %q, want [%q]", caps, voiceproto.InboxUnverifiedRequestText)
		}
		if len(frames1) == 0 {
			t.Fatal("turn 1 expected spoken limitation")
		}

		// Turn 2: unrelated audio-only non-Inbox turn works normally (not blocked, 0 reads, 0 DMs).
		// Gemini cached non-canonical planning audio ("Which agent did you mean?"), so exact
		// verification withholds audio and shows the canonical caption + AudioUnavailableText.
		msgs2, frames2 := runTurn(t, sess, epoch, 2, "", true)
		if rec.reads != 0 || rec.accessCalls != 0 || len(disp.SentDMs()) != 0 {
			t.Fatalf("turn 2: reads=%d access=%d dms=%d, want 0/0/0", rec.reads, rec.accessCalls, len(disp.SentDMs()))
		}
		if caps := captions(msgs2); len(caps) != 2 || caps[0] != voiceproto.CanonicalClarificationText(nil) || caps[1] != voiceproto.AudioUnavailableText || len(frames2) != 0 {
			t.Fatalf("turn 2 captions = %q frames=%d, want [%q %q] with 0 frames", caps, len(frames2), voiceproto.CanonicalClarificationText(nil), voiceproto.AudioUnavailableText)
		}
		if len(*diags) != 2 || (*diags)[0].ExecutedOp != voiceproto.TurnOpNone {
			t.Fatalf("diags = %+v", *diags)
		}
	})

	t.Run("repeated_audio_only_inbox_proposals_speak_limitation_no_pending", func(t *testing.T) {
		sess, epoch, rec, disp, diags, sawInput := newSession(t, "inbox", "inbox")
		msgs1, frames1 := runTurn(t, sess, epoch, 1, "", true)
		if *sawInput {
			t.Fatal("Gemini must not enable inputAudioTranscription")
		}
		if rec.reads != 0 || rec.accessCalls != 0 || len(disp.SentDMs()) != 0 {
			t.Fatalf("turn 1: reads=%d access=%d dms=%d, want 0/0/0", rec.reads, rec.accessCalls, len(disp.SentDMs()))
		}
		if caps := captions(msgs1); len(caps) != 1 || caps[0] != voiceproto.InboxUnverifiedRequestText {
			t.Fatalf("turn 1 captions = %q, want [%q]", caps, voiceproto.InboxUnverifiedRequestText)
		}
		if len(frames1) == 0 {
			t.Fatal("turn 1 expected spoken limitation")
		}

		// Turn 2: repeated audio-only Inbox proposal still speaks the limitation
		// once with 0 reads, 0 access checks, 0 DMs, and no pending state.
		msgs2, frames2 := runTurn(t, sess, epoch, 2, "", true)
		if rec.reads != 0 || rec.accessCalls != 0 || len(disp.SentDMs()) != 0 {
			t.Fatalf("turn 2: reads=%d access=%d dms=%d, want 0/0/0", rec.reads, rec.accessCalls, len(disp.SentDMs()))
		}
		if caps := captions(msgs2); len(caps) != 1 || caps[0] != voiceproto.InboxUnverifiedRequestText {
			t.Fatalf("turn 2 captions = %q, want [%q]", caps, voiceproto.InboxUnverifiedRequestText)
		}
		if len(frames2) == 0 {
			t.Fatal("turn 2 expected spoken limitation")
		}
		if len(*diags) != 2 || (*diags)[0].InputCategory != voiceproto.TurnInputAbsent || (*diags)[0].ExecutedOp != voiceproto.TurnOpNone ||
			(*diags)[1].InputCategory != voiceproto.TurnInputAbsent || (*diags)[1].ExecutedOp != voiceproto.TurnOpNone {
			t.Fatalf("diags = %+v", *diags)
		}

		// Turn 3: stale "Yes" does not read.
		runTurn(t, sess, epoch, 3, "Yes", false)
		if rec.reads != 0 || rec.accessCalls != 0 || len(disp.SentDMs()) != 0 {
			t.Fatalf("turn 3 stale yes triggered read: reads=%d access=%d dms=%d", rec.reads, rec.accessCalls, len(disp.SentDMs()))
		}
	})

	t.Run("verified_send_shaped_refused_before_read", func(t *testing.T) {
		sess, epoch, rec, disp, diags, _ := newSession(t, "inbox")
		msgs, _ := runTurn(t, sess, epoch, 1, "Send agent Build a message", false)
		if rec.reads != 0 || rec.accessCalls != 0 || len(disp.SentDMs()) != 0 {
			t.Fatalf("reads=%d access=%d dms=%d", rec.reads, rec.accessCalls, len(disp.SentDMs()))
		}
		if caps := captions(msgs); len(caps) != 1 || caps[0] != catalog.CanonicalInboxSendShapedText {
			t.Fatalf("captions = %q, want [%q]", caps, catalog.CanonicalInboxSendShapedText)
		}
		if len(*diags) != 1 || (*diags)[0].InputCategory != voiceproto.TurnInputSendShaped || (*diags)[0].ExecutedOp != voiceproto.TurnOpNone {
			t.Fatalf("diag = %+v", *diags)
		}
	})

	t.Run("explicit_inbox_control_reads_directly", func(t *testing.T) {
		sess, epoch, rec, disp, diags, _ := newSession(t, "inbox")
		msgs, frames := runTurn(t, sess, epoch, 1, "what's in my scion inbox", false)
		if rec.reads != 1 || rec.accessCalls != 1 || len(disp.SentDMs()) != 0 {
			t.Fatalf("reads=%d access=%d dms=%d", rec.reads, rec.accessCalls, len(disp.SentDMs()))
		}
		if len(frames) == 0 {
			t.Fatal("expected spoken Inbox answer")
		}
		wantSpeech := recall.InboxSpeech(seededGeminiInboxFacts().Inbox)
		if caps := captions(msgs); len(caps) != 1 || caps[0] != wantSpeech {
			t.Fatalf("captions = %q, want [%q]", caps, wantSpeech)
		}
		if len(*diags) != 1 || (*diags)[0].InputCategory != voiceproto.TurnInputNeutral || (*diags)[0].ExecutedOp != voiceproto.TurnOpRead {
			t.Fatalf("diag = %+v", *diags)
		}
	})

	t.Run("non_inbox_audio_only_not_blocked", func(t *testing.T) {
		sess, epoch, rec, disp, _, _ := newSession(t, "direct:Which agent did you mean?")
		msgs, frames := runTurn(t, sess, epoch, 1, "", true)
		if rec.reads != 0 || len(disp.SentDMs()) != 0 {
			t.Fatalf("reads=%d dms=%d", rec.reads, len(disp.SentDMs()))
		}
		if caps := captions(msgs); len(caps) != 2 || caps[0] != voiceproto.CanonicalClarificationText(nil) || caps[1] != voiceproto.AudioUnavailableText || len(frames) != 0 {
			t.Fatalf("captions = %q frames=%d, want [%q %q] with 0 frames", caps, len(frames), voiceproto.CanonicalClarificationText(nil), voiceproto.AudioUnavailableText)
		}
	})
}
