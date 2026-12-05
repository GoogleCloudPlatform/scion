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

	"github.com/GoogleCloudPlatform/scion/pkg/hubclient"
)

func TestProjectAppShow_NotAgentAllowed(t *testing.T) {
	if agentAllowed["project.app"] {
		t.Fatal("project.app must NOT be in agentAllowed (human-only)")
	}
	if agentAllowed["project.app.show"] {
		t.Fatal("project.app.show must NOT be in agentAllowed (human-only)")
	}
	if !windowsAllowed["project.app"] || !windowsAllowed["project.app.show"] {
		t.Fatal("project.app and project.app.show must be in windowsAllowed")
	}
}

func TestRunProjectAppShow_TableAndJSON(t *testing.T) {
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
	for _, want := range []string{"hello-app", "deadbeef", "/scion-volumes/hello-app (read-only)", "PATH Append:  true"} {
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
}
