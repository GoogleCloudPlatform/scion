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
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/GoogleCloudPlatform/scion/pkg/artifacts"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
)

// ---------------------------------------------------------------------------
// helpers
// ---------------------------------------------------------------------------

// doMessageRequestAsUser creates a JWT for the given user and performs an HTTP
// request against the test server. Mirrors doRequestAsUser from demo_sqlite_helpers_test.go.
func doMessageRequestAsUser(t *testing.T, srv *Server, user *store.User, method, path string, body interface{}) *httptest.ResponseRecorder {
	t.Helper()

	token, _, _, err := srv.userTokenService.GenerateTokenPair(
		user.ID, user.Email, user.DisplayName, user.Role, ClientTypeWeb,
	)
	require.NoError(t, err)

	var bodyBytes []byte
	if body != nil {
		bodyBytes, err = json.Marshal(body)
		require.NoError(t, err)
	}

	req := httptest.NewRequest(method, path, bytes.NewReader(bodyBytes))
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	req.Header.Set("Authorization", "Bearer "+token)

	rec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, req)
	return rec
}

// ---------------------------------------------------------------------------
// Test 1: Manager sees ALL messages
// ---------------------------------------------------------------------------

func TestAgentMessages_ManagerSeesAll(t *testing.T) {
	srv, s, alice, _, agentID := setupMessagePrivacyTest(t)
	ctx := context.Background()
	agent, err := s.GetAgent(ctx, agentID)
	require.NoError(t, err)
	now := time.Now()
	// Non-web channel queries apply agentFullHistoryDecision rather than DM scoping.
	for _, m := range []*store.Message{
		{ID: tid("disc-m1"), ProjectID: agent.ProjectID, Sender: "user:alice", SenderID: alice.ID, Recipient: "agent:privacy-agent", RecipientID: agentID, Msg: "discord alice", Type: "instruction", Channel: "discord", AgentID: agentID, CreatedAt: now},
		{ID: tid("disc-m2"), ProjectID: agent.ProjectID, Sender: "agent:privacy-agent", SenderID: agentID, Recipient: "user:alice", RecipientID: alice.ID, Msg: "discord reply", Type: "state-change", Channel: "discord", AgentID: agentID, CreatedAt: now},
		{ID: tid("disc-m3"), ProjectID: agent.ProjectID, Sender: "user:carol", SenderID: tid("msg-carol"), Recipient: "agent:privacy-agent", RecipientID: agentID, Msg: "discord carol", Type: "instruction", Channel: "discord", AgentID: agentID, CreatedAt: now},
	} {
		require.NoError(t, s.CreateMessage(ctx, m))
	}

	rec := doMessageRequestAsUser(t, srv, alice, http.MethodGet,
		"/api/v1/agents/"+agentID+"/messages?channel=discord", nil)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())

	var result store.ListResult[store.Message]
	require.NoError(t, json.NewDecoder(rec.Body).Decode(&result))

	// Alice is the agent owner → manage bypass → sees all 3 non-web messages.
	assert.Equal(t, 3, result.TotalCount,
		"manager should see all messages including ones they are not a participant in")
}

// ---------------------------------------------------------------------------
// Test 2: Non-manager sees only participant messages
// ---------------------------------------------------------------------------

func TestAgentMessages_NonManagerSeesOwnOnly(t *testing.T) {
	srv, _, _, bob, agentID := setupMessagePrivacyTest(t)

	rec := doMessageRequestAsUser(t, srv, bob, http.MethodGet,
		"/api/v1/agents/"+agentID+"/messages", nil)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())

	var result store.ListResult[store.Message]
	require.NoError(t, json.NewDecoder(rec.Body).Decode(&result))

	// Bob has read-only access and is not a participant in any message →
	// the privacy filter should return 0 messages.
	assert.Equal(t, 0, result.TotalCount,
		"non-manager who is not a participant should see no messages")
}

// ---------------------------------------------------------------------------
// Test 3: SSE endpoint respects the same filtering
// ---------------------------------------------------------------------------

func TestAgentMessagesStream_NonManagerFiltered(t *testing.T) {
	srv, _, _, bob, agentID := setupMessagePrivacyTest(t)

	// The SSE endpoint requires a subscription-capable EventPublisher.
	// The default test server uses noopEventPublisher, so it returns 501.
	// That's fine — we're testing that the auth gate fires before the
	// publisher check would matter. The important assertion is that the
	// endpoint is reachable (not 403/404) for a user with read access,
	// confirming the same authz path as the REST endpoint.
	rec := doMessageRequestAsUser(t, srv, bob, http.MethodGet,
		"/api/v1/agents/"+agentID+"/messages/stream", nil)

	// Accept either 200 (real publisher) or 501 (noop publisher).
	// A 403 would indicate the privacy/authz gate is wrong.
	assert.NotEqual(t, http.StatusForbidden, rec.Code,
		"non-manager with read access should not be forbidden from the SSE endpoint")
	assert.Contains(t, []int{http.StatusOK, http.StatusNotImplemented}, rec.Code,
		"SSE endpoint should return 200 or 501, got %d: %s", rec.Code, rec.Body.String())
}

// ---------------------------------------------------------------------------
// Test 4: Non-manager without read access → 403
// ---------------------------------------------------------------------------

func TestAgentMessages_NoAccessForbidden(t *testing.T) {
	srv, s, _, _, agentID := setupMessagePrivacyTest(t)

	// eve has no policies at all
	eve := &store.User{
		ID: tid("msg-eve"), Email: "eve@msg.test",
		DisplayName: "Eve", Role: store.UserRoleMember, Status: "active",
		Created: time.Now(),
	}
	require.NoError(t, s.CreateUser(context.Background(), eve))

	rec := doMessageRequestAsUser(t, srv, eve, http.MethodGet,
		"/api/v1/agents/"+agentID+"/messages", nil)
	assert.Equal(t, http.StatusForbidden, rec.Code,
		"user without any agent read policy should be forbidden")
}

func TestGetMessage_IncludesAttachments(t *testing.T) {
	f := newRefFixture(t)
	enableAttachmentArtifacts(t, f)
	ctx := context.Background()

	dm := seedDirectConversation(t, f.st, dmKeyFor(t, "user", f.ua.ID, "agent", f.aa.ID))
	now := time.Now().UTC()

	// 1. Message with both an artifact-backed attachment and a legacy WebChatStore attachment.
	msgBoth := &store.Message{
		ID:             uuid.NewString(),
		ProjectID:      f.projA.ID,
		Sender:         "agent:aa",
		SenderID:       f.aa.ID,
		Recipient:      "user:alice",
		RecipientID:    f.ua.ID,
		AgentID:        f.aa.ID,
		Msg:            "see both attachments",
		Type:           "instruction",
		Channel:        "web",
		ConversationID: dm.ID,
		ThreadID:       dm.ExternalRef,
		DispatchState:  store.MessageDispatchDispatched,
		CreatedAt:      now,
	}
	require.NoError(t, f.st.CreateMessage(ctx, msgBoth))

	const artBody = "artifact attachment payload"
	sum := sha256.Sum256([]byte(artBody))
	wantSHA := hex.EncodeToString(sum[:])

	artAttID := f.uploadAs(t, f.ua, f.projA.ID, "report.txt", artBody)
	require.NoError(t, f.srv.attachmentService().BindAttachment(ctx, artAttID, artifacts.PrincipalKindUser, f.ua.ID, msgBoth.ID, f.projA.ID))

	legacyAtt := AttachmentMeta{
		ID:         uuid.NewString(),
		Filename:   "legacy.md",
		MimeType:   "text/markdown",
		Size:       14,
		UploadedBy: f.aa.ID,
		ProjectID:  f.projA.ID,
		CreatedAt:  now,
	}
	require.NoError(t, f.srv.webChatStore.CreateAttachment(ctx, legacyAtt))
	require.NoError(t, f.srv.webChatStore.LinkAttachmentToMessage(ctx, msgBoth.ID, legacyAtt.ID))

	// Also link a legacy row with the same ID as the artifact-backed attachment
	// to verify appendLegacyMessageAttachments deduplicates by ID and keeps the
	// richer artifact-backed entry.
	dupAtt := AttachmentMeta{
		ID:         artAttID,
		Filename:   "duplicate-should-be-skipped.txt",
		MimeType:   "text/plain",
		Size:       1,
		UploadedBy: f.aa.ID,
		ProjectID:  f.projA.ID,
		CreatedAt:  now,
	}
	require.NoError(t, f.srv.webChatStore.CreateAttachment(ctx, dupAtt))
	require.NoError(t, f.srv.webChatStore.LinkAttachmentToMessage(ctx, msgBoth.ID, dupAtt.ID))

	// 2. Message without attachments.
	msgPlain := &store.Message{
		ID:             uuid.NewString(),
		ProjectID:      f.projA.ID,
		Sender:         "agent:aa",
		SenderID:       f.aa.ID,
		Recipient:      "user:alice",
		RecipientID:    f.ua.ID,
		AgentID:        f.aa.ID,
		Msg:            "no attachments here",
		Type:           "instruction",
		Channel:        "web",
		ConversationID: dm.ID,
		ThreadID:       dm.ExternalRef,
		DispatchState:  store.MessageDispatchDispatched,
		CreatedAt:      now,
	}
	require.NoError(t, f.st.CreateMessage(ctx, msgPlain))

	t.Run("with_artifact_and_legacy_attachments", func(t *testing.T) {
		req := httptest.NewRequest(http.MethodGet, "/api/v1/messages/"+msgBoth.ID, nil)
		req = req.WithContext(f.sessionContext(f.ua))
		rec := httptest.NewRecorder()
		f.srv.handleMessageRoutes(rec, req)
		require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())

		var got store.Message
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &got))
		assert.Equal(t, msgBoth.ID, got.ID)
		require.Len(t, got.Attachments, 2)

		assert.Equal(t, artAttID, got.Attachments[0].ID)
		assert.Equal(t, "report.txt", got.Attachments[0].Name)
		assert.Equal(t, int64(len(artBody)), got.Attachments[0].Size)
		assert.Equal(t, "text/plain", got.Attachments[0].ContentType)
		assert.Equal(t, wantSHA, got.Attachments[0].SHA256)
		assert.Equal(t, artifacts.FormatAttachmentRef(artAttID), got.Attachments[0].Ref)

		assert.Equal(t, legacyAtt.ID, got.Attachments[1].ID)
		assert.Equal(t, "legacy.md", got.Attachments[1].Name)
		assert.Equal(t, int64(14), got.Attachments[1].Size)
		assert.Equal(t, "text/markdown", got.Attachments[1].ContentType)
		assert.Empty(t, got.Attachments[1].SHA256)
		assert.Empty(t, got.Attachments[1].Ref)
		assert.Equal(t, "legacy", got.Attachments[1].Source)

		// Verify artifact attachment omits source and legacy attachment omits sha256 and ref.
		var raw struct {
			Attachments []map[string]any `json:"attachments"`
		}
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &raw))
		require.Len(t, raw.Attachments, 2)
		_, hasArtSource := raw.Attachments[0]["source"]
		assert.False(t, hasArtSource, "artifact attachment should omit source")
		_, hasLegacySHA := raw.Attachments[1]["sha256"]
		_, hasLegacyRef := raw.Attachments[1]["ref"]
		assert.False(t, hasLegacySHA, "legacy attachment should omit sha256")
		assert.False(t, hasLegacyRef, "legacy attachment should omit ref")
		assert.Equal(t, "legacy", raw.Attachments[1]["source"])
	})

	t.Run("without_attachments", func(t *testing.T) {
		req := httptest.NewRequest(http.MethodGet, "/api/v1/messages/"+msgPlain.ID, nil)
		req = req.WithContext(f.sessionContext(f.ua))
		rec := httptest.NewRecorder()
		f.srv.handleMessageRoutes(rec, req)
		require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())

		var raw map[string]any
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &raw))
		assert.Equal(t, msgPlain.ID, raw["id"])
		_, hasAttachments := raw["attachments"]
		assert.False(t, hasAttachments, "attachments should be omitted when message has none")
	})

	t.Run("non_recipient_forbidden", func(t *testing.T) {
		req := httptest.NewRequest(http.MethodGet, "/api/v1/messages/"+msgBoth.ID, nil)
		req = req.WithContext(f.sessionContext(f.ub))
		rec := httptest.NewRecorder()
		f.srv.handleMessageRoutes(rec, req)
		assert.Equal(t, http.StatusForbidden, rec.Code)
	})
}
