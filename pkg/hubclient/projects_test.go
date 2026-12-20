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

func TestRegisterProjectResponse_JSON(t *testing.T) {
	t.Run("canonical round trip", func(t *testing.T) {
		r := RegisterProjectResponse{
			Project: &Project{ID: "p1", Name: "Project 1"},
			Created: true,
		}
		data, err := json.Marshal(r)
		if err != nil {
			t.Fatalf("Marshal failed: %v", err)
		}

		var m map[string]interface{}
		if err := json.Unmarshal(data, &m); err != nil {
			t.Fatalf("Unmarshal back failed: %v", err)
		}
		if _, ok := m["project"]; !ok {
			t.Errorf("Missing 'project' field")
		}
		if _, ok := m["grove"]; ok {
			t.Errorf("legacy 'grove' key present in marshal output, want absent: %v", m["grove"])
		}

		var back RegisterProjectResponse
		if err := json.Unmarshal(data, &back); err != nil {
			t.Fatalf("Unmarshal failed: %v", err)
		}
		if back.Project == nil || back.Project.ID != "p1" {
			t.Errorf("Project = %+v, want ID p1", back.Project)
		}
	})

	t.Run("ignores bare legacy grove field", func(t *testing.T) {
		jsonData := `{"grove": {"id": "p1", "name": "Project 1"}, "created": true}`
		var r RegisterProjectResponse
		if err := json.Unmarshal([]byte(jsonData), &r); err != nil {
			t.Fatalf("Unmarshal failed: %v", err)
		}
		if r.Project != nil {
			t.Errorf("Project = %+v, want nil (legacy key must not be honored)", r.Project)
		}
	})
}

func TestProjectsList_IgnoresLegacyGrovesKey(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		// Only the legacy "groves" key is present; the canonical "projects"
		// key is absent, as if talking to a hub that only emitted the alias.
		_, _ = w.Write([]byte(`{"groves": [{"id": "p1"}], "totalCount": 1}`))
	}))
	defer server.Close()

	client, _ := New(server.URL)
	resp, err := client.Projects().List(context.Background(), nil)
	if err != nil {
		t.Fatalf("List failed: %v", err)
	}
	if len(resp.Projects) != 0 {
		t.Errorf("Projects = %+v, want empty (legacy 'groves' key must not be honored)", resp.Projects)
	}
}

func TestProjectsCreate_WorkspaceModeInBody(t *testing.T) {
	for _, tc := range []struct {
		name    string
		mode    string
		wantKey bool
	}{
		{name: "per-agent sent", mode: "per-agent", wantKey: true},
		{name: "empty omitted", mode: "", wantKey: false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var body map[string]interface{}
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method != http.MethodPost || r.URL.Path != "/api/v1/projects" {
					t.Errorf("unexpected request %s %s", r.Method, r.URL.Path)
				}
				if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
					t.Errorf("decode body: %v", err)
				}
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusCreated)
				_, _ = w.Write([]byte(`{"id": "p1", "name": "Scratch", "slug": "scratch"}`))
			}))
			defer server.Close()

			client, _ := New(server.URL)
			if _, err := client.Projects().Create(context.Background(), &CreateProjectRequest{
				Name:          "Scratch",
				WorkspaceMode: tc.mode,
			}); err != nil {
				t.Fatalf("Create failed: %v", err)
			}
			got, ok := body["workspaceMode"]
			if ok != tc.wantKey {
				t.Fatalf("workspaceMode present = %v, want %v (body %v)", ok, tc.wantKey, body)
			}
			if tc.wantKey && got != tc.mode {
				t.Errorf("workspaceMode = %v, want %q", got, tc.mode)
			}
			if _, ok := body["gitRemote"]; ok {
				t.Errorf("gitRemote present for hub-managed create: %v", body)
			}
		})
	}
}

// TestProjectsDelete_ForceQuery checks Delete sends force=true only when
// DeleteProjectOptions.Force is set (ptone/scion#4811).
func TestProjectsDelete_ForceQuery(t *testing.T) {
	for _, tc := range []struct {
		name      string
		opts      *DeleteProjectOptions
		wantQuery string
	}{
		{name: "nil", opts: nil, wantQuery: ""},
		{name: "zero value", opts: &DeleteProjectOptions{}, wantQuery: ""},
		{name: "force", opts: &DeleteProjectOptions{Force: true}, wantQuery: "force=true"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var gotPath, gotQuery string
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method != http.MethodDelete {
					t.Errorf("unexpected method %s", r.Method)
				}
				gotPath, gotQuery = r.URL.Path, r.URL.RawQuery
				w.WriteHeader(http.StatusNoContent)
			}))
			defer server.Close()

			client, _ := New(server.URL)
			if err := client.Projects().Delete(context.Background(), "p1", tc.opts); err != nil {
				t.Fatalf("Delete failed: %v", err)
			}
			if gotPath != "/api/v1/projects/p1" {
				t.Errorf("path = %q, want /api/v1/projects/p1", gotPath)
			}
			if gotQuery != tc.wantQuery {
				t.Errorf("query = %q, want %q", gotQuery, tc.wantQuery)
			}
		})
	}
}

// TestProjectsDeleteWithResult_StorageKept covers ptone/scion#4474: both 204 No
// Content and 200 OK with storageKept succeed cleanly through Delete and
// DeleteWithResult.
func TestProjectsDeleteWithResult_StorageKept(t *testing.T) {
	t.Run("204 returns empty StorageKept", func(t *testing.T) {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(http.StatusNoContent)
		}))
		defer server.Close()

		client, err := New(server.URL)
		if err != nil {
			t.Fatal(err)
		}
		res, err := client.Projects().DeleteWithResult(context.Background(), "p1", nil)
		if err != nil {
			t.Fatalf("DeleteWithResult failed: %v", err)
		}
		if res == nil || len(res.StorageKept) != 0 {
			t.Fatalf("got %+v, want empty StorageKept", res)
		}
	})

	t.Run("200 decodes storageKept and Delete succeeds", func(t *testing.T) {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{"storageKept":[{"code":"runtime-broker-project-directory","message":"cleanup on the Runtime Broker is deferred."}]}`))
		}))
		defer server.Close()

		client, err := New(server.URL)
		if err != nil {
			t.Fatal(err)
		}
		res, err := client.Projects().DeleteWithResult(context.Background(), "p1", nil)
		if err != nil {
			t.Fatalf("DeleteWithResult failed: %v", err)
		}
		if len(res.StorageKept) != 1 || res.StorageKept[0].Code != "runtime-broker-project-directory" {
			t.Fatalf("got %+v", res)
		}
		if err := client.Projects().Delete(context.Background(), "p1", nil); err != nil {
			t.Fatalf("Delete failed on 200 storageKept: %v", err)
		}
	})
}

func TestProjectsUpdate_LabelsMergeJSON(t *testing.T) {
	var rawBody map[string]interface{}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPatch || r.URL.Path != "/api/v1/projects/p1" {
			t.Errorf("unexpected request %s %s", r.Method, r.URL.Path)
		}
		if err := json.NewDecoder(r.Body).Decode(&rawBody); err != nil {
			t.Errorf("decode body: %v", err)
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"id":"p1","name":"P1","slug":"p1"}`))
	}))
	defer server.Close()

	branch := "develop"
	empty := ""
	client, err := New(server.URL)
	if err != nil {
		t.Fatal(err)
	}
	_, err = client.Projects().Update(context.Background(), "p1", &UpdateProjectRequest{
		Labels: map[string]*string{
			"scion.dev/default-branch": &branch,
			"marker":                   &empty,
			"removed":                  nil,
		},
	})
	if err != nil {
		t.Fatalf("Update failed: %v", err)
	}

	lbls, ok := rawBody["labels"].(map[string]interface{})
	if !ok {
		t.Fatalf("labels field missing or wrong type: %#v", rawBody)
	}
	if got := lbls["scion.dev/default-branch"]; got != "develop" {
		t.Errorf("default-branch = %#v, want %q", got, "develop")
	}
	if got := lbls["marker"]; got != "" {
		t.Errorf("marker = %#v, want empty string", got)
	}
	removedVal, hasRemoved := lbls["removed"]
	if !hasRemoved || removedVal != nil {
		t.Errorf("removed = (%#v, present=%v), want (nil, true)", removedVal, hasRemoved)
	}
}

func TestProjectsClone_GitHubToken(t *testing.T) {
	for _, tc := range []struct {
		name    string
		token   string
		wantKey bool
	}{
		{name: "omits empty token", token: "", wantKey: false},
		{name: "sends githubToken when set", token: "ghp_clone_client_tok", wantKey: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var body map[string]any
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method != http.MethodPost || r.URL.Path != "/api/v1/projects/src-1/clone" {
					t.Errorf("unexpected request %s %s", r.Method, r.URL.Path)
				}
				if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
					t.Errorf("decode body: %v", err)
				}
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusCreated)
				_, _ = w.Write([]byte(`{"id":"clone-1","name":"Cloned","slug":"cloned"}`))
			}))
			defer server.Close()

			client, err := New(server.URL)
			if err != nil {
				t.Fatal(err)
			}
			_, err = client.Projects().Clone(context.Background(), "src-1", CloneProjectRequest{
				Name:        "Cloned",
				GitRemote:   "https://github.com/org/private.git",
				GitHubToken: tc.token,
			})
			if err != nil {
				t.Fatalf("Clone failed: %v", err)
			}
			got, ok := body["githubToken"]
			if ok != tc.wantKey {
				t.Fatalf("githubToken present = %v, want %v (body %v)", ok, tc.wantKey, body)
			}
			if tc.wantKey && got != tc.token {
				t.Errorf("githubToken = %v, want %q", got, tc.token)
			}
		})
	}
}

func TestProjectService_ListSharedDirs(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet || r.URL.Path != "/api/v1/projects/proj-1/shared-dirs" {
			t.Errorf("unexpected request %s %s", r.Method, r.URL.Path)
			w.WriteHeader(http.StatusNotFound)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"sharedDirs":[{"name":"scratchpad","read_only":false,"in_workspace":false,"target":"/scion-volumes/scratchpad"},{"name":"cache","read_only":true,"in_workspace":true,"target":"/workspace/.scion-volumes/cache"}]}`))
	}))
	defer server.Close()

	client, err := New(server.URL)
	if err != nil {
		t.Fatal(err)
	}
	dirs, err := client.Projects().ListSharedDirs(context.Background(), "proj-1")
	if err != nil {
		t.Fatalf("ListSharedDirs failed: %v", err)
	}
	if len(dirs) != 2 {
		t.Fatalf("len(dirs) = %d, want 2", len(dirs))
	}
	if dirs[0].Name != "scratchpad" || dirs[0].ReadOnly || dirs[0].InWorkspace || dirs[0].Target != "/scion-volumes/scratchpad" {
		t.Errorf("dirs[0] = %+v", dirs[0])
	}
	if dirs[1].Name != "cache" || !dirs[1].ReadOnly || !dirs[1].InWorkspace || dirs[1].Target != "/workspace/.scion-volumes/cache" {
		t.Errorf("dirs[1] = %+v", dirs[1])
	}

	if _, err := client.Projects().ListSharedDirs(context.Background(), ""); err == nil {
		t.Error("expected error for empty projectID")
	}
}
