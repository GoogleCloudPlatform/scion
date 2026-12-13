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

package cmd

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/hubclient"
)

func TestProjectAppShow_NotAgentAllowed(t *testing.T) {
	for _, path := range []string{
		"project.app",
		"project.app.show",
		"project.app.upgrade",
		"project.app.rollback",
		"project.app.detach",
	} {
		if agentAllowed[path] {
			t.Fatalf("%s must NOT be in agentAllowed (human-only)", path)
		}
		if !windowsAllowed[path] {
			t.Fatalf("%s must be in windowsAllowed", path)
		}
	}
}

func TestRunProjectAppShow_TableAndJSON(t *testing.T) {
	checkedAt := time.Date(2026, 12, 13, 19, 15, 0, 0, time.UTC)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/v1/projects/proj-1/app" || r.Method != http.MethodGet {
			http.NotFound(w, r)
			return
		}
		_ = json.NewEncoder(w).Encode(hubclient.ProjectAppResponse{
			Binding: &hubclient.ProjectAppBinding{
				ProjectID:  "proj-1",
				SourceKind: "scm",
				SourceURL:  "https://github.com/org/hello-app",
				Ref:        "v0.1.0",
				Commit:     "deadbeef",
				Digest:     "sha256:0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef",
				Name:       "hello-app",
				Version:    "0.1.0",
				MountName:  "hello-app",
				PathOnPATH: true,
				ApplyState: "ok",
				Revision:   1,
			},
			Snapshot: &hubclient.AppSnapshotSummary{
				Digest:      "sha256:0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef",
				Name:        "hello-app",
				MountName:   "hello-app",
				FileCount:   3,
				TotalBytes:  420,
				HasBinaries: false,
			},
			Latest: &hubclient.ProjectAppLatest{
				Commit:    "feedface",
				CheckedAt: checkedAt,
			},
		})
	}))
	defer srv.Close()

	client, err := hubclient.New(srv.URL)
	if err != nil {
		t.Fatalf("hubclient.New: %v", err)
	}

	var buf bytes.Buffer
	if err := runProjectAppShow(context.Background(), client.Projects(), "proj-1", false, &buf); err != nil {
		t.Fatalf("runProjectAppShow text: %v", err)
	}
	out := buf.String()
	for _, want := range []string{
		"hello-app",
		"deadbeef",
		"/scion-volumes/hello-app (read-only)",
		"PATH Append:  true",
		"Latest:       feedface (update available, checked 2026-12-13T19:15:00Z)",
	} {
		if !strings.Contains(out, want) {
			t.Fatalf("text output missing %q:\n%s", want, out)
		}
	}

	buf.Reset()
	if err := runProjectAppShow(context.Background(), client.Projects(), "proj-1", true, &buf); err != nil {
		t.Fatalf("runProjectAppShow json: %v", err)
	}
	var decoded hubclient.ProjectAppResponse
	if err := json.Unmarshal(buf.Bytes(), &decoded); err != nil {
		t.Fatalf("decode json output: %v", err)
	}
	if decoded.Binding == nil || decoded.Binding.Name != "hello-app" {
		t.Fatalf("unexpected decoded response: %+v", decoded)
	}
	if decoded.Latest == nil || decoded.Latest.Commit != "feedface" {
		t.Fatalf("expected Latest in json response, got %+v", decoded.Latest)
	}
}

func TestRunProjectAppUpgrade_DryRunPromptAndConfirm(t *testing.T) {
	const newDigest = "sha256:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	var calls []hubclient.ProjectAppUpgradeRequest

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/api/v1/projects/proj-1/app":
			_ = json.NewEncoder(w).Encode(hubclient.ProjectAppResponse{
				Binding: &hubclient.ProjectAppBinding{
					ProjectID: "proj-1",
					Name:      "hello-app",
					Digest:    "sha256:1111111111111111111111111111111111111111111111111111111111111111",
					Revision:  5,
				},
			})
		case r.Method == http.MethodPost && r.URL.Path == "/api/v1/projects/proj-1/app/upgrade":
			var req hubclient.ProjectAppUpgradeRequest
			_ = json.NewDecoder(r.Body).Decode(&req)
			calls = append(calls, req)
			resp := hubclient.ProjectAppUpgradeResponse{
				DryRun:         req.DryRun,
				SnapshotDigest: newDigest,
				SourceCommit:   "cafebabe",
				Plan: &hubclient.ProjectAppUpgradePlan{
					Items: []hubclient.ProjectAppItemChange{{Kind: "template", Slug: "worker", Op: "update"}},
					ExecutableChanges: []hubclient.ProjectAppExecChange{
						{Kind: "bin", Target: "bin/hello", Op: "update", Summary: "updated script"},
					},
				},
			}
			if !req.DryRun {
				resp.Binding = &hubclient.ProjectAppBinding{ProjectID: "proj-1", Digest: newDigest, Revision: 6}
			}
			_ = json.NewEncoder(w).Encode(resp)
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	client, err := hubclient.New(srv.URL)
	if err != nil {
		t.Fatalf("hubclient.New: %v", err)
	}

	// Non-interactive without --yes fails closed.
	var buf bytes.Buffer
	err = runProjectAppUpgrade(context.Background(), client.Projects(), "proj-1", projectAppUpgradeOptions{
		Ref:   "v0.2.0",
		IsTTY: false,
		Out:   &buf,
	})
	if err == nil || !strings.Contains(err.Error(), "--yes") {
		t.Fatalf("expected non-interactive refusal, got: %v", err)
	}

	// Interactive confirmation prompt acknowledges executable changes and pins expectedDigest + expectedRevision.
	calls = nil
	buf.Reset()
	err = runProjectAppUpgrade(context.Background(), client.Projects(), "proj-1", projectAppUpgradeOptions{
		Ref:   "v0.2.0",
		IsTTY: true,
		In:    strings.NewReader("y\n"),
		Out:   &buf,
	})
	if err != nil {
		t.Fatalf("interactive upgrade: %v", err)
	}
	if len(calls) != 2 {
		t.Fatalf("expected 2 upgrade calls (dryRun + confirm), got %d", len(calls))
	}
	if !calls[0].DryRun || calls[0].Ref != "v0.2.0" {
		t.Fatalf("unexpected dry-run call: %+v", calls[0])
	}
	if calls[1].DryRun || calls[1].ExpectedDigest != newDigest || calls[1].ExpectedRevision != 5 || !calls[1].AcknowledgeExecutableContent {
		t.Fatalf("unexpected confirm call: %+v", calls[1])
	}
	if !strings.Contains(buf.String(), "Upgraded application to snapshot "+newDigest) {
		t.Fatalf("unexpected output:\n%s", buf.String())
	}
}

func TestRunProjectAppRollbackAndDetach(t *testing.T) {
	const prevDigest = "sha256:2222222222222222222222222222222222222222222222222222222222222222"
	var rbCalls []hubclient.ProjectAppRollbackRequest
	var dtCalls []hubclient.ProjectAppDetachRequest

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/api/v1/projects/proj-1/app":
			_ = json.NewEncoder(w).Encode(hubclient.ProjectAppResponse{
				Binding: &hubclient.ProjectAppBinding{
					ProjectID: "proj-1",
					Name:      "hello-app",
					Digest:    "sha256:3333333333333333333333333333333333333333333333333333333333333333",
					Revision:  9,
				},
			})
		case r.Method == http.MethodPost && r.URL.Path == "/api/v1/projects/proj-1/app/rollback":
			var req hubclient.ProjectAppRollbackRequest
			_ = json.NewDecoder(r.Body).Decode(&req)
			rbCalls = append(rbCalls, req)
			_ = json.NewEncoder(w).Encode(hubclient.ProjectAppUpgradeResponse{
				DryRun:         req.DryRun,
				SnapshotDigest: prevDigest,
				Plan: &hubclient.ProjectAppUpgradePlan{
					ExecutableChanges: []hubclient.ProjectAppExecChange{{Kind: "hook", Target: "pre-start", Op: "update", Summary: "restored"}},
				},
				Binding: &hubclient.ProjectAppBinding{ProjectID: "proj-1", Digest: prevDigest, Revision: 10},
			})
		case r.Method == http.MethodPost && r.URL.Path == "/api/v1/projects/proj-1/app/detach":
			var req hubclient.ProjectAppDetachRequest
			_ = json.NewDecoder(r.Body).Decode(&req)
			dtCalls = append(dtCalls, req)
			_ = json.NewEncoder(w).Encode(hubclient.ProjectAppDetachResponse{Detached: true, ProjectID: "proj-1"})
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	client, err := hubclient.New(srv.URL)
	if err != nil {
		t.Fatalf("hubclient.New: %v", err)
	}

	var buf bytes.Buffer
	if err := runProjectAppRollback(context.Background(), client.Projects(), "proj-1", projectAppRollbackOptions{
		Yes:                          true,
		AcknowledgeExecutableContent: true,
		JSONOut:                      true,
		Out:                          &buf,
	}); err != nil {
		t.Fatalf("runProjectAppRollback: %v", err)
	}
	if len(rbCalls) != 2 || rbCalls[1].ToDigest != prevDigest || rbCalls[1].ExpectedRevision != 9 || !rbCalls[1].AcknowledgeExecutableContent {
		t.Fatalf("unexpected rollback calls: %+v", rbCalls)
	}

	buf.Reset()
	if err := runProjectAppDetach(context.Background(), client.Projects(), "proj-1", projectAppDetachOptions{
		Yes:     true,
		JSONOut: true,
		Out:     &buf,
	}); err != nil {
		t.Fatalf("runProjectAppDetach: %v", err)
	}
	if len(dtCalls) != 1 || dtCalls[0].ExpectedRevision != 9 {
		t.Fatalf("unexpected detach calls: %+v", dtCalls)
	}
}
