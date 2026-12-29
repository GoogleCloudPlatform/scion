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
	"encoding/base64"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/voiceproto"
	"github.com/GoogleCloudPlatform/scion/pkg/voiceproto/gemini"
	"github.com/GoogleCloudPlatform/scion/pkg/voiceproto/openai"
	"github.com/GoogleCloudPlatform/scion/pkg/voiceproto/replyrender"
	"github.com/gorilla/websocket"
)

type recapHubFakeDeps struct {
	*catchupFakeDeps

	recapMu            sync.Mutex
	recappedByID       map[string]string
	markRecapDelay     time.Duration
	markRecapEntered   chan []string
	markRecapRelease   chan struct{}
	listGate           chan struct{}
	listBySessionOrder [][]ResolvedReply
	listCallIdx        int
}

func newRecapHubFakeDeps(initial []ResolvedReply) *recapHubFakeDeps {
	d := &recapHubFakeDeps{
		catchupFakeDeps: newCatchupFakeDeps(initial),
		recappedByID:    make(map[string]string),
	}
	d.replyRenderer = true
	return d
}

func (d *recapHubFakeDeps) ListPendingReplies(ctx context.Context, snap AuthSnapshot) ([]ResolvedReply, error) {
	if d.listGate != nil {
		select {
		case <-d.listGate:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	d.recapMu.Lock()
	var list []ResolvedReply
	if len(d.listBySessionOrder) > 0 {
		idx := d.listCallIdx
		if idx >= len(d.listBySessionOrder) {
			idx = len(d.listBySessionOrder) - 1
		}
		d.listCallIdx++
		list = slices.Clone(d.listBySessionOrder[idx])
	} else {
		d.replyMu.Lock()
		list = slices.Clone(d.pendingReplies)
		d.replyMu.Unlock()
	}
	for i := range list {
		if outcome, ok := d.recappedByID[list[i].ReplyID]; ok {
			list[i].Incoming.Recapped = true
			list[i].Incoming.RecapOutcome = outcome
		}
	}
	d.recapMu.Unlock()
	return list, nil
}

func (d *recapHubFakeDeps) MarkRepliesRecapped(_ context.Context, _ AuthSnapshot, replyIDs []string, outcome string) error {
	if d.markRecapEntered != nil {
		select {
		case d.markRecapEntered <- slices.Clone(replyIDs):
		default:
		}
	}
	if d.markRecapRelease != nil {
		<-d.markRecapRelease
	}
	if d.markRecapDelay > 0 {
		time.Sleep(d.markRecapDelay)
	}
	d.recapMu.Lock()
	for _, rid := range replyIDs {
		if _, exists := d.recappedByID[rid]; !exists {
			d.recappedByID[rid] = outcome
		}
	}
	d.recapMu.Unlock()
	return nil
}

func (d *recapHubFakeDeps) recappedOutcome(replyID string) (string, bool) {
	d.recapMu.Lock()
	defer d.recapMu.Unlock()
	v, ok := d.recappedByID[replyID]
	return v, ok
}

type recapMockProvider struct {
	*catchupMockProvider

	recapMu            sync.Mutex
	recapCalls         int
	realtimeRecapCalls int
	transcript         string
	frames             int
}

func newRecapMockProvider(transcript string) *recapMockProvider {
	return &recapMockProvider{
		catchupMockProvider: &catchupMockProvider{},
		transcript:          transcript,
		frames:              3,
	}
}

func (p *recapMockProvider) SynthesizeSpeechWithTranscript(ctx context.Context, refID, text string, format voiceproto.AudioFormat, frameCount int) ([][]byte, string, error) {
	if voiceproto.SynthesisPurposeFromContext(ctx) == voiceproto.SynthesisPurposeCatchupRecap {
		p.recapMu.Lock()
		p.recapCalls++
		tr := p.transcript
		if tr == "" {
			tr = text
		}
		n := p.frames
		p.recapMu.Unlock()
		if n <= 0 {
			n = 3
		}
		bpf := format.BytesPerFrame()
		if bpf <= 0 {
			bpf = voiceproto.DefaultAudioFormat().BytesPerFrame()
		}
		out := make([][]byte, n)
		for i := range n {
			out[i] = make([]byte, bpf)
		}
		return out, tr, nil
	}
	return p.catchupMockProvider.SynthesizeSpeechWithTranscript(ctx, refID, text, format, frameCount)
}

func (p *recapMockProvider) SynthesizeCatchupRecap(_ context.Context, _ voiceproto.CatchupRecapRequest, _ voiceproto.AudioFormat) ([][]byte, string, error) {
	p.recapMu.Lock()
	p.realtimeRecapCalls++
	p.recapMu.Unlock()
	return nil, "", errors.New("FORBIDDEN: Realtime SynthesizeCatchupRecap must never be called")
}

func (p *recapMockProvider) totalRecapCalls() int {
	p.recapMu.Lock()
	defer p.recapMu.Unlock()
	return p.recapCalls
}

func (p *recapMockProvider) totalRealtimeRecapCalls() int {
	p.recapMu.Lock()
	defer p.recapMu.Unlock()
	return p.realtimeRecapCalls
}

func dialCatchupRecapWS(t *testing.T, srvURL string) (*websocket.Conn, *wsReader, voiceproto.SessionReadyMessage) {
	t.Helper()
	wsURL := "ws" + strings.TrimPrefix(srvURL, "http") + "/api/v1/voice/ws"
	d := websocket.Dialer{Subprotocols: []string{SubprotocolV1Feed}}
	conn, resp, err := d.Dial(wsURL, http.Header{
		"Authorization": []string{"Bearer user:alice"},
	})
	if resp != nil && resp.Body != nil {
		_ = resp.Body.Close()
	}
	if err != nil {
		t.Fatalf("dial ws: %v", err)
	}
	reader := startWSReader(conn)

	hello := voiceproto.SessionHelloMessage{
		V:            voiceproto.ProtocolVersion,
		Type:         voiceproto.TypeSessionHello,
		ClientKind:   voiceproto.ClientKindWeb,
		Audio:        voiceproto.DefaultAudioFormat(),
		Capabilities: []string{voiceproto.CapabilityOfferStatusV1, voiceproto.CapabilityCatchupRecapV1},
	}
	raw, _ := voiceproto.MarshalMessage(hello)
	if err := conn.WriteMessage(websocket.TextMessage, raw); err != nil {
		t.Fatalf("write hello: %v", err)
	}

	ev, ok := reader.next(2 * time.Second)
	if !ok || ev.closeErr != nil {
		t.Fatalf("expected session.ready, got ok=%v err=%v", ok, ev.closeErr)
	}
	ready, ok := ev.msg.(voiceproto.SessionReadyMessage)
	if !ok || !ready.CatchupRecapV1 {
		t.Fatalf("expected session.ready with CatchupRecapV1=true, got %#v", ev.msg)
	}
	return conn, reader, ready
}

func (r *wsReader) next(timeout time.Duration) (wsEvent, bool) {
	select {
	case ev, ok := <-r.events:
		return ev, ok
	case <-time.After(timeout):
		return wsEvent{}, false
	}
}

func TestHandler_ReconnectCutoff_FrozenClockEqualityAndOrderings(t *testing.T) {
	frozenNow := time.Date(2026, 12, 23, 12, 0, 0, 0, time.UTC)

	makeBacklog := func() []ResolvedReply {
		return []ResolvedReply{
			{
				ReplyID:       "rep_b1",
				SenderAgentID: "ag_gp",
				Incoming: voiceproto.IncomingReply{
					MessageID:          "msg_b1",
					SourceKey:          "message:msg_b1",
					ReplyToMessageID:   "req_1",
					Sender:             "garden-planner",
					SenderAgentID:      "ag_gp",
					Project:            "yard",
					ProjectID:          "pr_yard",
					Summary:            "Basil for the window.",
					ParentVerified:     true,
					ParentLabel:        "window",
					SensitivityChecked: true,
					CreatedAt:          frozenNow.Add(-2 * time.Minute),
				},
			},
			{
				ReplyID:       "rep_b2",
				SenderAgentID: "ag_gp",
				Incoming: voiceproto.IncomingReply{
					MessageID:          "msg_b2",
					SourceKey:          "message:msg_b2",
					ReplyToMessageID:   "req_2",
					Sender:             "garden-planner",
					SenderAgentID:      "ag_gp",
					Project:            "yard",
					ProjectID:          "pr_yard",
					Summary:            "Mint for the patio.",
					ParentVerified:     true,
					ParentLabel:        "patio",
					SensitivityChecked: true,
					CreatedAt:          frozenNow.Add(-1 * time.Minute),
				},
			},
		}
	}
	makeFreshAtCutoff := func() ResolvedReply {
		return ResolvedReply{
			ReplyID:       "rep_fresh",
			SenderAgentID: "ag_bb",
			Incoming: voiceproto.IncomingReply{
				MessageID:        "msg_fresh",
				ReplyToMessageID: "req_fresh",
				Sender:           "build-bot",
				SenderAgentID:    "ag_bb",
				Project:          "core",
				ProjectID:        "pr_core",
				Summary:          "Build succeeded.",
				ParentVerified:   true,
				CreatedAt:        frozenNow, // exact equality with reconnectCutoffAt!
			},
		}
	}

	t.Run("list-before-wake with mixed initial list and frozen-clock cutoff equality", func(t *testing.T) {
		mixed := append(makeBacklog(), makeFreshAtCutoff())
		deps := newRecapHubFakeDeps(mixed)
		prov := newRecapMockProvider("The garden planner picked basil for the window and mint for the patio.")

		cfg := DefaultConfig()
		cfg.ProviderMode = ProviderModeSimulator
		cfg.Clock = func() time.Time { return frozenNow }
		cfg.SessionFactory = func(sessionID string, scfg voiceproto.SessionConfig) *voiceproto.Session {
			return voiceproto.NewSession(prov, voiceproto.NewSimDispatcher(nil), scfg)
		}

		h := NewHandler(deps, cfg)
		srv := httptest.NewServer(h)
		defer srv.Close()

		conn, reader, _ := dialCatchupRecapWS(t, srv.URL)
		defer func() { _ = conn.Close() }()

		// First non-cue playback.start MUST be the fresh reply (CreatedAt == reconnectCutoffAt),
		// proving fresh items are registered before backlog recap and cutoff equality is fresh.
		deadline := time.Now().Add(3 * time.Second)
		var firstNonCue *voiceproto.PlaybackStartMessage
		for time.Now().Before(deadline) && firstNonCue == nil {
			ev, ok := reader.next(200 * time.Millisecond)
			if !ok {
				continue
			}
			if pb, ok := ev.msg.(voiceproto.PlaybackStartMessage); ok && pb.Kind != voiceproto.PlaybackKindCue {
				cp := pb
				firstNonCue = &cp
			}
		}
		if firstNonCue == nil {
			t.Fatalf("timed out waiting for playback.start")
		}
		if firstNonCue.Kind != voiceproto.PlaybackKindReply || len(firstNonCue.MessageIDs) != 1 || firstNonCue.MessageIDs[0] != "msg_fresh" {
			t.Fatalf("expected fresh reply at cutoff equality to win first, got %+v", firstNonCue)
		}
		if prov.totalRecapCalls() != 0 {
			t.Fatalf("backlog recap must not preempt fresh reply at cutoff equality, got %d calls", prov.totalRecapCalls())
		}
	})

	t.Run("wake-before-list protects fresh arrival from backlog demotion", func(t *testing.T) {
		deps := newRecapHubFakeDeps(append(makeBacklog(), makeFreshAtCutoff()))
		deps.listGate = make(chan struct{})
		prov := newRecapMockProvider("The garden planner picked basil for the window and mint for the patio.")

		cfg := DefaultConfig()
		cfg.ProviderMode = ProviderModeSimulator
		cfg.Clock = func() time.Time { return frozenNow }
		cfg.SessionFactory = func(sessionID string, scfg voiceproto.SessionConfig) *voiceproto.Session {
			return voiceproto.NewSession(prov, voiceproto.NewSimDispatcher(nil), scfg)
		}

		h := NewHandler(deps, cfg)
		srv := httptest.NewServer(h)
		defer srv.Close()

		conn, reader, _ := dialCatchupRecapWS(t, srv.URL)
		defer func() { _ = conn.Close() }()

		// Deliver fresh wake BEFORE ListPendingReplies returns.
		deps.PushLiveReply(makeFreshAtCutoff())

		var firstNonCue *voiceproto.PlaybackStartMessage
		deadline := time.Now().Add(3 * time.Second)
		for time.Now().Before(deadline) && firstNonCue == nil {
			ev, ok := reader.next(200 * time.Millisecond)
			if !ok {
				continue
			}
			if pb, ok := ev.msg.(voiceproto.PlaybackStartMessage); ok && pb.Kind != voiceproto.PlaybackKindCue {
				cp := pb
				firstNonCue = &cp
			}
		}
		// Now unblock ListPendingReplies.
		close(deps.listGate)

		if firstNonCue == nil || firstNonCue.Kind != voiceproto.PlaybackKindReply || firstNonCue.MessageIDs[0] != "msg_fresh" {
			t.Fatalf("expected wake-first fresh reply to play first, got %+v", firstNonCue)
		}
	})
}

func TestHandler_SimultaneousTabs_OverlappingSetsAndDelayedWrite(t *testing.T) {
	now := time.Date(2026, 12, 23, 12, 0, 0, 0, time.UTC)

	r1 := ResolvedReply{
		ReplyID: "rep_1", SenderAgentID: "ag_gp",
		Incoming: voiceproto.IncomingReply{
			MessageID: "msg_1", SourceKey: "message:msg_1", ReplyToMessageID: "q1", Sender: "garden-planner", SenderAgentID: "ag_gp",
			Project: "yard", ProjectID: "pr_yard", Summary: "Basil for the window.",
			ParentVerified: true, ParentLabel: "window", SensitivityChecked: true, CreatedAt: now.Add(-3 * time.Minute),
		},
	}
	r2 := ResolvedReply{
		ReplyID: "rep_2", SenderAgentID: "ag_gp",
		Incoming: voiceproto.IncomingReply{
			MessageID: "msg_2", SourceKey: "message:msg_2", ReplyToMessageID: "q2", Sender: "garden-planner", SenderAgentID: "ag_gp",
			Project: "yard", ProjectID: "pr_yard", Summary: "Mint for the patio.",
			ParentVerified: true, ParentLabel: "patio", SensitivityChecked: true, CreatedAt: now.Add(-2 * time.Minute),
		},
	}
	r3 := ResolvedReply{
		ReplyID: "rep_3", SenderAgentID: "ag_gp",
		Incoming: voiceproto.IncomingReply{
			MessageID: "msg_3", SourceKey: "message:msg_3", ReplyToMessageID: "q3", Sender: "garden-planner", SenderAgentID: "ag_gp",
			Project: "yard", ProjectID: "pr_yard", Summary: "Thyme for the border.",
			ParentVerified: true, ParentLabel: "border", SensitivityChecked: true, CreatedAt: now.Add(-1 * time.Minute),
		},
	}

	deps := newRecapHubFakeDeps(nil)
	// Tab 1 sees [R1, R2] on initial list and post-acquire recheck; Tab 2 sees [R2, R3].
	deps.listBySessionOrder = [][]ResolvedReply{
		{r1, r2}, // Tab 1 Step 2c
		{r1, r2}, // Tab 1 claim recheck
		{r2, r3}, // Tab 2 Step 2c
		{r2, r3}, // Tab 2 claim recheck (if it ever runs after Tab 1 releases)
	}
	deps.markRecapEntered = make(chan []string, 2)
	deps.markRecapRelease = make(chan struct{})

	prov := newRecapMockProvider("The garden planner picked basil for the window and mint for the patio.")

	cfg := DefaultConfig()
	cfg.ProviderMode = ProviderModeSimulator
	cfg.Clock = func() time.Time { return now }
	cfg.SessionFactory = func(sessionID string, scfg voiceproto.SessionConfig) *voiceproto.Session {
		return voiceproto.NewSession(prov, voiceproto.NewSimDispatcher(nil), scfg)
	}

	h := NewHandler(deps, cfg)
	h.replyRenderer = replyrender.NewRenderer(replyrender.Config{
		Generator: &replyrender.FakeGenerator{Response: "The garden planner picked basil for the window and mint for the patio."},
	})
	srv := httptest.NewServer(h)
	defer srv.Close()

	// Tab 1 connects and starts recap for [R1, R2].
	conn1, reader1, ready1 := dialCatchupRecapWS(t, srv.URL)
	defer func() { _ = conn1.Close() }()

	var recapPB voiceproto.PlaybackStartMessage
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) && recapPB.PlaybackID == "" {
		ev, ok := reader1.next(200 * time.Millisecond)
		if !ok {
			continue
		}
		if pb, ok := ev.msg.(voiceproto.PlaybackStartMessage); ok && pb.Kind == voiceproto.PlaybackKindCatchupRecap {
			recapPB = pb
		}
	}
	if recapPB.PlaybackID == "" {
		t.Fatalf("Tab 1 did not start catchup_recap")
	}

	// Send PlaybackAckCompleted on Tab 1 -> enters delayed MarkRepliesRecapped while STILL holding claim!
	ackRaw, _ := voiceproto.MarshalMessage(voiceproto.PlaybackAckMessage{
		V:          voiceproto.ProtocolVersion,
		Type:       voiceproto.TypePlaybackAck,
		Epoch:      ready1.Epoch,
		PlaybackID: recapPB.PlaybackID,
		Generation: recapPB.Generation,
		Seq:        int64(recapPB.TotalFrames - 1),
		Status:     voiceproto.PlaybackAckCompleted,
	})
	if err := conn1.WriteMessage(websocket.TextMessage, ackRaw); err != nil {
		t.Fatalf("write ack: %v", err)
	}

	select {
	case ids := <-deps.markRecapEntered:
		if len(ids) != 2 {
			t.Fatalf("expected Tab 1 to persist 2 recapped IDs, got %v", ids)
		}
	case <-time.After(2 * time.Second):
		t.Fatalf("timed out waiting for Tab 1 MarkRepliesRecapped")
	}

	// While Tab 1's durable write is STILL in flight, Tab 2 connects with overlapping [R2, R3].
	// Claim MUST still be held so Tab 2 cannot double-recap!
	conn2, reader2, _ := dialCatchupRecapWS(t, srv.URL)
	defer func() { _ = conn2.Close() }()

	// Observe Tab 2 events while Tab 1 write is blocked.
	var tab2Cards int
	var tab2RecapStarted bool
	checkUntil := time.Now().Add(400 * time.Millisecond)
	for time.Now().Before(checkUntil) {
		ev, ok := reader2.next(50 * time.Millisecond)
		if !ok {
			continue
		}
		switch m := ev.msg.(type) {
		case voiceproto.ReplyCardMessage:
			tab2Cards++
		case voiceproto.PlaybackStartMessage:
			if m.Kind == voiceproto.PlaybackKindCatchupRecap {
				tab2RecapStarted = true
			}
		}
	}
	if tab2Cards < 2 {
		t.Fatalf("Tab 2 should still receive silent source cards, got %d", tab2Cards)
	}
	if tab2RecapStarted {
		t.Fatalf("Tab 2 must NOT start a second recap while Tab 1 holds the claim through delayed write")
	}

	// Release Tab 1's durable write and confirm persisted outcome.
	close(deps.markRecapRelease)
	time.Sleep(100 * time.Millisecond)
	if out, ok := deps.recappedOutcome("rep_1"); !ok || out != voiceproto.RecapOutcomeCompleted {
		t.Fatalf("expected rep_1 recapped completed, got ok=%v out=%q", ok, out)
	}
	if out, ok := deps.recappedOutcome("rep_2"); !ok || out != voiceproto.RecapOutcomeCompleted {
		t.Fatalf("expected rep_2 recapped completed, got ok=%v out=%q", ok, out)
	}
	if prov.totalRecapCalls() != 1 {
		t.Fatalf("expected exactly 1 recap synthesis across simultaneous tabs, got %d", prov.totalRecapCalls())
	}
	if prov.totalRealtimeRecapCalls() != 0 {
		t.Fatalf("FORBIDDEN: expected 0 Realtime SynthesizeCatchupRecap calls, got %d", prov.totalRealtimeRecapCalls())
	}
}

type recapAdapterMock struct {
	provider voiceproto.Provider
	mu       sync.Mutex
	calls    int
	prompts  []string
}

func (m *recapAdapterMock) snapshot() (int, []string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.calls, slices.Clone(m.prompts)
}

func newRecapGeminiScriptedMock(t *testing.T) *recapAdapterMock {
	t.Helper()
	m := &recapAdapterMock{}
	upgrader := websocket.Upgrader{CheckOrigin: func(*http.Request) bool { return true }}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := upgrader.Upgrade(w, r, nil)
		if err != nil {
			return
		}
		defer func() { _ = conn.Close() }()
		var setup map[string]any
		if err := conn.ReadJSON(&setup); err != nil {
			return
		}
		_ = conn.WriteJSON(map[string]any{"setupComplete": map[string]any{}})
		var turn struct {
			ClientContent struct {
				Turns []struct {
					Parts []struct {
						Text string `json:"text"`
					} `json:"parts"`
				} `json:"turns"`
			} `json:"clientContent"`
		}
		if err := conn.ReadJSON(&turn); err != nil || len(turn.ClientContent.Turns) == 0 || len(turn.ClientContent.Turns[0].Parts) == 0 {
			return
		}
		text := turn.ClientContent.Turns[0].Parts[0].Text
		m.mu.Lock()
		m.calls++
		m.prompts = append(m.prompts, text)
		m.mu.Unlock()
		tr := text
		if idx := strings.IndexByte(tr, '\n'); idx >= 0 {
			var decoded string
			if err := json.Unmarshal([]byte(tr[idx+1:]), &decoded); err == nil {
				tr = decoded
			}
		}
		pcm := make([]byte, voiceproto.DefaultAudioFormat().BytesPerFrame()*3)
		for i := range pcm {
			pcm[i] = byte(i%250 + 1)
		}
		_ = conn.WriteJSON(map[string]any{
			"serverContent": map[string]any{
				"modelTurn": map[string]any{
					"parts": []map[string]any{
						{"inlineData": map[string]any{"mimeType": "audio/pcm;rate=24000", "data": base64.StdEncoding.EncodeToString(pcm)}},
					},
				},
				"outputTranscription": map[string]any{"text": tr},
			},
		})
		_ = conn.WriteJSON(map[string]any{"serverContent": map[string]any{"turnComplete": true}})
		_, _, _ = conn.ReadMessage()
	}))
	adapter, err := gemini.NewAdapter(gemini.Config{
		EndpointURL:      "ws" + strings.TrimPrefix(srv.URL, "http"),
		CredentialLookup: gemini.StaticCredentialLookup("test-gemini-key"),
		TurnTimeout:      5 * time.Second,
	})
	if err != nil {
		srv.Close()
		t.Fatalf("gemini.NewAdapter: %v", err)
	}
	t.Cleanup(func() {
		_ = adapter.Close()
		srv.Close()
	})
	m.provider = adapter
	return m
}

func newRecapOpenAIScriptedMock(t *testing.T) *recapAdapterMock {
	t.Helper()
	m := &recapAdapterMock{}
	upgrader := websocket.Upgrader{CheckOrigin: func(*http.Request) bool { return true }}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := upgrader.Upgrade(w, r, nil)
		if err != nil {
			return
		}
		defer func() { _ = conn.Close() }()
		_ = conn.WriteJSON(map[string]any{"type": "session.created", "session": map[string]any{"id": "sess_oa_recap"}})
		var text string
		for {
			var ev map[string]any
			if err := conn.ReadJSON(&ev); err != nil {
				return
			}
			evType, _ := ev["type"].(string)
			switch evType {
			case "session.update":
				_ = conn.WriteJSON(map[string]any{"type": "session.updated", "session": map[string]any{"id": "sess_oa_recap"}})
			case "conversation.item.create":
				if item, ok := ev["item"].(map[string]any); ok {
					if content, ok := item["content"].([]any); ok && len(content) > 0 {
						if part, ok := content[0].(map[string]any); ok {
							text, _ = part["text"].(string)
						}
					}
				}
			case "response.create":
				m.mu.Lock()
				m.calls++
				m.prompts = append(m.prompts, text)
				m.mu.Unlock()
				tr := text
				if idx := strings.IndexByte(tr, '\n'); idx >= 0 {
					var decoded string
					if err := json.Unmarshal([]byte(tr[idx+1:]), &decoded); err == nil {
						tr = decoded
					}
				}
				pcm := make([]byte, voiceproto.DefaultAudioFormat().BytesPerFrame()*3)
				for i := range pcm {
					pcm[i] = byte(i%250 + 1)
				}
				_ = conn.WriteJSON(map[string]any{"type": "response.created", "response": map[string]any{"id": "resp_oa_recap"}})
				_ = conn.WriteJSON(map[string]any{
					"type":        "response.output_audio.delta",
					"response_id": "resp_oa_recap",
					"delta":       base64.StdEncoding.EncodeToString(pcm),
				})
				_ = conn.WriteJSON(map[string]any{
					"type":        "response.output_audio_transcript.done",
					"response_id": "resp_oa_recap",
					"transcript":  tr,
				})
				_ = conn.WriteJSON(map[string]any{"type": "response.done", "response": map[string]any{"id": "resp_oa_recap", "status": "completed"}})
				return
			}
		}
	}))
	adapter, err := openai.NewAdapter(openai.Config{
		EndpointURL:      "ws" + strings.TrimPrefix(srv.URL, "http"),
		CredentialLookup: openai.StaticCredentialLookup("test-openai-key"),
		TurnTimeout:      5 * time.Second,
	})
	if err != nil {
		srv.Close()
		t.Fatalf("openai.NewAdapter: %v", err)
	}
	t.Cleanup(func() {
		_ = adapter.Close()
		srv.Close()
	})
	m.provider = adapter
	return m
}

func TestRateLimitedProvider_GroupedLinkedRecap_BothScriptedAdaptersZeroRealtimeFallback(t *testing.T) {
	now := time.Date(2026, 12, 29, 12, 0, 0, 0, time.UTC)
	const approved = "The garden planner picked basil for the window and mint for the patio."

	backlog := []voiceproto.IncomingReply{
		{
			MessageID: "lim_1", SourceKey: "message:lim_1", ReplyToMessageID: "req_1",
			Sender: "garden-planner", SenderAgentID: "ag_gp",
			Project: "yard", ProjectID: "pr_yard",
			Summary: "Basil for the window.", ParentVerified: true, ParentLabel: "window",
			SensitivityChecked: true, CreatedAt: now.Add(-2 * time.Minute),
		},
		{
			MessageID: "lim_2", SourceKey: "message:lim_2", ReplyToMessageID: "req_2",
			Sender: "garden-planner", SenderAgentID: "ag_gp",
			Project: "yard", ProjectID: "pr_yard",
			Summary: "Mint for the patio.", ParentVerified: true, ParentLabel: "patio",
			SensitivityChecked: true, CreatedAt: now.Add(-1 * time.Minute),
		},
	}

	for _, providerName := range []string{"gemini", "openai"} {
		t.Run(providerName+"/shared_renderer_and_hub_limiter_verified_tts", func(t *testing.T) {
			var mock *recapAdapterMock
			if providerName == "gemini" {
				mock = newRecapGeminiScriptedMock(t)
			} else {
				mock = newRecapOpenAIScriptedMock(t)
			}

			cfg := DefaultConfig()
			cfg.MaxProviderTurnsBurst = 1
			cfg.MaxProviderTurnsPerMinute = 1
			cfg.Clock = func() time.Time { return now }
			reg := NewSessionRegistry(cfg)
			wrapped := &rateLimitedProvider{
				inner:    mock.provider,
				registry: reg,
				userID:   "user_" + providerName,
			}

			gen := &replyrender.FakeGenerator{Provider: providerName, Model: "test-model", Response: approved}
			renderer := replyrender.NewRenderer(replyrender.Config{Generator: gen, BudgetTokens: 10000})

			sess := voiceproto.NewSession(wrapped, voiceproto.NewSimDispatcher(nil), voiceproto.SessionConfig{
				SessionID:       "vs_lim_" + providerName,
				Clock:           func() time.Time { return now },
				FeedCorrelation: true,
			})
			sess.SetReplyRenderer(renderer, "user_"+providerName, true)
			sess.BeginTransportConnect()
			if _, err := sess.HandleHello(context.Background(), voiceproto.SessionHelloMessage{
				V:            voiceproto.ProtocolVersion,
				Type:         voiceproto.TypeSessionHello,
				ClientKind:   voiceproto.ClientKindWeb,
				Audio:        voiceproto.DefaultAudioFormat(),
				Capabilities: []string{voiceproto.CapabilityOfferStatusV1, voiceproto.CapabilityCatchupRecapV1},
			}); err != nil {
				t.Fatalf("HandleHello: %v", err)
			}
			_ = sess.DrainOutboundOrdered()

			if err := sess.DeliverInitialBacklog(context.Background(), backlog); err != nil {
				t.Fatalf("DeliverInitialBacklog: %v", err)
			}

			if gen.Calls() != 1 {
				t.Fatalf("expected 1 shared renderer call, got %d", gen.Calls())
			}

			calls, prompts := mock.snapshot()
			if calls != 1 || len(prompts) != 1 {
				t.Fatalf("expected 1 verified TTS call on %s, got calls=%d prompts=%d", providerName, calls, len(prompts))
			}
			if strings.Contains(prompts[0], `"groups"`) {
				t.Fatalf("FORBIDDEN: %s Realtime received JSON groups recap prompt instead of verified summary TTS: %q", providerName, prompts[0])
			}
			if !strings.Contains(prompts[0], approved) {
				t.Fatalf("expected %s TTS prompt to contain approved summary %q, got %q", providerName, approved, prompts[0])
			}

			var recapStarted bool
			var audioCount int
			for _, it := range sess.DrainOutboundOrdered() {
				if it.Frame != nil {
					audioCount++
					continue
				}
				if pb, ok := it.Message.(voiceproto.PlaybackStartMessage); ok && pb.Kind == voiceproto.PlaybackKindCatchupRecap {
					recapStarted = true
				}
			}
			if !recapStarted || audioCount == 0 {
				t.Fatalf("expected PlaybackKindCatchupRecap with audio frames on %s, got started=%v frames=%d", providerName, recapStarted, audioCount)
			}

			// Verify Hub limiter charged exactly 1 turn (burst=1 is now exhausted).
			recapCtx := voiceproto.WithSynthesisPurpose(context.Background(), voiceproto.SynthesisPurposeCatchupRecap)
			if _, _, err := wrapped.SynthesizeSpeechWithTranscript(recapCtx, "recap_2", approved, voiceproto.DefaultAudioFormat(), 1); !errors.Is(err, errProviderTurnRateLimited) {
				t.Fatalf("expected errProviderTurnRateLimited on second immediate %s TTS call, got %v", providerName, err)
			}
		})

		t.Run(providerName+"/unconfigured_renderer_zero_realtime_calls_and_zero_limiter_turns", func(t *testing.T) {
			var mock *recapAdapterMock
			if providerName == "gemini" {
				mock = newRecapGeminiScriptedMock(t)
			} else {
				mock = newRecapOpenAIScriptedMock(t)
			}

			cfg := DefaultConfig()
			cfg.MaxProviderTurnsBurst = 1
			cfg.MaxProviderTurnsPerMinute = 1
			cfg.Clock = func() time.Time { return now }
			reg := NewSessionRegistry(cfg)
			wrapped := &rateLimitedProvider{
				inner:    mock.provider,
				registry: reg,
				userID:   "user_unconf_" + providerName,
			}

			sess := voiceproto.NewSession(wrapped, voiceproto.NewSimDispatcher(nil), voiceproto.SessionConfig{
				SessionID:       "vs_lim_unconf_" + providerName,
				Clock:           func() time.Time { return now },
				FeedCorrelation: true,
			})
			sess.BeginTransportConnect()
			if _, err := sess.HandleHello(context.Background(), voiceproto.SessionHelloMessage{
				V:            voiceproto.ProtocolVersion,
				Type:         voiceproto.TypeSessionHello,
				ClientKind:   voiceproto.ClientKindWeb,
				Audio:        voiceproto.DefaultAudioFormat(),
				Capabilities: []string{voiceproto.CapabilityOfferStatusV1, voiceproto.CapabilityCatchupRecapV1},
			}); err != nil {
				t.Fatalf("HandleHello: %v", err)
			}
			_ = sess.DrainOutboundOrdered()

			if err := sess.DeliverInitialBacklog(context.Background(), backlog); err != nil {
				t.Fatalf("DeliverInitialBacklog: %v", err)
			}

			calls, _ := mock.snapshot()
			if calls != 0 {
				t.Fatalf("expected 0 %s provider calls when renderer unconfigured, got %d", providerName, calls)
			}
			var sawCountOnly bool
			for _, it := range sess.DrainOutboundOrdered() {
				if it.Frame != nil {
					t.Fatalf("expected 0 audio frames when renderer unconfigured")
				}
				if c, ok := it.Message.(voiceproto.CaptionUpdateMessage); ok && c.RecapStatus == voiceproto.RecapStatusCountOnly {
					sawCountOnly = true
				}
			}
			if !sawCountOnly {
				t.Fatalf("expected deterministic RecapStatusCountOnly when renderer unconfigured")
			}
		})
	}
}

func TestHandler_MidPlaybackAccessRevocation_StopsRecapAndReleasesClaim(t *testing.T) {
	now := time.Date(2026, 12, 23, 12, 0, 0, 0, time.UTC)

	backlog := []ResolvedReply{
		{
			ReplyID: "rep_rev_1", SenderAgentID: "ag_gp",
			Incoming: voiceproto.IncomingReply{
				MessageID: "msg_rev_1", SourceKey: "message:msg_rev_1", ReplyToMessageID: "q1", Sender: "garden-planner", SenderAgentID: "ag_gp",
				Project: "yard", ProjectID: "pr_yard", Summary: "Basil for the window.",
				ParentVerified: true, ParentLabel: "window", SensitivityChecked: true, CreatedAt: now.Add(-2 * time.Minute),
			},
		},
		{
			ReplyID: "rep_rev_2", SenderAgentID: "ag_gp",
			Incoming: voiceproto.IncomingReply{
				MessageID: "msg_rev_2", SourceKey: "message:msg_rev_2", ReplyToMessageID: "q2", Sender: "garden-planner", SenderAgentID: "ag_gp",
				Project: "yard", ProjectID: "pr_yard", Summary: "Mint for the patio.",
				ParentVerified: true, ParentLabel: "patio", SensitivityChecked: true, CreatedAt: now.Add(-1 * time.Minute),
			},
		},
	}

	deps := newRecapHubFakeDeps(backlog)
	var accessMu sync.Mutex
	allowGP := true
	deps.mu.Lock()
	deps.replyAccess = func(senderAgentID string) bool {
		accessMu.Lock()
		defer accessMu.Unlock()
		if senderAgentID == "ag_gp" {
			return allowGP
		}
		return true
	}
	deps.mu.Unlock()

	// 20 frames exceeds the 12-frame credit window so playback remains active
	// mid-stream until the periodic access recheck fires.
	prov := newRecapMockProvider("The garden planner picked basil for the window and mint for the patio.")
	prov.frames = 20

	cfg := DefaultConfig()
	cfg.ProviderMode = ProviderModeSimulator
	cfg.Clock = func() time.Time { return now }
	cfg.RecheckInterval = 20 * time.Millisecond
	cfg.SessionFactory = func(sessionID string, scfg voiceproto.SessionConfig) *voiceproto.Session {
		return voiceproto.NewSession(prov, voiceproto.NewSimDispatcher(nil), scfg)
	}

	h := NewHandler(deps, cfg)
	h.replyRenderer = replyrender.NewRenderer(replyrender.Config{
		Generator: &replyrender.FakeGenerator{Response: "The garden planner picked basil for the window and mint for the patio."},
	})
	srv := httptest.NewServer(h)
	defer srv.Close()

	conn, reader, _ := dialCatchupRecapWS(t, srv.URL)
	defer func() { _ = conn.Close() }()

	// Wait for recap playback to start and initial credit window frames to stream.
	var recapStarted bool
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) && !recapStarted {
		ev, ok := reader.next(200 * time.Millisecond)
		if !ok {
			continue
		}
		if pb, ok := ev.msg.(voiceproto.PlaybackStartMessage); ok && pb.Kind == voiceproto.PlaybackKindCatchupRecap {
			recapStarted = true
		}
	}
	if !recapStarted {
		t.Fatalf("timed out waiting for catchup_recap playback.start")
	}

	// Revoke access to ag_gp mid-playback.
	accessMu.Lock()
	allowGP = false
	accessMu.Unlock()

	var (
		sawCancel         bool
		sawClearedCaption bool
		framesAfterCancel int
	)
	waitUntil := time.Now().Add(2 * time.Second)
	for time.Now().Before(waitUntil) && (!sawCancel || !sawClearedCaption) {
		ev, ok := reader.next(100 * time.Millisecond)
		if !ok {
			continue
		}
		if ev.isBinary {
			if sawCancel {
				framesAfterCancel++
			}
			continue
		}
		switch m := ev.msg.(type) {
		case voiceproto.PlaybackEndMessage:
			if m.Reason == voiceproto.PlaybackEndCancelled {
				sawCancel = true
			}
		case voiceproto.CaptionUpdateMessage:
			if m.RecapStatus == voiceproto.RecapStatusInterrupted && m.Text == "" {
				sawClearedCaption = true
			}
		}
	}

	// Drain briefly to confirm zero further audio frames follow cancellation.
	drainUntil := time.Now().Add(100 * time.Millisecond)
	for time.Now().Before(drainUntil) {
		ev, ok := reader.next(25 * time.Millisecond)
		if !ok {
			break
		}
		if ev.isBinary {
			framesAfterCancel++
		}
	}

	if !sawCancel {
		t.Fatalf("expected playback.end(cancelled) on mid-playback access revocation")
	}
	if !sawClearedCaption {
		t.Fatalf("expected caption.update(recap_status=interrupted, text=\"\") on mid-playback access revocation")
	}
	if framesAfterCancel != 0 {
		t.Fatalf("expected 0 audio frames after cancellation, got %d", framesAfterCancel)
	}

	// Claim must be released immediately so another session is not wedged.
	rel, ok := h.registry.TryClaimRecap("alice", "other_session")
	if !ok {
		t.Fatalf("expected per-user recap claim to be released after mid-playback access revocation")
	}
	rel()

	// recapped_at must stay NULL.
	if _, recapped := deps.recappedOutcome("rep_rev_1"); recapped {
		t.Fatalf("recapped_at must remain NULL after mid-playback access revocation")
	}
	if _, recapped := deps.recappedOutcome("rep_rev_2"); recapped {
		t.Fatalf("recapped_at must remain NULL after mid-playback access revocation")
	}
	if prov.totalRealtimeRecapCalls() != 0 {
		t.Fatalf("FORBIDDEN: expected 0 Realtime SynthesizeCatchupRecap calls, got %d", prov.totalRealtimeRecapCalls())
	}
}
