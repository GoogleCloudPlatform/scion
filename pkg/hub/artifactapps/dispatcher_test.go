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
	"context"
	"database/sql"
	"errors"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/artifacts"
	"github.com/google/uuid"
	_ "modernc.org/sqlite"
)

type fakeTransport struct {
	mu         sync.Mutex
	placement  TargetPlacement
	outcome    DeliveryOutcome
	err        error
	dispatched []AppReferenceDelivery
	onDispatch func(ref AppReferenceDelivery)
}

func (f *fakeTransport) ResolveTarget(_ context.Context, projectID, agentID string) (TargetPlacement, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	p := f.placement
	if p.AgentID == "" {
		p.AgentID = agentID
	}
	if p.ProjectID == "" {
		p.ProjectID = projectID
	}
	return p, nil
}

func (f *fakeTransport) DispatchReference(_ context.Context, ref AppReferenceDelivery) (DeliveryOutcome, error) {
	f.mu.Lock()
	f.dispatched = append(f.dispatched, ref)
	cb := f.onDispatch
	out := f.outcome
	err := f.err
	f.mu.Unlock()
	if cb != nil {
		cb(ref)
	}
	return out, err
}

func openTestArtifactStore(t *testing.T) artifacts.Store {
	t.Helper()
	path := filepath.Join(t.TempDir(), "apps.db")
	db, err := sql.Open("sqlite", "file:"+path+"?_pragma=busy_timeout(5000)&_pragma=foreign_keys(1)")
	if err != nil {
		t.Fatalf("open sqlite: %v", err)
	}
	db.SetMaxOpenConns(1)
	t.Cleanup(func() { _ = db.Close() })
	st := artifacts.NewStore(db, "sqlite")
	if err := st.Init(context.Background()); err != nil {
		t.Fatalf("init store: %v", err)
	}
	return st
}

func seedAppArtifact(t *testing.T, st artifacts.Store, now time.Time) (artID, verID string) {
	t.Helper()
	ctx := context.Background()
	artID = uuid.NewString()
	verID = uuid.NewString()
	v := &artifacts.Version{
		ID:            verID,
		ArtifactID:    artID,
		Seq:           1,
		Kind:          artifacts.VersionKindPublish,
		EntryPath:     "index.html",
		CreatedByKind: artifacts.PrincipalKindAgent,
		CreatedByRef:  "agent-1",
		CreatedAt:     now,
		State:         artifacts.VersionStatePending,
	}
	if err := st.CreatePending(ctx, &artifacts.Artifact{
		ID:        artID,
		ScopeKind: artifacts.ScopeKindProject,
		ScopeRef:  "proj-1",
		OwnerKind: artifacts.PrincipalKindAgent,
		OwnerRef:  "agent-1",
		Title:     "Dashboard",
		CreatedAt: now,
		UpdatedAt: now,
	}, v, []artifacts.File{{
		VersionID: verID,
		Path:      "index.html",
		Size:      10,
		SHA256:    strings.Repeat("b", 64),
		MediaType: "text/html",
		Origin:    artifacts.FileOriginUpload,
		Pending:   false,
	}}, nil); err != nil {
		t.Fatalf("CreatePending: %v", err)
	}
	claim, err := st.ClaimFinalize(ctx, artID, 1, now.Add(-time.Hour))
	if err != nil {
		t.Fatalf("ClaimFinalize: %v", err)
	}
	_, _, err = st.FinalizeVersionWithApp(ctx, artID, 1, claim, nil, 0, &artifacts.AppVersionDecl{
		ProjectID:      "proj-1",
		OwnerAgentID:   "agent-1",
		ManifestDigest: "digest-1",
		ContractJSON:   `{"schemaVersion":1,"entry":"index.html","actions":[{"name":"explainVariance","label":"Explain variance","mode":"typed","input":{"quarter":{"kind":"enum","enum":["Q1","Q2","Q3","Q4"]}},"output":{"explanation":{"kind":"string","type":"string","maxLength":2000}}}]}`,
	})
	if err != nil {
		t.Fatalf("FinalizeVersionWithApp: %v", err)
	}
	return artID, verID
}

func admitTestReq(t *testing.T, st artifacts.Store, artID, verID string, now time.Time) *artifacts.AppRequest {
	t.Helper()
	req, _, err := st.AdmitAppRequest(context.Background(), artifacts.AdmitAppRequestInput{
		ArtifactID:        artID,
		VersionID:         verID,
		Seq:               1,
		ProjectID:         "proj-1",
		ViewerID:          "user-ada",
		TargetAgentID:     "agent-1",
		ManifestDigest:    "digest-1",
		AuthoritySnapshot: `{"principalKind":"user","principalId":"user-ada","credentialKind":"session","projectId":"proj-1"}`,
		OperationID:       uuid.NewString(),
		IntentDigest:      uuid.NewString(),
		Action:            "explainVariance",
		InputJSON:         `{"quarter":"Q4"}`,
		Now:               now,
	})
	if err != nil {
		t.Fatalf("AdmitAppRequest: %v", err)
	}
	return req
}

func TestDispatcher_ClaimDispatchAmbiguousRetryAndLeaseRecovery(t *testing.T) {
	ctx := context.Background()
	st := openTestArtifactStore(t)
	now := time.Date(2026, 12, 19, 14, 0, 0, 0, time.UTC)
	artID, verID := seedAppArtifact(t, st, now)
	req := admitTestReq(t, st, artID, verID, now)

	ft := &fakeTransport{
		placement: TargetPlacement{Running: true, Compatible: true, RunID: "run-1", BrokerID: "broker-1"},
		outcome:   DeliveryOutcome{Kind: DeliveryAmbiguous},
	}
	disp := NewDispatcher(Deps{
		ArtifactStore:  func() artifacts.Store { return st },
		FeatureEnabled: func() bool { return true },
		Transport:      ft,
		Now:            func() time.Time { return now },
	})

	// Attempt 1: ambiguous -> requeued with 1s backoff.
	if err := disp.DispatchEligibleOnce(ctx); err != nil {
		t.Fatalf("attempt 1: %v", err)
	}
	got, _ := st.GetAppRequest(ctx, artID, req.ID)
	if got.State != artifacts.AppRequestStateQueued || got.AttemptCount != 1 {
		t.Fatalf("after attempt 1: state=%s attempts=%d", got.State, got.AttemptCount)
	}

	// Attempt 2 after 1s: ambiguous -> requeued with 4s backoff.
	now = now.Add(2 * time.Second)
	if err := disp.DispatchEligibleOnce(ctx); err != nil {
		t.Fatalf("attempt 2: %v", err)
	}
	got, _ = st.GetAppRequest(ctx, artID, req.ID)
	if got.State != artifacts.AppRequestStateQueued || got.AttemptCount != 2 {
		t.Fatalf("after attempt 2: state=%s attempts=%d", got.State, got.AttemptCount)
	}

	// Attempt 3 after 4s: ambiguous -> exhausted -> failed(delivery_failed).
	now = now.Add(5 * time.Second)
	if err := disp.DispatchEligibleOnce(ctx); err != nil {
		t.Fatalf("attempt 3: %v", err)
	}
	got, _ = st.GetAppRequest(ctx, artID, req.ID)
	if got.State != artifacts.AppRequestStateFailed || got.ErrorCode != artifacts.AppErrorDeliveryFailed || got.AttemptCount != 3 {
		t.Fatalf("after attempt 3: state=%s err=%s attempts=%d", got.State, got.ErrorCode, got.AttemptCount)
	}
	// All 3 attempts must reuse the exact same stable delivery_id.
	if len(ft.dispatched) != 3 || ft.dispatched[0].DeliveryID != req.DeliveryID || ft.dispatched[2].DeliveryID != req.DeliveryID {
		t.Fatalf("expected 3 attempts with stable delivery_id, got %+v", ft.dispatched)
	}
}

func TestDispatcher_RacingFetchResponseAndPolicyDenial(t *testing.T) {
	ctx := context.Background()
	st := openTestArtifactStore(t)
	now := time.Date(2026, 12, 19, 15, 0, 0, 0, time.UTC)
	artID, verID := seedAppArtifact(t, st, now)

	// 1. Racing owner fetch + response during DispatchReference: late ACK cannot overwrite completed state.
	req1 := admitTestReq(t, st, artID, verID, now)
	ft := &fakeTransport{
		placement: TargetPlacement{Running: true, Compatible: true, RunID: "run-1", BrokerID: "broker-1"},
		outcome:   DeliveryOutcome{Kind: DeliveryAccepted},
		onDispatch: func(ref AppReferenceDelivery) {
			if _, err := st.FetchAppRequestForOwner(ctx, ref.ArtifactID, ref.RequestID, ref.AgentID, now); err != nil {
				t.Errorf("racing fetch: %v", err)
			}
			digest := artifacts.ComputeAppResponseDigest(`{"explanation":"20 seats"}`, "", "")
			if _, _, err := st.RespondAppRequest(ctx, ref.ArtifactID, ref.RequestID, ref.AgentID, `{"explanation":"20 seats"}`, "", digest, now); err != nil {
				t.Errorf("racing respond: %v", err)
			}
		},
	}
	disp := NewDispatcher(Deps{
		ArtifactStore:  func() artifacts.Store { return st },
		FeatureEnabled: func() bool { return true },
		Transport:      ft,
		Now:            func() time.Time { return now },
	})
	if err := disp.DispatchEligibleOnce(ctx); err != nil {
		t.Fatalf("dispatch req1: %v", err)
	}
	got1, _ := st.GetAppRequest(ctx, artID, req1.ID)
	if got1.State != artifacts.AppRequestStateCompleted {
		t.Fatalf("expected completed despite late ACK, got %s", got1.State)
	}

	// 2. Policy denial fails request without calling transport.
	req2 := admitTestReq(t, st, artID, verID, now.Add(time.Second))
	ft.onDispatch = nil
	beforeCount := len(ft.dispatched)
	dispPolicy := NewDispatcher(Deps{
		ArtifactStore:  func() artifacts.Store { return st },
		FeatureEnabled: func() bool { return true },
		Transport:      ft,
		EvaluatePolicy: func(context.Context, string, string, string, string, artifacts.AppAuthoritySnapshot) error {
			return artifacts.ErrAppPolicyDenied
		},
		Now: func() time.Time { return now.Add(time.Second) },
	})
	if err := dispPolicy.DispatchEligibleOnce(ctx); err != nil {
		t.Fatalf("dispatch req2: %v", err)
	}
	got2, _ := st.GetAppRequest(ctx, artID, req2.ID)
	if got2.State != artifacts.AppRequestStateFailed || got2.ErrorCode != artifacts.AppErrorPolicyDenied {
		t.Fatalf("expected policy_denied failure, got state=%s err=%s", got2.State, got2.ErrorCode)
	}
	if len(ft.dispatched) != beforeCount {
		t.Fatalf("transport must not be called on policy denial")
	}

	// 3. Transient revalidation error defers without charging an attempt; permanent revocation cancels.
	req3 := admitTestReq(t, st, artID, verID, now.Add(2*time.Second))
	dispTemp := NewDispatcher(Deps{
		ArtifactStore:  func() artifacts.Store { return st },
		FeatureEnabled: func() bool { return true },
		Transport:      ft,
		RevalidateViewer: func(context.Context, string, string, artifacts.AppAuthoritySnapshot) (bool, error) {
			return false, errors.New("temporary db hiccup")
		},
		Now: func() time.Time { return now.Add(2 * time.Second) },
	})
	_ = dispTemp.DispatchEligibleOnce(ctx)
	got3, _ := st.GetAppRequest(ctx, artID, req3.ID)
	if got3.State != artifacts.AppRequestStateQueued || got3.AttemptCount != 0 {
		t.Fatalf("temporary error should defer with 0 attempts, got state=%s attempts=%d", got3.State, got3.AttemptCount)
	}
	dispRevoked := NewDispatcher(Deps{
		ArtifactStore:  func() artifacts.Store { return st },
		FeatureEnabled: func() bool { return true },
		Transport:      ft,
		RevalidateViewer: func(context.Context, string, string, artifacts.AppAuthoritySnapshot) (bool, error) {
			return false, nil
		},
		Now: func() time.Time { return now.Add(10 * time.Second) },
	})
	_ = dispRevoked.DispatchEligibleOnce(ctx)
	got3, _ = st.GetAppRequest(ctx, artID, req3.ID)
	if got3.State != artifacts.AppRequestStateCanceled || got3.ErrorCode != artifacts.AppErrorAuthorityRevoked {
		t.Fatalf("revoked viewer should cancel request, got state=%s err=%s", got3.State, got3.ErrorCode)
	}
}

func TestDispatcher_DisablementStopsDispatchButKeepsSweepRunning(t *testing.T) {
	ctx := context.Background()
	st := openTestArtifactStore(t)
	now := time.Date(2026, 12, 19, 16, 0, 0, 0, time.UTC)
	artID, verID := seedAppArtifact(t, st, now)
	req := admitTestReq(t, st, artID, verID, now)

	ft := &fakeTransport{
		placement: TargetPlacement{Running: true, Compatible: true, RunID: "run-1", BrokerID: "broker-1"},
		outcome:   DeliveryOutcome{Kind: DeliveryAccepted},
	}
	disp := NewDispatcher(Deps{
		ArtifactStore:  func() artifacts.Store { return st },
		FeatureEnabled: func() bool { return false }, // disabled!
		Transport:      ft,
		Now:            func() time.Time { return now },
	})

	// Dispatch is a no-op while disabled.
	if err := disp.DispatchEligibleOnce(ctx); err != nil {
		t.Fatalf("DispatchEligibleOnce disabled: %v", err)
	}
	if len(ft.dispatched) != 0 {
		t.Fatalf("expected 0 dispatches while disabled")
	}

	// Expiry sweep still runs past 5m deadline!
	now = now.Add(6 * time.Minute)
	stats, err := disp.SweepOnce(ctx)
	if err != nil || stats.Expired != 1 {
		t.Fatalf("SweepOnce expiry while disabled: stats=%+v err=%v", stats, err)
	}

	// 24h scrub still runs while disabled!
	now = now.Add(25 * time.Hour)
	stats, err = disp.SweepOnce(ctx)
	if err != nil || stats.Scrubbed != 1 {
		t.Fatalf("SweepOnce scrub while disabled: stats=%+v err=%v", stats, err)
	}

	// 7d receipt deletion still runs while disabled!
	now = now.Add(7 * 24 * time.Hour)
	stats, err = disp.SweepOnce(ctx)
	if err != nil || stats.DeletedReceipts != 1 {
		t.Fatalf("SweepOnce delete while disabled: stats=%+v err=%v", stats, err)
	}
	if _, err := st.GetAppRequest(ctx, artID, req.ID); !errors.Is(err, artifacts.ErrNotFound) {
		t.Fatalf("expected receipt deleted after 7d, got %v", err)
	}
}

type getAppVersionFaultStore struct {
	artifacts.Store
	mu  sync.Mutex
	err error
}

func (s *getAppVersionFaultStore) GetAppVersionByID(ctx context.Context, versionID string) (*artifacts.AppVersion, error) {
	s.mu.Lock()
	err := s.err
	s.mu.Unlock()
	if err != nil {
		return nil, err
	}
	return s.Store.GetAppVersionByID(ctx, versionID)
}

func TestDispatcher_GetAppVersionTransientErrorDefersNotCancels(t *testing.T) {
	ctx := context.Background()
	st := openTestArtifactStore(t)
	now := time.Date(2026, 12, 19, 16, 0, 0, 0, time.UTC)
	artID, verID := seedAppArtifact(t, st, now)
	req := admitTestReq(t, st, artID, verID, now)

	faultSt := &getAppVersionFaultStore{
		Store: st,
		err:   errors.New("transient db timeout"),
	}
	ft := &fakeTransport{
		placement: TargetPlacement{Running: true, Compatible: true, RunID: "run-1", BrokerID: "broker-1"},
		outcome:   DeliveryOutcome{Kind: DeliveryAccepted},
	}
	disp := NewDispatcher(Deps{
		ArtifactStore:  func() artifacts.Store { return faultSt },
		FeatureEnabled: func() bool { return true },
		Transport:      ft,
		Now:            func() time.Time { return now },
	})

	// Transient DB error on GetAppVersionByID must defer, NOT permanently cancel.
	if err := disp.DispatchEligibleOnce(ctx); err == nil {
		t.Fatalf("expected transient error from DispatchEligibleOnce, got nil")
	}
	after, err := st.GetAppRequest(ctx, artID, req.ID)
	if err != nil {
		t.Fatalf("GetAppRequest after transient error: %v", err)
	}
	if after.State != artifacts.AppRequestStateQueued {
		t.Fatalf("state after transient GetAppVersionByID error = %q, want %q", after.State, artifacts.AppRequestStateQueued)
	}
	if after.ErrorCode != "" {
		t.Fatalf("errorCode after transient error = %q, want empty", after.ErrorCode)
	}
	if len(ft.dispatched) != 0 {
		t.Fatalf("expected 0 dispatches on transient error, got %d", len(ft.dispatched))
	}

	// Once transient error clears and backoff elapses, dispatch succeeds.
	faultSt.mu.Lock()
	faultSt.err = nil
	faultSt.mu.Unlock()
	now = now.Add(defaultDeferBackoff + time.Second)
	if err := disp.DispatchEligibleOnce(ctx); err != nil {
		t.Fatalf("DispatchEligibleOnce retry: %v", err)
	}
	if len(ft.dispatched) != 1 {
		t.Fatalf("expected 1 dispatch after recovery, got %d", len(ft.dispatched))
	}
}

type perTargetClaimFaultStore struct {
	artifacts.Store
	failTarget string
	err        error
}

func (s *perTargetClaimFaultStore) ClaimNextAppRequest(ctx context.Context, targetAgentID, runID, brokerID string, leaseTTL time.Duration, now time.Time) (*artifacts.AppRequest, error) {
	if targetAgentID == s.failTarget {
		return nil, s.err
	}
	return s.Store.ClaimNextAppRequest(ctx, targetAgentID, runID, brokerID, leaseTTL, now)
}

func seedAppArtifactForAgent(t *testing.T, st artifacts.Store, projectID, agentID string, now time.Time) (string, string) {
	t.Helper()
	ctx := context.Background()
	artID := uuid.NewString()
	verID := uuid.NewString()
	v := &artifacts.Version{
		ID:            verID,
		ArtifactID:    artID,
		Seq:           1,
		Kind:          artifacts.VersionKindPublish,
		EntryPath:     "index.html",
		CreatedByKind: artifacts.PrincipalKindAgent,
		CreatedByRef:  agentID,
		CreatedAt:     now,
		State:         artifacts.VersionStatePending,
	}
	if err := st.CreatePending(ctx, &artifacts.Artifact{
		ID:        artID,
		ScopeKind: artifacts.ScopeKindProject,
		ScopeRef:  projectID,
		OwnerKind: artifacts.PrincipalKindAgent,
		OwnerRef:  agentID,
		Title:     "Dashboard-" + agentID,
		CreatedAt: now,
		UpdatedAt: now,
	}, v, []artifacts.File{{
		VersionID: verID,
		Path:      "index.html",
		Size:      10,
		SHA256:    strings.Repeat("b", 64),
		MediaType: "text/html",
		Origin:    artifacts.FileOriginUpload,
	}}, nil); err != nil {
		t.Fatalf("CreatePending: %v", err)
	}
	claim, err := st.ClaimFinalize(ctx, artID, 1, now.Add(-time.Hour))
	if err != nil {
		t.Fatalf("ClaimFinalize: %v", err)
	}
	if _, _, err := st.FinalizeVersionWithApp(ctx, artID, 1, claim, nil, 0, &artifacts.AppVersionDecl{
		ProjectID:      projectID,
		OwnerAgentID:   agentID,
		ManifestDigest: "digest-" + agentID,
		ContractJSON:   `{"schemaVersion":1,"entry":"index.html","actions":[{"name":"explainVariance","label":"Explain variance","mode":"typed","input":{"quarter":{"kind":"enum","enum":["Q1","Q2","Q3","Q4"]}},"output":{"explanation":{"kind":"string","type":"string","maxLength":2000}}}]}`,
	}); err != nil {
		t.Fatalf("FinalizeVersionWithApp: %v", err)
	}
	return artID, verID
}

func TestDispatcher_DispatchEligibleOnceContinuesOnPerTargetError(t *testing.T) {
	ctx := context.Background()
	st := openTestArtifactStore(t)
	now := time.Date(2026, 12, 19, 16, 0, 0, 0, time.UTC)

	// Target "agent-a" sorts before "agent-b" in ListEligibleAppTargets.
	artA, verA := seedAppArtifactForAgent(t, st, "proj-1", "agent-a", now)
	artB, verB := seedAppArtifactForAgent(t, st, "proj-1", "agent-b", now)

	_, _, err := st.AdmitAppRequest(ctx, artifacts.AdmitAppRequestInput{
		ArtifactID:        artA,
		VersionID:         verA,
		Seq:               1,
		ProjectID:         "proj-1",
		ViewerID:          "user-ada",
		TargetAgentID:     "agent-a",
		ManifestDigest:    "digest-agent-a",
		AuthoritySnapshot: `{"principalKind":"user","principalId":"user-ada","credentialKind":"session","projectId":"proj-1"}`,
		OperationID:       uuid.NewString(),
		IntentDigest:      "intent-a",
		Action:            "explainVariance",
		InputJSON:         `{"quarter":"Q4"}`,
		Now:               now,
	})
	if err != nil {
		t.Fatalf("admit agent-a: %v", err)
	}
	reqB, _, err := st.AdmitAppRequest(ctx, artifacts.AdmitAppRequestInput{
		ArtifactID:        artB,
		VersionID:         verB,
		Seq:               1,
		ProjectID:         "proj-1",
		ViewerID:          "user-ada",
		TargetAgentID:     "agent-b",
		ManifestDigest:    "digest-agent-b",
		AuthoritySnapshot: `{"principalKind":"user","principalId":"user-ada","credentialKind":"session","projectId":"proj-1"}`,
		OperationID:       uuid.NewString(),
		IntentDigest:      "intent-b",
		Action:            "explainVariance",
		InputJSON:         `{"quarter":"Q4"}`,
		Now:               now,
	})
	if err != nil {
		t.Fatalf("admit agent-b: %v", err)
	}

	faultSt := &perTargetClaimFaultStore{
		Store:      st,
		failTarget: "agent-a",
		err:        errors.New("simulated per-target claim error"),
	}
	ft := &fakeTransport{
		placement: TargetPlacement{Running: true, Compatible: true, RunID: "run-1", BrokerID: "broker-1"},
		outcome:   DeliveryOutcome{Kind: DeliveryAccepted},
	}
	disp := NewDispatcher(Deps{
		ArtifactStore:  func() artifacts.Store { return faultSt },
		FeatureEnabled: func() bool { return true },
		Transport:      ft,
		Now:            func() time.Time { return now },
	})

	// DispatchEligibleOnce must log and continue past agent-a's error to
	// dispatch agent-b, rather than returning early and starving agent-b.
	if err := disp.DispatchEligibleOnce(ctx); err == nil {
		t.Fatalf("expected non-nil firstErr from DispatchEligibleOnce, got nil")
	}
	if len(ft.dispatched) != 1 || ft.dispatched[0].AgentID != "agent-b" || ft.dispatched[0].RequestID != reqB.ID {
		t.Fatalf("expected agent-b request %s to be dispatched despite agent-a error, got %+v", reqB.ID, ft.dispatched)
	}
}
