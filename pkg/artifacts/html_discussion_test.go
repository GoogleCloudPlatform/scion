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
	"bytes"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net/http"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/GoogleCloudPlatform/scion/pkg/storage"
)

type htmlFeatureHost struct {
	*fakeHost
	mu       sync.Mutex
	features map[string]bool
}

func (h *htmlFeatureHost) FeatureEnabled(_ context.Context, name string) bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.features[name]
}

func TestHTMLDiscussionStoreLifecycleAndCleanup(t *testing.T) {
	forEachDraftBackend(t, func(t *testing.T, db *sql.DB, st Store, _ func() *sql.DB) {
		ctx := context.Background()
		a, _, _, _ := seedArtifact(t, st, "")
		t0 := time.Date(2026, 12, 15, 12, 0, 0, 0, time.UTC)

		// 1. Initial revision is 0.
		rev, curSeq, err := st.GetHTMLDiscussionRevision(ctx, a.ID)
		if err != nil {
			t.Fatalf("GetHTMLDiscussionRevision: %v", err)
		}
		if rev != 0 || curSeq != 1 {
			t.Fatalf("initial rev=%d curSeq=%d, want 0, 1", rev, curSeq)
		}

		// 2. Create pending root item with operation replay and digest conflict.
		anchor := HTMLAnchor{Kind: "element", File: "index.html", Tag: "hero", Label: "Hero section", Excerpt: "Welcome"}
		opCreate := uuid.NewString()
		item, replayed, err := st.CreateHTMLPending(ctx, HTMLPendingItem{
			ArtifactID:    a.ID,
			AuthorKind:    PrincipalKindUser,
			AuthorRef:     "reviewer-1",
			StartedSeq:    1,
			InitialAnchor: anchor,
			ViewedSeq:     1,
			Anchor:        &anchor,
			Body:          "First draft",
		}, opCreate, "digest-1", t0, MaxHTMLPendingPerActor)
		if err != nil || replayed {
			t.Fatalf("CreateHTMLPending = (%+v, %v, %v)", item, replayed, err)
		}
		if item.ID == "" || item.Rev != 1 {
			t.Fatalf("unexpected created pending item: %+v", item)
		}

		// Replay with identical digest returns same item.
		item2, replayed2, err := st.CreateHTMLPending(ctx, HTMLPendingItem{
			ArtifactID:    a.ID,
			AuthorKind:    PrincipalKindUser,
			AuthorRef:     "reviewer-1",
			StartedSeq:    1,
			InitialAnchor: anchor,
			ViewedSeq:     1,
			Anchor:        &anchor,
			Body:          "First draft",
		}, opCreate, "digest-1", t0.Add(time.Second), MaxHTMLPendingPerActor)
		if err != nil || !replayed2 || item2.ID != item.ID {
			t.Fatalf("replay CreateHTMLPending = (%+v, %v, %v), want replayed ID %s", item2, replayed2, err, item.ID)
		}

		// Replay with different digest fails with ErrHTMLOperationConflict.
		_, _, err = st.CreateHTMLPending(ctx, HTMLPendingItem{
			ArtifactID:    a.ID,
			AuthorKind:    PrincipalKindUser,
			AuthorRef:     "reviewer-1",
			StartedSeq:    1,
			InitialAnchor: anchor,
			ViewedSeq:     1,
			Anchor:        &anchor,
			Body:          "Changed",
		}, opCreate, "digest-2", t0.Add(2*time.Second), MaxHTMLPendingPerActor)
		if !errors.Is(err, ErrHTMLOperationConflict) {
			t.Fatalf("CreateHTMLPending digest conflict = %v, want ErrHTMLOperationConflict", err)
		}

		// Author-only isolation: another principal sees zero pending items.
		otherList, err := st.ListHTMLPending(ctx, a.ID, PrincipalKindUser, "reviewer-2", nil)
		if err != nil || len(otherList) != 0 {
			t.Fatalf("other user ListHTMLPending = (%d, %v), want 0", len(otherList), err)
		}

		// Update pending item: wrong rev conflicts, right rev succeeds.
		if _, err := st.UpdateHTMLPending(ctx, a.ID, item.ID, PrincipalKindUser, "reviewer-1", 99, "nope", nil, t0.Add(3*time.Second)); !errors.Is(err, ErrHTMLPendingConflict) {
			t.Fatalf("UpdateHTMLPending wrong rev = %v, want ErrHTMLPendingConflict", err)
		}
		updated, err := st.UpdateHTMLPending(ctx, a.ID, item.ID, PrincipalKindUser, "reviewer-1", 1, "Updated comment", nil, t0.Add(4*time.Second))
		if err != nil || updated.Rev != 2 || updated.Body != "Updated comment" {
			t.Fatalf("UpdateHTMLPending = (%+v, %v)", updated, err)
		}

		// 3. Submit with stale expectedCurrentSeq returns HTMLStalePublicationError.
		opSubmit := uuid.NewString()
		_, err = st.SubmitHTMLDiscussion(ctx, HTMLSubmitInput{
			ArtifactID:         a.ID,
			ActorKind:          PrincipalKindUser,
			ActorRef:           "reviewer-1",
			OperationID:        opSubmit,
			RequestDigest:      "sub-digest-1",
			ViewedSeq:          1,
			ExpectedCurrentSeq: 2,
			Items:              []HTMLSubmitItemSpec{{ID: item.ID, ExpectedRev: 2}},
			Now:                t0.Add(5 * time.Second),
		})
		var staleErr *HTMLStalePublicationError
		if !errors.As(err, &staleErr) || staleErr.CurrentSeq != 1 {
			t.Fatalf("stale submit = %v, want HTMLStalePublicationError(1)", err)
		}

		// 4. Atomic submit succeeds, bumps revision to 1, queues owner notice, and consumes pending item.
		subRes, err := st.SubmitHTMLDiscussion(ctx, HTMLSubmitInput{
			ArtifactID:         a.ID,
			ActorKind:          PrincipalKindUser,
			ActorRef:           "reviewer-1",
			OperationID:        opSubmit,
			RequestDigest:      "sub-digest-1",
			ViewedSeq:          1,
			ExpectedCurrentSeq: 1,
			Items:              []HTMLSubmitItemSpec{{ID: item.ID, ExpectedRev: 2}},
			Now:                t0.Add(6 * time.Second),
		})
		if err != nil {
			t.Fatalf("SubmitHTMLDiscussion: %v", err)
		}
		if subRes.Replayed || !subRes.NoticeQueued || subRes.Revision != 1 || len(subRes.CommentIDs) != 1 || subRes.CommentIDs[0] != item.ID || len(subRes.ThreadIDs) != 1 {
			t.Fatalf("unexpected submit result: %+v", subRes)
		}
		threadID := subRes.ThreadIDs[0]

		// Pending item was consumed.
		afterPending, err := st.ListHTMLPending(ctx, a.ID, PrincipalKindUser, "reviewer-1", nil)
		if err != nil || len(afterPending) != 0 {
			t.Fatalf("pending after submit = (%d, %v), want 0", len(afterPending), err)
		}

		// Idempotent replay returns identical result with Replayed=true.
		subReplay, err := st.SubmitHTMLDiscussion(ctx, HTMLSubmitInput{
			ArtifactID:         a.ID,
			ActorKind:          PrincipalKindUser,
			ActorRef:           "reviewer-1",
			OperationID:        opSubmit,
			RequestDigest:      "sub-digest-1",
			ViewedSeq:          1,
			ExpectedCurrentSeq: 1,
			Items:              []HTMLSubmitItemSpec{{ID: item.ID, ExpectedRev: 2}},
			Now:                t0.Add(7 * time.Second),
		})
		if err != nil || !subReplay.Replayed || subReplay.Revision != 1 || subReplay.CommentIDs[0] != item.ID {
			t.Fatalf("submit replay = (%+v, %v)", subReplay, err)
		}

		// Different digest with same operationId returns ErrHTMLOperationConflict.
		if _, err := st.SubmitHTMLDiscussion(ctx, HTMLSubmitInput{
			ArtifactID:         a.ID,
			ActorKind:          PrincipalKindUser,
			ActorRef:           "reviewer-1",
			OperationID:        opSubmit,
			RequestDigest:      "sub-digest-different",
			ViewedSeq:          1,
			ExpectedCurrentSeq: 1,
			Items:              []HTMLSubmitItemSpec{{ID: item.ID, ExpectedRev: 2}},
			Now:                t0.Add(8 * time.Second),
		}); !errors.Is(err, ErrHTMLOperationConflict) {
			t.Fatalf("submit digest conflict = %v, want ErrHTMLOperationConflict", err)
		}

		// 5. Claim and complete owner notice.
		notices, err := st.ClaimDueHTMLNotices(ctx, t0.Add(9*time.Second), time.Minute, 10)
		if err != nil || len(notices) != 1 {
			t.Fatalf("ClaimDueHTMLNotices = (%d, %v), want 1", len(notices), err)
		}
		if notices[0].RecipientKind != a.OwnerKind || notices[0].RecipientRef != a.OwnerRef || len(notices[0].CommentIDs) != 1 || notices[0].CommentIDs[0] != item.ID {
			t.Fatalf("unexpected notice: %+v", notices[0])
		}
		if err := st.CompleteHTMLNotice(ctx, notices[0].DeliveryID, notices[0].LeaseToken, HTMLNoticeStateDelivered, nil); err != nil {
			t.Fatalf("CompleteHTMLNotice: %v", err)
		}

		// 6. Owner replies to thread (self-notice MUST NOT be queued).
		replyPending, _, err := st.CreateHTMLPending(ctx, HTMLPendingItem{
			ArtifactID:    a.ID,
			AuthorKind:    a.OwnerKind,
			AuthorRef:     a.OwnerRef,
			StartedSeq:    1,
			InitialAnchor: HTMLAnchor{Kind: "reply", File: "index.html"},
			ViewedSeq:     1,
			ThreadID:      threadID,
			ReplyToID:     item.ID,
			Body:          "Owner reply",
		}, uuid.NewString(), "reply-create-digest", t0.Add(10*time.Second), MaxHTMLPendingPerActor)
		if err != nil {
			t.Fatalf("CreateHTMLPending reply: %v", err)
		}
		replyRes, err := st.SubmitHTMLDiscussion(ctx, HTMLSubmitInput{
			ArtifactID:         a.ID,
			ActorKind:          a.OwnerKind,
			ActorRef:           a.OwnerRef,
			OperationID:        uuid.NewString(),
			RequestDigest:      "reply-submit-digest",
			ViewedSeq:          1,
			ExpectedCurrentSeq: 1,
			Items:              []HTMLSubmitItemSpec{{ID: replyPending.ID, ExpectedRev: 1}},
			Now:                t0.Add(11 * time.Second),
		})
		if err != nil {
			t.Fatalf("SubmitHTMLDiscussion reply: %v", err)
		}
		if replyRes.NoticeQueued || replyRes.Revision != 2 {
			t.Fatalf("owner self-reply result = %+v, want NoticeQueued=false Revision=2", replyRes)
		}

		// 7. Read back thread, list threads, and lookup comments by IDs in request order.
		gotThread, gotComments, hasMore, err := st.GetHTMLThread(ctx, a.ID, threadID, 0, 50)
		if err != nil || hasMore || len(gotComments) != 2 {
			t.Fatalf("GetHTMLThread = (%+v, len=%d, hasMore=%v, err=%v)", gotThread, len(gotComments), hasMore, err)
		}
		if gotComments[0].Ordinal != 1 || gotComments[1].Ordinal != 2 || gotComments[1].ReplyToID != item.ID {
			t.Fatalf("unexpected thread comments: %+v", gotComments)
		}

		byIDs, err := st.GetHTMLCommentsByIDs(ctx, a.ID, []string{replyPending.ID, item.ID})
		if err != nil || len(byIDs) != 2 || byIDs[0].Comment.ID != replyPending.ID || byIDs[1].Comment.ID != item.ID {
			t.Fatalf("GetHTMLCommentsByIDs order mismatch: (%+v, %v)", byIDs, err)
		}

		// 8. Delete artifact atomically clears all 8 artifact_html_* tables.
		if _, err := st.DeleteArtifact(ctx, a.ID, DeleteOptions{
			Actor: &Actor{Kind: a.OwnerKind, Ref: a.OwnerRef, Authority: AuthorityOwner},
		}); err != nil {
			t.Fatalf("DeleteArtifact: %v", err)
		}
		for _, tbl := range []string{
			"artifact_html_mention",
			"artifact_html_comment",
			"artifact_html_thread",
			"artifact_html_pending",
			"artifact_html_presence",
			"artifact_html_notice",
			"artifact_html_operation",
			"artifact_html_change",
		} {
			var cnt int
			if err := db.QueryRowContext(ctx, "SELECT COUNT(*) FROM "+tbl).Scan(&cnt); err != nil {
				t.Fatalf("count %s: %v", tbl, err)
			}
			if cnt != 0 {
				t.Fatalf("table %s still has %d rows after DeleteArtifact", tbl, cnt)
			}
		}
	})
}

func TestHTMLIndexValidationAndDuplicates(t *testing.T) {
	ctx := context.Background()
	f := newFixture(t, false)
	b := backend{store: f.store, blobs: f.blobs, hubID: "hub-1"}

	putBlob := func(content string) File {
		sum := sha256.Sum256([]byte(content))
		hexSum := hex.EncodeToString(sum[:])
		if _, err := f.blobs.Upload(ctx, BlobPath("hub-1", hexSum), bytes.NewReader([]byte(content)), storage.UploadOptions{}); err != nil {
			t.Fatalf("upload blob: %v", err)
		}
		return File{SHA256: hexSum, Size: int64(len(content))}
	}

	page1 := putBlob(`<html><body><div data-review-id="hero">Hero</div><div data-review-id="dup-html">A</div><div data-review-id="dup-html">B</div><div data-review-id="cross-dup">C</div></body></html>`)
	page1.Path = "index.html"
	page1.MediaType = "text/html"

	page2 := putBlob(`<html><body><div data-review-id="cross-dup">D</div></body></html>`)
	page2.Path = "other.html"
	page2.MediaType = "text/html"

	indexJSON := `{
		"schemaVersion": 1,
		"targets": [
			{"tag": "hero", "file": "index.html", "label": "Hero Section"},
			{"tag": "dup-html", "file": "index.html", "label": "Dup in HTML"},
			{"tag": "cross-dup", "file": "index.html", "label": "Dup across files"},
			{"tag": "dup-idx", "file": "index.html", "label": "Dup in JSON 1"},
			{"tag": "dup-idx", "file": "index.html", "label": "Dup in JSON 2"},
			{"tag": "missing-file", "file": "nope.html", "label": "Missing file"},
			{"tag": "1bad-tag", "file": "index.html", "label": "Bad tag"}
		]
	}`
	idxFile := putBlob(indexJSON)
	idxFile.Path = HTMLReviewIndexFile
	idxFile.MediaType = "application/json"

	validated, err := f.svc.loadValidatedHTMLIndex(ctx, b, "ver-1", []File{page1, page2, idxFile})
	if err != nil {
		t.Fatalf("loadValidatedHTMLIndex: %v", err)
	}
	if len(validated.Targets) != 1 || validated.Targets[0].Tag != "hero" || validated.Targets[0].Label != "Hero Section" {
		t.Fatalf("unexpected validated targets: %+v", validated.Targets)
	}
}

func TestHTMLDiscussionFourFlagCombinations(t *testing.T) {
	cases := []struct {
		name               string
		mentionsOn         bool
		htmlOn             bool
		wantMentionsCheck  int
		wantHTMLDiscussion int
	}{
		{"both-off", false, false, http.StatusNotFound, http.StatusNotFound},
		{"mentions-only", true, false, http.StatusOK, http.StatusNotFound},
		{"html-only", false, true, http.StatusOK, http.StatusOK},
		{"both-on", true, true, http.StatusOK, http.StatusOK},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f := newFixture(t, false)
			h := &htmlFeatureHost{
				fakeHost: f.host,
				features: map[string]bool{
					FeatureReviewMentions: tc.mentionsOn,
					FeatureHTMLReviews:    tc.htmlOn,
				},
			}
			f.svc.host = h
			f.svc.SetMentionsChecker(func(_ context.Context, in MentionsCheckInput) MentionsCheckResponse {
				return MentionsCheckResponse{CanGrant: in.CallerCanGrant}
			})

			artID := publishTestHTMLArtifact(t, f, `<html><body><section data-review-id="card">Card</section></body></html>`,
				`{"schemaVersion":1,"targets":[{"tag":"card","file":"index.html","label":"Card"}]}`)

			// 1. Check /mentions/check.
			rec := f.do(&agentA, http.MethodPost, "/api/v1/artifacts/"+artID+"/mentions/check",
				[]byte(`{"principals":[]}`), map[string]string{"Content-Type": "application/json"})
			if rec.Code != tc.wantMentionsCheck {
				t.Fatalf("/mentions/check status = %d, want %d (body: %s)", rec.Code, tc.wantMentionsCheck, rec.Body.String())
			}
			if rec.Code == http.StatusOK {
				var mresp MentionsCheckResponse
				if err := json.Unmarshal(rec.Body.Bytes(), &mresp); err != nil {
					t.Fatalf("unmarshal mentions check: %v", err)
				}
				if !tc.mentionsOn && mresp.CanGrant {
					t.Fatalf("canGrant must be false when FeatureReviewMentions is off")
				}
			}

			// SEC-1: In html-only mode, raw handles must be rejected with 400.
			if tc.htmlOn && !tc.mentionsOn {
				hrec := f.do(&agentA, http.MethodPost, "/api/v1/artifacts/"+artID+"/mentions/check",
					[]byte(`{"handles":["alice"]}`), map[string]string{"Content-Type": "application/json"})
				if hrec.Code != http.StatusBadRequest {
					t.Fatalf("html-only raw handles status = %d, want 400 (body: %s)", hrec.Code, hrec.Body.String())
				}
			}

			// 2. Check GET /html-discussion.
			rec2 := f.do(&agentA, http.MethodGet, "/api/v1/artifacts/"+artID+"/html-discussion", nil, nil)
			if rec2.Code != tc.wantHTMLDiscussion {
				t.Fatalf("/html-discussion status = %d, want %d (body: %s)", rec2.Code, tc.wantHTMLDiscussion, rec2.Body.String())
			}
		})
	}
}

func TestHTMLDiscussionPhase1GuardsAndAuth(t *testing.T) {
	f := newFixture(t, false)
	f.host.allow(readerR, "project-1", PermissionRead, PermissionCreate)
	h := &htmlFeatureHost{
		fakeHost: f.host,
		features: map[string]bool{FeatureHTMLReviews: true},
	}
	f.svc.host = h

	artID := publishTestHTMLArtifact(t, f, `<html><body><section data-review-id="card">Card</section></body></html>`,
		`{"schemaVersion":1,"targets":[{"tag":"card","file":"index.html","label":"Card"}]}`)
	f.addGrant(artID, userU, GrantReview)

	// Read-only readerR can read discussion (canComment=false) but cannot create pending items (403).
	readRec := f.do(&readerR, http.MethodGet, "/api/v1/artifacts/"+artID+"/html-discussion", nil, nil)
	if readRec.Code != http.StatusOK {
		t.Fatalf("reader GET /html-discussion = %d: %s", readRec.Code, readRec.Body.String())
	}
	var disc htmlDiscussionResponse
	if err := json.Unmarshal(readRec.Body.Bytes(), &disc); err != nil {
		t.Fatalf("unmarshal discussion: %v", err)
	}
	if disc.AllowedActions.CanComment {
		t.Fatalf("read-only viewer should have canComment=false")
	}

	writeDenied := f.do(&readerR, http.MethodPost, "/api/v1/artifacts/"+artID+"/html-discussion/pending",
		[]byte(`{"operationId":"`+uuid.NewString()+`","viewedSeq":1,"anchor":{"kind":"element","file":"index.html","tag":"card"},"body":"hi"}`),
		map[string]string{"Content-Type": "application/json"})
	if writeDenied.Code != http.StatusForbidden {
		t.Fatalf("read-only viewer pending create = %d, want 403", writeDenied.Code)
	}

	// Structured mentions rejected on pending create.
	mentionRec := f.do(&userU, http.MethodPost, "/api/v1/artifacts/"+artID+"/html-discussion/pending",
		[]byte(`{"operationId":"`+uuid.NewString()+`","viewedSeq":1,"anchor":{"kind":"element","file":"index.html","tag":"card"},"body":"hi @u","mentions":[{"kind":"user","ref":"u1","start":3,"end":5}]}`),
		map[string]string{"Content-Type": "application/json"})
	if mentionRec.Code != http.StatusBadRequest {
		t.Fatalf("mentions pending create status = %d, want 400 (body: %s)", mentionRec.Code, mentionRec.Body.String())
	}

	// Multi-item submit (>1 item) rejected in Phase 1.
	multiRec := f.do(&userU, http.MethodPost, "/api/v1/artifacts/"+artID+"/html-discussion/submit",
		[]byte(`{"operationId":"`+uuid.NewString()+`","viewedSeq":1,"expectedCurrentSeq":1,"items":[{"id":"`+uuid.NewString()+`","expectedRev":1},{"id":"`+uuid.NewString()+`","expectedRev":1}]}`),
		map[string]string{"Content-Type": "application/json"})
	if multiRec.Code != http.StatusBadRequest {
		t.Fatalf("multi-item submit status = %d, want 400 (body: %s)", multiRec.Code, multiRec.Body.String())
	}

	// Tag association is not mounted in Phase 1 (404).
	tagRec := f.do(&agentA, http.MethodPut, "/api/v1/artifacts/"+artID+"/html-discussion/threads/"+uuid.NewString()+"/tag",
		[]byte(`{}`), map[string]string{"Content-Type": "application/json"})
	if tagRec.Code != http.StatusNotFound {
		t.Fatalf("tag association status = %d, want 404", tagRec.Code)
	}
}

func publishTestHTMLArtifact(t *testing.T, f *fixture, htmlBody, indexJSON string) string {
	t.Helper()
	files := bundle{
		"index.html": []byte(htmlBody),
	}
	if indexJSON != "" {
		files[HTMLReviewIndexFile] = []byte(indexJSON)
	}
	req := files.manifest("index.html")
	req.Title = "HTML Demo"
	return f.publishBundle(agentA, "/api/v1/artifacts", req, files).Artifact.ID
}
