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
	"net/http"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/artifacts"
	"github.com/GoogleCloudPlatform/scion/pkg/messages"
	"github.com/GoogleCloudPlatform/scion/pkg/messaging"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestArtifactsReviewOnRoutes: a project member with a review grant
// (ptone/scion#4538) reviews an agent's artifact through the hub routes;
// GET states canReview and not canPublish, and a publish version is
// refused with review_only. A review with an unmarked
// edit is refused with 422 and announces nothing; an accepted review
// becomes current, ?resolve=clean returns the parent, and the owning agent
// receives one artifact-review system notice from the hub whose body names
// the version and how to fetch it.
func TestArtifactsReviewOnRoutes(t *testing.T) {
	srv, s := testServer(t)
	enableArtifactsForTest(t, srv)
	// A store on a database this test can also write grants to.
	db, err := sql.Open("sqlite", "file:"+filepath.Join(t.TempDir(), "review.db")+"?_pragma=busy_timeout(5000)")
	require.NoError(t, err)
	t.Cleanup(func() { _ = db.Close() })
	st := artifacts.NewStore(db, "sqlite")
	require.NoError(t, st.Init(context.Background()))
	srv.SetArtifactStore(st)
	dispatcher := &recordingDispatcher{}
	srv.SetDispatcher(dispatcher)

	ctx := context.Background()
	p1 := artifactProject(t, s, "review-p1")
	owner, ownerTok := artifactAgent(t, srv, s, p1.ID, "review-owner", AgentRoleBaseline)
	createTestUserWithProjectRole(t, s, tid("art-reviewer"), "art-reviewer@test.com", p1.ID, store.ProjectRoleMember)
	reviewer, err := s.GetUser(ctx, tid("art-reviewer"))
	require.NoError(t, err)

	const parent = "# Plan\n\nWe ship in Q3.\n"
	manifest := func(kind, key, body string) []byte {
		sum := sha256.Sum256([]byte(body))
		b, err := json.Marshal(artifacts.CreateVersionRequest{Kind: kind, Key: key, Entry: "plan.md",
			Files: []artifacts.ManifestFile{{Path: "plan.md", Size: int64(len(body)), SHA256: hex.EncodeToString(sum[:])}}})
		require.NoError(t, err)
		return b
	}
	// The owner agent publishes v1.
	rec := doRawAgentRequest(t, srv, http.MethodPost, "/api/v1/artifacts", manifest("", "plan", parent), ownerTok)
	require.Equal(t, http.StatusCreated, rec.Code, rec.Body.String())
	var pend artifacts.PendingVersionResponse
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &pend))
	id := pend.Artifact.ID
	require.Equal(t, http.StatusNoContent, doRawAgentRequest(t, srv, http.MethodPut, "/api/v1/artifacts/"+id+"/versions/1/files/plan.md", []byte(parent), ownerTok).Code)
	require.Equal(t, http.StatusOK, doRawAgentRequest(t, srv, http.MethodPost, "/api/v1/artifacts/"+id+"/versions/1/finalize", nil, ownerTok).Code)

	_, err = db.Exec(`INSERT INTO artifact_grant (id, artifact_id, subject_kind, subject_ref, permission, created_at) VALUES (?, ?, ?, ?, ?, ?)`,
		"g-review", id, artifacts.SubjectPrincipal, artifacts.PrincipalRef(artifacts.PrincipalKindUser, reviewer.ID), artifacts.GrantReview,
		time.Now().UTC().Format("2006-01-02T15:04:05.000000000Z07:00"))
	require.NoError(t, err)

	rec = userArtifactRequest(t, srv, reviewer, http.MethodGet, "/api/v1/artifacts/"+id, nil)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	var caps artifacts.ArtifactResponse
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &caps))
	assert.True(t, caps.CanReview, "canReview")
	assert.False(t, caps.CanPublish, "canPublish")
	rec = userArtifactRequest(t, srv, reviewer, http.MethodPost, "/api/v1/artifacts/"+id+"/versions", manifest("", "", "# Replaced\n"))
	require.Equal(t, http.StatusForbidden, rec.Code, rec.Body.String())
	assert.Contains(t, rec.Body.String(), artifacts.CodeReviewOnly)

	review := func(body string) *httpRecorder {
		t.Helper()
		rec := userArtifactRequest(t, srv, reviewer, http.MethodPost, "/api/v1/artifacts/"+id+"/versions", manifest(artifacts.VersionKindReview, "", body))
		require.Equal(t, http.StatusCreated, rec.Code, rec.Body.String())
		var p artifacts.PendingVersionResponse
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &p))
		base := fmt.Sprintf("/api/v1/artifacts/%s/versions/%d", id, p.Version.Seq)
		require.Equal(t, http.StatusNoContent, userArtifactRequest(t, srv, reviewer, http.MethodPut, base+"/files/plan.md", []byte(body)).Code)
		// Both reviews are made against v1, the current version.
		fin := userArtifactRequest(t, srv, reviewer, http.MethodPost, base+"/finalize", []byte(`{"base":1}`))
		return &httpRecorder{code: fin.Code, body: fin.Body.String()}
	}

	rejected := review("# Plan\n\nWe ship in Q4.{>>sure?<<}\n")
	require.Equal(t, http.StatusUnprocessableEntity, rejected.code, rejected.body)
	assert.Contains(t, rejected.body, artifacts.CodeUnmarkedChanges)

	accepted := review("# Plan\n\nWe {~~ship~>launch~~} in Q3.\n")
	require.Equal(t, http.StatusOK, accepted.code, accepted.body)
	assert.Contains(t, accepted.body, `"currentSeq":3`)

	rec = userArtifactRequest(t, srv, reviewer, http.MethodGet, "/api/v1/artifacts/"+id+"/files/plan.md?resolve=clean", nil)
	require.Equal(t, http.StatusOK, rec.Code)
	assert.Equal(t, parent, rec.Body.String())
	assert.Equal(t, "clean", rec.Header().Get(artifacts.HeaderResolve))

	require.Eventually(t, func() bool { return len(dispatcher.getCalls()) > 0 }, 5*time.Second, 10*time.Millisecond)
	time.Sleep(50 * time.Millisecond)
	calls := dispatcher.getCalls()
	require.Len(t, calls, 1, "one notice, for the accepted review only")
	c := calls[0]
	assert.Equal(t, owner.ID, c.Agent.ID)
	m := c.StructuredMessage
	require.NotNil(t, m)
	assert.Equal(t, messages.TypeSystem, m.Type)
	assert.Equal(t, "system", m.Sender)
	assert.Equal(t, messages.SystemCategoryArtifactReview, m.Metadata["system_category"])
	assert.Empty(t, m.Metadata[artifacts.MessageMetadataKey], "the reference travels in the body, not the admitted metadata key")
	ref := artifacts.FormatRef(id, 3)
	assert.Contains(t, m.Msg, "A review (v3, by a user) was published")
	assert.Contains(t, m.Msg, "Artifact: v3 - scion artifact get "+ref)
	assert.Contains(t, m.Msg, "Without the marks: scion artifact get "+ref+" --clean\nReview comments: scion artifact comments "+ref+"\n")
	assert.Contains(t, m.Msg, "scion artifact publish <file> --version-of "+artifacts.FormatRef(id, 0))
	assert.False(t, strings.Contains(m.Msg, reviewer.Email) || strings.Contains(m.Msg, reviewer.ID), "the notice names no reviewer identity")

	// Structured event carries reviewer identity and artifact context in the
	// rendered delivery envelope without altering the human-readable msg body.
	var ev messaging.EventBody
	require.NoError(t, json.Unmarshal(m.Event, &ev))
	assert.Equal(t, messaging.EventArtifactReview, ev.Type)
	assert.Equal(t, "artifact:"+id, ev.Subject)
	assert.Equal(t, id, ev.Attributes["artifact_id"])
	assert.Equal(t, "3", ev.Attributes["version_seq"])
	assert.Equal(t, artifacts.PrincipalKindUser, ev.Attributes["reviewer_kind"])
	assert.Equal(t, reviewer.ID, ev.Attributes["reviewer_id"])
	assert.Equal(t, reviewer.Email, ev.Attributes["reviewer_email"])
	assert.NotContains(t, ev.Attributes, "reviewer_name")
	assert.Empty(t, ev.Lists)
	assert.Contains(t, m.DeliveryText, `"reviewer_email": "`+reviewer.Email+`"`)
	assert.Contains(t, m.DeliveryText, `"reviewer_id": "`+reviewer.ID+`"`)
	assert.Contains(t, m.DeliveryText, `"artifact_id": "`+id+`"`)
}

func TestBuildArtifactReviewEvent_AgentAndNegativeCases(t *testing.T) {
	srv, s := testServer(t)
	ctx := context.Background()
	p := artifactProject(t, s, "rev-event-p")
	revAgent, _ := artifactAgent(t, srv, s, p.ID, "rev-agent-slug", AgentRoleBaseline)
	artID := "11111111-1111-1111-1111-111111111111"

	cleanUser := &store.User{
		ID: tid("rev-clean-user"), Email: "clean-reviewer@test.example", DisplayName: "Clean Reviewer",
		Role: store.UserRoleMember, Status: store.UserStatusActive, Created: time.Now(),
	}
	require.NoError(t, s.CreateUser(ctx, cleanUser))

	t.Run("ordinary user email passes", func(t *testing.T) {
		ev := buildArtifactReviewEvent(ctx, srv, artID, 3, artifacts.PrincipalKindUser, cleanUser.ID, nil)
		require.NotNil(t, ev)
		assert.Equal(t, cleanUser.ID, ev.Attributes["reviewer_id"])
		assert.Equal(t, cleanUser.Email, ev.Attributes["reviewer_email"])
	})

	t.Run("user email with control, bidi, or over-cap runes is omitted", func(t *testing.T) {
		badEmails := []struct {
			id    string
			email string
		}{
			{tid("rev-ctrl-email"), "bad\x1b@test.example"},
			{tid("rev-bidi-email"), "bad\u202e@test.example"},
			{tid("rev-long-email"), strings.Repeat("a", noticeLabelMaxRunes) + "@test.example"},
		}
		for _, tc := range badEmails {
			u := &store.User{
				ID: tc.id, Email: tc.email, DisplayName: "Bad Email",
				Role: store.UserRoleMember, Status: store.UserStatusActive, Created: time.Now(),
			}
			require.NoError(t, s.CreateUser(ctx, u))
			ev := buildArtifactReviewEvent(ctx, srv, artID, 3, artifacts.PrincipalKindUser, u.ID, nil)
			require.NotNil(t, ev)
			assert.Equal(t, u.ID, ev.Attributes["reviewer_id"])
			assert.NotContains(t, ev.Attributes, "reviewer_email", "email %q must be omitted", tc.email)
		}
	})

	t.Run("agent reviewer on owner notice", func(t *testing.T) {
		ev := buildArtifactReviewEvent(ctx, srv, artID, 4, artifacts.PrincipalKindAgent, revAgent.ID, nil)
		require.NotNil(t, ev)
		assert.Equal(t, messaging.EventArtifactReview, ev.Type)
		assert.Equal(t, "artifact:"+artID, ev.Subject)
		assert.Equal(t, artID, ev.Attributes["artifact_id"])
		assert.Equal(t, "4", ev.Attributes["version_seq"])
		assert.Equal(t, artifacts.PrincipalKindAgent, ev.Attributes["reviewer_kind"])
		assert.Equal(t, revAgent.ID, ev.Attributes["reviewer_id"])
		assert.Equal(t, revAgent.Slug, ev.Attributes["reviewer_name"])
		assert.NotContains(t, ev.Attributes, "reviewer_email")
		assert.Empty(t, ev.Lists)
	})

	t.Run("agent name with control runes is cleaned or omitted if empty", func(t *testing.T) {
		dirtyAgent := &store.Agent{
			ID: tid("rev-dirty-agent"), Slug: "bot\x1b\u202e-clean", Name: "Dirty Bot",
			ProjectID: p.ID,
		}
		require.NoError(t, s.CreateAgent(ctx, dirtyAgent))
		ev := buildArtifactReviewEvent(ctx, srv, artID, 4, artifacts.PrincipalKindAgent, dirtyAgent.ID, nil)
		require.NotNil(t, ev)
		assert.Equal(t, "bot-clean", ev.Attributes["reviewer_name"])

		emptyAfterClean := &store.Agent{
			ID: tid("rev-empty-agent"), Slug: "\x1b\r\n\u202e", Name: "\x1b\u2028 ",
			ProjectID: p.ID,
		}
		require.NoError(t, s.CreateAgent(ctx, emptyAfterClean))
		evEmpty := buildArtifactReviewEvent(ctx, srv, artID, 4, artifacts.PrincipalKindAgent, emptyAfterClean.ID, nil)
		require.NotNil(t, evEmpty)
		assert.Equal(t, emptyAfterClean.ID, evEmpty.Attributes["reviewer_id"])
		assert.NotContains(t, evEmpty.Attributes, "reviewer_name")
	})

	t.Run("mention with multiple comment indexes", func(t *testing.T) {
		ev := buildArtifactReviewEvent(ctx, srv, artID, 5, artifacts.PrincipalKindAgent, revAgent.ID, []int{2, 5})
		require.NotNil(t, ev)
		assert.Equal(t, []string{"2", "5"}, ev.Lists["comment_indexes"])
	})

	t.Run("unknown reviewer kind omits reviewer attributes", func(t *testing.T) {
		ev := buildArtifactReviewEvent(ctx, srv, artID, 6, "unknown", "some-ref", nil)
		require.NotNil(t, ev)
		assert.NotContains(t, ev.Attributes, "reviewer_kind")
		assert.NotContains(t, ev.Attributes, "reviewer_id")
		assert.NotContains(t, ev.Attributes, "reviewer_email")
		assert.NotContains(t, ev.Attributes, "reviewer_name")
	})

	t.Run("missing user omits reviewer_email but keeps reviewer_kind and reviewer_id", func(t *testing.T) {
		ev := buildArtifactReviewEvent(ctx, srv, artID, 7, artifacts.PrincipalKindUser, "missing-user-id", nil)
		require.NotNil(t, ev)
		assert.Equal(t, artifacts.PrincipalKindUser, ev.Attributes["reviewer_kind"])
		assert.Equal(t, "missing-user-id", ev.Attributes["reviewer_id"])
		assert.NotContains(t, ev.Attributes, "reviewer_email")
	})
}

type httpRecorder struct {
	code int
	body string
}

// reviewNoticePanicDispatcher panics when asked to deliver a message, after saying
// it was asked.
type reviewNoticePanicDispatcher struct {
	recordingDispatcher
	asked chan struct{}
}

func (d *reviewNoticePanicDispatcher) DispatchAgentMessage(context.Context, *store.Agent, string, bool, *messages.StructuredMessage) error {
	close(d.asked)
	panic("dispatch failed")
}

// TestArtifactReviewNoticeRecoversPanic: a panic while sending a review
// notice is recovered in its goroutine instead of crashing the hub (an
// unrecovered panic in a goroutine ends the test binary).
func TestArtifactReviewNoticeRecoversPanic(t *testing.T) {
	srv, s := testServer(t)
	p := artifactProject(t, s, "notice-panic")
	owner, _ := artifactAgent(t, srv, s, p.ID, "notice-owner", AgentRoleBaseline)
	d := &reviewNoticePanicDispatcher{asked: make(chan struct{})}
	srv.SetDispatcher(d)
	srv.notifyArtifactReview(context.Background(), artifacts.ReviewNotice{
		ArtifactID: "a", Seq: 2, OwnerKind: artifacts.PrincipalKindAgent, OwnerRef: owner.ID,
		ReviewerKind: artifacts.PrincipalKindUser, ReviewerRef: "u",
	})
	select {
	case <-d.asked:
	case <-time.After(5 * time.Second):
		t.Fatal("the notice was not dispatched")
	}
	// Give the goroutine time to unwind; reaching the end is the test.
	time.Sleep(200 * time.Millisecond)
}
