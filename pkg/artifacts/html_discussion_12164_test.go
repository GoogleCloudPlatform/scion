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
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
)

func TestHTMLDiscussion12164_ParticipantCloseAndManualReopenMatrix(t *testing.T) {
	f, artID := newHTMLPhase3Fixture(t, nil)

	reviewerA := principal{kind: PrincipalKindUser, ref: "user-rev-a"}
	reviewerB := principal{kind: PrincipalKindUser, ref: "user-rev-b"}
	readOnly := principal{kind: PrincipalKindUser, ref: "user-ro"}

	f.host.allow(reviewerA, "project-1", PermissionRead, PermissionCreate)
	f.host.allow(reviewerB, "project-1", PermissionRead, PermissionCreate)
	f.host.allow(readOnly, "project-1", PermissionRead)
	f.addGrant(artID, reviewerA, GrantReview)
	f.addGrant(artID, reviewerB, GrantReview)
	f.addGrant(artID, readOnly, GrantRead)

	// reviewerA creates and submits a root thread on tagged card.
	pRoot := createPendingViaHTTP(t, f, &reviewerA, artID, map[string]any{
		"viewedSeq": 1,
		"anchor":    map[string]any{"kind": "element", "file": "index.html", "tag": "card"},
		"body":      "Thread by reviewerA",
	})
	subBody, _ := json.Marshal(map[string]any{
		"operationId":        uuid.NewString(),
		"viewedSeq":          1,
		"expectedCurrentSeq": 1,
		"items":              []map[string]any{{"id": pRoot.ID, "expectedRev": 1}},
	})
	subRec := f.do(&reviewerA, http.MethodPost, "/api/v1/artifacts/"+artID+"/html-discussion/submit",
		subBody, map[string]string{"Content-Type": "application/json"})
	if subRec.Code != http.StatusOK {
		t.Fatalf("submit root = %d: %s", subRec.Code, subRec.Body.String())
	}
	var subResp htmlSubmitResponse
	_ = json.Unmarshal(subRec.Body.Bytes(), &subResp)
	threadID := subResp.ThreadIDs[0]

	// reviewerB (never posted) sees canClose=true on open thread in list and detail.
	listBRec := f.do(&reviewerB, http.MethodGet, "/api/v1/artifacts/"+artID+"/html-discussion?state=open", nil, nil)
	var listB htmlDiscussionResponse
	_ = json.Unmarshal(listBRec.Body.Bytes(), &listB)
	if len(listB.Threads) != 1 || !listB.Threads[0].CanClose || !listB.AllowedActions.CanClose {
		t.Fatalf("reviewerB open list canClose = %+v", listB)
	}
	detailBRec := f.do(&reviewerB, http.MethodGet, "/api/v1/artifacts/"+artID+"/html-discussion/threads/"+threadID, nil, nil)
	var detailB htmlThreadDetailResponse
	_ = json.Unmarshal(detailBRec.Body.Bytes(), &detailB)
	if !detailB.CanClose {
		t.Fatalf("reviewerB open detail canClose = false, want true")
	}

	// readOnly sees canClose=false and cannot close, create pending, or submit.
	listRORec := f.do(&readOnly, http.MethodGet, "/api/v1/artifacts/"+artID+"/html-discussion?state=open", nil, nil)
	var listRO htmlDiscussionResponse
	_ = json.Unmarshal(listRORec.Body.Bytes(), &listRO)
	if listRO.AllowedActions.CanComment || listRO.AllowedActions.CanClose || len(listRO.Threads) != 1 || listRO.Threads[0].CanClose {
		t.Fatalf("readOnly open list unexpectedly allowed write: %+v", listRO)
	}
	closeBody1, _ := json.Marshal(map[string]any{"expectedRev": 1, "state": "closed"})
	if rec := f.do(&readOnly, http.MethodPatch, "/api/v1/artifacts/"+artID+"/html-discussion/threads/"+threadID,
		closeBody1, map[string]string{"Content-Type": "application/json"}); rec.Code != http.StatusForbidden {
		t.Fatalf("readOnly close = %d, want 403", rec.Code)
	}
	roPendingBody, _ := json.Marshal(map[string]any{
		"operationId": uuid.NewString(),
		"viewedSeq":   1,
		"threadId":    threadID,
		"body":        "RO attempt",
	})
	if rec := f.do(&readOnly, http.MethodPost, "/api/v1/artifacts/"+artID+"/html-discussion/pending",
		roPendingBody, map[string]string{"Content-Type": "application/json"}); rec.Code != http.StatusForbidden {
		t.Fatalf("readOnly pending create = %d, want 403", rec.Code)
	}
	// Unauthenticated caller is rejected (404 / 401).
	if rec := f.do(nil, http.MethodPatch, "/api/v1/artifacts/"+artID+"/html-discussion/threads/"+threadID,
		closeBody1, map[string]string{"Content-Type": "application/json"}); rec.Code != http.StatusNotFound && rec.Code != http.StatusUnauthorized {
		t.Fatalf("unauthenticated close = %d, want 401 or 404", rec.Code)
	}

	// reviewerB closes reviewerA's open thread -> 200, state=closed, canClose=false, 0 extra notices.
	noticesBefore := countHTMLNotices(t, f, artID)
	closeRec := f.do(&reviewerB, http.MethodPatch, "/api/v1/artifacts/"+artID+"/html-discussion/threads/"+threadID,
		closeBody1, map[string]string{"Content-Type": "application/json"})
	if closeRec.Code != http.StatusOK {
		t.Fatalf("reviewerB close = %d: %s", closeRec.Code, closeRec.Body.String())
	}
	var closeResp patchHTMLThreadResponse
	_ = json.Unmarshal(closeRec.Body.Bytes(), &closeResp)
	if closeResp.State != HTMLThreadStateClosed || closeResp.Rev != 2 || closeResp.ClosedByRef != reviewerB.ref || closeResp.CanClose {
		t.Fatalf("unexpected reviewerB close response: %+v", closeResp)
	}
	if noticesAfter := countHTMLNotices(t, f, artID); noticesAfter != noticesBefore {
		t.Fatalf("close queued notices: before=%d after=%d", noticesBefore, noticesAfter)
	}

	// Closed list & detail (including afterOrdinal=1) report canClose=false for reviewerB,
	// and canClose=true for reviewerA (root author) and agentA (publisher).
	for _, tc := range []struct {
		name string
		who  *principal
		want bool
	}{
		{"reviewerB", &reviewerB, false},
		{"reviewerA", &reviewerA, true},
		{"publisher", &agentA, true},
	} {
		lr := f.do(tc.who, http.MethodGet, "/api/v1/artifacts/"+artID+"/html-discussion?state=closed", nil, nil)
		var ld htmlDiscussionResponse
		_ = json.Unmarshal(lr.Body.Bytes(), &ld)
		if len(ld.Threads) != 1 || ld.Threads[0].CanClose != tc.want {
			t.Fatalf("%s closed list canClose = %v, want %v", tc.name, ld.Threads[0].CanClose, tc.want)
		}
		dr := f.do(tc.who, http.MethodGet, "/api/v1/artifacts/"+artID+"/html-discussion/threads/"+threadID+"?afterOrdinal=1", nil, nil)
		var dd htmlThreadDetailResponse
		_ = json.Unmarshal(dr.Body.Bytes(), &dd)
		if dd.CanClose != tc.want {
			t.Fatalf("%s closed detail (afterOrdinal=1) canClose = %v, want %v", tc.name, dd.CanClose, tc.want)
		}
	}

	// Anti-oracle (INV-12164-1): reviewerB gets 403 on manual reopen with current rev AND stale rev.
	for _, expRev := range []int{2, 999} {
		reopenBody, _ := json.Marshal(map[string]any{"expectedRev": expRev, "state": "open"})
		if rec := f.do(&reviewerB, http.MethodPatch, "/api/v1/artifacts/"+artID+"/html-discussion/threads/"+threadID,
			reopenBody, map[string]string{"Content-Type": "application/json"}); rec.Code != http.StatusForbidden {
			t.Fatalf("reviewerB manual reopen (expectedRev=%d) = %d, want 403 (body: %s)", expRev, rec.Code, rec.Body.String())
		}
	}

	// reviewerA manually reopens -> 200, state=open, canClose=true.
	reopenBody2, _ := json.Marshal(map[string]any{"expectedRev": 2, "state": "open"})
	reopenRec := f.do(&reviewerA, http.MethodPatch, "/api/v1/artifacts/"+artID+"/html-discussion/threads/"+threadID,
		reopenBody2, map[string]string{"Content-Type": "application/json"})
	if reopenRec.Code != http.StatusOK {
		t.Fatalf("reviewerA reopen = %d: %s", reopenRec.Code, reopenRec.Body.String())
	}
	var reopenResp patchHTMLThreadResponse
	_ = json.Unmarshal(reopenRec.Body.Bytes(), &reopenResp)
	if reopenResp.State != HTMLThreadStateOpen || reopenResp.Rev != 3 || !reopenResp.CanClose {
		t.Fatalf("unexpected reviewerA reopen response: %+v", reopenResp)
	}

	// Anti-oracle (INV-12164-1): reviewerB calling PATCH {state:"open"} on an already-open
	// thread still receives 403 (never 200 no-op).
	reopenAlreadyOpen, _ := json.Marshal(map[string]any{"expectedRev": 3, "state": "open"})
	if rec := f.do(&reviewerB, http.MethodPatch, "/api/v1/artifacts/"+artID+"/html-discussion/threads/"+threadID,
		reopenAlreadyOpen, map[string]string{"Content-Type": "application/json"}); rec.Code != http.StatusForbidden {
		t.Fatalf("reviewerB PATCH open on already-open thread = %d, want 403 (body: %s)", rec.Code, rec.Body.String())
	}

	// Tag association on a closed untagged thread still returns 409 thread_closed for publisher
	// and 403 for non-publisher reviewer.
	pUntagged := createPendingViaHTTP(t, f, &reviewerA, artID, map[string]any{
		"viewedSeq": 1,
		"anchor":    map[string]any{"kind": "element", "file": "index.html", "elementPath": []int{0, 1}, "label": "Box"},
		"body":      "Untagged thread",
	})
	subUntagged, _ := json.Marshal(map[string]any{
		"operationId":        uuid.NewString(),
		"viewedSeq":          1,
		"expectedCurrentSeq": 1,
		"items":              []map[string]any{{"id": pUntagged.ID, "expectedRev": 1}},
	})
	suRec := f.do(&reviewerA, http.MethodPost, "/api/v1/artifacts/"+artID+"/html-discussion/submit",
		subUntagged, map[string]string{"Content-Type": "application/json"})
	var suResp htmlSubmitResponse
	_ = json.Unmarshal(suRec.Body.Bytes(), &suResp)
	untaggedTID := suResp.ThreadIDs[0]

	if rec := f.do(&reviewerB, http.MethodPatch, "/api/v1/artifacts/"+artID+"/html-discussion/threads/"+untaggedTID,
		closeBody1, map[string]string{"Content-Type": "application/json"}); rec.Code != http.StatusOK {
		t.Fatalf("close untagged thread = %d: %s", rec.Code, rec.Body.String())
	}
	tagBody, _ := json.Marshal(map[string]any{"targetSeq": 1, "file": "index.html", "tag": "card", "expectedRev": 2})
	if rec := f.do(&reviewerB, http.MethodPut, "/api/v1/artifacts/"+artID+"/html-discussion/threads/"+untaggedTID+"/tag",
		tagBody, map[string]string{"Content-Type": "application/json"}); rec.Code != http.StatusForbidden {
		t.Fatalf("non-publisher tag associate = %d, want 403", rec.Code)
	}
	if rec := f.do(&agentA, http.MethodPut, "/api/v1/artifacts/"+artID+"/html-discussion/threads/"+untaggedTID+"/tag",
		tagBody, map[string]string{"Content-Type": "application/json"}); rec.Code != http.StatusConflict {
		t.Fatalf("publisher tag associate on closed thread = %d, want 409 thread_closed (body: %s)", rec.Code, rec.Body.String())
	}
}

func TestHTMLDiscussion12164_ClosedThreadDraftsReopenOnReplyAndReplay(t *testing.T) {
	f, artID := newHTMLPhase3Fixture(t, nil)

	reviewerA := principal{kind: PrincipalKindUser, ref: "user-a"}
	reviewerB := principal{kind: PrincipalKindUser, ref: "user-b"}
	f.host.allow(reviewerA, "project-1", PermissionRead, PermissionCreate)
	f.host.allow(reviewerB, "project-1", PermissionRead, PermissionCreate)
	f.addGrant(artID, reviewerA, GrantReview)
	f.addGrant(artID, reviewerB, GrantReview)

	// Publish v2 so we can test CreateHTMLPending viewedSeq < original_seq anti-oracle.
	if seq := publishTestHTMLNextVersion(t, f, artID,
		`<html><body><div data-review-id="card">Card v2</div></body></html>`,
		`{"schemaVersion":1,"targets":[{"tag":"card","file":"index.html","label":"Card v2"}]}`,
	); seq != 2 {
		t.Fatalf("published seq = %d, want 2", seq)
	}

	// Create a thread on v2.
	pRoot := createPendingViaHTTP(t, f, &reviewerA, artID, map[string]any{
		"viewedSeq": 2,
		"anchor":    map[string]any{"kind": "element", "file": "index.html", "tag": "card"},
		"body":      "v2 root comment",
	})
	subRoot, _ := json.Marshal(map[string]any{
		"operationId":        uuid.NewString(),
		"viewedSeq":          2,
		"expectedCurrentSeq": 2,
		"items":              []map[string]any{{"id": pRoot.ID, "expectedRev": 1}},
	})
	srRec := f.do(&reviewerA, http.MethodPost, "/api/v1/artifacts/"+artID+"/html-discussion/submit",
		subRoot, map[string]string{"Content-Type": "application/json"})
	var srResp htmlSubmitResponse
	_ = json.Unmarshal(srRec.Body.Bytes(), &srResp)
	threadID := srResp.ThreadIDs[0]

	// INV-12164-6: CreateHTMLPending on v1 targeting a thread created on v2 returns 404.
	futureReplyBody, _ := json.Marshal(map[string]any{
		"operationId": uuid.NewString(),
		"viewedSeq":   1,
		"threadId":    threadID,
		"body":        "Probing v2 thread from v1",
	})
	if rec := f.do(&reviewerB, http.MethodPost, "/api/v1/artifacts/"+artID+"/html-discussion/pending",
		futureReplyBody, map[string]string{"Content-Type": "application/json"}); rec.Code != http.StatusNotFound {
		t.Fatalf("pending create with viewedSeq < thread.original_seq = %d, want 404 (body: %s)", rec.Code, rec.Body.String())
	}

	// reviewerB closes the thread.
	closeBody, _ := json.Marshal(map[string]any{"expectedRev": 1, "state": "closed"})
	if rec := f.do(&reviewerB, http.MethodPatch, "/api/v1/artifacts/"+artID+"/html-discussion/threads/"+threadID,
		closeBody, map[string]string{"Content-Type": "application/json"}); rec.Code != http.StatusOK {
		t.Fatalf("close thread = %d: %s", rec.Code, rec.Body.String())
	}
	revAfterClose, _, err := f.store.GetHTMLDiscussionRevision(context.Background(), artID)
	if err != nil {
		t.Fatalf("GetHTMLDiscussionRevision: %v", err)
	}

	// Draft create, edit, list (advisory matchStatus=thread_closed), and discard on closed thread
	// must NOT alter shared thread state or discussion revision.
	pDraft := createPendingViaHTTP(t, f, &reviewerB, artID, map[string]any{
		"viewedSeq": 2,
		"threadId":  threadID,
		"body":      "Private draft on closed thread",
	})
	updBody, _ := json.Marshal(map[string]any{"expectedRev": 1, "body": "Edited private draft"})
	if rec := f.do(&reviewerB, http.MethodPut, "/api/v1/artifacts/"+artID+"/html-discussion/pending/"+pDraft.ID,
		updBody, map[string]string{"Content-Type": "application/json"}); rec.Code != http.StatusOK {
		t.Fatalf("update pending on closed thread = %d: %s", rec.Code, rec.Body.String())
	}
	pendListRec := f.do(&reviewerB, http.MethodGet, "/api/v1/artifacts/"+artID+"/html-discussion/pending?version=2", nil, nil)
	var pendList htmlPendingListResponse
	_ = json.Unmarshal(pendListRec.Body.Bytes(), &pendList)
	if len(pendList.Items) != 1 || pendList.Items[0].MatchStatus != "thread_closed" {
		t.Fatalf("pending list matchStatus = %+v, want advisory thread_closed", pendList.Items)
	}
	if rec := f.do(&reviewerB, http.MethodDelete, "/api/v1/artifacts/"+artID+"/html-discussion/pending/"+pDraft.ID+"?expectedRev=2",
		nil, nil); rec.Code != http.StatusNoContent {
		t.Fatalf("delete pending = %d: %s", rec.Code, rec.Body.String())
	}
	revAfterDraftCycle, _, _ := f.store.GetHTMLDiscussionRevision(context.Background(), artID)
	if revAfterDraftCycle != revAfterClose {
		t.Fatalf("draft create/edit/discard bumped discussion rev: %d -> %d", revAfterClose, revAfterDraftCycle)
	}
	thStillClosed, _, _, _ := f.store.GetHTMLThread(context.Background(), artID, threadID, 0, 10)
	if thStillClosed.State != HTMLThreadStateClosed {
		t.Fatalf("thread state after draft discard = %q, want closed", thStillClosed.State)
	}

	// Now create a new reply draft and submit -> atomically reopens thread with 1 rev bump & 1 owner notice.
	pReply := createPendingViaHTTP(t, f, &reviewerB, artID, map[string]any{
		"viewedSeq": 2,
		"threadId":  threadID,
		"body":      "Reopening via reply",
	})
	opID := uuid.NewString()
	noticesBefore := countHTMLNotices(t, f, artID)
	replySub, _ := json.Marshal(map[string]any{
		"operationId":        opID,
		"viewedSeq":          2,
		"expectedCurrentSeq": 2,
		"items":              []map[string]any{{"id": pReply.ID, "expectedRev": 1}},
	})
	rsRec := f.do(&reviewerB, http.MethodPost, "/api/v1/artifacts/"+artID+"/html-discussion/submit",
		replySub, map[string]string{"Content-Type": "application/json"})
	if rsRec.Code != http.StatusOK {
		t.Fatalf("reply submit on closed thread = %d: %s", rsRec.Code, rsRec.Body.String())
	}
	var rsResp htmlSubmitResponse
	_ = json.Unmarshal(rsRec.Body.Bytes(), &rsResp)
	if rsResp.Revision != revAfterClose+1 || rsResp.Replayed {
		t.Fatalf("unexpected reply submit response: %+v (want rev %d)", rsResp, revAfterClose+1)
	}
	if noticesAfter := countHTMLNotices(t, f, artID); noticesAfter != noticesBefore+1 {
		t.Fatalf("notices queued = %d, want %d (single notice)", noticesAfter-noticesBefore, 1)
	}
	thReopened, comments, _, _ := f.store.GetHTMLThread(context.Background(), artID, threadID, 0, 10)
	if thReopened.State != HTMLThreadStateOpen || thReopened.ClosedByKind != "" || thReopened.ClosedByRef != "" || thReopened.ClosedAt != nil {
		t.Fatalf("reopened thread metadata not cleared: %+v", thReopened)
	}
	if len(comments) != 2 || comments[1].Ordinal != 2 {
		t.Fatalf("expected 2 comments with ordinal 2, got %+v", comments)
	}

	// Re-close the thread, then replay the earlier submit operationId (INV-12164-5):
	// must return 200 replayed=true and MUST NOT reopen the thread!
	reCloseBody, _ := json.Marshal(map[string]any{"expectedRev": thReopened.Rev, "state": "closed"})
	if rec := f.do(&reviewerA, http.MethodPatch, "/api/v1/artifacts/"+artID+"/html-discussion/threads/"+threadID,
		reCloseBody, map[string]string{"Content-Type": "application/json"}); rec.Code != http.StatusOK {
		t.Fatalf("re-close thread = %d: %s", rec.Code, rec.Body.String())
	}
	replayRec := f.do(&reviewerB, http.MethodPost, "/api/v1/artifacts/"+artID+"/html-discussion/submit",
		replySub, map[string]string{"Content-Type": "application/json"})
	if replayRec.Code != http.StatusOK {
		t.Fatalf("replay after re-close = %d: %s", replayRec.Code, replayRec.Body.String())
	}
	var replayResp htmlSubmitResponse
	_ = json.Unmarshal(replayRec.Body.Bytes(), &replayResp)
	if !replayResp.Replayed {
		t.Fatalf("expected replayed=true on duplicate operationId")
	}
	thAfterReplay, _, _, _ := f.store.GetHTMLThread(context.Background(), artID, threadID, 0, 10)
	if thAfterReplay.State != HTMLThreadStateClosed {
		t.Fatalf("receipt replay reopened a subsequently closed thread: state=%q", thAfterReplay.State)
	}

	// Same operationId with different digest still returns 409 operation_conflict.
	conflictSub, _ := json.Marshal(map[string]any{
		"operationId":        opID,
		"viewedSeq":          2,
		"expectedCurrentSeq": 2,
		"items":              []map[string]any{{"id": uuid.NewString(), "expectedRev": 1}},
	})
	if rec := f.do(&reviewerB, http.MethodPost, "/api/v1/artifacts/"+artID+"/html-discussion/submit",
		conflictSub, map[string]string{"Content-Type": "application/json"}); rec.Code != http.StatusConflict {
		t.Fatalf("mismatched digest on operationId = %d, want 409", rec.Code)
	}
}

func TestHTMLDiscussion12164_MixedBatchRollbackAndConcurrentReplies(t *testing.T) {
	f, artID := newHTMLPhase3Fixture(t, nil)

	reviewerA := principal{kind: PrincipalKindUser, ref: "user-a"}
	reviewerB := principal{kind: PrincipalKindUser, ref: "user-b"}
	f.host.allow(reviewerA, "project-1", PermissionRead, PermissionCreate)
	f.host.allow(reviewerB, "project-1", PermissionRead, PermissionCreate)
	f.addGrant(artID, reviewerA, GrantReview)
	f.addGrant(artID, reviewerB, GrantReview)

	// Create and close a thread.
	pRoot := createPendingViaHTTP(t, f, &reviewerA, artID, map[string]any{
		"viewedSeq": 1,
		"anchor":    map[string]any{"kind": "element", "file": "index.html", "tag": "card"},
		"body":      "Root thread",
	})
	subRoot, _ := json.Marshal(map[string]any{
		"operationId":        uuid.NewString(),
		"viewedSeq":          1,
		"expectedCurrentSeq": 1,
		"items":              []map[string]any{{"id": pRoot.ID, "expectedRev": 1}},
	})
	srRec := f.do(&reviewerA, http.MethodPost, "/api/v1/artifacts/"+artID+"/html-discussion/submit",
		subRoot, map[string]string{"Content-Type": "application/json"})
	var srResp htmlSubmitResponse
	_ = json.Unmarshal(srRec.Body.Bytes(), &srResp)
	threadID := srResp.ThreadIDs[0]

	closeBody, _ := json.Marshal(map[string]any{"expectedRev": 1, "state": "closed"})
	if rec := f.do(&reviewerB, http.MethodPatch, "/api/v1/artifacts/"+artID+"/html-discussion/threads/"+threadID,
		closeBody, map[string]string{"Content-Type": "application/json"}); rec.Code != http.StatusOK {
		t.Fatalf("close thread = %d", rec.Code)
	}

	// Mixed batch: 1 valid reply to closed thread + 1 item with stale expectedRev -> full rollback!
	pGood := createPendingViaHTTP(t, f, &reviewerB, artID, map[string]any{
		"viewedSeq": 1,
		"threadId":  threadID,
		"body":      "Valid reply",
	})
	pBad := createPendingViaHTTP(t, f, &reviewerB, artID, map[string]any{
		"viewedSeq": 1,
		"anchor":    map[string]any{"kind": "element", "file": "index.html", "tag": "card"},
		"body":      "Second item",
	})
	revBefore, _, _ := f.store.GetHTMLDiscussionRevision(context.Background(), artID)
	noticesBefore := countHTMLNotices(t, f, artID)

	mixedSub, _ := json.Marshal(map[string]any{
		"operationId":        uuid.NewString(),
		"viewedSeq":          1,
		"expectedCurrentSeq": 1,
		"items": []map[string]any{
			{"id": pGood.ID, "expectedRev": 1},
			{"id": pBad.ID, "expectedRev": 99}, // stale rev triggers rollback
		},
	})
	if rec := f.do(&reviewerB, http.MethodPost, "/api/v1/artifacts/"+artID+"/html-discussion/submit",
		mixedSub, map[string]string{"Content-Type": "application/json"}); rec.Code != http.StatusConflict {
		t.Fatalf("mixed batch with stale rev = %d, want 409", rec.Code)
	}
	thAfterFail, commentsAfterFail, _, _ := f.store.GetHTMLThread(context.Background(), artID, threadID, 0, 10)
	if thAfterFail.State != HTMLThreadStateClosed || len(commentsAfterFail) != 1 {
		t.Fatalf("mixed batch failure mutated thread: state=%q comments=%d", thAfterFail.State, len(commentsAfterFail))
	}
	if revAfter, _, _ := f.store.GetHTMLDiscussionRevision(context.Background(), artID); revAfter != revBefore {
		t.Fatalf("mixed batch failure bumped revision: %d -> %d", revBefore, revAfter)
	}
	if noticesAfter := countHTMLNotices(t, f, artID); noticesAfter != noticesBefore {
		t.Fatalf("mixed batch failure queued notices: %d -> %d", noticesBefore, noticesAfter)
	}

	// Concurrent replies from reviewerA and reviewerB to the same closed thread:
	// both succeed, ordinals are strictly 2 and 3, no deadlock.
	pReplyA := createPendingViaHTTP(t, f, &reviewerA, artID, map[string]any{
		"viewedSeq": 1,
		"threadId":  threadID,
		"body":      "Concurrent reply A",
	})
	var wg sync.WaitGroup
	codes := make([]int, 2)
	wg.Add(2)
	go func() {
		defer wg.Done()
		body, _ := json.Marshal(map[string]any{
			"operationId":        uuid.NewString(),
			"viewedSeq":          1,
			"expectedCurrentSeq": 1,
			"items":              []map[string]any{{"id": pGood.ID, "expectedRev": 1}},
		})
		codes[0] = f.do(&reviewerB, http.MethodPost, "/api/v1/artifacts/"+artID+"/html-discussion/submit",
			body, map[string]string{"Content-Type": "application/json"}).Code
	}()
	go func() {
		defer wg.Done()
		body, _ := json.Marshal(map[string]any{
			"operationId":        uuid.NewString(),
			"viewedSeq":          1,
			"expectedCurrentSeq": 1,
			"items":              []map[string]any{{"id": pReplyA.ID, "expectedRev": 1}},
		})
		codes[1] = f.do(&reviewerA, http.MethodPost, "/api/v1/artifacts/"+artID+"/html-discussion/submit",
			body, map[string]string{"Content-Type": "application/json"}).Code
	}()
	wg.Wait()
	if codes[0] != http.StatusOK || codes[1] != http.StatusOK {
		t.Fatalf("concurrent replies codes = %v, want [200 200]", codes)
	}
	thFinal, finalComments, _, _ := f.store.GetHTMLThread(context.Background(), artID, threadID, 0, 10)
	if thFinal.State != HTMLThreadStateOpen || len(finalComments) != 3 {
		t.Fatalf("after concurrent replies: state=%q comments=%d", thFinal.State, len(finalComments))
	}
	if finalComments[0].Ordinal != 1 || finalComments[1].Ordinal != 2 || finalComments[2].Ordinal != 3 {
		t.Fatalf("unexpected ordinals: %d, %d, %d", finalComments[0].Ordinal, finalComments[1].Ordinal, finalComments[2].Ordinal)
	}
}

type noInTxActorHost struct {
	*htmlFeatureHost
	inTx *atomic.Bool
}

func (h *noInTxActorHost) Permits(ctx context.Context, scopeRef, perm string) bool {
	if h.inTx.Load() {
		panic("Host.Permits called inside HTML discussion transaction")
	}
	return h.htmlFeatureHost.Permits(ctx, scopeRef, perm)
}

func (h *noInTxActorHost) Authorize(ctx context.Context, scopeRef, perm string) bool {
	if h.inTx.Load() {
		panic("Host.Authorize called inside HTML discussion transaction")
	}
	return h.htmlFeatureHost.Authorize(ctx, scopeRef, perm)
}

func TestHTMLDiscussion12164_NoInTxHostCallsAndTOCTOU(t *testing.T) {
	f, artID := newHTMLPhase3Fixture(t, nil)
	now := time.Date(2026, 12, 19, 19, 0, 0, 0, time.UTC)
	f.svc.nowFn = func() time.Time { return now }

	var inTx atomic.Bool
	f.svc.host = &noInTxActorHost{htmlFeatureHost: f.svc.host.(*htmlFeatureHost), inTx: &inTx}

	reviewerA := principal{kind: PrincipalKindUser, ref: "user-rev-a"}
	reviewerB := principal{kind: PrincipalKindUser, ref: "user-rev-b"}
	f.host.allow(reviewerA, "project-1", PermissionRead, PermissionCreate)
	f.host.allow(reviewerB, "project-1", PermissionRead, PermissionCreate)
	f.addGrant(artID, reviewerA, GrantReview)

	// Give reviewerB an explicit write grant so we can test write->review downgrade
	// AND full revocation between pre-check and tx lock.
	grantIDB := uuid.NewString()
	if _, err := f.store.PutGrant(context.Background(), &Grant{
		ID:          grantIDB,
		ArtifactID:  artID,
		SubjectKind: SubjectPrincipal,
		SubjectRef:  PrincipalRef(reviewerB.kind, reviewerB.ref),
		Permission:  GrantWrite,
		CreatedAt:   now,
	}, MaxGrantsPerArtifact, true, &Actor{Kind: agentA.kind, Ref: agentA.ref, Authority: "owner"}); err != nil {
		t.Fatalf("PutGrant reviewerB: %v", err)
	}

	// reviewerA creates a root thread and closes it.
	pRoot := createPendingViaHTTP(t, f, &reviewerA, artID, map[string]any{
		"viewedSeq": 1,
		"anchor":    map[string]any{"kind": "element", "file": "index.html", "tag": "card"},
		"body":      "Thread by A",
	})
	subRoot, _ := json.Marshal(map[string]any{
		"operationId":        uuid.NewString(),
		"viewedSeq":          1,
		"expectedCurrentSeq": 1,
		"items":              []map[string]any{{"id": pRoot.ID, "expectedRev": 1}},
	})
	srRec := f.do(&reviewerA, http.MethodPost, "/api/v1/artifacts/"+artID+"/html-discussion/submit",
		subRoot, map[string]string{"Content-Type": "application/json"})
	var srResp htmlSubmitResponse
	_ = json.Unmarshal(srRec.Body.Bytes(), &srResp)
	threadID := srResp.ThreadIDs[0]

	closeBody, _ := json.Marshal(map[string]any{"expectedRev": 1, "state": "closed"})
	if rec := f.do(&reviewerA, http.MethodPatch, "/api/v1/artifacts/"+artID+"/html-discussion/threads/"+threadID,
		closeBody, map[string]string{"Content-Type": "application/json"}); rec.Code != http.StatusOK {
		t.Fatalf("close thread = %d", rec.Code)
	}

	// reviewerB creates a reply draft while still holding GrantWrite.
	pReplyB := createPendingViaHTTP(t, f, &reviewerB, artID, map[string]any{
		"viewedSeq": 1,
		"threadId":  threadID,
		"body":      "Reply by B",
	})

	a, err := f.store.GetArtifact(context.Background(), artID)
	if err != nil {
		t.Fatalf("GetArtifact: %v", err)
	}
	b, _ := f.svc.backend()

	// Precompute actor validator for reviewerB BEFORE entering tx.
	reqB := withPrincipal(httptest.NewRequest(http.MethodPatch, "/", nil), reviewerB)
	recB := httptest.NewRecorder()
	validateActorB, ok := f.svc.prepareHTMLActorWriteValidator(recB, reqB, b, a, reviewerB.kind, reviewerB.ref)
	if !ok || validateActorB == nil {
		t.Fatalf("prepareHTMLActorWriteValidator failed: %d %s", recB.Code, recB.Body.String())
	}

	// Flip inTx=true: ANY call to Host.Permits / Host.Authorize inside tx will panic!
	inTx.Store(true)
	defer inTx.Store(false)

	// 1. Downgrade reviewerB's grant from write -> review between pre-check and tx lock:
	// manual reopen of reviewerA's closed thread must fail closed (ErrHTMLForbidden).
	if _, err := f.store.PutGrant(context.Background(), &Grant{
		ID:          grantIDB,
		ArtifactID:  artID,
		SubjectKind: SubjectPrincipal,
		SubjectRef:  PrincipalRef(reviewerB.kind, reviewerB.ref),
		Permission:  GrantReview,
		CreatedAt:   now,
	}, MaxGrantsPerArtifact, true, &Actor{Kind: agentA.kind, Ref: agentA.ref, Authority: "owner"}); err != nil {
		t.Fatalf("downgrade grant: %v", err)
	}
	if _, err := f.store.SetHTMLThreadState(context.Background(), SetHTMLThreadStateInput{
		ArtifactID:        artID,
		ThreadID:          threadID,
		State:             HTMLThreadStateOpen,
		ExpectedRev:       2,
		ActorKind:         reviewerB.kind,
		ActorRef:          reviewerB.ref,
		CanComment:        true,
		CanPublish:        true, // stale pre-check!
		Now:               now,
		ValidateActorInTx: validateActorB,
	}); err != ErrHTMLForbidden {
		t.Fatalf("SetHTMLThreadState after write->review downgrade err = %v, want ErrHTMLForbidden", err)
	}

	// 2. Revoke reviewerB's grant completely between pre-check and tx lock:
	// both SetHTMLThreadState (close) and SubmitHTMLDiscussion (reply-reopen) fail closed with ErrHTMLForbidden.
	if err := f.store.DeleteGrant(context.Background(), artID, grantIDB, &Actor{Kind: agentA.kind, Ref: agentA.ref, Authority: "owner"}); err != nil {
		t.Fatalf("DeleteGrant: %v", err)
	}
	if _, err := f.store.SetHTMLThreadState(context.Background(), SetHTMLThreadStateInput{
		ArtifactID:        artID,
		ThreadID:          threadID,
		State:             HTMLThreadStateClosed,
		ExpectedRev:       2,
		ActorKind:         reviewerB.kind,
		ActorRef:          reviewerB.ref,
		CanComment:        true,
		CanPublish:        false,
		Now:               now,
		ValidateActorInTx: validateActorB,
	}); err != ErrHTMLForbidden {
		t.Fatalf("SetHTMLThreadState after grant revocation err = %v, want ErrHTMLForbidden", err)
	}
	if _, err := f.store.SubmitHTMLDiscussion(context.Background(), HTMLSubmitInput{
		ArtifactID:         artID,
		ActorKind:          reviewerB.kind,
		ActorRef:           reviewerB.ref,
		OperationID:        uuid.NewString(),
		RequestDigest:      uuid.NewString(),
		ViewedSeq:          1,
		ExpectedCurrentSeq: 1,
		Items:              []HTMLSubmitItemSpec{{ID: pReplyB.ID, ExpectedRev: 1}},
		Now:                now,
		ValidateActorInTx:  validateActorB,
	}); err != ErrHTMLForbidden {
		t.Fatalf("SubmitHTMLDiscussion after grant revocation err = %v, want ErrHTMLForbidden", err)
	}

	// Verify closed thread stayed closed and pending draft stayed intact.
	thCheck, commentsCheck, _, _ := f.store.GetHTMLThread(context.Background(), artID, threadID, 0, 10)
	if thCheck.State != HTMLThreadStateClosed || len(commentsCheck) != 1 {
		t.Fatalf("revoked submit mutated thread: state=%q comments=%d", thCheck.State, len(commentsCheck))
	}
	if _, err := f.store.GetHTMLPending(context.Background(), artID, pReplyB.ID, reviewerB.kind, reviewerB.ref, now); err != nil {
		t.Fatalf("revoked submit deleted pending item: %v", err)
	}
}

func countHTMLNotices(t *testing.T, f *fixture, artifactID string) int {
	t.Helper()
	var n int
	if err := f.store.(*sqlStore).db.QueryRow(`SELECT COUNT(*) FROM artifact_html_notice WHERE artifact_id = ?`, artifactID).Scan(&n); err != nil {
		t.Fatalf("count notices: %v", err)
	}
	return n
}
