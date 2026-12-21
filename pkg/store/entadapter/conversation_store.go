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

package entadapter

import (
	"context"
	"fmt"
	"log/slog"
	"time"

	entsql "entgo.io/ent/dialect/sql"
	"github.com/GoogleCloudPlatform/scion/pkg/ent"
	"github.com/GoogleCloudPlatform/scion/pkg/ent/conversation"
	"github.com/GoogleCloudPlatform/scion/pkg/ent/conversationparticipant"
	"github.com/GoogleCloudPlatform/scion/pkg/ent/messageaddressee"
	"github.com/GoogleCloudPlatform/scion/pkg/messages"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/google/uuid"
)

// ConversationStore implements store.ConversationStore using the Ent ORM.
type ConversationStore struct {
	client *ent.Client
	inTx   bool // true when client wraps an ambient WithTx transaction
}

// NewConversationStore creates a new Ent-backed ConversationStore.
func NewConversationStore(client *ent.Client) *ConversationStore {
	return &ConversationStore{client: client}
}

// ---------------------------------------------------------------------------
// Conversion helpers
// ---------------------------------------------------------------------------

func entConversationToStore(e *ent.Conversation) *store.Conversation {
	c := &store.Conversation{
		ID:             e.ID.String(),
		Kind:           string(e.Kind),
		Surface:        string(e.Surface),
		ExternalRef:    e.ExternalRef,
		ParentRef:      e.ParentRef,
		DisplayName:    e.DisplayName,
		DriftState:     string(e.DriftState),
		LastActivityAt: e.LastActivityAt,
		CreatedAt:      e.CreatedAt,
		ArchivedAt:     e.ArchivedAt,
		DeletedAt:      e.DeletedAt,
	}
	if e.ProjectID != nil {
		s := e.ProjectID.String()
		c.ProjectID = &s
	}
	if e.DefaultAgentID != nil {
		s := e.DefaultAgentID.String()
		c.DefaultAgentID = &s
	}
	return c
}

func entParticipantToStore(e *ent.ConversationParticipant) store.ConversationParticipant {
	return store.ConversationParticipant{
		ID:             e.ID.String(),
		ConversationID: e.ConversationID.String(),
		PrincipalKind:  string(e.PrincipalKind),
		PrincipalID:    e.PrincipalID,
		Role:           string(e.Role),
		JoinedAt:       e.JoinedAt,
		LeftAt:         e.LeftAt,
	}
}

func entAddresseeToStore(e *ent.MessageAddressee) store.MessageAddressee {
	return store.MessageAddressee{
		ID:            e.ID.String(),
		MessageID:     e.MessageID.String(),
		PrincipalKind: string(e.PrincipalKind),
		PrincipalID:   e.PrincipalID,
		Via:           string(e.Via),
		DeliveryState: string(e.DeliveryState),
		FailureReason: e.FailureReason,
	}
}

// validateDefaultAgentID checks that the provided DefaultAgentID is a valid UUID.
// Slugs are rejected — the store layer only accepts UUIDs.
func validateDefaultAgentID(id *string) (*uuid.UUID, error) {
	if id == nil {
		return nil, nil
	}
	uid, err := uuid.Parse(*id)
	if err != nil {
		return nil, fmt.Errorf("defaultAgentId must be a valid UUID, got %q: %w", *id, store.ErrInvalidInput)
	}
	return &uid, nil
}

// ---------------------------------------------------------------------------
// Conversation CRUD
// ---------------------------------------------------------------------------

// CreateConversation creates a new conversation.
func (s *ConversationStore) CreateConversation(ctx context.Context, conv *store.Conversation) error {
	if conv == nil {
		return fmt.Errorf("conversation is nil: %w", store.ErrInvalidInput)
	}
	// A direct conversation's external_ref IS the access control basis: the DM
	// key names who is entitled to see the messages. A keyless direct row has no
	// ACL at all.
	//
	// A group conversation's external_ref is its routing key: the "thread:…"
	// string that ParseThreadConversationExternalRef decomposes to route a
	// group reply (handlers_agent_messaging.go:655). An empty ref yields
	// HTTP 500 and no delivery (DEF-166). Post-DEF-156, all group conversation
	// creation paths derive a non-empty external_ref via
	// ThreadConversationExternalRef; an empty one here is a derivation bug,
	// not a legitimate omission. However, CreateConversation does not yet
	// enforce this for groups — that guard is deferred until the CHECK
	// constraint migration (see DEF-166-guard-patch.diff in the scratchpad).
	//
	// The two kinds have different failure consequences — direct: ACL breach;
	// group: silent non-delivery — but both require a non-empty external_ref.
	if conv.Kind == "direct" && conv.ExternalRef == "" {
		return fmt.Errorf("direct conversation requires a non-empty external_ref (the DM key is the access authority): %w", store.ErrInvalidInput)
	}
	if conv.ID == "" {
		return fmt.Errorf("conversation ID is required: %w", store.ErrInvalidInput)
	}
	uid, err := parseUUID(conv.ID)
	if err != nil {
		return err
	}

	agentUID, err := validateDefaultAgentID(conv.DefaultAgentID)
	if err != nil {
		return err
	}

	create := s.client.Conversation.Create().
		SetID(uid).
		SetKind(conversation.Kind(conv.Kind)).
		SetSurface(conversation.Surface(conv.Surface)).
		SetExternalRef(conv.ExternalRef).
		SetParentRef(conv.ParentRef).
		SetDisplayName(conv.DisplayName).
		SetDriftState(conversation.DriftState(conv.DriftState))

	if conv.ProjectID != nil {
		pid, err := parseUUID(*conv.ProjectID)
		if err != nil {
			return err
		}
		create.SetProjectID(pid)
	}
	if agentUID != nil {
		create.SetDefaultAgentID(*agentUID)
	}
	if !conv.LastActivityAt.IsZero() {
		create.SetLastActivityAt(conv.LastActivityAt)
	}
	if !conv.CreatedAt.IsZero() {
		create.SetCreatedAt(conv.CreatedAt)
	}
	if conv.ArchivedAt != nil {
		create.SetArchivedAt(*conv.ArchivedAt)
	}
	if conv.DeletedAt != nil {
		create.SetDeletedAt(*conv.DeletedAt)
	}
	// Default drift_state if not set.
	if conv.DriftState == "" {
		create.SetDriftState(conversation.DriftStateActive)
	}

	created, err := create.Save(ctx)
	if err != nil {
		return mapError(err)
	}
	conv.CreatedAt = created.CreatedAt
	conv.LastActivityAt = created.LastActivityAt
	conv.DriftState = string(created.DriftState)
	return nil
}

// GetConversation retrieves a conversation by ID, excluding soft-deleted rows.
func (s *ConversationStore) GetConversation(ctx context.Context, id string) (*store.Conversation, error) {
	uid, err := parseGetID(id)
	if err != nil {
		return nil, err
	}
	e, err := s.client.Conversation.Query().
		Where(
			conversation.IDEQ(uid),
			conversation.DeletedAtIsNil(),
		).
		Only(ctx)
	if err != nil {
		return nil, mapError(err)
	}
	return entConversationToStore(e), nil
}

// UpdateConversation updates an existing conversation's mutable metadata.
//
// Lifecycle timestamps (archived_at and deleted_at) are intentionally NOT
// written here: they are owned solely by the lifecycle store methods
// (DeleteConversation, SoftDeleteDM, DeleteTopic, and archive helpers) so a
// caller with a stale Conversation snapshot (such as default-agent updates or
// ref repair) can never clear or resurrect a concurrent archive or delete.
func (s *ConversationStore) UpdateConversation(ctx context.Context, conv *store.Conversation) error {
	if conv == nil {
		return fmt.Errorf("conversation is nil: %w", store.ErrInvalidInput)
	}
	uid, err := parseUUID(conv.ID)
	if err != nil {
		return err
	}

	agentUID, err := validateDefaultAgentID(conv.DefaultAgentID)
	if err != nil {
		return err
	}

	return s.updateConversation(ctx, s.client, uid, agentUID, conv)
}

// updateConversation is UpdateConversation's single predicated UPDATE, run
// on c (the store's client or a transactional one).
func (s *ConversationStore) updateConversation(ctx context.Context, c *ent.Client, uid uuid.UUID, agentUID *uuid.UUID, conv *store.Conversation) error {
	update := c.Conversation.UpdateOneID(uid).
		SetKind(conversation.Kind(conv.Kind)).
		SetSurface(conversation.Surface(conv.Surface)).
		SetExternalRef(conv.ExternalRef).
		SetParentRef(conv.ParentRef).
		SetDisplayName(conv.DisplayName).
		SetDriftState(conversation.DriftState(conv.DriftState)).
		SetLastActivityAt(conv.LastActivityAt)

	// A conversation keeps the project it was created with. The rule is
	// enforced by predicates on this one UPDATE statement, evaluated against
	// the stored row, so there is no read-then-write window:
	//   - a requested project matches only a row already in that project;
	//   - no requested project clears the project of a direct conversation
	//     (direct conversations carry no project) and otherwise matches only
	//     a row that has no project.
	if conv.ProjectID != nil {
		pid, err := parseUUID(*conv.ProjectID)
		if err != nil {
			return err
		}
		update.Where(conversation.ProjectIDEQ(pid))
	} else {
		update.Where(conversation.Or(
			conversation.KindEQ(conversation.KindDirect),
			conversation.ProjectIDIsNil(),
		)).ClearProjectID()
	}
	if agentUID != nil {
		update.SetDefaultAgentID(*agentUID)
	} else {
		update.ClearDefaultAgentID()
	}

	_, err := update.Save(ctx)
	if err != nil {
		if ent.IsNotFound(err) {
			// The predicated update matched no row. If the row exists, its
			// project differs from the requested one.
			exists, qErr := c.Conversation.Query().
				Where(conversation.IDEQ(uid)).
				Exist(ctx)
			if qErr != nil {
				return mapError(qErr)
			}
			if exists {
				return store.ErrConversationProjectMismatch
			}
		}
		return mapError(err)
	}
	return nil
}

// DeleteConversation soft-deletes a conversation by setting deleted_at, and
// removes its thread group membership in the same transaction
// (ptone/scion#4424, design section 7a).
func (s *ConversationStore) DeleteConversation(ctx context.Context, id string) error {
	uid, err := parseUUID(id)
	if err != nil {
		return err
	}
	return runInEntTx(ctx, s.client, s.inTx, func(c *ent.Client) error {
		n, err := c.Conversation.Update().
			Where(
				conversation.IDEQ(uid),
				conversation.DeletedAtIsNil(),
			).
			SetDeletedAt(time.Now()).
			Save(ctx)
		if err != nil {
			return err
		}
		if n == 0 {
			return store.ErrNotFound
		}
		if _, _, err := deleteChatTriggerDataForConversation(ctx, c, uid); err != nil {
			return err
		}
		return removeThreadGroupMembersForConversation(ctx, c, uid)
	})
}

// SetConversationArchived sets or clears conversations.archived_at on a live
// (deleted_at IS NULL) conversation. Archiving an already-archived row is
// idempotent and preserves its existing archived_at timestamp.
func (s *ConversationStore) SetConversationArchived(ctx context.Context, id string, at *time.Time, pred store.ArchivePredicate) (*store.Conversation, error) {
	uid, err := parseUUID(id)
	if err != nil {
		return nil, err
	}

	if at != nil {
		ts := at.UTC().Truncate(time.Microsecond)
		upd := s.client.Conversation.Update().
			Where(
				conversation.IDEQ(uid),
				conversation.DeletedAtIsNil(),
				conversation.ArchivedAtIsNil(),
			).
			SetArchivedAt(ts)
		if pred.InactiveBefore != nil {
			upd.Where(conversation.LastActivityAtLT(pred.InactiveBefore.UTC()))
		}
		n, err := upd.Save(ctx)
		if err != nil {
			return nil, mapError(err)
		}
		if n == 0 {
			// Either missing/deleted, already archived, or failed InactiveBefore.
			existing, getErr := s.GetConversation(ctx, id)
			if getErr != nil {
				return nil, getErr
			}
			if existing.ArchivedAt == nil {
				// Row is live and unarchived, so InactiveBefore did not match.
				return nil, store.ErrNotFound
			}
			if pred.InactiveBefore != nil && !existing.LastActivityAt.Before(pred.InactiveBefore.UTC()) {
				return nil, store.ErrNotFound
			}
			return existing, nil
		}
		return s.GetConversation(ctx, id)
	}

	upd := s.client.Conversation.Update().
		Where(
			conversation.IDEQ(uid),
			conversation.DeletedAtIsNil(),
		).
		ClearArchivedAt()
	if pred.InactiveBefore != nil {
		upd.Where(conversation.LastActivityAtLT(pred.InactiveBefore.UTC()))
	}
	n, err := upd.Save(ctx)
	if err != nil {
		return nil, mapError(err)
	}
	if n == 0 {
		return nil, store.ErrNotFound
	}
	return s.GetConversation(ctx, id)
}

// applyConversationArchivedFilter applies filter.Archived to an Ent
// ConversationQuery. Empty or ArchivedExclude excludes archived rows.
func applyConversationArchivedFilter(query *ent.ConversationQuery, archived store.ArchivedFilter) {
	switch archived {
	case store.ArchivedInclude:
		// No archived_at predicate.
	case store.ArchivedOnly:
		query.Where(conversation.ArchivedAtNotNil())
	default:
		// "" or store.ArchivedExclude
		query.Where(conversation.ArchivedAtIsNil())
	}
}

// ListConversations returns conversations matching the filter, excluding
// soft-deleted rows. Supports cursor-based pagination.
func (s *ConversationStore) ListConversations(ctx context.Context, filter store.ConversationFilter, opts store.ListOptions) (*store.ListResult[store.Conversation], error) {
	query := s.client.Conversation.Query().
		Where(conversation.DeletedAtIsNil())
	applyConversationArchivedFilter(query, filter.Archived)

	if filter.ProjectID != "" {
		pid, err := parseUUID(filter.ProjectID)
		if err != nil {
			return nil, err
		}
		query.Where(conversation.ProjectIDEQ(pid))
	}
	if filter.Kind != "" {
		query.Where(conversation.KindEQ(conversation.Kind(filter.Kind)))
	}
	if filter.Surface != "" {
		query.Where(conversation.SurfaceEQ(conversation.Surface(filter.Surface)))
	}
	if filter.DriftState != "" {
		query.Where(conversation.DriftStateEQ(conversation.DriftState(filter.DriftState)))
	}

	// Review round 2 finding #5: honor SkipTotalCount like the other
	// stores (agent_store.go, group_store.go, ...) — a caller paging
	// through every row (e.g. the conversation listing union) was already
	// passing this flag, but it was silently ignored, so every page still
	// ran a full COUNT.
	totalCount := 0
	if !opts.SkipTotalCount {
		var err error
		totalCount, err = query.Clone().Count(ctx)
		if err != nil {
			return nil, err
		}
	}

	// Cursor-based keyset pagination using the same encoding as message_store.
	if opts.Cursor != "" {
		cursorCreated, cursorID, err := decodeCursor(opts.Cursor)
		if err != nil {
			return nil, fmt.Errorf("invalid cursor: %w", err)
		}
		query.Where(conversation.Or(
			conversation.LastActivityAtLT(cursorCreated),
			conversation.And(
				conversation.LastActivityAtEQ(cursorCreated),
				conversation.IDLT(cursorID),
			),
		))
	}

	limit := clampLimit(opts.Limit)
	entities, err := query.
		Order(conversation.ByLastActivityAt(entsql.OrderDesc())).
		Order(conversation.ByID(entsql.OrderDesc())).
		Limit(limit + 1).
		All(ctx)
	if err != nil {
		return nil, err
	}

	items := make([]store.Conversation, 0, len(entities))
	for _, e := range entities {
		items = append(items, *entConversationToStore(e))
	}

	result := &store.ListResult[store.Conversation]{TotalCount: totalCount}
	if len(items) > limit {
		result.Items = items[:limit]
		last := items[limit-1]
		result.NextCursor = encodeCursor(last.LastActivityAt, last.ID)
	} else {
		result.Items = items
	}
	return result, nil
}

// GetConversationByExternalRef looks up a conversation by (surface, external_ref).
// Returns store.ErrNotFound if no matching active (non-deleted) conversation exists.
func (s *ConversationStore) GetConversationByExternalRef(ctx context.Context, surface, externalRef string) (*store.Conversation, error) {
	if externalRef == "" {
		return nil, fmt.Errorf("externalRef is required: %w", store.ErrInvalidInput)
	}
	if surface == "" {
		surface = "native"
	}

	e, err := s.client.Conversation.Query().
		Where(
			conversation.SurfaceEQ(conversation.Surface(surface)),
			conversation.ExternalRefEQ(externalRef),
			conversation.DeletedAtIsNil(),
		).
		Only(ctx)
	if err != nil {
		if ent.IsNotFound(err) {
			return nil, store.ErrNotFound
		}
		return nil, err
	}
	return entConversationToStore(e), nil
}

// UpsertConversationByExternalRef creates or updates a conversation keyed on
// (surface, external_ref). The partial unique index in the schema is the guard
// for concurrency safety.
//
// Implementation note: the guard is a partial unique index, and the update
// branch only overwrites the optional fields the caller supplied, so this is
// a query-then-create/update pattern rather than one ON CONFLICT statement.
// The partial unique index still prevents concurrent inserts from creating
// duplicates; a unique violation on insert (classified from the driver's
// error code by isUniqueViolation) triggers a bounded retry that updates the
// existing row instead. Any other constraint failure is returned.
func (s *ConversationStore) UpsertConversationByExternalRef(ctx context.Context, conv *store.Conversation) (*store.Conversation, error) {
	if conv == nil {
		return nil, fmt.Errorf("conversation is nil: %w", store.ErrInvalidInput)
	}
	if conv.ExternalRef == "" {
		return nil, fmt.Errorf("externalRef is required for upsert: %w", store.ErrInvalidInput)
	}

	agentUID, err := validateDefaultAgentID(conv.DefaultAgentID)
	if err != nil {
		return nil, err
	}

	const maxRetries = 3
	var lastErr error

	for attempt := 0; attempt < maxRetries; attempt++ {
		// Look for an existing non-deleted conversation with the same (surface, external_ref).
		existing, err := s.client.Conversation.Query().
			Where(
				conversation.SurfaceEQ(conversation.Surface(conv.Surface)),
				conversation.ExternalRefEQ(conv.ExternalRef),
				conversation.DeletedAtIsNil(),
			).
			Only(ctx)
		if err != nil && !ent.IsNotFound(err) {
			return nil, err
		}

		if existing != nil {
			// Update the existing row.
			update := s.client.Conversation.UpdateOneID(existing.ID).
				SetLastActivityAt(time.Now())

			// Only update optional fields if a non-empty value is provided,
			// preventing accidental clobber of existing values.
			// DisplayName is set on create only so inbound plugin upserts never
			// overwrite user renames or drift from P2's webchat_topic mirror.
			if conv.ParentRef != "" {
				update.SetParentRef(conv.ParentRef)
			}

			if conv.DriftState != "" {
				update.SetDriftState(conversation.DriftState(conv.DriftState))
			}
			// A conversation keeps the project it was created with: the
			// update path never writes the project column. A request for
			// a different project is refused before any write, and a
			// conversation created without a project stays without one.
			if conv.ProjectID != nil {
				pid, pErr := parseUUID(*conv.ProjectID)
				if pErr != nil {
					return nil, pErr
				}
				switch {
				case existing.ProjectID == nil:
					slog.InfoContext(ctx, "conversation kept without project",
						"conversation_id", existing.ID.String(),
						"requested_project_id", pid.String())
				case *existing.ProjectID != pid:
					return nil, store.ErrConversationProjectMismatch
				}
			}
			if agentUID != nil {
				update.SetDefaultAgentID(*agentUID)
			}

			updated, uErr := update.Save(ctx)
			if uErr != nil {
				return nil, uErr
			}
			return entConversationToStore(updated), nil
		}

		// No existing row — create a new one.
		uid := uuid.New()
		if conv.ID != "" {
			uid, err = parseUUID(conv.ID)
			if err != nil {
				return nil, err
			}
		}

		driftState := conversation.DriftState(conv.DriftState)
		if conv.DriftState == "" {
			driftState = conversation.DriftStateActive
		}

		create := s.client.Conversation.Create().
			SetID(uid).
			SetKind(conversation.Kind(conv.Kind)).
			SetSurface(conversation.Surface(conv.Surface)).
			SetExternalRef(conv.ExternalRef).
			SetParentRef(conv.ParentRef).
			SetDisplayName(conv.DisplayName).
			SetDriftState(driftState)

		if conv.ProjectID != nil {
			pid, pErr := parseUUID(*conv.ProjectID)
			if pErr != nil {
				return nil, pErr
			}
			create.SetProjectID(pid)
		}
		if agentUID != nil {
			create.SetDefaultAgentID(*agentUID)
		}
		if !conv.LastActivityAt.IsZero() {
			create.SetLastActivityAt(conv.LastActivityAt)
		}

		created, cErr := create.Save(ctx)
		if cErr != nil {
			// If we hit a unique constraint violation (race with a concurrent insert),
			// retry by looping back to query the now-existing row.
			if isUniqueViolation(cErr) {
				lastErr = cErr
				continue
			}
			return nil, mapError(cErr)
		}
		return entConversationToStore(created), nil
	}

	return nil, fmt.Errorf("upsert failed after %d retries: %w", maxRetries, lastErr)
}

// ---------------------------------------------------------------------------
// Participant operations
// ---------------------------------------------------------------------------

// checkDMParticipantKey is the shared immutability guard for direct
// conversations. Only principals named in the kind-encoded DM key may be
// added or ensured. Both AddParticipant and EnsureParticipant route through
// this predicate so the guard cannot diverge across call sites.
//
// For non-direct conversations the function is a no-op (returns nil).
func checkDMParticipantKey(conv *ent.Conversation, principalKind, principalID string) error {
	if conv == nil {
		return fmt.Errorf("%w: conversation is nil", store.ErrInvalidInput)
	}
	if err := messages.CheckDMParticipantKey(string(conv.Kind), conv.ExternalRef, principalKind, principalID); err != nil {
		return fmt.Errorf("%w: %w", store.ErrInvalidInput, err)
	}
	return nil
}

// AddParticipant adds a principal to a conversation.
// If a soft-removed participant with the same (conversation_id, principal_kind,
// principal_id) exists (left_at IS NOT NULL), the row is re-activated instead
// of inserting a duplicate.
func (s *ConversationStore) AddParticipant(ctx context.Context, p *store.ConversationParticipant) error {
	if p.ConversationID == "" || p.PrincipalID == "" {
		return fmt.Errorf("conversationID and principalID are required: %w", store.ErrInvalidInput)
	}
	convUID, err := parseUUID(p.ConversationID)
	if err != nil {
		return err
	}

	// Immutability guard for direct conversations: only principals named in
	// the kind-encoded DM key may be added. A count-based guard (count>=2)
	// is wrong because soft-remove B → count drops to 1 → AddParticipant(C)
	// would pass → conversation has {A, C} while key says {A, B}. The
	// key-derived guard prevents this regardless of current participant count.
	conv, err := s.client.Conversation.Get(ctx, convUID)
	if err != nil {
		return fmt.Errorf("loading conversation for participant guard: %w", err)
	}
	if err := checkDMParticipantKey(conv, p.PrincipalKind, p.PrincipalID); err != nil {
		return err
	}

	// Check for an existing participant row (active or soft-removed).
	// Fast path: when an active row already exists, return ErrAlreadyExists
	// with a single read and no write. When a soft-removed row exists,
	// re-activate it atomically with a conditional LeftAtNotNil update so
	// concurrent callers cannot both report success.
	existing, err := s.client.ConversationParticipant.Query().
		Where(
			conversationparticipant.ConversationIDEQ(convUID),
			conversationparticipant.PrincipalKindEQ(conversationparticipant.PrincipalKind(p.PrincipalKind)),
			conversationparticipant.PrincipalIDEQ(p.PrincipalID),
		).
		Only(ctx)
	if err != nil && !ent.IsNotFound(err) {
		return mapError(err)
	}

	if existing != nil {
		if existing.LeftAt == nil {
			return store.ErrAlreadyExists
		}
		// Re-join: clear left_at and update role atomically.
		role := conversationparticipant.Role(p.Role)
		if p.Role == "" {
			role = conversationparticipant.RoleMember
		}
		n, uErr := s.client.ConversationParticipant.Update().
			Where(
				conversationparticipant.IDEQ(existing.ID),
				conversationparticipant.LeftAtNotNil(),
			).
			ClearLeftAt().
			SetRole(role).
			Save(ctx)
		if uErr != nil {
			return mapError(uErr)
		}
		if n == 0 {
			return store.ErrAlreadyExists
		}
		updated, uErr := s.client.ConversationParticipant.Get(ctx, existing.ID)
		if uErr != nil {
			return mapError(uErr)
		}
		p.ID = updated.ID.String()
		p.JoinedAt = updated.JoinedAt
		p.LeftAt = nil
		return nil
	}

	create := s.client.ConversationParticipant.Create().
		SetConversationID(convUID).
		SetPrincipalKind(conversationparticipant.PrincipalKind(p.PrincipalKind)).
		SetPrincipalID(p.PrincipalID).
		SetRole(conversationparticipant.Role(p.Role))

	if p.ID != "" {
		uid, err := parseUUID(p.ID)
		if err != nil {
			return err
		}
		create.SetID(uid)
	}
	if !p.JoinedAt.IsZero() {
		create.SetJoinedAt(p.JoinedAt)
	}
	if p.Role == "" {
		create.SetRole(conversationparticipant.RoleMember)
	}

	created, err := create.Save(ctx)
	if err != nil {
		return mapError(err)
	}
	p.ID = created.ID.String()
	p.JoinedAt = created.JoinedAt
	return nil
}

// EnsureParticipant ensures a participant row exists for the given principal.
// If the participant already exists (active or soft-removed), the row is left
// completely untouched — including left_at. Unlike AddParticipant, this does
// NOT clear left_at on existing rows.
//
// Semantics: after a successful call the participant row exists. Already-existing
// rows (whether active or soft-removed) are not modified and return nil, not an
// error. A concurrent insert of the same participant is absorbed by ON CONFLICT
// DO NOTHING and also returns nil. On success p.ID and p.JoinedAt hold the
// stored row's values.
func (s *ConversationStore) EnsureParticipant(ctx context.Context, p *store.ConversationParticipant) error {
	if p.ConversationID == "" || p.PrincipalID == "" {
		return fmt.Errorf("conversationID and principalID are required: %w", store.ErrInvalidInput)
	}
	convUID, err := parseUUID(p.ConversationID)
	if err != nil {
		return err
	}

	// D-1 guard: shared predicate with AddParticipant.
	conv, err := s.client.Conversation.Get(ctx, convUID)
	if err != nil {
		return fmt.Errorf("loading conversation for participant guard: %w", err)
	}
	if err := checkDMParticipantKey(conv, p.PrincipalKind, p.PrincipalID); err != nil {
		return err
	}

	byPrincipal := s.client.ConversationParticipant.Query().
		Where(
			conversationparticipant.ConversationIDEQ(convUID),
			conversationparticipant.PrincipalKindEQ(conversationparticipant.PrincipalKind(p.PrincipalKind)),
			conversationparticipant.PrincipalIDEQ(p.PrincipalID),
		)

	// Fast path, the common case on every send: the row already exists
	// (active or soft-removed). Leave it untouched (including left_at) and
	// report its ID and JoinedAt, with a single read and no write.
	existing, err := byPrincipal.Clone().Only(ctx)
	if err != nil && !ent.IsNotFound(err) {
		return mapError(err)
	}
	if existing != nil {
		p.ID = existing.ID.String()
		p.JoinedAt = existing.JoinedAt
		return nil
	}

	// No row yet. ON CONFLICT DO NOTHING on the unique (conversation_id,
	// principal_kind, principal_id) index absorbs a concurrent insert of the
	// same participant racing this one. Any other constraint failure (for
	// example a primary-key clash on a caller-supplied ID) still surfaces.
	//
	// CreateBulk, not Create: ent's single-row Create+OnConflict reads the
	// row back via RETURNING and fails with sql.ErrNoRows when DO NOTHING
	// skips the insert; the bulk path tolerates zero returned rows. Must stay
	// Exec, never Save, for the same reason (see CreateGitHubInstallation).
	create := s.client.ConversationParticipant.Create().
		SetConversationID(convUID).
		SetPrincipalKind(conversationparticipant.PrincipalKind(p.PrincipalKind)).
		SetPrincipalID(p.PrincipalID).
		SetRole(conversationparticipant.Role(p.Role))

	if p.ID != "" {
		uid, pErr := parseUUID(p.ID)
		if pErr != nil {
			return pErr
		}
		create.SetID(uid)
	}
	if !p.JoinedAt.IsZero() {
		create.SetJoinedAt(p.JoinedAt)
	}
	if p.Role == "" {
		create.SetRole(conversationparticipant.RoleMember)
	}

	err = s.client.ConversationParticipant.CreateBulk(create).
		OnConflictColumns(
			conversationparticipant.FieldConversationID,
			conversationparticipant.FieldPrincipalKind,
			conversationparticipant.FieldPrincipalID,
		).
		DoNothing().
		Exec(ctx)
	if err != nil {
		return mapError(err)
	}

	// Read back the row that now exists, whether this call inserted it or a
	// concurrent caller did, so the caller's struct matches AddParticipant's
	// post-condition on every path.
	row, err := byPrincipal.Only(ctx)
	if err != nil {
		return mapError(err)
	}
	p.ID = row.ID.String()
	p.JoinedAt = row.JoinedAt
	return nil
}

// RemoveParticipant soft-removes a participant by setting left_at.
func (s *ConversationStore) RemoveParticipant(ctx context.Context, conversationID, principalKind, principalID string) error {
	convUID, err := parseUUID(conversationID)
	if err != nil {
		return err
	}
	now := time.Now()
	n, err := s.client.ConversationParticipant.Update().
		Where(
			conversationparticipant.ConversationIDEQ(convUID),
			conversationparticipant.PrincipalKindEQ(conversationparticipant.PrincipalKind(principalKind)),
			conversationparticipant.PrincipalIDEQ(principalID),
			conversationparticipant.LeftAtIsNil(),
		).
		SetLeftAt(now).
		Save(ctx)
	if err != nil {
		return err
	}
	if n == 0 {
		return store.ErrNotFound
	}
	return nil
}

// ListParticipants returns active participants (left_at IS NULL).
func (s *ConversationStore) ListParticipants(ctx context.Context, conversationID string) ([]store.ConversationParticipant, error) {
	convUID, err := parseUUID(conversationID)
	if err != nil {
		return nil, err
	}
	entities, err := s.client.ConversationParticipant.Query().
		Where(
			conversationparticipant.ConversationIDEQ(convUID),
			conversationparticipant.LeftAtIsNil(),
		).
		All(ctx)
	if err != nil {
		return nil, err
	}
	result := make([]store.ConversationParticipant, 0, len(entities))
	for _, e := range entities {
		result = append(result, entParticipantToStore(e))
	}
	return result, nil
}

// GetConversationsForPrincipal returns conversations a principal participates in
// (active participation: left_at IS NULL, conversation not soft-deleted).
func (s *ConversationStore) GetConversationsForPrincipal(ctx context.Context, principalKind, principalID string) ([]store.Conversation, error) {
	return s.GetConversationsForPrincipalFiltered(ctx, principalKind, principalID, store.ConversationFilter{
		Archived: store.ArchivedInclude,
	})
}

// GetConversationsForPrincipalFiltered returns conversations a principal
// actively participates in (left_at IS NULL, conversation deleted_at IS NULL),
// honouring filter.Archived ("exclude" default | "include" | "only") and any
// other non-empty filter fields.
func (s *ConversationStore) GetConversationsForPrincipalFiltered(ctx context.Context, principalKind, principalID string, filter store.ConversationFilter) ([]store.Conversation, error) {
	// First find active participation records.
	participants, err := s.client.ConversationParticipant.Query().
		Where(
			conversationparticipant.PrincipalKindEQ(conversationparticipant.PrincipalKind(principalKind)),
			conversationparticipant.PrincipalIDEQ(principalID),
			conversationparticipant.LeftAtIsNil(),
		).
		All(ctx)
	if err != nil {
		return nil, err
	}
	if len(participants) == 0 {
		return nil, nil
	}

	// Collect conversation IDs.
	convIDs := make([]uuid.UUID, 0, len(participants))
	for _, p := range participants {
		convIDs = append(convIDs, p.ConversationID)
	}

	// Fetch non-deleted conversations matching filter.
	query := s.client.Conversation.Query().
		Where(
			conversation.IDIn(convIDs...),
			conversation.DeletedAtIsNil(),
		)
	applyConversationArchivedFilter(query, filter.Archived)
	if filter.ProjectID != "" {
		pid, err := parseUUID(filter.ProjectID)
		if err != nil {
			return nil, err
		}
		query.Where(conversation.ProjectIDEQ(pid))
	}
	if filter.Kind != "" {
		query.Where(conversation.KindEQ(conversation.Kind(filter.Kind)))
	}
	if filter.Surface != "" {
		query.Where(conversation.SurfaceEQ(conversation.Surface(filter.Surface)))
	}
	if filter.DriftState != "" {
		query.Where(conversation.DriftStateEQ(conversation.DriftState(filter.DriftState)))
	}

	entities, err := query.All(ctx)
	if err != nil {
		return nil, err
	}

	result := make([]store.Conversation, 0, len(entities))
	for _, e := range entities {
		result = append(result, *entConversationToStore(e))
	}
	return result, nil
}

// ---------------------------------------------------------------------------
// Addressee operations
// ---------------------------------------------------------------------------

// AddAddressee adds an addressee record to a message.
func (s *ConversationStore) AddAddressee(ctx context.Context, a *store.MessageAddressee) error {
	if a.MessageID == "" || a.PrincipalID == "" {
		return fmt.Errorf("messageID and principalID are required: %w", store.ErrInvalidInput)
	}
	msgUID, err := parseUUID(a.MessageID)
	if err != nil {
		return err
	}

	create := s.client.MessageAddressee.Create().
		SetMessageID(msgUID).
		SetPrincipalKind(messageaddressee.PrincipalKind(a.PrincipalKind)).
		SetPrincipalID(a.PrincipalID).
		SetVia(messageaddressee.Via(a.Via)).
		SetDeliveryState(messageaddressee.DeliveryState(a.DeliveryState))

	if a.ID != "" {
		uid, err := parseUUID(a.ID)
		if err != nil {
			return err
		}
		create.SetID(uid)
	}
	if a.FailureReason != nil {
		create.SetFailureReason(*a.FailureReason)
	}
	if a.DeliveryState == "" {
		create.SetDeliveryState(messageaddressee.DeliveryStatePending)
	}

	created, err := create.Save(ctx)
	if err != nil {
		return mapError(err)
	}
	a.ID = created.ID.String()
	return nil
}

// ListAddressees returns all addressees for a message.
func (s *ConversationStore) ListAddressees(ctx context.Context, messageID string) ([]store.MessageAddressee, error) {
	msgUID, err := parseUUID(messageID)
	if err != nil {
		return nil, err
	}
	entities, err := s.client.MessageAddressee.Query().
		Where(messageaddressee.MessageIDEQ(msgUID)).
		All(ctx)
	if err != nil {
		return nil, err
	}
	result := make([]store.MessageAddressee, 0, len(entities))
	for _, e := range entities {
		result = append(result, entAddresseeToStore(e))
	}
	return result, nil
}

// UpdateDeliveryState updates the delivery state of an addressee.
func (s *ConversationStore) UpdateDeliveryState(ctx context.Context, id string, state string, failureReason *string) error {
	uid, err := parseUUID(id)
	if err != nil {
		return err
	}
	update := s.client.MessageAddressee.UpdateOneID(uid).
		SetDeliveryState(messageaddressee.DeliveryState(state))
	if failureReason != nil {
		update.SetFailureReason(*failureReason)
	} else {
		update.ClearFailureReason()
	}
	_, err = update.Save(ctx)
	if err != nil {
		return mapError(err)
	}
	return nil
}
