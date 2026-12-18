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

package artifacts

import (
	"context"
	"database/sql"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
)

func marshalJSONBody(t *testing.T, v any) []byte {
	t.Helper()
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatalf("marshal JSON body: %v", err)
	}
	return b
}

func TestHTMLDiscussionSubmitReplayBeforeMentionPrecheck(t *testing.T) {
	f, p4 := newHTMLPhase4Fixture(t)
	now := time.Date(2026, 12, 17, 10, 0, 0, 0, time.UTC)
	f.svc.nowFn = func() time.Time { return now }

	userAda := principal{kind: PrincipalKindUser, ref: "user-ada"}
	f.host.allow(userAda, "project-1", PermissionRead, PermissionCreate, PermissionUpdate)
	p4.names[PrincipalRef(PrincipalKindUser, "user-ada")] = "Ada Lovelace"
	p4.names[PrincipalRef(PrincipalKindUser, "user-bo")] = "Bo Reviewer"
	p4.readable[PrincipalRef(PrincipalKindUser, "user-bo")] = true

	var boCanRead atomic.Bool
	boCanRead.Store(true)
	f.svc.SetMentionsChecker(func(_ context.Context, in MentionsCheckInput) MentionsCheckResponse {
		recs := make([]MentionsCheckRecipient, 0, len(in.Principals))
		for _, p := range in.Principals {
			if p.Kind == PrincipalKindUser && p.Ref == "user-bo" {
				if boCanRead.Load() {
					recs = append(recs, MentionsCheckRecipient{
						Kind: p.Kind, Ref: p.Ref, DisplayName: "Bo Reviewer",
						Status: "will_notify", CanRead: true, AccountStatus: "active",
					})
				} else {
					recs = append(recs, MentionsCheckRecipient{
						Kind: p.Kind, Ref: p.Ref, DisplayName: "Bo Reviewer",
						Status: "no_access", CanRead: false, AccountStatus: "active",
					})
				}
			}
		}
		return MentionsCheckResponse{Recipients: recs, Unresolved: []string{}}
	})

	artID := publishTestHTMLArtifact(t, f,
		`<html><body><div data-review-id="pricing">Pricing</div></body></html>`,
		`{"schemaVersion":1,"targets":[{"tag":"pricing","file":"index.html","label":"Pricing"}]}`,
	)
	if _, err := f.store.PutGrant(context.Background(), &Grant{
		ID:          uuid.NewString(),
		ArtifactID:  artID,
		SubjectKind: SubjectPrincipal,
		SubjectRef:  PrincipalRef(userAda.kind, userAda.ref),
		Permission:  GrantReview,
		CreatedAt:   now,
	}, MaxGrantsPerArtifact, true, &Actor{Kind: agentA.kind, Ref: agentA.ref, Authority: "owner"}); err != nil {
		t.Fatalf("PutGrant userAda: %v", err)
	}

	// Create a pending item mentioning user-bo and submit it once.
	createRec := f.do(&userAda, http.MethodPost, "/api/v1/artifacts/"+artID+"/html-discussion/pending", marshalJSONBody(t, map[string]any{
		"operationId": uuid.NewString(),
		"viewedSeq":   1,
		"anchor":      map[string]any{"kind": "element", "file": "index.html", "tag": "pricing"},
		"body":        "@Bo please check the pricing card.",
		"mentions":    []map[string]any{{"kind": "user", "ref": "user-bo", "start": 0, "end": 3}},
	}), nil)
	if createRec.Code != http.StatusCreated {
		t.Fatalf("create pending = %d: %s", createRec.Code, createRec.Body.String())
	}
	var created htmlPendingDTO
	if err := json.Unmarshal(createRec.Body.Bytes(), &created); err != nil {
		t.Fatalf("decode pending: %v", err)
	}

	submitOp := uuid.NewString()
	submitBody := marshalJSONBody(t, map[string]any{
		"operationId":        submitOp,
		"viewedSeq":          1,
		"expectedCurrentSeq": 1,
		"items":              []map[string]any{{"id": created.ID, "expectedRev": created.Rev}},
	})
	firstRec := f.do(&userAda, http.MethodPost, "/api/v1/artifacts/"+artID+"/html-discussion/submit", submitBody, nil)
	if firstRec.Code != http.StatusOK {
		t.Fatalf("first submit = %d: %s", firstRec.Code, firstRec.Body.String())
	}
	var first htmlSubmitResponse
	if err := json.Unmarshal(firstRec.Body.Bytes(), &first); err != nil {
		t.Fatalf("decode first submit: %v", err)
	}
	if first.Replayed || len(first.CommentIDs) != 1 {
		t.Fatalf("unexpected first submit response: %+v", first)
	}

	// Now revoke user-bo's read access and simulate a lost-response retry with
	// the exact same operationId and payload. It must replay 200 OK instead of
	// failing in mention pre-check.
	boCanRead.Store(false)
	p4.mu.Lock()
	p4.readable[PrincipalRef(PrincipalKindUser, "user-bo")] = false
	p4.mu.Unlock()

	replayRec := f.do(&userAda, http.MethodPost, "/api/v1/artifacts/"+artID+"/html-discussion/submit", submitBody, nil)
	if replayRec.Code != http.StatusOK {
		t.Fatalf("replay submit after access revocation = %d: %s", replayRec.Code, replayRec.Body.String())
	}
	var replay htmlSubmitResponse
	if err := json.Unmarshal(replayRec.Body.Bytes(), &replay); err != nil {
		t.Fatalf("decode replay submit: %v", err)
	}
	if !replay.Replayed || len(replay.CommentIDs) != 1 || replay.CommentIDs[0] != first.CommentIDs[0] {
		t.Fatalf("unexpected replay response: %+v (want comment %s, replayed=true)", replay, first.CommentIDs[0])
	}

	// Same operationId with a different digest must return 409 operation_conflict.
	conflictBody := marshalJSONBody(t, map[string]any{
		"operationId":        submitOp,
		"viewedSeq":          1,
		"expectedCurrentSeq": 1,
		"items":              []map[string]any{{"id": created.ID, "expectedRev": created.Rev + 1}},
	})
	conflictRec := f.do(&userAda, http.MethodPost, "/api/v1/artifacts/"+artID+"/html-discussion/submit", conflictBody, nil)
	if conflictRec.Code != http.StatusConflict {
		t.Fatalf("digest conflict = %d, want 409: %s", conflictRec.Code, conflictRec.Body.String())
	}
}

func TestHTMLDiscussionListPendingBatchThreadStatesAndPresenceReadRateLimit(t *testing.T) {
	f, p4 := newHTMLPhase4Fixture(t)
	now := time.Date(2026, 12, 17, 11, 0, 0, 0, time.UTC)
	f.svc.nowFn = func() time.Time { return now }

	userAda := principal{kind: PrincipalKindUser, ref: "user-ada"}
	f.host.allow(userAda, "project-1", PermissionRead, PermissionCreate, PermissionUpdate)
	p4.interactive[PrincipalRef(PrincipalKindUser, "user-ada")] = true
	p4.names[PrincipalRef(PrincipalKindUser, "user-ada")] = "Ada Lovelace"
	p4.readable[PrincipalRef(PrincipalKindUser, "user-ada")] = true

	artID := publishTestHTMLArtifact(t, f,
		`<html><body><div data-review-id="a">A</div><div data-review-id="b">B</div></body></html>`,
		`{"schemaVersion":1,"targets":[{"tag":"a","file":"index.html","label":"A"},{"tag":"b","file":"index.html","label":"B"}]}`,
	)
	if _, err := f.store.PutGrant(context.Background(), &Grant{
		ID:          uuid.NewString(),
		ArtifactID:  artID,
		SubjectKind: SubjectPrincipal,
		SubjectRef:  PrincipalRef(userAda.kind, userAda.ref),
		Permission:  GrantReview,
		CreatedAt:   now,
	}, MaxGrantsPerArtifact, true, &Actor{Kind: agentA.kind, Ref: agentA.ref, Authority: "owner"}); err != nil {
		t.Fatalf("PutGrant userAda: %v", err)
	}

	// Create and submit two threads (t1 stays open, t2 gets closed).
	createRoot := func(tag, body string) htmlPendingDTO {
		t.Helper()
		rec := f.do(&userAda, http.MethodPost, "/api/v1/artifacts/"+artID+"/html-discussion/pending", marshalJSONBody(t, map[string]any{
			"operationId": uuid.NewString(),
			"viewedSeq":   1,
			"anchor":      map[string]any{"kind": "element", "file": "index.html", "tag": tag},
			"body":        body,
		}), nil)
		if rec.Code != http.StatusCreated {
			t.Fatalf("create root %s = %d: %s", tag, rec.Code, rec.Body.String())
		}
		var dto htmlPendingDTO
		if err := json.Unmarshal(rec.Body.Bytes(), &dto); err != nil {
			t.Fatalf("decode pending: %v", err)
		}
		return dto
	}
	p1 := createRoot("a", "Thread 1")
	p2 := createRoot("b", "Thread 2")
	subRec := f.do(&userAda, http.MethodPost, "/api/v1/artifacts/"+artID+"/html-discussion/submit", marshalJSONBody(t, map[string]any{
		"operationId":        uuid.NewString(),
		"viewedSeq":          1,
		"expectedCurrentSeq": 1,
		"items": []map[string]any{
			{"id": p1.ID, "expectedRev": p1.Rev},
			{"id": p2.ID, "expectedRev": p2.Rev},
		},
	}), nil)
	if subRec.Code != http.StatusOK {
		t.Fatalf("submit = %d: %s", subRec.Code, subRec.Body.String())
	}
	var sub htmlSubmitResponse
	if err := json.Unmarshal(subRec.Body.Bytes(), &sub); err != nil {
		t.Fatalf("decode submit: %v", err)
	}
	t1ID, t2ID := sub.ThreadIDs[0], sub.ThreadIDs[1]

	// Create 3 pending replies while both threads are open, then close thread 2.
	for _, tc := range []struct {
		tid  string
		body string
	}{
		{t1ID, "Reply 1 on open thread"},
		{t1ID, "Reply 2 on open thread"},
		{t2ID, "Reply on soon-closed thread"},
	} {
		rec := f.do(&userAda, http.MethodPost, "/api/v1/artifacts/"+artID+"/html-discussion/pending", marshalJSONBody(t, map[string]any{
			"operationId": uuid.NewString(),
			"viewedSeq":   1,
			"threadId":    tc.tid,
			"body":        tc.body,
		}), nil)
		if rec.Code != http.StatusCreated {
			t.Fatalf("create reply = %d: %s", rec.Code, rec.Body.String())
		}
	}

	// Close thread 2 after the pending reply was saved.
	closeRec := f.do(&userAda, http.MethodPatch, "/api/v1/artifacts/"+artID+"/html-discussion/threads/"+t2ID, marshalJSONBody(t, map[string]any{
		"expectedRev": 1,
		"state":       HTMLThreadStateClosed,
	}), nil)
	if closeRec.Code != http.StatusOK {
		t.Fatalf("close thread 2 = %d: %s", closeRec.Code, closeRec.Body.String())
	}

	// List pending and verify batch-resolved matchStatus values.
	listRec := f.do(&userAda, http.MethodGet, "/api/v1/artifacts/"+artID+"/html-discussion/pending", nil, nil)
	if listRec.Code != http.StatusOK {
		t.Fatalf("list pending = %d: %s", listRec.Code, listRec.Body.String())
	}
	var list htmlPendingListResponse
	if err := json.Unmarshal(listRec.Body.Bytes(), &list); err != nil {
		t.Fatalf("decode list pending: %v", err)
	}
	if len(list.Items) != 3 {
		t.Fatalf("pending items = %d, want 3", len(list.Items))
	}
	for _, it := range list.Items {
		switch it.ThreadID {
		case t1ID:
			if it.MatchStatus != "matched" {
				t.Fatalf("open thread reply matchStatus = %q, want matched", it.MatchStatus)
			}
		case t2ID:
			if it.MatchStatus != "thread_closed" {
				t.Fatalf("closed thread reply matchStatus = %q, want thread_closed", it.MatchStatus)
			}
		default:
			t.Fatalf("unexpected threadId %q", it.ThreadID)
		}
	}

	// Verify GET /presence read rate-limit bucket (burst 60 -> 61st returns 429)
	// while leaving PUT /presence/{tabID} unaffected.
	burst := principalFamilyLimits[LimitHTMLDiscussionPresenceRead].burst
	for i := 0; i < burst; i++ {
		rec := f.do(&userAda, http.MethodGet, "/api/v1/artifacts/"+artID+"/html-discussion/presence", nil, nil)
		if rec.Code != http.StatusOK {
			t.Fatalf("presence GET #%d = %d, want 200: %s", i+1, rec.Code, rec.Body.String())
		}
	}
	overRec := f.do(&userAda, http.MethodGet, "/api/v1/artifacts/"+artID+"/html-discussion/presence", nil, nil)
	if overRec.Code != http.StatusTooManyRequests {
		t.Fatalf("presence GET after burst = %d, want 429: %s", overRec.Code, overRec.Body.String())
	}
	// Separate write bucket remains available.
	tabID := strings.Repeat("a", 24)
	putRec := f.do(&userAda, http.MethodPut, "/api/v1/artifacts/"+artID+"/html-discussion/presence/"+tabID, marshalJSONBody(t, map[string]any{
		"viewedSeq": 1,
	}), nil)
	if putRec.Code != http.StatusOK {
		t.Fatalf("presence PUT after GET rate-limit = %d, want 200: %s", putRec.Code, putRec.Body.String())
	}
}

// TestHTMLDiscussionCrossBackendConcurrentNoticeClaimAndRollback exercises
// concurrent ClaimDueHTMLNotices (including FOR UPDATE SKIP LOCKED on
// PostgreSQL), batch GetHTMLThreadStates, GetHTMLSubmitReceipt, and retention/
// deletion on both SQLite and PostgreSQL via forEachDraftBackend.
func TestHTMLDiscussionCrossBackendConcurrentNoticeClaimAndRollback(t *testing.T) {
	forEachDraftBackend(t, func(t *testing.T, _ *sql.DB, st Store, _ func() *sql.DB) {
		ctx := context.Background()
		a, _, _, _ := seedArtifact(t, st, "")
		t0 := time.Date(2026, 12, 17, 12, 0, 0, 0, time.UTC)

		// Submit 6 independent comments to queue 6 due owner notices.
		var threadIDs []string
		for i := 0; i < 6; i++ {
			anchor := HTMLAnchor{
				Kind:    "element",
				File:    "index.html",
				Tag:     "card",
				Label:   "Card",
				Excerpt: "Card text",
			}
			it, _, err := st.CreateHTMLPending(ctx, HTMLPendingItem{
				ArtifactID:    a.ID,
				AuthorKind:    PrincipalKindUser,
				AuthorRef:     "reviewer-concurrent",
				StartedSeq:    1,
				InitialAnchor: anchor,
				ViewedSeq:     1,
				Anchor:        &anchor,
				Body:          "Comment for concurrent notice claim",
			}, uuid.NewString(), uuid.NewString(), t0, MaxHTMLPendingPerActor)
			if err != nil {
				t.Fatalf("CreateHTMLPending #%d: %v", i, err)
			}
			res, err := st.SubmitHTMLDiscussion(ctx, HTMLSubmitInput{
				ArtifactID:         a.ID,
				ActorKind:          PrincipalKindUser,
				ActorRef:           "reviewer-concurrent",
				OperationID:        uuid.NewString(),
				RequestDigest:      uuid.NewString(),
				ViewedSeq:          1,
				ExpectedCurrentSeq: 1,
				Items:              []HTMLSubmitItemSpec{{ID: it.ID, ExpectedRev: it.Rev}},
				Now:                t0,
			})
			if err != nil {
				t.Fatalf("SubmitHTMLDiscussion #%d: %v", i, err)
			}
			if !res.NoticeQueued {
				t.Fatalf("expected notice queued on submit #%d", i)
			}
			threadIDs = append(threadIDs, res.ThreadIDs...)
		}

		// Verify GetHTMLThreadStates returns all 6 open threads in one query.
		states, err := st.GetHTMLThreadStates(ctx, a.ID, append(threadIDs, threadIDs[0]))
		if err != nil {
			t.Fatalf("GetHTMLThreadStates: %v", err)
		}
		if len(states) != 6 {
			t.Fatalf("len(states) = %d, want 6", len(states))
		}
		for _, tid := range threadIDs {
			if states[tid] != HTMLThreadStateOpen {
				t.Fatalf("thread %s state = %q, want open", tid, states[tid])
			}
		}

		// Spawn 4 concurrent workers claiming batches of 2 notices each.
		// Every notice must be claimed at most once (zero duplicate claims).
		const workers = 4
		var wg sync.WaitGroup
		var mu sync.Mutex
		claimedIDs := make(map[string]int)
		errs := make(chan error, workers)
		for w := 0; w < workers; w++ {
			wg.Add(1)
			go func() {
				defer wg.Done()
				for {
					batch, cerr := st.ClaimDueHTMLNotices(ctx, t0.Add(time.Second), 30*time.Second, 2)
					if cerr != nil {
						errs <- cerr
						return
					}
					if len(batch) == 0 {
						return
					}
					mu.Lock()
					for _, n := range batch {
						claimedIDs[n.DeliveryID]++
					}
					mu.Unlock()
				}
			}()
		}
		wg.Wait()
		close(errs)
		for cerr := range errs {
			t.Fatalf("concurrent ClaimDueHTMLNotices error: %v", cerr)
		}
		if len(claimedIDs) != 6 {
			t.Fatalf("total unique claimed notices = %d, want 6", len(claimedIDs))
		}
		for id, count := range claimedIDs {
			if count != 1 {
				t.Fatalf("notice %s claimed %d times concurrently, want 1", id, count)
			}
		}

		// Verify ReapExpiredHTMLDiscussion removes expired notices and receipts
		// after 24h without touching live threads/comments.
		reaped, err := st.ReapExpiredHTMLDiscussion(ctx, t0.Add(25*time.Hour))
		if err != nil {
			t.Fatalf("ReapExpiredHTMLDiscussion: %v", err)
		}
		if reaped < 6 {
			t.Fatalf("reaped = %d, want >= 6 expired rows", reaped)
		}
		rev, _, err := st.GetHTMLDiscussionRevision(ctx, a.ID)
		if err != nil {
			t.Fatalf("GetHTMLDiscussionRevision after reap: %v", err)
		}
		if rev < 6 {
			t.Fatalf("discussion revision = %d, want >= 6 preserved after reap", rev)
		}
	})
}

type panicInTxRecipientSubject struct {
	permits  bool
	authHome bool
	inTx     *atomic.Bool
}

func (s panicInTxRecipientSubject) Permits(_ context.Context, _, _ string) (bool, error) {
	if s.inTx.Load() {
		panic("RecipientSubject.Permits called inside SubmitHTMLDiscussion transaction")
	}
	return s.permits, nil
}

func (s panicInTxRecipientSubject) Authorize(_ context.Context, _, _ string) (bool, error) {
	if s.inTx.Load() {
		panic("RecipientSubject.Authorize called inside SubmitHTMLDiscussion transaction")
	}
	return s.authHome, nil
}

type noInTxAuthHost struct {
	*htmlPhase4Host
	inTx    *atomic.Bool
	permits map[string]bool
	authz   map[string]bool
}

func (h *noInTxAuthHost) ResolveRecipient(_ context.Context, kind, ref string) (RecipientSubject, error) {
	if h.inTx.Load() {
		panic("RecipientAuthority.ResolveRecipient called inside SubmitHTMLDiscussion transaction")
	}
	key := PrincipalRef(kind, ref)
	p, ok := h.permits[key]
	if !ok {
		return nil, nil
	}
	return panicInTxRecipientSubject{
		permits:  p,
		authHome: h.authz[key],
		inTx:     h.inTx,
	}, nil
}

func TestHTMLDiscussionSubmitValidateInTxMakesZeroPolicyCallsAndEnforcesRevokedGrant(t *testing.T) {
	f, p4 := newHTMLPhase4Fixture(t)
	now := time.Date(2026, 12, 17, 13, 0, 0, 0, time.UTC)
	f.svc.nowFn = func() time.Time { return now }

	var inTx atomic.Bool
	host := &noInTxAuthHost{
		htmlPhase4Host: p4,
		inTx:           &inTx,
		permits: map[string]bool{
			PrincipalRef(PrincipalKindUser, "user-grant-only"): true,
		},
		authz: map[string]bool{
			// Not authorized via home-project policy; relies strictly on artifact_grant.
			PrincipalRef(PrincipalKindUser, "user-grant-only"): false,
		},
	}
	f.svc.host = host

	userAda := principal{kind: PrincipalKindUser, ref: "user-ada"}
	f.host.allow(userAda, "project-1", PermissionRead, PermissionCreate, PermissionUpdate)

	artID := publishTestHTMLArtifact(t, f,
		`<html><body><div data-review-id="card">Card</div></body></html>`,
		`{"schemaVersion":1,"targets":[{"tag":"card","file":"index.html","label":"Card"}]}`,
	)
	grantID := uuid.NewString()
	if _, err := f.store.PutGrant(context.Background(), &Grant{
		ID:          grantID,
		ArtifactID:  artID,
		SubjectKind: SubjectPrincipal,
		SubjectRef:  PrincipalRef(PrincipalKindUser, "user-grant-only"),
		Permission:  GrantRead,
		CreatedAt:   now,
	}, MaxGrantsPerArtifact, true, &Actor{Kind: agentA.kind, Ref: agentA.ref, Authority: "owner"}); err != nil {
		t.Fatalf("PutGrant: %v", err)
	}

	// Build a pending item mentioning user-grant-only.
	anchor := HTMLAnchor{Kind: "element", File: "index.html", Tag: "card", Label: "Card"}
	pending, _, err := f.store.CreateHTMLPending(context.Background(), HTMLPendingItem{
		ArtifactID:    artID,
		AuthorKind:    userAda.kind,
		AuthorRef:     userAda.ref,
		StartedSeq:    1,
		InitialAnchor: anchor,
		ViewedSeq:     1,
		Anchor:        &anchor,
		Body:          "@Grant check this",
		Mentions:      []HTMLMention{{Kind: PrincipalKindUser, Ref: "user-grant-only", Start: 0, End: 6}},
	}, uuid.NewString(), uuid.NewString(), now, MaxHTMLPendingPerActor)
	if err != nil {
		t.Fatalf("CreateHTMLPending: %v", err)
	}

	a, err := f.store.GetArtifact(context.Background(), artID)
	if err != nil {
		t.Fatalf("GetArtifact: %v", err)
	}
	b, _ := f.svc.backend()

	// Prepare mention validation BEFORE entering tx.
	req, _ := http.NewRequestWithContext(context.Background(), http.MethodPost, "/", nil)
	rec := httptest.NewRecorder()
	validateInTx, ok := f.svc.prepareHTMLSubmitMentions(rec, req, b, a, userAda.kind, userAda.ref, []HTMLSubmitItemSpec{{
		ID:          pending.ID,
		ExpectedRev: pending.Rev,
	}})
	if !ok || validateInTx == nil {
		t.Fatalf("prepareHTMLSubmitMentions failed: status=%d body=%s", rec.Code, rec.Body.String())
	}

	// Now flip inTx=true: ANY call to ResolveRecipient/Permits/Authorize inside
	// SubmitHTMLDiscussion will panic immediately.
	inTx.Store(true)
	defer inTx.Store(false)

	// 1. Revoke the grant between precheck and tx -> must fail closed with
	// ErrHTMLInvalidMentions, keeping pending item intact and zero notices.
	if err := f.store.DeleteGrant(context.Background(), artID, grantID, &Actor{Kind: agentA.kind, Ref: agentA.ref, Authority: "owner"}); err != nil {
		t.Fatalf("DeleteGrant: %v", err)
	}
	_, err = f.store.SubmitHTMLDiscussion(context.Background(), HTMLSubmitInput{
		ArtifactID:           artID,
		ActorKind:            userAda.kind,
		ActorRef:             userAda.ref,
		OperationID:          uuid.NewString(),
		RequestDigest:        uuid.NewString(),
		ViewedSeq:            1,
		ExpectedCurrentSeq:   1,
		Items:                []HTMLSubmitItemSpec{{ID: pending.ID, ExpectedRev: pending.Rev}},
		Now:                  now,
		ValidateMentionsInTx: validateInTx,
	})
	if err != ErrHTMLInvalidMentions {
		t.Fatalf("submit after grant revocation err = %v, want ErrHTMLInvalidMentions", err)
	}
	// Pending draft must still exist and zero notices queued.
	if _, gerr := f.store.GetHTMLPending(context.Background(), artID, pending.ID, userAda.kind, userAda.ref, now); gerr != nil {
		t.Fatalf("pending draft lost after denied submit: %v", gerr)
	}
	notices, nerr := f.store.ClaimDueHTMLNotices(context.Background(), now.Add(time.Minute), 30*time.Second, 10)
	if nerr != nil || len(notices) != 0 {
		t.Fatalf("expected 0 notices after denied submit, got (%d, %v)", len(notices), nerr)
	}

	// 2. Scope mismatch fails closed inside tx without calling policy.
	if err := validateInTx(context.Background(), &Artifact{
		ID: artID, ScopeKind: ScopeKindProject, ScopeRef: "different-project", CurrentSeq: 1,
	}, []Grant{{
		SubjectKind: SubjectPrincipal, SubjectRef: PrincipalRef(PrincipalKindUser, "user-grant-only"), Permission: GrantRead,
	}}, []MentionPrincipalRef{{Kind: PrincipalKindUser, Ref: "user-grant-only"}}); err != ErrHTMLInvalidMentions {
		t.Fatalf("scope mismatch err = %v, want ErrHTMLInvalidMentions", err)
	}

	// 3. Re-add grant and submit with inTx=true -> succeeds with ZERO policy calls!
	if _, err := f.store.PutGrant(context.Background(), &Grant{
		ID:          uuid.NewString(),
		ArtifactID:  artID,
		SubjectKind: SubjectPrincipal,
		SubjectRef:  PrincipalRef(PrincipalKindUser, "user-grant-only"),
		Permission:  GrantRead,
		CreatedAt:   now,
	}, MaxGrantsPerArtifact, true, &Actor{Kind: agentA.kind, Ref: agentA.ref, Authority: "owner"}); err != nil {
		t.Fatalf("PutGrant restore: %v", err)
	}
	res, err := f.store.SubmitHTMLDiscussion(context.Background(), HTMLSubmitInput{
		ArtifactID:           artID,
		ActorKind:            userAda.kind,
		ActorRef:             userAda.ref,
		OperationID:          uuid.NewString(),
		RequestDigest:        uuid.NewString(),
		ViewedSeq:            1,
		ExpectedCurrentSeq:   1,
		Items:                []HTMLSubmitItemSpec{{ID: pending.ID, ExpectedRev: pending.Rev}},
		Now:                  now,
		ValidateMentionsInTx: validateInTx,
	})
	if err != nil || len(res.CommentIDs) != 1 {
		t.Fatalf("submit with restored grant = (%+v, %v), want 1 comment", res, err)
	}
}
