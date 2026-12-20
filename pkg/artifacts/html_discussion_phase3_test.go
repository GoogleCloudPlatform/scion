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
	"testing"
	"time"

	"github.com/google/uuid"
)

func publishTestHTMLNextVersion(t *testing.T, f *fixture, artID, htmlBody, indexJSON string) int {
	t.Helper()
	files := bundle{
		"index.html": []byte(htmlBody),
	}
	if indexJSON != "" {
		files[HTMLReviewIndexFile] = []byte(indexJSON)
	}
	req := files.manifest("index.html")
	req.Kind = VersionKindPublish
	resp := f.publishBundle(agentA, "/api/v1/artifacts/"+artID+"/versions", req, files)
	return resp.Version.Seq
}

func newHTMLPhase3Fixture(t *testing.T, features map[string]bool) (*fixture, string) {
	t.Helper()
	f := newFixture(t, false)
	if features == nil {
		features = map[string]bool{
			FeatureHTMLReviews:    true,
			FeatureReviewRequests: true,
		}
	}
	f.svc.host = &htmlFeatureHost{
		fakeHost: f.host,
		features: features,
	}
	artID := publishTestHTMLArtifact(t, f,
		`<html><body><section data-review-id="card">Card v1</section><section data-review-id="old-card">Old v1</section></body></html>`,
		`{"schemaVersion":1,"targets":[{"tag":"card","file":"index.html","label":"Pricing Card"},{"tag":"old-card","file":"index.html","label":"Legacy Card"}]}`,
	)
	f.addGrant(artID, userU, GrantReview)
	return f, artID
}

func createPendingViaHTTP(t *testing.T, f *fixture, who *principal, artID string, body map[string]any) htmlPendingDTO {
	t.Helper()
	if _, ok := body["operationId"]; !ok {
		body["operationId"] = uuid.NewString()
	}
	raw, _ := json.Marshal(body)
	rec := f.do(who, http.MethodPost, "/api/v1/artifacts/"+artID+"/html-discussion/pending",
		raw, map[string]string{"Content-Type": "application/json"})
	if rec.Code != http.StatusCreated && rec.Code != http.StatusOK {
		t.Fatalf("create pending status = %d: %s", rec.Code, rec.Body.String())
	}
	var out htmlPendingDTO
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
		t.Fatalf("unmarshal pending: %v", err)
	}
	return out
}

func TestHTMLDiscussionPhase3_MultiItemOrderedSubmitAndAtomicRollback(t *testing.T) {
	f, artID := newHTMLPhase3Fixture(t, nil)

	// Seed an existing open thread so our batch can include both new roots and a reply.
	seed := createPendingViaHTTP(t, f, &userU, artID, map[string]any{
		"viewedSeq": 1,
		"anchor":    map[string]any{"kind": "element", "file": "index.html", "tag": "card", "excerpt": "Card v1"},
		"body":      "Seed root",
	})
	seedSub, _ := json.Marshal(map[string]any{
		"operationId":        uuid.NewString(),
		"viewedSeq":          1,
		"expectedCurrentSeq": 1,
		"items":              []map[string]any{{"id": seed.ID, "expectedRev": 1}},
	})
	seedRec := f.do(&userU, http.MethodPost, "/api/v1/artifacts/"+artID+"/html-discussion/submit",
		seedSub, map[string]string{"Content-Type": "application/json"})
	if seedRec.Code != http.StatusOK {
		t.Fatalf("seed submit = %d: %s", seedRec.Code, seedRec.Body.String())
	}
	var seedResp htmlSubmitResponse
	_ = json.Unmarshal(seedRec.Body.Bytes(), &seedResp)
	seedThreadID := seedResp.ThreadIDs[0]
	seedRootCommentID := seedResp.CommentIDs[0]

	// Create 4 pending items: p1 (root), p2 (reply with replyToId), p3 (root), p4 (extra tab item not submitted).
	p1 := createPendingViaHTTP(t, f, &userU, artID, map[string]any{
		"viewedSeq": 1,
		"anchor":    map[string]any{"kind": "element", "file": "index.html", "tag": "card", "excerpt": "Card v1"},
		"body":      "First batch root",
	})
	p2 := createPendingViaHTTP(t, f, &userU, artID, map[string]any{
		"viewedSeq": 1,
		"threadId":  seedThreadID,
		"replyToId": seedRootCommentID,
		"body":      "Second batch reply",
	})
	p3 := createPendingViaHTTP(t, f, &userU, artID, map[string]any{
		"viewedSeq": 1,
		"anchor":    map[string]any{"kind": "element", "file": "index.html", "tag": "old-card", "excerpt": "Old v1"},
		"body":      "Third batch root",
	})
	p4 := createPendingViaHTTP(t, f, &userU, artID, map[string]any{
		"viewedSeq": 1,
		"anchor":    map[string]any{"kind": "element", "file": "index.html", "tag": "card", "excerpt": "Card v1"},
		"body":      "Added by another tab",
	})

	// Duplicate item IDs rejected with 400.
	dupBody, _ := json.Marshal(map[string]any{
		"operationId":        uuid.NewString(),
		"viewedSeq":          1,
		"expectedCurrentSeq": 1,
		"items": []map[string]any{
			{"id": p1.ID, "expectedRev": 1},
			{"id": p1.ID, "expectedRev": 1},
		},
	})
	dupRec := f.do(&userU, http.MethodPost, "/api/v1/artifacts/"+artID+"/html-discussion/submit",
		dupBody, map[string]string{"Content-Type": "application/json"})
	if dupRec.Code != http.StatusBadRequest {
		t.Fatalf("duplicate submit item status = %d, want 400", dupRec.Code)
	}

	// Edit p2 in another tab (bumping its rev to 2), then try submitting [p1(rev=1), p2(stale rev=1), p3(rev=1)].
	putBody, _ := json.Marshal(map[string]any{"expectedRev": 1, "body": "Second batch reply (edited)"})
	putRec := f.do(&userU, http.MethodPut, "/api/v1/artifacts/"+artID+"/html-discussion/pending/"+p2.ID,
		putBody, map[string]string{"Content-Type": "application/json"})
	if putRec.Code != http.StatusOK {
		t.Fatalf("edit p2 = %d: %s", putRec.Code, putRec.Body.String())
	}

	conflictSub, _ := json.Marshal(map[string]any{
		"operationId":        uuid.NewString(),
		"viewedSeq":          1,
		"expectedCurrentSeq": 1,
		"items": []map[string]any{
			{"id": p1.ID, "expectedRev": 1},
			{"id": p2.ID, "expectedRev": 1}, // stale!
			{"id": p3.ID, "expectedRev": 1},
		},
	})
	conflictRec := f.do(&userU, http.MethodPost, "/api/v1/artifacts/"+artID+"/html-discussion/submit",
		conflictSub, map[string]string{"Content-Type": "application/json"})
	if conflictRec.Code != http.StatusConflict {
		t.Fatalf("stale-rev batch submit = %d, want 409 (body: %s)", conflictRec.Code, conflictRec.Body.String())
	}
	var conflictPayload struct {
		Error     string               `json:"error"`
		ItemID    string               `json:"itemId"`
		StoredRev int                  `json:"storedRev"`
		Conflicts []HTMLSubmitConflict `json:"conflicts"`
	}
	if err := json.Unmarshal(conflictRec.Body.Bytes(), &conflictPayload); err != nil {
		t.Fatalf("unmarshal conflict payload: %v", err)
	}
	if conflictPayload.Error != "pending_conflict" || conflictPayload.ItemID != p2.ID || conflictPayload.StoredRev != 2 {
		t.Fatalf("unexpected conflict payload: %+v", conflictPayload)
	}
	if len(conflictPayload.Conflicts) != 1 || conflictPayload.Conflicts[0].ItemID != p2.ID {
		t.Fatalf("expected per-item conflict for p2, got: %+v", conflictPayload.Conflicts)
	}

	// Verify strict atomic rollback: p1, p2, p3, p4 all remain pending, and only seedThread exists.
	pendRec := f.do(&userU, http.MethodGet, "/api/v1/artifacts/"+artID+"/html-discussion/pending", nil, nil)
	var pendList htmlPendingListResponse
	_ = json.Unmarshal(pendRec.Body.Bytes(), &pendList)
	if len(pendList.Items) != 4 {
		t.Fatalf("pending count after rollback = %d, want 4", len(pendList.Items))
	}
	discRec := f.do(&userU, http.MethodGet, "/api/v1/artifacts/"+artID+"/html-discussion", nil, nil)
	var disc htmlDiscussionResponse
	_ = json.Unmarshal(discRec.Body.Bytes(), &disc)
	if len(disc.Threads) != 1 {
		t.Fatalf("thread count after rollback = %d, want 1", len(disc.Threads))
	}

	// Now submit [p1(rev=1), p2(rev=2), p3(rev=1)] in exact order (leaving p4 untouched).
	opID := uuid.NewString()
	okSub, _ := json.Marshal(map[string]any{
		"operationId":        opID,
		"viewedSeq":          1,
		"expectedCurrentSeq": 1,
		"items": []map[string]any{
			{"id": p1.ID, "expectedRev": 1},
			{"id": p2.ID, "expectedRev": 2},
			{"id": p3.ID, "expectedRev": 1},
		},
	})
	okRec := f.do(&userU, http.MethodPost, "/api/v1/artifacts/"+artID+"/html-discussion/submit",
		okSub, map[string]string{"Content-Type": "application/json"})
	if okRec.Code != http.StatusOK {
		t.Fatalf("multi-item submit = %d: %s", okRec.Code, okRec.Body.String())
	}
	var okResp htmlSubmitResponse
	_ = json.Unmarshal(okRec.Body.Bytes(), &okResp)
	if len(okResp.CommentIDs) != 3 || okResp.CommentIDs[0] != p1.ID || okResp.CommentIDs[1] != p2.ID || okResp.CommentIDs[2] != p3.ID {
		t.Fatalf("submitted comment order mismatch: %+v", okResp.CommentIDs)
	}
	if okResp.ThreadIDs[1] != seedThreadID {
		t.Fatalf("reply threadId = %s, want %s", okResp.ThreadIDs[1], seedThreadID)
	}
	if okResp.Delivery != "queued" {
		t.Fatalf("delivery = %q, want queued", okResp.Delivery)
	}

	// Stale tab never consumes p4 added by another tab.
	pendAfterRec := f.do(&userU, http.MethodGet, "/api/v1/artifacts/"+artID+"/html-discussion/pending", nil, nil)
	var pendAfter htmlPendingListResponse
	_ = json.Unmarshal(pendAfterRec.Body.Bytes(), &pendAfter)
	if len(pendAfter.Items) != 1 || pendAfter.Items[0].ID != p4.ID {
		t.Fatalf("expected only p4 to remain pending, got: %+v", pendAfter.Items)
	}

	// Replay with same operationId + identical request is idempotent.
	replayRec := f.do(&userU, http.MethodPost, "/api/v1/artifacts/"+artID+"/html-discussion/submit",
		okSub, map[string]string{"Content-Type": "application/json"})
	if replayRec.Code != http.StatusOK {
		t.Fatalf("replay submit = %d: %s", replayRec.Code, replayRec.Body.String())
	}
	var replayResp htmlSubmitResponse
	_ = json.Unmarshal(replayRec.Body.Bytes(), &replayResp)
	if !replayResp.Replayed || len(replayResp.CommentIDs) != 3 || replayResp.Revision != okResp.Revision {
		t.Fatalf("unexpected replay response: %+v", replayResp)
	}

	// Same operationId with different digest returns 409 operation_conflict.
	diffSub, _ := json.Marshal(map[string]any{
		"operationId":        opID,
		"viewedSeq":          1,
		"expectedCurrentSeq": 1,
		"items":              []map[string]any{{"id": p4.ID, "expectedRev": 1}},
	})
	diffRec := f.do(&userU, http.MethodPost, "/api/v1/artifacts/"+artID+"/html-discussion/submit",
		diffSub, map[string]string{"Content-Type": "application/json"})
	if diffRec.Code != http.StatusConflict {
		t.Fatalf("different-digest replay = %d, want 409", diffRec.Code)
	}
}

func TestHTMLDiscussionPhase3_EarlierPublicationGuardsAndViewedSeqAdvance(t *testing.T) {
	f, artID := newHTMLPhase3Fixture(t, nil)

	// Create two pending items on v1: one on "card" (survives in v2) and one on "old-card" (removed in v2).
	pKeep := createPendingViaHTTP(t, f, &userU, artID, map[string]any{
		"viewedSeq": 1,
		"anchor":    map[string]any{"kind": "element", "file": "index.html", "tag": "card", "excerpt": "Card v1"},
		"body":      "Keep on v1",
	})
	pAdvance := createPendingViaHTTP(t, f, &userU, artID, map[string]any{
		"viewedSeq": 1,
		"anchor":    map[string]any{"kind": "element", "file": "index.html", "tag": "card", "excerpt": "Card v1"},
		"body":      "Will advance to v2",
	})
	pDetached := createPendingViaHTTP(t, f, &userU, artID, map[string]any{
		"viewedSeq": 1,
		"anchor":    map[string]any{"kind": "element", "file": "index.html", "tag": "old-card", "excerpt": "Old v1"},
		"body":      "Detached in v2",
	})

	// Publish v2 where "card" survives (renamed label) and "old-card" is removed.
	v2Seq := publishTestHTMLNextVersion(t, f, artID,
		`<html><body><section data-review-id="card">Card v2</section></body></html>`,
		`{"schemaVersion":1,"targets":[{"tag":"card","file":"index.html","label":"Pricing Card v2"}]}`,
	)
	if v2Seq != 2 {
		t.Fatalf("v2Seq = %d, want 2", v2Seq)
	}

	// GET /pending returns currentSeq=2 and matchStatus for each item.
	pendRec := f.do(&userU, http.MethodGet, "/api/v1/artifacts/"+artID+"/html-discussion/pending", nil, nil)
	if pendRec.Code != http.StatusOK {
		t.Fatalf("GET /pending = %d: %s", pendRec.Code, pendRec.Body.String())
	}
	var pendResp htmlPendingListResponse
	_ = json.Unmarshal(pendRec.Body.Bytes(), &pendResp)
	if pendResp.CurrentSeq != 2 || len(pendResp.Items) != 3 {
		t.Fatalf("unexpected pending response: %+v", pendResp)
	}
	byID := map[string]htmlPendingDTO{}
	for _, it := range pendResp.Items {
		byID[it.ID] = it
	}
	if byID[pAdvance.ID].MatchStatus != "matched" || byID[pAdvance.ID].CurrentTargetLabel != "Pricing Card v2" {
		t.Fatalf("expected matched status for surviving card, got: %+v", byID[pAdvance.ID])
	}
	if byID[pDetached.ID].MatchStatus != "detached" {
		t.Fatalf("expected detached status for removed old-card, got: %+v", byID[pDetached.ID])
	}

	// Submitting v1 item with stale expectedCurrentSeq=1 returns 409 stale_publication with currentSeq=2.
	staleSeqSub, _ := json.Marshal(map[string]any{
		"operationId":        uuid.NewString(),
		"viewedSeq":          1,
		"expectedCurrentSeq": 1,
		"items":              []map[string]any{{"id": pKeep.ID, "expectedRev": 1}},
	})
	staleSeqRec := f.do(&userU, http.MethodPost, "/api/v1/artifacts/"+artID+"/html-discussion/submit",
		staleSeqSub, map[string]string{"Content-Type": "application/json"})
	if staleSeqRec.Code != http.StatusConflict {
		t.Fatalf("stale expectedCurrentSeq = %d, want 409", staleSeqRec.Code)
	}

	// Submitting v1 item with expectedCurrentSeq=2 but WITHOUT checkedAgainstSeq=2 returns 409.
	noAckSub, _ := json.Marshal(map[string]any{
		"operationId":        uuid.NewString(),
		"viewedSeq":          1,
		"expectedCurrentSeq": 2,
		"items":              []map[string]any{{"id": pKeep.ID, "expectedRev": 1}},
	})
	noAckRec := f.do(&userU, http.MethodPost, "/api/v1/artifacts/"+artID+"/html-discussion/submit",
		noAckSub, map[string]string{"Content-Type": "application/json"})
	if noAckRec.Code != http.StatusConflict {
		t.Fatalf("missing checkedAgainstSeq = %d, want 409 (body: %s)", noAckRec.Code, noAckRec.Body.String())
	}

	// Submitting pKeep WITH checkedAgainstSeq=2 (historical Keep on v1) succeeds.
	keepSub, _ := json.Marshal(map[string]any{
		"operationId":        uuid.NewString(),
		"viewedSeq":          1,
		"expectedCurrentSeq": 2,
		"items":              []map[string]any{{"id": pKeep.ID, "expectedRev": 1, "checkedAgainstSeq": 2}},
	})
	keepRec := f.do(&userU, http.MethodPost, "/api/v1/artifacts/"+artID+"/html-discussion/submit",
		keepSub, map[string]string{"Content-Type": "application/json"})
	if keepRec.Code != http.StatusOK {
		t.Fatalf("historical submit with checkedAgainstSeq=2 = %d: %s", keepRec.Code, keepRec.Body.String())
	}

	// Advancing viewedSeq to 2 on pDetached fails with 409 anchor_mismatch.
	badAdvBody, _ := json.Marshal(map[string]any{"expectedRev": 1, "body": "Try v2", "viewedSeq": 2})
	badAdvRec := f.do(&userU, http.MethodPut, "/api/v1/artifacts/"+artID+"/html-discussion/pending/"+pDetached.ID,
		badAdvBody, map[string]string{"Content-Type": "application/json"})
	if badAdvRec.Code != http.StatusConflict {
		t.Fatalf("advance detached pending to v2 = %d, want 409 (body: %s)", badAdvRec.Code, badAdvRec.Body.String())
	}

	// Advancing viewedSeq to 2 on pAdvance succeeds while preserving startedSeq=1 and initialAnchor!
	advBody, _ := json.Marshal(map[string]any{"expectedRev": 1, "body": "Edited for v2", "viewedSeq": 2, "excerpt": "Card v2"})
	advRec := f.do(&userU, http.MethodPut, "/api/v1/artifacts/"+artID+"/html-discussion/pending/"+pAdvance.ID,
		advBody, map[string]string{"Content-Type": "application/json"})
	if advRec.Code != http.StatusOK {
		t.Fatalf("advance matched pending to v2 = %d: %s", advRec.Code, advRec.Body.String())
	}
	var advanced htmlPendingDTO
	_ = json.Unmarshal(advRec.Body.Bytes(), &advanced)
	if advanced.StartedSeq != 1 || advanced.ViewedSeq != 2 || advanced.Rev != 2 || advanced.InitialAnchor.Excerpt != "Card v1" {
		t.Fatalf("unexpected advanced pending: %+v", advanced)
	}

	// Submitting pAdvance on v2 still requires checkedAgainstSeq=2 because startedSeq=1 != currentSeq=2.
	advNoAck, _ := json.Marshal(map[string]any{
		"operationId":        uuid.NewString(),
		"viewedSeq":          2,
		"expectedCurrentSeq": 2,
		"items":              []map[string]any{{"id": pAdvance.ID, "expectedRev": 2}},
	})
	if rec := f.do(&userU, http.MethodPost, "/api/v1/artifacts/"+artID+"/html-discussion/submit",
		advNoAck, map[string]string{"Content-Type": "application/json"}); rec.Code != http.StatusConflict {
		t.Fatalf("v2-advanced submit without checkedAgainstSeq = %d, want 409", rec.Code)
	}

	// With checkedAgainstSeq=2, thread originates on v2 while root comment retains startedSeq=1.
	advOk, _ := json.Marshal(map[string]any{
		"operationId":        uuid.NewString(),
		"viewedSeq":          2,
		"expectedCurrentSeq": 2,
		"items":              []map[string]any{{"id": pAdvance.ID, "expectedRev": 2, "checkedAgainstSeq": 2}},
	})
	advOkRec := f.do(&userU, http.MethodPost, "/api/v1/artifacts/"+artID+"/html-discussion/submit",
		advOk, map[string]string{"Content-Type": "application/json"})
	if advOkRec.Code != http.StatusOK {
		t.Fatalf("v2-advanced submit with checkedAgainstSeq=2 = %d: %s", advOkRec.Code, advOkRec.Body.String())
	}
	var advResp htmlSubmitResponse
	_ = json.Unmarshal(advOkRec.Body.Bytes(), &advResp)

	tRec := f.do(&userU, http.MethodGet, "/api/v1/artifacts/"+artID+"/html-discussion/threads/"+advResp.ThreadIDs[0]+"?version=2", nil, nil)
	var tDetail htmlThreadDetailResponse
	_ = json.Unmarshal(tRec.Body.Bytes(), &tDetail)
	if tDetail.OriginalSeq != 2 || len(tDetail.Comments) != 1 || tDetail.Comments[0].StartedSeq != 1 || tDetail.Comments[0].ViewedSeq != 2 {
		t.Fatalf("expected thread originalSeq=2 and root startedSeq=1 viewedSeq=2, got: %+v", tDetail)
	}
}

func TestHTMLDiscussionPhase3_AtomicDiscard(t *testing.T) {
	f, artID := newHTMLPhase3Fixture(t, nil)

	p1 := createPendingViaHTTP(t, f, &userU, artID, map[string]any{
		"viewedSeq": 1,
		"anchor":    map[string]any{"kind": "element", "file": "index.html", "tag": "card"},
		"body":      "Draft 1",
	})
	p2 := createPendingViaHTTP(t, f, &userU, artID, map[string]any{
		"viewedSeq": 1,
		"anchor":    map[string]any{"kind": "element", "file": "index.html", "tag": "card"},
		"body":      "Draft 2",
	})
	otherP := createPendingViaHTTP(t, f, &agentA, artID, map[string]any{
		"viewedSeq": 1,
		"anchor":    map[string]any{"kind": "element", "file": "index.html", "tag": "card"},
		"body":      "Agent draft",
	})

	// Discard with wrong rev on p2 rolls back p1 too (409).
	badRevBody, _ := json.Marshal(map[string]any{
		"items": []map[string]any{
			{"id": p1.ID, "expectedRev": 1},
			{"id": p2.ID, "expectedRev": 99},
		},
	})
	if rec := f.do(&userU, http.MethodPost, "/api/v1/artifacts/"+artID+"/html-discussion/pending/discard",
		badRevBody, map[string]string{"Content-Type": "application/json"}); rec.Code != http.StatusConflict {
		t.Fatalf("atomic discard wrong rev = %d, want 409", rec.Code)
	}

	// Discard including another principal's item returns 404 (SEC-6) and rolls back p1.
	otherPrincipalBody, _ := json.Marshal(map[string]any{
		"items": []map[string]any{
			{"id": p1.ID, "expectedRev": 1},
			{"id": otherP.ID, "expectedRev": 1},
		},
	})
	if rec := f.do(&userU, http.MethodPost, "/api/v1/artifacts/"+artID+"/html-discussion/pending/discard",
		otherPrincipalBody, map[string]string{"Content-Type": "application/json"}); rec.Code != http.StatusNotFound {
		t.Fatalf("atomic discard other principal = %d, want 404", rec.Code)
	}

	// Both p1 and p2 still exist.
	pendRec := f.do(&userU, http.MethodGet, "/api/v1/artifacts/"+artID+"/html-discussion/pending", nil, nil)
	var pend htmlPendingListResponse
	_ = json.Unmarshal(pendRec.Body.Bytes(), &pend)
	if len(pend.Items) != 2 {
		t.Fatalf("pending count after failed discards = %d, want 2", len(pend.Items))
	}

	// Valid atomic discard deletes both p1 and p2.
	okBody, _ := json.Marshal(map[string]any{
		"items": []map[string]any{
			{"id": p1.ID, "expectedRev": 1},
			{"id": p2.ID, "expectedRev": 1},
		},
	})
	if rec := f.do(&userU, http.MethodPost, "/api/v1/artifacts/"+artID+"/html-discussion/pending/discard",
		okBody, map[string]string{"Content-Type": "application/json"}); rec.Code != http.StatusNoContent {
		t.Fatalf("valid atomic discard = %d, want 204", rec.Code)
	}
	pendAfterRec := f.do(&userU, http.MethodGet, "/api/v1/artifacts/"+artID+"/html-discussion/pending", nil, nil)
	var pendAfter htmlPendingListResponse
	_ = json.Unmarshal(pendAfterRec.Body.Bytes(), &pendAfter)
	if len(pendAfter.Items) != 0 {
		t.Fatalf("pending count after valid discard = %d, want 0", len(pendAfter.Items))
	}
}

func TestHTMLDiscussionPhase3_CloseReopenAndReplyRace(t *testing.T) {
	f, artID := newHTMLPhase3Fixture(t, nil)
	otherReviewer := principal{kind: PrincipalKindUser, ref: "user-other"}
	f.addGrant(artID, otherReviewer, GrantReview)

	var hookEvents []HTMLDiscussionCommitEvent
	f.svc.SetHTMLDiscussionCommitHook(func(_ context.Context, ev HTMLDiscussionCommitEvent) {
		hookEvents = append(hookEvents, ev)
	})

	// userU creates and submits a root thread.
	pRoot := createPendingViaHTTP(t, f, &userU, artID, map[string]any{
		"viewedSeq": 1,
		"anchor":    map[string]any{"kind": "element", "file": "index.html", "tag": "card"},
		"body":      "Thread by userU",
	})
	subBody, _ := json.Marshal(map[string]any{
		"operationId":        uuid.NewString(),
		"viewedSeq":          1,
		"expectedCurrentSeq": 1,
		"items":              []map[string]any{{"id": pRoot.ID, "expectedRev": 1}},
	})
	subRec := f.do(&userU, http.MethodPost, "/api/v1/artifacts/"+artID+"/html-discussion/submit",
		subBody, map[string]string{"Content-Type": "application/json"})
	var subResp htmlSubmitResponse
	_ = json.Unmarshal(subRec.Body.Bytes(), &subResp)
	threadID := subResp.ThreadIDs[0]

	// otherReviewer (participant with review grant, neither root author nor publisher)
	// can close an open thread; PATCH response reports canClose=false on the now-closed thread.
	closeBody, _ := json.Marshal(map[string]any{"expectedRev": 1, "state": "closed"})
	otherCloseRec := f.do(&otherReviewer, http.MethodPatch, "/api/v1/artifacts/"+artID+"/html-discussion/threads/"+threadID,
		closeBody, map[string]string{"Content-Type": "application/json"})
	if otherCloseRec.Code != http.StatusOK {
		t.Fatalf("participant close = %d, want 200 (body: %s)", otherCloseRec.Code, otherCloseRec.Body.String())
	}
	var otherCloseResp patchHTMLThreadResponse
	_ = json.Unmarshal(otherCloseRec.Body.Bytes(), &otherCloseResp)
	if otherCloseResp.State != HTMLThreadStateClosed || otherCloseResp.Rev != 2 || otherCloseResp.ClosedAt == nil || otherCloseResp.CanClose {
		t.Fatalf("unexpected participant close response: %+v", otherCloseResp)
	}

	// otherReviewer cannot manually reopen the closed thread (403 forbidden).
	otherReopenBody, _ := json.Marshal(map[string]any{"expectedRev": 2, "state": "open"})
	if rec := f.do(&otherReviewer, http.MethodPatch, "/api/v1/artifacts/"+artID+"/html-discussion/threads/"+threadID,
		otherReopenBody, map[string]string{"Content-Type": "application/json"}); rec.Code != http.StatusForbidden {
		t.Fatalf("unauthorized manual reopen = %d, want 403 (body: %s)", rec.Code, rec.Body.String())
	}

	// Root author userU reopens the thread (rev=3), then otherReviewer drafts a reply while open.
	reopenByAuthor, _ := json.Marshal(map[string]any{"expectedRev": 2, "state": "open"})
	if rec := f.do(&userU, http.MethodPatch, "/api/v1/artifacts/"+artID+"/html-discussion/threads/"+threadID,
		reopenByAuthor, map[string]string{"Content-Type": "application/json"}); rec.Code != http.StatusOK {
		t.Fatalf("root author reopen = %d: %s", rec.Code, rec.Body.String())
	}

	pReply := createPendingViaHTTP(t, f, &otherReviewer, artID, map[string]any{
		"viewedSeq": 1,
		"threadId":  threadID,
		"body":      "Racing reply",
	})

	// Root author userU closes the thread -> 200, rev=4, discussion rev bumped, NoticeQueued=false.
	hookCountBefore := len(hookEvents)
	closeBody3, _ := json.Marshal(map[string]any{"expectedRev": 3, "state": "closed"})
	closeRec := f.do(&userU, http.MethodPatch, "/api/v1/artifacts/"+artID+"/html-discussion/threads/"+threadID,
		closeBody3, map[string]string{"Content-Type": "application/json"})
	if closeRec.Code != http.StatusOK {
		t.Fatalf("root author close = %d: %s", closeRec.Code, closeRec.Body.String())
	}
	var closeResp patchHTMLThreadResponse
	_ = json.Unmarshal(closeRec.Body.Bytes(), &closeResp)
	if closeResp.State != HTMLThreadStateClosed || closeResp.Rev != 4 || closeResp.ClosedAt == nil || !closeResp.CanClose {
		t.Fatalf("unexpected close response: %+v", closeResp)
	}
	if len(hookEvents) != hookCountBefore+1 || hookEvents[len(hookEvents)-1].NoticeQueued {
		t.Fatalf("expected commit hook with NoticeQueued=false on close, got: %+v", hookEvents)
	}

	// Closed thread shows under ?state=closed and not under ?state=open.
	closedListRec := f.do(&userU, http.MethodGet, "/api/v1/artifacts/"+artID+"/html-discussion?state=closed", nil, nil)
	var closedList htmlDiscussionResponse
	_ = json.Unmarshal(closedListRec.Body.Bytes(), &closedList)
	if len(closedList.Threads) != 1 || closedList.Threads[0].ID != threadID || !closedList.Threads[0].CanClose {
		t.Fatalf("unexpected closed threads list: %+v", closedList.Threads)
	}

	// Stale expectedRev=1 on reopen fails with 409 thread_conflict for publisher.
	staleReopen, _ := json.Marshal(map[string]any{"expectedRev": 1, "state": "open"})
	if rec := f.do(&agentA, http.MethodPatch, "/api/v1/artifacts/"+artID+"/html-discussion/threads/"+threadID,
		staleReopen, map[string]string{"Content-Type": "application/json"}); rec.Code != http.StatusConflict {
		t.Fatalf("stale reopen = %d, want 409", rec.Code)
	}

	// otherReviewer's pending reply submits cleanly against the closed thread and
	// atomically reopens it (rev=5, closedBy/closedAt cleared).
	replySub, _ := json.Marshal(map[string]any{
		"operationId":        uuid.NewString(),
		"viewedSeq":          1,
		"expectedCurrentSeq": 1,
		"items":              []map[string]any{{"id": pReply.ID, "expectedRev": 1}},
	})
	if rec := f.do(&otherReviewer, http.MethodPost, "/api/v1/artifacts/"+artID+"/html-discussion/submit",
		replySub, map[string]string{"Content-Type": "application/json"}); rec.Code != http.StatusOK {
		t.Fatalf("reply to closed thread = %d, want 200 (body: %s)", rec.Code, rec.Body.String())
	}

	// Trying to close with pre-reply expectedRev=4 conflicts (409) because reply bumped rev to 5!
	staleCloseAfterReply, _ := json.Marshal(map[string]any{"expectedRev": 4, "state": "closed"})
	if rec := f.do(&userU, http.MethodPatch, "/api/v1/artifacts/"+artID+"/html-discussion/threads/"+threadID,
		staleCloseAfterReply, map[string]string{"Content-Type": "application/json"}); rec.Code != http.StatusConflict {
		t.Fatalf("close racing reply = %d, want 409", rec.Code)
	}
}

func TestHTMLDiscussionPhase3_ReviewRequestFulfillment(t *testing.T) {
	f, artID := newHTMLPhase3Fixture(t, nil)
	ctx := context.Background()
	b, ok := f.svc.backend()
	if !ok {
		t.Fatal("expected backend")
	}

	// Create open review request for userU at v1.
	now := f.svc.now()
	_, _, err := b.store.CreateOrRemindReviewRequest(ctx, ReviewRequest{
		ArtifactID:    artID,
		ReviewerKind:  userU.kind,
		ReviewerRef:   userU.ref,
		RequesterKind: agentA.kind,
		RequesterRef:  agentA.ref,
		RequestedSeq:  1,
		Access:        ReviewRequestAccessExisting,
	}, time.Hour, now, &Actor{Kind: agentA.kind, Ref: agentA.ref, Authority: AuthorityOwner}, nil)
	if err != nil {
		t.Fatalf("CreateOrRemindReviewRequest: %v", err)
	}

	// Publish v2 so v1 is now historical.
	publishTestHTMLNextVersion(t, f, artID,
		`<html><body><section data-review-id="card">Card v2</section></body></html>`,
		`{"schemaVersion":1,"targets":[{"tag":"card","file":"index.html","label":"Pricing Card"}]}`,
	)

	// Historical post on v1 (viewedSeq=1 < currentSeq=2) MUST NOT fulfill the open request.
	pHist := createPendingViaHTTP(t, f, &userU, artID, map[string]any{
		"viewedSeq": 1,
		"anchor":    map[string]any{"kind": "element", "file": "index.html", "tag": "card"},
		"body":      "Historical comment on v1",
	})
	histSub, _ := json.Marshal(map[string]any{
		"operationId":        uuid.NewString(),
		"viewedSeq":          1,
		"expectedCurrentSeq": 2,
		"items":              []map[string]any{{"id": pHist.ID, "expectedRev": 1, "checkedAgainstSeq": 2}},
	})
	if rec := f.do(&userU, http.MethodPost, "/api/v1/artifacts/"+artID+"/html-discussion/submit",
		histSub, map[string]string{"Content-Type": "application/json"}); rec.Code != http.StatusOK {
		t.Fatalf("historical submit = %d: %s", rec.Code, rec.Body.String())
	}
	openReq, err := b.store.GetOpenReviewRequest(ctx, artID, userU.kind, userU.ref)
	if err != nil || openReq == nil || openReq.State != ReviewRequestStateOpen {
		t.Fatalf("expected request to remain open after historical submit, got: (%+v, %v)", openReq, err)
	}

	// Current-version post on v2 atomically fulfills the open request with resolvedSeq=2!
	pCur := createPendingViaHTTP(t, f, &userU, artID, map[string]any{
		"viewedSeq": 2,
		"anchor":    map[string]any{"kind": "element", "file": "index.html", "tag": "card"},
		"body":      "Current comment on v2",
	})
	curSub, _ := json.Marshal(map[string]any{
		"operationId":        uuid.NewString(),
		"viewedSeq":          2,
		"expectedCurrentSeq": 2,
		"items":              []map[string]any{{"id": pCur.ID, "expectedRev": 1}},
	})
	if rec := f.do(&userU, http.MethodPost, "/api/v1/artifacts/"+artID+"/html-discussion/submit",
		curSub, map[string]string{"Content-Type": "application/json"}); rec.Code != http.StatusOK {
		t.Fatalf("current submit = %d: %s", rec.Code, rec.Body.String())
	}

	reqs, err := b.store.ListReviewRequests(ctx, artID, 10)
	if err != nil || len(reqs) != 1 {
		t.Fatalf("ListReviewRequests = (%+v, %v)", reqs, err)
	}
	if reqs[0].State != ReviewRequestStateFulfilled || reqs[0].ResolvedSeq == nil || *reqs[0].ResolvedSeq != 2 {
		t.Fatalf("expected fulfilled request with resolvedSeq=2, got: %+v", reqs[0])
	}
}

type htmlFulfillNotifierHost struct {
	*htmlFeatureHost
	closedCalls []struct {
		artifactID string
		userID     string
	}
	inboxCalls []string
}

func (h *htmlFulfillNotifierHost) IsInteractiveSession(context.Context) bool { return true }
func (h *htmlFulfillNotifierHost) MayNotifyReviewer(context.Context, string) (bool, error) {
	return true, nil
}
func (h *htmlFulfillNotifierHost) NotifyReviewRequest(context.Context, ReviewRequestNotice) error {
	return nil
}
func (h *htmlFulfillNotifierHost) NotifyRequestDismissed(context.Context, ReviewRequestDismissNotice) error {
	return nil
}
func (h *htmlFulfillNotifierHost) RequestClosed(_ context.Context, artifactID, reviewerUserID string) {
	h.closedCalls = append(h.closedCalls, struct {
		artifactID string
		userID     string
	}{artifactID: artifactID, userID: reviewerUserID})
}
func (h *htmlFulfillNotifierHost) InboxHintsActive(context.Context) bool { return true }
func (h *htmlFulfillNotifierHost) InboxChanged(_ context.Context, userID string) {
	h.inboxCalls = append(h.inboxCalls, userID)
}

func TestHTMLDiscussionPhase3_ReviewRequestFulfillmentNotifications(t *testing.T) {
	f, artID := newHTMLPhase3Fixture(t, nil)
	baseHost := f.svc.host.(*htmlFeatureHost)
	notifierHost := &htmlFulfillNotifierHost{htmlFeatureHost: baseHost}
	f.svc.host = notifierHost

	ctx := context.Background()
	b, ok := f.svc.backend()
	if !ok {
		t.Fatal("expected backend")
	}

	// Create open review request for userU at v1.
	now := f.svc.now()
	_, _, err := b.store.CreateOrRemindReviewRequest(ctx, ReviewRequest{
		ArtifactID:    artID,
		ReviewerKind:  userU.kind,
		ReviewerRef:   userU.ref,
		RequesterKind: agentA.kind,
		RequesterRef:  agentA.ref,
		RequestedSeq:  1,
		Access:        ReviewRequestAccessExisting,
	}, time.Hour, now, &Actor{Kind: agentA.kind, Ref: agentA.ref, Authority: AuthorityOwner}, nil)
	if err != nil {
		t.Fatalf("CreateOrRemindReviewRequest: %v", err)
	}

	// Publish v2 so v1 is historical.
	publishTestHTMLNextVersion(t, f, artID,
		`<html><body><section data-review-id="card">Card v2</section></body></html>`,
		`{"schemaVersion":1,"targets":[{"tag":"card","file":"index.html","label":"Pricing Card"}]}`,
	)

	// 1. Historical submit (viewedSeq=1 < currentSeq=2) must NOT trigger RequestClosed or InboxChanged.
	pHist := createPendingViaHTTP(t, f, &userU, artID, map[string]any{
		"viewedSeq": 1,
		"anchor":    map[string]any{"kind": "element", "file": "index.html", "tag": "card"},
		"body":      "Historical note",
	})
	histSub, _ := json.Marshal(map[string]any{
		"operationId":        uuid.NewString(),
		"viewedSeq":          1,
		"expectedCurrentSeq": 2,
		"items":              []map[string]any{{"id": pHist.ID, "expectedRev": 1, "checkedAgainstSeq": 2}},
	})
	if rec := f.do(&userU, http.MethodPost, "/api/v1/artifacts/"+artID+"/html-discussion/submit",
		histSub, map[string]string{"Content-Type": "application/json"}); rec.Code != http.StatusOK {
		t.Fatalf("historical submit = %d: %s", rec.Code, rec.Body.String())
	}
	if len(notifierHost.closedCalls) != 0 || len(notifierHost.inboxCalls) != 0 {
		t.Fatalf("historical submit must not fire fulfillment notifications; closed=%+v inbox=%+v",
			notifierHost.closedCalls, notifierHost.inboxCalls)
	}

	// 2. Current-version submit fulfills request and triggers RequestClosed + InboxChanged once.
	pCur := createPendingViaHTTP(t, f, &userU, artID, map[string]any{
		"viewedSeq": 2,
		"anchor":    map[string]any{"kind": "element", "file": "index.html", "tag": "card"},
		"body":      "Current note",
	})
	opID := uuid.NewString()
	curSub, _ := json.Marshal(map[string]any{
		"operationId":        opID,
		"viewedSeq":          2,
		"expectedCurrentSeq": 2,
		"items":              []map[string]any{{"id": pCur.ID, "expectedRev": 1}},
	})
	if rec := f.do(&userU, http.MethodPost, "/api/v1/artifacts/"+artID+"/html-discussion/submit",
		curSub, map[string]string{"Content-Type": "application/json"}); rec.Code != http.StatusOK {
		t.Fatalf("current submit = %d: %s", rec.Code, rec.Body.String())
	}
	if len(notifierHost.closedCalls) != 1 || notifierHost.closedCalls[0].artifactID != artID || notifierHost.closedCalls[0].userID != userU.ref {
		t.Fatalf("expected 1 RequestClosed(%s, %s), got: %+v", artID, userU.ref, notifierHost.closedCalls)
	}
	if len(notifierHost.inboxCalls) != 1 || notifierHost.inboxCalls[0] != userU.ref {
		t.Fatalf("expected 1 InboxChanged(%s), got: %+v", userU.ref, notifierHost.inboxCalls)
	}

	// 3. Replaying the same operationId must NOT re-trigger RequestClosed or InboxChanged.
	replayRec := f.do(&userU, http.MethodPost, "/api/v1/artifacts/"+artID+"/html-discussion/submit",
		curSub, map[string]string{"Content-Type": "application/json"})
	if replayRec.Code != http.StatusOK {
		t.Fatalf("replay submit = %d: %s", replayRec.Code, replayRec.Body.String())
	}
	if len(notifierHost.closedCalls) != 1 || len(notifierHost.inboxCalls) != 1 {
		t.Fatalf("replay must not re-fire fulfillment notifications; closed=%+v inbox=%+v",
			notifierHost.closedCalls, notifierHost.inboxCalls)
	}
}

func TestHTMLDiscussionPhase3_PendingTTLEnforcement(t *testing.T) {
	f, artID := newHTMLPhase3Fixture(t, nil)

	curTime := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
	f.svc.nowFn = func() time.Time { return curTime }

	p := createPendingViaHTTP(t, f, &userU, artID, map[string]any{
		"viewedSeq": 1,
		"anchor":    map[string]any{"kind": "element", "file": "index.html", "tag": "card"},
		"body":      "Expiring draft",
	})

	// Advance clock past 30-day TTL without calling ReapExpiredHTMLDiscussion.
	curTime = curTime.Add(HTMLPendingTTL + time.Minute)

	// GET /pending filters out expired items immediately.
	pendRec := f.do(&userU, http.MethodGet, "/api/v1/artifacts/"+artID+"/html-discussion/pending", nil, nil)
	var pend htmlPendingListResponse
	_ = json.Unmarshal(pendRec.Body.Bytes(), &pend)
	if len(pend.Items) != 0 {
		t.Fatalf("expected expired pending item filtered from GET /pending, got %d", len(pend.Items))
	}

	// PUT /pending/{id} rejects expired item with 409.
	putBody, _ := json.Marshal(map[string]any{"expectedRev": 1, "body": "Too late"})
	if rec := f.do(&userU, http.MethodPut, "/api/v1/artifacts/"+artID+"/html-discussion/pending/"+p.ID,
		putBody, map[string]string{"Content-Type": "application/json"}); rec.Code != http.StatusConflict {
		t.Fatalf("PUT expired pending = %d, want 409 (body: %s)", rec.Code, rec.Body.String())
	}

	// POST /submit rejects expired item with 409 pending_expired.
	subBody, _ := json.Marshal(map[string]any{
		"operationId":        uuid.NewString(),
		"viewedSeq":          1,
		"expectedCurrentSeq": 1,
		"items":              []map[string]any{{"id": p.ID, "expectedRev": 1}},
	})
	if rec := f.do(&userU, http.MethodPost, "/api/v1/artifacts/"+artID+"/html-discussion/submit",
		subBody, map[string]string{"Content-Type": "application/json"}); rec.Code != http.StatusConflict {
		t.Fatalf("POST submit expired pending = %d, want 409 (body: %s)", rec.Code, rec.Body.String())
	}
}
