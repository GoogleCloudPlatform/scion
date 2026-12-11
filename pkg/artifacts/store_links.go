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

package artifacts

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/observability/txdiag"
)

// CreateLink implements Store.
func (s *sqlStore) CreateLink(ctx context.Context, g *Grant, maxLinks int, now time.Time, actor *Actor) error {
	if g == nil || g.SubjectKind != SubjectLink || g.Permission != GrantRead || g.ExpiresAt == nil || g.SubjectRef == "" {
		return errors.New("artifacts: CreateLink needs a read link grant with an expiry and a token hash")
	}
	if !actor.valid() {
		return errNoActor
	}
	tx, err := txdiag.BeginTx(ctx, s.db, nil)
	if err != nil {
		return fmt.Errorf("artifacts: begin link: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	// A no-op write to the artifact row takes its row lock (Postgres) or
	// the write lock (SQLite), so concurrent mints count links one at a
	// time, without moving updated_at (the list order).
	res, err := tx.ExecContext(ctx, s.rebind(`UPDATE artifact SET id = id WHERE id = ? AND deleted_at IS NULL`), g.ArtifactID)
	if err != nil {
		return fmt.Errorf("artifacts: lock artifact: %w", err)
	}
	if n, err := res.RowsAffected(); err != nil || n != 1 {
		if err != nil {
			return fmt.Errorf("artifacts: lock artifact: %w", err)
		}
		return ErrNotFound
	}
	if err := s.refuseAttachmentTx(ctx, tx, g.ArtifactID); err != nil {
		return err
	}
	if err := s.checkExpect(ctx, tx, g.ArtifactID, actor); err != nil {
		return err
	}
	at := s.timeArg(now)
	if _, err := tx.ExecContext(ctx, s.rebind(`DELETE FROM artifact_grant
		WHERE artifact_id = ? AND subject_kind = ? AND expires_at <= ?`), g.ArtifactID, SubjectLink, at); err != nil {
		return fmt.Errorf("artifacts: drop expired links: %w", err)
	}
	var n int
	if err := tx.QueryRowContext(ctx, s.rebind(`SELECT COUNT(*) FROM artifact_grant
		WHERE artifact_id = ? AND subject_kind = ?`), g.ArtifactID, SubjectLink).Scan(&n); err != nil {
		return fmt.Errorf("artifacts: count links: %w", err)
	}
	if n >= maxLinks {
		return ErrTooManyLinks
	}
	if _, err := tx.ExecContext(ctx, s.rebind(`INSERT INTO artifact_grant
		(id, artifact_id, subject_kind, subject_ref, permission, expires_at, created_by_ref, created_at, encrypted_token)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)`),
		g.ID, g.ArtifactID, g.SubjectKind, g.SubjectRef, g.Permission, s.nullTimeArg(g.ExpiresAt),
		nullString(g.CreatedByRef), s.timeArg(g.CreatedAt), nullString(g.encryptedToken)); err != nil {
		return fmt.Errorf("artifacts: insert link: %w", err)
	}
	// The event names the link by its id and expiry: never the token, which
	// is not stored, nor its hash.
	if err := s.insertEvent(ctx, tx, g.ArtifactID, EventLinkCreated, actor, now, map[string]any{
		"linkId": g.ID, "expiresAt": g.ExpiresAt.UTC().Truncate(time.Microsecond).Format(time.RFC3339Nano),
	}); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("artifacts: commit link: %w", err)
	}
	return nil
}

// ResolveLink implements Store. Every refusal (no such hash, an expired
// link, a deleted, expired or unpublished artifact) is the same empty
// result of the same single indexed query. A link row without an expiry
// never matches (NULL > now is not true); CreateLink never writes one.
func (s *sqlStore) ResolveLink(ctx context.Context, tokenHash string, now time.Time) (*Artifact, *Grant, error) {
	var (
		a                  Artifact
		g                  Grant
		key, by            sql.NullString
		seq                sql.NullInt64
		expires, created   dbTime
		updated            dbTime
		gExpires, gCreated dbTime
	)
	at := s.timeArg(now)
	err := s.db.QueryRowContext(ctx, s.rebind(`SELECT
		a.id, a.scope_kind, a.scope_ref, a.owner_kind, a.owner_ref, a."key", a.title, a.current_seq,
		a.expires_at, a.created_at, a.updated_at,
		g.id, g.subject_ref, g.permission, g.expires_at, g.created_by_ref, g.created_at
		FROM artifact_grant g JOIN artifact a ON a.id = g.artifact_id
		WHERE g.subject_kind = ? AND g.subject_ref = ? AND g.permission = ?
		AND (g.created_by_ref IS NULL OR g.created_by_ref NOT IN (?, ?))
		AND g.expires_at > ?
		AND a.deleted_at IS NULL AND (a.expires_at IS NULL OR a.expires_at > ?)
		AND a.current_seq IS NOT NULL AND `+notAttachmentScope("a.scope_kind")),
		SubjectLink, tokenHash, GrantRead, SponsorReviewCreator, BoundedReviewCreator, at, at).Scan(
		&a.ID, &a.ScopeKind, &a.ScopeRef, &a.OwnerKind, &a.OwnerRef, &key, &a.Title, &seq,
		&expires, &created, &updated,
		&g.ID, &g.SubjectRef, &g.Permission, &gExpires, &by, &gCreated)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil, ErrNotFound
	}
	if err != nil {
		return nil, nil, fmt.Errorf("artifacts: resolve link: %w", err)
	}
	a.Key = key.String
	a.CurrentSeq = int(seq.Int64)
	a.ExpiresAt = expires.ptr()
	a.CreatedAt = created.Time
	a.UpdatedAt = updated.Time
	g.ArtifactID = a.ID
	g.SubjectKind = SubjectLink
	g.ExpiresAt = gExpires.ptr()
	g.CreatedByRef = by.String
	g.CreatedAt = gCreated.Time
	return &a, &g, nil
}

// LinkActive implements Store.
func (s *sqlStore) LinkActive(ctx context.Context, artifactID, linkID string, now time.Time) (bool, error) {
	var n int
	err := s.db.QueryRowContext(ctx, s.rebind(`SELECT COUNT(*) FROM artifact_grant
		WHERE id = ? AND artifact_id = ? AND subject_kind = ? AND permission = ?
		AND (created_by_ref IS NULL OR created_by_ref NOT IN (?, ?))
		AND expires_at > ?`),
		linkID, artifactID, SubjectLink, GrantRead, SponsorReviewCreator, BoundedReviewCreator, s.timeArg(now)).Scan(&n)
	if err != nil {
		return false, fmt.Errorf("artifacts: check link: %w", err)
	}
	return n == 1, nil
}

// RevokeLink implements Store.
func (s *sqlStore) RevokeLink(ctx context.Context, artifactID, linkID string, actor *Actor) error {
	if !actor.valid() {
		return errNoActor
	}
	tx, err := txdiag.BeginTx(ctx, s.db, nil)
	if err != nil {
		return fmt.Errorf("artifacts: begin revoke link: %w", err)
	}
	defer func() { _ = tx.Rollback() }()
	if err := s.lockLiveArtifact(ctx, tx, artifactID); err != nil {
		return err
	}
	if err := s.checkExpect(ctx, tx, artifactID, actor); err != nil {
		return err
	}
	res, err := tx.ExecContext(ctx, s.rebind(`DELETE FROM artifact_grant
		WHERE id = ? AND artifact_id = ? AND subject_kind = ?`), linkID, artifactID, SubjectLink)
	if err != nil {
		return fmt.Errorf("artifacts: revoke link: %w", err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return fmt.Errorf("artifacts: revoke link: %w", err)
	}
	if n == 0 {
		return ErrNotFound
	}
	if err := s.insertEvent(ctx, tx, artifactID, EventLinkRevoked, actor, time.Now(), map[string]any{"linkId": linkID}); err != nil {
		return err
	}
	return commit(tx)
}

// RevealLink implements Store.
func (s *sqlStore) RevealLink(ctx context.Context, artifactID, linkID string, now time.Time, actor *Actor, allow func(*Grant) bool, decrypt func(*Grant, string) (string, error)) (*Grant, string, error) {
	if !actor.valid() {
		return nil, "", errNoActor
	}
	if allow == nil || decrypt == nil {
		return nil, "", errors.New("artifacts: RevealLink requires allow and decrypt callbacks")
	}
	tx, err := txdiag.BeginTx(ctx, s.db, nil)
	if err != nil {
		return nil, "", fmt.Errorf("artifacts: begin reveal link: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	if err := s.lockLiveArtifact(ctx, tx, artifactID); err != nil {
		return nil, "", err
	}
	if err := s.refuseAttachmentTx(ctx, tx, artifactID); err != nil {
		return nil, "", err
	}
	if err := s.checkExpect(ctx, tx, artifactID, actor); err != nil {
		return nil, "", err
	}

	var aExpires dbTime
	if err := tx.QueryRowContext(ctx, s.rebind(`SELECT expires_at FROM artifact WHERE id = ? AND deleted_at IS NULL`), artifactID).Scan(&aExpires); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, "", ErrNotFound
		}
		return nil, "", fmt.Errorf("artifacts: read artifact expiry: %w", err)
	}
	if exp := aExpires.ptr(); exp != nil && !now.Before(*exp) {
		return nil, "", ErrNotFound
	}

	var (
		g                  Grant
		gExpires, gCreated dbTime
		by, encToken       sql.NullString
	)
	err = tx.QueryRowContext(ctx, s.rebind(`SELECT
		id, artifact_id, subject_kind, subject_ref, permission, expires_at, created_by_ref, created_at, encrypted_token
		FROM artifact_grant
		WHERE id = ? AND artifact_id = ? AND subject_kind = ? AND permission = ?
		AND (created_by_ref IS NULL OR created_by_ref NOT IN (?, ?))`),
		linkID, artifactID, SubjectLink, GrantRead, SponsorReviewCreator, BoundedReviewCreator).Scan(
		&g.ID, &g.ArtifactID, &g.SubjectKind, &g.SubjectRef, &g.Permission, &gExpires, &by, &gCreated, &encToken)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, "", ErrNotFound
	}
	if err != nil {
		return nil, "", fmt.Errorf("artifacts: read link: %w", err)
	}
	g.ExpiresAt = gExpires.ptr()
	g.CreatedByRef = by.String
	g.CreatedAt = gCreated.Time
	g.HasEncryptedToken = encToken.Valid && encToken.String != ""

	if g.ExpiresAt == nil {
		return nil, "", ErrNotFound
	}
	if !now.Before(*g.ExpiresAt) {
		if _, err := tx.ExecContext(ctx, s.rebind(`DELETE FROM artifact_grant
			WHERE id = ? AND artifact_id = ? AND subject_kind = ? AND expires_at <= ?`),
			linkID, artifactID, SubjectLink, s.timeArg(now)); err != nil {
			return nil, "", fmt.Errorf("artifacts: delete expired link: %w", err)
		}
		if err := commit(tx); err != nil {
			return nil, "", err
		}
		return nil, "", ErrNotFound
	}

	if !allow(&g) {
		return nil, "", ErrNotLinkCreator
	}
	if !g.HasEncryptedToken {
		return nil, "", ErrLinkNotRetrievable
	}

	token, err := decrypt(&g, encToken.String)
	if err != nil {
		return nil, "", err
	}

	if err := s.insertEvent(ctx, tx, artifactID, EventLinkRevealed, actor, now, map[string]any{
		"linkId": g.ID,
	}); err != nil {
		return nil, "", err
	}
	if err := commit(tx); err != nil {
		return nil, "", err
	}
	return &g, token, nil
}

// ExtendLink implements Store.
func (s *sqlStore) ExtendLink(ctx context.Context, artifactID, linkID string, newExpiresAt, now time.Time, actor *Actor, allow func(*Grant) bool) (*Grant, time.Time, bool, error) {
	if !actor.valid() {
		return nil, time.Time{}, false, errNoActor
	}
	if allow == nil {
		return nil, time.Time{}, false, errors.New("artifacts: ExtendLink requires allow callback")
	}
	tx, err := txdiag.BeginTx(ctx, s.db, nil)
	if err != nil {
		return nil, time.Time{}, false, fmt.Errorf("artifacts: begin extend link: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	if err := s.lockLiveArtifact(ctx, tx, artifactID); err != nil {
		return nil, time.Time{}, false, err
	}
	if err := s.refuseAttachmentTx(ctx, tx, artifactID); err != nil {
		return nil, time.Time{}, false, err
	}
	if err := s.checkExpect(ctx, tx, artifactID, actor); err != nil {
		return nil, time.Time{}, false, err
	}

	var aExpires dbTime
	if err := tx.QueryRowContext(ctx, s.rebind(`SELECT expires_at FROM artifact WHERE id = ? AND deleted_at IS NULL`), artifactID).Scan(&aExpires); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, time.Time{}, false, ErrNotFound
		}
		return nil, time.Time{}, false, fmt.Errorf("artifacts: read artifact expiry: %w", err)
	}
	aExp := aExpires.ptr()
	if aExp != nil && !now.Before(*aExp) {
		return nil, time.Time{}, false, ErrNotFound
	}

	var (
		g                  Grant
		gExpires, gCreated dbTime
		by                 sql.NullString
	)
	err = tx.QueryRowContext(ctx, s.rebind(`SELECT
		id, artifact_id, subject_kind, subject_ref, permission, expires_at, created_by_ref, created_at, (encrypted_token IS NOT NULL)
		FROM artifact_grant
		WHERE id = ? AND artifact_id = ? AND subject_kind = ? AND permission = ?
		AND (created_by_ref IS NULL OR created_by_ref NOT IN (?, ?))`),
		linkID, artifactID, SubjectLink, GrantRead, SponsorReviewCreator, BoundedReviewCreator).Scan(
		&g.ID, &g.ArtifactID, &g.SubjectKind, &g.SubjectRef, &g.Permission, &gExpires, &by, &gCreated, &g.HasEncryptedToken)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, time.Time{}, false, ErrNotFound
	}
	if err != nil {
		return nil, time.Time{}, false, fmt.Errorf("artifacts: read link: %w", err)
	}
	g.ExpiresAt = gExpires.ptr()
	g.CreatedByRef = by.String
	g.CreatedAt = gCreated.Time

	if g.ExpiresAt == nil {
		return nil, time.Time{}, false, ErrNotFound
	}
	if !now.Before(*g.ExpiresAt) {
		if _, err := tx.ExecContext(ctx, s.rebind(`DELETE FROM artifact_grant
			WHERE id = ? AND artifact_id = ? AND subject_kind = ? AND expires_at <= ?`),
			linkID, artifactID, SubjectLink, s.timeArg(now)); err != nil {
			return nil, time.Time{}, false, fmt.Errorf("artifacts: delete expired link: %w", err)
		}
		if err := commit(tx); err != nil {
			return nil, time.Time{}, false, err
		}
		return nil, time.Time{}, false, ErrNotFound
	}

	if !allow(&g) {
		return nil, time.Time{}, false, ErrNotLinkCreator
	}

	clamped := false
	targetExp := newExpiresAt.UTC().Truncate(time.Microsecond)
	if aExp != nil && aExp.Before(targetExp) {
		targetExp = aExp.UTC().Truncate(time.Microsecond)
		clamped = true
	}
	prevExp := *g.ExpiresAt
	if !targetExp.After(prevExp) {
		if clamped {
			return nil, time.Time{}, false, ErrLinkAtArtifactExpiry
		}
		return nil, time.Time{}, false, ErrCannotShortenLink
	}

	res, err := tx.ExecContext(ctx, s.rebind(`UPDATE artifact_grant
		SET expires_at = ?
		WHERE id = ? AND artifact_id = ? AND subject_kind = ? AND permission = ?
		AND (created_by_ref IS NULL OR created_by_ref NOT IN (?, ?))
		AND expires_at > ?`),
		s.timeArg(targetExp), linkID, artifactID, SubjectLink, GrantRead, SponsorReviewCreator, BoundedReviewCreator, s.timeArg(now))
	if err != nil {
		return nil, time.Time{}, false, fmt.Errorf("artifacts: extend link: %w", err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return nil, time.Time{}, false, fmt.Errorf("artifacts: extend link: %w", err)
	}
	if n != 1 {
		return nil, time.Time{}, false, ErrNotFound
	}

	g.ExpiresAt = &targetExp
	if err := s.insertEvent(ctx, tx, artifactID, EventLinkExtended, actor, now, map[string]any{
		"linkId":            g.ID,
		"previousExpiresAt": prevExp.UTC().Truncate(time.Microsecond).Format(time.RFC3339Nano),
		"expiresAt":         targetExp.Format(time.RFC3339Nano),
	}); err != nil {
		return nil, time.Time{}, false, err
	}
	if err := commit(tx); err != nil {
		return nil, time.Time{}, false, err
	}
	return &g, prevExp, clamped, nil
}

// ReapExpiredLinks implements Store.
func (s *sqlStore) ReapExpiredLinks(ctx context.Context, now time.Time, limit int) (int, error) {
	if limit <= 0 {
		return 0, nil
	}
	res, err := s.db.ExecContext(ctx, s.rebind(`DELETE FROM artifact_grant
		WHERE id IN (
			SELECT id FROM artifact_grant
			WHERE subject_kind = ? AND expires_at IS NOT NULL AND expires_at <= ?
			LIMIT ?
		)`), SubjectLink, s.timeArg(now), limit)
	if err != nil {
		return 0, fmt.Errorf("artifacts: reap expired links: %w", err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return 0, fmt.Errorf("artifacts: reap expired links: %w", err)
	}
	return int(n), nil
}
