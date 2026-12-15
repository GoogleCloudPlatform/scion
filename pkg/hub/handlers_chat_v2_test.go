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
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/messages"
	"github.com/GoogleCloudPlatform/scion/pkg/messaging"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
)

// ---------------------------------------------------------------------------
// isDMParticipant tests
// ---------------------------------------------------------------------------

func TestIsDMParticipant(t *testing.T) {
	tests := []struct {
		key    string
		userID string
		want   bool
	}{
		{"dm:agent:a1:user:u1", "u1", true},
		{"dm:agent:a1:user:u1", "a1", false}, // agent slot — user principal must not match
		{"dm:agent:a1:user:u1", "u2", false},
		{"dm:user:u1:user:u2", "u1", true},
		{"dm:user:u1:user:u2", "u2", true},
		{"dm:user:u1:user:u2", "u3", false},
	}
	for _, tt := range tests {
		if got := isDMParticipant(tt.key, tt.userID); got != tt.want {
			t.Errorf("isDMParticipant(%q, %q) = %v, want %v", tt.key, tt.userID, got, tt.want)
		}
	}
}

// ---------------------------------------------------------------------------
// dmUserParticipants tests
// ---------------------------------------------------------------------------

// Typing events for human-to-human DMs have no project to publish on, so they
// fan out to each user participant's own subject. The agent side of an agent DM
// has no user subject and must be skipped.
func TestDMUserParticipants(t *testing.T) {
	tests := []struct {
		key  string
		want []string
	}{
		{"dm:user:u1:user:u2", []string{"u1", "u2"}},
		{"dm:agent:a1:user:u1", []string{"u1"}},
		{"dm:user:u1:user:u1", []string{"u1"}},
		{"dm:user:u1", nil},
		{"topic-uuid", nil},
	}
	for _, tt := range tests {
		got := dmUserParticipants(tt.key)
		if !slices.Equal(got, tt.want) {
			t.Errorf("dmUserParticipants(%q) = %v, want %v", tt.key, got, tt.want)
		}
	}
}

// ---------------------------------------------------------------------------
// resolveDMPeer tests
// ---------------------------------------------------------------------------

func TestResolveDMPeer(t *testing.T) {
	tests := []struct {
		key      string
		callerID string
		wantID   string
	}{
		{"dm:agent:a1:user:u1", "u1", "a1"},
		{"dm:agent:a1:user:u1", "a1", "u1"},
		{"dm:user:u1:user:u2", "u1", "u2"},
		{"dm:user:u1:user:u2", "u2", "u1"},
	}
	for _, tt := range tests {
		_, gotID := resolveDMPeer(tt.key, tt.callerID)
		if gotID != tt.wantID {
			t.Errorf("resolveDMPeer(%q, %q) peerID = %q, want %q", tt.key, tt.callerID, gotID, tt.wantID)
		}
	}
}

// ---------------------------------------------------------------------------
// TypeChat constant audit verification
// ---------------------------------------------------------------------------

func TestTypeChat_InValidTypes(t *testing.T) {
	// TypeChat must be accepted by ValidateType.
	if err := messages.ValidateType(messages.TypeChat); err != nil {
		t.Fatalf("ValidateType(%q) returned error: %v", messages.TypeChat, err)
	}
}

func TestTypeReply_InValidTypes(t *testing.T) {
	// TypeReply must be accepted by ValidateType.
	if err := messages.ValidateType(messages.TypeReply); err != nil {
		t.Fatalf("ValidateType(%q) returned error: %v", messages.TypeReply, err)
	}
}

// ---------------------------------------------------------------------------
// Store-level tests (extend wave-2 store tests)
// ---------------------------------------------------------------------------

func TestWave2_ReadState_SetAndGet(t *testing.T) {
	store, db := hubNewTestWebChatStoreV2(t)
	defer func() { _ = db.Close() }()

	ctx := context.Background()

	// Initially no read state.
	rs, err := store.GetReadState(ctx, "user-1", "topic-1")
	if err != nil {
		t.Fatalf("GetReadState: %v", err)
	}
	if rs != nil {
		t.Fatalf("expected nil read state, got %+v", rs)
	}

	// Set read state.
	if err := store.SetReadState(ctx, "user-1", "topic-1", "msg-5"); err != nil {
		t.Fatalf("SetReadState: %v", err)
	}

	rs, err = store.GetReadState(ctx, "user-1", "topic-1")
	if err != nil {
		t.Fatalf("GetReadState: %v", err)
	}
	if rs == nil {
		t.Fatal("expected non-nil read state")
	}
	if rs.LastReadMessageID != "msg-5" {
		t.Errorf("LastReadMessageID = %q, want %q", rs.LastReadMessageID, "msg-5")
	}

	// Advance watermark.
	if err := store.SetReadState(ctx, "user-1", "topic-1", "msg-10"); err != nil {
		t.Fatalf("SetReadState advance: %v", err)
	}
	rs, err = store.GetReadState(ctx, "user-1", "topic-1")
	if err != nil {
		t.Fatalf("GetReadState after advance: %v", err)
	}
	if rs.LastReadMessageID != "msg-10" {
		t.Errorf("after advance: LastReadMessageID = %q, want %q", rs.LastReadMessageID, "msg-10")
	}
}

func TestWave2_UserPrefs_DefaultsAndOverride(t *testing.T) {
	store, db := hubNewTestWebChatStoreV2(t)
	defer func() { _ = db.Close() }()

	ctx := context.Background()

	// Defaults.
	prefs, err := store.GetUserPrefs(ctx, "user-1")
	if err != nil {
		t.Fatalf("GetUserPrefs: %v", err)
	}
	if prefs == nil {
		t.Fatal("expected non-nil default prefs")
	}
	if prefs.SpaceSortMode != "activity" {
		t.Errorf("default SpaceSortMode = %q, want %q", prefs.SpaceSortMode, "activity")
	}
	if prefs.ThreadSortMode != "activity" {
		t.Errorf("default ThreadSortMode = %q, want %q", prefs.ThreadSortMode, "activity")
	}

	// Override.
	if err := store.SetUserPrefs(ctx, "user-1", WebChatUserPrefs{
		UserID:         "user-1",
		SpaceSortMode:  "alpha",
		SpaceOrder:     `["proj-2","proj-1"]`,
		ThreadSortMode: "alpha",
	}); err != nil {
		t.Fatalf("SetUserPrefs: %v", err)
	}

	prefs, err = store.GetUserPrefs(ctx, "user-1")
	if err != nil {
		t.Fatalf("GetUserPrefs after set: %v", err)
	}
	if prefs.SpaceSortMode != "alpha" {
		t.Errorf("SpaceSortMode = %q, want %q", prefs.SpaceSortMode, "alpha")
	}
	if prefs.SpaceOrder != `["proj-2","proj-1"]` {
		t.Errorf("SpaceOrder = %q, want %q", prefs.SpaceOrder, `["proj-2","proj-1"]`)
	}
}

func TestChatV2_DM_UpsertAndList(t *testing.T) {
	store, db := hubNewTestWebChatStoreV2(t)
	defer func() { _ = db.Close() }()

	ctx := context.Background()
	now := time.Now().UTC().Truncate(time.Second)

	// Upsert two sides of a DM.
	if err := store.UpsertDM(ctx, WebChatDM{
		ConversationKey: "dm:user:u1:user:u2",
		ParticipantID:   "u1",
		PeerID:          "u2",
		PeerKind:        "user",
		LastActivityAt:  now,
	}); err != nil {
		t.Fatalf("UpsertDM side 1: %v", err)
	}
	if err := store.UpsertDM(ctx, WebChatDM{
		ConversationKey: "dm:user:u1:user:u2",
		ParticipantID:   "u2",
		PeerID:          "u1",
		PeerKind:        "user",
		LastActivityAt:  now,
	}); err != nil {
		t.Fatalf("UpsertDM side 2: %v", err)
	}

	// List for u1.
	dms, err := store.ListDMs(ctx, "u1")
	if err != nil {
		t.Fatalf("ListDMs: %v", err)
	}
	if len(dms) != 1 {
		t.Fatalf("expected 1 DM, got %d", len(dms))
	}
	if dms[0].PeerID != "u2" {
		t.Errorf("DM peer = %q, want %q", dms[0].PeerID, "u2")
	}

	// List for u2.
	dms, err = store.ListDMs(ctx, "u2")
	if err != nil {
		t.Fatalf("ListDMs for u2: %v", err)
	}
	if len(dms) != 1 {
		t.Fatalf("expected 1 DM for u2, got %d", len(dms))
	}
	if dms[0].PeerID != "u1" {
		t.Errorf("DM peer = %q, want %q", dms[0].PeerID, "u1")
	}
}

func TestChatV2_TouchTopicActivity(t *testing.T) {
	store, db := hubNewTestWebChatStoreV2(t)
	defer func() { _ = db.Close() }()

	ctx := context.Background()

	// Create a topic first.
	if err := store.CreateTopic(ctx, WebChatTopic{
		ID:        "topic-1",
		ProjectID: "proj-1",
		Name:      "test",
		CreatedBy: "user-1",
		CreatedAt: time.Now().UTC(),
	}); err != nil {
		t.Fatalf("CreateTopic: %v", err)
	}

	// Touch with message ID.
	if err := store.TouchTopicActivity(ctx, "topic-1", "msg-1"); err != nil {
		t.Fatalf("TouchTopicActivity: %v", err)
	}

	topic, err := store.GetTopic(ctx, "topic-1")
	if err != nil {
		t.Fatalf("GetTopic: %v", err)
	}
	if topic.LastMessageID != "msg-1" {
		t.Errorf("LastMessageID = %q, want %q", topic.LastMessageID, "msg-1")
	}

	// Touch without message ID (empty string).
	if err := store.TouchTopicActivity(ctx, "topic-1", ""); err != nil {
		t.Fatalf("TouchTopicActivity (no msgID): %v", err)
	}
	topic, err = store.GetTopic(ctx, "topic-1")
	if err != nil {
		t.Fatalf("GetTopic after empty touch: %v", err)
	}
	// LastMessageID should not change.
	if topic.LastMessageID != "msg-1" {
		t.Errorf("LastMessageID changed after empty touch: got %q", topic.LastMessageID)
	}
}

func TestWave2_DeleteTopic_LastThreadGuard(t *testing.T) {
	store, db := hubNewTestWebChatStoreV2(t)
	defer func() { _ = db.Close() }()

	ctx := context.Background()

	// Create #general.
	generalID, _, err := store.EnsureGeneralTopic(ctx, "proj-1", "user-1")
	if err != nil {
		t.Fatalf("EnsureGeneralTopic: %v", err)
	}

	// Attempt to delete #general (the only thread) — should be rejected as last thread.
	err = store.DeleteTopic(ctx, generalID)
	if err == nil {
		t.Fatal("expected error when deleting last thread")
	}
	if !strings.Contains(err.Error(), "last thread") {
		t.Errorf("error should mention last thread, got: %v", err)
	}

	// Create a second topic — now #general can be deleted.
	if err := store.CreateTopic(ctx, WebChatTopic{
		ID:        "topic-2",
		ProjectID: "proj-1",
		Name:      "other",
		CreatedBy: "user-1",
		CreatedAt: time.Now().UTC(),
	}); err != nil {
		t.Fatalf("CreateTopic: %v", err)
	}
	if err := store.DeleteTopic(ctx, generalID); err != nil {
		t.Fatalf("DeleteTopic (general with sibling): %v", err)
	}

	// Verify #general is gone from listing but topic-2 remains.
	topics, err := store.ListTopics(ctx, "proj-1")
	if err != nil {
		t.Fatalf("ListTopics: %v", err)
	}
	if len(topics) != 1 {
		t.Fatalf("expected 1 topic, got %d", len(topics))
	}
	if topics[0].ID != "topic-2" {
		t.Errorf("expected topic-2, got %s", topics[0].ID)
	}
}

func TestWave2_TopicNameUniqueness(t *testing.T) {
	store, db := hubNewTestWebChatStoreV2(t)
	defer func() { _ = db.Close() }()

	ctx := context.Background()

	if err := store.CreateTopic(ctx, WebChatTopic{
		ID:        "topic-a",
		ProjectID: "proj-1",
		Name:      "design",
		CreatedBy: "user-1",
		CreatedAt: time.Now().UTC(),
	}); err != nil {
		t.Fatalf("CreateTopic: %v", err)
	}

	// Same name in same project should fail.
	err := store.CreateTopic(ctx, WebChatTopic{
		ID:        "topic-b",
		ProjectID: "proj-1",
		Name:      "design",
		CreatedBy: "user-1",
		CreatedAt: time.Now().UTC(),
	})
	if err == nil {
		t.Fatal("expected error for duplicate name in same project")
	}

	// Same name in different project should succeed.
	if err := store.CreateTopic(ctx, WebChatTopic{
		ID:        "topic-c",
		ProjectID: "proj-2",
		Name:      "design",
		CreatedBy: "user-1",
		CreatedAt: time.Now().UTC(),
	}); err != nil {
		t.Fatalf("same name in different project should succeed: %v", err)
	}
}

func TestWave2_TouchDMActivity(t *testing.T) {
	store, db := hubNewTestWebChatStoreV2(t)
	defer func() { _ = db.Close() }()

	ctx := context.Background()
	now := time.Now().UTC().Truncate(time.Second)

	// Create a DM.
	if err := store.UpsertDM(ctx, WebChatDM{
		ConversationKey: "dm:user:u1:user:u2",
		ParticipantID:   "u1",
		PeerID:          "u2",
		PeerKind:        "user",
		LastActivityAt:  now,
	}); err != nil {
		t.Fatalf("UpsertDM: %v", err)
	}
	if err := store.UpsertDM(ctx, WebChatDM{
		ConversationKey: "dm:user:u1:user:u2",
		ParticipantID:   "u2",
		PeerID:          "u1",
		PeerKind:        "user",
		LastActivityAt:  now,
	}); err != nil {
		t.Fatalf("UpsertDM: %v", err)
	}

	// Touch with message ID.
	if err := store.TouchDMActivity(ctx, "dm:user:u1:user:u2", "msg-1"); err != nil {
		t.Fatalf("TouchDMActivity: %v", err)
	}

	// Verify both sides updated.
	dms1, _ := store.ListDMs(ctx, "u1")
	if len(dms1) != 1 || dms1[0].LastMessageID != "msg-1" {
		t.Errorf("expected u1 DM LastMessageID = msg-1")
	}
	dms2, _ := store.ListDMs(ctx, "u2")
	if len(dms2) != 1 || dms2[0].LastMessageID != "msg-1" {
		t.Errorf("expected u2 DM LastMessageID = msg-1")
	}
}

func TestWave2_GetReadStates_Batch(t *testing.T) {
	store, db := hubNewTestWebChatStoreV2(t)
	defer func() { _ = db.Close() }()

	ctx := context.Background()

	// Set some read states.
	_ = store.SetReadState(ctx, "user-1", "topic-1", "msg-1")
	_ = store.SetReadState(ctx, "user-1", "topic-2", "msg-5")
	_ = store.SetReadState(ctx, "user-1", "topic-3", "msg-10")

	// Batch fetch.
	states, err := store.GetReadStates(ctx, "user-1", []string{"topic-1", "topic-2", "topic-3", "topic-4"})
	if err != nil {
		t.Fatalf("GetReadStates: %v", err)
	}
	if len(states) != 3 {
		t.Fatalf("expected 3 states, got %d", len(states))
	}

	stateMap := make(map[string]string)
	for _, rs := range states {
		stateMap[rs.ConversationKey] = rs.LastReadMessageID
	}
	if stateMap["topic-1"] != "msg-1" {
		t.Errorf("topic-1 read = %q, want %q", stateMap["topic-1"], "msg-1")
	}
	if stateMap["topic-2"] != "msg-5" {
		t.Errorf("topic-2 read = %q, want %q", stateMap["topic-2"], "msg-5")
	}
	if stateMap["topic-3"] != "msg-10" {
		t.Errorf("topic-3 read = %q, want %q", stateMap["topic-3"], "msg-10")
	}
}

// ---------------------------------------------------------------------------
// Integration tests using testServer (full HTTP stack)
// ---------------------------------------------------------------------------

func TestChatV2_Spaces_RequiresAuth(t *testing.T) {
	srv, _ := testServer(t)

	rec := doRequestNoAuth(t, srv, http.MethodGet, "/api/v1/chat/spaces", nil)
	if rec.Code != http.StatusUnauthorized {
		t.Errorf("expected 401 without auth, got %d", rec.Code)
	}
}

func TestChatV2_Spaces_ReturnsEmpty(t *testing.T) {
	srv, _ := testServer(t)

	// The dev user is authenticated but may not have projects yet.
	rec := doRequest(t, srv, http.MethodGet, "/api/v1/chat/spaces", nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d: %s", rec.Code, rec.Body.String())
	}

	var resp chatSpacesResponse
	if err := json.NewDecoder(rec.Body).Decode(&resp); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if resp.Spaces == nil {
		t.Error("spaces should be non-nil (empty array)")
	}
}

func TestChatV2_CreateThread_AndList(t *testing.T) {
	srv, s := testServer(t)
	ctx := context.Background()

	// Create a project.
	proj := &store.Project{ID: tid("chat-test"), Name: "chat-test", Slug: "chat-test", Created: time.Now(), Updated: time.Now()}
	if err := s.CreateProject(ctx, proj); err != nil {
		t.Fatalf("CreateProject: %v", err)
	}

	// Ensure WebChatStore is set up.
	db := openTestMemorySQLite(t, "sqlite")
	wcs := NewWebChatStore(db, "sqlite")
	if err := wcs.Init(); err != nil {
		t.Fatalf("Init: %v", err)
	}
	srv.SetWebChatStore(wcs)

	// Create a thread.
	body := map[string]string{"name": "design-review"}
	rec := doRequest(t, srv, http.MethodPost, "/api/v1/chat/spaces/"+proj.ID+"/threads", body)
	if rec.Code != http.StatusCreated {
		t.Fatalf("expected 201, got %d: %s", rec.Code, rec.Body.String())
	}

	var topic WebChatTopic
	if err := json.NewDecoder(rec.Body).Decode(&topic); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if topic.Name != "design-review" {
		t.Errorf("name = %q, want %q", topic.Name, "design-review")
	}
	if topic.ID == "" {
		t.Error("topic ID should be non-empty")
	}

	// List threads — should include our created thread.
	rec = doRequest(t, srv, http.MethodGet, "/api/v1/chat/spaces/"+proj.ID+"/threads", nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d: %s", rec.Code, rec.Body.String())
	}

	var listResp chatTopicListResponse
	if err := json.NewDecoder(rec.Body).Decode(&listResp); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if len(listResp.Threads) < 1 {
		t.Fatalf("expected at least 1 thread, got %d", len(listResp.Threads))
	}

	// Verify our created thread exists.
	var found bool
	for _, th := range listResp.Threads {
		if th.Name == "design-review" {
			found = true
		}
	}
	if !found {
		t.Error("expected design-review thread to be in the list")
	}
}

func TestChatV2_CreateThread_Validation(t *testing.T) {
	srv, s := testServer(t)
	ctx := context.Background()

	proj := &store.Project{ID: tid("val-test"), Name: "val-test", Slug: "val-test", Created: time.Now(), Updated: time.Now()}
	if err := s.CreateProject(ctx, proj); err != nil {
		t.Fatalf("CreateProject: %v", err)
	}

	db := openTestMemorySQLite(t, "sqlite")
	wcs := NewWebChatStore(db, "sqlite")
	if err := wcs.Init(); err != nil {
		t.Fatalf("Init: %v", err)
	}
	srv.SetWebChatStore(wcs)

	// Empty name.
	rec := doRequest(t, srv, http.MethodPost, "/api/v1/chat/spaces/"+proj.ID+"/threads", map[string]string{"name": ""})
	if rec.Code != http.StatusBadRequest {
		t.Errorf("empty name: expected 400, got %d", rec.Code)
	}

	// Name too long.
	longName := strings.Repeat("a", 101)
	rec = doRequest(t, srv, http.MethodPost, "/api/v1/chat/spaces/"+proj.ID+"/threads", map[string]string{"name": longName})
	if rec.Code != http.StatusBadRequest {
		t.Errorf("long name: expected 400, got %d", rec.Code)
	}
}

// TestChatV2_CreateThread_DuplicateNameCaseInsensitive_Returns400 is N3
// (chat-thread-bridge review round 2): pins the narrowed isTopicNameConflict
// matcher against the real SQLite driver on the create-thread path. Before
// the narrowing this depended only on a unit-level string test
// (TestIsTopicNameConflict); this exercises the actual CreateTopic ->
// isTopicNameConflict -> ValidationError round trip. A name differing only
// in case from an existing thread in the same space must still 400, not 500.
func TestChatV2_CreateThread_DuplicateNameCaseInsensitive_Returns400(t *testing.T) {
	srv, s := testServer(t)
	ctx := context.Background()

	proj := &store.Project{ID: tid("dup-name-test"), Name: "dup-name-test", Slug: "dup-name-test", Created: time.Now(), Updated: time.Now()}
	if err := s.CreateProject(ctx, proj); err != nil {
		t.Fatalf("CreateProject: %v", err)
	}

	db := openTestMemorySQLite(t, "sqlite")
	wcs := NewWebChatStore(db, "sqlite")
	if err := wcs.Init(); err != nil {
		t.Fatalf("Init: %v", err)
	}
	srv.SetWebChatStore(wcs)

	rec := doRequest(t, srv, http.MethodPost, "/api/v1/chat/spaces/"+proj.ID+"/threads", map[string]string{"name": "Design Review"})
	if rec.Code != http.StatusCreated {
		t.Fatalf("first create: expected 201, got %d: %s", rec.Code, rec.Body.String())
	}

	// Same name, differing only in case — idx_webchat_topic_project_name is
	// case-insensitive (COLLATE NOCASE).
	rec = doRequest(t, srv, http.MethodPost, "/api/v1/chat/spaces/"+proj.ID+"/threads", map[string]string{"name": "design review"})
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("duplicate (case-insensitive) create: expected 400, got %d: %s", rec.Code, rec.Body.String())
	}
}

func TestChatV2_PatchThread(t *testing.T) {
	srv, s := testServer(t)
	ctx := context.Background()

	proj := &store.Project{ID: tid("patch-test"), Name: "patch-test", Slug: "patch-test", Created: time.Now(), Updated: time.Now()}
	if err := s.CreateProject(ctx, proj); err != nil {
		t.Fatalf("CreateProject: %v", err)
	}

	db := openTestMemorySQLite(t, "sqlite")
	wcs := NewWebChatStore(db, "sqlite")
	if err := wcs.Init(); err != nil {
		t.Fatalf("Init: %v", err)
	}
	srv.SetWebChatStore(wcs)

	// Create a topic.
	if err := wcs.CreateTopic(ctx, WebChatTopic{
		ID:        "topic-patch",
		ProjectID: proj.ID,
		Name:      "old-name",
		CreatedBy: "dev",
		CreatedAt: time.Now().UTC(),
	}); err != nil {
		t.Fatalf("CreateTopic: %v", err)
	}

	// Rename.
	newName := "new-name"
	rec := doRequest(t, srv, http.MethodPatch, "/api/v1/chat/topics/topic-patch", map[string]*string{"name": &newName})
	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d: %s", rec.Code, rec.Body.String())
	}

	var updated WebChatTopic
	if err := json.NewDecoder(rec.Body).Decode(&updated); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if updated.Name != "new-name" {
		t.Errorf("name = %q, want %q", updated.Name, "new-name")
	}
}

// TestChatV2_PatchThread_RenameToExistingName_Returns400 is the rename half
// of N3 (chat-thread-bridge review round 2): pins the narrowed
// isTopicNameConflict matcher against the real SQLite driver on the
// UpdateTopic path. Renaming a topic to a name already taken by another
// topic in the same space must 400, not 500.
func TestChatV2_PatchThread_RenameToExistingName_Returns400(t *testing.T) {
	srv, s := testServer(t)
	ctx := context.Background()

	proj := &store.Project{ID: tid("rename-conflict-test"), Name: "rename-conflict-test", Slug: "rename-conflict-test", Created: time.Now(), Updated: time.Now()}
	if err := s.CreateProject(ctx, proj); err != nil {
		t.Fatalf("CreateProject: %v", err)
	}

	db := openTestMemorySQLite(t, "sqlite")
	wcs := NewWebChatStore(db, "sqlite")
	if err := wcs.Init(); err != nil {
		t.Fatalf("Init: %v", err)
	}
	srv.SetWebChatStore(wcs)

	if err := wcs.CreateTopic(ctx, WebChatTopic{
		ID:        "topic-existing",
		ProjectID: proj.ID,
		Name:      "taken-name",
		CreatedBy: "dev",
		CreatedAt: time.Now().UTC(),
	}); err != nil {
		t.Fatalf("CreateTopic (existing): %v", err)
	}
	if err := wcs.CreateTopic(ctx, WebChatTopic{
		ID:        "topic-to-rename",
		ProjectID: proj.ID,
		Name:      "original-name",
		CreatedBy: "dev",
		CreatedAt: time.Now().UTC(),
	}); err != nil {
		t.Fatalf("CreateTopic (to rename): %v", err)
	}

	newName := "taken-name"
	rec := doRequest(t, srv, http.MethodPatch, "/api/v1/chat/topics/topic-to-rename", map[string]*string{"name": &newName})
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("rename into existing name: expected 400, got %d: %s", rec.Code, rec.Body.String())
	}
}

func TestChatV2_PatchThread_GeneralRenameAllowed(t *testing.T) {
	srv, s := testServer(t)
	ctx := context.Background()

	proj := &store.Project{ID: tid("gen-guard"), Name: "gen-guard", Slug: "gen-guard", Created: time.Now(), Updated: time.Now()}
	if err := s.CreateProject(ctx, proj); err != nil {
		t.Fatalf("CreateProject: %v", err)
	}

	db := openTestMemorySQLite(t, "sqlite")
	wcs := NewWebChatStore(db, "sqlite")
	if err := wcs.Init(); err != nil {
		t.Fatalf("Init: %v", err)
	}
	srv.SetWebChatStore(wcs)

	genID, _, err := wcs.EnsureGeneralTopic(ctx, proj.ID, "dev")
	if err != nil {
		t.Fatalf("EnsureGeneralTopic: %v", err)
	}

	// Renaming #general should now succeed.
	newName := "not-general"
	rec := doRequest(t, srv, http.MethodPatch, "/api/v1/chat/topics/"+genID, map[string]*string{"name": &newName})
	if rec.Code != http.StatusOK {
		t.Errorf("rename #general: expected 200, got %d: %s", rec.Code, rec.Body.String())
	}
}

func TestChatV2_DeleteThread(t *testing.T) {
	srv, s := testServer(t)
	ctx := context.Background()

	proj := &store.Project{ID: tid("del-test"), Name: "del-test", Slug: "del-test", Created: time.Now(), Updated: time.Now()}
	if err := s.CreateProject(ctx, proj); err != nil {
		t.Fatalf("CreateProject: %v", err)
	}

	db := openTestMemorySQLite(t, "sqlite")
	wcs := NewWebChatStore(db, "sqlite")
	if err := wcs.Init(); err != nil {
		t.Fatalf("Init: %v", err)
	}
	srv.SetWebChatStore(wcs)

	// Create two topics so deleting one doesn't hit the last-thread guard.
	if err := wcs.CreateTopic(ctx, WebChatTopic{
		ID:        "topic-keep",
		ProjectID: proj.ID,
		Name:      "keeper",
		CreatedBy: "dev",
		CreatedAt: time.Now().UTC(),
	}); err != nil {
		t.Fatalf("CreateTopic (keeper): %v", err)
	}
	if err := wcs.CreateTopic(ctx, WebChatTopic{
		ID:        "topic-del",
		ProjectID: proj.ID,
		Name:      "to-delete",
		CreatedBy: "dev",
		CreatedAt: time.Now().UTC(),
	}); err != nil {
		t.Fatalf("CreateTopic: %v", err)
	}

	rec := doRequest(t, srv, http.MethodDelete, "/api/v1/chat/topics/topic-del", nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d: %s", rec.Code, rec.Body.String())
	}

	// Verify soft-deleted — not in list.
	topics, _ := wcs.ListTopics(ctx, proj.ID)
	for _, tp := range topics {
		if tp.ID == "topic-del" {
			t.Error("deleted topic should not appear in ListTopics")
		}
	}
}

func TestChatV2_DeleteThread_LastThreadGuard(t *testing.T) {
	srv, s := testServer(t)
	ctx := context.Background()

	proj := &store.Project{ID: tid("del-gen"), Name: "del-gen", Slug: "del-gen", Created: time.Now(), Updated: time.Now()}
	if err := s.CreateProject(ctx, proj); err != nil {
		t.Fatalf("CreateProject: %v", err)
	}

	db := openTestMemorySQLite(t, "sqlite")
	wcs := NewWebChatStore(db, "sqlite")
	if err := wcs.Init(); err != nil {
		t.Fatalf("Init: %v", err)
	}
	srv.SetWebChatStore(wcs)

	// Create the only thread — deleting it should be rejected.
	genID, _, _ := wcs.EnsureGeneralTopic(ctx, proj.ID, "dev")
	rec := doRequest(t, srv, http.MethodDelete, "/api/v1/chat/topics/"+genID, nil)
	if rec.Code != http.StatusBadRequest {
		t.Errorf("delete last thread: expected 400, got %d: %s", rec.Code, rec.Body.String())
	}
}

func TestChatV2_ConversationRead(t *testing.T) {
	srv, s := testServer(t)
	ctx := context.Background()

	proj := &store.Project{ID: tid("read-test"), Name: "read-test", Slug: "read-test", Created: time.Now(), Updated: time.Now()}
	if err := s.CreateProject(ctx, proj); err != nil {
		t.Fatalf("CreateProject: %v", err)
	}

	db := openTestMemorySQLite(t, "sqlite")
	wcs := NewWebChatStore(db, "sqlite")
	if err := wcs.Init(); err != nil {
		t.Fatalf("Init: %v", err)
	}
	srv.SetWebChatStore(wcs)

	if err := wcs.CreateTopic(ctx, WebChatTopic{
		ID:        "topic-read",
		ProjectID: proj.ID,
		Name:      "readable",
		CreatedBy: "dev",
		CreatedAt: time.Now().UTC(),
	}); err != nil {
		t.Fatalf("CreateTopic: %v", err)
	}
	setTopicConversationID(t, db, s, "topic-read", proj.ID)
	convID := topicConversationID(t, wcs, "topic-read")

	// The watermark must name a real, persisted message — "msg-42" would
	// now be rejected as not found.
	msg := &store.Message{ID: tid("read-msg"), ProjectID: proj.ID, Sender: "user:dev", SenderID: DevUserID,
		Recipient: "thread:topic-read", Msg: "hi", Type: messages.TypeChat, Channel: "web", ConversationID: convID, CreatedAt: time.Now().UTC()}
	if err := s.CreateMessage(ctx, msg); err != nil {
		t.Fatalf("CreateMessage: %v", err)
	}

	rec := doRequest(t, srv, http.MethodPost, "/api/v1/chat/conversations/topic-read/read",
		map[string]string{"messageId": msg.ID})
	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d: %s", rec.Code, rec.Body.String())
	}
}

// ---------------------------------------------------------------------------
// handleConversationRead: watermark validation
// ---------------------------------------------------------------------------

// TestChatV2_ConversationRead_RejectsUnknownMessageID: a client that POSTs
// an optimistic send's temporary idempotency-key ID (never persisted) as the
// read watermark must be rejected, not silently accepted as if it were a
// real message. Also covers a malformed (non-UUID) ID, which takes the same
// store.ErrNotFound path via entadapter.parseGetID.
func TestChatV2_ConversationRead_RejectsUnknownMessageID(t *testing.T) {
	srv, _, wcs, proj, _ := setupSendTest(t)
	ctx := context.Background()

	if err := wcs.CreateTopic(ctx, WebChatTopic{
		ID: "topic-reject", ProjectID: proj.ID, Name: "reject", CreatedBy: "dev", CreatedAt: time.Now().UTC(),
	}); err != nil {
		t.Fatalf("CreateTopic: %v", err)
	}

	// Same shape as chat-thread.ts's optimistic-send idempotency key
	// (crypto.randomUUID()) — a well-formed UUID that was never persisted.
	optimisticTempID := tid("never-persisted-optimistic-id")
	rec := doRequest(t, srv, http.MethodPost, "/api/v1/chat/conversations/topic-reject/read",
		map[string]string{"messageId": optimisticTempID})
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 for an unpersisted message ID, got %d: %s", rec.Code, rec.Body.String())
	}

	rs, err := wcs.GetReadState(ctx, DevUserID, "topic-reject")
	if err != nil {
		t.Fatalf("GetReadState: %v", err)
	}
	if rs != nil && rs.LastReadMessageID != "" {
		t.Errorf("read state should not have been written for a rejected ID, got %+v", rs)
	}

	// A malformed (non-UUID) ID must also be rejected as 400, not 500:
	// entadapter.parseGetID returns store.ErrNotFound for anything that
	// doesn't parse as a UUID, which the handler treats the same as a
	// genuinely missing message.
	rec = doRequest(t, srv, http.MethodPost, "/api/v1/chat/conversations/topic-reject/read",
		map[string]string{"messageId": "not-a-uuid"})
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 for a malformed (non-UUID) message ID, got %d: %s", rec.Code, rec.Body.String())
	}

	rs, err = wcs.GetReadState(ctx, DevUserID, "topic-reject")
	if err != nil {
		t.Fatalf("GetReadState: %v", err)
	}
	if rs != nil && rs.LastReadMessageID != "" {
		t.Errorf("read state should not have been written for a malformed ID, got %+v", rs)
	}
}

// TestChatV2_ConversationRead_AllowsMismatchedThreadIDWithRealConversationID:
// a real, persisted message of the topic's conversation whose ThreadID
// doesn't match `key` (e.g. an agent API call with an explicit
// conversation_id and an unrelated/absent thread_id) must still be usable
// as a read watermark — rejecting it would make the guard stricter than
// handleConversationHistory's ConversationID-based filter. A message of
// another conversation is refused.
func TestChatV2_ConversationRead_AllowsMismatchedThreadIDWithRealConversationID(t *testing.T) {
	srv, s, wcs, proj, db := setupSendTest(t)
	ctx := context.Background()

	if err := wcs.CreateTopic(ctx, WebChatTopic{
		ID: "topic-a", ProjectID: proj.ID, Name: "topic-a", CreatedBy: "dev", CreatedAt: time.Now().UTC(),
	}); err != nil {
		t.Fatalf("CreateTopic: %v", err)
	}
	setTopicConversationID(t, db, s, "topic-a", proj.ID)
	convID, err := wcs.GetTopicConversationID(ctx, "topic-a")
	if err != nil || convID == "" {
		t.Fatalf("GetTopicConversationID: %q %v", convID, err)
	}

	foreign := &store.Message{ID: tid("mismatched-thread-other-conv"), ProjectID: proj.ID, Sender: "user:dev", SenderID: DevUserID,
		Recipient: "thread:topic-a", Msg: "hi", Type: messages.TypeChat, Channel: "web",
		ConversationID: tid("conv-elsewhere"), CreatedAt: time.Now().UTC()}
	if err := s.CreateMessage(ctx, foreign); err != nil {
		t.Fatalf("CreateMessage: %v", err)
	}
	if rec := doRequest(t, srv, http.MethodPost, "/api/v1/chat/conversations/topic-a/read",
		map[string]string{"messageId": foreign.ID}); rec.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 for a message of another conversation, got %d: %s", rec.Code, rec.Body.String())
	}

	msg := &store.Message{ID: tid("mismatched-thread-real-conv"), ProjectID: proj.ID, Sender: "user:dev", SenderID: DevUserID,
		Recipient: "thread:topic-a", Msg: "hi", Type: messages.TypeChat, Channel: "web",
		ConversationID: convID, CreatedAt: time.Now().UTC()}
	if err := s.CreateMessage(ctx, msg); err != nil {
		t.Fatalf("CreateMessage: %v", err)
	}

	rec := doRequest(t, srv, http.MethodPost, "/api/v1/chat/conversations/topic-a/read",
		map[string]string{"messageId": msg.ID})
	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200 for a real message with a mismatched ThreadID, got %d: %s", rec.Code, rec.Body.String())
	}

	rs, err := wcs.GetReadState(ctx, DevUserID, "topic-a")
	if err != nil {
		t.Fatalf("GetReadState: %v", err)
	}
	if rs == nil || rs.LastReadMessageID != msg.ID {
		t.Errorf("watermark not advanced: got %+v, want LastReadMessageID = %q", rs, msg.ID)
	}
}

// TestChatV2_ConversationRead_EnvelopeOnlyReplyAllowed: native agent replies
// can persist with ThreadID == "" and only ConversationID set (see
// TestChatDMs_UnreadMatchesNativeHistory's "envelope" mode). The guard must
// accept such a message of the topic's conversation as a read watermark.
func TestChatV2_ConversationRead_EnvelopeOnlyReplyAllowed(t *testing.T) {
	srv, s, wcs, proj, db := setupSendTest(t)
	ctx := context.Background()

	if err := wcs.CreateTopic(ctx, WebChatTopic{
		ID: "topic-envelope", ProjectID: proj.ID, Name: "envelope", CreatedBy: "dev", CreatedAt: time.Now().UTC(),
	}); err != nil {
		t.Fatalf("CreateTopic: %v", err)
	}
	setTopicConversationID(t, db, s, "topic-envelope", proj.ID)
	convID, err := wcs.GetTopicConversationID(ctx, "topic-envelope")
	if err != nil || convID == "" {
		t.Fatalf("GetTopicConversationID: %q %v", convID, err)
	}

	envelopeMsg := &store.Message{ID: tid("envelope-reply"), ProjectID: proj.ID, Sender: "agent:bot", SenderID: tid("bot"),
		Recipient: "user:dev@localhost", RecipientID: DevUserID,
		Msg: "reply", Type: messages.TypeChat, Channel: "web", ConversationID: convID,
		CreatedAt: time.Now().UTC()}
	if err := s.CreateMessage(ctx, envelopeMsg); err != nil {
		t.Fatalf("CreateMessage: %v", err)
	}

	rec := doRequest(t, srv, http.MethodPost, "/api/v1/chat/conversations/topic-envelope/read",
		map[string]string{"messageId": envelopeMsg.ID})
	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200 for an envelope-only reply (empty ThreadID), got %d: %s", rec.Code, rec.Body.String())
	}
}

// TestChatV2_ConversationRead_Monotonic: a stale /read POST for an older
// message must not roll the watermark backward once a newer one has already
// been recorded (e.g. by autoAdvanceSenderReadState on send, or a later
// user-triggered advance).
func TestChatV2_ConversationRead_Monotonic(t *testing.T) {
	srv, s, wcs, proj, db := setupSendTest(t)
	ctx := context.Background()

	if err := wcs.CreateTopic(ctx, WebChatTopic{
		ID: "topic-mono", ProjectID: proj.ID, Name: "mono", CreatedBy: "dev", CreatedAt: time.Now().UTC(),
	}); err != nil {
		t.Fatalf("CreateTopic: %v", err)
	}
	setTopicConversationID(t, db, s, "topic-mono", proj.ID)
	convID := topicConversationID(t, wcs, "topic-mono")

	base := time.Now().UTC().Add(-time.Minute)
	older := &store.Message{ID: tid("mono-older"), ProjectID: proj.ID, Sender: "user:dev", SenderID: DevUserID,
		Recipient: "thread:topic-mono", Msg: "first", Type: messages.TypeChat, Channel: "web", ConversationID: convID, CreatedAt: base}
	newer := &store.Message{ID: tid("mono-newer"), ProjectID: proj.ID, Sender: "user:dev", SenderID: DevUserID,
		Recipient: "thread:topic-mono", Msg: "second", Type: messages.TypeChat, Channel: "web", ConversationID: convID, CreatedAt: base.Add(time.Second)}
	if err := s.CreateMessage(ctx, older); err != nil {
		t.Fatalf("CreateMessage(older): %v", err)
	}
	if err := s.CreateMessage(ctx, newer); err != nil {
		t.Fatalf("CreateMessage(newer): %v", err)
	}

	// Advance straight to the newer message first (simulates
	// autoAdvanceSenderReadState already having run on send).
	rec := doRequest(t, srv, http.MethodPost, "/api/v1/chat/conversations/topic-mono/read",
		map[string]string{"messageId": newer.ID})
	if rec.Code != http.StatusOK {
		t.Fatalf("advance to newer: expected 200, got %d: %s", rec.Code, rec.Body.String())
	}

	// A stale POST for the older message — e.g. an in-flight request from
	// before the send — must be a no-op, not a rollback.
	rec = doRequest(t, srv, http.MethodPost, "/api/v1/chat/conversations/topic-mono/read",
		map[string]string{"messageId": older.ID})
	if rec.Code != http.StatusOK {
		t.Fatalf("stale advance to older: expected 200 (ignored, not an error), got %d: %s", rec.Code, rec.Body.String())
	}

	rs, err := wcs.GetReadState(ctx, DevUserID, "topic-mono")
	if err != nil {
		t.Fatalf("GetReadState: %v", err)
	}
	if rs == nil || rs.LastReadMessageID != newer.ID {
		t.Errorf("watermark rolled back: got %+v, want LastReadMessageID = %q", rs, newer.ID)
	}
}

// TestChatV2_ConversationRead_MonotonicTieBreaksByID: two messages with an
// identical CreatedAt must resolve the tie the same way ListMessages does
// (ByCreated, ByID, entadapter/message_store.go) — the higher-ID row, which
// sorts later in the history listing, counts as newer, and the lower-ID row
// never counts as newer than it once it is the watermark.
func TestChatV2_ConversationRead_MonotonicTieBreaksByID(t *testing.T) {
	srv, s, wcs, proj, db := setupSendTest(t)
	ctx := context.Background()

	if err := wcs.CreateTopic(ctx, WebChatTopic{
		ID: "topic-tie", ProjectID: proj.ID, Name: "tie", CreatedBy: "dev", CreatedAt: time.Now().UTC(),
	}); err != nil {
		t.Fatalf("CreateTopic: %v", err)
	}
	setTopicConversationID(t, db, s, "topic-tie", proj.ID)
	convID := topicConversationID(t, wcs, "topic-tie")

	tied := time.Now().UTC()
	a := &store.Message{ID: tid("tie-msg-a"), ProjectID: proj.ID, Sender: "user:dev", SenderID: DevUserID,
		Recipient: "thread:topic-tie", Msg: "a", Type: messages.TypeChat, Channel: "web", ConversationID: convID, CreatedAt: tied}
	b := &store.Message{ID: tid("tie-msg-b"), ProjectID: proj.ID, Sender: "user:dev", SenderID: DevUserID,
		Recipient: "thread:topic-tie", Msg: "b", Type: messages.TypeChat, Channel: "web", ConversationID: convID, CreatedAt: tied}
	if err := s.CreateMessage(ctx, a); err != nil {
		t.Fatalf("CreateMessage(a): %v", err)
	}
	if err := s.CreateMessage(ctx, b); err != nil {
		t.Fatalf("CreateMessage(b): %v", err)
	}

	// Determine which of the two sorts later (higher ID) without assuming
	// tid()'s output order — the test must hold regardless.
	lo, hi := a, b
	if lo.ID > hi.ID {
		lo, hi = b, a
	}
	if lo.ID >= hi.ID {
		t.Fatalf("test fixture invariant broken: lo.ID (%q) must be < hi.ID (%q)", lo.ID, hi.ID)
	}

	// Advance to the lower-ID row first.
	rec := doRequest(t, srv, http.MethodPost, "/api/v1/chat/conversations/topic-tie/read",
		map[string]string{"messageId": lo.ID})
	if rec.Code != http.StatusOK {
		t.Fatalf("advance to lo: expected 200, got %d: %s", rec.Code, rec.Body.String())
	}

	// A same-timestamp POST for the higher-ID row — the one that sorts later
	// in the history listing — must be accepted as newer via the ID
	// tie-break, not skipped as "not strictly After": neither timestamp is
	// After the other.
	rec = doRequest(t, srv, http.MethodPost, "/api/v1/chat/conversations/topic-tie/read",
		map[string]string{"messageId": hi.ID})
	if rec.Code != http.StatusOK {
		t.Fatalf("advance to hi (tie-break): expected 200, got %d: %s", rec.Code, rec.Body.String())
	}

	rs, err := wcs.GetReadState(ctx, DevUserID, "topic-tie")
	if err != nil {
		t.Fatalf("GetReadState: %v", err)
	}
	if rs == nil || rs.LastReadMessageID != hi.ID {
		t.Errorf("tie-break resolved wrong way: got %+v, want LastReadMessageID = %q (the higher ID)", rs, hi.ID)
	}

	// The reverse direction must also hold: a same-timestamp POST for the
	// lower-ID row, now that hi is the watermark, must be a no-op, not a
	// second "tie counts as newer" win. Without the ID comparison (treating
	// every tie as newer), this POST would incorrectly roll the watermark
	// back to lo.
	rec = doRequest(t, srv, http.MethodPost, "/api/v1/chat/conversations/topic-tie/read",
		map[string]string{"messageId": lo.ID})
	if rec.Code != http.StatusOK {
		t.Fatalf("re-advance to lo (stale tie): expected 200 (ignored, not an error), got %d: %s", rec.Code, rec.Body.String())
	}

	rs, err = wcs.GetReadState(ctx, DevUserID, "topic-tie")
	if err != nil {
		t.Fatalf("GetReadState: %v", err)
	}
	if rs == nil || rs.LastReadMessageID != hi.ID {
		t.Errorf("tie-break rolled back: got %+v, want LastReadMessageID to remain %q (the higher ID)", rs, hi.ID)
	}
}

// getMessageErrStore wraps a store.Store and forces GetMessage to return a
// caller-supplied error for one specific ID (any other ID falls through to
// the real store). Used to distinguish "message not found" from "the store
// itself failed" in handleConversationRead.
type getMessageErrStore struct {
	store.Store
	failID string
	err    error
}

func (f *getMessageErrStore) GetMessage(ctx context.Context, id string) (*store.Message, error) {
	if id == f.failID {
		return nil, f.err
	}
	return f.Store.GetMessage(ctx, id)
}

// TestChatV2_ConversationRead_StoreErrorReturns500: a genuine store failure
// (e.g. a dropped DB connection) while looking up the watermark candidate
// must surface as 500, not be folded into the 400 "unknown message" path
// used for a not-found/malformed ID.
func TestChatV2_ConversationRead_StoreErrorReturns500(t *testing.T) {
	srv, s, wcs, proj, _ := setupSendTest(t)
	ctx := context.Background()

	if err := wcs.CreateTopic(ctx, WebChatTopic{
		ID: "topic-store-err", ProjectID: proj.ID, Name: "store-err", CreatedBy: "dev", CreatedAt: time.Now().UTC(),
	}); err != nil {
		t.Fatalf("CreateTopic: %v", err)
	}

	failID := tid("store-err-msg")
	srv.store = &getMessageErrStore{Store: s, failID: failID, err: errors.New("connection reset by peer")}

	rec := doRequest(t, srv, http.MethodPost, "/api/v1/chat/conversations/topic-store-err/read",
		map[string]string{"messageId": failID})
	if rec.Code != http.StatusInternalServerError {
		t.Fatalf("expected 500 for a genuine store error (not not-found), got %d: %s", rec.Code, rec.Body.String())
	}

	rs, err := wcs.GetReadState(ctx, DevUserID, "topic-store-err")
	if err != nil {
		t.Fatalf("GetReadState: %v", err)
	}
	if rs != nil && rs.LastReadMessageID != "" {
		t.Errorf("read state should not have been written after a store error, got %+v", rs)
	}
}

// TestChatV2_ConversationRead_NoOpSkipsLookupWhenAlreadyCurrent: re-posting
// the conversation's current watermark must short-circuit before any message
// lookup or write — proven here by swapping in a store whose GetMessage
// always errors for that ID after the watermark is already set.
func TestChatV2_ConversationRead_NoOpSkipsLookupWhenAlreadyCurrent(t *testing.T) {
	srv, s, wcs, proj, db := setupSendTest(t)
	ctx := context.Background()

	if err := wcs.CreateTopic(ctx, WebChatTopic{
		ID: "topic-noop", ProjectID: proj.ID, Name: "noop", CreatedBy: "dev", CreatedAt: time.Now().UTC(),
	}); err != nil {
		t.Fatalf("CreateTopic: %v", err)
	}
	setTopicConversationID(t, db, s, "topic-noop", proj.ID)
	convID := topicConversationID(t, wcs, "topic-noop")

	msg := &store.Message{ID: tid("noop-msg"), ProjectID: proj.ID, Sender: "user:dev", SenderID: DevUserID,
		Recipient: "thread:topic-noop", Msg: "hi", Type: messages.TypeChat, Channel: "web", ConversationID: convID, CreatedAt: time.Now().UTC()}
	if err := s.CreateMessage(ctx, msg); err != nil {
		t.Fatalf("CreateMessage: %v", err)
	}

	// Establish the watermark first — this call legitimately hits GetMessage.
	rec := doRequest(t, srv, http.MethodPost, "/api/v1/chat/conversations/topic-noop/read",
		map[string]string{"messageId": msg.ID})
	if rec.Code != http.StatusOK {
		t.Fatalf("initial advance: expected 200, got %d: %s", rec.Code, rec.Body.String())
	}

	// Any further GetMessage call for this ID now fails loudly, so a 200
	// here can only mean the fast path skipped the lookup entirely.
	srv.store = &getMessageErrStore{Store: s, failID: msg.ID, err: errors.New("GetMessage should not have been called")}

	rec = doRequest(t, srv, http.MethodPost, "/api/v1/chat/conversations/topic-noop/read",
		map[string]string{"messageId": msg.ID})
	if rec.Code != http.StatusOK {
		t.Fatalf("re-posting the current watermark: expected 200 (fast-path no-op), got %d: %s", rec.Code, rec.Body.String())
	}
}

func TestChatV2_DMs_Empty(t *testing.T) {
	srv, _ := testServer(t)

	db := openTestMemorySQLite(t, "sqlite")
	wcs := NewWebChatStore(db, "sqlite")
	if err := wcs.Init(); err != nil {
		t.Fatalf("Init: %v", err)
	}
	srv.SetWebChatStore(wcs)

	rec := doRequest(t, srv, http.MethodGet, "/api/v1/chat/dms", nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d: %s", rec.Code, rec.Body.String())
	}

	var resp chatDMListResponse
	if err := json.NewDecoder(rec.Body).Decode(&resp); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if resp.DMs == nil {
		t.Error("DMs should be non-nil (empty array)")
	}
}

func TestChatV2_UserPrefs_GetDefault(t *testing.T) {
	srv, _ := testServer(t)

	db := openTestMemorySQLite(t, "sqlite")
	wcs := NewWebChatStore(db, "sqlite")
	if err := wcs.Init(); err != nil {
		t.Fatalf("Init: %v", err)
	}
	srv.SetWebChatStore(wcs)

	rec := doRequest(t, srv, http.MethodGet, "/api/v1/chat/user-prefs", nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d: %s", rec.Code, rec.Body.String())
	}

	var prefs WebChatUserPrefs
	if err := json.NewDecoder(rec.Body).Decode(&prefs); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if prefs.SpaceSortMode != "activity" {
		t.Errorf("default SpaceSortMode = %q, want %q", prefs.SpaceSortMode, "activity")
	}
}

func TestChatV2_UserPrefs_PutAndGet(t *testing.T) {
	srv, _ := testServer(t)

	db := openTestMemorySQLite(t, "sqlite")
	wcs := NewWebChatStore(db, "sqlite")
	if err := wcs.Init(); err != nil {
		t.Fatalf("Init: %v", err)
	}
	srv.SetWebChatStore(wcs)

	// PUT.
	rec := doRequest(t, srv, http.MethodPut, "/api/v1/chat/user-prefs", map[string]string{
		"spaceSortMode":  "alpha",
		"threadSortMode": "alpha",
	})
	if rec.Code != http.StatusOK {
		t.Fatalf("PUT expected 200, got %d: %s", rec.Code, rec.Body.String())
	}

	// GET.
	rec = doRequest(t, srv, http.MethodGet, "/api/v1/chat/user-prefs", nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("GET expected 200, got %d: %s", rec.Code, rec.Body.String())
	}

	var prefs WebChatUserPrefs
	if err := json.NewDecoder(rec.Body).Decode(&prefs); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if prefs.SpaceSortMode != "alpha" {
		t.Errorf("SpaceSortMode = %q, want %q", prefs.SpaceSortMode, "alpha")
	}
}

func TestChatV2_Presence_Stub(t *testing.T) {
	srv, _ := testServer(t)

	rec := doRequest(t, srv, http.MethodPost, "/api/v1/chat/presence", nil)
	if rec.Code != http.StatusOK {
		t.Errorf("expected 200, got %d", rec.Code)
	}
}

func TestChatV2_Search_Stub(t *testing.T) {
	srv, _ := testServer(t)

	rec := doRequest(t, srv, http.MethodGet, "/api/v1/chat/search?q=test", nil)
	if rec.Code != http.StatusOK {
		t.Errorf("expected 200, got %d", rec.Code)
	}
}

func TestChatV2_SpaceRead(t *testing.T) {
	srv, s := testServer(t)
	ctx := context.Background()

	proj := &store.Project{ID: tid("space-read"), Name: "space-read", Slug: "space-read", Created: time.Now(), Updated: time.Now()}
	if err := s.CreateProject(ctx, proj); err != nil {
		t.Fatalf("CreateProject: %v", err)
	}

	db := openTestMemorySQLite(t, "sqlite")
	wcs := NewWebChatStore(db, "sqlite")
	if err := wcs.Init(); err != nil {
		t.Fatalf("Init: %v", err)
	}
	srv.SetWebChatStore(wcs)

	// Create a topic with a message.
	if err := wcs.CreateTopic(ctx, WebChatTopic{
		ID:            "topic-sr",
		ProjectID:     proj.ID,
		Name:          "space-read-thread",
		CreatedBy:     "dev",
		CreatedAt:     time.Now().UTC(),
		LastMessageID: "msg-99",
	}); err != nil {
		t.Fatalf("CreateTopic: %v", err)
	}

	rec := doRequest(t, srv, http.MethodPost, "/api/v1/chat/spaces/"+proj.ID+"/read", nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d: %s", rec.Code, rec.Body.String())
	}
}

func TestChatV2_Members(t *testing.T) {
	srv, s := testServer(t)
	ctx := context.Background()

	proj := &store.Project{ID: tid("members-test"), Name: "members-test", Slug: "members-test", Created: time.Now(), Updated: time.Now()}
	if err := s.CreateProject(ctx, proj); err != nil {
		t.Fatalf("CreateProject: %v", err)
	}

	rec := doRequest(t, srv, http.MethodGet, "/api/v1/chat/spaces/"+proj.ID+"/members", nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d: %s", rec.Code, rec.Body.String())
	}

	var resp chatMembersResponse
	if err := json.NewDecoder(rec.Body).Decode(&resp); err != nil {
		t.Fatalf("decode: %v", err)
	}
	// humans and agents should be non-nil arrays.
	if resp.Humans == nil {
		t.Error("humans should be non-nil")
	}
	if resp.Agents == nil {
		t.Error("agents should be non-nil")
	}
}

// The members sidebar tooltip shows the agent's status detail and the time of
// its last state change, so both have to survive the trip through this
// endpoint — the heartbeat in lastSeen is not a substitute for either.
func TestChatV2_Members_AgentDetailAndActivityTime(t *testing.T) {
	srv, s := testServer(t)
	ctx := context.Background()

	proj := &store.Project{ID: tid("members-detail"), Name: "members-detail", Slug: "members-detail", Created: time.Now(), Updated: time.Now()}
	if err := s.CreateProject(ctx, proj); err != nil {
		t.Fatalf("CreateProject: %v", err)
	}

	activityAt := time.Now().Add(-30 * time.Minute).UTC().Truncate(time.Second)
	agent := &store.Agent{
		ID:                tid("members-detail-agent"),
		ProjectID:         proj.ID,
		Name:              "Helper Bot",
		Slug:              "helper-bot",
		Phase:             "running",
		Activity:          "blocked",
		Message:           "Waiting for user decision on c34",
		LastSeen:          time.Now().UTC(),
		LastActivityEvent: activityAt,
		OwnerID:           DevUserID,
		CreatedBy:         DevUserID,
	}
	if err := s.CreateAgent(ctx, agent); err != nil {
		t.Fatalf("CreateAgent: %v", err)
	}

	rec := doRequest(t, srv, http.MethodGet, "/api/v1/chat/spaces/"+proj.ID+"/members", nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d: %s", rec.Code, rec.Body.String())
	}

	var resp chatMembersResponse
	if err := json.NewDecoder(rec.Body).Decode(&resp); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if len(resp.Agents) != 1 {
		t.Fatalf("expected 1 agent, got %d", len(resp.Agents))
	}
	got := resp.Agents[0]
	if got.Message != "Waiting for user decision on c34" {
		t.Errorf("message = %q, want the agent's status detail", got.Message)
	}
	if want := activityAt.Format(time.RFC3339); got.LastActivityEvent != want {
		t.Errorf("lastActivityEvent = %q, want %q", got.LastActivityEvent, want)
	}
}

// An agent that has never reported an activity event still needs an updated
// time, otherwise the tooltip loses its second line entirely.
func TestChatV2_Members_LastActivityEventFallsBackToUpdated(t *testing.T) {
	srv, s := testServer(t)
	ctx := context.Background()

	proj := &store.Project{ID: tid("members-fallback"), Name: "members-fallback", Slug: "members-fallback", Created: time.Now(), Updated: time.Now()}
	if err := s.CreateProject(ctx, proj); err != nil {
		t.Fatalf("CreateProject: %v", err)
	}

	agent := &store.Agent{
		ID:        tid("members-fallback-agent"),
		ProjectID: proj.ID,
		Name:      "Fresh Bot",
		Slug:      "fresh-bot",
		Phase:     "created",
		OwnerID:   DevUserID,
		CreatedBy: DevUserID,
	}
	if err := s.CreateAgent(ctx, agent); err != nil {
		t.Fatalf("CreateAgent: %v", err)
	}

	rec := doRequest(t, srv, http.MethodGet, "/api/v1/chat/spaces/"+proj.ID+"/members", nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d: %s", rec.Code, rec.Body.String())
	}

	var resp chatMembersResponse
	if err := json.NewDecoder(rec.Body).Decode(&resp); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if len(resp.Agents) != 1 {
		t.Fatalf("expected 1 agent, got %d", len(resp.Agents))
	}
	if resp.Agents[0].LastActivityEvent == "" {
		t.Error("lastActivityEvent should fall back to the agent's updated time")
	}
}

// ---------------------------------------------------------------------------
// DM key validation tests
// ---------------------------------------------------------------------------

func TestValidDMKey(t *testing.T) {
	tests := []struct {
		key  string
		want bool
	}{
		// Valid keys.
		{"dm:user:be67fbc9-c869-5d43-b15d-c28ca3e8d355:user:aaaaaaaa-bbbb-cccc-dddd-eeeeeeeeeeee", true},
		{"dm:agent:be67fbc9-c869-5d43-b15d-c28ca3e8d355:user:aaaaaaaa-bbbb-cccc-dddd-eeeeeeeeeeee", true},
		{"dm:user:aaaaaaaa-bbbb-cccc-dddd-eeeeeeeeeeee:agent:be67fbc9-c869-5d43-b15d-c28ca3e8d355", true},

		// Invalid keys.
		{"dm:user:short:user:aaaaaaaa-bbbb-cccc-dddd-eeeeeeeeeeee", false},
		{"dm:user:ZZZZZZZZ-ZZZZ-ZZZZ-ZZZZ-ZZZZZZZZZZZZ:user:aaaaaaaa-bbbb-cccc-dddd-eeeeeeeeeeee", false},  // uppercase
		{"dm:robot:be67fbc9-c869-5d43-b15d-c28ca3e8d355:user:aaaaaaaa-bbbb-cccc-dddd-eeeeeeeeeeee", false}, // bad kind
		{"dm:user:be67fbc9-c869-5d43-b15d-c28ca3e8d355", false},                                            // truncated
		{"not-a-dm-key", false},
		{"", false},
	}
	for _, tt := range tests {
		if got := validDMKey(tt.key); got != tt.want {
			t.Errorf("validDMKey(%q) = %v, want %v", tt.key, got, tt.want)
		}
	}
}

// ---------------------------------------------------------------------------
// Send path tests (R4)
// ---------------------------------------------------------------------------

// The send-test webchat database must stay one database under concurrent
// use: a caller that arrives while the only connection is busy waits for it
// instead of opening a second, empty in-memory database.
func TestSetupSendTest_WebChatDBSharedUnderConcurrency(t *testing.T) {
	_, _, wcs, proj, db := setupSendTest(t)
	ctx := t.Context()
	topicID := tid("send-db-shared")
	if err := wcs.CreateTopic(ctx, WebChatTopic{ID: topicID, ProjectID: proj.ID, Name: "shared",
		CreatedBy: "dev", CreatedAt: time.Now().UTC()}); err != nil {
		t.Fatalf("CreateTopic: %v", err)
	}

	// Hold the connection, as an in-flight request would.
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatalf("BeginTx: %v", err)
	}
	type result struct {
		topic *WebChatTopic
		err   error
	}
	done := make(chan result, 1)
	go func() {
		topic, err := wcs.GetTopic(ctx, topicID)
		done <- result{topic, err}
	}()
	select {
	case r := <-done:
		_ = tx.Rollback()
		t.Fatalf("GetTopic did not wait for the busy connection: topic=%+v err=%v", r.topic, r.err)
	case <-time.After(100 * time.Millisecond):
	}
	if err := tx.Rollback(); err != nil {
		t.Fatalf("Rollback: %v", err)
	}
	r := <-done
	if r.err != nil || r.topic == nil || r.topic.ID != topicID {
		t.Fatalf("GetTopic after release: topic=%+v err=%v", r.topic, r.err)
	}
	if n := db.Stats().OpenConnections; n != 1 {
		t.Fatalf("expected one open connection, got %d", n)
	}
}

func TestChatV2_Send_NoAgent_TypeChat(t *testing.T) {
	srv, s, wcs, proj, db := setupSendTest(t)
	ctx := context.Background()

	// Create a topic with no default_agent.
	topicID := tid("topic-send-1")
	if err := wcs.CreateTopic(ctx, WebChatTopic{
		ID:        topicID,
		ProjectID: proj.ID,
		Name:      "chat-only",
		CreatedBy: "dev",
		CreatedAt: time.Now().UTC(),
	}); err != nil {
		t.Fatalf("CreateTopic: %v", err)
	}
	setTopicConversationID(t, db, s, topicID, proj.ID)

	body := map[string]string{"content": "hello world"}
	rec := doRequest(t, srv, http.MethodPost, "/api/v1/chat/conversations/"+topicID+"/messages", body)
	if rec.Code != http.StatusCreated {
		t.Fatalf("expected 201, got %d: %s", rec.Code, rec.Body.String())
	}

	var resp chatMessageResponse
	if err := json.NewDecoder(rec.Body).Decode(&resp); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if resp.Type != messages.TypeChat {
		t.Errorf("expected type %q, got %q", messages.TypeChat, resp.Type)
	}
	if resp.Content != "hello world" {
		t.Errorf("content = %q, want %q", resp.Content, "hello world")
	}
}

func TestChatV2_Send_DefaultAgent_Dispatched(t *testing.T) {
	srv, s, wcs, proj, db := setupSendTest(t)
	ctx := context.Background()

	// Create an agent.
	agent := &store.Agent{
		ID:        tid("agent-default"),
		ProjectID: proj.ID,
		Name:      "Helper Bot",
		Slug:      "helper-bot",
		Phase:     "idle",
		OwnerID:   DevUserID,
		CreatedBy: DevUserID,
	}
	if err := s.CreateAgent(ctx, agent); err != nil {
		t.Fatalf("CreateAgent: %v", err)
	}

	// Create a topic with default_agent set.
	topicID := tid("topic-default-agent")
	if err := wcs.CreateTopic(ctx, WebChatTopic{
		ID:           topicID,
		ProjectID:    proj.ID,
		Name:         "agent-thread",
		CreatedBy:    "dev",
		CreatedAt:    time.Now().UTC(),
		DefaultAgent: agent.ID,
	}); err != nil {
		t.Fatalf("CreateTopic: %v", err)
	}
	setTopicConversationID(t, db, s, topicID, proj.ID)

	body := map[string]string{"content": "please help"}
	rec := doRequest(t, srv, http.MethodPost, "/api/v1/chat/conversations/"+topicID+"/messages", body)
	if rec.Code != http.StatusCreated {
		t.Fatalf("expected 201, got %d: %s", rec.Code, rec.Body.String())
	}

	var resp chatMessageResponse
	if err := json.NewDecoder(rec.Body).Decode(&resp); err != nil {
		t.Fatalf("decode: %v", err)
	}
	// Agent-routed messages get type "instruction", not "chat".
	if resp.Type != messages.TypeInstruction {
		t.Errorf("expected type %q (agent-routed), got %q", messages.TypeInstruction, resp.Type)
	}
}

func TestChatV2_Send_Mention_AgentReceives(t *testing.T) {
	srv, s, wcs, proj, db := setupSendTest(t)
	ctx := context.Background()

	// Create an agent.
	agent := &store.Agent{
		ID:        tid("agent-mention"),
		ProjectID: proj.ID,
		Name:      "Reviewer",
		Slug:      "reviewer",
		Phase:     "idle",
		OwnerID:   DevUserID,
		CreatedBy: DevUserID,
	}
	if err := s.CreateAgent(ctx, agent); err != nil {
		t.Fatalf("CreateAgent: %v", err)
	}

	// Topic without default_agent.
	topicID := tid("topic-mention")
	if err := wcs.CreateTopic(ctx, WebChatTopic{
		ID:        topicID,
		ProjectID: proj.ID,
		Name:      "mention-thread",
		CreatedBy: "dev",
		CreatedAt: time.Now().UTC(),
	}); err != nil {
		t.Fatalf("CreateTopic: %v", err)
	}
	setTopicConversationID(t, db, s, topicID, proj.ID)

	// Send with @reviewer mention.
	body := map[string]string{"content": "@reviewer please check this"}
	rec := doRequest(t, srv, http.MethodPost, "/api/v1/chat/conversations/"+topicID+"/messages", body)
	if rec.Code != http.StatusCreated {
		t.Fatalf("expected 201, got %d: %s", rec.Code, rec.Body.String())
	}

	var resp chatMessageResponse
	if err := json.NewDecoder(rec.Body).Decode(&resp); err != nil {
		t.Fatalf("decode: %v", err)
	}
	// Additive model: the primary (sole mention, no default agent) gets
	// TypeInstruction — it is the primary recipient, not a mention recipient.
	if resp.Type != messages.TypeInstruction {
		t.Errorf("expected type %q (primary, additive model), got %q", messages.TypeInstruction, resp.Type)
	}
	// Mentions should be populated.
	if len(resp.Mentions) == 0 {
		t.Error("expected non-empty mentions list")
	}
}

func TestChatV2_Send_DM_AgentDM_Routed(t *testing.T) {
	srv, s, _, proj, _ := setupSendTest(t)
	dispatcher := &brokerMockDispatcher{}
	srv.SetDispatcher(dispatcher)
	ctx := context.Background()

	// Create an agent so resolveProjectFromDMKey can find the project.
	agent := &store.Agent{
		ID:        tid("dm-agent"),
		ProjectID: proj.ID,
		Name:      "DM Bot",
		Slug:      "dm-bot",
		Phase:     "idle",
		OwnerID:   DevUserID,
		CreatedBy: DevUserID,
	}
	if err := s.CreateAgent(ctx, agent); err != nil {
		t.Fatalf("CreateAgent: %v", err)
	}

	// Build a valid DM key: agent DM so project can be resolved.
	dmKey := "dm:agent:" + agent.ID + ":user:" + DevUserID
	setDMConversationID(t, s, dmKey, proj.ID)

	body := map[string]string{"content": "hi there"}
	rec := doRequest(t, srv, http.MethodPost, "/api/v1/chat/conversations/"+dmKey+"/messages", body)
	if rec.Code != http.StatusCreated {
		t.Fatalf("expected 201, got %d: %s", rec.Code, rec.Body.String())
	}

	var resp chatMessageResponse
	if err := json.NewDecoder(rec.Body).Decode(&resp); err != nil {
		t.Fatalf("decode: %v", err)
	}
	// W4 fix: Agent DM without @mention is now correctly routed to the agent
	// (implicit agent routing). The message type should be "instruction".
	if resp.Type != messages.TypeInstruction {
		t.Errorf("agent DM expected type %q (agent-routed), got %q", messages.TypeInstruction, resp.Type)
	}
	// Sender should include the dev user label.
	if resp.SenderID != DevUserID {
		t.Errorf("senderID = %q, want %q", resp.SenderID, DevUserID)
	}
	if sent := dispatcher.getMessages(); len(sent) != 1 || sent[0].agentSlug != agent.Slug {
		t.Errorf("expected one dispatch to %q, got %+v", agent.Slug, sent)
	}
}

func TestChatV2_Send_HumanToHuman_NoDispatch(t *testing.T) {
	srv, s, wcs, proj, db := setupSendTest(t)
	dispatcher := &brokerMockDispatcher{}
	srv.SetDispatcher(dispatcher)
	ctx := context.Background()

	// Create a topic with no default_agent.
	topicID := tid("topic-h2h")
	if err := wcs.CreateTopic(ctx, WebChatTopic{
		ID:        topicID,
		ProjectID: proj.ID,
		Name:      "human-only",
		CreatedBy: "dev",
		CreatedAt: time.Now().UTC(),
	}); err != nil {
		t.Fatalf("CreateTopic: %v", err)
	}
	setTopicConversationID(t, db, s, topicID, proj.ID)

	body := map[string]string{"content": "just chatting"}
	rec := doRequest(t, srv, http.MethodPost, "/api/v1/chat/conversations/"+topicID+"/messages", body)
	if rec.Code != http.StatusCreated {
		t.Fatalf("expected 201, got %d: %s", rec.Code, rec.Body.String())
	}

	var resp chatMessageResponse
	if err := json.NewDecoder(rec.Body).Decode(&resp); err != nil {
		t.Fatalf("decode: %v", err)
	}
	// Must be type:chat (never dispatched to an agent).
	if resp.Type != messages.TypeChat {
		t.Errorf("human-to-human expected type %q, got %q", messages.TypeChat, resp.Type)
	}
	if sent := dispatcher.getMessages(); len(sent) != 0 {
		t.Errorf("human chat dispatched to agents: %+v", sent)
	}
}

func TestChatV2_Send_MaxLength_Rejected(t *testing.T) {
	srv, s, wcs, proj, db := setupSendTest(t)
	ctx := context.Background()

	topicID := tid("topic-maxlen")
	if err := wcs.CreateTopic(ctx, WebChatTopic{
		ID:        topicID,
		ProjectID: proj.ID,
		Name:      "maxlen-thread",
		CreatedBy: "dev",
		CreatedAt: time.Now().UTC(),
	}); err != nil {
		t.Fatalf("CreateTopic: %v", err)
	}
	setTopicConversationID(t, db, s, topicID, proj.ID)

	longContent := strings.Repeat("x", messages.MaxMessageLength+1)
	body := map[string]string{"content": longContent}
	rec := doRequest(t, srv, http.MethodPost, "/api/v1/chat/conversations/"+topicID+"/messages", body)
	if rec.Code != http.StatusBadRequest {
		t.Errorf("expected 400 for oversized message, got %d: %s", rec.Code, rec.Body.String())
	}

	// Exactly at limit should succeed.
	exactContent := strings.Repeat("y", messages.MaxMessageLength)
	body = map[string]string{"content": exactContent}
	rec = doRequest(t, srv, http.MethodPost, "/api/v1/chat/conversations/"+topicID+"/messages", body)
	if rec.Code != http.StatusCreated {
		t.Errorf("expected 201 for exact-limit message, got %d: %s", rec.Code, rec.Body.String())
	}
}

func TestChatV2_Send_InvalidDMKey_Rejected(t *testing.T) {
	srv, _, _, _, _ := setupSendTest(t)

	// Malformed DM key.
	body := map[string]string{"content": "hello"}
	rec := doRequest(t, srv, http.MethodPost, "/api/v1/chat/conversations/dm:garbage:key/messages", body)
	if rec.Code != http.StatusBadRequest {
		t.Errorf("malformed DM key: expected 400, got %d: %s", rec.Code, rec.Body.String())
	}
}

// ---------------------------------------------------------------------------
// Method not allowed tests
// ---------------------------------------------------------------------------

func TestChatV2_MethodNotAllowed(t *testing.T) {
	srv, _ := testServer(t)

	tests := []struct {
		method string
		path   string
	}{
		{http.MethodPost, "/api/v1/chat/spaces"},
		{http.MethodGet, "/api/v1/chat/presence"},
		{http.MethodPost, "/api/v1/chat/search"},
		{http.MethodPost, "/api/v1/chat/dms"},
	}

	for _, tt := range tests {
		rec := doRequest(t, srv, tt.method, tt.path, nil)
		if rec.Code != http.StatusMethodNotAllowed {
			t.Errorf("%s %s: expected 405, got %d", tt.method, tt.path, rec.Code)
		}
	}
}

// ---------------------------------------------------------------------------
// W4: Agent DM implicit routing tests
// ---------------------------------------------------------------------------

func TestChatV2_Send_AgentDM_ImplicitRouting(t *testing.T) {
	srv, s, _, proj, _ := setupSendTest(t)
	ctx := context.Background()

	// Create an agent.
	agent := &store.Agent{
		ID:        tid("agent-dm-route"),
		ProjectID: proj.ID,
		Name:      "DM Router",
		Slug:      "dm-router",
		Phase:     "idle",
		OwnerID:   DevUserID,
		CreatedBy: DevUserID,
	}
	if err := s.CreateAgent(ctx, agent); err != nil {
		t.Fatalf("CreateAgent: %v", err)
	}

	// Build a valid agent DM key.
	dmKey := "dm:agent:" + agent.ID + ":user:" + DevUserID
	setDMConversationID(t, s, dmKey, proj.ID)

	// Send a message without any @mention — it should be implicitly
	// routed to the agent (type:instruction), not go through human-to-human.
	body := map[string]string{"content": "hello agent, help me please"}
	rec := doRequest(t, srv, http.MethodPost, "/api/v1/chat/conversations/"+dmKey+"/messages", body)
	if rec.Code != http.StatusCreated {
		t.Fatalf("expected 201, got %d: %s", rec.Code, rec.Body.String())
	}

	var resp chatMessageResponse
	if err := json.NewDecoder(rec.Body).Decode(&resp); err != nil {
		t.Fatalf("decode: %v", err)
	}
	// Agent DM without @mention should be type:instruction (routed to agent).
	if resp.Type != messages.TypeInstruction {
		t.Errorf("agent DM implicit routing: expected type %q, got %q", messages.TypeInstruction, resp.Type)
	}
}

func TestChatV2_Send_AgentDM_MentionTakesPrecedence(t *testing.T) {
	srv, s, _, proj, _ := setupSendTest(t)
	ctx := context.Background()

	// Create the DM agent.
	dmAgent := &store.Agent{
		ID:        tid("agent-dm-default"),
		ProjectID: proj.ID,
		Name:      "DM Default",
		Slug:      "dm-default",
		Phase:     "idle",
		OwnerID:   DevUserID,
		CreatedBy: DevUserID,
	}
	if err := s.CreateAgent(ctx, dmAgent); err != nil {
		t.Fatalf("CreateAgent (dm): %v", err)
	}

	// Create a different agent that will be mentioned.
	otherAgent := &store.Agent{
		ID:        tid("agent-other-mention"),
		ProjectID: proj.ID,
		Name:      "Other Agent",
		Slug:      "other-agent",
		Phase:     "idle",
		OwnerID:   DevUserID,
		CreatedBy: DevUserID,
	}
	if err := s.CreateAgent(ctx, otherAgent); err != nil {
		t.Fatalf("CreateAgent (other): %v", err)
	}

	dmKey := "dm:agent:" + dmAgent.ID + ":user:" + DevUserID
	setDMConversationID(t, s, dmKey, proj.ID)

	// Send a message with @other-agent mention — additive model dispatches to
	// both: DM implicit agent (primary, type:instruction) and mentioned agent
	// (secondary). The response type reflects the primary's persisted type.
	body := map[string]string{"content": "@other-agent please review this"}
	rec := doRequest(t, srv, http.MethodPost, "/api/v1/chat/conversations/"+dmKey+"/messages", body)
	if rec.Code != http.StatusCreated {
		t.Fatalf("expected 201, got %d: %s", rec.Code, rec.Body.String())
	}

	var resp chatMessageResponse
	if err := json.NewDecoder(rec.Body).Decode(&resp); err != nil {
		t.Fatalf("decode: %v", err)
	}
	// Additive model: the primary (DM implicit agent) gets TypeInstruction.
	if resp.Type != messages.TypeInstruction {
		t.Errorf("dm-plus-mention: expected type %q (primary, additive model), got %q", messages.TypeInstruction, resp.Type)
	}
	// Mentions should include the mentioned agent.
	if len(resp.Mentions) == 0 {
		t.Error("expected non-empty mentions list for @other-agent")
	}
}

func TestChatV2_Send_UserDM_HumanToHuman(t *testing.T) {
	srv, s, _, proj, _ := setupSendTest(t)
	dispatcher := &brokerMockDispatcher{}
	srv.SetDispatcher(dispatcher)

	// Build a user-to-user DM key (canonical order via DMConversationKey).
	peerID := mustCreateActiveUser(t, s, "dm-peer-user")
	dmKey, err := messages.DMConversationKey("user", DevUserID, "user", peerID)
	if err != nil {
		t.Fatalf("DMConversationKey: %v", err)
	}
	setDMConversationID(t, s, dmKey, proj.ID)

	body := map[string]string{"content": "hey there, how are you?"}
	rec := doRequest(t, srv, http.MethodPost, "/api/v1/chat/conversations/"+dmKey+"/messages", body)
	if rec.Code != http.StatusCreated {
		t.Fatalf("expected 201, got %d: %s", rec.Code, rec.Body.String())
	}

	var resp chatMessageResponse
	if err := json.NewDecoder(rec.Body).Decode(&resp); err != nil {
		t.Fatalf("decode: %v", err)
	}
	// User-to-user DM should be type:chat (human-to-human, no agent dispatch).
	if resp.Type != messages.TypeChat {
		t.Errorf("user DM: expected type %q, got %q", messages.TypeChat, resp.Type)
	}
	if resp.SenderID != DevUserID {
		t.Errorf("senderID = %q, want %q", resp.SenderID, DevUserID)
	}
	if sent := dispatcher.getMessages(); len(sent) != 0 {
		t.Errorf("human chat dispatched to agents: %+v", sent)
	}
}

// ---------------------------------------------------------------------------
// W4: parseAgentDMKey tests
// ---------------------------------------------------------------------------

func TestParseAgentDMKey(t *testing.T) {
	tests := []struct {
		key  string
		want string
	}{
		{"dm:agent:aaaa-bbbb:user:cccc-dddd", "aaaa-bbbb"},
		{"dm:user:aaaa:user:bbbb", ""},
		{"dm:agent:1234:user:5678", "1234"},
		{"not-a-dm", ""},
		{"", ""},
	}
	for _, tt := range tests {
		if got := parseAgentDMKey(tt.key); got != tt.want {
			t.Errorf("parseAgentDMKey(%q) = %q, want %q", tt.key, got, tt.want)
		}
	}
}

// ---------------------------------------------------------------------------
// parseDMKeyIDs tests
// ---------------------------------------------------------------------------

func TestParseDMKeyIDs(t *testing.T) {
	tests := []struct {
		key       string
		wantAgent string
		wantUser  string
	}{
		{"dm:agent:aaaa-bbbb:user:cccc-dddd", "aaaa-bbbb", "cccc-dddd"},
		{"dm:user:aaaa:user:bbbb", "", ""},   // not an agent-DM
		{"dm:agent:1234:agent:5678", "", ""}, // second slot is not user
		{"dm:agent:abc", "", ""},             // truncated
		{"not-a-dm", "", ""},                 // garbage
		{"", "", ""},                         // empty
	}
	for _, tt := range tests {
		gotAgent, gotUser := parseDMKeyIDs(tt.key)
		if gotAgent != tt.wantAgent || gotUser != tt.wantUser {
			t.Errorf("parseDMKeyIDs(%q) = (%q, %q), want (%q, %q)",
				tt.key, gotAgent, gotUser, tt.wantAgent, tt.wantUser)
		}
	}
}

// ---------------------------------------------------------------------------
// W8: Search tests
// ---------------------------------------------------------------------------

func TestSearchChatMessages_BasicMatch(t *testing.T) {
	store, db := newTestWebChatStoreWithMessages(t)
	defer func() { _ = db.Close() }()

	ctx := context.Background()
	now := time.Now().UTC()

	insertTestMessage(t, db, "m1", "proj-1", "topic-1", "user:alice", "Hello world from alice", now.Add(-3*time.Minute))
	insertTestMessage(t, db, "m2", "proj-1", "topic-1", "user:bob", "Goodbye world from bob", now.Add(-2*time.Minute))
	insertTestMessage(t, db, "m3", "proj-1", "topic-1", "user:alice", "Just a test message", now.Add(-1*time.Minute))

	results, nextCursor, err := store.SearchChatMessages(ctx, ChatSearchFilter{
		Query:     "world",
		ProjectID: "proj-1",
		Limit:     50,
	})
	if err != nil {
		t.Fatalf("SearchChatMessages: %v", err)
	}

	if len(results) != 2 {
		t.Fatalf("expected 2 results, got %d", len(results))
	}

	// Results should be ordered by created DESC.
	if results[0].MessageID != "m2" {
		t.Errorf("first result should be m2 (most recent), got %s", results[0].MessageID)
	}
	if results[1].MessageID != "m1" {
		t.Errorf("second result should be m1, got %s", results[1].MessageID)
	}

	if nextCursor != "" {
		t.Errorf("expected empty nextCursor, got %q", nextCursor)
	}
}

func TestSearchChatMessages_CaseInsensitive(t *testing.T) {
	store, db := newTestWebChatStoreWithMessages(t)
	defer func() { _ = db.Close() }()

	ctx := context.Background()
	now := time.Now().UTC()

	insertTestMessage(t, db, "m1", "proj-1", "topic-1", "user:alice", "Hello WORLD", now.Add(-2*time.Minute))
	insertTestMessage(t, db, "m2", "proj-1", "topic-1", "user:bob", "hello World", now.Add(-1*time.Minute))

	results, _, err := store.SearchChatMessages(ctx, ChatSearchFilter{
		Query:     "world",
		ProjectID: "proj-1",
	})
	if err != nil {
		t.Fatalf("SearchChatMessages: %v", err)
	}

	// SQLite LIKE is case-insensitive for ASCII.
	if len(results) != 2 {
		t.Fatalf("expected 2 results for case-insensitive search, got %d", len(results))
	}
}

func TestSearchChatMessages_NoResults(t *testing.T) {
	store, db := newTestWebChatStoreWithMessages(t)
	defer func() { _ = db.Close() }()

	ctx := context.Background()
	now := time.Now().UTC()

	insertTestMessage(t, db, "m1", "proj-1", "topic-1", "user:alice", "Hello world", now)

	results, _, err := store.SearchChatMessages(ctx, ChatSearchFilter{
		Query:     "nonexistent",
		ProjectID: "proj-1",
	})
	if err != nil {
		t.Fatalf("SearchChatMessages: %v", err)
	}

	if len(results) != 0 {
		t.Fatalf("expected 0 results, got %d", len(results))
	}
}

func TestSearchChatMessages_ScopedByProject(t *testing.T) {
	store, db := newTestWebChatStoreWithMessages(t)
	defer func() { _ = db.Close() }()

	ctx := context.Background()
	now := time.Now().UTC()

	insertTestMessage(t, db, "m1", "proj-1", "topic-1", "user:alice", "Hello world", now.Add(-2*time.Minute))
	insertTestMessage(t, db, "m2", "proj-2", "topic-2", "user:bob", "Hello world", now.Add(-1*time.Minute))

	results, _, err := store.SearchChatMessages(ctx, ChatSearchFilter{
		Query:     "world",
		ProjectID: "proj-1",
	})
	if err != nil {
		t.Fatalf("SearchChatMessages: %v", err)
	}

	if len(results) != 1 {
		t.Fatalf("expected 1 result scoped to proj-1, got %d", len(results))
	}
	if results[0].ProjectID != "proj-1" {
		t.Errorf("result project = %q, want %q", results[0].ProjectID, "proj-1")
	}
}

func TestSearchChatMessages_ScopedByConversation(t *testing.T) {
	store, db := newTestWebChatStoreWithMessages(t)
	defer func() { _ = db.Close() }()

	ctx := context.Background()
	now := time.Now().UTC()

	insertTestMessage(t, db, "m1", "proj-1", "topic-1", "user:alice", "Hello world", now.Add(-2*time.Minute))
	insertTestMessage(t, db, "m2", "proj-1", "topic-2", "user:bob", "Hello world", now.Add(-1*time.Minute))

	results, _, err := store.SearchChatMessages(ctx, ChatSearchFilter{
		Query:           "world",
		ConversationKey: "topic-1",
	})
	if err != nil {
		t.Fatalf("SearchChatMessages: %v", err)
	}

	if len(results) != 1 {
		t.Fatalf("expected 1 result scoped to topic-1, got %d", len(results))
	}
	if results[0].ConversationKey != "topic-1" {
		t.Errorf("result conversation = %q, want %q", results[0].ConversationKey, "topic-1")
	}
}

func TestSearchChatMessages_MultipleProjects(t *testing.T) {
	store, db := newTestWebChatStoreWithMessages(t)
	defer func() { _ = db.Close() }()

	ctx := context.Background()
	now := time.Now().UTC()

	insertTestMessage(t, db, "m1", "proj-1", "topic-1", "user:alice", "Hello world", now.Add(-3*time.Minute))
	insertTestMessage(t, db, "m2", "proj-2", "topic-2", "user:bob", "Hello world", now.Add(-2*time.Minute))
	insertTestMessage(t, db, "m3", "proj-3", "topic-3", "user:carol", "Hello world", now.Add(-1*time.Minute))

	// Search across proj-1 and proj-2 only.
	results, _, err := store.SearchChatMessages(ctx, ChatSearchFilter{
		Query:      "world",
		ProjectIDs: []string{"proj-1", "proj-2"},
	})
	if err != nil {
		t.Fatalf("SearchChatMessages: %v", err)
	}

	if len(results) != 2 {
		t.Fatalf("expected 2 results across proj-1 and proj-2, got %d", len(results))
	}
}

func TestSearchChatMessages_Pagination(t *testing.T) {
	store, db := newTestWebChatStoreWithMessages(t)
	defer func() { _ = db.Close() }()

	ctx := context.Background()
	now := time.Now().UTC()

	// Insert 5 messages.
	for i := 0; i < 5; i++ {
		insertTestMessage(t, db, "m"+string(rune('a'+i)), "proj-1", "topic-1", "user:alice",
			"Hello world message", now.Add(-time.Duration(5-i)*time.Minute))
	}

	// First page: limit 2.
	results, nextCursor, err := store.SearchChatMessages(ctx, ChatSearchFilter{
		Query:     "world",
		ProjectID: "proj-1",
		Limit:     2,
	})
	if err != nil {
		t.Fatalf("SearchChatMessages page 1: %v", err)
	}

	if len(results) != 2 {
		t.Fatalf("page 1: expected 2 results, got %d", len(results))
	}
	if nextCursor == "" {
		t.Fatal("page 1: expected non-empty nextCursor")
	}

	// Second page using cursor.
	results2, nextCursor2, err := store.SearchChatMessages(ctx, ChatSearchFilter{
		Query:     "world",
		ProjectID: "proj-1",
		Limit:     2,
		Cursor:    nextCursor,
	})
	if err != nil {
		t.Fatalf("SearchChatMessages page 2: %v", err)
	}

	if len(results2) != 2 {
		t.Fatalf("page 2: expected 2 results, got %d", len(results2))
	}

	// Third page — should have 1 remaining.
	results3, nextCursor3, err := store.SearchChatMessages(ctx, ChatSearchFilter{
		Query:     "world",
		ProjectID: "proj-1",
		Limit:     2,
		Cursor:    nextCursor2,
	})
	if err != nil {
		t.Fatalf("SearchChatMessages page 3: %v", err)
	}

	if len(results3) != 1 {
		t.Fatalf("page 3: expected 1 result, got %d", len(results3))
	}
	if nextCursor3 != "" {
		t.Errorf("page 3: expected empty nextCursor, got %q", nextCursor3)
	}

	// Verify no duplicates across pages.
	allIDs := make(map[string]bool)
	for _, r := range results {
		allIDs[r.MessageID] = true
	}
	for _, r := range results2 {
		if allIDs[r.MessageID] {
			t.Errorf("duplicate result across pages: %s", r.MessageID)
		}
		allIDs[r.MessageID] = true
	}
	for _, r := range results3 {
		if allIDs[r.MessageID] {
			t.Errorf("duplicate result across pages: %s", r.MessageID)
		}
		allIDs[r.MessageID] = true
	}

	if len(allIDs) != 5 {
		t.Errorf("expected 5 unique results across all pages, got %d", len(allIDs))
	}
}

// ---------------------------------------------------------------------------
// W8: Snippet generation tests
// ---------------------------------------------------------------------------

func TestGenerateSnippet_BasicMatch(t *testing.T) {
	snippet := generateSnippet("Hello world, how are you doing today?", "world", 80)

	if !strings.Contains(snippet, "<mark>world</mark>") {
		t.Errorf("snippet should contain <mark>world</mark>, got %q", snippet)
	}
}

func TestGenerateSnippet_MatchAtStart(t *testing.T) {
	snippet := generateSnippet("Hello there", "Hello", 80)

	if !strings.Contains(snippet, "<mark>Hello</mark>") {
		t.Errorf("snippet should contain <mark>Hello</mark>, got %q", snippet)
	}
	// Should not have leading "..." since match is at start.
	if strings.HasPrefix(snippet, "...") {
		t.Errorf("snippet should not start with ... when match is at start, got %q", snippet)
	}
}

func TestGenerateSnippet_MatchAtEnd(t *testing.T) {
	snippet := generateSnippet("This is the end", "end", 80)

	if !strings.Contains(snippet, "<mark>end</mark>") {
		t.Errorf("snippet should contain <mark>end</mark>, got %q", snippet)
	}
	// Should not have trailing "..." since match is at end.
	if strings.HasSuffix(snippet, "...") {
		t.Errorf("snippet should not end with ... when match is at end, got %q", snippet)
	}
}

func TestGenerateSnippet_CaseInsensitive(t *testing.T) {
	snippet := generateSnippet("Hello WORLD today", "world", 80)

	if !strings.Contains(snippet, "<mark>WORLD</mark>") {
		t.Errorf("snippet should preserve original case in <mark>, got %q", snippet)
	}
}

func TestGenerateSnippet_LongContent(t *testing.T) {
	long := strings.Repeat("a", 200) + "findme" + strings.Repeat("b", 200)
	snippet := generateSnippet(long, "findme", 80)

	if !strings.Contains(snippet, "<mark>findme</mark>") {
		t.Errorf("snippet should contain <mark>findme</mark>, got %q", snippet)
	}
	// Should have ellipsis on both sides for content in the middle.
	if !strings.HasPrefix(snippet, "...") {
		t.Errorf("snippet should start with ... for middle match, got %q", snippet)
	}
	if !strings.HasSuffix(snippet, "...") {
		t.Errorf("snippet should end with ... for middle match, got %q", snippet)
	}
}

func TestGenerateSnippet_NoMatch(t *testing.T) {
	snippet := generateSnippet("Hello world", "xyz", 80)

	// When no match, should return truncated content.
	if strings.Contains(snippet, "<mark>") {
		t.Errorf("snippet should not contain <mark> when no match, got %q", snippet)
	}
}

func TestGenerateSnippet_EmptyInputs(t *testing.T) {
	if s := generateSnippet("", "test", 80); s != "" {
		t.Errorf("empty content should return empty, got %q", s)
	}
	if s := generateSnippet("hello", "", 80); s != "hello" {
		t.Errorf("empty query should return content, got %q", s)
	}
}

// ---------------------------------------------------------------------------
// W8: Search endpoint tests
// ---------------------------------------------------------------------------

func TestChatSearch_EmptyQuery(t *testing.T) {
	srv, _ := testServer(t)

	rec := doRequest(t, srv, http.MethodGet, "/api/v1/chat/search", nil)
	if rec.Code != http.StatusBadRequest {
		t.Errorf("expected 400 for missing q, got %d", rec.Code)
	}
}

func TestChatSearch_TooShortQuery(t *testing.T) {
	srv, _ := testServer(t)

	rec := doRequest(t, srv, http.MethodGet, "/api/v1/chat/search?q=a", nil)
	if rec.Code != http.StatusBadRequest {
		t.Errorf("expected 400 for q < 2 chars, got %d", rec.Code)
	}
}

func TestChatSearch_MethodNotAllowed(t *testing.T) {
	srv, _ := testServer(t)

	rec := doRequest(t, srv, http.MethodPost, "/api/v1/chat/search?q=hello", nil)
	if rec.Code != http.StatusMethodNotAllowed {
		t.Errorf("expected 405 for POST, got %d", rec.Code)
	}
}

// R17: GET .../read reports the DM peer's watermark so the sender can render
// the "Seen" receipt on load rather than waiting for the next SSE event.
func TestChatV2_ConversationReadState_ReportsPeerWatermark(t *testing.T) {
	srv, _ := testServer(t)
	ctx := context.Background()

	db := openTestMemorySQLite(t, "sqlite")
	wcs := NewWebChatStore(db, "sqlite")
	if err := wcs.Init(); err != nil {
		t.Fatalf("Init: %v", err)
	}
	srv.SetWebChatStore(wcs)

	peerID := "aaaaaaaa-aaaa-aaaa-aaaa-aaaaaaaaaaaa"
	key := "dm:user:" + peerID + ":user:" + DevUserID

	if err := wcs.SetReadState(ctx, peerID, key, "msg-9"); err != nil {
		t.Fatalf("SetReadState(peer): %v", err)
	}
	if err := wcs.SetReadState(ctx, DevUserID, key, "msg-11"); err != nil {
		t.Fatalf("SetReadState(self): %v", err)
	}

	rec := doRequest(t, srv, http.MethodGet,
		"/api/v1/chat/conversations/"+url.PathEscape(key)+"/read", nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d: %s", rec.Code, rec.Body.String())
	}

	var resp chatReadStateResponse
	if err := json.NewDecoder(rec.Body).Decode(&resp); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if resp.PeerLastReadMessageID != "msg-9" {
		t.Errorf("expected peerLastReadMessageId msg-9, got %q", resp.PeerLastReadMessageID)
	}
	if resp.LastReadMessageID != "msg-11" {
		t.Errorf("expected lastReadMessageId msg-11, got %q", resp.LastReadMessageID)
	}
	if resp.PeerLastReadAt == "" {
		t.Error("expected peerLastReadAt to be populated")
	}
}

// A topic has no "peer" watermark to report — only the caller's own.
func TestChatV2_ConversationReadState_TopicHasNoPeer(t *testing.T) {
	srv, s := testServer(t)
	ctx := context.Background()

	proj := &store.Project{ID: tid("read-state"), Name: "read-state", Slug: "read-state", Created: time.Now(), Updated: time.Now()}
	if err := s.CreateProject(ctx, proj); err != nil {
		t.Fatalf("CreateProject: %v", err)
	}

	db := openTestMemorySQLite(t, "sqlite")
	wcs := NewWebChatStore(db, "sqlite")
	if err := wcs.Init(); err != nil {
		t.Fatalf("Init: %v", err)
	}
	srv.SetWebChatStore(wcs)

	if err := wcs.CreateTopic(ctx, WebChatTopic{
		ID:        "topic-read-state",
		ProjectID: proj.ID,
		Name:      "readable",
		CreatedBy: "dev",
		CreatedAt: time.Now().UTC(),
	}); err != nil {
		t.Fatalf("CreateTopic: %v", err)
	}
	if err := wcs.SetReadState(ctx, DevUserID, "topic-read-state", "msg-3"); err != nil {
		t.Fatalf("SetReadState: %v", err)
	}

	rec := doRequest(t, srv, http.MethodGet,
		"/api/v1/chat/conversations/topic-read-state/read", nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d: %s", rec.Code, rec.Body.String())
	}

	var resp chatReadStateResponse
	if err := json.NewDecoder(rec.Body).Decode(&resp); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if resp.LastReadMessageID != "msg-3" {
		t.Errorf("expected lastReadMessageId msg-3, got %q", resp.LastReadMessageID)
	}
	if resp.PeerLastReadMessageID != "" {
		t.Errorf("topic should have no peer watermark, got %q", resp.PeerLastReadMessageID)
	}
}

// R17: a deleted agent must not linger as a thread's default — new messages
// would be routed at an agent that no longer exists.
func TestChatV2_ClearTopicDefaultAgent(t *testing.T) {
	srv, s := testServer(t)
	ctx := context.Background()

	proj := &store.Project{ID: tid("clear-default"), Name: "clear-default", Slug: "clear-default", Created: time.Now(), Updated: time.Now()}
	if err := s.CreateProject(ctx, proj); err != nil {
		t.Fatalf("CreateProject: %v", err)
	}

	db := openTestMemorySQLite(t, "sqlite")
	wcs := NewWebChatStore(db, "sqlite")
	if err := wcs.Init(); err != nil {
		t.Fatalf("Init: %v", err)
	}
	srv.SetWebChatStore(wcs)

	agentID := "cccccccc-cccc-cccc-cccc-cccccccccccc"
	topics := []struct {
		id           string
		defaultAgent string
	}{
		{"topic-by-slug", "coder"},
		{"topic-by-id", agentID},
		{"topic-other", "reviewer"},
	}
	for _, tc := range topics {
		if err := wcs.CreateTopic(ctx, WebChatTopic{
			ID:           tc.id,
			ProjectID:    proj.ID,
			Name:         tc.id,
			DefaultAgent: tc.defaultAgent,
			CreatedBy:    "dev",
			CreatedAt:    time.Now().UTC(),
		}); err != nil {
			t.Fatalf("CreateTopic(%s): %v", tc.id, err)
		}
	}

	srv.ClearTopicDefaultAgent(ctx, agentID, "coder", proj.ID)

	for _, id := range []string{"topic-by-slug", "topic-by-id"} {
		got, err := wcs.GetTopic(ctx, id)
		if err != nil || got == nil {
			t.Fatalf("GetTopic(%s): %v", id, err)
		}
		if got.DefaultAgent != "" {
			t.Errorf("%s: expected default agent cleared, got %q", id, got.DefaultAgent)
		}
	}

	other, err := wcs.GetTopic(ctx, "topic-other")
	if err != nil || other == nil {
		t.Fatalf("GetTopic(topic-other): %v", err)
	}
	if other.DefaultAgent != "reviewer" {
		t.Errorf("unrelated topic default changed: got %q", other.DefaultAgent)
	}
}

// ---------------------------------------------------------------------------
// DEF-96: DM promotion handler-level tests
// ---------------------------------------------------------------------------

// TestDEF96_PromoteDM_HistoryVisibleOnFirstRead verifies AC-96-1: after
// promoting a DM containing ≥2 messages, the new thread's history endpoint
// returns exactly those messages on the first read, with no hub restart.
//
// Also verifies:
//   - AC-96-2: topic.conversation_id non-empty, conversations row exists (kind=group),
//     every re-keyed message names it.
//   - AC-96-3: direct conversation row is unchanged after promotion (D-1).
//   - AC-96-4: new DM to the same agent reuses the existing direct conversation (same id).
func TestDEF96_PromoteDM_HistoryVisibleOnFirstRead(t *testing.T) {
	srv, s := testServer(t)
	ctx := context.Background()

	// --- Setup: project, agent, webchat store sharing ent DB ---

	proj := &store.Project{
		ID: tid("def96-proj"), Name: "def96-proj", Slug: "def96-proj",
		Created: time.Now(), Updated: time.Now(),
	}
	if err := s.CreateProject(ctx, proj); err != nil {
		t.Fatalf("CreateProject: %v", err)
	}

	agentID := tid("def96-agent")
	agent := &store.Agent{
		ID:        agentID,
		ProjectID: proj.ID,
		Name:      "DEF96 Bot",
		Slug:      "def96-bot",
		Phase:     "idle",
		OwnerID:   DevUserID,
		CreatedBy: DevUserID,
	}
	if err := s.CreateAgent(ctx, agent); err != nil {
		t.Fatalf("CreateAgent: %v", err)
	}

	// Share the ent store's underlying DB with the webchat store so
	// PromoteDM's UPDATE on messages is visible to ListMessages.
	dbProvider, ok := s.(interface{ DB() *sql.DB })
	if !ok {
		t.Fatal("store does not expose DB()")
	}
	rawDB := dbProvider.DB()
	if rawDB == nil {
		t.Fatal("store DB() returned nil")
	}
	wcs := NewWebChatStore(rawDB, "sqlite")
	if err := wcs.Init(); err != nil {
		t.Fatalf("Init webchat store: %v", err)
	}
	srv.SetWebChatStore(wcs)

	// Enable envelope switch so history reads resolve via conversation_id.
	enableWriteDenySwitch(t, srv)

	// --- Seed DM data ---
	dmKey := "dm:agent:" + agentID + ":user:" + DevUserID

	// Create the direct conversation for the DM (simulates normal DM flow).
	directConv, err := s.UpsertConversationByExternalRef(ctx, &store.Conversation{
		Kind:        "direct",
		Surface:     "native",
		ExternalRef: dmKey,
		DriftState:  "active",
	})
	if err != nil {
		t.Fatalf("UpsertConversation (DM): %v", err)
	}

	// Record the direct conversation's participant set before promotion.
	prePromoteParticipants, err := s.ListParticipants(ctx, directConv.ID)
	if err != nil {
		t.Fatalf("ListParticipants before: %v", err)
	}

	// Seed DM messages via the ent store. The fixture mirrors production:
	//   - User messages carry thread_id = dmKey AND conversation_id = directConvID
	//   - Agent replies carry conversation_id = directConvID but NO thread_id
	//     (the agent messaging path takes ThreadID from the caller, and agents
	//     replying into a DM do not supply one — 99.7% of real DM messages).
	//
	// A fixture that sets thread_id on every row would have passed against the
	// old, nearly inert WHERE thread_id = dmKey predicate and proved nothing
	// about the P0 predicate widening.
	//
	// DispatchState must be "dispatched" to avoid triggering the
	// IN_FLIGHT_MESSAGES guard in the promote handler.
	baseTime := time.Now().UTC().Add(-10 * time.Second)
	type msgFixture struct {
		id, sender, senderID, recipient, threadID, content string
	}
	// 1 user message, 4 agent replies — agent replies dominate, matching production.
	fixtures := []msgFixture{
		{tid("def96-msg-0"), "user:dev@localhost", DevUserID, "agent:" + agentID, dmKey, "hello agent"},
		{tid("def96-msg-1"), "agent:" + agentID, agentID, "user:dev@localhost", "", "hi back from agent"},
		{tid("def96-msg-2"), "agent:" + agentID, agentID, "user:dev@localhost", "", "let me explain"},
		{tid("def96-msg-3"), "agent:" + agentID, agentID, "user:dev@localhost", "", "here is the answer"},
		{tid("def96-msg-4"), "user:dev@localhost", DevUserID, "agent:" + agentID, dmKey, "thanks"},
	}
	expectedIDs := make([]string, len(fixtures))
	for i, f := range fixtures {
		expectedIDs[i] = f.id
		msg := &store.Message{
			ID:             f.id,
			ProjectID:      proj.ID,
			Sender:         f.sender,
			SenderID:       f.senderID,
			Recipient:      f.recipient,
			Msg:            f.content,
			Type:           "chat",
			Channel:        "web",
			ConversationID: directConv.ID,
			DispatchState:  "dispatched",
			CreatedAt:      baseTime.Add(time.Duration(i) * time.Second),
		}
		if err := s.CreateMessage(ctx, msg); err != nil {
			t.Fatalf("CreateMessage[%d]: %v", i, err)
		}
	}
	// Also plant an unrelated unstamped message to verify the wildcard guard:
	// with an empty directConvID and no guard, conversation_id = '' would match
	// every unstamped message on the hub. This message must NOT move.
	unrelatedMsgID := tid("def96-unrelated")
	unrelatedMsg := &store.Message{
		ID:             unrelatedMsgID,
		ProjectID:      proj.ID,
		Sender:         "user:other@localhost",
		SenderID:       tid("other-user"),
		Recipient:      "agent:" + tid("other-agent"),
		Msg:            "unrelated message",
		Type:           "chat",
		Channel:        "web",
		ConversationID: testEnsureConvForKey(t, s, proj.ID, "some-other-thread"),
		DispatchState:  "dispatched",
		CreatedAt:      baseTime,
		// ConversationID intentionally empty — unstamped row.
	}
	if err := s.CreateMessage(ctx, unrelatedMsg); err != nil {
		t.Fatalf("CreateMessage (unrelated): %v", err)
	}

	// Register DM rows.
	if err := wcs.UpsertDM(ctx, WebChatDM{
		ConversationKey: dmKey,
		ParticipantID:   DevUserID,
		PeerID:          agentID,
		PeerKind:        "agent",
	}); err != nil {
		t.Fatalf("UpsertDM: %v", err)
	}

	// --- Promote ---
	promoteBody := map[string]string{"name": "DEF96 Promoted"}
	rec := doRequest(t, srv, http.MethodPost,
		"/api/v1/chat/conversations/"+dmKey+"/promote", promoteBody)
	if rec.Code != http.StatusCreated {
		t.Fatalf("promote: expected 201, got %d: %s", rec.Code, rec.Body.String())
	}

	var promResp promoteResponse
	if err := json.NewDecoder(rec.Body).Decode(&promResp); err != nil {
		t.Fatalf("decode promote response: %v", err)
	}
	if promResp.MessageCount != len(fixtures) {
		t.Fatalf("promote messageCount = %d, want %d", promResp.MessageCount, len(fixtures))
	}

	// --- AC-96-2: promoteResponse carries conversationId ---
	// Response-shape change: the returned WebChatTopic now includes
	// ConversationID because the store mints it.
	if promResp.ConversationID == "" {
		t.Error("promoteResponse.ConversationID is empty — P2 minting did not fire")
	}

	// Verify the conversations row exists and is kind=group.
	if promResp.ConversationID != "" {
		groupConv, err := s.GetConversation(ctx, promResp.ConversationID)
		if err != nil || groupConv == nil {
			t.Errorf("group conversation not found: %v", err)
		} else if groupConv.Kind != "group" {
			t.Errorf("conversation kind = %q, want 'group'", groupConv.Kind)
		}
	}

	// --- AC-96-1: read history on first attempt, no restart ---
	// This is the assertion that matters for mutation testing: without
	// minting (P2) or re-pointing (P1), the history endpoint either
	// returns 0 messages or a non-200 status — both are a failure.
	topicID := promResp.ID
	histPath := "/api/v1/chat/conversations/" + topicID + "/messages"
	rec = doRequest(t, srv, http.MethodGet, histPath, nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("history: expected 200, got %d: %s — promoted thread has no visible history", rec.Code, rec.Body.String())
	}

	var histResp chatHistoryResponse
	if err := json.NewDecoder(rec.Body).Decode(&histResp); err != nil {
		t.Fatalf("decode history: %v", err)
	}
	if len(histResp.Messages) != len(fixtures) {
		t.Fatalf("history returned %d messages, want %d — promoted messages are missing", len(histResp.Messages), len(fixtures))
	}

	// Verify every expected message appears, by id and by conversation_id.
	gotIDs := make(map[string]bool, len(histResp.Messages))
	for _, msg := range histResp.Messages {
		gotIDs[msg.ID] = true
		if msg.ConversationID != promResp.ConversationID {
			t.Errorf("message %s conversation_id = %q, want %q",
				msg.ID, msg.ConversationID, promResp.ConversationID)
		}
	}
	for _, wantID := range expectedIDs {
		if !gotIDs[wantID] {
			t.Errorf("expected message %s in promoted thread history, but it was missing", wantID)
		}
	}

	// Wildcard guard: the unrelated unstamped message must NOT have moved.
	// NOTE: this cannot detect a wildcard — directConvID is non-empty
	// throughout this test, so the `<> ''` guard is never exercised.
	// Real coverage: TestPromoteDM_WildcardGuard_UnresolvedDirectConversation.
	unrelatedFilter := store.MessageFilter{Channel: "web", ConversationID: testConvIDForKey(t, s, proj.ID, "some-other-thread")}
	unrelatedResult, unrelatedErr := s.ListMessages(ctx, unrelatedFilter, store.ListOptions{Limit: 10})
	if unrelatedErr != nil {
		t.Fatalf("ListMessages (unrelated): %v", unrelatedErr)
	}
	if len(unrelatedResult.Items) != 1 {
		t.Errorf("unrelated message count = %d, want 1 — wildcard guard failed", len(unrelatedResult.Items))
	} else if unrelatedResult.Items[0].ID != unrelatedMsgID {
		t.Errorf("unrelated message id = %q, want %q", unrelatedResult.Items[0].ID, unrelatedMsgID)
	}

	// --- AC-96-3: direct conversation unchanged (D-1 invariant) ---
	postConv, err := s.GetConversation(ctx, directConv.ID)
	if err != nil || postConv == nil {
		t.Fatalf("direct conversation disappeared: %v", err)
	}
	if postConv.Kind != "direct" {
		t.Errorf("direct conversation kind changed to %q", postConv.Kind)
	}
	if postConv.ExternalRef != dmKey {
		t.Errorf("direct conversation external_ref changed to %q", postConv.ExternalRef)
	}
	// Participant set must be identical.
	postParticipants, err := s.ListParticipants(ctx, directConv.ID)
	if err != nil {
		t.Fatalf("ListParticipants after: %v", err)
	}
	if len(prePromoteParticipants) != len(postParticipants) {
		t.Errorf("participant count changed: before=%d after=%d",
			len(prePromoteParticipants), len(postParticipants))
	}
	for i := range prePromoteParticipants {
		if i < len(postParticipants) && prePromoteParticipants[i].ID != postParticipants[i].ID {
			t.Errorf("participant[%d] changed: %s → %s",
				i, prePromoteParticipants[i].ID, postParticipants[i].ID)
		}
	}

	// --- AC-96-4: new DM to the same agent reuses the same direct conversation ---
	reusedConv, err := s.UpsertConversationByExternalRef(ctx, &store.Conversation{
		Kind:        "direct",
		Surface:     "native",
		ExternalRef: dmKey,
		DriftState:  "active",
	})
	if err != nil {
		t.Fatalf("UpsertConversation (re-DM): %v", err)
	}
	if reusedConv.ID != directConv.ID {
		t.Errorf("re-DM created new conversation %q, expected reuse of %q",
			reusedConv.ID, directConv.ID)
	}
}

// promoteDMThroughHandler creates a project, an agent with the slug
// promote-da-bot and a user<->agent DM with one message, promotes the DM
// through the promote endpoint and returns the store, the agent ID, the
// webchat store and the promote response.
func promoteDMThroughHandler(t *testing.T) (store.Store, string, WebChatStore, promoteResponse) {
	t.Helper()
	f := setupPromoteDM(t, time.Time{}, false)
	rec := f.promote(t)
	if rec.Code != http.StatusCreated {
		t.Fatalf("promote: expected 201, got %d: %s", rec.Code, rec.Body.String())
	}

	var promResp promoteResponse
	if err := json.NewDecoder(rec.Body).Decode(&promResp); err != nil {
		t.Fatalf("decode promote response: %v", err)
	}
	if promResp.ConversationID == "" {
		t.Fatal("promoteResponse.ConversationID is empty")
	}

	return f.s, f.agentID, f.wcs, promResp
}

// promoteDMFixture is a project, an agent with the slug promote-da-bot and
// a user<->agent DM with one message, ready to be promoted. lookupFault and
// faultSwitch are set only when the fixture was built with the agent lookup
// fault installed.
type promoteDMFixture struct {
	srv          *Server
	s            store.Store
	wcs          WebChatStore
	projectID    string
	agentID      string
	dmKey        string
	directConvID string
	lookupFault  *promoteAgentLookupFaultStore
	faultSwitch  *storeFaultSwitch
}

// promoteDMThreadName is the thread name every promoteDMFixture promote asks for.
const promoteDMThreadName = "Promote DA Thread"

// setupPromoteDM builds a promoteDMFixture whose agent has DeletedAt set to
// deletedAt (zero for a live agent). With withLookupFault, the agent lookup
// fault wrapper (promoteAgentLookupFaultStore) is installed on the server
// right after it is built, disarmed (installStoreFault).
func setupPromoteDM(t *testing.T, deletedAt time.Time, withLookupFault bool) *promoteDMFixture {
	t.Helper()
	srv, s := testServer(t)
	ctx := context.Background()
	agentID := tid("promote-da-agent")
	var lookupFault *promoteAgentLookupFaultStore
	var faultSwitch *storeFaultSwitch
	if withLookupFault {
		lookupFault, faultSwitch = installStoreFault(t, srv, func(inner store.Store, f *storeFaultSwitch) *promoteAgentLookupFaultStore {
			return &promoteAgentLookupFaultStore{Store: inner, fault: f, agentID: agentID}
		})
	}

	proj := &store.Project{
		ID: tid("promote-da-proj"), Name: "promote-da-proj", Slug: "promote-da-proj",
		Created: time.Now(), Updated: time.Now(),
	}
	if err := s.CreateProject(ctx, proj); err != nil {
		t.Fatalf("CreateProject: %v", err)
	}

	agent := &store.Agent{
		ID:        agentID,
		ProjectID: proj.ID,
		Name:      "Promote DA Bot",
		Slug:      "promote-da-bot",
		Phase:     "idle",
		OwnerID:   DevUserID,
		CreatedBy: DevUserID,
		DeletedAt: deletedAt,
	}
	if err := s.CreateAgent(ctx, agent); err != nil {
		t.Fatalf("CreateAgent: %v", err)
	}

	dbProvider, ok := s.(interface{ DB() *sql.DB })
	if !ok {
		t.Fatal("store does not expose DB()")
	}
	rawDB := dbProvider.DB()
	if rawDB == nil {
		t.Fatal("store DB() returned nil")
	}
	wcs := NewWebChatStore(rawDB, "sqlite")
	if err := wcs.Init(); err != nil {
		t.Fatalf("Init webchat store: %v", err)
	}
	srv.SetWebChatStore(wcs)

	dmKey := "dm:agent:" + agentID + ":user:" + DevUserID
	directConv, err := s.UpsertConversationByExternalRef(ctx, &store.Conversation{
		Kind:        "direct",
		Surface:     "native",
		ExternalRef: dmKey,
		DriftState:  "active",
	})
	if err != nil {
		t.Fatalf("UpsertConversation (DM): %v", err)
	}

	msg := &store.Message{
		ID:             tid("promote-da-msg"),
		ProjectID:      proj.ID,
		Sender:         "user:dev@localhost",
		SenderID:       DevUserID,
		Recipient:      "agent:" + agentID,
		Msg:            "hello agent",
		Type:           "chat",
		Channel:        "web",
		ConversationID: directConv.ID,
		DispatchState:  "dispatched",
		CreatedAt:      time.Now().UTC(),
	}
	if err := s.CreateMessage(ctx, msg); err != nil {
		t.Fatalf("CreateMessage: %v", err)
	}

	if err := wcs.UpsertDM(ctx, WebChatDM{
		ConversationKey: dmKey,
		ParticipantID:   DevUserID,
		PeerID:          agentID,
		PeerKind:        "agent",
	}); err != nil {
		t.Fatalf("UpsertDM: %v", err)
	}

	return &promoteDMFixture{srv: srv, s: s, wcs: wcs, projectID: proj.ID, agentID: agentID, dmKey: dmKey,
		directConvID: directConv.ID, lookupFault: lookupFault, faultSwitch: faultSwitch}
}

// promote posts the promote request for the fixture's DM as the dev user.
func (f *promoteDMFixture) promote(t *testing.T) *httptest.ResponseRecorder {
	t.Helper()
	return doRequest(t, f.srv, http.MethodPost, "/api/v1/chat/conversations/"+f.dmKey+"/promote",
		map[string]string{"name": promoteDMThreadName})
}

// checkNotPromoted checks the fixture's DM was left as it was: no thread
// with the requested name, the message still in the DM, and the direct
// conversation still direct. It reads through the fixture's own store.
func (f *promoteDMFixture) checkNotPromoted(t *testing.T, s store.Store) {
	t.Helper()
	ctx := context.Background()
	topics, err := f.wcs.ListTopics(ctx, f.projectID)
	if err != nil {
		t.Fatalf("ListTopics: %v", err)
	}
	for _, tp := range topics {
		if tp.Name == promoteDMThreadName {
			t.Errorf("a thread named %q was created", tp.Name)
		}
	}
	n, err := f.wcs.CountMessages(ctx, f.directConvID)
	if err != nil {
		t.Fatalf("CountMessages: %v", err)
	}
	if n != 1 {
		t.Errorf("DM message count = %d, want 1 (the message stays in the DM)", n)
	}
	conv, err := s.GetConversationByExternalRef(ctx, "native", f.dmKey)
	if err != nil {
		t.Fatalf("GetConversationByExternalRef: %v", err)
	}
	if conv.ID != f.directConvID || conv.Kind != "direct" {
		t.Errorf("direct conversation = %s (%s), want %s (direct)", conv.ID, conv.Kind, f.directConvID)
	}
}

// TestPromoteDM_Handler_SetsConversationDefaultAgentID is review round 2
// finding #3: round 1's TestPromoteDM_DualWrite_SetsConversationDefaultAgentID
// calls the *store* with DefaultAgentID already filled in, so it proves the
// SQL and nothing else — deleting handlers_chat_v2.go's
// `DefaultAgentID: agentID` (the actual wiring, at the promote HTTP
// handler) doesn't fail that test. This exercises the real promote
// endpoint end to end: POST the promote request for a user<->agent DM,
// then assert the promoted conversation's default_agent_id equals the
// agent's ID, the same way a promoted thread's default is expected to show
// up in `scion conversation show` (F1).
func TestPromoteDM_Handler_SetsConversationDefaultAgentID(t *testing.T) {
	s, agentID, _, promResp := promoteDMThroughHandler(t)
	ctx := context.Background()

	groupConv, err := s.GetConversation(ctx, promResp.ConversationID)
	if err != nil {
		t.Fatalf("GetConversation: %v", err)
	}
	if groupConv.DefaultAgentID == nil {
		t.Fatal("round-1 finding #4 (handler half): the promoted conversation's default_agent_id must be set")
	}
	if *groupConv.DefaultAgentID != agentID {
		t.Errorf("default_agent_id = %q, want %q", *groupConv.DefaultAgentID, agentID)
	}
}

// TestPromoteDM_Handler_StoresAgentSlugAsTopicDefault: promoting a DM
// stores the agent slug as the thread's default agent, the form group
// create stores (setGroupDefaultAgent). The agent ID as the owner value
// (conversations.default_agent_id) is checked by
// TestPromoteDM_Handler_SetsConversationDefaultAgentID; the topic's
// DefaultAgentID field is write-only and GetTopic does not read it back.
func TestPromoteDM_Handler_StoresAgentSlugAsTopicDefault(t *testing.T) {
	_, _, wcs, promResp := promoteDMThroughHandler(t)

	topic, err := wcs.GetTopic(context.Background(), promResp.ID)
	if err != nil {
		t.Fatalf("GetTopic: %v", err)
	}
	if topic == nil {
		t.Fatal("promoted topic not found")
	}
	if topic.DefaultAgent != "promote-da-bot" {
		t.Errorf("topic default_agent = %q, want the agent slug %q", topic.DefaultAgent, "promote-da-bot")
	}
	if promResp.DefaultAgent != "promote-da-bot" {
		t.Errorf("response defaultAgent = %q, want %q", promResp.DefaultAgent, "promote-da-bot")
	}
}

// TestPromoteDM_Handler_RefusesSoftDeletedAgent: promoting a DM whose agent
// is soft-deleted is answered 404 "agent not found", as handleAddParticipant
// answers a soft-deleted agent, and leaves the DM as it was.
func TestPromoteDM_Handler_RefusesSoftDeletedAgent(t *testing.T) {
	f := setupPromoteDM(t, time.Now().UTC(), false)
	rec := f.promote(t)
	if rec.Code != http.StatusNotFound {
		t.Fatalf("soft-deleted agent: promote status = %d, want 404: %s", rec.Code, rec.Body.String())
	}
	if body := rec.Body.String(); !strings.Contains(body, `"not_found"`) || !strings.Contains(body, "agent not found") {
		t.Errorf("soft-deleted agent: body = %s, want the not_found \"agent not found\" answer", body)
	}
	f.checkNotPromoted(t, f.s)
}

// promoteAgentLookupFaultStore is a switch-gated wrapper (installStoreFault).
// While its switch is armed, it fails every GetAgent call for agentID after
// the first one (the first is the project lookup from the DM key; the
// second is the promote handler's own agent lookup), and counts them.
type promoteAgentLookupFaultStore struct {
	store.Store
	fault   *storeFaultSwitch
	agentID string
	calls   int
}

var errPromoteAgentLookup = errors.New("test agent lookup fault")

func (w *promoteAgentLookupFaultStore) GetAgent(ctx context.Context, id string) (*store.Agent, error) {
	if !w.fault.Active() || id != w.agentID {
		return w.Store.GetAgent(ctx, id)
	}
	w.calls++
	if w.calls > 1 {
		return nil, errPromoteAgentLookup
	}
	return w.Store.GetAgent(ctx, id)
}

// TestPromoteDM_Handler_AgentLookupErrorRefused: when the promote handler's
// agent lookup fails, the promote is refused with the lookup error (500)
// and the DM is left as it was.
func TestPromoteDM_Handler_AgentLookupErrorRefused(t *testing.T) {
	f := setupPromoteDM(t, time.Time{}, true)
	f.faultSwitch.Arm()
	rec := f.promote(t)
	if rec.Code != http.StatusInternalServerError {
		t.Fatalf("agent lookup error: promote status = %d, want 500: %s", rec.Code, rec.Body.String())
	}
	if f.lookupFault.calls != 2 {
		t.Errorf("GetAgent calls for the agent = %d, want 2 (the project lookup, then the promote handler's lookup)", f.lookupFault.calls)
	}
	f.checkNotPromoted(t, f.s)
}

// TestDEF96_PromoteDM_Atomicity verifies AC-96-5: forcing a failure at the
// topic INSERT step rolls back the entire promotion — no conversation, no
// moved messages.
func TestDEF96_PromoteDM_Atomicity(t *testing.T) {
	srv, s := testServer(t)
	ctx := context.Background()

	proj := &store.Project{
		ID: tid("def96-atom"), Name: "def96-atom", Slug: "def96-atom",
		Created: time.Now(), Updated: time.Now(),
	}
	if err := s.CreateProject(ctx, proj); err != nil {
		t.Fatalf("CreateProject: %v", err)
	}

	agentID := tid("def96-atom-agent")
	agent := &store.Agent{
		ID: agentID, ProjectID: proj.ID, Name: "Atom Bot", Slug: "atom-bot",
		Phase: "idle", OwnerID: DevUserID, CreatedBy: DevUserID,
	}
	if err := s.CreateAgent(ctx, agent); err != nil {
		t.Fatalf("CreateAgent: %v", err)
	}

	dbProvider, ok := s.(interface{ DB() *sql.DB })
	if !ok {
		t.Fatal("store does not expose DB()")
	}
	rawDB := dbProvider.DB()
	wcs := NewWebChatStore(rawDB, "sqlite")
	if err := wcs.Init(); err != nil {
		t.Fatalf("Init: %v", err)
	}
	srv.SetWebChatStore(wcs)

	enableWriteDenySwitch(t, srv)

	dmKey := "dm:agent:" + agentID + ":user:" + DevUserID

	// Seed message.
	msg := &store.Message{
		ID: tid("def96-atom-msg"), ProjectID: proj.ID,
		Sender: "user:dev@localhost", SenderID: DevUserID,
		Recipient: "agent:" + agentID, Msg: "atomic test",
		Type: "chat", Channel: "web", ConversationID: testEnsureConvForKey(t, s, proj.ID, dmKey),
		DispatchState: "dispatched",
		CreatedAt:     time.Now().UTC(),
	}
	if err := s.CreateMessage(ctx, msg); err != nil {
		t.Fatalf("CreateMessage: %v", err)
	}

	if err := wcs.UpsertDM(ctx, WebChatDM{
		ConversationKey: dmKey, ParticipantID: DevUserID,
		PeerID: agentID, PeerKind: "agent",
	}); err != nil {
		t.Fatalf("UpsertDM: %v", err)
	}

	// Create a conflicting topic to trigger a unique constraint violation.
	if err := wcs.CreateTopic(ctx, WebChatTopic{
		ID: "def96-conflict", ProjectID: proj.ID, Name: "DEF96 Conflict",
		CreatedBy: "dev", CreatedAt: time.Now().UTC(),
	}); err != nil {
		t.Fatalf("CreateTopic (conflict): %v", err)
	}

	// Promote with the same name → conflict.
	rec := doRequest(t, srv, http.MethodPost,
		"/api/v1/chat/conversations/"+dmKey+"/promote",
		map[string]string{"name": "DEF96 Conflict"})
	if rec.Code != http.StatusConflict {
		t.Fatalf("expected 409, got %d: %s", rec.Code, rec.Body.String())
	}

	// Messages must still be under the old DM key (rollback).
	filter := store.MessageFilter{Channel: "web", ConversationID: testConvIDForKey(t, s, "", dmKey)}
	result, err := s.ListMessages(ctx, filter, store.ListOptions{Limit: 10})
	if err != nil {
		t.Fatalf("ListMessages: %v", err)
	}
	if len(result.Items) != 1 {
		t.Errorf("messages under dmKey = %d, want 1 (rollback failed)", len(result.Items))
	}
}

// failingConvLookupStore wraps a store.Store and makes GetConversationByExternalRef
// return a transient error (not ErrNotFound) so we can test the refusal path.
type failingConvLookupStore struct {
	store.Store
	err error
}

func (f *failingConvLookupStore) GetConversationByExternalRef(context.Context, string, string) (*store.Conversation, error) {
	return nil, f.err
}

// TestDEF96_PromoteDM_RefusesOnLookupError verifies that a transient error from
// GetConversationByExternalRef (not ErrNotFound) causes the promote handler to
// refuse with 503 rather than proceeding with directConvID = "".
//
// Proceeding would suppress the conversation_id arm of the WHERE clause,
// move ~0 rows via the legacy thread_id arm, delete the DM registry row,
// commit, and return 200 — destroying the DM irrecoverably. Refusal is the
// recoverable direction: the user retries and gets a correct promotion.
func TestDEF96_PromoteDM_RefusesOnLookupError(t *testing.T) {
	srv, s := testServer(t)
	ctx := context.Background()

	proj := &store.Project{
		ID: tid("def96-refuse"), Name: "def96-refuse", Slug: "def96-refuse",
		Created: time.Now(), Updated: time.Now(),
	}
	if err := s.CreateProject(ctx, proj); err != nil {
		t.Fatalf("CreateProject: %v", err)
	}

	agentID := tid("def96-refuse-agent")
	agent := &store.Agent{
		ID: agentID, ProjectID: proj.ID, Name: "Refuse Bot", Slug: "refuse-bot",
		Phase: "idle", OwnerID: DevUserID, CreatedBy: DevUserID,
	}
	if err := s.CreateAgent(ctx, agent); err != nil {
		t.Fatalf("CreateAgent: %v", err)
	}

	dbProvider, ok := s.(interface{ DB() *sql.DB })
	if !ok {
		t.Fatal("store does not expose DB()")
	}
	rawDB := dbProvider.DB()
	wcs := NewWebChatStore(rawDB, "sqlite")
	if err := wcs.Init(); err != nil {
		t.Fatalf("Init webchat store: %v", err)
	}
	srv.SetWebChatStore(wcs)
	enableWriteDenySwitch(t, srv)

	dmKey := "dm:agent:" + agentID + ":user:" + DevUserID

	// Create the direct conversation (so we know one exists).
	directConv, err := s.UpsertConversationByExternalRef(ctx, &store.Conversation{
		Kind: "direct", Surface: "native", ExternalRef: dmKey, DriftState: "active",
	})
	if err != nil {
		t.Fatalf("UpsertConversation: %v", err)
	}

	// Seed DM messages with conversation_id.
	for i, content := range []string{"hello", "reply"} {
		msg := &store.Message{
			ID:        tid(fmt.Sprintf("def96-refuse-msg-%d", i)),
			ProjectID: proj.ID, Sender: "user:dev@localhost", SenderID: DevUserID,
			Recipient: "agent:" + agentID, Msg: content, Type: "chat", Channel: "web",
			ConversationID: directConv.ID, DispatchState: "dispatched",
			CreatedAt: time.Now().UTC().Add(time.Duration(i) * time.Second),
		}
		if err := s.CreateMessage(ctx, msg); err != nil {
			t.Fatalf("CreateMessage[%d]: %v", i, err)
		}
	}

	// Register DM.
	if err := wcs.UpsertDM(ctx, WebChatDM{
		ConversationKey: dmKey, ParticipantID: DevUserID,
		PeerID: agentID, PeerKind: "agent",
	}); err != nil {
		t.Fatalf("UpsertDM: %v", err)
	}

	// Inject a transient error — NOT ErrNotFound.
	srv.store = &failingConvLookupStore{
		Store: s,
		err:   fmt.Errorf("connection reset by peer"),
	}

	// Attempt promotion — must be refused.
	rec := doRequest(t, srv, http.MethodPost,
		"/api/v1/chat/conversations/"+dmKey+"/promote",
		map[string]string{"name": "Should Fail"})

	if rec.Code == http.StatusCreated {
		t.Fatal("promote returned 201 — transient lookup error was silently swallowed")
	}
	if rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("expected 503, got %d: %s", rec.Code, rec.Body.String())
	}

	// The DM registry row must still exist — this is the row whose deletion
	// makes the failure irrecoverable.
	dms, err := wcs.ListDMs(ctx, DevUserID)
	if err != nil {
		t.Fatalf("ListDMs: %v", err)
	}
	dmFound := false
	for _, dm := range dms {
		if dm.ConversationKey == dmKey {
			dmFound = true
			break
		}
	}
	if !dmFound {
		t.Error("DM registry row was deleted despite lookup failure — irrecoverable data loss")
	}

	// No promoted topic should have been created. The project may already have
	// a default "General" topic from hub setup, so count before vs after.
	topics, err := wcs.ListTopics(ctx, proj.ID)
	if err != nil {
		t.Fatalf("ListTopics: %v", err)
	}
	for _, tp := range topics {
		if tp.Name == "Should Fail" {
			t.Error("promoted topic 'Should Fail' exists despite refusal")
		}
	}

	// Messages must not have moved.
	// Restore original store for the query.
	srv.store = s
	filter := store.MessageFilter{Channel: "web", ConversationID: testConvIDForKey(t, s, "", dmKey)}
	result, err := s.ListMessages(ctx, filter, store.ListOptions{Limit: 10})
	if err != nil {
		t.Fatalf("ListMessages: %v", err)
	}
	if len(result.Items) != 2 {
		t.Errorf("messages under dmKey = %d, want 2 — messages were moved despite refusal", len(result.Items))
	}
	for _, msg := range result.Items {
		if msg.ConversationID != directConv.ID {
			t.Errorf("message %s conversation_id = %q, want %q — re-keyed despite refusal",
				msg.ID, msg.ConversationID, directConv.ID)
		}
	}
}

// TestDEF96_PromoteDM_ProceedsOnErrNotFound verifies that when
// GetConversationByExternalRef returns store.ErrNotFound (pre-conversation-model
// hub, no direct conversation exists), promotion proceeds via the legacy
// thread_id arm and succeeds.
//
// This is the counterpart to TestDEF96_PromoteDM_RefusesOnLookupError: the
// switch now has two arms with asymmetric failure modes, and both need coverage.
// Without this test, a future edit that wraps ErrNotFound with %v instead of %w,
// or returns a different sentinel on miss, would silently cause every promotion
// on a pre-conversation-model hub to return 503 — and no test would go red.
func TestDEF96_PromoteDM_ProceedsOnErrNotFound(t *testing.T) {
	srv, s := testServer(t)
	ctx := context.Background()

	proj := &store.Project{
		ID: tid("def96-notfound"), Name: "def96-notfound", Slug: "def96-notfound",
		Created: time.Now(), Updated: time.Now(),
	}
	if err := s.CreateProject(ctx, proj); err != nil {
		t.Fatalf("CreateProject: %v", err)
	}

	agentID := tid("def96-nf-agent")
	agent := &store.Agent{
		ID: agentID, ProjectID: proj.ID, Name: "NotFound Bot", Slug: "notfound-bot",
		Phase: "idle", OwnerID: DevUserID, CreatedBy: DevUserID,
	}
	if err := s.CreateAgent(ctx, agent); err != nil {
		t.Fatalf("CreateAgent: %v", err)
	}

	dbProvider, ok := s.(interface{ DB() *sql.DB })
	if !ok {
		t.Fatal("store does not expose DB()")
	}
	rawDB := dbProvider.DB()
	wcs := NewWebChatStore(rawDB, "sqlite")
	if err := wcs.Init(); err != nil {
		t.Fatalf("Init webchat store: %v", err)
	}
	srv.SetWebChatStore(wcs)
	enableWriteDenySwitch(t, srv)

	dmKey := "dm:agent:" + agentID + ":user:" + DevUserID

	// Register DM (with no backing conversation record).
	if err := wcs.UpsertDM(ctx, WebChatDM{
		ConversationKey: dmKey, ParticipantID: DevUserID,
		PeerID: agentID, PeerKind: "agent",
	}); err != nil {
		t.Fatalf("UpsertDM: %v", err)
	}

	// Inject ErrNotFound — promotion must still proceed and create the topic
	// (with 0 migrated messages, since messages.thread_id and its legacy
	// PromoteDM fallback arm were removed in P6).
	srv.store = &failingConvLookupStore{
		Store: s,
		err:   store.ErrNotFound,
	}

	// Promotion must succeed.
	rec := doRequest(t, srv, http.MethodPost,
		"/api/v1/chat/conversations/"+dmKey+"/promote",
		map[string]string{"name": "Legacy Promote"})

	if rec.Code != http.StatusCreated {
		t.Fatalf("expected 201, got %d: %s — ErrNotFound was not treated as proceed",
			rec.Code, rec.Body.String())
	}

	var promResp promoteResponse
	if err := json.NewDecoder(rec.Body).Decode(&promResp); err != nil {
		t.Fatalf("decode promote response: %v", err)
	}
	if promResp.MessageCount != 0 {
		t.Fatalf("messageCount = %d, want 0", promResp.MessageCount)
	}
	if promResp.ID == "" {
		t.Fatalf("expected non-empty promoted topic ID")
	}
}

// ---------------------------------------------------------------------------
// History pagination (#1027)
// ---------------------------------------------------------------------------

// seedHistoryMessages inserts n web-channel messages into the given thread,
// one second apart so the keyset ordering (created DESC, id DESC) is stable.
// It returns the message contents in chronological order (oldest first).
func seedHistoryMessages(t *testing.T, s store.Store, projectID, threadID string, n int) []string {
	t.Helper()
	ctx := context.Background()
	var convID string
	if conv, err := s.GetConversationByExternalRef(ctx, "native", fmt.Sprintf("thread:%s:%s", projectID, threadID)); err == nil && conv != nil {
		convID = conv.ID
	}
	base := time.Now().UTC().Add(-time.Duration(n) * time.Second)
	contents := make([]string, 0, n)
	for i := 0; i < n; i++ {
		content := fmt.Sprintf("message-%03d", i)
		msg := &store.Message{
			ID:             tid(threadID + "-msg-" + content),
			ProjectID:      projectID,
			Sender:         "user:dev",
			SenderID:       DevUserID,
			Recipient:      "thread:" + threadID,
			Msg:            content,
			Type:           messages.TypeChat,
			Channel:        "web",
			ConversationID: convID,
			CreatedAt:      base.Add(time.Duration(i) * time.Second),
		}
		if err := s.CreateMessage(ctx, msg); err != nil {
			t.Fatalf("CreateMessage(%s): %v", content, err)
		}
		contents = append(contents, content)
	}
	return contents
}

// The client sends the pagination cursor as ?cursor= (chat-thread.ts
// fetchHistoryV2). When the handler read a different parameter the cursor was
// silently dropped and every page returned the same newest window, so
// scrollback never advanced past the first page (#1027). Paginating twice is
// the only way to catch that: a single-page assertion passes either way.
func TestChatV2_History_CursorPaginatesToOlderMessages(t *testing.T) {
	srv, s, wcs, proj, db := setupSendTest(t)
	ctx := context.Background()

	topicID := tid("topic-history-paginate")
	if err := wcs.CreateTopic(ctx, WebChatTopic{
		ID:        topicID,
		ProjectID: proj.ID,
		Name:      "history-paginate",
		CreatedBy: "dev",
		CreatedAt: time.Now().UTC(),
	}); err != nil {
		t.Fatalf("CreateTopic: %v", err)
	}
	setTopicConversationID(t, db, s, topicID, proj.ID)

	// More than one default page (50) so a second page must exist.
	const total = 120
	seedHistoryMessages(t, s, proj.ID, topicID, total)

	fetch := func(cursor string) chatHistoryResponse {
		t.Helper()
		path := "/api/v1/chat/conversations/" + topicID + "/messages?limit=50"
		if cursor != "" {
			path += "&cursor=" + url.QueryEscape(cursor)
		}
		rec := doRequest(t, srv, http.MethodGet, path, nil)
		if rec.Code != http.StatusOK {
			t.Fatalf("GET %s: expected 200, got %d: %s", path, rec.Code, rec.Body.String())
		}
		var resp chatHistoryResponse
		if err := json.NewDecoder(rec.Body).Decode(&resp); err != nil {
			t.Fatalf("decode: %v", err)
		}
		return resp
	}

	first := fetch("")
	if len(first.Messages) != 50 {
		t.Fatalf("first page: got %d messages, want 50", len(first.Messages))
	}
	if first.NextCursor == "" {
		t.Fatalf("first page: expected a nextCursor with %d messages seeded", total)
	}
	// Newest first: the last seeded message heads the first page.
	if got, want := first.Messages[0].Msg, fmt.Sprintf("message-%03d", total-1); got != want {
		t.Errorf("first page head = %q, want %q", got, want)
	}

	second := fetch(first.NextCursor)
	if len(second.Messages) != 50 {
		t.Fatalf("second page: got %d messages, want 50", len(second.Messages))
	}

	// The second page must be disjoint from the first...
	firstIDs := make(map[string]bool, len(first.Messages))
	for _, m := range first.Messages {
		firstIDs[m.ID] = true
	}
	for _, m := range second.Messages {
		if firstIDs[m.ID] {
			t.Fatalf("second page repeats message %q from the first page — cursor was ignored", m.Msg)
		}
	}

	// ...and strictly older than it.
	oldestOnFirst := first.Messages[len(first.Messages)-1].CreatedAt
	newestOnSecond := second.Messages[0].CreatedAt
	if !newestOnSecond.Before(oldestOnFirst) {
		t.Errorf("second page is not older: newest=%s, oldest on first page=%s", newestOnSecond, oldestOnFirst)
	}
	if got, want := second.Messages[0].Msg, fmt.Sprintf("message-%03d", total-51); got != want {
		t.Errorf("second page head = %q, want %q", got, want)
	}

	// A third page walks the tail: 120 seeded, 100 consumed, 20 left.
	third := fetch(second.NextCursor)
	if len(third.Messages) != 20 {
		t.Fatalf("third page: got %d messages, want 20", len(third.Messages))
	}
	if got, want := third.Messages[len(third.Messages)-1].Msg, "message-000"; got != want {
		t.Errorf("third page tail = %q, want %q (oldest message unreachable)", got, want)
	}
	if third.NextCursor != "" {
		t.Errorf("third page: expected no nextCursor, got %q", third.NextCursor)
	}
}

func TestChatV2_History_AroundReturnsAdjacentMessages(t *testing.T) {
	srv, s, wcs, proj, db := setupSendTest(t)
	ctx := context.Background()

	topicID := tid("topic-history-around")
	if err := wcs.CreateTopic(ctx, WebChatTopic{
		ID:        topicID,
		ProjectID: proj.ID,
		Name:      "history-around",
		CreatedBy: "dev",
		CreatedAt: time.Now().UTC(),
	}); err != nil {
		t.Fatalf("CreateTopic: %v", err)
	}
	setTopicConversationID(t, db, s, topicID, proj.ID)

	seedHistoryMessages(t, s, proj.ID, topicID, 11)
	anchorID := tid(topicID + "-msg-message-005")
	path := "/api/v1/chat/conversations/" + topicID + "/messages?limit=5&around=" + url.QueryEscape(anchorID)
	rec := doRequest(t, srv, http.MethodGet, path, nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("GET %s: expected 200, got %d: %s", path, rec.Code, rec.Body.String())
	}

	var resp chatHistoryResponse
	if err := json.NewDecoder(rec.Body).Decode(&resp); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if got, want := len(resp.Messages), 5; got != want {
		t.Fatalf("message count = %d, want %d", got, want)
	}

	want := []string{"message-007", "message-006", "message-005", "message-004", "message-003"}
	for i, msg := range resp.Messages {
		if msg.Msg != want[i] {
			t.Errorf("message[%d] = %q, want %q", i, msg.Msg, want[i])
		}
	}
	if resp.NextCursor == "" {
		t.Error("expected nextCursor for messages older than the around window")
	}
}

func TestChatV2_History_AroundRejectsMessageFromAnotherConversation(t *testing.T) {
	srv, s, wcs, proj, db := setupSendTest(t)
	ctx := context.Background()

	createTopic := func(name string) string {
		t.Helper()
		topicID := tid("topic-history-around-" + name)
		if err := wcs.CreateTopic(ctx, WebChatTopic{
			ID:        topicID,
			ProjectID: proj.ID,
			Name:      name,
			CreatedBy: "dev",
			CreatedAt: time.Now().UTC(),
		}); err != nil {
			t.Fatalf("CreateTopic(%s): %v", name, err)
		}
		setTopicConversationID(t, db, s, topicID, proj.ID)
		return topicID
	}

	requestedTopicID := createTopic("requested")
	foreignTopicID := createTopic("foreign")
	seedHistoryMessages(t, s, proj.ID, foreignTopicID, 1)
	foreignMessageID := tid(foreignTopicID + "-msg-message-000")

	path := "/api/v1/chat/conversations/" + requestedTopicID + "/messages?around=" + url.QueryEscape(foreignMessageID)
	rec := doRequest(t, srv, http.MethodGet, path, nil)
	if rec.Code != http.StatusNotFound {
		t.Fatalf("GET %s: expected 404, got %d: %s", path, rec.Code, rec.Body.String())
	}
}

// ---------------------------------------------------------------------------
// Phase-3: Edit/Delete endpoint tests
// ---------------------------------------------------------------------------

// setupEditDeleteTest creates a project, topic, webchat store, and a user
// message for edit/delete testing. It wires the webchat store to the same
// underlying database as the ent store so that UpdateMessageContent (raw SQL)
// can see messages created through the ent store — matching production wiring.
// Returns the server, store, webchat store, topic ID, message ID, and project ID.
func setupEditDeleteTest(t *testing.T) (*Server, store.Store, WebChatStore, string, string, string) {
	t.Helper()
	srv, s := testServer(t)
	ctx := context.Background()

	proj := &store.Project{ID: tid("send-test"), Name: "send-test", Slug: "send-test", Created: time.Now(), Updated: time.Now()}
	if err := s.CreateProject(ctx, proj); err != nil {
		t.Fatalf("CreateProject: %v", err)
	}

	// Use the ent store's underlying DB so UpdateMessageContent can reach
	// messages created via s.CreateMessage — same wiring as production.
	dbProvider, ok := s.(interface{ DB() *sql.DB })
	if !ok {
		t.Fatal("store does not expose DB()")
	}
	rawDB := dbProvider.DB()
	if rawDB == nil {
		t.Fatal("store DB() returned nil")
	}
	wcs := NewWebChatStore(rawDB, "sqlite")
	if err := wcs.Init(); err != nil {
		t.Fatalf("Init webchat store: %v", err)
	}
	srv.SetWebChatStore(wcs)

	topicID := tid("topic-editdel")
	if err := wcs.CreateTopic(ctx, WebChatTopic{
		ID:        topicID,
		ProjectID: proj.ID,
		Name:      "edit-delete-test",
		CreatedBy: "dev",
		CreatedAt: time.Now().UTC(),
	}); err != nil {
		t.Fatalf("CreateTopic: %v", err)
	}
	setTopicConversationID(t, rawDB, s, topicID, proj.ID)
	convID := topicConversationID(t, wcs, topicID)

	// Create a message owned by the dev user.
	now := time.Now().UTC()
	msgID := tid("msg-editdel")
	storeMsg := &store.Message{
		ID:             msgID,
		ProjectID:      proj.ID,
		Sender:         "user:dev@localhost",
		SenderID:       DevUserID,
		Recipient:      "thread:" + topicID,
		Msg:            "original content",
		Type:           "chat",
		Channel:        "web",
		ConversationID: convID,
		CreatedAt:      now,
	}
	if err := s.CreateMessage(ctx, storeMsg); err != nil {
		t.Fatalf("CreateMessage: %v", err)
	}

	return srv, s, wcs, topicID, msgID, proj.ID
}

func TestChatV2_Edit_HappyPath(t *testing.T) {
	srv, s, wcs, topicID, msgID, _ := setupEditDeleteTest(t)
	ctx := context.Background()

	body := map[string]string{"content": "updated content"}
	rec := doRequest(t, srv, http.MethodPut,
		"/api/v1/chat/conversations/"+topicID+"/messages/"+msgID, body)
	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d: %s", rec.Code, rec.Body.String())
	}

	var resp map[string]interface{}
	if err := json.NewDecoder(rec.Body).Decode(&resp); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if resp["messageId"] != msgID {
		t.Errorf("messageId = %v, want %v", resp["messageId"], msgID)
	}
	if resp["content"] != "updated content" {
		t.Errorf("content = %v, want %q", resp["content"], "updated content")
	}
	if resp["editedAt"] == nil {
		t.Error("editedAt should be set")
	}

	// Verify the message content was actually updated in the store.
	msg, err := s.GetMessage(ctx, msgID)
	if err != nil {
		t.Fatalf("GetMessage: %v", err)
	}
	if msg.Msg != "updated content" {
		t.Errorf("persisted content = %q, want %q", msg.Msg, "updated content")
	}

	// Verify edited_at was recorded in extensions.
	exts, err := wcs.GetMessageExts(ctx, []string{msgID})
	if err != nil {
		t.Fatalf("GetMessageExts: %v", err)
	}
	ext, ok := exts[msgID]
	if !ok {
		t.Fatal("expected extension for message")
	}
	if ext.EditedAt == nil {
		t.Error("expected editedAt to be set in extensions")
	}
}

func TestChatV2_Edit_NonOwner_Forbidden(t *testing.T) {
	srv, s, _, topicID, _, projID := setupEditDeleteTest(t)
	ctx := context.Background()

	// Create a message from a different user.
	otherUserID := "aaaaaaaa-aaaa-aaaa-aaaa-aaaaaaaaaaaa"
	otherMsgID := tid("msg-other-edit")
	otherMsg := &store.Message{
		ID:             otherMsgID,
		ProjectID:      projID,
		Sender:         "user:other@localhost",
		SenderID:       otherUserID,
		Recipient:      "thread:" + topicID,
		Msg:            "other user message",
		Type:           "chat",
		Channel:        "web",
		ConversationID: testEnsureConvForKey(t, s, projID, topicID),
		CreatedAt:      time.Now().UTC(),
	}
	if err := s.CreateMessage(ctx, otherMsg); err != nil {
		t.Fatalf("CreateMessage: %v", err)
	}

	// DevUser tries to edit another user's message — should get 403.
	body := map[string]string{"content": "hacked content"}
	rec := doRequest(t, srv, http.MethodPut,
		"/api/v1/chat/conversations/"+topicID+"/messages/"+otherMsgID, body)
	if rec.Code != http.StatusForbidden {
		t.Errorf("expected 403 for non-owner edit, got %d: %s", rec.Code, rec.Body.String())
	}
}

func TestChatV2_Edit_AgentReplied_Conflict(t *testing.T) {
	srv, s, wcs, topicID, msgID, projID := setupEditDeleteTest(t)
	ctx := context.Background()

	// Create an agent reply after the user's message.
	agentMsgID := tid("msg-agent-reply")
	agentMsg := &store.Message{
		ID:             agentMsgID,
		ProjectID:      projID,
		Sender:         "agent:helper-bot",
		SenderID:       tid("agent-helper"),
		Recipient:      "user:dev@localhost",
		Msg:            "I can help with that",
		Type:           "assistant-reply",
		Channel:        "web",
		ConversationID: topicConversationID(t, wcs, topicID),
		CreatedAt:      time.Now().UTC().Add(1 * time.Second),
	}
	if err := s.CreateMessage(ctx, agentMsg); err != nil {
		t.Fatalf("CreateMessage (agent reply): %v", err)
	}

	// Attempt to edit — should get 409 because an agent has replied.
	body := map[string]string{"content": "too late to edit"}
	rec := doRequest(t, srv, http.MethodPut,
		"/api/v1/chat/conversations/"+topicID+"/messages/"+msgID, body)
	if rec.Code != http.StatusConflict {
		t.Errorf("expected 409 when agent has replied, got %d: %s", rec.Code, rec.Body.String())
	}
}

func TestChatV2_Edit_ConversationKeyMismatch(t *testing.T) {
	srv, _, _, _, msgID, _ := setupEditDeleteTest(t)

	// Try to edit the message using a wrong conversation key.
	body := map[string]string{"content": "wrong conversation"}
	rec := doRequest(t, srv, http.MethodPut,
		"/api/v1/chat/conversations/wrong-topic-id/messages/"+msgID, body)
	// Should be rejected — message does not belong to this conversation.
	if rec.Code != http.StatusBadRequest && rec.Code != http.StatusNotFound {
		t.Errorf("expected 400 or 404 for conversation key mismatch, got %d: %s", rec.Code, rec.Body.String())
	}
}

func TestChatV2_Delete_HappyPath(t *testing.T) {
	srv, _, wcs, topicID, msgID, _ := setupEditDeleteTest(t)
	ctx := context.Background()

	rec := doRequest(t, srv, http.MethodDelete,
		"/api/v1/chat/conversations/"+topicID+"/messages/"+msgID, nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d: %s", rec.Code, rec.Body.String())
	}

	var resp map[string]interface{}
	if err := json.NewDecoder(rec.Body).Decode(&resp); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if resp["messageId"] != msgID {
		t.Errorf("messageId = %v, want %v", resp["messageId"], msgID)
	}
	if resp["deletedAt"] == nil {
		t.Error("deletedAt should be set")
	}

	// Verify the extension has deletedAt set.
	exts, err := wcs.GetMessageExts(ctx, []string{msgID})
	if err != nil {
		t.Fatalf("GetMessageExts: %v", err)
	}
	ext, ok := exts[msgID]
	if !ok {
		t.Fatal("expected extension for message")
	}
	if ext.DeletedAt == nil {
		t.Error("expected deletedAt to be set in extensions")
	}
}

func TestChatV2_Delete_NonOwner_Forbidden(t *testing.T) {
	srv, s, _, topicID, _, projID := setupEditDeleteTest(t)
	ctx := context.Background()

	// Create a message from a different user.
	otherUserID := "bbbbbbbb-bbbb-bbbb-bbbb-bbbbbbbbbbbb"
	otherMsgID := tid("msg-other-del")
	otherMsg := &store.Message{
		ID:             otherMsgID,
		ProjectID:      projID,
		Sender:         "user:other@localhost",
		SenderID:       otherUserID,
		Recipient:      "thread:" + topicID,
		Msg:            "other user message",
		Type:           "chat",
		Channel:        "web",
		ConversationID: testEnsureConvForKey(t, s, projID, topicID),
		CreatedAt:      time.Now().UTC(),
	}
	if err := s.CreateMessage(ctx, otherMsg); err != nil {
		t.Fatalf("CreateMessage: %v", err)
	}

	// DevUser tries to delete another user's message — should get 403.
	rec := doRequest(t, srv, http.MethodDelete,
		"/api/v1/chat/conversations/"+topicID+"/messages/"+otherMsgID, nil)
	if rec.Code != http.StatusForbidden {
		t.Errorf("expected 403 for non-owner delete, got %d: %s", rec.Code, rec.Body.String())
	}
}

func TestChatV2_Delete_AgentReplied_Conflict(t *testing.T) {
	srv, s, wcs, topicID, msgID, projID := setupEditDeleteTest(t)
	ctx := context.Background()

	// Create an agent reply after the user's message.
	agentMsgID := tid("msg-agent-reply-del")
	agentMsg := &store.Message{
		ID:             agentMsgID,
		ProjectID:      projID,
		Sender:         "agent:helper-bot",
		SenderID:       tid("agent-helper-del"),
		Recipient:      "user:dev@localhost",
		Msg:            "I responded already",
		Type:           "assistant-reply",
		Channel:        "web",
		ConversationID: topicConversationID(t, wcs, topicID),
		CreatedAt:      time.Now().UTC().Add(1 * time.Second),
	}
	if err := s.CreateMessage(ctx, agentMsg); err != nil {
		t.Fatalf("CreateMessage (agent reply): %v", err)
	}

	// Attempt to delete — should get 409.
	rec := doRequest(t, srv, http.MethodDelete,
		"/api/v1/chat/conversations/"+topicID+"/messages/"+msgID, nil)
	if rec.Code != http.StatusConflict {
		t.Errorf("expected 409 when agent has replied, got %d: %s", rec.Code, rec.Body.String())
	}
}

func TestChatV2_Delete_ContentBlankedInHistory(t *testing.T) {
	srv, _, wcs, topicID, msgID, _ := setupEditDeleteTest(t)
	ctx := context.Background()

	// Soft-delete the message.
	now := time.Now().UTC()
	if err := wcs.SetMessageDeleted(ctx, msgID, now); err != nil {
		t.Fatalf("SetMessageDeleted: %v", err)
	}

	// Fetch history.
	rec := doRequest(t, srv, http.MethodGet,
		"/api/v1/chat/conversations/"+topicID+"/messages", nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d: %s", rec.Code, rec.Body.String())
	}

	var resp chatHistoryResponse
	if err := json.NewDecoder(rec.Body).Decode(&resp); err != nil {
		t.Fatalf("decode: %v", err)
	}

	// Find the deleted message in the response.
	var found bool
	for _, m := range resp.Messages {
		if m.ID == msgID {
			found = true
			if m.Msg != "" {
				t.Errorf("deleted message content should be blank, got %q", m.Msg)
			}
		}
	}
	if !found {
		t.Error("deleted message not found in history response")
	}

	// Verify the extension has deletedAt.
	if ext, ok := resp.MessageExtensions[msgID]; !ok || ext.DeletedAt == nil {
		t.Error("expected deletedAt in message extensions for deleted message")
	}
}

// A human sender that floods a thread is cut off with a retryable 429 rather
// than being allowed to fill the conversation, and the cut-off lifts as soon
// as tokens refill (#1054).
func TestChatV2_Send_RateLimitsFloodingHuman(t *testing.T) {
	srv, s, wcs, proj, db := setupSendTest(t)
	ctx := context.Background()

	topicID := tid("topic-ratelimit")
	if err := wcs.CreateTopic(ctx, WebChatTopic{
		ID:        topicID,
		ProjectID: proj.ID,
		Name:      "flooded",
		CreatedBy: "dev",
		CreatedAt: time.Now().UTC(),
	}); err != nil {
		t.Fatalf("CreateTopic: %v", err)
	}
	setTopicConversationID(t, db, s, topicID, proj.ID)

	// Production limits, test clock: the real 30/min ceiling without a real
	// minute of waiting.
	clock := newTestClock()
	srv.chatSendLimiter = newChatSendLimiterWithClock(clock.Now)

	path := "/api/v1/chat/conversations/" + topicID + "/messages"
	for i := range chatSendHumanRatePerMinute {
		rec := doRequest(t, srv, http.MethodPost, path, map[string]string{"content": "flood"})
		if rec.Code != http.StatusCreated {
			t.Fatalf("send %d: expected 201, got %d: %s", i+1, rec.Code, rec.Body.String())
		}
	}

	rec := doRequest(t, srv, http.MethodPost, path, map[string]string{"content": "one too many"})
	if rec.Code != http.StatusTooManyRequests {
		t.Fatalf("send %d: expected 429, got %d: %s",
			chatSendHumanRatePerMinute+1, rec.Code, rec.Body.String())
	}
	retryAfter := rec.Header().Get("Retry-After")
	if retryAfter == "" {
		t.Error("a rate-limited send must say when to retry (Retry-After header missing)")
	} else if secs, err := strconv.Atoi(retryAfter); err != nil || secs < 1 {
		t.Errorf("Retry-After = %q, want a positive number of seconds", retryAfter)
	}
	if !strings.Contains(rec.Body.String(), ErrCodeRateLimited) {
		t.Errorf("expected a %q error code in the body, got %s", ErrCodeRateLimited, rec.Body.String())
	}
	// The delay belongs in the body as well as the header: no current client
	// reads Retry-After, so the message text is the signal that gets seen.
	if want := "retry in " + retryAfter + "s"; !strings.Contains(rec.Body.String(), want) {
		t.Errorf("expected the body to carry the retry delay %q, got %s", want, rec.Body.String())
	}

	// The refusal is transient: at 30/min a token accrues every 2 seconds.
	clock.Advance(2 * time.Second)
	rec = doRequest(t, srv, http.MethodPost, path, map[string]string{"content": "after backoff"})
	if rec.Code != http.StatusCreated {
		t.Fatalf("expected the send to succeed after backing off, got %d: %s", rec.Code, rec.Body.String())
	}
}

// ---------------------------------------------------------------------------
// Issue #1055: Idempotency key on send
// ---------------------------------------------------------------------------

func TestChatV2_Send_IdempotencyKey_DeduplicatesSend(t *testing.T) {
	srv, s, wcs, proj, db := setupSendTest(t)
	ctx := context.Background()

	// Create a topic.
	topicID := tid("topic-idem-1")
	if err := wcs.CreateTopic(ctx, WebChatTopic{
		ID:        topicID,
		ProjectID: proj.ID,
		Name:      "idempotency-test",
		CreatedBy: "dev",
		CreatedAt: time.Now().UTC(),
	}); err != nil {
		t.Fatalf("CreateTopic: %v", err)
	}
	setTopicConversationID(t, db, s, topicID, proj.ID)

	path := "/api/v1/chat/conversations/" + topicID + "/messages"
	idemKey := "test-idempotency-key-123"

	// First send — should create the message (201).
	body1 := map[string]string{"content": "idempotent message", "idempotency_key": idemKey}
	rec1 := doRequest(t, srv, http.MethodPost, path, body1)
	if rec1.Code != http.StatusCreated {
		t.Fatalf("first send: expected 201, got %d: %s", rec1.Code, rec1.Body.String())
	}

	var resp1 chatMessageResponse
	if err := json.NewDecoder(rec1.Body).Decode(&resp1); err != nil {
		t.Fatalf("decode first response: %v", err)
	}
	if resp1.ID == "" {
		t.Fatal("first send: expected non-empty message ID")
	}

	// Second send with the same idempotency key — should return 200 with the same ID.
	body2 := map[string]string{"content": "idempotent message", "idempotency_key": idemKey}
	rec2 := doRequest(t, srv, http.MethodPost, path, body2)
	if rec2.Code != http.StatusOK {
		t.Fatalf("second send: expected 200, got %d: %s", rec2.Code, rec2.Body.String())
	}

	var resp2 chatMessageResponse
	if err := json.NewDecoder(rec2.Body).Decode(&resp2); err != nil {
		t.Fatalf("decode second response: %v", err)
	}
	if resp2.ID != resp1.ID {
		t.Errorf("expected same message ID %q on duplicate, got %q", resp1.ID, resp2.ID)
	}
}

func TestChatV2_Send_DifferentIdempotencyKeys_CreateSeparateMessages(t *testing.T) {
	srv, s, wcs, proj, db := setupSendTest(t)
	ctx := context.Background()

	topicID := tid("topic-idem-2")
	if err := wcs.CreateTopic(ctx, WebChatTopic{
		ID:        topicID,
		ProjectID: proj.ID,
		Name:      "idempotency-diff",
		CreatedBy: "dev",
		CreatedAt: time.Now().UTC(),
	}); err != nil {
		t.Fatalf("CreateTopic: %v", err)
	}
	setTopicConversationID(t, db, s, topicID, proj.ID)

	path := "/api/v1/chat/conversations/" + topicID + "/messages"

	// Two sends with different keys should create two distinct messages.
	body1 := map[string]string{"content": "first message", "idempotency_key": "key-a"}
	rec1 := doRequest(t, srv, http.MethodPost, path, body1)
	if rec1.Code != http.StatusCreated {
		t.Fatalf("first send: expected 201, got %d", rec1.Code)
	}
	var resp1 chatMessageResponse
	_ = json.NewDecoder(rec1.Body).Decode(&resp1)

	body2 := map[string]string{"content": "second message", "idempotency_key": "key-b"}
	rec2 := doRequest(t, srv, http.MethodPost, path, body2)
	if rec2.Code != http.StatusCreated {
		t.Fatalf("second send: expected 201, got %d", rec2.Code)
	}
	var resp2 chatMessageResponse
	_ = json.NewDecoder(rec2.Body).Decode(&resp2)

	if resp1.ID == resp2.ID {
		t.Errorf("different idempotency keys should produce different message IDs, both got %q", resp1.ID)
	}
}

func TestChatV2_Send_NoIdempotencyKey_AlwaysCreates(t *testing.T) {
	srv, s, wcs, proj, db := setupSendTest(t)
	ctx := context.Background()

	topicID := tid("topic-idem-3")
	if err := wcs.CreateTopic(ctx, WebChatTopic{
		ID:        topicID,
		ProjectID: proj.ID,
		Name:      "no-idem-key",
		CreatedBy: "dev",
		CreatedAt: time.Now().UTC(),
	}); err != nil {
		t.Fatalf("CreateTopic: %v", err)
	}
	setTopicConversationID(t, db, s, topicID, proj.ID)

	path := "/api/v1/chat/conversations/" + topicID + "/messages"

	// Without an idempotency key, each send creates a new message.
	body := map[string]string{"content": "same content, no key"}
	rec1 := doRequest(t, srv, http.MethodPost, path, body)
	if rec1.Code != http.StatusCreated {
		t.Fatalf("first send: expected 201, got %d", rec1.Code)
	}
	var resp1 chatMessageResponse
	_ = json.NewDecoder(rec1.Body).Decode(&resp1)

	rec2 := doRequest(t, srv, http.MethodPost, path, body)
	if rec2.Code != http.StatusCreated {
		t.Fatalf("second send: expected 201, got %d", rec2.Code)
	}
	var resp2 chatMessageResponse
	_ = json.NewDecoder(rec2.Body).Decode(&resp2)

	if resp1.ID == resp2.ID {
		t.Errorf("sends without idempotency key should create distinct messages, both got %q", resp1.ID)
	}
}

// ---------------------------------------------------------------------------
// DEF-31: defaultAgent validation — cross-project and soft-deleted agent guard
// ---------------------------------------------------------------------------

// setupDEF31Projects creates two projects (A and B) with their own agents,
// an in-memory WebChatStore, and returns everything the DEF-31 tests need.
type def31Fixture struct {
	srv      *Server
	store    store.Store
	wcs      WebChatStore
	db       *sql.DB
	projA    *store.Project
	projB    *store.Project
	agentA   *store.Agent // lives in project A
	agentB   *store.Agent // lives in project B
	deletedA *store.Agent // soft-deleted agent in project A
}

func setupDEF31(t *testing.T) def31Fixture {
	t.Helper()
	srv, s := testServer(t)
	ctx := context.Background()

	projA := &store.Project{ID: tid("def31-projA"), Name: "def31-projA", Slug: "def31-proja", Created: time.Now(), Updated: time.Now()}
	projB := &store.Project{ID: tid("def31-projB"), Name: "def31-projB", Slug: "def31-projb", Created: time.Now(), Updated: time.Now()}
	for _, p := range []*store.Project{projA, projB} {
		if err := s.CreateProject(ctx, p); err != nil {
			t.Fatalf("CreateProject(%s): %v", p.Name, err)
		}
	}

	db := openTestMemorySQLite(t, "sqlite")
	wcs := NewWebChatStore(db, "sqlite")
	if err := wcs.Init(); err != nil {
		t.Fatalf("Init: %v", err)
	}
	srv.SetWebChatStore(wcs)

	// Agent in project A.
	agentA := &store.Agent{
		ID:        tid("def31-agentA"),
		ProjectID: projA.ID,
		Name:      "Agent A",
		Slug:      "agent-a",
		Phase:     "running",
		CreatedBy: DevUserID,
		OwnerID:   DevUserID,
	}
	// Agent in project B (foreign to A).
	agentB := &store.Agent{
		ID:        tid("def31-agentB"),
		ProjectID: projB.ID,
		Name:      "Agent B",
		Slug:      "agent-b",
		Phase:     "running",
		CreatedBy: DevUserID,
		OwnerID:   DevUserID,
	}
	// Soft-deleted agent in project A.
	deletedA := &store.Agent{
		ID:        tid("def31-deletedA"),
		ProjectID: projA.ID,
		Name:      "Deleted Agent",
		Slug:      "deleted-agent",
		Phase:     "terminated",
		DeletedAt: time.Now().UTC(),
		CreatedBy: DevUserID,
		OwnerID:   DevUserID,
	}
	for _, a := range []*store.Agent{agentA, agentB, deletedA} {
		if err := s.CreateAgent(ctx, a); err != nil {
			t.Fatalf("CreateAgent(%s): %v", a.Name, err)
		}
	}

	return def31Fixture{
		srv:      srv,
		store:    s,
		wcs:      wcs,
		db:       db,
		projA:    projA,
		projB:    projB,
		agentA:   agentA,
		agentB:   agentB,
		deletedA: deletedA,
	}
}

// Test 1: Foreign-project UUID rejected.
// An agent UUID from project B must not bind as defaultAgent on a topic in project A.
func TestDEF31_ForeignProjectUUID_Rejected(t *testing.T) {
	f := setupDEF31(t)

	// Attempt to create a thread in project A with project-B's agent UUID as defaultAgent.
	body := map[string]string{
		"name":         "foreign-test",
		"defaultAgent": f.agentB.ID,
	}
	rec := doRequest(t, f.srv, http.MethodPost, "/api/v1/chat/spaces/"+f.projA.ID+"/threads", body)
	if rec.Code == http.StatusCreated {
		t.Fatalf("expected rejection of foreign-project agent UUID, but got 201; "+
			"the topic silently bound to agent %s from project B — this is the DEF-31 defect", f.agentB.ID)
	}
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 for foreign-project agent, got %d: %s", rec.Code, rec.Body.String())
	}

	// Also test via PATCH (UpdateTopic).
	ctx := context.Background()
	if err := f.wcs.CreateTopic(ctx, WebChatTopic{
		ID:        "def31-foreign-patch",
		ProjectID: f.projA.ID,
		Name:      "foreign-patch",
		CreatedBy: "dev",
		CreatedAt: time.Now().UTC(),
	}); err != nil {
		t.Fatalf("CreateTopic: %v", err)
	}

	da := f.agentB.ID
	rec = doRequest(t, f.srv, http.MethodPatch, "/api/v1/chat/topics/def31-foreign-patch",
		map[string]*string{"defaultAgent": &da})
	if rec.Code == http.StatusOK {
		t.Fatalf("expected rejection of foreign-project agent UUID on PATCH, but got 200")
	}
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 for foreign-project agent on PATCH, got %d: %s", rec.Code, rec.Body.String())
	}
}

// Test 2: Soft-deleted agent UUID rejected.
// A soft-deleted agent must not bind as defaultAgent.
func TestDEF31_SoftDeletedAgent_Rejected(t *testing.T) {
	f := setupDEF31(t)

	// Attempt to create a thread with a soft-deleted agent as defaultAgent.
	body := map[string]string{
		"name":         "deleted-test",
		"defaultAgent": f.deletedA.ID,
	}
	rec := doRequest(t, f.srv, http.MethodPost, "/api/v1/chat/spaces/"+f.projA.ID+"/threads", body)
	if rec.Code == http.StatusCreated {
		t.Fatalf("expected rejection of soft-deleted agent UUID, but got 201; "+
			"the topic silently bound to deleted agent %s — this is the DEF-31 defect", f.deletedA.ID)
	}
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 for deleted agent, got %d: %s", rec.Code, rec.Body.String())
	}

	// Also test via PATCH.
	ctx := context.Background()
	if err := f.wcs.CreateTopic(ctx, WebChatTopic{
		ID:        "def31-deleted-patch",
		ProjectID: f.projA.ID,
		Name:      "deleted-patch",
		CreatedBy: "dev",
		CreatedAt: time.Now().UTC(),
	}); err != nil {
		t.Fatalf("CreateTopic: %v", err)
	}

	da := f.deletedA.ID
	rec = doRequest(t, f.srv, http.MethodPatch, "/api/v1/chat/topics/def31-deleted-patch",
		map[string]*string{"defaultAgent": &da})
	if rec.Code == http.StatusOK {
		t.Fatalf("expected rejection of soft-deleted agent UUID on PATCH, but got 200")
	}
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 for soft-deleted agent on PATCH, got %d: %s", rec.Code, rec.Body.String())
	}
}

// Test 3: Rebinding case — soft-delete the bound default agent and confirm the
// topic does not silently keep routing to it.
// This tests ClearTopicDefaultAgent's effectiveness AND the lookup's deleted_at
// filtering at the resolver level.
func TestDEF31_Rebinding_AfterSoftDelete(t *testing.T) {
	f := setupDEF31(t)
	ctx := context.Background()

	// Create a live agent in project A specifically for this test.
	liveAgent := &store.Agent{
		ID:        tid("def31-live-rebind"),
		ProjectID: f.projA.ID,
		Name:      "Live Rebind Agent",
		Slug:      "live-rebind",
		Phase:     "running",
		CreatedBy: DevUserID,
		OwnerID:   DevUserID,
	}
	if err := f.store.CreateAgent(ctx, liveAgent); err != nil {
		t.Fatalf("CreateAgent(live-rebind): %v", err)
	}

	// Create topic with this agent as default.
	if err := f.wcs.CreateTopic(ctx, WebChatTopic{
		ID:           "def31-rebind-topic",
		ProjectID:    f.projA.ID,
		Name:         "rebind-topic",
		DefaultAgent: liveAgent.ID,
		CreatedBy:    "dev",
		CreatedAt:    time.Now().UTC(),
	}); err != nil {
		t.Fatalf("CreateTopic: %v", err)
	}

	// Verify the binding is set.
	topic, err := f.wcs.GetTopic(ctx, "def31-rebind-topic")
	if err != nil || topic == nil {
		t.Fatalf("GetTopic: %v", err)
	}
	if topic.DefaultAgent != liveAgent.ID {
		t.Fatalf("expected default agent %s, got %q", liveAgent.ID, topic.DefaultAgent)
	}

	// Soft-delete the agent.
	markAgentSoftDeletedAt(t, ctx, f.store, liveAgent.ID, time.Now().UTC())

	// Simulate what happens when an agent is deleted: ClearTopicDefaultAgent
	// scrubs the binding from all topics in the project.
	f.srv.ClearTopicDefaultAgent(ctx, liveAgent.ID, liveAgent.Slug, f.projA.ID)

	// Confirm the topic no longer has a default agent.
	topic, err = f.wcs.GetTopic(ctx, "def31-rebind-topic")
	if err != nil || topic == nil {
		t.Fatalf("GetTopic after clear: %v", err)
	}
	if topic.DefaultAgent != "" {
		t.Errorf("expected default agent cleared after soft-delete, got %q", topic.DefaultAgent)
	}

	// Even if ClearTopicDefaultAgent had somehow failed (best-effort), the
	// resolver at send time must not route to a deleted agent. To test this
	// defence-in-depth, manually re-set the default and then verify the
	// resolver rejects it.
	da := liveAgent.ID
	if err := f.wcs.UpdateTopic(ctx, "def31-rebind-topic", TopicUpdate{DefaultAgent: &da}); err != nil {
		t.Fatalf("UpdateTopic (re-bind stale): %v", err)
	}

	// The validateDefaultAgent helper (called from ingress) would reject this,
	// but we're testing the resolver's defence too. Call validateDefaultAgent
	// directly to confirm.
	if _, vErr := f.srv.validateDefaultAgent(ctx, f.projA.ID, liveAgent.ID, "defaultAgent"); vErr == nil {
		t.Error("validateDefaultAgent should reject a soft-deleted agent, but returned nil")
	}
}

// Test 4: Paired positives — a legitimate slug and same-project UUID both bind.
// A validator that refuses everything passes the negatives and is useless;
// these tests prove we accept valid inputs.
func TestDEF31_PairedPositives(t *testing.T) {
	f := setupDEF31(t)

	t.Run("slug_binds", func(t *testing.T) {
		body := map[string]string{
			"name":         "slug-positive",
			"defaultAgent": f.agentA.Slug,
		}
		rec := doRequest(t, f.srv, http.MethodPost, "/api/v1/chat/spaces/"+f.projA.ID+"/threads", body)
		if rec.Code != http.StatusCreated {
			t.Fatalf("expected 201 for valid slug, got %d: %s", rec.Code, rec.Body.String())
		}

		var topic WebChatTopic
		if err := json.NewDecoder(rec.Body).Decode(&topic); err != nil {
			t.Fatalf("decode: %v", err)
		}
		if topic.DefaultAgent != f.agentA.Slug {
			t.Errorf("defaultAgent = %q, want %q", topic.DefaultAgent, f.agentA.Slug)
		}
	})

	t.Run("uuid_binds", func(t *testing.T) {
		body := map[string]string{
			"name":         "uuid-positive",
			"defaultAgent": f.agentA.ID,
		}
		rec := doRequest(t, f.srv, http.MethodPost, "/api/v1/chat/spaces/"+f.projA.ID+"/threads", body)
		if rec.Code != http.StatusCreated {
			t.Fatalf("expected 201 for valid same-project UUID, got %d: %s", rec.Code, rec.Body.String())
		}

		var topic WebChatTopic
		if err := json.NewDecoder(rec.Body).Decode(&topic); err != nil {
			t.Fatalf("decode: %v", err)
		}
		if topic.DefaultAgent != f.agentA.ID {
			t.Errorf("defaultAgent = %q, want %q", topic.DefaultAgent, f.agentA.ID)
		}
	})

	t.Run("clear_via_patch", func(t *testing.T) {
		// Create topic with a default agent, then clear it.
		ctx := context.Background()
		if err := f.wcs.CreateTopic(ctx, WebChatTopic{
			ID:           "def31-clear-patch",
			ProjectID:    f.projA.ID,
			Name:         "clear-positive",
			DefaultAgent: f.agentA.Slug,
			CreatedBy:    "dev",
			CreatedAt:    time.Now().UTC(),
		}); err != nil {
			t.Fatalf("CreateTopic: %v", err)
		}

		empty := ""
		rec := doRequest(t, f.srv, http.MethodPatch, "/api/v1/chat/topics/def31-clear-patch",
			map[string]*string{"defaultAgent": &empty})
		if rec.Code != http.StatusOK {
			t.Fatalf("expected 200 when clearing defaultAgent, got %d: %s", rec.Code, rec.Body.String())
		}

		var updated WebChatTopic
		if err := json.NewDecoder(rec.Body).Decode(&updated); err != nil {
			t.Fatalf("decode: %v", err)
		}
		if updated.DefaultAgent != "" {
			t.Errorf("defaultAgent should be cleared, got %q", updated.DefaultAgent)
		}
	})
}

// Test 5: Mutation test — documents that the lookup scoping at the resolver
// (handlers_chat_v2.go, inside the default-agent resolution block) is the
// load-bearing fix. If the project-ID and deleted_at checks after the GetAgent
// fallback were removed, a foreign-project or deleted agent UUID stored in
// topic.DefaultAgent would silently bind and route messages to the wrong agent.
//
// This is not a build-tag gated subtest that literally reverts the code; instead
// it is a structural assertion: the test exercises the resolver path directly
// (via validateDefaultAgent, which performs the same two-step lookup with the
// same guards) and asserts that:
//
//   - A foreign-project UUID is rejected (fails the projectID check).
//   - A soft-deleted UUID is rejected (fails the DeletedAt check).
//
// If someone removes those guards, these assertions fail — that is the mutation.
// The foreign-project test (Test 1) fails with a message naming the wrong-project
// bind, not a panic or compile error, confirming the mutation is the defect.
func TestDEF31_MutationTest_LookupScoping(t *testing.T) {
	f := setupDEF31(t)
	ctx := context.Background()

	t.Run("foreign_project_guard", func(t *testing.T) {
		// validateDefaultAgent uses the same two-step lookup as the resolver.
		// Without the projectID guard, this would return nil (agent found by
		// GetAgent, no project filter).
		_, err := f.srv.validateDefaultAgent(ctx, f.projA.ID, f.agentB.ID, "defaultAgent")
		if err == nil {
			t.Fatal("MUTATION DETECTED: validateDefaultAgent accepted a foreign-project " +
				"agent UUID. The project-scoping guard in the GetAgent fallback has been " +
				"removed or bypassed — this is the DEF-31 defect. The agent " + f.agentB.ID +
				" belongs to project " + f.projB.ID + " but was accepted for project " + f.projA.ID)
		}
		// Confirm the error message is about not-found-in-project, not a panic.
		if !strings.Contains(err.Error(), "not found in this project") {
			t.Errorf("unexpected error message: %v (expected 'not found in this project')", err)
		}
	})

	t.Run("soft_deleted_guard", func(t *testing.T) {
		// Without the DeletedAt guard, this would return nil (agent found by
		// GetAgent, no deletion filter).
		_, err := f.srv.validateDefaultAgent(ctx, f.projA.ID, f.deletedA.ID, "defaultAgent")
		if err == nil {
			t.Fatal("MUTATION DETECTED: validateDefaultAgent accepted a soft-deleted " +
				"agent UUID. The DeletedAt guard in the GetAgent fallback has been " +
				"removed or bypassed — this is the DEF-31 defect. Agent " + f.deletedA.ID +
				" is soft-deleted but was accepted")
		}
		if !strings.Contains(err.Error(), "not found in this project") {
			t.Errorf("unexpected error message: %v (expected 'not found in this project')", err)
		}
	})

	t.Run("valid_agent_still_accepted", func(t *testing.T) {
		// Sanity check: the guards must not reject a valid same-project agent.
		_, err := f.srv.validateDefaultAgent(ctx, f.projA.ID, f.agentA.ID, "defaultAgent")
		if err != nil {
			t.Fatalf("validateDefaultAgent rejected a valid same-project agent: %v", err)
		}
	})
}

// ---------------------------------------------------------------------------
// DEF-31 send-path resolver tests — end-to-end through handleConversationSend
//
// These tests write bad default_agent values directly via wcs.CreateTopic,
// bypassing ingress validation, to simulate pre-existing rows in production.
// They then POST a message through the HTTP handler and assert on the response
// type: TypeInstruction means the resolver routed to an agent; TypeChat means
// it fell through to the no-agent human-to-human path.
//
// These tests cover the load-bearing resolver guard at the send path —
// the ONLY protection for pre-existing bad rows that ingress validation
// cannot retroactively fix.
// ---------------------------------------------------------------------------

// TestDEF31_SendPath_ForeignProjectAgent_NotRouted simulates a pre-existing
// topic row whose default_agent holds a UUID from another project. The
// resolver must NOT route the message to that foreign agent.
func TestDEF31_SendPath_ForeignProjectAgent_NotRouted(t *testing.T) {
	f := setupDEF31(t)
	ctx := context.Background()

	// Write a topic with the foreign-project agent UUID directly via the
	// store, bypassing ingress validation — this simulates a pre-existing
	// bad row.
	topicID := tid("def31-send-foreign")
	if err := f.wcs.CreateTopic(ctx, WebChatTopic{
		ID:           topicID,
		ProjectID:    f.projA.ID,
		Name:         "send-foreign",
		DefaultAgent: f.agentB.ID, // agent from project B — foreign
		CreatedBy:    "dev",
		CreatedAt:    time.Now().UTC(),
	}); err != nil {
		t.Fatalf("CreateTopic: %v", err)
	}
	setTopicConversationID(t, f.db, f.store, topicID, f.projA.ID)

	// Send a message via the HTTP handler.
	body := map[string]string{"content": "hello from bad row"}
	rec := doRequest(t, f.srv, http.MethodPost,
		"/api/v1/chat/conversations/"+topicID+"/messages", body)
	if rec.Code != http.StatusCreated {
		t.Fatalf("expected 201, got %d: %s", rec.Code, rec.Body.String())
	}

	var resp chatMessageResponse
	if err := json.NewDecoder(rec.Body).Decode(&resp); err != nil {
		t.Fatalf("decode: %v", err)
	}

	// The resolver must NOT have routed to the foreign agent. If it did,
	// the message type would be TypeInstruction. It should fall through to
	// the human-to-human path and return TypeChat.
	if resp.Type == messages.TypeInstruction {
		t.Fatalf("RESOLVER GUARD FAILURE: message was routed to foreign-project agent %s "+
			"(type=%s). The resolver's project-scoping guard is missing or broken — "+
			"this is the DEF-31 defect at the send path", f.agentB.ID, resp.Type)
	}
	if resp.Type != messages.TypeChat {
		t.Errorf("expected type %q (no-agent fallthrough), got %q", messages.TypeChat, resp.Type)
	}
}

// TestDEF31_SendPath_SoftDeletedAgent_NotRouted simulates a pre-existing
// topic row whose default_agent holds a same-project UUID that has since been
// soft-deleted. The resolver must never dispatch to it.
//
// nc-delivery-unreachable changed what "not routed" looks like for this exact
// case: instead of silently falling through to a human-to-human chat message,
// the send path now persists the message addressed to the agent with
// dispatchState=failed / dispatchFailureCode=agent_unreachable, and skips
// dispatch. The DEF-31 guard this test protects — the deleted agent must
// never actually receive the message — is unchanged and is asserted directly
// via the dispatch count below.
func TestDEF31_SendPath_SoftDeletedAgent_NotRouted(t *testing.T) {
	f := setupDEF31(t)
	ctx := context.Background()

	d := &brokerMockDispatcher{}
	f.srv.SetDispatcher(d)

	// Write a topic with the soft-deleted agent UUID directly via the store.
	topicID := tid("def31-send-deleted")
	if err := f.wcs.CreateTopic(ctx, WebChatTopic{
		ID:           topicID,
		ProjectID:    f.projA.ID,
		Name:         "send-deleted",
		DefaultAgent: f.deletedA.ID, // same project, but soft-deleted
		CreatedBy:    "dev",
		CreatedAt:    time.Now().UTC(),
	}); err != nil {
		t.Fatalf("CreateTopic: %v", err)
	}
	setTopicConversationID(t, f.db, f.store, topicID, f.projA.ID)

	body := map[string]string{"content": "hello from stale row"}
	rec := doRequest(t, f.srv, http.MethodPost,
		"/api/v1/chat/conversations/"+topicID+"/messages", body)
	if rec.Code != http.StatusCreated {
		t.Fatalf("expected 201, got %d: %s", rec.Code, rec.Body.String())
	}

	var resp chatMessageResponse
	if err := json.NewDecoder(rec.Body).Decode(&resp); err != nil {
		t.Fatalf("decode: %v", err)
	}

	if resp.DispatchState != store.MessageDispatchFailed || resp.DispatchFailureCode != dispatchFailureCodeAgentUnreachable {
		t.Fatalf("RESOLVER GUARD FAILURE: soft-deleted default agent %s was not reported as "+
			"unreachable (dispatchState=%q, dispatchFailureCode=%q) — this is the DEF-31 defect "+
			"at the send path", f.deletedA.ID, resp.DispatchState, resp.DispatchFailureCode)
	}
	if len(d.getMessages()) != 0 {
		t.Fatalf("RESOLVER GUARD FAILURE: message was dispatched to soft-deleted agent %s", f.deletedA.ID)
	}
}

// TestDEF31_SendPath_ValidAgent_StillRoutes is the paired positive: a topic
// with a valid, same-project default agent must still route messages through
// it. Without this test, deleting the entire routing branch passes all tests.
func TestDEF31_SendPath_ValidAgent_StillRoutes(t *testing.T) {
	f := setupDEF31(t)
	ctx := context.Background()

	// Write a topic with a valid same-project agent as default.
	topicID := tid("def31-send-valid")
	if err := f.wcs.CreateTopic(ctx, WebChatTopic{
		ID:           topicID,
		ProjectID:    f.projA.ID,
		Name:         "send-valid",
		DefaultAgent: f.agentA.ID, // valid, same project, not deleted
		CreatedBy:    "dev",
		CreatedAt:    time.Now().UTC(),
	}); err != nil {
		t.Fatalf("CreateTopic: %v", err)
	}
	setTopicConversationID(t, f.db, f.store, topicID, f.projA.ID)

	body := map[string]string{"content": "hello from good row"}
	rec := doRequest(t, f.srv, http.MethodPost,
		"/api/v1/chat/conversations/"+topicID+"/messages", body)
	if rec.Code != http.StatusCreated {
		t.Fatalf("expected 201, got %d: %s", rec.Code, rec.Body.String())
	}

	var resp chatMessageResponse
	if err := json.NewDecoder(rec.Body).Decode(&resp); err != nil {
		t.Fatalf("decode: %v", err)
	}

	// A valid default agent must cause agent routing — type should be
	// TypeInstruction, not TypeChat.
	if resp.Type != messages.TypeInstruction {
		t.Fatalf("expected type %q (agent-routed via default), got %q — "+
			"the default-agent routing branch may have been removed entirely",
			messages.TypeInstruction, resp.Type)
	}
}

// ---------------------------------------------------------------------------
// AC-G2-6: ConversationWriteDenySwitch integration test
// ---------------------------------------------------------------------------

// TestG2_AC6_WriteDenySwitch_IntegrationChatV2 verifies AC-G2-6: with no
// OperationalSettings wired (ops is nil), the write-deny gate short-circuits
// at `ops != nil` and the message is delivered (B10 behaviour). With the
// switch explicitly ON, the same request is denied.
func TestG2_AC6_WriteDenySwitch_IntegrationChatV2(t *testing.T) {
	srv, _, wcs, proj, db := setupSendTest(t)
	ctx := context.Background()

	// Create a legacy unlinked topic (conversation_id NULL) so conversation
	// resolution fails. CreateTopic now always mints a conversation_id, so
	// clear it explicitly to simulate a pre-link topic row.
	topicID := tid("g2-ac6-topic")
	if err := wcs.CreateTopic(ctx, WebChatTopic{
		ID:        topicID,
		ProjectID: proj.ID,
		Name:      "no-conv-id",
		CreatedBy: "dev",
		CreatedAt: time.Now().UTC(),
	}); err != nil {
		t.Fatalf("CreateTopic: %v", err)
	}
	if _, err := db.Exec(`UPDATE webchat_topic SET conversation_id = NULL WHERE id = ?`, topicID); err != nil {
		t.Fatalf("clear conversation_id: %v", err)
	}

	body := map[string]string{"content": "AC-G2-6 probe"}

	before := messaging.WriteDenialMetrics.Total()
	rec := doRequest(t, srv, http.MethodPost,
		"/api/v1/chat/conversations/"+topicID+"/messages", body)
	if rec.Code != http.StatusConflict {
		t.Fatalf("expected 409, got %d: %s", rec.Code, rec.Body.String())
	}
	// Verify the machine-readable error code matches G3's read-path shape.
	var errResp ErrorResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &errResp); err != nil {
		t.Fatalf("unmarshal error response: %v", err)
	}
	if errResp.Error.Code != ErrCodeConversationNotResolved {
		t.Errorf("error code = %q, want %q", errResp.Error.Code, ErrCodeConversationNotResolved)
	}
	// Counter must increment when denial fires.
	if after := messaging.WriteDenialMetrics.Total(); after <= before {
		t.Errorf("WriteDenialMetrics did not increment: before=%d after=%d",
			before, after)
	}
}

// TestChatV2_Send_SenderUsesEmailNotDisplayName verifies that the chat-v2
// message send path constructs user: sender refs from email (not display
// name). This covers the senderLabel derivation and the agent-routed
// (sendAgentRouted) sender field.
func TestChatV2_Send_SenderUsesEmailNotDisplayName(t *testing.T) {
	srv, s, wcs, proj, db := setupSendTest(t)
	ctx := context.Background()

	user := &store.User{
		ID:          "aaaaaaaa-bbbb-cccc-dddd-eeeeeeeeeeee",
		Email:       "ptone@google.com",
		DisplayName: "Preston Holmes",
		Role:        store.UserRoleMember,
		Status:      "active",
	}
	if err := s.CreateUser(ctx, user); err != nil {
		t.Fatalf("CreateUser: %v", err)
	}

	// Grant the user hub membership and project access so the authz
	// middleware doesn't reject the request.
	ensureHubMembership(ctx, s, user.ID)
	srv.seedProjectCreatorMembership(ctx, proj)
	addProjectMemberWithRole(t, s, proj, user.ID, store.GroupMemberRoleMember)

	// --- Subtest 1: human-to-human (no agent, type:chat) path ---
	t.Run("human_to_human", func(t *testing.T) {
		topicID := "cccccccc-0001-0001-0001-000000000001"
		if err := wcs.CreateTopic(ctx, WebChatTopic{
			ID:        topicID,
			ProjectID: proj.ID,
			Name:      "email-sender-test",
			CreatedBy: user.ID,
			CreatedAt: time.Now().UTC(),
		}); err != nil {
			t.Fatalf("CreateTopic: %v", err)
		}
		setTopicConversationID(t, db, s, topicID, proj.ID)

		body := map[string]string{"content": "hello from email sender test"}
		rec := doRequestAsUser(t, srv, user, http.MethodPost,
			"/api/v1/chat/conversations/"+topicID+"/messages", body)
		if rec.Code != http.StatusCreated {
			t.Fatalf("expected 201, got %d: %s", rec.Code, rec.Body.String())
		}

		// Read stored messages and assert Sender uses email.
		result, err := s.ListMessages(ctx, store.MessageFilter{
			SenderID: user.ID,
		}, store.ListOptions{Limit: 10})
		if err != nil {
			t.Fatalf("ListMessages: %v", err)
		}
		if len(result.Items) == 0 {
			t.Fatal("expected at least one stored message")
		}
		for _, m := range result.Items {
			if m.Sender != "user:"+user.Email {
				t.Errorf("Sender = %q, want %q", m.Sender, "user:"+user.Email)
			}
			if strings.Contains(m.Sender, user.DisplayName) {
				t.Errorf("Sender %q must not contain display name %q", m.Sender, user.DisplayName)
			}
		}
	})

	// --- Subtest 2: agent-routed (sendAgentRouted) path ---
	t.Run("agent_routed", func(t *testing.T) {
		agent := &store.Agent{
			ID:        "cccccccc-0002-0002-0002-000000000002",
			ProjectID: proj.ID,
			Name:      "Email Sender Bot",
			Slug:      "email-sender-bot",
			Phase:     "idle",
			OwnerID:   user.ID,
			CreatedBy: user.ID,
		}
		if err := s.CreateAgent(ctx, agent); err != nil {
			t.Fatalf("CreateAgent: %v", err)
		}

		topicID := "cccccccc-0003-0003-0003-000000000003"
		if err := wcs.CreateTopic(ctx, WebChatTopic{
			ID:           topicID,
			ProjectID:    proj.ID,
			Name:         "agent-routed-email-test",
			CreatedBy:    user.ID,
			CreatedAt:    time.Now().UTC(),
			DefaultAgent: agent.ID,
		}); err != nil {
			t.Fatalf("CreateTopic: %v", err)
		}
		setTopicConversationID(t, db, s, topicID, proj.ID)

		body := map[string]string{"content": "please help with email test"}
		rec := doRequestAsUser(t, srv, user, http.MethodPost,
			"/api/v1/chat/conversations/"+topicID+"/messages", body)
		if rec.Code != http.StatusCreated {
			t.Fatalf("expected 201, got %d: %s", rec.Code, rec.Body.String())
		}

		// Read stored messages for this agent and assert Sender uses email.
		result, err := s.ListMessages(ctx, store.MessageFilter{
			AgentID: agent.ID,
		}, store.ListOptions{Limit: 10})
		if err != nil {
			t.Fatalf("ListMessages: %v", err)
		}
		if len(result.Items) == 0 {
			t.Fatal("expected at least one stored message")
		}
		for _, m := range result.Items {
			if m.Sender != "user:"+user.Email {
				t.Errorf("Sender = %q, want %q", m.Sender, "user:"+user.Email)
			}
			if strings.Contains(m.Sender, user.DisplayName) {
				t.Errorf("Sender %q must not contain display name %q", m.Sender, user.DisplayName)
			}
		}
	})
}

// ---------------------------------------------------------------------------
// autoAdvanceSenderReadState regression test (R-1, commit ddeb6f1b)
// ---------------------------------------------------------------------------

func TestAutoAdvanceSenderReadState(t *testing.T) {
	store, db := hubNewTestWebChatStoreV2(t)
	defer func() { _ = db.Close() }()

	ctx := context.Background()

	// Construct a minimal Server with webChatStore set.
	s := &Server{}
	s.webChatStore = store

	// --- Happy path: after auto-advance, sender's read state equals the sent message ID.
	s.autoAdvanceSenderReadState(ctx, "sender-1", "topic-1", "msg-42")

	rs, err := store.GetReadState(ctx, "sender-1", "topic-1")
	if err != nil {
		t.Fatalf("GetReadState after auto-advance: %v", err)
	}
	if rs == nil {
		t.Fatal("expected non-nil read state after auto-advance")
	}
	if rs.LastReadMessageID != "msg-42" {
		t.Errorf("LastReadMessageID = %q, want %q", rs.LastReadMessageID, "msg-42")
	}

	// --- Advance again to a newer message.
	s.autoAdvanceSenderReadState(ctx, "sender-1", "topic-1", "msg-99")

	rs, err = store.GetReadState(ctx, "sender-1", "topic-1")
	if err != nil {
		t.Fatalf("GetReadState after second advance: %v", err)
	}
	if rs == nil {
		t.Fatal("expected non-nil read state after second advance")
	}
	if rs.LastReadMessageID != "msg-99" {
		t.Errorf("LastReadMessageID = %q, want %q", rs.LastReadMessageID, "msg-99")
	}

	// --- Nil/empty guards: should be no-ops (no panic, no state change).
	s.autoAdvanceSenderReadState(ctx, "", "topic-1", "msg-100")
	s.autoAdvanceSenderReadState(ctx, "sender-1", "", "msg-100")
	s.autoAdvanceSenderReadState(ctx, "sender-1", "topic-1", "")

	// Verify state unchanged after guard calls.
	rs, err = store.GetReadState(ctx, "sender-1", "topic-1")
	if err != nil {
		t.Fatalf("GetReadState after guard calls: %v", err)
	}
	if rs.LastReadMessageID != "msg-99" {
		t.Errorf("guard calls should be no-ops: LastReadMessageID = %q, want %q", rs.LastReadMessageID, "msg-99")
	}

	// --- Nil webChatStore: should not panic.
	s2 := &Server{}
	s2.autoAdvanceSenderReadState(ctx, "sender-1", "topic-1", "msg-200")
}

// TestChatV2_Send_HumanToHuman_ReadWatermarkAdvancedBeforePublish is a
// regression test for the self-unread flash: sendHumanToHuman used to call
// touchConversationActivity/autoAdvanceSenderReadState *after*
// PublishUserMessage, so a client reacting to its own echoed SSE message
// could re-fetch unread state in the gap and briefly see itself as unread.
func TestChatV2_Send_HumanToHuman_ReadWatermarkAdvancedBeforePublish(t *testing.T) {
	srv, s, wcs, proj, db := setupSendTest(t)
	ctx := context.Background()

	topicID := tid("topic-h2h-watermark")
	if err := wcs.CreateTopic(ctx, WebChatTopic{
		ID:        topicID,
		ProjectID: proj.ID,
		Name:      "human-only-watermark",
		CreatedBy: "dev",
		CreatedAt: time.Now().UTC(),
	}); err != nil {
		t.Fatalf("CreateTopic: %v", err)
	}
	setTopicConversationID(t, db, s, topicID, proj.ID)

	spy := &readStateAtPublishSpy{wcs: wcs}
	srv.SetEventPublisher(spy)

	body := map[string]string{"content": "just chatting"}
	rec := doRequest(t, srv, http.MethodPost, "/api/v1/chat/conversations/"+topicID+"/messages", body)
	if rec.Code != http.StatusCreated {
		t.Fatalf("expected 201, got %d: %s", rec.Code, rec.Body.String())
	}

	if !spy.called {
		t.Fatal("PublishUserMessage was never called")
	}
	if spy.readStateAtPublish == nil {
		t.Fatal("sender read state was not set by the time the message was published — self-send would flash unread")
	}
	if spy.readStateAtPublish.LastReadMessageID != spy.messageID {
		t.Errorf("sender read watermark at publish time = %q, want %q (the sent message) — "+
			"self-send would flash unread until the read state catches up",
			spy.readStateAtPublish.LastReadMessageID, spy.messageID)
	}
	if spy.lastMessageIDAtPublish != spy.messageID {
		t.Errorf("topic last-message watermark at publish time = %q, want %q (the sent message)",
			spy.lastMessageIDAtPublish, spy.messageID)
	}
	if spy.hasUnreadAtPublish {
		t.Error("computed hasUnread at publish time = true, want false — self-send would flash unread")
	}
}

// TestChatV2_Send_AgentRouted_ReadWatermarkAdvancedBeforePublish mirrors
// TestChatV2_Send_HumanToHuman_ReadWatermarkAdvancedBeforePublish for the
// agent-routed send path (sendAgentRouted), where the same
// touchConversationActivity/autoAdvanceSenderReadState calls previously ran
// after PublishUserMessage — and after agent dispatch, widening the race
// window even further.
func TestChatV2_Send_AgentRouted_ReadWatermarkAdvancedBeforePublish(t *testing.T) {
	srv, s, wcs, proj, _ := setupSendTest(t)
	ctx := context.Background()

	agent := &store.Agent{
		ID:        tid("agent-watermark-route"),
		ProjectID: proj.ID,
		Name:      "Watermark Router",
		Slug:      "watermark-router",
		Phase:     "idle",
		OwnerID:   DevUserID,
		CreatedBy: DevUserID,
	}
	if err := s.CreateAgent(ctx, agent); err != nil {
		t.Fatalf("CreateAgent: %v", err)
	}

	dmKey := "dm:agent:" + agent.ID + ":user:" + DevUserID
	setDMConversationID(t, s, dmKey, proj.ID)

	spy := &readStateAtPublishSpy{wcs: wcs}
	srv.SetEventPublisher(spy)

	body := map[string]string{"content": "hello agent, help me please"}
	rec := doRequest(t, srv, http.MethodPost, "/api/v1/chat/conversations/"+dmKey+"/messages", body)
	if rec.Code != http.StatusCreated {
		t.Fatalf("expected 201, got %d: %s", rec.Code, rec.Body.String())
	}

	if !spy.called {
		t.Fatal("PublishUserMessage was never called")
	}
	if spy.readStateAtPublish == nil {
		t.Fatal("sender read state was not set by the time the message was published — self-send would flash unread")
	}
	if spy.readStateAtPublish.LastReadMessageID != spy.messageID {
		t.Errorf("sender read watermark at publish time = %q, want %q (the sent message) — "+
			"self-send would flash unread until the read state catches up",
			spy.readStateAtPublish.LastReadMessageID, spy.messageID)
	}
	if spy.lastMessageIDAtPublish != spy.messageID {
		t.Errorf("DM last-message watermark at publish time = %q, want %q (the sent message)",
			spy.lastMessageIDAtPublish, spy.messageID)
	}
	if spy.hasUnreadAtPublish {
		t.Error("computed hasUnread at publish time = true, want false — self-send would flash unread")
	}
}

// ---------------------------------------------------------------------------
// Interagent endpoint: authorization and cross-project visibility
// ---------------------------------------------------------------------------

func TestInteragentAuthorizationAndCrossProject(t *testing.T) {
	srv, s := testServer(t)
	ctx := context.Background()

	// --- Setup: two projects, one agent each, cross-project messages ---

	projA := &store.Project{
		ID:   tid("interagent-proj-a"),
		Slug: "proj-a",
		Name: "Project A",
	}
	projB := &store.Project{
		ID:   tid("interagent-proj-b"),
		Slug: "proj-b",
		Name: "Project B",
	}
	for _, p := range []*store.Project{projA, projB} {
		if err := s.CreateProject(ctx, p); err != nil {
			t.Fatalf("CreateProject %s: %v", p.Slug, err)
		}
	}

	agentA := &store.Agent{
		ID:        tid("interagent-agent-a"),
		Slug:      "agent-a",
		Name:      "Agent A",
		ProjectID: projA.ID,
		Phase:     "running",
	}
	agentB := &store.Agent{
		ID:        tid("interagent-agent-b"),
		Slug:      "agent-b",
		Name:      "Agent B",
		ProjectID: projB.ID,
		Phase:     "running",
	}
	for _, a := range []*store.Agent{agentA, agentB} {
		if err := s.CreateAgent(ctx, a); err != nil {
			t.Fatalf("CreateAgent %s: %v", a.Slug, err)
		}
	}

	// Create inter-agent messages:
	// 1. Same-project message: agentA sends to another agent in projA
	// 2. Cross-project message: agentB (projB) sends to agentA (projA)
	//    — stored under projA (recipient's project)
	sameProjectMsg := &store.Message{
		ID:            tid("interagent-msg-same"),
		ProjectID:     projA.ID,
		Sender:        "agent:agent-a",
		SenderID:      agentA.ID,
		Recipient:     "agent:agent-a-peer",
		RecipientID:   tid("interagent-agent-a-peer"),
		Msg:           "same-project message",
		Type:          "agent_message",
		DispatchState: "dispatched",
		CreatedAt:     time.Now().Add(-2 * time.Minute),
	}
	crossProjectMsg := &store.Message{
		ID:            tid("interagent-msg-cross"),
		ProjectID:     projA.ID, // stored under recipient's project
		Sender:        "agent:agent-b",
		SenderID:      agentB.ID,
		Recipient:     "agent:agent-a",
		RecipientID:   agentA.ID,
		Msg:           "cross-project message",
		Type:          "agent_message",
		DispatchState: "dispatched",
		CreatedAt:     time.Now().Add(-1 * time.Minute),
	}
	for _, m := range []*store.Message{sameProjectMsg, crossProjectMsg} {
		if err := s.CreateMessage(ctx, m); err != nil {
			t.Fatalf("CreateMessage %s: %v", m.ID, err)
		}
	}

	dmKey := fmt.Sprintf("dm:agent:%s:user:%s", agentA.ID, DevUserID)
	encodedKey := url.PathEscape(dmKey)
	endpoint := fmt.Sprintf("/api/v1/chat/conversations/%s/interagent", encodedKey)

	// --- Test 1: unauthenticated request is denied ---
	rec := doRequestNoAuth(t, srv, http.MethodGet, endpoint, nil)
	if rec.Code != http.StatusUnauthorized {
		t.Errorf("unauthenticated: expected 401, got %d: %s", rec.Code, rec.Body.String())
	}

	// --- Test 2: authenticated request returns both same-project and cross-project messages ---
	rec = doRequest(t, srv, http.MethodGet, endpoint, nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("authenticated: expected 200, got %d: %s", rec.Code, rec.Body.String())
	}

	var resp interagentResponse
	if err := json.NewDecoder(rec.Body).Decode(&resp); err != nil {
		t.Fatalf("failed to decode response: %v", err)
	}

	// Should see both messages (same-project via ParticipantID, cross-project
	// now visible because ProjectID filter is removed from Query 1).
	foundSame := false
	foundCross := false
	for _, m := range resp.Messages {
		switch m.ID {
		case sameProjectMsg.ID:
			foundSame = true
		case crossProjectMsg.ID:
			foundCross = true
		}
	}
	if !foundSame {
		t.Errorf("expected same-project message %s in results", sameProjectMsg.ID)
	}
	if !foundCross {
		t.Errorf("expected cross-project message %s in results (CPM-UAT-003 fix)", crossProjectMsg.ID)
	}

	// --- Test 3: non-participant user is rejected ---
	// A DM key with a different user ID fails the isDMParticipant check.
	otherUserID := tid("interagent-other-user")
	otherDMKey := fmt.Sprintf("dm:agent:%s:user:%s", agentA.ID, otherUserID)
	otherEndpoint := fmt.Sprintf("/api/v1/chat/conversations/%s/interagent", url.PathEscape(otherDMKey))
	rec = doRequest(t, srv, http.MethodGet, otherEndpoint, nil)
	if rec.Code != http.StatusForbidden {
		t.Errorf("non-participant: expected 403, got %d: %s", rec.Code, rec.Body.String())
	}

	// --- Test 4: reader-only user is denied (agent.read but not agent.attach) ---
	// A project-member has agent.read (metadata) but not agent.attach
	// (management). Design §7 requires management authorization for
	// inter-agent observation, so agent.read alone must not suffice.
	readerID := tid("interagent-reader")
	createTestUserWithProjectRole(t, s, readerID, "reader@test.com", projA.ID, store.ProjectRoleMember)
	readerDMKey := fmt.Sprintf("dm:agent:%s:user:%s", agentA.ID, readerID)
	readerIdentity := NewAuthenticatedUser(readerID, "reader@test.com", "Reader", "member", "cli")

	req := httptest.NewRequest(http.MethodGet, "/api/v1/chat/conversations/placeholder/interagent", nil)
	req = req.WithContext(contextWithIdentity(req.Context(), readerIdentity))
	rr := httptest.NewRecorder()
	srv.handleConversationInteragent(rr, req, readerDMKey)
	if rr.Code != http.StatusForbidden {
		t.Errorf("reader-only: expected 403, got %d: %s", rr.Code, rr.Body.String())
	}
}

// TestChatV2_SendAgentRouted_RecordsWebChannelAffinity verifies that Wave-2
// web chat sends (both topic threads with primary + @mentioned agents and DMs)
// record "web" reply-channel affinity in WebChatStore (#2448). Without this,
// a prior Discord/Telegram inbound message leaves last_channel = "discord" /
// "telegram" indefinitely and causes untagged agent replies to be stamped with
// the stale external channel instead of "web".
func TestChatV2_SendAgentRouted_RecordsWebChannelAffinity(t *testing.T) {
	srv, s, wcs, proj, db := setupSendTest(t)
	ctx := context.Background()

	primaryAgent := &store.Agent{
		ID:        tid("affinity-primary"),
		ProjectID: proj.ID,
		Name:      "Coordinator",
		Slug:      "coordinator",
		Phase:     "idle",
		OwnerID:   DevUserID,
		CreatedBy: DevUserID,
	}
	mentionAgent := &store.Agent{
		ID:        tid("affinity-mention"),
		ProjectID: proj.ID,
		Name:      "Reviewer",
		Slug:      "reviewer",
		Phase:     "idle",
		OwnerID:   DevUserID,
		CreatedBy: DevUserID,
	}
	dmAgent := &store.Agent{
		ID:        tid("affinity-dm"),
		ProjectID: proj.ID,
		Name:      "DM Helper",
		Slug:      "dm-helper",
		Phase:     "idle",
		OwnerID:   DevUserID,
		CreatedBy: DevUserID,
	}
	for _, a := range []*store.Agent{primaryAgent, mentionAgent, dmAgent} {
		if err := s.CreateAgent(ctx, a); err != nil {
			t.Fatalf("CreateAgent(%s): %v", a.Slug, err)
		}
		// Seed stale "discord" channel affinity from an earlier bridge message.
		if err := wcs.RecordChannel(ctx, DevUserID, proj.ID, a.ID, "discord", time.Now().UTC().Add(-time.Minute)); err != nil {
			t.Fatalf("RecordChannel seed(%s): %v", a.Slug, err)
		}
	}

	// 1. Topic send with default_agent (primary) + @reviewer (secondary mention).
	topicID := tid("topic-affinity")
	if err := wcs.CreateTopic(ctx, WebChatTopic{
		ID:           topicID,
		ProjectID:    proj.ID,
		Name:         "general",
		CreatedBy:    "dev",
		CreatedAt:    time.Now().UTC(),
		DefaultAgent: primaryAgent.ID,
	}); err != nil {
		t.Fatalf("CreateTopic: %v", err)
	}
	setTopicConversationID(t, db, s, topicID, proj.ID)

	rec := doRequest(t, srv, http.MethodPost, "/api/v1/chat/conversations/"+topicID+"/messages",
		map[string]string{"content": "hello @reviewer please check status"})
	if rec.Code != http.StatusCreated {
		t.Fatalf("topic send: expected 201, got %d: %s", rec.Code, rec.Body.String())
	}

	for _, a := range []*store.Agent{primaryAgent, mentionAgent} {
		ch, err := wcs.GetLastChannel(ctx, DevUserID, proj.ID, a.ID)
		if err != nil {
			t.Fatalf("GetLastChannel(%s): %v", a.Slug, err)
		}
		if ch != "web" {
			t.Errorf("agent %s last_channel = %q, want %q", a.Slug, ch, "web")
		}
	}

	// 2. DM send to dmAgent overwrites stale "discord" affinity with "web".
	dmKey := "dm:agent:" + dmAgent.ID + ":user:" + DevUserID
	setDMConversationID(t, s, dmKey, proj.ID)

	rec = doRequest(t, srv, http.MethodPost, "/api/v1/chat/conversations/"+url.PathEscape(dmKey)+"/messages",
		map[string]string{"content": "direct web message"})
	if rec.Code != http.StatusCreated {
		t.Fatalf("DM send: expected 201, got %d: %s", rec.Code, rec.Body.String())
	}

	ch, err := wcs.GetLastChannel(ctx, DevUserID, proj.ID, dmAgent.ID)
	if err != nil {
		t.Fatalf("GetLastChannel(dmAgent): %v", err)
	}
	if ch != "web" {
		t.Errorf("dmAgent last_channel = %q, want %q", ch, "web")
	}
}

func TestChatV2_GetTopic_CacheControlNoStore(t *testing.T) {
	srv, s := testServer(t)
	ctx := context.Background()

	proj := &store.Project{ID: tid("topic-get-cc"), Name: "topic-get-cc", Slug: "topic-get-cc", Created: time.Now(), Updated: time.Now()}
	if err := s.CreateProject(ctx, proj); err != nil {
		t.Fatalf("CreateProject: %v", err)
	}

	db := openTestMemorySQLite(t, "sqlite")
	wcs := NewWebChatStore(db, "sqlite")
	if err := wcs.Init(); err != nil {
		t.Fatalf("Init: %v", err)
	}
	srv.SetWebChatStore(wcs)

	if err := wcs.CreateTopic(ctx, WebChatTopic{
		ID:           "topic-get-cc",
		ProjectID:    proj.ID,
		Name:         "alpha",
		DefaultAgent: "agent-a",
		CreatedBy:    "dev",
		CreatedAt:    time.Now().UTC(),
	}); err != nil {
		t.Fatalf("CreateTopic: %v", err)
	}

	rec := doRequest(t, srv, http.MethodGet, "/api/v1/chat/topics/topic-get-cc", nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d: %s", rec.Code, rec.Body.String())
	}
	if got := rec.Header().Get("Cache-Control"); got != "no-store" {
		t.Errorf("Cache-Control = %q, want %q", got, "no-store")
	}
}

func TestChatV2_History_DeletedAgentIDs(t *testing.T) {
	srv, s := testServer(t)
	ctx := context.Background()

	proj := &store.Project{
		ID:      tid("proj-del-sender"),
		Name:    "del-sender",
		Slug:    "del-sender",
		Created: time.Now(),
		Updated: time.Now(),
	}
	if err := s.CreateProject(ctx, proj); err != nil {
		t.Fatalf("CreateProject: %v", err)
	}

	liveAgent := &store.Agent{
		ID:        tid("agent-live"),
		Slug:      "live-bot",
		Name:      "live-bot",
		ProjectID: proj.ID,
		Phase:     "running",
		Created:   time.Now(),
		Updated:   time.Now(),
	}
	softDeletedAgent := &store.Agent{
		ID:        tid("agent-soft-del"),
		Slug:      "gone-bot",
		Name:      "gone-bot",
		ProjectID: proj.ID,
		Phase:     "stopped",
		Created:   time.Now(),
		Updated:   time.Now(),
	}
	for _, a := range []*store.Agent{liveAgent, softDeletedAgent} {
		if err := s.CreateAgent(ctx, a); err != nil {
			t.Fatalf("CreateAgent(%s): %v", a.Slug, err)
		}
	}
	if err := s.DeleteAgent(ctx, softDeletedAgent.ID); err != nil {
		t.Fatalf("DeleteAgent(%s): %v", softDeletedAgent.ID, err)
	}
	missingAgentID := tid("agent-missing")

	db := openTestMemorySQLite(t, "sqlite")
	wcs := NewWebChatStore(db, "sqlite")
	if err := wcs.Init(); err != nil {
		t.Fatalf("Init: %v", err)
	}
	srv.SetWebChatStore(wcs)

	topicID := tid("topic-del-sender")
	if err := wcs.CreateTopic(ctx, WebChatTopic{
		ID:        topicID,
		ProjectID: proj.ID,
		Name:      "general",
		CreatedBy: "dev",
		CreatedAt: time.Now().UTC(),
	}); err != nil {
		t.Fatalf("CreateTopic: %v", err)
	}
	setTopicConversationID(t, db, s, topicID, proj.ID)
	convID := topicConversationID(t, wcs, topicID)

	baseTime := time.Now().UTC().Add(-10 * time.Minute)
	msgLive := &store.Message{
		ID:             tid("msg-live"),
		ProjectID:      proj.ID,
		ConversationID: convID,
		Sender:         "agent:" + liveAgent.Slug,
		SenderID:       liveAgent.ID,
		Recipient:      "user:dev",
		RecipientID:    DevUserID,
		Msg:            "hello from live agent",
		Type:           "assistant-reply",
		Channel:        "web",
		AgentID:        liveAgent.ID,
		CreatedAt:      baseTime,
	}
	msgSoftDel := &store.Message{
		ID:             tid("msg-soft-del"),
		ProjectID:      proj.ID,
		ConversationID: convID,
		Sender:         "agent:" + softDeletedAgent.Slug,
		SenderID:       softDeletedAgent.ID,
		Recipient:      "user:dev",
		RecipientID:    DevUserID,
		Msg:            "hello from soft-deleted agent",
		Type:           "assistant-reply",
		Channel:        "web",
		AgentID:        softDeletedAgent.ID,
		CreatedAt:      baseTime.Add(time.Second),
	}
	msgMissing := &store.Message{
		ID:             tid("msg-missing"),
		ProjectID:      proj.ID,
		ConversationID: convID,
		Sender:         "agent:vanished-bot",
		SenderID:       missingAgentID,
		Recipient:      "user:dev",
		RecipientID:    DevUserID,
		Msg:            "hello from vanished agent",
		Type:           "assistant-reply",
		Channel:        "web",
		AgentID:        missingAgentID,
		CreatedAt:      baseTime.Add(2 * time.Second),
	}
	msgHumanReplyToDeleted := &store.Message{
		ID:             tid("msg-human-reply-del"),
		ProjectID:      proj.ID,
		ConversationID: convID,
		Sender:         "user:dev",
		SenderID:       DevUserID,
		Recipient:      "user:dev",
		RecipientID:    DevUserID,
		Msg:            "replying to soft-deleted agent",
		Type:           "chat",
		Channel:        "web",
		CreatedAt:      baseTime.Add(3 * time.Second),
	}
	msgHumanReplyToLive := &store.Message{
		ID:             tid("msg-human-reply-live"),
		ProjectID:      proj.ID,
		ConversationID: convID,
		Sender:         "user:dev",
		SenderID:       DevUserID,
		Recipient:      "user:dev",
		RecipientID:    DevUserID,
		Msg:            "replying to live agent",
		Type:           "chat",
		Channel:        "web",
		CreatedAt:      baseTime.Add(4 * time.Second),
	}
	// Cross-conversation reply target: a legacy or tampered replyToId pointing
	// to a deleted agent's message in a different conversation must not leak
	// that foreign agent's ID into DeletedAgentIDs or ReplyPreviews.
	foreignDeletedAgent := &store.Agent{
		ID:        tid("agent-foreign-del"),
		Slug:      "foreign-gone-bot",
		Name:      "foreign-gone-bot",
		ProjectID: proj.ID,
		Phase:     "stopped",
		Created:   time.Now(),
		Updated:   time.Now(),
	}
	if err := s.CreateAgent(ctx, foreignDeletedAgent); err != nil {
		t.Fatalf("CreateAgent(foreignDeletedAgent): %v", err)
	}
	if err := s.DeleteAgent(ctx, foreignDeletedAgent.ID); err != nil {
		t.Fatalf("DeleteAgent(foreignDeletedAgent): %v", err)
	}
	otherTopicID := tid("topic-other-conv")
	if err := wcs.CreateTopic(ctx, WebChatTopic{
		ID:        otherTopicID,
		ProjectID: proj.ID,
		Name:      "private",
		CreatedBy: "dev",
		CreatedAt: time.Now().UTC(),
	}); err != nil {
		t.Fatalf("CreateTopic(other): %v", err)
	}
	setTopicConversationID(t, db, s, otherTopicID, proj.ID)
	otherConvID := topicConversationID(t, wcs, otherTopicID)

	msgForeignDel := &store.Message{
		ID:             tid("msg-foreign-del"),
		ProjectID:      proj.ID,
		ConversationID: otherConvID,
		Sender:         "agent:" + foreignDeletedAgent.Slug,
		SenderID:       foreignDeletedAgent.ID,
		Recipient:      "user:dev",
		RecipientID:    DevUserID,
		Msg:            "secret from another conversation",
		Type:           "assistant-reply",
		Channel:        "web",
		AgentID:        foreignDeletedAgent.ID,
		CreatedAt:      baseTime.Add(5 * time.Second),
	}
	msgHumanReplyToForeign := &store.Message{
		ID:             tid("msg-human-reply-foreign"),
		ProjectID:      proj.ID,
		ConversationID: convID,
		Sender:         "user:dev",
		SenderID:       DevUserID,
		Recipient:      "user:dev",
		RecipientID:    DevUserID,
		Msg:            "tampered cross-conversation reply",
		Type:           "chat",
		Channel:        "web",
		CreatedAt:      baseTime.Add(6 * time.Second),
	}
	for _, m := range []*store.Message{msgLive, msgSoftDel, msgMissing, msgHumanReplyToDeleted, msgHumanReplyToLive, msgForeignDel, msgHumanReplyToForeign} {
		if err := s.CreateMessage(ctx, m); err != nil {
			t.Fatalf("CreateMessage(%s): %v", m.ID, err)
		}
	}
	if err := wcs.SetMessageReplyTo(ctx, msgHumanReplyToDeleted.ID, msgSoftDel.ID); err != nil {
		t.Fatalf("SetMessageReplyTo(deleted): %v", err)
	}
	if err := wcs.SetMessageReplyTo(ctx, msgHumanReplyToLive.ID, msgLive.ID); err != nil {
		t.Fatalf("SetMessageReplyTo(live): %v", err)
	}
	if err := wcs.SetMessageReplyTo(ctx, msgHumanReplyToForeign.ID, msgForeignDel.ID); err != nil {
		t.Fatalf("SetMessageReplyTo(foreign): %v", err)
	}

	rec := doRequest(t, srv, http.MethodGet, "/api/v1/chat/conversations/"+topicID+"/messages", nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("history: expected 200, got %d: %s", rec.Code, rec.Body.String())
	}

	var resp chatHistoryResponse
	if err := json.NewDecoder(rec.Body).Decode(&resp); err != nil {
		t.Fatalf("decode history: %v", err)
	}

	wantDeleted := []string{softDeletedAgent.ID, missingAgentID}
	slices.Sort(wantDeleted)
	if !slices.Equal(resp.DeletedAgentIDs, wantDeleted) {
		t.Errorf("DeletedAgentIDs = %v, want %v", resp.DeletedAgentIDs, wantDeleted)
	}
	if slices.Contains(resp.DeletedAgentIDs, foreignDeletedAgent.ID) {
		t.Errorf("cross-conversation deleted agent %s leaked into DeletedAgentIDs", foreignDeletedAgent.ID)
	}
	if _, leaked := resp.ReplyPreviews[msgForeignDel.ID]; leaked {
		t.Errorf("cross-conversation reply preview %s must not be emitted", msgForeignDel.ID)
	}
	if slices.Contains(resp.DeletedAgentIDs, liveAgent.ID) {
		t.Errorf("live agent %s must not appear in DeletedAgentIDs", liveAgent.ID)
	}
	if slices.Contains(resp.DeletedAgentIDs, DevUserID) {
		t.Errorf("human sender %s must not appear in DeletedAgentIDs", DevUserID)
	}

	delPreview, ok := resp.ReplyPreviews[msgSoftDel.ID]
	if !ok {
		t.Fatalf("missing reply preview for %s", msgSoftDel.ID)
	}
	if !delPreview.SenderDeleted {
		t.Errorf("reply preview for deleted agent %s has SenderDeleted=false, want true", msgSoftDel.ID)
	}

	livePreview, ok := resp.ReplyPreviews[msgLive.ID]
	if !ok {
		t.Fatalf("missing reply preview for %s", msgLive.ID)
	}
	if livePreview.SenderDeleted {
		t.Errorf("reply preview for live agent %s has SenderDeleted=true, want false", msgLive.ID)
	}

	// Negative case: nil store fails open without marking any agent deleted.
	if got := chatHistoryDeletedAgentIDs(ctx, nil, resp.Messages, nil); got != nil {
		t.Errorf("chatHistoryDeletedAgentIDs(nil store) = %v, want nil", got)
	}
}
