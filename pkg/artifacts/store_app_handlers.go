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
	"strings"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/observability/txdiag"
)

// migrationArtifactAppHandlers adds the owner-private interactive artifact app
// exec handler registration table and additive exec dispatch tracking column
// (ptone/scion#12474). Purely additive: no DowngradeFloor bump.
const migrationArtifactAppHandlers = "0022_artifact_app_handlers"

const sqliteArtifactAppHandlers = `
CREATE TABLE IF NOT EXISTS artifact_app_handlers (
    artifact_id    TEXT NOT NULL REFERENCES artifact (id),
    action         TEXT NOT NULL,
    owner_agent_id TEXT NOT NULL,
    project_id     TEXT NOT NULL,
    argv_json      TEXT NOT NULL,
    argv_digest    TEXT NOT NULL,
    workdir        TEXT NOT NULL DEFAULT '~',
    timeout_s      INTEGER NOT NULL DEFAULT 30,
    updated_at     TEXT NOT NULL,
    PRIMARY KEY (artifact_id, action)
);

ALTER TABLE artifact_app_requests ADD COLUMN exec_argv_digest TEXT;
`

const postgresArtifactAppHandlers = `
CREATE TABLE IF NOT EXISTS artifact_app_handlers (
    artifact_id    TEXT NOT NULL REFERENCES artifact (id),
    action         TEXT NOT NULL,
    owner_agent_id TEXT NOT NULL,
    project_id     TEXT NOT NULL,
    argv_json      TEXT NOT NULL,
    argv_digest    TEXT NOT NULL,
    workdir        TEXT NOT NULL DEFAULT '~',
    timeout_s      INTEGER NOT NULL DEFAULT 30,
    updated_at     TIMESTAMPTZ NOT NULL,
    PRIMARY KEY (artifact_id, action)
);

ALTER TABLE artifact_app_requests ADD COLUMN IF NOT EXISTS exec_argv_digest TEXT;
`

// Handler registration bounds and defaults (ptone/scion#12474).
const (
	MaxAppHandlersPerArtifact = 32
	DefaultAppHandlerWorkdir  = "~"
	DefaultAppHandlerTimeoutS = 30
	MinAppHandlerTimeoutS     = 1
	MaxAppHandlerTimeoutS     = 60
	AppHandlerWildcardAction  = "*"
)

var (
	// ErrAppHandlerCapExceeded is returned when an artifact already has
	// MaxAppHandlersPerArtifact registered exec handlers.
	ErrAppHandlerCapExceeded = errors.New("app handler cap exceeded")
	// ErrAppUnknownAction is returned when a handler registration targets an
	// action not declared in the current app version's manifest.
	ErrAppUnknownAction = errors.New("action is not declared in current app version")
)

// AppHandler represents an owner-private deterministic exec handler binding in
// artifact_app_handlers. Raw Argv must never be exposed in viewer DTOs, GET
// listing responses, error messages, or audit logs.
type AppHandler struct {
	ArtifactID   string
	Action       string
	OwnerAgentID string
	ProjectID    string
	Argv         []string
	ArgvDigest   string
	Workdir      string
	TimeoutS     int
	UpdatedAt    time.Time
}

// UpsertAppHandlerInput carries pre-validated inputs for UpsertAppHandler.
type UpsertAppHandlerInput struct {
	ArtifactID   string
	Action       string
	OwnerAgentID string
	ProjectID    string
	Argv         []string
	ArgvDigest   string
	Workdir      string
	TimeoutS     int
	Now          time.Time
}

func scanAppHandler(scanner interface{ Scan(...any) error }) (*AppHandler, error) {
	var (
		h         AppHandler
		argvJSON  string
		updatedAt dbTime
	)
	if err := scanner.Scan(
		&h.ArtifactID, &h.Action, &h.OwnerAgentID, &h.ProjectID,
		&argvJSON, &h.ArgvDigest, &h.Workdir, &h.TimeoutS, &updatedAt,
	); err != nil {
		return nil, err
	}
	if err := json.Unmarshal([]byte(argvJSON), &h.Argv); err != nil {
		return nil, fmt.Errorf("artifacts: decode app handler argv: %w", err)
	}
	h.UpdatedAt = updatedAt.Time
	return &h, nil
}

// UpsertAppHandler implements Store. It acquires the artifact write lock,
// verifies ownership and current ready app version, validates action against
// the current manifest (or "*"), enforces the <= 32 handler cap, and upserts
// the handler row atomically.
func (s *sqlStore) UpsertAppHandler(ctx context.Context, in UpsertAppHandlerInput) (*AppHandler, error) {
	now := in.Now
	if now.IsZero() {
		now = time.Now()
	}
	now = now.UTC().Truncate(time.Microsecond)

	argvBytes, err := json.Marshal(in.Argv)
	if err != nil {
		return nil, fmt.Errorf("artifacts: encode app handler argv: %w", err)
	}

	tx, err := txdiag.BeginTx(ctx, s.db, nil)
	if err != nil {
		return nil, fmt.Errorf("artifacts: begin upsert app handler: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	// Lock artifact row first (same lock order as FinalizeVersionWithApp and
	// AdmitAppRequest; acquires SQLite write intent before any reads).
	res, err := tx.ExecContext(ctx, s.rebind(`UPDATE artifact SET updated_at = updated_at WHERE id = ? AND deleted_at IS NULL`), in.ArtifactID)
	if err != nil {
		return nil, fmt.Errorf("artifacts: lock artifact for handler upsert: %w", err)
	}
	if n, err := res.RowsAffected(); err != nil || n != 1 {
		return nil, ErrNotFound
	}

	var (
		scopeKind, scopeRef, ownerKind, ownerRef string
		currentSeq                               sql.NullInt64
	)
	if err := tx.QueryRowContext(ctx, s.rebind(`SELECT scope_kind, scope_ref, owner_kind, owner_ref, current_seq
		FROM artifact WHERE id = ? AND deleted_at IS NULL`), in.ArtifactID).Scan(
		&scopeKind, &scopeRef, &ownerKind, &ownerRef, &currentSeq); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, ErrNotFound
		}
		return nil, fmt.Errorf("artifacts: read artifact for handler upsert: %w", err)
	}
	if scopeKind != ScopeKindProject || scopeRef != in.ProjectID ||
		ownerKind != PrincipalKindAgent || ownerRef != in.OwnerAgentID {
		return nil, ErrAppVersionDisabled
	}
	if !currentSeq.Valid || currentSeq.Int64 <= 0 {
		return nil, ErrAppVersionDisabled
	}

	var (
		contractJSON string
		disabledAt   dbTime
	)
	err = tx.QueryRowContext(ctx, s.rebind(`SELECT contract_json, disabled_at
		FROM artifact_app_versions WHERE artifact_id = ? AND seq = ?`),
		in.ArtifactID, int(currentSeq.Int64)).Scan(&contractJSON, &disabledAt)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrAppVersionDisabled
	}
	if err != nil {
		return nil, fmt.Errorf("artifacts: read current app version for handler upsert: %w", err)
	}
	if disabledAt.Valid {
		return nil, ErrAppVersionDisabled
	}

	if in.Action != AppHandlerWildcardAction {
		v := &AppVersion{ContractJSON: contractJSON}
		contract, cerr := v.ParseContract()
		if cerr != nil {
			return nil, cerr
		}
		if _, ok := contract.ActionByName(in.Action); !ok {
			return nil, ErrAppUnknownAction
		}
	}

	// Enforce the per-artifact handler cap when inserting a new action row.
	var exists int
	if err := tx.QueryRowContext(ctx, s.rebind(`SELECT COUNT(*) FROM artifact_app_handlers WHERE artifact_id = ? AND action = ?`),
		in.ArtifactID, in.Action).Scan(&exists); err != nil {
		return nil, fmt.Errorf("artifacts: check existing app handler: %w", err)
	}
	if exists == 0 {
		var total int
		if err := tx.QueryRowContext(ctx, s.rebind(`SELECT COUNT(*) FROM artifact_app_handlers WHERE artifact_id = ?`),
			in.ArtifactID).Scan(&total); err != nil {
			return nil, fmt.Errorf("artifacts: count app handlers: %w", err)
		}
		if total >= MaxAppHandlersPerArtifact {
			return nil, ErrAppHandlerCapExceeded
		}
	}

	at := s.timeArg(now)
	if _, err := tx.ExecContext(ctx, s.rebind(`INSERT INTO artifact_app_handlers (
		artifact_id, action, owner_agent_id, project_id,
		argv_json, argv_digest, workdir, timeout_s, updated_at
	) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)
	ON CONFLICT (artifact_id, action) DO UPDATE SET
		owner_agent_id = excluded.owner_agent_id,
		project_id = excluded.project_id,
		argv_json = excluded.argv_json,
		argv_digest = excluded.argv_digest,
		workdir = excluded.workdir,
		timeout_s = excluded.timeout_s,
		updated_at = excluded.updated_at`),
		in.ArtifactID, in.Action, in.OwnerAgentID, in.ProjectID,
		string(argvBytes), in.ArgvDigest, in.Workdir, in.TimeoutS, at); err != nil {
		return nil, fmt.Errorf("artifacts: upsert app handler: %w", err)
	}

	if err := commit(tx); err != nil {
		return nil, err
	}
	outArgv := make([]string, len(in.Argv))
	copy(outArgv, in.Argv)
	return &AppHandler{
		ArtifactID:   in.ArtifactID,
		Action:       in.Action,
		OwnerAgentID: in.OwnerAgentID,
		ProjectID:    in.ProjectID,
		Argv:         outArgv,
		ArgvDigest:   in.ArgvDigest,
		Workdir:      in.Workdir,
		TimeoutS:     in.TimeoutS,
		UpdatedAt:    now,
	}, nil
}

// ListAppHandlers implements Store.
func (s *sqlStore) ListAppHandlers(ctx context.Context, artifactID string) ([]AppHandler, error) {
	rows, err := s.db.QueryContext(ctx, s.rebind(`SELECT
		artifact_id, action, owner_agent_id, project_id,
		argv_json, argv_digest, workdir, timeout_s, updated_at
		FROM artifact_app_handlers
		WHERE artifact_id = ?
		ORDER BY action ASC`), artifactID)
	if err != nil {
		return nil, fmt.Errorf("artifacts: list app handlers: %w", err)
	}
	defer func() { _ = rows.Close() }()

	var out []AppHandler
	for rows.Next() {
		h, err := scanAppHandler(rows)
		if err != nil {
			return nil, fmt.Errorf("artifacts: scan app handler: %w", err)
		}
		out = append(out, *h)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("artifacts: list app handlers rows: %w", err)
	}
	return out, nil
}

// DeleteAppHandler implements Store.
func (s *sqlStore) DeleteAppHandler(ctx context.Context, artifactID, action string) (bool, error) {
	res, err := s.db.ExecContext(ctx, s.rebind(`DELETE FROM artifact_app_handlers
		WHERE artifact_id = ? AND action = ?`), artifactID, action)
	if err != nil {
		return false, fmt.Errorf("artifacts: delete app handler: %w", err)
	}
	n, err := res.RowsAffected()
	return n > 0, err
}

// ResolveAppHandler implements Store. It returns the exact-action handler if
// registered, falling back to the wildcard ("*") handler, or ErrNotFound.
func (s *sqlStore) ResolveAppHandler(ctx context.Context, artifactID, action string) (*AppHandler, error) {
	h, err := scanAppHandler(s.db.QueryRowContext(ctx, s.rebind(`SELECT
		artifact_id, action, owner_agent_id, project_id,
		argv_json, argv_digest, workdir, timeout_s, updated_at
		FROM artifact_app_handlers
		WHERE artifact_id = ? AND action = ?`), artifactID, action))
	if err == nil {
		return h, nil
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return nil, fmt.Errorf("artifacts: resolve app handler: %w", err)
	}
	if action == AppHandlerWildcardAction {
		return nil, ErrNotFound
	}
	h, err = scanAppHandler(s.db.QueryRowContext(ctx, s.rebind(`SELECT
		artifact_id, action, owner_agent_id, project_id,
		argv_json, argv_digest, workdir, timeout_s, updated_at
		FROM artifact_app_handlers
		WHERE artifact_id = ? AND action = ?`), artifactID, AppHandlerWildcardAction))
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, fmt.Errorf("artifacts: resolve wildcard app handler: %w", err)
	}
	return h, nil
}

// pruneStaleAppHandlersTx removes non-wildcard handlers whose action is no
// longer declared in the newly finalized app manifest contract.
func (s *sqlStore) pruneStaleAppHandlersTx(ctx context.Context, tx *sql.Tx, artifactID, contractJSON string) error {
	v := &AppVersion{ContractJSON: contractJSON}
	contract, err := v.ParseContract()
	if err != nil {
		return err
	}
	keep := make([]string, 0, len(contract.Actions)+1)
	keep = append(keep, AppHandlerWildcardAction)
	for _, a := range contract.Actions {
		keep = append(keep, a.Name)
	}
	placeholders := make([]string, len(keep))
	args := make([]any, 0, len(keep)+1)
	args = append(args, artifactID)
	for i, name := range keep {
		placeholders[i] = "?"
		args = append(args, name)
	}
	q := fmt.Sprintf(`DELETE FROM artifact_app_handlers WHERE artifact_id = ? AND action NOT IN (%s)`,
		strings.Join(placeholders, ", "))
	if _, err := tx.ExecContext(ctx, s.rebind(q), args...); err != nil {
		return fmt.Errorf("artifacts: prune stale app handlers: %w", err)
	}
	return nil
}

// MarkAppRequestExecSent implements Store. It atomically marks an exec-routed
// request sent (preserving claim_run_id and recording exec_argv_digest) so
// RecoverExpiredAppLeases never blindly re-execs it after an ambiguous send,
// while handling the fast-handler race where the handler already called get
// (claimed -> sent) or respond (terminal) before this update runs.
func (s *sqlStore) MarkAppRequestExecSent(ctx context.Context, requestID, leaseID, argvDigest string, now time.Time) (bool, error) {
	if leaseID == "" || argvDigest == "" {
		return false, nil
	}
	if now.IsZero() {
		now = time.Now()
	}
	now = now.UTC().Truncate(time.Microsecond)
	res, err := s.db.ExecContext(ctx, s.rebind(`UPDATE artifact_app_requests
		SET state = ?,
			exec_argv_digest = ?,
			revision = CASE WHEN state = ? THEN revision + 1 ELSE revision END
		WHERE id = ? AND state IN (?, ?) AND lease_id = ? AND deadline > ?`),
		AppRequestStateSent, argvDigest, AppRequestStateClaimed,
		requestID, AppRequestStateClaimed, AppRequestStateSent, leaseID, s.timeArg(now))
	if err != nil {
		return false, fmt.Errorf("artifacts: mark app request exec sent: %w", err)
	}
	n, err := res.RowsAffected()
	return n == 1, err
}

// ListSentExecAppRequests implements Store. It returns non-terminal sent
// requests that were dispatched via Conduit exec so the dispatcher can poll
// AgentExecRunStatus for prompt crash/timeout detection (even when
// hub.artifacts_apps is toggled off mid-run).
func (s *sqlStore) ListSentExecAppRequests(ctx context.Context, limit int) ([]AppRequest, error) {
	if limit <= 0 {
		limit = 100
	}
	rows, err := s.db.QueryContext(ctx, s.rebind(`SELECT `+appRequestSelectCols+`
		FROM artifact_app_requests r
		JOIN artifact_app_versions v ON v.version_id = r.version_id
		WHERE r.state = ? AND r.exec_argv_digest IS NOT NULL AND r.claim_run_id IS NOT NULL
		ORDER BY r.created_at ASC, r.id ASC
		LIMIT ?`), AppRequestStateSent, limit)
	if err != nil {
		return nil, fmt.Errorf("artifacts: list sent exec app requests: %w", err)
	}
	defer func() { _ = rows.Close() }()

	var out []AppRequest
	for rows.Next() {
		req, err := scanAppRequest(rows)
		if err != nil {
			return nil, fmt.Errorf("artifacts: scan sent exec app request: %w", err)
		}
		out = append(out, *req)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("artifacts: list sent exec app requests rows: %w", err)
	}
	return out, nil
}

// DeleteSelfTestAppRequest implements Store. It deletes an ephemeral owner
// self-test request row so self-tests leave no viewer-visible history or quota
// residue. Refuses to delete rows whose viewerID is not a self-test sentinel.
func (s *sqlStore) DeleteSelfTestAppRequest(ctx context.Context, artifactID, requestID, viewerID string) error {
	if !IsAppSelfTestViewer(viewerID) {
		return errors.New("artifacts: refusing to delete non-self-test app request")
	}
	if _, err := s.db.ExecContext(ctx, s.rebind(`DELETE FROM artifact_app_requests
		WHERE artifact_id = ? AND id = ? AND viewer_id = ?`),
		artifactID, requestID, viewerID); err != nil {
		return fmt.Errorf("artifacts: delete self-test app request: %w", err)
	}
	return nil
}
