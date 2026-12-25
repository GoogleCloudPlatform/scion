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
	"encoding/hex"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"
)

func TestHandleArtifactChanges_GuardsCursorAndReauth(t *testing.T) {
	ctx := context.Background()
	f := newFixture(t, false)
	h := &htmlFeatureHost{
		fakeHost: f.host,
		features: map[string]bool{FeatureLiveRefresh: false},
	}
	svc := NewService(h)
	svc.SetStore(f.store)
	svc.SetBlobStorage(f.blobs, "hub-1")
	now := time.Date(2026, 12, 25, 12, 0, 0, 0, time.UTC)
	svc.nowFn = func() time.Time { return now }

	owner := principal{kind: PrincipalKindAgent, ref: "agent-owner"}
	reader := principal{kind: PrincipalKindUser, ref: "user-reader"}
	outsider := principal{kind: PrincipalKindUser, ref: "user-outsider"}
	f.host.allow(owner, "project-1", PermissionCreate, PermissionRead)
	f.host.allow(reader, "project-1", PermissionRead)

	doReq := func(p *principal, method, path string, body []byte, headers map[string]string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(method, path, bytes.NewReader(body))
		if p != nil {
			req = withPrincipal(req, *p)
		}
		for k, v := range headers {
			req.Header.Set(k, v)
		}
		rec := httptest.NewRecorder()
		svc.ServeHTTP(rec, req)
		return rec
	}

	var hookMu sync.Mutex
	var hookEvents []VersionFinalizedEvent
	svc.SetVersionFinalizedHook(func(_ context.Context, ev VersionFinalizedEvent) {
		hookMu.Lock()
		hookEvents = append(hookEvents, ev)
		hookMu.Unlock()
	})

	bodyBytes := []byte("# Hello v1\n")
	sum := sha256.Sum256(bodyBytes)
	manifest, _ := json.Marshal(CreateVersionRequest{
		Scope: "project-1",
		Key:   "live-changes-key",
		Entry: "README.md",
		Files: []ManifestFile{{Path: "README.md", Size: int64(len(bodyBytes)), SHA256: hex.EncodeToString(sum[:])}},
	})
	createRec := doReq(&owner, http.MethodPost, "/api/v1/artifacts", manifest, nil)
	if createRec.Code != http.StatusCreated {
		t.Fatalf("create pending status = %d: %s", createRec.Code, createRec.Body.String())
	}
	var pend PendingVersionResponse
	if err := json.Unmarshal(createRec.Body.Bytes(), &pend); err != nil {
		t.Fatalf("unmarshal pending: %v", err)
	}
	artID := pend.Artifact.ID
	if rec := doReq(&owner, http.MethodPut, "/api/v1/artifacts/"+artID+"/versions/1/files/README.md", bodyBytes, nil); rec.Code != http.StatusNoContent {
		t.Fatalf("upload v1 status = %d: %s", rec.Code, rec.Body.String())
	}
	if rec := doReq(&owner, http.MethodPost, "/api/v1/artifacts/"+artID+"/versions/1/finalize", nil, nil); rec.Code != http.StatusOK {
		t.Fatalf("finalize v1 status = %d: %s", rec.Code, rec.Body.String())
	}

	// Verify VersionFinalizedHook fired for v1 finalize.
	hookMu.Lock()
	if len(hookEvents) != 1 || hookEvents[0].ArtifactID != artID || hookEvents[0].CurrentSeq != 1 {
		t.Fatalf("hookEvents after v1 finalize = %+v, want [{%s 1}]", hookEvents, artID)
	}
	hookMu.Unlock()

	var captured ArtifactChangesStreamRequest
	var handlerCalls int
	svc.SetArtifactChangesHandler(func(w http.ResponseWriter, _ *http.Request, req ArtifactChangesStreamRequest) {
		handlerCalls++
		captured = req
		w.WriteHeader(http.StatusOK)
	})

	// 1. Experiment off -> 404 experiment_disabled.
	rec := doReq(&reader, http.MethodGet, "/api/v1/artifacts/"+artID+"/changes", nil, nil)
	if rec.Code != http.StatusNotFound || !bytes.Contains(rec.Body.Bytes(), []byte("experiment_disabled")) {
		t.Fatalf("experiment off status=%d body=%s, want 404 experiment_disabled", rec.Code, rec.Body.String())
	}

	// Enable experiment.
	h.mu.Lock()
	h.features[FeatureLiveRefresh] = true
	h.mu.Unlock()

	// 2. Method not allowed (POST -> 405 Allow: GET).
	rec = doReq(&reader, http.MethodPost, "/api/v1/artifacts/"+artID+"/changes", nil, nil)
	if rec.Code != http.StatusMethodNotAllowed || rec.Header().Get("Allow") != http.MethodGet {
		t.Fatalf("POST /changes status=%d Allow=%q, want 405 GET", rec.Code, rec.Header().Get("Allow"))
	}

	// 3. Unauthorized caller -> 404 not_found (non-existence oracle).
	rec = doReq(&outsider, http.MethodGet, "/api/v1/artifacts/"+artID+"/changes", nil, nil)
	if rec.Code != http.StatusNotFound {
		t.Fatalf("outsider status=%d, want 404", rec.Code)
	}

	// 4. Missing artifact -> 404.
	rec = doReq(&reader, http.MethodGet, "/api/v1/artifacts/11111111-1111-1111-1111-111111111111/changes", nil, nil)
	if rec.Code != http.StatusNotFound {
		t.Fatalf("missing artifact status=%d, want 404", rec.Code)
	}

	// 5. Attachment-scoped artifact -> 404 even for owner.
	attArt := seedUpload(t, f.store, owner.ref)
	rec = doReq(&owner, http.MethodGet, "/api/v1/artifacts/"+attArt.ID+"/changes", nil, nil)
	if rec.Code != http.StatusNotFound {
		t.Fatalf("attachment-scoped artifact status=%d, want 404", rec.Code)
	}

	// 6. Strict ?afterSeq parsing.
	for _, bad := range []string{"-1", "abc", "+1", "", "1.5", "%201"} {
		rec = doReq(&reader, http.MethodGet, "/api/v1/artifacts/"+artID+"/changes?afterSeq="+bad, nil, nil)
		if rec.Code != http.StatusBadRequest || !bytes.Contains(rec.Body.Bytes(), []byte("invalid_after_seq")) {
			t.Fatalf("afterSeq=%q status=%d body=%s, want 400 invalid_after_seq", bad, rec.Code, rec.Body.String())
		}
	}

	// 7. max(afterSeq, Last-Event-ID) semantics.
	cases := []struct {
		name        string
		query       string
		lastEventID string
		wantAfter   int
	}{
		{"neither", "", "", 0},
		{"query_only", "?afterSeq=3", "", 3},
		{"header_higher", "?afterSeq=3", "7", 7},
		{"query_higher", "?afterSeq=9", "4", 9},
		{"header_malformed_ignored", "?afterSeq=2", "not-a-number", 2},
		{"header_negative_ignored", "?afterSeq=2", "-5", 2},
		{"header_only", "", "5", 5},
	}
	for _, tc := range cases {
		t.Run("cursor_"+tc.name, func(t *testing.T) {
			hdrs := map[string]string{}
			if tc.lastEventID != "" {
				hdrs["Last-Event-ID"] = tc.lastEventID
			}
			rec := doReq(&reader, http.MethodGet, "/api/v1/artifacts/"+artID+"/changes"+tc.query, nil, hdrs)
			if rec.Code != http.StatusOK {
				t.Fatalf("status=%d body=%s, want 200", rec.Code, rec.Body.String())
			}
			if captured.AfterSeq != tc.wantAfter {
				t.Fatalf("AfterSeq=%d, want %d", captured.AfterSeq, tc.wantAfter)
			}
			if captured.InitialSeq != 1 {
				t.Fatalf("InitialSeq=%d, want 1", captured.InitialSeq)
			}
			if captured.PrincipalKey != "user:user-reader" {
				t.Fatalf("PrincipalKey=%q, want user:user-reader", captured.PrincipalKey)
			}
		})
	}

	// 8. Reauthorize & ReadCurrentSeq live behavior.
	readerCtx := withPrincipal(httptest.NewRequest(http.MethodGet, "/", nil), reader).Context()
	ok, err := captured.Reauthorize(readerCtx)
	if err != nil || !ok {
		t.Fatalf("Reauthorize while allowed = (%v, %v), want (true, nil)", ok, err)
	}
	seq, err := captured.ReadCurrentSeq(readerCtx)
	if err != nil || seq != 1 {
		t.Fatalf("ReadCurrentSeq = (%d, %v), want (1, nil)", seq, err)
	}

	// Experiment disabled -> Reauthorize returns false.
	h.mu.Lock()
	h.features[FeatureLiveRefresh] = false
	h.mu.Unlock()
	ok, err = captured.Reauthorize(readerCtx)
	if err != nil || ok {
		t.Fatalf("Reauthorize with experiment off = (%v, %v), want (false, nil)", ok, err)
	}
	h.mu.Lock()
	h.features[FeatureLiveRefresh] = true
	h.mu.Unlock()

	// Soft-deleting the artifact -> Reauthorize returns false, ReadCurrentSeq returns error.
	if _, err := f.store.DeleteArtifact(ctx, artID, DeleteOptions{
		Actor: &Actor{Kind: owner.kind, Ref: owner.ref, Authority: "owner"},
		Now:   now,
	}); err != nil {
		t.Fatalf("DeleteArtifact: %v", err)
	}
	ok, err = captured.Reauthorize(readerCtx)
	if err != nil || ok {
		t.Fatalf("Reauthorize after delete = (%v, %v), want (false, nil)", ok, err)
	}
	if _, err := captured.ReadCurrentSeq(readerCtx); err == nil {
		t.Fatal("ReadCurrentSeq after delete = nil error, want ErrNotFound")
	}

	if handlerCalls != len(cases) {
		t.Fatalf("handlerCalls = %d, want %d", handlerCalls, len(cases))
	}
}

func TestVersionFinalizedHook_AppendPublishedFromAttachment(t *testing.T) {
	f := newAttachmentFixture(t, false)

	var hookMu sync.Mutex
	var hookEvents []VersionFinalizedEvent
	f.svc.SetVersionFinalizedHook(func(_ context.Context, ev VersionFinalizedEvent) {
		hookMu.Lock()
		hookEvents = append(hookEvents, ev)
		hookMu.Unlock()
	})

	att1 := f.send(userU, "msg-live-1", []byte("# v1\n"))
	att2 := f.send(userU, "msg-live-2", []byte("# v2\n"))
	f.mh.allowMessage(userU, "msg-live-1")
	f.mh.allowMessage(userU, "msg-live-2")

	// First publish creates a new keyed artifact (v1).
	body1, _ := json.Marshal(map[string]any{
		"scope":          "project-1",
		"key":            "att-live-key",
		"title":          "Live Report",
		"fromAttachment": att1,
	})
	rec1 := f.do(&userU, http.MethodPost, "/api/v1/artifacts", body1, map[string]string{"Content-Type": "application/json"})
	if rec1.Code != http.StatusCreated {
		t.Fatalf("first publish fromAttachment status = %d: %s", rec1.Code, rec1.Body.String())
	}
	var resp1 ArtifactResponse
	if err := json.Unmarshal(rec1.Body.Bytes(), &resp1); err != nil {
		t.Fatalf("unmarshal resp1: %v", err)
	}

	// Second publish with the same key appends v2 to the existing artifact.
	body2, _ := json.Marshal(map[string]any{
		"scope":          "project-1",
		"key":            "att-live-key",
		"title":          "Live Report",
		"fromAttachment": att2,
	})
	rec2 := f.do(&userU, http.MethodPost, "/api/v1/artifacts", body2, map[string]string{"Content-Type": "application/json"})
	if rec2.Code != http.StatusCreated {
		t.Fatalf("append publish fromAttachment status = %d: %s", rec2.Code, rec2.Body.String())
	}

	hookMu.Lock()
	defer hookMu.Unlock()
	if len(hookEvents) != 1 {
		t.Fatalf("hookEvents = %+v, want 1 event for append v2", hookEvents)
	}
	if hookEvents[0].ArtifactID != resp1.Artifact.ID || hookEvents[0].CurrentSeq != 2 {
		t.Fatalf("hookEvents[0] = %+v, want {%s 2}", hookEvents[0], resp1.Artifact.ID)
	}
}
