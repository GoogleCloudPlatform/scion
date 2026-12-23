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
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/GoogleCloudPlatform/scion/pkg/experiments"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/authctx"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/internal/hubstorefakes"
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

	// Seed Alice (project member).
	alice := &store.User{ID: uuid.NewString(), Email: "pa-alice@example.com", DisplayName: "Alice", Role: "member", Status: store.UserStatusActive}
	require.NoError(t, s.CreateUser(ctx, alice))
	bindPricingTestSystemRole(t, s, alice.ID, store.SystemRoleHubMember)

	wakeCh, wakeUnsub := pub.Subscribe("user." + alice.ID + ".voice.proactive")
	defer wakeUnsub()
	userMsgCh, userMsgUnsub := pub.Subscribe("user." + alice.ID + ".message")
	defer userMsgUnsub()

	// Initialize webChatStore so DM watermark updates are exercised end-to-end.
	wcs := NewWebChatStore(cs.DB(), "sqlite")
	require.NoError(t, wcs.Init())
	srv.SetWebChatStore(wcs)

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

	// Malformed voice-delegate address returns 400 ErrCodeAddrMalformed on both eligibility and outbound-message.
	malformedRec := doDelegateAgentRequest(t, srv, http.MethodPost, "/api/v1/agents/"+buildAgent.ID+"/proactive-eligibility", agentTok, map[string]any{
		"recipient": "voice-delegate:pa-alice@example.com",
		"category":  "blocker",
	})
	require.Equal(t, http.StatusBadRequest, malformedRec.Code)
	malformedOutRec := doDelegateAgentRequest(t, srv, http.MethodPost, "/api/v1/agents/"+buildAgent.ID+"/outbound-message", agentTok, OutboundMessageRequest{
		Recipient: "voice-delegate:pa-alice@example.com",
		Msg:       "Malformed recipient",
		Update: &hubvoice.ProactiveUpdateInput{
			Kind:    "blocker",
			State:   "open",
			Summary: "Malformed recipient",
		},
	})
	require.Equal(t, http.StatusBadRequest, malformedOutRec.Code)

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

	// Repeat identical submission -> 200 OK, duplicate, 0 extra rows, 0 extra user.<id>.message events.
	// First drain the single user.<id>.message event from send1 and confirm its persisted message ID.
	var sawUserMsgEvent bool
	msgEventDeadline := time.After(2 * time.Second)
	for !sawUserMsgEvent {
		select {
		case evt := <-userMsgCh:
			var payload UserMessageEvent
			if json.Unmarshal(evt.Data, &payload) == nil && payload.ID == msg1ID {
				sawUserMsgEvent = true
			}
		case <-msgEventDeadline:
			require.Fail(t, "expected user.<id>.message event with persisted message_id after recorded proactive send")
		}
	}

	// Verify DM watermark reflects the persisted message.
	dmKey, err := messages.DMConversationKey("agent", buildAgent.ID, "user", alice.ID)
	require.NoError(t, err)
	dms, err := wcs.ListDMs(ctx, alice.ID)
	require.NoError(t, err)
	var foundDM *WebChatDM
	for i := range dms {
		if dms[i].ConversationKey == dmKey {
			foundDM = &dms[i]
			break
		}
	}
	require.NotNil(t, foundDM, "expected DM watermark row for proactive source message")
	require.Equal(t, msg1ID, foundDM.LastMessageID)

	send2Rec := doDelegateAgentRequest(t, srv, http.MethodPost, "/api/v1/agents/"+buildAgent.ID+"/outbound-message", agentTok, blockerReq)
	require.Equal(t, http.StatusOK, send2Rec.Code, send2Rec.Body.String())
	var send2Body map[string]any
	require.NoError(t, json.Unmarshal(send2Rec.Body.Bytes(), &send2Body))
	require.Equal(t, msg1ID, send2Body["message_id"])
	outcome2, _ := send2Body["update_outcome"].(map[string]any)
	require.Equal(t, "duplicate", outcome2["status"])
	select {
	case extra := <-userMsgCh:
		require.Failf(t, "duplicate proactive retry must emit 0 user.<id>.message events", "got %s", string(extra.Data))
	default:
	}

	// Verify strictly 1 voice_proactive_updates row with source_key = "message:" + msg1ID.
	updatesAfterFirstProof, err := cs.VoiceProactive().ListUpdates(ctx, alice.ID, store.VoiceProactiveUpdateListOptions{Cursor: 0, Limit: 50, IncludeArchived: true})
	require.NoError(t, err)
	require.Len(t, updatesAfterFirstProof, 1)
	require.Equal(t, "message:"+msg1ID, updatesAfterFirstProof[0].SourceKey)
	require.Equal(t, store.VoiceProactiveStatusPending, updatesAfterFirstProof[0].DeliveryStatus)
	rev1UpdateID := updatesAfterFirstProof[0].ID

	// Verify content-free wake event was published on user.<alice.ID>.voice.proactive after commit.
	var sawUpdateWake bool
	drainDeadline := time.After(2 * time.Second)
	for !sawUpdateWake {
		select {
		case evt := <-wakeCh:
			if bytesPayload := evt.Data; len(bytesPayload) > 0 {
				var wake hubvoice.ProactiveWakeEvent
				if json.Unmarshal(bytesPayload, &wake) == nil && wake.Kind == "update_changed" {
					sawUpdateWake = true
				}
			}
		case <-drainDeadline:
			require.Fail(t, "expected update_changed wake event on user.<id>.voice.proactive")
		}
	}

	// Explicit idempotency_key retry deduplicates even when topic is empty.
	idemReq := OutboundMessageRequest{
		Recipient: "voice-delegate:" + alice.ID,
		Msg:       "Build completed successfully.",
		Update: &hubvoice.ProactiveUpdateInput{
			Kind:           "completion",
			State:          "open",
			Summary:        "Build completed successfully.",
			IdempotencyKey: "build-complete-idem-1",
		},
	}
	idem1Rec := doDelegateAgentRequest(t, srv, http.MethodPost, "/api/v1/agents/"+buildAgent.ID+"/outbound-message", agentTok, idemReq)
	require.Equal(t, http.StatusOK, idem1Rec.Code, idem1Rec.Body.String())
	var idem1Body map[string]any
	require.NoError(t, json.Unmarshal(idem1Rec.Body.Bytes(), &idem1Body))
	idem2Rec := doDelegateAgentRequest(t, srv, http.MethodPost, "/api/v1/agents/"+buildAgent.ID+"/outbound-message", agentTok, idemReq)
	require.Equal(t, http.StatusOK, idem2Rec.Code, idem2Rec.Body.String())
	var idem2Body map[string]any
	require.NoError(t, json.Unmarshal(idem2Rec.Body.Bytes(), &idem2Body))
	require.Equal(t, idem1Body["message_id"], idem2Body["message_id"])
	require.Equal(t, "duplicate", idem2Body["update_outcome"].(map[string]any)["status"])

	// 6. Topic state machine: stale previous_revision -> 409 stale_topic_revision;
	// legal transition open -> open (supersedes rev 1) -> resolved (resolves rev 2);
	// illegal transition out of resolved -> 409 illegal_topic_transition.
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
	openRev2Rec := doDelegateAgentRequest(t, srv, http.MethodPost, "/api/v1/agents/"+buildAgent.ID+"/outbound-message", agentTok, OutboundMessageRequest{
		Recipient: "voice-delegate:" + alice.ID,
		Msg:       "Release still blocked on flaky test.",
		Update: &hubvoice.ProactiveUpdateInput{
			Kind:             "blocker",
			Topic:            "release-blocker",
			State:            "open",
			PreviousRevision: &rev1,
			Summary:          "Release still blocked on flaky test.",
		},
	})
	require.Equal(t, http.StatusOK, openRev2Rec.Code, openRev2Rec.Body.String())
	var openRev2Body map[string]any
	require.NoError(t, json.Unmarshal(openRev2Rec.Body.Bytes(), &openRev2Body))
	rev2UpdateID := openRev2Body["update_outcome"].(map[string]any)["update_id"].(string)

	// Verify rev 1 transitioned to superseded.
	rev1AfterSupersede, err := cs.VoiceProactive().GetUpdate(ctx, alice.ID, rev1UpdateID)
	require.NoError(t, err)
	require.Equal(t, store.VoiceProactiveStatusSuperseded, rev1AfterSupersede.DeliveryStatus)
	require.Equal(t, store.VoiceProactiveTopicSuperseded, rev1AfterSupersede.TopicState)

	rev2 := int64(2)
	resolveRec := doDelegateAgentRequest(t, srv, http.MethodPost, "/api/v1/agents/"+buildAgent.ID+"/outbound-message", agentTok, OutboundMessageRequest{
		Recipient: "voice-delegate:" + alice.ID,
		Msg:       "Release blocker resolved.",
		Update: &hubvoice.ProactiveUpdateInput{
			Kind:             "blocker",
			Topic:            "release-blocker",
			State:            "resolved",
			PreviousRevision: &rev2,
			Summary:          "Release blocker resolved.",
		},
	})
	require.Equal(t, http.StatusOK, resolveRec.Code, resolveRec.Body.String())
	var resolveBody map[string]any
	require.NoError(t, json.Unmarshal(resolveRec.Body.Bytes(), &resolveBody))
	rev3UpdateID := resolveBody["update_outcome"].(map[string]any)["update_id"].(string)

	// Verify rev 2 transitioned to resolved.
	rev2AfterResolve, err := cs.VoiceProactive().GetUpdate(ctx, alice.ID, rev2UpdateID)
	require.NoError(t, err)
	require.Equal(t, store.VoiceProactiveStatusResolved, rev2AfterResolve.DeliveryStatus)
	require.Equal(t, store.VoiceProactiveTopicResolved, rev2AfterResolve.TopicState)

	// Verify terminal-state item actions on superseded & resolved rows via HTTP.
	for _, terminalID := range []string{rev1UpdateID, rev3UpdateID} {
		row, getErr := cs.VoiceProactive().GetUpdate(ctx, alice.ID, terminalID)
		require.NoError(t, getErr)
		for _, disallowed := range []string{"later", "dismiss", "undo_dismiss", "play"} {
			rec := doDelegateUserRequest(t, srv, http.MethodPost, "/api/v1/voice/updates/"+terminalID+"/action", alice, map[string]any{
				"action":            disallowed,
				"expected_revision": row.Revision,
			})
			require.Equal(t, http.StatusConflict, rec.Code, "disallowed action=%s on status=%s", disallowed, row.DeliveryStatus)
		}
		// mark_seen is allowed on terminal rows and does not mutate delivery_status.
		seenRec := doDelegateUserRequest(t, srv, http.MethodPost, "/api/v1/voice/updates/"+terminalID+"/action", alice, map[string]any{
			"action":            "mark_seen",
			"expected_revision": row.Revision,
		})
		require.Equal(t, http.StatusOK, seenRec.Code, seenRec.Body.String())
		reloaded, getErr := cs.VoiceProactive().GetUpdate(ctx, alice.ID, terminalID)
		require.NoError(t, getErr)
		require.Equal(t, row.DeliveryStatus, reloaded.DeliveryStatus)
	}

	rev3 := int64(3)
	reopenRec := doDelegateAgentRequest(t, srv, http.MethodPost, "/api/v1/agents/"+buildAgent.ID+"/outbound-message", agentTok, OutboundMessageRequest{
		Recipient: "voice-delegate:" + alice.ID,
		Msg:       "Attempting illegal reopen.",
		Update: &hubvoice.ProactiveUpdateInput{
			Kind:             "blocker",
			Topic:            "release-blocker",
			State:            "open",
			PreviousRevision: &rev3,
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
	decRes, err := s.CreateDecisionPrompt(ctx, &store.DecisionPromptInput{
		Message:        promptMsg,
		Intro:          "Choose deploy target",
		AskerAgentID:   buildAgent.ID,
		AskerAgentName: buildAgent.Name,
		Decisions: []messages.Decision{{
			Key:      "deploy-target",
			Question: "Where to deploy?",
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
	projIDPtr := proj.ID
	unsolicitedConv := &store.Conversation{
		ID:          uuid.NewString(),
		ExternalRef: "dm:agent:" + buildAgent.ID + ":delegate:" + del.ID,
		Kind:        "direct",
		Surface:     "native",
		ProjectID:   &projIDPtr,
	}
	require.NoError(t, s.CreateConversation(ctx, unsolicitedConv))
	unsolicitedRec := doDelegateAgentRequest(t, srv, http.MethodPost, "/api/v1/agents/"+buildAgent.ID+"/outbound-message", agentTok, OutboundMessageRequest{
		ConversationRef: "conv:" + unsolicitedConv.ID,
		Msg:             "Unsolicited delegate DM",
	})
	require.Equal(t, http.StatusForbidden, unsolicitedRec.Code, unsolicitedRec.Body.String())

	// 10. Revoked opt-in between discovery and send -> 403, ZERO writes, ZERO fallback DM.
	beforeCount, err := cs.VoiceProactive().ListUpdates(ctx, alice.ID, store.VoiceProactiveUpdateListOptions{Cursor: 0, Limit: 200, IncludeArchived: true})
	require.NoError(t, err)
	msgsBefore, err := s.ListMessages(ctx, store.MessageFilter{ProjectID: proj.ID}, store.ListOptions{Limit: 200})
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
	msgsAfter, err := s.ListMessages(ctx, store.MessageFilter{ProjectID: proj.ID}, store.ListOptions{Limit: 200})
	require.NoError(t, err)
	require.Equal(t, len(beforeCount), len(afterCount), "revoked opt-in must write 0 proactive updates")
	require.Equal(t, len(msgsBefore.Items), len(msgsAfter.Items), "revoked opt-in must write 0 messages and no fallback DM")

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

	lostActionRec := doDelegateUserRequest(t, srv, http.MethodPost, "/api/v1/voice/updates/"+targetUpdate.ID+"/action", alice, map[string]any{
		"action":            "mark_seen",
		"expected_revision": undoBody.Update.Revision + 1,
	})
	require.Equal(t, http.StatusNotFound, lostActionRec.Code, "membership loss must reject item action with 404")

	// 13. In-tx eligibility TOCTOU recheck: if opt-in is revoked between routing
	// and WithTx, SubmitUpdate refuses with ErrProactiveIneligible and writes 0
	// messages and 0 proactive updates.
	toctouAgent := &store.Agent{
		ID:          uuid.NewString(),
		Slug:        "toctou-build",
		Name:        "TOCTOU Build",
		ProjectID:   proj.ID,
		OwnerID:     alice.ID,
		MessageMode: store.MessageModeProject,
	}
	require.NoError(t, s.CreateAgent(ctx, toctouAgent))
	bindProjectRoleForDelegateTest(t, s, alice.ID, proj.ID, store.ProjectRoleMember)
	prefsNow, err := cs.VoiceProactive().GetPreferences(ctx, alice.ID)
	require.NoError(t, err)
	prefsNow.Enabled = true
	prefsNow.ProjectScope = store.VoiceProactiveProjectScopeSelected
	prefsNow.AllowedProjectIDs = []string{proj.ID}
	prefsNow.MutedAgentIDs = []string{}
	savedTOCTOU, err := cs.VoiceProactive().SavePreferences(ctx, prefsNow, prefsNow.Revision)
	require.NoError(t, err)

	toctouBeforeUpdates, err := cs.VoiceProactive().ListUpdates(ctx, alice.ID, store.VoiceProactiveUpdateListOptions{Cursor: 0, Limit: 200, IncludeArchived: true})
	require.NoError(t, err)
	toctouBeforeMsgs, err := s.ListMessages(ctx, store.MessageFilter{ProjectID: proj.ID}, store.ListOptions{Limit: 200})
	require.NoError(t, err)

	// Simulate opt-in revocation occurring right after routing checks pass and
	// before SubmitUpdate's transaction runs.
	baseDeps := voiceProactiveDeps{srv}
	toctouDeps := &toctouRevokeProactiveDeps{
		ProactiveDeps: baseDeps,
		onBeforeTx: func() {
			revoked := *savedTOCTOU
			revoked.Enabled = false
			_, _ = cs.VoiceProactive().SavePreferences(ctx, &revoked, savedTOCTOU.Revision)
		},
	}
	toctouSvc := hubvoice.NewProactiveService(toctouDeps)
	_, toctouErr := toctouSvc.SubmitUpdate(ctx, hubvoice.SubmitUpdateInput{
		OwnerUserID:    alice.ID,
		Agent:          toctouAgent,
		ProjectSlug:    proj.Slug,
		ConversationID: uuid.NewString(),
		StoreMsg: &store.Message{
			ID:          uuid.NewString(),
			ProjectID:   proj.ID,
			Sender:      "agent:" + toctouAgent.Slug,
			SenderID:    toctouAgent.ID,
			Recipient:   "user:" + alice.Email,
			RecipientID: alice.ID,
			Msg:         "TOCTOU blocked update",
			Type:        "input-needed",
			AgentID:     toctouAgent.ID,
		},
		Update: &hubvoice.ProactiveUpdateInput{
			Kind:    "blocker",
			State:   "open",
			Summary: "TOCTOU blocked update",
		},
	})
	require.ErrorIs(t, toctouErr, hubvoice.ErrProactiveIneligible)

	toctouAfterUpdates, err := cs.VoiceProactive().ListUpdates(ctx, alice.ID, store.VoiceProactiveUpdateListOptions{Cursor: 0, Limit: 200, IncludeArchived: true})
	require.NoError(t, err)
	toctouAfterMsgs, err := s.ListMessages(ctx, store.MessageFilter{ProjectID: proj.ID}, store.ListOptions{Limit: 200})
	require.NoError(t, err)
	require.Equal(t, len(toctouBeforeUpdates), len(toctouAfterUpdates), "in-tx eligibility refusal must write 0 proactive updates")
	require.Equal(t, len(toctouBeforeMsgs.Items), len(toctouAfterMsgs.Items), "in-tx eligibility refusal must write 0 messages")

	// 14. Unsupported companion payloads on voice-delegate:<user-id> are
	// rejected with 400 validation_error and write 0 messages, 0 updates, and 0 decisions.
	setServerExperimentDefault(t, srv, experiments.Decisions, true)
	setServerExperimentDefault(t, srv, experiments.AgentSecrets, true)
	setServerExperimentDefault(t, srv, experiments.CommandRequests, true)

	prefsCompanion, err := cs.VoiceProactive().GetPreferences(ctx, alice.ID)
	require.NoError(t, err)
	prefsCompanion.Enabled = true
	prefsCompanion.ProjectScope = store.VoiceProactiveProjectScopeSelected
	prefsCompanion.AllowedProjectIDs = []string{proj.ID}
	prefsCompanion.MutedAgentIDs = []string{}
	_, err = cs.VoiceProactive().SavePreferences(ctx, prefsCompanion, prefsCompanion.Revision)
	require.NoError(t, err)

	compBeforeUpdates, err := cs.VoiceProactive().ListUpdates(ctx, alice.ID, store.VoiceProactiveUpdateListOptions{Cursor: 0, Limit: 200, IncludeArchived: true})
	require.NoError(t, err)
	compBeforeMsgs, err := s.ListMessages(ctx, store.MessageFilter{ProjectID: proj.ID}, store.ListOptions{Limit: 200})
	require.NoError(t, err)

	companionPayloads := []struct {
		name string
		req  OutboundMessageRequest
	}{
		{
			name: "inline_decisions",
			req: OutboundMessageRequest{
				Recipient: "voice-delegate:" + alice.ID,
				Msg:       "Inline decision",
				Decisions: []messages.DecisionInput{{
					ID:       "inline-dec",
					Question: "Proceed?",
					Choices:  []messages.ChoiceInput{{Label: "Yes"}, {Label: "No"}},
				}},
				Update: &hubvoice.ProactiveUpdateInput{Kind: "blocker", State: "open", Summary: "Inline decision"},
			},
		},
		{
			name: "inline_secret_requests",
			req: OutboundMessageRequest{
				Recipient: "voice-delegate:" + alice.ID,
				Msg:       "Inline secret",
				SecretRequests: []messages.SecretRequestInput{{
					Key:         "API_TOKEN",
					Description: "Token",
				}},
				Update: &hubvoice.ProactiveUpdateInput{Kind: "blocker", State: "open", Summary: "Inline secret"},
			},
		},
		{
			name: "inline_command_request",
			req: OutboundMessageRequest{
				Recipient: "voice-delegate:" + alice.ID,
				Msg:       "Inline command",
				CommandRequest: &messages.CommandRequestInput{
					Key:    "run-check",
					Script: "echo hi",
				},
				Update: &hubvoice.ProactiveUpdateInput{Kind: "blocker", State: "open", Summary: "Inline command"},
			},
		},
		{
			name: "inline_attachment_ids",
			req: OutboundMessageRequest{
				Recipient:     "voice-delegate:" + alice.ID,
				Msg:           "With attachment id",
				AttachmentIDs: []string{uuid.NewString()},
				Update:        &hubvoice.ProactiveUpdateInput{Kind: "blocker", State: "open", Summary: "With attachment id"},
			},
		},
		{
			name: "inline_attachments",
			req: OutboundMessageRequest{
				Recipient:   "voice-delegate:" + alice.ID,
				Msg:         "With attachment path",
				Attachments: []string{"/workspace/report.txt"},
				Update:      &hubvoice.ProactiveUpdateInput{Kind: "blocker", State: "open", Summary: "With attachment path"},
			},
		},
		{
			name: "custom_message_type",
			req: OutboundMessageRequest{
				Recipient: "voice-delegate:" + alice.ID,
				Msg:       "With custom type",
				Type:      "instruction",
				Update:    &hubvoice.ProactiveUpdateInput{Kind: "blocker", State: "open", Summary: "With custom type"},
			},
		},
	}

	for _, tc := range companionPayloads {
		rec := doDelegateAgentRequest(t, srv, http.MethodPost, "/api/v1/agents/"+buildAgent.ID+"/outbound-message", agentTok, tc.req)
		require.Equal(t, http.StatusBadRequest, rec.Code, "companion case=%s body=%s", tc.name, rec.Body.String())
	}

	compAfterUpdates, err := cs.VoiceProactive().ListUpdates(ctx, alice.ID, store.VoiceProactiveUpdateListOptions{Cursor: 0, Limit: 200, IncludeArchived: true})
	require.NoError(t, err)
	compAfterMsgs, err := s.ListMessages(ctx, store.MessageFilter{ProjectID: proj.ID}, store.ListOptions{Limit: 200})
	require.NoError(t, err)
	require.Equal(t, len(compBeforeUpdates), len(compAfterUpdates), "rejected companion payloads must write 0 updates")
	require.Equal(t, len(compBeforeMsgs.Items), len(compAfterMsgs.Items), "rejected companion payloads must write 0 messages")

	// 15. Topic closure closes topic_state on already-dismissed and already-spoken
	// prior rows while preserving their delivery_status and blocking undo_dismiss/play/later.
	for _, closeState := range []string{"resolved", "superseded"} {
		topicName := "dismiss-close-" + closeState
		openRec := doDelegateAgentRequest(t, srv, http.MethodPost, "/api/v1/agents/"+buildAgent.ID+"/outbound-message", agentTok, OutboundMessageRequest{
			Recipient: "voice-delegate:" + alice.ID,
			Msg:       "Open topic item",
			Update: &hubvoice.ProactiveUpdateInput{
				Kind:    "blocker",
				Topic:   topicName,
				State:   "open",
				Summary: "Open topic item",
			},
		})
		require.Equal(t, http.StatusOK, openRec.Code, openRec.Body.String())
		var openBody map[string]any
		require.NoError(t, json.Unmarshal(openRec.Body.Bytes(), &openBody))
		uID := openBody["update_outcome"].(map[string]any)["update_id"].(string)

		// Dismiss the open row.
		dRec := doDelegateUserRequest(t, srv, http.MethodPost, "/api/v1/voice/updates/"+uID+"/action", alice, map[string]any{
			"action":            "dismiss",
			"expected_revision": 1,
		})
		require.Equal(t, http.StatusOK, dRec.Code, dRec.Body.String())

		// Close the topic (resolved or superseded).
		prevR := int64(1)
		closeRec := doDelegateAgentRequest(t, srv, http.MethodPost, "/api/v1/agents/"+buildAgent.ID+"/outbound-message", agentTok, OutboundMessageRequest{
			Recipient: "voice-delegate:" + alice.ID,
			Msg:       "Topic closed",
			Update: &hubvoice.ProactiveUpdateInput{
				Kind:             "blocker",
				Topic:            topicName,
				State:            closeState,
				PreviousRevision: &prevR,
				Summary:          "Topic closed",
			},
		})
		require.Equal(t, http.StatusOK, closeRec.Code, closeRec.Body.String())

		// Prior dismissed row preserves delivery_status=="dismissed" and now has closed topic_state.
		closedPrior, err := cs.VoiceProactive().GetUpdate(ctx, alice.ID, uID)
		require.NoError(t, err)
		require.Equal(t, store.VoiceProactiveStatusDismissed, closedPrior.DeliveryStatus)
		require.Equal(t, closeState, closedPrior.TopicState)

		for _, disallowed := range []string{"undo_dismiss", "play", "later"} {
			actRec := doDelegateUserRequest(t, srv, http.MethodPost, "/api/v1/voice/updates/"+uID+"/action", alice, map[string]any{
				"action":            disallowed,
				"expected_revision": closedPrior.Revision,
			})
			require.Equal(t, http.StatusConflict, actRec.Code, "action=%s on dismissed %s topic must 409", disallowed, closeState)
		}
		stillDismissed, err := cs.VoiceProactive().GetUpdate(ctx, alice.ID, uID)
		require.NoError(t, err)
		require.Equal(t, store.VoiceProactiveStatusDismissed, stillDismissed.DeliveryStatus)
	}

	// Seed a spoken row on a topic, resolve the topic, and verify spoken row
	// keeps delivery_status=="spoken", closes topic_state=="resolved", and refuses
	// later/dismiss/play/undo_dismiss with 409 action_conflict.
	spokenTopic := "spoken-close-topic"
	spokenOpenRec := doDelegateAgentRequest(t, srv, http.MethodPost, "/api/v1/agents/"+buildAgent.ID+"/outbound-message", agentTok, OutboundMessageRequest{
		Recipient: "voice-delegate:" + alice.ID,
		Msg:       "Spoken item",
		Update: &hubvoice.ProactiveUpdateInput{
			Kind:    "blocker",
			Topic:   spokenTopic,
			State:   "open",
			Summary: "Spoken item",
		},
	})
	require.Equal(t, http.StatusOK, spokenOpenRec.Code, spokenOpenRec.Body.String())
	var spokenOpenBody map[string]any
	require.NoError(t, json.Unmarshal(spokenOpenRec.Body.Bytes(), &spokenOpenBody))
	spokenUID := spokenOpenBody["update_outcome"].(map[string]any)["update_id"].(string)
	spokenRow, err := cs.VoiceProactive().GetUpdate(ctx, alice.ID, spokenUID)
	require.NoError(t, err)
	spokenRow.DeliveryStatus = store.VoiceProactiveStatusSpoken
	_, err = cs.VoiceProactive().UpdateItemCAS(ctx, spokenRow, spokenRow.Revision)
	require.NoError(t, err)

	spokenPrevR := int64(1)
	spokenCloseRec := doDelegateAgentRequest(t, srv, http.MethodPost, "/api/v1/agents/"+buildAgent.ID+"/outbound-message", agentTok, OutboundMessageRequest{
		Recipient: "voice-delegate:" + alice.ID,
		Msg:       "Spoken topic resolved",
		Update: &hubvoice.ProactiveUpdateInput{
			Kind:             "blocker",
			Topic:            spokenTopic,
			State:            "resolved",
			PreviousRevision: &spokenPrevR,
			Summary:          "Spoken topic resolved",
		},
	})
	require.Equal(t, http.StatusOK, spokenCloseRec.Code, spokenCloseRec.Body.String())

	spokenAfterClose, err := cs.VoiceProactive().GetUpdate(ctx, alice.ID, spokenUID)
	require.NoError(t, err)
	require.Equal(t, store.VoiceProactiveStatusSpoken, spokenAfterClose.DeliveryStatus)
	require.Equal(t, store.VoiceProactiveTopicResolved, spokenAfterClose.TopicState)
	for _, disallowed := range []string{"later", "dismiss", "play", "undo_dismiss"} {
		actRec := doDelegateUserRequest(t, srv, http.MethodPost, "/api/v1/voice/updates/"+spokenUID+"/action", alice, map[string]any{
			"action":            disallowed,
			"expected_revision": spokenAfterClose.Revision,
		})
		require.Equal(t, http.StatusConflict, actRec.Code, "action=%s on spoken closed topic must 409", disallowed)
	}

	// 16. Reject decision_id on non-decision kinds (nonexistent UUID and
	// foreign-project pending decision_id) with 400 and 0 writes.
	foreignProj := &store.Project{ID: uuid.NewString(), Name: "Foreign", Slug: "foreign"}
	require.NoError(t, s.CreateProject(ctx, foreignProj))
	foreignAgent := &store.Agent{
		ID:          uuid.NewString(),
		Slug:        "foreign-build",
		Name:        "Foreign Build",
		ProjectID:   foreignProj.ID,
		OwnerID:     alice.ID,
		MessageMode: store.MessageModeProject,
	}
	require.NoError(t, s.CreateAgent(ctx, foreignAgent))
	foreignDecRes, err := s.CreateDecisionPrompt(ctx, &store.DecisionPromptInput{
		Message: &store.Message{
			ID:          uuid.NewString(),
			ProjectID:   foreignProj.ID,
			Sender:      "agent:" + foreignAgent.Slug,
			SenderID:    foreignAgent.ID,
			Recipient:   "user:" + alice.Email,
			RecipientID: alice.ID,
			Msg:         "Foreign decision",
			Type:        messages.TypeDecisionPrompt,
			AgentID:     foreignAgent.ID,
		},
		Intro:          "Foreign decision",
		AskerAgentID:   foreignAgent.ID,
		AskerAgentName: foreignAgent.Name,
		Decisions: []messages.Decision{{
			Key:      "foreign-dec",
			Question: "Foreign question?",
			Choices: []messages.Choice{
				{ID: "a", Label: "A"},
				{ID: "b", Label: "B"},
			},
		}},
	})
	require.NoError(t, err)
	foreignDecID := foreignDecRes.Decisions[0].RowID

	decGuardBeforeUpdates, err := cs.VoiceProactive().ListUpdates(ctx, alice.ID, store.VoiceProactiveUpdateListOptions{Cursor: 0, Limit: 200, IncludeArchived: true})
	require.NoError(t, err)
	decGuardBeforeMsgs, err := s.ListMessages(ctx, store.MessageFilter{ProjectID: proj.ID}, store.ListOptions{Limit: 200})
	require.NoError(t, err)

	for _, kind := range []string{"completion", "blocker"} {
		for _, decID := range []string{uuid.NewString(), foreignDecID} {
			rec := doDelegateAgentRequest(t, srv, http.MethodPost, "/api/v1/agents/"+buildAgent.ID+"/outbound-message", agentTok, OutboundMessageRequest{
				Recipient: "voice-delegate:" + alice.ID,
				Msg:       "Non-decision with decision_id",
				Update: &hubvoice.ProactiveUpdateInput{
					Kind:       kind,
					State:      "open",
					Summary:    "Non-decision with decision_id",
					DecisionID: decID,
				},
			})
			require.Equal(t, http.StatusBadRequest, rec.Code, "kind=%s decID=%s must 400", kind, decID)
		}
	}

	// 17. Reject conflicting addressing fields combined with voice-delegate:.
	for _, tc := range []struct {
		name string
		req  OutboundMessageRequest
	}{
		{
			name: "with_recipient_id",
			req: OutboundMessageRequest{
				Recipient:   "voice-delegate:" + alice.ID,
				RecipientID: alice.ID,
				Msg:         "Conflict",
				Update:      &hubvoice.ProactiveUpdateInput{Kind: "blocker", State: "open", Summary: "Conflict"},
			},
		},
		{
			name: "with_conversation_id",
			req: OutboundMessageRequest{
				Recipient:      "voice-delegate:" + alice.ID,
				ConversationID: uuid.NewString(),
				Msg:            "Conflict",
				Update:         &hubvoice.ProactiveUpdateInput{Kind: "blocker", State: "open", Summary: "Conflict"},
			},
		},
		{
			name: "with_conversation_ref",
			req: OutboundMessageRequest{
				Recipient:       "voice-delegate:" + alice.ID,
				ConversationRef: "conv:" + uuid.NewString(),
				Msg:             "Conflict",
				Update:          &hubvoice.ProactiveUpdateInput{Kind: "blocker", State: "open", Summary: "Conflict"},
			},
		},
	} {
		rec := doDelegateAgentRequest(t, srv, http.MethodPost, "/api/v1/agents/"+buildAgent.ID+"/outbound-message", agentTok, tc.req)
		require.Equal(t, http.StatusBadRequest, rec.Code, "address conflict case=%s must 400", tc.name)
	}

	decGuardAfterUpdates, err := cs.VoiceProactive().ListUpdates(ctx, alice.ID, store.VoiceProactiveUpdateListOptions{Cursor: 0, Limit: 200, IncludeArchived: true})
	require.NoError(t, err)
	decGuardAfterMsgs, err := s.ListMessages(ctx, store.MessageFilter{ProjectID: proj.ID}, store.ListOptions{Limit: 200})
	require.NoError(t, err)
	require.Equal(t, len(decGuardBeforeUpdates), len(decGuardAfterUpdates), "rejected decision_id/address-conflict sends must write 0 updates")
	require.Equal(t, len(decGuardBeforeMsgs.Items), len(decGuardAfterMsgs.Items), "rejected decision_id/address-conflict sends must write 0 messages")

	// 18. Standalone no-key retry deduplicates immediately, and after mark_seen
	// a second identical standalone summary creates a second message and update row.
	standaloneReq := OutboundMessageRequest{
		Recipient: "voice-delegate:" + alice.ID,
		Msg:       "Nightly build green.",
		Update: &hubvoice.ProactiveUpdateInput{
			Kind:    "completion",
			State:   "open",
			Summary: "Nightly build green.",
		},
	}
	st1Rec := doDelegateAgentRequest(t, srv, http.MethodPost, "/api/v1/agents/"+buildAgent.ID+"/outbound-message", agentTok, standaloneReq)
	require.Equal(t, http.StatusOK, st1Rec.Code, st1Rec.Body.String())
	var st1Body map[string]any
	require.NoError(t, json.Unmarshal(st1Rec.Body.Bytes(), &st1Body))
	st1MsgID := st1Body["message_id"].(string)
	st1UpdateID := st1Body["update_outcome"].(map[string]any)["update_id"].(string)

	// Immediate repeat deduplicates.
	st2Rec := doDelegateAgentRequest(t, srv, http.MethodPost, "/api/v1/agents/"+buildAgent.ID+"/outbound-message", agentTok, standaloneReq)
	require.Equal(t, http.StatusOK, st2Rec.Code, st2Rec.Body.String())
	var st2Body map[string]any
	require.NoError(t, json.Unmarshal(st2Rec.Body.Bytes(), &st2Body))
	require.Equal(t, st1MsgID, st2Body["message_id"])
	require.Equal(t, "duplicate", st2Body["update_outcome"].(map[string]any)["status"])

	// Mark the first row seen, then send the identical standalone summary again -> fresh message & update.
	markSeenRec := doDelegateUserRequest(t, srv, http.MethodPost, "/api/v1/voice/updates/"+st1UpdateID+"/action", alice, map[string]any{
		"action":            "mark_seen",
		"expected_revision": 1,
	})
	require.Equal(t, http.StatusOK, markSeenRec.Code, markSeenRec.Body.String())

	st3Rec := doDelegateAgentRequest(t, srv, http.MethodPost, "/api/v1/agents/"+buildAgent.ID+"/outbound-message", agentTok, standaloneReq)
	require.Equal(t, http.StatusOK, st3Rec.Code, st3Rec.Body.String())
	var st3Body map[string]any
	require.NoError(t, json.Unmarshal(st3Rec.Body.Bytes(), &st3Body))
	require.NotEqual(t, st1MsgID, st3Body["message_id"])
	require.Equal(t, "recorded", st3Body["update_outcome"].(map[string]any)["status"])
	require.NotEqual(t, st1UpdateID, st3Body["update_outcome"].(map[string]any)["update_id"])

	// 19. Browser origin & Sec-Fetch-Site semantics for cookie-bridged human sessions:
	//   - Same-origin browser GETs (Sec-Fetch-Site: same-origin, no Origin) -> 200
	//   - Cross-site GETs (Sec-Fetch-Site: cross-site) -> 403
	//   - Cross-site PUT/POST (cross-site Origin or Sec-Fetch-Site: cross-site) -> 403
	//   - Same-origin PUT/POST (matching Origin) -> 200
	doBrowserReq := func(method, path string, body any, headers map[string]string) *httptest.ResponseRecorder {
		var buf bytes.Buffer
		if body != nil {
			require.NoError(t, json.NewEncoder(&buf).Encode(body))
		}
		req := httptest.NewRequest(method, "https://hub.example.com"+path, &buf)
		req.Host = "hub.example.com"
		req.Header.Set("Content-Type", "application/json")
		tok, _, tokErr := srv.userTokenService.GenerateAccessToken(alice.ID, alice.Email, alice.DisplayName, alice.Role, ClientTypeWeb)
		require.NoError(t, tokErr)
		req.Header.Set("Authorization", "Bearer "+tok)
		for k, v := range headers {
			req.Header.Set(k, v)
		}
		req = req.WithContext(authctx.WithCookieBridged(req.Context()))
		rec := httptest.NewRecorder()
		srv.Handler().ServeHTTP(rec, req)
		return rec
	}

	for _, getPath := range []string{
		"/api/v1/voice/proactive/preferences",
		"/api/v1/voice/proactive/devices/vi_laptop_1",
		"/api/v1/voice/updates",
	} {
		// Same-origin browser fetch GET omits Origin and sends Sec-Fetch-Site: same-origin -> 200.
		okRec := doBrowserReq(http.MethodGet, getPath, nil, map[string]string{
			"Sec-Fetch-Site": "same-origin",
		})
		require.Equal(t, http.StatusOK, okRec.Code, "same-origin browser GET %s body=%s", getPath, okRec.Body.String())

		// Cross-site GET -> 403.
		badRec := doBrowserReq(http.MethodGet, getPath, nil, map[string]string{
			"Sec-Fetch-Site": "cross-site",
		})
		require.Equal(t, http.StatusForbidden, badRec.Code, "cross-site GET %s", getPath)
	}

	curPrefs, err := cs.VoiceProactive().GetPreferences(ctx, alice.ID)
	require.NoError(t, err)
	curDev, err := cs.VoiceProactive().GetDevicePermission(ctx, alice.ID, "vi_laptop_1")
	require.NoError(t, err)
	st3UpdateID := st3Body["update_outcome"].(map[string]any)["update_id"].(string)

	// Cross-site PUT / POST -> 403.
	require.Equal(t, http.StatusForbidden, doBrowserReq(http.MethodPut, "/api/v1/voice/proactive/preferences", map[string]any{
		"enabled":           true,
		"delivery_mode":     "cards_only",
		"project_scope":     "all",
		"agent_scope":       "all_in_projects",
		"expected_revision": curPrefs.Revision,
	}, map[string]string{
		"Origin":         "https://evil.example",
		"Sec-Fetch-Site": "cross-site",
	}).Code)
	require.Equal(t, http.StatusForbidden, doBrowserReq(http.MethodPut, "/api/v1/voice/proactive/devices/vi_laptop_1", map[string]any{
		"device_label":        "Evil",
		"allow_announcements": true,
		"muted":               false,
		"expected_revision":   curDev.Revision,
	}, map[string]string{
		"Sec-Fetch-Site": "cross-site",
	}).Code)
	require.Equal(t, http.StatusForbidden, doBrowserReq(http.MethodPost, "/api/v1/voice/updates/"+st3UpdateID+"/action", map[string]any{
		"action":            "mark_seen",
		"expected_revision": 1,
	}, map[string]string{
		"Origin":         "https://evil.example",
		"Sec-Fetch-Site": "same-origin",
	}).Code)

	// Same-origin PUT / POST with matching Origin -> 200.
	sameOriginHdrs := map[string]string{
		"Origin":         "https://hub.example.com",
		"Sec-Fetch-Site": "same-origin",
	}
	require.Equal(t, http.StatusOK, doBrowserReq(http.MethodPut, "/api/v1/voice/proactive/preferences", map[string]any{
		"enabled":             true,
		"delivery_mode":       "cards_only",
		"project_scope":       "selected",
		"allowed_project_ids": []string{proj.ID},
		"agent_scope":         "all_in_projects",
		"allowed_categories":  []string{"blocker", "completion", "decision"},
		"expected_revision":   curPrefs.Revision,
	}, sameOriginHdrs).Code)
	require.Equal(t, http.StatusOK, doBrowserReq(http.MethodPut, "/api/v1/voice/proactive/devices/vi_laptop_1", map[string]any{
		"device_label":        "This laptop",
		"allow_announcements": false,
		"muted":               true,
		"expected_revision":   curDev.Revision,
	}, sameOriginHdrs).Code)
	st3Row, err := cs.VoiceProactive().GetUpdate(ctx, alice.ID, st3UpdateID)
	require.NoError(t, err)
	require.Equal(t, http.StatusOK, doBrowserReq(http.MethodPost, "/api/v1/voice/updates/"+st3UpdateID+"/action", map[string]any{
		"action":            "mark_seen",
		"expected_revision": st3Row.Revision,
	}, sameOriginHdrs).Code)

	// 20. Project-read authorization enforcement:
	//   (a) An agent in an unrelated project (where Alice has no membership) is
	//       ineligible and refused even when Alice has enabled=true, project_scope="all".
	//   (b) After removing Alice's role binding from an authorized project, that
	//       project's agent is immediately ineligible and refused with 0 writes.
	curPrefsAll, err := cs.VoiceProactive().GetPreferences(ctx, alice.ID)
	require.NoError(t, err)
	curPrefsAll.Enabled = true
	curPrefsAll.ProjectScope = store.VoiceProactiveProjectScopeAll
	curPrefsAll.AgentScope = store.VoiceProactiveAgentScopeAllInProjects
	curPrefsAll.MutedAgentIDs = []string{}
	_, err = cs.VoiceProactive().SavePreferences(ctx, curPrefsAll, curPrefsAll.Revision)
	require.NoError(t, err)

	projB := &store.Project{ID: uuid.NewString(), Name: "Project B", Slug: "project-b"}
	require.NoError(t, s.CreateProject(ctx, projB))
	agentB := &store.Agent{
		ID:          uuid.NewString(),
		Slug:        "agent-b",
		Name:        "Agent B",
		ProjectID:   projB.ID,
		OwnerID:     uuid.NewString(),
		MessageMode: store.MessageModeProject,
	}
	require.NoError(t, s.CreateAgent(ctx, agentB))
	agentBTok, err := srv.GenerateAgentToken(agentB.ID, projB.ID, nil, AgentRoleFull, nil)
	require.NoError(t, err)

	unrelBeforeUpdates, err := cs.VoiceProactive().ListUpdates(ctx, alice.ID, store.VoiceProactiveUpdateListOptions{Cursor: 0, Limit: 200, IncludeArchived: true})
	require.NoError(t, err)
	unrelBeforeMsgsB, err := s.ListMessages(ctx, store.MessageFilter{ProjectID: projB.ID}, store.ListOptions{Limit: 200})
	require.NoError(t, err)

	unrelEligRec := doDelegateAgentRequest(t, srv, http.MethodPost, "/api/v1/agents/"+agentB.ID+"/proactive-eligibility", agentBTok, map[string]any{
		"recipient": "voice-delegate:" + alice.ID,
		"category":  "blocker",
	})
	require.Equal(t, http.StatusOK, unrelEligRec.Code, unrelEligRec.Body.String())
	var unrelElig map[string]any
	require.NoError(t, json.Unmarshal(unrelEligRec.Body.Bytes(), &unrelElig))
	require.Len(t, unrelElig, 1)
	require.Equal(t, false, unrelElig["eligible"])

	unrelSendRec := doDelegateAgentRequest(t, srv, http.MethodPost, "/api/v1/agents/"+agentB.ID+"/outbound-message", agentBTok, OutboundMessageRequest{
		Recipient: "voice-delegate:" + alice.ID,
		Msg:       "Unrelated project proactive update",
		Update: &hubvoice.ProactiveUpdateInput{
			Kind:    "blocker",
			State:   "open",
			Summary: "Unrelated project proactive update",
		},
	})
	require.Equal(t, http.StatusForbidden, unrelSendRec.Code, unrelSendRec.Body.String())

	unrelAfterUpdates, err := cs.VoiceProactive().ListUpdates(ctx, alice.ID, store.VoiceProactiveUpdateListOptions{Cursor: 0, Limit: 200, IncludeArchived: true})
	require.NoError(t, err)
	unrelAfterMsgsB, err := s.ListMessages(ctx, store.MessageFilter{ProjectID: projB.ID}, store.ListOptions{Limit: 200})
	require.NoError(t, err)
	require.Equal(t, len(unrelBeforeUpdates), len(unrelAfterUpdates), "unrelated-project send must write 0 proactive updates")
	require.Equal(t, len(unrelBeforeMsgsB.Items), len(unrelAfterMsgsB.Items), "unrelated-project send must write 0 messages")

	// (b) Removed member: grant Alice membership on a new project C, verify
	// eligible, remove the role binding, then verify ineligible and 403 with 0 writes.
	projC := &store.Project{ID: uuid.NewString(), Name: "Project C", Slug: "project-c"}
	require.NoError(t, s.CreateProject(ctx, projC))
	aliceCBindingID := bindProjectRoleForDelegateTest(t, s, alice.ID, projC.ID, store.ProjectRoleMember)
	agentC := &store.Agent{
		ID:          uuid.NewString(),
		Slug:        "agent-c",
		Name:        "Agent C",
		ProjectID:   projC.ID,
		OwnerID:     alice.ID,
		MessageMode: store.MessageModeProject,
	}
	require.NoError(t, s.CreateAgent(ctx, agentC))
	agentCTok, err := srv.GenerateAgentToken(agentC.ID, projC.ID, nil, AgentRoleFull, nil)
	require.NoError(t, err)

	eligBeforeRemoveRec := doDelegateAgentRequest(t, srv, http.MethodPost, "/api/v1/agents/"+agentC.ID+"/proactive-eligibility", agentCTok, map[string]any{
		"recipient": "voice-delegate:" + alice.ID,
		"category":  "blocker",
	})
	require.Equal(t, http.StatusOK, eligBeforeRemoveRec.Code, eligBeforeRemoveRec.Body.String())
	var eligBeforeRemove map[string]any
	require.NoError(t, json.Unmarshal(eligBeforeRemoveRec.Body.Bytes(), &eligBeforeRemove))
	require.Equal(t, true, eligBeforeRemove["eligible"])

	require.NoError(t, s.DeleteRoleBinding(ctx, aliceCBindingID))

	remBeforeUpdates, err := cs.VoiceProactive().ListUpdates(ctx, alice.ID, store.VoiceProactiveUpdateListOptions{Cursor: 0, Limit: 200, IncludeArchived: true})
	require.NoError(t, err)
	remBeforeMsgsC, err := s.ListMessages(ctx, store.MessageFilter{ProjectID: projC.ID}, store.ListOptions{Limit: 200})
	require.NoError(t, err)

	eligAfterRemoveRec := doDelegateAgentRequest(t, srv, http.MethodPost, "/api/v1/agents/"+agentC.ID+"/proactive-eligibility", agentCTok, map[string]any{
		"recipient": "voice-delegate:" + alice.ID,
		"category":  "blocker",
	})
	require.Equal(t, http.StatusOK, eligAfterRemoveRec.Code, eligAfterRemoveRec.Body.String())
	var eligAfterRemove map[string]any
	require.NoError(t, json.Unmarshal(eligAfterRemoveRec.Body.Bytes(), &eligAfterRemove))
	require.Len(t, eligAfterRemove, 1)
	require.Equal(t, false, eligAfterRemove["eligible"])

	remSendRec := doDelegateAgentRequest(t, srv, http.MethodPost, "/api/v1/agents/"+agentC.ID+"/outbound-message", agentCTok, OutboundMessageRequest{
		Recipient: "voice-delegate:" + alice.ID,
		Msg:       "Removed member proactive update",
		Update: &hubvoice.ProactiveUpdateInput{
			Kind:    "blocker",
			State:   "open",
			Summary: "Removed member proactive update",
		},
	})
	require.Equal(t, http.StatusForbidden, remSendRec.Code, remSendRec.Body.String())

	remAfterUpdates, err := cs.VoiceProactive().ListUpdates(ctx, alice.ID, store.VoiceProactiveUpdateListOptions{Cursor: 0, Limit: 200, IncludeArchived: true})
	require.NoError(t, err)
	remAfterMsgsC, err := s.ListMessages(ctx, store.MessageFilter{ProjectID: projC.ID}, store.ListOptions{Limit: 200})
	require.NoError(t, err)
	require.Equal(t, len(remBeforeUpdates), len(remAfterUpdates), "removed-member send must write 0 proactive updates")
	require.Equal(t, len(remBeforeMsgsC.Items), len(remAfterMsgsC.Items), "removed-member send must write 0 messages")

	// 21. VerifyPendingDecision propagates transient store errors from
	// GetConversation, GetUser, and GetProject while treating ErrNotFound as (false, nil).
	transientErr := errors.New("db connection reset")
	convDecRes, err := s.CreateDecisionPrompt(ctx, &store.DecisionPromptInput{
		Message: &store.Message{
			ID:             uuid.NewString(),
			ProjectID:      proj.ID,
			ConversationID: uuid.NewString(),
			Sender:         "agent:" + buildAgent.Slug,
			SenderID:       buildAgent.ID,
			Recipient:      "user:" + alice.Email,
			RecipientID:    alice.ID,
			Msg:            "Proceed with deploy?",
			Type:           messages.TypeDecisionPrompt,
			AgentID:        buildAgent.ID,
		},
		Intro:          "Proceed with deploy?",
		AskerAgentID:   buildAgent.ID,
		AskerAgentName: buildAgent.Name,
		Decisions: []messages.Decision{{
			Key:      "vp-err-prop-conv",
			Question: "Proceed with deploy?",
			Choices:  []messages.Choice{{ID: "yes", Label: "Yes"}, {ID: "no", Label: "No"}},
		}},
	})
	require.NoError(t, err)
	require.Len(t, convDecRes.Decisions, 1)
	pendingDecWithConvID := convDecRes.Decisions[0].RowID
	pendingDecNoConvID := decRes.Decisions[0].RowID
	for _, tc := range []struct {
		name    string
		decID   string
		hook    *hubstorefakes.HookStore
		wantErr error
	}{
		{
			name:  "conversation_transient_err",
			decID: pendingDecWithConvID,
			hook: &hubstorefakes.HookStore{
				Store: s,
				OnGetConversation: func(context.Context, string) (*store.Conversation, error) {
					return nil, transientErr
				},
			},
			wantErr: transientErr,
		},
		{
			name:  "conversation_not_found",
			decID: pendingDecWithConvID,
			hook: &hubstorefakes.HookStore{
				Store: s,
				OnGetConversation: func(context.Context, string) (*store.Conversation, error) {
					return nil, store.ErrNotFound
				},
			},
			wantErr: nil,
		},
		{
			name:  "user_transient_err",
			decID: pendingDecNoConvID,
			hook: &hubstorefakes.HookStore{
				Store: s,
				OnGetUser: func(context.Context, string) (*store.User, error) {
					return nil, transientErr
				},
			},
			wantErr: transientErr,
		},
		{
			name:  "user_not_found",
			decID: pendingDecNoConvID,
			hook: &hubstorefakes.HookStore{
				Store: s,
				OnGetUser: func(context.Context, string) (*store.User, error) {
					return nil, store.ErrNotFound
				},
			},
			wantErr: nil,
		},
		{
			name:  "project_transient_err",
			decID: pendingDecNoConvID,
			hook: &hubstorefakes.HookStore{
				Store: s,
				OnGetProject: func(context.Context, string) (*store.Project, error) {
					return nil, transientErr
				},
			},
			wantErr: transientErr,
		},
		{
			name:  "project_not_found",
			decID: pendingDecNoConvID,
			hook: &hubstorefakes.HookStore{
				Store: s,
				OnGetProject: func(context.Context, string) (*store.Project, error) {
					return nil, store.ErrNotFound
				},
			},
			wantErr: nil,
		},
	} {
		ok, vErr := voiceProactiveDeps{s: &Server{store: tc.hook, authzService: srv.authzService}}.VerifyPendingDecision(ctx, tc.decID, proj.ID, buildAgent.ID, "", alice.ID)
		require.False(t, ok, "case=%s must return ok=false", tc.name)
		if tc.wantErr != nil {
			require.ErrorIs(t, vErr, tc.wantErr, "case=%s must propagate transient error", tc.name)
		} else {
			require.NoError(t, vErr, "case=%s must treat ErrNotFound as (false, nil)", tc.name)
		}
	}
}

type toctouRevokeProactiveDeps struct {
	hubvoice.ProactiveDeps
	onBeforeTx func()
}

func (d *toctouRevokeProactiveDeps) WithTx(ctx context.Context, fn func(txStore store.Store, txProactive hubvoice.ProactiveStore) error) error {
	if d.onBeforeTx != nil {
		d.onBeforeTx()
		d.onBeforeTx = nil
	}
	return d.ProactiveDeps.WithTx(ctx, fn)
}
