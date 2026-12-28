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
	"errors"
	"fmt"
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

func TestOpenAIInboxKindDeclaredOnlyWhenListed(t *testing.T) {
	for name, tc := range map[string]struct {
		kinds  []recall.Kind
		inbox  bool
		legacy bool
		limit  bool
	}{
		"legacy default": {nil, false, true, true},
		"inbox only":     {[]recall.Kind{recall.KindInbox}, true, false, false},
		"legacy + inbox": {recall.CanonicalKinds(), true, true, true},
	} {
		t.Run(name, func(t *testing.T) {
			cfg := Config{RecallEnabled: true, ReadKinds: tc.kinds}
			raw, _ := json.Marshal(planningTools(cfg))
			tools := string(raw)
			if tc.inbox != strings.Contains(tools, `"inbox"`) || tc.legacy != strings.Contains(tools, `"replies"`) || tc.limit != strings.Contains(tools, `"limit"`) {
				t.Fatalf("tools = %s", tools)
			}
			inst := buildSystemInstruction(cfg)
			if tc.inbox != strings.Contains(inst, `kind "inbox"`) {
				t.Fatalf("instruction mentions inbox = %v want %v", strings.Contains(inst, `kind "inbox"`), tc.inbox)
			}
			if tc.legacy != strings.Contains(inst, "quoted_text fields hold other people") {
				t.Fatalf("legacy rules present = %v want %v", !tc.legacy, tc.legacy)
			}
		})
	}
	off, _ := json.Marshal(planningTools(Config{ReadKinds: recall.CanonicalKinds()}))
	if strings.Contains(string(off), recall.ToolName) {
		t.Fatalf("recall off must declare no read tool: %s", off)
	}
}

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

func TestOpenAIInboxPlanAndDisabledReads(t *testing.T) {
	t.Run("allowed solo inbox plans a closed read", func(t *testing.T) {
		_, wsURL := startRecallRealtimeServer(t, providertest.InboxScripts())
		plan, err := planInbox(t, inboxAdapter(t, wsURL, true, []recall.Kind{recall.KindInbox}))
		if err != nil || plan.ReadCall == nil {
			t.Fatalf("plan = %+v err = %v", plan, err)
		}
		if f := plan.ReadCall.Args.Facts; len(f) != 1 || f[0] != (recall.FactRequest{Kind: recall.KindInbox}) {
			t.Fatalf("args = %+v", f)
		}
	})
	t.Run("kind not declared is read-disabled, not an invalid response", func(t *testing.T) {
		_, wsURL := startRecallRealtimeServer(t, providertest.InboxScripts())
		_, err := planInbox(t, inboxAdapter(t, wsURL, true, nil))
		var rd *voiceproto.ReadDisabledError
		if !errors.Is(err, voiceproto.ErrReadDisabled) || errors.Is(err, voiceproto.ErrInvalidProviderResponse) || !errors.As(err, &rd) || rd.Kind != recall.KindInbox {
			t.Fatalf("err = %v", err)
		}
	})
	t.Run("recall not enabled at all is read-disabled", func(t *testing.T) {
		_, wsURL := startRecallRealtimeServer(t, providertest.InboxScripts())
		if _, err := planInbox(t, inboxAdapter(t, wsURL, false, nil)); !errors.Is(err, voiceproto.ErrReadDisabled) {
			t.Fatalf("err = %v", err)
		}
	})
}

type openaiInboxRecaller struct {
	mu          sync.Mutex
	facts       recall.Facts
	reads       int
	accessCalls int
}

func (r *openaiInboxRecaller) Read(_ context.Context, _ recall.Query) (recall.Facts, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.reads++
	return r.facts, nil
}

func (r *openaiInboxRecaller) CheckAccess(_ context.Context, _ []recall.Fact) (bool, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.accessCalls++
	return true, nil
}

func seededOpenAIInboxFacts() recall.Facts {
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

type openaiConfirmTurnScript struct {
	evidenceText string // empty => absent input transcription
	proposeInbox bool
	// proposeReplies scripts a read_context call for agent replies instead of
	// the Inbox.
	proposeReplies bool
	directReply    string
}

func startOpenAIInboxConfirmServer(t *testing.T, turns []openaiConfirmTurnScript, extraPhrases ...string) string {
	t.Helper()
	var mu sync.Mutex
	turnIdx := 0
	inboxSpeech := recall.InboxSpeech(seededOpenAIInboxFacts().Inbox)
	synthPCM := base64.StdEncoding.EncodeToString(makeDeterministicPCM(0xBEEF0101, voiceproto.DefaultAudioFormat(), 2))

	upgrader := websocket.Upgrader{CheckOrigin: func(*http.Request) bool { return true }}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := upgrader.Upgrade(w, r, nil)
		if err != nil {
			return
		}
		defer func() { _ = conn.Close() }()
		_ = conn.WriteJSON(map[string]any{"type": "session.created", "session": map[string]any{"type": "realtime"}})

		var (
			seq            int
			lastItemID     string
			awaitingAnswer bool
			synthPhrase    string
		)
		for {
			var raw map[string]json.RawMessage
			if err := conn.ReadJSON(&raw); err != nil {
				return
			}
			var typ string
			_ = json.Unmarshal(raw["type"], &typ)
			switch typ {
			case "session.update":
				_ = conn.WriteJSON(map[string]any{"type": "session.updated"})
			case "input_audio_buffer.commit":
				seq++
				lastItemID = fmt.Sprintf("item_oai_%d", seq)
				_ = conn.WriteJSON(map[string]any{"type": "input_audio_buffer.committed", "item_id": lastItemID})
			case "conversation.item.create":
				var item struct {
					Item struct {
						Type    string `json:"type"`
						Content []struct {
							Text string `json:"text"`
						} `json:"content"`
					} `json:"item"`
				}
				_ = json.Unmarshal(mustMarshal(raw), &item)
				if item.Item.Type == "function_call_output" {
					awaitingAnswer = true
				} else {
					for _, c := range item.Item.Content {
						for _, phrase := range append([]string{
							voiceproto.InboxConfirmPromptText,
							voiceproto.InboxConfirmDeclinedText,
							inboxSpeech,
						}, extraPhrases...) {
							if strings.Contains(c.Text, phrase) {
								synthPhrase = phrase
							}
						}
					}
				}
				_ = conn.WriteJSON(map[string]any{"type": "conversation.item.created"})
			case "response.create":
				seq++
				respID := fmt.Sprintf("resp_oai_%d", seq)
				_ = conn.WriteJSON(map[string]any{"type": "response.created", "response": map[string]any{"id": respID}})

				if awaitingAnswer {
					awaitingAnswer = false
					_ = conn.WriteJSON(map[string]any{"type": "response.output_audio.delta", "response_id": respID, "delta": synthPCM})
					_ = conn.WriteJSON(map[string]any{"type": "response.output_audio_transcript.done", "response_id": respID, "transcript": inboxSpeech})
					_ = conn.WriteJSON(map[string]any{"type": "response.done", "response": map[string]any{"id": respID, "status": "completed"}})
					continue
				}
				if synthPhrase != "" {
					phrase := synthPhrase
					synthPhrase = ""
					_ = conn.WriteJSON(map[string]any{"type": "response.output_audio.delta", "response_id": respID, "delta": synthPCM})
					_ = conn.WriteJSON(map[string]any{"type": "response.output_audio_transcript.done", "response_id": respID, "transcript": phrase})
					_ = conn.WriteJSON(map[string]any{"type": "response.done", "response": map[string]any{"id": respID, "status": "completed"}})
					continue
				}

				mu.Lock()
				var sc openaiConfirmTurnScript
				if turnIdx < len(turns) {
					sc = turns[turnIdx]
					turnIdx++
				}
				mu.Unlock()

				if sc.evidenceText != "" {
					_ = conn.WriteJSON(map[string]any{
						"type":       "conversation.item.input_audio_transcription.completed",
						"item_id":    lastItemID,
						"transcript": sc.evidenceText,
					})
				}
				if sc.proposeInbox || sc.proposeReplies {
					callID := fmt.Sprintf("call_oai_%d", seq)
					argsJSON := `{"facts":[{"kind":"inbox"}]}`
					if sc.proposeReplies {
						argsJSON = `{"facts":[{"kind":"replies","target_hint":"garden-planner"}]}`
					}
					_ = conn.WriteJSON(map[string]any{
						"type":        "response.output_item.added",
						"response_id": respID,
						"item":        map[string]any{"type": "function_call", "call_id": callID, "name": recall.ToolName},
					})
					_ = conn.WriteJSON(map[string]any{
						"type":        "response.function_call_arguments.done",
						"response_id": respID,
						"call_id":     callID,
						"name":        recall.ToolName,
						"arguments":   argsJSON,
					})
					_ = conn.WriteJSON(map[string]any{
						"type": "response.done",
						"response": map[string]any{
							"id":     respID,
							"status": "completed",
							"output": []map[string]any{{
								"type":      "function_call",
								"call_id":   callID,
								"name":      recall.ToolName,
								"arguments": argsJSON,
							}},
						},
					})
					continue
				}
				if sc.directReply != "" {
					_ = conn.WriteJSON(map[string]any{"type": "response.output_audio.delta", "response_id": respID, "delta": synthPCM})
					_ = conn.WriteJSON(map[string]any{"type": "response.output_audio_transcript.done", "response_id": respID, "transcript": sc.directReply})
				}
				_ = conn.WriteJSON(map[string]any{"type": "response.done", "response": map[string]any{"id": respID, "status": "completed"}})
			}
		}
	}))
	t.Cleanup(srv.Close)
	return "ws" + strings.TrimPrefix(srv.URL, "http")
}

func TestOpenAIInboxConfirm_OfflineAudioOnlyMatrix(t *testing.T) {
	dir := []voiceproto.DirectoryAgent{{AgentID: "build", Project: "atlas", DisplayName: "Build", Allowed: true}}
	pcm := makeDeterministicPCM(0x55550001, voiceproto.DefaultAudioFormat(), 2)
	bpf := voiceproto.DefaultAudioFormat().BytesPerFrame()

	newSession := func(t *testing.T, turns []openaiConfirmTurnScript) (*voiceproto.Session, uint64, *openaiInboxRecaller, *voiceproto.SimDispatcher, *[]voiceproto.TurnDiagEvent) {
		t.Helper()
		wsURL := startOpenAIInboxConfirmServer(t, turns)
		adapter, err := NewAdapter(Config{
			EndpointURL:         wsURL,
			CredentialLookup:    StaticCredentialLookup("test-key"),
			Directory:           dir,
			RecallEnabled:       true,
			ReadKinds:           []recall.Kind{recall.KindInbox},
			EvidenceWaitTimeout: 50 * time.Millisecond,
		})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = adapter.Close() })
		disp := voiceproto.NewSimDispatcher(dir)
		sess := voiceproto.NewSession(adapter, disp, voiceproto.SessionConfig{
			SessionID:            "vs_oai_inbox_confirm",
			DiagProvider:         "openai",
			Directory:            dir,
			EnforcePreSendGround: true,
			FeedCorrelation:      true,
		})
		sess.SetExtSubprotocol(true)
		rec := &openaiInboxRecaller{facts: seededOpenAIInboxFacts()}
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
		return sess, ready.Epoch, rec, disp, &diags
	}

	runAudioTurn := func(t *testing.T, sess *voiceproto.Session, epoch uint64, seq uint32) ([]voiceproto.Message, []voiceproto.AudioFrame) {
		t.Helper()
		utt := "u_oai_" + string(rune('a'+seq))
		if err := sess.HandleInputStart(voiceproto.InputStartMessage{
			V: voiceproto.ProtocolVersion, Type: voiceproto.TypeInputStart, Epoch: epoch,
			UtteranceID: utt, StreamID: seq, Trigger: voiceproto.TriggerPTT, Audio: voiceproto.DefaultAudioFormat(),
		}, "req_"+utt, ""); err != nil {
			t.Fatal(err)
		}
		for i := range 2 {
			if err := sess.HandleInputFrame(voiceproto.AudioFrame{
				Version: voiceproto.ProtocolVersion, Kind: voiceproto.FrameKindInput,
				StreamID: seq, Epoch: epoch, Sequence: uint64(i),
				Payload: pcm[i*bpf : (i+1)*bpf],
			}); err != nil {
				t.Fatal(err)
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

	t.Run("absent_asks_then_audio_yes_reads", func(t *testing.T) {
		sess, epoch, rec, disp, diags := newSession(t, []openaiConfirmTurnScript{
			{evidenceText: "", proposeInbox: true},
			{evidenceText: "Yes", directReply: "Sure."},
		})
		msgs1, frames1 := runAudioTurn(t, sess, epoch, 1)
		if rec.reads != 0 || rec.accessCalls != 0 || len(disp.SentDMs()) != 0 {
			t.Fatalf("turn 1: reads=%d access=%d dms=%d", rec.reads, rec.accessCalls, len(disp.SentDMs()))
		}
		if caps := captions(msgs1); len(caps) != 1 || caps[0] != voiceproto.InboxConfirmPromptText {
			t.Fatalf("turn 1 captions = %q", caps)
		}
		if len(frames1) == 0 {
			t.Fatal("expected spoken confirmation prompt")
		}
		if len(*diags) != 1 || (*diags)[0].InputCategory != voiceproto.TurnInputAbsent || (*diags)[0].ExecutedOp != voiceproto.TurnOpNone {
			t.Fatalf("turn 1 diag = %+v", *diags)
		}

		msgs2, frames2 := runAudioTurn(t, sess, epoch, 2)
		if rec.reads != 1 || rec.accessCalls != 1 || len(disp.SentDMs()) != 0 {
			t.Fatalf("turn 2: reads=%d access=%d dms=%d", rec.reads, rec.accessCalls, len(disp.SentDMs()))
		}
		if len(frames2) == 0 {
			t.Fatalf("expected spoken Inbox answer; msgs=%+v", msgs2)
		}
		wantSpeech := recall.InboxSpeech(seededOpenAIInboxFacts().Inbox)
		if caps := captions(msgs2); len(caps) != 1 || caps[0] != wantSpeech {
			t.Fatalf("turn 2 captions = %q, want [%q]", caps, wantSpeech)
		}
		if len(*diags) != 2 || (*diags)[1].ExecutedOp != voiceproto.TurnOpRead {
			t.Fatalf("turn 2 diag = %+v", (*diags)[1])
		}
	})

	t.Run("decline_clears_so_later_yes_does_not_read", func(t *testing.T) {
		sess, epoch, rec, disp, _ := newSession(t, []openaiConfirmTurnScript{
			{evidenceText: "", proposeInbox: true},
			{evidenceText: "No, thanks."},
			{evidenceText: "Yes"},
		})
		runAudioTurn(t, sess, epoch, 1)
		runAudioTurn(t, sess, epoch, 2)
		runAudioTurn(t, sess, epoch, 3)
		if rec.reads != 0 || rec.accessCalls != 0 || len(disp.SentDMs()) != 0 {
			t.Fatalf("reads=%d access=%d dms=%d, want 0/0/0", rec.reads, rec.accessCalls, len(disp.SentDMs()))
		}
	})

	t.Run("verified_send_shaped_refused_before_read", func(t *testing.T) {
		sess, epoch, rec, disp, diags := newSession(t, []openaiConfirmTurnScript{
			{evidenceText: "Send agent Build a message", proposeInbox: true},
		})
		msgs, _ := runAudioTurn(t, sess, epoch, 1)
		if rec.reads != 0 || rec.accessCalls != 0 || len(disp.SentDMs()) != 0 {
			t.Fatalf("reads=%d access=%d dms=%d", rec.reads, rec.accessCalls, len(disp.SentDMs()))
		}
		if caps := captions(msgs); len(caps) != 1 || caps[0] != catalog.CanonicalInboxSendShapedText {
			t.Fatalf("captions = %q", caps)
		}
		if len(*diags) != 1 || (*diags)[0].InputCategory != voiceproto.TurnInputSendShaped || (*diags)[0].ExecutedOp != voiceproto.TurnOpNone {
			t.Fatalf("diag = %+v", *diags)
		}
	})

	t.Run("explicit_inbox_control_reads_directly", func(t *testing.T) {
		sess, epoch, rec, disp, diags := newSession(t, []openaiConfirmTurnScript{
			{evidenceText: "what's in my scion inbox", proposeInbox: true},
		})
		msgs, frames := runAudioTurn(t, sess, epoch, 1)
		if rec.reads != 1 || rec.accessCalls != 1 || len(disp.SentDMs()) != 0 {
			t.Fatalf("reads=%d access=%d dms=%d", rec.reads, rec.accessCalls, len(disp.SentDMs()))
		}
		if len(frames) == 0 {
			t.Fatal("expected spoken Inbox answer")
		}
		wantSpeech := recall.InboxSpeech(seededOpenAIInboxFacts().Inbox)
		if caps := captions(msgs); len(caps) != 1 || caps[0] != wantSpeech {
			t.Fatalf("captions = %q", caps)
		}
		if len(*diags) != 1 || (*diags)[0].InputCategory != voiceproto.TurnInputNeutral || (*diags)[0].ExecutedOp != voiceproto.TurnOpRead {
			t.Fatalf("diag = %+v", *diags)
		}
	})
}
