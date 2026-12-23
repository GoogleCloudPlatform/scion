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

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/GoogleCloudPlatform/scion/pkg/experiments"
	hubvoice "github.com/GoogleCloudPlatform/scion/pkg/hub/voice"
	"github.com/GoogleCloudPlatform/scion/pkg/messages"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/GoogleCloudPlatform/scion/pkg/store/entadapter"
)

func TestVoiceProactive_FirstProofAndHTTPContract(t *testing.T) {
	ctx := context.Background()
	srv, s := testServer(t)

	pub := NewChannelEventPublisher()
	defer pub.Close()
	srv.SetEventPublisher(pub)

	cs, ok := s.(*entadapter.CompositeStore)
	require.True(t, ok, "testServer store must be *entadapter.CompositeStore")

	// Seed Alice (project member) and Bob (outsider / non-member).
	alice := &store.User{ID: uuid.NewString(), Email: "pa-alice@example.com", DisplayName: "Alice", Role: "member", Status: store.UserStatusActive}
	bob := &store.User{ID: uuid.NewString(), Email: "pa-bob@example.com", DisplayName: "Bob", Role: "member", Status: store.UserStatusActive}
	require.NoError(t, s.CreateUser(ctx, alice))
	require.NoError(t, s.CreateUser(ctx, bob))
	bindPricingTestSystemRole(t, s, alice.ID, store.SystemRoleHubMember)
	bindPricingTestSystemRole(t, s, bob.ID, store.SystemRoleHubMember)

	proj := &store.Project{ID: uuid.NewString(), Name: "Atlas", Slug: "atlas"}
	require.NoError(t, s.CreateProject(ctx, proj))
	aliceBindingID := bindProjectRoleForDelegateTest(t, s, alice.ID, proj.ID, store.ProjectRoleMember)

	buildAgent := &store.Agent{
		ID:          uuid.NewString(),
		Slug:        "build",
		Name:        "Build",
		ProjectID:   proj.ID,
		OwnerID:     alice.ID,
		MessageMode: store.MessageModeProject,
	}
	require.NoError(t, s.CreateAgent(ctx, buildAgent))

	agentTok, err := srv.GenerateAgentToken(buildAgent.ID, proj.ID, nil, AgentRoleFull, nil)
	require.NoError(t, err)

	// 1. Experiment OFF -> 404 experiment_disabled on all Slice 1 endpoints.
	setServerExperimentDefault(t, srv, experiments.VoiceMode, false)
	assert.Equal(t, http.StatusNotFound, doDelegateUserRequest(t, srv, http.MethodGet, "/api/v1/voice/proactive/preferences", alice, nil).Code)
	assert.Equal(t, http.StatusNotFound, doDelegateUserRequest(t, srv, http.MethodGet, "/api/v1/voice/proactive/devices/vi_laptop_1", alice, nil).Code)
	assert.Equal(t, http.StatusNotFound, doDelegateUserRequest(t, srv, http.MethodGet, "/api/v1/voice/updates", alice, nil).Code)
	assert.Equal(t, http.StatusNotFound, doDelegateAgentRequest(t, srv, http.MethodPost, "/api/v1/agents/"+buildAgent.ID+"/proactive-eligibility", agentTok, map[string]any{
		"recipient": "voice-delegate:" + alice.ID,
		"category":  "blocker",
	}).Code)

	// Enable hub.voice_mode.
	setServerExperimentDefault(t, srv, experiments.VoiceMode, true)

	// 2. Auth boundaries: anonymous (401) and agent JWT (403) refused on human-only endpoints.
	assert.Equal(t, http.StatusUnauthorized, doDelegateUserRequest(t, srv, http.MethodGet, "/api/v1/voice/proactive/preferences", nil, nil).Code)
	assert.Equal(t, http.StatusForbidden, doDelegateAgentRequest(t, srv, http.MethodGet, "/api/v1/voice/proactive/preferences", agentTok, nil).Code)
	assert.Equal(t, http.StatusForbidden, doDelegateAgentRequest(t, srv, http.MethodGet, "/api/v1/voice/updates", agentTok, nil).Code)
	// Wrong agent ID refused on proactive-eligibility.
	assert.Equal(t, http.StatusForbidden, doDelegateAgentRequest(t, srv, http.MethodPost, "/api/v1/agents/"+uuid.NewString()+"/proactive-eligibility", agentTok, map[string]any{
		"recipient": "voice-delegate:" + alice.ID,
		"category":  "blocker",
	}).Code)

	// 3. Default preferences fail closed -> eligibility is strictly {"eligible": false}.
	eligOffRec := doDelegateAgentRequest(t, srv, http.MethodPost, "/api/v1/agents/"+buildAgent.ID+"/proactive-eligibility", agentTok, map[string]any{
		"recipient": "voice-delegate:" + alice.ID,
		"category":  "blocker",
	})
	require.Equal(t, http.StatusOK, eligOffRec.Code, eligOffRec.Body.String())
	var rawElig map[string]any
	require.NoError(t, json.Unmarshal(eligOffRec.Body.Bytes(), &rawElig))
	require.Len(t, rawElig, 1, "eligibility must leak no extra fields")
	require.Equal(t, false, rawElig["eligible"])

	// Malformed voice-delegate address returns 400 ErrCodeAddrMalformed.
	malformedRec := doDelegateAgentRequest(t, srv, http.MethodPost, "/api/v1/agents/"+buildAgent.ID+"/proactive-eligibility", agentTok, map[string]any{
		"recipient": "voice-delegate:pa-alice@example.com",
		"category":  "blocker",
	})
	require.Equal(t, http.StatusBadRequest, malformedRec.Code)

	// 4. Alice opts in via PUT /api/v1/voice/proactive/preferences (cards_only default, selected project).
	putPrefsRec := doDelegateUserRequest(t, srv, http.MethodPut, "/api/v1/voice/proactive/preferences", alice, map[string]any{
		"enabled":             true,
		"delivery_mode":       "cards_only",
		"project_scope":       "selected",
		"allowed_project_ids": []string{proj.ID},
		"agent_scope":         "all_in_projects",
		"allowed_categories":  []string{"blocker", "completion", "decision"},
		"quiet_hours_enabled": false,
		"quiet_timezone":      "America/Los_Angeles",
		"expected_revision":   0,
	})
	require.Equal(t, http.StatusOK, putPrefsRec.Code, putPrefsRec.Body.String())
	var prefsResp struct {
		Revision         int64 `json:"revision"`
		TimezoneVerified bool  `json:"timezone_verified"`
	}
	require.NoError(t, json.Unmarshal(putPrefsRec.Body.Bytes(), &prefsResp))
	require.Equal(t, int64(1), prefsResp.Revision)
	require.True(t, prefsResp.TimezoneVerified)

	// Optimistic concurrency: stale expected_revision -> 409 revision_conflict.
	stalePrefsRec := doDelegateUserRequest(t, srv, http.MethodPut, "/api/v1/voice/proactive/preferences", alice, map[string]any{
		"enabled":           false,
		"expected_revision": 0,
	})
	require.Equal(t, http.StatusConflict, stalePrefsRec.Code)

	// Device permission optimistic concurrency.
	devRec := doDelegateUserRequest(t, srv, http.MethodPut, "/api/v1/voice/proactive/devices/vi_laptop_1", alice, map[string]any{
		"device_label":        "This laptop",
		"allow_announcements": false,
		"muted":               false,
		"expected_revision":   0,
	})
	require.Equal(t, http.StatusOK, devRec.Code, devRec.Body.String())
	staleDevRec := doDelegateUserRequest(t, srv, http.MethodPut, "/api/v1/voice/proactive/devices/vi_laptop_1", alice, map[string]any{
		"device_label":        "Other",
		"allow_announcements": true,
		"muted":               false,
		"expected_revision":   0,
	})
	require.Equal(t, http.StatusConflict, staleDevRec.Code)

	// 5. FIRST PROOF:
	// Build has ONLY alice.ID and NO prior Voice exchange.
	// Check eligibility -> {"eligible": true}.
	eligOnRec := doDelegateAgentRequest(t, srv, http.MethodPost, "/api/v1/agents/"+buildAgent.ID+"/proactive-eligibility", agentTok, map[string]any{
		"recipient": "voice-delegate:" + alice.ID,
		"category":  "blocker",
	})
	require.Equal(t, http.StatusOK, eligOnRec.Code, eligOnRec.Body.String())
	var eligOn map[string]any
	require.NoError(t, json.Unmarshal(eligOnRec.Body.Bytes(), &eligOn))
	require.Len(t, eligOn, 1)
	require.Equal(t, true, eligOn["eligible"])

	// Send 1 blocker while Alice has no active device.
	blockerReq := OutboundMessageRequest{
		Recipient: "voice-delegate:" + alice.ID,
		Msg:       "Release is blocked on failing integration test.",
		Update: &hubvoice.ProactiveUpdateInput{
			Kind:    "blocker",
			Topic:   "release-blocker",
			State:   "open",
			Summary: "Release is blocked on failing integration test.",
		},
	}
	send1Rec := doDelegateAgentRequest(t, srv, http.MethodPost, "/api/v1/agents/"+buildAgent.ID+"/outbound-message", agentTok, blockerReq)
	require.Equal(t, http.StatusOK, send1Rec.Code, send1Rec.Body.String())
	var send1Body map[string]any
	require.NoError(t, json.Unmarshal(send1Rec.Body.Bytes(), &send1Body))
	msg1ID, _ := send1Body["message_id"].(string)
	require.NotEmpty(t, msg1ID)
	outcome1, _ := send1Body["update_outcome"].(map[string]any)
	require.Equal(t, "recorded", outcome1["status"])
	require.Equal(t, float64(1), outcome1["topic_revision"])
	// Privacy: response must not leak device presence, mute, quiet hours, or playback state.
	for _, forbiddenKey := range []string{"presence", "muted", "quiet_hours", "playback", "device_count"} {
		_, present := send1Body[forbiddenKey]
		assert.False(t, present, "outbound response must not contain %q", forbiddenKey)
	}

	// Repeat identical submission -> 200 OK, duplicate, 0 extra rows.
	send2Rec := doDelegateAgentRequest(t, srv, http.MethodPost, "/api/v1/agents/"+buildAgent.ID+"/outbound-message", agentTok, blockerReq)
	require.Equal(t, http.StatusOK, send2Rec.Code, send2Rec.Body.String())
	var send2Body map[string]any
	require.NoError(t, json.Unmarshal(send2Rec.Body.Bytes(), &send2Body))
	require.Equal(t, msg1ID, send2Body["message_id"])
	outcome2, _ := send2Body["update_outcome"].(map[string]any)
	require.Equal(t, "duplicate", outcome2["status"])

	// Verify strictly 1 voice_proactive_updates row with source_key = "message:" + msg1ID.
	updatesAfterFirstProof, err := cs.VoiceProactive().ListUpdates(ctx, alice.ID, store.VoiceProactiveUpdateListOptions{Cursor: 0, Limit: 50, IncludeArchived: true})
	require.NoError(t, err)
	require.Len(t, updatesAfterFirstProof, 1)
	require.Equal(t, "message:"+msg1ID, updatesAfterFirstProof[0].SourceKey)
	require.Equal(t, store.VoiceProactiveStatusPending, updatesAfterFirstProof[0].DeliveryStatus)

	// 6. Topic state machine: stale previous_revision -> 409 stale_topic_revision;
	// legal transition open -> resolved; illegal transition out of resolved -> 409 illegal_topic_transition.
	badRev := int64(99)
	staleTopicRec := doDelegateAgentRequest(t, srv, http.MethodPost, "/api/v1/agents/"+buildAgent.ID+"/outbound-message", agentTok, OutboundMessageRequest{
		Recipient: "voice-delegate:" + alice.ID,
		Msg:       "Stale revision update.",
		Update: &hubvoice.ProactiveUpdateInput{
			Kind:             "blocker",
			Topic:            "release-blocker",
			State:            "open",
			PreviousRevision: &badRev,
			Summary:          "Stale revision update.",
		},
	})
	require.Equal(t, http.StatusConflict, staleTopicRec.Code, staleTopicRec.Body.String())

	rev1 := int64(1)
	resolveRec := doDelegateAgentRequest(t, srv, http.MethodPost, "/api/v1/agents/"+buildAgent.ID+"/outbound-message", agentTok, OutboundMessageRequest{
		Recipient: "voice-delegate:" + alice.ID,
		Msg:       "Release blocker resolved.",
		Update: &hubvoice.ProactiveUpdateInput{
			Kind:             "blocker",
			Topic:            "release-blocker",
			State:            "resolved",
			PreviousRevision: &rev1,
			Summary:          "Release blocker resolved.",
		},
	})
	require.Equal(t, http.StatusOK, resolveRec.Code, resolveRec.Body.String())

	rev2 := int64(2)
	reopenRec := doDelegateAgentRequest(t, srv, http.MethodPost, "/api/v1/agents/"+buildAgent.ID+"/outbound-message", agentTok, OutboundMessageRequest{
		Recipient: "voice-delegate:" + alice.ID,
		Msg:       "Attempting illegal reopen.",
		Update: &hubvoice.ProactiveUpdateInput{
			Kind:             "blocker",
			Topic:            "release-blocker",
			State:            "open",
			PreviousRevision: &rev2,
			Summary:          "Attempting illegal reopen.",
		},
	})
	require.Equal(t, http.StatusConflict, reopenRec.Code, reopenRec.Body.String())

	// 7. Decision category requires valid pending decision_id.
	badDecRec := doDelegateAgentRequest(t, srv, http.MethodPost, "/api/v1/agents/"+buildAgent.ID+"/outbound-message", agentTok, OutboundMessageRequest{
		Recipient: "voice-delegate:" + alice.ID,
		Msg:       "Need decision.",
		Update: &hubvoice.ProactiveUpdateInput{
			Kind:       "decision",
			State:      "open",
			Summary:    "Need decision on deploy target.",
			DecisionID: uuid.NewString(),
		},
	})
	require.Equal(t, http.StatusBadRequest, badDecRec.Code, badDecRec.Body.String())

	// Seed a real pending decision and verify decision proactive update succeeds.
	promptMsg := &store.Message{
		ID:          uuid.NewString(),
		ProjectID:   proj.ID,
		Sender:      "agent:" + buildAgent.Slug,
		SenderID:    buildAgent.ID,
		Recipient:   "user:" + alice.Email,
		RecipientID: alice.ID,
		Msg:         "Choose deploy target",
		Type:        messages.TypeDecisionPrompt,
		AgentID:     buildAgent.ID,
	}
	require.NoError(t, s.CreateMessage(ctx, promptMsg))
	decRes, err := s.CreateDecisionPrompt(ctx, store.CreateDecisionPromptInput{
		ProjectID:      proj.ID,
		MessageID:      promptMsg.ID,
		AskerAgentID:   buildAgent.ID,
		AskerAgentName: buildAgent.Name,
		Decisions: []store.CreateDecisionItem{{
			Key:       "deploy-target",
			KeyNorm:   "deploy-target",
			KeySource: store.DecisionKeySourceAgent,
			Question:  "Where to deploy?",
			Choices: []messages.Choice{
				{ID: "staging", Label: "Staging"},
				{ID: "canary", Label: "Canary"},
			},
		}},
	})
	require.NoError(t, err)
	require.Len(t, decRes.Decisions, 1)

	goodDecRec := doDelegateAgentRequest(t, srv, http.MethodPost, "/api/v1/agents/"+buildAgent.ID+"/outbound-message", agentTok, OutboundMessageRequest{
		Recipient: "voice-delegate:" + alice.ID,
		Msg:       "Decision waiting on deploy target.",
		Update: &hubvoice.ProactiveUpdateInput{
			Kind:       "decision",
			State:      "open",
			Summary:    "Decision waiting on deploy target.",
			DecisionID: decRes.Decisions[0].RowID,
		},
	})
	require.Equal(t, http.StatusOK, goodDecRec.Code, goodDecRec.Body.String())

	// 8. Human GET /api/v1/voice/updates + POST /api/v1/voice/updates/{id}/action
	// (mark_seen, later, dismiss, undo_dismiss -> card_only, stale revision 409).
	listRec := doDelegateUserRequest(t, srv, http.MethodGet, "/api/v1/voice/updates", alice, nil)
	require.Equal(t, http.StatusOK, listRec.Code, listRec.Body.String())
	var listBody struct {
		Updates []struct {
			ID             string `json:"id"`
			Revision       int64  `json:"revision"`
			DeliveryStatus string `json:"delivery_status"`
			DecisionStatus string `json:"decision_status"`
		} `json:"updates"`
		NextCursor int64 `json:"next_cursor"`
	}
	require.NoError(t, json.Unmarshal(listRec.Body.Bytes(), &listBody))
	require.NotEmpty(t, listBody.Updates)
	targetUpdate := listBody.Updates[len(listBody.Updates)-1]
	require.Equal(t, store.DecisionStatusPending, targetUpdate.DecisionStatus)

	// Dismiss -> undo_dismiss restores to card_only.
	dismissRec := doDelegateUserRequest(t, srv, http.MethodPost, "/api/v1/voice/updates/"+targetUpdate.ID+"/action", alice, map[string]any{
		"action":            "dismiss",
		"expected_revision": targetUpdate.Revision,
	})
	require.Equal(t, http.StatusOK, dismissRec.Code, dismissRec.Body.String())

	// Stale revision on action -> 409.
	staleActionRec := doDelegateUserRequest(t, srv, http.MethodPost, "/api/v1/voice/updates/"+targetUpdate.ID+"/action", alice, map[string]any{
		"action":            "mark_seen",
		"expected_revision": targetUpdate.Revision,
	})
	require.Equal(t, http.StatusConflict, staleActionRec.Code)

	undoRec := doDelegateUserRequest(t, srv, http.MethodPost, "/api/v1/voice/updates/"+targetUpdate.ID+"/action", alice, map[string]any{
		"action":            "undo_dismiss",
		"expected_revision": targetUpdate.Revision + 1,
	})
	require.Equal(t, http.StatusOK, undoRec.Code, undoRec.Body.String())
	var undoBody struct {
		Update struct {
			DeliveryStatus string `json:"delivery_status"`
			Revision       int64  `json:"revision"`
		} `json:"update"`
	}
	require.NoError(t, json.Unmarshal(undoRec.Body.Bytes(), &undoBody))
	require.Equal(t, store.VoiceProactiveStatusCardOnly, undoBody.Update.DeliveryStatus)

	// 9. validateDelegateDMReply remains untouched: unsolicited delegate DM still 403.
	del, err := s.GetPersonalDelegateByOwner(ctx, alice.ID)
	require.NoError(t, err)
	unsolicitedConv := &store.Conversation{
		ID:          uuid.NewString(),
		ExternalRef: "dm:agent:" + buildAgent.ID + ":delegate:" + del.ID,
		Kind:        "direct",
		ProjectID:   proj.ID,
	}
	require.NoError(t, s.CreateConversation(ctx, unsolicitedConv))
	unsolicitedRec := doDelegateAgentRequest(t, srv, http.MethodPost, "/api/v1/agents/"+buildAgent.ID+"/outbound-message", agentTok, OutboundMessageRequest{
		ConversationID: unsolicitedConv.ID,
		Msg:            "Unsolicited delegate DM",
	})
	require.Equal(t, http.StatusForbidden, unsolicitedRec.Code, unsolicitedRec.Body.String())

	// 10. Revoked opt-in between discovery and send -> 403, ZERO writes, ZERO fallback DM.
	beforeCount, err := cs.VoiceProactive().ListUpdates(ctx, alice.ID, store.VoiceProactiveUpdateListOptions{Cursor: 0, Limit: 200, IncludeArchived: true})
	require.NoError(t, err)
	msgsBefore, err := s.ListMessages(ctx, store.MessageFilter{ProjectID: proj.ID, Limit: 200})
	require.NoError(t, err)

	revokeRec := doDelegateUserRequest(t, srv, http.MethodPut, "/api/v1/voice/proactive/preferences", alice, map[string]any{
		"enabled":             false,
		"delivery_mode":       "cards_only",
		"project_scope":       "selected",
		"allowed_project_ids": []string{proj.ID},
		"agent_scope":         "all_in_projects",
		"allowed_categories":  []string{"blocker", "completion", "decision"},
		"expected_revision":   1,
	})
	require.Equal(t, http.StatusOK, revokeRec.Code, revokeRec.Body.String())

	revokedSendRec := doDelegateAgentRequest(t, srv, http.MethodPost, "/api/v1/agents/"+buildAgent.ID+"/outbound-message", agentTok, OutboundMessageRequest{
		Recipient: "voice-delegate:" + alice.ID,
		Msg:       "Should never be written after opt-out.",
		Update: &hubvoice.ProactiveUpdateInput{
			Kind:    "blocker",
			State:   "open",
			Summary: "Should never be written after opt-out.",
		},
	})
	require.Equal(t, http.StatusForbidden, revokedSendRec.Code, revokedSendRec.Body.String())

	afterCount, err := cs.VoiceProactive().ListUpdates(ctx, alice.ID, store.VoiceProactiveUpdateListOptions{Cursor: 0, Limit: 200, IncludeArchived: true})
	require.NoError(t, err)
	msgsAfter, err := s.ListMessages(ctx, store.MessageFilter{ProjectID: proj.ID, Limit: 200})
	require.NoError(t, err)
	require.Equal(t, len(beforeCount), len(afterCount), "revoked opt-in must write 0 proactive updates")
	require.Equal(t, len(msgsBefore), len(msgsAfter), "revoked opt-in must write 0 messages and no fallback DM")

	// 11. Re-enable and test mute_source blocks subsequent sends.
	reEnableRec := doDelegateUserRequest(t, srv, http.MethodPut, "/api/v1/voice/proactive/preferences", alice, map[string]any{
		"enabled":             true,
		"delivery_mode":       "cards_only",
		"project_scope":       "selected",
		"allowed_project_ids": []string{proj.ID},
		"agent_scope":         "all_in_projects",
		"allowed_categories":  []string{"blocker", "completion", "decision"},
		"expected_revision":   2,
	})
	require.Equal(t, http.StatusOK, reEnableRec.Code, reEnableRec.Body.String())

	muteRec := doDelegateUserRequest(t, srv, http.MethodPost, "/api/v1/voice/updates/"+targetUpdate.ID+"/action", alice, map[string]any{
		"action":            "mute_source",
		"expected_revision": undoBody.Update.Revision,
	})
	require.Equal(t, http.StatusOK, muteRec.Code, muteRec.Body.String())

	mutedSendRec := doDelegateAgentRequest(t, srv, http.MethodPost, "/api/v1/agents/"+buildAgent.ID+"/outbound-message", agentTok, OutboundMessageRequest{
		Recipient: "voice-delegate:" + alice.ID,
		Msg:       "Should be blocked after mute_source.",
		Update: &hubvoice.ProactiveUpdateInput{
			Kind:    "completion",
			State:   "open",
			Summary: "Should be blocked after mute_source.",
		},
	})
	require.Equal(t, http.StatusForbidden, mutedSendRec.Code, mutedSendRec.Body.String())

	// 12. Live membership loss strips rows from GET /api/v1/voice/updates and 404s action.
	require.NoError(t, s.DeleteRoleBinding(ctx, aliceBindingID))
	lostListRec := doDelegateUserRequest(t, srv, http.MethodGet, "/api/v1/voice/updates", alice, nil)
	require.Equal(t, http.StatusOK, lostListRec.Code, lostListRec.Body.String())
	var lostBody struct {
		Updates []any `json:"updates"`
	}
	require.NoError(t, json.Unmarshal(lostListRec.Body.Bytes(), &lostBody))
	require.Empty(t, lostBody.Updates, "membership loss must strip inaccessible updates on read")
}
