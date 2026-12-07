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
)

func TestProjectService_SyncApp(t *testing.T) {
	var gotReq ProjectAppSyncRequest
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.URL.Path != "/api/v1/projects/proj-42/app/sync" {
			http.NotFound(w, r)
			return
		}
		if err := json.NewDecoder(r.Body).Decode(&gotReq); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		_ = json.NewEncoder(w).Encode(ProjectAppSyncResponse{
			DryRun:         gotReq.DryRun,
			Unchanged:      false,
			SnapshotDigest: "sha256:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa",
			Plan: &ProjectAppUpgradePlan{
				From: ProjectAppSnapshotRef{Digest: "sha256:1111111111111111111111111111111111111111111111111111111111111111"},
				To:   ProjectAppSnapshotRef{Digest: "sha256:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"},
				Items: []ProjectAppItemChange{
					{Kind: "template", Slug: "worker", Op: "update"},
				},
			},
			Binding: &ProjectAppBinding{
				ProjectID:  "proj-42",
				SourceKind: "local",
				SourceURL:  "/tmp/local-app",
				Digest:     "sha256:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa",
				Revision:   2,
				ApplyState: "ok",
			},
		})
	}))
	defer srv.Close()

	c, err := New(srv.URL)
	if err != nil {
		t.Fatalf("hubclient.New: %v", err)
	}

	resp, err := c.Projects().SyncApp(context.Background(), "proj-42", &ProjectAppSyncRequest{
		ExpectedRevision:             1,
		ExpectedDigest:               "sha256:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa",
		AcknowledgeExecutableContent: true,
	})
	if err != nil {
		t.Fatalf("SyncApp: %v", err)
	}
	if gotReq.ExpectedRevision != 1 || !gotReq.AcknowledgeExecutableContent {
		t.Fatalf("unexpected request payload: %+v", gotReq)
	}
	if resp.Binding == nil || resp.Binding.Revision != 2 || resp.Binding.SourceKind != "local" {
		t.Fatalf("unexpected response binding: %+v", resp.Binding)
	}
	if resp.Plan == nil || len(resp.Plan.Items) != 1 || resp.Plan.Items[0].Op != "update" {
		t.Fatalf("unexpected response plan: %+v", resp.Plan)
	}
}
