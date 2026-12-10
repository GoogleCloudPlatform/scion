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
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"log/slog"
	"net/http"
	"path/filepath"
	"testing"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/artifacts"
	"github.com/GoogleCloudPlatform/scion/pkg/experiments"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// setReviewDraftsForTest builds srv's experiment registry with hub.artifacts
// on and hub.artifacts_review_drafts set to on, preserving any other active
// defaults on srv when srv.experiments is already initialized.
func setReviewDraftsForTest(t *testing.T, srv *Server, on bool) {
	t.Helper()
	var active []experiments.Experiment
	for _, e := range srv.experimentRegistry().All() {
		switch e.Name {
		case experiments.Artifacts:
			e.Default = true
		case experiments.ArtifactsReviewDrafts:
			e.Default = on
		}
		active = append(active, e)
	}
	reg, err := experiments.NewRegistry(active, nil)
	require.NoError(t, err)
	srv.experiments = reg
	require.Equal(t, on, srv.experimentEnabled(experiments.ArtifactsReviewDrafts))
	require.True(t, srv.experimentEnabled(experiments.Artifacts))
}

// TestArtifactsReviewDraftsOnRoutes proves the hub wiring of review drafts
// (ptone/scion#7116, ptone/scion#8470):
//   - while hub.artifacts_review_drafts is off, GET/PUT/DELETE answer 404;
//   - while on, outsider -> 404, reader without review -> 403, review grantee
//     saves, reads, conflicts without body leak, and deletes conditionally;
//   - draft PUT and DELETE emit zero messages or notifications to the artifact
//     owner, whereas submitting one finalized review emits exactly one.
func TestArtifactsReviewDraftsOnRoutes(t *testing.T) {
	srv, s := testServer(t)
	enableArtifactsForTest(t, srv)
	db, err := sql.Open("sqlite", "file:"+filepath.Join(t.TempDir(), "review-drafts.db")+"?_pragma=busy_timeout(5000)")
	require.NoError(t, err)
	t.Cleanup(func() { _ = db.Close() })
	st := artifacts.NewStore(db, "sqlite")
	require.NoError(t, st.Init(context.Background()))
	srv.SetArtifactStore(st)
	dispatcher := &recordingDispatcher{}
	srv.SetDispatcher(dispatcher)

	ctx := context.Background()
	p1 := artifactProject(t, s, "drafts-p1")
	_, ownerTok := artifactAgent(t, srv, s, p1.ID, "drafts-owner", AgentRoleBaseline)
	createTestUserWithProjectRole(t, s, tid("drafts-reviewer"), "rita-draft@test.com", p1.ID, store.ProjectRoleMember)
	reviewer, err := s.GetUser(ctx, tid("drafts-reviewer"))
	require.NoError(t, err)
	require.NoError(t, s.CreateUser(ctx, &store.User{
		ID: tid("drafts-outsider"), Email: "out-draft@test.com", DisplayName: "Out", Role: "member", Status: "active",
	}))
	outsider, err := s.GetUser(ctx, tid("drafts-outsider"))
	require.NoError(t, err)
	createTestUserWithProjectRole(t, s, tid("drafts-reader"), "reader-draft@test.com", p1.ID, store.ProjectRoleMember)
	reader, err := s.GetUser(ctx, tid("drafts-reader"))
	require.NoError(t, err)

	manifest := func(kind, key, body string) []byte {
		sum := sha256.Sum256([]byte(body))
		b, merr := json.Marshal(artifacts.CreateVersionRequest{Kind: kind, Key: key, Entry: "plan.md",
			Files: []artifacts.ManifestFile{{Path: "plan.md", Size: int64(len(body)), SHA256: hex.EncodeToString(sum[:])}}})
		require.NoError(t, merr)
		return b
	}
	const v1 = "# Plan\n\nWe ship in Q3.\n"
	rec := doRawAgentRequest(t, srv, http.MethodPost, "/api/v1/artifacts", manifest("", "plan", v1), ownerTok)
	require.Equal(t, http.StatusCreated, rec.Code, rec.Body.String())
	var pend artifacts.PendingVersionResponse
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &pend))
	id := pend.Artifact.ID
	require.Equal(t, http.StatusNoContent, doRawAgentRequest(t, srv, http.MethodPut, "/api/v1/artifacts/"+id+"/versions/1/files/plan.md", []byte(v1), ownerTok).Code)
	require.Equal(t, http.StatusOK, doRawAgentRequest(t, srv, http.MethodPost, "/api/v1/artifacts/"+id+"/versions/1/finalize", nil, ownerTok).Code)

	_, err = db.Exec(`INSERT INTO artifact_grant (id, artifact_id, subject_kind, subject_ref, permission, created_at) VALUES (?, ?, ?, ?, ?, ?)`,
		"g-draft-review", id, artifacts.SubjectPrincipal, artifacts.PrincipalRef(artifacts.PrincipalKindUser, reviewer.ID), artifacts.GrantReview,
		time.Now().UTC().Format("2006-01-02T15:04:05.000000000Z07:00"))
	require.NoError(t, err)

	draftURL := "/api/v1/artifacts/" + id + "/review-draft"
	const draftMarked = "# Plan\n\nWe {~~ship~>launch~~} in Q3.{>>confirm<<}\n"
	putRev0 := []byte(`{"rev":0,"base":1,"entry":"plan.md","body":` + mustJSONString(t, draftMarked) + `,"note":"wip note"}`)

	// Explicit experiment off -> 404 on every method, nothing stored.
	setReviewDraftsForTest(t, srv, false)
	require.False(t, srv.experimentEnabled(experiments.ArtifactsReviewDrafts))
	for _, m := range []string{http.MethodGet, http.MethodPut, http.MethodDelete} {
		rec = userArtifactRequest(t, srv, reviewer, m, draftURL, putRev0)
		assert.Equal(t, http.StatusNotFound, rec.Code, "experiment off %s: %s", m, rec.Body.String())
	}
	_, err = st.GetReviewDraft(ctx, id, artifacts.PrincipalKindUser, reviewer.ID)
	require.ErrorIs(t, err, artifacts.ErrNotFound)

	// Enable hub.artifacts_review_drafts.
	setReviewDraftsForTest(t, srv, true)

	// Outsider -> 404; reader without review grant -> 403.
	for _, m := range []string{http.MethodGet, http.MethodPut, http.MethodDelete} {
		assert.Equal(t, http.StatusNotFound, userArtifactRequest(t, srv, outsider, m, draftURL, putRev0).Code)
		assert.Equal(t, http.StatusForbidden, userArtifactRequest(t, srv, reader, m, draftURL, putRev0).Code)
	}

	// Reviewer GET before any save -> 200 {"draft":null,"currentSeq":1}.
	rec = userArtifactRequest(t, srv, reviewer, http.MethodGet, draftURL, nil)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	assert.JSONEq(t, `{"draft":null,"currentSeq":1}`, rec.Body.String())

	// Reviewer PUT rev=0 -> 200 rev=1; PUT rev=1 -> 200 rev=2.
	rec = userArtifactRequest(t, srv, reviewer, http.MethodPut, draftURL, putRev0)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	var put1 artifacts.PutReviewDraftResponse
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &put1))
	assert.Equal(t, 1, put1.Rev)
	assert.Equal(t, 1, put1.CurrentSeq)

	putRev1 := []byte(`{"rev":1,"base":1,"entry":"plan.md","body":` + mustJSONString(t, draftMarked) + `,"note":"wip note 2"}`)
	rec = userArtifactRequest(t, srv, reviewer, http.MethodPut, draftURL, putRev1)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())

	// Stale PUT rev=1 -> 409 draft_conflict without body or note.
	rec = userArtifactRequest(t, srv, reviewer, http.MethodPut, draftURL, putRev1)
	require.Equal(t, http.StatusConflict, rec.Code, rec.Body.String())
	assert.Contains(t, rec.Body.String(), artifacts.CodeDraftConflict)
	assert.NotContains(t, rec.Body.String(), "launch")
	assert.NotContains(t, rec.Body.String(), "wip note")

	// Reviewer DELETE ?rev=2 -> 204.
	rec = userArtifactRequest(t, srv, reviewer, http.MethodDelete, draftURL+"?rev=2", nil)
	require.Equal(t, http.StatusNoContent, rec.Code, rec.Body.String())

	// Give background goroutines a window: draft PUT/DELETE must never emit any
	// agent dispatch or user notification.
	time.Sleep(50 * time.Millisecond)
	assert.Empty(t, dispatcher.getCalls(), "draft saves and deletes must emit no review notice")

	// Submitting a finalized review version emits exactly one notice.
	rec = userArtifactRequest(t, srv, reviewer, http.MethodPost, "/api/v1/artifacts/"+id+"/versions", manifest(artifacts.VersionKindReview, "", draftMarked))
	require.Equal(t, http.StatusCreated, rec.Code, rec.Body.String())
	var revPend artifacts.PendingVersionResponse
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &revPend))
	vbase := fmt.Sprintf("/api/v1/artifacts/%s/versions/%d", id, revPend.Version.Seq)
	require.Equal(t, http.StatusNoContent, userArtifactRequest(t, srv, reviewer, http.MethodPut, vbase+"/files/plan.md", []byte(draftMarked)).Code)
	require.Equal(t, http.StatusOK, userArtifactRequest(t, srv, reviewer, http.MethodPost, vbase+"/finalize", []byte(`{"base":1}`)).Code)
	require.Eventually(t, func() bool { return len(dispatcher.getCalls()) == 1 }, 5*time.Second, 10*time.Millisecond)
}

// TestArtifactsReviewDraftsAgentCreatorAndScopedTokenIsolation verifies C1
// end-to-end through the real Hub:
//   - an agent's credential cannot read, overwrite or delete its creator's
//     draft, and the creator (even as project owner / super-admin) cannot read,
//     overwrite or delete the agent's draft;
//   - a scoped user access token whose boundary excludes the artifact's home
//     project gets 404, and one lacking artifact:create gets 403, while the
//     user's stored draft row survives untouched (S4).
func TestArtifactsReviewDraftsAgentCreatorAndScopedTokenIsolation(t *testing.T) {
	srv, s := testServer(t)
	enableArtifactsForTest(t, srv)
	setReviewDraftsForTest(t, srv, true)
	ctx := context.Background()

	p1 := artifactProject(t, s, "c1-p1")
	p2 := artifactProject(t, s, "c1-p2")
	createTestUserWithProjectRole(t, s, tid("c1-creator"), "creator@test.com", p1.ID, store.ProjectRoleOwner)
	createTestUserWithProjectRole(t, s, tid("c1-creator"), "creator@test.com", p2.ID, store.ProjectRoleOwner)
	creator, err := s.GetUser(ctx, tid("c1-creator"))
	require.NoError(t, err)
	creatorSession := NewAuthenticatedUser(creator.ID, creator.Email, creator.DisplayName, creator.Role, "web")

	// Create an agent in p1 recorded as created by creator.
	worker, workerTok := artifactAgent(t, srv, s, p1.ID, "c1-worker", AgentRoleBaseline)
	worker.CreatedBy = creator.ID
	require.NoError(t, s.UpdateAgent(ctx, worker))

	// Creator publishes an artifact in p1 and grants worker write access so both
	// creator and worker have full review/write access.
	rec := identityArtifactRequest(t, srv, creatorSession, http.MethodPost, "/api/v1/artifacts?name=spec.md&scope="+p1.ID, []byte("# Spec\n"))
	require.Equal(t, http.StatusCreated, rec.Code, rec.Body.String())
	id := decodeArtifactID(t, rec)
	rec = identityArtifactRequest(t, srv, creatorSession, http.MethodPost, "/api/v1/artifacts/"+id+"/grants",
		[]byte(`{"subjectKind":"principal","subjectRef":"agent:`+worker.ID+`","permission":"write"}`))
	require.Equal(t, http.StatusCreated, rec.Code, rec.Body.String())

	draftURL := "/api/v1/artifacts/" + id + "/review-draft"
	creatorDraft := []byte(`{"rev":0,"base":1,"entry":"spec.md","body":"# Spec\n{>>creator private<<}\n","note":"creator note"}`)
	workerDraft := []byte(`{"rev":0,"base":1,"entry":"spec.md","body":"# Spec\n{>>worker private<<}\n","note":"worker note"}`)

	// 1. Creator saves draft; worker cannot read, overwrite (rev=1 -> 409), or delete it.
	rec = identityArtifactRequest(t, srv, creatorSession, http.MethodPut, draftURL, creatorDraft)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())

	rec = doRawAgentRequest(t, srv, http.MethodGet, draftURL, nil, workerTok)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	assert.JSONEq(t, `{"draft":null,"currentSeq":1}`, rec.Body.String())

	rec = doRawAgentRequest(t, srv, http.MethodPut, draftURL,
		[]byte(`{"rev":1,"base":1,"entry":"spec.md","body":"hijack","note":""}`), workerTok)
	require.Equal(t, http.StatusConflict, rec.Code, rec.Body.String())
	assert.NotContains(t, rec.Body.String(), "creator private")

	rec = doRawAgentRequest(t, srv, http.MethodDelete, draftURL, nil, workerTok)
	require.Equal(t, http.StatusNoContent, rec.Code, rec.Body.String())

	// Creator's draft is still intact at rev=1.
	rec = identityArtifactRequest(t, srv, creatorSession, http.MethodGet, draftURL, nil)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	var gotCreator artifacts.ReviewDraftResponse
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &gotCreator))
	require.NotNil(t, gotCreator.Draft)
	assert.Equal(t, 1, gotCreator.Draft.Rev)
	assert.Contains(t, gotCreator.Draft.Body, "creator private")

	// 2. Worker saves its own draft; creator (and a hub super-admin) cannot read,
	// overwrite or delete worker's draft.
	rec = doRawAgentRequest(t, srv, http.MethodPut, draftURL, workerDraft, workerTok)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())

	// Delete creator's own draft so creator has none; creator GET sees null,
	// never worker's draft.
	require.Equal(t, http.StatusNoContent,
		identityArtifactRequest(t, srv, creatorSession, http.MethodDelete, draftURL, nil).Code)
	rec = identityArtifactRequest(t, srv, creatorSession, http.MethodGet, draftURL, nil)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	assert.JSONEq(t, `{"draft":null,"currentSeq":1}`, rec.Body.String())

	// Super-admin user in p1 (without grant on creator's user-owned artifact -> 403;
	// even with admin grant -> sees only own null draft, never worker's).
	require.NoError(t, s.CreateUser(ctx, &store.User{
		ID: tid("c1-admin"), Email: "admin-c1@test.com", DisplayName: "Admin", Role: store.UserRoleAdmin, Status: "active",
	}))
	createTestUserWithProjectRole(t, s, tid("c1-admin"), "admin-c1@test.com", p1.ID, store.ProjectRoleOwner)
	adminUser, err := s.GetUser(ctx, tid("c1-admin"))
	require.NoError(t, err)
	rec = identityArtifactRequest(t, srv, creatorSession, http.MethodPost, "/api/v1/artifacts/"+id+"/grants",
		[]byte(`{"subjectKind":"principal","subjectRef":"user:`+adminUser.ID+`","permission":"admin"}`))
	require.Equal(t, http.StatusCreated, rec.Code, rec.Body.String())
	rec = userArtifactRequest(t, srv, adminUser, http.MethodGet, draftURL, nil)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	assert.JSONEq(t, `{"draft":null,"currentSeq":1}`, rec.Body.String())

	rec = doRawAgentRequest(t, srv, http.MethodGet, draftURL, nil, workerTok)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	var gotWorker artifacts.ReviewDraftResponse
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &gotWorker))
	require.NotNil(t, gotWorker.Draft)
	assert.Equal(t, 1, gotWorker.Draft.Rev)
	assert.Contains(t, gotWorker.Draft.Body, "worker private")

	// 3. Scoped user access tokens (C1 & S4): save creator's draft again, then
	// send GET/PUT/DELETE with a token bounded to p2 (excludes p1 -> 404) and a
	// read-only token in p1 (-> 403). Creator's stored draft must survive intact.
	require.Equal(t, http.StatusOK,
		identityArtifactRequest(t, srv, creatorSession, http.MethodPut, draftURL, creatorDraft).Code)

	excludedUAT := artifactTestUAT(t, creatorSession, p2.ID, "artifact:read", "artifact:create", "artifact:manage")
	readOnlyUAT := artifactTestUAT(t, creatorSession, p1.ID, "artifact:read")
	for _, m := range []string{http.MethodGet, http.MethodPut, http.MethodDelete} {
		var b []byte
		if m == http.MethodPut {
			b = []byte(`{"rev":1,"base":1,"entry":"spec.md","body":"clobber","note":""}`)
		}
		assert.Equal(t, http.StatusNotFound, identityArtifactRequest(t, srv, excludedUAT, m, draftURL, b).Code, "excluded UAT %s", m)
		assert.Equal(t, http.StatusForbidden, identityArtifactRequest(t, srv, readOnlyUAT, m, draftURL, b).Code, "read-only UAT %s", m)
	}

	rec = identityArtifactRequest(t, srv, creatorSession, http.MethodGet, draftURL, nil)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	var survived artifacts.ReviewDraftResponse
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &survived))
	require.NotNil(t, survived.Draft)
	assert.Equal(t, 1, survived.Draft.Rev)
	assert.Contains(t, survived.Draft.Body, "creator private")
}

// TestArtifactHostFeatureEnabledReviewDrafts verifies C5 for
// hub.artifacts_review_drafts.
func TestArtifactHostFeatureEnabledReviewDrafts(t *testing.T) {
	srv, _ := testServer(t)
	assert.Equal(t, experiments.ArtifactsReviewDrafts, artifacts.FeatureReviewDrafts)
	h := newArtifactHost(srv)
	ctx := context.Background()
	assert.True(t, h.FeatureEnabled(ctx, artifacts.FeatureReviewDrafts), "default on")
	assert.False(t, h.FeatureEnabled(ctx, "hub.unregistered_review_drafts"), "unregistered fails closed")
	setReviewDraftsForTest(t, srv, false)
	assert.False(t, h.FeatureEnabled(ctx, artifacts.FeatureReviewDrafts))
	setReviewDraftsForTest(t, srv, true)
	assert.True(t, h.FeatureEnabled(ctx, artifacts.FeatureReviewDrafts))
}

// TestReapArtifactVersionsReapsReviewDraftsWhenExperimentOff proves that
// reapArtifactVersions runs the 30-day review-draft TTL pass even while
// hub.artifacts_review_drafts is off.
func TestReapArtifactVersionsReapsReviewDraftsWhenExperimentOff(t *testing.T) {
	srv, s := testServer(t)
	enableArtifactsForTest(t, srv)
	setReviewDraftsForTest(t, srv, false)
	require.False(t, srv.experimentEnabled(experiments.ArtifactsReviewDrafts))
	ctx := context.Background()

	p1 := artifactProject(t, s, "reap-drafts-p1")
	createTestUserWithProjectRole(t, s, tid("reap-drafts-u"), "reap-u@test.com", p1.ID, store.ProjectRoleMember)
	u, err := s.GetUser(ctx, tid("reap-drafts-u"))
	require.NoError(t, err)

	rec := userArtifactRequest(t, srv, u, http.MethodPost, "/api/v1/artifacts?name=old.md&scope="+p1.ID, []byte("# old\n"))
	require.Equal(t, http.StatusCreated, rec.Code)
	oldArtID := decodeArtifactID(t, rec)
	rec = userArtifactRequest(t, srv, u, http.MethodPost, "/api/v1/artifacts?name=fresh.md&scope="+p1.ID, []byte("# fresh\n"))
	require.Equal(t, http.StatusCreated, rec.Code)
	freshArtID := decodeArtifactID(t, rec)

	st := srv.ArtifactStore()
	now := time.Now().UTC()
	_, _, err = st.PutReviewDraft(ctx, artifacts.ReviewDraft{
		ArtifactID: oldArtID, PrincipalKind: artifacts.PrincipalKindUser, PrincipalRef: u.ID,
		BaseSeq: 1, EntryPath: "old.md", Body: "expired", Note: "",
	}, 0, now.Add(-artifacts.DraftTTL-time.Hour), artifacts.MaxDraftsPerPrincipal)
	require.NoError(t, err)
	_, _, err = st.PutReviewDraft(ctx, artifacts.ReviewDraft{
		ArtifactID: freshArtID, PrincipalKind: artifacts.PrincipalKindUser, PrincipalRef: u.ID,
		BaseSeq: 1, EntryPath: "fresh.md", Body: "active", Note: "",
	}, 0, now.Add(-time.Hour), artifacts.MaxDraftsPerPrincipal)
	require.NoError(t, err)

	srv.reapArtifactVersions(ctx)

	_, err = st.GetReviewDraft(ctx, oldArtID, artifacts.PrincipalKindUser, u.ID)
	assert.ErrorIs(t, err, artifacts.ErrNotFound, "expired draft reaped while experiment is off")
	kept, err := st.GetReviewDraft(ctx, freshArtID, artifacts.PrincipalKindUser, u.ID)
	require.NoError(t, err)
	assert.Equal(t, "active", kept.Body)
}

// TestReapArtifactVersionsReapsLostAccessAndDeletedPrincipalDrafts verifies
// ptone/scion#8475 end-to-end through reapArtifactVersions:
//   - revoking a reviewer's grant deletes their draft within one pass, even
//     when they still hold read access to the artifact's home project;
//   - deleting or deactivating a user or soft-deleting an agent deletes their
//     drafts within one pass;
//   - other users' drafts (who still hold review access) and the
//     private-to-reviewer rule remain completely untouched;
//   - no review notifications are emitted, and reaping runs even while
//     hub.artifacts_review_drafts is off.
func TestReapArtifactVersionsReapsLostAccessAndDeletedPrincipalDrafts(t *testing.T) {
	srv, s := testServer(t)
	enableArtifactsForTest(t, srv)
	setReviewDraftsForTest(t, srv, true)
	dispatcher := &recordingDispatcher{}
	srv.SetDispatcher(dispatcher)
	ctx := context.Background()

	p1 := artifactProject(t, s, "reap-access-p1")
	_, ownerTok := artifactAgent(t, srv, s, p1.ID, "reap-access-owner", AgentRoleBaseline)

	createTestUserWithProjectRole(t, s, tid("reap-revoked"), "reap-revoked@test.com", p1.ID, store.ProjectRoleMember)
	revokedUser, err := s.GetUser(ctx, tid("reap-revoked"))
	require.NoError(t, err)
	createTestUserWithProjectRole(t, s, tid("reap-active"), "reap-active@test.com", p1.ID, store.ProjectRoleMember)
	activeUser, err := s.GetUser(ctx, tid("reap-active"))
	require.NoError(t, err)
	createTestUserWithProjectRole(t, s, tid("reap-deleted"), "reap-deleted@test.com", p1.ID, store.ProjectRoleMember)
	deletedUser, err := s.GetUser(ctx, tid("reap-deleted"))
	require.NoError(t, err)
	deletedAgent, deletedAgentTok := artifactAgent(t, srv, s, p1.ID, "reap-deleted-agent", AgentRoleBaseline)

	rec := doRawAgentRequest(t, srv, http.MethodPost, "/api/v1/artifacts?name=plan.md&scope="+p1.ID, []byte("# Plan\n"), ownerTok)
	require.Equal(t, http.StatusCreated, rec.Code, rec.Body.String())
	artID := decodeArtifactID(t, rec)

	st := srv.ArtifactStore()
	ownerActor := &artifacts.Actor{Kind: artifacts.PrincipalKindAgent, Ref: "owner", Authority: artifacts.AuthorityOwner}
	grantID := func(prefix, kind, ref, perm string) string {
		g := &artifacts.Grant{
			ID:          "g-reap-" + prefix,
			ArtifactID:  artID,
			SubjectKind: artifacts.SubjectPrincipal,
			SubjectRef:  artifacts.PrincipalRef(kind, ref),
			Permission:  perm,
		}
		_, gerr := st.PutGrant(ctx, g, 100, true, ownerActor)
		require.NoError(t, gerr, prefix)
		return g.ID
	}
	revokedGrantID := grantID("revoked", artifacts.PrincipalKindUser, revokedUser.ID, artifacts.GrantReview)
	grantID("active", artifacts.PrincipalKindUser, activeUser.ID, artifacts.GrantReview)
	grantID("deleted-user", artifacts.PrincipalKindUser, deletedUser.ID, artifacts.GrantReview)
	grantID("deleted-agent", artifacts.PrincipalKindAgent, deletedAgent.ID, artifacts.GrantWrite)

	draftURL := "/api/v1/artifacts/" + artID + "/review-draft"
	putBody := func(tag string) []byte {
		return []byte(`{"rev":0,"base":1,"entry":"plan.md","body":"# Plan\n{>>` + tag + `<<}\n","note":"note-` + tag + `"}`)
	}

	require.Equal(t, http.StatusOK, userArtifactRequest(t, srv, revokedUser, http.MethodPut, draftURL, putBody("revoked")).Code)
	require.Equal(t, http.StatusOK, userArtifactRequest(t, srv, activeUser, http.MethodPut, draftURL, putBody("active")).Code)
	require.Equal(t, http.StatusOK, userArtifactRequest(t, srv, deletedUser, http.MethodPut, draftURL, putBody("deleted-user")).Code)
	require.Equal(t, http.StatusOK, doRawAgentRequest(t, srv, http.MethodPut, draftURL, putBody("deleted-agent"), deletedAgentTok).Code)

	// Revoke revokedUser's review grant (they still belong to p1 with read access).
	require.NoError(t, st.DeleteGrant(ctx, artID, revokedGrantID, ownerActor))
	// Delete deletedUser and soft-delete deletedAgent.
	require.NoError(t, s.DeleteUser(ctx, deletedUser.ID))
	require.NoError(t, s.DeleteAgent(ctx, deletedAgent.ID))

	// Turn the experiment off to prove the lost-access reaper still runs.
	setReviewDraftsForTest(t, srv, false)
	srv.reapArtifactVersions(ctx)

	// Revoked reviewer, deleted user, and deleted agent drafts are all gone.
	_, err = st.GetReviewDraft(ctx, artID, artifacts.PrincipalKindUser, revokedUser.ID)
	assert.ErrorIs(t, err, artifacts.ErrNotFound, "revoked reviewer's draft must be reaped in one pass")
	_, err = st.GetReviewDraft(ctx, artID, artifacts.PrincipalKindUser, deletedUser.ID)
	assert.ErrorIs(t, err, artifacts.ErrNotFound, "deleted user's draft must be reaped in one pass")
	_, err = st.GetReviewDraft(ctx, artID, artifacts.PrincipalKindAgent, deletedAgent.ID)
	assert.ErrorIs(t, err, artifacts.ErrNotFound, "deleted agent's draft must be reaped in one pass")

	// Active reviewer's draft survives intact and remains private to activeUser.
	setReviewDraftsForTest(t, srv, true)
	rec = userArtifactRequest(t, srv, activeUser, http.MethodGet, draftURL, nil)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	var got artifacts.ReviewDraftResponse
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &got))
	require.NotNil(t, got.Draft)
	assert.Contains(t, got.Draft.Body, "active")

	// Owner still cannot see activeUser's draft (private-to-reviewer rule).
	rec = doRawAgentRequest(t, srv, http.MethodGet, draftURL, nil, ownerTok)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	assert.JSONEq(t, `{"draft":null,"currentSeq":1}`, rec.Body.String())

	// Reaping emitted zero review notifications.
	time.Sleep(50 * time.Millisecond)
	assert.Empty(t, dispatcher.getCalls(), "lost-access draft reaping must emit no review notice")
}

// TestReapLostAccessReviewDraftsIndeterminateAuthzFailSafe verifies that a
// transient hub store error during CheckAccess (producing an indeterminate
// Decision) surfaces as an error from recipientSubject.Authorize and does NOT
// delete a valid reviewer's draft.
func TestReapLostAccessReviewDraftsIndeterminateAuthzFailSafe(t *testing.T) {
	srv, s := testServer(t)
	enableArtifactsForTest(t, srv)
	ctx := context.Background()

	p1 := artifactProject(t, s, "reap-indet-p1")
	p2 := artifactProject(t, s, "reap-indet-p2")
	createTestUserWithProjectRole(t, s, tid("reap-indet-u"), "reap-indet@test.com", p1.ID, store.ProjectRoleMember)
	createTestUserWithProjectRole(t, s, tid("reap-indet-u"), "reap-indet@test.com", p2.ID, store.ProjectRoleMember)
	u, err := s.GetUser(ctx, tid("reap-indet-u"))
	require.NoError(t, err)
	_, ownerTok := artifactAgent(t, srv, s, p1.ID, "reap-indet-owner", AgentRoleBaseline)

	rec := doRawAgentRequest(t, srv, http.MethodPost, "/api/v1/artifacts?name=plan.md&scope="+p1.ID, []byte("# Plan\n"), ownerTok)
	require.Equal(t, http.StatusCreated, rec.Code, rec.Body.String())
	artID := decodeArtifactID(t, rec)

	st := srv.ArtifactStore()
	// Scope write grant to p2 forces Authorize(ctx, p2.ID, PermissionCreate)
	// through authzService.CheckAccess.
	_, err = st.PutGrant(ctx, &artifacts.Grant{
		ID:          "g-reap-indet-scope",
		ArtifactID:  artID,
		SubjectKind: artifacts.SubjectScope,
		SubjectRef:  p2.ID,
		Permission:  artifacts.GrantWrite,
	}, 100, true, &artifacts.Actor{Kind: artifacts.PrincipalKindAgent, Ref: "owner", Authority: artifacts.AuthorityOwner})
	require.NoError(t, err)

	now := time.Now().UTC()
	_, _, err = st.PutReviewDraft(ctx, artifacts.ReviewDraft{
		ArtifactID: artID, PrincipalKind: artifacts.PrincipalKindUser, PrincipalRef: u.ID,
		BaseSeq: 1, EntryPath: "plan.md", Body: "keep-on-transient-authz-error", Note: "",
	}, 0, now.Add(-time.Hour), artifacts.MaxDraftsPerPrincipal)
	require.NoError(t, err)

	// Use a dedicated Server view whose AuthzService sees a transient failure
	// during effective-group resolution, making CheckAccess return an
	// indeterminate Decision without mutating srv.store.
	faultySrv := &Server{
		store:        s,
		authzService: NewAuthzService(newFailEffectiveGroupsStore(s, fmt.Errorf("injected authz store failure")), slog.Default()),
	}

	res, err := artifacts.ReapLostAccessReviewDrafts(ctx, st, newArtifactHost(faultySrv), nil, now, 100, nil)
	require.Error(t, err)
	assert.Equal(t, 1, res.Checked)
	assert.Equal(t, 0, res.Deleted)
	assert.Equal(t, 1, res.Errors)

	kept, err := st.GetReviewDraft(ctx, artID, artifacts.PrincipalKindUser, u.ID)
	require.NoError(t, err)
	assert.Equal(t, "keep-on-transient-authz-error", kept.Body)
}

func mustJSONString(t *testing.T, s string) string {
	t.Helper()
	b, err := json.Marshal(s)
	require.NoError(t, err)
	return string(b)
}

// TestArtifactsReviewDraftsListRoute verifies GET /api/v1/artifacts/review-drafts
// end-to-end through the Hub (ptone/scion#8473):
//   - 404 while hub.artifacts_review_drafts is off;
//   - metadata only (no body, note, or carried text);
//   - caller isolation (user A never sees user B's or agent's drafts);
//   - unreadable artifacts and read-only artifacts are omitted with zero title leak;
//   - scoped UATs bounded to another project or lacking artifact:read/create see no rows.
func TestArtifactsReviewDraftsListRoute(t *testing.T) {
	srv, s := testServer(t)
	enableArtifactsForTest(t, srv)
	db, err := sql.Open("sqlite", "file:"+filepath.Join(t.TempDir(), "review-drafts-list.db")+"?_pragma=busy_timeout(5000)")
	require.NoError(t, err)
	t.Cleanup(func() { _ = db.Close() })
	st := artifacts.NewStore(db, "sqlite")
	require.NoError(t, st.Init(context.Background()))
	srv.SetArtifactStore(st)

	ctx := context.Background()
	p1 := artifactProject(t, s, "drafts-list-p1")
	p2 := artifactProject(t, s, "drafts-list-p2")
	ownerAgent, ownerTok := artifactAgent(t, srv, s, p1.ID, "drafts-list-owner", AgentRoleBaseline)

	createTestUserWithProjectRole(t, s, tid("drafts-list-alice"), "alice-dl@test.com", p1.ID, store.ProjectRoleMember)
	alice, err := s.GetUser(ctx, tid("drafts-list-alice"))
	require.NoError(t, err)
	createTestUserWithProjectRole(t, s, tid("drafts-list-bob"), "bob-dl@test.com", p1.ID, store.ProjectRoleMember)
	bob, err := s.GetUser(ctx, tid("drafts-list-bob"))
	require.NoError(t, err)

	publish := func(projectID, name, title, body string) string {
		t.Helper()
		rec := doRawAgentRequest(t, srv, http.MethodPost, "/api/v1/artifacts?name="+name+"&title="+title+"&scope="+projectID, []byte(body), ownerTok)
		require.Equal(t, http.StatusCreated, rec.Code, rec.Body.String())
		return decodeArtifactID(t, rec)
	}
	artVisible := publish(p1.ID, "plan.md", "Visible-Plan", "# Plan\n")

	// Publish a second artifact in p2 owned by an agent in p2 (Alice is not a member of p2).
	_, p2OwnerTok := artifactAgent(t, srv, s, p2.ID, "drafts-list-p2-owner", AgentRoleBaseline)
	recP2 := doRawAgentRequest(t, srv, http.MethodPost, "/api/v1/artifacts?name=secret.md&title=Secret-P2-Artifact&scope="+p2.ID, []byte("# Secret\n"), p2OwnerTok)
	require.Equal(t, http.StatusCreated, recP2.Code, recP2.Body.String())
	artSecret := decodeArtifactID(t, recP2)

	// Grant Alice and Bob review on artVisible.
	now := time.Now().UTC()
	for _, u := range []*store.User{alice, bob} {
		_, err = db.Exec(`INSERT INTO artifact_grant (id, artifact_id, subject_kind, subject_ref, permission, created_at) VALUES (?, ?, ?, ?, ?, ?)`,
			"g-dl-"+u.ID, artVisible, artifacts.SubjectPrincipal, artifacts.PrincipalRef(artifacts.PrincipalKindUser, u.ID), artifacts.GrantReview,
			now.Format("2006-01-02T15:04:05.000000000Z07:00"))
		require.NoError(t, err)
	}

	// Seed drafts: Alice on artVisible and artSecret (which she cannot read),
	// Bob on artVisible, and ownerAgent on artVisible.
	_, _, err = st.PutReviewDraft(ctx, artifacts.ReviewDraft{
		ArtifactID: artVisible, PrincipalKind: artifacts.PrincipalKindUser, PrincipalRef: alice.ID,
		BaseSeq: 1, EntryPath: "plan.md", Body: "ALICE-SECRET-BODY", Note: "ALICE-SECRET-NOTE",
	}, 0, now.Add(-time.Minute), artifacts.MaxDraftsPerPrincipal)
	require.NoError(t, err)
	_, _, err = st.PutReviewDraft(ctx, artifacts.ReviewDraft{
		ArtifactID: artSecret, PrincipalKind: artifacts.PrincipalKindUser, PrincipalRef: alice.ID,
		BaseSeq: 1, EntryPath: "secret.md", Body: "ALICE-P2-BODY",
	}, 0, now, artifacts.MaxDraftsPerPrincipal)
	require.NoError(t, err)
	_, _, err = st.PutReviewDraft(ctx, artifacts.ReviewDraft{
		ArtifactID: artVisible, PrincipalKind: artifacts.PrincipalKindUser, PrincipalRef: bob.ID,
		BaseSeq: 1, EntryPath: "plan.md", Body: "BOB-SECRET-BODY",
	}, 0, now, artifacts.MaxDraftsPerPrincipal)
	require.NoError(t, err)
	_, _, err = st.PutReviewDraft(ctx, artifacts.ReviewDraft{
		ArtifactID: artVisible, PrincipalKind: artifacts.PrincipalKindAgent, PrincipalRef: ownerAgent.ID,
		BaseSeq: 1, EntryPath: "plan.md", Body: "AGENT-SECRET-BODY",
	}, 0, now, artifacts.MaxDraftsPerPrincipal)
	require.NoError(t, err)

	const listURL = "/api/v1/artifacts/review-drafts"

	// Experiment off -> 404.
	setReviewDraftsForTest(t, srv, false)
	require.False(t, srv.experimentEnabled(experiments.ArtifactsReviewDrafts))
	rec := userArtifactRequest(t, srv, alice, http.MethodGet, listURL, nil)
	assert.Equal(t, http.StatusNotFound, rec.Code)

	// Enable hub.artifacts_review_drafts.
	setReviewDraftsForTest(t, srv, true)

	// Alice sees only artVisible; artSecret title and draft bodies never leak.
	rec = userArtifactRequest(t, srv, alice, http.MethodGet, listURL, nil)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	raw := rec.Body.String()
	assert.NotContains(t, raw, "ALICE-SECRET-BODY")
	assert.NotContains(t, raw, "ALICE-SECRET-NOTE")
	assert.NotContains(t, raw, "BOB-SECRET-BODY")
	assert.NotContains(t, raw, "AGENT-SECRET-BODY")
	assert.NotContains(t, raw, "Secret-P2-Artifact")
	assert.NotContains(t, raw, artSecret)
	var listResp artifacts.ReviewDraftListResponse
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &listResp))
	require.Len(t, listResp.Drafts, 1)
	assert.Equal(t, artVisible, listResp.Drafts[0].ArtifactID)
	assert.Equal(t, "Visible-Plan", listResp.Drafts[0].Title)
	assert.Equal(t, "plan.md", listResp.Drafts[0].Entry)
	assert.Equal(t, 1, listResp.Drafts[0].Base)
	assert.Equal(t, 1, listResp.Drafts[0].Rev)

	// Agent sees only its own draft on artVisible.
	recAgent := doRawAgentRequest(t, srv, http.MethodGet, listURL, nil, ownerTok)
	require.Equal(t, http.StatusOK, recAgent.Code, recAgent.Body.String())
	var agentResp artifacts.ReviewDraftListResponse
	require.NoError(t, json.Unmarshal(recAgent.Body.Bytes(), &agentResp))
	require.Len(t, agentResp.Drafts, 1)
	assert.Equal(t, artVisible, agentResp.Drafts[0].ArtifactID)
	assert.NotContains(t, recAgent.Body.String(), "AGENT-SECRET-BODY")

	// Scoped UAT bounded to p2 (or lacking artifact:create) gets 200 with empty list.
	aliceSession := NewAuthenticatedUser(alice.ID, alice.Email, alice.DisplayName, alice.Role, "session")
	uatOtherProject := artifactTestUAT(t, aliceSession, p2.ID, "artifact:read", "artifact:create")
	recUAT := identityArtifactRequest(t, srv, uatOtherProject, http.MethodGet, listURL, nil)
	require.Equal(t, http.StatusOK, recUAT.Code, recUAT.Body.String())
	var uatResp artifacts.ReviewDraftListResponse
	require.NoError(t, json.Unmarshal(recUAT.Body.Bytes(), &uatResp))
	assert.Empty(t, uatResp.Drafts)
	assert.NotContains(t, recUAT.Body.String(), "Visible-Plan")

	uatReadOnly := artifactTestUAT(t, aliceSession, p1.ID, "artifact:read")
	recUATRO := identityArtifactRequest(t, srv, uatReadOnly, http.MethodGet, listURL, nil)
	require.Equal(t, http.StatusOK, recUATRO.Code, recUATRO.Body.String())
	var uatROResp artifacts.ReviewDraftListResponse
	require.NoError(t, json.Unmarshal(recUATRO.Body.Bytes(), &uatROResp))
	assert.Empty(t, uatROResp.Drafts)

	uatFull := artifactTestUAT(t, aliceSession, p1.ID, "artifact:read", "artifact:create")
	recUATFull := identityArtifactRequest(t, srv, uatFull, http.MethodGet, listURL, nil)
	require.Equal(t, http.StatusOK, recUATFull.Code, recUATFull.Body.String())
	var uatFullResp artifacts.ReviewDraftListResponse
	require.NoError(t, json.Unmarshal(recUATFull.Body.Bytes(), &uatFullResp))
	require.Len(t, uatFullResp.Drafts, 1)
	assert.Equal(t, artVisible, uatFullResp.Drafts[0].ArtifactID)
}
