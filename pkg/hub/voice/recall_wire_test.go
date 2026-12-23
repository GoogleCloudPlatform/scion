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

package voice

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/gorilla/websocket"

	"github.com/GoogleCloudPlatform/scion/pkg/voiceproto"
	"github.com/GoogleCloudPlatform/scion/pkg/voiceproto/recall"
)

func recallETAFacts() recall.Facts {
	body := "I expect it by three."
	return recall.Facts{
		Status: recall.StatusOK,
		AsOf:   time.Date(2026, 12, 22, 22, 41, 0, 0, time.UTC),
		Facts: []recall.Fact{{
			Ref: "f1", Kind: recall.FactReply, Speaker: "designer", Project: "alpha",
			RecordedAt: time.Date(2026, 12, 22, 22, 10, 0, 0, time.UTC),
			QuotedText: body, Mentions: recall.ExtractMentions(body), Heard: recall.HeardPlayed, Verified: true,
			MessageID: "msg-9", AgentID: "agent-designer",
		}},
		KnownNames: []string{"designer", "alpha"},
	}
}

type recallWire struct {
	ts   *httptest.Server
	deps *fakeDeps
	disp *voiceproto.SimDispatcher
	prov *voiceproto.SimProvider
}

func newRecallWire(t *testing.T, recallOn bool, answer string) *recallWire {
	t.Helper()
	deps := newFakeDeps()
	deps.recallOn = recallOn
	deps.readRecall = func(context.Context, AuthSnapshot, recall.Query) (recall.Facts, error) {
		return recallETAFacts(), nil
	}
	prov := voiceproto.NewSimProvider()
	prov.RegisterReadRoute(DefaultSimPrompt, voiceproto.ReadScript{
		Args: recall.ReadArgs{Facts: []recall.FactRequest{{Kind: recall.KindReplies, TargetHint: "designer", Limit: 3}}},
		Answer: func(recall.Facts) (voiceproto.SpokenResponse, error) {
			return voiceproto.SpokenResponse{Text: answer, FrameCount: 3}, nil
		},
	})
	disp := voiceproto.NewSimDispatcher([]voiceproto.DirectoryAgent{{AgentID: "designer", Project: "alpha", Allowed: true}})
	cfg := DefaultConfig()
	cfg.SessionFactory = func(_ string, sc voiceproto.SessionConfig) *voiceproto.Session {
		return voiceproto.NewSession(prov, disp, sc)
	}
	ts, _ := startTestServer(t, deps, cfg)
	return &recallWire{ts: ts, deps: deps, disp: disp, prov: prov}
}

func (w *recallWire) dial(t *testing.T, protos ...string) *websocket.Conn {
	t.Helper()
	d := websocket.Dialer{Subprotocols: protos}
	conn, _, err := d.Dial(wsURL(w.ts), http.Header{"Authorization": []string{"Bearer user:alice"}})
	if err != nil {
		t.Fatalf("Dial: %v", err)
	}
	t.Cleanup(func() { _ = conn.Close() })
	return conn
}

// askAndCollect sends one committed turn and returns every control message up
// to and including the first assistant caption (or until timeout).
func askAndCollect(t *testing.T, conn *websocket.Conn) []voiceproto.Message {
	t.Helper()
	writeControl(t, conn, voiceproto.SessionHelloMessage{
		V: voiceproto.ProtocolVersion, Type: voiceproto.TypeSessionHello,
		ClientKind: voiceproto.ClientKindWeb, Audio: voiceproto.DefaultAudioFormat(),
	})
	ready := readControl(t, conn).(voiceproto.SessionReadyMessage)
	writeControl(t, conn, voiceproto.InputStartMessage{
		V: voiceproto.ProtocolVersion, Type: voiceproto.TypeInputStart, Epoch: ready.Epoch,
		UtteranceID: "u_recall", StreamID: 1, Trigger: voiceproto.TriggerPTT, Audio: voiceproto.DefaultAudioFormat(),
	})
	writeControl(t, conn, voiceproto.InputEndMessage{
		V: voiceproto.ProtocolVersion, Type: voiceproto.TypeInputEnd, Epoch: ready.Epoch,
		UtteranceID: "u_recall", StreamID: 1, Disposition: voiceproto.InputDispositionCommit, Reason: voiceproto.InputEndRelease,
	})
	var out []voiceproto.Message
	_ = conn.SetReadDeadline(time.Now().Add(5 * time.Second))
	for {
		mt, data, err := conn.ReadMessage()
		if err != nil {
			t.Fatalf("ReadMessage after %d messages: %v", len(out), err)
		}
		if mt != websocket.TextMessage {
			continue
		}
		msg, err := voiceproto.UnmarshalMessage(data)
		if err != nil {
			t.Fatalf("UnmarshalMessage: %v", err)
		}
		out = append(out, msg)
		if c, ok := msg.(voiceproto.CaptionUpdateMessage); ok && c.Speaker == voiceproto.CaptionSpeakerAssistant {
			return out
		}
	}
}

func TestRecallWire_NegotiatedAnswerCitesSourceWithZeroSends(t *testing.T) {
	w := newRecallWire(t, true, "The designer said I expect it by three.")
	conn := w.dial(t, SubprotocolV1Recall, SubprotocolV1FeedTimeZone, SubprotocolV1Feed, SubprotocolV1)
	if conn.Subprotocol() != SubprotocolV1Recall {
		t.Fatalf("subprotocol = %q, want %q", conn.Subprotocol(), SubprotocolV1Recall)
	}
	msgs := askAndCollect(t, conn)

	var src *voiceproto.AnswerSourceMessage
	for _, m := range msgs {
		switch v := m.(type) {
		case voiceproto.AnswerSourceMessage:
			src = &v
		case voiceproto.ToolResultMessage:
			t.Fatalf("direct answer produced tool.result: %+v", v)
		case voiceproto.ReplyCardMessage:
			t.Fatalf("direct answer produced reply.card: %+v", v)
		}
	}
	if src == nil || src.State != voiceproto.AnswerSourceVerified || len(src.Sources) != 1 ||
		src.Sources[0].Mentions[0] != "by three" || src.Sources[0].CardRef.MessageID != "msg-9" {
		t.Fatalf("answer.source = %+v", src)
	}
	if src.UtteranceID != "u_recall" {
		t.Fatalf("answer.source utterance = %q", src.UtteranceID)
	}
	if n := len(w.disp.SentDMs()); n != 0 {
		t.Fatalf("read sent %d DMs", n)
	}
	w.deps.mu.Lock()
	reads := w.deps.recallReads
	w.deps.mu.Unlock()
	if reads != 1 {
		t.Fatalf("ReadRecall calls = %d, want 1", reads)
	}
}

func TestRecallWire_RevocationAtPlaybackSuppressesAnswer(t *testing.T) {
	w := newRecallWire(t, true, "The designer said I expect it by three.")
	var mu sync.Mutex
	revoked := false
	w.deps.mu.Lock()
	w.deps.replyAccess = func(string) bool { mu.Lock(); defer mu.Unlock(); return !revoked }
	w.deps.mu.Unlock()
	w.deps.mu.Lock()
	w.deps.readRecall = func(context.Context, AuthSnapshot, recall.Query) (recall.Facts, error) {
		f := recallETAFacts()
		mu.Lock()
		revoked = true // access disappears right after the read
		mu.Unlock()
		return f, nil
	}
	w.deps.mu.Unlock()
	conn := w.dial(t, SubprotocolV1Recall, SubprotocolV1)
	msgs := askAndCollect(t, conn)
	var state voiceproto.AnswerSourceState
	for _, m := range msgs {
		if a, ok := m.(voiceproto.AnswerSourceMessage); ok {
			state = a.State
			if len(a.Sources) != 0 {
				t.Fatalf("revoked answer leaked sources: %+v", a.Sources)
			}
		}
		if c, ok := m.(voiceproto.CaptionUpdateMessage); ok && strings.Contains(strings.ToLower(c.Text), "three") {
			t.Fatalf("revoked answer leaked caption %q", c.Text)
		}
	}
	if state != voiceproto.AnswerSourceAccessChanged {
		t.Fatalf("state = %q, want access_changed", state)
	}
}

func TestRecallWire_NotNegotiatedNeverReads(t *testing.T) {
	w := newRecallWire(t, true, "The designer said I expect it by three.")
	conn := w.dial(t, SubprotocolV1FeedTimeZone, SubprotocolV1)
	if conn.Subprotocol() != SubprotocolV1FeedTimeZone {
		t.Fatalf("subprotocol = %q", conn.Subprotocol())
	}
	msgs := askAndCollect(t, conn)
	for _, m := range msgs {
		if _, ok := m.(voiceproto.AnswerSourceMessage); ok {
			t.Fatal("answer.source sent to a client that did not negotiate recall")
		}
	}
	w.deps.mu.Lock()
	defer w.deps.mu.Unlock()
	if w.deps.recallReads != 0 {
		t.Fatalf("ReadRecall called %d times without negotiation", w.deps.recallReads)
	}
}

func TestRecallWire_ExperimentOffRefusesSubprotocol(t *testing.T) {
	w := newRecallWire(t, false, "x")
	conn := w.dial(t, SubprotocolV1Recall, SubprotocolV1FeedTimeZone, SubprotocolV1)
	if conn.Subprotocol() == SubprotocolV1Recall {
		t.Fatal("recall subprotocol granted while hub.voice_recall is off")
	}
	if conn.Subprotocol() != SubprotocolV1FeedTimeZone {
		t.Fatalf("subprotocol = %q, want fallback %q", conn.Subprotocol(), SubprotocolV1FeedTimeZone)
	}
	askAndCollect(t, conn)
	w.deps.mu.Lock()
	defer w.deps.mu.Unlock()
	if w.deps.recallReads != 0 {
		t.Fatal("ReadRecall called with the experiment off")
	}
}

func TestRecallWire_RecallSubprotocolAcceptsTimeZone(t *testing.T) {
	w := newRecallWire(t, true, "x")
	conn := w.dial(t, SubprotocolV1Recall, SubprotocolV1)
	writeControl(t, conn, voiceproto.SessionHelloMessage{
		V: voiceproto.ProtocolVersion, Type: voiceproto.TypeSessionHello,
		ClientKind: voiceproto.ClientKindWeb, Audio: voiceproto.DefaultAudioFormat(), TimeZone: "America/Los_Angeles",
	})
	if _, ok := readControl(t, conn).(voiceproto.SessionReadyMessage); !ok {
		t.Fatal("recall subprotocol must accept time_zone like feed.tz")
	}
}
