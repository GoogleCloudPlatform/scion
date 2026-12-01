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

package entadapter

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/GoogleCloudPlatform/scion/pkg/messages"
	"github.com/GoogleCloudPlatform/scion/pkg/msgaction"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
)

func newSecretRequestTestStore(t *testing.T) (*CompositeStore, string, string) {
	t.Helper()
	cs := newTestCompositeStore(t)
	ctx := context.Background()
	projID := uuid.New().String()
	if err := cs.CreateProject(ctx, &store.Project{
		ID:   projID,
		Slug: "sr-proj-" + projID[:8],
		Name: "SR Project",
	}); err != nil {
		t.Fatalf("CreateProject: %v", err)
	}
	agentID := uuid.New().String()
	if err := cs.CreateAgent(ctx, &store.Agent{
		ID:        agentID,
		Slug:      "sr-agent",
		Name:      "sr-agent",
		ProjectID: projID,
		Phase:     "running",
	}); err != nil {
		t.Fatalf("CreateAgent: %v", err)
	}
	return cs, projID, agentID
}

func makeSecretRequestPromptInput(projID, agentID string, update bool, now time.Time, reqs ...messages.SecretRequest) *store.SecretRequestPromptInput {
	msgID := uuid.New().String()
	return &store.SecretRequestPromptInput{
		Message: &store.Message{
			ID:          msgID,
			ProjectID:   projID,
			Sender:      "agent:sr-agent",
			SenderID:    agentID,
			Recipient:   "user:alice@example.com",
			RecipientID: uuid.New().String(),
		},
		Intro:         "Need credentials",
		ProjectName:   "SR Project",
		StandaloneURL: "https://hub.example/secret-requests/" + msgID,
		AgentID:       agentID,
		AgentName:     "sr-agent",
		Requests:      reqs,
		Update:        update,
		Now:           now,
	}
}

func TestSecretRequestStore_CreateVersioningAndUpdate(t *testing.T) {
	ctx := context.Background()
	cs, projID, agentID := newSecretRequestTestStore(t)
	now := time.Now().UTC().Truncate(time.Microsecond)

	// v1 created cleanly
	res1, err := cs.CreateSecretRequestPrompt(ctx, makeSecretRequestPromptInput(projID, agentID, false, now,
		messages.SecretRequest{Key: "GITHUB_TOKEN", KeyNorm: "GITHUB_TOKEN", Description: "PAT", SecretType: "environment"},
		messages.SecretRequest{Key: "DEPLOY_KEY", KeyNorm: "DEPLOY_KEY", Description: "SSH", SecretType: "file", Target: "~/.ssh/id_ed25519"},
	))
	if err != nil {
		t.Fatalf("CreateSecretRequestPrompt v1: %v", err)
	}
	if len(res1.Requests) != 2 {
		t.Fatalf("want 2 requests, got %d", len(res1.Requests))
	}
	if res1.Requests[0].Row.Version != 1 || res1.Requests[1].Row.Version != 1 {
		t.Fatalf("want v1 for both, got %d and %d", res1.Requests[0].Row.Version, res1.Requests[1].Row.Version)
	}
	if res1.Message.Type != messages.TypeSecretRequest {
		t.Fatalf("message type = %q, want %q", res1.Message.Type, messages.TypeSecretRequest)
	}

	// Re-sending pending key without --update fails with SecretRequestKeyPendingError
	_, err = cs.CreateSecretRequestPrompt(ctx, makeSecretRequestPromptInput(projID, agentID, false, now.Add(time.Second),
		messages.SecretRequest{Key: "github_token", KeyNorm: "GITHUB_TOKEN", Description: "PAT2", SecretType: "environment"},
	))
	var pendingErr *store.SecretRequestKeyPendingError
	if !errors.As(err, &pendingErr) {
		t.Fatalf("want SecretRequestKeyPendingError, got %v", err)
	}
	if len(pendingErr.Existing) != 1 || pendingErr.Existing[0].Version != 1 {
		t.Fatalf("unexpected pendingErr.Existing: %+v", pendingErr.Existing)
	}

	// Re-sending with --update replaces ONLY the named key (GITHUB_TOKEN -> v2), leaving DEPLOY_KEY pending
	res2, err := cs.CreateSecretRequestPrompt(ctx, makeSecretRequestPromptInput(projID, agentID, true, now.Add(2*time.Second),
		messages.SecretRequest{Key: "GITHUB_TOKEN", KeyNorm: "GITHUB_TOKEN", Description: "PAT v2", SecretType: "environment"},
	))
	if err != nil {
		t.Fatalf("CreateSecretRequestPrompt v2 (--update): %v", err)
	}
	if res2.Requests[0].Row.Version != 2 {
		t.Fatalf("want v2, got %d", res2.Requests[0].Row.Version)
	}
	if res2.Requests[0].Replaced == nil || res2.Requests[0].Replaced.Status != store.SecretRequestStatusReplaced {
		t.Fatalf("expected replaced v1, got %+v", res2.Requests[0].Replaced)
	}

	v1Row, err := cs.GetSecretRequest(ctx, res1.Requests[0].Row.ID)
	if err != nil {
		t.Fatalf("GetSecretRequest v1: %v", err)
	}
	if v1Row.Status != store.SecretRequestStatusReplaced || v1Row.ReplacedByID != res2.Requests[0].Row.ID {
		t.Fatalf("v1 not marked replaced: status=%s replacedBy=%s", v1Row.Status, v1Row.ReplacedByID)
	}
	deployRow, err := cs.GetSecretRequest(ctx, res1.Requests[1].Row.ID)
	if err != nil {
		t.Fatalf("GetSecretRequest deploy: %v", err)
	}
	if deployRow.Status != store.SecretRequestStatusPending {
		t.Fatalf("DEPLOY_KEY should remain pending, got %s", deployRow.Status)
	}
}

func TestSecretRequestStore_FulfillClaimFinishRollbackAndTerminalRepost(t *testing.T) {
	ctx := context.Background()
	cs, projID, agentID := newSecretRequestTestStore(t)
	now := time.Now().UTC().Truncate(time.Microsecond)

	res, err := cs.CreateSecretRequestPrompt(ctx, makeSecretRequestPromptInput(projID, agentID, false, now,
		messages.SecretRequest{Key: "API_KEY", KeyNorm: "API_KEY", Description: "key", SecretType: "environment"},
	))
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	row := res.Requests[0].Row

	// Claim succeeds
	claim, err := cs.ClaimSecretRequestsForFulfill(ctx, &store.ClaimSecretRequestsInput{
		MessageID:      row.MessageID,
		RowIDs:         []string{row.ID},
		UserID:         "user-1",
		UserName:       "Alice",
		UserEmail:      "alice@example.com",
		Surface:        store.SecretRequestSurfaceStandalonePage,
		IdempotencyKey: "idem-1",
		Now:            now.Add(time.Second),
	})
	if err != nil || claim.Conflict != nil || len(claim.Claimed) != 1 {
		t.Fatalf("claim failed: err=%v claim=%+v", err, claim)
	}

	// Second concurrent claim sees submitting conflict
	claim2, err := cs.ClaimSecretRequestsForFulfill(ctx, &store.ClaimSecretRequestsInput{
		MessageID: row.MessageID,
		RowIDs:    []string{row.ID},
		UserID:    "user-2",
		UserName:  "Bob",
		Now:       now.Add(2 * time.Second),
	})
	if err != nil {
		t.Fatalf("claim2 err: %v", err)
	}
	if claim2.Conflict == nil || claim2.Conflict.Status != store.SecretRequestStatusFulfilling {
		t.Fatalf("want fulfilling conflict, got %+v", claim2)
	}

	// --update during fulfilling fails with SecretRequestSubmittingError
	_, err = cs.CreateSecretRequestPrompt(ctx, makeSecretRequestPromptInput(projID, agentID, true, now.Add(2*time.Second),
		messages.SecretRequest{Key: "API_KEY", KeyNorm: "API_KEY", Description: "key2", SecretType: "environment"},
	))
	var subErr *store.SecretRequestSubmittingError
	if !errors.As(err, &subErr) {
		t.Fatalf("want SecretRequestSubmittingError, got %v", err)
	}

	// Rollback returns to pending
	n, err := cs.RollbackSecretRequestClaim(ctx, &store.RollbackSecretRequestClaimInput{
		MessageID: row.MessageID,
		RowIDs:    []string{row.ID},
		UserID:    "user-1",
		ClaimedAt: claim.ClaimedAt,
	})
	if err != nil || n != 1 {
		t.Fatalf("rollback: n=%d err=%v", n, err)
	}

	// Re-claim and finish
	claim3, err := cs.ClaimSecretRequestsForFulfill(ctx, &store.ClaimSecretRequestsInput{
		MessageID:      row.MessageID,
		RowIDs:         []string{row.ID},
		UserID:         "user-1",
		UserName:       "Alice",
		UserEmail:      "alice@example.com",
		Surface:        store.SecretRequestSurfaceStandalonePage,
		IdempotencyKey: "idem-1",
		Now:            now.Add(3 * time.Second),
	})
	if err != nil || claim3.Conflict != nil {
		t.Fatalf("claim3: err=%v claim=%+v", err, claim3)
	}
	fin, err := cs.FinishSecretRequestFulfill(ctx, &store.FinishSecretRequestFulfillInput{
		MessageID:      row.MessageID,
		RowIDs:         []string{row.ID},
		UserID:         "user-1",
		ClaimedAt:      claim3.ClaimedAt,
		Surface:        store.SecretRequestSurfaceStandalonePage,
		IdempotencyKey: "idem-1",
		SecretVersions: map[string]int{row.ID: 4},
		Now:            now.Add(4 * time.Second),
	})
	if err != nil || fin.Conflict != nil || len(fin.Rows) != 1 || fin.Rows[0].Status != store.SecretRequestStatusFulfilled || fin.Rows[0].SecretVersion != 4 {
		t.Fatalf("finish: err=%v fin=%+v", err, fin)
	}

	// Idempotent replay by same user returns Replayed=true
	replay, err := cs.ClaimSecretRequestsForFulfill(ctx, &store.ClaimSecretRequestsInput{
		MessageID:      row.MessageID,
		RowIDs:         []string{row.ID},
		UserID:         "user-1",
		IdempotencyKey: "idem-1",
		Now:            now.Add(5 * time.Second),
	})
	if err != nil || !replay.Replayed {
		t.Fatalf("want replayed=true, got err=%v replay=%+v", err, replay)
	}

	// Plain send after fulfill automatically creates v2 without --update (S1)
	res2, err := cs.CreateSecretRequestPrompt(ctx, makeSecretRequestPromptInput(projID, agentID, false, now.Add(6*time.Second),
		messages.SecretRequest{Key: "API_KEY", KeyNorm: "API_KEY", Description: "rotate", SecretType: "environment"},
	))
	if err != nil {
		t.Fatalf("re-ask after fulfill: %v", err)
	}
	if res2.Requests[0].Row.Version != 2 {
		t.Fatalf("want v2 after fulfill, got %d", res2.Requests[0].Row.Version)
	}
	// v1 keeps fulfilled status while linking replaced_by_id
	v1After, err := cs.GetSecretRequest(ctx, row.ID)
	if err != nil {
		t.Fatalf("get v1: %v", err)
	}
	if v1After.Status != store.SecretRequestStatusFulfilled || v1After.ReplacedByID != res2.Requests[0].Row.ID {
		t.Fatalf("v1 should stay fulfilled with replaced_by_id set, got status=%s replacedBy=%s", v1After.Status, v1After.ReplacedByID)
	}
}

func TestSecretRequestStore_WithdrawDismissSweeperAndDeleteHooks(t *testing.T) {
	ctx := context.Background()
	cs, projID, agentID := newSecretRequestTestStore(t)
	now := time.Now().UTC().Truncate(time.Microsecond)

	// Create 2-key card
	if _, err := cs.CreateSecretRequestPrompt(ctx, makeSecretRequestPromptInput(projID, agentID, false, now,
		messages.SecretRequest{Key: "K1", KeyNorm: "K1", SecretType: "environment"},
		messages.SecretRequest{Key: "K2", KeyNorm: "K2", SecretType: "environment"},
	)); err != nil {
		t.Fatalf("create: %v", err)
	}

	// Withdraw K1 with wholeSet=true withdraws both K1 and K2
	wd, err := cs.WithdrawSecretRequests(ctx, &store.WithdrawSecretRequestsInput{
		AgentID:  agentID,
		Keys:     []string{"K1"},
		WholeSet: true,
		Reason:   "not needed",
		Now:      now.Add(time.Second),
	})
	if err != nil || len(wd.Withdrawn) != 2 {
		t.Fatalf("withdraw wholeSet: err=%v wd=%+v", err, wd)
	}

	// Repeat withdraw reports alreadyWithdrawn
	wd2, err := cs.WithdrawSecretRequests(ctx, &store.WithdrawSecretRequestsInput{
		AgentID: agentID,
		Keys:    []string{"K1"},
		Now:     now.Add(2 * time.Second),
	})
	if err != nil || len(wd2.AlreadyWithdrawn) != 1 || len(wd2.Withdrawn) != 0 {
		t.Fatalf("repeat withdraw: err=%v wd2=%+v", err, wd2)
	}

	// Create v2 and dismiss subset
	res2, err := cs.CreateSecretRequestPrompt(ctx, makeSecretRequestPromptInput(projID, agentID, false, now.Add(3*time.Second),
		messages.SecretRequest{Key: "K1", KeyNorm: "K1", SecretType: "environment"},
		messages.SecretRequest{Key: "K2", KeyNorm: "K2", SecretType: "environment"},
	))
	if err != nil {
		t.Fatalf("create v2: %v", err)
	}
	dsm, err := cs.DismissSecretRequests(ctx, &store.DismissSecretRequestsInput{
		MessageID: res2.Requests[0].Row.MessageID,
		RowIDs:    []string{res2.Requests[0].Row.ID},
		UserID:    "user-bob",
		UserName:  "Bob",
		Reason:    "use shared",
		Surface:   store.SecretRequestSurfaceNative,
		Now:       now.Add(4 * time.Second),
	})
	if err != nil || len(dsm.Dismissed) != 1 {
		t.Fatalf("dismiss subset: err=%v dsm=%+v", err, dsm)
	}

	// Sweeper recovers stale claim on K2, then expires it
	claim, err := cs.ClaimSecretRequestsForFulfill(ctx, &store.ClaimSecretRequestsInput{
		MessageID: res2.Requests[1].Row.MessageID,
		RowIDs:    []string{res2.Requests[1].Row.ID},
		UserID:    "user-alice",
		Now:       now.Add(5 * time.Second),
	})
	if err != nil || len(claim.Claimed) != 1 {
		t.Fatalf("claim K2: %v", err)
	}
	sweepNow := now.Add(5*time.Second + msgaction.SecretRequestClaimTTL)
	rec, err := cs.RecoverStaleSecretRequestClaims(ctx, sweepNow.Add(-msgaction.SecretRequestClaimTTL), sweepNow, 10)
	if err != nil || len(rec) != 1 || rec[0].Status != store.SecretRequestStatusPending {
		t.Fatalf("recover stale claim: err=%v rec=%+v", err, rec)
	}
	exp, err := cs.ExpireSecretRequests(ctx, now.Add(msgaction.SecretRequestTTL+time.Hour), 10)
	if err != nil || len(exp) != 1 || exp[0].Status != store.SecretRequestStatusExpired {
		t.Fatalf("expire: err=%v exp=%+v", err, exp)
	}

	// Create v3 and test hard-delete withdraw (rows retained) + project delete (rows removed)
	res3, err := cs.CreateSecretRequestPrompt(ctx, makeSecretRequestPromptInput(projID, agentID, false, now.Add(10*time.Second),
		messages.SecretRequest{Key: "K3", KeyNorm: "K3", SecretType: "environment"},
	))
	if err != nil {
		t.Fatalf("create K3: %v", err)
	}
	hd, err := cs.WithdrawAgentSecretRequestsOnDelete(ctx, agentID, now.Add(11*time.Second))
	if err != nil || len(hd) != 1 || hd[0].WithdrawnReason != "agent deleted" || hd[0].WithdrawnBy != store.SecretRequestWithdrawnByHub {
		t.Fatalf("hard-delete withdraw: err=%v hd=%+v", err, hd)
	}
	// Row still exists!
	if _, err := cs.GetSecretRequest(ctx, res3.Requests[0].Row.ID); err != nil {
		t.Fatalf("row should be retained after agent delete: %v", err)
	}
	// Project delete removes all rows for project
	deleted, err := cs.DeleteProjectSecretRequests(ctx, projID)
	if err != nil || deleted < 5 {
		t.Fatalf("DeleteProjectSecretRequests: deleted=%d err=%v", deleted, err)
	}
	if _, err := cs.GetSecretRequest(ctx, res3.Requests[0].Row.ID); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("want ErrNotFound after project delete, got %v", err)
	}
}

// TestSecretRequestStore_FinishConflictRollsBackEarlierRows verifies N1: when a
// multi-key card's FinishSecretRequestFulfill loses the CAS on a later row,
// earlier rows updated in the same transaction are rolled back.
func TestSecretRequestStore_FinishConflictRollsBackEarlierRows(t *testing.T) {
	ctx := context.Background()
	cs, projID, agentID := newSecretRequestTestStore(t)
	now := time.Now().UTC().Truncate(time.Microsecond)

	res, err := cs.CreateSecretRequestPrompt(ctx, makeSecretRequestPromptInput(projID, agentID, false, now,
		messages.SecretRequest{Key: "M1", KeyNorm: "M1", SecretType: "environment"},
		messages.SecretRequest{Key: "M2", KeyNorm: "M2", SecretType: "environment"},
	))
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	r1, r2 := res.Requests[0].Row, res.Requests[1].Row
	claim, err := cs.ClaimSecretRequestsForFulfill(ctx, &store.ClaimSecretRequestsInput{
		MessageID: r1.MessageID,
		RowIDs:    []string{r1.ID, r2.ID},
		UserID:    "user-1",
		UserName:  "Alice",
		Now:       now.Add(time.Second),
	})
	if err != nil || claim.Conflict != nil || len(claim.Claimed) != 2 {
		t.Fatalf("claim: err=%v claim=%+v", err, claim)
	}

	// Simulate r2 losing its claim (rolled back to pending) while r1 stays fulfilling.
	if _, err := cs.RollbackSecretRequestClaim(ctx, &store.RollbackSecretRequestClaimInput{
		MessageID: r1.MessageID,
		RowIDs:    []string{r2.ID},
		UserID:    "user-1",
		ClaimedAt: claim.ClaimedAt,
	}); err != nil {
		t.Fatalf("rollback r2: %v", err)
	}

	fin, err := cs.FinishSecretRequestFulfill(ctx, &store.FinishSecretRequestFulfillInput{
		MessageID:      r1.MessageID,
		RowIDs:         []string{r1.ID, r2.ID},
		UserID:         "user-1",
		ClaimedAt:      claim.ClaimedAt,
		SecretVersions: map[string]int{r1.ID: 1, r2.ID: 1},
		Now:            now.Add(2 * time.Second),
	})
	if err != nil {
		t.Fatalf("finish err: %v", err)
	}
	if fin.Conflict == nil || fin.Conflict.ID != r2.ID {
		t.Fatalf("expected conflict on r2, got %+v", fin)
	}
	// Critical N1 check: r1 MUST NOT have been committed as fulfilled.
	r1After, err := cs.GetSecretRequest(ctx, r1.ID)
	if err != nil {
		t.Fatalf("get r1: %v", err)
	}
	if r1After.Status != store.SecretRequestStatusFulfilling {
		t.Fatalf("r1 should remain fulfilling after tx rollback, got %s", r1After.Status)
	}
}

// TestSecretRequestStore_FinishRequiresMatchingClaimedAt verifies that
// FinishSecretRequestFulfill checks ClaimedAtEQ in its compare-and-set: after
// a stale claim is recovered and the SAME user claims again at a later
// ClaimedAt, finishing with the first ClaimedAt must conflict.
func TestSecretRequestStore_FinishRequiresMatchingClaimedAt(t *testing.T) {
	ctx := context.Background()
	cs, projID, agentID := newSecretRequestTestStore(t)
	now := time.Now().UTC().Truncate(time.Microsecond)

	res, err := cs.CreateSecretRequestPrompt(ctx, makeSecretRequestPromptInput(projID, agentID, false, now,
		messages.SecretRequest{Key: "CLAIM_TS_KEY", KeyNorm: "CLAIM_TS_KEY", SecretType: "environment"},
	))
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	row := res.Requests[0].Row

	// 1. First claim by user-1 at t1.
	t1 := now.Add(time.Second)
	claim1, err := cs.ClaimSecretRequestsForFulfill(ctx, &store.ClaimSecretRequestsInput{
		MessageID: row.MessageID,
		RowIDs:    []string{row.ID},
		UserID:    "user-1",
		UserName:  "Alice",
		Now:       t1,
	})
	if err != nil || claim1.Conflict != nil || len(claim1.Claimed) != 1 {
		t.Fatalf("claim1: err=%v claim=%+v", err, claim1)
	}

	// 2. Recover stale claim past ClaimTTL.
	sweepNow := t1.Add(msgaction.SecretRequestClaimTTL + time.Second)
	rec, err := cs.RecoverStaleSecretRequestClaims(ctx, sweepNow.Add(-msgaction.SecretRequestClaimTTL), sweepNow, 10)
	if err != nil || len(rec) != 1 {
		t.Fatalf("recover: err=%v rec=%+v", err, rec)
	}

	// 3. Second claim by the SAME user-1 at t2 > t1.
	t2 := t1.Add(msgaction.SecretRequestClaimTTL + 2*time.Second)
	claim2, err := cs.ClaimSecretRequestsForFulfill(ctx, &store.ClaimSecretRequestsInput{
		MessageID: row.MessageID,
		RowIDs:    []string{row.ID},
		UserID:    "user-1",
		UserName:  "Alice",
		Now:       t2,
	})
	if err != nil || claim2.Conflict != nil || len(claim2.Claimed) != 1 {
		t.Fatalf("claim2: err=%v claim=%+v", err, claim2)
	}
	if claim2.ClaimedAt.Equal(claim1.ClaimedAt) {
		t.Fatalf("expected distinct ClaimedAt timestamps, both %v", claim1.ClaimedAt)
	}

	// 4. Finish using the stale first ClaimedAt MUST conflict (fails if ClaimedAtEQ is removed).
	fin, err := cs.FinishSecretRequestFulfill(ctx, &store.FinishSecretRequestFulfillInput{
		MessageID:      row.MessageID,
		RowIDs:         []string{row.ID},
		UserID:         "user-1",
		ClaimedAt:      claim1.ClaimedAt,
		SecretVersions: map[string]int{row.ID: 1},
		Now:            t2.Add(time.Second),
	})
	if err != nil {
		t.Fatalf("finish with stale ClaimedAt err: %v", err)
	}
	if fin.Conflict == nil {
		t.Fatalf("expected conflict when finishing with stale ClaimedAt, got success: %+v", fin)
	}
	got, err := cs.GetSecretRequest(ctx, row.ID)
	if err != nil {
		t.Fatalf("get row: %v", err)
	}
	if got.Status != store.SecretRequestStatusFulfilling {
		t.Fatalf("expected row to remain fulfilling, got %q", got.Status)
	}
}

// TestSecretRequestStore_DismissWhileFulfillingReturnsSubmitting verifies that
// DismissSecretRequests refuses to dismiss a card when a targeted row is
// currently claimed (StatusFulfilling), returning Submitting so the handler
// answers 409 submitting. Fails if the StatusFulfilling guard is removed.
func TestSecretRequestStore_DismissWhileFulfillingReturnsSubmitting(t *testing.T) {
	ctx := context.Background()
	cs, projID, agentID := newSecretRequestTestStore(t)
	now := time.Now().UTC().Truncate(time.Microsecond)

	res, err := cs.CreateSecretRequestPrompt(ctx, makeSecretRequestPromptInput(projID, agentID, false, now,
		messages.SecretRequest{Key: "BUSY_DISMISS_KEY", KeyNorm: "BUSY_DISMISS_KEY", SecretType: "environment"},
	))
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	row := res.Requests[0].Row

	claim, err := cs.ClaimSecretRequestsForFulfill(ctx, &store.ClaimSecretRequestsInput{
		MessageID: row.MessageID,
		RowIDs:    []string{row.ID},
		UserID:    "user-1",
		UserName:  "Alice",
		Now:       now.Add(time.Second),
	})
	if err != nil || claim.Conflict != nil || len(claim.Claimed) != 1 {
		t.Fatalf("claim: err=%v claim=%+v", err, claim)
	}

	dsm, err := cs.DismissSecretRequests(ctx, &store.DismissSecretRequestsInput{
		MessageID: row.MessageID,
		UserID:    "user-2",
		UserName:  "Bob",
		Reason:    "dismiss while fulfilling",
		Now:       now.Add(2 * time.Second),
	})
	if err != nil {
		t.Fatalf("dismiss err: %v", err)
	}
	if dsm.Submitting == nil || dsm.Submitting.ID != row.ID {
		t.Fatalf("expected Submitting=%s, got %+v", row.ID, dsm)
	}
	if len(dsm.Dismissed) != 0 {
		t.Fatalf("expected 0 dismissed rows while fulfilling, got %d", len(dsm.Dismissed))
	}
	got, err := cs.GetSecretRequest(ctx, row.ID)
	if err != nil {
		t.Fatalf("get row: %v", err)
	}
	if got.Status != store.SecretRequestStatusFulfilling {
		t.Fatalf("expected row to remain fulfilling, got %q", got.Status)
	}
}

func TestSecretRequestStore_ListOpenAndResolved(t *testing.T) {
	ctx := context.Background()
	cs, projA, agentA := newSecretRequestTestStore(t)

	// Create a second project + agent outside projA.
	projB := uuid.New().String()
	if err := cs.CreateProject(ctx, &store.Project{ID: projB, Slug: "sr-proj-b", Name: "SR Proj B"}); err != nil {
		t.Fatalf("create project B: %v", err)
	}
	agentB := uuid.New().String()
	if err := cs.CreateAgent(ctx, &store.Agent{ID: agentB, Slug: "sr-agent-b", Name: "SR Agent B", ProjectID: projB}); err != nil {
		t.Fatalf("create agent B: %v", err)
	}

	aliceID := uuid.New().String()
	bobID := uuid.New().String()
	dmAlice, err := messages.DMConversationKey("agent", agentB, "user", aliceID)
	if err != nil {
		t.Fatalf("dmAlice: %v", err)
	}
	dmBob, err := messages.DMConversationKey("agent", agentB, "user", bobID)
	if err != nil {
		t.Fatalf("dmBob: %v", err)
	}

	base := time.Now().UTC().Truncate(time.Microsecond)

	// 1. Open pending in projA (t0).
	openProjA, err := cs.CreateSecretRequestPrompt(ctx, makeSecretRequestPromptInput(projA, agentA, false, base,
		messages.SecretRequest{Key: "KEY_OPEN_A", KeyNorm: "KEY_OPEN_A", SecretType: "environment"},
	))
	if err != nil {
		t.Fatalf("create openProjA: %v", err)
	}
	rowOpenA := openProjA.Requests[0].Row

	// 2. Open fulfilling in projA (t0+1s).
	fulfillingIn := makeSecretRequestPromptInput(projA, agentA, false, base.Add(time.Second),
		messages.SecretRequest{Key: "KEY_FULFILLING_A", KeyNorm: "KEY_FULFILLING_A", SecretType: "environment"},
	)
	fulfillingRes, err := cs.CreateSecretRequestPrompt(ctx, fulfillingIn)
	if err != nil {
		t.Fatalf("create fulfilling: %v", err)
	}
	rowFulfilling := fulfillingRes.Requests[0].Row
	if _, err := cs.ClaimSecretRequestsForFulfill(ctx, &store.ClaimSecretRequestsInput{
		MessageID: rowFulfilling.MessageID,
		RowIDs:    []string{rowFulfilling.ID},
		UserID:    aliceID,
		UserName:  "Alice",
		Now:       base.Add(2 * time.Second),
	}); err != nil {
		t.Fatalf("claim: %v", err)
	}

	// 3. Expired pending in projA (expires_at <= now).
	expiredIn := makeSecretRequestPromptInput(projA, agentA, false, base.Add(-2*time.Hour),
		messages.SecretRequest{Key: "KEY_EXPIRED_A", KeyNorm: "KEY_EXPIRED_A", SecretType: "environment"},
	)
	expiredIn.TTL = time.Hour // expired 1h ago
	if _, err := cs.CreateSecretRequestPrompt(ctx, expiredIn); err != nil {
		t.Fatalf("create expired: %v", err)
	}

	// 4. Open DM in projB addressed to Alice (outside projA, should be visible to Alice via DM predicate).
	dmAliceIn := makeSecretRequestPromptInput(projB, agentB, false, base.Add(3*time.Second),
		messages.SecretRequest{Key: "KEY_DM_ALICE", KeyNorm: "KEY_DM_ALICE", SecretType: "environment"},
	)
	dmAliceIn.Message.ConversationID = ensureTestConversationForChatKey(t, cs, projB, dmAlice)
	dmAliceRes, err := cs.CreateSecretRequestPrompt(ctx, dmAliceIn)
	if err != nil {
		t.Fatalf("create dmAlice: %v", err)
	}
	rowDMAlice := dmAliceRes.Requests[0].Row

	// 5. Open DM in projB addressed to Bob (must NOT appear for Alice).
	dmBobIn := makeSecretRequestPromptInput(projB, agentB, false, base.Add(4*time.Second),
		messages.SecretRequest{Key: "KEY_DM_BOB", KeyNorm: "KEY_DM_BOB", SecretType: "environment"},
	)
	dmBobIn.Message.ConversationID = ensureTestConversationForChatKey(t, cs, projB, dmBob)
	if _, err := cs.CreateSecretRequestPrompt(ctx, dmBobIn); err != nil {
		t.Fatalf("create dmBob: %v", err)
	}

	// Verify ListOpenSecretRequests for Alice with member project [projA]:
	openGot, err := cs.ListOpenSecretRequests(ctx, []string{projA}, aliceID, base.Add(5*time.Second), 10)
	if err != nil {
		t.Fatalf("ListOpenSecretRequests: %v", err)
	}
	if len(openGot) != 3 {
		t.Fatalf("expected 3 open rows (dmAlice, fulfillingA, openA), got %d", len(openGot))
	}
	// Newest first: dmAlice (t+3s), fulfillingA (t+1s), openA (t+0s).
	if openGot[0].ID != rowDMAlice.ID || openGot[1].ID != rowFulfilling.ID || openGot[2].ID != rowOpenA.ID {
		t.Fatalf("unexpected open order: got [%s, %s, %s]", openGot[0].ID, openGot[1].ID, openGot[2].ID)
	}

	// Empty scope returns empty slice.
	emptyGot, err := cs.ListOpenSecretRequests(ctx, nil, "", base.Add(5*time.Second), 10)
	if err != nil || len(emptyGot) != 0 {
		t.Fatalf("expected empty open result, got len=%d err=%v", len(emptyGot), err)
	}

	// Create resolved rows: dismissed (t+10s), replaced (excluded), fulfilled (t+20s).
	// Dismiss rowOpenA at t+10s.
	if _, err := cs.DismissSecretRequests(ctx, &store.DismissSecretRequestsInput{
		MessageID: rowOpenA.MessageID,
		UserID:    aliceID,
		UserName:  "Alice",
		Reason:    "nope",
		Now:       base.Add(10 * time.Second),
	}); err != nil {
		t.Fatalf("dismiss: %v", err)
	}

	// Create and replace a key in projA (the replaced v1 must NOT appear in ListResolvedSecretRequests).
	replV1, err := cs.CreateSecretRequestPrompt(ctx, makeSecretRequestPromptInput(projA, agentA, false, base.Add(11*time.Second),
		messages.SecretRequest{Key: "KEY_REPL", KeyNorm: "KEY_REPL", SecretType: "environment"},
	))
	if err != nil {
		t.Fatalf("create replV1: %v", err)
	}
	if _, err := cs.CreateSecretRequestPrompt(ctx, makeSecretRequestPromptInput(projA, agentA, true, base.Add(12*time.Second),
		messages.SecretRequest{Key: "KEY_REPL", KeyNorm: "KEY_REPL", SecretType: "environment"},
	)); err != nil {
		t.Fatalf("create replV2: %v", err)
	}
	_ = replV1

	// Withdraw dmAlice at t+20s.
	if _, err := cs.WithdrawSecretRequests(ctx, &store.WithdrawSecretRequestsInput{
		AgentID: agentB,
		Keys:    []string{"KEY_DM_ALICE"},
		Reason:  "no longer needed",
		Now:     base.Add(20 * time.Second),
	}); err != nil {
		t.Fatalf("withdraw dmAlice: %v", err)
	}

	// ListResolvedSecretRequests for Alice: newest resolved_at first -> dmAlice (t+20s), rowOpenA (t+10s).
	resPage1, err := cs.ListResolvedSecretRequests(ctx, store.SecretRequestHistoryQuery{
		ProjectIDs: []string{projA},
		ViewerID:   aliceID,
		Limit:      1,
	})
	if err != nil {
		t.Fatalf("ListResolved page 1: %v", err)
	}
	if len(resPage1) != 1 || resPage1[0].ID != rowDMAlice.ID {
		t.Fatalf("expected page 1 to contain dmAlice (%s), got %+v", rowDMAlice.ID, resPage1)
	}

	resPage2, err := cs.ListResolvedSecretRequests(ctx, store.SecretRequestHistoryQuery{
		ProjectIDs: []string{projA},
		ViewerID:   aliceID,
		CursorTime: resPage1[0].ResolvedAt,
		CursorID:   resPage1[0].ID,
		Limit:      10,
	})
	if err != nil {
		t.Fatalf("ListResolved page 2: %v", err)
	}
	if len(resPage2) != 1 || resPage2[0].ID != rowOpenA.ID {
		t.Fatalf("expected page 2 to contain rowOpenA (%s), got %+v", rowOpenA.ID, resPage2)
	}

	// FilterProjectID narrows to projB (only Alice's DM row in projB).
	resFiltered, err := cs.ListResolvedSecretRequests(ctx, store.SecretRequestHistoryQuery{
		ProjectIDs:      []string{projA},
		ViewerID:        aliceID,
		FilterProjectID: projB,
		Limit:           10,
	})
	if err != nil {
		t.Fatalf("ListResolved filtered: %v", err)
	}
	if len(resFiltered) != 1 || resFiltered[0].ID != rowDMAlice.ID {
		t.Fatalf("expected filtered result to contain dmAlice, got %+v", resFiltered)
	}
}

func TestSecretRequestStore_RepostAfterExpiredUnsweptAndDeleteWithdraw(t *testing.T) {
	ctx := context.Background()
	cs := newTestCompositeStore(t)
	projID := uuid.New().String()
	agentID := uuid.New().String()
	now := time.Now().UTC().Truncate(time.Microsecond)

	// 1. D4: Repost after expired-but-unswept secret request must transition v1 to
	// expired atomically so ListAgentSecretRequests(pending) returns only v2.
	v1Res, err := cs.CreateSecretRequestPrompt(ctx, makeSecretRequestPromptInput(projID, agentID, false, now,
		messages.SecretRequest{Key: "EXPIRED_REPOST", KeyNorm: "EXPIRED_REPOST", SecretType: "environment"},
	))
	if err != nil {
		t.Fatalf("create v1: %v", err)
	}
	v1 := v1Res.Requests[0].Row

	repostNow := now.Add(msgaction.SecretRequestTTL + time.Minute)
	v2Res, err := cs.CreateSecretRequestPrompt(ctx, makeSecretRequestPromptInput(projID, agentID, false, repostNow,
		messages.SecretRequest{Key: "EXPIRED_REPOST", KeyNorm: "EXPIRED_REPOST", SecretType: "environment"},
	))
	if err != nil {
		t.Fatalf("repost v2: %v", err)
	}
	v2 := v2Res.Requests[0].Row
	if v2Res.Requests[0].Replaced == nil || v2Res.Requests[0].Replaced.Status != store.SecretRequestStatusExpired || v2Res.Requests[0].Replaced.ResolvedAt == nil {
		t.Fatalf("v2.Replaced = %+v, want status=expired with resolved_at set", v2Res.Requests[0].Replaced)
	}
	v1Reloaded, err := cs.GetSecretRequest(ctx, v1.ID)
	if err != nil {
		t.Fatalf("GetSecretRequest(v1): %v", err)
	}
	if v1Reloaded.Status != store.SecretRequestStatusExpired || v1Reloaded.ReplacedByID != v2.ID || v1Reloaded.ResolvedAt == nil {
		t.Fatalf("v1 after repost = %+v, want status=expired replaced_by=%s resolved_at!=nil", v1Reloaded, v2.ID)
	}
	pendingList, err := cs.ListAgentSecretRequests(ctx, &store.ListAgentSecretRequestsOptions{
		AgentID: agentID,
		State:   store.SecretRequestListStatePending,
	})
	if err != nil {
		t.Fatalf("ListAgentSecretRequests: %v", err)
	}
	if len(pendingList.Items) != 1 || pendingList.Items[0].ID != v2.ID {
		t.Fatalf("ListAgentSecretRequests(pending) returned %d rows (%+v), want only v2 (%s)", len(pendingList.Items), pendingList.Items, v2.ID)
	}

	// 2. D4 + D5a: WithdrawAgentSecretRequestsOnDelete skips expired rows and clears
	// all claimer fields on fulfilling rows.
	expUnsweptRes, err := cs.CreateSecretRequestPrompt(ctx, makeSecretRequestPromptInput(projID, agentID, false, now,
		messages.SecretRequest{Key: "EXPIRED_UNSWEPT", KeyNorm: "EXPIRED_UNSWEPT", SecretType: "environment"},
	))
	if err != nil {
		t.Fatalf("create expUnswept: %v", err)
	}
	expUnswept := expUnsweptRes.Requests[0].Row

	fulfillRes, err := cs.CreateSecretRequestPrompt(ctx, makeSecretRequestPromptInput(projID, agentID, false, repostNow,
		messages.SecretRequest{Key: "ACTIVE_FULFILLING", KeyNorm: "ACTIVE_FULFILLING", SecretType: "environment"},
	))
	if err != nil {
		t.Fatalf("create fulfillRes: %v", err)
	}
	fulfillRow := fulfillRes.Requests[0].Row
	claimRes, err := cs.ClaimSecretRequestsForFulfill(ctx, &store.ClaimSecretRequestsInput{
		MessageID:      fulfillRow.MessageID,
		RowIDs:         []string{fulfillRow.ID},
		UserID:         "user-claimer",
		UserName:       "Claimer Name",
		UserEmail:      "claimer@example.com",
		Surface:        store.SecretRequestSurfaceNative,
		IdempotencyKey: "idem-claim-1",
		Now:            repostNow.Add(time.Second),
	})
	if err != nil || len(claimRes.Claimed) != 1 {
		t.Fatalf("claim fulfillRow: err=%v res=%+v", err, claimRes)
	}

	deleteNow := repostNow.Add(10 * time.Second)
	withdrawn, err := cs.WithdrawAgentSecretRequestsOnDelete(ctx, agentID, deleteNow)
	if err != nil {
		t.Fatalf("WithdrawAgentSecretRequestsOnDelete: %v", err)
	}
	byID := map[string]*store.SecretRequest{}
	for _, r := range withdrawn {
		byID[r.ID] = r
	}
	if len(byID) != 2 || byID[v2.ID] == nil || byID[fulfillRow.ID] == nil {
		t.Fatalf("withdrawn rows = %+v, want exactly v2 (%s) and fulfillRow (%s)", withdrawn, v2.ID, fulfillRow.ID)
	}
	if byID[expUnswept.ID] != nil {
		t.Fatalf("expired-but-unswept row %s must not be withdrawn on delete", expUnswept.ID)
	}
	expUnsweptReloaded, err := cs.GetSecretRequest(ctx, expUnswept.ID)
	if err != nil {
		t.Fatalf("GetSecretRequest(expUnswept): %v", err)
	}
	if expUnsweptReloaded.Status != store.SecretRequestStatusPending {
		t.Fatalf("expUnswept status = %s, want pending", expUnsweptReloaded.Status)
	}
	wdFulfill := byID[fulfillRow.ID]
	if wdFulfill.Status != store.SecretRequestStatusWithdrawn ||
		wdFulfill.WithdrawnBy != store.SecretRequestWithdrawnByHub ||
		wdFulfill.WithdrawnReason != "agent deleted" ||
		wdFulfill.ClaimedAt != nil ||
		wdFulfill.ResolvedByUserID != "" ||
		wdFulfill.ResolvedByName != "" ||
		wdFulfill.ResolvedByEmail != "" ||
		wdFulfill.Surface != "" ||
		wdFulfill.IdempotencyKey != "" {
		t.Fatalf("withdrawn fulfilling row leaked claimer fields: %+v", wdFulfill)
	}
}

func TestSecretRequestStore_RecoverStaleClaimAndExpireGuards(t *testing.T) {
	ctx := context.Background()
	cs := newTestCompositeStore(t)
	projID := uuid.New().String()
	agentID := uuid.New().String()
	now := time.Now().UTC().Truncate(time.Microsecond)

	// Create two requests that expire at now + SecretRequestTTL.
	res, err := cs.CreateSecretRequestPrompt(ctx, makeSecretRequestPromptInput(projID, agentID, false, now,
		messages.SecretRequest{Key: "STALE_EXPIRED", KeyNorm: "STALE_EXPIRED", SecretType: "environment"},
		messages.SecretRequest{Key: "FRESH_EXPIRED", KeyNorm: "FRESH_EXPIRED", SecretType: "environment"},
	))
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	staleRow := res.Requests[0].Row
	freshRow := res.Requests[1].Row

	// Claim staleRow early (stale by sweepNow) and freshRow right before expiry (fresh at sweepNow).
	if _, err := cs.ClaimSecretRequestsForFulfill(ctx, &store.ClaimSecretRequestsInput{
		MessageID:      staleRow.MessageID,
		RowIDs:         []string{staleRow.ID},
		UserID:         "user-stale",
		UserName:       "Stale User",
		UserEmail:      "stale@example.com",
		Surface:        store.SecretRequestSurfaceNative,
		IdempotencyKey: "idem-stale",
		Now:            now.Add(time.Second),
	}); err != nil {
		t.Fatalf("claim staleRow: %v", err)
	}

	expiresAt := staleRow.ExpiresAt
	if _, err := cs.ClaimSecretRequestsForFulfill(ctx, &store.ClaimSecretRequestsInput{
		MessageID:      freshRow.MessageID,
		RowIDs:         []string{freshRow.ID},
		UserID:         "user-fresh",
		UserName:       "Fresh User",
		UserEmail:      "fresh@example.com",
		Surface:        store.SecretRequestSurfaceNative,
		IdempotencyKey: "idem-fresh",
		Now:            expiresAt.Add(-time.Second),
	}); err != nil {
		t.Fatalf("claim freshRow: %v", err)
	}

	// Sweep 5s after expiry: staleRow is both expired and stale; freshRow is expired
	// but its claim is still fresh (within ClaimTTL).
	sweepNow := expiresAt.Add(5 * time.Second)
	cutoff := sweepNow.Add(-msgaction.SecretRequestClaimTTL)

	// 1. RecoverStaleSecretRequestClaims must NOT resurrect expired staleRow back to pending.
	rec, err := cs.RecoverStaleSecretRequestClaims(ctx, cutoff, sweepNow, 10)
	if err != nil {
		t.Fatalf("RecoverStaleSecretRequestClaims: %v", err)
	}
	if len(rec) != 0 {
		t.Fatalf("RecoverStaleSecretRequestClaims returned %d rows (%+v), want 0", len(rec), rec)
	}

	// 2. ExpireSecretRequests expires staleRow (clearing claimer fields) while
	// leaving freshRow in fulfilling so an in-flight submit can still complete.
	exp, err := cs.ExpireSecretRequests(ctx, sweepNow, 10)
	if err != nil {
		t.Fatalf("ExpireSecretRequests: %v", err)
	}
	if len(exp) != 1 || exp[0].ID != staleRow.ID {
		t.Fatalf("ExpireSecretRequests = %+v, want only staleRow (%s)", exp, staleRow.ID)
	}
	if exp[0].Status != store.SecretRequestStatusExpired ||
		exp[0].ClaimedAt != nil ||
		exp[0].ResolvedByUserID != "" ||
		exp[0].ResolvedByName != "" ||
		exp[0].ResolvedByEmail != "" ||
		exp[0].Surface != "" ||
		exp[0].IdempotencyKey != "" {
		t.Fatalf("expired stale fulfilling row leaked claimer fields: %+v", exp[0])
	}

	freshReloaded, err := cs.GetSecretRequest(ctx, freshRow.ID)
	if err != nil {
		t.Fatalf("GetSecretRequest(freshRow): %v", err)
	}
	if freshReloaded.Status != store.SecretRequestStatusFulfilling {
		t.Fatalf("freshRow status = %s, want fulfilling", freshReloaded.Status)
	}
}

// TestSecretRequestStore_WithdrawOnDelete_FulfillingPastExpiry verifies AC7 + R1:
// an in-flight fulfilling claim that was claimed before expires_at and whose
// agent is hard-deleted just after expires_at (while the claim is still fresh)
// MUST still be withdrawn on delete so FinishSecretRequestFulfill returns a
// withdrawn conflict and triggers AC7 compensation.
func TestSecretRequestStore_WithdrawOnDelete_FulfillingPastExpiry(t *testing.T) {
	ctx := context.Background()
	cs := newTestCompositeStore(t)
	projID := uuid.New().String()
	agentID := uuid.New().String()
	now := time.Now().UTC().Truncate(time.Microsecond)

	res, err := cs.CreateSecretRequestPrompt(ctx, makeSecretRequestPromptInput(projID, agentID, false, now,
		messages.SecretRequest{Key: "INFLIGHT_PAST_EXPIRY", KeyNorm: "INFLIGHT_PAST_EXPIRY", SecretType: "environment"},
	))
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	row := res.Requests[0].Row

	// Claim 1s before expires_at so the claim is fresh (within ClaimTTL) at deleteNow.
	claimNow := row.ExpiresAt.Add(-time.Second)
	claimRes, err := cs.ClaimSecretRequestsForFulfill(ctx, &store.ClaimSecretRequestsInput{
		MessageID:      row.MessageID,
		RowIDs:         []string{row.ID},
		UserID:         "user-claimer",
		UserName:       "Claimer Name",
		UserEmail:      "claimer@example.com",
		Surface:        store.SecretRequestSurfaceNative,
		IdempotencyKey: "idem-r1-claim",
		Now:            claimNow,
	})
	if err != nil || len(claimRes.Claimed) != 1 {
		t.Fatalf("claim: err=%v res=%+v", err, claimRes)
	}

	// Hard-delete 5s after expires_at (still within 2-min ClaimTTL).
	deleteNow := row.ExpiresAt.Add(5 * time.Second)
	withdrawn, err := cs.WithdrawAgentSecretRequestsOnDelete(ctx, agentID, deleteNow)
	if err != nil {
		t.Fatalf("WithdrawAgentSecretRequestsOnDelete: %v", err)
	}
	if len(withdrawn) != 1 || withdrawn[0].ID != row.ID {
		t.Fatalf("withdrawn = %+v, want [%s]", withdrawn, row.ID)
	}
	if withdrawn[0].Status != store.SecretRequestStatusWithdrawn ||
		withdrawn[0].WithdrawnBy != store.SecretRequestWithdrawnByHub ||
		withdrawn[0].ClaimedAt != nil ||
		withdrawn[0].ResolvedByUserID != "" {
		t.Fatalf("unexpected withdrawn row: %+v", withdrawn[0])
	}

	// FinishSecretRequestFulfill must CAS-fail with a withdrawn/hub conflict.
	finishRes, err := cs.FinishSecretRequestFulfill(ctx, &store.FinishSecretRequestFulfillInput{
		MessageID:      row.MessageID,
		RowIDs:         []string{row.ID},
		UserID:         "user-claimer",
		ClaimedAt:      claimRes.ClaimedAt,
		SecretVersions: map[string]int{row.ID: 1},
		Now:            deleteNow.Add(time.Second),
	})
	if err != nil {
		t.Fatalf("FinishSecretRequestFulfill: %v", err)
	}
	if finishRes.Conflict == nil ||
		finishRes.Conflict.Status != store.SecretRequestStatusWithdrawn ||
		finishRes.Conflict.WithdrawnBy != store.SecretRequestWithdrawnByHub {
		t.Fatalf("FinishSecretRequestFulfill = %+v, want withdrawn/hub conflict", finishRes)
	}
}
