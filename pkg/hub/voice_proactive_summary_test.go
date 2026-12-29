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
	"encoding/json"
	"net/http"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/GoogleCloudPlatform/scion/pkg/experiments"
	hubvoice "github.com/GoogleCloudPlatform/scion/pkg/hub/voice"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/GoogleCloudPlatform/scion/pkg/store/entadapter"
	"github.com/GoogleCloudPlatform/scion/pkg/voiceproto"
)

func TestVoiceProactive_VerifyUpdateSourceAccess_FullBodyAndProvenanceGuards(t *testing.T) {
	ctx := context.Background()
	srv, s := testServer(t)

	pub := NewChannelEventPublisher()
	defer pub.Close()
	srv.SetEventPublisher(pub)

	cs, ok := s.(*entadapter.CompositeStore)
	require.True(t, ok, "testServer store must be *entadapter.CompositeStore")
	wcs := NewWebChatStore(cs.DB(), "sqlite")
	require.NoError(t, wcs.Init())
	srv.SetWebChatStore(wcs)

	setServerExperimentDefault(t, srv, experiments.VoiceMode, true)

	alice := &store.User{ID: uuid.NewString(), Email: "pro-sum-alice@example.com", DisplayName: "Alice", Role: "member", Status: store.UserStatusActive}
	bob := &store.User{ID: uuid.NewString(), Email: "pro-sum-bob@example.com", DisplayName: "Bob", Role: "member", Status: store.UserStatusActive}
	require.NoError(t, s.CreateUser(ctx, alice))
	require.NoError(t, s.CreateUser(ctx, bob))
	bindPricingTestSystemRole(t, s, alice.ID, store.SystemRoleHubMember)
	bindPricingTestSystemRole(t, s, bob.ID, store.SystemRoleHubMember)

	proj := &store.Project{ID: uuid.NewString(), Name: "Atlas", Slug: "atlas"}
	require.NoError(t, s.CreateProject(ctx, proj))
	aliceBindingID := bindProjectRoleForDelegateTest(t, s, alice.ID, proj.ID, store.ProjectRoleMember)

	scout := &store.Agent{
		ID:          uuid.NewString(),
		Slug:        "scout",
		Name:        "Scout",
		ProjectID:   proj.ID,
		OwnerID:     alice.ID,
		MessageMode: store.MessageModeProject,
	}
	require.NoError(t, s.CreateAgent(ctx, scout))

	agentTok, err := srv.GenerateAgentToken(scout.ID, proj.ID, nil, AgentRoleFull, nil)
	require.NoError(t, err)

	// Opt Alice into spoken proactive updates for Atlas.
	putPrefs := doDelegateUserRequest(t, srv, http.MethodPut, "/api/v1/voice/proactive/preferences", alice, map[string]any{
		"enabled":             true,
		"delivery_mode":       "spoken_when_eligible",
		"project_scope":       "selected",
		"allowed_project_ids": []string{proj.ID},
		"agent_scope":         "all_in_projects",
		"allowed_categories":  []string{"blocker", "completion", "decision"},
		"quiet_hours_enabled": false,
		"quiet_timezone":      "America/Los_Angeles",
		"expected_revision":   0,
	})
	require.Equal(t, http.StatusOK, putPrefs.Code, putPrefs.Body.String())

	longFullBody := "Two things: approve the budget by Friday, and don't merge the branch unless QA signs off. " +
		"Also check the staging metrics before release. Let me know once security signs off on the rollout."
	shortPreview := "Two release items need your review before Friday."

	// Agent sends real proactive update with distinct long body and short 180-char preview.
	outRec := doDelegateAgentRequest(t, srv, http.MethodPost, "/api/v1/agents/"+scout.ID+"/outbound-message", agentTok, OutboundMessageRequest{
		Recipient: "voice-delegate:" + alice.ID,
		Msg:       longFullBody,
		Update: &hubvoice.ProactiveUpdateInput{
			Kind:    "blocker",
			State:   "open",
			Summary: shortPreview,
		},
	})
	require.Equal(t, http.StatusOK, outRec.Code, outRec.Body.String())
	var outResp struct {
		MessageID     string `json:"message_id"`
		UpdateOutcome struct {
			Status   string `json:"status"`
			UpdateID string `json:"update_id"`
		} `json:"update_outcome"`
	}
	require.NoError(t, json.Unmarshal(outRec.Body.Bytes(), &outResp))
	require.Equal(t, "recorded", outResp.UpdateOutcome.Status)
	require.NotEmpty(t, outResp.UpdateOutcome.UpdateID)

	u, err := cs.VoiceProactive().GetUpdate(ctx, alice.ID, outResp.UpdateOutcome.UpdateID)
	require.NoError(t, err)
	require.Equal(t, shortPreview, u.Summary)
	require.Equal(t, outResp.MessageID, u.SourceMessageID)

	aliceSnap := hubvoice.AuthSnapshot{
		UserID:   alice.ID,
		Identity: NewAuthenticatedUser(alice.ID, alice.Email, alice.DisplayName, alice.Role, ""),
	}
	bobSnap := hubvoice.AuthSnapshot{
		UserID:   bob.ID,
		Identity: NewAuthenticatedUser(bob.ID, bob.Email, bob.DisplayName, bob.Role, ""),
	}

	// 1. Authorized owner passes provenance verification, but production has no
	// persisted per-message full-body disclosure policy yet: an unset Sensitive
	// bool is NOT positive authorization, so FullBodyAuthorized remains false
	// and SourceMessageBody remains empty (zero body disclosure).
	deps := voiceProactiveDeps{srv}
	acc, err := deps.VerifyUpdateSourceAccess(ctx, aliceSnap, u)
	require.NoError(t, err)
	require.True(t, acc.Allowed)
	require.False(t, acc.Sensitive)
	require.False(t, acc.FullBodyAuthorized, "unset Sensitive must not grant FullBodyAuthorized")
	require.Equal(t, "scout", acc.SenderAgentSlug)
	require.Equal(t, "atlas", acc.ProjectSlug)
	require.Empty(t, acc.SourceMessageBody, "default/unknown policy must disclose zero full body")

	// 2. Explicit exact readback via HubProactiveTriager.ReadExactSource fails
	// closed with zero body disclosure when FullBodyAuthorized is false.
	triager := hubvoice.NewHubProactiveTriager(hubvoice.HubProactiveTriagerConfig{
		Store:        cs.VoiceProactive(),
		Deps:         voiceDeps{srv},
		Snapshot:     func() hubvoice.AuthSnapshot { return aliceSnap },
		UserID:       alice.ID,
		VerifyAccess: deps.VerifyUpdateSourceAccess,
	})
	detail, err := triager.ReadExactSource(ctx, voiceproto.ProactiveUpdateRef{
		UpdateID:        u.ID,
		SourceMessageID: u.SourceMessageID,
		SenderAgentID:   u.SenderAgentID,
		Sender:          "scout",
		Project:         "atlas",
	})
	require.NoError(t, err)
	require.True(t, detail.Allowed)
	require.Empty(t, detail.DetailText, "default/unknown policy must not disclose full body or label preview as exact")

	// 3. Wrong owner caller is denied with empty body.
	bobAcc, err := deps.VerifyUpdateSourceAccess(ctx, bobSnap, u)
	require.NoError(t, err)
	require.False(t, bobAcc.Allowed)
	require.Empty(t, bobAcc.SourceMessageBody)

	// 4. Owner, sender, project, and conversation mismatch checks fail closed with empty body.
	for _, tc := range []struct {
		name   string
		mutate func(*store.VoiceProactiveUpdate)
	}{
		{
			name: "sender_mismatch",
			mutate: func(cp *store.VoiceProactiveUpdate) {
				cp.SenderAgentID = uuid.NewString()
			},
		},
		{
			name: "project_mismatch",
			mutate: func(cp *store.VoiceProactiveUpdate) {
				cp.ProjectID = uuid.NewString()
			},
		},
		{
			name: "conversation_mismatch",
			mutate: func(cp *store.VoiceProactiveUpdate) {
				cp.SourceConversationID = uuid.NewString()
			},
		},
		{
			name: "empty_conversation",
			mutate: func(cp *store.VoiceProactiveUpdate) {
				cp.SourceConversationID = ""
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cp := *u
			tc.mutate(&cp)
			badAcc, vErr := deps.VerifyUpdateSourceAccess(ctx, aliceSnap, &cp)
			require.NoError(t, vErr)
			require.False(t, badAcc.Allowed)
			require.Empty(t, badAcc.SourceMessageBody)
		})
	}

	// 5. Ordinary unlinked delegate reply stays Proactive == false in resolveSinglePendingReply.
	del, err := s.GetOrCreatePersonalDelegate(ctx, alice.ID)
	require.NoError(t, err)
	delConvID := uuid.NewString()
	delMsgID := uuid.NewString()
	require.NoError(t, s.CreateMessage(ctx, &store.Message{
		ID:             delMsgID,
		ProjectID:      proj.ID,
		Sender:         "agent:scout",
		SenderID:       scout.ID,
		Recipient:      "delegate:" + del.ID,
		RecipientID:    del.ID,
		Msg:            longFullBody,
		Type:           "instruction",
		AgentID:        scout.ID,
		ConversationID: delConvID,
		DispatchState:  store.MessageDispatchDispatched,
		CreatedAt:      time.Now().UTC(),
	}))
	rep := store.DelegatePendingReply{
		ID:              uuid.NewString(),
		DelegateID:      del.ID,
		OwnerUserID:     alice.ID,
		ConversationID:  delConvID,
		MessageID:       delMsgID,
		SenderAgentID:   scout.ID,
		SenderAgentSlug: scout.Slug,
		ProjectID:       proj.ID,
		State:           store.DelegateReplyStatePending,
		CreatedAt:       time.Now().UTC(),
	}
	resolved, ok := voiceDeps{srv}.resolveSinglePendingReply(ctx, aliceSnap, del, rep)
	require.True(t, ok)
	require.False(t, resolved.Incoming.Proactive, "ordinary unlinked delegate reply must never be marked proactive")
	require.Empty(t, resolved.Incoming.ReplyToMessageID)
	require.Equal(t, hubvoice.ProactiveSourceKeyMessagePrefix+delMsgID, resolved.Incoming.SourceKey, "Hub loader must supply canonical SourceKey")
	require.False(t, resolved.Incoming.SensitivityChecked, "unlinked delegate reply must not claim linked-recap SensitivityChecked")

	// 5b. Verified-parent linked delegate reply receives trusted SourceKey + positive SensitivityChecked.
	parentMsgID := uuid.NewString()
	require.NoError(t, s.CreateMessage(ctx, &store.Message{
		ID:             parentMsgID,
		ProjectID:      proj.ID,
		Sender:         "delegate:" + del.ID,
		SenderID:       del.ID,
		Recipient:      "agent:scout",
		RecipientID:    scout.ID,
		Msg:            "What herbs for the window?",
		Type:           "instruction",
		AgentID:        scout.ID,
		ConversationID: delConvID,
		DispatchState:  store.MessageDispatchDispatched,
		CreatedAt:      time.Now().UTC().Add(-2 * time.Minute),
	}))
	linkedMsgID := uuid.NewString()
	require.NoError(t, s.CreateMessage(ctx, &store.Message{
		ID:               linkedMsgID,
		ProjectID:        proj.ID,
		Sender:           "agent:scout",
		SenderID:         scout.ID,
		Recipient:        "delegate:" + del.ID,
		RecipientID:      del.ID,
		Msg:              "Basil for the window.",
		Type:             "instruction",
		AgentID:          scout.ID,
		ConversationID:   delConvID,
		ReplyToMessageID: parentMsgID,
		DispatchState:    store.MessageDispatchDispatched,
		CreatedAt:        time.Now().UTC().Add(-1 * time.Minute),
	}))
	linkedRep := store.DelegatePendingReply{
		ID:              uuid.NewString(),
		DelegateID:      del.ID,
		OwnerUserID:     alice.ID,
		ConversationID:  delConvID,
		MessageID:       linkedMsgID,
		SenderAgentID:   scout.ID,
		SenderAgentSlug: scout.Slug,
		ProjectID:       proj.ID,
		State:           store.DelegateReplyStatePending,
		CreatedAt:       time.Now().UTC().Add(-1 * time.Minute),
	}
	linkedResolved, linkedOK := voiceDeps{srv}.resolveSinglePendingReply(ctx, aliceSnap, del, linkedRep)
	require.True(t, linkedOK)
	require.True(t, linkedResolved.Incoming.ParentVerified)
	require.Equal(t, parentMsgID, linkedResolved.Incoming.ReplyToMessageID)
	require.Equal(t, hubvoice.ProactiveSourceKeyMessagePrefix+linkedMsgID, linkedResolved.Incoming.SourceKey)
	require.True(t, linkedResolved.Incoming.SensitivityChecked)
	require.False(t, linkedResolved.Incoming.Sensitive)

	// 6. Revoking Alice's project access denies both VerifyUpdateSourceAccess and exact follow-up.
	require.NoError(t, s.DeleteRoleBinding(ctx, aliceBindingID))
	revokedAcc, err := deps.VerifyUpdateSourceAccess(ctx, aliceSnap, u)
	require.NoError(t, err)
	require.False(t, revokedAcc.Allowed)
	require.Empty(t, revokedAcc.SourceMessageBody)

	revokedDetail, err := triager.CheckAndReadUpdate(ctx, voiceproto.ProactiveUpdateRef{
		UpdateID:        u.ID,
		SourceMessageID: u.SourceMessageID,
		SenderAgentID:   u.SenderAgentID,
	})
	require.NoError(t, err)
	require.False(t, revokedDetail.Allowed)
	require.Empty(t, revokedDetail.DetailText)
}
