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
	"fmt"
	"net/http"
	"net/http/httptest"
	"runtime"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/store/entadapter"
	"github.com/GoogleCloudPlatform/scion/pkg/store/enttest"
	"github.com/GoogleCloudPlatform/scion/pkg/voiceproto"
	"github.com/google/uuid"
	"github.com/gorilla/websocket"
)

// rehearsalDeps extends replyDiagDeps with controllable replyStateCh and
// dynamic CheckReplyAccess so every monitor and revalidation invariant can be
// exercised deterministically under -race.
type rehearsalDeps struct {
	*replyDiagDeps
	stateCh     chan ReplyStateChanged
	accessMu    sync.RWMutex
	deniedAgent map[string]bool
	accessHook  func(ctx context.Context, snap AuthSnapshot, senderAgentID string) (handled bool, allowed bool)
	listHook    func(ctx context.Context, snap AuthSnapshot)
}

func newRehearsalDeps(t *testing.T) *rehearsalDeps {
	t.Helper()
	base, _ := newReplyDiagDeps(t)
	return &rehearsalDeps{
		replyDiagDeps: base,
		stateCh:       make(chan ReplyStateChanged, 16),
		deniedAgent:   make(map[string]bool),
	}
}

func (d *rehearsalDeps) SubscribeReplyStateChanges(_ string) (<-chan ReplyStateChanged, func()) {
	return d.stateCh, func() {}
}

func (d *rehearsalDeps) setAgentAccess(agentID string, allowed bool) {
	d.accessMu.Lock()
	defer d.accessMu.Unlock()
	if allowed {
		delete(d.deniedAgent, agentID)
	} else {
		d.deniedAgent[agentID] = true
	}
}

func (d *rehearsalDeps) CheckReplyAccess(ctx context.Context, snap AuthSnapshot, senderAgentID string) bool {
	d.accessMu.RLock()
	hook := d.accessHook
	d.accessMu.RUnlock()
	if hook != nil {
		if handled, allowed := hook(ctx, snap, senderAgentID); handled {
			return allowed
		}
	}
	d.accessMu.RLock()
	defer d.accessMu.RUnlock()
	return !d.deniedAgent[senderAgentID]
}

func (d *rehearsalDeps) ListPendingReplies(ctx context.Context, snap AuthSnapshot) ([]ResolvedReply, error) {
	d.accessMu.RLock()
	hook := d.listHook
	d.accessMu.RUnlock()
	if hook != nil {
		hook(ctx, snap)
	}
	return d.replyDiagDeps.ListPendingReplies(ctx, snap)
}

// rehearsalProvider tracks concurrent synthesis count and supports per-refID
// barriers in both plain (Gemini-like) and transcript (OpenAI-like) modes.
type rehearsalProvider struct {
	mu              sync.Mutex
	holds           map[string]chan struct{}
	failRef         map[string]error
	entered         chan string
	activeSynth     atomic.Int32
	maxConcurrent   atomic.Int32
	replySynthCalls atomic.Int32
	synthOrder      []string
}

func newRehearsalProvider() *rehearsalProvider {
	return &rehearsalProvider{
		holds:   make(map[string]chan struct{}),
		failRef: make(map[string]error),
		entered: make(chan string, 32),
	}
}

func (p *rehearsalProvider) holdRef(refID string, ch chan struct{}) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.holds[refID] = ch
}

func (p *rehearsalProvider) PlanUtterance(_ context.Context, _ voiceproto.UtteranceRequest) (voiceproto.ProviderPlan, error) {
	return voiceproto.ProviderPlan{}, nil
}

func (p *rehearsalProvider) RespondToReceipt(_ context.Context, _ string, _ voiceproto.ToolResultMessage) (voiceproto.SpokenResponse, error) {
	return voiceproto.SpokenResponse{Text: "ok", FrameCount: 1}, nil
}

func (p *rehearsalProvider) SynthesizeSpeech(ctx context.Context, refID, text string, format voiceproto.AudioFormat, frameCount int) ([][]byte, error) {
	if voiceproto.SynthesisPurposeFromContext(ctx) == voiceproto.SynthesisPurposeCue {
		if frameCount <= 0 {
			frameCount = 1
		}
		out := make([][]byte, frameCount)
		for i := range out {
			out[i] = make([]byte, format.BytesPerFrame())
		}
		return out, nil
	}
	cur := p.activeSynth.Add(1)
	for {
		prev := p.maxConcurrent.Load()
		if cur <= prev || p.maxConcurrent.CompareAndSwap(prev, cur) {
			break
		}
	}
	defer p.activeSynth.Add(-1)

	p.replySynthCalls.Add(1)
	p.mu.Lock()
	p.synthOrder = append(p.synthOrder, refID)
	hold := p.holds[refID]
	ferr := p.failRef[refID]
	p.mu.Unlock()

	select {
	case p.entered <- refID:
	default:
	}

	if hold != nil {
		select {
		case <-hold:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	if ferr != nil {
		return nil, ferr
	}
	if frameCount <= 0 {
		frameCount = 2
	}
	out := make([][]byte, frameCount)
	for i := range out {
		out[i] = make([]byte, format.BytesPerFrame())
	}
	return out, nil
}

type rehearsalTranscriptProvider struct {
	*rehearsalProvider
}

func (p rehearsalTranscriptProvider) SynthesizeSpeechWithTranscript(ctx context.Context, refID, text string, format voiceproto.AudioFormat, frameCount int) ([][]byte, string, error) {
	frames, err := p.SynthesizeSpeech(ctx, refID, text, format, frameCount)
	if err != nil {
		return nil, "", err
	}
	return frames, text, nil
}

type wsEventCollector struct {
	cards        chan voiceproto.ReplyCardMessage
	starts       chan voiceproto.PlaybackStartMessage
	stateChanges chan voiceproto.ReplyStateChangedMessage
	leases       chan voiceproto.PlaybackLeaseMessage
	closes       chan voiceproto.SessionCloseMessage
	binaryFrames atomic.Int32
	done         chan struct{}
}

func startWSCollector(conn *websocket.Conn) *wsEventCollector {
	c := &wsEventCollector{
		cards:        make(chan voiceproto.ReplyCardMessage, 64),
		starts:       make(chan voiceproto.PlaybackStartMessage, 64),
		stateChanges: make(chan voiceproto.ReplyStateChangedMessage, 32),
		leases:       make(chan voiceproto.PlaybackLeaseMessage, 32),
		closes:       make(chan voiceproto.SessionCloseMessage, 8),
		done:         make(chan struct{}),
	}
	go func() {
		defer close(c.done)
		for {
			mt, data, err := conn.ReadMessage()
			if err != nil {
				return
			}
			if mt == websocket.BinaryMessage {
				c.binaryFrames.Add(1)
				continue
			}
			if mt != websocket.TextMessage {
				continue
			}
			m, err := voiceproto.UnmarshalMessage(data)
			if err != nil {
				continue
			}
			switch typed := m.(type) {
			case voiceproto.ReplyCardMessage:
				c.cards <- typed
			case voiceproto.PlaybackStartMessage:
				c.starts <- typed
			case voiceproto.ReplyStateChangedMessage:
				c.stateChanges <- typed
			case voiceproto.PlaybackLeaseMessage:
				c.leases <- typed
			case voiceproto.SessionCloseMessage:
				c.closes <- typed
			}
		}
	}()
	return c
}

func waitForPresentedCount(t *testing.T, deps *replyDiagDeps, want int, timeout time.Duration) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if deps.presentedCount() >= want {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatalf("presentedCount() = %d, want >= %d", deps.presentedCount(), want)
}

func safeClose(ch chan struct{}) {
	select {
	case <-ch:
	default:
		close(ch)
	}
}

// --- Requirement 1: Immediate visible reply.cards + presented ACKs across all 3 paths ---

func TestRehearsal12607_Req1_LiveWake_ImmediateSecondCardAndPresentedAck(t *testing.T) {
	for _, tc := range []struct {
		name       string
		transcript bool
	}{
		{"transcript_provider", true},
		{"plain_provider", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			deps := newRehearsalDeps(t)
			baseProv := newRehearsalProvider()
			barrier1 := make(chan struct{})
			baseProv.holdRef("msg-live-1", barrier1)
			t.Cleanup(func() { safeClose(barrier1) })

			var prov voiceproto.Provider = baseProv
			if tc.transcript {
				prov = rehearsalTranscriptProvider{baseProv}
			}

			cfg := DefaultConfig()
			cfg.SessionFactory = func(_ string, sc voiceproto.SessionConfig) *voiceproto.Session {
				return voiceproto.NewSession(prov, voiceproto.NewSimDispatcher(deps.directory), sc)
			}

			ts, _ := startTestServer(t, deps, cfg)
			conn, _, err := websocket.DefaultDialer.Dial(wsURL(ts), http.Header{"Authorization": []string{"Bearer user:alice"}})
			if err != nil {
				t.Fatalf("Dial: %v", err)
			}
			t.Cleanup(func() { _ = conn.Close() })

			writeControl(t, conn, voiceproto.SessionHelloMessage{
				V: voiceproto.ProtocolVersion, Type: voiceproto.TypeSessionHello,
				ClientKind: voiceproto.ClientKindWeb, Audio: voiceproto.DefaultAudioFormat(),
				Capabilities: []string{voiceproto.CapabilityDiagnosticsV1},
			})
			ready := readControl(t, conn).(voiceproto.SessionReadyMessage)
			_ = conn.SetReadDeadline(time.Time{})
			ev := startWSCollector(conn)

			deps.registerAndWake(ResolvedReply{
				ReplyID: "rep-live-1", SenderAgentID: "agent-alpha",
				Incoming: voiceproto.IncomingReply{
					MessageID: "msg-live-1", Sender: "build-alpha", SenderAgentID: "agent-alpha",
					Project: "alpha", Summary: "First live reply.", FrameCount: 2,
				},
			})

			select {
			case c1 := <-ev.cards:
				if c1.MessageID != "msg-live-1" {
					t.Fatalf("first card = %q, want msg-live-1", c1.MessageID)
				}
			case <-time.After(2 * time.Second):
				t.Fatal("timed out waiting for Reply 1 card")
			}
			select {
			case ref := <-baseProv.entered:
				if ref != "msg-live-1" {
					t.Fatalf("entered synth = %q, want msg-live-1", ref)
				}
			case <-time.After(2 * time.Second):
				t.Fatal("Reply 1 never entered synthesis barrier")
			}

			// Trigger Reply 2 while Reply 1 synthesis is actively stalled.
			deps.registerAndWake(ResolvedReply{
				ReplyID: "rep-live-2", SenderAgentID: "agent-beta",
				Incoming: voiceproto.IncomingReply{
					MessageID: "msg-live-2", Sender: "build-beta", SenderAgentID: "agent-beta",
					Project: "alpha", Summary: "Second live reply.", FrameCount: 2,
				},
			})

			select {
			case c2 := <-ev.cards:
				if c2.MessageID != "msg-live-2" {
					t.Fatalf("second card = %q, want msg-live-2", c2.MessageID)
				}
				if c2.PlaybackState != voiceproto.CardPlaybackQueued {
					t.Fatalf("second card state = %q, want queued", c2.PlaybackState)
				}
			case <-time.After(1 * time.Second):
				t.Fatal("Reply 2 card did NOT arrive while Reply 1 synthesis was stalled")
			}
			waitForPresentedCount(t, deps.replyDiagDeps, 2, 1*time.Second)

			// Release Reply 1 synth; complete Reply 1; confirm Reply 2 plays after.
			safeClose(barrier1)
			var pb1 voiceproto.PlaybackStartMessage
			deadline := time.After(2 * time.Second)
			for pb1.Kind != voiceproto.PlaybackKindReply {
				select {
				case pb1 = <-ev.starts:
				case <-deadline:
					t.Fatal("timed out waiting for Reply 1 playback.start")
				}
			}
			writeControl(t, conn, voiceproto.PlaybackAckMessage{
				V: voiceproto.ProtocolVersion, Type: voiceproto.TypePlaybackAck,
				Epoch: ready.Epoch, PlaybackID: pb1.PlaybackID, Generation: pb1.Generation,
				Seq: 1, Status: voiceproto.PlaybackAckCompleted,
			})

			deadline = time.After(2 * time.Second)
			for {
				select {
				case ref := <-baseProv.entered:
					if ref == "msg-live-2" {
						return
					}
				case <-deadline:
					t.Fatal("Reply 2 never synthesized after Reply 1 completed")
				}
			}
		})
	}
}

func TestRehearsal12607_Req1_FreshCatchupBatch_ImmediateCardsAndPresentedAcks(t *testing.T) {
	deps := newRehearsalDeps(t)
	baseProv := newRehearsalProvider()
	barrier1 := make(chan struct{})
	baseProv.holdRef("msg-fresh-1", barrier1)
	t.Cleanup(func() { safeClose(barrier1) })

	futureTS := time.Now().Add(1 * time.Minute)
	deps.addPending(ResolvedReply{
		ReplyID: "rep-fresh-1", SenderAgentID: "agent-alpha",
		Incoming: voiceproto.IncomingReply{
			MessageID: "msg-fresh-1", Sender: "build-alpha", SenderAgentID: "agent-alpha",
			Project: "alpha", Summary: "Fresh one.", FrameCount: 2, CreatedAt: futureTS,
		},
	})
	deps.addPending(ResolvedReply{
		ReplyID: "rep-fresh-2", SenderAgentID: "agent-beta",
		Incoming: voiceproto.IncomingReply{
			MessageID: "msg-fresh-2", Sender: "build-beta", SenderAgentID: "agent-beta",
			Project: "alpha", Summary: "Fresh two.", FrameCount: 2, CreatedAt: futureTS.Add(time.Second),
		},
	})

	cfg := DefaultConfig()
	cfg.SessionFactory = func(_ string, sc voiceproto.SessionConfig) *voiceproto.Session {
		return voiceproto.NewSession(rehearsalTranscriptProvider{baseProv}, voiceproto.NewSimDispatcher(deps.directory), sc)
	}
	ts, _ := startTestServer(t, deps, cfg)
	conn, _, err := websocket.DefaultDialer.Dial(wsURL(ts), http.Header{"Authorization": []string{"Bearer user:alice"}})
	if err != nil {
		t.Fatalf("Dial: %v", err)
	}
	t.Cleanup(func() { _ = conn.Close() })

	writeControl(t, conn, voiceproto.SessionHelloMessage{
		V: voiceproto.ProtocolVersion, Type: voiceproto.TypeSessionHello,
		ClientKind: voiceproto.ClientKindWeb, Audio: voiceproto.DefaultAudioFormat(),
	})
	_ = readControl(t, conn).(voiceproto.SessionReadyMessage)
	_ = conn.SetReadDeadline(time.Time{})
	ev := startWSCollector(conn)

	// Wait for Fresh 1 to enter stalled synthesis.
	select {
	case ref := <-baseProv.entered:
		if ref != "msg-fresh-1" {
			t.Fatalf("entered = %q, want msg-fresh-1", ref)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("Fresh 1 never entered synthesis barrier")
	}

	// Both Fresh 1 AND Fresh 2 cards + presented ACKs MUST arrive BEFORE release.
	seen := map[string]bool{}
	deadline := time.After(1 * time.Second)
	for !seen["msg-fresh-1"] || !seen["msg-fresh-2"] {
		select {
		case c := <-ev.cards:
			seen[c.MessageID] = true
		case <-deadline:
			t.Fatalf("missing fresh cards before release: seen=%v", seen)
		}
	}
	waitForPresentedCount(t, deps.replyDiagDeps, 2, 1*time.Second)
	safeClose(barrier1)
}

func TestRehearsal12607_Req1_InitialBacklog_ImmediateCardsAndPresentedAcks(t *testing.T) {
	for _, tc := range []struct {
		name string
		caps []string
	}{
		{"catchup_recap_v1_DeliverInitialBacklog", []string{voiceproto.CapabilityCatchupRecapV1}},
		{"legacy_backlog_loop", nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			deps := newRehearsalDeps(t)
			baseProv := newRehearsalProvider()
			barrier1 := make(chan struct{})
			baseProv.holdRef("msg-bl-1", barrier1)
			t.Cleanup(func() { safeClose(barrier1) })

			pastTS := time.Now().Add(-5 * time.Minute)
			deps.addPending(ResolvedReply{
				ReplyID: "rep-bl-1", SenderAgentID: "agent-alpha",
				Incoming: voiceproto.IncomingReply{
					MessageID: "msg-bl-1", Sender: "build-alpha", SenderAgentID: "agent-alpha",
					Project: "alpha", Summary: "Backlog one.", FrameCount: 2, CreatedAt: pastTS, ParentVerified: true,
				},
			})
			deps.addPending(ResolvedReply{
				ReplyID: "rep-bl-2", SenderAgentID: "agent-beta",
				Incoming: voiceproto.IncomingReply{
					MessageID: "msg-bl-2", Sender: "build-beta", SenderAgentID: "agent-beta",
					Project: "alpha", Summary: "Backlog two.", FrameCount: 2, CreatedAt: pastTS.Add(time.Second), ParentVerified: false,
				},
			})

			cfg := DefaultConfig()
			cfg.SessionFactory = func(_ string, sc voiceproto.SessionConfig) *voiceproto.Session {
				return voiceproto.NewSession(rehearsalTranscriptProvider{baseProv}, voiceproto.NewSimDispatcher(deps.directory), sc)
			}
			ts, _ := startTestServer(t, deps, cfg)
			conn, _, err := websocket.DefaultDialer.Dial(wsURL(ts), http.Header{"Authorization": []string{"Bearer user:alice"}})
			if err != nil {
				t.Fatalf("Dial: %v", err)
			}
			t.Cleanup(func() { _ = conn.Close() })

			writeControl(t, conn, voiceproto.SessionHelloMessage{
				V: voiceproto.ProtocolVersion, Type: voiceproto.TypeSessionHello,
				ClientKind: voiceproto.ClientKindWeb, Audio: voiceproto.DefaultAudioFormat(),
				Capabilities: tc.caps,
			})
			_ = readControl(t, conn).(voiceproto.SessionReadyMessage)
			_ = conn.SetReadDeadline(time.Time{})
			ev := startWSCollector(conn)

			select {
			case ref := <-baseProv.entered:
				if ref != "msg-bl-1" {
					t.Fatalf("entered = %q, want msg-bl-1", ref)
				}
			case <-time.After(2 * time.Second):
				t.Fatal("backlog synthesis never entered barrier")
			}

			seen := map[string]bool{}
			deadline := time.After(1 * time.Second)
			for !seen["msg-bl-1"] || !seen["msg-bl-2"] {
				select {
				case c := <-ev.cards:
					seen[c.MessageID] = true
				case <-deadline:
					t.Fatalf("%s: missing backlog cards before release: seen=%v", tc.name, seen)
				}
			}
			waitForPresentedCount(t, deps.replyDiagDeps, 2, 1*time.Second)
			safeClose(barrier1)
		})
	}
}

// --- Requirement 2: Monitor responsiveness while synthesis is gated ---

func TestRehearsal12607_Req2_MonitorResponsiveDuringStalledSynth(t *testing.T) {
	t.Run("lease_renewal_and_replyStateCh_and_proactiveWakeCh", func(t *testing.T) {
		client := enttest.NewClient(t)
		st := entadapter.NewCompositeStore(client).VoiceContinuity()
		deps := newRehearsalDeps(t)
		userID := uuid.NewString()
		baseProv := newRehearsalProvider()
		barrier1 := make(chan struct{})
		baseProv.holdRef("msg-mon-1", barrier1)
		t.Cleanup(func() { safeClose(barrier1) })

		proactiveWakeCh := make(chan ProactiveWakeEvent, 8)
		proactiveStore := entadapter.NewVoiceProactiveStore(client)

		cfg := DefaultConfig()
		cfg.ContinuityStore = st
		cfg.HubInstanceID = "hub-rehearsal"
		cfg.PlaybackLeaseTTL = 140 * time.Millisecond
		cfg.PlaybackLeaseRenewInterval = 35 * time.Millisecond
		cfg.ProactiveStore = proactiveStore
		cfg.ProactiveUpdatesEnabled = func() bool { return true }
		cfg.SubscribeProactiveWakes = func(_ string) (<-chan ProactiveWakeEvent, func()) {
			return proactiveWakeCh, func() {}
		}
		cfg.SessionFactory = func(_ string, sc voiceproto.SessionConfig) *voiceproto.Session {
			return voiceproto.NewSession(rehearsalTranscriptProvider{baseProv}, voiceproto.NewSimDispatcher(deps.directory), sc)
		}

		h := NewHandler(deps, cfg)
		ts := httptest.NewServer(h)
		t.Cleanup(ts.Close)

		dialer := websocket.Dialer{Subprotocols: []string{SubprotocolV1Ext}}
		conn, _, err := dialer.Dial(wsURL(ts), http.Header{"Authorization": []string{"Bearer user:" + userID}})
		if err != nil {
			t.Fatalf("Dial: %v", err)
		}
		t.Cleanup(func() { _ = conn.Close() })

		writeControl(t, conn, voiceproto.SessionHelloMessage{
			V: voiceproto.ProtocolVersion, Type: voiceproto.TypeSessionHello,
			ClientKind: voiceproto.ClientKindWeb, Audio: voiceproto.DefaultAudioFormat(),
			Capabilities: []string{
				voiceproto.CapabilityContinuity,
				voiceproto.CapabilityReplyStateV1,
				voiceproto.CapabilityProactive,
			},
			DeviceID:      "vd_rehearsal_1",
			ClaimPlayback: true,
			Visible:       true,
			AudioReady:    true,
		})
		_ = readControl(t, conn).(voiceproto.SessionReadyMessage)
		_ = conn.SetReadDeadline(time.Time{})
		ev := startWSCollector(conn)

		// Start stalled synthesis on Reply 1.
		deps.registerAndWake(ResolvedReply{
			ReplyID: "rep-mon-1", SenderAgentID: "agent-alpha",
			Incoming: voiceproto.IncomingReply{
				MessageID: "msg-mon-1", Sender: "build-alpha", SenderAgentID: "agent-alpha",
				Project: "alpha", Summary: "Monitor test.", FrameCount: 2,
			},
		})
		select {
		case <-baseProv.entered:
		case <-time.After(2 * time.Second):
			t.Fatal("Reply 1 never entered synthesis barrier")
		}

		// 1. Hold synthesis longer than PlaybackLeaseTTL (140ms) and confirm
		//    leaseRenewCh kept the lease alive (no lease loss emitted!).
		time.Sleep(240 * time.Millisecond)
		select {
		case l := <-ev.leases:
			if !l.Owner {
				t.Fatalf("lease lost during stalled synth (monitor blocked?): %+v", l)
			}
		default:
		}

		// 2. Push external replyStateCh event while synthesis is still stalled
		//    and confirm reply.state_changed reaches the client immediately.
		deps.stateCh <- ReplyStateChanged{
			Revision:            1,
			Kind:                "dismissed",
			DismissedMessageIDs: []string{"msg-other"},
		}
		select {
		case sc := <-ev.stateChanges:
			if sc.Revision != 1 || len(sc.DismissedMessageIDs) != 1 || sc.DismissedMessageIDs[0] != "msg-other" {
				t.Fatalf("unexpected reply.state_changed: %+v", sc)
			}
		case <-time.After(1 * time.Second):
			t.Fatal("replyStateCh was blocked while synthesis was stalled")
		}

		// 3. Push proactiveWakeCh event while synthesis is still stalled and
		//    confirm the monitor drains it promptly (channel becomes empty).
		proactiveWakeCh <- ProactiveWakeEvent{
			Kind:   "update_changed",
			Action: "play_refused",
		}
		deadline := time.Now().Add(1 * time.Second)
		for len(proactiveWakeCh) > 0 && time.Now().Before(deadline) {
			time.Sleep(5 * time.Millisecond)
		}
		if len(proactiveWakeCh) != 0 {
			t.Fatal("proactiveWakeCh was not drained by monitor while synthesis was stalled")
		}

		safeClose(barrier1)
	})

	t.Run("standing_revocation_closes_immediately_during_stalled_synth", func(t *testing.T) {
		deps := newRehearsalDeps(t)
		baseProv := newRehearsalProvider()
		barrier1 := make(chan struct{})
		baseProv.holdRef("msg-stand-1", barrier1)
		t.Cleanup(func() { safeClose(barrier1) })

		cfg := DefaultConfig()
		cfg.RecheckInterval = 30 * time.Millisecond
		cfg.SessionFactory = func(_ string, sc voiceproto.SessionConfig) *voiceproto.Session {
			return voiceproto.NewSession(rehearsalTranscriptProvider{baseProv}, voiceproto.NewSimDispatcher(deps.directory), sc)
		}
		ts, _ := startTestServer(t, deps, cfg)
		conn, _, err := websocket.DefaultDialer.Dial(wsURL(ts), http.Header{"Authorization": []string{"Bearer user:alice"}})
		if err != nil {
			t.Fatalf("Dial: %v", err)
		}
		t.Cleanup(func() { _ = conn.Close() })

		writeControl(t, conn, voiceproto.SessionHelloMessage{
			V: voiceproto.ProtocolVersion, Type: voiceproto.TypeSessionHello,
			ClientKind: voiceproto.ClientKindWeb, Audio: voiceproto.DefaultAudioFormat(),
		})
		_ = readControl(t, conn).(voiceproto.SessionReadyMessage)
		_ = conn.SetReadDeadline(time.Time{})
		ev := startWSCollector(conn)

		deps.registerAndWake(ResolvedReply{
			ReplyID: "rep-stand-1", SenderAgentID: "agent-alpha",
			Incoming: voiceproto.IncomingReply{
				MessageID: "msg-stand-1", Sender: "build-alpha", SenderAgentID: "agent-alpha",
				Project: "alpha", Summary: "Standing test.", FrameCount: 2,
			},
		})
		select {
		case <-baseProv.entered:
		case <-time.After(2 * time.Second):
			t.Fatal("never entered barrier")
		}

		// Revoke user standing while synthesis is stalled.
		deps.SetStanding("alice", StandingRevoked)

		// Monitor must close the session without waiting for barrier1 release!
		select {
		case <-ev.done:
		case <-time.After(1 * time.Second):
			t.Fatal("standing revocation did not close session while synthesis was stalled")
		}
	})
}

// --- Requirement 3: Bounded serialized audio retaining pending work on saturation ---

func TestRehearsal12607_Req3_BoundedSerializedAudioAndSaturationRetention(t *testing.T) {
	deps := newRehearsalDeps(t)
	baseProv := newRehearsalProvider()
	barrier1 := make(chan struct{})
	baseProv.holdRef("msg-sat-1", barrier1)
	t.Cleanup(func() { safeClose(barrier1) })

	cfg := DefaultConfig()
	cfg.SessionFactory = func(_ string, sc voiceproto.SessionConfig) *voiceproto.Session {
		return voiceproto.NewSession(rehearsalTranscriptProvider{baseProv}, voiceproto.NewSimDispatcher(deps.directory), sc)
	}
	ts, _ := startTestServer(t, deps, cfg)
	conn, _, err := websocket.DefaultDialer.Dial(wsURL(ts), http.Header{"Authorization": []string{"Bearer user:alice"}})
	if err != nil {
		t.Fatalf("Dial: %v", err)
	}
	t.Cleanup(func() { _ = conn.Close() })

	writeControl(t, conn, voiceproto.SessionHelloMessage{
		V: voiceproto.ProtocolVersion, Type: voiceproto.TypeSessionHello,
		ClientKind: voiceproto.ClientKindWeb, Audio: voiceproto.DefaultAudioFormat(),
	})
	ready := readControl(t, conn).(voiceproto.SessionReadyMessage)
	_ = conn.SetReadDeadline(time.Time{})
	ev := startWSCollector(conn)

	// Trigger Reply 1 and wait until it is stalled in synthesis.
	deps.registerAndWake(ResolvedReply{
		ReplyID: "rep-sat-1", SenderAgentID: "agent-alpha",
		Incoming: voiceproto.IncomingReply{
			MessageID: "msg-sat-1", Sender: "build-alpha", SenderAgentID: "agent-alpha",
			Project: "alpha", Summary: "Sat reply 1.", FrameCount: 2,
		},
	})
	select {
	case <-baseProv.entered:
	case <-time.After(2 * time.Second):
		t.Fatal("msg-sat-1 never entered barrier")
	}

	goroutinesBeforeBurst := runtime.NumGoroutine()

	// Saturate with 4 more replies while Reply 1 is stalled.
	for i := 2; i <= 5; i++ {
		id := fmt.Sprintf("msg-sat-%d", i)
		deps.registerAndWake(ResolvedReply{
			ReplyID: fmt.Sprintf("rep-sat-%d", i), SenderAgentID: "agent-alpha",
			Incoming: voiceproto.IncomingReply{
				MessageID: id, Sender: "build-alpha", SenderAgentID: "agent-alpha",
				Project: "alpha", Summary: fmt.Sprintf("Sat reply %d.", i), FrameCount: 2,
			},
		})
	}

	// All 5 cards + presented ACKs must arrive immediately while msg-sat-1 is stalled.
	seen := map[string]bool{}
	deadline := time.After(2 * time.Second)
	for len(seen) < 5 {
		select {
		case c := <-ev.cards:
			seen[c.MessageID] = true
		case <-deadline:
			t.Fatalf("missing cards during saturation: seen=%v", seen)
		}
	}
	waitForPresentedCount(t, deps.replyDiagDeps, 5, 1*time.Second)

	// Bounded goroutines: no per-reply goroutine fan-out.
	goroutinesAfterBurst := runtime.NumGoroutine()
	if delta := goroutinesAfterBurst - goroutinesBeforeBurst; delta > 2 {
		t.Fatalf("goroutine fan-out on saturation: before=%d after=%d delta=%d", goroutinesBeforeBurst, goroutinesAfterBurst, delta)
	}
	if maxC := baseProv.maxConcurrent.Load(); maxC != 1 {
		t.Fatalf("maxConcurrent synth during stall = %d, want 1", maxC)
	}

	// Dismiss msg-sat-1 while stalled: CardActionDismissed cancels msg-sat-1's
	// in-flight synthesis context and the single worker automatically drains
	// msg-sat-2..5 serially without closing barrier1.
	writeControl(t, conn, voiceproto.CardActionMessage{
		V: voiceproto.ProtocolVersion, Type: voiceproto.TypeCardAction,
		Epoch: ready.Epoch, MessageID: "msg-sat-1", Action: voiceproto.CardActionDismissed,
	})

	for i := 2; i <= 5; i++ {
		wantID := fmt.Sprintf("msg-sat-%d", i)
		var pb voiceproto.PlaybackStartMessage
		dl := time.After(3 * time.Second)
		for pb.Kind != voiceproto.PlaybackKindReply {
			select {
			case pb = <-ev.starts:
			case <-dl:
				t.Fatalf("timed out waiting for %s playback.start", wantID)
			}
		}
		if len(pb.MessageIDs) != 1 || pb.MessageIDs[0] != wantID {
			t.Fatalf("playback %d MessageIDs = %v, want [%s]", i, pb.MessageIDs, wantID)
		}
		writeControl(t, conn, voiceproto.PlaybackAckMessage{
			V: voiceproto.ProtocolVersion, Type: voiceproto.TypePlaybackAck,
			Epoch: ready.Epoch, PlaybackID: pb.PlaybackID, Generation: pb.Generation,
			Seq: 1, Status: voiceproto.PlaybackAckCompleted,
		})
	}

	if maxC := baseProv.maxConcurrent.Load(); maxC != 1 {
		t.Fatalf("maxConcurrent synth across full drain = %d, want 1 (no concurrent synthesis)", maxC)
	}
}

// --- Requirement 4: Revalidation before frames (revoke, mute/silence, epoch change) ---

func TestRehearsal12607_Req4_RevalidationBeforeFrames(t *testing.T) {
	for _, tc := range []string{"revoke_access", "mute_silence", "stop_cancel", "epoch_change"} {
		t.Run(tc, func(t *testing.T) {
			deps := newRehearsalDeps(t)
			baseProv := newRehearsalProvider()
			barrier := make(chan struct{})
			baseProv.holdRef("msg-r4", barrier)
			t.Cleanup(func() { safeClose(barrier) })

			cfg := DefaultConfig()
			cfg.SessionFactory = func(_ string, sc voiceproto.SessionConfig) *voiceproto.Session {
				return voiceproto.NewSession(rehearsalTranscriptProvider{baseProv}, voiceproto.NewSimDispatcher(deps.directory), sc)
			}
			ts, _ := startTestServer(t, deps, cfg)
			conn, _, err := websocket.DefaultDialer.Dial(wsURL(ts), http.Header{"Authorization": []string{"Bearer user:alice"}})
			if err != nil {
				t.Fatalf("Dial: %v", err)
			}
			t.Cleanup(func() { _ = conn.Close() })

			writeControl(t, conn, voiceproto.SessionHelloMessage{
				V: voiceproto.ProtocolVersion, Type: voiceproto.TypeSessionHello,
				ClientKind: voiceproto.ClientKindWeb, Audio: voiceproto.DefaultAudioFormat(),
			})
			ready := readControl(t, conn).(voiceproto.SessionReadyMessage)
			_ = conn.SetReadDeadline(time.Time{})
			ev := startWSCollector(conn)

			deps.registerAndWake(ResolvedReply{
				ReplyID: "rep-r4", SenderAgentID: "agent-secret",
				Incoming: voiceproto.IncomingReply{
					MessageID: "msg-r4", Sender: "secret-agent", SenderAgentID: "agent-secret",
					Project: "alpha", Summary: "Confidential reply.", FrameCount: 2,
				},
			})
			select {
			case <-baseProv.entered:
			case <-time.After(2 * time.Second):
				t.Fatal("never entered barrier")
			}

			var checkEv = ev
			switch tc {
			case "revoke_access":
				deps.setAgentAccess("agent-secret", false)
			case "mute_silence":
				writeControl(t, conn, voiceproto.SessionSilenceMessage{
					V: voiceproto.ProtocolVersion, Type: voiceproto.TypeSessionSilence,
					Epoch: ready.Epoch, Scope: voiceproto.SilenceScopeAllPending,
				})
				time.Sleep(40 * time.Millisecond)
			case "stop_cancel":
				writeControl(t, conn, voiceproto.SessionCancelMessage{
					V: voiceproto.ProtocolVersion, Type: voiceproto.TypeSessionCancel,
					Epoch: ready.Epoch, Generation: 1, Reason: "user_stop",
				})
				time.Sleep(40 * time.Millisecond)
			case "epoch_change":
				conn2, _, err := websocket.DefaultDialer.Dial(wsURL(ts), http.Header{"Authorization": []string{"Bearer user:alice"}})
				if err != nil {
					t.Fatalf("Dial conn2: %v", err)
				}
				t.Cleanup(func() { _ = conn2.Close() })
				writeControl(t, conn2, voiceproto.SessionHelloMessage{
					V: voiceproto.ProtocolVersion, Type: voiceproto.TypeSessionHello,
					SessionID: ready.SessionID, ClientKind: voiceproto.ClientKindWeb, Audio: voiceproto.DefaultAudioFormat(),
				})
				ready2 := readControl(t, conn2).(voiceproto.SessionReadyMessage)
				if ready2.Epoch <= ready.Epoch {
					t.Fatalf("epoch did not advance: %d <= %d", ready2.Epoch, ready.Epoch)
				}
				_ = conn2.SetReadDeadline(time.Time{})
				checkEv = startWSCollector(conn2)
			}

			safeClose(barrier)
			select {
			case pb := <-checkEv.starts:
				t.Fatalf("%s: unexpected playback.start emitted after revalidation failure: %+v", tc, pb)
			case <-time.After(200 * time.Millisecond):
			}
			if got := checkEv.binaryFrames.Load(); got != 0 {
				t.Fatalf("%s: emitted %d binary audio frames, want 0", tc, got)
			}
		})
	}
}

// --- Designer Staging Gate #3: Delayed failing execGate across reconnect ---

func TestRehearsal12607_DelayedFailingExecGate_ReconnectPlaysAndSettlesOnce(t *testing.T) {
	deps := newRehearsalDeps(t)
	baseProv := newRehearsalProvider()

	gateEntered := make(chan struct{})
	gateRelease := make(chan struct{})
	gateReturned := make(chan struct{})
	t.Cleanup(func() { safeClose(gateRelease) })

	var accessCalls atomic.Int32
	deps.accessMu.Lock()
	deps.accessHook = func(_ context.Context, _ AuthSnapshot, senderAgentID string) (bool, bool) {
		if senderAgentID != "agent-reconn" {
			return false, true
		}
		if accessCalls.Add(1) == 1 {
			close(gateEntered)
			<-gateRelease
			close(gateReturned)
			// Return false after reconnect so the superseded worker's execGate
			// fails with errCardPlayForbidden.
			return true, false
		}
		return true, true
	}
	var listCalls atomic.Int32
	deps.listHook = func(_ context.Context, _ AuthSnapshot) {
		// On conn2's initial backlog fetch (call #2), wait until conn1's
		// delayed failing execGate has returned so any cross-epoch mutation
		// would deterministically poison msg-reconn before conn2 plays it.
		if listCalls.Add(1) == 2 {
			<-gateReturned
			time.Sleep(30 * time.Millisecond)
		}
	}
	deps.accessMu.Unlock()

	cfg := DefaultConfig()
	cfg.SessionFactory = func(_ string, sc voiceproto.SessionConfig) *voiceproto.Session {
		return voiceproto.NewSession(rehearsalTranscriptProvider{baseProv}, voiceproto.NewSimDispatcher(deps.directory), sc)
	}
	ts, _ := startTestServer(t, deps, cfg)

	conn1, _, err := websocket.DefaultDialer.Dial(wsURL(ts), http.Header{"Authorization": []string{"Bearer user:alice"}})
	if err != nil {
		t.Fatalf("Dial conn1: %v", err)
	}
	t.Cleanup(func() { _ = conn1.Close() })

	writeControl(t, conn1, voiceproto.SessionHelloMessage{
		V: voiceproto.ProtocolVersion, Type: voiceproto.TypeSessionHello,
		ClientKind: voiceproto.ClientKindWeb, Audio: voiceproto.DefaultAudioFormat(),
		Capabilities: []string{voiceproto.CapabilityCatchupRecapV1},
	})
	ready1 := readControl(t, conn1).(voiceproto.SessionReadyMessage)
	_ = conn1.SetReadDeadline(time.Time{})
	ev1 := startWSCollector(conn1)

	pastTS := time.Now().Add(-5 * time.Minute)
	reconnReply := ResolvedReply{
		ReplyID: "rep-reconn", SenderAgentID: "agent-reconn",
		Incoming: voiceproto.IncomingReply{
			MessageID: "msg-reconn", Sender: "build-alpha", SenderAgentID: "agent-reconn",
			Project: "alpha", Summary: "Reconnect reply.", FrameCount: 2,
			CreatedAt: pastTS, ParentVerified: true,
		},
	}
	deps.addPending(reconnReply)
	deps.registerAndWake(reconnReply)

	// Confirm conn1 received the initial card and entered the delayed execGate.
	select {
	case c := <-ev1.cards:
		if c.MessageID != "msg-reconn" {
			t.Fatalf("conn1 card = %q, want msg-reconn", c.MessageID)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("conn1 never received initial reply.card")
	}
	select {
	case <-gateEntered:
	case <-time.After(2 * time.Second):
		t.Fatal("conn1 execGate never entered CheckReplyAccess")
	}

	// Reconnect on conn2 with the same SessionID while conn1's execGate is stalled.
	conn2, _, err := websocket.DefaultDialer.Dial(wsURL(ts), http.Header{"Authorization": []string{"Bearer user:alice"}})
	if err != nil {
		t.Fatalf("Dial conn2: %v", err)
	}
	t.Cleanup(func() { _ = conn2.Close() })

	writeControl(t, conn2, voiceproto.SessionHelloMessage{
		V: voiceproto.ProtocolVersion, Type: voiceproto.TypeSessionHello,
		SessionID: ready1.SessionID, ClientKind: voiceproto.ClientKindWeb,
		Audio: voiceproto.DefaultAudioFormat(), Capabilities: []string{voiceproto.CapabilityCatchupRecapV1},
	})
	ready2 := readControl(t, conn2).(voiceproto.SessionReadyMessage)
	if ready2.Epoch <= ready1.Epoch {
		t.Fatalf("epoch did not advance: %d <= %d", ready2.Epoch, ready1.Epoch)
	}
	_ = conn2.SetReadDeadline(time.Time{})
	ev2 := startWSCollector(conn2)

	// Now let conn1's delayed execGate fail with errCardPlayForbidden.
	safeClose(gateRelease)

	// conn2 must still play msg-reconn on the new epoch.
	var pb2 voiceproto.PlaybackStartMessage
	dl := time.After(3 * time.Second)
	for pb2.Kind != voiceproto.PlaybackKindReply {
		select {
		case pb2 = <-ev2.starts:
		case <-dl:
			t.Fatal("conn2 never received playback.start for msg-reconn")
		}
	}
	if pb2.Epoch != ready2.Epoch {
		t.Fatalf("conn2 playback.start epoch = %d, want %d", pb2.Epoch, ready2.Epoch)
	}
	if len(pb2.MessageIDs) != 1 || pb2.MessageIDs[0] != "msg-reconn" {
		t.Fatalf("conn2 playback.start MessageIDs = %v, want [msg-reconn]", pb2.MessageIDs)
	}

	writeControl(t, conn2, voiceproto.PlaybackAckMessage{
		V: voiceproto.ProtocolVersion, Type: voiceproto.TypePlaybackAck,
		Epoch: ready2.Epoch, PlaybackID: pb2.PlaybackID, Generation: pb2.Generation,
		Seq: 1, Status: voiceproto.PlaybackAckCompleted,
	})

	// Wait for durable settlement on conn2.
	ackDeadline := time.Now().Add(2 * time.Second)
	for deps.acknowledgedCount() < 1 && time.Now().Before(ackDeadline) {
		time.Sleep(10 * time.Millisecond)
	}
	if got := deps.acknowledgedCount(); got != 1 {
		t.Fatalf("acknowledgedCount = %d, want exactly 1", got)
	}
	if got := baseProv.replySynthCalls.Load(); got != 1 {
		t.Fatalf("replySynthCalls = %d, want exactly 1", got)
	}

	// Old socket must have received zero playback.start messages and zero audio frames.
	select {
	case pb1 := <-ev1.starts:
		t.Fatalf("old socket received unexpected playback.start: %+v", pb1)
	default:
	}
	if got := ev1.binaryFrames.Load(); got != 0 {
		t.Fatalf("old socket received %d binary audio frames, want 0", got)
	}
}

func TestRehearsal12607_StopDuringExecGate_ZeroFramesAndExplicitPlayWorks(t *testing.T) {
	deps := newRehearsalDeps(t)
	baseProv := newRehearsalProvider()

	gateEntered := make(chan struct{})
	gateRelease := make(chan struct{})
	t.Cleanup(func() { safeClose(gateRelease) })

	var accessCalls atomic.Int32
	deps.accessMu.Lock()
	deps.accessHook = func(_ context.Context, _ AuthSnapshot, senderAgentID string) (bool, bool) {
		if senderAgentID != "agent-stopgate" {
			return false, true
		}
		if accessCalls.Add(1) == 1 {
			close(gateEntered)
			<-gateRelease
			return true, true
		}
		return true, true
	}
	deps.accessMu.Unlock()

	cfg := DefaultConfig()
	cfg.SessionFactory = func(_ string, sc voiceproto.SessionConfig) *voiceproto.Session {
		return voiceproto.NewSession(rehearsalTranscriptProvider{baseProv}, voiceproto.NewSimDispatcher(deps.directory), sc)
	}
	ts, _ := startTestServer(t, deps, cfg)

	conn, _, err := websocket.DefaultDialer.Dial(wsURL(ts), http.Header{"Authorization": []string{"Bearer user:alice"}})
	if err != nil {
		t.Fatalf("Dial: %v", err)
	}
	t.Cleanup(func() { _ = conn.Close() })

	writeControl(t, conn, voiceproto.SessionHelloMessage{
		V: voiceproto.ProtocolVersion, Type: voiceproto.TypeSessionHello,
		ClientKind: voiceproto.ClientKindWeb, Audio: voiceproto.DefaultAudioFormat(),
	})
	ready := readControl(t, conn).(voiceproto.SessionReadyMessage)
	_ = conn.SetReadDeadline(time.Time{})
	ev := startWSCollector(conn)

	deps.registerAndWake(ResolvedReply{
		ReplyID: "rep-stopgate", SenderAgentID: "agent-stopgate",
		Incoming: voiceproto.IncomingReply{
			MessageID: "msg-stopgate", Sender: "build-alpha", SenderAgentID: "agent-stopgate",
			Project: "alpha", Summary: "Stop during gate.", FrameCount: 2,
		},
	})

	select {
	case c := <-ev.cards:
		if c.MessageID != "msg-stopgate" {
			t.Fatalf("card = %q, want msg-stopgate", c.MessageID)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("never received initial reply.card")
	}
	select {
	case <-gateEntered:
	case <-time.After(2 * time.Second):
		t.Fatal("execGate never entered CheckReplyAccess")
	}

	// Send unscoped Stop while execGate is still in flight (activeSynthID == 0).
	writeControl(t, conn, voiceproto.SessionCancelMessage{
		V: voiceproto.ProtocolVersion, Type: voiceproto.TypeSessionCancel,
		Epoch: ready.Epoch, Generation: 1, Reason: "user_stop",
	})
	time.Sleep(40 * time.Millisecond)

	// Release execGate returning allowed=true; must emit 0 playback.start and 0 frames.
	safeClose(gateRelease)
	select {
	case pb := <-ev.starts:
		t.Fatalf("unexpected playback.start after Stop during execGate: %+v", pb)
	case <-time.After(200 * time.Millisecond):
	}
	if got := ev.binaryFrames.Load(); got != 0 {
		t.Fatalf("emitted %d binary audio frames after Stop, want 0", got)
	}
	if got := baseProv.replySynthCalls.Load(); got != 0 {
		t.Fatalf("replySynthCalls = %d after Stop, want 0", got)
	}

	// Explicit Play on the preserved card must still succeed and settle once.
	writeControl(t, conn, voiceproto.CardActionMessage{
		V: voiceproto.ProtocolVersion, Type: voiceproto.TypeCardAction,
		Epoch: ready.Epoch, MessageID: "msg-stopgate", Action: voiceproto.CardActionSelected,
	})
	var pb voiceproto.PlaybackStartMessage
	dl := time.After(2 * time.Second)
	for pb.Kind != voiceproto.PlaybackKindReply {
		select {
		case pb = <-ev.starts:
		case <-dl:
			t.Fatal("explicit Play never emitted playback.start")
		}
	}
	writeControl(t, conn, voiceproto.PlaybackAckMessage{
		V: voiceproto.ProtocolVersion, Type: voiceproto.TypePlaybackAck,
		Epoch: ready.Epoch, PlaybackID: pb.PlaybackID, Generation: pb.Generation,
		Seq: 1, Status: voiceproto.PlaybackAckCompleted,
	})
	ackDeadline := time.Now().Add(2 * time.Second)
	for deps.acknowledgedCount() < 1 && time.Now().Before(ackDeadline) {
		time.Sleep(10 * time.Millisecond)
	}
	if got := deps.acknowledgedCount(); got != 1 {
		t.Fatalf("acknowledgedCount = %d, want 1", got)
	}
}

// --- Requirement 5: No duplicate credit or sends (exact once-only admission/settlement) ---

func TestRehearsal12607_Req5_NoDuplicateAdmissionOrSettlement(t *testing.T) {
	deps := newRehearsalDeps(t)
	baseProv := newRehearsalProvider()
	barrier := make(chan struct{})
	baseProv.holdRef("msg-dup", barrier)
	t.Cleanup(func() { safeClose(barrier) })

	cfg := DefaultConfig()
	cfg.SessionFactory = func(_ string, sc voiceproto.SessionConfig) *voiceproto.Session {
		return voiceproto.NewSession(rehearsalTranscriptProvider{baseProv}, voiceproto.NewSimDispatcher(deps.directory), sc)
	}
	ts, _ := startTestServer(t, deps, cfg)
	conn, _, err := websocket.DefaultDialer.Dial(wsURL(ts), http.Header{"Authorization": []string{"Bearer user:alice"}})
	if err != nil {
		t.Fatalf("Dial: %v", err)
	}
	t.Cleanup(func() { _ = conn.Close() })

	writeControl(t, conn, voiceproto.SessionHelloMessage{
		V: voiceproto.ProtocolVersion, Type: voiceproto.TypeSessionHello,
		ClientKind: voiceproto.ClientKindWeb, Audio: voiceproto.DefaultAudioFormat(),
	})
	ready := readControl(t, conn).(voiceproto.SessionReadyMessage)
	_ = conn.SetReadDeadline(time.Time{})
	ev := startWSCollector(conn)

	r := ResolvedReply{
		ReplyID: "rep-dup", SenderAgentID: "agent-alpha",
		Incoming: voiceproto.IncomingReply{
			MessageID: "msg-dup", Sender: "build-alpha", SenderAgentID: "agent-alpha",
			Project: "alpha", Summary: "Single delivery only.", FrameCount: 2,
		},
	}

	// Send initial wake + duplicate wake before/during synthesis stall.
	deps.registerAndWake(r)
	select {
	case <-baseProv.entered:
	case <-time.After(2 * time.Second):
		t.Fatal("never entered barrier")
	}
	deps.registerAndWake(r)
	deps.registerAndWake(r)
	time.Sleep(60 * time.Millisecond)

	safeClose(barrier)
	var pb voiceproto.PlaybackStartMessage
	dl := time.After(2 * time.Second)
	for pb.Kind != voiceproto.PlaybackKindReply {
		select {
		case pb = <-ev.starts:
		case <-dl:
			t.Fatal("timed out waiting for playback.start")
		}
	}
	writeControl(t, conn, voiceproto.PlaybackAckMessage{
		V: voiceproto.ProtocolVersion, Type: voiceproto.TypePlaybackAck,
		Epoch: ready.Epoch, PlaybackID: pb.PlaybackID, Generation: pb.Generation,
		Seq: 1, Status: voiceproto.PlaybackAckCompleted,
	})

	// Another duplicate wake after settlement must also be ignored.
	deps.registerAndWake(r)
	time.Sleep(80 * time.Millisecond)

	if got := baseProv.replySynthCalls.Load(); got != 1 {
		t.Fatalf("replySynthCalls = %d, want exactly 1", got)
	}
	if got := deps.acknowledgedCount(); got != 1 {
		t.Fatalf("acknowledgedCount = %d, want exactly 1", got)
	}
}

// --- Requirement 6: Clean shutdown with zero leaked goroutines or races ---

func TestRehearsal12607_Req6_CleanShutdownZeroGoroutineLeaks(t *testing.T) {
	// Settle any transient goroutines from earlier tests.
	runtime.GC()
	time.Sleep(50 * time.Millisecond)
	baseline := runtime.NumGoroutine()

	deps := newRehearsalDeps(t)
	baseProv := newRehearsalProvider()
	barrier := make(chan struct{}) // intentionally never closed; ctx cancellation must unblock!
	baseProv.holdRef("msg-leak-1", barrier)

	cfg := DefaultConfig()
	cfg.SessionFactory = func(_ string, sc voiceproto.SessionConfig) *voiceproto.Session {
		return voiceproto.NewSession(rehearsalTranscriptProvider{baseProv}, voiceproto.NewSimDispatcher(deps.directory), sc)
	}
	ts, _ := startTestServer(t, deps, cfg)
	conn, _, err := websocket.DefaultDialer.Dial(wsURL(ts), http.Header{"Authorization": []string{"Bearer user:alice"}})
	if err != nil {
		t.Fatalf("Dial: %v", err)
	}

	writeControl(t, conn, voiceproto.SessionHelloMessage{
		V: voiceproto.ProtocolVersion, Type: voiceproto.TypeSessionHello,
		ClientKind: voiceproto.ClientKindWeb, Audio: voiceproto.DefaultAudioFormat(),
	})
	_ = readControl(t, conn).(voiceproto.SessionReadyMessage)
	_ = conn.SetReadDeadline(time.Time{})
	ev := startWSCollector(conn)

	deps.registerAndWake(ResolvedReply{
		ReplyID: "rep-leak-1", SenderAgentID: "agent-alpha",
		Incoming: voiceproto.IncomingReply{
			MessageID: "msg-leak-1", Sender: "build-alpha", SenderAgentID: "agent-alpha",
			Project: "alpha", Summary: "Stalled on shutdown.", FrameCount: 2,
		},
	})
	select {
	case <-baseProv.entered:
	case <-time.After(2 * time.Second):
		t.Fatal("never entered barrier")
	}
	deps.registerAndWake(ResolvedReply{
		ReplyID: "rep-leak-2", SenderAgentID: "agent-beta",
		Incoming: voiceproto.IncomingReply{
			MessageID: "msg-leak-2", Sender: "build-beta", SenderAgentID: "agent-beta",
			Project: "alpha", Summary: "Queued on shutdown.", FrameCount: 2,
		},
	})
	waitForPresentedCount(t, deps.replyDiagDeps, 2, 1*time.Second)

	// Close client WS and shut down HTTP test server while synthesis is stalled.
	_ = conn.Close()
	<-ev.done
	ts.Close()

	// Wait for workerWG and monitorWG goroutines to drain back to baseline.
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		runtime.GC()
		if runtime.NumGoroutine() <= baseline {
			t.Logf("clean shutdown verified: goroutines baseline=%d after=%d", baseline, runtime.NumGoroutine())
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatalf("goroutine leak after shutdown: baseline=%d after=%d", baseline, runtime.NumGoroutine())
}
