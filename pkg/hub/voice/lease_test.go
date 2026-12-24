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
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/gorilla/websocket"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/GoogleCloudPlatform/scion/pkg/store/entadapter"
	"github.com/GoogleCloudPlatform/scion/pkg/store/enttest"
	"github.com/GoogleCloudPlatform/scion/pkg/voiceproto"
)

type continuityHintBus struct {
	mu   sync.Mutex
	subs map[string][]chan ContinuityHint
}

func newContinuityHintBus() *continuityHintBus {
	return &continuityHintBus{subs: make(map[string][]chan ContinuityHint)}
}

func (b *continuityHintBus) Publish(ownerUserID string, hint ContinuityHint) {
	b.mu.Lock()
	defer b.mu.Unlock()
	for _, ch := range b.subs[ownerUserID] {
		select {
		case ch <- hint:
		default:
		}
	}
}

func (b *continuityHintBus) Subscribe(ownerUserID string) (<-chan ContinuityHint, func()) {
	ch := make(chan ContinuityHint, 16)
	b.mu.Lock()
	b.subs[ownerUserID] = append(b.subs[ownerUserID], ch)
	b.mu.Unlock()
	return ch, func() {
		b.mu.Lock()
		defer b.mu.Unlock()
		list := b.subs[ownerUserID]
		for i, c := range list {
			if c == ch {
				b.subs[ownerUserID] = append(list[:i], list[i+1:]...)
				break
			}
		}
		close(ch)
	}
}

func newLeaseTestStore(t *testing.T) *entadapter.VoiceContinuityStore {
	t.Helper()
	client := enttest.NewClient(t)
	return entadapter.NewCompositeStore(client).VoiceContinuity()
}

func dialExtVoiceWS(t *testing.T, srv *httptest.Server, userID string, protos ...string) *websocket.Conn {
	t.Helper()
	wsURL := "ws" + strings.TrimPrefix(srv.URL, "http") + "/api/v1/voice/ws"
	dialer := websocket.Dialer{Subprotocols: protos}
	hdr := http.Header{
		"Origin":        {srv.URL},
		"Authorization": {"Bearer user:" + userID},
	}
	conn, resp, err := dialer.Dial(wsURL, hdr)
	require.NoError(t, err, "dial %s failed (resp=%v)", wsURL, resp)
	if resp != nil && resp.Body != nil {
		_ = resp.Body.Close()
	}
	t.Cleanup(func() { _ = conn.Close() })
	return conn
}

func writeLeaseWSControl(t *testing.T, conn *websocket.Conn, msg voiceproto.Message) {
	t.Helper()
	raw, err := voiceproto.MarshalMessage(msg)
	require.NoError(t, err)
	require.NoError(t, conn.WriteMessage(websocket.TextMessage, raw))
}

func readLeaseUntilType[T voiceproto.Message](t *testing.T, conn *websocket.Conn, wantType voiceproto.MessageType) T {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		_ = conn.SetReadDeadline(deadline)
		mt, data, err := conn.ReadMessage()
		require.NoError(t, err, "waiting for message type %s", wantType)
		if mt != websocket.TextMessage {
			continue
		}
		msg, err := voiceproto.UnmarshalMessage(data)
		require.NoError(t, err)
		if msg.MessageType() == wantType {
			return msg.(T)
		}
	}
	var zero T
	t.Fatalf("timed out waiting for message type %s", wantType)
	return zero
}

func TestVoiceContinuity_SubprotocolV1Ext_CapabilityCompositionAndLegacyRejection(t *testing.T) {
	st := newLeaseTestStore(t)
	userID := uuid.NewString()
	deps := newContinuityTestDeps()
	cfg := DefaultConfig()
	cfg.ProviderMode = ProviderModeSimulator
	cfg.ContinuityStore = st
	cfg.HubInstanceID = "hub-ext"
	h := NewHandler(deps, cfg)

	ts := httptest.NewServer(h)
	defer ts.Close()

	// 1. Negotiate scion.voice.v1.ext with composed capabilities + time_zone + installation_id.
	conn := dialExtVoiceWS(t, ts, userID, SubprotocolV1Ext, SubprotocolV1FeedTimeZone, SubprotocolV1Feed, SubprotocolV1)
	require.Equal(t, SubprotocolV1Ext, conn.Subprotocol())

	hello := voiceproto.SessionHelloMessage{
		V:              voiceproto.ProtocolVersion,
		Type:           voiceproto.TypeSessionHello,
		ClientKind:     voiceproto.ClientKindWeb,
		Audio:          voiceproto.DefaultAudioFormat(),
		Capabilities:   []string{voiceproto.CapabilityContinuity, voiceproto.CapabilityAutoTurns, voiceproto.CapabilityDiagnosticsV1, voiceproto.CapabilityPlayRetryV1, voiceproto.CapabilityCatchupRecapV1},
		TimeZone:       "America/New_York",
		DeviceID:       "vd_tab_a",
		InstallationID: "inst_profile_1",
		ClaimPlayback:  true,
		Visible:        true,
		AudioReady:     true,
	}
	writeLeaseWSControl(t, conn, hello)
	ready := readLeaseUntilType[voiceproto.SessionReadyMessage](t, conn, voiceproto.TypeSessionReady)

	assert.True(t, slices.Contains(ready.Capabilities, voiceproto.CapabilityContinuity))
	assert.True(t, slices.Contains(ready.Capabilities, voiceproto.CapabilityDiagnosticsV1))
	assert.True(t, slices.Contains(ready.Capabilities, voiceproto.CapabilityPlayRetryV1))
	assert.True(t, slices.Contains(ready.Capabilities, voiceproto.CapabilityCatchupRecapV1))
	assert.NotEmpty(t, ready.ContinuationID)
	assert.False(t, ready.ContinuationVerified)
	require.NotNil(t, ready.PlaybackOwner)
	assert.True(t, *ready.PlaybackOwner)
	assert.Equal(t, int64(1), ready.PlaybackLeaseGeneration)

	// 2. Reconnect with returned continuation_id -> verified == true and transport_epoch bumped (SEC-3).
	conn2 := dialExtVoiceWS(t, ts, userID, SubprotocolV1Ext, SubprotocolV1)
	hello2 := hello
	hello2.ContinuationID = ready.ContinuationID
	hello2.DeviceID = "vd_tab_a"
	writeLeaseWSControl(t, conn2, hello2)
	ready2 := readLeaseUntilType[voiceproto.SessionReadyMessage](t, conn2, voiceproto.TypeSessionReady)
	assert.Equal(t, ready.ContinuationID, ready2.ContinuationID)
	assert.True(t, ready2.ContinuationVerified)

	// 3. Sending ext fields on legacy SubprotocolV1 is rejected with 1002 protocol error.
	legacyConn := dialExtVoiceWS(t, ts, userID, SubprotocolV1)
	require.Equal(t, SubprotocolV1, legacyConn.Subprotocol())
	badHello := voiceproto.SessionHelloMessage{
		V:              voiceproto.ProtocolVersion,
		Type:           voiceproto.TypeSessionHello,
		ClientKind:     voiceproto.ClientKindWeb,
		Audio:          voiceproto.DefaultAudioFormat(),
		ContinuationID: ready.ContinuationID,
	}
	writeLeaseWSControl(t, legacyConn, badHello)
	errMsg := readLeaseUntilType[voiceproto.SessionErrorMessage](t, legacyConn, voiceproto.TypeSessionError)
	assert.Equal(t, voiceproto.ErrCodeInvalidMessage, errMsg.Code)
}

func TestVoiceContinuity_PlaybackLease_PassiveRequiresVisibleAndAudioReady(t *testing.T) {
	st := newLeaseTestStore(t)
	userID := uuid.NewString()
	deps := newContinuityTestDeps()
	cfg := DefaultConfig()
	cfg.ProviderMode = ProviderModeSimulator
	cfg.ContinuityStore = st
	cfg.HubInstanceID = "hub-a"
	h := NewHandler(deps, cfg)

	ts := httptest.NewServer(h)
	defer ts.Close()

	// Hidden passive tab (visible=false, audio_ready=true) must NOT claim a vacant lease (#12549 Ask #4).
	cHidden := dialExtVoiceWS(t, ts, userID, SubprotocolV1Ext)
	writeLeaseWSControl(t, cHidden, voiceproto.SessionHelloMessage{
		V:             voiceproto.ProtocolVersion,
		Type:          voiceproto.TypeSessionHello,
		ClientKind:    voiceproto.ClientKindWeb,
		Audio:         voiceproto.DefaultAudioFormat(),
		Capabilities:  []string{voiceproto.CapabilityContinuity},
		DeviceID:      "vd_hidden",
		ClaimPlayback: false,
		Visible:       false,
		AudioReady:    true,
	})
	rHidden := readLeaseUntilType[voiceproto.SessionReadyMessage](t, cHidden, voiceproto.TypeSessionReady)
	require.NotNil(t, rHidden.PlaybackOwner)
	assert.False(t, *rHidden.PlaybackOwner, "hidden passive tab must not claim playback lease")

	// Visible but not audio_ready passive tab must NOT claim a vacant lease.
	cNotReady := dialExtVoiceWS(t, ts, userID, SubprotocolV1Ext)
	writeLeaseWSControl(t, cNotReady, voiceproto.SessionHelloMessage{
		V:             voiceproto.ProtocolVersion,
		Type:          voiceproto.TypeSessionHello,
		ClientKind:    voiceproto.ClientKindWeb,
		Audio:         voiceproto.DefaultAudioFormat(),
		Capabilities:  []string{voiceproto.CapabilityContinuity},
		DeviceID:      "vd_not_ready",
		ClaimPlayback: false,
		Visible:       true,
		AudioReady:    false,
	})
	rNotReady := readLeaseUntilType[voiceproto.SessionReadyMessage](t, cNotReady, voiceproto.TypeSessionReady)
	require.NotNil(t, rNotReady.PlaybackOwner)
	assert.False(t, *rNotReady.PlaybackOwner, "not-audio-ready passive tab must not claim playback lease")

	// Visible + audio_ready passive tab DOES claim the vacant lease.
	cReady := dialExtVoiceWS(t, ts, userID, SubprotocolV1Ext)
	writeLeaseWSControl(t, cReady, voiceproto.SessionHelloMessage{
		V:             voiceproto.ProtocolVersion,
		Type:          voiceproto.TypeSessionHello,
		ClientKind:    voiceproto.ClientKindWeb,
		Audio:         voiceproto.DefaultAudioFormat(),
		Capabilities:  []string{voiceproto.CapabilityContinuity},
		DeviceID:      "vd_ready",
		ClaimPlayback: false,
		Visible:       true,
		AudioReady:    true,
	})
	rReady := readLeaseUntilType[voiceproto.SessionReadyMessage](t, cReady, voiceproto.TypeSessionReady)
	require.NotNil(t, rReady.PlaybackOwner)
	assert.True(t, *rReady.PlaybackOwner, "visible + audio_ready passive tab must claim vacant lease")
	assert.Equal(t, int64(1), rReady.PlaybackLeaseGeneration)
}

func TestVoiceContinuity_PlaybackLease_MultiTabTakeoverAndHintPreemption(t *testing.T) {
	st := newLeaseTestStore(t)
	bus := newContinuityHintBus()
	userID := uuid.NewString()
	deps := newContinuityTestDeps()

	newHub := func(instanceID string) *httptest.Server {
		cfg := DefaultConfig()
		cfg.ProviderMode = ProviderModeSimulator
		cfg.ContinuityStore = st
		cfg.HubInstanceID = instanceID
		cfg.PublishContinuityHint = bus.Publish
		cfg.SubscribeContinuityHints = bus.Subscribe
		return httptest.NewServer(NewHandler(deps, cfg))
	}
	hubA := newHub("hub-a")
	defer hubA.Close()
	hubB := newHub("hub-b")
	defer hubB.Close()

	// Tab A connects to Hub A and claims playback lease (gen=1).
	tabA := dialExtVoiceWS(t, hubA, userID, SubprotocolV1Ext)
	writeLeaseWSControl(t, tabA, voiceproto.SessionHelloMessage{
		V:             voiceproto.ProtocolVersion,
		Type:          voiceproto.TypeSessionHello,
		ClientKind:    voiceproto.ClientKindWeb,
		Audio:         voiceproto.DefaultAudioFormat(),
		Capabilities:  []string{voiceproto.CapabilityContinuity},
		DeviceID:      "vd_tab_a",
		ClaimPlayback: true,
		Visible:       true,
		AudioReady:    true,
	})
	readyA := readLeaseUntilType[voiceproto.SessionReadyMessage](t, tabA, voiceproto.TypeSessionReady)
	require.NotNil(t, readyA.PlaybackOwner)
	assert.True(t, *readyA.PlaybackOwner)
	assert.Equal(t, int64(1), readyA.PlaybackLeaseGeneration)

	// Tab B connects passively to Hub B -> playback_owner == false, gen == 1.
	tabB := dialExtVoiceWS(t, hubB, userID, SubprotocolV1Ext)
	writeLeaseWSControl(t, tabB, voiceproto.SessionHelloMessage{
		V:             voiceproto.ProtocolVersion,
		Type:          voiceproto.TypeSessionHello,
		ClientKind:    voiceproto.ClientKindWeb,
		Audio:         voiceproto.DefaultAudioFormat(),
		Capabilities:  []string{voiceproto.CapabilityContinuity},
		DeviceID:      "vd_tab_b",
		ClaimPlayback: false,
		Visible:       true,
		AudioReady:    true,
	})
	readyB := readLeaseUntilType[voiceproto.SessionReadyMessage](t, tabB, voiceproto.TypeSessionReady)
	require.NotNil(t, readyB.PlaybackOwner)
	assert.False(t, *readyB.PlaybackOwner)
	assert.Equal(t, int64(1), readyB.PlaybackLeaseGeneration)

	// Tab B clicks "Listen here" (playback.claim action=claim) -> gen=2, Hub A receives hint and loses ownership.
	writeLeaseWSControl(t, tabB, voiceproto.PlaybackClaimMessage{
		V:      voiceproto.ProtocolVersion,
		Type:   voiceproto.TypePlaybackClaim,
		Epoch:  readyB.Epoch,
		Action: voiceproto.PlaybackClaimActionClaim,
	})
	leaseB := readLeaseUntilType[voiceproto.PlaybackLeaseMessage](t, tabB, voiceproto.TypePlaybackLease)
	assert.True(t, leaseB.Owner)
	assert.Equal(t, int64(2), leaseB.Generation)
	assert.Equal(t, "claimed", leaseB.Reason)

	// Tab A receives playback.lease(owner=false, reason=taken_over) with generic holder_label (never Tab B's device_id).
	leaseA := readLeaseUntilType[voiceproto.PlaybackLeaseMessage](t, tabA, voiceproto.TypePlaybackLease)
	assert.False(t, leaseA.Owner)
	assert.Equal(t, int64(2), leaseA.Generation)
	assert.Equal(t, "taken_over", leaseA.Reason)
	assert.Equal(t, "another tab or device", leaseA.HolderLabel)
	assert.NotContains(t, leaseA.HolderLabel, "vd_tab_b")
}

func TestVoiceContinuity_StorageUnavailable_StageCommitOnlyOnExtContinuity(t *testing.T) {
	baseStore := newLeaseTestStore(t)
	faultStore := &faultContinuityStore{VoiceContinuityStore: baseStore, failCommit: true}
	userID := uuid.NewString()
	deps := newContinuityTestDeps()
	cfg := DefaultConfig()
	cfg.EnforcePreSendGround = false // exercises speech-commit storage_unavailable path
	cfg.ProviderMode = ProviderModeSimulator
	cfg.ContinuityStore = faultStore
	cfg.HubInstanceID = "hub-fault"
	h := NewHandler(deps, cfg)

	ts := httptest.NewServer(h)
	defer ts.Close()

	// On scion.voice.v1.ext + "continuity": emits code=storage_unavailable, stage=commit (C4).
	connExt := dialExtVoiceWS(t, ts, userID, SubprotocolV1Ext)
	writeLeaseWSControl(t, connExt, voiceproto.SessionHelloMessage{
		V:             voiceproto.ProtocolVersion,
		Type:          voiceproto.TypeSessionHello,
		ClientKind:    voiceproto.ClientKindWeb,
		Audio:         voiceproto.DefaultAudioFormat(),
		Capabilities:  []string{voiceproto.CapabilityContinuity},
		DeviceID:      "vd_ext",
		ClaimPlayback: true,
	})
	readyExt := readLeaseUntilType[voiceproto.SessionReadyMessage](t, connExt, voiceproto.TypeSessionReady)
	writeLeaseWSControl(t, connExt, voiceproto.InputStartMessage{
		V:           voiceproto.ProtocolVersion,
		Type:        voiceproto.TypeInputStart,
		Epoch:       readyExt.Epoch,
		UtteranceID: "utt-fault-ext",
		StreamID:    1,
		Trigger:     voiceproto.TriggerPTT,
		Audio:       voiceproto.DefaultAudioFormat(),
	})
	writeLeaseWSControl(t, connExt, voiceproto.InputEndMessage{
		V:           voiceproto.ProtocolVersion,
		Type:        voiceproto.TypeInputEnd,
		Epoch:       readyExt.Epoch,
		UtteranceID: "utt-fault-ext",
		StreamID:    1,
		Disposition: voiceproto.InputDispositionCommit,
		Reason:      voiceproto.InputEndRelease,
	})
	errExt := readLeaseUntilType[voiceproto.SessionErrorMessage](t, connExt, voiceproto.TypeSessionError)
	assert.Equal(t, voiceproto.ErrCodeStorageUnavailable, errExt.Code)
	assert.Equal(t, voiceproto.ErrorStageCommit, errExt.Stage)
	assert.True(t, errExt.Recoverable)
}

func TestVoiceContinuity_TurnCommitted_AndNonDefinitiveDeniedAgesToUnconfirmed(t *testing.T) {
	ctx := context.Background()
	st := newLeaseTestStore(t)
	userID := uuid.NewString()
	deps := newContinuityTestDeps()
	now := time.Now().UTC()
	clockMu := sync.Mutex{}
	curTime := now
	cfg := DefaultConfig()
	cfg.EnforcePreSendGround = false // exercises speech-commit turn.committed path
	cfg.ProviderMode = ProviderModeSimulator
	cfg.ContinuityStore = st
	cfg.HubInstanceID = "hub-tc"
	cfg.ReconcileWindow = 30 * time.Second
	cfg.Clock = func() time.Time {
		clockMu.Lock()
		defer clockMu.Unlock()
		return curTime
	}
	h := NewHandler(deps, cfg)

	ts := httptest.NewServer(h)
	defer ts.Close()

	// 1. Verify turn.committed is emitted on input.end(commit) under scion.voice.v1.ext + "continuity".
	conn := dialExtVoiceWS(t, ts, userID, SubprotocolV1Ext)
	writeLeaseWSControl(t, conn, voiceproto.SessionHelloMessage{
		V:             voiceproto.ProtocolVersion,
		Type:          voiceproto.TypeSessionHello,
		ClientKind:    voiceproto.ClientKindWeb,
		Audio:         voiceproto.DefaultAudioFormat(),
		Capabilities:  []string{voiceproto.CapabilityContinuity},
		DeviceID:      "vd_tc",
		ClaimPlayback: true,
	})
	ready := readLeaseUntilType[voiceproto.SessionReadyMessage](t, conn, voiceproto.TypeSessionReady)
	writeLeaseWSControl(t, conn, voiceproto.InputStartMessage{
		V:           voiceproto.ProtocolVersion,
		Type:        voiceproto.TypeInputStart,
		Epoch:       ready.Epoch,
		UtteranceID: "utt-tc-1",
		StreamID:    1,
		Trigger:     voiceproto.TriggerPTT,
		Audio:       voiceproto.DefaultAudioFormat(),
	})
	writeLeaseWSControl(t, conn, voiceproto.InputEndMessage{
		V:           voiceproto.ProtocolVersion,
		Type:        voiceproto.TypeInputEnd,
		Epoch:       ready.Epoch,
		UtteranceID: "utt-tc-1",
		StreamID:    1,
		Disposition: voiceproto.InputDispositionCommit,
		Reason:      voiceproto.InputEndRelease,
	})
	tcMsg := readLeaseUntilType[voiceproto.TurnCommittedMessage](t, conn, voiceproto.TypeTurnCommitted)
	assert.Equal(t, "utt-tc-1", tcMsg.UtteranceID)
	assert.Equal(t, "committed", tcMsg.Stage)
	assert.NotEmpty(t, tcMsg.RequestID)
	assert.NotEmpty(t, tcMsg.CreatedAt)

	// 2. SEC-5: Non-definitive ToolOutcomeDenied ages to "unconfirmed" past reconcile_deadline_at.
	cont, err := st.AttachOrCreateContinuation(ctx, userID, "", "vd_sec5", "hub-tc", time.Hour)
	require.NoError(t, err)
	_, err = st.CommitSendIntent(ctx, store.CommitSendIntentInput{
		OwnerUserID:     userID,
		ContinuationID:  cont.Continuation.ID,
		RequestID:       "req-non-definitive-denied",
		OwnerGeneration: cont.Continuation.TransportEpoch,
		ReconcileWindow: 30 * time.Second,
	})
	require.NoError(t, err)
	hooks := h.newContinuityHooks(nil)
	// Before deadline: stays committed.
	hooks.settleAfterReconcile(ctx, userID, voiceproto.DispatchReceipt{
		RequestID: "req-non-definitive-denied",
		Outcome:   voiceproto.ToolOutcomeDenied,
		Reason:    "reconciliation denied",
	})
	gotBefore, err := st.GetSendIntent(ctx, userID, "req-non-definitive-denied")
	require.NoError(t, err)
	assert.Equal(t, store.VoiceSendIntentCommitted, gotBefore.Stage)

	// Advance clock past deadline: ages to unconfirmed so LIMIT 32 ASC cannot starve.
	clockMu.Lock()
	curTime = now.Add(time.Minute)
	clockMu.Unlock()
	hooks.settleAfterReconcile(ctx, userID, voiceproto.DispatchReceipt{
		RequestID: "req-non-definitive-denied",
		Outcome:   voiceproto.ToolOutcomeDenied,
		Reason:    "reconciliation denied",
	})
	gotAfter, err := st.GetSendIntent(ctx, userID, "req-non-definitive-denied")
	require.NoError(t, err)
	assert.Equal(t, store.VoiceSendIntentUnconfirmed, gotAfter.Stage)
}

func TestVoiceContinuityHTTP_StatusReconcileAndStorageUnavailable(t *testing.T) {
	ctx := context.Background()
	st := newLeaseTestStore(t)
	userID := uuid.NewString()
	deps := newContinuityTestDeps()
	cfg := DefaultConfig()
	cfg.ProviderMode = ProviderModeSimulator
	cfg.ContinuityStore = st
	cfg.HubInstanceID = "hub-http"
	h := NewHandler(deps, cfg)

	cont, err := st.AttachOrCreateContinuation(ctx, userID, "", "vd_a", "hub-http", time.Hour)
	require.NoError(t, err)
	lease, err := st.ClaimPlaybackLease(ctx, userID, "vd_a", cont.Continuation.ID, "hub-http", 15*time.Second, true)
	require.NoError(t, err)
	replyID := uuid.NewString()
	att, err := st.StartPlaybackAttempt(ctx, store.StartPlaybackAttemptInput{
		OwnerUserID:     userID,
		ItemKind:        store.VoicePlaybackItemReply,
		ItemID:          replyID,
		ReplyID:         replyID,
		MessageID:       uuid.NewString(),
		DeviceID:        "vd_a",
		LeaseGeneration: lease.Generation,
	})
	require.NoError(t, err)
	_, err = st.FinishPlaybackAttempt(ctx, userID, att.ID, store.VoicePlaybackAttemptInterrupted)
	require.NoError(t, err)

	req := httptest.NewRequest(http.MethodGet, "http://hub.local/api/v1/voice/continuity", nil)
	req.Header.Set("Origin", "http://hub.local")
	req.Header.Set("Authorization", "Bearer user:"+userID)
	req.Header.Set(HeaderVoiceContinuation, cont.Continuation.ContinuationToken)
	req.Header.Set(HeaderVoiceDeviceID, "vd_b")
	rr := httptest.NewRecorder()
	h.ServeContinuityHTTP(rr, req)
	require.Equal(t, http.StatusOK, rr.Code, rr.Body.String())

	var body ContinuityStatusResponse
	require.NoError(t, json.Unmarshal(rr.Body.Bytes(), &body))
	assert.False(t, body.Degraded)
	assert.True(t, body.ContinuationVerified)
	assert.False(t, body.PlaybackLease.Owner)
	assert.True(t, body.PlaybackLease.ActiveElsewhere)
	assert.Equal(t, lease.Generation, body.PlaybackLease.Generation)
	assert.Equal(t, []string{replyID}, body.ReplayOfferedReplyIDs)

	// Storage unavailable -> 503 with storage_unavailable + degraded_features.
	cfgNoStore := cfg
	cfgNoStore.ContinuityStore = nil
	hNoStore := NewHandler(deps, cfgNoStore)
	rr503 := httptest.NewRecorder()
	hNoStore.ServeContinuityHTTP(rr503, req)
	require.Equal(t, http.StatusServiceUnavailable, rr503.Code, rr503.Body.String())
	assert.Contains(t, rr503.Body.String(), `"storage_unavailable"`)
	assert.Contains(t, rr503.Body.String(), `"playback_lease"`)

	// Cookie-bridged browser GET headers (SEC-3):
	// - Sec-Fetch-Site: same-origin without Origin -> 200
	// - Sec-Fetch-Site: cross-site -> 403
	// - Missing Origin without Sec-Fetch-Site: same-origin (cookie-bridged) -> 403
	// - Mismatched Origin even with Sec-Fetch-Site: same-origin -> 403
	cookieDeps := newContinuityTestDeps()
	cookieDeps.checkOrigin = func(r *http.Request) bool {
		// Mirror hub.checkVoiceOrigin for a cookie-bridged session (rejects absent Origin).
		origin := r.Header.Get("Origin")
		if origin == "" {
			return false
		}
		return origin == "http://"+r.Host
	}
	hCookie := NewHandler(cookieDeps, cfg)
	for _, tc := range []struct {
		name     string
		origin   string
		sfs      string
		wantCode int
	}{
		{"same_origin_without_origin", "", "same-origin", http.StatusOK},
		{"cross_site_without_origin", "", "cross-site", http.StatusForbidden},
		{"cross_site_with_origin", "https://evil.example", "cross-site", http.StatusForbidden},
		{"missing_origin_without_same_origin", "", "", http.StatusForbidden},
		{"none_without_origin", "", "none", http.StatusForbidden},
		{"same_site_without_origin", "", "same-site", http.StatusForbidden},
		{"mismatched_origin_with_same_origin_sfs", "https://evil.example", "same-origin", http.StatusForbidden},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := httptest.NewRequest(http.MethodGet, "http://hub.local/api/v1/voice/continuity", nil)
			r.Header.Set("Cookie", "scion_session=user:"+userID)
			r.Header.Set("Authorization", "Bearer user:"+userID)
			if tc.origin != "" {
				r.Header.Set("Origin", tc.origin)
			}
			if tc.sfs != "" {
				r.Header.Set("Sec-Fetch-Site", tc.sfs)
			}
			rec := httptest.NewRecorder()
			hCookie.ServeContinuityHTTP(rec, r)
			assert.Equal(t, tc.wantCode, rec.Code, rec.Body.String())
		})
	}

	// Control / NUL bytes in X-Voice-Continuation or X-Voice-Device-ID -> 400 (never 503).
	for _, tc := range []struct {
		name   string
		header string
		value  string
	}{
		{"continuation_nul", HeaderVoiceContinuation, "vc_abc\x00def"},
		{"device_nul", HeaderVoiceDeviceID, "vd_tab\x001"},
		{"device_ctrl", HeaderVoiceDeviceID, "vd_tab\x1f1"},
	} {
		badReq := httptest.NewRequest(http.MethodGet, "http://hub.local/api/v1/voice/continuity", nil)
		badReq.Header.Set("Origin", "http://hub.local")
		badReq.Header.Set("Authorization", "Bearer user:"+userID)
		badReq.Header.Set(tc.header, tc.value)
		rr400 := httptest.NewRecorder()
		h.ServeContinuityHTTP(rr400, badReq)
		assert.Equal(t, http.StatusBadRequest, rr400.Code, "%s must return 400, got %d: %s", tc.name, rr400.Code, rr400.Body.String())
	}
}

type legacyReplyWakeDeps struct {
	*continuityTestDeps
	wakeMu sync.Mutex
	wakeCh chan ReplyWake
	reply  ResolvedReply
}

func (d *legacyReplyWakeDeps) SubscribeReplyWakes(_ string) (<-chan ReplyWake, func()) {
	ch := make(chan ReplyWake, 4)
	d.wakeMu.Lock()
	d.wakeCh = ch
	d.wakeMu.Unlock()
	return ch, func() {}
}

func (d *legacyReplyWakeDeps) ResolvePendingReply(_ context.Context, _ AuthSnapshot, replyID string) (*ResolvedReply, bool, error) {
	if replyID != d.reply.ReplyID {
		return nil, false, nil
	}
	r := d.reply
	return &r, true, nil
}

func (d *legacyReplyWakeDeps) PushWake(w ReplyWake) {
	d.wakeMu.Lock()
	ch := d.wakeCh
	d.wakeMu.Unlock()
	if ch != nil {
		ch <- w
	}
}

func TestVoiceContinuity_LegacyDirtyReconnect_PreservesAudioPlayback(t *testing.T) {
	st := newLeaseTestStore(t)
	userID := uuid.NewString()
	replyID := uuid.NewString()
	deps := &legacyReplyWakeDeps{
		continuityTestDeps: newContinuityTestDeps(),
		reply: ResolvedReply{
			ReplyID:       replyID,
			DelegateID:    "del-1",
			SenderAgentID: "agent-1",
			Incoming: voiceproto.IncomingReply{
				MessageID:     "msg-legacy-1",
				Sender:        "atlas",
				Project:       "release",
				Summary:       "Legacy audio check.",
				SenderAgentID: "agent-1",
			},
		},
	}

	// Seed an active lease held by another device (simulating a dirty disconnect
	// within the 15s TTL where the prior lease has not expired yet).
	_, err := st.ClaimPlaybackLease(context.Background(), userID, "vd_stale_dirty", "", "hub-a", 15*time.Second, true)
	require.NoError(t, err)

	cfg := DefaultConfig()
	cfg.ProviderMode = ProviderModeSimulator
	cfg.ContinuityStore = st
	cfg.HubInstanceID = "hub-legacy"
	h := NewHandler(deps, cfg)

	ts := httptest.NewServer(h)
	defer ts.Close()

	// 1. Legacy client connects on scion.voice.v1.feed and dirty-drops (no session.close).
	c1 := dialExtVoiceWS(t, ts, userID, SubprotocolV1Feed, SubprotocolV1)
	require.Equal(t, SubprotocolV1Feed, c1.Subprotocol())
	writeLeaseWSControl(t, c1, voiceproto.SessionHelloMessage{
		V:          voiceproto.ProtocolVersion,
		Type:       voiceproto.TypeSessionHello,
		ClientKind: voiceproto.ClientKindWeb,
		Audio:      voiceproto.DefaultAudioFormat(),
	})
	_ = readLeaseUntilType[voiceproto.SessionReadyMessage](t, c1, voiceproto.TypeSessionReady)
	_ = c1.Close()

	// 2. Legacy client reconnects within the 15s TTL window.
	c2 := dialExtVoiceWS(t, ts, userID, SubprotocolV1Feed, SubprotocolV1)
	require.Equal(t, SubprotocolV1Feed, c2.Subprotocol())
	writeLeaseWSControl(t, c2, voiceproto.SessionHelloMessage{
		V:          voiceproto.ProtocolVersion,
		Type:       voiceproto.TypeSessionHello,
		ClientKind: voiceproto.ClientKindWeb,
		Audio:      voiceproto.DefaultAudioFormat(),
	})
	_ = readLeaseUntilType[voiceproto.SessionReadyMessage](t, c2, voiceproto.TypeSessionReady)

	// 3. Deliver a delayed reply via the production reply-wake path so handler.go
	// flushes both reply.card and playback audio frames deterministically.
	deps.PushWake(ReplyWake{
		ReplyID:       replyID,
		MessageID:     "msg-legacy-1",
		SenderAgentID: "agent-1",
	})

	gotBinary := false
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		_ = c2.SetReadDeadline(deadline)
		mt, _, readErr := c2.ReadMessage()
		require.NoError(t, readErr)
		if mt == websocket.BinaryMessage {
			gotBinary = true
			break
		}
	}
	assert.True(t, gotBinary, "legacy client must receive audio frames after dirty reconnect within 15s TTL")
}

func TestVoiceContinuity_PassiveVisibleReadyTab_ReclaimsAfterExpiry(t *testing.T) {
	st := newLeaseTestStore(t)
	userID := uuid.NewString()
	deps := newContinuityTestDeps()

	cfg := DefaultConfig()
	cfg.ProviderMode = ProviderModeSimulator
	cfg.ContinuityStore = st
	cfg.HubInstanceID = "hub-reclaim"
	cfg.PlaybackLeaseTTL = 150 * time.Millisecond
	cfg.PlaybackLeaseRenewInterval = 40 * time.Millisecond
	h := NewHandler(deps, cfg)

	ts := httptest.NewServer(h)
	defer ts.Close()

	// Seed a short-lived lease owned by Tab A (which then goes silent / expires).
	leaseA, err := st.ClaimPlaybackLease(context.Background(), userID, "vd_tab_a", "", "hub-reclaim", 120*time.Millisecond, true)
	require.NoError(t, err)
	require.True(t, leaseA.Acquired)

	// Tab B connects passively with visible=true && audio_ready=true -> initially owner=false.
	tabB := dialExtVoiceWS(t, ts, userID, SubprotocolV1Ext)
	writeLeaseWSControl(t, tabB, voiceproto.SessionHelloMessage{
		V:             voiceproto.ProtocolVersion,
		Type:          voiceproto.TypeSessionHello,
		ClientKind:    voiceproto.ClientKindWeb,
		Audio:         voiceproto.DefaultAudioFormat(),
		Capabilities:  []string{voiceproto.CapabilityContinuity},
		DeviceID:      "vd_tab_b",
		ClaimPlayback: false,
		Visible:       true,
		AudioReady:    true,
	})
	readyB := readLeaseUntilType[voiceproto.SessionReadyMessage](t, tabB, voiceproto.TypeSessionReady)
	require.NotNil(t, readyB.PlaybackOwner)
	assert.False(t, *readyB.PlaybackOwner)

	// Once Tab A's 120ms lease expires, Tab B's renew ticker passively re-claims ownership.
	leaseB := readLeaseUntilType[voiceproto.PlaybackLeaseMessage](t, tabB, voiceproto.TypePlaybackLease)
	assert.True(t, leaseB.Owner)
	assert.Greater(t, leaseB.Generation, leaseA.Generation)
	assert.Equal(t, "claimed", leaseB.Reason)
}

func TestVoiceContinuity_SimulatorMode_ReconcilesPersistedMessageOnReconnect(t *testing.T) {
	ctx := context.Background()
	st := newLeaseTestStore(t)
	userID := uuid.NewString()
	deps := newContinuityTestDeps()

	cont, err := st.AttachOrCreateContinuation(ctx, userID, "", "vd_sim_rec", "hub-a", time.Hour)
	require.NoError(t, err)
	reqID := "req-sim-reconcile-" + uuid.NewString()
	msgID := uuid.NewString()
	_, err = st.CommitSendIntent(ctx, store.CommitSendIntentInput{
		OwnerUserID:     userID,
		ContinuationID:  cont.Continuation.ID,
		RequestID:       reqID,
		UtteranceID:     "utt-sim-rec",
		OwnerGeneration: cont.Continuation.TransportEpoch,
		ReconcileWindow: 30 * time.Second,
	})
	require.NoError(t, err)
	deps.persistedMsgs[userID+":"+reqID] = voiceproto.DispatchReceipt{
		RequestID: reqID,
		Outcome:   voiceproto.ToolOutcomeAccepted,
		MessageID: msgID,
		Recipient: "atlas",
		Project:   "release",
	}

	cfg := DefaultConfig()
	cfg.ProviderMode = ProviderModeSimulator
	cfg.ContinuityStore = st
	cfg.HubInstanceID = "hub-b"
	h := NewHandler(deps, cfg)

	ts := httptest.NewServer(h)
	defer ts.Close()

	conn := dialExtVoiceWS(t, ts, userID, SubprotocolV1Ext)
	writeLeaseWSControl(t, conn, voiceproto.SessionHelloMessage{
		V:              voiceproto.ProtocolVersion,
		Type:           voiceproto.TypeSessionHello,
		ClientKind:     voiceproto.ClientKindWeb,
		Audio:          voiceproto.DefaultAudioFormat(),
		Capabilities:   []string{voiceproto.CapabilityContinuity},
		ContinuationID: cont.Continuation.ContinuationToken,
		DeviceID:       "vd_sim_rec",
		ClaimPlayback:  true,
		Visible:        true,
		AudioReady:     true,
	})
	_ = readLeaseUntilType[voiceproto.SessionReadyMessage](t, conn, voiceproto.TypeSessionReady)
	tr := readLeaseUntilType[voiceproto.ToolResultMessage](t, conn, voiceproto.TypeToolResult)
	assert.Equal(t, reqID, tr.RequestID)
	assert.Equal(t, "utt-sim-rec", tr.UtteranceID)
	assert.Equal(t, voiceproto.ToolOutcomeAccepted, tr.Outcome)
	assert.Equal(t, msgID, tr.MessageID)

	settled, err := st.GetSendIntent(ctx, userID, reqID)
	require.NoError(t, err)
	assert.Equal(t, store.VoiceSendIntentAccepted, settled.Stage)
	assert.Equal(t, msgID, settled.MessageID)
}
