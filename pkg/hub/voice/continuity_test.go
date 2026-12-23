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
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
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

type continuityTestProvider struct {
	planFn func(req voiceproto.UtteranceRequest) voiceproto.ProviderPlan
}

func (p *continuityTestProvider) PlanUtterance(_ context.Context, req voiceproto.UtteranceRequest) (voiceproto.ProviderPlan, error) {
	if p.planFn != nil {
		return p.planFn(req), nil
	}
	return voiceproto.ProviderPlan{
		ToolCall: &voiceproto.ProviderToolCall{
			ProviderToolCallID: "call_" + req.RequestID,
			TargetHint:         "atlas",
			ProjectHint:        "release",
			Body:               "check status",
		},
	}, nil
}

func (p *continuityTestProvider) RespondToReceipt(_ context.Context, _ string, _ voiceproto.ToolResultMessage) (voiceproto.SpokenResponse, error) {
	return voiceproto.SpokenResponse{Text: "Done."}, nil
}

func (p *continuityTestProvider) SynthesizeSpeech(_ context.Context, _ string, _ string, _ voiceproto.AudioFormat, _ int) ([][]byte, error) {
	return [][]byte{{1, 2, 3, 4}}, nil
}

type continuityTestDeps struct {
	*fakeDeps
	mu             sync.Mutex
	dispatchCalls  atomic.Int32
	reconcileCalls atomic.Int32
	persistedMsgs  map[string]voiceproto.DispatchReceipt
	dispatchFn     func(snap AuthSnapshot, req voiceproto.DispatchRequest) voiceproto.DispatchReceipt
}

func newContinuityTestDeps() *continuityTestDeps {
	return &continuityTestDeps{
		fakeDeps:      newFakeDeps(),
		persistedMsgs: make(map[string]voiceproto.DispatchReceipt),
	}
}

func (d *continuityTestDeps) ResolveDelegateTarget(_ context.Context, _ AuthSnapshot, _ voiceproto.ResolveTargetRequest) (voiceproto.ResolveTargetResult, error) {
	return voiceproto.ResolveTargetResult{
		Outcome:   voiceproto.ResolveOutcomeResolved,
		MatchKind: voiceproto.MatchKindExact,
		Target: &voiceproto.ResolvedTarget{
			AgentID:     uuid.NewString(),
			AgentSlug:   "atlas",
			DisplayName: "Atlas",
			ProjectID:   uuid.NewString(),
			ProjectSlug: "release",
			ProjectName: "Release",
			MatchKind:   voiceproto.MatchKindExact,
			Fingerprint: "fp_atlas",
		},
	}, nil
}

func (d *continuityTestDeps) DispatchDelegate(_ context.Context, snap AuthSnapshot, req voiceproto.DispatchRequest) (voiceproto.DispatchReceipt, error) {
	d.dispatchCalls.Add(1)
	if d.dispatchFn != nil {
		return d.dispatchFn(snap, req), nil
	}
	msgID := uuid.NewString()
	rec := voiceproto.DispatchReceipt{
		RequestID: req.RequestID,
		Outcome:   voiceproto.ToolOutcomeAccepted,
		MessageID: msgID,
		Recipient: "atlas",
		Project:   "release",
	}
	d.mu.Lock()
	d.persistedMsgs[snap.UserID+":"+req.RequestID] = rec
	d.mu.Unlock()
	return rec, nil
}

func (d *continuityTestDeps) ReconcileDelegate(_ context.Context, snap AuthSnapshot, requestID string) (voiceproto.DispatchReceipt, error) {
	d.reconcileCalls.Add(1)
	d.mu.Lock()
	rec, ok := d.persistedMsgs[snap.UserID+":"+requestID]
	d.mu.Unlock()
	if ok {
		return rec, nil
	}
	return voiceproto.DispatchReceipt{
		RequestID: requestID,
		Outcome:   voiceproto.ToolOutcomeUnknown,
		Reason:    "no durable record found for request",
	}, nil
}

type faultContinuityStore struct {
	store.VoiceContinuityStore
	failCommit bool
}

func (f *faultContinuityStore) CommitSendIntent(ctx context.Context, in store.CommitSendIntentInput) (store.VoiceSendIntent, error) {
	if f.failCommit {
		return store.VoiceSendIntent{}, errors.New("simulated database outage")
	}
	return f.VoiceContinuityStore.CommitSendIntent(ctx, in)
}

func newContinuityTestHandler(
	deps Deps,
	contStore ContinuityStore,
	hubInstanceID string,
	userID string,
	prov voiceproto.Provider,
	clock func() time.Time,
	deferSpeechCommit bool,
) *Handler {
	cfg := DefaultConfig()
	cfg.ContinuityStore = contStore
	cfg.HubInstanceID = hubInstanceID
	cfg.ReconcileWindow = 30 * time.Second
	cfg.DeferSpeechCommitIntent = deferSpeechCommit
	if clock != nil {
		cfg.Clock = clock
	}
	var h *Handler
	cfg.SessionFactory = func(sessionID string, sessCfg voiceproto.SessionConfig) *voiceproto.Session {
		snapFn := func() AuthSnapshot {
			return AuthSnapshot{UserID: userID}
		}
		// Bind a fresh continuityState; Handler.serveConn binds it to rec.continuity
		// via attachContinuation on the same handler. For tests that exercise
		// Handler.SessionFactory, hooks use the shared ContinuityStore directly.
		disp := newDelegateDispatcher(deps, snapFn, sessionID).withContinuity(&continuityHooks{
			store:           contStore,
			state:           &continuityState{},
			clock:           cfg.Clock,
			reconcileWindow: cfg.ReconcileWindow,
		})
		return voiceproto.NewSession(prov, disp, sessCfg)
	}
	h = NewHandler(deps, cfg)
	return h
}

func dialContinuityWS(t *testing.T, srv *httptest.Server, userID string) (*websocket.Conn, voiceproto.SessionReadyMessage) {
	t.Helper()
	wsURL := "ws" + strings.TrimPrefix(srv.URL, "http") + "/api/v1/voice/ws"
	hdr := http.Header{
		"Authorization": []string{"Bearer user:" + userID},
	}
	dialer := websocket.Dialer{Subprotocols: []string{SubprotocolV1Feed, SubprotocolV1}}
	conn, resp, err := dialer.Dial(wsURL, hdr)
	require.NoError(t, err)
	if resp != nil && resp.Body != nil {
		_ = resp.Body.Close()
	}
	t.Cleanup(func() { _ = conn.Close() })

	hello := voiceproto.SessionHelloMessage{
		V:          voiceproto.ProtocolVersion,
		Type:       voiceproto.TypeSessionHello,
		ClientKind: voiceproto.ClientKindWeb,
		Audio:      voiceproto.DefaultAudioFormat(),
	}
	raw, err := voiceproto.MarshalMessage(hello)
	require.NoError(t, err)
	require.NoError(t, conn.WriteMessage(websocket.TextMessage, raw))

	_ = conn.SetReadDeadline(time.Now().Add(5 * time.Second))
	_, data, err := conn.ReadMessage()
	require.NoError(t, err)
	msg, err := voiceproto.UnmarshalMessage(data)
	require.NoError(t, err)
	ready, ok := msg.(voiceproto.SessionReadyMessage)
	require.True(t, ok, "expected session.ready, got %T", msg)
	return conn, ready
}

func readUntilToolResult(t *testing.T, conn *websocket.Conn, timeout time.Duration) voiceproto.ToolResultMessage {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		_ = conn.SetReadDeadline(deadline)
		mt, data, err := conn.ReadMessage()
		require.NoError(t, err)
		if mt != websocket.TextMessage {
			continue
		}
		msg, err := voiceproto.UnmarshalMessage(data)
		require.NoError(t, err)
		if tr, ok := msg.(voiceproto.ToolResultMessage); ok {
			return tr
		}
	}
	t.Fatal("timed out waiting for tool.result")
	return voiceproto.ToolResultMessage{}
}

func sendCommittedUtterance(t *testing.T, conn *websocket.Conn, epoch uint64, uttID string, streamID uint32) {
	t.Helper()
	startMsg := voiceproto.InputStartMessage{
		V:           voiceproto.ProtocolVersion,
		Type:        voiceproto.TypeInputStart,
		Epoch:       epoch,
		UtteranceID: uttID,
		StreamID:    streamID,
		Trigger:     voiceproto.TriggerPTT,
		Audio:       voiceproto.DefaultAudioFormat(),
	}
	rawStart, err := voiceproto.MarshalMessage(startMsg)
	require.NoError(t, err)
	require.NoError(t, conn.WriteMessage(websocket.TextMessage, rawStart))

	endMsg := voiceproto.InputEndMessage{
		V:           voiceproto.ProtocolVersion,
		Type:        voiceproto.TypeInputEnd,
		Epoch:       epoch,
		UtteranceID: uttID,
		StreamID:    streamID,
		Disposition: voiceproto.InputDispositionCommit,
		Reason:      voiceproto.InputEndEOF,
	}
	rawEnd, err := voiceproto.MarshalMessage(endMsg)
	require.NoError(t, err)
	require.NoError(t, conn.WriteMessage(websocket.TextMessage, rawEnd))
}

func TestVoiceContinuity_TwoServerFailover_PersistedMessageReconcilesWithoutDuplicateSend(t *testing.T) {
	ctx := context.Background()
	client := enttest.NewClient(t)
	contStore := entadapter.NewCompositeStore(client).VoiceContinuity()

	userA := uuid.NewString()
	persistedMsgID := uuid.NewString()
	var capturedReqID atomic.Value

	deps := newContinuityTestDeps()
	// Simulate Hub A persisting the message in messages table, then returning
	// unknown (transport drop / crash before tool.result reaches the browser).
	deps.dispatchFn = func(snap AuthSnapshot, req voiceproto.DispatchRequest) voiceproto.DispatchReceipt {
		capturedReqID.Store(req.RequestID)
		deps.mu.Lock()
		deps.persistedMsgs[snap.UserID+":"+req.RequestID] = voiceproto.DispatchReceipt{
			RequestID: req.RequestID,
			Outcome:   voiceproto.ToolOutcomeAccepted,
			MessageID: persistedMsgID,
			Recipient: "atlas",
			Project:   "release",
		}
		deps.mu.Unlock()
		return voiceproto.DispatchReceipt{
			RequestID: req.RequestID,
			Outcome:   voiceproto.ToolOutcomeUnknown,
			Recipient: "atlas",
			Project:   "release",
			Reason:    "delivery unconfirmed",
		}
	}

	prov := &continuityTestProvider{}
	handlerA := newContinuityTestHandler(deps, contStore, "hub-a", userA, prov, time.Now, false)
	handlerB := newContinuityTestHandler(deps, contStore, "hub-b", userA, prov, time.Now, false)

	srvA := httptest.NewServer(handlerA)
	defer srvA.Close()
	srvB := httptest.NewServer(handlerB)
	defer srvB.Close()

	// 1. User A commits a turn on Hub A; Hub A dispatches once and leaves intent in dispatching.
	connA, readyA := dialContinuityWS(t, srvA, userA)
	sendCommittedUtterance(t, connA, readyA.Epoch, "utt_failover_1", 1)
	trA := readUntilToolResult(t, connA, 5*time.Second)
	assert.Equal(t, voiceproto.ToolOutcomeUnknown, trA.Outcome)
	_ = connA.Close()

	reqID, _ := capturedReqID.Load().(string)
	require.NotEmpty(t, reqID)
	assert.Equal(t, int32(1), deps.dispatchCalls.Load())

	intentBefore, err := contStore.GetSendIntent(ctx, userA, reqID)
	require.NoError(t, err)
	assert.Equal(t, store.VoiceSendIntentDispatching, intentBefore.Stage)
	assert.Equal(t, "utt_failover_1", intentBefore.UtteranceID)

	// 2. Failover: User A connects to Hub B (completely separate Handler & SessionRegistry).
	connB, _ := dialContinuityWS(t, srvB, userA)
	trB := readUntilToolResult(t, connB, 5*time.Second)
	assert.Equal(t, voiceproto.ToolOutcomeAccepted, trB.Outcome)
	assert.Equal(t, reqID, trB.RequestID)
	assert.Equal(t, "utt_failover_1", trB.UtteranceID, "C3: ReconcileUnknown must preserve utterance_id")
	assert.Equal(t, persistedMsgID, trB.MessageID)
	assert.Equal(t, "atlas", trB.Recipient)

	// Zero automatic resend: DispatchDelegate was still called only once.
	assert.Equal(t, int32(1), deps.dispatchCalls.Load())
	assert.GreaterOrEqual(t, deps.reconcileCalls.Load(), int32(1))

	// DB intent row is settled to accepted with persistedMsgID.
	intentAfter, err := contStore.GetSendIntent(ctx, userA, reqID)
	require.NoError(t, err)
	assert.Equal(t, store.VoiceSendIntentAccepted, intentAfter.Stage)
	assert.Equal(t, persistedMsgID, intentAfter.MessageID)
}

func TestVoiceContinuity_TwoServerFailover_PreDispatchCrashDeadlineToUnconfirmed(t *testing.T) {
	ctx := context.Background()
	client := enttest.NewClient(t)
	contStore := entadapter.NewCompositeStore(client).VoiceContinuity()

	userA := uuid.NewString()
	// Seed a committed intent as if Hub A crashed right after input.end(commit) before dispatch.
	cont, err := contStore.AttachOrCreateContinuation(ctx, userA, "", "vd_1", "hub-a", time.Hour)
	require.NoError(t, err)
	intent, err := contStore.CommitSendIntent(ctx, store.CommitSendIntentInput{
		OwnerUserID:     userA,
		ContinuationID:  cont.Continuation.ID,
		RequestID:       "drf_0123456789abcdef0123456789abcdef",
		UtteranceID:     "utt_pre_dispatch",
		OwnerGeneration: cont.Continuation.TransportEpoch,
		ReconcileWindow: 30 * time.Second,
	})
	require.NoError(t, err)

	deps := newContinuityTestDeps()
	now := intent.CreatedAt.Add(5 * time.Second)
	var clockMu sync.Mutex
	clockFn := func() time.Time {
		clockMu.Lock()
		defer clockMu.Unlock()
		return now
	}

	handlerB := newContinuityTestHandler(deps, contStore, "hub-b", userA, &continuityTestProvider{}, clockFn, false)
	srvB := httptest.NewServer(handlerB)
	defer srvB.Close()

	// 1. Before 30s deadline: Hub B reconciles to unknown, keeps intent committed, zero auto-resend.
	conn1, _ := dialContinuityWS(t, srvB, userA)
	tr1 := readUntilToolResult(t, conn1, 5*time.Second)
	assert.Equal(t, voiceproto.ToolOutcomeUnknown, tr1.Outcome)
	assert.Equal(t, intent.RequestID, tr1.RequestID)
	assert.Equal(t, "utt_pre_dispatch", tr1.UtteranceID)
	_ = conn1.Close()

	gotBefore, err := contStore.GetSendIntent(ctx, userA, intent.RequestID)
	require.NoError(t, err)
	assert.Equal(t, store.VoiceSendIntentCommitted, gotBefore.Stage)
	assert.Equal(t, int32(0), deps.dispatchCalls.Load())

	// 2. Advance clock past 30s deadline: Hub B transitions intent to unconfirmed, zero auto-resend.
	clockMu.Lock()
	now = intent.ReconcileDeadlineAt.Add(time.Second)
	clockMu.Unlock()

	conn2, _ := dialContinuityWS(t, srvB, userA)
	tr2 := readUntilToolResult(t, conn2, 5*time.Second)
	assert.Equal(t, voiceproto.ToolOutcomeUnknown, tr2.Outcome)
	assert.Equal(t, intent.RequestID, tr2.RequestID)
	_ = conn2.Close()

	gotAfter, err := contStore.GetSendIntent(ctx, userA, intent.RequestID)
	require.NoError(t, err)
	assert.Equal(t, store.VoiceSendIntentUnconfirmed, gotAfter.Stage)
	assert.Equal(t, int32(0), deps.dispatchCalls.Load())
}

func TestVoiceContinuity_StorageUnavailable_FailsClosedOnCommit(t *testing.T) {
	client := enttest.NewClient(t)
	baseStore := entadapter.NewCompositeStore(client).VoiceContinuity()
	faultStore := &faultContinuityStore{VoiceContinuityStore: baseStore, failCommit: true}

	userA := uuid.NewString()
	deps := newContinuityTestDeps()
	handler := newContinuityTestHandler(deps, faultStore, "hub-a", userA, &continuityTestProvider{}, time.Now, false)
	srv := httptest.NewServer(handler)
	defer srv.Close()

	conn, ready := dialContinuityWS(t, srv, userA)
	sendCommittedUtterance(t, conn, ready.Epoch, "utt_storage_down", 1)

	_ = conn.SetReadDeadline(time.Now().Add(5 * time.Second))
	_, data, err := conn.ReadMessage()
	require.NoError(t, err)
	msg, err := voiceproto.UnmarshalMessage(data)
	require.NoError(t, err)
	errMsg, ok := msg.(voiceproto.SessionErrorMessage)
	require.True(t, ok, "expected session.error, got %T", msg)
	assert.NoError(t, errMsg.Validate(), "C4: v1 error frame must pass strict Validate()")
	assert.Equal(t, voiceproto.ErrCodeProviderError, errMsg.Code)
	assert.Equal(t, voiceproto.ErrorStageDispatch, errMsg.Stage)
	assert.True(t, errMsg.Recoverable)
	assert.NotEmpty(t, errMsg.RequestID)

	// Fail closed: DispatchDelegate must never be called.
	assert.Equal(t, int32(0), deps.dispatchCalls.Load())
}

func TestVoiceContinuity_StaleGenerationCAS_RefusesDuplicateDispatch(t *testing.T) {
	ctx := context.Background()
	client := enttest.NewClient(t)
	contStore := entadapter.NewCompositeStore(client).VoiceContinuity()

	userA := uuid.NewString()
	cont, err := contStore.AttachOrCreateContinuation(ctx, userA, "", "vd_1", "hub-a", time.Hour)
	require.NoError(t, err)
	reqID := "req_cas_guard"
	_, err = contStore.CommitSendIntent(ctx, store.CommitSendIntentInput{
		OwnerUserID:     userA,
		ContinuationID:  cont.Continuation.ID,
		RequestID:       reqID,
		OwnerGeneration: 1,
	})
	require.NoError(t, err)

	// Re-attach bumps transport_epoch to 2; Hub A's stale continuityState still holds epoch 2 vs intent gen 1.
	staleState := &continuityState{}
	staleState.Set(store.VoiceContinuation{ID: cont.Continuation.ID, TransportEpoch: 2}, true)

	deps := newContinuityTestDeps()
	disp := newDelegateDispatcher(deps, func() AuthSnapshot { return AuthSnapshot{UserID: userA} }, "sess-1").
		withContinuity(&continuityHooks{store: contStore, state: staleState})

	auth := mintSessionAuthToken(t, "sess-1", reqID)
	receipt, err := disp.Dispatch(ctx, voiceproto.DispatchRequest{
		RequestID:     reqID,
		PinnedAgentID: auth.AgentID(),
		TargetHint:    "atlas",
		Body:          "hello",
		Authorization: auth,
	})
	require.NoError(t, err)
	assert.Equal(t, voiceproto.ToolOutcomeDenied, receipt.Outcome)
	assert.Equal(t, int32(0), deps.dispatchCalls.Load(), "stale CAS must not invoke DispatchDelegate")
}

func TestVoiceContinuity_NonDispatchedTurnAndDeferSpeechCommit(t *testing.T) {
	ctx := context.Background()
	client := enttest.NewClient(t)
	contStore := entadapter.NewCompositeStore(client).VoiceContinuity()

	userA := uuid.NewString()
	deps := newContinuityTestDeps()
	directReplyProv := &continuityTestProvider{
		planFn: func(_ voiceproto.UtteranceRequest) voiceproto.ProviderPlan {
			return voiceproto.ProviderPlan{DirectReply: "Just an informational answer."}
		},
	}

	// 1. Non-dispatched turn is settled immediately from committed -> denied (no_send_required).
	handler := newContinuityTestHandler(deps, contStore, "hub-a", userA, directReplyProv, time.Now, false)
	srv := httptest.NewServer(handler)
	defer srv.Close()

	conn, ready := dialContinuityWS(t, srv, userA)
	sendCommittedUtterance(t, conn, ready.Epoch, "utt_info_only", 1)

	// Wait briefly for the background turn worker to complete and settle the intent.
	require.Eventually(t, func() bool {
		unresolved, err := contStore.ListUnresolvedSendIntents(ctx, userA, 10)
		return err == nil && len(unresolved) == 0
	}, 5*time.Second, 20*time.Millisecond, "C1: non-dispatched turn must not remain unresolved")
	_ = conn.Close()

	// 2. DeferSpeechCommitIntent: true skips input.end(commit) intent insertion entirely.
	userB := uuid.NewString()
	handlerDeferred := newContinuityTestHandler(deps, contStore, "hub-a", userB, directReplyProv, time.Now, true)
	srvDeferred := httptest.NewServer(handlerDeferred)
	defer srvDeferred.Close()

	connB, readyB := dialContinuityWS(t, srvDeferred, userB)
	sendCommittedUtterance(t, connB, readyB.Epoch, "utt_deferred", 1)
	time.Sleep(100 * time.Millisecond)
	_ = connB.Close()

	recent, err := contStore.ListRecentSendIntents(ctx, userB, time.Now().UTC().Add(-time.Minute), 10)
	require.NoError(t, err)
	assert.Empty(t, recent, "C1: DeferSpeechCommitIntent must not insert speech commit intents")
}

func TestVoiceContinuity_CrossUserIsolation_OnReconnect(t *testing.T) {
	ctx := context.Background()
	client := enttest.NewClient(t)
	contStore := entadapter.NewCompositeStore(client).VoiceContinuity()

	userA := uuid.NewString()
	userB := uuid.NewString()
	contA, err := contStore.AttachOrCreateContinuation(ctx, userA, "", "vd_a", "hub-a", time.Hour)
	require.NoError(t, err)
	_, err = contStore.CommitSendIntent(ctx, store.CommitSendIntentInput{
		OwnerUserID:     userA,
		ContinuationID:  contA.Continuation.ID,
		RequestID:       "req_user_a_only",
		UtteranceID:     "utt_a",
		OwnerGeneration: 1,
	})
	require.NoError(t, err)

	deps := newContinuityTestDeps()
	handlerB := newContinuityTestHandler(deps, contStore, "hub-b", userB, &continuityTestProvider{}, time.Now, false)
	srvB := httptest.NewServer(handlerB)
	defer srvB.Close()

	// User B connects: must not trigger reconciliation for User A.
	connB, _ := dialContinuityWS(t, srvB, userB)
	_ = connB.SetReadDeadline(time.Now().Add(150 * time.Millisecond))
	_, _, readErr := connB.ReadMessage()
	assert.Error(t, readErr, "User B should not receive any tool.result frames for User A")
	assert.Equal(t, int32(0), deps.reconcileCalls.Load())

	// User A's intent is untouched.
	gotA, err := contStore.GetSendIntent(ctx, userA, "req_user_a_only")
	require.NoError(t, err)
	assert.Equal(t, store.VoiceSendIntentCommitted, gotA.Stage)
}
