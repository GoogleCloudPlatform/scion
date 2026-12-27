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
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"

	"github.com/GoogleCloudPlatform/scion/pkg/observability/txdiag"
)

// WithReadSnapshot implements Store. On Postgres it runs fn inside a
// REPEATABLE READ READ ONLY transaction so multi-window app discovery reads a
// consistent snapshot. On SQLite it invokes fn directly on s so single-writer
// embedded databases never deadlock when Host authorization queries share the
// same *sql.DB pool.
func (s *sqlStore) WithReadSnapshot(ctx context.Context, fn func(snap Store) error) error {
	if s.tx != nil || s.dialect != dialectPostgres {
		return fn(s)
	}
	tx, err := txdiag.BeginTx(ctx, s.db, &sql.TxOptions{
		Isolation: sql.LevelRepeatableRead,
		ReadOnly:  true,
	})
	if err != nil {
		return fmt.Errorf("artifacts: begin read snapshot: %w", err)
	}
	defer func() { _ = tx.Rollback() }()
	snap := &sqlStore{
		db:      s.db,
		tx:      tx,
		dialect: s.dialect,
	}
	return fn(snap)
}

// appCandidateColumns is the column list every arm of ListAppCandidates selects.
const appCandidateColumns = `a.id, a.scope_kind, a.scope_ref, a.owner_kind, a.owner_ref, a."key", a.title,
		a.current_seq, a.expires_at, a.created_at, a.updated_at, av.enabled_at, av.contract_json`

// ListAppCandidates implements Store.
func (s *sqlStore) ListAppCandidates(ctx context.Context, q AppCandidateQuery) ([]AppCandidate, error) {
	if q.PrincipalKind == "" || q.PrincipalRef == "" {
		return nil, errors.New("artifacts: ListAppCandidates needs a principal")
	}
	if q.Limit <= 0 {
		return nil, errors.New("artifacts: ListAppCandidates needs a positive limit")
	}
	if len(q.ScopeRefs) > maxCandidateScopes {
		return nil, fmt.Errorf("artifacts: ListAppCandidates accepts at most %d scopes", maxCandidateScopes)
	}
	query, args := s.appCandidateQuery(q)
	rows, err := s.queryer().QueryContext(ctx, query, args...)
	if err != nil {
		return nil, fmt.Errorf("artifacts: list app candidates: %w", err)
	}
	defer func() { _ = rows.Close() }()
	var out []AppCandidate
	for rows.Next() {
		var (
			c                                  AppCandidate
			key                                sql.NullString
			seq                                sql.NullInt64
			expires, created, updated, enabled dbTime
			contractJSON                       string
		)
		if err := rows.Scan(&c.ID, &c.ScopeKind, &c.ScopeRef, &c.OwnerKind, &c.OwnerRef, &key, &c.Title,
			&seq, &expires, &created, &updated, &enabled, &contractJSON); err != nil {
			return nil, fmt.Errorf("artifacts: scan app candidate: %w", err)
		}
		c.Key = key.String
		c.CurrentSeq = int(seq.Int64)
		c.ExpiresAt = expires.ptr()
		c.CreatedAt = created.Time
		c.UpdatedAt = updated.Time
		c.EnabledAt = enabled.Time
		c.PreferredPlacement = extractPreferredPlacementFromContractJSON(contractJSON)
		out = append(out, c)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("artifacts: list app candidates: %w", err)
	}
	return out, nil
}

// appCandidateQuery builds ListAppCandidates' SQL, pushing current ready app
// filtering into each candidate arm before its limit without altering ordinary
// ListCandidates behavior.
func (s *sqlStore) appCandidateQuery(q AppCandidateQuery) (string, []any) {
	var (
		b     strings.Builder
		args  []any
		nArms int
	)
	now := s.timeArg(q.Now)
	arm := func(from, where string, whereArgs ...any) {
		nArms++
		if nArms > 1 {
			b.WriteString("\nUNION\n")
		}
		b.WriteString("SELECT * FROM (SELECT DISTINCT " + appCandidateColumns + " FROM " + from +
			"\n\t\tJOIN artifact_version v ON v.artifact_id = a.id AND v.seq = a.current_seq AND v.state = ? AND v.kind = ?" +
			"\n\t\tJOIN artifact_app_versions av ON av.version_id = v.id AND av.artifact_id = a.id AND av.seq = a.current_seq" +
			" AND av.disabled_at IS NULL AND av.project_id = a.scope_ref AND av.owner_agent_id = a.owner_ref" +
			"\n\t\tWHERE " + where)
		args = append(args, VersionStateReady, VersionKindPublish)
		args = append(args, whereArgs...)
		s.writeAppCandidateFilters(&b, &args, q, now)
		b.WriteString(" ORDER BY a.updated_at DESC, a.id DESC LIMIT ?) arm" + strconv.Itoa(nArms))
		args = append(args, q.Limit)
	}

	arm("artifact a", "a.owner_kind = ? AND a.owner_ref = ?", q.PrincipalKind, q.PrincipalRef)

	permSQL, permArgs := readGrantFilter("g")
	grantWhere := " AND (g.expires_at IS NULL OR g.expires_at > ?) AND " + permSQL
	grantArgs := append([]any{now}, permArgs...)
	arm("artifact_grant g JOIN artifact a ON a.id = g.artifact_id",
		"g.subject_kind = ? AND g.subject_ref = ?"+grantWhere,
		append([]any{SubjectPrincipal, PrincipalRef(q.PrincipalKind, q.PrincipalRef)}, grantArgs...)...)

	if len(q.ScopeRefs) > 0 {
		in := strings.TrimSuffix(strings.Repeat("?, ", len(q.ScopeRefs)), ", ")
		scopeArgs := []any{SubjectScope}
		for _, ref := range q.ScopeRefs {
			scopeArgs = append(scopeArgs, ref)
		}
		arm("artifact_grant g JOIN artifact a ON a.id = g.artifact_id",
			"g.subject_kind = ? AND g.subject_ref IN ("+in+")"+grantWhere, append(scopeArgs, grantArgs...)...)
	}

	b.WriteString("\nORDER BY updated_at DESC, id DESC LIMIT ?")
	args = append(args, q.Limit)

	return s.rebind(b.String()), args
}

func (s *sqlStore) writeAppCandidateFilters(b *strings.Builder, args *[]any, q AppCandidateQuery, now any) {
	b.WriteString(" AND " + notAttachmentScope("a.scope_kind"))
	b.WriteString(" AND a.scope_kind = ? AND a.owner_kind = ?")
	*args = append(*args, ScopeKindProject, PrincipalKindAgent)
	b.WriteString(" AND a.deleted_at IS NULL AND a.orphaned_at IS NULL AND (a.expires_at IS NULL OR a.expires_at > ?)")
	*args = append(*args, now)
	if q.HomeScope != "" {
		b.WriteString(" AND a.scope_ref = ?")
		*args = append(*args, q.HomeScope)
	}
	if q.After != nil {
		at := s.timeArg(q.After.UpdatedAt)
		b.WriteString(" AND (a.updated_at < ? OR (a.updated_at = ? AND a.id < ?))")
		*args = append(*args, at, at, q.After.ID)
	}
}

// extractPreferredPlacementFromContractJSON projects only an allowlisted
// preferredPlacement hint from stored contract_json, preserving absence for
// historical rows or unrecognized values without exposing raw contract JSON.
func extractPreferredPlacementFromContractJSON(contractJSON string) string {
	if contractJSON == "" {
		return ""
	}
	var c struct {
		PreferredPlacement string `json:"preferredPlacement"`
	}
	if err := json.Unmarshal([]byte(contractJSON), &c); err != nil {
		return ""
	}
	if !IsValidAppPreferredPlacement(c.PreferredPlacement) {
		return ""
	}
	return c.PreferredPlacement
}
