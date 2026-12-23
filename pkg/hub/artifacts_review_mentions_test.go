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
	"github.com/GoogleCloudPlatform/scion/pkg/hub/artifactmentions"
	"github.com/GoogleCloudPlatform/scion/pkg/messages"
	"github.com/GoogleCloudPlatform/scion/pkg/messaging"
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
		return merr == nil && len(msgs.Items) == 1 && len(dispatcher.getCalls()) >= 1
	}, 5*time.Second, 20*time.Millisecond, "readable mentioned agent should receive artifact.review message")
	botMsgs, err := st.ListMessages(ctx, store.MessageFilter{RecipientID: readBot.ID}, store.ListOptions{Limit: 10})
	require.NoError(t, err)
	require.Len(t, botMsgs.Items, 1)
	assert.Empty(t, botMsgs.Items[0].ConversationID, "agent mention message must have empty ConversationID")
	assert.Equal(t, messages.TypeSystem, botMsgs.Items[0].Type)
	assert.Contains(t, botMsgs.Items[0].Msg, fmt.Sprintf("scion://artifact/%s@3", artID))

	// Verify structured artifact.review event payload for user reviewer mention.
	var mentionCall *dispatchCall
	for i := range dispatcher.getCalls() {
		c := dispatcher.getCalls()[i]
		if c.Agent != nil && c.Agent.ID == readBot.ID {
			mentionCall = &c
			break
		}
	}
	require.NotNil(t, mentionCall, "expected dispatched call to read-bot")
	require.NotNil(t, mentionCall.StructuredMessage)
	var userEv messaging.EventBody
	require.NoError(t, json.Unmarshal(mentionCall.StructuredMessage.Event, &userEv))
	assert.Equal(t, messaging.EventArtifactReview, userEv.Type)
	assert.Equal(t, "artifact:"+artID, userEv.Subject)
	assert.Equal(t, artID, userEv.Attributes["artifact_id"])
	assert.Equal(t, "3", userEv.Attributes["version_seq"])
	assert.Equal(t, artifacts.PrincipalKindUser, userEv.Attributes["reviewer_kind"])
	assert.Equal(t, reviewer.ID, userEv.Attributes["reviewer_id"])
	assert.Equal(t, reviewer.Email, userEv.Attributes["reviewer_email"])
	assert.NotContains(t, userEv.Attributes, "reviewer_name")
	assert.Equal(t, []string{"2"}, userEv.Lists["comment_indexes"])
	assert.Contains(t, mentionCall.StructuredMessage.DeliveryText, `"reviewer_email": "`+reviewer.Email+`"`)
	assert.Contains(t, mentionCall.StructuredMessage.DeliveryText, `"comment_indexes"`)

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

	// 4. Cross-project reviewer mentioning @read-bot (who lives in proj, while
	// outsider belongs only to otherProj): read-bot still receives the mention
	// notice with reviewer_id and comment_indexes, and without reviewer_email.
	_, err = artStore.PutGrant(ctx, &artifacts.Grant{
		ID: uuid.NewString(), ArtifactID: artID,
		SubjectKind: artifacts.SubjectPrincipal,
		SubjectRef:  artifacts.PrincipalRef(artifacts.PrincipalKindUser, outsider.ID),
		Permission:  artifacts.GrantReview, CreatedAt: time.Now(),
	}, 100, false, &artifacts.Actor{Kind: artifacts.PrincipalKindUser, Ref: owner.ID, Authority: artifacts.AuthorityOwner})
	require.NoError(t, err)
	// Also grant read-bot read access via outsider's perspective: outsider is a
	// hub-admin? No — outsider can read read-bot via a project-viewer grant or
	// direct SendAgentMentionMessage; let's test through SendAgentMentionMessage
	// after verifying outsider is not a member of proj.
	require.False(t, srv.CheckEffectiveMembership(ctx, outsider.ID, proj.ID).IsMember,
		"fixture: outsider must not be a member of read-bot's project")
	callsBefore := len(dispatcher.getCalls())
	(&artifactMentionDeps{s: srv, svc: srv.artifactRefResolver()}).SendAgentMentionMessage(ctx, artifactmentions.AgentMentionMessage{
		ArtifactID:     artID,
		AgentID:        readBot.ID,
		Body:           "You were mentioned in a review (v5, by Outsider User) of an artifact.",
		VersionSeq:     5,
		ReviewerKind:   artifacts.PrincipalKindUser,
		ReviewerRef:    outsider.ID,
		CommentIndexes: []int{4},
	})
	require.Eventually(t, func() bool {
		return len(dispatcher.getCalls()) > callsBefore
	}, 5*time.Second, 20*time.Millisecond, "cross-project reviewer mention must still deliver to read-bot")
	crossCall := dispatcher.getCalls()[len(dispatcher.getCalls())-1]
	require.NotNil(t, crossCall.StructuredMessage)
	var crossMentionEv messaging.EventBody
	require.NoError(t, json.Unmarshal(crossCall.StructuredMessage.Event, &crossMentionEv))
	assert.Equal(t, messaging.EventArtifactReview, crossMentionEv.Type)
	assert.Equal(t, "artifact:"+artID, crossMentionEv.Subject)
	assert.Equal(t, artID, crossMentionEv.Attributes["artifact_id"])
	assert.Equal(t, "5", crossMentionEv.Attributes["version_seq"])
	assert.Equal(t, artifacts.PrincipalKindUser, crossMentionEv.Attributes["reviewer_kind"])
	assert.Equal(t, outsider.ID, crossMentionEv.Attributes["reviewer_id"])
	assert.NotContains(t, crossMentionEv.Attributes, "reviewer_email")
	assert.Equal(t, []string{"4"}, crossMentionEv.Lists["comment_indexes"])
	assert.NotContains(t, crossCall.StructuredMessage.DeliveryText, outsider.Email)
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
		return merr == nil && len(msgs.Items) == 1 && len(dispatcher.getCalls()) >= 1
	}, 5*time.Second, 20*time.Millisecond, "readable sibling agent must receive mention message from delegated agent reviewer")

	botMsgs, err := st.ListMessages(ctx, store.MessageFilter{RecipientID: readBot.ID}, store.ListOptions{Limit: 10})
	require.NoError(t, err)
	require.Len(t, botMsgs.Items, 1)
	assert.Empty(t, botMsgs.Items[0].ConversationID)
	assert.Equal(t, messages.TypeSystem, botMsgs.Items[0].Type)
	assert.Contains(t, botMsgs.Items[0].Msg, fmt.Sprintf("scion://artifact/%s@2", artID))

	// Verify structured artifact.review event payload for agent reviewer mention.
	var agentMentionCall *dispatchCall
	for i := range dispatcher.getCalls() {
		c := dispatcher.getCalls()[i]
		if c.Agent != nil && c.Agent.ID == readBot.ID {
			agentMentionCall = &c
			break
		}
	}
	require.NotNil(t, agentMentionCall, "expected dispatched call to read-bot")
	require.NotNil(t, agentMentionCall.StructuredMessage)
	var agentEv messaging.EventBody
	require.NoError(t, json.Unmarshal(agentMentionCall.StructuredMessage.Event, &agentEv))
	assert.Equal(t, messaging.EventArtifactReview, agentEv.Type)
	assert.Equal(t, "artifact:"+artID, agentEv.Subject)
	assert.Equal(t, artID, agentEv.Attributes["artifact_id"])
	assert.Equal(t, "2", agentEv.Attributes["version_seq"])
	assert.Equal(t, artifacts.PrincipalKindAgent, agentEv.Attributes["reviewer_kind"])
	assert.Equal(t, reviewerBot.ID, agentEv.Attributes["reviewer_id"])
	assert.Equal(t, reviewerBot.Slug, agentEv.Attributes["reviewer_name"])
	assert.NotContains(t, agentEv.Attributes, "reviewer_email")
	assert.Equal(t, []string{"1"}, agentEv.Lists["comment_indexes"])
	assert.Contains(t, agentMentionCall.StructuredMessage.DeliveryText, `"reviewer_name": "`+reviewerBot.Slug+`"`)
	assert.Contains(t, agentMentionCall.StructuredMessage.DeliveryText, `"reviewer_id": "`+reviewerBot.ID+`"`)

	otherBotMsgs, err := st.ListMessages(ctx, store.MessageFilter{RecipientID: otherBot.ID}, store.ListOptions{Limit: 10})
	require.NoError(t, err)
	assert.Empty(t, otherBotMsgs.Items, "unreadable cross-project agent must not receive mention message")
}

// httpPublishArtifactReviewWithFinalize creates, uploads, and finalizes a
// review version with an explicit finalize body, returning the finalize
// ResponseRecorder so callers can assert 200, 400, or 403 outcomes.
func httpPublishArtifactReviewWithFinalize(
	t *testing.T,
	srv *Server,
	user *store.User,
	artifactID string,
	content string,
	finalizeBody map[string]any,
) (*httptest.ResponseRecorder, int) {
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

	payload, err := json.Marshal(artifacts.CreateVersionRequest{
		Kind:  artifacts.VersionKindReview,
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
	seq := resp.Version.Seq

	putRec := doReq(http.MethodPut, fmt.Sprintf("/api/v1/artifacts/%s/versions/%d/files/doc.md", artifactID, seq), []byte(content), "text/markdown")
	require.Equal(t, http.StatusNoContent, putRec.Code, putRec.Body.String())

	finBytes, err := json.Marshal(finalizeBody)
	require.NoError(t, err)
	finRec := doReq(http.MethodPost, fmt.Sprintf("/api/v1/artifacts/%s/versions/%d/finalize", artifactID, seq), finBytes, "application/json")
	return finRec, seq
}

// grantCustomNoArtifactReadRole creates a custom project role that confers
// project membership without project:artifact:read and binds userID to it in
// projectID.
func grantCustomNoArtifactReadRole(t *testing.T, st store.Store, userID, projectID string) {
	t.Helper()
	ctx := context.Background()
	rd := &store.RoleDefinition{
		ID:          uuid.NewString(),
		Name:        "no-artifact-read-" + uuid.NewString()[:8],
		ScopeType:   store.RoleScopeProject,
		Permissions: []string{"project:read"},
		CreatedAt:   time.Now(),
	}
	_, err := st.CreateRoleDefinition(ctx, rd)
	require.NoError(t, err)
	_, err = st.CreateRoleBinding(ctx, &store.RoleBinding{
		ID:               uuid.NewString(),
		PrincipalType:    store.RoleBindingPrincipalUser,
		PrincipalID:      userID,
		ScopeType:        store.RoleScopeProject,
		ScopeID:          projectID,
		RoleDefinitionID: rd.ID,
		CreatedAt:        time.Now(),
	})
	require.NoError(t, err)
}

// TestArtifactReviewMentions_CheckEndpoint verifies POST /api/v1/artifacts/{id}/mentions/check:
//   - experiment off -> 404 experiment_disabled
//   - unreadable caller -> 404; read-only caller -> 403
//   - canReview-only caller -> 200 with canGrant=false on all rows
//   - canManage caller -> 200 with handles + typed principals, same-project
//     no_access user has canGrant=true (read/review, default read), cross-project
//     targets have canGrant=false, unknown/hidden targets appear in unresolved
func TestArtifactReviewMentions_CheckEndpoint(t *testing.T) {
	srv, st := testServer(t)
	artStore, _ := enableArtifactsForTest(t, srv)
	ctx := context.Background()

	proj := artifactProject(t, st, "am-check-proj")
	otherProj := artifactProject(t, st, "am-check-other")

	mkUser := func(id, email, name, status string) *store.User {
		u := &store.User{
			ID: tid(id), Email: email, DisplayName: name,
			Role: store.UserRoleMember, Status: status, Created: time.Now(),
		}
		require.NoError(t, st.CreateUser(ctx, u))
		if status == store.UserStatusActive {
			ensureHubMembership(ctx, st, u.ID)
		}
		return u
	}

	owner := mkUser("amc-owner", "amc-owner@test.example", "Check Owner", store.UserStatusActive)
	grantProjectRole(t, st, owner.ID, proj.ID, store.ProjectRoleOwner)
	// Grant owner read membership in otherProj so owner can see otherBot
	// (testing cross-project canGrant=false on a caller-readable agent).
	grantProjectRole(t, st, owner.ID, otherProj.ID, store.ProjectRoleMember)

	reviewer := mkUser("amc-reviewer", "amc-reviewer@test.example", "Check Reviewer", store.UserStatusActive)
	grantProjectRole(t, st, reviewer.ID, proj.ID, store.ProjectRoleMember)

	readerOnly := mkUser("amc-reader", "amc-reader@test.example", "Check Reader", store.UserStatusActive)
	grantProjectRole(t, st, readerOnly.ID, proj.ID, store.ProjectRoleMember)

	sameProjNoRead := mkUser("amc-sameno", "amc-sameno@test.example", "Same Proj NoRead", store.UserStatusActive)
	grantCustomNoArtifactReadRole(t, st, sameProjNoRead.ID, proj.ID)

	crossUser := mkUser("amc-cross", "amc-cross@test.example", "Cross Proj User", store.UserStatusActive)
	grantProjectRole(t, st, crossUser.ID, otherProj.ID, store.ProjectRoleMember)

	readBot, _ := artifactAgent(t, srv, st, proj.ID, "check-read-bot", AgentRoleBaseline)
	otherBot, _ := artifactAgent(t, srv, st, otherProj.ID, "check-other-bot", AgentRoleBaseline)

	artID, _ := httpPublishArtifactVersion(t, srv, owner, proj.ID, "", artifacts.VersionKindPublish, 0, "Base doc.\n")

	_, err := artStore.PutGrant(ctx, &artifacts.Grant{
		ID: uuid.NewString(), ArtifactID: artID,
		SubjectKind: artifacts.SubjectPrincipal,
		SubjectRef:  artifacts.PrincipalRef(artifacts.PrincipalKindUser, reviewer.ID),
		Permission:  artifacts.GrantReview, CreatedAt: time.Now(),
	}, 100, false, &artifacts.Actor{Kind: artifacts.PrincipalKindUser, Ref: owner.ID, Authority: artifacts.AuthorityOwner})
	require.NoError(t, err)

	postCheck := func(u *store.User, body map[string]any) *httptest.ResponseRecorder {
		tok, _, _, err := srv.userTokenService.GenerateTokenPair(u.ID, u.Email, u.DisplayName, u.Role, ClientTypeCLI)
		require.NoError(t, err)
		raw, err := json.Marshal(body)
		require.NoError(t, err)
		req := httptest.NewRequest(http.MethodPost, "/api/v1/artifacts/"+artID+"/mentions/check", bytes.NewReader(raw))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Authorization", "Bearer "+tok)
		rec := httptest.NewRecorder()
		srv.Handler().ServeHTTP(rec, req)
		return rec
	}

	// 1. Experiment OFF -> 404 experiment_disabled.
	setArtifactReviewMentionsExperiment(t, srv, false)
	rec := postCheck(owner, map[string]any{"handles": []string{"check-reader"}})
	require.Equal(t, http.StatusNotFound, rec.Code, rec.Body.String())
	assert.Contains(t, rec.Body.String(), "experiment_disabled")

	// Enable experiment.
	setArtifactReviewMentionsExperiment(t, srv, true)

	// 2. Unreadable caller -> 404; read-only caller -> 403.
	rec = postCheck(crossUser, map[string]any{"handles": []string{"check-reader"}})
	require.Equal(t, http.StatusNotFound, rec.Code, rec.Body.String())

	rec = postCheck(readerOnly, map[string]any{"handles": []string{"check-owner"}})
	require.Equal(t, http.StatusForbidden, rec.Code, rec.Body.String())

	// 3. canReview-only caller -> 200 with canGrant=false on top-level and all rows.
	rec = postCheck(reviewer, map[string]any{
		"handles": []string{"check-reader", "same-proj-noread"},
	})
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	var revResp artifacts.MentionsCheckResponse
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &revResp))
	assert.False(t, revResp.CanGrant)
	require.Len(t, revResp.Recipients, 2)
	assert.Equal(t, "will_notify", revResp.Recipients[0].Status)
	assert.True(t, revResp.Recipients[0].CanRead)
	assert.Equal(t, "no_access", revResp.Recipients[1].Status)
	assert.False(t, revResp.Recipients[1].CanRead)
	assert.False(t, revResp.Recipients[1].CanGrant)

	// 4. canManage caller (owner) with both handles and typed principals.
	rec = postCheck(owner, map[string]any{
		"handles": []string{"check-reader", "same-proj-noread", "check-read-bot", "no-such-handle"},
		"principals": []map[string]string{
			{"kind": "user", "ref": crossUser.ID},
			{"kind": "agent", "ref": otherBot.ID},
			{"kind": "user", "ref": uuid.NewString()}, // nonexistent -> unresolved
		},
	})
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	var ownerResp artifacts.MentionsCheckResponse
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &ownerResp))
	assert.True(t, ownerResp.CanGrant)
	assert.False(t, ownerResp.Truncated)
	assert.Len(t, ownerResp.Unresolved, 2)

	byRef := make(map[string]artifacts.MentionsCheckRecipient, len(ownerResp.Recipients))
	for _, r := range ownerResp.Recipients {
		byRef[r.Kind+":"+r.Ref] = r
	}
	assert.Equal(t, "will_notify", byRef["user:"+readerOnly.ID].Status)
	assert.True(t, byRef["user:"+readerOnly.ID].CanRead)

	assert.Equal(t, "will_notify", byRef["agent:"+readBot.ID].Status)
	assert.True(t, byRef["agent:"+readBot.ID].CanRead)

	sameNo := byRef["user:"+sameProjNoRead.ID]
	assert.Equal(t, "no_access", sameNo.Status)
	assert.False(t, sameNo.CanRead)
	assert.True(t, sameNo.CanGrant)
	assert.Equal(t, artifacts.GrantRead, sameNo.DefaultGrantPermission)
	assert.Equal(t, []string{artifacts.GrantRead, artifacts.GrantReview}, sameNo.AllowedGrantPermissions)

	crossRec := byRef["user:"+crossUser.ID]
	assert.Equal(t, "no_access", crossRec.Status)
	assert.False(t, crossRec.CanRead)
	assert.False(t, crossRec.CanGrant, "cross-project user must have canGrant=false")

	otherBotRec := byRef["agent:"+otherBot.ID]
	assert.Equal(t, "no_access", otherBotRec.Status)
	assert.False(t, otherBotRec.CanRead)
	assert.False(t, otherBotRec.CanGrant, "cross-project agent must have canGrant=false")
}

// TestArtifactReviewMentions_GrantAtSubmitAndSuppressNotifications verifies:
//   - canReview-only caller cannot pass grants on finalize (403)
//   - cross-project user or agent in finalize grants is rejected (403)
//   - invalid permission (write/admin, or review on agent) is rejected (400)
//   - owner grant-at-submit for same-project user applies grant before mention
//     evaluation so the newly granted user receives the mention notification
//   - suppress_mention_notifications / skipMentionNotifications suppresses
//     mention notifications only while preserving the owner review summary
func TestArtifactReviewMentions_GrantAtSubmitAndSuppressNotifications(t *testing.T) {
	srv, st := testServer(t)
	artStore, _ := enableArtifactsForTest(t, srv)
	dispatcher := &recordingDispatcher{}
	srv.SetDispatcher(dispatcher)
	setArtifactReviewMentionsExperiment(t, srv, true)

	ctx := context.Background()
	proj := artifactProject(t, st, "am-gas-proj")
	otherProj := artifactProject(t, st, "am-gas-other")

	mkUser := func(id, email, name string) *store.User {
		u := &store.User{
			ID: tid(id), Email: email, DisplayName: name,
			Role: store.UserRoleMember, Status: store.UserStatusActive, Created: time.Now(),
		}
		require.NoError(t, st.CreateUser(ctx, u))
		ensureHubMembership(ctx, st, u.ID)
		return u
	}

	owner := mkUser("amg-owner", "amg-owner@test.example", "GAS Owner")
	grantProjectRole(t, st, owner.ID, proj.ID, store.ProjectRoleOwner)

	reviewer := mkUser("amg-reviewer", "amg-reviewer@test.example", "GAS Reviewer")
	grantProjectRole(t, st, reviewer.ID, proj.ID, store.ProjectRoleMember)

	alice := mkUser("amg-alice", "amg-alice@test.example", "GAS Alice")
	grantProjectRole(t, st, alice.ID, proj.ID, store.ProjectRoleMember)

	sameProjNoRead := mkUser("amg-sameno", "amg-sameno@test.example", "GAS SameNo")
	grantCustomNoArtifactReadRole(t, st, sameProjNoRead.ID, proj.ID)

	crossUser := mkUser("amg-cross", "amg-cross@test.example", "GAS Cross")
	grantProjectRole(t, st, crossUser.ID, otherProj.ID, store.ProjectRoleMember)

	readBot, _ := artifactAgent(t, srv, st, proj.ID, "gas-read-bot", AgentRoleBaseline)
	otherBot, _ := artifactAgent(t, srv, st, otherProj.ID, "gas-other-bot", AgentRoleBaseline)

	artID, v1 := httpPublishArtifactVersion(t, srv, owner, proj.ID, "", artifacts.VersionKindPublish, 0, "Spec body.\n")
	require.Equal(t, 1, v1)

	_, err := artStore.PutGrant(ctx, &artifacts.Grant{
		ID: uuid.NewString(), ArtifactID: artID,
		SubjectKind: artifacts.SubjectPrincipal,
		SubjectRef:  artifacts.PrincipalRef(artifacts.PrincipalKindUser, reviewer.ID),
		Permission:  artifacts.GrantReview, CreatedAt: time.Now(),
	}, 100, false, &artifacts.Actor{Kind: artifacts.PrincipalKindUser, Ref: owner.ID, Authority: artifacts.AuthorityOwner})
	require.NoError(t, err)

	// 1. canReview-only caller trying grant-at-submit -> 403 forbidden.
	rec, _ := httpPublishArtifactReviewWithFinalize(t, srv, reviewer, artID,
		"Spec body.{>>@gas-sameno check this<<}\n",
		map[string]any{
			"base":   v1,
			"grants": []map[string]string{{"kind": "user", "ref": sameProjNoRead.ID, "permission": "read"}},
		},
	)
	require.Equal(t, http.StatusForbidden, rec.Code, rec.Body.String())

	// 2. Owner creates one pending review version and tests rejected grant-at-submit
	// finalize attempts on it (cross-project user 403, cross-project agent 403,
	// invalid permission "write" 400, "review" for agent 400), then finalizes it
	// with a valid same-project user grant (omitted permission -> defaults to "read").
	rec, ownerSeq := httpPublishArtifactReviewWithFinalize(t, srv, owner, artID,
		"Spec body.{>>@gas-sameno please look<<}\n",
		map[string]any{
			"base":   v1,
			"grants": []map[string]string{{"kind": "user", "ref": crossUser.ID, "permission": "read"}},
		},
	)
	require.Equal(t, http.StatusForbidden, rec.Code, rec.Body.String())

	ownerTok, _, _, err := srv.userTokenService.GenerateTokenPair(owner.ID, owner.Email, owner.DisplayName, owner.Role, ClientTypeCLI)
	require.NoError(t, err)
	finalizeOwner := func(body map[string]any) *httptest.ResponseRecorder {
		raw, merr := json.Marshal(body)
		require.NoError(t, merr)
		req := httptest.NewRequest(http.MethodPost, fmt.Sprintf("/api/v1/artifacts/%s/versions/%d/finalize", artID, ownerSeq), bytes.NewReader(raw))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Authorization", "Bearer "+ownerTok)
		r := httptest.NewRecorder()
		srv.Handler().ServeHTTP(r, req)
		return r
	}

	rec = finalizeOwner(map[string]any{
		"base":   v1,
		"grants": []map[string]string{{"kind": "agent", "ref": otherBot.ID, "permission": "read"}},
	})
	require.Equal(t, http.StatusForbidden, rec.Code, rec.Body.String())

	// 3. Invalid permission ("write") or "review" for agent -> 400 bad_request.
	rec = finalizeOwner(map[string]any{
		"base":   v1,
		"grants": []map[string]string{{"kind": "user", "ref": sameProjNoRead.ID, "permission": "write"}},
	})
	require.Equal(t, http.StatusBadRequest, rec.Code, rec.Body.String())

	rec = finalizeOwner(map[string]any{
		"base":   v1,
		"grants": []map[string]string{{"kind": "agent", "ref": readBot.ID, "permission": "review"}},
	})
	require.Equal(t, http.StatusBadRequest, rec.Code, rec.Body.String())

	// 4. Owner grants same-project user (permission omitted -> defaults to "read")
	// at submit time; grant is applied before mention evaluation so sameProjNoRead
	// gets the mention notification (and no duplicate grant notification).
	rec = finalizeOwner(map[string]any{
		"base":   v1,
		"grants": []map[string]string{{"kind": "user", "ref": sameProjNoRead.ID}},
	})
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	v2 := ownerSeq

	grants, err := artStore.ListGrants(ctx, artID)
	require.NoError(t, err)
	foundGrant := false
	for _, g := range grants {
		if g.SubjectKind == artifacts.SubjectPrincipal &&
			g.SubjectRef == artifacts.PrincipalRef(artifacts.PrincipalKindUser, sameProjNoRead.ID) {
			foundGrant = true
			assert.Equal(t, artifacts.GrantRead, g.Permission, "default grant-at-submit permission must be read")
		}
	}
	assert.True(t, foundGrant, "same-project grant-at-submit must persist grant")

	sameNoNotifs, err := st.GetNotifications(ctx, store.SubscriberTypeUser, sameProjNoRead.ID, false)
	require.NoError(t, err)
	require.Len(t, sameNoNotifs, 1, "newly granted user must receive exactly 1 mention notification (no duplicate grant notice)")
	assert.Equal(t, store.NotificationKindArtifactReviewMention, sameNoNotifs[0].Kind)

	// 5. "Send without notifying" (suppress_mention_notifications: true):
	// Reviewer submits review mentioning readable alice and readBot.
	// Mention notifications are suppressed, but owner STILL receives review summary.
	rec, v3 := httpPublishArtifactReviewWithFinalize(t, srv, reviewer, artID,
		"Spec body.{>>@gas-sameno please look<<}{>>@gas-alice @gas-read-bot quiet note<<}\n",
		map[string]any{
			"base":                           v2,
			"suppress_mention_notifications": true,
		},
	)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())

	aliceNotifs, err := st.GetNotifications(ctx, store.SubscriberTypeUser, alice.ID, false)
	require.NoError(t, err)
	assert.Empty(t, aliceNotifs, "suppress_mention_notifications must suppress user mention notifications")

	botMsgs, err := st.ListMessages(ctx, store.MessageFilter{RecipientID: readBot.ID}, store.ListOptions{Limit: 10})
	require.NoError(t, err)
	assert.Empty(t, botMsgs.Items, "suppress_mention_notifications must suppress agent mention messages")

	ownerNotifs, err := st.GetNotifications(ctx, store.SubscriberTypeUser, owner.ID, false)
	require.NoError(t, err)
	require.NotEmpty(t, ownerNotifs, "artifact owner must still receive review summary when mention notifications are suppressed")

	// 6. Alias skipMentionNotifications: true behaves identically.
	ownerCountBefore := len(ownerNotifs)
	rec, _ = httpPublishArtifactReviewWithFinalize(t, srv, reviewer, artID,
		"Spec body.{>>@gas-sameno please look<<}{>>@gas-alice @gas-read-bot quiet note<<}{>>@gas-alice second quiet note<<}\n",
		map[string]any{
			"base":                     v3,
			"skipMentionNotifications": true,
		},
	)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())

	aliceNotifs, err = st.GetNotifications(ctx, store.SubscriberTypeUser, alice.ID, false)
	require.NoError(t, err)
	assert.Empty(t, aliceNotifs, "skipMentionNotifications alias must suppress user mention notifications")

	ownerNotifsAfter, err := st.GetNotifications(ctx, store.SubscriberTypeUser, owner.ID, false)
	require.NoError(t, err)
	assert.Greater(t, len(ownerNotifsAfter), ownerCountBefore, "artifact owner must still receive review summary with skipMentionNotifications")
}

// TestArtifactReviewMentions_GrantAtSubmitEdgeCases verifies:
//   - finalize with grants returns 404 experiment_disabled when mention
//     experiments are off, while finalize without grants still succeeds;
//   - finalize with grants never downgrades an existing unexpired higher-rank
//     grant (write/admin preserved when read/review is requested);
//   - finalize with a net-new grant when the artifact is already at
//     MaxGrantsPerArtifact returns 409 too_many_grants without committing the
//     pending review version.
func TestArtifactReviewMentions_GrantAtSubmitEdgeCases(t *testing.T) {
	srv, st := testServer(t)
	artStore, _ := enableArtifactsForTest(t, srv)
	ctx := context.Background()

	proj := artifactProject(t, st, "am-edge-proj")

	mkUser := func(id, email, name string) *store.User {
		u := &store.User{
			ID: tid(id), Email: email, DisplayName: name,
			Role: store.UserRoleMember, Status: store.UserStatusActive, Created: time.Now(),
		}
		require.NoError(t, st.CreateUser(ctx, u))
		ensureHubMembership(ctx, st, u.ID)
		return u
	}

	owner := mkUser("ame-owner", "ame-owner@test.example", "Edge Owner")
	grantProjectRole(t, st, owner.ID, proj.ID, store.ProjectRoleOwner)

	sameProjNoRead := mkUser("ame-sameno", "ame-sameno@test.example", "Edge SameNo")
	grantCustomNoArtifactReadRole(t, st, sameProjNoRead.ID, proj.ID)

	writerUser := mkUser("ame-writer", "ame-writer@test.example", "Edge Writer")
	grantProjectRole(t, st, writerUser.ID, proj.ID, store.ProjectRoleMember)

	adminUser := mkUser("ame-admin", "ame-admin@test.example", "Edge Admin")
	grantProjectRole(t, st, adminUser.ID, proj.ID, store.ProjectRoleMember)

	artID, v1 := httpPublishArtifactVersion(t, srv, owner, proj.ID, "", artifacts.VersionKindPublish, 0, "Edge spec.\n")
	require.Equal(t, 1, v1)

	ownerActor := &artifacts.Actor{Kind: artifacts.PrincipalKindUser, Ref: owner.ID, Authority: artifacts.AuthorityOwner}
	for _, g := range []struct {
		uid  string
		perm string
	}{
		{writerUser.ID, artifacts.GrantWrite},
		{adminUser.ID, artifacts.GrantAdmin},
	} {
		_, err := artStore.PutGrant(ctx, &artifacts.Grant{
			ID: uuid.NewString(), ArtifactID: artID,
			SubjectKind: artifacts.SubjectPrincipal,
			SubjectRef:  artifacts.PrincipalRef(artifacts.PrincipalKindUser, g.uid),
			Permission:  g.perm, CreatedAt: time.Now(),
		}, artifacts.MaxGrantsPerArtifact, false, ownerActor)
		require.NoError(t, err)
	}

	ownerTok, _, _, err := srv.userTokenService.GenerateTokenPair(owner.ID, owner.Email, owner.DisplayName, owner.Role, ClientTypeCLI)
	require.NoError(t, err)
	finalizeAsOwner := func(targetArtID string, seq int, body map[string]any) *httptest.ResponseRecorder {
		raw, merr := json.Marshal(body)
		require.NoError(t, merr)
		req := httptest.NewRequest(http.MethodPost, fmt.Sprintf("/api/v1/artifacts/%s/versions/%d/finalize", targetArtID, seq), bytes.NewReader(raw))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Authorization", "Bearer "+ownerTok)
		r := httptest.NewRecorder()
		srv.Handler().ServeHTTP(r, req)
		return r
	}

	// 1. Experiment OFF: finalize with grants -> 404 experiment_disabled, no grant written;
	//    finalize without grants on the same pending version -> 200 OK.
	setArtifactReviewMentionsExperiment(t, srv, false)
	rec, pendingSeq := httpPublishArtifactReviewWithFinalize(t, srv, owner, artID,
		"Edge spec.{>>@ame-sameno check<<}\n",
		map[string]any{
			"base":   v1,
			"grants": []map[string]string{{"kind": "user", "ref": sameProjNoRead.ID, "permission": "read"}},
		},
	)
	require.Equal(t, http.StatusNotFound, rec.Code, rec.Body.String())
	assert.Contains(t, rec.Body.String(), "experiment_disabled")

	grants, err := artStore.ListGrants(ctx, artID)
	require.NoError(t, err)
	for _, g := range grants {
		assert.NotEqual(t, artifacts.PrincipalRef(artifacts.PrincipalKindUser, sameProjNoRead.ID), g.SubjectRef,
			"experiment-disabled finalize must not write any grant")
	}

	rec = finalizeAsOwner(artID, pendingSeq, map[string]any{"base": v1})
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	v2 := pendingSeq

	// 2. Non-downgrade: enable experiment and finalize with lower permissions for
	//    writerUser (write -> read) and adminUser (admin -> review); higher grants
	//    must remain intact.
	setArtifactReviewMentionsExperiment(t, srv, true)
	rec, v3 := httpPublishArtifactReviewWithFinalize(t, srv, owner, artID,
		"Edge spec.{>>@ame-sameno check<<}{>>@ame-writer @ame-admin review<<}\n",
		map[string]any{
			"base": v2,
			"grants": []map[string]string{
				{"kind": "user", "ref": writerUser.ID, "permission": "read"},
				{"kind": "user", "ref": adminUser.ID, "permission": "review"},
			},
		},
	)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	require.Greater(t, v3, v2)

	grants, err = artStore.ListGrants(ctx, artID)
	require.NoError(t, err)
	permByRef := make(map[string]string, len(grants))
	for _, g := range grants {
		if g.SubjectKind == artifacts.SubjectPrincipal {
			permByRef[g.SubjectRef] = g.Permission
		}
	}
	assert.Equal(t, artifacts.GrantWrite, permByRef[artifacts.PrincipalRef(artifacts.PrincipalKindUser, writerUser.ID)],
		"grant-at-submit must never downgrade an existing write grant")
	assert.Equal(t, artifacts.GrantAdmin, permByRef[artifacts.PrincipalRef(artifacts.PrincipalKindUser, adminUser.ID)],
		"grant-at-submit must never downgrade an existing admin grant")

	// 3. MaxGrantsPerArtifact pre-check: fill a fresh artifact to MaxGrantsPerArtifact,
	//    then attempt finalize with a net-new grant -> 409 too_many_grants and
	//    pending review version is NOT committed.
	fullArtID, fullV1 := httpPublishArtifactVersion(t, srv, owner, proj.ID, "", artifacts.VersionKindPublish, 0, "Full grants spec.\n")
	require.Equal(t, 1, fullV1)

	existingFull, err := artStore.ListGrants(ctx, fullArtID)
	require.NoError(t, err)
	for i := len(existingFull); i < artifacts.MaxGrantsPerArtifact; i++ {
		_, err = artStore.PutGrant(ctx, &artifacts.Grant{
			ID: uuid.NewString(), ArtifactID: fullArtID,
			SubjectKind: artifacts.SubjectPrincipal,
			SubjectRef:  artifacts.PrincipalRef(artifacts.PrincipalKindUser, uuid.NewString()),
			Permission:  artifacts.GrantRead, CreatedAt: time.Now(),
		}, artifacts.MaxGrantsPerArtifact, false, ownerActor)
		require.NoError(t, err)
	}

	rec, _ = httpPublishArtifactReviewWithFinalize(t, srv, owner, fullArtID,
		"Full grants spec.{>>@ame-sameno check<<}\n",
		map[string]any{
			"base":   fullV1,
			"grants": []map[string]string{{"kind": "user", "ref": sameProjNoRead.ID, "permission": "read"}},
		},
	)
	require.Equal(t, http.StatusConflict, rec.Code, rec.Body.String())
	assert.Contains(t, rec.Body.String(), "too_many_grants")

	artAfter, err := artStore.GetArtifact(ctx, fullArtID)
	require.NoError(t, err)
	assert.Equal(t, fullV1, artAfter.CurrentSeq, "pending review version must not commit when MaxGrantsPerArtifact is exceeded")
}

// TestArtifactReviewMentions_CrossProjectAgentCannotEnumerateOrNotify verifies
// that an agent from another project holding a write grant on an artifact
// cannot enumerate home-project users/agents via POST .../mentions/check and
// cannot dispatch mention notifications on finalize.
func TestArtifactReviewMentions_CrossProjectAgentCannotEnumerateOrNotify(t *testing.T) {
	srv, st := testServer(t)
	artStore, _ := enableArtifactsForTest(t, srv)
	dispatcher := &recordingDispatcher{}
	srv.SetDispatcher(dispatcher)
	setArtifactReviewMentionsExperiment(t, srv, true)

	ctx := context.Background()
	homeProj := artifactProject(t, st, "am-xagent-home")
	otherProj := artifactProject(t, st, "am-xagent-other")

	owner := &store.User{
		ID: tid("amx-owner"), Email: "amx-owner@test.example", DisplayName: "Home Owner",
		Role: store.UserRoleMember, Status: store.UserStatusActive, Created: time.Now(),
	}
	require.NoError(t, st.CreateUser(ctx, owner))
	ensureHubMembership(ctx, st, owner.ID)
	grantProjectRole(t, st, owner.ID, homeProj.ID, store.ProjectRoleOwner)

	homeMember := &store.User{
		ID: tid("amx-member"), Email: "amx-member@test.example", DisplayName: "Home Member",
		Role: store.UserRoleMember, Status: store.UserStatusActive, Created: time.Now(),
	}
	require.NoError(t, st.CreateUser(ctx, homeMember))
	ensureHubMembership(ctx, st, homeMember.ID)
	grantProjectRole(t, st, homeMember.ID, homeProj.ID, store.ProjectRoleMember)

	homeBot, _ := artifactAgent(t, srv, st, homeProj.ID, "home-target-bot", AgentRoleBaseline)
	crossBot, crossTok := artifactAgent(t, srv, st, otherProj.ID, "cross-writer-bot", AgentRoleBaseline)

	artID, v1 := httpPublishArtifactVersion(t, srv, owner, homeProj.ID, "", artifacts.VersionKindPublish, 0, "Cross-agent spec.\n")
	require.Equal(t, 1, v1)

	_, err := artStore.PutGrant(ctx, &artifacts.Grant{
		ID: uuid.NewString(), ArtifactID: artID,
		SubjectKind: artifacts.SubjectPrincipal,
		SubjectRef:  artifacts.PrincipalRef(artifacts.PrincipalKindAgent, crossBot.ID),
		Permission:  artifacts.GrantWrite, CreatedAt: time.Now(),
	}, artifacts.MaxGrantsPerArtifact, false, &artifacts.Actor{Kind: artifacts.PrincipalKindUser, Ref: owner.ID, Authority: artifacts.AuthorityOwner})
	require.NoError(t, err)

	doCrossAgentReq := func(method, path string, body []byte, contentType string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(method, path, bytes.NewReader(body))
		if contentType != "" {
			req.Header.Set("Content-Type", contentType)
		}
		req.Header.Set("X-Scion-Agent-Token", crossTok)
		rec := httptest.NewRecorder()
		srv.Handler().ServeHTTP(rec, req)
		return rec
	}

	// 1. POST /mentions/check as cross-project agent: must not resolve home-project users or agents.
	checkBody, err := json.Marshal(map[string]any{
		"handles": []string{"home-member", "home-target-bot"},
		"principals": []map[string]string{
			{"kind": "user", "ref": homeMember.ID},
			{"kind": "agent", "ref": homeBot.ID},
		},
	})
	require.NoError(t, err)
	checkRec := doCrossAgentReq(http.MethodPost, "/api/v1/artifacts/"+artID+"/mentions/check", checkBody, "application/json")
	require.Equal(t, http.StatusOK, checkRec.Code, checkRec.Body.String())

	var checkResp artifacts.MentionsCheckResponse
	require.NoError(t, json.Unmarshal(checkRec.Body.Bytes(), &checkResp))
	assert.Empty(t, checkResp.Recipients, "cross-project agent must not resolve home-project users or agents")
	assert.Len(t, checkResp.Unresolved, 4, "all home-project handles and principals must remain unresolved")

	// 2. Finalizing a review mentioning home-project user & agent must dispatch zero mention notifications.
	reviewDoc := "Cross-agent spec.{>>Ping @home-member and @home-target-bot<<}\n"
	sum := sha256.Sum256([]byte(reviewDoc))
	digest := hex.EncodeToString(sum[:])

	verPayload, err := json.Marshal(artifacts.CreateVersionRequest{
		Kind:  artifacts.VersionKindReview,
		Entry: "doc.md",
		Files: []artifacts.ManifestFile{
			{Path: "doc.md", Size: int64(len(reviewDoc)), SHA256: digest, MediaType: "text/markdown"},
		},
	})
	require.NoError(t, err)
	verRec := doCrossAgentReq(http.MethodPost, "/api/v1/artifacts/"+artID+"/versions", verPayload, "application/json")
	require.Equal(t, http.StatusCreated, verRec.Code, verRec.Body.String())
	var verResp artifacts.ArtifactResponse
	require.NoError(t, json.Unmarshal(verRec.Body.Bytes(), &verResp))

	putRec := doCrossAgentReq(http.MethodPut, fmt.Sprintf("/api/v1/artifacts/%s/versions/%d/files/doc.md", artID, verResp.Version.Seq), []byte(reviewDoc), "text/markdown")
	require.Equal(t, http.StatusNoContent, putRec.Code, putRec.Body.String())

	finBody, err := json.Marshal(map[string]any{"base": v1})
	require.NoError(t, err)
	finRec := doCrossAgentReq(http.MethodPost, fmt.Sprintf("/api/v1/artifacts/%s/versions/%d/finalize", artID, verResp.Version.Seq), finBody, "application/json")
	require.Equal(t, http.StatusOK, finRec.Code, finRec.Body.String())

	memberNotifs, err := st.GetNotifications(ctx, store.SubscriberTypeUser, homeMember.ID, false)
	require.NoError(t, err)
	assert.Empty(t, memberNotifs, "cross-project agent must not dispatch mention notifications to home-project users")

	botMsgs, err := st.ListMessages(ctx, store.MessageFilter{RecipientID: homeBot.ID}, store.ListOptions{Limit: 10})
	require.NoError(t, err)
	assert.Empty(t, botMsgs.Items, "cross-project agent must not dispatch mention messages to home-project agents")
}
