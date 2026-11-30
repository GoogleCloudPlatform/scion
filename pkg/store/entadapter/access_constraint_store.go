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
	"encoding/base64"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"time"

	"entgo.io/ent/dialect"
	entsql "entgo.io/ent/dialect/sql"
	"github.com/google/uuid"

	"github.com/GoogleCloudPlatform/scion/pkg/ent"
	"github.com/GoogleCloudPlatform/scion/pkg/ent/accessconstraint"
	"github.com/GoogleCloudPlatform/scion/pkg/ent/predicate"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
)

// AccessConstraintStore implements store.AccessConstraintStore using Ent ORM.
type AccessConstraintStore struct {
	client *ent.Client
	inTx   bool
}

// NewAccessConstraintStore creates a new Ent-backed AccessConstraintStore.
func NewAccessConstraintStore(client *ent.Client) *AccessConstraintStore {
	return &AccessConstraintStore{client: client}
}

// usesRowLocks reports whether the backend supports SELECT ... FOR UPDATE.
// The dialect is read from the driver with no query, the same idiom as
// BrokerSettingStore.usesRowLocks.
func (s *AccessConstraintStore) usesRowLocks() bool {
	return s.client.Driver().Dialect() == dialect.Postgres
}

// entAccessConstraintToStore converts an Ent AccessConstraint entity to a
// store.AccessConstraint model.
func entAccessConstraintToStore(e *ent.AccessConstraint) *store.AccessConstraint {
	result := &store.AccessConstraint{
		ID:                 e.ID.String(),
		Name:               e.Name,
		SubjectKind:        string(e.SubjectKind),
		ScopeType:          string(e.ScopeType),
		ScopeID:            e.ScopeID,
		MaximumPermissions: e.MaximumPermissions,
		NotBefore:          e.NotBefore,
		ExpiresAt:          e.ExpiresAt,
		Disabled:           e.Disabled,
		Revision:           e.Revision,
		Purpose:            e.Purpose,
		CreatedBy:          e.CreatedBy,
		CreatedAt:          e.Created,
		UpdatedAt:          e.Updated,
	}
	if e.SubjectPrincipalType != nil {
		result.SubjectPrincipalType = e.SubjectPrincipalType
	}
	if e.SubjectPrincipalID != nil {
		result.SubjectPrincipalID = e.SubjectPrincipalID
	}
	if e.SubjectGroupID != nil {
		result.SubjectGroupID = e.SubjectGroupID
	}
	if e.UpdatedBy != nil {
		result.UpdatedBy = *e.UpdatedBy
	}
	return result
}

// validateReferences checks that referenced entities (user, agent, group,
// project) exist in the database. Runs inside a transaction.
func (s *AccessConstraintStore) validateReferences(ctx context.Context, client *ent.Client, c *store.AccessConstraint) error {
	switch c.SubjectKind {
	case store.ConstraintSubjectPrincipal:
		if c.SubjectPrincipalType == nil || c.SubjectPrincipalID == nil {
			return fmt.Errorf("principal type and ID required for principal subject: %w", store.ErrInvalidInput)
		}
		principalID, err := uuid.Parse(*c.SubjectPrincipalID)
		if err != nil {
			return fmt.Errorf("invalid principal ID %q: %w", *c.SubjectPrincipalID, store.ErrInvalidInput)
		}
		switch *c.SubjectPrincipalType {
		case store.ConstraintPrincipalTypeUser:
			exists, err := client.User.Query().Where(func(sel *entsql.Selector) {
				sel.Where(entsql.EQ("id", principalID))
			}).Exist(ctx)
			if err != nil {
				return fmt.Errorf("check user existence: %w", err)
			}
			if !exists {
				return fmt.Errorf("user %s not found: %w", *c.SubjectPrincipalID, store.ErrNotFound)
			}
		case store.ConstraintPrincipalTypeAgent:
			exists, err := client.Agent.Query().Where(func(sel *entsql.Selector) {
				sel.Where(entsql.EQ("id", principalID))
			}).Exist(ctx)
			if err != nil {
				return fmt.Errorf("check agent existence: %w", err)
			}
			if !exists {
				return fmt.Errorf("agent %s not found: %w", *c.SubjectPrincipalID, store.ErrNotFound)
			}
		case store.ConstraintPrincipalTypeGroup:
			// Groups are collection resources with no identity. Exact-group
			// principal subjects are no longer accepted — use group_closure
			// instead. Legacy rows are handled fail-closed at read time.
			return fmt.Errorf("principalType %q is not valid for new constraints — groups are collection resources, use group_closure instead: %w", *c.SubjectPrincipalType, store.ErrInvalidInput)
		default:
			return fmt.Errorf("invalid principal type %q: %w", *c.SubjectPrincipalType, store.ErrInvalidInput)
		}

	case store.ConstraintSubjectGroupClosure:
		if c.SubjectGroupID == nil {
			return fmt.Errorf("group ID required for group_closure subject: %w", store.ErrInvalidInput)
		}
		groupID, err := uuid.Parse(*c.SubjectGroupID)
		if err != nil {
			return fmt.Errorf("invalid group ID %q: %w", *c.SubjectGroupID, store.ErrInvalidInput)
		}
		exists, err := client.Group.Query().Where(func(sel *entsql.Selector) {
			sel.Where(entsql.EQ("id", groupID))
		}).Exist(ctx)
		if err != nil {
			return fmt.Errorf("check group existence: %w", err)
		}
		if !exists {
			return fmt.Errorf("group %s not found: %w", *c.SubjectGroupID, store.ErrNotFound)
		}

	case store.ConstraintSubjectAllPrincipals:
		// No reference to validate.
	}

	// Validate project scope reference.
	if c.ScopeType == "project" && c.ScopeID != "" {
		projectID, err := uuid.Parse(c.ScopeID)
		if err != nil {
			return fmt.Errorf("invalid project ID %q: %w", c.ScopeID, store.ErrInvalidInput)
		}
		exists, err := client.Project.Query().Where(func(sel *entsql.Selector) {
			sel.Where(entsql.EQ("id", projectID))
		}).Exist(ctx)
		if err != nil {
			return fmt.Errorf("check project existence: %w", err)
		}
		if !exists {
			return fmt.Errorf("project %s not found: %w", c.ScopeID, store.ErrNotFound)
		}
	}

	return nil
}

// CreateAccessConstraint creates a new access constraint with reference
// validation inside a transaction.
func (s *AccessConstraintStore) CreateAccessConstraint(ctx context.Context, c *store.AccessConstraint) (*store.AccessConstraint, error) {
	tx, err := s.client.Tx(ctx)
	if err != nil {
		if errors.Is(err, ent.ErrTxStarted) {
			return s.createAccessConstraint(ctx, s.client, c)
		}
		return nil, fmt.Errorf("begin tx: %w", err)
	}
	defer func() { _ = tx.Rollback() }()
	created, err := s.createAccessConstraint(ctx, tx.Client(), c)
	if err != nil {
		return nil, err
	}
	if err := tx.Commit(); err != nil {
		return nil, fmt.Errorf("commit tx: %w", err)
	}
	return created, nil
}

func (s *AccessConstraintStore) createAccessConstraint(ctx context.Context, client *ent.Client, c *store.AccessConstraint) (*store.AccessConstraint, error) {
	// Validate references inside the transaction.
	if err := s.validateReferences(ctx, client, c); err != nil {
		return nil, err
	}

	builder := client.AccessConstraint.Create().
		SetName(c.Name).
		SetSubjectKind(accessconstraint.SubjectKind(c.SubjectKind)).
		SetScopeType(accessconstraint.ScopeType(c.ScopeType)).
		SetScopeID(c.ScopeID).
		SetMaximumPermissions(c.MaximumPermissions).
		SetDisabled(c.Disabled).
		SetCreatedBy(c.CreatedBy).
		SetRevision(1)

	// Only set purpose when non-empty; let the Ent schema default apply otherwise.
	if c.Purpose != "" {
		builder.SetPurpose(c.Purpose)
	}

	if c.SubjectPrincipalType != nil {
		builder.SetSubjectPrincipalType(*c.SubjectPrincipalType)
	}
	if c.SubjectPrincipalID != nil {
		builder.SetSubjectPrincipalID(*c.SubjectPrincipalID)
	}
	if c.SubjectGroupID != nil {
		builder.SetSubjectGroupID(*c.SubjectGroupID)
	}
	if c.NotBefore != nil {
		builder.SetNotBefore(*c.NotBefore)
	}
	if c.ExpiresAt != nil {
		builder.SetExpiresAt(*c.ExpiresAt)
	}
	if c.UpdatedBy != "" {
		builder.SetUpdatedBy(c.UpdatedBy)
	}

	created, err := builder.Save(ctx)
	if err != nil {
		return nil, mapError(err)
	}

	return entAccessConstraintToStore(created), nil
}

// GetAccessConstraint retrieves an access constraint by ID.
func (s *AccessConstraintStore) GetAccessConstraint(ctx context.Context, id string) (*store.AccessConstraint, error) {
	uid, err := parseGetID(id)
	if err != nil {
		return nil, err
	}
	e, err := s.client.AccessConstraint.Get(ctx, uid)
	if err != nil {
		return nil, mapError(err)
	}
	return entAccessConstraintToStore(e), nil
}

// UpdateAccessConstraint updates an existing access constraint with reference
// validation and optimistic concurrency control.
// If expectedRevision > 0, returns ErrRevisionConflict if the stored revision
// differs. Revision is always incremented atomically.
func (s *AccessConstraintStore) UpdateAccessConstraint(ctx context.Context, c *store.AccessConstraint, expectedRevision int64) (*store.AccessConstraint, error) {
	uid, err := parseGetID(c.ID)
	if err != nil {
		return nil, err
	}

	tx, err := s.client.Tx(ctx)
	if err != nil {
		if errors.Is(err, ent.ErrTxStarted) {
			// Already inside a caller's transaction (store.WithTx): run on
			// it so the update commits or rolls back with the caller's work.
			return s.updateAccessConstraint(ctx, s.client, uid, c, expectedRevision)
		}
		return nil, fmt.Errorf("begin tx: %w", err)
	}
	defer func() { _ = tx.Rollback() }()
	updated, err := s.updateAccessConstraint(ctx, tx.Client(), uid, c, expectedRevision)
	if err != nil {
		return nil, err
	}
	if err := tx.Commit(); err != nil {
		return nil, fmt.Errorf("commit tx: %w", err)
	}
	return updated, nil
}

func (s *AccessConstraintStore) updateAccessConstraint(ctx context.Context, client *ent.Client, uid uuid.UUID, c *store.AccessConstraint, expectedRevision int64) (*store.AccessConstraint, error) {
	rowLocks := s.usesRowLocks()

	// Read existing constraint inside transaction for optimistic concurrency.
	q := client.AccessConstraint.Query().Where(accessconstraint.IDEQ(uid))
	if rowLocks {
		q = q.ForUpdate()
	}
	existing, err := q.Only(ctx)
	if err != nil {
		return nil, mapError(err)
	}

	// Check optimistic concurrency if expectedRevision is provided.
	if expectedRevision > 0 && existing.Revision != expectedRevision {
		return nil, store.ErrRevisionConflict
	}

	// Validate references inside the transaction.
	if err := s.validateReferences(ctx, client, c); err != nil {
		return nil, err
	}

	builder := client.AccessConstraint.UpdateOneID(uid).
		SetName(c.Name).
		SetSubjectKind(accessconstraint.SubjectKind(c.SubjectKind)).
		SetScopeType(accessconstraint.ScopeType(c.ScopeType)).
		SetScopeID(c.ScopeID).
		SetMaximumPermissions(c.MaximumPermissions).
		SetDisabled(c.Disabled).
		SetRevision(existing.Revision + 1)

	// Only set purpose when non-empty; preserve existing otherwise.
	if c.Purpose != "" {
		builder.SetPurpose(c.Purpose)
	}

	if c.SubjectPrincipalType != nil {
		builder.SetSubjectPrincipalType(*c.SubjectPrincipalType)
	} else {
		builder.ClearSubjectPrincipalType()
	}
	if c.SubjectPrincipalID != nil {
		builder.SetSubjectPrincipalID(*c.SubjectPrincipalID)
	} else {
		builder.ClearSubjectPrincipalID()
	}
	if c.SubjectGroupID != nil {
		builder.SetSubjectGroupID(*c.SubjectGroupID)
	} else {
		builder.ClearSubjectGroupID()
	}
	if c.NotBefore != nil {
		builder.SetNotBefore(*c.NotBefore)
	} else {
		builder.ClearNotBefore()
	}
	if c.ExpiresAt != nil {
		builder.SetExpiresAt(*c.ExpiresAt)
	} else {
		builder.ClearExpiresAt()
	}
	if c.UpdatedBy != "" {
		builder.SetUpdatedBy(c.UpdatedBy)
	} else {
		builder.ClearUpdatedBy()
	}

	updated, err := builder.Save(ctx)
	if err != nil {
		return nil, mapError(err)
	}

	return entAccessConstraintToStore(updated), nil
}

// DeleteAccessConstraint deletes an access constraint by ID, returning the
// deleted constraint state as locked inside the transaction.
// If expectedRevision > 0, returns store.ErrRevisionConflict if the stored
// revision differs (optimistic concurrency), leaving the constraint intact.
// Returns store.ErrNotFound if the constraint does not exist.
func (s *AccessConstraintStore) DeleteAccessConstraint(ctx context.Context, id string, expectedRevision int64) (*store.AccessConstraint, error) {
	uid, err := parseGetID(id)
	if err != nil {
		return nil, err
	}

	tx, err := s.client.Tx(ctx)
	if err != nil {
		if errors.Is(err, ent.ErrTxStarted) {
			// Already inside a caller's transaction (store.WithTx): run on
			// it so the delete commits or rolls back with the caller's work.
			return s.deleteAccessConstraint(ctx, s.client, uid, expectedRevision)
		}
		return nil, fmt.Errorf("begin tx: %w", err)
	}
	defer func() { _ = tx.Rollback() }()
	deleted, err := s.deleteAccessConstraint(ctx, tx.Client(), uid, expectedRevision)
	if err != nil {
		return nil, err
	}
	if err := tx.Commit(); err != nil {
		return nil, fmt.Errorf("commit tx: %w", err)
	}
	return deleted, nil
}

func (s *AccessConstraintStore) deleteAccessConstraint(ctx context.Context, client *ent.Client, uid uuid.UUID, expectedRevision int64) (*store.AccessConstraint, error) {
	q := client.AccessConstraint.Query().Where(accessconstraint.IDEQ(uid))
	if s.usesRowLocks() {
		q = q.ForUpdate()
	}
	existing, err := q.Only(ctx)
	if err != nil {
		return nil, mapError(err)
	}

	if expectedRevision > 0 && existing.Revision != expectedRevision {
		return nil, store.ErrRevisionConflict
	}

	if expectedRevision > 0 {
		n, err := client.AccessConstraint.Delete().
			Where(accessconstraint.IDEQ(uid), accessconstraint.RevisionEQ(expectedRevision)).
			Exec(ctx)
		if err != nil {
			return nil, mapError(err)
		}
		if n == 0 {
			return nil, store.ErrRevisionConflict
		}
		return entAccessConstraintToStore(existing), nil
	}

	if err := client.AccessConstraint.DeleteOneID(uid).Exec(ctx); err != nil {
		return nil, mapError(err)
	}
	return entAccessConstraintToStore(existing), nil
}

// ListAccessConstraints returns all access constraints with offset-based
// pagination. Kept for backward compatibility with loadAllAccessConstraints.
func (s *AccessConstraintStore) ListAccessConstraints(ctx context.Context, limit, offset int) ([]*store.AccessConstraint, error) {
	if limit <= 0 {
		limit = 100
	}
	if limit > 1000 {
		limit = 1000
	}

	entities, err := s.client.AccessConstraint.Query().
		Order(ent.Asc(accessconstraint.FieldCreated)).
		Limit(limit).
		Offset(offset).
		All(ctx)
	if err != nil {
		return nil, mapError(err)
	}

	result := make([]*store.AccessConstraint, len(entities))
	for i, e := range entities {
		result[i] = entAccessConstraintToStore(e)
	}
	return result, nil
}

// ListAccessConstraintsFiltered returns access constraints with SQL-level
// filtering, sorting, and cursor-based pagination.
func (s *AccessConstraintStore) ListAccessConstraintsFiltered(ctx context.Context, opts store.AccessConstraintListOptions) ([]*store.AccessConstraint, string, int, error) {
	pageSize := opts.PageSize
	if pageSize <= 0 {
		pageSize = 50
	}
	if pageSize > 1000 {
		pageSize = 1000
	}

	// Build filter predicates.
	var preds []predicate.AccessConstraint

	if opts.SubjectKind != "" {
		preds = append(preds, accessconstraint.SubjectKindEQ(accessconstraint.SubjectKind(opts.SubjectKind)))
	}
	if opts.SubjectPrincipalType != "" {
		preds = append(preds, accessconstraint.SubjectPrincipalTypeEQ(opts.SubjectPrincipalType))
	}
	if opts.ScopeType != "" {
		preds = append(preds, accessconstraint.ScopeTypeEQ(accessconstraint.ScopeType(opts.ScopeType)))
	}
	if opts.ScopeID != "" {
		preds = append(preds, accessconstraint.ScopeIDEQ(opts.ScopeID))
	}
	if opts.NameContains != "" {
		preds = append(preds, accessconstraint.NameContainsFold(opts.NameContains))
	}

	// Status filter (derived from disabled flag and time window).
	now := time.Now()
	switch opts.Status {
	case "active":
		// Not disabled, not_before <= now (or null), expires_at > now (or null)
		preds = append(preds, accessconstraint.DisabledEQ(false))
		preds = append(preds, accessconstraint.Or(
			accessconstraint.NotBeforeIsNil(),
			accessconstraint.NotBeforeLTE(now),
		))
		preds = append(preds, accessconstraint.Or(
			accessconstraint.ExpiresAtIsNil(),
			accessconstraint.ExpiresAtGT(now),
		))
	case "scheduled":
		// Not disabled, not_before > now
		preds = append(preds, accessconstraint.DisabledEQ(false))
		preds = append(preds, accessconstraint.NotBeforeGT(now))
	case "expired":
		// Not disabled, expires_at <= now
		preds = append(preds, accessconstraint.DisabledEQ(false))
		preds = append(preds, accessconstraint.ExpiresAtNotNil())
		preds = append(preds, accessconstraint.ExpiresAtLTE(now))
	case "recovery_disabled":
		preds = append(preds, accessconstraint.DisabledEQ(true))
	}

	// Determine sort field and order.
	sortField := accessconstraint.FieldCreated
	switch opts.SortBy {
	case "name":
		sortField = accessconstraint.FieldName
	case "updated":
		sortField = accessconstraint.FieldUpdated
	case "created":
		sortField = accessconstraint.FieldCreated
	}

	sortDesc := strings.EqualFold(opts.SortOrder, "desc")
	sortDir := "asc"
	if sortDesc {
		sortDir = "desc"
	}

	// Count total matching records.
	totalQuery := s.client.AccessConstraint.Query()
	if len(preds) > 0 {
		totalQuery = totalQuery.Where(preds...)
	}
	totalCount, err := totalQuery.Count(ctx)
	if err != nil {
		return nil, "", 0, mapError(err)
	}

	// Build paginated query.
	query := s.client.AccessConstraint.Query()
	if len(preds) > 0 {
		query = query.Where(preds...)
	}

	// Apply cursor.
	if opts.PageToken != "" {
		cursorVal, cursorID, err := decodeConstraintCursor(opts.PageToken, sortField, sortDir)
		if err != nil {
			return nil, "", 0, fmt.Errorf("invalid page token: %w", err)
		}
		// Keyset pagination: for asc, get records where (sort_field, id) > (cursor_val, cursor_id)
		if sortDesc {
			query = query.Where(accessconstraint.Or(
				constraintFieldLT(sortField, cursorVal),
				accessconstraint.And(
					constraintFieldEQ(sortField, cursorVal),
					accessconstraint.IDLT(cursorID),
				),
			))
		} else {
			query = query.Where(accessconstraint.Or(
				constraintFieldGT(sortField, cursorVal),
				accessconstraint.And(
					constraintFieldEQ(sortField, cursorVal),
					accessconstraint.IDGT(cursorID),
				),
			))
		}
	}

	// Apply ordering.
	if sortDesc {
		query = query.Order(ent.Desc(sortField), ent.Desc(accessconstraint.FieldID))
	} else {
		query = query.Order(ent.Asc(sortField), ent.Asc(accessconstraint.FieldID))
	}

	// Fetch one extra to detect if there's a next page.
	entities, err := query.Limit(pageSize + 1).All(ctx)
	if err != nil {
		return nil, "", 0, mapError(err)
	}

	hasNextPage := len(entities) > pageSize
	if hasNextPage {
		entities = entities[:pageSize]
	}

	result := make([]*store.AccessConstraint, len(entities))
	for i, e := range entities {
		result[i] = entAccessConstraintToStore(e)
	}

	var nextPageToken string
	if hasNextPage && len(entities) > 0 {
		last := entities[len(entities)-1]
		var cursorVal string
		switch sortField {
		case accessconstraint.FieldUpdated:
			cursorVal = last.Updated.UTC().Format(time.RFC3339Nano)
		case accessconstraint.FieldName:
			cursorVal = last.Name
		default:
			cursorVal = last.Created.UTC().Format(time.RFC3339Nano)
		}
		nextPageToken = encodeConstraintCursor(sortField, sortDir, cursorVal, last.ID.String())
	}

	return result, nextPageToken, totalCount, nil
}

// CountAccessConstraints returns the total number of access constraints.
func (s *AccessConstraintStore) CountAccessConstraints(ctx context.Context) (int, error) {
	count, err := s.client.AccessConstraint.Query().Count(ctx)
	if err != nil {
		return 0, mapError(err)
	}
	return count, nil
}

// ResolveApplicableConstraints returns all constraints that may apply to the
// given principals and scopes.
func (s *AccessConstraintStore) ResolveApplicableConstraints(
	ctx context.Context,
	principals []store.PrincipalRef,
	scopeTypes []string,
	scopeIDs []string,
) ([]*store.AccessConstraint, error) {
	// Build subject predicates: match all_principals, or specific principals.
	var subjectPreds []predicate.AccessConstraint

	// Always include all_principals constraints.
	subjectPreds = append(subjectPreds,
		accessconstraint.SubjectKindEQ(accessconstraint.SubjectKindAllPrincipals))

	// Build principal and group_closure predicates from the principal closure.
	for _, p := range principals {
		// Exact principal match.
		subjectPreds = append(subjectPreds, accessconstraint.And(
			accessconstraint.SubjectKindEQ(accessconstraint.SubjectKindPrincipal),
			accessconstraint.SubjectPrincipalIDEQ(p.ID),
		))
		// Group closure match — the principal's groups are in the closure.
		subjectPreds = append(subjectPreds, accessconstraint.And(
			accessconstraint.SubjectKindEQ(accessconstraint.SubjectKindGroupClosure),
			accessconstraint.SubjectGroupIDEQ(p.ID),
		))
	}

	// Build scope predicates.
	var scopePreds []predicate.AccessConstraint
	// System-scoped constraints always apply.
	scopePreds = append(scopePreds,
		accessconstraint.ScopeTypeEQ(accessconstraint.ScopeTypeSystem))
	// Project-scoped constraints apply only to matching projects.
	for _, scopeID := range scopeIDs {
		if scopeID != "" {
			scopePreds = append(scopePreds, accessconstraint.And(
				accessconstraint.ScopeTypeEQ(accessconstraint.ScopeTypeProject),
				accessconstraint.ScopeIDEQ(scopeID),
			))
		}
	}

	// Only return non-disabled constraints.
	query := s.client.AccessConstraint.Query().
		Where(
			accessconstraint.DisabledEQ(false),
			accessconstraint.Or(subjectPreds...),
			accessconstraint.Or(scopePreds...),
		)

	entities, err := query.All(ctx)
	if err != nil {
		return nil, mapError(err)
	}

	result := make([]*store.AccessConstraint, len(entities))
	for i, e := range entities {
		result[i] = entAccessConstraintToStore(e)
	}
	return result, nil
}

// ListConstraintsForScope returns all constraints scoped to the given scope.
func (s *AccessConstraintStore) ListConstraintsForScope(ctx context.Context, scopeType, scopeID string) ([]*store.AccessConstraint, error) {
	var preds []predicate.AccessConstraint

	if scopeType == "system" {
		// For system scope, include system-scoped constraints.
		preds = append(preds, accessconstraint.ScopeTypeEQ(accessconstraint.ScopeTypeSystem))
	} else {
		// For project scope, include both system-scoped and project-scoped constraints.
		preds = append(preds,
			accessconstraint.Or(
				accessconstraint.ScopeTypeEQ(accessconstraint.ScopeTypeSystem),
				accessconstraint.And(
					accessconstraint.ScopeTypeEQ(accessconstraint.ScopeTypeProject),
					accessconstraint.ScopeIDEQ(scopeID),
				),
			),
		)
	}

	entities, err := s.client.AccessConstraint.Query().
		Where(preds...).
		Order(ent.Asc(accessconstraint.FieldCreated)).
		All(ctx)
	if err != nil {
		return nil, mapError(err)
	}

	result := make([]*store.AccessConstraint, len(entities))
	for i, e := range entities {
		result[i] = entAccessConstraintToStore(e)
	}
	return result, nil
}

// DisableAccessConstraint disables a constraint (for offline recovery).
func (s *AccessConstraintStore) DisableAccessConstraint(ctx context.Context, id string) error {
	uid, err := parseGetID(id)
	if err != nil {
		return err
	}
	err = s.client.AccessConstraint.UpdateOneID(uid).
		SetDisabled(true).
		Exec(ctx)
	if err != nil {
		return mapError(err)
	}
	return nil
}

// ---------------------------------------------------------------------------
// Cursor helpers for access constraint pagination
// ---------------------------------------------------------------------------

// constraintCursorV2Prefix marks a sort-bound access constraint cursor.
// Pre-existing "value,id" tokens lack this prefix and are rejected as
// store.ErrInvalidCursor (cursors are short-lived page tokens).
const constraintCursorV2Prefix = "v2"

func encodeConstraintCursor(sortField, sortDir, sortVal, id string) string {
	raw := constraintCursorV2Prefix + "," + sortField + "," + sortDir + "," + sortVal + "," + id
	return base64.URLEncoding.EncodeToString([]byte(raw))
}

// decodeConstraintCursor is the inverse of encodeConstraintCursor. Every
// failure wraps store.ErrInvalidCursor: a malformed, legacy, or
// sort-mismatched pageToken is caller error, which the hub maps to HTTP 400
// invalid_cursor rather than 500 (ptone/scion#1957, ptone/scion#3066).
func decodeConstraintCursor(cursor, sortField, sortDir string) (string, uuid.UUID, error) {
	raw, err := base64.URLEncoding.DecodeString(cursor)
	if err != nil {
		return "", uuid.UUID{}, fmt.Errorf("%w: base64 decode: %w", store.ErrInvalidCursor, err)
	}
	// Format: v2,<sortField>,<sortDir>,<sortVal>,<uuid>
	// The prefix, sortField, and sortDir never contain commas, while sortVal
	// (e.g. a constraint name) may. SplitN(4) isolates the fixed header, and
	// LastIndex(",") splits off the trailing UUID (which never contains commas).
	parts := strings.SplitN(string(raw), ",", 4)
	if len(parts) != 4 || parts[0] != constraintCursorV2Prefix {
		return "", uuid.UUID{}, fmt.Errorf("%w: expected 'v2,sort,dir,value,id' format", store.ErrInvalidCursor)
	}
	if parts[1] != sortField || parts[2] != sortDir {
		return "", uuid.UUID{}, fmt.Errorf("%w: sort/dir mismatch", store.ErrInvalidCursor)
	}
	rest := parts[3]
	lastComma := strings.LastIndex(rest, ",")
	if lastComma < 0 {
		return "", uuid.UUID{}, fmt.Errorf("%w: expected 'value,id' payload", store.ErrInvalidCursor)
	}
	sortVal := rest[:lastComma]
	idStr := rest[lastComma+1:]
	id, err := uuid.Parse(idStr)
	if err != nil || id.String() != idStr {
		return "", uuid.UUID{}, fmt.Errorf("%w: parse id", store.ErrInvalidCursor)
	}
	// Time-sorted tokens carry an RFC3339Nano sort value. Reject a corrupt
	// one here instead of letting mustParseCursorTime page from the zero
	// time.
	if sortField != accessconstraint.FieldName {
		if _, err := time.Parse(time.RFC3339Nano, sortVal); err != nil {
			return "", uuid.UUID{}, fmt.Errorf("%w: parse sort value: %w", store.ErrInvalidCursor, err)
		}
	}
	return sortVal, id, nil
}

// ---------------------------------------------------------------------------
// Time field comparison helpers for keyset pagination
// ---------------------------------------------------------------------------

// mustParseCursorTime parses the RFC3339Nano sort value of a time-sorted
// cursor. ListAccessConstraintsFiltered validates that value before building
// any predicate and rejects a corrupt one with store.ErrInvalidInput, so the
// zero-time fallback here is only defence in depth: on failure it logs a
// warning and returns time.Time{}.
func mustParseCursorTime(val string) time.Time {
	t, err := time.Parse(time.RFC3339Nano, val)
	if err != nil {
		slog.Warn("malformed cursor time value, defaulting to zero time",
			"value", val, "error", err)
	}
	return t
}

func constraintFieldGT(field string, val string) predicate.AccessConstraint {
	switch field {
	case accessconstraint.FieldName:
		return accessconstraint.NameGT(val)
	case accessconstraint.FieldUpdated:
		return accessconstraint.UpdatedGT(mustParseCursorTime(val))
	default: // created
		return accessconstraint.CreatedGT(mustParseCursorTime(val))
	}
}

func constraintFieldLT(field string, val string) predicate.AccessConstraint {
	switch field {
	case accessconstraint.FieldName:
		return accessconstraint.NameLT(val)
	case accessconstraint.FieldUpdated:
		return accessconstraint.UpdatedLT(mustParseCursorTime(val))
	default: // created
		return accessconstraint.CreatedLT(mustParseCursorTime(val))
	}
}

func constraintFieldEQ(field string, val string) predicate.AccessConstraint {
	switch field {
	case accessconstraint.FieldName:
		return accessconstraint.NameEQ(val)
	case accessconstraint.FieldUpdated:
		return accessconstraint.UpdatedEQ(mustParseCursorTime(val))
	default: // created
		return accessconstraint.CreatedEQ(mustParseCursorTime(val))
	}
}
