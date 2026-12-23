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
	failGetDelegate bool
	failGetMessage  bool
	failGetAgent    bool
	failListReplies bool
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
	return f.Store.GetAgent(ctx, id)
}

func (f *faultSourceStore) ListDelegateRepliesForRecall(ctx context.Context, delegateID, senderAgentID string, since time.Time, limit int) ([]store.DelegatePendingReply, error) {
	if f.failListReplies {
		return nil, errors.New("synthetic reply list error")
	}
	return f.Store.ListDelegateRepliesForRecall(ctx, delegateID, senderAgentID, since, limit)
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

	// --- Experiment gate (404 experiment_disabled, no body leaked) ---
	recRecallOff := doGet("/api/v1/delegate/sources/" + replyMsg.ID)
	assert.Equal(t, http.StatusNotFound, recRecallOff.Code)
	assert.Equal(t, apierr.ErrCodeExperimentDisabled, decodeAPIError(t, recRecallOff).Code)
	assert.NotContains(t, recRecallOff.Body.String(), secretReplyBody)

	deps.voiceRecallOn = true
	deps.voiceModeOn = false
	recModeOff := doGet("/api/v1/delegate/sources/" + replyMsg.ID)
	assert.Equal(t, http.StatusNotFound, recModeOff.Code)
	assert.Equal(t, apierr.ErrCodeExperimentDisabled, decodeAPIError(t, recModeOff).Code)
	deps.voiceModeOn = true

	// --- Session credential gate ---
	deps.sessionCredOK = false
	recNoSess := doGet("/api/v1/delegate/sources/" + replyMsg.ID)
	assert.Equal(t, http.StatusForbidden, recNoSess.Code)
	assert.NotContains(t, recNoSess.Body.String(), secretReplyBody)
	deps.sessionCredOK = true

	// --- Unauthenticated caller ---
	deps.caller = nil
	recUnauth := doGet("/api/v1/delegate/sources/" + replyMsg.ID)
	assert.Equal(t, http.StatusUnauthorized, recUnauth.Code)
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
	assert.Equal(t, ErrCodeSourceExpired, decodeAPIError(t, recExpired).Code)
	assert.NotContains(t, recExpired.Body.String(), secretExpiredBody)

	// --- Happy path: authorized reply with verified parent ---
	recReply := doGet("/api/v1/delegate/sources/" + replyMsg.ID)
	require.Equal(t, http.StatusOK, recReply.Code)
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
		{"reply_list", &faultSourceStore{Store: st, failListReplies: true}},
	} {
		t.Run("fault_"+fault.name, func(t *testing.T) {
			deps.storeOverride = fault.store
			defer func() { deps.storeOverride = nil }()
			rec := doGet("/api/v1/delegate/sources/" + replyMsg.ID)
			assert.Equal(t, http.StatusServiceUnavailable, rec.Code)
			assert.Equal(t, ErrCodeLookupFailed, decodeAPIError(t, rec).Code)
			assert.NotContains(t, rec.Body.String(), secretReplyBody)
		})
	}

	// --- Content-free fallback-reason category counters assertion ---
	snap := h.RecallFallbackCounters()
	assert.GreaterOrEqual(t, snap[recall.FallbackOriginalUnavailable], int64(1))
	assert.GreaterOrEqual(t, snap[recall.FallbackRevoked], int64(1))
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
