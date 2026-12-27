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

// Package entadapter provides Ent-backed implementations of the store interfaces.
package entadapter

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"sort"
	"strings"
	"time"

	"entgo.io/ent/dialect"
	entsql "entgo.io/ent/dialect/sql"
	"github.com/GoogleCloudPlatform/scion/pkg/ent"
	"github.com/GoogleCloudPlatform/scion/pkg/ent/agent"
	"github.com/GoogleCloudPlatform/scion/pkg/ent/group"
	"github.com/GoogleCloudPlatform/scion/pkg/ent/groupmembership"
	"github.com/GoogleCloudPlatform/scion/pkg/ent/predicate"
	"github.com/GoogleCloudPlatform/scion/pkg/ent/rolebinding"
	"github.com/GoogleCloudPlatform/scion/pkg/ent/usagereservation"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/google/uuid"
)

// GroupStore implements store.GroupStore using Ent ORM.
type GroupStore struct {
	client *ent.Client
	inTx   bool
	// now is the clock membership expiry (group_memberships.expires_at)
	// is evaluated against; tests replace it. A GroupStore built without
	// NewGroupStore uses time.Now.
	now func() time.Time
}

// LockInvitedHubRoleGuard takes the transaction-scoped invited-user hub-role
// guard advisory lock on PostgreSQL. SQLite serializes write transactions, so
// once inside WithTx it is a no-op there.
func (s *GroupStore) LockInvitedHubRoleGuard(ctx context.Context) error {
	if !s.inTx {
		return fmt.Errorf("%w: LockInvitedHubRoleGuard must be called inside WithTx", store.ErrInvalidInput)
	}
	if s.client.Driver().Dialect() != dialect.Postgres {
		return nil
	}
	var res sql.Result
	if err := s.client.Driver().Exec(ctx, "SELECT pg_advisory_xact_lock($1)", []any{int64(store.LockInvitedHubRoleGuard)}, &res); err != nil {
		return fmt.Errorf("lock invited hub role guard: %w", err)
	}
	return nil
}

// NewGroupStore creates a new Ent-backed GroupStore.
func NewGroupStore(client *ent.Client) *GroupStore {
	return &GroupStore{client: client, now: time.Now}
}

// clock returns the store's current time.
func (s *GroupStore) clock() time.Time {
	if s.now == nil {
		return time.Now()
	}
	return s.now()
}

// groupMembershipActiveAt reports whether m is in force at now: it has no
// expiry, or now is before it (the role binding rule: ExpiresAt is
// exclusive). An expired membership confers nothing and is not read as a
// membership by any read of this store (admin tier A3).
func groupMembershipActiveAt(m *ent.GroupMembership, now time.Time) bool {
	return m != nil && (m.ExpiresAt == nil || now.Before(*m.ExpiresAt))
}

// activeMemberships returns the memberships in ms that are in force now.
func (s *GroupStore) activeMemberships(ms []*ent.GroupMembership) []*ent.GroupMembership {
	now := s.clock()
	out := make([]*ent.GroupMembership, 0, len(ms))
	for _, m := range ms {
		if groupMembershipActiveAt(m, now) {
			out = append(out, m)
		}
	}
	return out
}

// parseUUID parses a string UUID, returning store.ErrInvalidInput on failure.
func parseUUID(s string) (uuid.UUID, error) {
	uid, err := uuid.Parse(s)
	if err != nil {
		return uuid.Nil, fmt.Errorf("%w: invalid UUID %q", store.ErrInvalidInput, s)
	}
	return uid, nil
}

// parseCursorUUID parses an ID pagination cursor. A malformed one is
// store.ErrInvalidCursor (which wraps store.ErrInvalidInput), so the hub
// answers 400 invalid_cursor (ptone/scion#3062).
func parseCursorUUID(s string) (uuid.UUID, error) {
	uid, err := uuid.Parse(s)
	if err != nil {
		return uuid.Nil, fmt.Errorf("%w: invalid UUID %q", store.ErrInvalidCursor, s)
	}
	return uid, nil
}

// parseGetID parses a primary-key identifier for a get-by-id lookup. A malformed
// identifier cannot match any UUID primary key, so it is reported as
// store.ErrNotFound — matching the raw-SQL store, where such a lookup simply
// returned no row (callers like resolveTemplate rely on ErrNotFound to fall back
// to slug-based resolution).
func parseGetID(s string) (uuid.UUID, error) {
	uid, err := uuid.Parse(s)
	if err != nil {
		return uuid.Nil, store.ErrNotFound
	}
	return uid, nil
}

// nullableString returns a pointer to s if it is non-empty, otherwise nil.
// Used with SetNillable* Ent setters to avoid persisting empty strings as
// optional fields.
func nullableString(s string) *string {
	if s == "" {
		return nil
	}
	return &s
}

// mapError converts Ent errors to store errors.
func mapError(err error) error {
	if err == nil {
		return nil
	}
	if ent.IsNotFound(err) {
		return store.ErrNotFound
	}
	if ent.IsNotSingular(err) {
		return store.ErrNotSingular
	}
	if ent.IsConstraintError(err) {
		// Both unique-constraint and foreign-key violations surface as Ent
		// constraint errors, but they mean very different things: a unique
		// violation is a duplicate (ErrAlreadyExists), while a foreign-key
		// violation is a reference to a row that does not exist (ErrInvalidInput).
		// Mapping both to ErrAlreadyExists produced a misleading "already exists"
		// (HTTP 409) for what is really a bad reference.
		msg := strings.ToLower(err.Error())
		if strings.Contains(msg, "foreign key") || strings.Contains(msg, "sqlstate 23503") {
			return fmt.Errorf("%w: %v", store.ErrInvalidInput, err)
		}
		return store.ErrAlreadyExists
	}
	return err
}

// entGroupToStore converts an Ent Group entity to a store.Group model.
func entGroupToStore(g *ent.Group) *store.Group {
	sg := &store.Group{
		ID:          g.ID.String(),
		Name:        g.Name,
		Slug:        g.Slug,
		Description: g.Description,
		GroupType:   string(g.GroupType),
		Labels:      g.Labels,
		Annotations: g.Annotations,
		Created:     g.Created,
		Updated:     g.Updated,
		CreatedBy:   g.CreatedBy,
		SCIMManaged: g.ScimManaged,
		Fixture:     fixtureProvenanceFromColumns(g.FixtureRootID, g.FixtureIssuerID),
	}
	if g.ScimExternalID != nil {
		sg.SCIMExternalID = *g.ScimExternalID
	}
	if g.ProjectID != nil {
		sg.ProjectID = g.ProjectID.String()
	}
	if g.OwnerID != nil {
		sg.OwnerID = g.OwnerID.String()
	}
	return sg
}

// entMembershipToStore converts an Ent GroupMembership entity to a store.GroupMember model.
func entMembershipToStore(m *ent.GroupMembership) store.GroupMember {
	gm := store.GroupMember{
		GroupID:    m.GroupID.String(),
		Role:       string(m.Role),
		AddedAt:    m.AddedAt,
		AddedBy:    m.AddedBy,
		ExpiresAt:  m.ExpiresAt,
		IssuanceID: m.IssuanceID,
	}
	if m.UserID != nil {
		gm.MemberType = store.GroupMemberTypeUser
		gm.MemberID = m.UserID.String()
	} else if m.AgentID != nil {
		gm.MemberType = store.GroupMemberTypeAgent
		gm.MemberID = m.AgentID.String()
	}
	return gm
}

// CreateGroup creates a new group record.
func (s *GroupStore) CreateGroup(ctx context.Context, g *store.Group) error {
	uid, err := parseUUID(g.ID)
	if err != nil {
		return err
	}

	if g.GroupType == "" {
		g.GroupType = store.GroupTypeExplicit
	}

	fixtureRoot, fixtureIssuer, err := fixtureStampColumns(g.Fixture)
	if err != nil {
		return err
	}

	create := s.client.Group.Create().
		SetID(uid).
		SetNillableFixtureRootID(fixtureRoot).
		SetNillableFixtureIssuerID(fixtureIssuer).
		SetName(g.Name).
		SetSlug(g.Slug).
		SetDescription(g.Description).
		SetGroupType(group.GroupType(g.GroupType)).
		SetCreatedBy(g.CreatedBy)

	if g.ProjectID != "" {
		projectUID, err := parseUUID(g.ProjectID)
		if err != nil {
			return err
		}
		create.SetProjectID(projectUID)
	}
	if g.Labels != nil {
		create.SetLabels(g.Labels)
	}
	if g.Annotations != nil {
		create.SetAnnotations(g.Annotations)
	}
	if g.OwnerID != "" {
		ownerUID, err := parseUUID(g.OwnerID)
		if err != nil {
			return err
		}
		create.SetOwnerID(ownerUID)
	}
	g.SCIMExternalID = strings.TrimSpace(g.SCIMExternalID)
	if g.SCIMExternalID != "" {
		create.SetScimExternalID(g.SCIMExternalID)
	}
	create.SetScimManaged(g.SCIMManaged)

	// ParentID maps to parent_groups edge
	if g.ParentID != "" {
		// Project members groups are system-managed and cannot be created
		// as a child of another group (see AddGroupMember).
		if store.IsProjectMembersGroup(g) {
			return fmt.Errorf("%w: group %s", store.ErrProjectMembersGroupPrincipal, g.ID)
		}
		parentUID, err := parseUUID(g.ParentID)
		if err != nil {
			return err
		}
		// Grant shaping (admin tier A3): the child-group edge has no
		// expiry, so under an admin-kind test identity the new group must
		// carry that identity's provenance stamp; its purge then removes
		// the group and the edge together.
		shaping, err := grantShapingFor(ctx, s.client, g.CreatedBy)
		if err != nil {
			return err
		}
		if shaping != nil && g.Fixture.RootID != shaping.IdentityID {
			return store.ErrTestAdminGrantRefused
		}
		create.AddParentGroupIDs(parentUID)
	}

	created, err := create.Save(ctx)
	if err != nil {
		return mapError(err)
	}

	// Populate the store model with the created entity's timestamps
	g.Created = created.Created
	g.Updated = created.Updated
	return nil
}

// GetGroup retrieves a group by ID.
func (s *GroupStore) GetGroup(ctx context.Context, id string) (*store.Group, error) {
	uid, err := parseGetID(id)
	if err != nil {
		return nil, err
	}

	g, err := s.client.Group.Get(ctx, uid)
	if err != nil {
		return nil, mapError(err)
	}

	return entGroupToStore(g), nil
}

// GetGroupBySlug retrieves a group by its slug.
func (s *GroupStore) GetGroupBySlug(ctx context.Context, slug string) (*store.Group, error) {
	g, err := s.client.Group.Query().
		Where(group.SlugEQ(slug)).
		Only(ctx)
	if err != nil {
		return nil, mapError(err)
	}

	return entGroupToStore(g), nil
}

// GetGroupBySCIMExternalID retrieves a group by its SCIM externalId.
func (s *GroupStore) GetGroupBySCIMExternalID(ctx context.Context, externalID string) (*store.Group, error) {
	extID := strings.TrimSpace(externalID)
	if extID == "" {
		return nil, store.ErrNotFound
	}
	g, err := s.client.Group.Query().
		Where(group.ScimExternalIDEQ(extID)).
		Only(ctx)
	if err != nil {
		return nil, mapError(err)
	}

	return entGroupToStore(g), nil
}

// UpdateGroup updates an existing group.
func (s *GroupStore) UpdateGroup(ctx context.Context, g *store.Group) error {
	uid, err := parseUUID(g.ID)
	if err != nil {
		return err
	}

	update := s.client.Group.UpdateOneID(uid).
		SetName(g.Name).
		SetSlug(g.Slug).
		SetDescription(g.Description).
		SetCreatedBy(g.CreatedBy)

	if g.Labels != nil {
		update.SetLabels(g.Labels)
	} else {
		update.ClearLabels()
	}
	if g.Annotations != nil {
		update.SetAnnotations(g.Annotations)
	} else {
		update.ClearAnnotations()
	}
	if g.OwnerID != "" {
		ownerUID, err := parseUUID(g.OwnerID)
		if err != nil {
			return err
		}
		update.SetOwnerID(ownerUID)
	} else {
		update.ClearOwnerID()
	}
	if g.ProjectID != "" {
		projectUID, err := parseUUID(g.ProjectID)
		if err != nil {
			return err
		}
		update.SetProjectID(projectUID)
	} else {
		update.ClearProjectID()
	}
	g.SCIMExternalID = strings.TrimSpace(g.SCIMExternalID)
	if g.SCIMExternalID != "" {
		update.SetScimExternalID(g.SCIMExternalID)
	} else {
		update.ClearScimExternalID()
	}
	update.SetScimManaged(g.SCIMManaged)

	updated, err := update.Save(ctx)
	if err != nil {
		return mapError(err)
	}

	g.Updated = updated.Updated
	return nil
}

// LockGroupRow acquires an exclusive row lock (SELECT ... FOR UPDATE on
// Postgres) on the group row until the surrounding transaction ends. On SQLite
// all writes are already database-serialized, so it checks existence.
func (s *GroupStore) LockGroupRow(ctx context.Context, id string) error {
	uid, err := parseGetID(id)
	if err != nil {
		return err
	}

	q := s.client.Group.Query().Where(group.IDEQ(uid))
	if s.client.Driver().Dialect() == dialect.Postgres {
		q = q.ForUpdate()
	}

	exists, err := q.Exist(ctx)
	if err != nil {
		return fmt.Errorf("lock group row: %w", mapError(err))
	}
	if !exists {
		return store.ErrNotFound
	}
	return nil
}

// DeleteGroup removes a group by ID.
// It cascades to delete group memberships, any role bindings bound to the group
// principal, and any active group-scoped usage reservations for the deleted
// group (its own scope and its child-group membership reservation in any parent
// group's scope), all in one transaction so a failed delete rolls back every
// change.
func (s *GroupStore) DeleteGroup(ctx context.Context, id string) error {
	uid, err := parseUUID(id)
	if err != nil {
		return err
	}
	canonicalID := uid.String()

	return runInEntTx(ctx, s.client, s.inTx, func(c *ent.Client) error {
		if c.Driver().Dialect() == dialect.Postgres {
			exists, err := c.Group.Query().
				Where(group.IDEQ(uid)).
				ForUpdate().
				Exist(ctx)
			if err != nil {
				return fmt.Errorf("locking group %s: %w", canonicalID, mapError(err))
			}
			if !exists {
				return store.ErrNotFound
			}
		}

		// Record parent groups before deleting the group so any
		// max_members_per_group reservation held for this group as a child
		// member of a parent is released in the same transaction.
		parentIDs, err := c.Group.Query().
			Where(group.HasChildGroupsWith(group.IDEQ(uid))).
			IDs(ctx)
		if err != nil {
			return fmt.Errorf("querying parent groups for group %s: %w", canonicalID, mapError(err))
		}

		// Delete memberships first (Ent cascade may handle this, but be explicit)
		if _, err := c.GroupMembership.Delete().
			Where(groupmembership.GroupIDEQ(uid)).
			Exec(ctx); err != nil {
			return fmt.Errorf("deleting memberships for group %s: %w", canonicalID, mapError(err))
		}

		// Delete role bindings where this group is the bound principal,
		// preventing orphan bindings after group removal.
		if _, err := c.RoleBinding.Delete().
			Where(
				rolebinding.PrincipalTypeEQ(rolebinding.PrincipalTypeGroup),
				rolebinding.PrincipalIDEQ(canonicalID),
			).
			Exec(ctx); err != nil {
			return fmt.Errorf("deleting role bindings for group %s: %w", canonicalID, mapError(err))
		}

		if err := c.Group.DeleteOneID(uid).Exec(ctx); err != nil {
			return mapError(err)
		}

		if err := releaseDeletedGroupReservationsTx(ctx, c, canonicalID, parentIDs); err != nil {
			return fmt.Errorf("releasing usage reservations for group %s: %w", canonicalID, mapError(err))
		}
		return nil
	})
}

// releaseDeletedGroupReservationsTx releases active usage reservations tied to
// a deleted group inside the delete transaction:
//  1. Every active reservation in the deleted group's own scope
//     (scope_type="group", scope_id=groupID).
//  2. Any active child-group membership reservation held by groupID in each
//     parent group's scope (scope_type="group", scope_id=parentID,
//     resource_id="<parentID>:group:<groupID>").
//
// It never touches system, project, or broker reservations (including any live
// agent's broker/project capacity reservations) or any unrelated group's
// reservations.
func releaseDeletedGroupReservationsTx(ctx context.Context, c *ent.Client, groupID string, parentIDs []uuid.UUID) error {
	now := time.Now().UTC().Truncate(time.Microsecond)
	if _, err := c.UsageReservation.Update().
		Where(
			usagereservation.ScopeTypeEQ(usagereservation.ScopeTypeGroup),
			usagereservation.ScopeIDEQ(groupID),
			usagereservation.ReleasedAtIsNil(),
		).
		SetReleasedAt(now).
		Save(ctx); err != nil {
		return err
	}
	for _, parentUID := range parentIDs {
		parentID := parentUID.String()
		resourceID := fmt.Sprintf("%s:%s:%s", parentID, store.GroupMemberTypeGroup, groupID)
		if _, err := c.UsageReservation.Update().
			Where(
				usagereservation.ScopeTypeEQ(usagereservation.ScopeTypeGroup),
				usagereservation.ScopeIDEQ(parentID),
				usagereservation.ResourceIDEQ(resourceID),
				usagereservation.ReleasedAtIsNil(),
			).
			SetReleasedAt(now).
			Save(ctx); err != nil {
			return err
		}
	}
	return nil
}

// ListGroups returns groups matching the filter criteria.
func (s *GroupStore) ListGroups(ctx context.Context, filter store.GroupFilter, opts store.ListOptions) (*store.ListResult[store.Group], error) {
	query := s.client.Group.Query()

	if filter.OwnerID != "" {
		ownerUID, err := parseUUID(filter.OwnerID)
		if err != nil {
			return nil, err
		}
		query.Where(group.OwnerIDEQ(ownerUID))
	}
	if filter.GroupType != "" {
		query.Where(group.GroupTypeEQ(group.GroupType(filter.GroupType)))
	}
	if filter.ParentID != "" {
		parentUID, err := parseUUID(filter.ParentID)
		if err != nil {
			return nil, err
		}
		query.Where(group.HasParentGroupsWith(group.IDEQ(parentUID)))
	}
	if filter.ProjectID != "" {
		projectUID, err := parseUUID(filter.ProjectID)
		if err != nil {
			return nil, err
		}
		query.Where(group.ProjectIDEQ(projectUID))
	}
	if filter.Search != "" {
		query.Where(group.Or(
			group.NameContainsFold(filter.Search),
			group.SlugContainsFold(filter.Search),
		))
	}

	// Get total count before pagination unless this is a bounded scan.
	totalCount := 0
	if !opts.SkipTotalCount {
		var err error
		totalCount, err = query.Clone().Count(ctx)
		if err != nil {
			return nil, err
		}
	}

	limit := opts.Limit
	if limit <= 0 {
		limit = 50
	}
	if opts.Cursor != "" {
		cursorCreated, cursorID, err := decodeListCursor(opts.Cursor, opts.CursorBinding)
		if err != nil {
			return nil, fmt.Errorf("invalid cursor: %w", err)
		}
		query.Where(groupAfterCursor(cursorCreated, cursorID))
	}

	groups, err := query.
		Order(group.ByCreated(), group.ByID()).
		Limit(limit + 1).
		All(ctx)
	if err != nil {
		return nil, err
	}

	items := make([]store.Group, 0, len(groups))
	for _, g := range groups {
		items = append(items, *entGroupToStore(g))
	}

	result := &store.ListResult[store.Group]{TotalCount: totalCount}
	if len(items) > limit {
		result.Items = items[:limit]
		last := result.Items[len(result.Items)-1]
		result.NextCursor = encodeListCursor(last.Created, last.ID, opts.CursorBinding)
	} else {
		result.Items = items
	}
	return result, nil
}

func groupAfterCursor(cursorCreated time.Time, cursorID uuid.UUID) predicate.Group {
	return func(s *entsql.Selector) {
		created := s.C(group.FieldCreated)
		s.Where(entsql.P(func(b *entsql.Builder) {
			b.WriteString("((").WriteString(created).WriteString(" > ").Arg(cursorCreated).
				WriteString(" AND ").WriteString(s.C(group.FieldID)).WriteString(" != ").Arg(cursorID).WriteString(")").
				WriteString(" OR (").WriteString(created).WriteString(" = ").Arg(cursorCreated).
				WriteString(" AND ").WriteString(s.C(group.FieldID)).WriteString(" > ").Arg(cursorID).WriteString("))")
		}))
	}
}

// AddGroupMember adds a user, agent, or group as a member of a group.
func (s *GroupStore) AddGroupMember(ctx context.Context, member *store.GroupMember) error {
	groupUID, err := parseUUID(member.GroupID)
	if err != nil {
		return err
	}

	memberUID, err := parseUUID(member.MemberID)
	if err != nil {
		return err
	}

	// Guard against modifying project_agents groups
	g, err := s.client.Group.Get(ctx, groupUID)
	if err != nil {
		return mapError(err)
	}
	if g.GroupType == group.GroupTypeProjectAgents {
		return fmt.Errorf("%w: cannot manually modify members of project_agents groups", store.ErrInvalidInput)
	}

	// Grant shaping (admin tier A3): a membership added for an admin-kind
	// test identity expires no later than the identity and carries its
	// issuance ID; one added by such an identity without the shaping is
	// refused.
	shaping, err := grantShapingFor(ctx, s.client, member.AddedBy)
	if err != nil {
		return err
	}
	expiresAt := member.ExpiresAt
	if shaping != nil {
		expiresAt = shaping.ClampExpiry(member.ExpiresAt)
	}
	if expiresAt != nil {
		utc := expiresAt.UTC()
		expiresAt = &utc
	}

	switch member.MemberType {
	case store.GroupMemberTypeUser:
		// A federated account is never a group member (including the
		// canonical hub-members group).
		federated, err := isFederatedUser(ctx, s.client, memberUID)
		if err != nil {
			return err
		}
		if federated {
			return store.ErrFederatedAccountRefused
		}
		// An expired membership is no membership: it is replaced with a fresh
		// monotonic AddedAt so re-entry never disguises an expired edge as
		// uninterrupted continuity.
		if err := s.deleteExpiredMembership(ctx, groupmembership.GroupIDEQ(groupUID), groupmembership.UserIDEQ(memberUID)); err != nil {
			return err
		}
		addedAt := store.NextMonotonicTimestamp()
		issuanceID := issuanceStamp(shaping)
		// Single-row Create + OnConflictColumns + DoNothing emits
		// INSERT ... ON CONFLICT (group_id, user_id) DO NOTHING RETURNING id:
		// - When inserted, RETURNING yields the new ID in one statement.
		// - When (group_id, user_id) already exists, DO NOTHING suppresses only
		//   that unique conflict without aborting an enclosing PostgreSQL
		//   transaction (SQLSTATE 25P02) and RETURNING yields sql.ErrNoRows,
		//   which maps to store.ErrAlreadyExists. Other constraint errors (such
		//   as missing-user foreign-key violations) still surface via mapError.
		create := s.client.GroupMembership.Create().
			SetGroupID(groupUID).
			SetUserID(memberUID).
			SetRole(groupmembership.Role(member.Role)).
			SetAddedBy(member.AddedBy).
			SetAddedAt(addedAt).
			SetNillableExpiresAt(expiresAt).
			SetNillableIssuanceID(issuanceID)
		_, err = create.
			OnConflictColumns(groupmembership.FieldGroupID, groupmembership.FieldUserID).
			DoNothing().
			ID(ctx)
		if err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				return store.ErrAlreadyExists
			}
			return mapError(err)
		}
		member.AddedAt = addedAt
		member.ExpiresAt = expiresAt
		member.IssuanceID = issuanceID

	case store.GroupMemberTypeAgent:
		if err := s.deleteExpiredMembership(ctx, groupmembership.GroupIDEQ(groupUID), groupmembership.AgentIDEQ(memberUID)); err != nil {
			return err
		}
		addedAt := store.NextMonotonicTimestamp()
		issuanceID := issuanceStamp(shaping)
		create := s.client.GroupMembership.Create().
			SetGroupID(groupUID).
			SetAgentID(memberUID).
			SetRole(groupmembership.Role(member.Role)).
			SetAddedBy(member.AddedBy).
			SetAddedAt(addedAt).
			SetNillableExpiresAt(expiresAt).
			SetNillableIssuanceID(issuanceID)
		_, err = create.
			OnConflictColumns(groupmembership.FieldGroupID, groupmembership.FieldAgentID).
			DoNothing().
			ID(ctx)
		if err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				return store.ErrAlreadyExists
			}
			return mapError(err)
		}
		member.AddedAt = addedAt
		member.ExpiresAt = expiresAt
		member.IssuanceID = issuanceID

	case store.GroupMemberTypeGroup:
		// Project members groups are system-managed and cannot be nested
		// as a child of another group. This is the store backstop for every
		// path that adds a group-in-group edge; CreateGroup applies the same
		// rule when the new group is created with a ParentID.
		child, err := s.client.Group.Get(ctx, memberUID)
		if err != nil {
			return mapError(err)
		}
		if store.IsProjectMembersGroup(entGroupToStore(child)) {
			return fmt.Errorf("%w: group %s", store.ErrProjectMembersGroupPrincipal, member.MemberID)
		}
		// A child-group edge has no expiry. An admin-kind test identity
		// nests only a group it created itself (stamped with it as the
		// provenance root), which its purge removes together with the
		// edge; nesting any other group could not be bounded by its
		// expiry.
		if shaping != nil && (child.FixtureRootID == nil || child.FixtureRootID.String() != shaping.IdentityID) {
			return store.ErrTestAdminGrantRefused
		}
		// Group nesting uses the child_groups M2M edge
		_, err = s.client.Group.UpdateOneID(groupUID).
			AddChildGroupIDs(memberUID).
			Save(ctx)
		if err != nil {
			return mapError(err)
		}
		// Also create a GroupMembership-like record in the join table
		// is handled by the edge. Set AddedAt for the caller.
		if member.AddedAt.IsZero() {
			member.AddedAt = g.Updated
		}

	default:
		return fmt.Errorf("%w: unsupported member type %q", store.ErrInvalidInput, member.MemberType)
	}

	return nil
}

// RemoveGroupMember removes a member from a group.
func (s *GroupStore) RemoveGroupMember(ctx context.Context, groupID, memberType, memberID string) error {
	groupUID, err := parseUUID(groupID)
	if err != nil {
		return err
	}

	memberUID, err := parseUUID(memberID)
	if err != nil {
		return err
	}

	// Guard against modifying project_agents groups
	g, err := s.client.Group.Get(ctx, groupUID)
	if err != nil {
		return mapError(err)
	}
	if g.GroupType == group.GroupTypeProjectAgents {
		return fmt.Errorf("%w: cannot manually modify members of project_agents groups", store.ErrInvalidInput)
	}

	switch memberType {
	case store.GroupMemberTypeUser:
		count, err := s.client.GroupMembership.Delete().
			Where(
				groupmembership.GroupIDEQ(groupUID),
				groupmembership.UserIDEQ(memberUID),
			).Exec(ctx)
		if err != nil {
			return err
		}
		if count == 0 {
			return store.ErrNotFound
		}

	case store.GroupMemberTypeAgent:
		count, err := s.client.GroupMembership.Delete().
			Where(
				groupmembership.GroupIDEQ(groupUID),
				groupmembership.AgentIDEQ(memberUID),
			).Exec(ctx)
		if err != nil {
			return err
		}
		if count == 0 {
			return store.ErrNotFound
		}

	case store.GroupMemberTypeGroup:
		// Remove from child_groups edge
		_, err := s.client.Group.UpdateOneID(groupUID).
			RemoveChildGroupIDs(memberUID).
			Save(ctx)
		if err != nil {
			return mapError(err)
		}

	default:
		return fmt.Errorf("%w: unsupported member type %q", store.ErrInvalidInput, memberType)
	}

	return nil
}

// UpdateGroupMemberRole updates the role of an existing group member.
//
// An admin-kind test identity changes the role only of a membership it
// added (the same issuance); any other change could not be bounded by its
// expiry and is refused with store.ErrTestAdminGrantRefused.
func (s *GroupStore) UpdateGroupMemberRole(ctx context.Context, groupID, memberType, memberID, newRole string) error {
	groupUID, err := parseUUID(groupID)
	if err != nil {
		return err
	}

	memberUID, err := parseUUID(memberID)
	if err != nil {
		return err
	}

	shaping, err := grantShapingFor(ctx, s.client)
	if err != nil {
		return err
	}
	if shaping != nil {
		var member predicate.GroupMembership
		switch memberType {
		case store.GroupMemberTypeUser:
			member = groupmembership.UserIDEQ(memberUID)
		case store.GroupMemberTypeAgent:
			member = groupmembership.AgentIDEQ(memberUID)
		default:
			return fmt.Errorf("%w: unsupported member type %q for role update", store.ErrInvalidInput, memberType)
		}
		m, err := s.client.GroupMembership.Query().
			Where(groupmembership.GroupIDEQ(groupUID), member).Only(ctx)
		if err != nil {
			return mapError(err)
		}
		if !shapedByIssuance(shaping, m.IssuanceID) {
			return store.ErrTestAdminGrantRefused
		}
	}

	switch memberType {
	case store.GroupMemberTypeUser:
		count, err := s.client.GroupMembership.Update().
			Where(
				groupmembership.GroupIDEQ(groupUID),
				groupmembership.UserIDEQ(memberUID),
			).
			SetRole(groupmembership.Role(newRole)).
			Save(ctx)
		if err != nil {
			return err
		}
		if count == 0 {
			return store.ErrNotFound
		}

	case store.GroupMemberTypeAgent:
		count, err := s.client.GroupMembership.Update().
			Where(
				groupmembership.GroupIDEQ(groupUID),
				groupmembership.AgentIDEQ(memberUID),
			).
			SetRole(groupmembership.Role(newRole)).
			Save(ctx)
		if err != nil {
			return err
		}
		if count == 0 {
			return store.ErrNotFound
		}

	default:
		return fmt.Errorf("%w: unsupported member type %q for role update", store.ErrInvalidInput, memberType)
	}

	return nil
}

// GetGroupMembers returns all members of a group.
// For project_agents groups, membership is resolved at query time by finding
// all agents that belong to the same project.
func (s *GroupStore) GetGroupMembers(ctx context.Context, groupID string) ([]store.GroupMember, error) {
	groupUID, err := parseUUID(groupID)
	if err != nil {
		return nil, err
	}

	// Check if this is a project_agents group — use query-time resolution
	g, err := s.client.Group.Get(ctx, groupUID)
	if err != nil {
		return nil, mapError(err)
	}

	if g.GroupType == group.GroupTypeProjectAgents && g.ProjectID != nil {
		// Query-time resolution: find all agents in this project
		agents, err := s.client.Agent.Query().
			Where(agent.ProjectIDEQ(*g.ProjectID)).
			All(ctx)
		if err != nil {
			return nil, err
		}

		members := make([]store.GroupMember, 0, len(agents))
		for _, a := range agents {
			members = append(members, store.GroupMember{
				GroupID:    groupID,
				MemberType: store.GroupMemberTypeAgent,
				MemberID:   a.ID.String(),
				Role:       store.GroupMemberRoleMember,
				AddedAt:    a.Created,
				AddedBy:    "system",
			})
		}
		return members, nil
	}

	var members []store.GroupMember

	// Query GroupMembership records (user and agent members)
	// Orphaned rows (principal deleted, both IDs NULL) are skipped so the
	// listing never carries a blank member.
	memberships, err := s.client.GroupMembership.Query().
		Where(groupmembership.GroupIDEQ(groupUID), liveGroupMembership()).
		All(ctx)
	if err != nil {
		return nil, err
	}

	for _, m := range s.activeMemberships(memberships) {
		members = append(members, entMembershipToStore(m))
	}

	// Query child_groups edge (group members)
	children, err := s.client.Group.Query().
		Where(group.IDEQ(groupUID)).
		QueryChildGroups().
		All(ctx)
	if err != nil {
		return nil, err
	}

	for _, child := range children {
		members = append(members, store.GroupMember{
			GroupID:    groupID,
			MemberType: store.GroupMemberTypeGroup,
			MemberID:   child.ID.String(),
			Role:       store.GroupMemberRoleMember,
		})
	}

	return members, nil
}

// GetUserGroups returns all groups a user is a direct member of.
func (s *GroupStore) GetUserGroups(ctx context.Context, userID string) ([]store.GroupMember, error) {
	uid, err := parseUUID(userID)
	if err != nil {
		return nil, err
	}

	memberships, err := s.client.GroupMembership.Query().
		Where(groupmembership.UserIDEQ(uid)).
		All(ctx)
	if err != nil {
		return nil, err
	}

	members := make([]store.GroupMember, 0, len(memberships))
	for _, m := range s.activeMemberships(memberships) {
		members = append(members, entMembershipToStore(m))
	}

	return members, nil
}

// GetGroupMembership returns a specific membership record.
func (s *GroupStore) GetGroupMembership(ctx context.Context, groupID, memberType, memberID string) (*store.GroupMember, error) {
	groupUID, err := parseUUID(groupID)
	if err != nil {
		return nil, err
	}

	memberUID, err := parseUUID(memberID)
	if err != nil {
		return nil, err
	}

	switch memberType {
	case store.GroupMemberTypeUser:
		m, err := s.client.GroupMembership.Query().
			Where(
				groupmembership.GroupIDEQ(groupUID),
				groupmembership.UserIDEQ(memberUID),
			).Only(ctx)
		if err != nil {
			return nil, mapError(err)
		}
		if !groupMembershipActiveAt(m, s.clock()) {
			return nil, store.ErrNotFound
		}
		gm := entMembershipToStore(m)
		return &gm, nil

	case store.GroupMemberTypeAgent:
		m, err := s.client.GroupMembership.Query().
			Where(
				groupmembership.GroupIDEQ(groupUID),
				groupmembership.AgentIDEQ(memberUID),
			).Only(ctx)
		if err != nil {
			return nil, mapError(err)
		}
		if !groupMembershipActiveAt(m, s.clock()) {
			return nil, store.ErrNotFound
		}
		gm := entMembershipToStore(m)
		return &gm, nil

	case store.GroupMemberTypeGroup:
		// Check the child_groups edge
		exists, err := s.client.Group.Query().
			Where(group.IDEQ(groupUID)).
			QueryChildGroups().
			Where(group.IDEQ(memberUID)).
			Exist(ctx)
		if err != nil {
			return nil, err
		}
		if !exists {
			return nil, store.ErrNotFound
		}
		return &store.GroupMember{
			GroupID:    groupID,
			MemberType: store.GroupMemberTypeGroup,
			MemberID:   memberID,
			Role:       store.GroupMemberRoleMember,
		}, nil

	default:
		return nil, fmt.Errorf("%w: unsupported member type %q", store.ErrInvalidInput, memberType)
	}
}

// WouldCreateCycle checks if adding memberGroupID to groupID would create a cycle.
func (s *GroupStore) WouldCreateCycle(ctx context.Context, groupID, memberGroupID string) (bool, error) {
	if groupID == memberGroupID {
		return true, nil
	}

	groupUID, err := parseUUID(groupID)
	if err != nil {
		return false, err
	}

	memberUID, err := parseUUID(memberGroupID)
	if err != nil {
		return false, err
	}

	// Walk child_groups downward from memberGroupID looking for groupID.
	return s.hasPathDown(ctx, memberUID, groupUID)
}

// hasPathDown uses a recursive CTE to detect if target is reachable from
// current by walking the child_groups edge downward. The recursion depth is
// capped at 10 levels as a safety measure.
func (s *GroupStore) hasPathDown(ctx context.Context, current, target uuid.UUID) (bool, error) {
	if current == target {
		return true, nil
	}

	drv := s.client.Driver()
	p1, p2 := sqlUUIDPh(drv.Dialect(), 1), sqlUUIDPh(drv.Dialect(), 2)

	query := fmt.Sprintf(`WITH RECURSIVE descendants(id, depth) AS (
    SELECT parent_group_id, 1 FROM group_child_groups WHERE group_id = %s
    UNION ALL
    SELECT gc.parent_group_id, d.depth + 1 FROM group_child_groups gc
    JOIN descendants d ON gc.group_id = d.id
    WHERE d.depth < 10
)
SELECT 1 FROM descendants WHERE id = %s LIMIT 1`, p1, p2)

	rows := &entsql.Rows{}
	if err := drv.Query(ctx, query, []any{current, target}, rows); err != nil {
		return false, err
	}
	defer func() { _ = rows.Close() }()

	found := rows.Next()
	if err := rows.Err(); err != nil {
		return false, err
	}
	return found, nil
}

// GetEffectiveGroups returns all groups a user belongs to, including
// transitive memberships through nested groups. The seed is the user's
// direct memberships that are in force (an expired membership, admin tier
// A3, seeds nothing); a recursive CTE then walks the parent_groups edge
// upward (walkEffectiveGroups).
func (s *GroupStore) GetEffectiveGroups(ctx context.Context, userID string) ([]string, error) {
	uid, err := parseUUID(userID)
	if err != nil {
		return nil, err
	}

	memberships, err := s.client.GroupMembership.Query().
		Where(groupmembership.UserIDEQ(uid)).
		All(ctx)
	if err != nil {
		return nil, err
	}
	seen := make(map[uuid.UUID]struct{}, len(memberships))
	seedIDs := make([]uuid.UUID, 0, len(memberships))
	for _, m := range s.activeMemberships(memberships) {
		if _, ok := seen[m.GroupID]; !ok {
			seen[m.GroupID] = struct{}{}
			seedIDs = append(seedIDs, m.GroupID)
		}
	}
	if len(seedIDs) == 0 {
		return []string{}, nil
	}
	return s.walkEffectiveGroups(ctx, seedIDs)
}

// ListUserGroupMembershipIntervals returns all groups (direct and via
// transitive parent groups) reachable from userID's stored direct group
// memberships along with each direct edge's [AddedAt, ExpiresAt) window,
// including expired rows still present in the store.
func (s *GroupStore) ListUserGroupMembershipIntervals(ctx context.Context, userID string) ([]store.EffectiveGroupInterval, error) {
	uid, err := parseUUID(userID)
	if err != nil {
		return nil, err
	}

	memberships, err := s.client.GroupMembership.Query().
		Where(groupmembership.UserIDEQ(uid)).
		All(ctx)
	if err != nil {
		return nil, mapError(err)
	}
	if len(memberships) == 0 {
		return nil, nil
	}

	reachableCache := make(map[uuid.UUID][]string, len(memberships))
	var out []store.EffectiveGroupInterval
	for _, m := range memberships {
		if m == nil {
			continue
		}
		groups, ok := reachableCache[m.GroupID]
		if !ok {
			var wErr error
			groups, wErr = s.walkEffectiveGroups(ctx, []uuid.UUID{m.GroupID})
			if wErr != nil {
				return nil, wErr
			}
			reachableCache[m.GroupID] = groups
		}
		for _, gid := range groups {
			var expCopy *time.Time
			if m.ExpiresAt != nil {
				t := m.ExpiresAt.UTC()
				expCopy = &t
			}
			out = append(out, store.EffectiveGroupInterval{
				GroupID:   gid,
				AddedAt:   m.AddedAt.UTC(),
				ExpiresAt: expCopy,
			})
		}
	}
	return out, nil
}

// ListExpiredGroupMemberships returns user group memberships whose ExpiresAt
// falls in (from, to] (i.e. from < ExpiresAt <= to).
func (s *GroupStore) ListExpiredGroupMemberships(ctx context.Context, from, to time.Time) ([]*store.GroupMember, error) {
	rows, err := s.client.GroupMembership.Query().
		Where(
			groupmembership.UserIDNotNil(),
			groupmembership.ExpiresAtNotNil(),
			groupmembership.ExpiresAtGT(from.UTC()),
			groupmembership.ExpiresAtLTE(to.UTC()),
		).
		All(ctx)
	if err != nil {
		return nil, mapError(err)
	}
	out := make([]*store.GroupMember, 0, len(rows))
	for _, m := range rows {
		if m.UserID == nil {
			continue
		}
		out = append(out, &store.GroupMember{
			GroupID:    m.GroupID.String(),
			MemberType: store.GroupMemberTypeUser,
			MemberID:   m.UserID.String(),
			Role:       string(m.Role),
			AddedAt:    m.AddedAt,
			AddedBy:    m.AddedBy,
			ExpiresAt:  m.ExpiresAt,
		})
	}
	return out, nil
}

// GetEffectiveGroupMemberUserIDs returns all distinct active (non-expired) user
// IDs who belong to groupID directly or transitively through nested child
// groups, sorted ascending. Uses a recursive CTE walking child_groups downward
// from groupID (UNION ends on cycles), then queries active user memberships.
func (s *GroupStore) GetEffectiveGroupMemberUserIDs(ctx context.Context, groupID string) ([]string, error) {
	rootUID, err := parseUUID(groupID)
	if err != nil {
		return nil, err
	}

	drv := s.client.Driver()
	d := drv.Dialect()
	query := fmt.Sprintf(`WITH RECURSIVE descendants(id) AS (
    SELECT %s AS id
    UNION
    SELECT gc.parent_group_id FROM group_child_groups gc
    JOIN descendants d ON gc.group_id = d.id
)
SELECT id FROM descendants`, sqlUUIDPh(d, 1))

	rows := &entsql.Rows{}
	if err := drv.Query(ctx, query, []any{rootUID}, rows); err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()

	descendantUIDs, err := scanUUIDRows(rows)
	if err != nil {
		return nil, err
	}
	if len(descendantUIDs) == 0 {
		return []string{}, nil
	}

	seen := make(map[string]struct{})
	out := make([]string, 0)
	for start := 0; start < len(descendantUIDs); start += effectiveGroupsUserChunkSize {
		end := start + effectiveGroupsUserChunkSize
		if end > len(descendantUIDs) {
			end = len(descendantUIDs)
		}
		memberships, err := s.client.GroupMembership.Query().
			Where(
				groupmembership.GroupIDIn(descendantUIDs[start:end]...),
				groupmembership.UserIDNotNil(),
			).
			All(ctx)
		if err != nil {
			return nil, mapError(err)
		}
		for _, m := range s.activeMemberships(memberships) {
			if m.UserID == nil {
				continue
			}
			uidStr := m.UserID.String()
			if _, dup := seen[uidStr]; !dup {
				seen[uidStr] = struct{}{}
				out = append(out, uidStr)
			}
		}
	}
	sort.Strings(out)
	return out, nil
}

const (
	// effectiveGroupsUserChunkSize bounds the IN-list size per chunk in
	// GetEffectiveGroupsForUsers.
	effectiveGroupsUserChunkSize = 500
)

// effectiveGroupsSeedChunkSize bounds the number of UNION ALL arms in
// walkEffectiveGroupsBySeed so SQLite stays safely under its
// SQLITE_MAX_COMPOUND_SELECT (500) limit. Declared as a var so tests can
// exercise multi-chunk CTE walks without creating >400 groups.
var effectiveGroupsSeedChunkSize = 400

// GetEffectiveGroupsForUsers returns, per user, exactly what GetEffectiveGroups
// returns for that user (same active/expiry rules, same transitive closure).
// The returned map is keyed by the exact userID strings passed by the caller
// (preserving non-canonical forms such as uppercase UUIDs).
// It runs at most two queries per <=500-user chunk: one GroupMembership IN query
// and one recursive CTE over group_child_groups seeded from the union of direct
// groups (chunked by seed count if the union exceeds SQLite's compound-select
// ceiling).
func (s *GroupStore) GetEffectiveGroupsForUsers(ctx context.Context, userIDs []string) (map[string][]string, error) {
	if len(userIDs) == 0 {
		return map[string][]string{}, nil
	}

	uniqueUIDs := make([]uuid.UUID, 0, len(userIDs))
	rawByUID := make(map[uuid.UUID][]string, len(userIDs))
	seenRaw := make(map[string]struct{}, len(userIDs))
	for _, raw := range userIDs {
		uid, err := parseUUID(raw)
		if err != nil {
			return nil, err
		}
		if _, ok := rawByUID[uid]; !ok {
			uniqueUIDs = append(uniqueUIDs, uid)
		}
		if _, dup := seenRaw[raw]; !dup {
			seenRaw[raw] = struct{}{}
			rawByUID[uid] = append(rawByUID[uid], raw)
		}
	}

	result := make(map[string][]string, len(seenRaw))
	for _, raws := range rawByUID {
		for _, raw := range raws {
			result[raw] = []string{}
		}
	}

	for start := 0; start < len(uniqueUIDs); start += effectiveGroupsUserChunkSize {
		end := start + effectiveGroupsUserChunkSize
		if end > len(uniqueUIDs) {
			end = len(uniqueUIDs)
		}
		chunk := uniqueUIDs[start:end]

		memberships, err := s.client.GroupMembership.Query().
			Where(groupmembership.UserIDIn(chunk...)).
			All(ctx)
		if err != nil {
			return nil, err
		}

		userDirect := make(map[uuid.UUID][]uuid.UUID, len(chunk))
		userDirectSeen := make(map[uuid.UUID]map[uuid.UUID]struct{}, len(chunk))
		unionSeen := make(map[uuid.UUID]struct{})
		unionSeeds := make([]uuid.UUID, 0)

		for _, m := range s.activeMemberships(memberships) {
			if m.UserID == nil {
				continue
			}
			uid := *m.UserID
			uSeen := userDirectSeen[uid]
			if uSeen == nil {
				uSeen = make(map[uuid.UUID]struct{})
				userDirectSeen[uid] = uSeen
			}
			if _, ok := uSeen[m.GroupID]; !ok {
				uSeen[m.GroupID] = struct{}{}
				userDirect[uid] = append(userDirect[uid], m.GroupID)
			}
			if _, ok := unionSeen[m.GroupID]; !ok {
				unionSeen[m.GroupID] = struct{}{}
				unionSeeds = append(unionSeeds, m.GroupID)
			}
		}

		if len(unionSeeds) == 0 {
			continue
		}

		closureBySeed, err := s.walkEffectiveGroupsBySeed(ctx, unionSeeds)
		if err != nil {
			return nil, err
		}

		for uid, directGroups := range userDirect {
			groupSeen := make(map[string]struct{}, len(directGroups))
			effective := make([]string, 0, len(directGroups))
			for _, seed := range directGroups {
				for _, gid := range closureBySeed[seed] {
					if _, ok := groupSeen[gid]; !ok {
						groupSeen[gid] = struct{}{}
						effective = append(effective, gid)
					}
				}
			}
			for _, raw := range rawByUID[uid] {
				result[raw] = effective
			}
		}
	}

	return result, nil
}

// walkEffectiveGroupsBySeed returns, for each seed group ID in seedIDs, the
// slice of group IDs containing that seed and every group that transitively
// contains it, walking group_child_groups upward via a recursive CTE.
func (s *GroupStore) walkEffectiveGroupsBySeed(ctx context.Context, seedIDs []uuid.UUID) (map[uuid.UUID][]string, error) {
	drv := s.client.Driver()
	d := drv.Dialect()
	closure := make(map[uuid.UUID][]string, len(seedIDs))

	for start := 0; start < len(seedIDs); start += effectiveGroupsSeedChunkSize {
		end := start + effectiveGroupsSeedChunkSize
		if end > len(seedIDs) {
			end = len(seedIDs)
		}
		chunk := seedIDs[start:end]

		// Build seed clause with explicit Postgres ::uuid casts (same reason as
		// walkEffectiveGroups: avoids SQLSTATE 42883 uuid = text).
		parts := make([]string, len(chunk))
		args := make([]any, len(chunk))
		for i, id := range chunk {
			parts[i] = fmt.Sprintf("SELECT %s AS id", sqlUUIDPh(d, i+1))
			args[i] = id
		}
		seed := strings.Join(parts, " UNION ALL ")

		query := fmt.Sprintf(`WITH RECURSIVE seeds(id) AS (
    %s
),
effective(seed_id, id) AS (
    SELECT id, id FROM seeds
    UNION
    SELECT e.seed_id, gc.group_id FROM group_child_groups gc
    JOIN effective e ON gc.parent_group_id = e.id
)
SELECT seed_id, id FROM effective`, seed)

		rows := &entsql.Rows{}
		if err := drv.Query(ctx, query, args, rows); err != nil {
			return nil, err
		}
		for rows.Next() {
			var seedID, groupID uuid.UUID
			if err := rows.Scan(&seedID, &groupID); err != nil {
				_ = rows.Close()
				return nil, err
			}
			closure[seedID] = append(closure[seedID], groupID.String())
		}
		if err := rows.Err(); err != nil {
			_ = rows.Close()
			return nil, err
		}
		if err := rows.Close(); err != nil {
			return nil, err
		}
	}

	return closure, nil
}

// GetParentGroups returns all ancestor groups of the given group — groups that
// transitively contain this group as a child — via a recursive CTE that walks
// the parent_groups edge upward. The group itself is NOT included in the
// result. The walk has no depth limit: it resolves the same closure that
// GetEffectiveGroups resolves for a member, and UNION ends it on a cycle.
func (s *GroupStore) GetParentGroups(ctx context.Context, groupID string) ([]string, error) {
	uid, err := parseUUID(groupID)
	if err != nil {
		return nil, err
	}

	drv := s.client.Driver()
	p1 := sqlUUIDPh(drv.Dialect(), 1)

	query := fmt.Sprintf(`WITH RECURSIVE ancestors(id) AS (
    SELECT group_id FROM group_child_groups WHERE parent_group_id = %s
    UNION
    SELECT gc.group_id FROM group_child_groups gc
    JOIN ancestors a ON gc.parent_group_id = a.id
)
SELECT id FROM ancestors`, p1)

	rows := &entsql.Rows{}
	if err := drv.Query(ctx, query, []any{uid}, rows); err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()

	ids, err := scanUUIDRows(rows)
	if err != nil {
		return nil, err
	}

	result := make([]string, 0, len(ids))
	for _, id := range ids {
		if id != uid {
			result = append(result, id.String())
		}
	}
	return result, nil
}

// GetDirectParentGroupIDs returns the IDs of the groups that contain the
// given group as a direct child group, in one query on the child-group edge.
// Unlike GetParentGroups it does not walk ancestors and does not exclude the
// group itself, so a self-edge is reported.
func (s *GroupStore) GetDirectParentGroupIDs(ctx context.Context, groupID string) ([]string, error) {
	uid, err := parseUUID(groupID)
	if err != nil {
		return nil, err
	}

	ids, err := s.client.Group.Query().
		Where(group.HasChildGroupsWith(group.IDEQ(uid))).
		IDs(ctx)
	if err != nil {
		return nil, mapError(err)
	}

	result := make([]string, len(ids))
	for i, id := range ids {
		result[i] = id.String()
	}
	sort.Strings(result)
	return result, nil
}

// RemoveChildGroupEdge removes the edge that makes childGroupID a direct
// child group of parentGroupID. It shares only RemoveGroupMember's
// project_agents guard. Unlike RemoveGroupMember's group branch, it deletes
// the join-table row directly, returns store.ErrNotFound when no row was
// deleted, and does not bump the parent group's updated timestamp. On
// PostgreSQL a concurrent delete of the same row waits for the first
// transaction and then deletes nothing, so exactly one caller sees success.
func (s *GroupStore) RemoveChildGroupEdge(ctx context.Context, parentGroupID, childGroupID string) error {
	parentUID, err := parseUUID(parentGroupID)
	if err != nil {
		return err
	}
	childUID, err := parseUUID(childGroupID)
	if err != nil {
		return err
	}

	// Same guard as RemoveGroupMember.
	g, err := s.client.Group.Get(ctx, parentUID)
	if err != nil {
		return mapError(err)
	}
	if g.GroupType == group.GroupTypeProjectAgents {
		return fmt.Errorf("%w: cannot manually modify members of project_agents groups", store.ErrInvalidInput)
	}

	// In the child_groups join table, the first primary key column holds the
	// parent group and the second the child group.
	drv := s.client.Driver()
	d := drv.Dialect()
	query := fmt.Sprintf("DELETE FROM %s WHERE %s = %s AND %s = %s",
		group.ChildGroupsTable,
		group.ChildGroupsPrimaryKey[0], sqlUUIDPh(d, 1),
		group.ChildGroupsPrimaryKey[1], sqlUUIDPh(d, 2))
	var res sql.Result
	if err := drv.Exec(ctx, query, []any{parentUID, childUID}, &res); err != nil {
		return err
	}
	n, err := res.RowsAffected()
	if err != nil {
		return err
	}
	if n == 0 {
		return store.ErrNotFound
	}
	return nil
}

// GetGroupByProjectID retrieves the project_agents group associated with a project.
func (s *GroupStore) GetGroupByProjectID(ctx context.Context, projectID string) (*store.Group, error) {
	uid, err := parseUUID(projectID)
	if err != nil {
		return nil, err
	}

	g, err := s.client.Group.Query().
		Where(
			group.GroupTypeEQ(group.GroupTypeProjectAgents),
			group.ProjectIDEQ(uid),
		).
		Only(ctx)
	if err != nil {
		return nil, mapError(err)
	}

	return entGroupToStore(g), nil
}

// GetEffectiveGroupsForAgent returns all groups an agent belongs to,
// including the implicit project_agents group and transitive parent groups.
// It collects seed group IDs from explicit memberships and the implicit
// project_agents group, then uses a recursive CTE to walk the parent_groups
// edge upward.
func (s *GroupStore) GetEffectiveGroupsForAgent(ctx context.Context, agentID string) ([]string, error) {
	uid, err := parseUUID(agentID)
	if err != nil {
		return nil, err
	}

	// Get the agent to find its project_id
	a, err := s.client.Agent.Get(ctx, uid)
	if err != nil {
		return nil, mapError(err)
	}

	// Collect seed group IDs: explicit memberships + implicit project group
	var seedIDs []uuid.UUID

	// 1. Get explicit group memberships for the agent
	memberships, err := s.client.GroupMembership.Query().
		Where(groupmembership.AgentIDEQ(uid)).
		All(ctx)
	if err != nil {
		return nil, err
	}
	for _, m := range s.activeMemberships(memberships) {
		seedIDs = append(seedIDs, m.GroupID)
	}

	// 2. Find the implicit project_agents group for this agent's project
	projectGroup, err := s.client.Group.Query().
		Where(
			group.GroupTypeEQ(group.GroupTypeProjectAgents),
			group.ProjectIDEQ(a.ProjectID),
		).
		Only(ctx)
	if err == nil {
		seedIDs = append(seedIDs, projectGroup.ID)
	}
	// If no project group exists, that's fine — just skip it

	// De-duplicate seedIDs — an agent's explicit memberships may overlap
	// with the implicit project group.
	seen := make(map[uuid.UUID]struct{}, len(seedIDs))
	unique := make([]uuid.UUID, 0, len(seedIDs))
	for _, id := range seedIDs {
		if _, ok := seen[id]; !ok {
			seen[id] = struct{}{}
			unique = append(unique, id)
		}
	}
	seedIDs = unique

	if len(seedIDs) == 0 {
		return nil, nil
	}

	// 3. Walk parent_groups upward via recursive CTE from all seed IDs.
	return s.walkEffectiveGroups(ctx, seedIDs)
}

// walkEffectiveGroups returns seedIDs and every group that transitively
// contains one of them, through one recursive CTE that walks the
// parent_groups edge upward. seedIDs must not be empty.
func (s *GroupStore) walkEffectiveGroups(ctx context.Context, seedIDs []uuid.UUID) ([]string, error) {
	drv := s.client.Driver()
	d := drv.Dialect()

	// Build seed clause: SELECT $1::uuid AS id UNION ALL ... on Postgres.
	// The CTE has no column type of its own. google/uuid.UUID's driver.Valuer
	// returns a string, so database/sql/Ent may still bind text even after
	// OpenPostgres registers uuid with pgx. An untyped `SELECT $1 AS id` then
	// types e.id as text and `gc.parent_group_id = e.id` fails with SQLSTATE
	// 42883 (uuid = text). Casting the seed parameter makes the CTE uuid.
	parts := make([]string, len(seedIDs))
	args := make([]any, len(seedIDs))
	for i, id := range seedIDs {
		parts[i] = fmt.Sprintf("SELECT %s AS id", sqlUUIDPh(d, i+1))
		args[i] = id
	}
	seed := strings.Join(parts, " UNION ALL ")

	query := fmt.Sprintf(`WITH RECURSIVE effective(id) AS (
    %s
    UNION
    SELECT gc.group_id FROM group_child_groups gc
    JOIN effective e ON gc.parent_group_id = e.id
)
SELECT id FROM effective`, seed)

	rows := &entsql.Rows{}
	if err := drv.Query(ctx, query, args, rows); err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()

	ids, err := scanUUIDRows(rows)
	if err != nil {
		return nil, err
	}

	result := make([]string, len(ids))
	for i, id := range ids {
		result[i] = id.String()
	}
	return result, nil
}

// CountGroupMembersByRole counts how many members of a group have the given role.
func (s *GroupStore) CountGroupMembersByRole(ctx context.Context, groupID, role string) (int, error) {
	groupUID, err := parseUUID(groupID)
	if err != nil {
		return 0, err
	}

	memberships, err := s.client.GroupMembership.Query().
		Where(
			groupmembership.GroupIDEQ(groupUID),
			groupmembership.RoleEQ(groupmembership.Role(role)),
			liveGroupMembership(),
		).
		All(ctx)
	if err != nil {
		return 0, err
	}

	return len(s.activeMemberships(memberships)), nil
}

// liveGroupMembership matches membership rows that still reference a user or
// an agent. The user_id and agent_id FKs are ON DELETE SET NULL, so a row
// whose principal was deleted keeps existing with both columns NULL; such a
// row is always an orphan (ptone/scion#2769).
func liveGroupMembership() predicate.GroupMembership {
	return groupmembership.Or(
		groupmembership.UserIDNotNil(),
		groupmembership.AgentIDNotNil(),
	)
}

// DeleteGroupMembershipsForUser removes every group membership of userID and
// releases the max_members_per_group reservations those memberships held
// (releaseMemberGroupReservationsTx), in one transaction: the caller's when
// called inside WithTx, otherwise its own (runInEntTx).
//
// On PostgreSQL it first locks the groups the user owns FOR NO KEY UPDATE,
// in ascending group-ID order, so a user delete takes its locks in the same
// order as before the explicit membership delete existed: owned group rows
// (which the user-row delete's owner_id SET NULL updates), then membership
// rows. Locking memberships first would invert that order against
// ProjectDeletionService, which deletes a project group's row and then the
// next group's memberships, and could deadlock (40P01) when the user owns
// one project group and is a member of another (ptone/scion#2769). See
// lockOwnedGroupIDs for why the strength is FOR NO KEY UPDATE. On SQLite
// the lock is a plain read (writes are already serialized).
func (s *GroupStore) DeleteGroupMembershipsForUser(ctx context.Context, userID string) (int, error) {
	uid, err := parseUUID(userID)
	if err != nil {
		return 0, err
	}
	var n int
	if err := runInEntTx(ctx, s.client, s.inTx, func(c *ent.Client) error {
		if err := lockOwnedGroupIDs(ctx, c, uid); err != nil {
			return fmt.Errorf("lock owned groups: %w", mapError(err))
		}
		// Every membership, expired ones included: an expired membership
		// still holds its reservation until it is deleted.
		memberships, err := c.GroupMembership.Query().
			Where(groupmembership.UserIDEQ(uid)).
			All(ctx)
		if err != nil {
			return mapError(err)
		}
		deleted, err := c.GroupMembership.Delete().
			Where(groupmembership.UserIDEQ(uid)).
			Exec(ctx)
		if err != nil {
			return err
		}
		if err := releaseMemberGroupReservationsTx(ctx, c, memberships); err != nil {
			return fmt.Errorf("releasing group member reservations: %w", mapError(err))
		}
		n = deleted
		return nil
	}); err != nil {
		return 0, err
	}
	return n, nil
}

// releaseMemberGroupReservationsTx releases the active max_members_per_group
// reservation held by each of the given memberships: scope_type "group",
// scope_id the membership's group, resource_id
// "<groupID>:<user|agent>:<memberID>" (groupMembershipQuotaID in pkg/hub),
// released_at NULL. Nothing else is touched: no other scope type, no other
// group's scope, no other member's key.
//
// The keys are built from the rows' canonical UUIDs (uuid.UUID.String(),
// lower case), and resource_id is compared lower-cased: the hub builds the
// key from the member ID as the request spelled it, and the store accepts
// an upper-case UUID there, so a reservation key can carry an upper-case
// member ID while its membership row holds the canonical one.
//
// Callers run it in the transaction that deletes those memberships, after
// the delete, so a deleted user or agent does not keep counting toward its
// groups' member limit. Releasing after the membership delete keeps
// DeleteGroup's lock order (membership rows, then reservation rows) on
// PostgreSQL, and the groups are visited in ascending ID order so two
// concurrent releases lock reservation rows in the same order.
//
// One UPDATE per group. Its resource_id list has one key per member of that
// group among the given memberships; a group holds at most one membership
// per user or agent, so the list is no longer than the caller's member batch
// (one user, or at most groupMembershipDeleteBatchSize agents), well under
// the bind-parameter limits of SQLite and PostgreSQL.
func releaseMemberGroupReservationsTx(ctx context.Context, c *ent.Client, memberships []*ent.GroupMembership) error {
	byGroup := make(map[string][]any)
	for _, m := range memberships {
		var memberType, memberID string
		switch {
		case m.UserID != nil:
			memberType, memberID = store.GroupMemberTypeUser, m.UserID.String()
		case m.AgentID != nil:
			memberType, memberID = store.GroupMemberTypeAgent, m.AgentID.String()
		default:
			continue
		}
		groupID := m.GroupID.String()
		byGroup[groupID] = append(byGroup[groupID], groupID+":"+memberType+":"+memberID)
	}
	if len(byGroup) == 0 {
		return nil
	}
	groupIDs := make([]string, 0, len(byGroup))
	for groupID := range byGroup {
		groupIDs = append(groupIDs, groupID)
	}
	sort.Strings(groupIDs)
	now := time.Now().UTC().Truncate(time.Microsecond)
	for _, groupID := range groupIDs {
		keys := byGroup[groupID]
		if _, err := c.UsageReservation.Update().
			Where(
				usagereservation.ScopeTypeEQ(usagereservation.ScopeTypeGroup),
				usagereservation.ScopeIDEQ(groupID),
				usagereservation.ReleasedAtIsNil(),
				func(s *entsql.Selector) {
					s.Where(entsql.In(entsql.Lower(s.C(usagereservation.FieldResourceID)), keys...))
				},
			).
			SetReleasedAt(now).
			Save(ctx); err != nil {
			return err
		}
	}
	return nil
}

// lockOwnedGroupIDs locks the groups owned by userID FOR NO KEY UPDATE, in
// ascending ID order, on PostgreSQL. On SQLite it is a plain read.
//
// FOR NO KEY UPDATE is exactly the lock the user-row delete's owner_id ON
// DELETE SET NULL takes (an UPDATE of a non-key column), so the explicit lock
// adds no wait edge that the user delete did not already have. It still
// conflicts with a concurrent DELETE of the group row (the project-group
// cascade), which is what the lock order needs. FOR UPDATE would be too
// strong: it also conflicts with the FOR KEY SHARE lock PostgreSQL's FK check
// takes on a group row when a membership, child-group edge or policy binding
// referencing it is inserted, so a transaction that holds one of the user's
// memberships and then inserts such a row into an owned group would deadlock
// with the user delete (40P01).
func lockOwnedGroupIDs(ctx context.Context, client *ent.Client, userID uuid.UUID) error {
	q := client.Group.Query().
		Where(group.OwnerIDEQ(userID)).
		Order(ent.Asc(group.FieldID))
	if client.Driver().Dialect() == dialect.Postgres {
		q = q.ForUpdate(func(o *entsql.LockOptions) { o.Strength = entsql.LockNoKeyUpdate })
	}
	_, err := q.IDs(ctx)
	return err
}

// groupMembershipDeleteBatchSize caps the IN(...) list of one
// DeleteGroupMembershipsForAgents statement.
const groupMembershipDeleteBatchSize = 500

// DeleteGroupMembershipsForAgents removes every group membership of the
// given agents and releases the max_members_per_group reservations those
// memberships held (releaseMemberGroupReservationsTx), in one transaction:
// the caller's when called inside WithTx, otherwise its own (runInEntTx).
// An empty ids slice is a no-op.
//
// It takes no lock of its own: on PostgreSQL the callers (DeleteAgent,
// DeleteProject, PurgeDeletedAgents, finalize-hard) lock the agent rows, in
// ascending ID order, before any membership row.
func (s *GroupStore) DeleteGroupMembershipsForAgents(ctx context.Context, ids []string) (int, error) {
	if len(ids) == 0 {
		return 0, nil
	}
	uids := make([]uuid.UUID, 0, len(ids))
	for _, id := range ids {
		uid, err := parseUUID(id)
		if err != nil {
			return 0, err
		}
		uids = append(uids, uid)
	}
	var total int
	if err := runInEntTx(ctx, s.client, s.inTx, func(c *ent.Client) error {
		for _, batch := range chunkUUIDs(uids, groupMembershipDeleteBatchSize) {
			// Every membership, expired ones included: an expired
			// membership still holds its reservation until it is deleted.
			memberships, err := c.GroupMembership.Query().
				Where(groupmembership.AgentIDIn(batch...)).
				All(ctx)
			if err != nil {
				return mapError(err)
			}
			n, err := c.GroupMembership.Delete().
				Where(groupmembership.AgentIDIn(batch...)).
				Exec(ctx)
			if err != nil {
				return err
			}
			total += n
			if err := releaseMemberGroupReservationsTx(ctx, c, memberships); err != nil {
				return fmt.Errorf("releasing group member reservations: %w", mapError(err))
			}
		}
		return nil
	}); err != nil {
		return 0, err
	}
	return total, nil
}

// DeleteOrphanedGroupMemberships removes membership rows whose user and agent
// are both NULL.
func (s *GroupStore) DeleteOrphanedGroupMemberships(ctx context.Context) (int, error) {
	return s.client.GroupMembership.Delete().
		Where(
			groupmembership.UserIDIsNil(),
			groupmembership.AgentIDIsNil(),
		).
		Exec(ctx)
}

// GetGroupsByIDs retrieves groups by a list of IDs.
// Returns only groups that exist; missing IDs are silently skipped.
func (s *GroupStore) GetGroupsByIDs(ctx context.Context, ids []string) ([]store.Group, error) {
	if len(ids) == 0 {
		return nil, nil
	}

	uuids := make([]uuid.UUID, 0, len(ids))
	for _, id := range ids {
		uid, err := parseUUID(id)
		if err != nil {
			continue // skip invalid UUIDs
		}
		uuids = append(uuids, uid)
	}

	if len(uuids) == 0 {
		return nil, nil
	}

	groups, err := s.client.Group.Query().
		Where(group.IDIn(uuids...)).
		All(ctx)
	if err != nil {
		return nil, err
	}

	result := make([]store.Group, 0, len(groups))
	for _, g := range groups {
		result = append(result, *entGroupToStore(g))
	}

	return result, nil
}

// sqlPh returns a SQL placeholder for the given 1-based parameter position.
// PostgreSQL uses $1, $2, …; SQLite (and other dialects) use ?.
func sqlPh(d string, pos int) string {
	if d == dialect.Postgres {
		return fmt.Sprintf("$%d", pos)
	}
	return "?"
}

// sqlUUIDPh is sqlPh with an explicit uuid cast on Postgres. Use it for raw
// SQL that compares a parameter to a uuid column (or that seeds a CTE whose
// column type would otherwise be inferred from an untyped parameter).
// SQLite stores UUIDs as text, so the placeholder is left uncast.
func sqlUUIDPh(d string, pos int) string {
	p := sqlPh(d, pos)
	if d == dialect.Postgres {
		return p + "::uuid"
	}
	return p
}

// deleteExpiredMembership removes the membership row matching preds when it
// has expired, so a member can be added again: an expired membership is no
// membership (admin tier A3), but its row still holds the (group, member)
// unique key until the test identity purge removes it.
func (s *GroupStore) deleteExpiredMembership(ctx context.Context, preds ...predicate.GroupMembership) error {
	m, err := s.client.GroupMembership.Query().Where(preds...).Only(ctx)
	if ent.IsNotFound(err) {
		return nil
	}
	if err != nil {
		return mapError(err)
	}
	if groupMembershipActiveAt(m, s.clock()) {
		return nil
	}
	if err := s.client.GroupMembership.DeleteOneID(m.ID).Exec(ctx); err != nil {
		return mapError(err)
	}
	return nil
}
