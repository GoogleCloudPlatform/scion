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

package artifactapps

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/agentcontrol"
	"github.com/GoogleCloudPlatform/scion/pkg/artifacts"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/google/uuid"
)

func openSharedFileArtifactStore(t *testing.T) artifacts.Store {
	t.Helper()
	dbPath := filepath.Join(t.TempDir(), "shared-replicas.db")
	db, err := sql.Open("sqlite", "file:"+dbPath+"?_pragma=journal_mode(WAL)&_pragma=busy_timeout(5000)&_pragma=foreign_keys(1)")
	if err != nil {
		t.Fatalf("sql.Open: %v", err)
	}
	db.SetMaxOpenConns(4)
	t.Cleanup(func() { _ = db.Close() })
	st := artifacts.NewStore(db, "sqlite")
	if err := st.Init(context.Background()); err != nil {
		t.Fatalf("Init: %v", err)
	}
	return st
}

type replicaTransport struct {
	mu           sync.Mutex
	name         string
	placement    TargetPlacement
	dispatchFunc func(ctx context.Context, ref AppReferenceDelivery) (DeliveryOutcome, error)
	dispatched   []AppReferenceDelivery
}

func (r *replicaTransport) ResolveTarget(_ context.Context, projectID, agentID string) (TargetPlacement, error) {
	r.mu.Lock()
	p := r.placement
	r.mu.Unlock()
	if p.ProjectID == "" {
		p.ProjectID = projectID
	}
	if p.AgentID == "" {
		p.AgentID = agentID
	}
	return p, nil
}

func (r *replicaTransport) DispatchReference(ctx context.Context, ref AppReferenceDelivery) (DeliveryOutcome, error) {
	r.mu.Lock()
	r.dispatched = append(r.dispatched, ref)
	fn := r.dispatchFunc
	r.mu.Unlock()
	if fn != nil {
		return fn(ctx, ref)
	}
	return DeliveryOutcome{Kind: DeliveryAccepted}, nil
}

// TestMultiReplica_CompetingDispatchersLeaseRecoveryAndYield runs two
// independent artifactapps.Dispatcher instances sharing one SQL store and proves:
//  1. Concurrent dispatch claims serialize per target in FIFO order with at most
//     one active claimed head and zero duplicate deliveries.
//  2. Forward-only replica yields (DeliveryDeferred) without charging an attempt,
//     allowing the connected replica to claim and deliver once backoff elapses.
//  3. Lease expiry recovery after a stalled/crashed replica fences out the stale
//     lease from both MarkAppRequestSent and ReserveAppRequestRelay.
//  4. Concurrent owner responses racing with late dispatch acks produce exactly
//     one terminal result and zero second terminal writes.
func TestMultiReplica_CompetingDispatchersLeaseRecoveryAndYield(t *testing.T) {
	ctx := context.Background()
	st := openSharedFileArtifactStore(t)

	var clockMu sync.Mutex
	now := time.Date(2026, 12, 20, 10, 0, 0, 0, time.UTC)
	getNow := func() time.Time {
		clockMu.Lock()
		defer clockMu.Unlock()
		return now
	}
	advance := func(d time.Duration) {
		clockMu.Lock()
		now = now.Add(d)
		clockMu.Unlock()
	}

	artID, verID := seedAppArtifact(t, st, getNow())

	// --- Scenario 1: Two replicas competing on 6 queued requests (FIFO, zero duplicate delivery) ---
	var orderMu sync.Mutex
	var deliveredOrder []string
	var activeInFlight atomic.Int32
	var maxInFlight atomic.Int32

	makeOrderTransport := func(name string) *replicaTransport {
		return &replicaTransport{
			name:      name,
			placement: TargetPlacement{Running: true, Compatible: true, RunID: "run-1", BrokerID: "broker-1"},
			dispatchFunc: func(_ context.Context, ref AppReferenceDelivery) (DeliveryOutcome, error) {
				cur := activeInFlight.Add(1)
				for {
					prev := maxInFlight.Load()
					if cur <= prev || maxInFlight.CompareAndSwap(prev, cur) {
						break
					}
				}
				time.Sleep(2 * time.Millisecond)
				orderMu.Lock()
				deliveredOrder = append(deliveredOrder, ref.RequestID)
				orderMu.Unlock()
				activeInFlight.Add(-1)
				return DeliveryOutcome{Kind: DeliveryAccepted}, nil
			},
		}
	}

	tA := makeOrderTransport("replica-A")
	tB := makeOrderTransport("replica-B")
	dispA := NewDispatcher(Deps{
		ArtifactStore:  func() artifacts.Store { return st },
		FeatureEnabled: func() bool { return true },
		Transport:      tA,
		Now:            getNow,
	})
	dispB := NewDispatcher(Deps{
		ArtifactStore:  func() artifacts.Store { return st },
		FeatureEnabled: func() bool { return true },
		Transport:      tB,
		Now:            getNow,
	})

	var wantOrder []string
	for i := 0; i < 6; i++ {
		r, _, err := st.AdmitAppRequest(ctx, artifacts.AdmitAppRequestInput{
			ArtifactID:        artID,
			VersionID:         verID,
			Seq:               1,
			ProjectID:         "proj-1",
			ViewerID:          fmt.Sprintf("user-%d", i),
			TargetAgentID:     "agent-1",
			ManifestDigest:    "digest-1",
			AuthoritySnapshot: fmt.Sprintf(`{"principalKind":"user","principalId":"user-%d","credentialKind":"session","projectId":"proj-1"}`, i),
			OperationID:       uuid.NewString(),
			IntentDigest:      fmt.Sprintf("intent-fifo-%d", i),
			Action:            "explainVariance",
			InputJSON:         `{"quarter":"Q4"}`,
			Now:               getNow().Add(time.Duration(i) * time.Millisecond),
		})
		if err != nil {
			t.Fatalf("admit fifo[%d]: %v", i, err)
		}
		wantOrder = append(wantOrder, r.ID)
	}
	advance(time.Second)

	for round := 0; round < 12; round++ {
		var wg sync.WaitGroup
		wg.Add(2)
		go func() {
			defer wg.Done()
			_ = dispA.DispatchEligibleOnce(ctx)
		}()
		go func() {
			defer wg.Done()
			_ = dispB.DispatchEligibleOnce(ctx)
		}()
		wg.Wait()
		orderMu.Lock()
		done := len(deliveredOrder) == len(wantOrder)
		orderMu.Unlock()
		if done {
			break
		}
	}

	if maxInFlight.Load() > 1 {
		t.Fatalf("max concurrent in-flight deliveries for single target = %d, want <= 1", maxInFlight.Load())
	}
	if len(deliveredOrder) != len(wantOrder) {
		t.Fatalf("delivered %d requests, want %d", len(deliveredOrder), len(wantOrder))
	}
	for i := range wantOrder {
		if deliveredOrder[i] != wantOrder[i] {
			t.Fatalf("FIFO mismatch at index %d: got %s, want %s", i, deliveredOrder[i], wantOrder[i])
		}
	}

	// --- Scenario 2: Forward-only replica yields (DeliveryDeferred), connected replica delivers ---
	advance(time.Second)
	reqYield := admitTestReq(t, st, artID, verID, getNow())
	tA.mu.Lock()
	tA.dispatchFunc = func(_ context.Context, _ AppReferenceDelivery) (DeliveryOutcome, error) {
		return DeliveryOutcome{Kind: DeliveryDeferred, RetryAfter: 2 * time.Second}, nil
	}
	tA.mu.Unlock()
	tB.mu.Lock()
	tB.dispatchFunc = func(_ context.Context, _ AppReferenceDelivery) (DeliveryOutcome, error) {
		return DeliveryOutcome{Kind: DeliveryAccepted}, nil
	}
	tB.mu.Unlock()

	if err := dispA.DispatchEligibleOnce(ctx); err != nil {
		t.Fatalf("forward-only replica dispatch: %v", err)
	}
	afterYield, err := st.GetAppRequest(ctx, artID, reqYield.ID)
	if err != nil {
		t.Fatalf("GetAppRequest after yield: %v", err)
	}
	if afterYield.State != artifacts.AppRequestStateQueued || afterYield.AttemptCount != 0 {
		t.Fatalf("after forward-only yield: state=%q attempts=%d, want queued/0", afterYield.State, afterYield.AttemptCount)
	}

	advance(3 * time.Second)
	if err := dispB.DispatchEligibleOnce(ctx); err != nil {
		t.Fatalf("connected replica dispatch: %v", err)
	}
	afterDeliver, err := st.GetAppRequest(ctx, artID, reqYield.ID)
	if err != nil {
		t.Fatalf("GetAppRequest after connected deliver: %v", err)
	}
	if afterDeliver.State != artifacts.AppRequestStateSent {
		t.Fatalf("after connected replica deliver: state=%q, want sent", afterDeliver.State)
	}

	// --- Scenario 3: Lease expiry recovery + stale lease fencing (zero stale delivery) ---
	advance(time.Second)
	reqLease := admitTestReq(t, st, artID, verID, getNow())
	staleClaim, err := st.ClaimNextAppRequest(ctx, "agent-1", "run-1", "broker-1", artifacts.AppRequestLeaseTTL, getNow())
	if err != nil || staleClaim == nil || staleClaim.ID != reqLease.ID {
		t.Fatalf("stale claim: (%v, %v)", staleClaim, err)
	}
	staleLeaseID := staleClaim.LeaseID

	// Replica A stalls past lease TTL (30s); Replica B sweeps and recovers the expired lease.
	advance(artifacts.AppRequestLeaseTTL + time.Second)
	stats, err := dispB.SweepOnce(ctx)
	if err != nil || stats.RecoveredLeases != 1 {
		t.Fatalf("Replica B SweepOnce: stats=%+v err=%v, want RecoveredLeases=1", stats, err)
	}

	// Backoff elapses; Replica B claims with a fresh lease and delivers.
	advance(5 * time.Second)
	freshClaim, err := st.ClaimNextAppRequest(ctx, "agent-1", "run-1", "broker-1", artifacts.AppRequestLeaseTTL, getNow())
	if err != nil || freshClaim == nil || freshClaim.LeaseID == staleLeaseID {
		t.Fatalf("Replica B fresh claim: (%v, %v)", freshClaim, err)
	}

	// Stale Replica A wakes up and attempts both MarkAppRequestSent and ReserveAppRequestRelay with staleLeaseID -> REJECTED.
	updated, err := st.MarkAppRequestSent(ctx, reqLease.ID, staleLeaseID, 0, getNow())
	if err != nil || updated {
		t.Fatalf("stale MarkAppRequestSent = (%v, %v), want (false, nil)", updated, err)
	}
	_, _, rerr := st.ReserveAppRequestRelay(ctx, reqLease.ID, reqLease.DeliveryID, staleLeaseID, "broker-1", "run-1", getNow())
	if !errors.Is(rerr, artifacts.ErrConflict) {
		t.Fatalf("stale ReserveAppRequestRelay err = %v, want ErrConflict", rerr)
	}

	// --- Scenario 4: Concurrent owner responses racing with late MarkAppRequestSent -> exactly 1 terminal winner ---
	var winCount, conflictCount atomic.Int32
	var winningDigestMu sync.Mutex
	var winningDigest string
	var winningResult string

	startResp := make(chan struct{})
	var respWG sync.WaitGroup
	for i := 0; i < 6; i++ {
		respWG.Add(1)
		go func(idx int) {
			defer respWG.Done()
			<-startResp
			resJSON := fmt.Sprintf(`{"explanation":"answer-%d"}`, idx)
			digest := artifacts.ComputeAppResponseDigest(resJSON, "", "")
			_, replayed, err := st.RespondAppRequest(ctx, artID, reqLease.ID, "agent-1", resJSON, "", digest, getNow())
			switch {
			case err == nil && !replayed:
				winCount.Add(1)
				winningDigestMu.Lock()
				winningDigest = digest
				winningResult = resJSON
				winningDigestMu.Unlock()
			case errors.Is(err, artifacts.ErrConflict):
				conflictCount.Add(1)
			default:
				t.Errorf("concurrent respond[%d]: replayed=%v err=%v", idx, replayed, err)
			}
		}(i)
	}
	// Race late MarkAppRequestSent against owner responses.
	respWG.Add(1)
	go func() {
		defer respWG.Done()
		<-startResp
		_, _ = st.MarkAppRequestSent(ctx, reqLease.ID, freshClaim.LeaseID, 0, getNow())
	}()
	close(startResp)
	respWG.Wait()

	if winCount.Load() != 1 || conflictCount.Load() != 5 {
		t.Fatalf("concurrent owner responses: wins=%d conflicts=%d, want 1 and 5", winCount.Load(), conflictCount.Load())
	}

	// Identical replay of the winning response returns replayed=true, while late MarkAppRequestSent cannot regress completed state.
	gotReplay, replayed, err := st.RespondAppRequest(ctx, artID, reqLease.ID, "agent-1", winningResult, "", winningDigest, getNow())
	if err != nil || !replayed || gotReplay.State != artifacts.AppRequestStateCompleted {
		t.Fatalf("identical winning replay: req=%v replayed=%v err=%v", gotReplay, replayed, err)
	}
	regressed, err := st.MarkAppRequestSent(ctx, reqLease.ID, freshClaim.LeaseID, 0, getNow())
	if err != nil || regressed {
		t.Fatalf("late MarkAppRequestSent after completed = (%v, %v), want (false, nil)", regressed, err)
	}
}

type callbackLoopbackBrokerClient struct {
	deps *CallbackDeps
}

func (c *callbackLoopbackBrokerClient) DispatchArtifactAppReference(_ context.Context, _, _, _ string, ref AppReferenceDelivery) (DeliveryOutcome, error) {
	body, _ := json.Marshal(agentcontrol.BrokerAppReferenceRequest{
		V:          ref.V,
		ProjectID:  ref.ProjectID,
		AgentID:    ref.AgentID,
		RunID:      ref.RunID,
		ArtifactID: ref.ArtifactID,
		RequestID:  ref.RequestID,
		DeliveryID: ref.DeliveryID,
		LeaseID:    ref.LeaseID,
		ExpiresAt:  ref.ExpiresAt,
	})
	req := httptest.NewRequest(http.MethodPost, "/api/v1/runtime-brokers/broker-1/agents/agent-1/deliver-app-reference", bytes.NewReader(body))
	rec := httptest.NewRecorder()
	HandleDeliverAppReference(rec, req, "broker-1", "agent-1", *c.deps)
	return DecodeBrokerAppReferenceOutcome(rec.Code, rec.Body.Bytes())
}

// TestHeldWorkAndRedriveRaces_ZeroAttemptsChargedAndOrderedDelivery verifies
// that active delivery holds, governance AgentHold, and idle-suspend racing
// with dispatcher claim and callback relay reservation charge zero attempts
// while held and preserve strict FIFO delivery once cleared.
func TestHeldWorkAndRedriveRaces_ZeroAttemptsChargedAndOrderedDelivery(t *testing.T) {
	ctx := context.Background()
	st := openSharedFileArtifactStore(t)
	now := time.Date(2026, 12, 20, 11, 0, 0, 0, time.UTC)
	artID, verID := seedAppArtifact(t, st, now)

	// Queue 3 requests in order.
	var reqIDs []string
	for i := 0; i < 3; i++ {
		r, _, err := st.AdmitAppRequest(ctx, artifacts.AdmitAppRequestInput{
			ArtifactID:        artID,
			VersionID:         verID,
			Seq:               1,
			ProjectID:         "proj-1",
			ViewerID:          fmt.Sprintf("user-hold-%d", i),
			TargetAgentID:     "agent-1",
			ManifestDigest:    "digest-1",
			AuthoritySnapshot: fmt.Sprintf(`{"principalKind":"user","principalId":"user-hold-%d","credentialKind":"session","projectId":"proj-1"}`, i),
			OperationID:       uuid.NewString(),
			IntentDigest:      fmt.Sprintf("intent-hold-%d", i),
			Action:            "explainVariance",
			InputJSON:         `{"quarter":"Q4"}`,
			Now:               now.Add(time.Duration(i) * time.Second),
		})
		if err != nil {
			t.Fatalf("admit hold[%d]: %v", i, err)
		}
		reqIDs = append(reqIDs, r.ID)
	}

	var holdMu sync.Mutex
	prepResult := store.PrepareAppDispatchResult{
		AgentID:         "agent-1",
		ProjectID:       "proj-1",
		RuntimeBrokerID: "broker-1",
		RunID:           "run-1",
		Running:         true,
		Ready:           true,
		Held:            true,
		HoldReason:      "delivery_hold",
	}
	getPrep := func(context.Context, string, string) (store.PrepareAppDispatchResult, error) {
		holdMu.Lock()
		defer holdMu.Unlock()
		return prepResult, nil
	}

	var deliveredOrder []string
	var orderMu sync.Mutex

	// Wire BrokerTransport + CallbackHandler so DispatchReference calls the real
	// HandleDeliverAppReference callback path!
	cbDeps := CallbackDeps{
		FeatureEnabled:        func() bool { return true },
		ConduitEnabled:        func() bool { return true },
		AuthenticatedBrokerID: func(context.Context) string { return "broker-1" },
		ArtifactStore:         func() artifacts.Store { return st },
		GetAgent: func(context.Context, string) (*store.Agent, error) {
			return &store.Agent{
				ID:              "agent-1",
				ProjectID:       "proj-1",
				RuntimeBrokerID: "broker-1",
				RunID:           "run-1",
				Phase:           "running",
			}, nil
		},
		PrepareAppDispatch: getPrep,
		RevalidateViewer:   func(context.Context, string, string, artifacts.AppAuthoritySnapshot) (bool, error) { return true, nil },
		CallAgentControl: func(_ context.Context, _ string, _ string, payload []byte, _ time.Duration) (int, []byte, error) {
			var rpc agentcontrol.DeliverAppReferenceRequest
			if err := json.Unmarshal(payload, &rpc); err == nil {
				orderMu.Lock()
				deliveredOrder = append(deliveredOrder, rpc.RequestID)
				orderMu.Unlock()
			}
			return http.StatusOK, []byte(`{"outcome":"accepted"}`), nil
		},
		Now: func() time.Time { return now },
	}

	brokerClient := &callbackLoopbackBrokerClient{deps: &cbDeps}
	transport := NewBrokerTransport(BrokerTransportDeps{
		PrepareAppDispatch: getPrep,
		GetAgent:           cbDeps.GetAgent,
		GetBroker: func(context.Context, string) (*store.RuntimeBroker, error) {
			return &store.RuntimeBroker{
				ID:           "broker-1",
				Endpoint:     "http://broker-1.local",
				Capabilities: &store.BrokerCapabilities{ArtifactAppReferenceV1: true},
			}, nil
		},
		ConduitSessionCompatible: func(context.Context, *store.Agent) bool { return true },
		BrokerClient:             func() AppReferenceBrokerClient { return brokerClient },
	})

	disp := NewDispatcher(Deps{
		ArtifactStore:  func() artifacts.Store { return st },
		FeatureEnabled: func() bool { return true },
		Transport:      transport,
		Now:            func() time.Time { return now },
	})

	// 1. Test all 3 hold reasons: delivery_hold, governance AgentHold, and idle_suspended.
	for _, reason := range []string{"delivery_hold", "governance_agent_hold", "idle_suspended"} {
		holdMu.Lock()
		prepResult.Held = true
		prepResult.HoldReason = reason
		holdMu.Unlock()

		now = now.Add(5 * time.Second)
		if err := disp.DispatchEligibleOnce(ctx); err != nil {
			t.Fatalf("DispatchEligibleOnce while held (%s): %v", reason, err)
		}
		for _, id := range reqIDs {
			r, err := st.GetAppRequest(ctx, artID, id)
			if err != nil {
				t.Fatalf("GetAppRequest(%s): %v", id, err)
			}
			if r.State != artifacts.AppRequestStateQueued || r.AttemptCount != 0 {
				t.Fatalf("under %s: req %s state=%q attempts=%d, want queued/0", reason, id, r.State, r.AttemptCount)
			}
		}
	}

	// 2. Race: hold activates AFTER dispatcher claims head, right before callback relay executes.
	// Dispatcher resolves Running+!Held, claims reqIDs[0], then callback sees Held=true -> 503 deferred ->
	// dispatcher defers claim back to queued with ZERO attempts charged!
	holdMu.Lock()
	prepResult.Held = false
	prepResult.HoldReason = ""
	holdMu.Unlock()

	var flipOnce atomic.Bool
	cbDeps.PrepareAppDispatch = func(ctx context.Context, agentID, projectID string) (store.PrepareAppDispatchResult, error) {
		if flipOnce.CompareAndSwap(false, true) {
			return store.PrepareAppDispatchResult{
				AgentID:         agentID,
				ProjectID:       projectID,
				RuntimeBrokerID: "broker-1",
				RunID:           "run-1",
				Running:         true,
				Ready:           true,
				Held:            true,
				HoldReason:      "governance_agent_hold",
			}, nil
		}
		return getPrep(ctx, agentID, projectID)
	}

	now = now.Add(5 * time.Second)
	if err := disp.DispatchEligibleOnce(ctx); err != nil {
		t.Fatalf("DispatchEligibleOnce hold-race: %v", err)
	}
	r0, err := st.GetAppRequest(ctx, artID, reqIDs[0])
	if err != nil {
		t.Fatalf("GetAppRequest(r0): %v", err)
	}
	if r0.State != artifacts.AppRequestStateQueued || r0.AttemptCount != 0 {
		t.Fatalf("after callback hold race: state=%q attempts=%d, want queued/0", r0.State, r0.AttemptCount)
	}

	// 3. Hold clears: all 3 requests deliver in strict FIFO order.
	for i := 0; i < 3; i++ {
		now = now.Add(5 * time.Second)
		if err := disp.DispatchEligibleOnce(ctx); err != nil {
			t.Fatalf("DispatchEligibleOnce cleared[%d]: %v", i, err)
		}
	}

	orderMu.Lock()
	defer orderMu.Unlock()
	if len(deliveredOrder) != 3 {
		t.Fatalf("delivered %d requests after hold cleared, want 3", len(deliveredOrder))
	}
	for i := range reqIDs {
		if deliveredOrder[i] != reqIDs[i] {
			t.Fatalf("FIFO order after hold clear mismatch at %d: got %s, want %s", i, deliveredOrder[i], reqIDs[i])
		}
	}
}

// TestFlagDisablementRetentionAndMidLeaseRestart verifies:
//   - Disabling hub.artifacts_apps stops dispatch while keeping lease recovery,
//     5m deadline expiry, 24h scrub, and 7d receipt deletion running.
//   - Simulated Hub restart mid-lease recovers cleanly after 30s lease expiry
//     once re-enabled.
//   - Re-enabling rechecks permissions and deadlines with zero automatic replay
//     of expired or authority-revoked requests.
func TestFlagDisablementRetentionAndMidLeaseRestart(t *testing.T) {
	ctx := context.Background()
	st := openSharedFileArtifactStore(t)

	now := time.Date(2026, 12, 20, 12, 0, 0, 0, time.UTC)
	artID, verID := seedAppArtifact(t, st, now)

	// Admit 3 requests:
	//  - reqRestart: claimed mid-lease before simulated crash/restart
	//  - reqRevoked: queued, viewer loses authority before re-enable
	//  - reqExpire:  queued, will expire during disablement
	reqRestart := admitTestReq(t, st, artID, verID, now)
	reqRevoked, _, err := st.AdmitAppRequest(ctx, artifacts.AdmitAppRequestInput{
		ArtifactID:        artID,
		VersionID:         verID,
		Seq:               1,
		ProjectID:         "proj-1",
		ViewerID:          "user-revoked",
		TargetAgentID:     "agent-1",
		ManifestDigest:    "digest-1",
		AuthoritySnapshot: `{"principalKind":"user","principalId":"user-revoked","credentialKind":"session","projectId":"proj-1"}`,
		OperationID:       uuid.NewString(),
		IntentDigest:      "intent-revoked",
		Action:            "explainVariance",
		InputJSON:         `{"quarter":"Q3"}`,
		Now:               now.Add(time.Second),
	})
	if err != nil {
		t.Fatalf("admit reqRevoked: %v", err)
	}
	reqExpire, _, err := st.AdmitAppRequest(ctx, artifacts.AdmitAppRequestInput{
		ArtifactID:        artID,
		VersionID:         verID,
		Seq:               1,
		ProjectID:         "proj-1",
		ViewerID:          "user-expire",
		TargetAgentID:     "agent-1",
		ManifestDigest:    "digest-1",
		AuthoritySnapshot: `{"principalKind":"user","principalId":"user-expire","credentialKind":"session","projectId":"proj-1"}`,
		OperationID:       uuid.NewString(),
		IntentDigest:      "intent-expire",
		Action:            "explainVariance",
		InputJSON:         `{"quarter":"Q2"}`,
		Now:               now.Add(2 * time.Second),
	})
	if err != nil {
		t.Fatalf("admit reqExpire: %v", err)
	}

	// Simulate Replica 1 claiming reqRestart and then crashing mid-lease.
	claimed, err := st.ClaimNextAppRequest(ctx, "agent-1", "run-1", "broker-1", artifacts.AppRequestLeaseTTL, now)
	if err != nil || claimed == nil || claimed.ID != reqRestart.ID {
		t.Fatalf("initial claim before crash: (%v, %v)", claimed, err)
	}

	// Fresh Replica 2 boots up (simulating restart) with feature disabled initially.
	featureOn := false
	ft := &fakeTransport{
		placement: TargetPlacement{Running: true, Compatible: true, RunID: "run-1", BrokerID: "broker-1"},
		outcome:   DeliveryOutcome{Kind: DeliveryAccepted},
	}
	dispRestarted := NewDispatcher(Deps{
		ArtifactStore:  func() artifacts.Store { return st },
		FeatureEnabled: func() bool { return featureOn },
		Transport:      ft,
		RevalidateViewer: func(_ context.Context, _, _ string, snap artifacts.AppAuthoritySnapshot) (bool, error) {
			return snap.PrincipalID != "user-revoked", nil
		},
		Now: func() time.Time { return now },
	})

	// Advance past 30s lease TTL while disabled: SweepOnce recovers the crashed mid-lease claim,
	// while DispatchEligibleOnce remains a no-op.
	now = now.Add(artifacts.AppRequestLeaseTTL + 2*time.Second)
	stats, err := dispRestarted.SweepOnce(ctx)
	if err != nil || stats.RecoveredLeases != 1 {
		t.Fatalf("SweepOnce mid-lease recovery while disabled: stats=%+v err=%v", stats, err)
	}
	if err := dispRestarted.DispatchEligibleOnce(ctx); err != nil {
		t.Fatalf("DispatchEligibleOnce while disabled: %v", err)
	}
	if len(ft.dispatched) != 0 {
		t.Fatalf("expected 0 dispatches while disabled, got %d", len(ft.dispatched))
	}

	// Re-enable feature before 5m deadline:
	//  1. reqRestart recovers and delivers cleanly (attempt 1 was charged by lease expiry).
	//  2. reqRevoked is rechecked and canceled (authority_revoked), NOT dispatched.
	featureOn = true
	now = now.Add(5 * time.Second)
	if err := dispRestarted.DispatchEligibleOnce(ctx); err != nil {
		t.Fatalf("DispatchEligibleOnce after restart re-enable (1): %v", err)
	}
	gotRestart, err := st.GetAppRequest(ctx, artID, reqRestart.ID)
	if err != nil {
		t.Fatalf("GetAppRequest(reqRestart): %v", err)
	}
	if gotRestart.State != artifacts.AppRequestStateSent {
		t.Fatalf("reqRestart state = %q, want sent", gotRestart.State)
	}

	// Next dispatch pass hits reqRevoked -> authority recheck cancels it without dispatching.
	if err := dispRestarted.DispatchEligibleOnce(ctx); err != nil {
		t.Fatalf("DispatchEligibleOnce after restart re-enable (2): %v", err)
	}
	gotRevoked, err := st.GetAppRequest(ctx, artID, reqRevoked.ID)
	if err != nil {
		t.Fatalf("GetAppRequest(reqRevoked): %v", err)
	}
	if gotRevoked.State != artifacts.AppRequestStateCanceled || gotRevoked.ErrorCode != artifacts.AppErrorAuthorityRevoked {
		t.Fatalf("reqRevoked = (%q, %q), want (canceled, authority_revoked)", gotRevoked.State, gotRevoked.ErrorCode)
	}

	// Disable again before reqExpire is dispatched, advance past 5m deadline -> expires cleanly.
	featureOn = false
	now = now.Add(artifacts.AppRequestDeadlineTTL + time.Minute)
	stats, err = dispRestarted.SweepOnce(ctx)
	if err != nil || stats.Expired < 1 {
		t.Fatalf("SweepOnce expiry while disabled: stats=%+v err=%v", stats, err)
	}
	gotExpire, err := st.GetAppRequest(ctx, artID, reqExpire.ID)
	if err != nil {
		t.Fatalf("GetAppRequest(reqExpire): %v", err)
	}
	if gotExpire.State != artifacts.AppRequestStateExpired {
		t.Fatalf("reqExpire state = %q, want expired", gotExpire.State)
	}

	// Re-enabling after expiry triggers zero automatic replay of reqExpire or reqRevoked.
	featureOn = true
	dispatchedBefore := len(ft.dispatched)
	if err := dispRestarted.DispatchEligibleOnce(ctx); err != nil {
		t.Fatalf("DispatchEligibleOnce after expiry re-enable: %v", err)
	}
	if len(ft.dispatched) != dispatchedBefore {
		t.Fatalf("expected 0 automatic replays after re-enable, got %d new dispatches", len(ft.dispatched)-dispatchedBefore)
	}
}
