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

func TestHTMLDiscussionRoutes_ScopedUATAuthorization(t *testing.T) {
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

	db, err := sql.Open("sqlite", "file:"+filepath.Join(t.TempDir(), "html-uat-routes.db")+"?_pragma=busy_timeout(5000)")
	require.NoError(t, err)
	t.Cleanup(func() { _ = db.Close() })
	artStore := artifacts.NewStore(db, "sqlite")
	require.NoError(t, artStore.Init(context.Background()))
	srv.SetArtifactStore(artStore)

	ctx := context.Background()
	proj1 := artifactProject(t, s, "html-uat-p1")
	proj2 := artifactProject(t, s, "html-uat-p2")
	_, ownerTok := artifactAgent(t, srv, s, proj1.ID, "html-uat-owner", AgentRoleBaseline)

	userID := tid("html-uat-user")
	createTestUserWithProjectRole(t, s, userID, "html-uat-user@test.com", proj1.ID, store.ProjectRoleMember)
	rd, err := s.GetRoleDefinitionByName(ctx, store.ProjectRoleMember, store.RoleScopeProject)
	require.NoError(t, err)
	_, err = s.CreateRoleBinding(ctx, &store.RoleBinding{
		RoleDefinitionID: rd.ID,
		PrincipalType:    store.RoleBindingPrincipalUser,
		PrincipalID:      userID,
		ScopeType:        store.RoleScopeProject,
		ScopeID:          proj2.ID,
		CreatedBy:        userID,
	})
	require.NoError(t, err)

	const htmlBody = `<html><body><section data-review-id="hero">Hero</section></body></html>`
	const idxBody = `{"schemaVersion":1,"targets":[{"tag":"hero","file":"index.html","label":"Hero"}]}`
	htmlSum := sha256.Sum256([]byte(htmlBody))
	idxSum := sha256.Sum256([]byte(idxBody))
	manifestBytes, err := json.Marshal(artifacts.CreateVersionRequest{
		Key:   "html-uat-demo",
		Entry: "index.html",
		Files: []artifacts.ManifestFile{
			{Path: "index.html", Size: int64(len(htmlBody)), SHA256: hex.EncodeToString(htmlSum[:])},
			{Path: artifacts.HTMLReviewIndexFile, Size: int64(len(idxBody)), SHA256: hex.EncodeToString(idxSum[:])},
		},
	})
	require.NoError(t, err)
	rec := doRawAgentRequest(t, srv, http.MethodPost, "/api/v1/artifacts", manifestBytes, ownerTok)
	require.Equal(t, http.StatusCreated, rec.Code, rec.Body.String())
	var pend artifacts.PendingVersionResponse
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &pend))
	artID := pend.Artifact.ID
	require.Equal(t, http.StatusNoContent, doRawAgentRequest(t, srv, http.MethodPut, "/api/v1/artifacts/"+artID+"/versions/1/files/index.html", []byte(htmlBody), ownerTok).Code)
	require.Equal(t, http.StatusNoContent, doRawAgentRequest(t, srv, http.MethodPut, "/api/v1/artifacts/"+artID+"/versions/1/files/"+artifacts.HTMLReviewIndexFile, []byte(idxBody), ownerTok).Code)
	require.Equal(t, http.StatusOK, doRawAgentRequest(t, srv, http.MethodPost, "/api/v1/artifacts/"+artID+"/versions/1/finalize", nil, ownerTok).Code)

	_, err = db.ExecContext(ctx,
		`INSERT INTO artifact_grant (id, artifact_id, subject_kind, subject_ref, permission, created_at) VALUES (?, ?, ?, ?, ?, ?)`,
		"g-html-uat", artID, artifacts.SubjectPrincipal, artifacts.PrincipalRef(artifacts.PrincipalKindUser, userID), artifacts.GrantReview, time.Now().UTC().Format(time.RFC3339Nano),
	)
	require.NoError(t, err)

	mintUAT := func(name string, b TokenBoundary, scopes ...string) string {
		key, _, mErr := srv.uatService.CreateTokenWithParams(rs4MintContext(userID), CreateTokenParams{
			UserID: userID, Name: name, Boundary: b, Scopes: scopes,
		})
		require.NoError(t, mErr)
		return key
	}

	readTok := mintUAT("html-uat-read", projectBoundary(proj1.ID), "artifact:read")
	writeTok := mintUAT("html-uat-write", projectBoundary(proj1.ID), "artifact:read", "artifact:create")
	wrongProjTok := mintUAT("html-uat-other", projectBoundary(proj2.ID), "artifact:read", "artifact:create")

	doUAT := func(method, path, body, tok string) *httptest.ResponseRecorder {
		var rdr *strings.Reader
		if body != "" {
			rdr = strings.NewReader(body)
		} else {
			rdr = strings.NewReader("")
		}
		req := httptest.NewRequest(method, path, rdr)
		req.Header.Set("Authorization", "Bearer "+tok)
		if body != "" {
			req.Header.Set("Content-Type", "application/json")
		}
		rr := httptest.NewRecorder()
		srv.Handler().ServeHTTP(rr, req)
		return rr
	}

	// Wrong-project boundary gets 404 on read and write routes.
	require.Equal(t, http.StatusNotFound, doUAT(http.MethodGet, "/api/v1/artifacts/"+artID+"/html-discussion", "", wrongProjTok).Code)
	require.Equal(t, http.StatusNotFound, doUAT(http.MethodPost, "/api/v1/artifacts/"+artID+"/html-discussion/pending", `{}`, wrongProjTok).Code)

	// Read-only UAT can read discussion and presence roster, gets 403 on pending write
	// and 403 browser_session_required on presence PUT/DELETE (SEC-6).
	require.Equal(t, http.StatusOK, doUAT(http.MethodGet, "/api/v1/artifacts/"+artID+"/html-discussion", "", readTok).Code)
	require.Equal(t, http.StatusOK, doUAT(http.MethodGet, "/api/v1/artifacts/"+artID+"/html-discussion/presence", "", readTok).Code)
	require.Equal(t, http.StatusForbidden, doUAT(http.MethodPut, "/api/v1/artifacts/"+artID+"/html-discussion/presence/abcdefghijklmnopqrstuv01", `{"viewedSeq":1}`, readTok).Code)
	require.Equal(t, http.StatusForbidden, doUAT(http.MethodDelete, "/api/v1/artifacts/"+artID+"/html-discussion/presence/abcdefghijklmnopqrstuv01", "", readTok).Code)
	require.Equal(t, http.StatusForbidden, doRawAgentRequest(t, srv, http.MethodPut, "/api/v1/artifacts/"+artID+"/html-discussion/presence/abcdefghijklmnopqrstuv01", []byte(`{"viewedSeq":1}`), ownerTok).Code)
	require.Equal(t, http.StatusForbidden, doUAT(http.MethodPost, "/api/v1/artifacts/"+artID+"/html-discussion/pending",
		`{"operationId":"00000000-0000-4000-8000-000000000001","viewedSeq":1,"anchor":{"kind":"element","file":"index.html","tag":"hero"},"body":"hi"}`, readTok).Code)

	// Read+create UAT can create, list, update, submit, and read back threads/comments.
	pRec := doUAT(http.MethodPost, "/api/v1/artifacts/"+artID+"/html-discussion/pending",
		`{"operationId":"00000000-0000-4000-8000-000000000002","viewedSeq":1,"anchor":{"kind":"element","file":"index.html","tag":"hero"},"body":"hello from UAT"}`, writeTok)
	require.Equal(t, http.StatusCreated, pRec.Code, pRec.Body.String())
	var created struct {
		ID string `json:"id"`
	}
	require.NoError(t, json.Unmarshal(pRec.Body.Bytes(), &created))
	require.NotEmpty(t, created.ID)

	require.Equal(t, http.StatusOK, doUAT(http.MethodGet, "/api/v1/artifacts/"+artID+"/html-discussion/pending", "", writeTok).Code)
	require.Equal(t, http.StatusOK, doUAT(http.MethodPut, "/api/v1/artifacts/"+artID+"/html-discussion/pending/"+created.ID,
		`{"expectedRev":1,"body":"edited from UAT"}`, writeTok).Code)

	subRec := doUAT(http.MethodPost, "/api/v1/artifacts/"+artID+"/html-discussion/submit",
		`{"operationId":"00000000-0000-4000-8000-000000000003","viewedSeq":1,"expectedCurrentSeq":1,"items":[{"id":"`+created.ID+`","expectedRev":2}]}`, writeTok)
	require.Equal(t, http.StatusOK, subRec.Code, subRec.Body.String())
	var subResp struct {
		ThreadIDs  []string `json:"threadIds"`
		CommentIDs []string `json:"commentIds"`
	}
	require.NoError(t, json.Unmarshal(subRec.Body.Bytes(), &subResp))
	require.Len(t, subResp.ThreadIDs, 1)
	require.Len(t, subResp.CommentIDs, 1)

	require.Equal(t, http.StatusOK, doUAT(http.MethodGet, "/api/v1/artifacts/"+artID+"/html-discussion/threads/"+subResp.ThreadIDs[0], "", readTok).Code)
	require.Equal(t, http.StatusOK, doUAT(http.MethodGet, "/api/v1/artifacts/"+artID+"/html-discussion/comments?ids="+subResp.CommentIDs[0], "", readTok).Code)

	p2Rec := doUAT(http.MethodPost, "/api/v1/artifacts/"+artID+"/html-discussion/pending",
		`{"operationId":"00000000-0000-4000-8000-000000000004","viewedSeq":1,"anchor":{"kind":"element","file":"index.html","tag":"hero"},"body":"discard me"}`, writeTok)
	require.Equal(t, http.StatusCreated, p2Rec.Code, p2Rec.Body.String())
	var created2 struct {
		ID string `json:"id"`
	}
	require.NoError(t, json.Unmarshal(p2Rec.Body.Bytes(), &created2))
	require.Equal(t, http.StatusNoContent, doUAT(http.MethodPost, "/api/v1/artifacts/"+artID+"/html-discussion/pending/discard",
		`{"items":[{"id":"`+created2.ID+`","expectedRev":1}]}`, writeTok).Code)

	// User UAT cannot associate a durable tag (restricted to the publishing agent principal -> 403).
	require.Equal(t, http.StatusForbidden, doUAT(http.MethodPut, "/api/v1/artifacts/"+artID+"/html-discussion/threads/"+subResp.ThreadIDs[0]+"/tag",
		`{"targetSeq":1,"file":"index.html","tag":"hero","expectedRev":1}`, writeTok).Code)
	require.Equal(t, http.StatusNotFound, doUAT(http.MethodPut, "/api/v1/artifacts/"+artID+"/html-discussion/threads/"+subResp.ThreadIDs[0]+"/tag",
		`{"targetSeq":1,"file":"index.html","tag":"hero","expectedRev":1}`, wrongProjTok).Code)

	// PATCH /threads/{id} respects scoped UAT read/write and project boundaries.
	threadPath := "/api/v1/artifacts/" + artID + "/html-discussion/threads/" + subResp.ThreadIDs[0]
	require.Equal(t, http.StatusForbidden, doUAT(http.MethodPatch, threadPath, `{"expectedRev":1,"state":"closed"}`, readTok).Code)
	require.Equal(t, http.StatusNotFound, doUAT(http.MethodPatch, threadPath, `{"expectedRev":1,"state":"closed"}`, wrongProjTok).Code)
	require.Equal(t, http.StatusOK, doUAT(http.MethodPatch, threadPath, `{"expectedRev":1,"state":"closed"}`, writeTok).Code)
	require.Equal(t, http.StatusOK, doUAT(http.MethodPatch, threadPath, `{"expectedRev":2,"state":"open"}`, writeTok).Code)
}

func TestHTMLDiscussionChangesStream_SSEMaxConnectionAgeConfigWiring(t *testing.T) {
	srv, s := testServer(t)
	enableArtifactsForTest(t, srv)
	srv.config.SSEMaxConnectionAge = 80 * time.Millisecond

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

	db, err := sql.Open("sqlite", "file:"+filepath.Join(t.TempDir(), "html-maxage.db")+"?_pragma=busy_timeout(5000)")
	require.NoError(t, err)
	t.Cleanup(func() { _ = db.Close() })
	artStore := artifacts.NewStore(db, "sqlite")
	require.NoError(t, artStore.Init(context.Background()))
	srv.SetArtifactStore(artStore)

	proj := artifactProject(t, s, "html-maxage-proj")
	_, ownerTok := artifactAgent(t, srv, s, proj.ID, "html-maxage-owner", AgentRoleBaseline)

	const htmlBody = `<html><body><section data-review-id="hero">Hero</section></body></html>`
	htmlSum := sha256.Sum256([]byte(htmlBody))
	manifestBytes, err := json.Marshal(artifacts.CreateVersionRequest{
		Key:   "html-maxage-demo",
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

	reqCtx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(reqCtx, http.MethodGet, ts.URL+"/api/v1/artifacts/"+artID+"/html-discussion/changes?after=0", nil)
	require.NoError(t, err)
	req.Header.Set("Authorization", "Bearer "+ownerTok)
	resp, err := ts.Client().Do(req)
	require.NoError(t, err)
	defer func() { _ = resp.Body.Close() }()
	require.Equal(t, http.StatusOK, resp.StatusCode)

	var seenInit, seenReconnect bool
	sc := bufio.NewScanner(resp.Body)
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if line == "event: init" {
			seenInit = true
		}
		if line == "event: reconnect" {
			seenReconnect = true
		}
	}
	require.True(t, seenInit, "expected init event on SSE stream")
	require.True(t, seenReconnect, "expected reconnect event from wired SSEMaxConnectionAge")
}

func TestHTMLDiscussion_FeatureDisablementAndRollback(t *testing.T) {
	srv, s := testServer(t)
	enableArtifactsForTest(t, srv)

	setHTMLFlag := func(enabled bool) {
		var active []experiments.Experiment
		for _, e := range srv.experimentRegistry().All() {
			if e.Name == experiments.ArtifactsHTMLReviews {
				e.Default = enabled
			}
			active = append(active, e)
		}
		reg, rerr := experiments.NewRegistry(active, nil)
		require.NoError(t, rerr)
		srv.experiments = reg
	}
	setHTMLFlag(true)

	db, err := sql.Open("sqlite", "file:"+filepath.Join(t.TempDir(), "html-rollback.db")+"?_pragma=busy_timeout(5000)")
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

	proj := artifactProject(t, s, "html-rollback-proj")
	_, ownerTok := artifactAgent(t, srv, s, proj.ID, "html-rollback-owner", AgentRoleBaseline)
	reviewerID := tid("html-rollback-reviewer")
	createTestUserWithProjectRole(t, s, reviewerID, "html-rollback-reviewer@test.com", proj.ID, store.ProjectRoleMember)

	const htmlBody = `<html><body><section data-review-id="hero">Hero</section></body></html>`
	htmlSum := sha256.Sum256([]byte(htmlBody))
	manifestBytes, err := json.Marshal(artifacts.CreateVersionRequest{
		Key:   "html-rollback-demo",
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

	// Open an active SSE stream while enabled.
	reqCtx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(reqCtx, http.MethodGet, ts.URL+"/api/v1/artifacts/"+artID+"/html-discussion/changes?after=0", nil)
	require.NoError(t, err)
	req.Header.Set("Authorization", "Bearer "+ownerTok)
	resp, err := ts.Client().Do(req)
	require.NoError(t, err)
	defer func() { _ = resp.Body.Close() }()
	require.Equal(t, http.StatusOK, resp.StatusCode)

	sc := bufio.NewScanner(resp.Body)
	gotInit := false
	for sc.Scan() {
		if strings.TrimSpace(sc.Text()) == "event: init" {
			gotInit = true
			break
		}
	}
	require.True(t, gotInit, "expected init event before disablement")

	// Disable hub.artifacts_html_reviews: active stream must close with revoked,
	// and new operations must return 404 experiment_disabled.
	setHTMLFlag(false)
	gotRevoked := false
	for sc.Scan() {
		if strings.TrimSpace(sc.Text()) == "event: revoked" {
			gotRevoked = true
			break
		}
	}
	require.True(t, gotRevoked, "expected active stream to revoke on feature disablement")

	disabledRec := doRawAgentRequest(t, srv, http.MethodGet, "/api/v1/artifacts/"+artID+"/html-discussion?version=1", nil, ownerTok)
	require.Equal(t, http.StatusNotFound, disabledRec.Code)
	require.Contains(t, disabledRec.Body.String(), "experiment_disabled")

	// Re-enabling restores access cleanly.
	setHTMLFlag(true)
	reenabledRec := doRawAgentRequest(t, srv, http.MethodGet, "/api/v1/artifacts/"+artID+"/html-discussion?version=1", nil, ownerTok)
	require.Equal(t, http.StatusOK, reenabledRec.Code, reenabledRec.Body.String())
}

// TestHTMLDiscussionSubmitMention_SingleConnSQLiteNoDeadlock mirrors production
// single-node SQLite wiring (cmd/server_foreground.go): the Ent Hub store and
// artifacts.Store share ONE *sql.DB with SetMaxOpenConns(1), and the real Hub
// RecipientAuthority / recipientSubject evaluates policy and grants.
//
// Verifies:
//  1. Bounded fast completion of @mention submit for non-owner recipients on
//     both the project-member policy path and the explicit artifact-grant path.
//  2. Concurrent unrelated DB reads complete without deadlocking.
//  3. Grant revocation denial leaves pending drafts intact and queues zero
//     notices.
//  4. Idempotent replay succeeds cleanly after mention submit.
func TestHTMLDiscussionSubmitMention_SingleConnSQLiteNoDeadlock(t *testing.T) {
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

	// Share the exact same single-connection SQLite *sql.DB between Ent and
	// artifacts.Store, matching production single-node SQLite Hubs.
	dbProvider, ok := s.(interface{ DB() *sql.DB })
	require.True(t, ok, "test store must expose raw *sql.DB")
	rawDB := dbProvider.DB()
	require.NotNil(t, rawDB)
	rawDB.SetMaxOpenConns(1)

	artStore := artifacts.NewStore(rawDB, "sqlite")
	require.NoError(t, artStore.Init(context.Background()))
	srv.SetArtifactStore(artStore)

	ctx := context.Background()
	proj := artifactProject(t, s, "html-p0-proj")
	_, ownerTok := artifactAgent(t, srv, s, proj.ID, "html-p0-owner", AgentRoleBaseline)

	// Reviewer user (hub admin so they can resolve directory users across
	// projects; still NOT the artifact owner).
	reviewerID := tid("html-p0-reviewer")
	createTestUserWithRole(t, s, reviewerID, "html-p0-reviewer@test.com", store.UserRoleAdmin, "hub-admin")
	grantProjectAccessOnly(t, s, reviewerID, proj.ID)

	// Recipient 1: non-owner project member (authorized via home-project policy).
	memberRecipID := tid("html-p0-member-recip")
	createTestUserWithProjectRole(t, s, memberRecipID, "html-p0-member@test.com", proj.ID, store.ProjectRoleMember)

	// Recipient 2: non-member user outside proj (NO role in proj — readable
	// ONLY via the explicit artifact_grant row).
	grantRecipID := tid("html-p0-grant-recip")
	require.NoError(t, s.CreateUser(ctx, &store.User{
		ID:          grantRecipID,
		Email:       "html-p0-grant@test.com",
		DisplayName: "Grant Recipient",
		Role:        store.UserRoleMember,
		Status:      "active",
	}))

	// Authenticate reviewer with a real user access token (browser session path).
	reviewerUser, err := s.GetUser(ctx, reviewerID)
	require.NoError(t, err)
	reviewerTok, _, _, err := srv.userTokenService.GenerateTokenPair(
		reviewerUser.ID, reviewerUser.Email, reviewerUser.DisplayName, reviewerUser.Role, ClientTypeWeb,
	)
	require.NoError(t, err)

	// Publish an HTML artifact owned by the agent.
	const htmlBody = `<html><body><section data-review-id="hero">Hero</section></body></html>`
	const idxBody = `{"schemaVersion":1,"targets":[{"tag":"hero","file":"index.html","label":"Hero"}]}`
	htmlSum := sha256.Sum256([]byte(htmlBody))
	idxSum := sha256.Sum256([]byte(idxBody))
	manifestBytes, err := json.Marshal(artifacts.CreateVersionRequest{
		Key:   "html-p0-demo",
		Entry: "index.html",
		Files: []artifacts.ManifestFile{
			{
				Path:   "index.html",
				Size:   int64(len(htmlBody)),
				SHA256: hex.EncodeToString(htmlSum[:]),
			},
			{
				Path:   artifacts.HTMLReviewIndexFile,
				Size:   int64(len(idxBody)),
				SHA256: hex.EncodeToString(idxSum[:]),
			},
		},
	})
	require.NoError(t, err)
	rec := doRawAgentRequest(t, srv, http.MethodPost, "/api/v1/artifacts", manifestBytes, ownerTok)
	require.Equal(t, http.StatusCreated, rec.Code, rec.Body.String())
	var pend artifacts.PendingVersionResponse
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &pend))
	artID := pend.Artifact.ID
	require.Equal(t, http.StatusNoContent, doRawAgentRequest(t, srv, http.MethodPut, "/api/v1/artifacts/"+artID+"/versions/1/files/index.html", []byte(htmlBody), ownerTok).Code)
	require.Equal(t, http.StatusNoContent, doRawAgentRequest(t, srv, http.MethodPut, "/api/v1/artifacts/"+artID+"/versions/1/files/"+artifacts.HTMLReviewIndexFile, []byte(idxBody), ownerTok).Code)
	require.Equal(t, http.StatusOK, doRawAgentRequest(t, srv, http.MethodPost, "/api/v1/artifacts/"+artID+"/versions/1/finalize", nil, ownerTok).Code)

	// Grant reviewer explicit review access and grantRecip explicit read access.
	_, err = artStore.PutGrant(ctx, &artifacts.Grant{
		ID:          "10000000-0000-4000-8000-000000000001",
		ArtifactID:  artID,
		SubjectKind: artifacts.SubjectPrincipal,
		SubjectRef:  artifacts.PrincipalRef(artifacts.PrincipalKindUser, reviewerID),
		Permission:  artifacts.GrantReview,
		CreatedAt:   time.Now().UTC(),
	}, artifacts.MaxGrantsPerArtifact, true, &artifacts.Actor{Kind: artifacts.PrincipalKindAgent, Ref: "owner", Authority: "owner"})
	require.NoError(t, err)
	grantRecipGrantID := "10000000-0000-4000-8000-000000000002"
	_, err = artStore.PutGrant(ctx, &artifacts.Grant{
		ID:          grantRecipGrantID,
		ArtifactID:  artID,
		SubjectKind: artifacts.SubjectPrincipal,
		SubjectRef:  artifacts.PrincipalRef(artifacts.PrincipalKindUser, grantRecipID),
		Permission:  artifacts.GrantRead,
		CreatedAt:   time.Now().UTC(),
	}, artifacts.MaxGrantsPerArtifact, true, &artifacts.Actor{Kind: artifacts.PrincipalKindAgent, Ref: "owner", Authority: "owner"})
	require.NoError(t, err)

	doBounded := func(t *testing.T, method, path, body, tok string) *httptest.ResponseRecorder {
		t.Helper()
		reqCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		req := httptest.NewRequest(method, path, strings.NewReader(body)).WithContext(reqCtx)
		req.Header.Set("Authorization", "Bearer "+tok)
		if body != "" {
			req.Header.Set("Content-Type", "application/json")
		}
		rr := httptest.NewRecorder()
		srv.Handler().ServeHTTP(rr, req)
		return rr
	}

	// 1. Project-member policy recipient + explicit artifact-grant recipient in
	// one submit, with a concurrent unrelated DB read running alongside it.
	createRec := doBounded(t, http.MethodPost, "/api/v1/artifacts/"+artID+"/html-discussion/pending",
		`{"operationId":"20000000-0000-4000-8000-000000000001","viewedSeq":1,"anchor":{"kind":"element","file":"index.html","tag":"hero"},"body":"@Member @Grant please check","mentions":[{"kind":"user","ref":"`+memberRecipID+`","start":0,"end":7},{"kind":"user","ref":"`+grantRecipID+`","start":8,"end":14}]}`,
		reviewerTok)
	require.Equal(t, http.StatusCreated, createRec.Code, createRec.Body.String())
	var created struct {
		ID  string `json:"id"`
		Rev int    `json:"rev"`
	}
	require.NoError(t, json.Unmarshal(createRec.Body.Bytes(), &created))

	// Run a concurrent unrelated DB read while submitting.
	readDone := make(chan error, 1)
	go func() {
		rctx, rcancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer rcancel()
		_, rerr := s.GetUser(rctx, reviewerID)
		readDone <- rerr
	}()

	submitBody := `{"operationId":"20000000-0000-4000-8000-000000000002","viewedSeq":1,"expectedCurrentSeq":1,"items":[{"id":"` + created.ID + `","expectedRev":1}]}`
	subRec := doBounded(t, http.MethodPost, "/api/v1/artifacts/"+artID+"/html-discussion/submit", submitBody, reviewerTok)
	require.Equal(t, http.StatusOK, subRec.Code, subRec.Body.String())
	require.NoError(t, <-readDone, "concurrent unrelated DB read must not deadlock")

	var subResp struct {
		CommentIDs []string `json:"commentIds"`
		Replayed   bool     `json:"replayed"`
	}
	require.NoError(t, json.Unmarshal(subRec.Body.Bytes(), &subResp))
	require.Len(t, subResp.CommentIDs, 1)
	require.False(t, subResp.Replayed)

	// 2. Idempotent replay after mention submit succeeds immediately.
	replayRec := doBounded(t, http.MethodPost, "/api/v1/artifacts/"+artID+"/html-discussion/submit", submitBody, reviewerTok)
	require.Equal(t, http.StatusOK, replayRec.Code, replayRec.Body.String())
	var replayResp struct {
		CommentIDs []string `json:"commentIds"`
		Replayed   bool     `json:"replayed"`
	}
	require.NoError(t, json.Unmarshal(replayRec.Body.Bytes(), &replayResp))
	require.True(t, replayResp.Replayed)
	require.Equal(t, subResp.CommentIDs, replayResp.CommentIDs)

	// 3. Revoke grantRecip's artifact grant: a new submit mentioning grantRecip
	// must fail closed with 400 invalid_mentions, leaving the pending draft
	// intact and enqueueing zero new notices.
	p2Rec := doBounded(t, http.MethodPost, "/api/v1/artifacts/"+artID+"/html-discussion/pending",
		`{"operationId":"20000000-0000-4000-8000-000000000003","viewedSeq":1,"anchor":{"kind":"element","file":"index.html","tag":"hero"},"body":"@Grant follow-up","mentions":[{"kind":"user","ref":"`+grantRecipID+`","start":0,"end":6}]}`,
		reviewerTok)
	require.Equal(t, http.StatusCreated, p2Rec.Code, p2Rec.Body.String())
	var created2 struct {
		ID string `json:"id"`
	}
	require.NoError(t, json.Unmarshal(p2Rec.Body.Bytes(), &created2))

	// Drain notices from the first submit so we can verify zero new notices on denial.
	_, err = artStore.ClaimDueHTMLNotices(ctx, time.Now().UTC().Add(time.Minute), 30*time.Second, 20)
	require.NoError(t, err)

	require.NoError(t, artStore.DeleteGrant(ctx, artID, grantRecipGrantID, &artifacts.Actor{Kind: artifacts.PrincipalKindAgent, Ref: "owner", Authority: "owner"}))

	deniedRec := doBounded(t, http.MethodPost, "/api/v1/artifacts/"+artID+"/html-discussion/submit",
		`{"operationId":"20000000-0000-4000-8000-000000000004","viewedSeq":1,"expectedCurrentSeq":1,"items":[{"id":"`+created2.ID+`","expectedRev":1}]}`,
		reviewerTok)
	require.Equal(t, http.StatusBadRequest, deniedRec.Code, deniedRec.Body.String())
	require.Contains(t, deniedRec.Body.String(), "invalid_mentions")

	// Pending draft remains intact.
	listRec := doBounded(t, http.MethodGet, "/api/v1/artifacts/"+artID+"/html-discussion/pending", "", reviewerTok)
	require.Equal(t, http.StatusOK, listRec.Code, listRec.Body.String())
	require.Contains(t, listRec.Body.String(), created2.ID)

	// Zero new notices were enqueued.
	remainingNotices, err := artStore.ClaimDueHTMLNotices(ctx, time.Now().UTC().Add(time.Minute), 30*time.Second, 20)
	require.NoError(t, err)
	require.Empty(t, remainingNotices)
}
