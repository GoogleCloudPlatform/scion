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

//go:build !no_sqlite

package voice

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/gorilla/websocket"
	"github.com/stretchr/testify/require"

	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/GoogleCloudPlatform/scion/pkg/store/entadapter"
	"github.com/GoogleCloudPlatform/scion/pkg/store/enttest"
	"github.com/GoogleCloudPlatform/scion/pkg/voiceproto"
)

// scriptedUpdatesWiringProvider is an offline scripted voiceproto.Provider
// for real-Hub WebSocket wiring tests. When alteredTranscript is non-empty,
// SynthesizeSpeechWithTranscript returns that altered text so exact transcript
// verification can be proven end-to-end through the real Hub.
type scriptedUpdatesWiringProvider struct {
	*voiceproto.SimProvider
	mu                sync.Mutex
	planFn            func(voiceproto.UtteranceRequest) (voiceproto.ProviderPlan, error)
	alteredTranscript string
	synthCalls        atomic.Int32
}

func newScriptedUpdatesWiringProvider() *scriptedUpdatesWiringProvider {
	return &scriptedUpdatesWiringProvider{
		SimProvider: voiceproto.NewSimProvider(),
	}
}

func (p *scriptedUpdatesWiringProvider) setPlan(fn func(voiceproto.UtteranceRequest) (voiceproto.ProviderPlan, error)) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.planFn = fn
}

func (p *scriptedUpdatesWiringProvider) setAlteredTranscript(text string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.alteredTranscript = text
}

func (p *scriptedUpdatesWiringProvider) PlanUtterance(ctx context.Context, req voiceproto.UtteranceRequest) (voiceproto.ProviderPlan, error) {
	p.mu.Lock()
	fn := p.planFn
	p.mu.Unlock()
	if fn != nil {
		return fn(req)
	}
	return p.SimProvider.PlanUtterance(ctx, req)
}

func (p *scriptedUpdatesWiringProvider) SynthesizeSpeechWithTranscript(ctx context.Context, refID, text string, format voiceproto.AudioFormat, frameCount int) ([][]byte, string, error) {
	p.synthCalls.Add(1)
	if frameCount <= 0 {
		frameCount = 2
	}
	frames, err := p.SynthesizeSpeech(ctx, refID, text, format, frameCount)
	if err != nil {
		return nil, "", err
	}
	p.mu.Lock()
	altered := p.alteredTranscript
	p.mu.Unlock()
	if altered != "" {
		return frames, altered, nil
	}
	return frames, text, nil
}

// hookListUpdatesProactiveStore wraps a real ProactiveStore so tests can
// inject ListUpdates errors, bounded-page-cap incomplete results, or
// mid-lookup revocation hooks without bypassing the production adapter.
type hookListUpdatesProactiveStore struct {
	ProactiveStore
	mu     sync.Mutex
	listFn func(ctx context.Context, ownerUserID string, opts store.VoiceProactiveUpdateListOptions) ([]*store.VoiceProactiveUpdate, error)
}

func (h *hookListUpdatesProactiveStore) ListUpdates(ctx context.Context, ownerUserID string, opts store.VoiceProactiveUpdateListOptions) ([]*store.VoiceProactiveUpdate, error) {
	h.mu.Lock()
	fn := h.listFn
	h.mu.Unlock()
	if fn != nil {
		return fn(ctx, ownerUserID, opts)
	}
	return h.ProactiveStore.ListUpdates(ctx, ownerUserID, opts)
}

type updatesWiringDeps struct {
	*fakeDeps
	mu             sync.Mutex
	pendingReplies []ResolvedReply
	dispatches     int
	ackPlayedCalls int
	ackRecords     []string
}

func newUpdatesWiringDeps(pending ...ResolvedReply) *updatesWiringDeps {
	return &updatesWiringDeps{
		fakeDeps:       newFakeDeps(),
		pendingReplies: pending,
	}
}

func (d *updatesWiringDeps) ListPendingReplies(_ context.Context, _ AuthSnapshot) ([]ResolvedReply, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	out := make([]ResolvedReply, len(d.pendingReplies))
	copy(out, d.pendingReplies)
	return out, nil
}

func (d *updatesWiringDeps) DispatchDelegate(_ context.Context, _ AuthSnapshot, req voiceproto.DispatchRequest) (voiceproto.DispatchReceipt, error) {
	d.mu.Lock()
	d.dispatches++
	d.mu.Unlock()
	return voiceproto.DispatchReceipt{RequestID: req.RequestID, Outcome: voiceproto.ToolOutcomeDenied, Reason: "offline test"}, nil
}

func (d *updatesWiringDeps) AckPendingReply(_ context.Context, _ AuthSnapshot, messageID, state, _ string) error {
	d.mu.Lock()
	d.ackRecords = append(d.ackRecords, messageID+":"+state)
	if state == "played" {
		d.ackPlayedCalls++
	}
	d.mu.Unlock()
	return nil
}

func (d *updatesWiringDeps) stats() (dispatches, ackPlayed int) {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.dispatches, d.ackPlayedCalls
}

type hubUpdatesWiringHarness struct {
	t           *testing.T
	ownerID     string
	projectID   string
	convID      string
	agentBuildA string
	agentBuildB string
	now         time.Time
	deps        *updatesWiringDeps
	prov        *scriptedUpdatesWiringProvider
	ps          *hookListUpdatesProactiveStore
	realPS      *entadapter.VoiceProactiveStore
	conn        *websocket.Conn
	sess        *voiceproto.Session
	epoch       uint64
	turnSeq     int
	secretRe    []string
}

func newHubUpdatesWiringHarness(t *testing.T, pending []ResolvedReply, verifyFn func(context.Context, AuthSnapshot, *store.VoiceProactiveUpdate) (SourceAccessResult, error)) *hubUpdatesWiringHarness {
	t.Helper()
	ownerID := uuid.NewString()
	projectID := uuid.NewString()
	convID := uuid.NewString()
	agentBuildA := uuid.NewString()
	agentBuildB := uuid.NewString()
	now := time.Date(2026, 12, 29, 1, 0, 0, 0, time.UTC)

	// Normalize placeholder agent IDs and CreatedAt in restored pending replies
	// so handler.go routes them through DeliverInitialBacklog.
	for i := range pending {
		if pending[i].SenderAgentID == "agent-builda" {
			pending[i].SenderAgentID = agentBuildA
			pending[i].Incoming.SenderAgentID = agentBuildA
		}
		if pending[i].Incoming.CreatedAt.IsZero() {
			pending[i].Incoming.CreatedAt = now.Add(-5 * time.Minute)
		}
	}

	client := enttest.NewClient(t)
	realPS := entadapter.NewVoiceProactiveStore(client)
	wrappedPS := &hookListUpdatesProactiveStore{ProactiveStore: realPS}
	deps := newUpdatesWiringDeps(pending...)
	prov := newScriptedUpdatesWiringProvider()
	disp := voiceproto.NewSimDispatcher(nil)

	var sessMu sync.Mutex
	var liveSess *voiceproto.Session

	cfg := DefaultConfig()
	cfg.ProviderMode = ProviderModeGemini
	cfg.Clock = func() time.Time { return now }
	cfg.ProactiveStore = wrappedPS
	cfg.ProactiveUpdatesEnabled = func() bool { return true }
	if verifyFn == nil {
		verifyFn = func(_ context.Context, _ AuthSnapshot, _ *store.VoiceProactiveUpdate) (SourceAccessResult, error) {
			return SourceAccessResult{Allowed: true}, nil
		}
	}
	cfg.VerifyProactiveSourceAccess = verifyFn
	cfg.SessionFactory = func(_ string, sc voiceproto.SessionConfig) *voiceproto.Session {
		s := voiceproto.NewSession(prov, disp, sc)
		sessMu.Lock()
		liveSess = s
		sessMu.Unlock()
		return s
	}

	ts, _ := startTestServer(t, deps, cfg)
	dialer := websocket.Dialer{Subprotocols: []string{SubprotocolV1Ext}}
	conn, _, err := dialer.Dial(wsURL(ts), http.Header{"Authorization": []string{"Bearer user:" + ownerID}})
	require.NoError(t, err)
	t.Cleanup(func() { _ = conn.Close() })

	writeControl(t, conn, voiceproto.SessionHelloMessage{
		V:              voiceproto.ProtocolVersion,
		Type:           voiceproto.TypeSessionHello,
		ClientKind:     voiceproto.ClientKindWeb,
		Audio:          voiceproto.DefaultAudioFormat(),
		InstallationID: "vi_test_1",
		DeviceID:       "vd_test_1",
		Capabilities: []string{
			voiceproto.CapabilityPlayRetryV1,
			voiceproto.CapabilityProactive,
			voiceproto.CapabilityDirectAnswers,
			voiceproto.CapabilityCatchupRecapV1,
		},
	})
	readyMsg := readControl(t, conn)
	ready, ok := readyMsg.(voiceproto.SessionReadyMessage)
	require.True(t, ok, "expected session.ready, got %T", readyMsg)
	require.Contains(t, ready.Capabilities, voiceproto.CapabilityProactive, "proactive capability must be negotiated")

	// Mark client active with on-device mic so local speech outcomes emit
	// captions and (when allowed) audio frames.
	writeControl(t, conn, voiceproto.ActivityUpdateMessage{
		V:        voiceproto.ProtocolVersion,
		Type:     voiceproto.TypeActivityUpdate,
		Epoch:    ready.Epoch,
		Presence: voiceproto.PresenceActive,
		MicState: voiceproto.MicStateOnDevice,
	})

	// Drain initial restored-reply card frames if any were seeded.
	if len(pending) > 0 {
		seenCards := 0
		for seenCards < len(pending) {
			_ = conn.SetReadDeadline(time.Now().Add(3 * time.Second))
			mt, data, rerr := conn.ReadMessage()
			require.NoError(t, rerr)
			if mt != websocket.TextMessage {
				continue
			}
			m, uerr := voiceproto.UnmarshalMessage(data)
			require.NoError(t, uerr)
			if _, isCard := m.(voiceproto.ReplyCardMessage); isCard {
				seenCards++
			}
		}
	}

	sessMu.Lock()
	sess := liveSess
	sessMu.Unlock()
	require.NotNil(t, sess)

	return &hubUpdatesWiringHarness{
		t:           t,
		ownerID:     ownerID,
		projectID:   projectID,
		convID:      convID,
		agentBuildA: agentBuildA,
		agentBuildB: agentBuildB,
		now:         now,
		deps:        deps,
		prov:        prov,
		ps:          wrappedPS,
		realPS:      realPS,
		conn:        conn,
		sess:        sess,
		epoch:       ready.Epoch,
	}
}

func (h *hubUpdatesWiringHarness) seedUpdate(senderSlug, status, summary string) {
	h.t.Helper()
	senderID := h.agentBuildA
	if senderSlug == "BuildB" {
		senderID = h.agentBuildB
	}
	updID := uuid.NewString()
	msgID := uuid.NewString()
	u := makeCountTestUpdate(h.ownerID, updID, msgID, senderID, senderSlug, status, 0, h.now)
	u.ProjectID = h.projectID
	u.SourceConversationID = h.convID
	u.Summary = summary
	_, err := h.realPS.CreateUpdate(context.Background(), u)
	require.NoError(h.t, err)
	h.secretRe = append(h.secretRe, summary)
}

type wsTurnCapture struct {
	captions       []voiceproto.CaptionUpdateMessage
	playbackStarts []voiceproto.PlaybackStartMessage
	binaryFrames   int
	allMessages    []voiceproto.Message
}

func (h *hubUpdatesWiringHarness) runInertTurn(plan voiceproto.ProviderPlan) wsTurnCapture {
	h.t.Helper()
	h.turnSeq++
	uid := fmt.Sprintf("u_wiring_%d", h.turnSeq)
	streamID := uint32(h.turnSeq)

	h.prov.setPlan(func(voiceproto.UtteranceRequest) (voiceproto.ProviderPlan, error) {
		return plan, nil
	})

	writeControl(h.t, h.conn, voiceproto.InputStartMessage{
		V:           voiceproto.ProtocolVersion,
		Type:        voiceproto.TypeInputStart,
		Epoch:       h.epoch,
		UtteranceID: uid,
		StreamID:    streamID,
		Trigger:     voiceproto.TriggerPTT,
		Audio:       voiceproto.DefaultAudioFormat(),
	})
	writeControl(h.t, h.conn, voiceproto.InputEndMessage{
		V:           voiceproto.ProtocolVersion,
		Type:        voiceproto.TypeInputEnd,
		Epoch:       h.epoch,
		UtteranceID: uid,
		StreamID:    streamID,
		Disposition: voiceproto.InputDispositionCommit,
		Reason:      voiceproto.InputEndRelease,
	})

	var cap wsTurnCapture
	deadline := time.Now().Add(250 * time.Millisecond)
	for time.Now().Before(deadline) {
		_ = h.conn.SetReadDeadline(deadline)
		mt, data, err := h.conn.ReadMessage()
		if err != nil {
			break
		}
		if mt == websocket.BinaryMessage {
			cap.binaryFrames++
			continue
		}
		m, uerr := voiceproto.UnmarshalMessage(data)
		if uerr != nil {
			continue
		}
		cap.allMessages = append(cap.allMessages, m)
		switch msg := m.(type) {
		case voiceproto.CaptionUpdateMessage:
			if msg.Speaker == voiceproto.CaptionSpeakerAssistant {
				cap.captions = append(cap.captions, msg)
			}
		case voiceproto.PlaybackStartMessage:
			cap.playbackStarts = append(cap.playbackStarts, msg)
		}
	}
	return cap
}

func (h *hubUpdatesWiringHarness) runTurn(plan voiceproto.ProviderPlan, expectBinaryAudio bool) wsTurnCapture {
	h.t.Helper()
	h.turnSeq++
	uid := fmt.Sprintf("u_wiring_%d", h.turnSeq)
	streamID := uint32(h.turnSeq)

	h.prov.setPlan(func(voiceproto.UtteranceRequest) (voiceproto.ProviderPlan, error) {
		return plan, nil
	})

	writeControl(h.t, h.conn, voiceproto.InputStartMessage{
		V:           voiceproto.ProtocolVersion,
		Type:        voiceproto.TypeInputStart,
		Epoch:       h.epoch,
		UtteranceID: uid,
		StreamID:    streamID,
		Trigger:     voiceproto.TriggerPTT,
		Audio:       voiceproto.DefaultAudioFormat(),
	})
	writeControl(h.t, h.conn, voiceproto.InputEndMessage{
		V:           voiceproto.ProtocolVersion,
		Type:        voiceproto.TypeInputEnd,
		Epoch:       h.epoch,
		UtteranceID: uid,
		StreamID:    streamID,
		Disposition: voiceproto.InputDispositionCommit,
		Reason:      voiceproto.InputEndRelease,
	})

	var capRes wsTurnCapture
	deadline := time.Now().Add(4 * time.Second)
	for {
		if time.Now().After(deadline) {
			h.t.Fatalf("timed out waiting for turn %s output; got %d captions, %d playback starts, %d binary frames",
				uid, len(capRes.captions), len(capRes.playbackStarts), capRes.binaryFrames)
		}
		// Short read deadline once we have seen the terminal frame so we also
		// catch any unexpected trailing audio/caption frames.
		readWait := 2 * time.Second
		if !expectBinaryAudio && len(capRes.captions) >= 2 {
			readWait = 120 * time.Millisecond
		}
		_ = h.conn.SetReadDeadline(time.Now().Add(readWait))
		mt, data, err := h.conn.ReadMessage()
		if err != nil {
			if ne, ok := err.(interface{ Timeout() bool }); ok && ne.Timeout() {
				if !expectBinaryAudio && len(capRes.captions) > 0 {
					break
				}
			}
			h.t.Fatalf("ReadMessage during turn %s: %v", uid, err)
		}
		if mt == websocket.BinaryMessage {
			capRes.binaryFrames++
			continue
		}
		if mt != websocket.TextMessage {
			continue
		}
		msg, err := voiceproto.UnmarshalMessage(data)
		require.NoError(h.t, err)
		capRes.allMessages = append(capRes.allMessages, msg)
		switch m := msg.(type) {
		case voiceproto.CaptionUpdateMessage:
			if m.Speaker == voiceproto.CaptionSpeakerAssistant {
				capRes.captions = append(capRes.captions, m)
			}
		case voiceproto.PlaybackStartMessage:
			capRes.playbackStarts = append(capRes.playbackStarts, m)
		case voiceproto.PlaybackEndMessage:
			if expectBinaryAudio && len(capRes.captions) > 0 {
				return capRes
			}
		}
	}
	return capRes
}

func (h *hubUpdatesWiringHarness) assertZeroSideEffects(capRes wsTurnCapture, replySecrets []string, replyIDs ...string) {
	h.t.Helper()
	dispatches, ackPlayed := h.deps.stats()
	require.Zero(h.t, dispatches, "must never dispatch messages")
	require.Zero(h.t, ackPlayed, "must never grant played credit")
	require.False(h.t, h.sess.HasActiveInput(), "mic must not auto-start")

	for _, c := range capRes.captions {
		require.NotContains(h.t, c.Text, "Play", "caption must not promise Play: %q", c.Text)
		for _, sec := range h.secretRe {
			require.NotContains(h.t, c.Text, sec, "caption disclosed proactive update summary")
		}
		for _, sec := range replySecrets {
			require.NotContains(h.t, c.Text, sec, "caption disclosed pending reply body")
		}
	}
	for _, ps := range capRes.playbackStarts {
		require.NotEqual(h.t, voiceproto.PlaybackKindReply, ps.Kind, "must not start reply playback")
	}
	for _, id := range replyIDs {
		rec, ok := h.sess.Reply(id)
		require.True(h.t, ok, "restored reply %q must remain in session", id)
		require.False(h.t, rec.Completed, "restored reply %q must not be marked Completed", id)
		require.False(h.t, rec.Dismissed, "restored reply %q must not be marked Dismissed", id)
		require.NotEqual(h.t, voiceproto.CardPlaybackPlaying, rec.PlaybackState, "restored reply %q must not be playing", id)
	}
}

func TestUnreadUpdatesCounterFor_AdapterPreservesIncompleteAndErrorDistinctFromZero(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 12, 29, 1, 0, 0, 0, time.UTC)
	ownerID := "alice"

	require.Nil(t, unreadUpdatesCounterFor(nil))

	t.Run("confirmed_zero", func(t *testing.T) {
		ps := &fakeCountProactiveStore{}
		tr := NewHubProactiveTriager(HubProactiveTriagerConfig{
			Store:    ps,
			UserID:   ownerID,
			Snapshot: func() AuthSnapshot { return AuthSnapshot{UserID: ownerID} },
			VerifyAccess: func(context.Context, AuthSnapshot, *store.VoiceProactiveUpdate) (SourceAccessResult, error) {
				return SourceAccessResult{Allowed: true}, nil
			},
			Clock: func() time.Time { return now },
		})
		res, err := unreadUpdatesCounterFor(tr)(ctx)
		require.NoError(t, err)
		require.Equal(t, voiceproto.UnreadUpdatesCount{Count: 0, Complete: true}, res)
	})

	t.Run("incomplete_page_cap_zero_and_nonzero_distinct_from_confirmed_zero", func(t *testing.T) {
		// 2 full pages of 2 seen rows (0 unread) hitting maxPages=2 -> Count=0, Complete=false.
		rows := make([]*store.VoiceProactiveUpdate, 4)
		seenAt := now.Add(-time.Minute)
		for i := range rows {
			r := makeCountTestUpdate(ownerID, fmt.Sprintf("u%d", i+1), fmt.Sprintf("m%d", i+1), "agent-a", "BuildA", store.VoiceProactiveStatusCatchUp, int64(i+1), now)
			r.SeenAt = &seenAt
			rows[i] = r
		}
		ps := &fakeCountProactiveStore{rows: rows}
		tr := NewHubProactiveTriager(HubProactiveTriagerConfig{
			Store:    ps,
			UserID:   ownerID,
			Snapshot: func() AuthSnapshot { return AuthSnapshot{UserID: ownerID} },
			VerifyAccess: func(context.Context, AuthSnapshot, *store.VoiceProactiveUpdate) (SourceAccessResult, error) {
				return SourceAccessResult{Allowed: true}, nil
			},
			Clock:          func() time.Time { return now },
			CountPageLimit: 2,
			CountMaxPages:  2,
		})
		res, err := unreadUpdatesCounterFor(tr)(ctx)
		require.NoError(t, err)
		require.Equal(t, voiceproto.UnreadUpdatesCount{Count: 0, Complete: false}, res)

		// Now mark first row unread -> Count=1, Complete=false.
		rows[0].SeenAt = nil
		res2, err := unreadUpdatesCounterFor(tr)(ctx)
		require.NoError(t, err)
		require.Equal(t, voiceproto.UnreadUpdatesCount{Count: 1, Complete: false}, res2)
	})

	t.Run("incomplete_mid_lookup_auth_snapshot_change", func(t *testing.T) {
		u1 := makeCountTestUpdate(ownerID, "u1", "m1", "agent-a", "BuildA", store.VoiceProactiveStatusCatchUp, 1, now)
		ps := &fakeCountProactiveStore{rows: []*store.VoiceProactiveUpdate{u1}}
		var gen atomic.Int64
		gen.Store(1)
		tr := NewHubProactiveTriager(HubProactiveTriagerConfig{
			Store:  ps,
			UserID: ownerID,
			Snapshot: func() AuthSnapshot {
				return AuthSnapshot{UserID: ownerID, HasSessionGeneration: true, SessionGeneration: gen.Load()}
			},
			VerifyAccess: func(context.Context, AuthSnapshot, *store.VoiceProactiveUpdate) (SourceAccessResult, error) {
				gen.Store(2)
				return SourceAccessResult{Allowed: true}, nil
			},
			Clock: func() time.Time { return now },
		})
		res, err := unreadUpdatesCounterFor(tr)(ctx)
		require.NoError(t, err)
		require.Equal(t, voiceproto.UnreadUpdatesCount{Count: 0, Complete: false}, res)
	})

	t.Run("store_error_returns_error_not_zero", func(t *testing.T) {
		ps := &fakeCountProactiveStore{
			listFn: func(context.Context, string, store.VoiceProactiveUpdateListOptions) ([]*store.VoiceProactiveUpdate, error) {
				return nil, errors.New("db unavailable")
			},
		}
		tr := NewHubProactiveTriager(HubProactiveTriagerConfig{
			Store:    ps,
			UserID:   ownerID,
			Snapshot: func() AuthSnapshot { return AuthSnapshot{UserID: ownerID} },
			VerifyAccess: func(context.Context, AuthSnapshot, *store.VoiceProactiveUpdate) (SourceAccessResult, error) {
				return SourceAccessResult{Allowed: true}, nil
			},
			Clock: func() time.Time { return now },
		})
		res, err := unreadUpdatesCounterFor(tr)(ctx)
		require.Error(t, err)
		require.Equal(t, voiceproto.UnreadUpdatesCount{Count: 0, Complete: false}, res)
	})
}

func TestHandler_UpdatesRouting_MixedSource_BuildAAndBuildBUpdatesPlusRestoredBuildAReply(t *testing.T) {
	const replySecret = "BUILDA_RESTORED_REPLY_SECRET_TOKEN"
	pending := []ResolvedReply{{
		Incoming: voiceproto.IncomingReply{
			MessageID:     "rep-builda-1",
			Sender:        "BuildA",
			SenderAgentID: "agent-builda",
			Project:       "Atlas",
			Summary:       replySecret,
			FrameCount:    2,
		},
		SenderAgentID: "agent-builda",
	}}
	h := newHubUpdatesWiringHarness(t, pending, nil)
	h.seedUpdate("BuildA", store.VoiceProactiveStatusCatchUp, "SECRET_BUILDA_UPDATE_CARD")
	h.seedUpdate("BuildB", store.VoiceProactiveStatusCardOnly, "SECRET_BUILDB_UPDATE_CARD")

	// Turn 1: first verified explicit Updates nav.
	cap1 := h.runTurn(voiceproto.ProviderPlan{
		PendingReplyCall: &voiceproto.PendingReplyCall{
			ProviderToolCallID: "call_nav_1",
			Intent:             voiceproto.SpokenPlayIntent{Kind: voiceproto.SpokenPlayUpdatesNav},
		},
		Evidence: &voiceproto.InputEvidence{Final: true, Text: "read pending updates", Source: "input_transcription"},
	}, true)
	require.Len(t, cap1.captions, 1)
	require.Equal(t, "You have two unread updates. Open Updates to choose a card.", cap1.captions[0].Text)
	require.Equal(t, voiceproto.DirectOutcomeLimitation, cap1.captions[0].OutcomeKind)
	require.Greater(t, cap1.binaryFrames, 0)
	h.assertZeroSideEffects(cap1, []string{replySecret}, "rep-builda-1")

	// Turn 2: repeated verified explicit Updates nav.
	cap2 := h.runTurn(voiceproto.ProviderPlan{
		PendingReplyCall: &voiceproto.PendingReplyCall{
			ProviderToolCallID: "call_nav_2",
			Intent:             voiceproto.SpokenPlayIntent{Kind: voiceproto.SpokenPlayUpdatesNav},
		},
		Evidence: &voiceproto.InputEvidence{Final: true, Text: "any updates?", Source: "input_transcription"},
	}, true)
	require.Len(t, cap2.captions, 1)
	require.Equal(t, "You have two unread updates. Open Updates to choose a card.", cap2.captions[0].Text)
	require.Equal(t, voiceproto.DirectOutcomeLimitation, cap2.captions[0].OutcomeKind)
	h.assertZeroSideEffects(cap2, []string{replySecret}, "rep-builda-1")

	// Turn 3: uncorroborated audio-only list must clarify instead of naming
	// BuildA's restored reply; forged unverified play_pending fails closed.
	capList := h.runTurn(voiceproto.ProviderPlan{
		PendingReplyCall: &voiceproto.PendingReplyCall{
			ProviderToolCallID: "call_ambig_list",
			Intent:             voiceproto.SpokenPlayIntent{Kind: voiceproto.SpokenPlayList},
		},
	}, true)
	require.Len(t, capList.captions, 1)
	require.Equal(t, "Do you mean Updates or replies in Requests?", capList.captions[0].Text)
	require.Equal(t, voiceproto.DirectOutcomeClarification, capList.captions[0].OutcomeKind)
	require.NotContains(t, capList.captions[0].Text, "BuildA")
	h.assertZeroSideEffects(capList, []string{replySecret}, "rep-builda-1")

	capPlay := h.runInertTurn(voiceproto.ProviderPlan{
		PendingReplyCall: &voiceproto.PendingReplyCall{
			ProviderToolCallID: "call_ambig_play_pending",
			Intent:             voiceproto.SpokenPlayIntent{Kind: voiceproto.SpokenPlayPending},
		},
	})
	require.Empty(t, capPlay.captions)
	require.Zero(t, capPlay.binaryFrames)
	h.assertZeroSideEffects(capPlay, []string{replySecret}, "rep-builda-1")
}

func TestHandler_UpdatesRouting_MixedSource_TwoBuildBUpdatesPlusRestoredBuildAReply(t *testing.T) {
	const replySecret = "BUILDA_REPLY_SECRET_SCENARIO_B"
	pending := []ResolvedReply{{
		Incoming: voiceproto.IncomingReply{
			MessageID:     "rep-builda-2",
			Sender:        "BuildA",
			SenderAgentID: "agent-builda",
			Project:       "Atlas",
			Summary:       replySecret,
			FrameCount:    2,
		},
		SenderAgentID: "agent-builda",
	}}
	h := newHubUpdatesWiringHarness(t, pending, nil)
	// Two distinct unread Updates from the exact same sender BuildB.
	h.seedUpdate("BuildB", store.VoiceProactiveStatusCatchUp, "SECRET_BUILDB_UPDATE_ONE")
	h.seedUpdate("BuildB", store.VoiceProactiveStatusPending, "SECRET_BUILDB_UPDATE_TWO")

	// First and repeated verified Updates nav turns must both report "two unread updates".
	for _, utterance := range []string{"read pending updates", "check my updates"} {
		capN := h.runTurn(voiceproto.ProviderPlan{
			PendingReplyCall: &voiceproto.PendingReplyCall{
				ProviderToolCallID: "call_same_sender",
				Intent:             voiceproto.SpokenPlayIntent{Kind: voiceproto.SpokenPlayUpdatesNav},
			},
			Evidence: &voiceproto.InputEvidence{Final: true, Text: utterance, Source: "input_transcription"},
		}, true)
		require.Len(t, capN.captions, 1)
		require.Equal(t, "You have two unread updates. Open Updates to choose a card.", capN.captions[0].Text)
		require.Equal(t, voiceproto.DirectOutcomeLimitation, capN.captions[0].OutcomeKind)
		h.assertZeroSideEffects(capN, []string{replySecret}, "rep-builda-2")
	}

	// Uncorroborated list clarifies without naming BuildA; forged play_pending fails closed.
	capC := h.runTurn(voiceproto.ProviderPlan{
		PendingReplyCall: &voiceproto.PendingReplyCall{
			ProviderToolCallID: "call_same_sender_list",
			Intent:             voiceproto.SpokenPlayIntent{Kind: voiceproto.SpokenPlayList},
		},
	}, true)
	require.Len(t, capC.captions, 1)
	require.Equal(t, "Do you mean Updates or replies in Requests?", capC.captions[0].Text)
	require.Equal(t, voiceproto.DirectOutcomeClarification, capC.captions[0].OutcomeKind)
	h.assertZeroSideEffects(capC, []string{replySecret}, "rep-builda-2")

	capForged := h.runInertTurn(voiceproto.ProviderPlan{
		PendingReplyCall: &voiceproto.PendingReplyCall{
			ProviderToolCallID: "call_same_sender_play",
			Intent:             voiceproto.SpokenPlayIntent{Kind: voiceproto.SpokenPlayPending},
		},
	})
	require.Empty(t, capForged.captions)
	require.Zero(t, capForged.binaryFrames)
	h.assertZeroSideEffects(capForged, []string{replySecret}, "rep-builda-2")
}

func TestHandler_UpdatesRouting_IncompleteAndErrorNeverInferZeroThroughHub(t *testing.T) {
	const replySecret = "BUILDA_REPLY_SECRET_UNKNOWN_COUNT"
	makePending := func() []ResolvedReply {
		return []ResolvedReply{{
			Incoming: voiceproto.IncomingReply{
				MessageID:     "rep-builda-unk",
				Sender:        "BuildA",
				SenderAgentID: "agent-builda",
				Project:       "Atlas",
				Summary:       replySecret,
				FrameCount:    2,
			},
			SenderAgentID: "agent-builda",
		}}
	}

	t.Run("store_error", func(t *testing.T) {
		h := newHubUpdatesWiringHarness(t, makePending(), nil)
		h.ps.mu.Lock()
		h.ps.listFn = func(context.Context, string, store.VoiceProactiveUpdateListOptions) ([]*store.VoiceProactiveUpdate, error) {
			return nil, errors.New("proactive store offline")
		}
		h.ps.mu.Unlock()

		capNav := h.runTurn(voiceproto.ProviderPlan{
			PendingReplyCall: &voiceproto.PendingReplyCall{
				ProviderToolCallID: "call_err_nav",
				Intent:             voiceproto.SpokenPlayIntent{Kind: voiceproto.SpokenPlayUpdatesNav},
			},
			Evidence: &voiceproto.InputEvidence{Final: true, Text: "read pending updates", Source: "input_transcription"},
		}, true)
		require.Len(t, capNav.captions, 1)
		require.Equal(t, "Open Updates to choose a card.", capNav.captions[0].Text)
		require.Equal(t, voiceproto.DirectOutcomeLimitation, capNav.captions[0].OutcomeKind)
		require.NotContains(t, strings.ToLower(capNav.captions[0].Text), "no unread")
		h.assertZeroSideEffects(capNav, []string{replySecret}, "rep-builda-unk")

		capAmb := h.runTurn(voiceproto.ProviderPlan{
			PendingReplyCall: &voiceproto.PendingReplyCall{
				ProviderToolCallID: "call_err_amb",
				Intent:             voiceproto.SpokenPlayIntent{Kind: voiceproto.SpokenPlayList},
			},
		}, true)
		require.Len(t, capAmb.captions, 1)
		require.Equal(t, "Do you mean Updates or replies in Requests?", capAmb.captions[0].Text)
		require.Equal(t, voiceproto.DirectOutcomeClarification, capAmb.captions[0].OutcomeKind)
		h.assertZeroSideEffects(capAmb, []string{replySecret}, "rep-builda-unk")
	})

	t.Run("incomplete_page_cap", func(t *testing.T) {
		h := newHubUpdatesWiringHarness(t, makePending(), nil)
		// Return full pages of defaultUnreadCountPageLimit seen rows until
		// CountUnreadUpdates hits defaultUnreadCountMaxPages -> (0, false, nil).
		seenAt := h.now.Add(-time.Minute)
		h.ps.mu.Lock()
		h.ps.listFn = func(_ context.Context, owner string, opts store.VoiceProactiveUpdateListOptions) ([]*store.VoiceProactiveUpdate, error) {
			limit := opts.Limit
			if limit <= 0 {
				limit = defaultUnreadCountPageLimit
			}
			out := make([]*store.VoiceProactiveUpdate, limit)
			for i := 0; i < limit; i++ {
				seq := opts.Cursor + int64(i) + 1
				row := makeCountTestUpdate(owner, fmt.Sprintf("u-%d", seq), fmt.Sprintf("m-%d", seq), "agent-buildb", "BuildB", store.VoiceProactiveStatusCatchUp, seq, h.now)
				row.SeenAt = &seenAt
				out[i] = row
			}
			return out, nil
		}
		h.ps.mu.Unlock()

		capNav := h.runTurn(voiceproto.ProviderPlan{
			PendingReplyCall: &voiceproto.PendingReplyCall{
				ProviderToolCallID: "call_inc_nav",
				Intent:             voiceproto.SpokenPlayIntent{Kind: voiceproto.SpokenPlayUpdatesNav},
			},
			Evidence: &voiceproto.InputEvidence{Final: true, Text: "read pending updates", Source: "input_transcription"},
		}, true)
		require.Len(t, capNav.captions, 1)
		require.Equal(t, "Open Updates to choose a card.", capNav.captions[0].Text)
		require.Equal(t, voiceproto.DirectOutcomeLimitation, capNav.captions[0].OutcomeKind)
		require.NotContains(t, strings.ToLower(capNav.captions[0].Text), "no unread")
		h.assertZeroSideEffects(capNav, []string{replySecret}, "rep-builda-unk")

		capAmb := h.runTurn(voiceproto.ProviderPlan{
			PendingReplyCall: &voiceproto.PendingReplyCall{
				ProviderToolCallID: "call_inc_amb",
				Intent:             voiceproto.SpokenPlayIntent{Kind: voiceproto.SpokenPlayList},
			},
		}, true)
		require.Len(t, capAmb.captions, 1)
		require.Equal(t, "Do you mean Updates or replies in Requests?", capAmb.captions[0].Text)
		require.Equal(t, voiceproto.DirectOutcomeClarification, capAmb.captions[0].OutcomeKind)
		h.assertZeroSideEffects(capAmb, []string{replySecret}, "rep-builda-unk")
	})

	t.Run("confirmed_zero", func(t *testing.T) {
		h := newHubUpdatesWiringHarness(t, nil, nil)
		capNav := h.runTurn(voiceproto.ProviderPlan{
			PendingReplyCall: &voiceproto.PendingReplyCall{
				ProviderToolCallID: "call_zero_nav",
				Intent:             voiceproto.SpokenPlayIntent{Kind: voiceproto.SpokenPlayUpdatesNav},
			},
			Evidence: &voiceproto.InputEvidence{Final: true, Text: "read pending updates", Source: "input_transcription"},
		}, true)
		require.Len(t, capNav.captions, 1)
		require.Equal(t, "You have no unread updates.", capNav.captions[0].Text)
		require.Equal(t, voiceproto.DirectOutcomeLimitation, capNav.captions[0].OutcomeKind)
		h.assertZeroSideEffects(capNav, nil)
	})
}

func TestHandler_UpdatesRouting_AlteredSpokenNumberBlockedByExactVerify(t *testing.T) {
	h := newHubUpdatesWiringHarness(t, nil, nil)
	h.seedUpdate("BuildA", store.VoiceProactiveStatusCatchUp, "SECRET_UPDATE_A")
	h.seedUpdate("BuildB", store.VoiceProactiveStatusCardOnly, "SECRET_UPDATE_B")
	h.prov.setAlteredTranscript("You have five unread updates. Open Updates to choose a card.")

	capRes := h.runTurn(voiceproto.ProviderPlan{
		PendingReplyCall: &voiceproto.PendingReplyCall{
			ProviderToolCallID: "call_altered_num",
			Intent:             voiceproto.SpokenPlayIntent{Kind: voiceproto.SpokenPlayUpdatesNav},
		},
		Evidence: &voiceproto.InputEvidence{Final: true, Text: "read pending updates", Source: "input_transcription"},
	}, false)

	require.Greater(t, h.prov.synthCalls.Load(), int32(0), "SynthesizeSpeechWithTranscript must be invoked")
	require.Zero(t, capRes.binaryFrames, "altered-number audio must never be released")
	require.Empty(t, capRes.playbackStarts, "altered-number playback must never start")
	require.Len(t, capRes.captions, 2)
	require.Equal(t, "You have two unread updates. Open Updates to choose a card.", capRes.captions[0].Text)
	require.Equal(t, voiceproto.DirectOutcomeLimitation, capRes.captions[0].OutcomeKind)
	require.Equal(t, voiceproto.AudioUnavailableText, capRes.captions[1].Text)
	h.assertZeroSideEffects(capRes, nil)
}

func TestHandler_UpdatesRouting_AccessReverifiedAfterUnlockedLookup(t *testing.T) {
	const replySecret = "REVOKED_DURING_LOOKUP_SECRET"
	for _, kind := range []voiceproto.SpokenPlayIntentKind{voiceproto.SpokenPlayList, voiceproto.SpokenPlayPending} {
		name := "list"
		if kind == voiceproto.SpokenPlayPending {
			name = "play_pending"
		}
		t.Run(name, func(t *testing.T) {
			var allowed atomic.Bool
			allowed.Store(true)
			pending := []ResolvedReply{{
				Incoming: voiceproto.IncomingReply{
					MessageID:     "rep-revoked-1",
					Sender:        "BuildA",
					SenderAgentID: "agent-builda",
					Project:       "Atlas",
					Summary:       replySecret,
					FrameCount:    2,
				},
				SenderAgentID: "agent-builda",
			}}
			h := newHubUpdatesWiringHarness(t, pending, nil)
			h.deps.mu.Lock()
			h.deps.replyAccess = func(senderAgentID string) bool {
				return senderAgentID == h.agentBuildA && allowed.Load()
			}
			h.deps.mu.Unlock()

			// While Session.mu is unlocked inside CountUnreadUpdates -> ListUpdates,
			// revoke BuildA's reply access before returning confirmed 0 Updates.
			h.ps.mu.Lock()
			h.ps.listFn = func(ctx context.Context, owner string, opts store.VoiceProactiveUpdateListOptions) ([]*store.VoiceProactiveUpdate, error) {
				allowed.Store(false)
				return h.realPS.ListUpdates(ctx, owner, opts)
			}
			h.ps.mu.Unlock()

			plan := voiceproto.ProviderPlan{
				PendingReplyCall: &voiceproto.PendingReplyCall{
					ProviderToolCallID: "call_revoked_" + name,
					Intent:             voiceproto.SpokenPlayIntent{Kind: kind},
				},
			}
			var capRes wsTurnCapture
			if kind == voiceproto.SpokenPlayPending {
				capRes = h.runInertTurn(plan)
				require.Empty(t, capRes.captions)
				require.Zero(t, capRes.binaryFrames)
			} else {
				capRes = h.runTurn(plan, true)
				require.Len(t, capRes.captions, 1)
				require.Equal(t, "You have no pending replies.", capRes.captions[0].Text)
				require.NotContains(t, capRes.captions[0].Text, "BuildA")
			}
			h.assertZeroSideEffects(capRes, []string{replySecret}, "rep-revoked-1")
		})
	}
}

func (h *hubUpdatesWiringHarness) runTurnExpectingReplyPlayback(plan voiceproto.ProviderPlan, wantMessageID string) wsTurnCapture {
	h.t.Helper()
	h.turnSeq++
	uid := fmt.Sprintf("u_wiring_%d", h.turnSeq)
	streamID := uint32(h.turnSeq)

	h.prov.setPlan(func(voiceproto.UtteranceRequest) (voiceproto.ProviderPlan, error) {
		return plan, nil
	})

	writeControl(h.t, h.conn, voiceproto.InputStartMessage{
		V:           voiceproto.ProtocolVersion,
		Type:        voiceproto.TypeInputStart,
		Epoch:       h.epoch,
		UtteranceID: uid,
		StreamID:    streamID,
		Trigger:     voiceproto.TriggerPTT,
		Audio:       voiceproto.DefaultAudioFormat(),
	})
	writeControl(h.t, h.conn, voiceproto.InputEndMessage{
		V:           voiceproto.ProtocolVersion,
		Type:        voiceproto.TypeInputEnd,
		Epoch:       h.epoch,
		UtteranceID: uid,
		StreamID:    streamID,
		Disposition: voiceproto.InputDispositionCommit,
		Reason:      voiceproto.InputEndRelease,
	})

	var capRes wsTurnCapture
	deadline := time.Now().Add(4 * time.Second)
	for {
		if time.Now().After(deadline) {
			h.t.Fatalf("timed out waiting for reply playback %q on turn %s; got %d playback starts, %d binary frames",
				wantMessageID, uid, len(capRes.playbackStarts), capRes.binaryFrames)
		}
		_ = h.conn.SetReadDeadline(time.Now().Add(2 * time.Second))
		mt, data, err := h.conn.ReadMessage()
		require.NoError(h.t, err, "ReadMessage during reply playback turn %s", uid)
		if mt == websocket.BinaryMessage {
			capRes.binaryFrames++
			continue
		}
		if mt != websocket.TextMessage {
			continue
		}
		msg, err := voiceproto.UnmarshalMessage(data)
		require.NoError(h.t, err)
		capRes.allMessages = append(capRes.allMessages, msg)
		switch m := msg.(type) {
		case voiceproto.CaptionUpdateMessage:
			if m.Speaker == voiceproto.CaptionSpeakerAssistant {
				capRes.captions = append(capRes.captions, m)
			}
		case voiceproto.PlaybackStartMessage:
			capRes.playbackStarts = append(capRes.playbackStarts, m)
		case voiceproto.PlaybackEndMessage:
			for _, ps := range capRes.playbackStarts {
				if ps.Kind != voiceproto.PlaybackKindReply {
					continue
				}
				for _, id := range ps.MessageIDs {
					if id == wantMessageID {
						return capRes
					}
				}
			}
		}
	}
}

func TestHandler_UpdatesRouting_SubjectChangeFencesPriorReplySelection(t *testing.T) {
	const replySecret = "BUILDA_RESTORED_REPLY_SECRET_FENCED"

	modes := []struct {
		name      string
		intervene func() voiceproto.ProviderPlan
		wantMid   string
		wantKind  voiceproto.DirectOutcomeKind
	}{
		{
			name: "updates_nav",
			intervene: func() voiceproto.ProviderPlan {
				return voiceproto.ProviderPlan{
					PendingReplyCall: &voiceproto.PendingReplyCall{
						ProviderToolCallID: "call_fence_nav",
						Intent:             voiceproto.SpokenPlayIntent{Kind: voiceproto.SpokenPlayUpdatesNav},
					},
					Evidence: &voiceproto.InputEvidence{Final: true, Text: "read pending updates", Source: "input_transcription"},
				}
			},
			wantMid:  "You have two unread updates. Open Updates to choose a card.",
			wantKind: voiceproto.DirectOutcomeLimitation,
		},
		{
			name: "competing_source_clarification",
			intervene: func() voiceproto.ProviderPlan {
				return voiceproto.ProviderPlan{
					PendingReplyCall: &voiceproto.PendingReplyCall{
						ProviderToolCallID: "call_fence_competing",
						Intent:             voiceproto.SpokenPlayIntent{Kind: voiceproto.SpokenPlayList},
					},
				}
			},
			wantMid:  "Do you mean Updates or replies in Requests?",
			wantKind: voiceproto.DirectOutcomeClarification,
		},
	}

	followUps := []struct {
		name   string
		text   string
		intent voiceproto.SpokenPlayIntent
	}{
		{
			name:   "play_it",
			text:   "play it",
			intent: voiceproto.SpokenPlayIntent{Kind: voiceproto.SpokenPlayIt},
		},
		{
			name:   "play_first_one",
			text:   "play the first one",
			intent: voiceproto.SpokenPlayIntent{Kind: voiceproto.SpokenPlayOrdinal, Ordinal: 1},
		},
	}

	for _, mode := range modes {
		for _, followUp := range followUps {
			t.Run(mode.name+"/"+followUp.name, func(t *testing.T) {
				pending := []ResolvedReply{{
					Incoming: voiceproto.IncomingReply{
						MessageID:     "rep-builda-fenced",
						Sender:        "BuildA",
						SenderAgentID: "agent-builda",
						Project:       "Atlas",
						Summary:       replySecret,
						FrameCount:    2,
					},
					SenderAgentID: "agent-builda",
				}}
				h := newHubUpdatesWiringHarness(t, pending, nil)
				h.seedUpdate("BuildA", store.VoiceProactiveStatusCatchUp, "SECRET_FENCED_UPDATE_A")
				h.seedUpdate("BuildB", store.VoiceProactiveStatusCardOnly, "SECRET_FENCED_UPDATE_B")

				// Turn 1: explicit verified reply list populates spokenPresented with rep-builda-fenced.
				capList := h.runTurn(voiceproto.ProviderPlan{
					PendingReplyCall: &voiceproto.PendingReplyCall{
						ProviderToolCallID: "call_list_1",
						Intent:             voiceproto.SpokenPlayIntent{Kind: voiceproto.SpokenPlayList},
					},
					Evidence: &voiceproto.InputEvidence{Final: true, Text: "any replies?", Source: "input_transcription"},
				}, true)
				require.Len(t, capList.captions, 1)
				require.Equal(t, "You still have one reply from BuildA waiting. Say 'play it' to hear it.", capList.captions[0].Text)
				h.assertZeroSideEffects(capList, []string{replySecret}, "rep-builda-fenced")

				// Turn 2: subject changes via Updates nav or competing-source clarification, fencing spokenPresented.
				capMid := h.runTurn(mode.intervene(), true)
				require.Len(t, capMid.captions, 1)
				require.Equal(t, mode.wantMid, capMid.captions[0].Text)
				require.Equal(t, mode.wantKind, capMid.captions[0].OutcomeKind)
				h.assertZeroSideEffects(capMid, []string{replySecret}, "rep-builda-fenced")

				// Turn 3: ambiguous follow-up must clarify without naming or playing BuildA.
				capFollow := h.runTurn(voiceproto.ProviderPlan{
					PendingReplyCall: &voiceproto.PendingReplyCall{
						ProviderToolCallID: "call_followup_" + followUp.name,
						Intent:             followUp.intent,
					},
					Evidence: &voiceproto.InputEvidence{Final: true, Text: followUp.text, Source: "input_transcription"},
				}, true)
				require.Len(t, capFollow.captions, 1)
				require.Equal(t, "Do you mean Updates or replies in Requests?", capFollow.captions[0].Text)
				require.Equal(t, voiceproto.DirectOutcomeClarification, capFollow.captions[0].OutcomeKind)
				require.NotContains(t, capFollow.captions[0].Text, "BuildA")
				h.assertZeroSideEffects(capFollow, []string{replySecret}, "rep-builda-fenced")

				// Turn 4 & 5: pending reply card is preserved and an explicit fresh
				// reply list followed by "play it" plays it through the Hub queue.
				capFreshList := h.runTurn(voiceproto.ProviderPlan{
					PendingReplyCall: &voiceproto.PendingReplyCall{
						ProviderToolCallID: "call_list_fresh",
						Intent:             voiceproto.SpokenPlayIntent{Kind: voiceproto.SpokenPlayList},
					},
					Evidence: &voiceproto.InputEvidence{Final: true, Text: "any replies?", Source: "input_transcription"},
				}, true)
				require.Len(t, capFreshList.captions, 1)
				require.Equal(t, "You still have one reply from BuildA waiting. Say 'play it' to hear it.", capFreshList.captions[0].Text)
				h.assertZeroSideEffects(capFreshList, []string{replySecret}, "rep-builda-fenced")

				capPlay := h.runTurnExpectingReplyPlayback(voiceproto.ProviderPlan{
					PendingReplyCall: &voiceproto.PendingReplyCall{
						ProviderToolCallID: "call_play_fresh",
						Intent:             voiceproto.SpokenPlayIntent{Kind: voiceproto.SpokenPlayIt},
					},
					Evidence: &voiceproto.InputEvidence{Final: true, Text: "play it", Source: "input_transcription"},
				}, "rep-builda-fenced")
				require.Greater(t, capPlay.binaryFrames, 0)
				dispatches, _ := h.deps.stats()
				require.Zero(t, dispatches, "must never dispatch messages")
			})
		}
	}
}
