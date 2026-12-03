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

package hubclient

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

func TestArtifactServiceReviewDrafts(t *testing.T) {
	const artID = "5f1c2d3e-1111-2222-3333-444455556666"
	savedAt := time.Date(2026, 11, 28, 12, 0, 0, 0, time.UTC)

	var (
		gotMethod string
		gotPath   string
		gotQuery  string
	)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotMethod = r.Method
		gotPath = r.URL.Path
		gotQuery = r.URL.RawQuery
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/api/v1/artifacts/review-drafts":
			_ = json.NewEncoder(w).Encode(ArtifactReviewDraftListResponse{
				Drafts: []ArtifactReviewDraftListItem{
					{
						ArtifactID: artID,
						Title:      "Plan",
						CurrentSeq: 2,
						Rev:        3,
						Base:       1,
						Entry:      "plan.md",
						HasCarried: true,
						SavedAt:    savedAt,
						CreatedAt:  savedAt,
					},
				},
			})
		case r.Method == http.MethodGet && r.URL.Path == "/api/v1/artifacts/"+artID+"/review-draft":
			_ = json.NewEncoder(w).Encode(ArtifactReviewDraftResponse{
				Draft: &ArtifactReviewDraft{
					Rev:       3,
					Base:      1,
					Entry:     "plan.md",
					Body:      "# Plan\n\n{>>nice<<}\n",
					Note:      "wip",
					SavedAt:   savedAt,
					CreatedAt: savedAt,
				},
				CurrentSeq: 2,
			})
		case r.Method == http.MethodDelete && r.URL.Path == "/api/v1/artifacts/"+artID+"/review-draft":
			w.WriteHeader(http.StatusNoContent)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(srv.Close)

	client, err := New(srv.URL)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	ctx := context.Background()

	listResp, err := client.Artifacts().ListReviewDrafts(ctx)
	if err != nil {
		t.Fatalf("ListReviewDrafts: %v", err)
	}
	if gotMethod != http.MethodGet || gotPath != "/api/v1/artifacts/review-drafts" || gotQuery != "" {
		t.Errorf("ListReviewDrafts request = %s %s?%s", gotMethod, gotPath, gotQuery)
	}
	if len(listResp.Drafts) != 1 || listResp.Drafts[0].ArtifactID != artID || !listResp.Drafts[0].HasCarried {
		t.Fatalf("ListReviewDrafts = %+v", listResp)
	}

	getResp, err := client.Artifacts().GetReviewDraft(ctx, artID)
	if err != nil {
		t.Fatalf("GetReviewDraft: %v", err)
	}
	if gotMethod != http.MethodGet || gotPath != "/api/v1/artifacts/"+artID+"/review-draft" {
		t.Errorf("GetReviewDraft request = %s %s", gotMethod, gotPath)
	}
	if getResp.Draft == nil || getResp.Draft.Body != "# Plan\n\n{>>nice<<}\n" || getResp.CurrentSeq != 2 {
		t.Fatalf("GetReviewDraft = %+v", getResp)
	}

	if err := client.Artifacts().DeleteReviewDraft(ctx, artID, 0); err != nil {
		t.Fatalf("DeleteReviewDraft(0): %v", err)
	}
	if gotMethod != http.MethodDelete || gotPath != "/api/v1/artifacts/"+artID+"/review-draft" || gotQuery != "" {
		t.Errorf("DeleteReviewDraft(0) request = %s %s?%s", gotMethod, gotPath, gotQuery)
	}

	if err := client.Artifacts().DeleteReviewDraft(ctx, artID, 3); err != nil {
		t.Fatalf("DeleteReviewDraft(3): %v", err)
	}
	if gotMethod != http.MethodDelete || gotQuery != "rev=3" {
		t.Errorf("DeleteReviewDraft(3) request = %s %s?%s", gotMethod, gotPath, gotQuery)
	}
}
