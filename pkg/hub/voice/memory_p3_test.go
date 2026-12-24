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
	"bytes"
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/voicememory"
	"github.com/GoogleCloudPlatform/scion/pkg/voiceproto"
	"github.com/GoogleCloudPlatform/scion/pkg/voiceproto/memory"
	"github.com/GoogleCloudPlatform/scion/pkg/voiceproto/recall"
)

type p3MemoryStoreStub struct {
	voicememory.Store
	listFn    func(ctx context.Context, ownerUserID string, now time.Time) (voicememory.ListResult, error)
	versionFn func(ctx context.Context, ownerUserID string) (voicememory.State, error)
	createFn  func(ctx context.Context, in voicememory.CreateInput, now time.Time) (voicememory.MutationResult, error)
}

func (s *p3MemoryStoreStub) ListVoiceMemory(ctx context.Context, ownerUserID string, now time.Time) (voicememory.ListResult, error) {
	if s.listFn != nil {
		return s.listFn(ctx, ownerUserID, now)
	}
	return voicememory.ListResult{}, nil
}

func (s *p3MemoryStoreStub) GetVoiceMemoryVersion(ctx context.Context, ownerUserID string) (voicememory.State, error) {
	if s.versionFn != nil {
		return s.versionFn(ctx, ownerUserID)
	}
	return voicememory.State{OwnerUserID: ownerUserID, MemoryVersion: 1}, nil
}

func (s *p3MemoryStoreStub) CreateVoiceMemoryEntry(ctx context.Context, in voicememory.CreateInput, now time.Time) (voicememory.MutationResult, error) {
	if s.createFn != nil {
		return s.createFn(ctx, in, now)
	}
	return voicememory.MutationResult{}, nil
}

type p3MemoryDeps struct {
	*fakeDeps
	memEnabled     bool
	memStore       MemoryStore
	projectAllowed map[string]string
	agentAllowed   map[string]bool
	projectDelay   time.Duration
	resolveFn      func(req voiceproto.ResolveTargetRequest) voiceproto.ResolveTargetResult
	readFn         func(q recall.Query) recall.Facts
	dispatchFn     func(req voiceproto.DispatchRequest) voiceproto.DispatchReceipt
	sends          int
}

func (d *p3MemoryDeps) MemoryExperimentEnabled() bool { return d.memEnabled }
func (d *p3MemoryDeps) MemoryStore() MemoryStore      { return d.memStore }

func (d *p3MemoryDeps) CheckMemoryProjectRead(ctx context.Context, _ AuthSnapshot, projectID string) (bool, string) {
	if d.projectDelay > 0 {
		select {
		case <-time.After(d.projectDelay):
		case <-ctx.Done():
			return false, ""
		}
	}
	lbl, ok := d.projectAllowed[projectID]
	return ok, lbl
}

func (d *p3MemoryDeps) CheckMemoryAgentRead(_ context.Context, _ AuthSnapshot, agentID string) (bool, string) {
	return d.agentAllowed[agentID], agentID
}

func (d *p3MemoryDeps) SubscribeMemoryInvalidations(_ string) (<-chan MemoryWake, func()) {
	return nil, func() {}
}

func (d *p3MemoryDeps) ResolveDelegateTarget(_ context.Context, _ AuthSnapshot, req voiceproto.ResolveTargetRequest) (voiceproto.ResolveTargetResult, error) {
	if d.resolveFn != nil {
		return d.resolveFn(req), nil
	}
	return voiceproto.ResolveTargetResult{Outcome: voiceproto.ResolveOutcomeDenied}, nil
}

func (d *p3MemoryDeps) ReadRecall(_ context.Context, _ AuthSnapshot, q recall.Query) (recall.Facts, error) {
	if d.readFn != nil {
		return d.readFn(q), nil
	}
	return recall.Facts{Status: recall.StatusEmpty}, nil
}

func (d *p3MemoryDeps) DispatchDelegate(_ context.Context, _ AuthSnapshot, req voiceproto.DispatchRequest) (voiceproto.DispatchReceipt, error) {
	d.sends++
	if d.dispatchFn != nil {
		return d.dispatchFn(req), nil
	}
	return voiceproto.DispatchReceipt{RequestID: req.RequestID, Outcome: voiceproto.ToolOutcomeAccepted, Recipient: req.TargetHint}, nil
}

func TestResolveMemoryAlias_PrecedencePauseAndLiveAuthz(t *testing.T) {
	now := time.Date(2026, 12, 23, 12, 0, 0, 0, time.UTC)
	snap := AuthSnapshot{UserID: "user-1"}
	projAlpha := "11111111-1111-1111-1111-111111111111"
	projBeta := "22222222-2222-2222-2222-222222222222"
	agentRef := "33333333-3333-3333-3333-333333333333"

	baseEntries := []voicememory.Entry{
		{
			ID: "e-global", OwnerUserID: "user-1", Kind: voicememory.KindAlias,
			NormalizedKey: "release team", NormalizedValue: "Atlas-Global", DisplayText: "Global alias",
			RefKind: voicememory.RefKindNone, UpdatedAt: now,
		},
		{
			ID: "e-alpha", OwnerUserID: "user-1", ProjectID: projAlpha, ScopeKey: projAlpha,
			Kind: voicememory.KindAlias, NormalizedKey: "release team", NormalizedValue: "Atlas-Alpha",
			DisplayText: "Alpha alias", RefKind: voicememory.RefKindAgent, RefID: agentRef, UpdatedAt: now,
		},
		{
			ID: "e-beta-only", OwnerUserID: "user-1", ProjectID: projBeta, ScopeKey: projBeta,
			Kind: voicememory.KindAlias, NormalizedKey: "beta ops", NormalizedValue: "Ops-Beta",
			DisplayText: "Beta alias", RefKind: voicememory.RefKindNone, UpdatedAt: now,
		},
	}

	makeDeps := func(paused bool) *p3MemoryDeps {
		return &p3MemoryDeps{
			memEnabled: true,
			memStore: &p3MemoryStoreStub{
				listFn: func(_ context.Context, _ string, _ time.Time) (voicememory.ListResult, error) {
					return voicememory.ListResult{
						State:   voicememory.State{MemoryVersion: 7, Paused: paused},
						Entries: baseEntries,
					}, nil
				},
			},
			projectAllowed: map[string]string{projAlpha: "Alpha", projBeta: "Beta"},
			agentAllowed:   map[string]bool{agentRef: true},
		}
	}

	// 1. Focused project alias beats global alias when authorized.
	deps := makeDeps(false)
	ra, err := ResolveMemoryAlias(t.Context(), deps, snap, "  Release   Team ", "", projAlpha, now)
	if err != nil || ra == nil {
		t.Fatalf("expected focused project alias, got ra=%v err=%v", ra, err)
	}
	if ra.Entry.ID != "e-alpha" || ra.Entry.NormalizedValue != "Atlas-Alpha" || ra.UsedRef.Scope != "project" || ra.UsedRef.ScopeLabel != "Alpha" {
		t.Fatalf("unexpected focused alias: %+v", ra)
	}

	// 2. When no project is focused, global alias is returned and unfocused
	//    project-only alias ("beta ops") is NOT returned.
	ra, err = ResolveMemoryAlias(t.Context(), deps, snap, "release team", "", "", now)
	if err != nil || ra == nil || ra.Entry.ID != "e-global" || ra.UsedRef.DisplayLabel != "release team → Atlas-Global" {
		t.Fatalf("expected global alias, got ra=%+v err=%v", ra, err)
	}
	ra, err = ResolveMemoryAlias(t.Context(), deps, snap, "beta ops", "", "", now)
	if err != nil || ra != nil {
		t.Fatalf("unfocused project alias must not resolve, got ra=%+v err=%v", ra, err)
	}

	// 3. Revoked agent ref fails closed and falls back to authorized global alias.
	deps.agentAllowed[agentRef] = false
	ra, err = ResolveMemoryAlias(t.Context(), deps, snap, "release team", "", projAlpha, now)
	if err != nil || ra == nil || ra.Entry.ID != "e-global" {
		t.Fatalf("revoked ref on focused alias must fail closed (falling back to global), got %+v", ra)
	}

	// 4. Paused memory returns nil.
	pausedDeps := makeDeps(true)
	if ra, _ := ResolveMemoryAlias(t.Context(), pausedDeps, snap, "release team", "", "", now); ra != nil {
		t.Fatalf("paused memory must not resolve aliases, got %+v", ra)
	}
}

func TestSessionRecallerAndDispatcher_LiveDirectoryBeatsAliasAndAmbiguousZeroSends(t *testing.T) {
	now := time.Date(2026, 12, 23, 12, 0, 0, 0, time.UTC)
	var lastRecallHint string
	ambiguousAtlas := false

	deps := &p3MemoryDeps{
		memEnabled: true,
		memStore: &p3MemoryStoreStub{
			listFn: func(_ context.Context, _ string, _ time.Time) (voicememory.ListResult, error) {
				return voicememory.ListResult{
					State: voicememory.State{MemoryVersion: 4},
					Entries: []voicememory.Entry{
						{
							ID: "e-alias-1", OwnerUserID: "user-1", Kind: voicememory.KindAlias,
							NormalizedKey: "release team", NormalizedValue: "Atlas", DisplayText: "release team -> Atlas",
							UpdatedAt: now,
						},
						{
							ID: "e-alias-real", OwnerUserID: "user-1", Kind: voicememory.KindAlias,
							NormalizedKey: "build-red", NormalizedValue: "Shadow", DisplayText: "build-red -> Shadow",
							UpdatedAt: now,
						},
					},
				}, nil
			},
		},
		resolveFn: func(req voiceproto.ResolveTargetRequest) voiceproto.ResolveTargetResult {
			if req.PinnedAgentID != "" {
				return voiceproto.ResolveTargetResult{
					Outcome: voiceproto.ResolveOutcomeResolved,
					Target:  &voiceproto.ResolvedTarget{AgentID: req.PinnedAgentID, AgentSlug: "pinned", Fingerprint: req.PinnedFingerprint},
				}
			}
			switch req.TargetHint {
			case "build-red":
				return voiceproto.ResolveTargetResult{
					Outcome: voiceproto.ResolveOutcomeResolved,
					Target:  &voiceproto.ResolvedTarget{AgentID: "a-red", AgentSlug: "build-red", ProjectSlug: "red", Fingerprint: "fp-red"},
				}
			case "Atlas":
				if ambiguousAtlas {
					return voiceproto.ResolveTargetResult{
						Outcome: voiceproto.ResolveOutcomeAmbiguous,
						Candidates: []voiceproto.RecipientCandidate{
							{AgentID: "atlas", Project: "alpha", DisplayName: "Atlas"},
							{AgentID: "atlas", Project: "beta", DisplayName: "Atlas"},
						},
					}
				}
				return voiceproto.ResolveTargetResult{
					Outcome: voiceproto.ResolveOutcomeResolved,
					Target:  &voiceproto.ResolvedTarget{AgentID: "a-atlas", AgentSlug: "atlas", ProjectSlug: "alpha", Fingerprint: "fp-atlas"},
				}
			default:
				return voiceproto.ResolveTargetResult{Outcome: voiceproto.ResolveOutcomeDenied}
			}
		},
		readFn: func(q recall.Query) recall.Facts {
			lastRecallHint = q.Requests[0].TargetHint
			if lastRecallHint == "Atlas" && ambiguousAtlas {
				return recall.Facts{
					Status: recall.StatusAmbiguous,
					Candidates: []recall.Candidate{
						{Agent: "Atlas", Project: "Alpha"},
						{Agent: "Atlas", Project: "Beta"},
					},
				}
			}
			return recall.Facts{
				Status: recall.StatusOK,
				Facts:  []recall.Fact{{Ref: "f1", Kind: recall.FactReply, Speaker: lastRecallHint, QuotedText: "Ready at 3."}},
			}
		},
	}

	snapFn := func() AuthSnapshot { return AuthSnapshot{UserID: "user-1"} }
	recaller := newSessionRecaller(deps, snapFn).withMemory(deps, func() bool { return true }, func() time.Time { return now })

	// 1. Live directory ("build-red") ALWAYS beats alias ("build-red" -> "Shadow").
	facts, used, _, _, err := recaller.ReadWithMemory(t.Context(), recall.Query{
		Requests: []recall.FactRequest{{Kind: recall.KindReplies, TargetHint: "build-red", Limit: 3}},
	})
	if err != nil || facts.Status != recall.StatusOK || lastRecallHint != "build-red" {
		t.Fatalf("live directory must beat alias: hint=%q status=%v err=%v", lastRecallHint, facts.Status, err)
	}
	if len(used) != 0 {
		t.Fatalf("live directory match must emit 0 memory_used refs, got %+v", used)
	}

	// 2. Alias ("release team" -> "Atlas") resolves cleanly with memory_used and 0 sends.
	facts, used, entries, ver, err := recaller.ReadWithMemory(t.Context(), recall.Query{
		Requests: []recall.FactRequest{{Kind: recall.KindReplies, TargetHint: "release team", Limit: 3}},
	})
	if err != nil || facts.Status != recall.StatusOK || lastRecallHint != "Atlas" {
		t.Fatalf("expected alias rewrite to Atlas: hint=%q status=%v err=%v", lastRecallHint, facts.Status, err)
	}
	if len(used) != 1 || used[0].EntryID != "e-alias-1" || len(entries) != 1 || ver != 4 {
		t.Fatalf("unexpected memory_used=%+v entries=%+v ver=%d", used, entries, ver)
	}
	if deps.sends != 0 {
		t.Fatalf("recall must perform 0 sends, got %d", deps.sends)
	}

	// 3. Ambiguous "Atlas" across two projects returns StatusAmbiguous, 0 memory_used, 0 sends.
	ambiguousAtlas = true
	facts, used, _, _, err = recaller.ReadWithMemory(t.Context(), recall.Query{
		Requests: []recall.FactRequest{{Kind: recall.KindReplies, TargetHint: "release team", Limit: 3}},
	})
	if err != nil || facts.Status != recall.StatusAmbiguous || len(used) != 0 || deps.sends != 0 {
		t.Fatalf("ambiguous alias recall: status=%v used=%+v sends=%d err=%v", facts.Status, used, deps.sends, err)
	}

	// 4. delegateDispatcher.ResolveTarget: ambiguous alias returns ResolveOutcomeAmbiguous;
	//    unambiguous alias resolves through full live directory; pinned targets bypass alias.
	disp := newDelegateDispatcher(deps, snapFn, "sess-1").withMemory(deps, func() bool { return true }, func() time.Time { return now })
	res, err := disp.ResolveTarget(t.Context(), voiceproto.ResolveTargetRequest{TargetHint: "release team"})
	if err != nil || res.Outcome != voiceproto.ResolveOutcomeAmbiguous {
		t.Fatalf("expected ResolveOutcomeAmbiguous for ambiguous alias, got %+v err=%v", res, err)
	}
	ambiguousAtlas = false
	res, err = disp.ResolveTarget(t.Context(), voiceproto.ResolveTargetRequest{TargetHint: "release team"})
	if err != nil || res.Outcome != voiceproto.ResolveOutcomeResolved || res.Target == nil || res.Target.AgentID != "a-atlas" {
		t.Fatalf("expected resolved Atlas via alias, got %+v err=%v", res, err)
	}
	pinnedRes, err := disp.ResolveTarget(t.Context(), voiceproto.ResolveTargetRequest{
		TargetHint:        "release team",
		PinnedAgentID:     "a-pinned",
		PinnedFingerprint: "fp-pinned",
	})
	if err != nil || pinnedRes.Target == nil || pinnedRes.Target.AgentID != "a-pinned" {
		t.Fatalf("pinned target must never consult alias, got %+v err=%v", pinnedRes, err)
	}
}

func TestListAuthorizedMemorySummary_DeterministicAndFailClosed(t *testing.T) {
	now := time.Date(2026, 12, 23, 12, 0, 0, 0, time.UTC)
	snap := AuthSnapshot{UserID: "user-1"}
	projOK := "11111111-1111-1111-1111-111111111111"
	projRevoked := "22222222-2222-2222-2222-222222222222"

	deps := &p3MemoryDeps{
		memEnabled:     true,
		projectAllowed: map[string]string{projOK: "Alpha"},
		memStore: &p3MemoryStoreStub{
			listFn: func(_ context.Context, _ string, _ time.Time) (voicememory.ListResult, error) {
				return voicememory.ListResult{
					State: voicememory.State{MemoryVersion: 9},
					Entries: []voicememory.Entry{
						{
							ID: "e1", OwnerUserID: "user-1", Kind: voicememory.KindAlias,
							NormalizedKey: "release team", NormalizedValue: "Atlas",
							DisplayText: "By release team I mean Atlas", Pinned: true, UpdatedAt: now,
						},
						{
							ID: "e2", OwnerUserID: "user-1", ProjectID: projOK, ScopeKey: projOK,
							Kind: voicememory.KindPreference, NormalizedKey: "answer style", NormalizedValue: "concise",
							DisplayText: "Keep answers concise", UpdatedAt: now.Add(-time.Minute),
						},
						{
							ID: "e-revoked", OwnerUserID: "user-1", ProjectID: projRevoked, ScopeKey: projRevoked,
							Kind: voicememory.KindFact, NormalizedKey: "secret", NormalizedValue: "hidden",
							DisplayText: "Should never appear", UpdatedAt: now,
						},
					},
				}, nil
			},
		},
	}

	res := ListAuthorizedMemorySummary(t.Context(), deps, snap, now)
	if res.State != memory.StateActive || res.MemoryVersion != 9 || len(res.Entries) != 2 || len(res.Used) != 2 {
		t.Fatalf("unexpected summary result: %+v", res)
	}
	if !strings.Contains(res.Caption, "I remember 2 things:") ||
		!strings.Contains(res.Caption, "'release team' means Atlas (Global)") ||
		!strings.Contains(res.Caption, "Keep answers concise (Alpha)") {
		t.Fatalf("unexpected caption: %q", res.Caption)
	}
	if strings.Contains(res.Caption, "Should never appear") {
		t.Fatalf("revoked project entry leaked into summary: %q", res.Caption)
	}
}

// P2-D1: mid-loop hydrateCtx expiry during per-entry authz must return StateDegradedSlow.
func TestHydrateVoiceMemory_MidLoopAuthzTimeoutReportsDegradedSlow(t *testing.T) {
	now := time.Date(2026, 12, 23, 12, 0, 0, 0, time.UTC)
	projID := "11111111-1111-1111-1111-111111111111"
	deps := &p3MemoryDeps{
		memEnabled:     true,
		projectAllowed: map[string]string{projID: "Alpha"},
		projectDelay:   80 * time.Millisecond,
		memStore: &p3MemoryStoreStub{
			listFn: func(_ context.Context, _ string, _ time.Time) (voicememory.ListResult, error) {
				return voicememory.ListResult{
					State: voicememory.State{MemoryVersion: 3},
					Entries: []voicememory.Entry{{
						ID: "e1", OwnerUserID: "user-1", ProjectID: projID, ScopeKey: projID,
						Kind: voicememory.KindPreference, NormalizedKey: "style", NormalizedValue: "concise",
						DisplayText: "Concise", UpdatedAt: now,
					}},
				}, nil
			},
		},
	}
	cfg := memory.MemoryConfig{HydrationTimeout: 15 * time.Millisecond}
	got := HydrateVoiceMemory(t.Context(), deps, AuthSnapshot{UserID: "user-1"}, projID, cfg, now)
	if got.State != memory.StateDegradedSlow || got.Version != 0 || len(got.Entries) != 0 {
		t.Fatalf("expected StateDegradedSlow on mid-loop authz timeout, got %+v", got)
	}
}

// P2-D2: degraded snapshots in InvalidateMemory must not version-pin s.memoryVersion.
func TestInvalidateMemory_DegradedSnapshotDoesNotVersionPin(t *testing.T) {
	sess := voiceproto.NewSession(voiceproto.NewSimProvider(), voiceproto.NewSimDispatcher(nil), voiceproto.SessionConfig{
		SessionID: "vs_p2_d2",
	})
	sess.SetExtSubprotocol(true)
	sess.SetMemoryAllowed(true)
	sess.SetMemorySnapshot(memory.Snapshot{
		State:       memory.StateActive,
		Version:     4,
		LoadedCount: 1,
		Entries: []memory.HydratedEntry{{
			ID: "e1", Kind: "alias", Scope: "global", ScopeLabel: "Global",
			NormalizedKey: "release team", NormalizedValue: "Atlas", DisplayText: "Alias",
		}},
	})

	if !sess.InvalidateMemory(5, voiceproto.MemoryInvalidatedUpdated, nil, memory.Snapshot{State: memory.StateDegradedSlow}) {
		t.Fatal("InvalidateMemory returned false")
	}
	if got := sess.MemoryVersion(); got != 4 {
		t.Fatalf("degraded InvalidateMemory pinned MemoryVersion=%d, want 4", got)
	}
	if got := sess.MemorySnapshot(); got.State != memory.StateDegradedSlow || len(got.Entries) != 0 {
		t.Fatalf("expected degraded empty snapshot, got %+v", got)
	}
	if !sess.ApplyMemorySnapshot(memory.Snapshot{State: memory.StateActive, Version: 5, LoadedCount: 1}, false) {
		t.Fatal("healthy v5 snapshot should apply after degraded invalidation")
	}
	if got := sess.MemoryVersion(); got != 5 {
		t.Fatalf("MemoryVersion=%d, want 5", got)
	}
}

// P2-D3: HandleCreate must release "saving" proposal on transient 503 create errors.
type p3MemoryHTTPDeps struct {
	store    MemoryStore
	verifier ProposalVerifier
	now      time.Time
}

func (d *p3MemoryHTTPDeps) Store() MemoryStore             { return d.store }
func (d *p3MemoryHTTPDeps) MemoryExperimentEnabled() bool  { return true }
func (d *p3MemoryHTTPDeps) CheckOrigin(*http.Request) bool { return true }
func (d *p3MemoryHTTPDeps) RejectTestAdminWrite(http.ResponseWriter, *http.Request) bool {
	return false
}
func (d *p3MemoryHTTPDeps) AdmitUserRequest(*http.Request) AdmitResult {
	return AdmitResult{Status: http.StatusOK, Snapshot: AuthSnapshot{UserID: "user-1"}}
}
func (d *p3MemoryHTTPDeps) AuditActor(_ *http.Request, ownerUserID string) voicememory.AuditActor {
	return voicememory.AuditActor{PrincipalKind: "user", PrincipalID: ownerUserID}
}
func (d *p3MemoryHTTPDeps) CheckProjectRead(context.Context, *http.Request, string) (bool, string) {
	return true, "Alpha"
}
func (d *p3MemoryHTTPDeps) CheckAgentRead(context.Context, *http.Request, string) (bool, string) {
	return true, "Atlas"
}
func (d *p3MemoryHTTPDeps) ProposalVerifier() ProposalVerifier                          { return d.verifier }
func (d *p3MemoryHTTPDeps) PublishMemoryChanged(context.Context, string, int64, string) {}
func (d *p3MemoryHTTPDeps) EmitAuditEvent(*http.Request, MemoryAuditEvent)              {}
func (d *p3MemoryHTTPDeps) Now() time.Time                                              { return d.now }

type trackingProposalVerifier struct {
	beginFn     func(ProposalVerifyRequest) ProposalVerifyOutcome
	releaseFn   func()
	markSavedFn func()
}

func (v *trackingProposalVerifier) BeginSave(_ context.Context, req ProposalVerifyRequest) ProposalVerifyOutcome {
	return v.beginFn(req)
}

func (v *trackingProposalVerifier) MarkSaved(_ context.Context, _, _ string) {
	if v.markSavedFn != nil {
		v.markSavedFn()
	}
}

func (v *trackingProposalVerifier) ReleaseSave(_ context.Context, _, _ string) {
	if v.releaseFn != nil {
		v.releaseFn()
	}
}

func TestMemoryHandler_HandleCreate_ReleasesProposalOn503Unavailable(t *testing.T) {
	now := time.Date(2026, 12, 23, 12, 0, 0, 0, time.UTC)
	failFirst := true
	storeStub := &p3MemoryStoreStub{
		versionFn: func(_ context.Context, ownerUserID string) (voicememory.State, error) {
			return voicememory.State{OwnerUserID: ownerUserID, MemoryVersion: 1}, nil
		},
		createFn: func(_ context.Context, in voicememory.CreateInput, now time.Time) (voicememory.MutationResult, error) {
			if failFirst {
				failFirst = false
				return voicememory.MutationResult{}, errors.New("transient db unavailable")
			}
			return voicememory.MutationResult{
				Entry: voicememory.Entry{
					ID: "e-new", OwnerUserID: in.OwnerUserID, Kind: in.Kind,
					NormalizedKey: in.NormalizedKey, NormalizedValue: in.NormalizedValue,
					DisplayText: in.DisplayText, RefKind: in.RefKind, SourceKind: in.SourceKind,
					Revision: 1, CreatedAt: now, UpdatedAt: now,
				},
				MemoryVersion: 2,
			}, nil
		},
	}

	var released, saved int
	verifier := &trackingProposalVerifier{
		beginFn:     func(ProposalVerifyRequest) ProposalVerifyOutcome { return ProposalValid },
		releaseFn:   func() { released++ },
		markSavedFn: func() { saved++ },
	}
	h := NewMemoryHandler(&p3MemoryHTTPDeps{store: storeStub, verifier: verifier, now: now})

	body := `{"kind":"alias","key":"release team","value":"Atlas","display_text":"By release team I mean Atlas","scope":"global","proposal_id":"prop_1","proposal_memory_version":1}`
	req1 := httptest.NewRequest(http.MethodPost, "/api/v1/voice/memory", bytes.NewBufferString(body))
	req1.Header.Set("Content-Type", "application/json")
	w1 := httptest.NewRecorder()
	h.HandleCreate(w1, req1)
	if w1.Code != http.StatusServiceUnavailable {
		t.Fatalf("first create status = %d, want 503; body=%s", w1.Code, w1.Body.String())
	}
	if released != 1 || saved != 0 {
		t.Fatalf("503 create must release proposal reservation: released=%d saved=%d", released, saved)
	}

	req2 := httptest.NewRequest(http.MethodPost, "/api/v1/voice/memory", bytes.NewBufferString(body))
	req2.Header.Set("Content-Type", "application/json")
	w2 := httptest.NewRecorder()
	h.HandleCreate(w2, req2)
	if w2.Code != http.StatusCreated {
		t.Fatalf("retry create status = %d, want 201; body=%s", w2.Code, w2.Body.String())
	}
	if saved != 1 {
		t.Fatalf("expected MarkSaved called once on retry, got %d", saved)
	}
}
