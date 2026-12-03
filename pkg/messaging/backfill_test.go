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

package messaging

import (
	"context"
	"fmt"
	"slices"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/messages"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// ---------------------------------------------------------------------------
// In-memory mock stores for backfill tests
// ---------------------------------------------------------------------------

// mockMessageStore is an in-memory MessageStore used by backfill tests.
type mockMessageStore struct {
	mu              sync.Mutex
	messages        []store.Message
	legacyThreadIDs map[string]string
}

func (m *mockMessageStore) GetMessageLegacyThreadIDs(_ context.Context, ids []string) (map[string]string, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if len(m.legacyThreadIDs) == 0 {
		return nil, nil
	}
	out := make(map[string]string, len(ids))
	for _, id := range ids {
		if tid, ok := m.legacyThreadIDs[id]; ok && tid != "" {
			out[id] = tid
		}
	}
	return out, nil
}

func (m *mockMessageStore) CreateMessage(_ context.Context, msg *store.Message) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if msg.ID == "" {
		msg.ID = uuid.NewString()
	}
	m.messages = append(m.messages, *msg)
	return nil
}

func (m *mockMessageStore) GetMessage(_ context.Context, id string) (*store.Message, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	for i := range m.messages {
		if m.messages[i].ID == id {
			cp := m.messages[i]
			return &cp, nil
		}
	}
	return nil, store.ErrNotFound
}

func (m *mockMessageStore) GetMessagesByIDs(_ context.Context, ids []string) (map[string]*store.Message, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	result := make(map[string]*store.Message)
	idSet := make(map[string]bool, len(ids))
	for _, id := range ids {
		idSet[id] = true
	}
	for i := range m.messages {
		if idSet[m.messages[i].ID] {
			cp := m.messages[i]
			result[cp.ID] = &cp
		}
	}
	return result, nil
}

func (m *mockMessageStore) ListMessages(_ context.Context, filter store.MessageFilter, opts store.ListOptions) (*store.ListResult[store.Message], error) {
	m.mu.Lock()
	defer m.mu.Unlock()

	// Filter messages.
	var filtered []store.Message
	for _, msg := range m.messages {
		if filter.ProjectID != "" && msg.ProjectID != filter.ProjectID {
			continue
		}
		if !filter.After.IsZero() && !msg.CreatedAt.After(filter.After) {
			continue
		}
		filtered = append(filtered, msg)
	}

	// Sort by created DESC (matching real store behaviour).
	for i := 0; i < len(filtered); i++ {
		for j := i + 1; j < len(filtered); j++ {
			if filtered[j].CreatedAt.After(filtered[i].CreatedAt) ||
				(filtered[j].CreatedAt.Equal(filtered[i].CreatedAt) && filtered[j].ID > filtered[i].ID) {
				filtered[i], filtered[j] = filtered[j], filtered[i]
			}
		}
	}

	// Apply cursor — skip items at or before the cursor message (by created DESC).
	if opts.Cursor != "" {
		// Find the cursor message's position and skip everything before it
		// (inclusive), simulating keyset pagination in DESC order.
		var cursorIdx = -1
		for i, msg := range filtered {
			if msg.ID == opts.Cursor {
				cursorIdx = i
				break
			}
		}
		if cursorIdx >= 0 {
			// In DESC order, the cursor is the last item of the previous page.
			// Everything after it (higher index) is the next page.
			filtered = filtered[cursorIdx+1:]
		}
	}

	// Paginate.
	limit := opts.Limit
	if limit <= 0 {
		limit = 50
	}

	result := &store.ListResult[store.Message]{
		TotalCount: len(filtered),
	}

	if len(filtered) > limit {
		result.Items = filtered[:limit]
		result.NextCursor = filtered[limit-1].ID
	} else {
		result.Items = filtered
	}

	return result, nil
}

func (m *mockMessageStore) LatestMessagesByConversationIDs(_ context.Context, ids []string, opts store.LatestMessageOptions) (map[string]*store.Message, error) {
	return m.latestBy(ids, opts, func(msg *store.Message) string { return msg.ConversationID }), nil
}

func (m *mockMessageStore) latestBy(ids []string, opts store.LatestMessageOptions, key func(*store.Message) string) map[string]*store.Message {
	m.mu.Lock()
	defer m.mu.Unlock()
	want := make(map[string]bool, len(ids))
	for _, id := range ids {
		want[id] = true
	}
	out := make(map[string]*store.Message)
	for i := range m.messages {
		msg := m.messages[i]
		k := key(&msg)
		if !want[k] || (opts.Channel != "" && msg.Channel != opts.Channel) ||
			slices.Contains(opts.ExcludeTypes, msg.Type) {
			continue
		}
		cur := out[k]
		if cur == nil || msg.CreatedAt.After(cur.CreatedAt) ||
			(msg.CreatedAt.Equal(cur.CreatedAt) && msg.ID > cur.ID) {
			out[k] = &msg
		}
	}
	return out
}

func (m *mockMessageStore) MarkMessageRead(_ context.Context, _ string) error { return nil }

func (m *mockMessageStore) MarkAllMessagesRead(_ context.Context, _ string) error { return nil }

func (m *mockMessageStore) SetMessageConversationID(_ context.Context, messageID, conversationID string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	for i := range m.messages {
		if m.messages[i].ID == messageID {
			m.messages[i].ConversationID = conversationID
			return nil
		}
	}
	return store.ErrNotFound
}

func (m *mockMessageStore) CountUnbackfilledMessages(_ context.Context, projectID string) (int, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	count := 0
	for _, msg := range m.messages {
		if msg.ConversationID == "" {
			if projectID == "" || msg.ProjectID == projectID {
				count++
			}
		}
	}
	return count, nil
}

func (m *mockMessageStore) CountUnreachableUnbackfilledMessages(_ context.Context) (int, error) {
	// The mock does not track project existence, so it returns 0.
	// Tests that need this behaviour use a real store.
	return 0, nil
}

func (m *mockMessageStore) ConversationHeadSeq(_ context.Context, _ string) (int64, error) {
	return 0, nil
}

func (m *mockMessageStore) MessageConversationSeq(_ context.Context, _, _ string) (int64, error) {
	return 0, store.ErrNotFound
}

func (m *mockMessageStore) ListConversationFeed(_ context.Context, _ store.ConversationFeedQuery) (store.ConversationFeedPage, error) {
	return store.ConversationFeedPage{}, nil
}

// mockConversationStore is an in-memory ConversationStore used by backfill tests.
type mockConversationStore struct {
	mu            sync.Mutex
	conversations []store.Conversation
	participants  []store.ConversationParticipant
	addressees    []store.MessageAddressee
}

func (m *mockConversationStore) CreateConversation(_ context.Context, conv *store.Conversation) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, c := range m.conversations {
		if c.ID == conv.ID {
			return store.ErrAlreadyExists
		}
	}
	m.conversations = append(m.conversations, *conv)
	return nil
}

func (m *mockConversationStore) GetConversation(_ context.Context, id string) (*store.Conversation, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	for i := range m.conversations {
		if m.conversations[i].ID == id && m.conversations[i].DeletedAt == nil {
			cp := m.conversations[i]
			return &cp, nil
		}
	}
	return nil, store.ErrNotFound
}

func (m *mockConversationStore) UpdateConversation(_ context.Context, conv *store.Conversation) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	for i := range m.conversations {
		if m.conversations[i].ID == conv.ID {
			m.conversations[i] = *conv
			return nil
		}
	}
	return store.ErrNotFound
}

func (m *mockConversationStore) DeleteConversation(_ context.Context, id string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	now := time.Now()
	for i := range m.conversations {
		if m.conversations[i].ID == id {
			m.conversations[i].DeletedAt = &now
			return nil
		}
	}
	return store.ErrNotFound
}

func (m *mockConversationStore) ListConversations(_ context.Context, filter store.ConversationFilter, _ store.ListOptions) (*store.ListResult[store.Conversation], error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	var items []store.Conversation
	for _, c := range m.conversations {
		if c.DeletedAt != nil {
			continue
		}
		if filter.ProjectID != "" && (c.ProjectID == nil || *c.ProjectID != filter.ProjectID) {
			continue
		}
		if filter.Kind != "" && c.Kind != filter.Kind {
			continue
		}
		items = append(items, c)
	}
	return &store.ListResult[store.Conversation]{Items: items, TotalCount: len(items)}, nil
}

func (m *mockConversationStore) UpsertConversationByExternalRef(_ context.Context, conv *store.Conversation) (*store.Conversation, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if conv.ExternalRef == "" {
		return nil, store.ErrInvalidInput
	}
	// Find existing by external ref.
	for i := range m.conversations {
		c := &m.conversations[i]
		if c.ExternalRef == conv.ExternalRef && c.DeletedAt == nil {
			// Update mutable fields.
			c.DriftState = conv.DriftState
			c.DefaultAgentID = conv.DefaultAgentID
			cp := *c
			return &cp, nil
		}
	}
	// Create new.
	m.conversations = append(m.conversations, *conv)
	cp := *conv
	return &cp, nil
}

func (m *mockConversationStore) GetConversationByExternalRef(_ context.Context, surface, externalRef string) (*store.Conversation, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	for i := range m.conversations {
		c := &m.conversations[i]
		if c.ExternalRef == externalRef && c.Surface == surface && c.DeletedAt == nil {
			cp := *c
			return &cp, nil
		}
	}
	return nil, store.ErrNotFound
}

func (m *mockConversationStore) GetConversationsByExternalRefs(ctx context.Context, surface string, refs []string) (map[string]*store.Conversation, error) {
	out := make(map[string]*store.Conversation, len(refs))
	for _, ref := range refs {
		if c, err := m.GetConversationByExternalRef(ctx, surface, ref); err == nil {
			out[ref] = c
		}
	}
	return out, nil
}

func (m *mockConversationStore) AddParticipant(_ context.Context, p *store.ConversationParticipant) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, existing := range m.participants {
		if existing.ConversationID == p.ConversationID &&
			existing.PrincipalKind == p.PrincipalKind &&
			existing.PrincipalID == p.PrincipalID &&
			existing.LeftAt == nil {
			return store.ErrAlreadyExists
		}
	}
	m.participants = append(m.participants, *p)
	return nil
}

func (m *mockConversationStore) EnsureParticipant(_ context.Context, p *store.ConversationParticipant) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	// If any row exists (active or soft-removed), leave it untouched.
	for _, existing := range m.participants {
		if existing.ConversationID == p.ConversationID &&
			existing.PrincipalKind == p.PrincipalKind &&
			existing.PrincipalID == p.PrincipalID {
			return nil
		}
	}
	m.participants = append(m.participants, *p)
	return nil
}

func (m *mockConversationStore) RemoveParticipant(_ context.Context, conversationID, principalKind, principalID string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	now := time.Now()
	for i := range m.participants {
		p := &m.participants[i]
		if p.ConversationID == conversationID && p.PrincipalKind == principalKind && p.PrincipalID == principalID && p.LeftAt == nil {
			p.LeftAt = &now
			return nil
		}
	}
	return store.ErrNotFound
}

func (m *mockConversationStore) ListParticipants(_ context.Context, conversationID string) ([]store.ConversationParticipant, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	var result []store.ConversationParticipant
	for _, p := range m.participants {
		if p.ConversationID == conversationID && p.LeftAt == nil {
			result = append(result, p)
		}
	}
	return result, nil
}

func (m *mockConversationStore) SetConversationArchived(_ context.Context, id string, at *time.Time, _ store.ArchivePredicate) (*store.Conversation, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	for i := range m.conversations {
		c := &m.conversations[i]
		if c.ID != id || c.DeletedAt != nil {
			continue
		}
		if at != nil && c.ArchivedAt == nil {
			ts := *at
			c.ArchivedAt = &ts
		} else if at == nil {
			c.ArchivedAt = nil
		}
		cp := *c
		return &cp, nil
	}
	return nil, store.ErrNotFound
}

func (m *mockConversationStore) GetConversationsForPrincipalFiltered(ctx context.Context, principalKind, principalID string, filter store.ConversationFilter) ([]store.Conversation, error) {
	all, err := m.GetConversationsForPrincipal(ctx, principalKind, principalID)
	if err != nil {
		return nil, err
	}
	var result []store.Conversation
	for _, c := range all {
		switch filter.Archived {
		case store.ArchivedInclude:
		case store.ArchivedOnly:
			if c.ArchivedAt == nil {
				continue
			}
		default:
			if c.ArchivedAt != nil {
				continue
			}
		}
		result = append(result, c)
	}
	return result, nil
}

func (m *mockConversationStore) GetConversationsForPrincipal(_ context.Context, principalKind, principalID string) ([]store.Conversation, error) {
	m.mu.Lock()
	defer m.mu.Unlock()

	convIDs := make(map[string]bool)
	for _, p := range m.participants {
		if p.PrincipalKind == principalKind && p.PrincipalID == principalID && p.LeftAt == nil {
			convIDs[p.ConversationID] = true
		}
	}

	var result []store.Conversation
	for _, c := range m.conversations {
		if convIDs[c.ID] && c.DeletedAt == nil {
			result = append(result, c)
		}
	}
	return result, nil
}

func (m *mockConversationStore) AddAddressee(_ context.Context, a *store.MessageAddressee) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.addressees = append(m.addressees, *a)
	return nil
}

func (m *mockConversationStore) ListAddressees(_ context.Context, messageID string) ([]store.MessageAddressee, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	var result []store.MessageAddressee
	for _, a := range m.addressees {
		if a.MessageID == messageID {
			result = append(result, a)
		}
	}
	return result, nil
}

func (m *mockConversationStore) UpdateDeliveryState(_ context.Context, _ string, _ string, _ *string) error {
	return nil
}

// ---------------------------------------------------------------------------
// Test helpers
// ---------------------------------------------------------------------------

func newTestMessage(projectID, sender, senderID, recipient, recipientID string, createdAt time.Time) store.Message {
	return store.Message{
		ID:          uuid.NewString(),
		ProjectID:   projectID,
		Sender:      sender,
		SenderID:    senderID,
		Recipient:   recipient,
		RecipientID: recipientID,
		Msg:         "test message",
		Type:        "instruction",
		CreatedAt:   createdAt,
	}
}

// ---------------------------------------------------------------------------
// Tests
// ---------------------------------------------------------------------------

func TestBackfill_NormalDirectMessages(t *testing.T) {
	ctx := context.Background()
	projectID := uuid.NewString()
	userID := uuid.NewString()
	agentID := uuid.NewString()

	now := time.Now()

	// Two messages between the same user and agent — should form one conversation.
	msg1 := newTestMessage(projectID, "user:alice", userID, "agent:bot", agentID, now.Add(-2*time.Minute))
	msg2 := newTestMessage(projectID, "agent:bot", agentID, "user:alice", userID, now.Add(-1*time.Minute))

	// A third message between different participants — separate conversation.
	otherUserID := uuid.NewString()
	msg3 := newTestMessage(projectID, "user:bob", otherUserID, "agent:bot", agentID, now)

	msgStore := &mockMessageStore{messages: []store.Message{msg1, msg2, msg3}}
	convStore := &mockConversationStore{}
	agents := &mockAgentLookup{}

	svc := NewBackfillService(convStore, msgStore, agents)
	result, err := svc.Run(ctx, BackfillConfig{ProjectID: projectID})
	require.NoError(t, err)

	assert.Equal(t, 3, result.TotalProcessed)
	assert.Equal(t, 3, result.Attributed)
	assert.Equal(t, 0, result.Skipped)
	assert.Equal(t, 0, result.Inferred)
	assert.Equal(t, 2, result.ConversationsCreated, "two distinct pairs = two conversations")

	// Verify messages were stamped.
	stamped1, _ := msgStore.GetMessage(ctx, msg1.ID)
	stamped2, _ := msgStore.GetMessage(ctx, msg2.ID)
	stamped3, _ := msgStore.GetMessage(ctx, msg3.ID)

	assert.NotEmpty(t, stamped1.ConversationID)
	assert.NotEmpty(t, stamped2.ConversationID)
	assert.NotEmpty(t, stamped3.ConversationID)

	// msg1 and msg2 should share a conversation.
	assert.Equal(t, stamped1.ConversationID, stamped2.ConversationID,
		"messages between same pair should share a conversation")

	// msg3 should be in a different conversation.
	assert.NotEqual(t, stamped1.ConversationID, stamped3.ConversationID,
		"messages between different pairs should be in different conversations")
}

func TestBackfill_ThreadBasedGrouping(t *testing.T) {
	ctx := context.Background()
	projectID := uuid.NewString()
	user1 := uuid.NewString()
	user2 := uuid.NewString()
	agentID := uuid.NewString()

	now := time.Now()

	// Two messages with the same thread_id — should form one group conversation.
	msg1 := newTestMessage(projectID, "user:alice", user1, "agent:bot", agentID, now.Add(-2*time.Minute))
	msg2 := newTestMessage(projectID, "user:bob", user2, "agent:bot", agentID, now.Add(-1*time.Minute))

	msgStore := &mockMessageStore{
		messages: []store.Message{msg1, msg2},
		legacyThreadIDs: map[string]string{
			msg1.ID: "deploy-thread",
			msg2.ID: "deploy-thread",
		},
	}
	convStore := &mockConversationStore{}
	agents := &mockAgentLookup{}

	svc := NewBackfillService(convStore, msgStore, agents)
	result, err := svc.Run(ctx, BackfillConfig{ProjectID: projectID})
	require.NoError(t, err)

	assert.Equal(t, 2, result.TotalProcessed)
	assert.Equal(t, 2, result.Attributed)
	assert.Equal(t, 1, result.ConversationsCreated)

	stamped1, _ := msgStore.GetMessage(ctx, msg1.ID)
	stamped2, _ := msgStore.GetMessage(ctx, msg2.ID)
	assert.Equal(t, stamped1.ConversationID, stamped2.ConversationID)

	// Verify the conversation is of kind "group".
	conv, err := convStore.GetConversation(ctx, stamped1.ConversationID)
	require.NoError(t, err)
	assert.Equal(t, "group", conv.Kind)
}

func TestBackfill_BroadcastedMessagesSkipped(t *testing.T) {
	ctx := context.Background()
	projectID := uuid.NewString()
	userID := uuid.NewString()
	agentID := uuid.NewString()

	msg := newTestMessage(projectID, "user:alice", userID, "agent:bot", agentID, time.Now())
	msg.Broadcasted = true

	msgStore := &mockMessageStore{messages: []store.Message{msg}}
	convStore := &mockConversationStore{}
	agents := &mockAgentLookup{}

	svc := NewBackfillService(convStore, msgStore, agents)
	result, err := svc.Run(ctx, BackfillConfig{ProjectID: projectID})
	require.NoError(t, err)

	assert.Equal(t, 1, result.TotalProcessed)
	assert.Equal(t, 1, result.Skipped)
	assert.Equal(t, 0, result.Attributed)
	assert.Equal(t, 0, result.ConversationsCreated)

	// Message should NOT be stamped.
	original, _ := msgStore.GetMessage(ctx, msg.ID)
	assert.Empty(t, original.ConversationID)
}

func TestBackfill_HazardA_EmailBasedDMKeys(t *testing.T) {
	ctx := context.Background()
	projectID := uuid.NewString()
	agentID := uuid.NewString()

	// Sender has an email address instead of a UUID.
	msg := newTestMessage(projectID, "user:alice@example.com", "alice@example.com", "agent:bot", agentID, time.Now())

	msgStore := &mockMessageStore{messages: []store.Message{msg}}
	convStore := &mockConversationStore{}
	agents := &mockAgentLookup{}

	svc := NewBackfillService(convStore, msgStore, agents)
	result, err := svc.Run(ctx, BackfillConfig{ProjectID: projectID})
	require.NoError(t, err)

	assert.Equal(t, 1, result.TotalProcessed)
	// After DeriveConversationKey repoint, email-based IDs fail key derivation
	// (DMConversationKey requires valid UUIDs). The message is skipped with an
	// error rather than being assigned to a hazard-A group.
	assert.Equal(t, 0, result.Attributed, "key derivation fails for email IDs")
	assert.Equal(t, 0, result.Inferred, "message is skipped, not inferred")
	assert.Equal(t, 0, result.ConversationsCreated, "no conversation created for failed derivation")
	assert.NotEmpty(t, result.Errors, "derivation failure should be recorded as an error")

	// DEF-114: error string must contain the actual cause, not the old
	// fixed "key derivation failed" string.
	assert.Contains(t, result.Errors[0], "dm key derivation from principals failed",
		"error must name the actual cause")

	// DEF-114: hazardA is now counted at the derive-failure site, so
	// non-UUID principals are visible even when derivation fails.
	assert.Equal(t, 1, result.HazardAEmailCount,
		"non-UUID principal must be counted as hazardA even on derive failure")

	// DEF-114: per-cause breakdown.
	assert.Equal(t, 1, result.DeriveFailures[DeriveErrPrincipalPair],
		"principal_pair cause must be counted")

	// Message should NOT be stamped — derivation failed.
	stamped, _ := msgStore.GetMessage(ctx, msg.ID)
	assert.Empty(t, stamped.ConversationID)
}

func TestBackfill_HazardB_SlugResolution(t *testing.T) {
	ctx := context.Background()
	projectID := uuid.NewString()
	userID := uuid.NewString()
	agentID := uuid.NewString()

	// Agent referenced by slug in AgentID field.
	msg := newTestMessage(projectID, "user:alice", userID, "agent:code-reviewer", agentID, time.Now())
	msg.AgentID = "code-reviewer" // slug, not UUID

	msgStore := &mockMessageStore{messages: []store.Message{msg}}
	convStore := &mockConversationStore{}
	agents := &mockAgentLookup{
		agents: map[string]*store.Agent{
			projectID + "/code-reviewer": {ID: uuid.NewString(), Slug: "code-reviewer", ProjectID: projectID},
		},
	}

	svc := NewBackfillService(convStore, msgStore, agents)
	result, err := svc.Run(ctx, BackfillConfig{ProjectID: projectID})
	require.NoError(t, err)

	assert.Equal(t, 1, result.TotalProcessed)
	assert.Equal(t, 1, result.Attributed)
	assert.Equal(t, 1, result.HazardBSlugCount, "slug reference should be counted")
}

func TestBackfill_HazardB_DeletedAgent(t *testing.T) {
	ctx := context.Background()
	projectID := uuid.NewString()
	userID := uuid.NewString()
	agentID := uuid.NewString()

	msg := newTestMessage(projectID, "user:alice", userID, "agent:deleted-agent", agentID, time.Now())
	msg.AgentID = "deleted-agent" // slug that no longer exists

	msgStore := &mockMessageStore{messages: []store.Message{msg}}
	convStore := &mockConversationStore{}
	agents := &mockAgentLookup{} // empty — slug lookup will return ErrNotFound

	svc := NewBackfillService(convStore, msgStore, agents)
	result, err := svc.Run(ctx, BackfillConfig{ProjectID: projectID})
	require.NoError(t, err)

	assert.Equal(t, 1, result.TotalProcessed)
	assert.Equal(t, 1, result.Attributed)
	assert.Equal(t, 1, result.HazardBSlugCount)
	assert.Equal(t, 1, result.ConversationsCreated)

	// Verify the conversation has orphaned drift state.
	stamped, _ := msgStore.GetMessage(ctx, msg.ID)
	conv, err := convStore.GetConversation(ctx, stamped.ConversationID)
	require.NoError(t, err)
	assert.Equal(t, DriftStateOrphaned, conv.DriftState)
}

func TestBackfill_DryRun(t *testing.T) {
	ctx := context.Background()
	projectID := uuid.NewString()
	userID := uuid.NewString()
	agentID := uuid.NewString()

	msg1 := newTestMessage(projectID, "user:alice", userID, "agent:bot", agentID, time.Now().Add(-time.Minute))
	msg2 := newTestMessage(projectID, "user:alice", userID, "agent:bot", agentID, time.Now())

	msgStore := &mockMessageStore{messages: []store.Message{msg1, msg2}}
	convStore := &mockConversationStore{}
	agents := &mockAgentLookup{}

	svc := NewBackfillService(convStore, msgStore, agents)
	result, err := svc.Run(ctx, BackfillConfig{
		ProjectID: projectID,
		DryRun:    true,
	})
	require.NoError(t, err)

	assert.Equal(t, 2, result.TotalProcessed)
	assert.Equal(t, 2, result.Attributed)
	assert.Equal(t, 1, result.ConversationsCreated)

	// Verify NO actual changes were made.
	stamped1, _ := msgStore.GetMessage(ctx, msg1.ID)
	stamped2, _ := msgStore.GetMessage(ctx, msg2.ID)
	assert.Empty(t, stamped1.ConversationID, "dry-run should not stamp messages")
	assert.Empty(t, stamped2.ConversationID, "dry-run should not stamp messages")

	convs, _ := convStore.ListConversations(ctx, store.ConversationFilter{}, store.ListOptions{})
	assert.Empty(t, convs.Items, "dry-run should not create conversations")
}

func TestBackfill_Idempotent(t *testing.T) {
	ctx := context.Background()
	projectID := uuid.NewString()
	userID := uuid.NewString()
	agentID := uuid.NewString()

	msg := newTestMessage(projectID, "user:alice", userID, "agent:bot", agentID, time.Now())

	msgStore := &mockMessageStore{messages: []store.Message{msg}}
	convStore := &mockConversationStore{}
	agents := &mockAgentLookup{}

	svc := NewBackfillService(convStore, msgStore, agents)

	// First run.
	result1, err := svc.Run(ctx, BackfillConfig{ProjectID: projectID})
	require.NoError(t, err)
	assert.Equal(t, 1, result1.Attributed)
	assert.Equal(t, 1, result1.ConversationsCreated)

	// Second run — message already has conversation_id, should be skipped.
	result2, err := svc.Run(ctx, BackfillConfig{ProjectID: projectID})
	require.NoError(t, err)
	assert.Equal(t, 1, result2.TotalProcessed)
	assert.Equal(t, 1, result2.Skipped)
	assert.Equal(t, 0, result2.Attributed)
	assert.Equal(t, 0, result2.ConversationsCreated, "no new conversations on re-run")
}

func TestBackfill_Resumable(t *testing.T) {
	ctx := context.Background()
	projectID := uuid.NewString()
	userID := uuid.NewString()
	agentID := uuid.NewString()

	now := time.Now()

	// Four messages at distinct times.
	msg1 := newTestMessage(projectID, "user:alice", userID, "agent:bot", agentID, now.Add(-4*time.Minute))
	msg2 := newTestMessage(projectID, "user:alice", userID, "agent:bot", agentID, now.Add(-3*time.Minute))
	msg3 := newTestMessage(projectID, "user:alice", userID, "agent:bot", agentID, now.Add(-2*time.Minute))
	msg4 := newTestMessage(projectID, "user:alice", userID, "agent:bot", agentID, now.Add(-1*time.Minute))

	msgStore := &mockMessageStore{messages: []store.Message{msg1, msg2, msg3, msg4}}
	convStore := &mockConversationStore{}
	agents := &mockAgentLookup{}

	svc := NewBackfillService(convStore, msgStore, agents)

	// Full run with batch size 2 → forces 2 pages in DESC order:
	//   Page 1: [msg4, msg3]  → cursor = msg3.ID, LastCheckpoint = cursor
	//   Page 2: [msg2, msg1]  → NextCursor="" → break
	result1, err := svc.Run(ctx, BackfillConfig{ProjectID: projectID, BatchSize: 2})
	require.NoError(t, err)
	assert.Equal(t, 4, result1.TotalProcessed)
	assert.Equal(t, 4, result1.Attributed)
	assert.NotEmpty(t, result1.LastCheckpoint, "multi-page run should record a checkpoint")

	// Reset all messages to simulate an interrupted run that only completed page 1.
	for i := range msgStore.messages {
		msgStore.messages[i].ConversationID = ""
	}
	convStore.mu.Lock()
	convStore.conversations = nil
	convStore.participants = nil
	convStore.mu.Unlock()

	// Resume from checkpoint — should process only page 2 (the remaining older messages).
	result2, err := svc.Run(ctx, BackfillConfig{
		ProjectID:  projectID,
		Checkpoint: result1.LastCheckpoint,
		BatchSize:  10,
	})
	require.NoError(t, err)
	assert.Equal(t, 2, result2.TotalProcessed,
		"resume should process only messages after the checkpoint cursor position")
	assert.Equal(t, 2, result2.Attributed)

	// Verify only the older messages (msg1, msg2) were stamped.
	stamped1, _ := msgStore.GetMessage(ctx, msg1.ID)
	stamped2, _ := msgStore.GetMessage(ctx, msg2.ID)
	stamped3, _ := msgStore.GetMessage(ctx, msg3.ID)
	stamped4, _ := msgStore.GetMessage(ctx, msg4.ID)
	assert.NotEmpty(t, stamped1.ConversationID, "msg1 after cursor — should be stamped")
	assert.NotEmpty(t, stamped2.ConversationID, "msg2 after cursor — should be stamped")
	assert.Empty(t, stamped3.ConversationID, "msg3 before cursor — should not be stamped")
	assert.Empty(t, stamped4.ConversationID, "msg4 before cursor — should not be stamped")
}

func TestBackfill_DefaultBatchSize(t *testing.T) {
	ctx := context.Background()
	projectID := uuid.NewString()

	msgStore := &mockMessageStore{}
	convStore := &mockConversationStore{}
	agents := &mockAgentLookup{}

	svc := NewBackfillService(convStore, msgStore, agents)
	result, err := svc.Run(ctx, BackfillConfig{ProjectID: projectID})
	require.NoError(t, err)
	assert.Equal(t, 0, result.TotalProcessed)
}

func TestBackfill_HazardA_BothSidesEmail(t *testing.T) {
	ctx := context.Background()
	projectID := uuid.NewString()

	// Both sender and recipient have non-UUID identifiers.
	msg := newTestMessage(projectID, "user:alice@example.com", "alice@example.com",
		"user:bob@example.com", "bob@example.com", time.Now())

	msgStore := &mockMessageStore{messages: []store.Message{msg}}
	convStore := &mockConversationStore{}
	agents := &mockAgentLookup{}

	svc := NewBackfillService(convStore, msgStore, agents)
	result, err := svc.Run(ctx, BackfillConfig{ProjectID: projectID})
	require.NoError(t, err)

	// DEF-114: non-UUID principals are now counted as hazardA at the
	// derive-failure site, fixing the structural gap where hazardA could
	// never see the population it exists to measure.
	assert.Equal(t, 1, result.HazardAEmailCount,
		"non-UUID principals must be counted as hazardA on derive failure")
	assert.Equal(t, 0, result.Inferred, "message is skipped, not inferred")
	assert.Equal(t, 0, result.Attributed)
	assert.NotEmpty(t, result.Errors, "derivation failure should be recorded as an error")
	assert.Contains(t, result.Errors[0], "dm key derivation from principals failed",
		"error must name the actual cause")
}

func TestBackfill_ConversationParticipants(t *testing.T) {
	ctx := context.Background()
	projectID := uuid.NewString()
	userID := uuid.NewString()
	agentID := uuid.NewString()

	msg := newTestMessage(projectID, "user:alice", userID, "agent:bot", agentID, time.Now())

	msgStore := &mockMessageStore{messages: []store.Message{msg}}
	convStore := &mockConversationStore{}
	agents := &mockAgentLookup{}

	svc := NewBackfillService(convStore, msgStore, agents)
	_, err := svc.Run(ctx, BackfillConfig{ProjectID: projectID})
	require.NoError(t, err)

	stamped, _ := msgStore.GetMessage(ctx, msg.ID)
	participants, err := convStore.ListParticipants(ctx, stamped.ConversationID)
	require.NoError(t, err)

	assert.Len(t, participants, 2, "should have both sender and recipient as participants")

	// Verify participant kinds.
	kinds := map[string]string{}
	for _, p := range participants {
		kinds[p.PrincipalID] = p.PrincipalKind
	}
	assert.Equal(t, "user", kinds[userID])
	assert.Equal(t, "agent", kinds[agentID])
}

func TestBackfill_ConversationExternalRef(t *testing.T) {
	ctx := context.Background()
	projectID := uuid.NewString()
	userID := uuid.NewString()
	agentID := uuid.NewString()

	msg := newTestMessage(projectID, "user:alice", userID, "agent:bot", agentID, time.Now())

	msgStore := &mockMessageStore{messages: []store.Message{msg}}
	convStore := &mockConversationStore{}
	agents := &mockAgentLookup{}

	svc := NewBackfillService(convStore, msgStore, agents)
	_, err := svc.Run(ctx, BackfillConfig{ProjectID: projectID})
	require.NoError(t, err)

	stamped, _ := msgStore.GetMessage(ctx, msg.ID)
	conv, err := convStore.GetConversation(ctx, stamped.ConversationID)
	require.NoError(t, err)

	assert.NotEmpty(t, conv.ExternalRef, "conversation should have an external ref for upsert idempotency")
	// DM external_ref must match DMConversationKey format (kind-prefixed, canonical).
	// The backfill now uses DeriveConversationKey which delegates to DMConversationKey,
	// producing dm:<kind>:<uuid>:<kind>:<uuid> — not the old DirectMessageExternalRef
	// format dm:<sorted-id>:<sorted-id>. The old format predates the kind-safe
	// convergence in DEF-8 and no longer matches what dual-write produces.
	wantRef, err := messages.DMConversationKey("user", userID, "agent", agentID)
	require.NoError(t, err)
	assert.Equal(t, wantRef, conv.ExternalRef,
		"DM external_ref must match DMConversationKey (dual-write format)")
}

func TestBackfill_MixedDirectAndThread(t *testing.T) {
	ctx := context.Background()
	projectID := uuid.NewString()
	userID := uuid.NewString()
	agentID := uuid.NewString()

	now := time.Now()

	// Direct message.
	dm := newTestMessage(projectID, "user:alice", userID, "agent:bot", agentID, now.Add(-time.Minute))

	// Thread message with the same participants.
	threadMsg := newTestMessage(projectID, "user:alice", userID, "agent:bot", agentID, now)

	msgStore := &mockMessageStore{
		messages:        []store.Message{dm, threadMsg},
		legacyThreadIDs: map[string]string{threadMsg.ID: "build-thread"},
	}
	convStore := &mockConversationStore{}
	agents := &mockAgentLookup{}

	svc := NewBackfillService(convStore, msgStore, agents)
	result, err := svc.Run(ctx, BackfillConfig{ProjectID: projectID})
	require.NoError(t, err)

	assert.Equal(t, 2, result.Attributed)
	assert.Equal(t, 2, result.ConversationsCreated, "direct and thread should be separate conversations")

	stampedDM, _ := msgStore.GetMessage(ctx, dm.ID)
	stampedThread, _ := msgStore.GetMessage(ctx, threadMsg.ID)
	assert.NotEqual(t, stampedDM.ConversationID, stampedThread.ConversationID)
}

func TestParsePrincipal(t *testing.T) {
	tests := []struct {
		label    string
		id       string
		wantKind string
		wantID   string
	}{
		{"user:alice", "abc-123", "user", "abc-123"},
		{"agent:bot", "def-456", "agent", "def-456"},
		{"user:alice@example.com", "", "user", "alice@example.com"},
		{"agent:code-reviewer", "", "agent", "code-reviewer"},
		{"nocolon", "", "user", "nocolon"}, // no colon defaults to user
		{"user:alice", "", "user", "alice"},
	}

	for _, tt := range tests {
		t.Run(tt.label, func(t *testing.T) {
			kind, id := parsePrincipal(tt.label, tt.id)
			assert.Equal(t, tt.wantKind, kind)
			assert.Equal(t, tt.wantID, id)
		})
	}
}

func TestIsValidUUID(t *testing.T) {
	assert.True(t, isValidUUID(uuid.NewString()))
	assert.False(t, isValidUUID("not-a-uuid"))
	assert.False(t, isValidUUID("alice@example.com"))
	assert.False(t, isValidUUID(""))
}

func TestBackfill_HazardB_InvalidAgentRef(t *testing.T) {
	ctx := context.Background()
	projectID := uuid.NewString()
	userID := uuid.NewString()
	agentID := uuid.NewString()

	// Agent ref that is neither a UUID nor a valid slug (contains @).
	msg := newTestMessage(projectID, "user:alice", userID, "agent:bot", agentID, time.Now())
	msg.AgentID = "invalid@ref" // neither UUID nor valid slug

	msgStore := &mockMessageStore{messages: []store.Message{msg}}
	convStore := &mockConversationStore{}
	agents := &mockAgentLookup{}

	svc := NewBackfillService(convStore, msgStore, agents)
	result, err := svc.Run(ctx, BackfillConfig{ProjectID: projectID})
	require.NoError(t, err)

	assert.Equal(t, 1, result.HazardBSlugCount)
	assert.Equal(t, 1, result.Inferred, "invalid agent ref should mark messages as inferred")
}

// TestBackfill_UnrecognizedCheckpointServiceLayer verifies the backfill service
// passes an unrecognized cursor through to the store's ListMessages. The mock
// store does not validate cursors — an unknown cursor silently returns all
// messages (restart-from-zero). In production, the real store
// (entadapter/message_store.go) validates cursors via decodeCursor and returns
// "invalid cursor" on malformed input.
//
// COVERAGE GAP: the "bad checkpoint → loud error" property is NOT tested here
// because the mock cannot produce cursor-validation errors. That property is
// tested in cmd/server_backfill_test.go (TestBackfillPreUpgradeCheckpointRejected)
// against the real SQLite store.
func TestBackfill_UnrecognizedCheckpointServiceLayer(t *testing.T) {
	ctx := context.Background()
	projectID := uuid.NewString()
	userID := uuid.NewString()
	agentID := uuid.NewString()

	msg := newTestMessage(projectID, "user:alice", userID, "agent:bot", agentID, time.Now())

	msgStore := &mockMessageStore{messages: []store.Message{msg}}
	convStore := &mockConversationStore{}
	agents := &mockAgentLookup{}

	svc := NewBackfillService(convStore, msgStore, agents)
	// The mock ignores unrecognized cursors (returns all messages).
	// This only tests that the service does not crash — the validation
	// property is in the store layer.
	result, err := svc.Run(ctx, BackfillConfig{
		ProjectID:  projectID,
		Checkpoint: "bogus-cursor-value",
	})
	require.NoError(t, err)
	assert.Equal(t, 1, result.TotalProcessed)
}

func TestBackfill_EmptyProjectID(t *testing.T) {
	ctx := context.Background()

	msgStore := &mockMessageStore{}
	convStore := &mockConversationStore{}
	agents := &mockAgentLookup{}

	svc := NewBackfillService(convStore, msgStore, agents)
	_, err := svc.Run(ctx, BackfillConfig{})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "ProjectID is required")
}

func TestBackfill_LastCheckpointTracked(t *testing.T) {
	ctx := context.Background()
	projectID := uuid.NewString()
	userID := uuid.NewString()
	agentID := uuid.NewString()

	now := time.Now()
	msg1 := newTestMessage(projectID, "user:alice", userID, "agent:bot", agentID, now.Add(-time.Minute))
	msg2 := newTestMessage(projectID, "user:alice", userID, "agent:bot", agentID, now)

	msgStore := &mockMessageStore{messages: []store.Message{msg1, msg2}}
	convStore := &mockConversationStore{}
	agents := &mockAgentLookup{}

	svc := NewBackfillService(convStore, msgStore, agents)

	// Use BatchSize=1 to force multi-page pagination and checkpoint tracking.
	// With default batch size both messages fit on a single page and
	// LastCheckpoint would remain empty (single-page run).
	result, err := svc.Run(ctx, BackfillConfig{ProjectID: projectID, BatchSize: 1})
	require.NoError(t, err)

	assert.NotEmpty(t, result.LastCheckpoint, "multi-page run should track a checkpoint")

	// LastCheckpoint is an opaque page cursor, not a message ID.
	// Verify it can be used for a resume run without error.
	result2, err := svc.Run(ctx, BackfillConfig{
		ProjectID:  projectID,
		Checkpoint: result.LastCheckpoint,
	})
	require.NoError(t, err)
	// The remaining message was already attributed, so resume should skip it.
	assert.Equal(t, 1, result2.TotalProcessed)
	assert.Equal(t, 1, result2.Skipped)
}

func TestBackfill_SinglePageNoCheckpoint(t *testing.T) {
	ctx := context.Background()
	projectID := uuid.NewString()
	userID := uuid.NewString()
	agentID := uuid.NewString()

	msg := newTestMessage(projectID, "user:alice", userID, "agent:bot", agentID, time.Now())

	msgStore := &mockMessageStore{messages: []store.Message{msg}}
	convStore := &mockConversationStore{}
	agents := &mockAgentLookup{}

	svc := NewBackfillService(convStore, msgStore, agents)
	result, err := svc.Run(ctx, BackfillConfig{ProjectID: projectID})
	require.NoError(t, err)

	assert.Empty(t, result.LastCheckpoint,
		"single-page run should have empty checkpoint (all data processed)")
}

// countingMessageStore records the ListOptions of every ListMessages call
// so a test can tell which pages asked the store for a total count.
type countingMessageStore struct {
	*mockMessageStore
	pages        int
	countedPages int
}

func (c *countingMessageStore) ListMessages(ctx context.Context, filter store.MessageFilter, opts store.ListOptions) (*store.ListResult[store.Message], error) {
	c.pages++
	if !opts.SkipTotalCount {
		c.countedPages++
	}
	return c.mockMessageStore.ListMessages(ctx, filter, opts)
}

// TestBackfill_NoPerPageTotalCount checks that the scan does not ask the
// store for a total count on any page. Nothing reads the count, and the
// store runs a COUNT over every matching message for it on each page.
func TestBackfill_NoPerPageTotalCount(t *testing.T) {
	ctx := context.Background()
	projectID := uuid.NewString()
	userID := uuid.NewString()
	agentID := uuid.NewString()

	now := time.Now()
	var msgs []store.Message
	for i := 0; i < 5; i++ {
		msgs = append(msgs, newTestMessage(projectID, "user:alice", userID, "agent:bot", agentID, now.Add(time.Duration(i)*time.Second)))
	}

	for _, dryRun := range []bool{true, false} {
		msgStore := &countingMessageStore{mockMessageStore: &mockMessageStore{messages: append([]store.Message(nil), msgs...)}}
		svc := NewBackfillService(&mockConversationStore{}, msgStore, &mockAgentLookup{})

		result, err := svc.Run(ctx, BackfillConfig{ProjectID: projectID, BatchSize: 2, DryRun: dryRun})
		require.NoError(t, err)

		assert.Equal(t, 5, result.TotalProcessed, "dryRun=%v", dryRun)
		assert.Equal(t, 5, result.Attributed, "dryRun=%v", dryRun)
		assert.Equal(t, 3, msgStore.pages, "dryRun=%v: 5 messages at batch size 2 should take 3 pages", dryRun)
		assert.Equal(t, 0, msgStore.countedPages, "dryRun=%v: no page should request a total count", dryRun)
	}
}

// TestBackfill_SameTimestampMessages is the service-level regression test for
// the cursor-based checkpoint fix. It uses a manually constructed checkpoint
// (a message ID, which is the mock store's cursor format) on FRESH data — no
// prior backfill — so the checkpoint's behaviour is the ONLY thing determining
// whether same-timestamp messages get processed.
//
// On FIXED code: checkpoint is used as cursor → mock skips to after that
// position → remaining same-timestamp messages are processed.
//
// On BUGGY code (fda9977f): checkpoint is resolved via GetMessage, then
// filter.After = CreatedAt → "created > T" excludes ALL same-timestamp
// messages → TotalProcessed = 0.
//
// NOTE: This test guards the SERVICE-LAYER mutation site (the filter.After
// form of the bug) against a mock store. The companion test
// TestBackfillResumeViaCheckpoint_SameTimestamp in cmd/ guards the
// STORE-LAYER mutation site (the (created, id) tuple comparison in
// message_store.go). Neither is redundant — they guard different layers.
// Do not remove one believing the other covers it.
func TestBackfill_SameTimestampMessages(t *testing.T) {
	ctx := context.Background()
	projectID := uuid.NewString()
	senderID := uuid.NewString()

	// 5 messages at IDENTICAL timestamp, different recipients.
	same := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	var msgs []store.Message
	var ids []string
	for i := 0; i < 5; i++ {
		msg := newTestMessage(projectID, "user:alice", senderID,
			"agent:bot", uuid.NewString(), same)
		msgs = append(msgs, msg)
		ids = append(ids, msg.ID)
	}

	// Sort IDs to get deterministic ordering. The mock sorts DESC by (created, id).
	// Sorted ascending: ids[0] < ids[1] < ids[2] < ids[3] < ids[4]
	// DESC order: ids[4], ids[3], ids[2], ids[1], ids[0]
	sort.Strings(ids)

	msgStore := &mockMessageStore{messages: msgs}
	convStore := &mockConversationStore{}
	agents := &mockAgentLookup{}

	svc := NewBackfillService(convStore, msgStore, agents)

	// Use ids[2] as the checkpoint — the mock's cursor format is a message ID.
	// This simulates resuming after processing ids[4] and ids[3] (the first
	// page in DESC order), with the cursor positioned at ids[2].
	// Messages after the cursor in DESC: ids[1], ids[0] — these should be processed.
	//
	// NO prior backfill run — all messages still have empty conversation_id.
	result, err := svc.Run(ctx, BackfillConfig{
		ProjectID:  projectID,
		Checkpoint: ids[2],
	})
	require.NoError(t, err)

	// EXACT counts — this is the regression guard.
	// Fixed code (cursor-based): processes ids[1] and ids[0] → TotalProcessed = 2.
	// Buggy code (filter.After = T): "created > T" matches 0 messages → TotalProcessed = 0.
	assert.Equal(t, 2, result.TotalProcessed,
		"cursor-based resume must process same-timestamp messages after cursor position")
	assert.Equal(t, 2, result.Attributed,
		"should attribute the 2 same-timestamp messages after cursor")
	assert.Equal(t, 0, result.Skipped,
		"no messages should be skipped (none have conversation_id)")
}

// ---------------------------------------------------------------------------
// AC-DEF15-6: dm:-prefixed ThreadID backfill produces kind=direct
// ---------------------------------------------------------------------------

func TestBackfill_DMPrefixedThreadID_ProducesDirectConversation(t *testing.T) {
	ctx := context.Background()
	projectID := uuid.NewString()
	userID := uuid.NewString()
	agentID := uuid.NewString()

	// Build a canonical dm: key.
	dmKey, err := messages.DMConversationKey("agent", agentID, "user", userID)
	require.NoError(t, err)

	// Create a message whose ThreadID is dm:-prefixed.
	msg := newTestMessage(projectID, "user:alice", userID, "agent:bot", agentID, time.Now())

	msgStore := &mockMessageStore{
		messages:        []store.Message{msg},
		legacyThreadIDs: map[string]string{msg.ID: dmKey},
	}
	convStore := &mockConversationStore{}
	agents := &mockAgentLookup{}

	svc := NewBackfillService(convStore, msgStore, agents)
	result, err := svc.Run(ctx, BackfillConfig{ProjectID: projectID})
	require.NoError(t, err)

	assert.Equal(t, 1, result.Attributed, "dm:-prefixed ThreadID should be attributed")
	assert.Equal(t, 1, result.ConversationsCreated)

	// Verify the created conversation.
	stamped, err := msgStore.GetMessage(ctx, msg.ID)
	require.NoError(t, err)
	assert.NotEmpty(t, stamped.ConversationID)

	conv, err := convStore.GetConversation(ctx, stamped.ConversationID)
	require.NoError(t, err)

	// AC-DEF15-6: kind must be "direct", not "group".
	assert.Equal(t, "direct", conv.Kind,
		"AC-DEF15-6: dm:-prefixed ThreadID must produce kind=direct")

	// AC-DEF15-6: external_ref must NOT match "thread:%:dm:%" pattern.
	assert.False(t, strings.HasPrefix(conv.ExternalRef, "thread:"),
		"AC-DEF15-6: external_ref must not have thread: prefix for dm: keys")

	// AC-DEF15-6: external_ref must equal the dm: key verbatim.
	assert.Equal(t, dmKey, conv.ExternalRef,
		"AC-DEF15-6: external_ref must equal the dm: key verbatim")
}

// ---------------------------------------------------------------------------
// DEF-114: derive-failure reason propagation and per-cause breakdown
// ---------------------------------------------------------------------------

// TestBackfill_DEF114_ErrorContainsCause verifies that result.Errors entries
// contain the actual DeriveConversationKey error, not the old fixed string
// "key derivation failed".
func TestBackfill_DEF114_ErrorContainsCause(t *testing.T) {
	ctx := context.Background()
	projectID := uuid.NewString()
	agentID := uuid.NewString()

	// A message with a non-UUID sender ID triggers principal-pair failure.
	msg := newTestMessage(projectID, "user:alice@example.com", "alice@example.com",
		"agent:bot", agentID, time.Now())

	msgStore := &mockMessageStore{messages: []store.Message{msg}}
	convStore := &mockConversationStore{}
	agents := &mockAgentLookup{}

	svc := NewBackfillService(convStore, msgStore, agents)
	result, err := svc.Run(ctx, BackfillConfig{ProjectID: projectID})
	require.NoError(t, err)

	require.Len(t, result.Errors, 1)
	// The error must contain the message ID AND the actual cause.
	assert.Contains(t, result.Errors[0], msg.ID, "error must contain message ID")
	assert.Contains(t, result.Errors[0], "dm key derivation from principals failed",
		"error must contain the actual derive failure cause, not a fixed string")
	// The old fixed string must NOT appear.
	assert.NotContains(t, result.Errors[0], "key derivation failed\"",
		"the old generic error string must not appear")
}

// TestBackfill_DEF114_DeriveFailuresBreakdown verifies the per-cause counter
// map is populated for all four derive failure causes.
func TestBackfill_DEF114_DeriveFailuresBreakdown(t *testing.T) {
	ctx := context.Background()
	projectID := uuid.NewString()
	agentID := uuid.NewString()
	userID := uuid.NewString()

	now := time.Now()

	// Cause 1: principal_pair — non-UUID sender.
	msgPrincipal := newTestMessage(projectID, "user:alice@example.com", "alice@example.com",
		"agent:bot", agentID, now.Add(-4*time.Minute))

	// Cause 2: principal_pair — unknown kind "bot".
	msgUnknownKind := newTestMessage(projectID, "bot:helper", userID,
		"agent:bot", agentID, now.Add(-3*time.Minute))

	// Cause 3: dm_key_parse — malformed dm: ThreadID.
	msgDMParse := newTestMessage(projectID, "user:alice", userID,
		"agent:bot", agentID, now.Add(-2*time.Minute))

	// Cause 4: thread_no_project — thread with no project. This requires
	// a message with a non-dm ThreadID processed with an empty projectID.
	// Since Run requires a non-empty ProjectID, we can only trigger this
	// if the message has a thread but projectID is empty in the inputs.
	// Actually, the config.ProjectID is always passed to groupForMessage,
	// so this cause is unreachable through Run. We verify the other three.

	// A normal message that succeeds — to verify it is NOT counted.
	msgOK := newTestMessage(projectID, "user:alice", userID,
		"agent:bot", agentID, now.Add(-1*time.Minute))

	msgStore := &mockMessageStore{
		messages: []store.Message{
			msgPrincipal, msgUnknownKind, msgDMParse, msgOK,
		},
		legacyThreadIDs: map[string]string{msgDMParse.ID: "dm:agent:" + agentID},
	}
	convStore := &mockConversationStore{}
	agents := &mockAgentLookup{}

	svc := NewBackfillService(convStore, msgStore, agents)
	result, err := svc.Run(ctx, BackfillConfig{ProjectID: projectID})
	require.NoError(t, err)

	// Exactly 3 failures, 1 success.
	assert.Equal(t, 4, result.TotalProcessed)
	assert.Equal(t, 1, result.Attributed)
	assert.Len(t, result.Errors, 3)

	// Per-cause breakdown.
	assert.Equal(t, 2, result.DeriveFailures[DeriveErrPrincipalPair],
		"two messages fail principal-pair derivation (non-UUID and unknown kind)")
	assert.Equal(t, 1, result.DeriveFailures[DeriveErrDMKeyParse],
		"one message fails dm: key parse")
	assert.Equal(t, 0, result.DeriveFailures[DeriveErrThreadNoProject],
		"thread_no_project is unreachable through Run (ProjectID is required)")
	assert.Equal(t, 0, result.DeriveFailures[DeriveErrDMKeyCanonical],
		"no messages have non-canonical dm: keys in this test")

	// hazardA: only the email principal counts (non-UUID ID), not the
	// unknown-kind case (which has a valid UUID).
	assert.Equal(t, 1, result.HazardAEmailCount,
		"only messages with non-UUID IDs count as hazardA")
}

// TestBackfill_DEF114_DeriveFailures_NilWhenNoFailures verifies that
// DeriveFailures is nil (not an empty map) when all messages derive
// successfully, so the JSON serialization omits it via omitempty.
func TestBackfill_DEF114_DeriveFailures_NilWhenNoFailures(t *testing.T) {
	ctx := context.Background()
	projectID := uuid.NewString()
	userID := uuid.NewString()
	agentID := uuid.NewString()

	msg := newTestMessage(projectID, "user:alice", userID, "agent:bot", agentID, time.Now())

	msgStore := &mockMessageStore{messages: []store.Message{msg}}
	convStore := &mockConversationStore{}
	agents := &mockAgentLookup{}

	svc := NewBackfillService(convStore, msgStore, agents)
	result, err := svc.Run(ctx, BackfillConfig{ProjectID: projectID})
	require.NoError(t, err)

	assert.Equal(t, 1, result.Attributed)
	assert.Empty(t, result.Errors)
	assert.Nil(t, result.DeriveFailures,
		"DeriveFailures must be nil (not empty map) when no failures occur")
}

// TestBackfill_DEF114_DMKeyCanonicalCause verifies that a non-canonical dm:
// ThreadID produces the dm_key_not_canonical cause.
func TestBackfill_DEF114_DMKeyCanonicalCause(t *testing.T) {
	ctx := context.Background()
	projectID := uuid.NewString()
	userID := "550e8400-e29b-41d4-a716-446655440000"
	agentID := "6ba7b810-9dad-11d1-80b4-00c04fd430c8"

	// Non-canonical: user before agent (canonical order is agent < user).
	msg := newTestMessage(projectID, "user:alice", userID, "agent:bot", agentID, time.Now())

	msgStore := &mockMessageStore{
		messages:        []store.Message{msg},
		legacyThreadIDs: map[string]string{msg.ID: "dm:user:" + userID + ":agent:" + agentID},
	}
	convStore := &mockConversationStore{}
	agents := &mockAgentLookup{}

	svc := NewBackfillService(convStore, msgStore, agents)
	result, err := svc.Run(ctx, BackfillConfig{ProjectID: projectID})
	require.NoError(t, err)

	require.Len(t, result.Errors, 1)
	assert.Contains(t, result.Errors[0], "dm key is not canonical")
	assert.Equal(t, 1, result.DeriveFailures[DeriveErrDMKeyCanonical])
}

// TestBackfill_DEF114_AttributedMessageIDs_Pinned pins the exact set of
// attributed message IDs for a fixture with a known mix of derivable and
// non-derivable messages. A count alone could mask a swap where one message
// moves from attributed to refused while another moves the other way;
// asserting the exact ID set catches that.
func TestBackfill_DEF114_AttributedMessageIDs_Pinned(t *testing.T) {
	ctx := context.Background()
	projectID := uuid.NewString()
	userID := uuid.NewString()
	agentID := uuid.NewString()

	now := time.Now()

	// --- Derivable messages (3) ---

	// DM between UUID principals — case 3 success.
	derivable1 := newTestMessage(projectID, "user:alice", userID,
		"agent:bot", agentID, now.Add(-6*time.Minute))

	// Same pair, reverse direction — same conversation.
	derivable2 := newTestMessage(projectID, "agent:bot", agentID,
		"user:alice", userID, now.Add(-5*time.Minute))

	// Thread-keyed message — case 2 success.
	derivable3 := newTestMessage(projectID, "user:alice", userID,
		"agent:bot", agentID, now.Add(-4*time.Minute))

	// --- Non-derivable messages (3, one per distinct cause) ---

	// Non-UUID sender — principal_pair failure.
	nonDerivable1 := newTestMessage(projectID, "user:alice@example.com",
		"alice@example.com", "agent:bot", agentID, now.Add(-3*time.Minute))

	// Malformed dm: ThreadID — dm_key_parse failure.
	nonDerivable2 := newTestMessage(projectID, "user:alice", userID,
		"agent:bot", agentID, now.Add(-2*time.Minute))

	// Non-canonical dm: ThreadID — dm_key_not_canonical failure.
	nonDerivable3 := newTestMessage(projectID, "user:alice", userID,
		"agent:bot", agentID, now.Add(-1*time.Minute))

	// --- A broadcasted message (skipped, not refused) ---
	skipped := newTestMessage(projectID, "user:alice", userID,
		"agent:bot", agentID, now)
	skipped.Broadcasted = true

	allMsgs := []store.Message{
		derivable1, derivable2, derivable3,
		nonDerivable1, nonDerivable2, nonDerivable3,
		skipped,
	}

	msgStore := &mockMessageStore{
		messages: allMsgs,
		legacyThreadIDs: map[string]string{
			derivable3.ID:    "build-thread",
			nonDerivable2.ID: "dm:agent:" + agentID,
			nonDerivable3.ID: "dm:user:" + userID + ":agent:" + agentID,
		},
	}
	convStore := &mockConversationStore{}
	agents := &mockAgentLookup{}

	svc := NewBackfillService(convStore, msgStore, agents)
	result, err := svc.Run(ctx, BackfillConfig{ProjectID: projectID})
	require.NoError(t, err)

	// --- Pin counts exactly ---
	assert.Equal(t, 7, result.TotalProcessed)
	assert.Equal(t, 3, result.Attributed, "exactly 3 derivable messages")
	assert.Equal(t, 1, result.Skipped, "1 broadcasted message")
	assert.Len(t, result.Errors, 3, "exactly 3 non-derivable messages")

	// --- Pin the exact set of attributed message IDs ---
	wantAttributed := map[string]bool{
		derivable1.ID: true,
		derivable2.ID: true,
		derivable3.ID: true,
	}
	wantRefused := map[string]bool{
		nonDerivable1.ID: true,
		nonDerivable2.ID: true,
		nonDerivable3.ID: true,
	}

	// Check every message was stamped or not stamped as expected.
	for _, msg := range allMsgs {
		stamped, err := msgStore.GetMessage(ctx, msg.ID)
		require.NoError(t, err)

		if wantAttributed[msg.ID] {
			assert.NotEmpty(t, stamped.ConversationID,
				"message %s should be attributed but has no conversation_id", msg.ID)
		} else {
			assert.Empty(t, stamped.ConversationID,
				"message %s should NOT be attributed but has conversation_id=%s",
				msg.ID, stamped.ConversationID)
		}
	}

	// Check that every error entry references a refused message, not a
	// derivable one.
	for _, errStr := range result.Errors {
		foundRefused := false
		for id := range wantRefused {
			if strings.Contains(errStr, id) {
				foundRefused = true
				break
			}
		}
		assert.True(t, foundRefused,
			"error entry must reference a refused message ID: %s", errStr)

		for id := range wantAttributed {
			assert.NotContains(t, errStr, id,
				"error entry must NOT reference an attributed message ID")
		}
	}

	// --- Pin per-cause breakdown ---
	assert.Equal(t, 1, result.DeriveFailures[DeriveErrPrincipalPair])
	assert.Equal(t, 1, result.DeriveFailures[DeriveErrDMKeyParse])
	assert.Equal(t, 1, result.DeriveFailures[DeriveErrDMKeyCanonical])
	assert.Equal(t, 0, result.DeriveFailures[DeriveErrThreadNoProject])

	// --- Self-checking: sum(DeriveFailures) == len(Errors) ---
	assertErrorInvariant(t, result)

	// --- Pin hazardA ---
	assert.Equal(t, 1, result.HazardAEmailCount,
		"exactly one message has non-UUID principals")
}

// assertErrorInvariant checks the structural invariant:
//
//	sum(DeriveFailures) + WriteFailures + ResolutionFailures == len(Errors)
//
// Every Errors entry is recorded through one of addDeriveFailure,
// addWriteFailure, or addResolutionFailure, which enforces this by
// construction. This assertion verifies the invariant holds in tests.
func assertErrorInvariant(t *testing.T, result *BackfillResult) {
	t.Helper()
	deriveTotal := 0
	for _, count := range result.DeriveFailures {
		deriveTotal += count
	}
	classified := deriveTotal + result.WriteFailures + result.ResolutionFailures
	assert.Equal(t, len(result.Errors), classified,
		"sum(DeriveFailures) + WriteFailures + ResolutionFailures must equal len(Errors); "+
			"a mismatch means an error escaped classification. "+
			"DeriveFailures=%v (sum=%d), WriteFailures=%d, ResolutionFailures=%d, len(Errors)=%d",
		result.DeriveFailures, deriveTotal, result.WriteFailures, result.ResolutionFailures, len(result.Errors))
}

// TestBackfill_DEF114_ErrorInvariant is the standalone self-checking
// assertion: sum(DeriveFailures) + WriteFailures == len(Errors).
func TestBackfill_DEF114_ErrorInvariant(t *testing.T) {
	ctx := context.Background()
	projectID := uuid.NewString()
	agentID := uuid.NewString()
	userID := uuid.NewString()

	now := time.Now()

	// Mix of derivable and non-derivable messages.
	badDMMsg := newTestMessage(projectID, "user:alice", userID,
		"agent:bot", agentID, now.Add(-1*time.Minute))
	msgs := []store.Message{
		// Derivable.
		newTestMessage(projectID, "user:alice", userID,
			"agent:bot", agentID, now.Add(-3*time.Minute)),
		// Non-derivable: non-UUID sender (principal_pair).
		newTestMessage(projectID, "user:alice@example.com", "alice@example.com",
			"agent:bot", agentID, now.Add(-2*time.Minute)),
		// Non-derivable: malformed dm: key (dm_key_parse).
		badDMMsg,
	}

	msgStore := &mockMessageStore{
		messages:        msgs,
		legacyThreadIDs: map[string]string{badDMMsg.ID: "dm:agent:" + agentID},
	}
	convStore := &mockConversationStore{}
	agents := &mockAgentLookup{}

	svc := NewBackfillService(convStore, msgStore, agents)
	result, err := svc.Run(ctx, BackfillConfig{ProjectID: projectID})
	require.NoError(t, err)

	assert.Equal(t, 1, result.Attributed)
	assert.Len(t, result.Errors, 2)

	// The self-checking invariant.
	assertErrorInvariant(t, result)
}

// ---------------------------------------------------------------------------
// Write-failure invariant tests (DEF-119/DEF-120 broken-invariant fix)
// ---------------------------------------------------------------------------

// failingAddParticipantStore wraps mockConversationStore and returns an
// error from AddParticipant for a specific principal kind, simulating a
// post-derivation write failure.
type failingAddParticipantStore struct {
	mockConversationStore
	failKind string // principal kind that triggers the failure
}

func (f *failingAddParticipantStore) AddParticipant(_ context.Context, p *store.ConversationParticipant) error {
	if p.PrincipalKind == f.failKind {
		return fmt.Errorf("invalid enum value for principal_kind: %s", p.PrincipalKind)
	}
	return f.mockConversationStore.AddParticipant(context.Background(), p)
}

// TestBackfill_WriteFailure_CountedSeparately verifies that post-derivation
// write failures are counted in WriteFailures (not DeriveFailures) and that
// the honest invariant sum(DeriveFailures) + WriteFailures == len(Errors)
// holds when both populations are present.
//
// This is the test the broken invariant lacked: a fixture that actually
// contains a write failure, proving the two populations are distinct.
func TestBackfill_WriteFailure_CountedSeparately(t *testing.T) {
	ctx := context.Background()
	projectID := uuid.NewString()
	agentID := uuid.NewString()

	now := time.Now()

	// A derivable message — key derivation will succeed.
	userID := uuid.NewString()
	msgOK := newTestMessage(projectID, "user:alice", userID,
		"agent:bot", agentID, now.Add(-2*time.Minute))

	// A non-derivable message — key derivation will fail (principal_pair).
	msgDeriveFail := newTestMessage(projectID, "user:alice@example.com",
		"alice@example.com", "agent:bot", agentID, now.Add(-1*time.Minute))

	msgStore := &mockMessageStore{messages: []store.Message{msgOK, msgDeriveFail}}

	// Use a conversation store that fails AddParticipant for "agent" kind,
	// simulating a post-derivation write failure on the derivable message.
	convStore := &failingAddParticipantStore{failKind: "agent"}
	agents := &mockAgentLookup{}

	svc := NewBackfillService(convStore, msgStore, agents)
	result, err := svc.Run(ctx, BackfillConfig{ProjectID: projectID})
	require.NoError(t, err)

	assert.Equal(t, 2, result.TotalProcessed)

	// One derive failure (principal_pair), one write failure (AddParticipant).
	assert.Equal(t, 1, result.DeriveFailures[DeriveErrPrincipalPair],
		"one message should fail at derivation")
	assert.Equal(t, 1, result.WriteFailures,
		"one message should produce a post-derivation write failure")

	// Total errors = derive failures + write failures.
	assert.Equal(t, 2, len(result.Errors), "should have exactly 2 errors total")

	// The honest invariant must hold.
	assertErrorInvariant(t, result)
}

// TestBackfill_WriteFailure_OnlyWriteFailures verifies the invariant when
// ALL errors are write failures and there are zero derive failures.
func TestBackfill_WriteFailure_OnlyWriteFailures(t *testing.T) {
	ctx := context.Background()
	projectID := uuid.NewString()
	agentID := uuid.NewString()
	userID := uuid.NewString()

	// One derivable message — key derivation succeeds but persist fails.
	msg := newTestMessage(projectID, "user:alice", userID,
		"agent:bot", agentID, time.Now())

	msgStore := &mockMessageStore{messages: []store.Message{msg}}
	convStore := &failingAddParticipantStore{failKind: "agent"}
	agents := &mockAgentLookup{}

	svc := NewBackfillService(convStore, msgStore, agents)
	result, err := svc.Run(ctx, BackfillConfig{ProjectID: projectID})
	require.NoError(t, err)

	assert.Equal(t, 1, result.TotalProcessed)
	assert.Equal(t, 0, len(result.DeriveFailures), "no derive failures")
	assert.Equal(t, 1, result.WriteFailures, "one write failure")
	assert.Equal(t, 1, len(result.Errors))

	// Invariant: 0 + 1 == 1.
	assertErrorInvariant(t, result)
}

// ---------------------------------------------------------------------------
// Resolution-failure invariant tests
// ---------------------------------------------------------------------------

// failingAgentLookup returns a generic store error (not ErrNotFound, not
// ErrInvalidInput) for any slug lookup, simulating a database/infra error
// in NormalizeAgentRef.
type failingAgentLookup struct {
	err error
}

func (f *failingAgentLookup) GetAgentBySlug(_ context.Context, _, _ string) (*store.Agent, error) {
	return nil, f.err
}

// TestBackfill_ResolutionFailure_CountedSeparately verifies that a generic
// error from NormalizeAgentRef in resolveGroup is counted in
// ResolutionFailures (not DeriveFailures or WriteFailures) and that the
// structural invariant holds.
//
// This is the error path that was uncounted before the structural fix:
// resolveGroup appended to Errors without incrementing any bucket.
func TestBackfill_ResolutionFailure_CountedSeparately(t *testing.T) {
	ctx := context.Background()
	projectID := uuid.NewString()
	userID := uuid.NewString()
	agentID := uuid.NewString()

	// A derivable message with a non-UUID AgentID (slug) that triggers
	// NormalizeAgentRef in resolveGroup.
	msg := newTestMessage(projectID, "user:alice", userID,
		"agent:bot", agentID, time.Now())
	msg.AgentID = "some-agent-slug" // slug, not UUID — triggers resolution

	msgStore := &mockMessageStore{messages: []store.Message{msg}}
	convStore := &mockConversationStore{}

	// Agent lookup returns a generic error — not ErrNotFound, not ErrInvalidInput.
	agents := &failingAgentLookup{err: fmt.Errorf("database connection timeout")}

	svc := NewBackfillService(convStore, msgStore, agents)
	result, err := svc.Run(ctx, BackfillConfig{ProjectID: projectID})
	require.NoError(t, err)

	assert.Equal(t, 1, result.TotalProcessed)
	assert.Equal(t, 1, result.Attributed, "message is attributed despite resolution failure")
	assert.Equal(t, 0, len(result.DeriveFailures), "no derive failures")
	assert.Equal(t, 0, result.WriteFailures, "no write failures")
	assert.Equal(t, 1, result.ResolutionFailures, "one resolution failure")
	assert.Equal(t, 1, len(result.Errors))
	assert.Contains(t, result.Errors[0], "resolving agent ref")
	assert.Contains(t, result.Errors[0], "database connection timeout")

	// The structural invariant must hold.
	assertErrorInvariant(t, result)
}

// TestBackfill_MixedFailures_AllThreeBuckets verifies the invariant when
// derive, write, AND resolution failures are all present simultaneously.
func TestBackfill_MixedFailures_AllThreeBuckets(t *testing.T) {
	ctx := context.Background()
	projectID := uuid.NewString()
	agentID := uuid.NewString()

	now := time.Now()

	// Message 1: derivable, with slug AgentID → resolution failure.
	userID1 := uuid.NewString()
	msgResolveFail := newTestMessage(projectID, "user:alice", userID1,
		"agent:bot", agentID, now.Add(-3*time.Minute))
	msgResolveFail.AgentID = "broken-slug-1"

	// Message 2: non-derivable → derive failure.
	msgDeriveFail := newTestMessage(projectID, "user:alice@example.com",
		"alice@example.com", "agent:bot", agentID, now.Add(-2*time.Minute))

	// Message 3: derivable, different pair (so different group), with slug
	// AgentID → resolution failure + write failure from AddParticipant.
	userID3 := uuid.NewString()
	agentID3 := uuid.NewString()
	msgWriteFail := newTestMessage(projectID, "user:bob", userID3,
		"agent:helper", agentID3, now.Add(-1*time.Minute))
	msgWriteFail.AgentID = "broken-slug-2"

	msgStore := &mockMessageStore{messages: []store.Message{
		msgResolveFail, msgDeriveFail, msgWriteFail,
	}}
	// Write failure on AddParticipant for "agent" kind.
	convStore := &failingAddParticipantStore{failKind: "agent"}
	// Resolution failure on all slug lookups.
	agents := &failingAgentLookup{err: fmt.Errorf("store unavailable")}

	svc := NewBackfillService(convStore, msgStore, agents)
	result, err := svc.Run(ctx, BackfillConfig{ProjectID: projectID})
	require.NoError(t, err)

	assert.Equal(t, 3, result.TotalProcessed)

	// One derive failure (principal_pair).
	assert.Equal(t, 1, result.DeriveFailures[DeriveErrPrincipalPair])

	// Two resolution failures (both slug messages trigger it in resolveGroup).
	assert.Equal(t, 2, result.ResolutionFailures)

	// Write failures from AddParticipant (agent kind fails for each group).
	assert.True(t, result.WriteFailures > 0, "should have write failures")

	// The structural invariant must hold across all three buckets.
	assertErrorInvariant(t, result)
}

// ---------------------------------------------------------------------------
// DEF-156 P3: Channel-conflict refusal and unmappable channel
// ---------------------------------------------------------------------------

func TestBackfill_DEF156_ChannelConflict_GroupRefused(t *testing.T) {
	// Two messages in the same thread disagree on channel.
	// The group must be refused, no messages stamped, and the failure
	// lands in BackfillResult.DeriveFailures under surface_conflict.
	ctx := context.Background()
	projectID := uuid.NewString()
	userID := uuid.NewString()
	agentID := uuid.NewString()

	now := time.Now()

	msg1 := newTestMessage(projectID, "user:alice", userID, "agent:bot", agentID, now.Add(-2*time.Minute))
	msg1.Channel = "web"

	msg2 := newTestMessage(projectID, "user:alice", userID, "agent:bot", agentID, now.Add(-1*time.Minute))
	msg2.Channel = "discord" // different from msg1 — channel conflict

	msgStore := &mockMessageStore{
		messages: []store.Message{msg1, msg2},
		legacyThreadIDs: map[string]string{
			msg1.ID: "conflict-thread",
			msg2.ID: "conflict-thread",
		},
	}
	convStore := &mockConversationStore{}
	agents := &mockAgentLookup{}

	svc := NewBackfillService(convStore, msgStore, agents)
	result, err := svc.Run(ctx, BackfillConfig{ProjectID: projectID})
	require.NoError(t, err)

	assert.Equal(t, 2, result.TotalProcessed)

	// Both messages should be refused — no conversations created, nothing stamped.
	assert.Equal(t, 0, result.ConversationsCreated,
		"no conversations should be created for a conflicting group")
	assert.Equal(t, 0, result.Attributed,
		"no messages should be attributed for a conflicting group")

	// Messages must NOT be stamped.
	unstamped1, _ := msgStore.GetMessage(ctx, msg1.ID)
	assert.Empty(t, unstamped1.ConversationID, "msg1 must not be stamped")
	unstamped2, _ := msgStore.GetMessage(ctx, msg2.ID)
	assert.Empty(t, unstamped2.ConversationID, "msg2 must not be stamped")

	// Failure must land in DeriveFailures under surface_conflict.
	assert.True(t, result.DeriveFailures[DeriveErrSurfaceConflict] > 0,
		"channel conflict must be reported in DeriveFailures[%s]", DeriveErrSurfaceConflict)

	// Structural invariant must hold.
	assertErrorInvariant(t, result)
}

// TestBackfill_DEF156_ChannelConflict_DryRun verifies that dry-run mode also
// detects and reports channel conflicts, matching the behavior of the real
// (non-dry-run) path. Before the #1495 fix, dry-run skipped channel-conflict
// detection and counted conflicting groups as Attributed/Inferred.
func TestBackfill_DEF156_ChannelConflict_DryRun(t *testing.T) {
	ctx := context.Background()
	projectID := uuid.NewString()
	userID := uuid.NewString()
	agentID := uuid.NewString()

	now := time.Now()

	msg1 := newTestMessage(projectID, "user:alice", userID, "agent:bot", agentID, now.Add(-2*time.Minute))
	msg1.Channel = "web" // maps to "native"

	msg2 := newTestMessage(projectID, "user:alice", userID, "agent:bot", agentID, now.Add(-1*time.Minute))
	msg2.Channel = "discord" // maps to "discord" — conflicts with "native"

	msgStore := &mockMessageStore{
		messages: []store.Message{msg1, msg2},
		legacyThreadIDs: map[string]string{
			msg1.ID: "dryrun-conflict-thread",
			msg2.ID: "dryrun-conflict-thread",
		},
	}
	convStore := &mockConversationStore{}
	agents := &mockAgentLookup{}

	svc := NewBackfillService(convStore, msgStore, agents)
	result, err := svc.Run(ctx, BackfillConfig{ProjectID: projectID, DryRun: true})
	require.NoError(t, err)

	assert.Equal(t, 2, result.TotalProcessed)

	// Dry-run must NOT count conflicting messages as Attributed or Inferred.
	assert.Equal(t, 0, result.Attributed,
		"dry-run must not count channel-conflict messages as attributed")
	assert.Equal(t, 0, result.Inferred,
		"dry-run must not count channel-conflict messages as inferred")
	assert.Equal(t, 0, result.ConversationsCreated,
		"dry-run must not count conversations for conflicting groups")

	// Both messages must be reported as DeriveFailures under surface_conflict.
	assert.Equal(t, 2, result.DeriveFailures[DeriveErrSurfaceConflict],
		"dry-run must report channel conflicts in DeriveFailures[%s]", DeriveErrSurfaceConflict)

	// Structural invariant must hold.
	assertErrorInvariant(t, result)
}

// ---------------------------------------------------------------------------
// #1493: Mixed empty/web channels must not produce a surface conflict
// ---------------------------------------------------------------------------

func TestBackfill_1493_MixedEmptyAndWebChannel_NoConflict(t *testing.T) {
	// Two messages for the same UUID principal pair: one with Channel=""
	// and one with Channel="web". Both map to surface "native" via
	// ChannelToSurfaceStrict. After #1493, the backfill normalizes
	// channels to surfaces before comparing, so these must NOT conflict.
	ctx := context.Background()
	projectID := uuid.NewString()
	userID := uuid.NewString()
	agentID := uuid.NewString()

	now := time.Now()

	msg1 := newTestMessage(projectID, "user:alice", userID, "agent:bot", agentID, now.Add(-2*time.Minute))
	msg1.Channel = "" // maps to "native"

	msg2 := newTestMessage(projectID, "user:alice", userID, "agent:bot", agentID, now.Add(-1*time.Minute))
	msg2.Channel = "web" // also maps to "native"

	msgStore := &mockMessageStore{messages: []store.Message{msg1, msg2}}
	convStore := &mockConversationStore{}
	agents := &mockAgentLookup{}

	svc := NewBackfillService(convStore, msgStore, agents)
	result, err := svc.Run(ctx, BackfillConfig{ProjectID: projectID})
	require.NoError(t, err)

	assert.Equal(t, 2, result.TotalProcessed)
	assert.Equal(t, 2, result.Attributed,
		"both messages must be attributed (same native surface)")
	assert.Equal(t, 1, result.ConversationsCreated,
		"both messages belong to one conversation")
	assert.Equal(t, 0, result.DeriveFailures[DeriveErrSurfaceConflict],
		"no surface conflict for same-surface messages")

	// Both messages must be stamped with the same conversation ID.
	stamped1, _ := msgStore.GetMessage(ctx, msg1.ID)
	stamped2, _ := msgStore.GetMessage(ctx, msg2.ID)
	assert.NotEmpty(t, stamped1.ConversationID)
	assert.Equal(t, stamped1.ConversationID, stamped2.ConversationID,
		"empty-channel and web-channel messages must share a conversation")

	// Structural invariant.
	assertErrorInvariant(t, result)
}

func TestBackfill_1493_GenuineSurfaceConflict_StillDetected(t *testing.T) {
	// Two messages for the same thread: one with Channel="" (native) and
	// one with Channel="discord". These are genuinely different surfaces
	// and must still produce a surface conflict after #1493.
	ctx := context.Background()
	projectID := uuid.NewString()
	userID := uuid.NewString()
	agentID := uuid.NewString()

	now := time.Now()

	msg1 := newTestMessage(projectID, "user:alice", userID, "agent:bot", agentID, now.Add(-2*time.Minute))
	msg1.Channel = "" // maps to "native"

	msg2 := newTestMessage(projectID, "user:alice", userID, "agent:bot", agentID, now.Add(-1*time.Minute))
	msg2.Channel = "discord" // maps to "discord"

	msgStore := &mockMessageStore{
		messages: []store.Message{msg1, msg2},
		legacyThreadIDs: map[string]string{
			msg1.ID: "mixed-surface-thread",
			msg2.ID: "mixed-surface-thread",
		},
	}
	convStore := &mockConversationStore{}
	agents := &mockAgentLookup{}

	svc := NewBackfillService(convStore, msgStore, agents)
	result, err := svc.Run(ctx, BackfillConfig{ProjectID: projectID})
	require.NoError(t, err)

	assert.Equal(t, 2, result.TotalProcessed)
	assert.Equal(t, 0, result.Attributed,
		"no messages attributed when surfaces genuinely conflict")
	assert.Equal(t, 0, result.ConversationsCreated,
		"no conversation created for conflicting surfaces")
	assert.True(t, result.DeriveFailures[DeriveErrSurfaceConflict] > 0,
		"genuine surface conflict must be detected")

	// Messages must NOT be stamped.
	unstamped1, _ := msgStore.GetMessage(ctx, msg1.ID)
	unstamped2, _ := msgStore.GetMessage(ctx, msg2.ID)
	assert.Empty(t, unstamped1.ConversationID)
	assert.Empty(t, unstamped2.ConversationID)

	// Structural invariant.
	assertErrorInvariant(t, result)
}

func TestBackfill_DEF156_UnmappableChannel_MessageRefused(t *testing.T) {
	// A message with an unmappable channel must be refused at derive time
	// and land in DeriveFailures under surface_unmap.
	ctx := context.Background()
	projectID := uuid.NewString()
	userID := uuid.NewString()
	agentID := uuid.NewString()

	now := time.Now()

	msg := newTestMessage(projectID, "user:alice", userID, "agent:bot", agentID, now)
	msg.Channel = "irc" // not a valid surface, not in channelToSurface map

	msgStore := &mockMessageStore{
		messages:        []store.Message{msg},
		legacyThreadIDs: map[string]string{msg.ID: "irc-thread"},
	}
	convStore := &mockConversationStore{}
	agents := &mockAgentLookup{}

	svc := NewBackfillService(convStore, msgStore, agents)
	result, err := svc.Run(ctx, BackfillConfig{ProjectID: projectID})
	require.NoError(t, err)

	assert.Equal(t, 1, result.TotalProcessed)
	assert.Equal(t, 0, result.ConversationsCreated,
		"no conversations for an unmappable channel")
	assert.Equal(t, 0, result.Attributed,
		"no messages attributed for an unmappable channel")

	// Message must NOT be stamped.
	unstamped, _ := msgStore.GetMessage(ctx, msg.ID)
	assert.Empty(t, unstamped.ConversationID, "unmappable message must not be stamped")

	// Failure must land in DeriveFailures under surface_unmap.
	assert.Equal(t, 1, result.DeriveFailures[DeriveErrSurfaceUnmap],
		"unmappable channel must be reported in DeriveFailures[%s]", DeriveErrSurfaceUnmap)

	// Structural invariant must hold.
	assertErrorInvariant(t, result)
}

// projectMismatchConvStore refuses every upsert the way the store refuses a
// key that already names a conversation of another project.
type projectMismatchConvStore struct {
	mockConversationStore
}

func (m *projectMismatchConvStore) UpsertConversationByExternalRef(_ context.Context, _ *store.Conversation) (*store.Conversation, error) {
	return nil, fmt.Errorf("wrapped: %w", store.ErrConversationProjectMismatch)
}

// TestBackfill_KeyOfOtherProjectSkipsGroup: when the store keeps an existing
// conversation in its own project, the backfill leaves that group's messages
// unstamped, counts them as skipped and records no error.
func TestBackfill_KeyOfOtherProjectSkipsGroup(t *testing.T) {
	ctx := context.Background()
	projectID := uuid.NewString()
	agentID := uuid.NewString()
	now := time.Now()

	msg1 := newTestMessage(projectID, "user:alice", uuid.NewString(), "agent:bot", agentID, now.Add(-2*time.Minute))
	msg2 := newTestMessage(projectID, "user:bob", uuid.NewString(), "agent:bot", agentID, now.Add(-1*time.Minute))

	msgStore := &mockMessageStore{
		messages: []store.Message{msg1, msg2},
		legacyThreadIDs: map[string]string{
			msg1.ID: "deploy-thread",
			msg2.ID: "deploy-thread",
		},
	}
	svc := NewBackfillService(&projectMismatchConvStore{}, msgStore, &mockAgentLookup{})
	result, err := svc.Run(ctx, BackfillConfig{ProjectID: projectID})
	require.NoError(t, err)

	assert.Equal(t, 2, result.Skipped)
	assert.Zero(t, result.WriteFailures)
	assert.Empty(t, result.Errors)
	assert.Zero(t, result.ConversationsCreated)
	for _, id := range []string{msg1.ID, msg2.ID} {
		got, gErr := msgStore.GetMessage(ctx, id)
		require.NoError(t, gErr)
		assert.Empty(t, got.ConversationID, "message %s stays unstamped", id)
	}
	assertErrorInvariant(t, result)
}
