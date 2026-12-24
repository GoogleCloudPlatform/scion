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
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/GoogleCloudPlatform/scion/pkg/apiclient"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestArtifactService_FinalizeAppVersion(t *testing.T) {
	var gotPath string
	var gotBody string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPath = r.URL.Path
		b, _ := io.ReadAll(r.Body)
		gotBody = string(b)
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"artifact":{"id":"art-1","currentSeq":2},"version":{"seq":2}}`)
	}))
	defer srv.Close()

	c, err := New(srv.URL)
	require.NoError(t, err)

	resp, err := c.Artifacts().FinalizeAppVersion(context.Background(), "art-1", 2)
	require.NoError(t, err)
	assert.Equal(t, "/api/v1/artifacts/art-1/versions/2/finalize", gotPath)
	assert.JSONEq(t, `{"app":true}`, gotBody)
	assert.Equal(t, "art-1", resp.Artifact.ID)
	assert.Equal(t, 2, resp.Version.Seq)

	// Ordinary FinalizeVersion must not send {"app":true}.
	gotBody = ""
	_, err = c.Artifacts().FinalizeVersion(context.Background(), "art-1", 2)
	require.NoError(t, err)
	assert.Empty(t, gotBody)
}

func TestArtifactService_GetAppRequest(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, http.MethodGet, r.Method)
		switch r.URL.Path {
		case "/api/v1/artifacts/art-1/app/requests/req-active":
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, `{"id":"req-active","seq":1,"action":"explainVariance","input":{"quarter":"Q4"},"state":"sent","revision":2,"deadline":"2026-12-19T20:30:00Z"}`)
		case "/api/v1/artifacts/art-1/app/requests/req-terminal":
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, `{"id":"req-terminal","seq":1,"state":"completed","revision":3}`)
		default:
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusNotFound)
			_, _ = io.WriteString(w, `{"error":{"code":"not_found","message":"request not found"}}`)
		}
	}))
	defer srv.Close()

	c, err := New(srv.URL)
	require.NoError(t, err)

	active, err := c.Artifacts().GetAppRequest(context.Background(), "art-1", "req-active")
	require.NoError(t, err)
	assert.Equal(t, "req-active", active.ID)
	assert.Equal(t, 1, active.Seq)
	assert.Equal(t, "explainVariance", active.Action)
	assert.JSONEq(t, `{"quarter":"Q4"}`, string(active.Input))
	assert.Equal(t, "sent", active.State)
	assert.Equal(t, 2, active.Revision)
	assert.Equal(t, "2026-12-19T20:30:00Z", active.Deadline)

	term, err := c.Artifacts().GetAppRequest(context.Background(), "art-1", "req-terminal")
	require.NoError(t, err)
	assert.Equal(t, "completed", term.State)
	assert.Empty(t, term.Action)
	assert.Empty(t, term.Input)

	_, err = c.Artifacts().GetAppRequest(context.Background(), "art-1", "req-missing")
	require.Error(t, err)
	var apiErr *apiclient.APIError
	require.True(t, errors.As(err, &apiErr))
	assert.Equal(t, http.StatusNotFound, apiErr.StatusCode)
	assert.Equal(t, "not_found", apiErr.Code)
}

func TestArtifactService_RespondAppRequest(t *testing.T) {
	var gotPath string
	var gotBody string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, http.MethodPost, r.Method)
		gotPath = r.URL.Path
		b, _ := io.ReadAll(r.Body)
		gotBody = string(b)
		if r.URL.Path == "/api/v1/artifacts/art-1/app/requests/req-conflict/response" {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusConflict)
			_, _ = io.WriteString(w, `{"error":{"code":"conflict","message":"already answered"}}`)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"id":"req-1","seq":1,"state":"completed","revision":3,"completedAt":"2026-12-19T20:26:00Z"}`)
	}))
	defer srv.Close()

	c, err := New(srv.URL)
	require.NoError(t, err)

	receipt, err := c.Artifacts().RespondAppRequest(context.Background(), "art-1", "req-1", &ArtifactAppRespondRequest{
		Result: json.RawMessage(`{"explanation":"20 seats"}`),
	})
	require.NoError(t, err)
	assert.Equal(t, "/api/v1/artifacts/art-1/app/requests/req-1/response", gotPath)
	assert.JSONEq(t, `{"result":{"explanation":"20 seats"}}`, gotBody)
	assert.Equal(t, "completed", receipt.State)
	assert.Equal(t, 3, receipt.Revision)
	assert.Equal(t, "2026-12-19T20:26:00Z", receipt.CompletedAt)

	_, err = c.Artifacts().RespondAppRequest(context.Background(), "art-1", "req-1", &ArtifactAppRespondRequest{
		Error: "cannot_answer",
	})
	require.NoError(t, err)
	assert.JSONEq(t, `{"error":"cannot_answer"}`, gotBody)

	_, err = c.Artifacts().RespondAppRequest(context.Background(), "art-1", "req-conflict", &ArtifactAppRespondRequest{
		Error: "cannot_answer",
	})
	require.Error(t, err)
	var apiErr *apiclient.APIError
	require.True(t, errors.As(err, &apiErr))
	assert.Equal(t, http.StatusConflict, apiErr.StatusCode)
	assert.Equal(t, "conflict", apiErr.Code)

	_, err = c.Artifacts().RespondAppRequest(context.Background(), "art-1", "req-1", &ArtifactAppRespondRequest{
		Result: json.RawMessage(`{"explanation":"20 seats"}`),
		State:  json.RawMessage(`{"done":true}`),
	})
	require.NoError(t, err)
	assert.JSONEq(t, `{"result":{"explanation":"20 seats"},"state":{"done":true}}`, gotBody)
}

func TestArtifactService_AppState(t *testing.T) {
	var gotMethod, gotPath, gotBody string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotMethod = r.Method
		gotPath = r.URL.Path
		b, _ := io.ReadAll(r.Body)
		gotBody = string(b)
		w.Header().Set("Content-Type", "application/json")
		if r.Method == http.MethodGet {
			_, _ = io.WriteString(w, `{"seq":1,"scope":"shared","state":{"done":true},"revision":2,"updatedAt":"2026-12-21T23:00:00Z"}`)
			return
		}
		_, _ = io.WriteString(w, `{"seq":1,"scope":"shared","state":{"done":false},"revision":3,"updatedAt":"2026-12-21T23:01:00Z"}`)
	}))
	defer srv.Close()

	c, err := New(srv.URL)
	require.NoError(t, err)

	st, err := c.Artifacts().GetAppState(context.Background(), "art-1")
	require.NoError(t, err)
	assert.Equal(t, http.MethodGet, gotMethod)
	assert.Equal(t, "/api/v1/artifacts/art-1/app/state", gotPath)
	assert.Equal(t, "shared", st.Scope)
	assert.Equal(t, 2, st.Revision)
	assert.JSONEq(t, `{"done":true}`, string(st.State))

	st, err = c.Artifacts().PutAppState(context.Background(), "art-1", json.RawMessage(`{"done":false}`))
	require.NoError(t, err)
	assert.Equal(t, http.MethodPut, gotMethod)
	assert.Equal(t, "/api/v1/artifacts/art-1/app/state", gotPath)
	assert.JSONEq(t, `{"done":false}`, gotBody)
	assert.Equal(t, 3, st.Revision)
}

func TestArtifactService_AppHandlers(t *testing.T) {
	var gotMethod, gotPath, gotBody string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotMethod = r.Method
		gotPath = r.URL.Path
		b, _ := io.ReadAll(r.Body)
		gotBody = string(b)
		w.Header().Set("Content-Type", "application/json")
		switch r.Method {
		case http.MethodPut:
			_, _ = io.WriteString(w, `{"action":"toggle","argvDigest":"abc123","workdir":"~","timeoutS":30,"updatedAt":"2026-12-21T23:00:00Z"}`)
		case http.MethodGet:
			_, _ = io.WriteString(w, `{"handlers":[{"action":"toggle","argvDigest":"abc123","workdir":"~","timeoutS":30,"updatedAt":"2026-12-21T23:00:00Z"}]}`)
		case http.MethodDelete:
			_, _ = io.WriteString(w, `{"deleted":true,"action":"toggle"}`)
		}
	}))
	defer srv.Close()

	c, err := New(srv.URL)
	require.NoError(t, err)

	h, err := c.Artifacts().SetAppHandler(context.Background(), "art-1", &SetAppHandlerRequest{
		Action: "toggle", Argv: []string{"/home/scion/todo.sh"}, Workdir: "~", TimeoutS: 30,
	})
	require.NoError(t, err)
	assert.Equal(t, http.MethodPut, gotMethod)
	assert.Equal(t, "/api/v1/artifacts/art-1/app/handlers", gotPath)
	assert.JSONEq(t, `{"action":"toggle","argv":["/home/scion/todo.sh"],"workdir":"~","timeoutS":30}`, gotBody)
	assert.Equal(t, "abc123", h.ArgvDigest)

	list, err := c.Artifacts().ListAppHandlers(context.Background(), "art-1")
	require.NoError(t, err)
	assert.Equal(t, http.MethodGet, gotMethod)
	assert.Len(t, list.Handlers, 1)

	del, err := c.Artifacts().DeleteAppHandler(context.Background(), "art-1", "toggle")
	require.NoError(t, err)
	assert.Equal(t, http.MethodDelete, gotMethod)
	assert.Equal(t, "/api/v1/artifacts/art-1/app/handlers/toggle", gotPath)
	assert.True(t, del.Deleted)
}

func TestArtifactService_TestAppHandler(t *testing.T) {
	var gotMethod, gotPath, gotBody string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotMethod = r.Method
		gotPath = r.URL.Path
		b, _ := io.ReadAll(r.Body)
		gotBody = string(b)
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"requestId":"req-1","artifactId":"art-1","seq":1,"action":"toggle","argvDigest":"abc123","state":"completed","result":{"ok":true},"durationMs":42}`)
	}))
	defer srv.Close()

	c, err := New(srv.URL)
	require.NoError(t, err)

	resp, err := c.Artifacts().TestAppHandler(context.Background(), "art-1", &TestAppHandlerRequest{
		Action: "toggle",
		Input:  json.RawMessage(`{"id":1}`),
	})
	require.NoError(t, err)
	assert.Equal(t, http.MethodPost, gotMethod)
	assert.Equal(t, "/api/v1/artifacts/art-1/app/handlers/test", gotPath)
	assert.JSONEq(t, `{"action":"toggle","input":{"id":1}}`, gotBody)
	assert.Equal(t, "completed", resp.State)
	assert.JSONEq(t, `{"ok":true}`, string(resp.Result))
	assert.Equal(t, int64(42), resp.DurationMS)
}
