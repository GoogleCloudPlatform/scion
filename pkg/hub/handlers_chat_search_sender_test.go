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
	"database/sql"
	"encoding/json"
	"net/http"
	"testing"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/api"
	"github.com/GoogleCloudPlatform/scion/pkg/messages"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestChatSearch_LiveSenderDisplayName verifies that GET /api/v1/chat/search
// resolves "user:<email>" senders to live user display names, falling back to
// the raw sender string when the user is deleted, missing, or has an empty
// display name, while leaving agent senders untouched.
func TestChatSearch_LiveSenderDisplayName(t *testing.T) {
	srv, s := testServer(t)
	dbp, ok := s.(interface{ DB() *sql.DB })
	require.True(t, ok, "test store must expose DB()")
	wcs := NewWebChatStore(dbp.DB(), "sqlite")
	require.NoError(t, wcs.Init())
	srv.SetWebChatStore(wcs)

	ctx := context.Background()
	now := time.Now().UTC()

	proj := &store.Project{
		ID: tid("search-live-sender"), Name: "search-live-sender", Slug: "search-live-sender",
		Created: now, Updated: now,
	}
	require.NoError(t, s.CreateProject(ctx, proj))
	srv.createProjectMembersGroup(ctx, proj)

	alice := &store.User{
		ID: tid("search-alice"), Email: "alice-search@example.com", DisplayName: "Alice Original",
		Role: store.UserRoleMember, Status: "active", Created: now,
	}
	deletedUser := &store.User{
		ID: tid("search-deleted"), Email: "deleted-search@example.com", DisplayName: "Soon Deleted",
		Role: store.UserRoleMember, Status: "active", Created: now,
	}
	emptyUser := &store.User{
		ID: tid("search-empty"), Email: "empty-search@example.com", DisplayName: "Had Name",
		Role: store.UserRoleMember, Status: "active", Created: now,
	}
	for _, u := range []*store.User{alice, deletedUser, emptyUser} {
		require.NoError(t, s.CreateUser(ctx, u))
		ensureHubMembership(ctx, s, u.ID)
	}
	membersGroup, err := s.GetGroupBySlug(ctx, projectMembersGroupSlug(proj.Slug))
	require.NoError(t, err)
	require.NoError(t, s.AddGroupMember(ctx, &store.GroupMember{
		GroupID: membersGroup.ID, MemberType: store.GroupMemberTypeUser, MemberID: alice.ID, Role: store.GroupMemberRoleMember,
	}))

	topicID := api.NewUUID()
	require.NoError(t, wcs.CreateTopic(ctx, WebChatTopic{
		ID: topicID, ProjectID: proj.ID, Name: "general", CreatedBy: alice.ID, CreatedAt: now,
	}))
	convID := testEnsureConvForKey(t, s, proj.ID, topicID)

	seedMsg := func(sender, senderID, text string, at time.Time) string {
		id := api.NewUUID()
		require.NoError(t, s.CreateMessage(ctx, &store.Message{
			ID:             id,
			ProjectID:      proj.ID,
			Sender:         sender,
			SenderID:       senderID,
			Recipient:      "chat",
			ConversationID: convID,
			Channel:        "web",
			Type:           messages.TypeChat,
			Msg:            text,
			CreatedAt:      at,
		}))
		return id
	}

	mAlice := seedMsg("user:"+alice.Email, alice.ID, "live-sender-needle from alice", now.Add(1*time.Second))
	mDeleted := seedMsg("user:"+deletedUser.Email, deletedUser.ID, "live-sender-needle from deleted", now.Add(2*time.Second))
	mEmpty := seedMsg("user:"+emptyUser.Email, emptyUser.ID, "live-sender-needle from empty", now.Add(3*time.Second))
	mAgent := seedMsg("agent:worker-1", tid("agent-1"), "live-sender-needle from agent", now.Add(4*time.Second))

	// Mutate users after messages were stored.
	alice.DisplayName = "Alice Renamed"
	require.NoError(t, s.UpdateUser(ctx, alice))
	require.NoError(t, s.DeleteUser(ctx, deletedUser.ID))
	emptyUser.DisplayName = ""
	require.NoError(t, s.UpdateUser(ctx, emptyUser))

	rec := doRequestAsUser(t, srv, alice, http.MethodGet, "/api/v1/chat/search?q=live-sender-needle&projectId="+proj.ID, nil)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())

	var resp chatSearchResponse
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &resp))
	require.Len(t, resp.Results, 4)

	byID := make(map[string]ChatSearchResult, len(resp.Results))
	for _, r := range resp.Results {
		byID[r.MessageID] = r
	}

	assert.Equal(t, "Alice Renamed", byID[mAlice].SenderName)
	assert.Equal(t, "user:"+deletedUser.Email, byID[mDeleted].SenderName)
	assert.Equal(t, "user:"+emptyUser.Email, byID[mEmpty].SenderName)
	assert.Equal(t, "agent:worker-1", byID[mAgent].SenderName)
}
