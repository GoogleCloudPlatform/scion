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
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/GoogleCloudPlatform/scion/pkg/apiclient"
	"github.com/GoogleCloudPlatform/scion/pkg/artifacts"
	"github.com/GoogleCloudPlatform/scion/pkg/config"
	"github.com/GoogleCloudPlatform/scion/pkg/hubclient"
	"github.com/spf13/cobra"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const (
	testAppArtifactID = "5f1c2d3e-6b1a-4c55-9f3e-0d6e7a1b2c3d"
	testAppRequestID  = "9a8b7c6d-1234-4abc-8def-0123456789ab"
)

// stubAppArtifactService records finalize and app-request calls for unit tests.
type stubAppArtifactService struct {
	hubclient.ArtifactService
	getReqResp        *hubclient.ArtifactAppRequest
	getReqErr         error
	respondResp       *hubclient.ArtifactAppRespondReceipt
	respondErr        error
	setHandlerResp    *hubclient.ArtifactAppHandler
	setHandlerErr     error
	listHandlersResp  *hubclient.ListAppHandlersResponse
	listHandlersErr   error
	deleteHandlerResp *hubclient.DeleteAppHandlerResponse
	deleteHandlerErr  error
	testHandlerResp   *hubclient.TestAppHandlerResponse
	testHandlerErr    error
	stateResp         *hubclient.ArtifactAppState
	stateErr          error
	gotArtifactID     string
	gotRequestID      string
	gotRespondReq     *hubclient.ArtifactAppRespondRequest
	gotSetHandlerReq  *hubclient.SetAppHandlerRequest
	gotDeleteAction   string
	gotTestHandlerReq *hubclient.TestAppHandlerRequest
	gotPutState       json.RawMessage
}

func (s *stubAppArtifactService) GetAppRequest(_ context.Context, id, requestID string) (*hubclient.ArtifactAppRequest, error) {
	s.gotArtifactID = id
	s.gotRequestID = requestID
	return s.getReqResp, s.getReqErr
}

func (s *stubAppArtifactService) RespondAppRequest(_ context.Context, id, requestID string, req *hubclient.ArtifactAppRespondRequest) (*hubclient.ArtifactAppRespondReceipt, error) {
	s.gotArtifactID = id
	s.gotRequestID = requestID
	s.gotRespondReq = req
	return s.respondResp, s.respondErr
}

func (s *stubAppArtifactService) SetAppHandler(_ context.Context, id string, req *hubclient.SetAppHandlerRequest) (*hubclient.ArtifactAppHandler, error) {
	s.gotArtifactID = id
	s.gotSetHandlerReq = req
	return s.setHandlerResp, s.setHandlerErr
}

func (s *stubAppArtifactService) ListAppHandlers(_ context.Context, id string) (*hubclient.ListAppHandlersResponse, error) {
	s.gotArtifactID = id
	return s.listHandlersResp, s.listHandlersErr
}

func (s *stubAppArtifactService) DeleteAppHandler(_ context.Context, id, action string) (*hubclient.DeleteAppHandlerResponse, error) {
	s.gotArtifactID = id
	s.gotDeleteAction = action
	return s.deleteHandlerResp, s.deleteHandlerErr
}

func (s *stubAppArtifactService) TestAppHandler(_ context.Context, id string, req *hubclient.TestAppHandlerRequest) (*hubclient.TestAppHandlerResponse, error) {
	s.gotArtifactID = id
	s.gotTestHandlerReq = req
	return s.testHandlerResp, s.testHandlerErr
}

func (s *stubAppArtifactService) GetAppState(_ context.Context, id string) (*hubclient.ArtifactAppState, error) {
	s.gotArtifactID = id
	return s.stateResp, s.stateErr
}

func (s *stubAppArtifactService) PutAppState(_ context.Context, id string, stateJSON json.RawMessage) (*hubclient.ArtifactAppState, error) {
	s.gotArtifactID = id
	s.gotPutState = stateJSON
	return s.stateResp, s.stateErr
}

func writeTestAppBundle(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(dir, "index.html"), []byte("<!doctype html><html><body>Dashboard</body></html>"), 0o644))
	manifest := `{"schemaVersion":1,"entry":"index.html","actions":[{"name":"explainVariance","label":"Explain variance","mode":"typed","input":{"quarter":{"enum":["Q1","Q2","Q3","Q4"]}},"output":{"explanation":{"type":"string","maxLength":2000}}}]}`
	require.NoError(t, os.WriteFile(filepath.Join(dir, "scion-app.json"), []byte(manifest), 0o644))
	return dir
}

func TestArtifactPublishApp_FinalizeOptIn(t *testing.T) {
	dir := writeTestAppBundle(t)

	for _, tc := range []struct {
		name         string
		appFlag      bool
		versionOf    string
		wantFinalize string
	}{
		{
			name:         "bundle with scion-app.json and --app sends app:true",
			appFlag:      true,
			wantFinalize: `{"app":true}`,
		},
		{
			name:         "bundle with scion-app.json without --app sends empty finalize body",
			appFlag:      false,
			wantFinalize: "",
		},
		{
			name:         "version-of bundle with --app sends app:true",
			appFlag:      true,
			versionOf:    artifacts.FormatRef(testAppArtifactID, 0),
			wantFinalize: `{"app":true}`,
		},
		{
			name:         "version-of bundle without --app sends empty finalize body",
			appFlag:      false,
			versionOf:    artifacts.FormatRef(testAppArtifactID, 0),
			wantFinalize: "",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var createBody string
			var finalizeBody string
			var finalizeCalled bool
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				switch {
				case r.Method == http.MethodGet && r.URL.Path == "/api/v1/artifacts/"+testAppArtifactID:
					_, _ = io.WriteString(w, `{"artifact":{"id":"`+testAppArtifactID+`","scopeRef":"proj-1","currentSeq":1},"version":{"seq":1,"entry":"index.html","files":[]}}`)
				case r.Method == http.MethodPost && (r.URL.Path == "/api/v1/artifacts" || r.URL.Path == "/api/v1/artifacts/"+testAppArtifactID+"/versions"):
					b, _ := io.ReadAll(r.Body)
					createBody = string(b)
					_, _ = io.WriteString(w, `{"artifact":{"id":"`+testAppArtifactID+`","scopeRef":"proj-1","currentSeq":1},"version":{"seq":2},"upload":{"required":["index.html","scion-app.json"]}}`)
				case r.Method == http.MethodPut && strings.HasPrefix(r.URL.Path, "/api/v1/artifacts/"+testAppArtifactID+"/versions/2/files/"):
					w.WriteHeader(http.StatusNoContent)
				case r.Method == http.MethodPost && r.URL.Path == "/api/v1/artifacts/"+testAppArtifactID+"/versions/2/finalize":
					finalizeCalled = true
					b, _ := io.ReadAll(r.Body)
					finalizeBody = string(b)
					_, _ = io.WriteString(w, `{"artifact":{"id":"`+testAppArtifactID+`","scopeRef":"proj-1","currentSeq":2},"version":{"seq":2}}`)
				default:
					http.Error(w, "unexpected route "+r.Method+" "+r.URL.Path, http.StatusNotFound)
				}
			}))
			defer srv.Close()

			c, err := hubclient.New(srv.URL)
			require.NoError(t, err)

			var out, errOut bytes.Buffer
			opts := bundlePublishOptions{
				Title: "Q4 dashboard",
				Scope: "proj-1",
				App:   tc.appFlag,
			}
			if tc.versionOf != "" {
				err = publishVersionOf(context.Background(), c.Artifacts(), &out, &errOut, srv.URL, dir, tc.versionOf, opts)
			} else {
				err = publishBundle(context.Background(), c.Artifacts(), &out, &errOut, srv.URL, dir, opts)
			}
			require.NoError(t, err)
			var createMap map[string]any
			require.NoError(t, json.Unmarshal([]byte(createBody), &createMap))
			if tc.appFlag {
				assert.Equal(t, true, createMap["app"], "CreateVersion must send app:true when --app is set")
			} else {
				_, hasApp := createMap["app"]
				assert.False(t, hasApp, "CreateVersion must omit app when --app is false")
			}
			assert.True(t, finalizeCalled, "expected finalize endpoint to be called")
			if tc.wantFinalize == "" {
				assert.Empty(t, finalizeBody, "finalize body must be empty when --app is false")
			} else {
				assert.JSONEq(t, tc.wantFinalize, finalizeBody)
			}
		})
	}
}

func TestArtifactPublishApp_RejectsUnsupportedModes(t *testing.T) {
	singleFile := filepath.Join(t.TempDir(), "index.html")
	require.NoError(t, os.WriteFile(singleFile, []byte("<html></html>"), 0o644))
	bundleDir := writeTestAppBundle(t)

	settings := &config.Settings{
		Hub: &config.HubClientConfig{
			ProjectID: "proj-1",
		},
	}

	var hits int
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits++
		http.Error(w, "should not be called", http.StatusInternalServerError)
	}))
	defer srv.Close()
	c, err := hubclient.New(srv.URL)
	require.NoError(t, err)

	origTitle, origKey, origNote, origEntry := artifactPublishTitle, artifactPublishKey, artifactPublishNote, artifactPublishEntry
	origReview, origOf, origExp, origApp := artifactPublishReview, artifactPublishOf, artifactPublishExpiresIn, artifactPublishApp
	t.Cleanup(func() {
		artifactPublishTitle, artifactPublishKey, artifactPublishNote, artifactPublishEntry = origTitle, origKey, origNote, origEntry
		artifactPublishReview, artifactPublishOf, artifactPublishExpiresIn, artifactPublishApp = origReview, origOf, origExp, origApp
	})

	cases := []struct {
		name      string
		target    string
		review    string
		key       string
		wantError string
	}{
		{
			name:      "attachment reference",
			target:    "scion://attachment/" + testAppArtifactID,
			wantError: "--app cannot be used with an attachment reference",
		},
		{
			name:      "review version",
			target:    bundleDir,
			review:    artifacts.FormatRef(testAppArtifactID, 0),
			wantError: "--app cannot be used with --review",
		},
		{
			name:      "inline single file",
			target:    singleFile,
			wantError: "--app requires a folder bundle",
		},
		{
			name:      "single file with key",
			target:    singleFile,
			key:       "my-key",
			wantError: "--app requires a folder bundle",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			hits = 0
			artifactPublishTitle = ""
			artifactPublishKey = tc.key
			artifactPublishNote = ""
			artifactPublishEntry = ""
			artifactPublishReview = tc.review
			artifactPublishOf = ""
			artifactPublishExpiresIn = ""
			artifactPublishApp = true

			cmd := &cobra.Command{}
			cmd.SetContext(context.Background())
			err := publishArtifactCmd(cmd, settings, c, srv.URL, tc.target)
			require.Error(t, err)
			assert.Contains(t, err.Error(), tc.wantError)
			assert.Zero(t, hits, "must reject unsupported --app combination before calling Hub")
		})
	}
}

func TestArtifactPublishApp_PreValidatesManifestLocally(t *testing.T) {
	validHTML := []byte("<!doctype html><html><body>Dashboard</body></html>")
	validManifest := []byte(`{"schemaVersion":1,"entry":"index.html","actions":[{"name":"explainVariance","label":"Explain variance","mode":"typed","input":{"quarter":{"enum":["Q1","Q2","Q3","Q4"]}},"output":{"explanation":{"type":"string","maxLength":2000}}}]}`)

	makeBundle := func(t *testing.T, files map[string][]byte) string {
		t.Helper()
		dir := t.TempDir()
		for name, body := range files {
			require.NoError(t, os.WriteFile(filepath.Join(dir, name), body, 0o644))
		}
		return dir
	}

	cases := []struct {
		name      string
		files     map[string][]byte
		entry     string
		wantError string
	}{
		{
			name:      "missing scion-app.json",
			files:     map[string][]byte{"index.html": validHTML},
			wantError: "scion-app.json",
		},
		{
			name:      "invalid schemaVersion",
			files:     map[string][]byte{"index.html": validHTML, "scion-app.json": []byte(`{"schemaVersion":2,"entry":"index.html","actions":[]}`)},
			wantError: "schemaVersion",
		},
		{
			name:      "malformed JSON",
			files:     map[string][]byte{"index.html": validHTML, "scion-app.json": []byte(`{not json`)},
			wantError: "scion-app.json",
		},
		{
			name:      "entry mismatch",
			files:     map[string][]byte{"index.html": validHTML, "scion-app.json": []byte(`{"schemaVersion":1,"entry":"other.html","actions":[{"name":"a","label":"A","mode":"typed","input":{"x":{"type":"boolean"}},"output":{"y":{"type":"boolean"}}}]}`)},
			wantError: "entry",
		},
		{
			name:      "non-HTML entry",
			files:     map[string][]byte{"README.md": []byte("# hi"), "scion-app.json": []byte(`{"schemaVersion":1,"entry":"README.md","actions":[{"name":"a","label":"A","mode":"typed","input":{"x":{"type":"boolean"}},"output":{"y":{"type":"boolean"}}}]}`)},
			entry:     "README.md",
			wantError: "HTML",
		},
		{
			name:      "oversized manifest",
			files:     map[string][]byte{"index.html": validHTML, "scion-app.json": bytes.Repeat([]byte(" "), artifacts.MaxAppManifestBytes+1)},
			wantError: "exceeds",
		},
		{
			name:      "invalid preferredPlacement",
			files:     map[string][]byte{"index.html": validHTML, "scion-app.json": []byte(`{"schemaVersion":1,"entry":"index.html","preferredPlacement":"modal","actions":[{"name":"a","label":"A","mode":"typed","input":{"x":{"type":"boolean"}},"output":{"y":{"type":"boolean"}}}]}`)},
			wantError: "preferredPlacement",
		},
		{
			name:      "null preferredPlacement",
			files:     map[string][]byte{"index.html": validHTML, "scion-app.json": []byte(`{"schemaVersion":1,"entry":"index.html","preferredPlacement":null,"actions":[{"name":"a","label":"A","mode":"typed","input":{"x":{"type":"boolean"}},"output":{"y":{"type":"boolean"}}}]}`)},
			wantError: "preferredPlacement",
		},
	}

	for _, tc := range cases {
		t.Run("publishBundle/"+tc.name, func(t *testing.T) {
			var createCalls int
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				createCalls++
				http.Error(w, "should not be called", http.StatusInternalServerError)
			}))
			defer srv.Close()

			c, err := hubclient.New(srv.URL)
			require.NoError(t, err)

			dir := makeBundle(t, tc.files)
			var out, errOut bytes.Buffer
			err = publishBundle(context.Background(), c.Artifacts(), &out, &errOut, srv.URL, dir, bundlePublishOptions{
				Title: "Q4 dashboard",
				Key:   "q4-dash",
				Scope: "proj-1",
				Entry: tc.entry,
				App:   true,
			})
			require.Error(t, err)
			assert.Contains(t, err.Error(), tc.wantError)
			assert.Zero(t, createCalls, "invalid manifest must be rejected before creating a pending version on the hub")
		})
	}

	t.Run("publishVersionOf/invalid manifest rejected before CreateVersion", func(t *testing.T) {
		var createCalls int
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			if r.Method == http.MethodGet && r.URL.Path == "/api/v1/artifacts/"+testAppArtifactID {
				_, _ = io.WriteString(w, `{"artifact":{"id":"`+testAppArtifactID+`","scopeRef":"proj-1","currentSeq":1},"version":{"seq":1,"entry":"index.html","files":[]}}`)
				return
			}
			createCalls++
			http.Error(w, "should not create version", http.StatusInternalServerError)
		}))
		defer srv.Close()

		c, err := hubclient.New(srv.URL)
		require.NoError(t, err)

		dir := makeBundle(t, map[string][]byte{
			"index.html":     validHTML,
			"scion-app.json": []byte(`{"schemaVersion":2,"entry":"index.html","actions":[]}`),
		})
		var out, errOut bytes.Buffer
		err = publishVersionOf(context.Background(), c.Artifacts(), &out, &errOut, srv.URL, dir, artifacts.FormatRef(testAppArtifactID, 0), bundlePublishOptions{
			Scope: "proj-1",
			App:   true,
		})
		require.Error(t, err)
		assert.Contains(t, err.Error(), "schemaVersion")
		assert.Zero(t, createCalls, "invalid manifest must be rejected before POST /versions")
	})

	t.Run("repeated invalid manifests then valid publish under same key", func(t *testing.T) {
		var createCalls int
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			switch {
			case r.Method == http.MethodPost && r.URL.Path == "/api/v1/artifacts":
				createCalls++
				_, _ = io.WriteString(w, `{"artifact":{"id":"`+testAppArtifactID+`","scopeRef":"proj-1","currentSeq":0},"version":{"seq":1},"upload":{"required":["index.html","scion-app.json"]}}`)
			case r.Method == http.MethodPut && strings.HasPrefix(r.URL.Path, "/api/v1/artifacts/"+testAppArtifactID+"/versions/1/files/"):
				w.WriteHeader(http.StatusNoContent)
			case r.Method == http.MethodPost && r.URL.Path == "/api/v1/artifacts/"+testAppArtifactID+"/versions/1/finalize":
				_, _ = io.WriteString(w, `{"artifact":{"id":"`+testAppArtifactID+`","scopeRef":"proj-1","currentSeq":1},"version":{"seq":1}}`)
			default:
				http.Error(w, "unexpected route "+r.Method+" "+r.URL.Path, http.StatusNotFound)
			}
		}))
		defer srv.Close()

		c, err := hubclient.New(srv.URL)
		require.NoError(t, err)

		dir := makeBundle(t, map[string][]byte{
			"index.html":     validHTML,
			"scion-app.json": []byte(`{"schemaVersion":2,"entry":"index.html","actions":[]}`),
		})
		opts := bundlePublishOptions{Title: "Q4 dashboard", Key: "q4-dash", Scope: "proj-1", App: true}
		for i := 0; i < artifacts.MaxPendingVersions+2; i++ {
			var out, errOut bytes.Buffer
			err := publishBundle(context.Background(), c.Artifacts(), &out, &errOut, srv.URL, dir, opts)
			require.Error(t, err)
		}
		assert.Zero(t, createCalls, "invalid local manifests must not hit the hub")

		// Fix manifest and publish under the same key.
		require.NoError(t, os.WriteFile(filepath.Join(dir, "scion-app.json"), validManifest, 0o644))
		var out, errOut bytes.Buffer
		require.NoError(t, publishBundle(context.Background(), c.Artifacts(), &out, &errOut, srv.URL, dir, opts))
		assert.Equal(t, 1, createCalls)
	})

	t.Run("discardReasonText describes invalid_app_manifest", func(t *testing.T) {
		got := discardReasonText(artifacts.FailReasonInvalidAppManifest)
		assert.Contains(t, got, "scion-app.json")
	})
}

func TestArtifactPublishApp_PreflightFailsBeforeUpload(t *testing.T) {
	dir := writeTestAppBundle(t)

	t.Run("publishBundle 403 missing_scope skips upload and cites reissue command", func(t *testing.T) {
		t.Setenv("SCION_AGENT_SLUG", "ia-todo-agent")
		var uploads, finalizes int
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			switch {
			case r.Method == http.MethodPost && r.URL.Path == "/api/v1/artifacts":
				w.WriteHeader(http.StatusForbidden)
				_, _ = io.WriteString(w, `{"error":{"code":"missing_scope","message":"the credential does not carry the project:artifact:app:publish and project:artifact:app:respond scopes needed to publish interactive artifact apps","details":{"scope":"project:artifact:app:publish","scopes":["project:artifact:app:publish","project:artifact:app:respond"]}}}`)
			case r.Method == http.MethodPut:
				uploads++
				w.WriteHeader(http.StatusNoContent)
			case strings.HasSuffix(r.URL.Path, "/finalize"):
				finalizes++
				w.WriteHeader(http.StatusOK)
			default:
				http.Error(w, "unexpected route "+r.Method+" "+r.URL.Path, http.StatusNotFound)
			}
		}))
		defer srv.Close()

		c, err := hubclient.New(srv.URL)
		require.NoError(t, err)

		var out, errOut bytes.Buffer
		err = publishBundle(context.Background(), c.Artifacts(), &out, &errOut, srv.URL, dir, bundlePublishOptions{
			Title: "Todo",
			Key:   "todo-app",
			Scope: "proj-1",
			App:   true,
		})
		require.Error(t, err)
		assert.Zero(t, uploads, "must not upload files when CreateVersion preflight fails")
		assert.Zero(t, finalizes, "must not finalize when CreateVersion preflight fails")
		assert.Contains(t, err.Error(), "project:artifact:app:publish")
		assert.Contains(t, err.Error(), "project:artifact:app:respond")
		assert.Contains(t, err.Error(), "scion reset-auth ia-todo-agent --reissue-scopes")
		assert.NotContains(t, err.Error(), "You may not publish artifacts in this project")
	})

	t.Run("publishBundle 403 forbidden app mode gives accurate app hint", func(t *testing.T) {
		var uploads, finalizes int
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			switch {
			case r.Method == http.MethodPost && r.URL.Path == "/api/v1/artifacts":
				w.WriteHeader(http.StatusForbidden)
				_, _ = io.WriteString(w, `{"error":{"code":"forbidden","message":"app mode requires project:artifact:app:publish and project:artifact:app:respond scopes"}}`)
			case r.Method == http.MethodPut:
				uploads++
				w.WriteHeader(http.StatusNoContent)
			case strings.HasSuffix(r.URL.Path, "/finalize"):
				finalizes++
				w.WriteHeader(http.StatusOK)
			default:
				http.Error(w, "unexpected route "+r.Method+" "+r.URL.Path, http.StatusNotFound)
			}
		}))
		defer srv.Close()

		c, err := hubclient.New(srv.URL)
		require.NoError(t, err)

		var out, errOut bytes.Buffer
		err = publishBundle(context.Background(), c.Artifacts(), &out, &errOut, srv.URL, dir, bundlePublishOptions{
			Title: "Todo",
			Key:   "todo-app",
			Scope: "proj-1",
			App:   true,
		})
		require.Error(t, err)
		assert.Zero(t, uploads)
		assert.Zero(t, finalizes)
		assert.Contains(t, err.Error(), "project:artifact:app:publish")
		assert.Contains(t, err.Error(), "project:artifact:app:respond")
		assert.Contains(t, err.Error(), "scion whoami --full")
		assert.NotContains(t, err.Error(), "You may not publish artifacts in this project")
	})

	t.Run("publishVersionOf 403 missing_scope skips upload", func(t *testing.T) {
		var uploads, finalizes int
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			switch {
			case r.Method == http.MethodGet && r.URL.Path == "/api/v1/artifacts/"+testAppArtifactID:
				_, _ = io.WriteString(w, `{"artifact":{"id":"`+testAppArtifactID+`","scopeRef":"proj-1","currentSeq":1},"version":{"seq":1,"entry":"index.html","files":[]}}`)
			case r.Method == http.MethodPost && r.URL.Path == "/api/v1/artifacts/"+testAppArtifactID+"/versions":
				w.WriteHeader(http.StatusForbidden)
				_, _ = io.WriteString(w, `{"error":{"code":"missing_scope","message":"the credential does not carry the project:artifact:app:publish and project:artifact:app:respond scopes needed to publish interactive artifact apps","details":{"scope":"project:artifact:app:publish","scopes":["project:artifact:app:publish","project:artifact:app:respond"]}}}`)
			case r.Method == http.MethodPut:
				uploads++
				w.WriteHeader(http.StatusNoContent)
			case strings.HasSuffix(r.URL.Path, "/finalize"):
				finalizes++
				w.WriteHeader(http.StatusOK)
			default:
				http.Error(w, "unexpected route "+r.Method+" "+r.URL.Path, http.StatusNotFound)
			}
		}))
		defer srv.Close()

		c, err := hubclient.New(srv.URL)
		require.NoError(t, err)

		var out, errOut bytes.Buffer
		err = publishVersionOf(context.Background(), c.Artifacts(), &out, &errOut, srv.URL, dir, artifacts.FormatRef(testAppArtifactID, 0), bundlePublishOptions{
			Scope: "proj-1",
			App:   true,
		})
		require.Error(t, err)
		assert.Zero(t, uploads)
		assert.Zero(t, finalizes)
		assert.Contains(t, err.Error(), "project:artifact:app:publish")
		assert.Contains(t, err.Error(), "project:artifact:app:respond")
		assert.NotContains(t, err.Error(), "You may not publish artifacts in this project")
	})
}

func TestArtifactAppGet(t *testing.T) {
	t.Run("active request text output", func(t *testing.T) {
		svc := &stubAppArtifactService{
			getReqResp: &hubclient.ArtifactAppRequest{
				ID:       testAppRequestID,
				Seq:      1,
				Action:   "explainVariance",
				Input:    json.RawMessage(`{"quarter": "Q4"}`),
				State:    "sent",
				Revision: 2,
				Deadline: "2026-12-19T20:30:00Z",
			},
		}
		var out bytes.Buffer
		err := getArtifactAppRequest(context.Background(), svc, &out, "scion://artifact/"+testAppArtifactID, testAppRequestID, false)
		require.NoError(t, err)
		assert.Equal(t, testAppArtifactID, svc.gotArtifactID)
		assert.Equal(t, testAppRequestID, svc.gotRequestID)
		assert.Contains(t, out.String(), "ID:        "+testAppRequestID)
		assert.Contains(t, out.String(), "Artifact:  scion://artifact/"+testAppArtifactID+"@1")
		assert.Contains(t, out.String(), "State:     sent")
		assert.Contains(t, out.String(), "Action:    explainVariance")
		assert.Contains(t, out.String(), `Input:     {"quarter":"Q4"}`)
	})

	t.Run("active request json output", func(t *testing.T) {
		svc := &stubAppArtifactService{
			getReqResp: &hubclient.ArtifactAppRequest{
				ID:       testAppRequestID,
				Seq:      1,
				Action:   "explainVariance",
				Input:    json.RawMessage(`{"quarter":"Q4"}`),
				State:    "sent",
				Revision: 2,
				Deadline: "2026-12-19T20:30:00Z",
			},
		}
		var out bytes.Buffer
		err := getArtifactAppRequest(context.Background(), svc, &out, testAppArtifactID, testAppRequestID, true)
		require.NoError(t, err)
		var decoded hubclient.ArtifactAppRequest
		require.NoError(t, json.Unmarshal(out.Bytes(), &decoded))
		assert.Equal(t, testAppRequestID, decoded.ID)
		assert.Equal(t, "explainVariance", decoded.Action)
		assert.JSONEq(t, `{"quarter":"Q4"}`, string(decoded.Input))
	})

	t.Run("rejects versioned artifact ref", func(t *testing.T) {
		svc := &stubAppArtifactService{}
		var out bytes.Buffer
		err := getArtifactAppRequest(context.Background(), svc, &out, "scion://artifact/"+testAppArtifactID+"@1", testAppRequestID, false)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "@<seq>")
	})

	t.Run("surfaces non-2xx API error", func(t *testing.T) {
		svc := &stubAppArtifactService{
			getReqErr: &apiclient.APIError{StatusCode: http.StatusConflict, Code: "conflict", Message: "request is not in active delivery"},
		}
		var out bytes.Buffer
		err := getArtifactAppRequest(context.Background(), svc, &out, testAppArtifactID, testAppRequestID, false)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "conflict")
	})
}

func TestArtifactAppRespond(t *testing.T) {
	t.Run("stdin result JSON", func(t *testing.T) {
		svc := &stubAppArtifactService{
			respondResp: &hubclient.ArtifactAppRespondReceipt{
				ID:          testAppRequestID,
				Seq:         1,
				State:       "completed",
				Revision:    3,
				CompletedAt: "2026-12-19T20:26:00Z",
			},
		}
		in := strings.NewReader(`{"result":{"explanation":"Q4 actual (120 seats) exceeded plan (100 seats) by 20 seats."}}`)
		var out bytes.Buffer
		err := respondArtifactAppRequest(context.Background(), svc, in, &out, testAppArtifactID, testAppRequestID, "", false)
		require.NoError(t, err)
		require.NotNil(t, svc.gotRespondReq)
		assert.Empty(t, svc.gotRespondReq.Error)
		assert.JSONEq(t, `{"explanation":"Q4 actual (120 seats) exceeded plan (100 seats) by 20 seats."}`, string(svc.gotRespondReq.Result))
		assert.Contains(t, out.String(), "State:     completed")
	})

	t.Run("stdin cannot_answer JSON with json output", func(t *testing.T) {
		svc := &stubAppArtifactService{
			respondResp: &hubclient.ArtifactAppRespondReceipt{
				ID:       testAppRequestID,
				Seq:      1,
				State:    "failed",
				Revision: 3,
			},
		}
		in := strings.NewReader(`{"error":"cannot_answer"}`)
		var out bytes.Buffer
		err := respondArtifactAppRequest(context.Background(), svc, in, &out, testAppArtifactID, testAppRequestID, "", true)
		require.NoError(t, err)
		require.NotNil(t, svc.gotRespondReq)
		assert.Equal(t, "cannot_answer", svc.gotRespondReq.Error)
		assert.Empty(t, svc.gotRespondReq.Result)
		var decoded hubclient.ArtifactAppRespondReceipt
		require.NoError(t, json.Unmarshal(out.Bytes(), &decoded))
		assert.Equal(t, "failed", decoded.State)
	})

	t.Run("convenience --error flag without stdin", func(t *testing.T) {
		svc := &stubAppArtifactService{
			respondResp: &hubclient.ArtifactAppRespondReceipt{
				ID:       testAppRequestID,
				Seq:      1,
				State:    "failed",
				Revision: 3,
			},
		}
		var out bytes.Buffer
		err := respondArtifactAppRequest(context.Background(), svc, nil, &out, testAppArtifactID, testAppRequestID, "cannot_answer", false)
		require.NoError(t, err)
		require.NotNil(t, svc.gotRespondReq)
		assert.Equal(t, "cannot_answer", svc.gotRespondReq.Error)
	})

	t.Run("invalid payloads rejected before HTTP call", func(t *testing.T) {
		cases := []struct {
			name    string
			stdin   string
			errFlag string
			want    string
		}{
			{name: "empty stdin", stdin: "   \n", want: "response JSON required"},
			{name: "malformed json", stdin: "{not json", want: "invalid response JSON"},
			{name: "unknown field", stdin: `{"result":{},"extra":1}`, want: "invalid response JSON"},
			{name: "both result and error", stdin: `{"result":{},"error":"cannot_answer"}`, want: `exactly one of "result" or "error"`},
			{name: "neither result nor error", stdin: `{}`, want: `exactly one of "result" or "error"`},
			{name: "result is array", stdin: `{"result":[]}`, want: `"result" must be a JSON object`},
			{name: "result is null", stdin: `{"result":null}`, want: `"result" must be a JSON object`},
			{name: "unknown error code", stdin: `{"error":"other"}`, want: `"error" must be "cannot_answer"`},
			{name: "trailing garbage", stdin: `{"error":"cannot_answer"}{}`, want: "trailing data"},
			{name: "invalid --error flag", errFlag: "bad_code", want: `--error must be "cannot_answer"`},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				svc := &stubAppArtifactService{}
				var out bytes.Buffer
				err := respondArtifactAppRequest(context.Background(), svc, strings.NewReader(tc.stdin), &out, testAppArtifactID, testAppRequestID, tc.errFlag, false)
				require.Error(t, err)
				assert.Contains(t, err.Error(), tc.want)
				assert.Nil(t, svc.gotRespondReq)
			})
		}
	})

	t.Run("surfaces non-2xx API error", func(t *testing.T) {
		svc := &stubAppArtifactService{
			respondErr: &apiclient.APIError{StatusCode: http.StatusBadRequest, Code: "invalid_output", Message: "response result failed output schema validation"},
		}
		in := strings.NewReader(`{"result":{"wrong":"field"}}`)
		var out bytes.Buffer
		err := respondArtifactAppRequest(context.Background(), svc, in, &out, testAppArtifactID, testAppRequestID, "", false)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "invalid_output")
	})
}

func TestArtifactAppHandlerCLI(t *testing.T) {
	svc := &stubAppArtifactService{
		setHandlerResp: &hubclient.ArtifactAppHandler{
			Action: "toggle", ArgvDigest: "deadbeef", Workdir: "~", TimeoutS: 30, UpdatedAt: "2026-12-21T23:00:00Z",
		},
		listHandlersResp: &hubclient.ListAppHandlersResponse{
			Handlers: []hubclient.ArtifactAppHandler{{Action: "toggle", ArgvDigest: "deadbeef", Workdir: "~", TimeoutS: 30}},
		},
		deleteHandlerResp: &hubclient.DeleteAppHandlerResponse{Deleted: true, Action: "toggle"},
	}

	var out bytes.Buffer
	require.NoError(t, setArtifactAppHandler(context.Background(), svc, &out, "scion://artifact/"+testAppArtifactID, "toggle", []string{"/home/scion/todo.sh"}, "", 0, false))
	assert.Equal(t, testAppArtifactID, svc.gotArtifactID)
	assert.Equal(t, "~", svc.gotSetHandlerReq.Workdir)
	assert.Equal(t, 30, svc.gotSetHandlerReq.TimeoutS)
	assert.Contains(t, out.String(), "deadbeef")

	// Timeout > 60 rejected client-side.
	err := setArtifactAppHandler(context.Background(), svc, &out, testAppArtifactID, "toggle", []string{"/home/scion/todo.sh"}, "~", 61, false)
	require.Error(t, err)

	out.Reset()
	require.NoError(t, listArtifactAppHandlers(context.Background(), svc, &out, testAppArtifactID, false))
	assert.Contains(t, out.String(), "deadbeef")

	out.Reset()
	require.NoError(t, clearArtifactAppHandler(context.Background(), svc, &out, testAppArtifactID, "toggle", false))
	assert.Equal(t, "toggle", svc.gotDeleteAction)
	assert.Contains(t, out.String(), `Cleared handler for action "toggle"`)
}

func TestArtifactAppHandlerTestCLI(t *testing.T) {
	svc := &stubAppArtifactService{
		testHandlerResp: &hubclient.TestAppHandlerResponse{
			RequestID:  testAppRequestID,
			ArtifactID: testAppArtifactID,
			Seq:        2,
			Action:     "toggle",
			ArgvDigest: "deadbeef",
			State:      artifacts.AppRequestStateCompleted,
			Result:     json.RawMessage(`{"ok":true}`),
			DurationMS: 55,
		},
	}

	// Happy path (human output).
	var out bytes.Buffer
	require.NoError(t, testArtifactAppHandler(context.Background(), svc, nil, &out, testAppArtifactID, "toggle", `{"id":1}`, false))
	assert.Equal(t, testAppArtifactID, svc.gotArtifactID)
	require.NotNil(t, svc.gotTestHandlerReq)
	assert.Equal(t, "toggle", svc.gotTestHandlerReq.Action)
	assert.JSONEq(t, `{"id":1}`, string(svc.gotTestHandlerReq.Input))
	assert.Contains(t, out.String(), "State:      completed")
	assert.Contains(t, out.String(), `Result:     {"ok":true}`)

	// Happy path (--format json + stdin input via "-").
	out.Reset()
	require.NoError(t, testArtifactAppHandler(context.Background(), svc, strings.NewReader(`{"id":2}`), &out, testAppArtifactID, "toggle", "-", true))
	assert.JSONEq(t, `{"id":2}`, string(svc.gotTestHandlerReq.Input))
	var decoded hubclient.TestAppHandlerResponse
	require.NoError(t, json.Unmarshal(out.Bytes(), &decoded))
	assert.Equal(t, artifacts.AppRequestStateCompleted, decoded.State)

	// Failed handler returns non-nil error (non-zero exit) while still reporting error & detail.
	svc.testHandlerResp = &hubclient.TestAppHandlerResponse{
		RequestID:  testAppRequestID,
		ArtifactID: testAppArtifactID,
		Seq:        2,
		Action:     "toggle",
		ArgvDigest: "deadbeef",
		State:      artifacts.AppRequestStateFailed,
		Error:      "invalid_output",
		Detail:     `invalid app payload: unknown field "wrong"`,
		DurationMS: 33,
	}
	out.Reset()
	err := testArtifactAppHandler(context.Background(), svc, nil, &out, testAppArtifactID, "toggle", `{"id":1}`, false)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "invalid_output")
	assert.Contains(t, out.String(), "State:      failed")
	assert.Contains(t, out.String(), "Error:      invalid_output")
	assert.Contains(t, out.String(), `unknown field "wrong"`)

	// Client-side validation rejects non-object --input and missing --action.
	err = testArtifactAppHandler(context.Background(), svc, nil, &out, testAppArtifactID, "toggle", `[1,2]`, false)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "--input must be a valid JSON object")

	err = testArtifactAppHandler(context.Background(), svc, nil, &out, testAppArtifactID, "", `{}`, false)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "--action is required")
}

func TestArtifactAppModesAndWindowsGate(t *testing.T) {
	// Approved agentAllowed entries.
	assert.True(t, agentAllowed["artifact.app"])
	assert.True(t, agentAllowed["artifact.app.get"])
	assert.True(t, agentAllowed["artifact.app.respond"])
	assert.True(t, agentAllowed["artifact.app.handler"])
	assert.True(t, agentAllowed["artifact.app.handler.set"])
	assert.True(t, agentAllowed["artifact.app.handler.list"])
	assert.True(t, agentAllowed["artifact.app.handler.clear"])
	assert.True(t, agentAllowed["artifact.app.handler.test"])
	assert.True(t, agentAllowed["artifact.app.state"])
	assert.True(t, agentAllowed["artifact.app.state.get"])
	assert.True(t, agentAllowed["artifact.app.state.set"])

	// Approved windowsAllowed omission (container-only agent commands).
	assert.False(t, windowsAllowed["artifact.app"])
	assert.False(t, windowsAllowed["artifact.app.get"])
	assert.False(t, windowsAllowed["artifact.app.respond"])
	assert.False(t, windowsAllowed["artifact.app.handler"])
	assert.False(t, windowsAllowed["artifact.app.handler.set"])
	assert.False(t, windowsAllowed["artifact.app.handler.list"])
	assert.False(t, windowsAllowed["artifact.app.handler.clear"])
	assert.False(t, windowsAllowed["artifact.app.handler.test"])
	assert.False(t, windowsAllowed["artifact.app.state"])
	assert.False(t, windowsAllowed["artifact.app.state.get"])
	assert.False(t, windowsAllowed["artifact.app.state.set"])

	// Registered on rootCmd.
	for _, path := range [][]string{
		{"artifact", "app"},
		{"artifact", "app", "get"},
		{"artifact", "app", "respond"},
		{"artifact", "app", "handler"},
		{"artifact", "app", "handler", "set"},
		{"artifact", "app", "handler", "list"},
		{"artifact", "app", "handler", "clear"},
		{"artifact", "app", "handler", "test"},
		{"artifact", "app", "state"},
		{"artifact", "app", "state", "get"},
		{"artifact", "app", "state", "set"},
	} {
		cmd, _, err := rootCmd.Find(path)
		require.NoError(t, err, "path %v should be registered", path)
		assert.Equal(t, path[len(path)-1], cmd.Name())
	}

	// Available in both human and agent modes.
	for _, mode := range []CLIMode{ModeHuman, ModeAgent} {
		root := &cobra.Command{Use: "scion"}
		art := &cobra.Command{Use: "artifact", Long: artifactCmd.Long}
		app := &cobra.Command{Use: "app"}
		app.AddCommand(&cobra.Command{Use: "get"}, &cobra.Command{Use: "respond"})
		art.AddCommand(app)
		root.AddCommand(art)

		applyModeRestrictions(root, mode)
		names := collectCommandNames(root)
		assert.True(t, slices.Contains(names, "artifact.app"), "artifact.app in %s mode", mode)
		assert.True(t, slices.Contains(names, "artifact.app.get"), "artifact.app.get in %s mode", mode)
		assert.True(t, slices.Contains(names, "artifact.app.respond"), "artifact.app.respond in %s mode", mode)
		assert.True(t, containsLine(art.Long, "scion artifact app [get|respond]"))
	}

	// Refused by Windows platform gate.
	root := &cobra.Command{Use: "scion"}
	art := &cobra.Command{Use: "artifact", Long: artifactCmd.Long}
	app := &cobra.Command{Use: "app"}
	appGet := &cobra.Command{Use: "get"}
	appRespond := &cobra.Command{Use: "respond"}
	app.AddCommand(appGet, appRespond)
	art.AddCommand(app)
	root.AddCommand(art)

	applyPlatformRestrictions(root, "windows")
	assert.Error(t, windowsRefusal(app))
	assert.Error(t, windowsRefusal(appGet))
	assert.Error(t, windowsRefusal(appRespond))
	assert.True(t, app.Hidden)
	assert.True(t, appGet.Hidden)
	assert.True(t, appRespond.Hidden)
}

func TestArtifactAppStateCLI(t *testing.T) {
	t.Run("respond accepts optional state with result and rejects state with error", func(t *testing.T) {
		body, err := parseAppRespondBody(strings.NewReader(`{"result":{"ok":true},"state":{"done":true,"title":"Ship"}}`), "")
		require.NoError(t, err)
		assert.JSONEq(t, `{"ok":true}`, string(body.Result))
		assert.JSONEq(t, `{"done":true,"title":"Ship"}`, string(body.State))

		_, err = parseAppRespondBody(strings.NewReader(`{"error":"cannot_answer","state":{"done":true}}`), "")
		require.Error(t, err)
		assert.Contains(t, err.Error(), `"state" cannot be combined with "error"`)
	})

	t.Run("state get and set", func(t *testing.T) {
		svc := &stubAppArtifactService{
			stateResp: &hubclient.ArtifactAppState{
				Seq:       1,
				Scope:     "shared",
				State:     json.RawMessage(`{"done":true}`),
				Revision:  2,
				UpdatedAt: "2026-12-21T23:00:00Z",
			},
		}
		var out bytes.Buffer
		require.NoError(t, getArtifactAppState(context.Background(), svc, &out, testAppArtifactID, true))
		assert.Equal(t, testAppArtifactID, svc.gotArtifactID)
		assert.Contains(t, out.String(), `"revision": 2`)

		out.Reset()
		require.NoError(t, setArtifactAppState(context.Background(), svc, strings.NewReader(`{"done":false}`), &out, testAppArtifactID, false))
		assert.JSONEq(t, `{"done":false}`, string(svc.gotPutState))
		assert.Contains(t, out.String(), "Scope:     shared")
		assert.Contains(t, out.String(), "Revision:  2")

		// Reject non-object state stdin.
		err := setArtifactAppState(context.Background(), svc, strings.NewReader(`["not-an-object"]`), &out, testAppArtifactID, false)
		require.Error(t, err)
	})
}
