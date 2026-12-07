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
	"sync/atomic"
	"testing"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/api"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/internal/hubstorefakes"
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

	rec := doRequest(t, srv, http.MethodGet, "/api/v1/chat/search?q=live-sender-needle&projectId="+proj.ID, nil)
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

// TestChatSearch_LiveSenderDisplayName_BatchedLookup verifies that a search
// page with 5+ distinct human senders (renamed, user:<id>, deleted, empty-name,
// and legacy empty sender_id) resolves ID-backed senders in a single batched
// GetUsersByIDs call rather than N sequential GetUser/GetUserByEmail calls.
func TestChatSearch_LiveSenderDisplayName_BatchedLookup(t *testing.T) {
	var (
		getUsersByIDsCalls  atomic.Int32
		getUserByEmailCalls atomic.Int32
		getUserCalls        atomic.Int32
	)
	srv, s, _, fault := testServerWithStoreFault(t, func(inner store.Store, fault *storeFaultSwitch) *hubstorefakes.HookStore {
		return &hubstorefakes.HookStore{
			Store: inner,
			Fault: fault,
			OnGetUsersByIDs: func(ctx context.Context, ids []string) (map[string]*store.User, error) {
				getUsersByIDsCalls.Add(1)
				return inner.GetUsersByIDs(ctx, ids)
			},
			OnGetUserByEmail: func(ctx context.Context, email string) (*store.User, error) {
				getUserByEmailCalls.Add(1)
				return inner.GetUserByEmail(ctx, email)
			},
			OnGetUser: func(ctx context.Context, id string) (*store.User, error) {
				getUserCalls.Add(1)
				return inner.GetUser(ctx, id)
			},
		}
	})

	dbp, ok := s.(interface{ DB() *sql.DB })
	require.True(t, ok, "test store must expose DB()")
	wcs := NewWebChatStore(dbp.DB(), "sqlite")
	require.NoError(t, wcs.Init())
	srv.SetWebChatStore(wcs)

	ctx := context.Background()
	now := time.Now().UTC()

	proj := &store.Project{
		ID: tid("search-batch-proj"), Name: "search-batch-proj", Slug: "search-batch-proj",
		Created: now, Updated: now,
	}
	require.NoError(t, s.CreateProject(ctx, proj))
	srv.createProjectMembersGroup(ctx, proj)

	renamed1 := &store.User{
		ID: tid("search-batch-r1"), Email: "batch-r1@example.com", DisplayName: "Orig One",
		Role: store.UserRoleMember, Status: "active", Created: now,
	}
	renamed2 := &store.User{
		ID: tid("search-batch-r2"), Email: "batch-r2@example.com", DisplayName: "Orig Two",
		Role: store.UserRoleMember, Status: "active", Created: now,
	}
	idOnly := &store.User{
		ID: tid("search-batch-idonly"), Email: "batch-idonly@example.com", DisplayName: "Orig IDOnly",
		Role: store.UserRoleMember, Status: "active", Created: now,
	}
	deletedUser := &store.User{
		ID: tid("search-batch-del"), Email: "batch-del@example.com", DisplayName: "Soon Deleted",
		Role: store.UserRoleMember, Status: "active", Created: now,
	}
	emptyUser := &store.User{
		ID: tid("search-batch-empty"), Email: "batch-empty@example.com", DisplayName: "Had Name",
		Role: store.UserRoleMember, Status: "active", Created: now,
	}
	legacyUser := &store.User{
		ID: tid("search-batch-legacy"), Email: "batch-legacy@example.com", DisplayName: "Orig Legacy",
		Role: store.UserRoleMember, Status: "active", Created: now,
	}
	for _, u := range []*store.User{renamed1, renamed2, idOnly, deletedUser, emptyUser, legacyUser} {
		require.NoError(t, s.CreateUser(ctx, u))
		ensureHubMembership(ctx, s, u.ID)
	}

	topicID := api.NewUUID()
	require.NoError(t, wcs.CreateTopic(ctx, WebChatTopic{
		ID: topicID, ProjectID: proj.ID, Name: "batch-topic", CreatedBy: renamed1.ID, CreatedAt: now,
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

	mRenamed1 := seedMsg("user:"+renamed1.Email, renamed1.ID, "batch-sender-needle from r1", now.Add(1*time.Second))
	mRenamed2 := seedMsg("user:"+renamed2.Email, renamed2.ID, "batch-sender-needle from r2", now.Add(2*time.Second))
	mIDOnly := seedMsg("user:"+idOnly.ID, "", "batch-sender-needle from idonly", now.Add(3*time.Second))
	mDeleted := seedMsg("user:"+deletedUser.Email, deletedUser.ID, "batch-sender-needle from deleted", now.Add(4*time.Second))
	mEmpty := seedMsg("user:"+emptyUser.Email, emptyUser.ID, "batch-sender-needle from empty", now.Add(5*time.Second))
	mLegacy := seedMsg("user:"+legacyUser.Email, "", "batch-sender-needle from legacy", now.Add(6*time.Second))
	mAgent := seedMsg("agent:worker-1", tid("batch-agent-1"), "batch-sender-needle from agent", now.Add(7*time.Second))

	// Mutate users after messages were stored.
	renamed1.DisplayName = "Renamed One"
	require.NoError(t, s.UpdateUser(ctx, renamed1))
	renamed2.DisplayName = "Renamed Two"
	require.NoError(t, s.UpdateUser(ctx, renamed2))
	idOnly.DisplayName = "ID Only Renamed"
	require.NoError(t, s.UpdateUser(ctx, idOnly))
	require.NoError(t, s.DeleteUser(ctx, deletedUser.ID))
	emptyUser.DisplayName = ""
	require.NoError(t, s.UpdateUser(ctx, emptyUser))
	legacyUser.DisplayName = "Legacy Email Renamed"
	require.NoError(t, s.UpdateUser(ctx, legacyUser))

	fault.Arm()
	rec := doRequest(t, srv, http.MethodGet, "/api/v1/chat/search?q=batch-sender-needle&projectId="+proj.ID, nil)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())

	var resp chatSearchResponse
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &resp))
	require.Len(t, resp.Results, 7)

	byID := make(map[string]ChatSearchResult, len(resp.Results))
	for _, r := range resp.Results {
		byID[r.MessageID] = r
	}

	assert.Equal(t, "Renamed One", byID[mRenamed1].SenderName)
	assert.Equal(t, "Renamed Two", byID[mRenamed2].SenderName)
	assert.Equal(t, "ID Only Renamed", byID[mIDOnly].SenderName)
	assert.Equal(t, "user:"+deletedUser.Email, byID[mDeleted].SenderName)
	assert.Equal(t, "user:"+emptyUser.Email, byID[mEmpty].SenderName)
	assert.Equal(t, "Legacy Email Renamed", byID[mLegacy].SenderName)
	assert.Equal(t, "agent:worker-1", byID[mAgent].SenderName)

	assert.Equal(t, int32(1), getUsersByIDsCalls.Load(), "expected a single batched GetUsersByIDs call for all ID-backed and user:<id> senders")
	assert.Equal(t, int32(0), getUserCalls.Load(), "expected no per-sender GetUser calls")
	assert.Equal(t, int32(1), getUserByEmailCalls.Load(), "expected GetUserByEmail only for the single legacy empty-sender_id row")
}
