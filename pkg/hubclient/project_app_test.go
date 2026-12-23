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

func TestProjectService_UpgradeRollbackDetachApp(t *testing.T) {
	const digest = "sha256:bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
	var gotUpgrade ProjectAppUpgradeRequest
	var gotRollback ProjectAppRollbackRequest
	var gotDetach ProjectAppDetachRequest

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/api/v1/projects/proj-7/app/upgrade":
			_ = json.NewDecoder(r.Body).Decode(&gotUpgrade)
			_ = json.NewEncoder(w).Encode(ProjectAppUpgradeResponse{
				DryRun:         gotUpgrade.DryRun,
				SnapshotDigest: digest,
				SourceCommit:   "cafebabe",
				Plan:           &ProjectAppUpgradePlan{},
				Binding:        &ProjectAppBinding{ProjectID: "proj-7", Digest: digest, Revision: 3, ApplyState: "ok"},
			})
		case r.Method == http.MethodPost && r.URL.Path == "/api/v1/projects/proj-7/app/rollback":
			_ = json.NewDecoder(r.Body).Decode(&gotRollback)
			_ = json.NewEncoder(w).Encode(ProjectAppUpgradeResponse{
				DryRun:         gotRollback.DryRun,
				SnapshotDigest: digest,
				Plan:           &ProjectAppUpgradePlan{},
				Binding:        &ProjectAppBinding{ProjectID: "proj-7", Digest: digest, Revision: 4, ApplyState: "ok"},
			})
		case r.Method == http.MethodPost && r.URL.Path == "/api/v1/projects/proj-7/app/detach":
			_ = json.NewDecoder(r.Body).Decode(&gotDetach)
			_ = json.NewEncoder(w).Encode(ProjectAppDetachResponse{Detached: true, ProjectID: "proj-7"})
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	c, err := New(srv.URL)
	if err != nil {
		t.Fatalf("hubclient.New: %v", err)
	}

	upResp, err := c.Projects().UpgradeApp(context.Background(), "proj-7", &ProjectAppUpgradeRequest{
		Ref:                          "v0.2.0",
		ExpectedRevision:             2,
		ExpectedDigest:               digest,
		AcknowledgeExecutableContent: true,
	})
	if err != nil {
		t.Fatalf("UpgradeApp: %v", err)
	}
	if gotUpgrade.Ref != "v0.2.0" || gotUpgrade.ExpectedDigest != digest || upResp.Binding.Revision != 3 {
		t.Fatalf("unexpected upgrade round-trip: req=%+v resp=%+v", gotUpgrade, upResp)
	}

	rbResp, err := c.Projects().RollbackApp(context.Background(), "proj-7", &ProjectAppRollbackRequest{
		ToDigest:                     digest,
		ExpectedRevision:             3,
		AcknowledgeExecutableContent: true,
	})
	if err != nil {
		t.Fatalf("RollbackApp: %v", err)
	}
	if gotRollback.ToDigest != digest || rbResp.Binding.Revision != 4 {
		t.Fatalf("unexpected rollback round-trip: req=%+v resp=%+v", gotRollback, rbResp)
	}

	dtResp, err := c.Projects().DetachApp(context.Background(), "proj-7", &ProjectAppDetachRequest{ExpectedRevision: 4})
	if err != nil {
		t.Fatalf("DetachApp: %v", err)
	}
	if gotDetach.ExpectedRevision != 4 || !dtResp.Detached || dtResp.ProjectID != "proj-7" {
		t.Fatalf("unexpected detach round-trip: req=%+v resp=%+v", gotDetach, dtResp)
	}
}

func TestProjectService_AttachApp(t *testing.T) {
	const (
		digest = "sha256:bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
		commit = "abcdef1234567890abcdef1234567890abcdef12"
	)
	var gotAttach ProjectAppAttachRequest
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.URL.Path != "/api/v1/projects/proj-9/app/attach" {
			http.NotFound(w, r)
			return
		}
		_ = json.NewDecoder(r.Body).Decode(&gotAttach)
		_ = json.NewEncoder(w).Encode(ProjectAppUpgradeResponse{
			DryRun:         gotAttach.DryRun,
			SnapshotDigest: digest,
			SourceCommit:   commit,
			Plan: &ProjectAppUpgradePlan{
				Items: []ProjectAppItemChange{
					{Kind: "template", Slug: "worker", Op: "adopt", Resolution: "adopt"},
				},
			},
			Binding: &ProjectAppBinding{ProjectID: "proj-9", Digest: digest, Commit: commit, Revision: 2, ApplyState: "ok"},
		})
	}))
	defer srv.Close()

	c, err := New(srv.URL)
	if err != nil {
		t.Fatalf("hubclient.New: %v", err)
	}

	resp, err := c.Projects().AttachApp(context.Background(), "proj-9", &ProjectAppAttachRequest{
		SourceURL:                    "https://github.com/org/my-app",
		Ref:                          "v1.0.0",
		SubPath:                      "apps/demo",
		ExpectedDigest:               digest,
		ExpectedSourceCommit:         commit,
		AcknowledgeExecutableContent: true,
		Resolutions:                  map[string]string{"template/worker": "adopt"},
	})
	if err != nil {
		t.Fatalf("AttachApp: %v", err)
	}
	if gotAttach.SourceURL != "https://github.com/org/my-app" || gotAttach.Ref != "v1.0.0" || gotAttach.SubPath != "apps/demo" {
		t.Fatalf("unexpected attach request: %+v", gotAttach)
	}
	if gotAttach.ExpectedDigest != digest || gotAttach.ExpectedSourceCommit != commit || !gotAttach.AcknowledgeExecutableContent {
		t.Fatalf("unexpected attach pins/ack: %+v", gotAttach)
	}
	if resp.Binding == nil || resp.Binding.Revision != 2 || resp.SourceCommit != commit {
		t.Fatalf("unexpected attach response: %+v", resp)
	}
}
