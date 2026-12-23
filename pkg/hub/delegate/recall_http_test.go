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

package delegate

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/GoogleCloudPlatform/scion/pkg/experiments"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/apierr"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/internal/principal"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/GoogleCloudPlatform/scion/pkg/voiceproto/recall"
)

type sourceTestDeps struct {
	callerAwareDelegateDeps
	voiceModeOn   bool
	voiceRecallOn bool
	sessionCredOK bool
	storeOverride store.Store
}

func (d *sourceTestDeps) ExperimentEnabled(name string) bool {
	switch name {
	case experiments.VoiceMode:
		return d.voiceModeOn
	case experiments.VoiceRecall:
		return d.voiceRecallOn
	default:
		return d.experimentOn
	}
}

func (d *sourceTestDeps) RequireSessionCredential(w http.ResponseWriter, _ context.Context) bool {
	if !d.sessionCredOK {
		apierr.Forbidden(w)
		return false
	}
	return true
}

func (d *sourceTestDeps) Store() store.Store {
	if d.storeOverride != nil {
		return d.storeOverride
	}
	return d.st
}

type faultSourceStore struct {
	store.Store
	failGetDelegate  bool
	failGetMessage   bool
	failGetAgent     bool
	failGetReplyByID bool
	agentOverride    func(ctx context.Context, id string) (*store.Agent, error)
	replyOverride    func(ctx context.Context, delegateID, messageID string) (*store.DelegatePendingReply, error)
}

func (f *faultSourceStore) GetPersonalDelegateByOwner(ctx context.Context, ownerUserID string) (*store.PersonalDelegate, error) {
	if f.failGetDelegate {
		return nil, errors.New("synthetic delegate lookup error")
	}
	return f.Store.GetPersonalDelegateByOwner(ctx, ownerUserID)
}

func (f *faultSourceStore) GetMessage(ctx context.Context, id string) (*store.Message, error) {
	if f.failGetMessage {
		return nil, errors.New("synthetic message lookup error")
	}
	return f.Store.GetMessage(ctx, id)
}

func (f *faultSourceStore) GetAgent(ctx context.Context, id string) (*store.Agent, error) {
	if f.failGetAgent {
		return nil, errors.New("synthetic agent lookup error")
	}
	if f.agentOverride != nil {
		return f.agentOverride(ctx, id)
	}
	return f.Store.GetAgent(ctx, id)
}

func (f *faultSourceStore) GetDelegatePendingReplyByMessageID(ctx context.Context, delegateID, messageID string) (*store.DelegatePendingReply, error) {
	if f.failGetReplyByID {
		return nil, errors.New("synthetic reply lookup error")
	}
	if f.replyOverride != nil {
		return f.replyOverride(ctx, delegateID, messageID)
	}
	return f.Store.GetDelegatePendingReplyByMessageID(ctx, delegateID, messageID)
}

func decodeAPIError(t *testing.T, rec *httptest.ResponseRecorder) apierr.APIError {
	t.Helper()
	var env apierr.ErrorResponse
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &env), "body=%s", rec.Body.String())
	return env.Error
}

func TestHandleGetSource_AuthzTableNonEnumerationDisclosuresAndCounters(t *testing.T) {
	ctx := context.Background()
	st := newTestDelegateStore(t)

	aliceID := uuid.NewString()
	_, projA, agentA := seedUserProjectAgent(t, st, aliceID, "alpha", "designer")
	bobID := uuid.NewString()
	_, projB, agentB := seedUserProjectAgent(t, st, bobID, "beta", "builder")

	// Soft-deleted agent in Alice's project.
	deletedAgent := &store.Agent{
		ID:          uuid.NewString(),
		Slug:        "gone-agent",
		Name:        "Gone Agent",
		ProjectID:   projA.ID,
		MessageMode: store.MessageModeDirect,
	}
	require.NoError(t, st.CreateAgent(ctx, deletedAgent))

	alice := newTestUser(aliceID, "member")
	bob := newTestUser(bobID, "member")
	allowedForAlice := map[string]bool{
		agentA.ID:       true,
		deletedAgent.ID: true,
	}

	deps := &sourceTestDeps{
		callerAwareDelegateDeps: callerAwareDelegateDeps{
			testDelegateDeps: testDelegateDeps{
				st:           st,
				experimentOn: true,
				allowSend:    true,
				authzFn: func(_ context.Context, caller principal.Identity, target *store.Agent) (bool, string) {
					if caller.ID() == aliceID {
						return allowedForAlice[target.ID], "authz"
					}
					return target.ID == agentB.ID, "authz"
				},
			},
			caller: alice,
		},
		voiceModeOn:   true,
		voiceRecallOn: true,
		sessionCredOK: true,
	}

	fixedNow := time.Date(2026, 12, 23, 20, 0, 0, 0, time.UTC)
	h := NewHandlers(deps)
	h.nowFn = func() time.Time { return fixedNow }

	delAlice, err := st.GetOrCreatePersonalDelegate(ctx, aliceID)
	require.NoError(t, err)
	_, err = st.GetOrCreatePersonalDelegate(ctx, bobID)
	require.NoError(t, err)

	convAlice := uuid.NewString()
	convDeleted := uuid.NewString()
	convBob := uuid.NewString()

	const (
		secretReplyBody        = "SECRET-REPLY-EXPECT-BY-THREE-XYZ"
		secretSentBody         = "SECRET-OUTBOUND-PROMPT-XYZ"
		secretExpiredBody      = "SECRET-EXPIRED-EIGHT-DAYS-AGO"
		secretDeletedAgentBody = "SECRET-DELETED-AGENT-BODY"
		secretRevokedRowBody   = "SECRET-EXPIRED-UNHEARD-REPLY"
		secretMissingParentBdy = "SECRET-MISSING-PARENT-REPLY"
		secretNonDelegateBody  = "SECRET-DIRECT-HUMAN-DM-BODY"
	)

	// 1. Outbound parent dispatch from Alice's delegate to agentA (fresh).
	parentTime := fixedNow.Add(-2 * time.Hour)
	parentMsg := &store.Message{
		ID:             uuid.NewString(),
		ProjectID:      projA.ID,
		ConversationID: convAlice,
		Sender:         PrincipalKind + ":" + delAlice.ID,
		SenderID:       delAlice.ID,
		Recipient:      "agent:" + agentA.Slug,
		RecipientID:    agentA.ID,
		Msg:            secretSentBody,
		Type:           "instruction",
		DispatchState:  store.MessageDispatchDispatched,
		DispatchedAt:   &parentTime,
		CreatedAt:      parentTime,
	}
	require.NoError(t, st.CreateMessage(ctx, parentMsg))

	// 2. Fresh inbound reply from agentA to Alice's delegate with verified parent.
	replyTime := fixedNow.Add(-1 * time.Hour)
	replyMsg := &store.Message{
		ID:               uuid.NewString(),
		ProjectID:        projA.ID,
		ConversationID:   convAlice,
		Sender:           "agent:" + agentA.Slug,
		SenderID:         agentA.ID,
		Recipient:        PrincipalKind + ":" + delAlice.ID,
		RecipientID:      delAlice.ID,
		Msg:              secretReplyBody + " by three",
		Type:             "instruction",
		ReplyToMessageID: parentMsg.ID,
		CreatedAt:        replyTime,
	}
	require.NoError(t, st.CreateMessage(ctx, replyMsg))
	pendingRep := &store.DelegatePendingReply{
		DelegateID:      delAlice.ID,
		OwnerUserID:     aliceID,
		ConversationID:  convAlice,
		MessageID:       replyMsg.ID,
		SenderAgentID:   agentA.ID,
		SenderAgentSlug: agentA.Slug,
		ProjectID:       projA.ID,
		CreatedAt:       replyTime,
	}
	require.NoError(t, st.EnqueueDelegateReply(ctx, pendingRep, 50))
	require.NoError(t, st.AckDelegateReply(ctx, pendingRep.ID, fixedNow.Add(-30*time.Minute), store.DelegateReplyAckReasonCompleted))

	// 3. Fresh inbound reply with missing parent ID (nonexistent parent UUID).
	missingParentMsg := &store.Message{
		ID:               uuid.NewString(),
		ProjectID:        projA.ID,
		ConversationID:   convAlice,
		Sender:           "agent:" + agentA.Slug,
		SenderID:         agentA.ID,
		Recipient:        PrincipalKind + ":" + delAlice.ID,
		RecipientID:      delAlice.ID,
		Msg:              secretMissingParentBdy,
		Type:             "instruction",
		ReplyToMessageID: uuid.NewString(),
		CreatedAt:        fixedNow.Add(-45 * time.Minute),
	}
	require.NoError(t, st.CreateMessage(ctx, missingParentMsg))
	missingParentRep := &store.DelegatePendingReply{
		DelegateID:      delAlice.ID,
		OwnerUserID:     aliceID,
		ConversationID:  convAlice,
		MessageID:       missingParentMsg.ID,
		SenderAgentID:   agentA.ID,
		SenderAgentSlug: agentA.Slug,
		ProjectID:       projA.ID,
		CreatedAt:       fixedNow.Add(-45 * time.Minute),
	}
	require.NoError(t, st.EnqueueDelegateReply(ctx, missingParentRep, 50))

	// 4. Inbound reply that expired unheard (state == "revoked") within 7-day retention.
	revokedRowTime := fixedNow.Add(-36 * time.Hour)
	revokedRowMsg := &store.Message{
		ID:             uuid.NewString(),
		ProjectID:      projA.ID,
		ConversationID: convAlice,
		Sender:         "agent:" + agentA.Slug,
		SenderID:       agentA.ID,
		Recipient:      PrincipalKind + ":" + delAlice.ID,
		RecipientID:    delAlice.ID,
		Msg:            secretRevokedRowBody,
		Type:           "instruction",
		CreatedAt:      revokedRowTime,
	}
	require.NoError(t, st.CreateMessage(ctx, revokedRowMsg))
	revokedRowRep := &store.DelegatePendingReply{
		DelegateID:      delAlice.ID,
		OwnerUserID:     aliceID,
		ConversationID:  convAlice,
		MessageID:       revokedRowMsg.ID,
		SenderAgentID:   agentA.ID,
		SenderAgentSlug: agentA.Slug,
		ProjectID:       projA.ID,
		CreatedAt:       revokedRowTime,
	}
	require.NoError(t, st.EnqueueDelegateReply(ctx, revokedRowRep, 50))
	_, _, err = st.SweepDelegateReplies(ctx, delAlice.ID, fixedNow, store.DefaultDelegatePendingReplyTTL, store.DefaultDelegateSettledReplyRetention)
	require.NoError(t, err)

	// 5. Expired message (8 days old, past 7-day retention).
	expiredTime := fixedNow.Add(-8 * 24 * time.Hour)
	expiredMsg := &store.Message{
		ID:             uuid.NewString(),
		ProjectID:      projA.ID,
		ConversationID: convAlice,
		Sender:         "agent:" + agentA.Slug,
		SenderID:       agentA.ID,
		Recipient:      PrincipalKind + ":" + delAlice.ID,
		RecipientID:    delAlice.ID,
		Msg:            secretExpiredBody,
		Type:           "instruction",
		CreatedAt:      expiredTime,
	}
	require.NoError(t, st.CreateMessage(ctx, expiredMsg))

	// 6. Reply from agent that will be soft-deleted.
	deletedAgentMsg := &store.Message{
		ID:             uuid.NewString(),
		ProjectID:      projA.ID,
		ConversationID: convDeleted,
		Sender:         "agent:" + deletedAgent.Slug,
		SenderID:       deletedAgent.ID,
		Recipient:      PrincipalKind + ":" + delAlice.ID,
		RecipientID:    delAlice.ID,
		Msg:            secretDeletedAgentBody,
		Type:           "instruction",
		CreatedAt:      fixedNow.Add(-20 * time.Minute),
	}
	require.NoError(t, st.CreateMessage(ctx, deletedAgentMsg))
	require.NoError(t, st.DeleteAgent(ctx, deletedAgent.ID))

	// 7. Non-delegate human-to-agent message (must never be readable via delegate sources).
	nonDelegateMsg := &store.Message{
		ID:             uuid.NewString(),
		ProjectID:      projA.ID,
		ConversationID: convBob,
		Sender:         "user:" + aliceID,
		SenderID:       aliceID,
		Recipient:      "agent:" + agentA.Slug,
		RecipientID:    agentA.ID,
		Msg:            secretNonDelegateBody,
		Type:           "instruction",
		CreatedAt:      fixedNow.Add(-15 * time.Minute),
	}
	require.NoError(t, st.CreateMessage(ctx, nonDelegateMsg))

	// 8. Project-mismatched message (agentA is in projA, message claims projB).
	wrongProjMsg := &store.Message{
		ID:             uuid.NewString(),
		ProjectID:      projB.ID,
		ConversationID: convAlice,
		Sender:         "agent:" + agentA.Slug,
		SenderID:       agentA.ID,
		Recipient:      PrincipalKind + ":" + delAlice.ID,
		RecipientID:    delAlice.ID,
		Msg:            "SECRET-WRONG-PROJECT",
		Type:           "instruction",
		CreatedAt:      fixedNow.Add(-10 * time.Minute),
	}
	require.NoError(t, st.CreateMessage(ctx, wrongProjMsg))

	doGet := func(path string) *httptest.ResponseRecorder {
		rec := httptest.NewRecorder()
		h.HandleGetSource(rec, httptest.NewRequest(http.MethodGet, path, nil))
		return rec
	}

	// --- Method check (405 even when experiments are off) ---
	deps.voiceRecallOn = false
	recPost := httptest.NewRecorder()
	h.HandleGetSource(recPost, httptest.NewRequest(http.MethodPost, "/api/v1/delegate/sources/"+replyMsg.ID, nil))
	assert.Equal(t, http.StatusMethodNotAllowed, recPost.Code)
	assert.Equal(t, "no-store", recPost.Header().Get("Cache-Control"))

	// --- Experiment gate (404 experiment_disabled, no body leaked, before sub-path validation & counters) ---
	for _, p := range []string{
		"/api/v1/delegate/sources/" + replyMsg.ID,
		"/api/v1/delegate/sources/",
		"/api/v1/delegate/sources/a/b",
	} {
		recRecallOff := doGet(p)
		assert.Equal(t, http.StatusNotFound, recRecallOff.Code, "path=%s", p)
		assert.Equal(t, "no-store", recRecallOff.Header().Get("Cache-Control"), "path=%s", p)
		assert.Equal(t, apierr.ErrCodeExperimentDisabled, decodeAPIError(t, recRecallOff).Code, "path=%s", p)
		assert.NotContains(t, recRecallOff.Body.String(), secretReplyBody)
	}
	assert.Empty(t, h.RecallFallbackCounters(), "pre-experiment probes must not increment fallback counters")

	deps.voiceRecallOn = true
	deps.voiceModeOn = false
	recModeOff := doGet("/api/v1/delegate/sources/" + replyMsg.ID)
	assert.Equal(t, http.StatusNotFound, recModeOff.Code)
	assert.Equal(t, "no-store", recModeOff.Header().Get("Cache-Control"))
	assert.Equal(t, apierr.ErrCodeExperimentDisabled, decodeAPIError(t, recModeOff).Code)
	deps.voiceModeOn = true

	// --- Session credential gate (runs before sub-path validation & counters) ---
	deps.sessionCredOK = false
	for _, p := range []string{
		"/api/v1/delegate/sources/" + replyMsg.ID,
		"/api/v1/delegate/sources/",
		"/api/v1/delegate/sources/a/b",
	} {
		recNoSess := doGet(p)
		assert.Equal(t, http.StatusForbidden, recNoSess.Code, "path=%s", p)
		assert.Equal(t, "no-store", recNoSess.Header().Get("Cache-Control"), "path=%s", p)
		assert.NotContains(t, recNoSess.Body.String(), secretReplyBody)
	}
	assert.Empty(t, h.RecallFallbackCounters(), "non-session probes must not increment fallback counters")
	deps.sessionCredOK = true

	// --- Unauthenticated caller ---
	deps.caller = nil
	recUnauth := doGet("/api/v1/delegate/sources/" + replyMsg.ID)
	assert.Equal(t, http.StatusUnauthorized, recUnauth.Code)
	assert.Equal(t, "no-store", recUnauth.Header().Get("Cache-Control"))
	assert.Empty(t, h.RecallFallbackCounters(), "unauthenticated probes must not increment fallback counters")
	deps.caller = alice

	// --- Authz table & strict byte-for-byte non-enumeration (404 source_unavailable) ---
	type denyCase struct {
		name  string
		setup func()
		path  string
	}
	denyCases := []denyCase{
		{
			name:  "unknown_uuid",
			setup: func() { deps.caller = alice; allowedForAlice[agentA.ID] = true },
			path:  "/api/v1/delegate/sources/" + uuid.NewString(),
		},
		{
			name:  "malformed_id",
			setup: func() { deps.caller = alice; allowedForAlice[agentA.ID] = true },
			path:  "/api/v1/delegate/sources/not-a-uuid",
		},
		{
			name:  "extra_path_segment",
			setup: func() { deps.caller = alice; allowedForAlice[agentA.ID] = true },
			path:  "/api/v1/delegate/sources/" + replyMsg.ID + "/extra",
		},
		{
			name:  "cross_user_idor_reply",
			setup: func() { deps.caller = bob },
			path:  "/api/v1/delegate/sources/" + replyMsg.ID,
		},
		{
			name:  "cross_user_idor_outbound",
			setup: func() { deps.caller = bob },
			path:  "/api/v1/delegate/sources/" + parentMsg.ID,
		},
		{
			name:  "cross_user_idor_expired_must_not_return_410",
			setup: func() { deps.caller = bob },
			path:  "/api/v1/delegate/sources/" + expiredMsg.ID,
		},
		{
			name:  "revoked_access_fresh_reply",
			setup: func() { deps.caller = alice; allowedForAlice[agentA.ID] = false },
			path:  "/api/v1/delegate/sources/" + replyMsg.ID,
		},
		{
			name:  "revoked_access_fresh_outbound",
			setup: func() { deps.caller = alice; allowedForAlice[agentA.ID] = false },
			path:  "/api/v1/delegate/sources/" + parentMsg.ID,
		},
		{
			name:  "revoked_access_expired_must_not_return_410",
			setup: func() { deps.caller = alice; allowedForAlice[agentA.ID] = false },
			path:  "/api/v1/delegate/sources/" + expiredMsg.ID,
		},
		{
			name:  "deleted_agent",
			setup: func() { deps.caller = alice; allowedForAlice[agentA.ID] = true },
			path:  "/api/v1/delegate/sources/" + deletedAgentMsg.ID,
		},
		{
			name:  "non_delegate_message",
			setup: func() { deps.caller = alice; allowedForAlice[agentA.ID] = true },
			path:  "/api/v1/delegate/sources/" + nonDelegateMsg.ID,
		},
		{
			name:  "project_mismatch",
			setup: func() { deps.caller = alice; allowedForAlice[agentA.ID] = true },
			path:  "/api/v1/delegate/sources/" + wrongProjMsg.ID,
		},
	}

	var baseline404Body string
	for _, tc := range denyCases {
		t.Run("deny_"+tc.name, func(t *testing.T) {
			tc.setup()
			rec := doGet(tc.path)
			assert.Equal(t, http.StatusNotFound, rec.Code)
			assert.Equal(t, "no-store", rec.Header().Get("Cache-Control"))
			apiErr := decodeAPIError(t, rec)
			assert.Equal(t, ErrCodeSourceUnavailable, apiErr.Code)
			for _, secret := range []string{
				secretReplyBody, secretSentBody, secretExpiredBody,
				secretDeletedAgentBody, secretRevokedRowBody, secretMissingParentBdy, secretNonDelegateBody,
			} {
				assert.NotContains(t, rec.Body.String(), secret)
			}
			if baseline404Body == "" {
				baseline404Body = rec.Body.String()
			} else {
				assert.Equal(t, baseline404Body, rec.Body.String(), "404 source_unavailable must be byte-for-byte indistinguishable")
			}
		})
	}

	// Restore Alice's access for authorized checks.
	deps.caller = alice
	allowedForAlice[agentA.ID] = true

	// --- Expired (410 source_expired) strictly AFTER authz ---
	recExpired := doGet("/api/v1/delegate/sources/" + expiredMsg.ID)
	assert.Equal(t, http.StatusGone, recExpired.Code)
	assert.Equal(t, "no-store", recExpired.Header().Get("Cache-Control"))
	assert.Equal(t, ErrCodeSourceExpired, decodeAPIError(t, recExpired).Code)
	assert.NotContains(t, recExpired.Body.String(), secretExpiredBody)

	// --- Happy path: authorized reply with verified parent ---
	recReply := doGet("/api/v1/delegate/sources/" + replyMsg.ID)
	require.Equal(t, http.StatusOK, recReply.Code)
	assert.Equal(t, "no-store", recReply.Header().Get("Cache-Control"))
	var replyResp SourceViewResponse
	require.NoError(t, json.Unmarshal(recReply.Body.Bytes(), &replyResp))
	assert.Equal(t, replyMsg.ID, replyResp.MessageID)
	assert.Equal(t, "reply", replyResp.Kind)
	assert.Equal(t, "designer", replyResp.Speaker)
	assert.Equal(t, "you", replyResp.Recipient)
	assert.Equal(t, "alpha", replyResp.ProjectSlug)
	assert.Equal(t, secretReplyBody+" by three", replyResp.Body)
	assert.Contains(t, replyResp.Mentions, "by three")
	assert.Equal(t, string(recall.HeardPlayed), replyResp.Heard)
	assert.Equal(t, store.DelegateReplyStateAcknowledged, replyResp.ReplyState)
	assert.False(t, replyResp.Revoked)
	assert.True(t, replyResp.VerifiedLink)
	assert.Equal(t, SourceParentVerified, replyResp.ParentStatus)
	assert.Equal(t, parentMsg.ID, replyResp.ReplyToMessageID)
	require.NotNil(t, replyResp.Parent)
	assert.Equal(t, parentMsg.ID, replyResp.Parent.MessageID)

	// --- Happy path: authorized reply with missing parent disclosed cleanly ---
	recMissing := doGet("/api/v1/delegate/sources/" + missingParentMsg.ID)
	require.Equal(t, http.StatusOK, recMissing.Code)
	var missingResp SourceViewResponse
	require.NoError(t, json.Unmarshal(recMissing.Body.Bytes(), &missingResp))
	assert.Equal(t, secretMissingParentBdy, missingResp.Body)
	assert.False(t, missingResp.VerifiedLink)
	assert.Equal(t, SourceParentMissing, missingResp.ParentStatus)
	assert.Empty(t, missingResp.ReplyToMessageID, "unverified parent ID must not be leaked")
	assert.Nil(t, missingResp.Parent)
	// Read-only invariant: pending reply row must still be pending with nil PresentedAt.
	afterRep, err := st.GetDelegatePendingReply(ctx, missingParentRep.ID)
	require.NoError(t, err)
	assert.Equal(t, store.DelegateReplyStatePending, afterRep.State)
	assert.Nil(t, afterRep.PresentedAt)
	assert.Nil(t, afterRep.AcknowledgedAt)

	// --- Happy path: authorized reply expired-unheard (revoked row) disclosed cleanly ---
	recRevokedRow := doGet("/api/v1/delegate/sources/" + revokedRowMsg.ID)
	require.Equal(t, http.StatusOK, recRevokedRow.Code)
	var revokedRowResp SourceViewResponse
	require.NoError(t, json.Unmarshal(recRevokedRow.Body.Bytes(), &revokedRowResp))
	assert.Equal(t, secretRevokedRowBody, revokedRowResp.Body)
	assert.Equal(t, string(recall.HeardExpiredUnheard), revokedRowResp.Heard)
	assert.Equal(t, store.DelegateReplyStateRevoked, revokedRowResp.ReplyState)
	assert.True(t, revokedRowResp.Revoked)
	assert.Equal(t, SourceParentUnlinked, revokedRowResp.ParentStatus)

	// --- Happy path: authorized outbound sent message ---
	recSent := doGet("/api/v1/delegate/sources/" + parentMsg.ID)
	require.Equal(t, http.StatusOK, recSent.Code)
	var sentResp SourceViewResponse
	require.NoError(t, json.Unmarshal(recSent.Body.Bytes(), &sentResp))
	assert.Equal(t, parentMsg.ID, sentResp.MessageID)
	assert.Equal(t, "sent", sentResp.Kind)
	assert.Equal(t, "you", sentResp.Speaker)
	assert.Equal(t, "designer", sentResp.Recipient)
	assert.Equal(t, secretSentBody, sentResp.Body)
	assert.Equal(t, string(recall.DeliverySent), sentResp.Delivery)

	// --- Store failures -> 503 lookup_failed ---
	for _, fault := range []struct {
		name  string
		store *faultSourceStore
	}{
		{"delegate_lookup", &faultSourceStore{Store: st, failGetDelegate: true}},
		{"message_lookup", &faultSourceStore{Store: st, failGetMessage: true}},
		{"agent_lookup", &faultSourceStore{Store: st, failGetAgent: true}},
		{"reply_lookup", &faultSourceStore{Store: st, failGetReplyByID: true}},
	} {
		t.Run("fault_"+fault.name, func(t *testing.T) {
			deps.storeOverride = fault.store
			defer func() { deps.storeOverride = nil }()
			rec := doGet("/api/v1/delegate/sources/" + replyMsg.ID)
			assert.Equal(t, http.StatusServiceUnavailable, rec.Code)
			assert.Equal(t, "no-store", rec.Header().Get("Cache-Control"))
			assert.Equal(t, ErrCodeLookupFailed, decodeAPIError(t, rec).Code)
			assert.NotContains(t, rec.Body.String(), secretReplyBody)
		})
	}

	// --- Content-free fallback-reason category counters assertion ---
	snap := h.RecallFallbackCounters()
	assert.GreaterOrEqual(t, snap[recall.FallbackOriginalUnavailable], int64(1))
	assert.GreaterOrEqual(t, snap[recall.FallbackAccessDenied], int64(3))
	assert.Equal(t, int64(1), snap[recall.FallbackRevoked], "revoked counts only expired-unheard reply disclosure, separate from access_denied")
	assert.GreaterOrEqual(t, snap[recall.FallbackSourceExpired], int64(1))
	assert.GreaterOrEqual(t, snap[recall.FallbackMissingParent], int64(1))
	assert.GreaterOrEqual(t, snap[recall.FallbackLookupFailed], int64(4))

	rawSnap, err := json.Marshal(snap)
	require.NoError(t, err)
	encoded := string(rawSnap)
	for k := range snap {
		assert.True(t, k.Valid(), "counter key %q must be a fixed closed-set enum", k)
	}
	for _, forbidden := range []string{
		secretReplyBody, secretSentBody, secretExpiredBody, secretDeletedAgentBody,
		secretRevokedRowBody, secretMissingParentBdy, replyMsg.ID, parentMsg.ID, aliceID, bobID, agentA.ID,
	} {
		assert.False(t, strings.Contains(encoded, forbidden), "fallback counters must never contain %q: %s", forbidden, encoded)
	}
}

func TestHandleGetSource_HighVolumeRepliesBeyond120PreserveHeardAndRevoked(t *testing.T) {
	ctx := context.Background()
	st := newTestDelegateStore(t)

	aliceID := uuid.NewString()
	_, projA, agentA := seedUserProjectAgent(t, st, aliceID, "alpha", "designer")
	alice := newTestUser(aliceID, "member")

	deps := &sourceTestDeps{
		callerAwareDelegateDeps: callerAwareDelegateDeps{
			testDelegateDeps: testDelegateDeps{
				st:           st,
				experimentOn: true,
				allowSend:    true,
				authzFn: func(_ context.Context, _ principal.Identity, target *store.Agent) (bool, string) {
					return target.ID == agentA.ID, "authz"
				},
			},
			caller: alice,
		},
		voiceModeOn:   true,
		voiceRecallOn: true,
		sessionCredOK: true,
	}

	fixedNow := time.Date(2026, 12, 23, 20, 0, 0, 0, time.UTC)
	h := NewHandlers(deps)
	h.nowFn = func() time.Time { return fixedNow }

	delAlice, err := st.GetOrCreatePersonalDelegate(ctx, aliceID)
	require.NoError(t, err)
	convID := uuid.NewString()

	seedReply := func(body string, createdAt time.Time, ackReason string, sweepToRevoked bool) string {
		msg := &store.Message{
			ID:             uuid.NewString(),
			ProjectID:      projA.ID,
			ConversationID: convID,
			Sender:         "agent:" + agentA.Slug,
			SenderID:       agentA.ID,
			Recipient:      PrincipalKind + ":" + delAlice.ID,
			RecipientID:    delAlice.ID,
			Msg:            body,
			Type:           "instruction",
			CreatedAt:      createdAt,
		}
		require.NoError(t, st.CreateMessage(ctx, msg))
		rep := &store.DelegatePendingReply{
			DelegateID:      delAlice.ID,
			OwnerUserID:     aliceID,
			ConversationID:  convID,
			MessageID:       msg.ID,
			SenderAgentID:   agentA.ID,
			SenderAgentSlug: agentA.Slug,
			ProjectID:       projA.ID,
			CreatedAt:       createdAt,
		}
		require.NoError(t, st.EnqueueDelegateReply(ctx, rep, 0))
		if ackReason != "" {
			require.NoError(t, st.AckDelegateReply(ctx, rep.ID, createdAt.Add(time.Minute), ackReason))
		}
		if sweepToRevoked {
			_, _, err := st.SweepDelegateReplies(ctx, delAlice.ID, fixedNow, store.DefaultDelegatePendingReplyTTL, store.DefaultDelegateSettledReplyRetention)
			require.NoError(t, err)
		}
		return msg.ID
	}

	// Seed 3 older replies (played, dismissed, revoked) well before 125 newer replies.
	olderPlayedID := seedReply("older played reply", fixedNow.Add(-48*time.Hour), store.DelegateReplyAckReasonCompleted, false)
	olderDismissedID := seedReply("older dismissed reply", fixedNow.Add(-47*time.Hour), store.DelegateReplyAckReasonDismissed, false)
	olderRevokedID := seedReply("older revoked reply", fixedNow.Add(-46*time.Hour), "", true)

	// Seed 125 newer replies from the same agent so the 3 older rows fall outside a 120-row scan.
	for i := 0; i < 125; i++ {
		seedReply("newer reply", fixedNow.Add(-time.Duration(125-i)*time.Minute), store.DelegateReplyAckReasonCompleted, false)
	}

	// Seed one message with NO DelegatePendingReply row at all: heard must be omitted (not fabricated).
	noRowMsg := &store.Message{
		ID:             uuid.NewString(),
		ProjectID:      projA.ID,
		ConversationID: convID,
		Sender:         "agent:" + agentA.Slug,
		SenderID:       agentA.ID,
		Recipient:      PrincipalKind + ":" + delAlice.ID,
		RecipientID:    delAlice.ID,
		Msg:            "no pending reply row",
		Type:           "instruction",
		CreatedAt:      fixedNow.Add(-30 * time.Minute),
	}
	require.NoError(t, st.CreateMessage(ctx, noRowMsg))

	getSource := func(id string) SourceViewResponse {
		rec := httptest.NewRecorder()
		h.HandleGetSource(rec, httptest.NewRequest(http.MethodGet, "/api/v1/delegate/sources/"+id, nil))
		require.Equal(t, http.StatusOK, rec.Code, "id=%s body=%s", id, rec.Body.String())
		assert.Equal(t, "no-store", rec.Header().Get("Cache-Control"))
		var resp SourceViewResponse
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &resp))
		return resp
	}

	playedResp := getSource(olderPlayedID)
	assert.Equal(t, string(recall.HeardPlayed), playedResp.Heard)
	assert.Equal(t, store.DelegateReplyStateAcknowledged, playedResp.ReplyState)
	assert.False(t, playedResp.Revoked)

	dismissedResp := getSource(olderDismissedID)
	assert.Equal(t, string(recall.HeardDismissed), dismissedResp.Heard)
	assert.Equal(t, store.DelegateReplyStateAcknowledged, dismissedResp.ReplyState)
	assert.False(t, dismissedResp.Revoked)

	revokedResp := getSource(olderRevokedID)
	assert.Equal(t, string(recall.HeardExpiredUnheard), revokedResp.Heard)
	assert.Equal(t, store.DelegateReplyStateRevoked, revokedResp.ReplyState)
	assert.True(t, revokedResp.Revoked)

	noRowResp := getSource(noRowMsg.ID)
	assert.Empty(t, noRowResp.Heard, "missing reply-state row must omit heard rather than fabricating unheard")
	assert.Empty(t, noRowResp.ReplyState)
	assert.False(t, noRowResp.Revoked)
}

func TestHandleGetSource_IsolatedDefenseInDepthGuards(t *testing.T) {
	ctx := context.Background()
	st := newTestDelegateStore(t)

	aliceID := uuid.NewString()
	_, projA, agentA := seedUserProjectAgent(t, st, aliceID, "alpha", "designer")
	alice := newTestUser(aliceID, "member")

	deps := &sourceTestDeps{
		callerAwareDelegateDeps: callerAwareDelegateDeps{
			testDelegateDeps: testDelegateDeps{
				st:           st,
				experimentOn: true,
				allowSend:    true,
				// Deliberately allow every agent so we isolate the handler's own guards.
				authzFn: func(_ context.Context, _ principal.Identity, _ *store.Agent) (bool, string) {
					return true, "allowed"
				},
			},
			caller: alice,
		},
		voiceModeOn:   true,
		voiceRecallOn: true,
		sessionCredOK: true,
	}

	fixedNow := time.Date(2026, 12, 23, 20, 0, 0, 0, time.UTC)
	h := NewHandlers(deps)
	h.nowFn = func() time.Time { return fixedNow }

	delAlice, err := st.GetOrCreatePersonalDelegate(ctx, aliceID)
	require.NoError(t, err)
	convID := uuid.NewString()

	replyMsg := &store.Message{
		ID:             uuid.NewString(),
		ProjectID:      projA.ID,
		ConversationID: convID,
		Sender:         "agent:" + agentA.Slug,
		SenderID:       agentA.ID,
		Recipient:      PrincipalKind + ":" + delAlice.ID,
		RecipientID:    delAlice.ID,
		Msg:            "isolated guard reply",
		Type:           "instruction",
		CreatedAt:      fixedNow.Add(-10 * time.Minute),
	}
	require.NoError(t, st.CreateMessage(ctx, replyMsg))

	// 1. Deleted agent guard isolated: fake store returns agent with DeletedAt != 0 and authz returns true.
	t.Run("deleted_agent_with_allowed_true", func(t *testing.T) {
		deletedCopy := *agentA
		deletedCopy.DeletedAt = fixedNow.Add(-5 * time.Minute)
		deps.storeOverride = &faultSourceStore{
			Store: st,
			agentOverride: func(_ context.Context, _ string) (*store.Agent, error) {
				return &deletedCopy, nil
			},
		}
		defer func() { deps.storeOverride = nil }()

		rec := httptest.NewRecorder()
		h.HandleGetSource(rec, httptest.NewRequest(http.MethodGet, "/api/v1/delegate/sources/"+replyMsg.ID, nil))
		assert.Equal(t, http.StatusNotFound, rec.Code)
		assert.Equal(t, ErrCodeSourceUnavailable, decodeAPIError(t, rec).Code)
		assert.NotContains(t, rec.Body.String(), "isolated guard reply")
	})

	// 2. Reply row ConversationID mismatch isolated: mismatched row metadata must be ignored.
	t.Run("reply_row_conversation_mismatch", func(t *testing.T) {
		deps.storeOverride = &faultSourceStore{
			Store: st,
			replyOverride: func(_ context.Context, _, _ string) (*store.DelegatePendingReply, error) {
				return &store.DelegatePendingReply{
					ID:             uuid.NewString(),
					DelegateID:     delAlice.ID,
					OwnerUserID:    aliceID,
					ConversationID: uuid.NewString(), // mismatched!
					MessageID:      replyMsg.ID,
					SenderAgentID:  agentA.ID,
					State:          store.DelegateReplyStateRevoked,
					CreatedAt:      fixedNow.Add(-10 * time.Minute),
				}, nil
			},
		}
		defer func() { deps.storeOverride = nil }()

		rec := httptest.NewRecorder()
		h.HandleGetSource(rec, httptest.NewRequest(http.MethodGet, "/api/v1/delegate/sources/"+replyMsg.ID, nil))
		require.Equal(t, http.StatusOK, rec.Code)
		var resp SourceViewResponse
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &resp))
		assert.Empty(t, resp.Heard)
		assert.Empty(t, resp.ReplyState)
		assert.False(t, resp.Revoked)
	})

	// 3. Reply row OwnerUserID mismatch isolated: mismatched row metadata must be ignored.
	t.Run("reply_row_owner_mismatch", func(t *testing.T) {
		deps.storeOverride = &faultSourceStore{
			Store: st,
			replyOverride: func(_ context.Context, _, _ string) (*store.DelegatePendingReply, error) {
				return &store.DelegatePendingReply{
					ID:             uuid.NewString(),
					DelegateID:     delAlice.ID,
					OwnerUserID:    uuid.NewString(), // mismatched!
					ConversationID: convID,
					MessageID:      replyMsg.ID,
					SenderAgentID:  agentA.ID,
					State:          store.DelegateReplyStateRevoked,
					CreatedAt:      fixedNow.Add(-10 * time.Minute),
				}, nil
			},
		}
		defer func() { deps.storeOverride = nil }()

		rec := httptest.NewRecorder()
		h.HandleGetSource(rec, httptest.NewRequest(http.MethodGet, "/api/v1/delegate/sources/"+replyMsg.ID, nil))
		require.Equal(t, http.StatusOK, rec.Code)
		var resp SourceViewResponse
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &resp))
		assert.Empty(t, resp.Heard)
		assert.Empty(t, resp.ReplyState)
		assert.False(t, resp.Revoked)
	})

	// 4. Outbound message with CreatedAt > 7d and fresh DispatchedAt -> 410 source_expired.
	t.Run("outbound_created_at_expired_dispatched_at_fresh", func(t *testing.T) {
		freshDispatch := fixedNow.Add(-1 * time.Hour)
		oldSent := &store.Message{
			ID:             uuid.NewString(),
			ProjectID:      projA.ID,
			ConversationID: convID,
			Sender:         PrincipalKind + ":" + delAlice.ID,
			SenderID:       delAlice.ID,
			Recipient:      "agent:" + agentA.Slug,
			RecipientID:    agentA.ID,
			Msg:            "old created fresh dispatched",
			Type:           "instruction",
			DispatchState:  store.MessageDispatchDispatched,
			DispatchedAt:   &freshDispatch,
			CreatedAt:      fixedNow.Add(-8 * 24 * time.Hour),
		}
		require.NoError(t, st.CreateMessage(ctx, oldSent))

		rec := httptest.NewRecorder()
		h.HandleGetSource(rec, httptest.NewRequest(http.MethodGet, "/api/v1/delegate/sources/"+oldSent.ID, nil))
		assert.Equal(t, http.StatusGone, rec.Code)
		assert.Equal(t, ErrCodeSourceExpired, decodeAPIError(t, rec).Code)
	})

	// 5. Sender principal mismatch: SenderID == del.ID but Sender != "delegate:"+del.ID -> 404.
	t.Run("sender_principal_mismatch", func(t *testing.T) {
		badSender := &store.Message{
			ID:             uuid.NewString(),
			ProjectID:      projA.ID,
			ConversationID: convID,
			Sender:         "user:" + delAlice.ID,
			SenderID:       delAlice.ID,
			Recipient:      "agent:" + agentA.Slug,
			RecipientID:    agentA.ID,
			Msg:            "spoofed sender principal",
			Type:           "instruction",
			CreatedAt:      fixedNow.Add(-5 * time.Minute),
		}
		require.NoError(t, st.CreateMessage(ctx, badSender))

		rec := httptest.NewRecorder()
		h.HandleGetSource(rec, httptest.NewRequest(http.MethodGet, "/api/v1/delegate/sources/"+badSender.ID, nil))
		assert.Equal(t, http.StatusNotFound, rec.Code)
		assert.Equal(t, ErrCodeSourceUnavailable, decodeAPIError(t, rec).Code)
	})
}
