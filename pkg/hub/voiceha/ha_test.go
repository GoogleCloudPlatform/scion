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

package voiceha

import (
	"context"
	"database/sql"
	"errors"
	"net/http"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/GoogleCloudPlatform/scion/pkg/hub/delegate"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/GoogleCloudPlatform/scion/pkg/store/entadapter"
	"github.com/GoogleCloudPlatform/scion/pkg/voiceproto"
)

// haCluster abstracts a two-Hub Postgres deployment (hubA + hubB live
// simultaneously) and a single-Hub SQLite deployment (hubA SIGKILL'd and
// restarted as hubB against the same SQLite database file).
type haCluster struct {
	t         *testing.T
	backend   DBBackend
	sqlDB     *sql.DB
	store     *entadapter.CompositeStore
	contStore store.VoiceContinuityStore
	home      string
	twoHubs   bool

	hubA *HubProc
	hubB *HubProc

	userA HumanUser
	userB HumanUser

	projectID  string
	agentID    string
	agentSlug  string
	delegateID string
}

// killHubAAndSwitchToB terminates Hub A with SIGKILL. In two-process Postgres
// mode, Hub B is already running; in SQLite mode, Hub B is started fresh
// against the same SQLite file to prove crash-recovery persistence.
func (c *haCluster) killHubAAndSwitchToB() *HubProc {
	c.t.Helper()
	killedPID := c.hubA.PID()
	c.hubA.KillSIGKILL()
	c.t.Logf("SIGKILL %s (pid=%d)", c.hubA.Name, killedPID)
	if !c.twoHubs {
		c.hubB = StartHub(c.t, StartHubConfig{
			Name:    "hub-B-restarted",
			Backend: c.backend,
			Home:    c.home,
		})
		c.hubB.WaitForVoiceModeEnabled(c.userA.Token)
	}
	return c.hubB
}

// restoreHubA starts a fresh Hub A OS process against the shared DB.
func (c *haCluster) restoreHubA(label string) *HubProc {
	c.t.Helper()
	if !c.twoHubs {
		// SQLite single-writer: stop hubB before restarting hubA on the same DB.
		if c.hubB != nil {
			c.hubB.Stop()
			c.hubB = nil
		}
	}
	c.hubA = StartHub(c.t, StartHubConfig{
		Name:    label,
		Backend: c.backend,
		Home:    c.home,
	})
	c.hubA.WaitForVoiceModeEnabled(c.userA.Token)
	return c.hubA
}

func (c *haCluster) seedProjectAndAgent() {
	c.t.Helper()
	ctx := context.Background()
	projID := uuid.NewString()
	err := c.store.CreateProject(ctx, &store.Project{
		ID:   projID,
		Name: "Voice HA Project",
		Slug: "voice-ha-proj",
	})
	require.NoError(c.t, err)

	agentID := uuid.NewString()
	agentSlug := "atlas"
	err = c.store.CreateAgent(ctx, &store.Agent{
		ID:        agentID,
		Slug:      agentSlug,
		Name:      "Atlas",
		ProjectID: projID,
		Phase:     "running",
	})
	require.NoError(c.t, err)

	del, err := c.store.GetOrCreatePersonalDelegate(ctx, c.userA.ID)
	require.NoError(c.t, err)

	c.projectID = projID
	c.agentID = agentID
	c.agentSlug = agentSlug
	c.delegateID = del.ID
}

func (c *haCluster) countMessagesByRequestKey(reqKey string) int {
	c.t.Helper()
	var n int
	q := "SELECT COUNT(*) FROM messages WHERE delegate_request_key = " + c.backend.Placeholder(1)
	require.NoError(c.t, c.sqlDB.QueryRow(q, reqKey).Scan(&n))
	return n
}

func (c *haCluster) backdateIntentDeadline(ownerUserID, requestID string, deadline time.Time) {
	c.t.Helper()
	q := "UPDATE voice_send_intents SET reconcile_deadline_at = " + c.backend.Placeholder(1) +
		" WHERE owner_user_id = " + c.backend.Placeholder(2) +
		" AND request_id = " + c.backend.Placeholder(3)
	res, err := c.sqlDB.Exec(q, deadline.UTC(), ownerUserID, requestID)
	require.NoError(c.t, err)
	rows, err := res.RowsAffected()
	require.NoError(c.t, err)
	require.Equal(c.t, int64(1), rows, "expected 1 intent row updated for backdate")
}

func (c *haCluster) queryAttemptState(replyID string, leaseGen int64) (string, bool) {
	c.t.Helper()
	var state string
	q := "SELECT state FROM voice_playback_attempts WHERE reply_id = " + c.backend.Placeholder(1) +
		" AND lease_generation = " + c.backend.Placeholder(2) + " ORDER BY started_at DESC LIMIT 1"
	err := c.sqlDB.QueryRow(q, replyID, leaseGen).Scan(&state)
	if errors.Is(err, sql.ErrNoRows) {
		return "", false
	}
	require.NoError(c.t, err)
	return state, true
}

func (c *haCluster) queryContinuationEpoch(token string) int64 {
	c.t.Helper()
	var epoch int64
	q := "SELECT transport_epoch FROM voice_continuations WHERE continuation_token = " + c.backend.Placeholder(1)
	require.NoError(c.t, c.sqlDB.QueryRow(q, token).Scan(&epoch))
	return epoch
}

func runVoiceContinuityScenarios(t *testing.T, c *haCluster) {
	t.Helper()
	ctx := context.Background()

	// Seed User A (admin so AuthorizeCallerToAgent permits access to Atlas) and
	// User B (distinct human user for cross-user denial proof).
	c.userA = CreateHumanUser(t, c.store, testSessionSecret, "alice-voiceha@example.com", "Alice", store.UserRoleAdmin)
	c.userB = CreateHumanUser(t, c.store, testSessionSecret, "bob-voiceha@example.com", "Bob", store.UserRoleMember)
	c.seedProjectAndAgent()

	// Enable hub.voice_mode on Hub A and wait for all active Hubs to observe it.
	c.hubA.EnableVoiceMode()
	c.hubA.WaitForVoiceModeEnabled(c.userA.Token)
	if c.hubB != nil {
		c.hubB.WaitForVoiceModeEnabled(c.userA.Token)
	}

	// =========================================================================
	// Case 1: Terminate Hub A before dispatch (committed intent only)
	//   -> Hub B shows pending before deadline, unconfirmed after deadline,
	//      ZERO automatic resend (messages count == 0).
	// =========================================================================
	t.Run("case1_kill_before_dispatch_unconfirmed_zero_resend", func(t *testing.T) {
		wsA := DialVoiceWS(t, c.hubA, c.userA.Token)
		readyA := wsA.Hello("", "vd_case1_a", true, true, true)
		require.NotEmpty(t, readyA.ContinuationID)
		assert.False(t, readyA.ContinuationVerified)
		require.NotNil(t, readyA.PlaybackOwner)
		assert.True(t, *readyA.PlaybackOwner)

		// Under default pre-send grounding enforcement, bare speech
		// input.end(commit) does not persist a send intent (sends commit
		// inside Session.guardedSend on explicit draft confirmation or
		// composer submission). Commit a deterministic pre-dispatch intent
		// under the live continuation attached on Hub A (simulating a crash
		// right after commit, before any delegate send starts).
		contRow, err := c.contStore.AttachOrCreateContinuation(ctx, c.userA.ID, readyA.ContinuationID, "vd_case1_a", "hub-A", time.Hour)
		require.NoError(t, err)
		require.True(t, contRow.Verified)

		reqID := "req-case1-" + uuid.NewString()
		_, err = c.contStore.CommitSendIntent(ctx, store.CommitSendIntentInput{
			OwnerUserID:     c.userA.ID,
			ContinuationID:  contRow.Continuation.ID,
			RequestID:       reqID,
			UtteranceID:     "utt-case1-pre-dispatch",
			OwnerGeneration: contRow.Continuation.TransportEpoch,
			ReconcileWindow: 30 * time.Second,
		})
		require.NoError(t, err)

		// SIGKILL Hub A before dispatch!
		hubB := c.killHubAAndSwitchToB()

		// Reconnect User A to Hub B with continuation_id.
		wsB := DialVoiceWS(t, hubB, c.userA.Token)
		readyB := wsB.Hello(readyA.ContinuationID, "vd_case1_a", true, true, true)
		assert.Equal(t, readyA.ContinuationID, readyB.ContinuationID)
		assert.True(t, readyB.ContinuationVerified, "Hub B must verify User A's continuation token")

		// Before deadline: GET /api/v1/voice/continuity shows committed/pending, zero sends.
		status, contResp, raw := hubB.GetContinuityHTTP(c.userA.Token, readyA.ContinuationID, "vd_case1_a")
		require.Equal(t, http.StatusOK, status, string(raw))
		assert.True(t, contResp.ContinuationVerified)
		var foundBefore *voiceproto.UnresolvedIntentSummary
		for i := range contResp.UnresolvedIntents {
			if contResp.UnresolvedIntents[i].RequestID == reqID {
				foundBefore = &contResp.UnresolvedIntents[i]
				break
			}
		}
		require.NotNil(t, foundBefore, "Hub B must surface unresolved committed intent before deadline")
		assert.Equal(t, "committed", foundBefore.Stage)
		assert.Equal(t, "utt-case1-pre-dispatch", foundBefore.UtteranceID)
		assert.Equal(t, 0, c.countMessagesByRequestKey(delegate.DelegateRequestKey(c.userA.ID, reqID)),
			"zero automatic resend allowed before deadline")

		// Backdate reconcile_deadline_at past now -> Hub B transitions intent to unconfirmed.
		c.backdateIntentDeadline(c.userA.ID, reqID, time.Now().UTC().Add(-5*time.Second))
		status, contAfter, raw := hubB.GetContinuityHTTP(c.userA.Token, readyA.ContinuationID, "vd_case1_a")
		require.Equal(t, http.StatusOK, status, string(raw))
		var foundAfter *voiceproto.UnresolvedIntentSummary
		for i := range contAfter.UnresolvedIntents {
			if contAfter.UnresolvedIntents[i].RequestID == reqID {
				foundAfter = &contAfter.UnresolvedIntents[i]
				break
			}
		}
		require.NotNil(t, foundAfter, "Hub B must surface unconfirmed intent after deadline")
		assert.Equal(t, "unconfirmed", foundAfter.Stage)
		assert.Equal(t, 0, c.countMessagesByRequestKey(delegate.DelegateRequestKey(c.userA.ID, reqID)),
			"zero automatic resend allowed after deadline")

		_ = wsB.Conn.Close()
	})

	// =========================================================================
	// Case 2: Terminate Hub A after persistence (message stored in DB, ack lost)
	//   -> Hub B reconciles by request_id to accepted on WS reconnect AND HTTP,
	//      at most ONE recorded send, ZERO automatic retry.
	// =========================================================================
	t.Run("case2_kill_after_persistence_reconciles_accepted_no_duplicate", func(t *testing.T) {
		c.restoreHubA("hub-A-case2")

		wsA := DialVoiceWS(t, c.hubA, c.userA.Token)
		readyA := wsA.Hello("", "vd_case2_a", true, true, true)
		require.NotEmpty(t, readyA.ContinuationID)

		contRow, err := c.contStore.AttachOrCreateContinuation(ctx, c.userA.ID, readyA.ContinuationID, "vd_case2_a", "hub-A-case2", time.Hour)
		require.NoError(t, err)

		reqID := "req-case2-" + uuid.NewString()
		reqKey := delegate.DelegateRequestKey(c.userA.ID, reqID)
		_, err = c.contStore.CommitSendIntent(ctx, store.CommitSendIntentInput{
			OwnerUserID:     c.userA.ID,
			ContinuationID:  contRow.Continuation.ID,
			RequestID:       reqID,
			UtteranceID:     "utt-case2-persisted",
			OwnerGeneration: contRow.Continuation.TransportEpoch,
			ReconcileWindow: 30 * time.Second,
		})
		require.NoError(t, err)
		_, won, err := c.contStore.ClaimIntentForDispatch(ctx, c.userA.ID, reqID, contRow.Continuation.TransportEpoch, store.VoiceSendIntentTarget{
			AgentID:     c.agentID,
			AgentSlug:   c.agentSlug,
			ProjectID:   c.projectID,
			ProjectSlug: "voice-ha-proj",
		})
		require.NoError(t, err)
		require.True(t, won)

		// Persist the real outbound message row in messages (ack lost before tool.result).
		msgID := uuid.NewString()
		convID := uuid.NewString()
		err = c.store.CreateMessage(ctx, &store.Message{
			ID:                 msgID,
			ProjectID:          c.projectID,
			ConversationID:     convID,
			Sender:             "delegate:" + c.delegateID,
			SenderID:           c.delegateID,
			Recipient:          "agent:" + c.agentSlug,
			RecipientID:        c.agentID,
			Msg:                "Check build status",
			Type:               "instruction",
			DispatchState:      "dispatched",
			DelegateRequestKey: reqKey,
		})
		require.NoError(t, err)
		require.Equal(t, 1, c.countMessagesByRequestKey(reqKey))

		// SIGKILL Hub A before tool.result reaches client!
		hubB := c.killHubAAndSwitchToB()

		// Reconnect User A to Hub B over WebSocket: Hub B reconciles by request_id
		// and emits tool.result(outcome=accepted, message_id=msgID, utterance_id=utt-case2-persisted).
		wsB := DialVoiceWS(t, hubB, c.userA.Token)
		readyB := wsB.Hello(readyA.ContinuationID, "vd_case2_a", true, true, true)
		assert.True(t, readyB.ContinuationVerified)

		var tr voiceproto.ToolResultMessage
		deadline := time.Now().Add(10 * time.Second)
		for {
			rem := time.Until(deadline)
			require.Positive(t, rem, "timed out waiting for tool.result for request_id %s", reqID)
			cand := ReadUntilType[voiceproto.ToolResultMessage](t, wsB, voiceproto.TypeToolResult, rem)
			if cand.RequestID == reqID {
				tr = cand
				break
			}
		}
		assert.Equal(t, reqID, tr.RequestID)
		assert.Equal(t, "utt-case2-persisted", tr.UtteranceID)
		assert.Equal(t, voiceproto.ToolOutcomeAccepted, tr.Outcome)
		assert.Equal(t, msgID, tr.MessageID)

		// Confirm durable intent row settled to accepted with exact message_id.
		settled, err := c.contStore.GetSendIntent(ctx, c.userA.ID, reqID)
		require.NoError(t, err)
		assert.Equal(t, store.VoiceSendIntentAccepted, settled.Stage)
		assert.Equal(t, msgID, settled.MessageID)

		// Confirm HTTP continuity endpoint agrees and zero duplicate messages exist.
		status, contResp, raw := hubB.GetContinuityHTTP(c.userA.Token, readyA.ContinuationID, "vd_case2_a")
		require.Equal(t, http.StatusOK, status, string(raw))
		var found *voiceproto.UnresolvedIntentSummary
		for i := range contResp.UnresolvedIntents {
			if contResp.UnresolvedIntents[i].RequestID == reqID {
				found = &contResp.UnresolvedIntents[i]
				break
			}
		}
		require.NotNil(t, found)
		assert.Equal(t, "accepted", found.Stage)
		assert.Equal(t, msgID, found.MessageID)
		assert.Equal(t, 1, c.countMessagesByRequestKey(reqKey), "must have at most one recorded send")

		_ = wsB.Conn.Close()
	})

	// =========================================================================
	// Case 3: Terminate Hub A after playback starts before playback.ack
	//   -> Hub B claims lease with incremented generation, offers "Play again"
	//      (replay_offered: true), NO competing/automatic playback, and explicit
	//      card.action(selected) replays under the new generation.
	// =========================================================================
	var (
		case3OldGen       int64
		case3NewGen       int64
		case3ContToken    string
		case3OldEpoch     int64
		case3CurrentEpoch int64
	)
	t.Run("case3_kill_mid_playback_offers_play_again_no_auto_replay", func(t *testing.T) {
		c.restoreHubA("hub-A-case3")

		// Seed a real pending agent reply message + delegate_pending_replies row.
		replyMsgID := uuid.NewString()
		replyID := uuid.NewString()
		convID := uuid.NewString()
		err := c.store.CreateMessage(ctx, &store.Message{
			ID:             replyMsgID,
			ProjectID:      c.projectID,
			ConversationID: convID,
			Sender:         "agent:" + c.agentSlug,
			SenderID:       c.agentID,
			Recipient:      "delegate:" + c.delegateID,
			RecipientID:    c.delegateID,
			Msg:            "Build passed on all shards.",
			Type:           "message",
			DispatchState:  "delivered",
		})
		require.NoError(t, err)
		err = c.store.EnqueueDelegateReply(ctx, &store.DelegatePendingReply{
			ID:              replyID,
			DelegateID:      c.delegateID,
			OwnerUserID:     c.userA.ID,
			ConversationID:  convID,
			MessageID:       replyMsgID,
			SenderAgentID:   c.agentID,
			SenderAgentSlug: c.agentSlug,
			ProjectID:       c.projectID,
			State:           store.DelegateReplyStatePending,
		}, store.DefaultMaxDelegatePendingReplies)
		require.NoError(t, err)

		// Denial control: without installation_id / device permission, automatic
		// playback must fail closed (silent reply.card, zero binary audio frames,
		// zero started playback attempt).
		wsDenied := DialVoiceWS(t, c.hubA, c.userA.Token)
		readyDenied := wsDenied.Hello("", "vd_case3_denied", true, true, true)
		require.NotNil(t, readyDenied.PlaybackOwner)
		require.True(t, *readyDenied.PlaybackOwner)
		deniedCard := ReadUntilType[voiceproto.ReplyCardMessage](t, wsDenied, voiceproto.TypeReplyCard, 10*time.Second)
		assert.Equal(t, replyMsgID, deniedCard.MessageID)
		AssertNoBinaryFor(t, wsDenied, 600*time.Millisecond)
		_, deniedAttemptExists := c.queryAttemptState(replyID, readyDenied.PlaybackLeaseGeneration)
		assert.False(t, deniedAttemptExists, "denied automatic playback must not persist a started playback attempt")
		_ = wsDenied.Conn.Close()

		// Seed eligible preferences and device permission for automatic playback
		// on installation vi_case3_a while preserving fail-closed gating.
		proactiveStore := c.store.VoiceProactive()
		_, err = proactiveStore.SavePreferences(ctx, &store.VoiceProactivePreferences{
			OwnerUserID:       c.userA.ID,
			Enabled:           true,
			DeliveryMode:      store.VoiceProactiveDeliverySpoken,
			ProjectScope:      store.VoiceProactiveProjectScopeAll,
			AgentScope:        store.VoiceProactiveAgentScopeAllInProjects,
			AllowedCategories: store.DefaultVoiceProactiveCategories(),
		}, 0)
		require.NoError(t, err)
		_, err = proactiveStore.SaveDevicePermission(ctx, &store.VoiceDevicePermission{
			OwnerUserID:        c.userA.ID,
			InstallationID:     "vi_case3_a",
			DeviceLabel:        "HA Case3 Device A",
			AllowAnnouncements: true,
			Muted:              false,
		}, 0)
		require.NoError(t, err)

		// Connect User A to Hub A with an eligible installation_id and
		// claim_playback=true -> Hub A starts playing the reply.
		wsA := DialVoiceWS(t, c.hubA, c.userA.Token)
		readyA := wsA.HelloWithInstallation("", "vd_case3_a", "vi_case3_a", true, true, true)
		require.NotNil(t, readyA.PlaybackOwner)
		require.True(t, *readyA.PlaybackOwner)
		case3OldGen = readyA.PlaybackLeaseGeneration
		case3ContToken = readyA.ContinuationID
		case3OldEpoch = c.queryContinuationEpoch(case3ContToken)

		// Wait until Hub A actually emits binary audio frames for the reply.
		_ = ReadUntilBinary(t, wsA, 10*time.Second)

		// Confirm voice_playback_attempts row is recorded as "started" under case3OldGen.
		require.Eventually(t, func() bool {
			st, ok := c.queryAttemptState(replyID, case3OldGen)
			return ok && st == string(store.VoicePlaybackAttemptStarted)
		}, 5*time.Second, 50*time.Millisecond, "Hub A must persist started playback attempt before SIGKILL")

		// Do NOT send playback.ack! SIGKILL Hub A mid-playback!
		hubB := c.killHubAAndSwitchToB()

		// Reconnect User A to Hub B (new tab/device, claim_playback=true).
		wsB := DialVoiceWS(t, hubB, c.userA.Token)
		readyB := wsB.Hello(case3ContToken, "vd_case3_b", true, true, true)
		assert.True(t, readyB.ContinuationVerified)
		require.NotNil(t, readyB.PlaybackOwner)
		assert.True(t, *readyB.PlaybackOwner)
		assert.Greater(t, readyB.PlaybackLeaseGeneration, case3OldGen, "Hub B must claim lease with incremented generation")
		case3NewGen = readyB.PlaybackLeaseGeneration
		case3CurrentEpoch = c.queryContinuationEpoch(case3ContToken)
		assert.Greater(t, case3CurrentEpoch, case3OldEpoch, "continuation transport_epoch must increment on Hub B re-attach")

		// Hub B must send reply.card with replay_offered=true, prior_attempt=true
		// and MUST NOT auto-play competing binary audio.
		card := ReadUntilType[voiceproto.ReplyCardMessage](t, wsB, voiceproto.TypeReplyCard, 10*time.Second)
		assert.Equal(t, replyMsgID, card.MessageID)
		assert.True(t, card.ReplayOffered, "interrupted unacked reply must offer Play again")
		assert.True(t, card.PriorAttempt, "interrupted unacked reply must set prior_attempt=true")

		// Assert zero unsolicited binary audio frames arrive after reply.card.
		AssertNoBinaryFor(t, wsB, 600*time.Millisecond)

		// HTTP GET /api/v1/voice/continuity must list replyID in replay_offered_reply_ids.
		status, contResp, raw := hubB.GetContinuityHTTP(c.userA.Token, case3ContToken, "vd_case3_b")
		require.Equal(t, http.StatusOK, status, string(raw))
		assert.Contains(t, contResp.ReplayOfferedReplyIDs, replyID)

		// Explicit user "Play again" (card.action selected) starts playback under case3NewGen.
		wsB.SendControl(voiceproto.CardActionMessage{
			V:         voiceproto.ProtocolVersion,
			Type:      voiceproto.TypeCardAction,
			Epoch:     readyB.Epoch,
			MessageID: replyMsgID,
			Action:    voiceproto.CardActionSelected,
		})
		seenReplay := ReadUntilBinary(t, wsB, 10*time.Second)
		require.Eventually(t, func() bool {
			st, ok := c.queryAttemptState(replyID, case3NewGen)
			return ok && st == string(store.VoicePlaybackAttemptStarted)
		}, 5*time.Second, 50*time.Millisecond, "explicit Play again must record attempt under new lease generation")

		// Complete playback cleanly with playback.ack.
		var replayPlaybackID string
		var replayGen uint64
		for _, m := range seenReplay {
			if ps, ok := m.(voiceproto.PlaybackStartMessage); ok {
				replayPlaybackID = ps.PlaybackID
				replayGen = ps.Generation
			}
		}
		if replayPlaybackID != "" {
			wsB.SendControl(voiceproto.PlaybackAckMessage{
				V:          voiceproto.ProtocolVersion,
				Type:       voiceproto.TypePlaybackAck,
				Epoch:      readyB.Epoch,
				PlaybackID: replayPlaybackID,
				Generation: replayGen,
				Seq:        1,
				Status:     voiceproto.PlaybackAckCompleted,
			})
		}
		_ = wsB.Conn.Close()
	})

	// =========================================================================
	// Case 4: Restore Hub A and verify stale writes (transport_epoch / old
	//         lease generation) are rejected.
	// =========================================================================
	t.Run("case4_restore_hubA_rejects_stale_epoch_and_generation", func(t *testing.T) {
		// In two-process Postgres mode, Hub B stays up while Hub A restarts.
		// In SQLite mode, restoreHubA restarts Hub A on the same DB.
		c.restoreHubA("hub-A-restored")

		// 1. Stale lease generation (case3OldGen < case3NewGen) must be rejected.
		_, renewErr := c.contStore.RenewPlaybackLease(ctx, c.userA.ID, "vd_case3_a", case3OldGen, 15*time.Second)
		assert.ErrorIs(t, renewErr, store.ErrVoicePlaybackLeaseLost, "stale generation renew must fail with ErrVoicePlaybackLeaseLost")

		valid, verifyErr := c.contStore.VerifyPlaybackLease(ctx, c.userA.ID, "vd_case3_a", case3OldGen)
		require.NoError(t, verifyErr)
		assert.False(t, valid, "stale generation verify must return false")

		_, startErr := c.contStore.StartPlaybackAttempt(ctx, store.StartPlaybackAttemptInput{
			OwnerUserID:     c.userA.ID,
			ItemKind:        store.VoicePlaybackItemReply,
			ItemID:          uuid.NewString(),
			ReplyID:         uuid.NewString(),
			MessageID:       uuid.NewString(),
			DeviceID:        "vd_case3_a",
			LeaseGeneration: case3OldGen,
		})
		assert.ErrorIs(t, startErr, store.ErrVoicePlaybackLeaseLost, "stale generation attempt insert must fail")

		// 2. Stale transport_epoch (case3OldEpoch < case3CurrentEpoch) must be rejected on intent CAS.
		contRes, err := c.contStore.AttachOrCreateContinuation(ctx, c.userA.ID, case3ContToken, "vd_case4", "hub-A-restored", time.Hour)
		require.NoError(t, err)
		staleReqID := "req-stale-" + uuid.NewString()
		_, err = c.contStore.CommitSendIntent(ctx, store.CommitSendIntentInput{
			OwnerUserID:     c.userA.ID,
			ContinuationID:  contRes.Continuation.ID,
			RequestID:       staleReqID,
			OwnerGeneration: contRes.Continuation.TransportEpoch,
			ReconcileWindow: 30 * time.Second,
		})
		require.NoError(t, err)

		_, won, err := c.contStore.ClaimIntentForDispatch(ctx, c.userA.ID, staleReqID, case3OldEpoch, store.VoiceSendIntentTarget{
			AgentSlug: c.agentSlug,
		})
		require.NoError(t, err)
		assert.False(t, won, "stale transport_epoch must not win committed -> dispatching CAS")

		_, settled, err := c.contStore.SettleSendIntent(ctx, store.SettleSendIntentInput{
			OwnerUserID:            c.userA.ID,
			RequestID:              staleReqID,
			Stage:                  store.VoiceSendIntentAccepted,
			RequireOwnerGeneration: case3OldEpoch,
		})
		require.NoError(t, err)
		assert.False(t, settled, "stale transport_epoch must not settle intent")
	})

	// =========================================================================
	// Case 5: Concurrent second tab -> only one active playback owner; losing
	//         device does not begin automatic playback; "Listen here" claim
	//         transfers ownership and preempts Tab 1 (cross-Hub LISTEN/NOTIFY
	//         on Postgres, in-process bus on SQLite).
	// =========================================================================
	t.Run("case5_concurrent_second_tab_single_owner_and_takeover", func(t *testing.T) {
		targetHubForTab2 := c.hubB
		if targetHubForTab2 == nil {
			targetHubForTab2 = c.hubA
		}

		// Tab 1 connects to Hub A and claims playback lease.
		tab1 := DialVoiceWS(t, c.hubA, c.userA.Token)
		ready1 := tab1.Hello("", "vd_concurrent_1", true, true, true)
		require.NotNil(t, ready1.PlaybackOwner)
		require.True(t, *ready1.PlaybackOwner)
		gen1 := ready1.PlaybackLeaseGeneration

		// Tab 2 connects passively to Hub B (or Hub A in SQLite mode).
		tab2 := DialVoiceWS(t, targetHubForTab2, c.userA.Token)
		ready2 := tab2.Hello("", "vd_concurrent_2", false, true, true)
		require.NotNil(t, ready2.PlaybackOwner)
		assert.False(t, *ready2.PlaybackOwner, "concurrent passive second tab must not own playback")
		assert.Equal(t, gen1, ready2.PlaybackLeaseGeneration)

		// Losing device must not begin automatic playback.
		AssertNoBinaryFor(t, tab2, 400*time.Millisecond)

		// Tab 2 explicitly clicks "Listen here" (playback.claim action=claim).
		tab2.SendControl(voiceproto.PlaybackClaimMessage{
			V:      voiceproto.ProtocolVersion,
			Type:   voiceproto.TypePlaybackClaim,
			Epoch:  ready2.Epoch,
			Action: voiceproto.PlaybackClaimActionClaim,
		})
		lease2 := ReadUntilType[voiceproto.PlaybackLeaseMessage](t, tab2, voiceproto.TypePlaybackLease, 10*time.Second)
		assert.True(t, lease2.Owner)
		assert.Equal(t, gen1+1, lease2.Generation)
		assert.Equal(t, "claimed", lease2.Reason)

		// Tab 1 on Hub A must be preempted with playback.lease(owner=false, reason=taken_over)
		// without leaking Tab 2's device_id.
		lease1 := ReadUntilType[voiceproto.PlaybackLeaseMessage](t, tab1, voiceproto.TypePlaybackLease, 10*time.Second)
		assert.False(t, lease1.Owner)
		assert.Equal(t, gen1+1, lease1.Generation)
		assert.Equal(t, "taken_over", lease1.Reason)
		assert.NotContains(t, lease1.HolderLabel, "vd_concurrent_2")

		_ = tab1.Conn.Close()
		_ = tab2.Conn.Close()
	})

	// =========================================================================
	// Case 6: Cross-user access denial on GET /api/v1/voice/continuity and WS
	//         continuation re-attach (User B cannot see or hijack User A).
	// =========================================================================
	t.Run("case6_cross_user_access_denial", func(t *testing.T) {
		targetHub := c.hubB
		if targetHub == nil {
			targetHub = c.hubA
		}

		// Ensure User A has an active continuation + active playback lease.
		wsA := DialVoiceWS(t, c.hubA, c.userA.Token)
		readyA := wsA.Hello("", "vd_userA_owner", true, true, true)
		require.NotEmpty(t, readyA.ContinuationID)
		userAToken := readyA.ContinuationID
		epochBefore := c.queryContinuationEpoch(userAToken)

		// User B queries GET /api/v1/voice/continuity presenting User A's token.
		status, respB, raw := targetHub.GetContinuityHTTP(c.userB.Token, userAToken, "vd_userB")
		require.Equal(t, http.StatusOK, status, string(raw))
		assert.False(t, respB.ContinuationVerified, "User B must not verify User A's continuation token")
		assert.Empty(t, respB.UnresolvedIntents, "User B must not see User A's intents")
		assert.Empty(t, respB.ReplayOfferedReplyIDs, "User B must not see User A's replay-offered replies")
		assert.False(t, respB.PlaybackLease.Owner)
		assert.False(t, respB.PlaybackLease.ActiveElsewhere, "User B must not observe User A's playback lease")
		assert.Equal(t, int64(0), respB.PlaybackLease.Generation)

		// User B dials WS presenting User A's continuation_id.
		wsB := DialVoiceWS(t, targetHub, c.userB.Token)
		readyB := wsB.Hello(userAToken, "vd_userB", false, true, true)
		assert.False(t, readyB.ContinuationVerified, "User B WS must not verify User A's continuation token")
		assert.NotEqual(t, userAToken, readyB.ContinuationID, "User B must receive a fresh neutral continuation token")
		assert.Empty(t, readyB.UnresolvedIntents, "User B WS must not receive User A's intents")

		// Verify User A's continuation epoch and playback lease were untouched.
		assert.Equal(t, epochBefore, c.queryContinuationEpoch(userAToken), "User B must not bump User A's transport_epoch")
		stA, err := c.contStore.GetPlaybackLeaseStatus(ctx, c.userA.ID, "vd_userA_owner")
		require.NoError(t, err)
		assert.True(t, stA.Owner, "User A must retain playback lease ownership")

		_ = wsB.Conn.Close()
		_ = wsA.Conn.Close()
	})

	// =========================================================================
	// Case 7: Storage-unavailable fail-closed (vm-co-design.md §10.1 #7)
	//   -> When continuity storage is unavailable during input.end(commit),
	//      Hub refuses the send with session.error(storage_unavailable,
	//      stage=commit, recoverable=true), persists 0 messages, and
	//      GET /api/v1/voice/continuity returns 503 storage_unavailable.
	// =========================================================================
	t.Run("case7_storage_unavailable_fail_closed", func(t *testing.T) {
		targetHub := c.hubB
		if targetHub == nil {
			targetHub = c.hubA
		}

		ws := DialVoiceWS(t, targetHub, c.userA.Token)
		ready := ws.HelloWithCapabilities("", "vd_case7_outage", true, true, true, []string{
			voiceproto.CapabilityContinuity,
			voiceproto.CapabilityDraft,
		})
		require.NotEmpty(t, ready.ContinuationID)
		require.True(t, ready.Draft, "Hub must grant draft capability when EnforcePreSendGround is enabled")

		var totalMsgsBefore int
		require.NoError(t, c.sqlDB.QueryRow("SELECT COUNT(*) FROM messages").Scan(&totalMsgsBefore))

		// Simulate continuity storage outage on voice_send_intents while
		// keeping users/auth healthy so the Hub reaches ContinuityStore.
		if c.backend.IsPostgres() {
			// DROP TABLE destroys the relation OID so even warm pgx prepared
			// statements fail immediately on both Hub A and Hub B.
			_, err := c.sqlDB.Exec("DROP TABLE voice_send_intents")
			require.NoError(t, err)
		} else {
			_, err := c.sqlDB.Exec("ALTER TABLE voice_send_intents RENAME TO voice_send_intents_outage")
			require.NoError(t, err)
			t.Cleanup(func() {
				_, _ = c.sqlDB.Exec("ALTER TABLE voice_send_intents_outage RENAME TO voice_send_intents")
			})
		}

		// Manual composer sends are obsolete: sending is spoken only. The
		// legacy compose frame must be refused and must never reach the
		// (unavailable) continuity store or persist a message.
		ws.SendControl(voiceproto.DraftActionMessage{
			V:        voiceproto.ProtocolVersion,
			Type:     voiceproto.TypeDraftAction,
			Epoch:    ready.Epoch,
			Action:   voiceproto.DraftActionCompose,
			ActionID: "act_case7_outage",
			AgentID:  "sim-agent",
			Body:     "deploy release",
		})

		errMsg := ReadUntilType[voiceproto.SessionErrorMessage](t, ws, voiceproto.TypeSessionError, 10*time.Second)
		assert.Equal(t, voiceproto.ErrCodeInvalidMessage, errMsg.Code)
		assert.Contains(t, errMsg.Message, "sending is spoken only")

		// Verify zero messages were persisted.
		var totalMsgsAfter int
		require.NoError(t, c.sqlDB.QueryRow("SELECT COUNT(*) FROM messages").Scan(&totalMsgsAfter))
		assert.Equal(t, totalMsgsBefore, totalMsgsAfter, "storage outage must never persist a delegate message")

		// Verify GET /api/v1/voice/continuity fails closed with 503 storage_unavailable.
		status, _, raw := targetHub.GetContinuityHTTP(c.userA.Token, ready.ContinuationID, "vd_case7_outage")
		require.Equal(t, http.StatusServiceUnavailable, status, string(raw))
		assert.Contains(t, string(raw), `"storage_unavailable"`)
		assert.Contains(t, string(raw), `"send_intent"`)
		assert.Contains(t, string(raw), `"reconciliation"`)
		assert.Contains(t, string(raw), `"playback_lease"`)

		_ = ws.Conn.Close()
	})
}

// TestVoiceContinuity_TwoProcessHA_Postgres runs the full Voice Mode continuity
// HA proof across two real Hub OS processes sharing one PostgreSQL database.
// Skipped cleanly when neither SCION_TEST_POSTGRES_URL nor SCION_TEST_POSTGRES_DSN is set.
func TestVoiceContinuity_TwoProcessHA_Postgres(t *testing.T) {
	adminURL := PostgresAdminURL()
	if adminURL == "" {
		t.Skip("set SCION_TEST_POSTGRES_URL (or SCION_TEST_POSTGRES_DSN) to run two-process PostgreSQL Voice HA proof")
	}

	backend, sqlDB := CreateTempPostgresDB(t, adminURL)
	sharedHome := t.TempDir()

	// Start Hub A first so ~/.scion and AutoMigrate complete cleanly, then
	// start Hub B sharing the same PostgreSQL database on a distinct port.
	hubA := StartHub(t, StartHubConfig{
		Name:    "hub-A",
		Backend: backend,
		Home:    sharedHome,
	})
	hubB := StartHub(t, StartHubConfig{
		Name:    "hub-B",
		Backend: backend,
		Home:    sharedHome,
	})

	cs, _ := backend.OpenCompositeStore(t)
	cluster := &haCluster{
		t:         t,
		backend:   backend,
		sqlDB:     sqlDB,
		store:     cs,
		contStore: cs.VoiceContinuity(),
		home:      sharedHome,
		twoHubs:   true,
		hubA:      hubA,
		hubB:      hubB,
	}

	runVoiceContinuityScenarios(t, cluster)
}
