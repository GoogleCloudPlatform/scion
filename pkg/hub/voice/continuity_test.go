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
	"github.com/GoogleCloudPlatform/scion/pkg/voiceproto/ground"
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

func TestVoiceContinuity_TwoServerFailover_PreDispatchCrashDeadlineSettlesNoSend(t *testing.T) {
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

	// 2. Advance clock past 30s deadline: the intent never won the dispatch
	// claim, so it is a stale non-send and settles denied (not unconfirmed),
	// with zero auto-resend.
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
	assert.Equal(t, store.VoiceSendIntentDenied, gotAfter.Stage)
	assert.Equal(t, "no_send_required", gotAfter.OutcomeReason)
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

func TestVoiceContinuity_ReconcileNonDefinitiveDeniedRemainsUnresolved(t *testing.T) {
	ctx := context.Background()
	client := enttest.NewClient(t)
	contStore := entadapter.NewCompositeStore(client).VoiceContinuity()

	userA := uuid.NewString()
	cont, err := contStore.AttachOrCreateContinuation(ctx, userA, "", "vd_a", "hub-a", time.Hour)
	require.NoError(t, err)

	reqTransient := "req_transient_reconcile_deny"
	_, err = contStore.CommitSendIntent(ctx, store.CommitSendIntentInput{
		OwnerUserID:     userA,
		ContinuationID:  cont.Continuation.ID,
		RequestID:       reqTransient,
		UtteranceID:     "utt_transient",
		OwnerGeneration: 1,
		ReconcileWindow: 30 * time.Second,
	})
	require.NoError(t, err)
	_, won, err := contStore.ClaimIntentForDispatch(ctx, userA, reqTransient, 1, store.VoiceSendIntentTarget{AgentSlug: "atlas"})
	require.NoError(t, err)
	require.True(t, won)

	hooks := &continuityHooks{store: contStore, state: &continuityState{}, clock: time.Now}

	// Non-definitive Denied (e.g. standing recheck or transient reconcile error)
	// must NOT mark a possibly-delivered intent terminally denied.
	hooks.settleAfterReconcile(ctx, userA, voiceproto.DispatchReceipt{
		RequestID: reqTransient,
		Outcome:   voiceproto.ToolOutcomeDenied,
		Reason:    "reconciliation denied",
	})
	afterTransient, err := contStore.GetSendIntent(ctx, userA, reqTransient)
	require.NoError(t, err)
	assert.Equal(t, store.VoiceSendIntentDispatching, afterTransient.Stage, "transient reconcile denial must leave intent unresolved")

	// A later definitive Accepted reconcile can still settle the intent.
	msgID := uuid.NewString()
	hooks.settleAfterReconcile(ctx, userA, voiceproto.DispatchReceipt{
		RequestID: reqTransient,
		Outcome:   voiceproto.ToolOutcomeAccepted,
		MessageID: msgID,
		Recipient: "atlas",
		Project:   "release",
	})
	afterAccepted, err := contStore.GetSendIntent(ctx, userA, reqTransient)
	require.NoError(t, err)
	assert.Equal(t, store.VoiceSendIntentAccepted, afterAccepted.Stage)
	assert.Equal(t, msgID, afterAccepted.MessageID)

	// Explicit delivery failure IS definitive and settles to terminal failed.
	reqFailed := "req_explicit_delivery_failed"
	_, err = contStore.CommitSendIntent(ctx, store.CommitSendIntentInput{
		OwnerUserID:     userA,
		ContinuationID:  cont.Continuation.ID,
		RequestID:       reqFailed,
		OwnerGeneration: 1,
	})
	require.NoError(t, err)
	hooks.settleAfterReconcile(ctx, userA, voiceproto.DispatchReceipt{
		RequestID: reqFailed,
		Outcome:   voiceproto.ToolOutcomeDenied,
		Recipient: "atlas",
		Project:   "release",
		Reason:    "message delivery to target agent failed",
	})
	afterFailed, err := contStore.GetSendIntent(ctx, userA, reqFailed)
	require.NoError(t, err)
	assert.Equal(t, store.VoiceSendIntentFailed, afterFailed.Stage)
}

func TestVoiceContinuity_RejectedCommitsLeaveNoOrphanIntents(t *testing.T) {
	ctx := context.Background()
	client := enttest.NewClient(t)
	contStore := entadapter.NewCompositeStore(client).VoiceContinuity()

	// 1. Stale/invalid epoch on input.end(commit) must not leave an orphan committed row.
	userStale := uuid.NewString()
	deps := newContinuityTestDeps()
	handlerStale := newContinuityTestHandler(deps, contStore, "hub-a", userStale, &continuityTestProvider{}, time.Now, false)
	srvStale := httptest.NewServer(handlerStale)
	defer srvStale.Close()

	connStale, readyStale := dialContinuityWS(t, srvStale, userStale)
	startMsg := voiceproto.InputStartMessage{
		V:           voiceproto.ProtocolVersion,
		Type:        voiceproto.TypeInputStart,
		Epoch:       readyStale.Epoch,
		UtteranceID: "utt_bad_epoch",
		StreamID:    1,
		Trigger:     voiceproto.TriggerPTT,
		Audio:       voiceproto.DefaultAudioFormat(),
	}
	rawStart, err := voiceproto.MarshalMessage(startMsg)
	require.NoError(t, err)
	require.NoError(t, connStale.WriteMessage(websocket.TextMessage, rawStart))

	badEnd := voiceproto.InputEndMessage{
		V:           voiceproto.ProtocolVersion,
		Type:        voiceproto.TypeInputEnd,
		Epoch:       readyStale.Epoch + 99,
		UtteranceID: "utt_bad_epoch",
		StreamID:    1,
		Disposition: voiceproto.InputDispositionCommit,
		Reason:      voiceproto.InputEndEOF,
	}
	rawBadEnd, err := voiceproto.MarshalMessage(badEnd)
	require.NoError(t, err)
	require.NoError(t, connStale.WriteMessage(websocket.TextMessage, rawBadEnd))

	_ = connStale.SetReadDeadline(time.Now().Add(5 * time.Second))
	_, _, _ = connStale.ReadMessage()
	_ = connStale.Close()

	unresolvedStale, err := contStore.ListUnresolvedSendIntents(ctx, userStale, 32)
	require.NoError(t, err)
	assert.Empty(t, unresolvedStale, "stale-epoch commit must not leave an orphan committed intent")

	// 2. AdmitRejectedBusy (turn queue full) must not leave an orphan committed row.
	userBusy := uuid.NewString()
	blockTurn := make(chan struct{})
	turnStarted := make(chan struct{}, 1)
	busyProv := &continuityTestProvider{
		planFn: func(_ voiceproto.UtteranceRequest) voiceproto.ProviderPlan {
			select {
			case turnStarted <- struct{}{}:
			default:
			}
			<-blockTurn
			return voiceproto.ProviderPlan{DirectReply: "ok"}
		},
	}
	handlerBusy := newContinuityTestHandler(deps, contStore, "hub-a", userBusy, busyProv, time.Now, false)
	srvBusy := httptest.NewServer(handlerBusy)
	defer srvBusy.Close()

	connBusy, readyBusy := dialContinuityWS(t, srvBusy, userBusy)
	// Turn 1 starts running and blocks inside PlanUtterance.
	sendCommittedUtterance(t, connBusy, readyBusy.Epoch, "utt_busy_1", 1)
	select {
	case <-turnStarted:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for turn 1 to enter PlanUtterance")
	}
	// Turn 2 fills the single legacy queued slot behind turn 1.
	sendCommittedUtterance(t, connBusy, readyBusy.Epoch, "utt_busy_2", 2)
	// Turn 3 exceeds the queue limit and is rejected with AdmitRejectedBusy.
	sendCommittedUtterance(t, connBusy, readyBusy.Epoch, "utt_busy_3", 3)

	var busyErrReqID string
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		_ = connBusy.SetReadDeadline(deadline)
		mt, data, readErr := connBusy.ReadMessage()
		require.NoError(t, readErr)
		if mt != websocket.TextMessage {
			continue
		}
		msg, uErr := voiceproto.UnmarshalMessage(data)
		require.NoError(t, uErr)
		if em, ok := msg.(voiceproto.SessionErrorMessage); ok && em.Stage == voiceproto.ErrorStageTurnBusy {
			busyErrReqID = em.RequestID
			break
		}
	}
	require.NotEmpty(t, busyErrReqID, "expected turn_busy session.error for turn 3")

	rejectedIntent, err := contStore.GetSendIntent(ctx, userBusy, busyErrReqID)
	require.NoError(t, err)
	assert.Equal(t, store.VoiceSendIntentDenied, rejectedIntent.Stage, "AdmitRejectedBusy must immediately settle its intent out of committed")
	assert.Equal(t, "turn_queue_busy", rejectedIntent.OutcomeReason)

	close(blockTurn)
	_ = connBusy.Close()
}

func TestVoiceContinuity_ClaimForDispatch_NilStateSafe(t *testing.T) {
	ctx := context.Background()
	client := enttest.NewClient(t)
	contStore := entadapter.NewCompositeStore(client).VoiceContinuity()

	userA := uuid.NewString()
	cont, err := contStore.AttachOrCreateContinuation(ctx, userA, "", "vd_a", "hub-a", time.Hour)
	require.NoError(t, err)
	_, err = contStore.CommitSendIntent(ctx, store.CommitSendIntentInput{
		OwnerUserID:     userA,
		ContinuationID:  cont.Continuation.ID,
		RequestID:       "req_nil_state",
		OwnerGeneration: 1,
	})
	require.NoError(t, err)

	hooks := &continuityHooks{store: contStore, state: nil}
	won, err := hooks.claimForDispatch(ctx, userA, voiceproto.DispatchRequest{
		RequestID:  "req_nil_state",
		TargetHint: "atlas",
	})
	assert.ErrorIs(t, err, store.ErrVoiceContinuityStale)
	assert.False(t, won)
}

type testDraftSink struct {
	mu           sync.Mutex
	consumeCalls int
	settleCalls  int
	lastOutcome  voiceproto.DraftOutcome
	requestKey   string
}

func (s *testDraftSink) CreateDraft(_ context.Context, _ voiceproto.DraftProposal) (string, error) {
	return "draft-1", nil
}

func (s *testDraftSink) ConsumeDraft(_ context.Context, _, _ string, ref voiceproto.DraftRef, pinnedAgentID, pinnedFingerprint, body string) (voiceproto.ConsumedDraft, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.consumeCalls++
	return voiceproto.ConsumedDraft{
		DraftID:           ref.DraftID,
		Revision:          ref.Revision,
		Body:              body,
		PinnedAgentID:     pinnedAgentID,
		PinnedFingerprint: pinnedFingerprint,
		RequestKey:        s.requestKey,
	}, nil
}

func (s *testDraftSink) SettleDraft(_ context.Context, _ string, _ voiceproto.DraftRef, outcome voiceproto.DraftOutcome, _ *voiceproto.DispatchReceipt, _ string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.settleCalls++
	s.lastOutcome = outcome
}

func TestVoiceContinuity_GuardedSend_DraftConfirmedAndUIGesture(t *testing.T) {
	ctx := context.Background()
	client := enttest.NewClient(t)
	baseStore := entadapter.NewCompositeStore(client).VoiceContinuity()

	userA := uuid.NewString()
	cont, err := baseStore.AttachOrCreateContinuation(ctx, userA, "", "vd_a", "hub-a", time.Hour)
	require.NoError(t, err)
	contState := &continuityState{}
	contState.Set(cont.Continuation, true)

	pinnedAgentID := uuid.NewString()
	const pinnedFP = "fp_atlas"
	deps := newContinuityTestDeps()
	// Wrap deps so ResolveDelegateTarget returns the exact pinnedAgentID.
	pinnedDeps := &pinnedContinuityDeps{continuityTestDeps: deps, pinnedAgentID: pinnedAgentID, pinnedFP: pinnedFP}

	// 1. Storage outage on draft_confirmed fails closed BEFORE ConsumeDraft (draft is never burned).
	faultStore := &faultContinuityStore{VoiceContinuityStore: baseStore, failCommit: true}
	sinkFault := &testDraftSink{}
	dispFault := newDelegateDispatcher(pinnedDeps, func() AuthSnapshot { return AuthSnapshot{UserID: userA} }, "sess-g1").
		withContinuity(&continuityHooks{store: faultStore, state: contState, clock: time.Now})
	sessFault := voiceproto.NewSession(&continuityTestProvider{}, dispFault, voiceproto.SessionConfig{
		SessionID:            "sess-g1",
		EnforcePreSendGround: true,
		DraftSink:            sinkFault,
	})
	readyFault, err := sessFault.HandleHello(ctx, voiceproto.SessionHelloMessage{
		V:          voiceproto.ProtocolVersion,
		Type:       voiceproto.TypeSessionHello,
		ClientKind: voiceproto.ClientKindWeb,
		Audio:      voiceproto.DefaultAudioFormat(),
	})
	require.NoError(t, err)

	draftReqID := "drf_11112222333344445555666677778888"
	outFault, err := sessFault.GuardedSend(ctx, voiceproto.SendInput{
		Origin:            ground.OriginDraftConfirmed,
		TurnEpoch:         readyFault.Epoch,
		RequestID:         draftReqID,
		ActionID:          "act_draft_fault",
		PinnedAgentID:     pinnedAgentID,
		PinnedFingerprint: pinnedFP,
		DraftRef:          &voiceproto.DraftRef{DraftID: "draft-1", SessionID: "sess-g1", RequestID: draftReqID, Revision: 1},
		Call:              ground.ProposedCall{Body: "deploy release"},
	})
	require.Error(t, err)
	assert.Equal(t, voiceproto.SendOutcomeBlocked, outFault.Kind)
	assert.Equal(t, "act_draft_fault", outFault.ActionID)
	assert.Equal(t, 0, sinkFault.consumeCalls, "storage outage must fail closed before ConsumeDraft")
	assert.Equal(t, int32(0), deps.dispatchCalls.Load())

	// 2. Healthy draft_confirmed commits intent -> ConsumeDraft -> CAS -> Dispatch -> accepted + ActionID echo.
	sinkOK := &testDraftSink{requestKey: draftReqID}
	dispOK := newDelegateDispatcher(pinnedDeps, func() AuthSnapshot { return AuthSnapshot{UserID: userA} }, "sess-g2").
		withContinuity(&continuityHooks{store: baseStore, state: contState, clock: time.Now})
	sessOK := voiceproto.NewSession(&continuityTestProvider{}, dispOK, voiceproto.SessionConfig{
		SessionID:            "sess-g2",
		EnforcePreSendGround: true,
		DraftSink:            sinkOK,
	})
	readyOK, err := sessOK.HandleHello(ctx, voiceproto.SessionHelloMessage{
		V:          voiceproto.ProtocolVersion,
		Type:       voiceproto.TypeSessionHello,
		ClientKind: voiceproto.ClientKindWeb,
		Audio:      voiceproto.DefaultAudioFormat(),
	})
	require.NoError(t, err)

	outOK, err := sessOK.GuardedSend(ctx, voiceproto.SendInput{
		Origin:            ground.OriginDraftConfirmed,
		TurnEpoch:         readyOK.Epoch,
		RequestID:         draftReqID,
		ActionID:          "act_draft_ok",
		PinnedAgentID:     pinnedAgentID,
		PinnedFingerprint: pinnedFP,
		DraftRef:          &voiceproto.DraftRef{DraftID: "draft-1", SessionID: "sess-g2", RequestID: draftReqID, Revision: 1},
		Call:              ground.ProposedCall{Body: "deploy release"},
	})
	require.NoError(t, err)
	assert.Equal(t, voiceproto.SendOutcomeDispatched, outOK.Kind)
	require.NotNil(t, outOK.ToolResult)
	assert.Equal(t, draftReqID, outOK.ToolResult.RequestID)
	assert.Equal(t, "act_draft_ok", outOK.ToolResult.ActionID)
	assert.Equal(t, voiceproto.ToolOutcomeAccepted, outOK.ToolResult.Outcome)
	assert.Equal(t, 1, sinkOK.consumeCalls)
	assert.Equal(t, 1, sinkOK.settleCalls)
	assert.Equal(t, voiceproto.DraftOutcomeAccepted, sinkOK.lastOutcome)

	intentDraft, err := baseStore.GetSendIntent(ctx, userA, draftReqID)
	require.NoError(t, err)
	assert.Equal(t, store.VoiceSendIntentAccepted, intentDraft.Stage)
	assert.Equal(t, outOK.ToolResult.MessageID, intentDraft.MessageID)

	// 3. ui_gesture (cmp_req_*) commits intent -> CAS -> Dispatch -> accepted + ActionID echo.
	uiReqID := "cmp_req_aabbccddeeff001122334455"
	uiIn, err := voiceproto.NewUIGestureSendInput(voiceproto.UIGestureSendRequest{
		TurnEpoch:         readyOK.Epoch,
		RequestID:         uiReqID,
		ActionID:          "act_ui_ok",
		PinnedAgentID:     pinnedAgentID,
		PinnedFingerprint: pinnedFP,
		Body:              "status check",
	})
	require.NoError(t, err)
	outUI, err := sessOK.GuardedSend(ctx, uiIn)
	require.NoError(t, err)
	assert.Equal(t, voiceproto.SendOutcomeDispatched, outUI.Kind)
	require.NotNil(t, outUI.ToolResult)
	assert.Equal(t, uiReqID, outUI.ToolResult.RequestID)
	assert.Equal(t, "act_ui_ok", outUI.ToolResult.ActionID)
	assert.Equal(t, voiceproto.ToolOutcomeAccepted, outUI.ToolResult.Outcome)

	intentUI, err := baseStore.GetSendIntent(ctx, userA, uiReqID)
	require.NoError(t, err)
	assert.Equal(t, store.VoiceSendIntentAccepted, intentUI.Stage)
	assert.Equal(t, outUI.ToolResult.MessageID, intentUI.MessageID)
}

type pinnedContinuityDeps struct {
	*continuityTestDeps
	pinnedAgentID string
	pinnedFP      string
}

func (d *pinnedContinuityDeps) ResolveDelegateTarget(_ context.Context, _ AuthSnapshot, _ voiceproto.ResolveTargetRequest) (voiceproto.ResolveTargetResult, error) {
	return voiceproto.ResolveTargetResult{
		Outcome:   voiceproto.ResolveOutcomeResolved,
		MatchKind: voiceproto.MatchKindExact,
		Target: &voiceproto.ResolvedTarget{
			AgentID:     d.pinnedAgentID,
			AgentSlug:   "atlas",
			DisplayName: "Atlas",
			ProjectID:   uuid.NewString(),
			ProjectSlug: "release",
			ProjectName: "Release",
			MatchKind:   voiceproto.MatchKindExact,
			Fingerprint: d.pinnedFP,
		},
	}, nil
}

func TestVoiceContinuity_ReconcileDeadline_StaleNonSendVsGenuineUncertainty(t *testing.T) {
	ctx := context.Background()
	client := enttest.NewClient(t)
	contStore := entadapter.NewCompositeStore(client).VoiceContinuity()
	userA := uuid.NewString()
	cont, err := contStore.AttachOrCreateContinuation(ctx, userA, "", "vd_a", "hub-a", time.Hour)
	require.NoError(t, err)

	commit := func(reqID string) store.VoiceSendIntent {
		it, err := contStore.CommitSendIntent(ctx, store.CommitSendIntentInput{
			OwnerUserID:     userA,
			ContinuationID:  cont.Continuation.ID,
			RequestID:       reqID,
			OwnerGeneration: cont.Continuation.TransportEpoch,
			ReconcileWindow: 30 * time.Second,
		})
		require.NoError(t, err)
		return it
	}
	stale := commit("req_stale_non_send")
	genuine := commit("req_interrupted_send")
	_, won, err := contStore.ClaimIntentForDispatch(ctx, userA, genuine.RequestID, cont.Continuation.TransportEpoch, store.VoiceSendIntentTarget{AgentSlug: "atlas"})
	require.NoError(t, err)
	require.True(t, won)

	past := stale.ReconcileDeadlineAt.Add(time.Second)
	hooks := &continuityHooks{store: contStore, state: &continuityState{}, clock: func() time.Time { return past }}

	for _, outcome := range []voiceproto.ToolOutcome{voiceproto.ToolOutcomeUnknown, voiceproto.ToolOutcomeDenied} {
		for _, id := range []string{stale.RequestID, genuine.RequestID} {
			hooks.settleAfterReconcile(ctx, userA, voiceproto.DispatchReceipt{RequestID: id, Outcome: outcome, Reason: "reconciliation denied"})
		}
	}

	gotStale, err := contStore.GetSendIntent(ctx, userA, stale.RequestID)
	require.NoError(t, err)
	assert.Equal(t, store.VoiceSendIntentDenied, gotStale.Stage, "stale non-send intent must not be unconfirmed")
	assert.Equal(t, "no_send_required", gotStale.OutcomeReason)

	gotGenuine, err := contStore.GetSendIntent(ctx, userA, genuine.RequestID)
	require.NoError(t, err)
	assert.Equal(t, store.VoiceSendIntentUnconfirmed, gotGenuine.Stage, "interrupted dispatch stays unconfirmed")

	// Neither intent can be claimed for (re)dispatch afterwards: zero resend.
	for _, id := range []string{stale.RequestID, genuine.RequestID} {
		_, won, err := contStore.ClaimIntentForDispatch(ctx, userA, id, cont.Continuation.TransportEpoch, store.VoiceSendIntentTarget{AgentSlug: "atlas"})
		require.NoError(t, err)
		assert.False(t, won, id)
	}
}
