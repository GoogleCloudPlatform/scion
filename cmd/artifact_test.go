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
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/GoogleCloudPlatform/scion/pkg/config"
	"github.com/GoogleCloudPlatform/scion/pkg/hubclient"
	"github.com/spf13/cobra"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const testArtifactID = "5f1c2d3e-0000-4000-8000-000000000001"

// fakeArtifactHub serves a minimal artifact API holding one single-file
// artifact whose content is body.
func fakeArtifactHub(t *testing.T, body []byte, digest string) (*httptest.Server, *[]*http.Request) {
	t.Helper()
	var seen []*http.Request
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		seen = append(seen, r.Clone(context.Background()))
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/api/v1/artifacts":
			got, _ := io.ReadAll(r.Body)
			sum := sha256.Sum256(got)
			if r.Header.Get("X-Content-SHA256") != hex.EncodeToString(sum[:]) {
				t.Errorf("publish digest header %q does not match body", r.Header.Get("X-Content-SHA256"))
			}
			w.WriteHeader(http.StatusCreated)
			_ = json.NewEncoder(w).Encode(hubclient.ArtifactResponse{
				Artifact: hubclient.Artifact{ID: testArtifactID, ScopeRef: "proj-1", CurrentSeq: 1, Title: r.URL.Query().Get("title")},
				Version:  &hubclient.ArtifactVersion{Seq: 1, EntryPath: r.URL.Query().Get("name")},
			})
		case r.URL.Path == "/api/v1/artifacts/"+testArtifactID, r.URL.Path == "/api/v1/artifacts/"+testArtifactID+"/versions/1":
			_ = json.NewEncoder(w).Encode(hubclient.ArtifactResponse{
				Artifact: hubclient.Artifact{ID: testArtifactID, CurrentSeq: 1},
				Version: &hubclient.ArtifactVersion{Seq: 1, EntryPath: "design.md",
					Files: []hubclient.ArtifactFile{{Path: "design.md", SHA256: digest, Size: int64(len(body))}}},
			})
		case r.URL.Path == "/api/v1/artifacts/"+testArtifactID+"/files/design.md",
			r.URL.Path == "/api/v1/artifacts/"+testArtifactID+"/versions/1/files/design.md":
			w.Header().Set("Content-Type", "text/markdown")
			_, _ = w.Write(body)
		default:
			w.WriteHeader(http.StatusNotFound)
			_, _ = io.WriteString(w, `{"error":{"code":"not_found","message":"not found"}}`)
		}
	}))
	t.Cleanup(srv.Close)
	return srv, &seen
}

func sha256Hex(b []byte) string {
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}

func TestPublishArtifact(t *testing.T) {
	body := []byte("# Design\n")
	srv, seen := fakeArtifactHub(t, body, sha256Hex(body))
	c, err := hubclient.New(srv.URL)
	require.NoError(t, err)

	file := filepath.Join(t.TempDir(), "design.md")
	require.NoError(t, os.WriteFile(file, body, 0o644))
	var out bytes.Buffer
	require.NoError(t, publishArtifact(context.Background(), c.Artifacts(), &out, &out, "https://hub.example/", file, "My design", "proj-1"))

	assert.Equal(t, "scion://artifact/"+testArtifactID+"  (v1)\nhttps://hub.example/projects/proj-1/artifacts/"+testArtifactID+"\n", out.String())
	require.Len(t, *seen, 1)
	q := (*seen)[0].URL.Query()
	assert.Equal(t, "design.md", q.Get("name"))
	assert.Equal(t, "My design", q.Get("title"))
	assert.Equal(t, "proj-1", q.Get("scope"))

	err = publishArtifact(context.Background(), c.Artifacts(), &out, &out, "", t.TempDir(), "", "")
	assert.ErrorContains(t, err, "not a regular file")
}

func TestGetArtifact(t *testing.T) {
	body := []byte("# Design\n\nbody\n")
	srv, _ := fakeArtifactHub(t, body, sha256Hex(body))
	c, err := hubclient.New(srv.URL)
	require.NoError(t, err)
	ctx := context.Background()

	for _, ref := range []string{"scion://artifact/" + testArtifactID, testArtifactID, "scion://artifact/" + testArtifactID + "@1"} {
		var stdout, stderr bytes.Buffer
		require.NoError(t, getArtifact(ctx, c.Artifacts(), &stdout, &stderr, ref, "", false), ref)
		assert.Equal(t, string(body), stdout.String(), ref)
	}

	// --out to a file and to a directory.
	dir := t.TempDir()
	var stdout, stderr bytes.Buffer
	outFile := filepath.Join(dir, "copy.md")
	require.NoError(t, getArtifact(ctx, c.Artifacts(), &stdout, &stderr, testArtifactID, outFile, false))
	got, _ := os.ReadFile(outFile)
	assert.Equal(t, body, got)
	assert.Empty(t, stdout.String())
	require.NoError(t, getArtifact(ctx, c.Artifacts(), &stdout, &stderr, testArtifactID, dir, false))
	got, _ = os.ReadFile(filepath.Join(dir, "design.md"))
	assert.Equal(t, body, got)

	assert.Error(t, getArtifact(ctx, c.Artifacts(), &stdout, &stderr, "scion://artifact/nope", "", false))
	assert.Error(t, getArtifact(ctx, c.Artifacts(), &stdout, &stderr, "5f1c2d3e-0000-4000-8000-000000000002", "", false))
}

func TestGetArtifactDetectsCorruptionBeforeStdout(t *testing.T) {
	srv, _ := fakeArtifactHub(t, []byte("tampered"), sha256Hex([]byte("original")))
	c, err := hubclient.New(srv.URL)
	require.NoError(t, err)
	var stdout, stderr bytes.Buffer
	err = getArtifact(context.Background(), c.Artifacts(), &stdout, &stderr, testArtifactID, "", false)
	assert.ErrorContains(t, err, "sha256")
	assert.Empty(t, stdout.String(), "unverified bytes must not reach stdout")
}

func TestGetArtifactOutMode(t *testing.T) {
	body := []byte("# Design\n")
	srv, _ := fakeArtifactHub(t, body, sha256Hex(body))
	c, err := hubclient.New(srv.URL)
	require.NoError(t, err)
	out := filepath.Join(t.TempDir(), "d.md")
	var stdout, stderr bytes.Buffer
	require.NoError(t, getArtifact(context.Background(), c.Artifacts(), &stdout, &stderr, testArtifactID, out, false))
	st, err := os.Stat(out)
	require.NoError(t, err)
	assert.Equal(t, os.FileMode(0o644), st.Mode().Perm())
}

func TestArtifactPublishScope(t *testing.T) {
	settings := &config.Settings{ProjectID: "local-only", Hub: &config.HubClientConfig{ProjectID: "hub-proj"}}
	t.Setenv("SCION_AGENT_ID", "")
	assert.Equal(t, "hub-proj", artifactPublishScope(settings), "a user names the hub project")
	assert.Equal(t, "", artifactPublishScope(&config.Settings{ProjectID: "local-only"}), "never a local-only project id")
	assert.ErrorContains(t, checkArtifactPublishScope(&config.Settings{ProjectID: "local-only"}), "not linked to a hub project")
	assert.NoError(t, checkArtifactPublishScope(settings))
	t.Setenv("SCION_AGENT_ID", "agent-1")
	assert.Equal(t, "", artifactPublishScope(settings), "a hub agent names no scope; the hub uses its project")
	assert.NoError(t, checkArtifactPublishScope(&config.Settings{}), "an agent needs no linked project")
}

func TestGetArtifactDetectsCorruption(t *testing.T) {
	srv, _ := fakeArtifactHub(t, []byte("tampered"), sha256Hex([]byte("original")))
	c, err := hubclient.New(srv.URL)
	require.NoError(t, err)
	out := filepath.Join(t.TempDir(), "x.md")
	var stdout, stderr bytes.Buffer
	err = getArtifact(context.Background(), c.Artifacts(), &stdout, &stderr, testArtifactID, out, false)
	assert.ErrorContains(t, err, "sha256")
	_, statErr := os.Stat(out)
	assert.True(t, os.IsNotExist(statErr), "a corrupt download must not be written to --out")
}

// TestAgentModeArtifactVerbs pins the D15 mode decision for the P1 verbs:
// artifact, artifact.publish and artifact.get are agent-callable.
func TestAgentModeArtifactVerbs(t *testing.T) {
	for _, key := range []string{"artifact", "artifact.publish", "artifact.get"} {
		assert.True(t, agentAllowed[key], "agentAllowed should contain %s", key)
		assert.NotNil(t, resolveCommandPath(rootCmd, key), "%s must resolve to a real command", key)
	}
	t.Setenv("SCION_CLI_MODE", "agent")
	root := &cobra.Command{Use: "scion"}
	real := resolveCommandPath(rootCmd, "artifact")
	require.NotNil(t, real)
	root.AddCommand(cloneCommandShape(real))
	applyModeRestrictions(root, resolveMode())
	names := collectCommandNames(root)
	// app (get/respond), build-pack (list/get), list, view, comments,
	// drafts (list/pull/rm), request-review, review-requests and transfer
	// are agent-allowed verbs (ptone/scion#4572, ptone/scion#4579,
	// ptone/scion#7115, ptone/scion#8473, ptone/scion#9307,
	// ptone/scion#5548, ptone/scion#12159, ptone/scion#12576,
	// ptone/scion#13238); share, grants and delete are not.
	assert.Equal(t, []string{"artifact", "artifact.app", "artifact.app.get", "artifact.app.handler", "artifact.app.handler.clear", "artifact.app.handler.list", "artifact.app.handler.set", "artifact.app.handler.test", "artifact.app.respond", "artifact.app.state", "artifact.app.state.get", "artifact.app.state.set", "artifact.build-pack", "artifact.build-pack.get", "artifact.build-pack.list", "artifact.comments", "artifact.drafts", "artifact.drafts.list", "artifact.drafts.pull", "artifact.drafts.rm", "artifact.get", "artifact.list", "artifact.publish", "artifact.request-review", "artifact.review-requests", "artifact.transfer", "artifact.versions", "artifact.view"}, names)
	assert.False(t, strings.Contains(strings.Join(names, ","), "share"))
	assert.False(t, strings.Contains(strings.Join(names, ","), "grants"))
}

func TestArtifactErrorHints(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.Method == http.MethodPost {
			w.WriteHeader(http.StatusForbidden)
			_, _ = io.WriteString(w, `{"error":{"code":"forbidden","message":"not allowed"}}`)
			return
		}
		w.WriteHeader(http.StatusNotFound)
		_, _ = io.WriteString(w, `{"error":{"code":"not_found","message":"not found"}}`)
	}))
	t.Cleanup(srv.Close)
	c, err := hubclient.New(srv.URL)
	require.NoError(t, err)
	var stdout, stderr bytes.Buffer
	err = getArtifact(context.Background(), c.Artifacts(), &stdout, &stderr, testArtifactID, "", false)
	assert.ErrorContains(t, err, "project:artifact:read")

	file := filepath.Join(t.TempDir(), "a.md")
	require.NoError(t, os.WriteFile(file, []byte("a"), 0o644))
	err = publishArtifact(context.Background(), c.Artifacts(), &stdout, &stdout, "", file, "", "")
	assert.ErrorContains(t, err, "You may not publish artifacts in this project")
	assert.NotContains(t, err.Error(), "scope", "a plain 403 is a policy refusal; a missing scope has its own answer")

	unauthorized := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusUnauthorized)
		_, _ = io.WriteString(w, `{"error":{"code":"unauthorized","message":"authentication required"}}`)
	}))
	t.Cleanup(unauthorized.Close)
	c401, err := hubclient.New(unauthorized.URL)
	require.NoError(t, err)
	err = publishArtifact(context.Background(), c401.Artifacts(), &stdout, &stdout, "", file, "", "")
	assert.ErrorContains(t, err, "invalid or expired")
	assert.NotContains(t, err.Error(), "scope", "a 401 on publish is about the credential, not a scope")
	err = getArtifact(context.Background(), c401.Artifacts(), &stdout, &stderr, testArtifactID, "", false)
	assert.ErrorContains(t, err, "invalid or expired")
	assert.NotContains(t, err.Error(), "project:artifact:read", "a 401 on get is about the credential, not the read scope")

	missing := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusForbidden)
		_, _ = io.WriteString(w, `{"error":{"code":"missing_scope","message":"m","details":{"scope":"project:artifact:read"}}}`)
	}))
	t.Cleanup(missing.Close)
	c403, err := hubclient.New(missing.URL)
	require.NoError(t, err)
	err = publishArtifact(context.Background(), c403.Artifacts(), &stdout, &stdout, "", file, "", "")
	assert.ErrorContains(t, err, "does not carry the project:artifact:read scope")
	assert.ErrorContains(t, err, "scion reset-auth")
	assert.NotContains(t, err.Error(), "Recreate the agent", "recreating from the same parent gives the same scopes")
	assert.NotContains(t, err.Error(), "may not publish artifacts in this project", "missing_scope has its own hint")

	// Route-level 404 from an older hub with artifacts disabled answers
	// "route not found", distinct from a missing-artifact 404 ("not found").
	// Both read and publish must lead with the disabled hint rather than listing
	// missing-artifact causes or scopes first (ptone/scion#4902).
	routeOff := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusNotFound)
		_, _ = io.WriteString(w, `{"error":{"code":"not_found","message":"route not found"}}`)
	}))
	t.Cleanup(routeOff.Close)
	cOff, err := hubclient.New(routeOff.URL)
	require.NoError(t, err)

	err = getArtifact(context.Background(), cOff.Artifacts(), &stdout, &stderr, testArtifactID, "", false)
	require.Error(t, err)
	assert.ErrorContains(t, err, "\nArtifacts are disabled on this hub.")
	assert.NotContains(t, err.Error(), "project:artifact:read", "route-level 404 must not send readers chasing scopes")
	assert.NotContains(t, err.Error(), "does not exist", "route-level 404 must not claim the artifact is missing")

	err = publishArtifact(context.Background(), cOff.Artifacts(), &stdout, &stdout, "", file, "", "")
	require.Error(t, err)
	assert.ErrorContains(t, err, "\nArtifacts are disabled on this hub.")
}

// TestMissingScopeHint: the missing_scope hint names every scope the hub
// reported, falls back to the single scope an older hub sends, points to a
// scope re-issue by a hub super-admin rather than recreating the agent, and
// names the agent when it runs in one (ptone/scion#4571).
func TestMissingScopeHint(t *testing.T) {
	t.Setenv("SCION_AGENT_SLUG", "worker-1")
	both := missingScopeHint(map[string]any{
		"scope":  "project:artifact:read",
		"scopes": []any{"project:artifact:read", "project:artifact:write"},
	})
	assert.Contains(t, both, "the project:artifact:read and project:artifact:write scopes")
	assert.Contains(t, both, "scope ceiling of the agent's creator")
	assert.Contains(t, both, "same parent gives it the same scopes")
	assert.Contains(t, both, "hub super-admin")
	assert.Contains(t, both, "scion reset-auth worker-1 --reissue-scopes")
	assert.NotContains(t, both, "experiment", "the feature-off case has its own 404 hint")

	older := missingScopeHint(map[string]any{"scope": "project:artifact:write"})
	assert.Contains(t, older, "the project:artifact:write scope.")

	nonArtifact := missingScopeHint(map[string]any{
		"scope":  "project:template:write",
		"scopes": []any{"project:template:write"},
	})
	assert.Contains(t, nonArtifact, "the project:template:write scope.")
	assert.NotContains(t, strings.ToLower(nonArtifact), "artifact", "missingScopeHint must stay generic across scopes")

	assert.Contains(t, missingScopeHint(nil), "a required scope")

	t.Setenv("SCION_AGENT_SLUG", "")
	assert.Contains(t, missingScopeHint(nil), "scion reset-auth <agent> --reissue-scopes")
}

func TestShouldEmitHTMLReviewHint(t *testing.T) {
	tests := []struct {
		name  string
		entry string
		paths []string
		isApp bool
		want  bool
	}{
		{
			name:  "single plain html file",
			entry: "architecture.html",
			paths: []string{"architecture.html"},
			want:  true,
		},
		{
			name:  "single plain htm file uppercase",
			entry: "REPORT.HTM",
			paths: []string{"REPORT.HTM"},
			want:  true,
		},
		{
			name:  "plain html bundle without helpers",
			entry: "index.html",
			paths: []string{"index.html", "css/site.css"},
			want:  true,
		},
		{
			name:  "bundle with non-html entry and html content",
			entry: "README.md",
			paths: []string{"README.md", "demo/index.html"},
			want:  true,
		},
		{
			name:  "html bundle with root review helper",
			entry: "index.html",
			paths: []string{"index.html", "scion-review-helper.js"},
			want:  false,
		},
		{
			name:  "html bundle with nested review helper",
			entry: "index.html",
			paths: []string{"index.html", "assets/scion-review-helper.js"},
			want:  false,
		},
		{
			name:  "html bundle with root app helper",
			entry: "index.html",
			paths: []string{"index.html", "scion-app-helper.js"},
			want:  false,
		},
		{
			name:  "html bundle with nested app helper",
			entry: "index.html",
			paths: []string{"index.html", "js/scion-app-helper.js"},
			want:  false,
		},
		{
			name:  "app mode html bundle suppressed",
			entry: "index.html",
			paths: []string{"index.html", "scion-app.json"},
			isApp: true,
			want:  false,
		},
		{
			name:  "non-html single file suppressed",
			entry: "design.md",
			paths: []string{"design.md"},
			want:  false,
		},
		{
			name:  "non-html bundle suppressed",
			entry: "README.md",
			paths: []string{"README.md", "img/chart.png"},
			want:  false,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, tc.want, shouldEmitHTMLReviewHint(tc.entry, tc.paths, tc.isApp))
		})
	}
}

// fakeBundlePublishHub serves the single-file and two-step bundle publish
// endpoints used to test CLI publish hints without SQLite.
func fakeBundlePublishHub(t *testing.T) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/api/v1/artifacts":
			w.WriteHeader(http.StatusCreated)
			_ = json.NewEncoder(w).Encode(hubclient.ArtifactResponse{
				Artifact: hubclient.Artifact{ID: testArtifactID, ScopeRef: "proj-1", CurrentSeq: 1, Title: r.URL.Query().Get("title")},
				Version:  &hubclient.ArtifactVersion{Seq: 1, EntryPath: r.URL.Query().Get("name")},
			})
		case r.Method == http.MethodPost && r.URL.Path == "/api/v1/artifacts/versions":
			var req hubclient.CreateVersionRequest
			_ = json.NewDecoder(r.Body).Decode(&req)
			w.WriteHeader(http.StatusCreated)
			_ = json.NewEncoder(w).Encode(map[string]any{
				"artifact": hubclient.Artifact{ID: testArtifactID, ScopeRef: "proj-1", CurrentSeq: 0, Title: req.Title},
				"version":  hubclient.ArtifactVersion{Seq: 1, EntryPath: req.Entry},
				"upload":   map[string]any{"required": []string{}},
			})
		case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/finalize"):
			_ = json.NewEncoder(w).Encode(hubclient.ArtifactResponse{
				Artifact: hubclient.Artifact{ID: testArtifactID, ScopeRef: "proj-1", CurrentSeq: 1},
				Version:  &hubclient.ArtifactVersion{Seq: 1},
			})
		default:
			w.WriteHeader(http.StatusNotFound)
			_, _ = io.WriteString(w, `{"error":{"code":"not_found","message":"not found"}}`)
		}
	}))
	t.Cleanup(srv.Close)
	return srv
}

func TestPublishHTMLReviewHint(t *testing.T) {
	srv := fakeBundlePublishHub(t)
	c, err := hubclient.New(srv.URL)
	require.NoError(t, err)
	ctx := context.Background()

	t.Run("plain single html file emits hint to stderr only", func(t *testing.T) {
		file := filepath.Join(t.TempDir(), "live-architecture.html")
		require.NoError(t, os.WriteFile(file, []byte("<!doctype html><h1>Arch</h1>"), 0o644))

		var stdout, stderr bytes.Buffer
		require.NoError(t, publishArtifact(ctx, c.Artifacts(), &stdout, &stderr, "https://hub.example", file, "Arch", "proj-1"))

		assert.Equal(t, "scion://artifact/"+testArtifactID+"  (v1)\nhttps://hub.example/projects/proj-1/artifacts/"+testArtifactID+"\n", stdout.String())
		assert.NotContains(t, stdout.String(), "scion-review-helper.js")
		assert.Contains(t, stderr.String(), "note: ")
		assert.Contains(t, stderr.String(), "scion-review-helper.js")
		assert.Contains(t, stderr.String(), "html-review/")
		assert.Contains(t, stderr.String(), "scion artifact build-pack list")
	})

	t.Run("plain html with --format json keeps stdout clean of hint", func(t *testing.T) {
		prevFormat := outputFormat
		prevTitle, prevKey, prevNote, prevEntry := artifactPublishTitle, artifactPublishKey, artifactPublishNote, artifactPublishEntry
		prevReview, prevOf, prevExpires, prevApp := artifactPublishReview, artifactPublishOf, artifactPublishExpiresIn, artifactPublishApp
		t.Cleanup(func() {
			outputFormat = prevFormat
			artifactPublishTitle, artifactPublishKey, artifactPublishNote, artifactPublishEntry = prevTitle, prevKey, prevNote, prevEntry
			artifactPublishReview, artifactPublishOf, artifactPublishExpiresIn, artifactPublishApp = prevReview, prevOf, prevExpires, prevApp
		})
		outputFormat = "json"
		artifactPublishTitle, artifactPublishKey, artifactPublishNote, artifactPublishEntry = "", "", "", ""
		artifactPublishReview, artifactPublishOf, artifactPublishExpiresIn, artifactPublishApp = "", "", "", false

		file := filepath.Join(t.TempDir(), "page.html")
		require.NoError(t, os.WriteFile(file, []byte("<!doctype html><p>hi</p>"), 0o644))

		var stdout, stderr bytes.Buffer
		cmd := &cobra.Command{}
		cmd.SetContext(ctx)
		cmd.SetOut(&stdout)
		cmd.SetErr(&stderr)
		settings := &config.Settings{Hub: &config.HubClientConfig{ProjectID: "proj-1"}}
		t.Setenv("SCION_AGENT_ID", "")

		require.NoError(t, publishArtifactCmd(cmd, settings, c, "https://hub.example", file))
		assert.NotContains(t, stdout.String(), "note:")
		assert.NotContains(t, stdout.String(), "scion-review-helper.js")
		assert.Contains(t, stderr.String(), "note: ")
		assert.Contains(t, stderr.String(), "html-review/")
		assert.Contains(t, stderr.String(), "scion artifact build-pack list")
	})

	t.Run("non-html single file suppresses hint", func(t *testing.T) {
		file := filepath.Join(t.TempDir(), "design.md")
		require.NoError(t, os.WriteFile(file, []byte("# Design\n"), 0o644))

		var stdout, stderr bytes.Buffer
		require.NoError(t, publishArtifact(ctx, c.Artifacts(), &stdout, &stderr, "https://hub.example", file, "Design", "proj-1"))
		assert.Empty(t, stderr.String())
	})

	t.Run("plain html bundle emits hint", func(t *testing.T) {
		dir := t.TempDir()
		require.NoError(t, os.WriteFile(filepath.Join(dir, "index.html"), []byte("<!doctype html><p>plain</p>"), 0o644))

		var stdout, stderr bytes.Buffer
		require.NoError(t, publishBundle(ctx, c.Artifacts(), &stdout, &stderr, "https://hub.example", dir, bundlePublishOptions{Scope: "proj-1"}))
		assert.NotContains(t, stdout.String(), "scion-review-helper.js")
		assert.Contains(t, stderr.String(), "note: ")
		assert.Contains(t, stderr.String(), "html-review/")
		assert.Contains(t, stderr.String(), "scion artifact build-pack list")
	})

	t.Run("html bundle with scion-review-helper.js suppresses hint", func(t *testing.T) {
		dir := t.TempDir()
		require.NoError(t, os.WriteFile(filepath.Join(dir, "index.html"), []byte("<!doctype html><script src=\"./scion-review-helper.js\"></script>"), 0o644))
		require.NoError(t, os.WriteFile(filepath.Join(dir, "scion-review-helper.js"), []byte("// review helper"), 0o644))

		var stdout, stderr bytes.Buffer
		require.NoError(t, publishBundle(ctx, c.Artifacts(), &stdout, &stderr, "https://hub.example", dir, bundlePublishOptions{Scope: "proj-1"}))
		assert.Empty(t, stderr.String())
	})

	t.Run("html bundle with scion-app-helper.js suppresses hint", func(t *testing.T) {
		dir := t.TempDir()
		require.NoError(t, os.WriteFile(filepath.Join(dir, "index.html"), []byte("<!doctype html><script src=\"./scion-app-helper.js\"></script>"), 0o644))
		require.NoError(t, os.WriteFile(filepath.Join(dir, "scion-app-helper.js"), []byte("// app helper"), 0o644))

		var stdout, stderr bytes.Buffer
		require.NoError(t, publishBundle(ctx, c.Artifacts(), &stdout, &stderr, "https://hub.example", dir, bundlePublishOptions{Scope: "proj-1"}))
		assert.Empty(t, stderr.String())
	})

	t.Run("app mode html bundle suppresses hint", func(t *testing.T) {
		dir := t.TempDir()
		require.NoError(t, os.WriteFile(filepath.Join(dir, "index.html"), []byte("<!doctype html><p>app</p>"), 0o644))
		manifest := `{"schemaVersion":1,"entry":"index.html","actions":[{"name":"ping","label":"Ping","mode":"typed","input":{},"output":{"ok":{"type":"boolean"}}}]}`
		require.NoError(t, os.WriteFile(filepath.Join(dir, "scion-app.json"), []byte(manifest), 0o644))

		var stdout, stderr bytes.Buffer
		require.NoError(t, publishBundle(ctx, c.Artifacts(), &stdout, &stderr, "https://hub.example", dir, bundlePublishOptions{Scope: "proj-1", App: true}))
		assert.Empty(t, stderr.String())
	})

	t.Run("non-html bundle suppresses hint", func(t *testing.T) {
		dir := t.TempDir()
		require.NoError(t, os.WriteFile(filepath.Join(dir, "README.md"), []byte("# Hello\n"), 0o644))
		require.NoError(t, os.WriteFile(filepath.Join(dir, "notes.txt"), []byte("notes"), 0o644))

		var stdout, stderr bytes.Buffer
		require.NoError(t, publishBundle(ctx, c.Artifacts(), &stdout, &stderr, "https://hub.example", dir, bundlePublishOptions{Scope: "proj-1"}))
		assert.Empty(t, stderr.String())
	})

	t.Run("publish help mentions html review instrumentation and build packs", func(t *testing.T) {
		assert.Contains(t, artifactPublishCmd.Long, "scion-review-helper.js")
		assert.Contains(t, artifactPublishCmd.Long, "scion-review.json")
		assert.Contains(t, artifactPublishCmd.Long, "scion artifact build-pack list")
	})
}
