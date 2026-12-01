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
	"database/sql"
	"fmt"
	"strings"
	"time"

	"entgo.io/ent/dialect"
	entsql "entgo.io/ent/dialect/sql"
	"github.com/GoogleCloudPlatform/scion/pkg/ent"
	"github.com/GoogleCloudPlatform/scion/pkg/ent/scimtoken"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
)

// SCIMTokenStore implements store.SCIMTokenStore using Ent ORM.
type SCIMTokenStore struct {
	client *ent.Client
	inTx   bool
	now    func() time.Time
}

// NewSCIMTokenStore creates a new Ent-backed SCIMTokenStore.
func NewSCIMTokenStore(client *ent.Client) *SCIMTokenStore {
	return &SCIMTokenStore{client: client, now: time.Now}
}

func (s *SCIMTokenStore) clock() time.Time {
	if s.now == nil {
		return time.Now()
	}
	return s.now()
}

func entSCIMTokenToStore(e *ent.SCIMToken) *store.SCIMToken {
	return &store.SCIMToken{
		ID:        e.ID.String(),
		Name:      e.Name,
		Prefix:    e.Prefix,
		KeyHash:   e.KeyHash,
		CreatedBy: e.CreatedBy,
		Created:   e.Created,
		ExpiresAt: e.ExpiresAt,
		LastUsed:  e.LastUsed,
		Revoked:   e.Revoked,
		RevokedAt: e.RevokedAt,
		RevokedBy: e.RevokedBy,
	}
}

// CreateSCIMToken persists a new SCIM bearer token record.
func (s *SCIMTokenStore) CreateSCIMToken(ctx context.Context, tok *store.SCIMToken) error {
	if tok == nil {
		return fmt.Errorf("%w: token is nil", store.ErrInvalidInput)
	}
	uid, err := parseUUID(tok.ID)
	if err != nil {
		return err
	}
	if strings.TrimSpace(tok.Name) == "" {
		return fmt.Errorf("%w: token name is required", store.ErrInvalidInput)
	}
	if strings.TrimSpace(tok.Prefix) == "" {
		return fmt.Errorf("%w: token prefix is required", store.ErrInvalidInput)
	}
	if strings.TrimSpace(tok.KeyHash) == "" {
		return fmt.Errorf("%w: token key hash is required", store.ErrInvalidInput)
	}
	if tok.Created.IsZero() {
		tok.Created = s.clock().UTC()
	}

	create := s.client.SCIMToken.Create().
		SetID(uid).
		SetName(tok.Name).
		SetPrefix(tok.Prefix).
		SetKeyHash(tok.KeyHash).
		SetCreatedBy(tok.CreatedBy).
		SetCreated(tok.Created).
		SetRevoked(tok.Revoked).
		SetRevokedBy(tok.RevokedBy)

	if tok.ExpiresAt != nil {
		create.SetExpiresAt(*tok.ExpiresAt)
	}
	if tok.LastUsed != nil {
		create.SetLastUsed(*tok.LastUsed)
	}
	if tok.RevokedAt != nil {
		create.SetRevokedAt(*tok.RevokedAt)
	}

	created, err := create.Save(ctx)
	if err != nil {
		return mapError(err)
	}
	tok.Created = created.Created
	return nil
}

// GetSCIMToken retrieves a SCIM bearer token by ID.
func (s *SCIMTokenStore) GetSCIMToken(ctx context.Context, id string) (*store.SCIMToken, error) {
	uid, err := parseGetID(id)
	if err != nil {
		return nil, err
	}
	e, err := s.client.SCIMToken.Get(ctx, uid)
	if err != nil {
		return nil, mapError(err)
	}
	return entSCIMTokenToStore(e), nil
}

// GetSCIMTokenByHash retrieves a SCIM bearer token by its SHA-256 hex digest.
func (s *SCIMTokenStore) GetSCIMTokenByHash(ctx context.Context, keyHash string) (*store.SCIMToken, error) {
	if keyHash == "" {
		return nil, store.ErrNotFound
	}
	e, err := s.client.SCIMToken.Query().
		Where(scimtoken.KeyHashEQ(keyHash)).
		Only(ctx)
	if err != nil {
		return nil, mapError(err)
	}
	return entSCIMTokenToStore(e), nil
}

const (
	defaultSCIMTokenListLimit = 100
	maxSCIMTokenListLimit     = 500
)

// ListSCIMTokens returns a keyset-paginated page of SCIM bearer tokens ordered
// newest first (created DESC, id DESC). opts.Limit defaults to 100 and is
// clamped to 500.
func (s *SCIMTokenStore) ListSCIMTokens(ctx context.Context, includeRevoked bool, opts store.ListOptions) (*store.ListResult[store.SCIMToken], error) {
	baseQuery := func() *ent.SCIMTokenQuery {
		q := s.client.SCIMToken.Query()
		if !includeRevoked {
			q = q.Where(scimtoken.RevokedEQ(false))
		}
		return q
	}

	var totalCount int
	if !opts.SkipTotalCount {
		var err error
		totalCount, err = baseQuery().Count(ctx)
		if err != nil {
			return nil, mapError(err)
		}
	}

	limit := opts.Limit
	if limit <= 0 {
		limit = defaultSCIMTokenListLimit
	} else if limit > maxSCIMTokenListLimit {
		limit = maxSCIMTokenListLimit
	}

	q := baseQuery()
	if opts.Cursor != "" {
		cursorUID, err := parseCursorUUID(opts.Cursor)
		if err != nil {
			return nil, fmt.Errorf("invalid cursor: %w", err)
		}
		c, err := s.client.SCIMToken.Get(ctx, cursorUID)
		if err != nil {
			return nil, fmt.Errorf("invalid cursor: %w", cursorLookupError(err))
		}
		q = q.Where(scimtoken.Or(
			scimtoken.CreatedLT(c.Created),
			scimtoken.And(scimtoken.CreatedEQ(c.Created), scimtoken.IDLT(cursorUID)),
		))
	}

	rows, err := q.
		Order(scimtoken.ByCreated(entsql.OrderDesc()), scimtoken.ByID(entsql.OrderDesc())).
		Limit(limit + 1).
		All(ctx)
	if err != nil {
		return nil, mapError(err)
	}

	items := make([]store.SCIMToken, 0, len(rows))
	for _, e := range rows {
		items = append(items, *entSCIMTokenToStore(e))
	}

	result := &store.ListResult[store.SCIMToken]{
		Items:      items,
		TotalCount: totalCount,
	}
	if len(items) > limit {
		result.NextCursor = items[limit-1].ID
		result.Items = items[:limit]
	}
	return result, nil
}

// CountActiveSCIMTokens returns the number of active tokens (!revoked and
// expires_at IS NULL OR expires_at > now). If now is zero, s.clock() is used.
// Inside a PostgreSQL transaction it acquires LockSCIMTokenIssuance to
// serialize concurrent active-cap checks.
func (s *SCIMTokenStore) CountActiveSCIMTokens(ctx context.Context, now time.Time) (int, error) {
	if s.inTx && s.client.Driver().Dialect() == dialect.Postgres {
		var res sql.Result
		if err := s.client.Driver().Exec(ctx, "SELECT pg_advisory_xact_lock($1)", []any{int64(store.LockSCIMTokenIssuance)}, &res); err != nil {
			return 0, fmt.Errorf("lock scim token issuance: %w", err)
		}
	}
	if now.IsZero() {
		now = s.clock()
	}
	now = now.UTC()
	n, err := s.client.SCIMToken.Query().
		Where(
			scimtoken.RevokedEQ(false),
			scimtoken.Or(
				scimtoken.ExpiresAtIsNil(),
				scimtoken.ExpiresAtGT(now),
			),
		).
		Count(ctx)
	if err != nil {
		return 0, mapError(err)
	}
	return n, nil
}

// RevokeSCIMToken revokes a SCIM bearer token once and reports whether this
// call changed it. The update is conditional on the token not being revoked,
// so of two concurrent revocations only one changes the row.
func (s *SCIMTokenStore) RevokeSCIMToken(ctx context.Context, id, revokedBy string, revokedAt time.Time) (bool, error) {
	uid, err := parseGetID(id)
	if err != nil {
		return false, err
	}
	if revokedAt.IsZero() {
		revokedAt = s.clock().UTC()
	}
	n, err := s.client.SCIMToken.Update().
		Where(scimtoken.IDEQ(uid), scimtoken.RevokedEQ(false)).
		SetRevoked(true).
		SetRevokedAt(revokedAt).
		SetRevokedBy(revokedBy).
		Save(ctx)
	if err != nil {
		return false, mapError(err)
	}
	if n > 0 {
		return true, nil
	}
	// Nothing updated: already revoked (no change) or unknown.
	exists, err := s.client.SCIMToken.Query().Where(scimtoken.IDEQ(uid)).Exist(ctx)
	if err != nil {
		return false, mapError(err)
	}
	if !exists {
		return false, store.ErrNotFound
	}
	return false, nil
}

// DeleteSCIMToken permanently removes a SCIM bearer token by ID.
func (s *SCIMTokenStore) DeleteSCIMToken(ctx context.Context, id string) error {
	uid, err := parseGetID(id)
	if err != nil {
		return err
	}
	if err := s.client.SCIMToken.DeleteOneID(uid).Exec(ctx); err != nil {
		return mapError(err)
	}
	return nil
}

// TouchSCIMTokenLastUsed updates the last_used timestamp of a token.
// Mirrors UpdateUserAccessTokenLastUsed: a missing row is not an error.
func (s *SCIMTokenStore) TouchSCIMTokenLastUsed(ctx context.Context, id string, usedAt time.Time) error {
	uid, err := parseUUID(id)
	if err != nil {
		return err
	}
	if usedAt.IsZero() {
		usedAt = s.clock().UTC()
	}
	_, err = s.client.SCIMToken.Update().
		Where(scimtoken.IDEQ(uid)).
		SetLastUsed(usedAt).
		Save(ctx)
	return mapError(err)
}
