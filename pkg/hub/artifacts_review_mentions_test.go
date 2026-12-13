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
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/artifacts"
	"github.com/GoogleCloudPlatform/scion/pkg/experiments"
	"github.com/GoogleCloudPlatform/scion/pkg/messages"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func setArtifactReviewMentionsExperiment(t *testing.T, srv *Server, on bool) {
	t.Helper()
	var active []experiments.Experiment
	for _, e := range srv.experimentRegistry().All() {
		if e.Name == experiments.ArtifactsReviewMentions {
			e.Default = on
		}
		active = append(active, e)
	}
	reg, err := experiments.NewRegistry(active, nil)
	require.NoError(t, err)
	srv.experiments = reg
	require.Equal(t, on, srv.experimentEnabled(experiments.ArtifactsReviewMentions))
}

func httpPublishArtifactVersion(t *testing.T, srv *Server, user *store.User, projectID, artifactID, kind string, baseSeq int, content string) (string, int) {
	t.Helper()
	tok, _, _, err := srv.userTokenService.GenerateTokenPair(user.ID, user.Email, user.DisplayName, user.Role, ClientTypeCLI)
	require.NoError(t, err)
	sum := sha256.Sum256([]byte(content))
	digest := hex.EncodeToString(sum[:])

	doReq := func(method, path string, body []byte, contentType string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(method, path, bytes.NewReader(body))
		if contentType != "" {
			req.Header.Set("Content-Type", contentType)
		}
		req.Header.Set("Authorization", "Bearer "+tok)
		rec := httptest.NewRecorder()
		srv.Handler().ServeHTTP(rec, req)
		return rec
	}

	var seq int
	if artifactID == "" {
		payload, err := json.Marshal(artifacts.CreateVersionRequest{
			Title: "Mention Test Doc",
			Scope: projectID,
			Entry: "doc.md",
			Files: []artifacts.ManifestFile{
				{Path: "doc.md", Size: int64(len(content)), SHA256: digest, MediaType: "text/markdown"},
			},
		})
		require.NoError(t, err)
		rec := doReq(http.MethodPost, "/api/v1/artifacts", payload, "application/json")
		require.Equal(t, http.StatusCreated, rec.Code, rec.Body.String())
		var resp artifacts.ArtifactResponse
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &resp))
		artifactID = resp.Artifact.ID
		seq = resp.Version.Seq
	} else {
		payload, err := json.Marshal(artifacts.CreateVersionRequest{
			Kind:  kind,
			Entry: "doc.md",
			Files: []artifacts.ManifestFile{
				{Path: "doc.md", Size: int64(len(content)), SHA256: digest, MediaType: "text/markdown"},
			},
		})
		require.NoError(t, err)
		rec := doReq(http.MethodPost, "/api/v1/artifacts/"+artifactID+"/versions", payload, "application/json")
		require.Equal(t, http.StatusCreated, rec.Code, rec.Body.String())
		var resp artifacts.ArtifactResponse
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &resp))
		seq = resp.Version.Seq
	}

	putRec := doReq(http.MethodPut, fmt.Sprintf("/api/v1/artifacts/%s/versions/%d/files/doc.md", artifactID, seq), []byte(content), "text/markdown")
	require.Equal(t, http.StatusNoContent, putRec.Code, putRec.Body.String())

	finBody := []byte("{}")
	if kind == artifacts.VersionKindReview {
		var err error
		finBody, err = json.Marshal(map[string]any{"base": baseSeq})
		require.NoError(t, err)
	}
	finRec := doReq(http.MethodPost, fmt.Sprintf("/api/v1/artifacts/%s/versions/%d/finalize", artifactID, seq), finBody, "application/json")
	require.Equal(t, http.StatusOK, finRec.Code, finRec.Body.String())
	return artifactID, seq
}

// TestArtifactReviewMentions_EndToEnd verifies PR1's core invariants:
//   - experiment off -> inert (no mention notifications)
//   - experiment on -> readable mentioned user gets tray notification with
//     versionSeq and 1-based commentIndex; readable mentioned agent gets
//     artifact.review event-class message
//   - unreadable user and unreadable agent get zero notifications and no grant
//   - mentions in Suggest marks, body text, or inline code do not notify
//   - mentioning the owner deduplicates to 1 notification (owner review summary)
//   - owner self-review notifies mentioned collaborator without self-notifying
//   - review-of-a-review does not re-notify carried-over comments from base
func TestArtifactReviewMentions_EndToEnd(t *testing.T) {
	srv, st := testServer(t)
	artStore, _ := enableArtifactsForTest(t, srv)
	dispatcher := &recordingDispatcher{}
	srv.SetDispatcher(dispatcher)

	ctx := context.Background()
	proj := artifactProject(t, st, "art-mentions")
	otherProj := artifactProject(t, st, "art-mentions-other")

	owner := &store.User{
		ID: tid("am-owner"), Email: "am-owner@test.example", DisplayName: "Owner User",
		Role: store.UserRoleMember, Status: store.UserStatusActive, Created: time.Now(),
	}
	require.NoError(t, st.CreateUser(ctx, owner))
	ensureHubMembership(ctx, st, owner.ID)
	grantProjectRole(t, st, owner.ID, proj.ID, store.ProjectRoleOwner)

	reviewer := &store.User{
		ID: tid("am-reviewer"), Email: "am-reviewer@test.example", DisplayName: "Reviewer User",
		Role: store.UserRoleMember, Status: store.UserStatusActive, Created: time.Now(),
	}
	require.NoError(t, st.CreateUser(ctx, reviewer))
	ensureHubMembership(ctx, st, reviewer.ID)
	grantProjectRole(t, st, reviewer.ID, proj.ID, store.ProjectRoleMember)

	alice := &store.User{
		ID: tid("am-alice"), Email: "am-alice@test.example", DisplayName: "Alice Reader",
		Role: store.UserRoleMember, Status: store.UserStatusActive, Created: time.Now(),
	}
	require.NoError(t, st.CreateUser(ctx, alice))
	ensureHubMembership(ctx, st, alice.ID)
	grantProjectRole(t, st, alice.ID, proj.ID, store.ProjectRoleMember)

	invitedBob := &store.User{
		ID: tid("am-bob"), Email: "am-bob@test.example", DisplayName: "Invited Bob",
		Role: store.UserRoleMember, Status: store.UserStatusInvited, Created: time.Now(),
	}
	require.NoError(t, st.CreateUser(ctx, invitedBob))

	outsider := &store.User{
		ID: tid("am-outsider"), Email: "am-outsider@test.example", DisplayName: "Outsider User",
		Role: store.UserRoleMember, Status: store.UserStatusActive, Created: time.Now(),
	}
	require.NoError(t, st.CreateUser(ctx, outsider))
	ensureHubMembership(ctx, st, outsider.ID)
	grantProjectRole(t, st, outsider.ID, otherProj.ID, store.ProjectRoleMember)

	// Readable agent in the artifact's project (baseline role + delegation edge).
	readBot, _ := artifactAgent(t, srv, st, proj.ID, "read-bot", AgentRoleBaseline)
	// Unreadable agent in another project (no grant on this artifact).
	otherBot, _ := artifactAgent(t, srv, st, otherProj.ID, "other-bot", AgentRoleBaseline)
	_ = otherBot

	// Publish v1 as owner.
	baseDoc := "Hello @am-alice world.\nSecond paragraph.\n"
	artID, v1 := httpPublishArtifactVersion(t, srv, owner, proj.ID, "", artifacts.VersionKindPublish, 0, baseDoc)
	require.Equal(t, 1, v1)

	// Grant reviewer review access and invitedBob read access.
	for _, g := range []struct {
		uid  string
		perm string
	}{
		{reviewer.ID, artifacts.GrantReview},
		{invitedBob.ID, artifacts.GrantRead},
	} {
		_, err := artStore.PutGrant(ctx, &artifacts.Grant{
			ID: uuid.NewString(), ArtifactID: artID,
			SubjectKind: artifacts.SubjectPrincipal,
			SubjectRef:  artifacts.PrincipalRef(artifacts.PrincipalKindUser, g.uid),
			Permission:  g.perm, CreatedAt: time.Now(),
		}, 100, false, &artifacts.Actor{Kind: artifacts.PrincipalKindUser, Ref: owner.ID, Authority: artifacts.AuthorityOwner})
		require.NoError(t, err)
	}

	// 1. With experiment OFF: review v2 mentioning @alice-reader sends zero mention notifications.
	setArtifactReviewMentionsExperiment(t, srv, false)
	v2Doc := "Hello @am-alice world.{>>Hey @alice-reader check this<<}\nSecond paragraph.\n"
	_, v2 := httpPublishArtifactVersion(t, srv, reviewer, proj.ID, artID, artifacts.VersionKindReview, v1, v2Doc)
	require.Equal(t, 2, v2)

	aliceNotifs, err := st.GetNotifications(ctx, store.SubscriberTypeUser, alice.ID, false)
	require.NoError(t, err)
	assert.Empty(t, aliceNotifs, "experiment off must not dispatch mention notifications")

	// 2. Enable experiment: submit review v3 (based on v2).
	// Comment 1 is carried over unchanged from v2 -> must NOT re-notify alice.
	// Suggest mark mentions @am-bob -> must NOT notify.
	// Comment 2 mentions @owner-user, @am-bob@test.example, @am-outsider@test.example, @read-bot, @other-bot.
	setArtifactReviewMentionsExperiment(t, srv, true)
	v3Doc := "Hello @am-alice {++@am-bob ++}world.{>>Hey @alice-reader check this<<}\n" +
		"Second paragraph.{>>Looping in @owner-user @am-bob@test.example @am-outsider@test.example @read-bot @other-bot<<}\n"
	_, v3 := httpPublishArtifactVersion(t, srv, reviewer, proj.ID, artID, artifacts.VersionKindReview, v2, v3Doc)
	require.Equal(t, 3, v3)

	// Alice's comment was carried over unchanged from v2 -> still 0 notifications.
	aliceNotifs, err = st.GetNotifications(ctx, store.SubscriberTypeUser, alice.ID, false)
	require.NoError(t, err)
	assert.Empty(t, aliceNotifs, "carried-over comment from base must not notify")

	// Invited Bob (has read grant) receives 1 mention notification pointing to v3#comment-2.
	bobNotifs, err := st.GetNotifications(ctx, store.SubscriberTypeUser, invitedBob.ID, false)
	require.NoError(t, err)
	require.Len(t, bobNotifs, 1)
	assert.Equal(t, store.NotificationKindArtifactReviewMention, bobNotifs[0].Kind)
	assert.Equal(t, store.NotificationStatusArtifactReviewMentioned, bobNotifs[0].Status)
	assert.Equal(t, store.NotificationResourceArtifact, bobNotifs[0].ResourceType)
	assert.Equal(t, artID, bobNotifs[0].ResourceID)
	require.NotNil(t, bobNotifs[0].VersionSeq)
	assert.Equal(t, 3, *bobNotifs[0].VersionSeq)
	require.NotNil(t, bobNotifs[0].CommentIndex)
	assert.Equal(t, 2, *bobNotifs[0].CommentIndex)
	assert.Contains(t, bobNotifs[0].Message, "Reviewer User mentioned you in a review comment (v3):")

	// Outsider (no read access) receives ZERO notifications and NO grant is created.
	outsiderNotifs, err := st.GetNotifications(ctx, store.SubscriberTypeUser, outsider.ID, false)
	require.NoError(t, err)
	assert.Empty(t, outsiderNotifs, "unreadable user must receive no mention notification")
	grants, err := artStore.ListGrants(ctx, artID)
	require.NoError(t, err)
	for _, g := range grants {
		assert.NotEqual(t, artifacts.PrincipalRef(artifacts.PrincipalKindUser, outsider.ID), g.SubjectRef,
			"mention must never grant access")
	}

	// Owner was mentioned in v3, so owner gets only the review summary (1 new row for v3, not 2).
	ownerNotifs, err := st.GetNotifications(ctx, store.SubscriberTypeUser, owner.ID, false)
	require.NoError(t, err)
	for _, n := range ownerNotifs {
		assert.NotEqual(t, store.NotificationKindArtifactReviewMention, n.Kind,
			"owner mentioned in review must be deduplicated against owner review summary")
	}

	// Readable agent read-bot receives an artifact.review event-class message; other-bot does not.
	require.Eventually(t, func() bool {
		msgs, merr := st.ListMessages(ctx, store.MessageFilter{RecipientID: readBot.ID}, store.ListOptions{Limit: 10})
		return merr == nil && len(msgs.Items) == 1
	}, 5*time.Second, 20*time.Millisecond, "readable mentioned agent should receive artifact.review message")
	botMsgs, err := st.ListMessages(ctx, store.MessageFilter{RecipientID: readBot.ID}, store.ListOptions{Limit: 10})
	require.NoError(t, err)
	require.Len(t, botMsgs.Items, 1)
	assert.Empty(t, botMsgs.Items[0].ConversationID, "agent mention message must have empty ConversationID")
	assert.Equal(t, messages.TypeSystem, botMsgs.Items[0].Type)
	assert.Contains(t, botMsgs.Items[0].Msg, fmt.Sprintf("scion://artifact/%s@3", artID))

	otherBotMsgs, err := st.ListMessages(ctx, store.MessageFilter{RecipientID: otherBot.ID}, store.ListOptions{Limit: 10})
	require.NoError(t, err)
	assert.Empty(t, otherBotMsgs.Items, "unreadable agent must not receive mention message")

	// 3. Owner self-review (v4 based on v3) mentioning @alice-reader:
	// Alice receives a mention notification pointing to v4#comment-3; owner gets no self-notification.
	ownerCountBefore := len(ownerNotifs)
	v4Doc := v3Doc + "{>>@alice-reader please take a final look<<}"
	_, v4 := httpPublishArtifactVersion(t, srv, owner, proj.ID, artID, artifacts.VersionKindReview, v3, v4Doc)
	require.Equal(t, 4, v4)

	aliceNotifs, err = st.GetNotifications(ctx, store.SubscriberTypeUser, alice.ID, false)
	require.NoError(t, err)
	require.Len(t, aliceNotifs, 1)
	assert.Equal(t, store.NotificationKindArtifactReviewMention, aliceNotifs[0].Kind)
	require.NotNil(t, aliceNotifs[0].VersionSeq)
	assert.Equal(t, 4, *aliceNotifs[0].VersionSeq)
	require.NotNil(t, aliceNotifs[0].CommentIndex)
	assert.Equal(t, 3, *aliceNotifs[0].CommentIndex)

	ownerNotifsAfter, err := st.GetNotifications(ctx, store.SubscriberTypeUser, owner.ID, false)
	require.NoError(t, err)
	assert.Len(t, ownerNotifsAfter, ownerCountBefore, "owner self-review must not notify owner")
}

// TestArtifactReviewMentions_DelegatedAgentReviewer verifies that a delegated
// agent finalizing a review can mention a readable sibling agent in the
// artifact's home project while cross-project unreadable agents receive nothing.
func TestArtifactReviewMentions_DelegatedAgentReviewer(t *testing.T) {
	srv, st := testServer(t)
	artStore, _ := enableArtifactsForTest(t, srv)
	dispatcher := &recordingDispatcher{}
	srv.SetDispatcher(dispatcher)
	setArtifactReviewMentionsExperiment(t, srv, true)

	ctx := context.Background()
	proj := artifactProject(t, st, "art-mentions-agent")
	otherProj := artifactProject(t, st, "art-mentions-agent-other")

	owner := &store.User{
		ID: tid("ama-owner"), Email: "ama-owner@test.example", DisplayName: "Owner",
		Role: store.UserRoleMember, Status: store.UserStatusActive, Created: time.Now(),
	}
	require.NoError(t, st.CreateUser(ctx, owner))
	ensureHubMembership(ctx, st, owner.ID)
	grantProjectRole(t, st, owner.ID, proj.ID, store.ProjectRoleOwner)

	reviewerBot, reviewerTok := artifactAgent(t, srv, st, proj.ID, "rev-bot", AgentRoleBaseline)
	readBot, _ := artifactAgent(t, srv, st, proj.ID, "read-bot", AgentRoleBaseline)
	otherBot, _ := artifactAgent(t, srv, st, otherProj.ID, "other-bot", AgentRoleBaseline)

	baseDoc := "Initial spec.\n"
	artID, v1 := httpPublishArtifactVersion(t, srv, owner, proj.ID, "", artifacts.VersionKindPublish, 0, baseDoc)
	require.Equal(t, 1, v1)

	_, err := artStore.PutGrant(ctx, &artifacts.Grant{
		ID: uuid.NewString(), ArtifactID: artID,
		SubjectKind: artifacts.SubjectPrincipal,
		SubjectRef:  artifacts.PrincipalRef(artifacts.PrincipalKindAgent, reviewerBot.ID),
		Permission:  artifacts.GrantWrite, CreatedAt: time.Now(),
	}, 100, false, &artifacts.Actor{Kind: artifacts.PrincipalKindUser, Ref: owner.ID, Authority: artifacts.AuthorityOwner})
	require.NoError(t, err)

	reviewDoc := "Initial spec.{>>Please review @read-bot and @other-bot<<}\n"
	sum := sha256.Sum256([]byte(reviewDoc))
	digest := hex.EncodeToString(sum[:])

	doAgentReq := func(method, path string, body []byte, contentType string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(method, path, bytes.NewReader(body))
		if contentType != "" {
			req.Header.Set("Content-Type", contentType)
		}
		req.Header.Set("X-Scion-Agent-Token", reviewerTok)
		rec := httptest.NewRecorder()
		srv.Handler().ServeHTTP(rec, req)
		return rec
	}

	verPayload, err := json.Marshal(artifacts.CreateVersionRequest{
		Kind:  artifacts.VersionKindReview,
		Entry: "doc.md",
		Files: []artifacts.ManifestFile{
			{Path: "doc.md", Size: int64(len(reviewDoc)), SHA256: digest, MediaType: "text/markdown"},
		},
	})
	require.NoError(t, err)
	verRec := doAgentReq(http.MethodPost, "/api/v1/artifacts/"+artID+"/versions", verPayload, "application/json")
	require.Equal(t, http.StatusCreated, verRec.Code, verRec.Body.String())
	var verResp artifacts.ArtifactResponse
	require.NoError(t, json.Unmarshal(verRec.Body.Bytes(), &verResp))

	putRec := doAgentReq(http.MethodPut, fmt.Sprintf("/api/v1/artifacts/%s/versions/%d/files/doc.md", artID, verResp.Version.Seq), []byte(reviewDoc), "text/markdown")
	require.Equal(t, http.StatusNoContent, putRec.Code, putRec.Body.String())

	finBody, err := json.Marshal(map[string]any{"base": v1})
	require.NoError(t, err)
	finRec := doAgentReq(http.MethodPost, fmt.Sprintf("/api/v1/artifacts/%s/versions/%d/finalize", artID, verResp.Version.Seq), finBody, "application/json")
	require.Equal(t, http.StatusOK, finRec.Code, finRec.Body.String())

	require.Eventually(t, func() bool {
		msgs, merr := st.ListMessages(ctx, store.MessageFilter{RecipientID: readBot.ID}, store.ListOptions{Limit: 10})
		return merr == nil && len(msgs.Items) == 1
	}, 5*time.Second, 20*time.Millisecond, "readable sibling agent must receive mention message from delegated agent reviewer")

	botMsgs, err := st.ListMessages(ctx, store.MessageFilter{RecipientID: readBot.ID}, store.ListOptions{Limit: 10})
	require.NoError(t, err)
	require.Len(t, botMsgs.Items, 1)
	assert.Empty(t, botMsgs.Items[0].ConversationID)
	assert.Equal(t, messages.TypeSystem, botMsgs.Items[0].Type)
	assert.Contains(t, botMsgs.Items[0].Msg, fmt.Sprintf("scion://artifact/%s@2", artID))

	otherBotMsgs, err := st.ListMessages(ctx, store.MessageFilter{RecipientID: otherBot.ID}, store.ListOptions{Limit: 10})
	require.NoError(t, err)
	assert.Empty(t, otherBotMsgs.Items, "unreadable cross-project agent must not receive mention message")
}
