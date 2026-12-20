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
	"strconv"
	"strings"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/observability/txdiag"
)

// lockLiveArtifact takes the artifact row's lock (Postgres) or the write
// lock (SQLite) inside tx with a no-op write, and reports ErrNotFound when
// the artifact is absent or deleted.
func (s *sqlStore) lockLiveArtifact(ctx context.Context, tx *sql.Tx, artifactID string) error {
	res, err := tx.ExecContext(ctx, s.rebind(`UPDATE artifact SET id = id WHERE id = ? AND deleted_at IS NULL`), artifactID)
	if err != nil {
		return fmt.Errorf("artifacts: lock artifact: %w", err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return fmt.Errorf("artifacts: lock artifact: %w", err)
	}
	if n != 1 {
		return ErrNotFound
	}
	return nil
}

// PutGrant implements Store.
func (s *sqlStore) PutGrant(ctx context.Context, g *Grant, maxGrants int, crossScope bool, actor *Actor) (GrantPut, error) {
	res, err := s.PutGrantNotify(ctx, g, maxGrants, crossScope, actor, false)
	return res.Put, err
}

// PutGrantNotify implements Store.
func (s *sqlStore) PutGrantNotify(ctx context.Context, g *Grant, maxGrants int, crossScope bool, actor *Actor, notify bool) (GrantPutResult, error) {
	put, notified, err := s.putGrant(ctx, g, maxGrants, crossScope, actor, notify)
	return GrantPutResult{Put: put, Notified: notified}, err
}

// validGrantPermission reports whether p is a permission a principal or
// scope grant may carry.
func validGrantPermission(p string) bool {
	switch p {
	case GrantRead, GrantReview, GrantWrite, GrantAdmin:
		return true
	}
	return false
}

// grantRank orders the permissions a principal grant may carry: read 1 <
// review 2 < write 3 < admin 4, and 0 for anything else. A grant raises
// its subject's level when its rank is higher than the one it replaces.
func grantRank(p string) int {
	switch p {
	case GrantRead:
		return 1
	case GrantReview:
		return 2
	case GrantWrite:
		return 3
	case GrantAdmin:
		return 4
	}
	return 0
}

// reviewSubjectOK reports whether a grant of permission p may name the
// subject (kind, ref): a review grant names a user principal only.
func reviewSubjectOK(p, kind, ref string) bool {
	return p != GrantReview || (kind == SubjectPrincipal && strings.HasPrefix(ref, PrincipalKindUser+":"))
}

// putGrant is PutGrant and PutGrantNotify. Moving a subject between read,
// review, write and admin, either way, is an ordinary level change
// (ptone/scion#5145). notified is true when notify holds and the write raised the
// subject's level (grantRank; a created grant counts as a raise), decided
// under the artifact's lock; the event's detail then records
// "notified": true.
func (s *sqlStore) putGrant(ctx context.Context, g *Grant, maxGrants int, crossScope bool, actor *Actor, notify bool) (GrantPut, bool, error) {
	if g == nil || (g.SubjectKind != SubjectPrincipal && g.SubjectKind != SubjectScope) || g.SubjectRef == "" ||
		!validGrantPermission(g.Permission) || !reviewSubjectOK(g.Permission, g.SubjectKind, g.SubjectRef) {
		return GrantPutUnchanged, false, errors.New("artifacts: PutGrant needs a principal or scope grant with a permission (review: a user principal only)")
	}
	if !actor.valid() {
		return GrantPutUnchanged, false, errNoActor
	}
	if g.CreatedByRef == SponsorReviewCreator || actor.Authority == AuthoritySponsorReview {
		return GrantPutUnchanged, false, errSponsorReviewReserved
	}
	if g.CreatedByRef == BoundedReviewCreator {
		return GrantPutUnchanged, false, errBoundedReviewReserved
	}
	if stewardActor(actor) && g.Permission == GrantAdmin {
		return GrantPutUnchanged, false, ErrStewardActionNotAllowed
	}
	tx, err := txdiag.BeginTx(ctx, s.db, nil)
	if err != nil {
		return GrantPutUnchanged, false, fmt.Errorf("artifacts: begin grant: %w", err)
	}
	defer func() { _ = tx.Rollback() }()
	if err := s.lockLiveArtifact(ctx, tx, g.ArtifactID); err != nil {
		return GrantPutUnchanged, false, err
	}
	if err := s.refuseAttachmentTx(ctx, tx, g.ArtifactID); err != nil {
		return GrantPutUnchanged, false, err
	}
	put, notified, err := s.putGrantTx(ctx, tx, g, maxGrants, crossScope, actor, notify, time.Now(), false, false, 0)
	if err != nil {
		return GrantPutUnchanged, false, err
	}
	if err := tx.Commit(); err != nil {
		return GrantPutUnchanged, false, fmt.Errorf("artifacts: commit grant: %w", err)
	}
	return put, notified, nil
}

// putGrantTx applies a principal or scope grant inside an open transaction
// that already holds lockLiveArtifact and has passed refuseAttachmentTx.
// When fromReviewRequest is true, a same-level write over a role-gated or
// expired grant rewrites it into an effective grant (clearing expired
// expires_at and replacing created_by_ref). When allowBounded is true, g must
// be a bounded review grant (CreatedByRef == BoundedReviewCreator) and
// maxBoundedGrants caps the number of bounded grants per artifact.
func (s *sqlStore) putGrantTx(ctx context.Context, tx *sql.Tx, g *Grant, maxGrants int, crossScope bool, actor *Actor, notify bool, at time.Time, fromReviewRequest, allowBounded bool, maxBoundedGrants int) (GrantPut, bool, error) {
	if g == nil || (g.SubjectKind != SubjectPrincipal && g.SubjectKind != SubjectScope) || g.SubjectRef == "" ||
		!validGrantPermission(g.Permission) || !reviewSubjectOK(g.Permission, g.SubjectKind, g.SubjectRef) {
		return GrantPutUnchanged, false, errors.New("artifacts: PutGrant needs a principal or scope grant with a permission (review: a user principal only)")
	}
	if !actor.valid() {
		return GrantPutUnchanged, false, errNoActor
	}
	// Only a user is ever told.
	notify = notify && g.SubjectKind == SubjectPrincipal && strings.HasPrefix(g.SubjectRef, PrincipalKindUser+":")
	// The automatic sponsor form is reserved to the creation path (ptone/scion#7134).
	if g.CreatedByRef == SponsorReviewCreator || actor.Authority == AuthoritySponsorReview {
		return GrantPutUnchanged, false, errSponsorReviewReserved
	}
	if allowBounded {
		if g.CreatedByRef != BoundedReviewCreator || g.SubjectKind != SubjectPrincipal ||
			g.Permission != GrantReview || g.ExpiresAt != nil {
			return GrantPutUnchanged, false, errBoundedReviewReserved
		}
	} else if g.CreatedByRef == BoundedReviewCreator {
		return GrantPutUnchanged, false, errBoundedReviewReserved
	}
	if stewardActor(actor) && g.Permission == GrantAdmin {
		return GrantPutUnchanged, false, ErrStewardActionNotAllowed
	}
	if err := s.checkExpect(ctx, tx, g.ArtifactID, actor); err != nil {
		return GrantPutUnchanged, false, err
	}
	if g.SubjectKind == SubjectScope {
		var home string
		if err := tx.QueryRowContext(ctx, s.rebind(`SELECT scope_ref FROM artifact WHERE id = ?`), g.ArtifactID).Scan(&home); err != nil {
			return GrantPutUnchanged, false, fmt.Errorf("artifacts: read home: %w", err)
		}
		switch {
		case g.SubjectRef == home && g.Permission == GrantAdmin:
			return GrantPutUnchanged, false, ErrHomeGrantAdmin
		case g.SubjectRef != home && !crossScope:
			return GrantPutUnchanged, false, ErrCrossScopeDisabled
		}
	}
	var (
		id       string
		perm     string
		by       sql.NullString
		created  dbTime
		expires  dbTime
		notified bool
	)
	err := tx.QueryRowContext(ctx, s.rebind(`SELECT id, permission, created_by_ref, created_at, expires_at FROM artifact_grant
		WHERE artifact_id = ? AND subject_kind = ? AND subject_ref = ?`), g.ArtifactID, g.SubjectKind, g.SubjectRef).Scan(&id, &perm, &by, &created, &expires)
	switch {
	case err == nil:
		existingExpired := expires.Valid && !at.Before(expires.Time)
		wasRoleGated := isRoleGatedCreator(by.String)
		var (
			needUpdate bool
			newBy      = by
			newExpires = expires.ptr()
		)
		if allowBounded {
			if !existingExpired {
				if wasRoleGated && perm == GrantReview {
					g.ID, g.CreatedAt = id, created.Time
					return GrantPutUnchanged, false, nil
				}
				// Never overwrite an unexpired ordinary grant with a bounded
				// grant or report bounded while the reviewer still cannot review.
				return GrantPutUnchanged, false, ErrBoundedGrantConflict
			}
			// Rewriting an expired grant into a live bounded review grant
			// counts against the per-artifact bounded grant cap if it was not
			// already counted as bounded.
			if maxBoundedGrants > 0 && by.String != BoundedReviewCreator {
				var boundedCount int
				if err := tx.QueryRowContext(ctx, s.rebind(`SELECT COUNT(*) FROM artifact_grant
					WHERE artifact_id = ? AND subject_kind = ? AND created_by_ref = ?`),
					g.ArtifactID, SubjectPrincipal, BoundedReviewCreator).Scan(&boundedCount); err != nil {
					return GrantPutUnchanged, false, fmt.Errorf("artifacts: count bounded grants: %w", err)
				}
				if boundedCount >= maxBoundedGrants {
					return GrantPutUnchanged, false, ErrTooManyGrants
				}
			}
			needUpdate = true
			newBy = sql.NullString{String: BoundedReviewCreator, Valid: true}
			newExpires = nil
		} else {
			needUpdate = perm != g.Permission || by.String == BoundedReviewCreator || (fromReviewRequest && (wasRoleGated || existingExpired))
			if needUpdate {
				// A level change by a person, a same-level human write over a
				// bounded grant, or a review-request raise over a role-gated
				// grant ends the role-gated form (ptone/scion#7134,
				// ptone/scion#5548): its creator becomes that person, so it no
				// longer depends on a role in the home project.
				if wasRoleGated {
					newBy = sql.NullString{String: PrincipalRef(actor.Kind, actor.Ref), Valid: true}
				}
				if fromReviewRequest && existingExpired {
					newExpires = nil
				}
			}
		}
		if needUpdate {
			if _, err := tx.ExecContext(ctx, s.rebind(`UPDATE artifact_grant SET permission = ?, created_by_ref = ?, expires_at = ? WHERE id = ?`),
				g.Permission, newBy, s.nullTimeArg(newExpires), id); err != nil {
				return GrantPutUnchanged, false, fmt.Errorf("artifacts: update grant: %w", err)
			}
			detail := map[string]any{
				"grantId": id, "subjectKind": g.SubjectKind, "subjectRef": g.SubjectRef,
				"oldPermission": perm, "newPermission": g.Permission,
			}
			// Only a raise is announced (Ask for review): a lowering or a
			// level change to the same rank is not.
			notified = notify && grantRank(g.Permission) > grantRank(perm)
			if notified {
				detail["notified"] = true
			}
			if err := s.insertEvent(ctx, tx, g.ArtifactID, EventGrantChanged, actor, at, detail); err != nil {
				return GrantPutUnchanged, false, err
			}
		}
		g.ID, g.CreatedAt = id, created.Time
		if needUpdate {
			return GrantPutChanged, notified, nil
		}
		return GrantPutUnchanged, false, nil
	case !errors.Is(err, sql.ErrNoRows):
		return GrantPutUnchanged, false, fmt.Errorf("artifacts: find grant: %w", err)
	}
	if allowBounded && maxBoundedGrants > 0 {
		var boundedCount int
		if err := tx.QueryRowContext(ctx, s.rebind(`SELECT COUNT(*) FROM artifact_grant
			WHERE artifact_id = ? AND subject_kind = ? AND created_by_ref = ?`),
			g.ArtifactID, SubjectPrincipal, BoundedReviewCreator).Scan(&boundedCount); err != nil {
			return GrantPutUnchanged, false, fmt.Errorf("artifacts: count bounded grants: %w", err)
		}
		if boundedCount >= maxBoundedGrants {
			return GrantPutUnchanged, false, ErrTooManyGrants
		}
	}
	var n int
	if err := tx.QueryRowContext(ctx, s.rebind(`SELECT COUNT(*) FROM artifact_grant
		WHERE artifact_id = ? AND subject_kind IN (?, ?)`), g.ArtifactID, SubjectPrincipal, SubjectScope).Scan(&n); err != nil {
		return GrantPutUnchanged, false, fmt.Errorf("artifacts: count grants: %w", err)
	}
	if n >= maxGrants {
		return GrantPutUnchanged, false, ErrTooManyGrants
	}
	if err := s.insertGrant(ctx, tx, g); err != nil {
		return GrantPutUnchanged, false, err
	}
	detail := map[string]any{
		"grantId": g.ID, "subjectKind": g.SubjectKind, "subjectRef": g.SubjectRef, "permission": g.Permission,
	}
	// A created grant is a raise.
	if notify {
		detail["notified"] = true
	}
	if err := s.insertEvent(ctx, tx, g.ArtifactID, EventGrantCreated, actor, at, detail); err != nil {
		return GrantPutUnchanged, false, err
	}
	return GrantPutCreated, notify, nil
}

// errSponsorReviewReserved refuses a grant write, other than the creation of
// an artifact, that carries the automatic review grant's creator or
// authority.
var errSponsorReviewReserved = errors.New("artifacts: the automatic review grant is written only when an artifact is created")

// errBoundedReviewReserved refuses a grant write, other than an agent review
// request's bounded path, that carries the bounded review grant's creator.
var errBoundedReviewReserved = errors.New("artifacts: a bounded review grant is written only by an agent review request")

func (s *sqlStore) insertGrant(ctx context.Context, tx *sql.Tx, g *Grant) error {
	if _, err := tx.ExecContext(ctx, s.rebind(`INSERT INTO artifact_grant
		(id, artifact_id, subject_kind, subject_ref, permission, expires_at, created_by_ref, created_at)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?)`),
		g.ID, g.ArtifactID, g.SubjectKind, g.SubjectRef, g.Permission, s.nullTimeArg(g.ExpiresAt),
		nullString(g.CreatedByRef), s.timeArg(g.CreatedAt)); err != nil {
		return fmt.Errorf("artifacts: insert grant: %w", err)
	}
	return nil
}

// DeleteGrant implements Store.
func (s *sqlStore) DeleteGrant(ctx context.Context, artifactID, grantID string, actor *Actor) error {
	if !actor.valid() {
		return errNoActor
	}
	tx, err := txdiag.BeginTx(ctx, s.db, nil)
	if err != nil {
		return fmt.Errorf("artifacts: begin delete grant: %w", err)
	}
	defer func() { _ = tx.Rollback() }()
	if err := s.lockLiveArtifact(ctx, tx, artifactID); err != nil {
		return err
	}
	if err := s.checkExpect(ctx, tx, artifactID, actor); err != nil {
		return err
	}
	var home int
	if err := tx.QueryRowContext(ctx, s.rebind(`SELECT COUNT(*) FROM artifact_grant g JOIN artifact a ON a.id = g.artifact_id
		WHERE g.id = ? AND g.artifact_id = ? AND g.subject_kind = ? AND g.subject_ref = a.scope_ref`),
		grantID, artifactID, SubjectScope).Scan(&home); err != nil {
		return fmt.Errorf("artifacts: check home grant: %w", err)
	}
	if home > 0 {
		return ErrConflict
	}
	var subjectKind, subjectRef, perm string
	err = tx.QueryRowContext(ctx, s.rebind(`SELECT subject_kind, subject_ref, permission FROM artifact_grant
		WHERE id = ? AND artifact_id = ? AND subject_kind IN (?, ?)`), grantID, artifactID, SubjectPrincipal, SubjectScope).Scan(&subjectKind, &subjectRef, &perm)
	if errors.Is(err, sql.ErrNoRows) {
		return ErrNotFound
	}
	if err != nil {
		return fmt.Errorf("artifacts: find grant: %w", err)
	}
	res, err := tx.ExecContext(ctx, s.rebind(`DELETE FROM artifact_grant
		WHERE id = ? AND artifact_id = ? AND subject_kind IN (?, ?)`), grantID, artifactID, SubjectPrincipal, SubjectScope)
	if err != nil {
		return fmt.Errorf("artifacts: delete grant: %w", err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return fmt.Errorf("artifacts: delete grant: %w", err)
	}
	if n == 0 {
		return ErrNotFound
	}
	if err := s.insertEvent(ctx, tx, artifactID, EventGrantRemoved, actor, time.Now(), map[string]any{
		"grantId": grantID, "subjectKind": subjectKind, "subjectRef": subjectRef, "permission": perm,
	}); err != nil {
		return err
	}
	return commit(tx)
}

// SetExpiry implements Store.
func (s *sqlStore) SetExpiry(ctx context.Context, artifactID string, expiresAt *time.Time, actor *Actor) (*Artifact, error) {
	return s.UpdateArtifact(ctx, artifactID, ArtifactUpdate{SetExpiry: true, ExpiresAt: expiresAt, Actor: actor})
}

// UpdateArtifact implements Store.
func (s *sqlStore) UpdateArtifact(ctx context.Context, artifactID string, u ArtifactUpdate) (*Artifact, error) {
	if g := u.HomeGrant; g != nil && (g.SubjectKind != SubjectScope || g.SubjectRef == "" ||
		g.Permission != GrantRead || g.ArtifactID != artifactID || u.MaxGrants <= 0) {
		return nil, errors.New("artifacts: a move needs the new home scope's read grant and a grant cap")
	}
	if (u.HomeGrant != nil || u.SetExpiry) && !u.Actor.valid() {
		return nil, errNoActor
	}
	if u.HomeGrant != nil && stewardActor(u.Actor) {
		return nil, ErrStewardActionNotAllowed
	}
	now := time.Now()
	tx, err := txdiag.BeginTx(ctx, s.db, nil)
	if err != nil {
		return nil, fmt.Errorf("artifacts: begin update: %w", err)
	}
	defer func() { _ = tx.Rollback() }()
	if err := s.lockLiveArtifact(ctx, tx, artifactID); err != nil {
		return nil, err
	}
	if err := s.refuseAttachmentTx(ctx, tx, artifactID); err != nil {
		return nil, err
	}
	if err := s.checkExpect(ctx, tx, artifactID, u.Actor); err != nil {
		return nil, err
	}
	if u.HomeGrant != nil {
		if err := s.moveArtifact(ctx, tx, artifactID, u.HomeGrant, u.MaxGrants, u.Actor, now); err != nil {
			return nil, err
		}
	}
	if u.SetExpiry {
		if err := s.applyExpiryTx(ctx, tx, artifactID, u.ExpiresAt, u.Actor, now); err != nil {
			return nil, err
		}
	}
	if err := tx.Commit(); err != nil {
		return nil, fmt.Errorf("artifacts: commit update: %w", err)
	}
	return s.GetArtifact(ctx, artifactID)
}

// applyExpiryTx updates expires_at and expiry_source on a locked artifact and
// records the matching expiry_set or expiry_cleared event inside tx.
func (s *sqlStore) applyExpiryTx(ctx context.Context, tx *sql.Tx, artifactID string, expiresAt *time.Time, actor *Actor, now time.Time) error {
	var old dbTime
	if err := tx.QueryRowContext(ctx, s.rebind(`SELECT expires_at FROM artifact WHERE id = ?`), artifactID).Scan(&old); err != nil {
		return fmt.Errorf("artifacts: read expiry: %w", err)
	}
	if _, err := tx.ExecContext(ctx, s.rebind(`UPDATE artifact SET expires_at = ?, expiry_source = ? WHERE id = ?`),
		s.nullTimeArg(expiresAt), expirySourceFor(expiresAt), artifactID); err != nil {
		return fmt.Errorf("artifacts: set expiry: %w", err)
	}
	action, detail := EventExpiryCleared, map[string]any{}
	if old.Valid {
		detail["oldExpiresAt"] = old.Time.UTC().Format(time.RFC3339Nano)
	}
	if expiresAt != nil {
		action = EventExpirySet
		detail["newExpiresAt"] = expiresAt.UTC().Truncate(time.Microsecond).Format(time.RFC3339Nano)
	}
	return s.insertEvent(ctx, tx, artifactID, action, actor, now, detail)
}

// moveArtifact moves a locked artifact to homeGrant's scope inside tx.
//
// It records a moved event by actor with the old and new home scope and
// the id of the old home's scope grant it dropped ("" when there was
// none): a move takes access away from the old home's members, and the
// event table audits every change of access.
func (s *sqlStore) moveArtifact(ctx context.Context, tx *sql.Tx, artifactID string, homeGrant *Grant, maxGrants int, actor *Actor, now time.Time) error {
	var old string
	if err := tx.QueryRowContext(ctx, s.rebind(`SELECT scope_ref FROM artifact WHERE id = ?`), artifactID).Scan(&old); err != nil {
		return fmt.Errorf("artifacts: read home: %w", err)
	}
	scope := homeGrant.SubjectRef
	if scope == old {
		return nil
	}
	// The key stays unique per owner and scope among live artifacts.
	var clash int
	if err := tx.QueryRowContext(ctx, s.rebind(`SELECT COUNT(*) FROM artifact a JOIN artifact b
		ON b.owner_kind = a.owner_kind AND b.owner_ref = a.owner_ref AND b."key" = a."key"
		WHERE a.id = ? AND a."key" IS NOT NULL AND b.id <> a.id AND b.deleted_at IS NULL
		AND b.scope_kind = a.scope_kind AND b.scope_ref = ?`), artifactID, scope).Scan(&clash); err != nil {
		return fmt.Errorf("artifacts: check key: %w", err)
	}
	if clash > 0 {
		return ErrConflict
	}
	if _, err := tx.ExecContext(ctx, s.rebind(`UPDATE artifact SET scope_ref = ? WHERE id = ?`), scope, artifactID); err != nil {
		return fmt.Errorf("artifacts: move: %w", err)
	}
	if err := s.invalidateArtifactAppsTx(ctx, tx, artifactID, now); err != nil {
		return err
	}
	// The old home loses its grant: a move is not a share.
	var dropped string
	err := tx.QueryRowContext(ctx, s.rebind(`SELECT id FROM artifact_grant
		WHERE artifact_id = ? AND subject_kind = ? AND subject_ref = ?`), artifactID, SubjectScope, old).Scan(&dropped)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return fmt.Errorf("artifacts: find old home grant: %w", err)
	}
	if _, err := tx.ExecContext(ctx, s.rebind(`DELETE FROM artifact_grant
		WHERE artifact_id = ? AND subject_kind = ? AND subject_ref = ?`), artifactID, SubjectScope, old); err != nil {
		return fmt.Errorf("artifacts: drop old home grant: %w", err)
	}
	if err := s.insertEvent(ctx, tx, artifactID, EventMoved, actor, now,
		map[string]any{"fromScope": old, "toScope": scope, "droppedGrantId": dropped}); err != nil {
		return err
	}
	var have, haveAdmin, total int
	if err := tx.QueryRowContext(ctx, s.rebind(`SELECT
		COALESCE(SUM(CASE WHEN subject_kind = ? AND subject_ref = ? THEN 1 ELSE 0 END), 0),
		COALESCE(SUM(CASE WHEN subject_kind = ? AND subject_ref = ? AND permission = ? THEN 1 ELSE 0 END), 0), COUNT(*)
		FROM artifact_grant WHERE artifact_id = ? AND subject_kind IN (?, ?)`),
		SubjectScope, scope, SubjectScope, scope, GrantAdmin, artifactID, SubjectPrincipal, SubjectScope).Scan(&have, &haveAdmin, &total); err != nil {
		return fmt.Errorf("artifacts: count grants: %w", err)
	}
	if haveAdmin > 0 {
		// The home project's grant is read or write only.
		return ErrHomeGrantAdmin
	}
	if have > 0 {
		return nil
	}
	if total >= maxGrants {
		return ErrTooManyGrants
	}
	return s.insertGrant(ctx, tx, homeGrant)
}

// SweepExpired implements Store.
func (s *sqlStore) SweepExpired(ctx context.Context, now time.Time, limit int) ([]SweptArtifact, error) {
	if limit <= 0 {
		return nil, nil
	}
	at := s.timeArg(now)
	rows, err := s.db.QueryContext(ctx, s.rebind(`SELECT id, scope_ref, owner_kind, owner_ref FROM artifact
		WHERE deleted_at IS NULL AND expires_at IS NOT NULL AND expires_at <= ?
		ORDER BY expires_at LIMIT `+strconv.Itoa(limit)), at)
	if err != nil {
		return nil, fmt.Errorf("artifacts: find expired: %w", err)
	}
	var found []SweptArtifact
	for rows.Next() {
		var item SweptArtifact
		if err := rows.Scan(&item.ID, &item.ScopeRef, &item.OwnerKind, &item.OwnerRef); err != nil {
			_ = rows.Close()
			return nil, fmt.Errorf("artifacts: scan expired: %w", err)
		}
		found = append(found, item)
	}
	_ = rows.Close()
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("artifacts: find expired: %w", err)
	}
	var swept []SweptArtifact
	for _, item := range found {
		delRes, err := s.DeleteArtifact(ctx, item.ID, DeleteOptions{Actor: &retentionActor, ExpiredAt: &now, Now: now})
		switch {
		case errors.Is(err, ErrNotFound):
			// Deleted meanwhile, or its expiry moved since it was found.
		case err != nil:
			return swept, err
		default:
			item.DeleteResult = delRes
			swept = append(swept, item)
		}
	}
	return swept, nil
}
