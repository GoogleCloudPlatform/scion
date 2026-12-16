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

package hub

import (
	"bufio"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/GoogleCloudPlatform/scion/pkg/artifacts"
	"github.com/GoogleCloudPlatform/scion/pkg/experiments"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
)

func TestHTMLDiscussionChangesStream_ScopedUATRecheck(t *testing.T) {
	srv, s := testServer(t)
	enableArtifactsForTest(t, srv)
	var active []experiments.Experiment
	for _, e := range srv.experimentRegistry().All() {
		if e.Name == experiments.ArtifactsHTMLReviews {
			e.Default = true
		}
		active = append(active, e)
	}
	reg, err := experiments.NewRegistry(active, nil)
	require.NoError(t, err)
	srv.experiments = reg
	require.True(t, srv.experimentEnabled(experiments.ArtifactsHTMLReviews))

	db, err := sql.Open("sqlite", "file:"+filepath.Join(t.TempDir(), "html-stream.db")+"?_pragma=busy_timeout(5000)")
	require.NoError(t, err)
	t.Cleanup(func() { _ = db.Close() })
	artStore := artifacts.NewStore(db, "sqlite")
	require.NoError(t, artStore.Init(context.Background()))
	srv.SetArtifactStore(artStore)

	srv.mu.RLock()
	coord := srv.artifactHTMLCoord
	srv.mu.RUnlock()
	require.NotNil(t, coord)
	coord.SetIntervals(25*time.Millisecond, 25*time.Millisecond)

	ctx := context.Background()
	proj := artifactProject(t, s, "html-stream-proj")
	_, ownerTok := artifactAgent(t, srv, s, proj.ID, "html-stream-owner", AgentRoleBaseline)

	userID := tid("html-stream-user")
	createTestUserWithProjectRole(t, s, userID, "html-stream-user@test.com", proj.ID, store.ProjectRoleMember)

	const htmlBody = `<html><body><section data-review-id="hero">Hero</section></body></html>`
	htmlSum := sha256.Sum256([]byte(htmlBody))
	manifestBytes, err := json.Marshal(artifacts.CreateVersionRequest{
		Key:   "html-stream-demo",
		Entry: "index.html",
		Files: []artifacts.ManifestFile{{
			Path:   "index.html",
			Size:   int64(len(htmlBody)),
			SHA256: hex.EncodeToString(htmlSum[:]),
		}},
	})
	require.NoError(t, err)
	rec := doRawAgentRequest(t, srv, http.MethodPost, "/api/v1/artifacts", manifestBytes, ownerTok)
	require.Equal(t, http.StatusCreated, rec.Code, rec.Body.String())
	var pend artifacts.PendingVersionResponse
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &pend))
	artID := pend.Artifact.ID
	require.Equal(t, http.StatusNoContent, doRawAgentRequest(t, srv, http.MethodPut, "/api/v1/artifacts/"+artID+"/versions/1/files/index.html", []byte(htmlBody), ownerTok).Code)
	require.Equal(t, http.StatusOK, doRawAgentRequest(t, srv, http.MethodPost, "/api/v1/artifacts/"+artID+"/versions/1/finalize", nil, ownerTok).Code)

	ts := httptest.NewServer(srv.Handler())
	t.Cleanup(ts.Close)

	mintUAT := func(t *testing.T, name string) (string, *store.UserAccessToken) {
		t.Helper()
		key, tok, mErr := srv.uatService.CreateTokenWithParams(
			rs4MintContext(userID),
			CreateTokenParams{
				UserID:   userID,
				Name:     name,
				Boundary: projectBoundary(proj.ID),
				Scopes:   []string{"artifact:read"},
			},
		)
		require.NoError(t, mErr)
		return key, tok
	}

	openStream := func(t *testing.T, reqCtx context.Context, bearer string) *http.Response {
		t.Helper()
		req, rErr := http.NewRequestWithContext(reqCtx, http.MethodGet, ts.URL+"/api/v1/artifacts/"+artID+"/html-discussion/changes?after=0", nil)
		require.NoError(t, rErr)
		req.Header.Set("Authorization", "Bearer "+bearer)
		resp, dErr := ts.Client().Do(req)
		require.NoError(t, dErr)
		require.Equal(t, http.StatusOK, resp.StatusCode)
		return resp
	}

	readUntilEvent := func(sc *bufio.Scanner, want string) string {
		for sc.Scan() {
			line := sc.Text()
			if strings.TrimSpace(line) == "event: "+want {
				return line
			}
		}
		return ""
	}

	t.Run("unrevoked UAT stays open and receives revision events", func(t *testing.T) {
		bearer, _ := mintUAT(t, "html-stream-ok")
		sctx, cancel := context.WithTimeout(ctx, 3*time.Second)
		defer cancel()

		resp := openStream(t, sctx, bearer)
		defer func() { _ = resp.Body.Close() }()
		sc := bufio.NewScanner(resp.Body)

		require.NotEmpty(t, readUntilEvent(sc, "init"), "expected init event")

		_, execErr := db.ExecContext(ctx,
			`INSERT INTO artifact_html_change (artifact_id, revision, updated_at) VALUES (?, ?, ?)
			 ON CONFLICT(artifact_id) DO UPDATE SET revision = excluded.revision, updated_at = excluded.updated_at`,
			artID, 5, time.Now().UTC().Format(time.RFC3339Nano),
		)
		require.NoError(t, execErr)
		coord.NotifyArtifact(artID)

		require.NotEmpty(t, readUntilEvent(sc, "revision"), "expected revision event on active UAT stream")
		cancel()
	})

	t.Run("revoked UAT receives revoked event and closes promptly", func(t *testing.T) {
		bearer, tok := mintUAT(t, "html-stream-revoke")
		sctx, cancel := context.WithTimeout(ctx, 3*time.Second)
		defer cancel()

		resp := openStream(t, sctx, bearer)
		defer func() { _ = resp.Body.Close() }()
		sc := bufio.NewScanner(resp.Body)

		require.NotEmpty(t, readUntilEvent(sc, "init"), "expected init event")
		require.NoError(t, s.RevokeUserAccessToken(ctx, tok.ID))
		require.NotEmpty(t, readUntilEvent(sc, "revoked"), "expected revoked event after UAT revocation")
		// Stream must close promptly after emitting revoked.
		for sc.Scan() {
		}
		require.NoError(t, sctx.Err(), "stream should close before test context timeout")
	})

	t.Run("suspended user receives revoked event and closes promptly", func(t *testing.T) {
		bearer, _ := mintUAT(t, "html-stream-suspend")
		sctx, cancel := context.WithTimeout(ctx, 3*time.Second)
		defer cancel()

		resp := openStream(t, sctx, bearer)
		defer func() { _ = resp.Body.Close() }()
		sc := bufio.NewScanner(resp.Body)

		require.NotEmpty(t, readUntilEvent(sc, "init"), "expected init event")
		u, gErr := s.GetUser(ctx, userID)
		require.NoError(t, gErr)
		u.Status = "suspended"
		require.NoError(t, s.UpdateUser(ctx, u))

		require.NotEmpty(t, readUntilEvent(sc, "revoked"), "expected revoked event after user suspension")
		for sc.Scan() {
		}
		require.NoError(t, sctx.Err(), "stream should close before test context timeout")
	})
}
