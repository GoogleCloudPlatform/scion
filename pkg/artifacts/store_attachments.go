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

// Store queries of the attachment scopes (ptone/scion#4595).

// Authorities of the attachment retirements recorded in artifact_event.
const (
	// AuthorityMessageDeleted: the message the attachment was sent in was
	// deleted or is gone.
	AuthorityMessageDeleted = "message_deleted"
	// AuthorityAttachmentUnsent: the upload was never sent within
	// UploadTTL.
	AuthorityAttachmentUnsent = "attachment_unsent"
)

// messageGoneActor is the actor of the deleted event of an attachment
// whose message is gone.
var messageGoneActor = Actor{Kind: ActorKindSystem, Ref: AuthorityMessageDeleted, Authority: AuthorityMessageDeleted}

// unsentActor is the actor of the deleted event of an upload that was
// never sent.
var unsentActor = Actor{Kind: ActorKindSystem, Ref: AuthorityAttachmentUnsent, Authority: AuthorityAttachmentUnsent}

// notAttachmentScope is the condition, on an artifact column named col,
// that keeps rows of the attachment scopes out. The kinds are constants,
// so they are written into the query rather than bound.
func notAttachmentScope(col string) string {
	return col + ` NOT IN ('` + ScopeKindUpload + `', '` + ScopeKindMessage + `')`
}

// refuseAttachmentTx returns ErrAttachmentNotShareable when artifactID,
// already locked in tx, is a row of an attachment scope. Every store write
// that shares, versions or changes an artifact calls it under the lock, so
// the refusal does not depend on what the caller checked before.
func (s *sqlStore) refuseAttachmentTx(ctx context.Context, tx *sql.Tx, artifactID string) error {
	var kind string
	err := tx.QueryRowContext(ctx, s.rebind(`SELECT scope_kind FROM artifact WHERE id = ?`), artifactID).Scan(&kind)
	if errors.Is(err, sql.ErrNoRows) {
		return ErrNotFound
	}
	if err != nil {
		return fmt.Errorf("artifacts: read scope: %w", err)
	}
	if IsAttachmentScope(kind) {
		return ErrAttachmentNotShareable
	}
	return nil
}

// GetAttachment implements Store.
func (s *sqlStore) GetAttachment(ctx context.Context, id string) (*Artifact, error) {
	if id == "" {
		return nil, ErrNotFound
	}
	// An artifact id wins over a legacy id that happens to equal it, so the
	// lookup never picks between two rows arbitrarily.
	a, err := s.getArtifact(ctx, `id = ? AND scope_kind IN (?, ?)`, id, ScopeKindUpload, ScopeKindMessage)
	if !errors.Is(err, ErrNotFound) {
		return a, err
	}
	return s.getArtifact(ctx, `legacy_attachment_id = ? AND scope_kind IN (?, ?)`, id, ScopeKindUpload, ScopeKindMessage)
}

// BindAttachment implements Store.
func (s *sqlStore) BindAttachment(ctx context.Context, artifactID, ownerKind, ownerRef, messageID, messageProjectID string, now time.Time) error {
	if artifactID == "" || ownerKind == "" || ownerRef == "" || messageID == "" {
		return errors.New("artifacts: BindAttachment needs an artifact, an owner and a message")
	}
	tx, err := txdiag.BeginTx(ctx, s.db, nil)
	if err != nil {
		return fmt.Errorf("artifacts: begin bind: %w", err)
	}
	defer func() { _ = tx.Rollback() }()
	// The lock first: two sends of the same upload decide one at a time.
	if err := s.lockLiveArtifact(ctx, tx, artifactID); err != nil {
		return err
	}
	var kind, ref, oKind, oRef string
	if err := tx.QueryRowContext(ctx, s.rebind(`SELECT scope_kind, scope_ref, owner_kind, owner_ref
		FROM artifact WHERE id = ?`), artifactID).Scan(&kind, &ref, &oKind, &oRef); err != nil {
		return fmt.Errorf("artifacts: read attachment: %w", err)
	}
	sender := PrincipalRef(ownerKind, ownerRef)
	switch {
	case !IsAttachmentScope(kind):
		return ErrNotFound
	case kind != ScopeKindUpload:
		return ErrAttachmentBound
	case ref != sender || oKind != ownerKind || oRef != ownerRef:
		return ErrAttachmentNotOwned
	}
	res, err := tx.ExecContext(ctx, s.rebind(`UPDATE artifact SET scope_kind = ?, scope_ref = ?, message_project_id = ?, updated_at = ?
		WHERE id = ? AND scope_kind = ? AND scope_ref = ? AND deleted_at IS NULL`),
		ScopeKindMessage, messageID, messageProjectID, s.timeArg(now), artifactID, ScopeKindUpload, sender)
	if err != nil {
		return fmt.Errorf("artifacts: bind attachment: %w", err)
	}
	if n, err := res.RowsAffected(); err != nil || n != 1 {
		if err != nil {
			return fmt.Errorf("artifacts: bind attachment: %w", err)
		}
		return ErrAttachmentBound
	}
	return commit(tx)
}

// ListMessageAttachments implements Store.
func (s *sqlStore) ListMessageAttachments(ctx context.Context, messageIDs []string) (map[string][]AttachmentRow, error) {
	out := make(map[string][]AttachmentRow)
	for start := 0; start < len(messageIDs); start += maxMessageRefQueryIDs {
		end := min(start+maxMessageRefQueryIDs, len(messageIDs))
		if err := s.listMessageAttachmentsChunk(ctx, messageIDs[start:end], out); err != nil {
			return nil, err
		}
	}
	return out, nil
}

// listMessageAttachmentsChunk adds the attachments of one chunk of message
// ids to out, in one query.
func (s *sqlStore) listMessageAttachmentsChunk(ctx context.Context, chunk []string, out map[string][]AttachmentRow) error {
	args := []any{ScopeKindMessage, VersionStateReady}
	for _, id := range chunk {
		args = append(args, id)
	}
	placeholders := strings.TrimSuffix(strings.Repeat("?, ", len(chunk)), ", ")
	rows, err := s.db.QueryContext(ctx, s.rebind(`SELECT
		a.id, a.scope_kind, a.scope_ref, a.owner_kind, a.owner_ref, a.title, a.current_seq, a.created_at, a.updated_at,
		a.message_project_id, a.legacy_attachment_id,
		f.version_id, f.path, f.size, f.sha256, f.media_type, f.origin, f.source_url, f.fetch_status, f.fetch_error, f.received
		FROM artifact a
		JOIN artifact_version v ON v.artifact_id = a.id AND v.seq = a.current_seq
		JOIN artifact_file f ON f.version_id = v.id AND f.path = v.entry_path
		WHERE a.scope_kind = ? AND a.deleted_at IS NULL AND v.state = ? AND a.scope_ref IN (`+placeholders+`)
		ORDER BY a.scope_ref, a.created_at, a.id`), args...)
	if err != nil {
		return fmt.Errorf("artifacts: list message attachments: %w", err)
	}
	defer func() { _ = rows.Close() }()
	for rows.Next() {
		var (
			row                              AttachmentRow
			seq                              sql.NullInt64
			created, updated                 dbTime
			digest, src, status, fetchErrMsg sql.NullString
			received                         bool
			messageProject, legacyAttID      sql.NullString
		)
		a, f := &row.Artifact, &row.File
		if err := rows.Scan(&a.ID, &a.ScopeKind, &a.ScopeRef, &a.OwnerKind, &a.OwnerRef, &a.Title, &seq, &created, &updated,
			&messageProject, &legacyAttID,
			&f.VersionID, &f.Path, &f.Size, &digest, &f.MediaType, &f.Origin, &src, &status, &fetchErrMsg, &received); err != nil {
			return fmt.Errorf("artifacts: scan message attachment: %w", err)
		}
		a.CurrentSeq = int(seq.Int64)
		a.CreatedAt, a.UpdatedAt = created.Time, updated.Time
		a.MessageProjectID = nullStringPtr(messageProject)
		a.LegacyAttachmentID = legacyAttID.String
		f.SHA256, f.SourceURL, f.FetchStatus, f.FetchError = digest.String, src.String, status.String, fetchErrMsg.String
		f.Pending = !received
		out[a.ScopeRef] = append(out[a.ScopeRef], row)
	}
	if err := rows.Err(); err != nil {
		return fmt.Errorf("artifacts: list message attachments: %w", err)
	}
	return nil
}

// artifactColumnsAliased is artifactColumns qualified with table alias "a".
const artifactColumnsAliased = `a.id, a.scope_kind, a.scope_ref, a.owner_kind, a.owner_ref, a."key", a.title, a.current_seq, a.expires_at, a.created_at, a.updated_at, a.deleted_at,
		a.orphaned_at, a.message_project_id, a.sponsor_ref, a.former_owner_kind, a.former_owner_ref, a.transferred_at, a.former_key`

// ListArtifactsBySourceAttachments implements Store.
func (s *sqlStore) ListArtifactsBySourceAttachments(ctx context.Context, attIDs []string) (map[string][]*Artifact, error) {
	out := make(map[string][]*Artifact)
	if len(attIDs) == 0 {
		return out, nil
	}
	unique := make([]string, 0, len(attIDs))
	seen := make(map[string]struct{}, len(attIDs))
	for _, id := range attIDs {
		if id == "" {
			continue
		}
		if _, dup := seen[id]; dup {
			continue
		}
		seen[id] = struct{}{}
		unique = append(unique, id)
	}
	for start := 0; start < len(unique); start += maxMessageRefQueryIDs {
		end := min(start+maxMessageRefQueryIDs, len(unique))
		if err := s.listArtifactsBySourceAttachmentsChunk(ctx, unique[start:end], out); err != nil {
			return nil, err
		}
	}
	return out, nil
}

func (s *sqlStore) listArtifactsBySourceAttachmentsChunk(ctx context.Context, chunk []string, out map[string][]*Artifact) error {
	args := make([]any, len(chunk))
	for i, id := range chunk {
		args[i] = id
	}
	placeholders := strings.TrimSuffix(strings.Repeat("?, ", len(chunk)), ", ")
	rows, err := s.db.QueryContext(ctx, s.rebind(`SELECT DISTINCT v.source_attachment_id, `+artifactColumnsAliased+`
		FROM artifact_version v
		JOIN artifact a ON a.id = v.artifact_id
		WHERE v.source_attachment_id IN (`+placeholders+`)
		AND a.deleted_at IS NULL
		AND `+notAttachmentScope("a.scope_kind")+`
		ORDER BY v.source_attachment_id, a.created_at DESC, a.id DESC`), args...)
	if err != nil {
		return fmt.Errorf("artifacts: list artifacts by source attachments: %w", err)
	}
	defer func() { _ = rows.Close() }()
	for rows.Next() {
		var (
			srcAttID                       string
			a                              Artifact
			key                            sql.NullString
			seq                            sql.NullInt64
			expires, created               dbTime
			updated, deletedTime           dbTime
			orphaned, transferred          dbTime
			messageProject                 sql.NullString
			sponsor                        sql.NullString
			formerKind, formerRef, prevKey sql.NullString
		)
		if err := rows.Scan(
			&srcAttID,
			&a.ID, &a.ScopeKind, &a.ScopeRef, &a.OwnerKind, &a.OwnerRef, &key, &a.Title, &seq,
			&expires, &created, &updated, &deletedTime, &orphaned, &messageProject, &sponsor,
			&formerKind, &formerRef, &transferred, &prevKey); err != nil {
			return fmt.Errorf("artifacts: scan source attachment artifact: %w", err)
		}
		a.Key = key.String
		a.CurrentSeq = int(seq.Int64)
		a.ExpiresAt = expires.ptr()
		a.CreatedAt = created.Time
		a.UpdatedAt = updated.Time
		a.DeletedAt = deletedTime.ptr()
		a.OrphanedAt = orphaned.ptr()
		a.MessageProjectID = nullStringPtr(messageProject)
		a.SponsorRef = sponsor.String
		a.FormerOwnerKind = formerKind.String
		a.FormerOwnerRef = formerRef.String
		a.TransferredAt = transferred.ptr()
		a.FormerKey = prevKey.String
		aCopy := a
		out[srcAttID] = append(out[srcAttID], &aCopy)
	}
	if err := rows.Err(); err != nil {
		return fmt.Errorf("artifacts: list artifacts by source attachments: %w", err)
	}
	return nil
}

// RetireScope implements Store.
func (s *sqlStore) RetireScope(ctx context.Context, kind, ref string, actor *Actor, limit int) (int, error) {
	if kind == "" || ref == "" || limit <= 0 {
		return 0, errors.New("artifacts: RetireScope needs a scope and a positive limit")
	}
	if !actor.valid() {
		return 0, errNoActor
	}
	ids, err := s.liveIDs(ctx, `scope_kind = ? AND scope_ref = ?`, `id`, limit, kind, ref)
	if err != nil {
		return 0, err
	}
	return s.deleteEach(ctx, ids, DeleteOptions{Actor: actor, ScopeKind: kind, ScopeRef: ref})
}

// RetireStaleUploads implements Store.
func (s *sqlStore) RetireStaleUploads(ctx context.Context, cutoff time.Time, limit int) (int, error) {
	if limit <= 0 {
		return 0, nil
	}
	ids, err := s.liveIDs(ctx, `scope_kind = ? AND created_at < ?`, `created_at, id`, limit, ScopeKindUpload, s.timeArg(cutoff))
	if err != nil {
		return 0, err
	}
	// ScopeKind is checked again at the delete, so an upload sent since it
	// was found is left alone.
	return s.deleteEach(ctx, ids, DeleteOptions{Actor: &unsentActor, ScopeKind: ScopeKindUpload})
}

// liveIDs returns the ids of up to limit live artifacts matching where, in
// the given order.
func (s *sqlStore) liveIDs(ctx context.Context, where, order string, limit int, args ...any) ([]string, error) {
	rows, err := s.db.QueryContext(ctx, s.rebind(`SELECT id FROM artifact
		WHERE deleted_at IS NULL AND `+where+` ORDER BY `+order+` LIMIT `+strconv.Itoa(limit)), args...)
	if err != nil {
		return nil, fmt.Errorf("artifacts: find artifacts: %w", err)
	}
	defer func() { _ = rows.Close() }()
	var ids []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, fmt.Errorf("artifacts: scan artifact: %w", err)
		}
		ids = append(ids, id)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("artifacts: find artifacts: %w", err)
	}
	return ids, nil
}

// deleteEach deletes each of ids through DeleteArtifact with opts, skipping
// those that no longer match, and returns how many it deleted.
func (s *sqlStore) deleteEach(ctx context.Context, ids []string, opts DeleteOptions) (int, error) {
	n := 0
	for _, id := range ids {
		_, err := s.DeleteArtifact(ctx, id, opts)
		switch {
		case errors.Is(err, ErrNotFound):
			// Deleted or moved meanwhile.
		case err != nil:
			return n, err
		default:
			n++
		}
	}
	return n, nil
}

// ListLiveScopeRefs implements Store.
func (s *sqlStore) ListLiveScopeRefs(ctx context.Context, kind, after string, limit int) ([]string, error) {
	if kind == "" || limit <= 0 {
		return nil, errors.New("artifacts: ListLiveScopeRefs needs a kind and a positive limit")
	}
	rows, err := s.db.QueryContext(ctx, s.rebind(`SELECT DISTINCT scope_ref FROM artifact
		WHERE scope_kind = ? AND deleted_at IS NULL AND scope_ref > ?
		ORDER BY scope_ref LIMIT `+strconv.Itoa(limit)), kind, after)
	if err != nil {
		return nil, fmt.Errorf("artifacts: list scope refs: %w", err)
	}
	defer func() { _ = rows.Close() }()
	var out []string
	for rows.Next() {
		var ref string
		if err := rows.Scan(&ref); err != nil {
			return nil, fmt.Errorf("artifacts: scan scope ref: %w", err)
		}
		out = append(out, ref)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("artifacts: list scope refs: %w", err)
	}
	return out, nil
}

// nullStringPtr returns a pointer to the value of v, or nil when v is
// NULL. An empty string is a value, so it gives a pointer to "".
func nullStringPtr(v sql.NullString) *string {
	if !v.Valid {
		return nil
	}
	s := v.String
	return &s
}

// redemptionInsertHook, when a test in this package sets it, runs
// immediately before the nonce insert, so a test can hold one redeemer there
// while another records the same nonce. It is nil in production: nothing
// outside this package's tests sets it.
var redemptionInsertHook func(ctx context.Context)

// RecordDeliveryRedemption implements Store.
func (s *sqlStore) RecordDeliveryRedemption(ctx context.Context, nonce string, at time.Time) (bool, error) {
	if nonce == "" {
		return false, errors.New("artifacts: RecordDeliveryRedemption needs a nonce")
	}
	if hook := redemptionInsertHook; hook != nil {
		hook(ctx)
	}
	res, err := s.db.ExecContext(ctx, s.rebind(`INSERT INTO artifact_delivery_redemption (nonce, redeemed_at)
		VALUES (?, ?) ON CONFLICT (nonce) DO NOTHING`), nonce, s.timeArg(at))
	if err != nil {
		return false, fmt.Errorf("artifacts: record delivery redemption: %w", err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return false, fmt.Errorf("artifacts: record delivery redemption: %w", err)
	}
	return n == 1, nil
}

// SweepDeliveryRedemptions implements Store.
func (s *sqlStore) SweepDeliveryRedemptions(ctx context.Context, before time.Time) (int, error) {
	res, err := s.db.ExecContext(ctx, s.rebind(`DELETE FROM artifact_delivery_redemption WHERE redeemed_at < ?`), s.timeArg(before))
	if err != nil {
		return 0, fmt.Errorf("artifacts: sweep delivery redemptions: %w", err)
	}
	n, err := res.RowsAffected()
	return int(n), err
}

// HasBackfilledAttachment implements Store.
func (s *sqlStore) HasBackfilledAttachment(ctx context.Context, artifactID string) (bool, error) {
	if artifactID == "" {
		return false, nil
	}
	var one int
	err := s.db.QueryRowContext(ctx, s.rebind(`SELECT 1 FROM artifact WHERE id = ? LIMIT 1`), artifactID).Scan(&one)
	if err == nil {
		return true, nil
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return false, fmt.Errorf("artifacts: check backfilled artifact id: %w", err)
	}
	return false, nil
}

func (s *sqlStore) hasLegacyAttachmentID(ctx context.Context, legacyAttachmentID string) (bool, error) {
	if legacyAttachmentID == "" {
		return false, nil
	}
	var one int
	err := s.db.QueryRowContext(ctx, s.rebind(`SELECT 1 FROM artifact WHERE legacy_attachment_id = ? LIMIT 1`), legacyAttachmentID).Scan(&one)
	if err == nil {
		return true, nil
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return false, fmt.Errorf("artifacts: check backfilled legacy attachment id: %w", err)
	}
	return false, nil
}

// BackfillMessageAttachment implements Store.
func (s *sqlStore) BackfillMessageAttachment(ctx context.Context, a *Artifact, v *Version, f File) (bool, error) {
	if a == nil || v == nil {
		return false, errors.New("artifacts: backfill needs an artifact and a version")
	}
	if a.ScopeKind != ScopeKindMessage || a.ScopeRef == "" {
		return false, errors.New("artifacts: backfill requires a message-scoped artifact")
	}
	if v.ArtifactID != a.ID || v.State != VersionStateReady {
		return false, errors.New("artifacts: backfill requires a ready version belonging to the artifact")
	}
	if exists, err := s.HasBackfilledAttachment(ctx, a.ID); err != nil {
		return false, err
	} else if exists {
		return false, nil
	}

	legacyCol := a.LegacyAttachmentID
	if legacyCol != "" {
		taken, err := s.hasLegacyAttachmentID(ctx, legacyCol)
		if err != nil {
			return false, err
		}
		if taken {
			legacyCol = ""
		}
	}

	insertOnce := func(legacy string) (bool, error) {
		tx, err := txdiag.BeginTx(ctx, s.db, nil)
		if err != nil {
			return false, fmt.Errorf("artifacts: begin backfill: %w", err)
		}
		defer func() { _ = tx.Rollback() }()

		var msgProj any
		if a.MessageProjectID != nil {
			msgProj = *a.MessageProjectID
		}
		if _, err := tx.ExecContext(ctx, s.rebind(`INSERT INTO artifact
			(id, scope_kind, scope_ref, owner_kind, owner_ref, "key", title, current_seq, expires_at, expiry_source, created_at, updated_at, message_project_id, legacy_attachment_id)
			VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`),
			a.ID, a.ScopeKind, a.ScopeRef, a.OwnerKind, a.OwnerRef, nullString(a.Key), a.Title, nullInt(v.Seq),
			s.nullTimeArg(a.ExpiresAt), nil, s.timeArg(a.CreatedAt), s.timeArg(a.UpdatedAt),
			msgProj, nullString(legacy)); err != nil {
			_ = tx.Rollback()
			return false, err
		}
		if err := s.insertVersion(ctx, tx, v, []File{f}); err != nil {
			return false, err
		}
		if err := commit(tx); err != nil {
			return false, err
		}
		return true, nil
	}

	created, err := insertOnce(legacyCol)
	if err != nil {
		// Concurrent backfill retry hitting PRIMARY KEY: treat as idempotent already-present.
		if exists, checkErr := s.HasBackfilledAttachment(ctx, a.ID); checkErr == nil && exists {
			return false, nil
		}
		// Concurrent backfill retry hitting idx_artifact_legacy_attachment: another row
		// claimed legacy_attachment_id, so retry inserting this artifact with NULL.
		if legacyCol != "" {
			if taken, checkErr := s.hasLegacyAttachmentID(ctx, legacyCol); checkErr == nil && taken {
				legacyCol = ""
				created, err = insertOnce("")
				if err != nil {
					if exists, checkErr := s.HasBackfilledAttachment(ctx, a.ID); checkErr == nil && exists {
						return false, nil
					}
					return false, fmt.Errorf("artifacts: insert backfilled artifact: %w", err)
				}
			}
		}
		if err != nil {
			return false, fmt.Errorf("artifacts: insert backfilled artifact: %w", err)
		}
	}
	a.LegacyAttachmentID = legacyCol
	a.CurrentSeq = v.Seq
	return created, nil
}
