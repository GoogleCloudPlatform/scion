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
	"hash/fnv"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/observability/txdiag"
	"github.com/google/uuid"
)

// migrationArtifactApps adds the interactive artifact app version declaration
// and private request tables (ptone/scion#12159). Purely additive: no
// DowngradeFloor bump.
const migrationArtifactApps = "0020_artifact_apps"

const sqliteArtifactApps = `
CREATE TABLE IF NOT EXISTS artifact_app_versions (
    version_id      TEXT PRIMARY KEY REFERENCES artifact_version (id),
    artifact_id     TEXT NOT NULL REFERENCES artifact (id),
    seq             INTEGER NOT NULL,
    project_id      TEXT NOT NULL,
    owner_agent_id  TEXT NOT NULL,
    manifest_digest TEXT NOT NULL,
    contract_json   TEXT NOT NULL,
    enabled_at      TEXT NOT NULL,
    disabled_at     TEXT,
    UNIQUE (artifact_id, seq)
);

CREATE TABLE IF NOT EXISTS artifact_app_requests (
    id                 TEXT PRIMARY KEY,
    version_id         TEXT NOT NULL REFERENCES artifact_app_versions (version_id),
    artifact_id        TEXT NOT NULL REFERENCES artifact (id),
    viewer_id          TEXT NOT NULL,
    target_agent_id    TEXT NOT NULL,
    authority_snapshot TEXT,
    operation_id       TEXT NOT NULL,
    intent_digest      TEXT NOT NULL,
    action             TEXT NOT NULL,
    input_json         TEXT,
    result_json        TEXT,
    response_digest    TEXT,
    error_code         TEXT,
    state              TEXT NOT NULL,
    revision           INTEGER NOT NULL DEFAULT 1,
    delivery_id        TEXT NOT NULL UNIQUE,
    attempt_count      INTEGER NOT NULL DEFAULT 0,
    lease_id           TEXT,
    lease_until        TEXT,
    next_attempt_at    TEXT,
    claim_run_id       TEXT,
    claim_broker_id    TEXT,
    relay_lease_id     TEXT,
    relay_started_at   TEXT,
    created_at         TEXT NOT NULL,
    deadline           TEXT NOT NULL,
    completed_at       TEXT,
    scrubbed_at        TEXT,
    UNIQUE (artifact_id, viewer_id, operation_id)
);

CREATE INDEX IF NOT EXISTS idx_artifact_app_req_viewer_history
    ON artifact_app_requests (artifact_id, version_id, viewer_id, created_at, id);

CREATE INDEX IF NOT EXISTS idx_artifact_app_req_dispatch
    ON artifact_app_requests (state, next_attempt_at, lease_until);

CREATE INDEX IF NOT EXISTS idx_artifact_app_req_target
    ON artifact_app_requests (target_agent_id, created_at, id);

CREATE INDEX IF NOT EXISTS idx_artifact_app_req_deadline
    ON artifact_app_requests (deadline);
`

const postgresArtifactApps = `
CREATE TABLE IF NOT EXISTS artifact_app_versions (
    version_id      TEXT PRIMARY KEY REFERENCES artifact_version (id),
    artifact_id     TEXT NOT NULL REFERENCES artifact (id),
    seq             INTEGER NOT NULL,
    project_id      TEXT NOT NULL,
    owner_agent_id  TEXT NOT NULL,
    manifest_digest TEXT NOT NULL,
    contract_json   TEXT NOT NULL,
    enabled_at      TIMESTAMPTZ NOT NULL,
    disabled_at     TIMESTAMPTZ,
    UNIQUE (artifact_id, seq)
);

CREATE TABLE IF NOT EXISTS artifact_app_requests (
    id                 TEXT PRIMARY KEY,
    version_id         TEXT NOT NULL REFERENCES artifact_app_versions (version_id),
    artifact_id        TEXT NOT NULL REFERENCES artifact (id),
    viewer_id          TEXT NOT NULL,
    target_agent_id    TEXT NOT NULL,
    authority_snapshot TEXT,
    operation_id       TEXT NOT NULL,
    intent_digest      TEXT NOT NULL,
    action             TEXT NOT NULL,
    input_json         TEXT,
    result_json        TEXT,
    response_digest    TEXT,
    error_code         TEXT,
    state              TEXT NOT NULL,
    revision           INTEGER NOT NULL DEFAULT 1,
    delivery_id        TEXT NOT NULL UNIQUE,
    attempt_count      INTEGER NOT NULL DEFAULT 0,
    lease_id           TEXT,
    lease_until        TIMESTAMPTZ,
    next_attempt_at    TIMESTAMPTZ,
    claim_run_id       TEXT,
    claim_broker_id    TEXT,
    relay_lease_id     TEXT,
    relay_started_at   TIMESTAMPTZ,
    created_at         TIMESTAMPTZ NOT NULL,
    deadline           TIMESTAMPTZ NOT NULL,
    completed_at       TIMESTAMPTZ,
    scrubbed_at        TIMESTAMPTZ,
    UNIQUE (artifact_id, viewer_id, operation_id)
);

CREATE INDEX IF NOT EXISTS idx_artifact_app_req_viewer_history
    ON artifact_app_requests (artifact_id, version_id, viewer_id, created_at, id);

CREATE INDEX IF NOT EXISTS idx_artifact_app_req_dispatch
    ON artifact_app_requests (state, next_attempt_at, lease_until);

CREATE INDEX IF NOT EXISTS idx_artifact_app_req_target
    ON artifact_app_requests (target_agent_id, created_at, id);

CREATE INDEX IF NOT EXISTS idx_artifact_app_req_deadline
    ON artifact_app_requests (deadline);
`

// migrationArtifactAppState adds the Hub-managed schema-bounded state snapshot
// table for interactive artifact apps (ptone/scion#12473). Purely additive: no
// DowngradeFloor bump.
const migrationArtifactAppState = "0023_artifact_app_state"

const sqliteArtifactAppState = `
CREATE TABLE IF NOT EXISTS artifact_app_state (
    artifact_id    TEXT NOT NULL REFERENCES artifact (id),
    scope_key      TEXT NOT NULL,
    state_json     TEXT NOT NULL,
    revision       INTEGER NOT NULL DEFAULT 1,
    updated_at     TEXT NOT NULL,
    PRIMARY KEY (artifact_id, scope_key)
);
`

const postgresArtifactAppState = `
CREATE TABLE IF NOT EXISTS artifact_app_state (
    artifact_id    TEXT NOT NULL REFERENCES artifact (id),
    scope_key      TEXT NOT NULL,
    state_json     TEXT NOT NULL,
    revision       INTEGER NOT NULL DEFAULT 1,
    updated_at     TIMESTAMPTZ NOT NULL,
    PRIMARY KEY (artifact_id, scope_key)
);
`

// Request lifecycle states.
const (
	AppRequestStateQueued    = "queued"
	AppRequestStateClaimed   = "claimed"
	AppRequestStateSent      = "sent"
	AppRequestStateCompleted = "completed"
	AppRequestStateFailed    = "failed"
	AppRequestStateExpired   = "expired"
	AppRequestStateCanceled  = "canceled"
)

// Safe, bounded error codes persisted on artifact_app_requests.error_code.
const (
	AppErrorCannotAnswer     = "cannot_answer"
	AppErrorDeliveryFailed   = "delivery_failed"
	AppErrorAgentUnavailable = "agent_unavailable"
	AppErrorPolicyDenied     = "policy_denied"
	AppErrorAuthorityRevoked = "authority_revoked"
	AppErrorAppInvalidated   = "app_invalidated"
	AppErrorExpired          = "expired"
)

// Per-viewer/artifact admission caps and lifecycle durations.
const (
	MaxAppUnfinishedPerViewer        = 5
	MaxAppRequestsPerMinutePerViewer = 20
	AppRequestDeadlineTTL            = 5 * time.Minute
	AppRequestLeaseTTL               = 30 * time.Second
	AppRequestMaxAmbiguousAttempts   = 3
	AppRequestScrubAfter             = 24 * time.Hour
	AppRequestRetentionAfter         = 7 * 24 * time.Hour
)

var (
	// ErrAppQuotaExceeded is returned when a viewer hits the per-artifact
	// unfinished or rolling-minute request cap.
	ErrAppQuotaExceeded = errors.New("app request quota exceeded")
	// ErrAppVersionStale is returned when a first admission targets a version
	// that is no longer the artifact's current ready publication.
	ErrAppVersionStale = errors.New("app version is not the current ready publication")
	// ErrAppVersionDisabled is returned when the app declaration was invalidated.
	ErrAppVersionDisabled = errors.New("app version is disabled")
	// ErrAppRequestExpired is returned when an operation targets a request past
	// its deadline.
	ErrAppRequestExpired = errors.New("app request expired")
	// ErrAppRelayInFlight is returned when a duplicate relay callback arrives
	// for an already-reserved lease.
	ErrAppRelayInFlight = errors.New("app relay already in flight")
	// ErrAppStateNotConfigured is returned when an app version does not declare
	// a state schema or declares a scope incompatible with the operation.
	ErrAppStateNotConfigured = errors.New("app state is not configured for this operation")
)

// AppState represents a row in artifact_app_state (ptone/scion#12473).
type AppState struct {
	ArtifactID string
	ScopeKey   string
	StateJSON  string
	Revision   int
	UpdatedAt  time.Time
}

// AppStateWrite carries an optional atomic state snapshot write alongside
// RespondAppRequestWithState (SEC-12473-2, SEC-12473-3).
type AppStateWrite struct {
	Scope              string
	CanonicalStateJSON string
	ExpectedVersionID  string
}

// IsTerminalAppRequestState reports whether state is a final state.
func IsTerminalAppRequestState(state string) bool {
	switch state {
	case AppRequestStateCompleted, AppRequestStateFailed, AppRequestStateExpired, AppRequestStateCanceled:
		return true
	default:
		return false
	}
}

// AppAuthoritySnapshot stores only non-secret deferred authority metadata for
// reauthorization during async dispatch, fetch, and response. It must NEVER
// contain bearer tokens or secret material.
type AppAuthoritySnapshot struct {
	PrincipalKind      string     `json:"principalKind"`
	PrincipalID        string     `json:"principalId"`
	CredentialKind     string     `json:"credentialKind"`
	RevocableGrantID   string     `json:"revocableGrantId,omitempty"`
	OAuthAccessTokenID string     `json:"oauthAccessTokenId,omitempty"`
	OAuthClientID      string     `json:"oauthClientId,omitempty"`
	Audience           string     `json:"audience,omitempty"`
	ExpiresAt          *time.Time `json:"expiresAt,omitempty"`
	ScopeCeiling       []string   `json:"scopeCeiling,omitempty"`
	ProjectID          string     `json:"projectId"`
}

// AppVersionDecl carries a validated app manifest declaration into
// FinalizeVersionWithApp so publication commits atomically with the version.
type AppVersionDecl struct {
	ProjectID      string
	OwnerAgentID   string
	ManifestDigest string
	ContractJSON   string
}

// AppVersion represents a row in artifact_app_versions.
type AppVersion struct {
	VersionID      string
	ArtifactID     string
	Seq            int
	ProjectID      string
	OwnerAgentID   string
	ManifestDigest string
	ContractJSON   string
	EnabledAt      time.Time
	DisabledAt     *time.Time
}

// ParseContract decodes ContractJSON into an AppManifestContract.
func (v *AppVersion) ParseContract() (*AppManifestContract, error) {
	if v == nil || v.ContractJSON == "" {
		return nil, ErrInvalidAppManifest
	}
	var c AppManifestContract
	if err := json.Unmarshal([]byte(v.ContractJSON), &c); err != nil {
		return nil, fmt.Errorf("decode app contract: %w", err)
	}
	return &c, nil
}

// AppRequest represents a row in artifact_app_requests.
type AppRequest struct {
	ID                string
	VersionID         string
	ArtifactID        string
	Seq               int
	ViewerID          string
	TargetAgentID     string
	AuthoritySnapshot string
	OperationID       string
	IntentDigest      string
	Action            string
	InputJSON         string
	ResultJSON        string
	ResponseDigest    string
	ErrorCode         string
	State             string
	Revision          int
	DeliveryID        string
	AttemptCount      int
	LeaseID           string
	LeaseUntil        *time.Time
	NextAttemptAt     *time.Time
	ClaimRunID        string
	ClaimBrokerID     string
	RelayLeaseID      string
	RelayStartedAt    *time.Time
	ExecArgvDigest    string
	CreatedAt         time.Time
	Deadline          time.Time
	CompletedAt       *time.Time
	ScrubbedAt        *time.Time
}

// AdmitAppRequestInput carries the pre-validated inputs for AdmitAppRequest.
type AdmitAppRequestInput struct {
	ArtifactID        string
	VersionID         string
	Seq               int
	ProjectID         string
	ViewerID          string
	TargetAgentID     string
	ManifestDigest    string
	AuthoritySnapshot string
	OperationID       string
	IntentDigest      string
	Action            string
	InputJSON         string
	Now               time.Time
}

func appTargetAdvisoryLockKey(targetAgentID string) int64 {
	h := fnv.New64a()
	_, _ = h.Write([]byte("scion:artifact_app_target:"))
	_, _ = h.Write([]byte(targetAgentID))
	return int64(h.Sum64())
}

// appRetryBackoff returns the bounded retry backoff for ambiguous send attempt n (1-based).
func appRetryBackoff(attempt int) time.Duration {
	switch attempt {
	case 1:
		return 1 * time.Second
	case 2:
		return 4 * time.Second
	default:
		return 4 * time.Second
	}
}

// invalidateArtifactAppsTx marks all app versions of artifactID disabled,
// deletes all persisted app state snapshots, and cancels all open requests in
// the caller's transaction.
func (s *sqlStore) invalidateArtifactAppsTx(ctx context.Context, tx *sql.Tx, artifactID string, now time.Time) error {
	at := s.timeArg(now)
	if _, err := tx.ExecContext(ctx, s.rebind(`DELETE FROM artifact_app_state WHERE artifact_id = ?`), artifactID); err != nil {
		return fmt.Errorf("artifacts: delete app state on invalidation: %w", err)
	}
	if _, err := tx.ExecContext(ctx, s.rebind(`UPDATE artifact_app_versions
		SET disabled_at = ?
		WHERE artifact_id = ? AND disabled_at IS NULL`), at, artifactID); err != nil {
		return fmt.Errorf("artifacts: invalidate app versions: %w", err)
	}
	if _, err := tx.ExecContext(ctx, s.rebind(`UPDATE artifact_app_requests
		SET state = ?, error_code = ?, completed_at = ?,
			lease_id = NULL, lease_until = NULL, next_attempt_at = NULL,
			claim_run_id = NULL, claim_broker_id = NULL,
			relay_lease_id = NULL, relay_started_at = NULL,
			revision = revision + 1
		WHERE artifact_id = ? AND state IN (?, ?, ?)`),
		AppRequestStateCanceled, AppErrorAppInvalidated, at,
		artifactID, AppRequestStateQueued, AppRequestStateClaimed, AppRequestStateSent); err != nil {
		return fmt.Errorf("artifacts: cancel app requests on invalidation: %w", err)
	}
	if _, err := tx.ExecContext(ctx, s.rebind(`DELETE FROM artifact_app_handlers WHERE artifact_id = ?`), artifactID); err != nil {
		return fmt.Errorf("artifacts: delete app handlers on invalidation: %w", err)
	}
	return nil
}

// purgeArtifactAppsTx deletes all app handlers, app state, and app requests
// before app versions for artifactID in FK-safe order inside the caller's
// transaction.
func (s *sqlStore) purgeArtifactAppsTx(ctx context.Context, tx *sql.Tx, artifactID string) error {
	if _, err := tx.ExecContext(ctx, s.rebind(`DELETE FROM artifact_app_handlers WHERE artifact_id = ?`), artifactID); err != nil {
		return fmt.Errorf("artifacts: purge app handlers: %w", err)
	}
	if _, err := tx.ExecContext(ctx, s.rebind(`DELETE FROM artifact_app_state WHERE artifact_id = ?`), artifactID); err != nil {
		return fmt.Errorf("artifacts: purge app state: %w", err)
	}
	if _, err := tx.ExecContext(ctx, s.rebind(`DELETE FROM artifact_app_requests WHERE artifact_id = ?`), artifactID); err != nil {
		return fmt.Errorf("artifacts: purge app requests: %w", err)
	}
	if _, err := tx.ExecContext(ctx, s.rebind(`DELETE FROM artifact_app_versions WHERE artifact_id = ?`), artifactID); err != nil {
		return fmt.Errorf("artifacts: purge app versions: %w", err)
	}
	return nil
}

// GetAppVersion implements Store.
func (s *sqlStore) GetAppVersion(ctx context.Context, artifactID string, seq int) (*AppVersion, error) {
	var (
		v          AppVersion
		enabledAt  dbTime
		disabledAt dbTime
	)
	err := s.db.QueryRowContext(ctx, s.rebind(`SELECT version_id, artifact_id, seq, project_id, owner_agent_id,
		manifest_digest, contract_json, enabled_at, disabled_at
		FROM artifact_app_versions WHERE artifact_id = ? AND seq = ?`), artifactID, seq).Scan(
		&v.VersionID, &v.ArtifactID, &v.Seq, &v.ProjectID, &v.OwnerAgentID,
		&v.ManifestDigest, &v.ContractJSON, &enabledAt, &disabledAt)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, fmt.Errorf("artifacts: get app version: %w", err)
	}
	v.EnabledAt = enabledAt.Time
	v.DisabledAt = disabledAt.ptr()
	return &v, nil
}

// GetAppVersionByID implements Store.
func (s *sqlStore) GetAppVersionByID(ctx context.Context, versionID string) (*AppVersion, error) {
	var (
		v          AppVersion
		enabledAt  dbTime
		disabledAt dbTime
	)
	err := s.db.QueryRowContext(ctx, s.rebind(`SELECT version_id, artifact_id, seq, project_id, owner_agent_id,
		manifest_digest, contract_json, enabled_at, disabled_at
		FROM artifact_app_versions WHERE version_id = ?`), versionID).Scan(
		&v.VersionID, &v.ArtifactID, &v.Seq, &v.ProjectID, &v.OwnerAgentID,
		&v.ManifestDigest, &v.ContractJSON, &enabledAt, &disabledAt)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, fmt.Errorf("artifacts: get app version by id: %w", err)
	}
	v.EnabledAt = enabledAt.Time
	v.DisabledAt = disabledAt.ptr()
	return &v, nil
}

func scanAppRequest(scanner interface{ Scan(...any) error }) (*AppRequest, error) {
	var (
		r              AppRequest
		authoritySnap  sql.NullString
		inputJSON      sql.NullString
		resultJSON     sql.NullString
		responseDigest sql.NullString
		errorCode      sql.NullString
		leaseID        sql.NullString
		leaseUntil     dbTime
		nextAttemptAt  dbTime
		claimRunID     sql.NullString
		claimBrokerID  sql.NullString
		relayLeaseID   sql.NullString
		relayStartedAt dbTime
		execArgvDigest sql.NullString
		createdAt      dbTime
		deadline       dbTime
		completedAt    dbTime
		scrubbedAt     dbTime
	)
	if err := scanner.Scan(
		&r.ID, &r.VersionID, &r.ArtifactID, &r.Seq,
		&r.ViewerID, &r.TargetAgentID, &authoritySnap,
		&r.OperationID, &r.IntentDigest, &r.Action,
		&inputJSON, &resultJSON, &responseDigest, &errorCode,
		&r.State, &r.Revision, &r.DeliveryID, &r.AttemptCount,
		&leaseID, &leaseUntil, &nextAttemptAt,
		&claimRunID, &claimBrokerID, &relayLeaseID, &relayStartedAt,
		&execArgvDigest,
		&createdAt, &deadline, &completedAt, &scrubbedAt,
	); err != nil {
		return nil, err
	}
	r.AuthoritySnapshot = authoritySnap.String
	r.InputJSON = inputJSON.String
	r.ResultJSON = resultJSON.String
	r.ResponseDigest = responseDigest.String
	r.ErrorCode = errorCode.String
	r.LeaseID = leaseID.String
	r.LeaseUntil = leaseUntil.ptr()
	r.NextAttemptAt = nextAttemptAt.ptr()
	r.ClaimRunID = claimRunID.String
	r.ClaimBrokerID = claimBrokerID.String
	r.RelayLeaseID = relayLeaseID.String
	r.RelayStartedAt = relayStartedAt.ptr()
	r.ExecArgvDigest = execArgvDigest.String
	r.CreatedAt = createdAt.Time
	r.Deadline = deadline.Time
	r.CompletedAt = completedAt.ptr()
	r.ScrubbedAt = scrubbedAt.ptr()
	return &r, nil
}

const appRequestSelectCols = `r.id, r.version_id, r.artifact_id, v.seq,
	r.viewer_id, r.target_agent_id, r.authority_snapshot,
	r.operation_id, r.intent_digest, r.action,
	r.input_json, r.result_json, r.response_digest, r.error_code,
	r.state, r.revision, r.delivery_id, r.attempt_count,
	r.lease_id, r.lease_until, r.next_attempt_at,
	r.claim_run_id, r.claim_broker_id, r.relay_lease_id, r.relay_started_at,
	r.exec_argv_digest,
	r.created_at, r.deadline, r.completed_at, r.scrubbed_at`

// AdmitAppRequest implements Store. It enforces artifact -> version -> request
// lock order (with SQLite write-intent-before-reads), idempotency on
// (artifact_id, viewer_id, operation_id) + intent_digest, current ready
// publication on first admission, and per-viewer/artifact caps.
func (s *sqlStore) AdmitAppRequest(ctx context.Context, in AdmitAppRequestInput) (*AppRequest, bool, error) {
	now := in.Now
	if now.IsZero() {
		now = time.Now()
	}
	now = now.UTC().Truncate(time.Microsecond)

	tx, err := txdiag.BeginTx(ctx, s.db, nil)
	if err != nil {
		return nil, false, fmt.Errorf("artifacts: begin admit app request: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	// Lock artifact row first (same lock as finalize; acquires write intent on
	// SQLite before any reads).
	res, err := tx.ExecContext(ctx, s.rebind(`UPDATE artifact SET updated_at = updated_at WHERE id = ? AND deleted_at IS NULL`), in.ArtifactID)
	if err != nil {
		return nil, false, fmt.Errorf("artifacts: lock artifact for app admit: %w", err)
	}
	if n, err := res.RowsAffected(); err != nil || n != 1 {
		return nil, false, ErrNotFound
	}

	var (
		scopeKind, scopeRef, ownerKind, ownerRef string
		currentSeq                               sql.NullInt64
	)
	if err := tx.QueryRowContext(ctx, s.rebind(`SELECT scope_kind, scope_ref, owner_kind, owner_ref, current_seq
		FROM artifact WHERE id = ? AND deleted_at IS NULL`), in.ArtifactID).Scan(
		&scopeKind, &scopeRef, &ownerKind, &ownerRef, &currentSeq); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, false, ErrNotFound
		}
		return nil, false, fmt.Errorf("artifacts: read artifact for app admit: %w", err)
	}
	if scopeKind != ScopeKindProject || scopeRef != in.ProjectID ||
		ownerKind != PrincipalKindAgent || ownerRef != in.TargetAgentID {
		return nil, false, ErrAppVersionDisabled
	}

	// Lock/read app version row second.
	var (
		vArtifactID, vProjectID, vOwnerID, vDigest string
		vSeq                                       int
		vDisabledAt                                dbTime
	)
	versionQ := `SELECT artifact_id, seq, project_id, owner_agent_id, manifest_digest, disabled_at
		FROM artifact_app_versions WHERE version_id = ?`
	if s.dialect == dialectPostgres {
		versionQ += ` FOR SHARE`
	}
	if err := tx.QueryRowContext(ctx, s.rebind(versionQ), in.VersionID).Scan(
		&vArtifactID, &vSeq, &vProjectID, &vOwnerID, &vDigest, &vDisabledAt); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, false, ErrNotFound
		}
		return nil, false, fmt.Errorf("artifacts: read app version for admit: %w", err)
	}
	if vArtifactID != in.ArtifactID || vSeq != in.Seq || vProjectID != in.ProjectID ||
		vOwnerID != in.TargetAgentID || vDigest != in.ManifestDigest {
		return nil, false, ErrConflict
	}
	if vDisabledAt.Valid {
		return nil, false, ErrAppVersionDisabled
	}

	// Check idempotent replay on (artifact_id, viewer_id, operation_id) before
	// rejecting stale current_seq or charging quota.
	existing, err := scanAppRequest(tx.QueryRowContext(ctx, s.rebind(
		`SELECT `+appRequestSelectCols+`
		FROM artifact_app_requests r
		JOIN artifact_app_versions v ON v.version_id = r.version_id
		WHERE r.artifact_id = ? AND r.viewer_id = ? AND r.operation_id = ?`),
		in.ArtifactID, in.ViewerID, in.OperationID))
	if err == nil {
		if existing.IntentDigest != in.IntentDigest {
			return nil, false, ErrConflict
		}
		if err := commit(tx); err != nil {
			return nil, false, err
		}
		return existing, true, nil
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return nil, false, fmt.Errorf("artifacts: check existing app request: %w", err)
	}

	// First admission requires the version to be the current ready publication.
	if !currentSeq.Valid || int(currentSeq.Int64) != in.Seq {
		return nil, false, ErrAppVersionStale
	}

	// Enforce per-viewer/artifact caps under the artifact write lock.
	var unfinished int
	if err := tx.QueryRowContext(ctx, s.rebind(`SELECT COUNT(*) FROM artifact_app_requests
		WHERE artifact_id = ? AND viewer_id = ? AND state IN (?, ?, ?) AND deadline > ?`),
		in.ArtifactID, in.ViewerID,
		AppRequestStateQueued, AppRequestStateClaimed, AppRequestStateSent,
		s.timeArg(now)).Scan(&unfinished); err != nil {
		return nil, false, fmt.Errorf("artifacts: count unfinished app requests: %w", err)
	}
	if unfinished >= MaxAppUnfinishedPerViewer {
		return nil, false, ErrAppQuotaExceeded
	}

	windowStart := now.Add(-time.Minute)
	var recent int
	if err := tx.QueryRowContext(ctx, s.rebind(`SELECT COUNT(*) FROM artifact_app_requests
		WHERE artifact_id = ? AND viewer_id = ? AND created_at >= ?`),
		in.ArtifactID, in.ViewerID, s.timeArg(windowStart)).Scan(&recent); err != nil {
		return nil, false, fmt.Errorf("artifacts: count recent app requests: %w", err)
	}
	if recent >= MaxAppRequestsPerMinutePerViewer {
		return nil, false, ErrAppQuotaExceeded
	}

	reqID := uuid.NewString()
	deliveryID := uuid.NewString()
	deadline := now.Add(AppRequestDeadlineTTL)
	if _, err := tx.ExecContext(ctx, s.rebind(`INSERT INTO artifact_app_requests (
		id, version_id, artifact_id, viewer_id, target_agent_id, authority_snapshot,
		operation_id, intent_digest, action, input_json,
		state, revision, delivery_id, attempt_count,
		next_attempt_at, created_at, deadline
	) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, 1, ?, 0, ?, ?, ?)`),
		reqID, in.VersionID, in.ArtifactID, in.ViewerID, in.TargetAgentID, in.AuthoritySnapshot,
		in.OperationID, in.IntentDigest, in.Action, in.InputJSON,
		AppRequestStateQueued, deliveryID,
		s.timeArg(now), s.timeArg(now), s.timeArg(deadline)); err != nil {
		if isUniqueConstraintErr(err) {
			// Concurrent duplicate on unique (artifact_id, viewer_id, operation_id).
			_ = tx.Rollback()
			return s.rereadAdmittedAppRequest(ctx, in)
		}
		return nil, false, fmt.Errorf("artifacts: insert app request: %w", err)
	}

	created := &AppRequest{
		ID:                reqID,
		VersionID:         in.VersionID,
		ArtifactID:        in.ArtifactID,
		Seq:               in.Seq,
		ViewerID:          in.ViewerID,
		TargetAgentID:     in.TargetAgentID,
		AuthoritySnapshot: in.AuthoritySnapshot,
		OperationID:       in.OperationID,
		IntentDigest:      in.IntentDigest,
		Action:            in.Action,
		InputJSON:         in.InputJSON,
		State:             AppRequestStateQueued,
		Revision:          1,
		DeliveryID:        deliveryID,
		AttemptCount:      0,
		NextAttemptAt:     &now,
		CreatedAt:         now,
		Deadline:          deadline,
	}
	if err := commit(tx); err != nil {
		return nil, false, err
	}
	return created, false, nil
}

func (s *sqlStore) rereadAdmittedAppRequest(ctx context.Context, in AdmitAppRequestInput) (*AppRequest, bool, error) {
	existing, err := scanAppRequest(s.db.QueryRowContext(ctx, s.rebind(
		`SELECT `+appRequestSelectCols+`
		FROM artifact_app_requests r
		JOIN artifact_app_versions v ON v.version_id = r.version_id
		WHERE r.artifact_id = ? AND r.viewer_id = ? AND r.operation_id = ?`),
		in.ArtifactID, in.ViewerID, in.OperationID))
	if errors.Is(err, sql.ErrNoRows) {
		return nil, false, ErrConflict
	}
	if err != nil {
		return nil, false, fmt.Errorf("artifacts: reread app request: %w", err)
	}
	if existing.IntentDigest != in.IntentDigest {
		return nil, false, ErrConflict
	}
	return existing, true, nil
}

// GetAppRequest implements Store.
func (s *sqlStore) GetAppRequest(ctx context.Context, artifactID, requestID string) (*AppRequest, error) {
	r, err := scanAppRequest(s.db.QueryRowContext(ctx, s.rebind(
		`SELECT `+appRequestSelectCols+`
		FROM artifact_app_requests r
		JOIN artifact_app_versions v ON v.version_id = r.version_id
		WHERE r.artifact_id = ? AND r.id = ?`), artifactID, requestID))
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, fmt.Errorf("artifacts: get app request: %w", err)
	}
	return r, nil
}

// GetAppRequestByOperation implements Store.
func (s *sqlStore) GetAppRequestByOperation(ctx context.Context, artifactID, viewerID, operationID string) (*AppRequest, error) {
	r, err := scanAppRequest(s.db.QueryRowContext(ctx, s.rebind(
		`SELECT `+appRequestSelectCols+`
		FROM artifact_app_requests r
		JOIN artifact_app_versions v ON v.version_id = r.version_id
		WHERE r.artifact_id = ? AND r.viewer_id = ? AND r.operation_id = ?`), artifactID, viewerID, operationID))
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, fmt.Errorf("artifacts: get app request by operation: %w", err)
	}
	return r, nil
}

// ListViewerAppRequests implements Store.
func (s *sqlStore) ListViewerAppRequests(ctx context.Context, artifactID, versionID, viewerID string, limit int, beforeCreatedAt *time.Time, beforeID string) ([]AppRequest, bool, error) {
	if limit <= 0 {
		limit = 20
	}
	if limit > 50 {
		limit = 50
	}
	q := `SELECT ` + appRequestSelectCols + `
		FROM artifact_app_requests r
		JOIN artifact_app_versions v ON v.version_id = r.version_id
		WHERE r.artifact_id = ? AND r.version_id = ? AND r.viewer_id = ?`
	args := []any{artifactID, versionID, viewerID}
	if beforeCreatedAt != nil && beforeID != "" {
		at := s.timeArg(beforeCreatedAt.UTC().Truncate(time.Microsecond))
		q += ` AND (r.created_at < ? OR (r.created_at = ? AND r.id < ?))`
		args = append(args, at, at, beforeID)
	}
	q += ` ORDER BY r.created_at DESC, r.id DESC LIMIT ?`
	args = append(args, limit+1)

	rows, err := s.db.QueryContext(ctx, s.rebind(q), args...)
	if err != nil {
		return nil, false, fmt.Errorf("artifacts: list viewer app requests: %w", err)
	}
	defer func() { _ = rows.Close() }()

	out := make([]AppRequest, 0, limit)
	hasMore := false
	for rows.Next() {
		r, err := scanAppRequest(rows)
		if err != nil {
			return nil, false, fmt.Errorf("artifacts: scan viewer app request: %w", err)
		}
		if len(out) == limit {
			hasMore = true
			break
		}
		out = append(out, *r)
	}
	if err := rows.Err(); err != nil {
		return nil, false, fmt.Errorf("artifacts: list viewer app requests rows: %w", err)
	}
	return out, hasMore, nil
}

// ListEligibleAppTargets implements Store.
func (s *sqlStore) ListEligibleAppTargets(ctx context.Context, now time.Time, limit int) ([]string, error) {
	if now.IsZero() {
		now = time.Now()
	}
	now = now.UTC().Truncate(time.Microsecond)
	if limit <= 0 {
		limit = 100
	}
	at := s.timeArg(now)
	rows, err := s.db.QueryContext(ctx, s.rebind(`SELECT DISTINCT target_agent_id
		FROM artifact_app_requests
		WHERE state = ? AND deadline > ? AND (next_attempt_at IS NULL OR next_attempt_at <= ?)
		ORDER BY target_agent_id ASC
		LIMIT ?`), AppRequestStateQueued, at, at, limit)
	if err != nil {
		return nil, fmt.Errorf("artifacts: list eligible app targets: %w", err)
	}
	defer func() { _ = rows.Close() }()

	var out []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, fmt.Errorf("artifacts: scan eligible app target: %w", err)
		}
		out = append(out, id)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("artifacts: list eligible app targets rows: %w", err)
	}
	return out, nil
}

// acquireSQLiteAppRequestWriteLock acquires SQLite's RESERVED write lock before
// any SELECT inside a write transaction so concurrent writers wait via
// busy_timeout instead of failing immediately with SQLITE_BUSY on a DEFERRED
// SHARED->RESERVED upgrade. Matches store_blobs.go MarkBlobs.
func (s *sqlStore) acquireSQLiteAppRequestWriteLock(ctx context.Context, tx *sql.Tx) error {
	if s.dialect != dialectSQLite {
		return nil
	}
	if _, err := tx.ExecContext(ctx, `UPDATE artifact_app_requests SET revision = revision WHERE id = ?`, ""); err != nil {
		return fmt.Errorf("artifacts: acquire sqlite app request write lock: %w", err)
	}
	return nil
}

// ClaimNextAppRequest implements Store. It serializes competing claims per
// target agent (Postgres transaction advisory lock / SQLite write tx) and
// enforces at most one active claimed head per target.
func (s *sqlStore) ClaimNextAppRequest(ctx context.Context, targetAgentID, runID, brokerID string, leaseTTL time.Duration, now time.Time) (*AppRequest, error) {
	if now.IsZero() {
		now = time.Now()
	}
	now = now.UTC().Truncate(time.Microsecond)
	if leaseTTL <= 0 {
		leaseTTL = AppRequestLeaseTTL
	}

	tx, err := txdiag.BeginTx(ctx, s.db, nil)
	if err != nil {
		return nil, fmt.Errorf("artifacts: begin claim app request: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	if s.dialect == dialectPostgres {
		if _, err := tx.ExecContext(ctx, "SELECT pg_advisory_xact_lock($1)", appTargetAdvisoryLockKey(targetAgentID)); err != nil {
			return nil, fmt.Errorf("artifacts: lock app target: %w", err)
		}
	} else if err := s.acquireSQLiteAppRequestWriteLock(ctx, tx); err != nil {
		return nil, err
	}

	at := s.timeArg(now)
	var activeClaims int
	if err := tx.QueryRowContext(ctx, s.rebind(`SELECT COUNT(*) FROM artifact_app_requests
		WHERE target_agent_id = ? AND state = ? AND lease_until > ?`),
		targetAgentID, AppRequestStateClaimed, at).Scan(&activeClaims); err != nil {
		return nil, fmt.Errorf("artifacts: check active app claims: %w", err)
	}
	if activeClaims > 0 {
		return nil, nil
	}

	req, err := scanAppRequest(tx.QueryRowContext(ctx, s.rebind(
		`SELECT `+appRequestSelectCols+`
		FROM artifact_app_requests r
		JOIN artifact_app_versions v ON v.version_id = r.version_id
		WHERE r.target_agent_id = ? AND r.state = ? AND r.deadline > ?
			AND (r.next_attempt_at IS NULL OR r.next_attempt_at <= ?)
		ORDER BY r.created_at ASC, r.id ASC
		LIMIT 1`),
		targetAgentID, AppRequestStateQueued, at, at))
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("artifacts: select next app request: %w", err)
	}

	leaseID := uuid.NewString()
	leaseUntil := now.Add(leaseTTL)
	res, err := tx.ExecContext(ctx, s.rebind(`UPDATE artifact_app_requests
		SET state = ?, revision = revision + 1,
			lease_id = ?, lease_until = ?, next_attempt_at = NULL,
			claim_run_id = ?, claim_broker_id = ?,
			relay_lease_id = NULL, relay_started_at = NULL
		WHERE id = ? AND state = ? AND revision = ?`),
		AppRequestStateClaimed,
		leaseID, s.timeArg(leaseUntil),
		nullString(runID), nullString(brokerID),
		req.ID, AppRequestStateQueued, req.Revision)
	if err != nil {
		return nil, fmt.Errorf("artifacts: claim app request: %w", err)
	}
	n, err := res.RowsAffected()
	if err != nil || n != 1 {
		return nil, nil
	}

	if err := commit(tx); err != nil {
		return nil, err
	}
	req.State = AppRequestStateClaimed
	req.Revision++
	req.LeaseID = leaseID
	req.LeaseUntil = &leaseUntil
	req.NextAttemptAt = nil
	req.ClaimRunID = runID
	req.ClaimBrokerID = brokerID
	req.RelayLeaseID = ""
	req.RelayStartedAt = nil
	return req, nil
}

// MarkAppRequestSent implements Store. When expectedRevision > 0 it enforces
// exact revision CAS in addition to the active lease fence; when 0 it fences
// on the active claimed lease so post-dispatch completion remains safe even
// after intermediate relay reservation increments revision.
func (s *sqlStore) MarkAppRequestSent(ctx context.Context, requestID, leaseID string, expectedRevision int, now time.Time) (bool, error) {
	if leaseID == "" {
		return false, nil
	}
	if now.IsZero() {
		now = time.Now()
	}
	now = now.UTC().Truncate(time.Microsecond)
	q := `UPDATE artifact_app_requests
		SET state = ?, revision = revision + 1
		WHERE id = ? AND state = ? AND lease_id = ? AND deadline > ?`
	args := []any{AppRequestStateSent, requestID, AppRequestStateClaimed, leaseID, s.timeArg(now)}
	if expectedRevision > 0 {
		q += ` AND revision = ?`
		args = append(args, expectedRevision)
	}
	res, err := s.db.ExecContext(ctx, s.rebind(q), args...)
	if err != nil {
		return false, fmt.Errorf("artifacts: mark app request sent: %w", err)
	}
	n, err := res.RowsAffected()
	return n == 1, err
}

// DeferAppRequestClaim implements Store. It returns a claimed request back to
// queued without charging an attempt (used for active holds or proven pre-send
// unavailability), fenced on the active claimed lease.
func (s *sqlStore) DeferAppRequestClaim(ctx context.Context, requestID, leaseID string, nextAttemptAt time.Time) (bool, error) {
	if leaseID == "" {
		return false, nil
	}
	nextAt := nextAttemptAt.UTC().Truncate(time.Microsecond)
	res, err := s.db.ExecContext(ctx, s.rebind(`UPDATE artifact_app_requests
		SET state = ?, revision = revision + 1,
			lease_id = NULL, lease_until = NULL,
			claim_run_id = NULL, claim_broker_id = NULL,
			relay_lease_id = NULL, relay_started_at = NULL,
			next_attempt_at = ?
		WHERE id = ? AND state = ? AND lease_id = ?`),
		AppRequestStateQueued, s.timeArg(nextAt),
		requestID, AppRequestStateClaimed, leaseID)
	if err != nil {
		return false, fmt.Errorf("artifacts: defer app request claim: %w", err)
	}
	n, err := res.RowsAffected()
	return n == 1, err
}

// RecordAppRequestAmbiguousAttempt implements Store. It charges one attempt
// against a claimed lease (regardless of intermediate relay reservation
// revision increments) and either requeues with backoff or transitions to
// failed(delivery_failed) once maxAttempts is reached or the deadline passed.
func (s *sqlStore) RecordAppRequestAmbiguousAttempt(ctx context.Context, requestID, leaseID string, maxAttempts int, nextAttemptAt, now time.Time) (bool, bool, error) {
	if leaseID == "" {
		return false, false, nil
	}
	if now.IsZero() {
		now = time.Now()
	}
	now = now.UTC().Truncate(time.Microsecond)
	if maxAttempts <= 0 {
		maxAttempts = AppRequestMaxAmbiguousAttempts
	}

	tx, err := txdiag.BeginTx(ctx, s.db, nil)
	if err != nil {
		return false, false, fmt.Errorf("artifacts: begin ambiguous app attempt: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	if err := s.acquireSQLiteAppRequestWriteLock(ctx, tx); err != nil {
		return false, false, err
	}

	var (
		state        string
		rev          int
		attemptCount int
		curLease     sql.NullString
		deadline     dbTime
	)
	q := `SELECT state, revision, attempt_count, lease_id, deadline
		FROM artifact_app_requests WHERE id = ?`
	if s.dialect == dialectPostgres {
		q += ` FOR UPDATE`
	}
	err = tx.QueryRowContext(ctx, s.rebind(q), requestID).Scan(
		&state, &rev, &attemptCount, &curLease, &deadline)
	if errors.Is(err, sql.ErrNoRows) {
		return false, false, nil
	}
	if err != nil {
		return false, false, fmt.Errorf("artifacts: read app request for ambiguous attempt: %w", err)
	}
	if state != AppRequestStateClaimed || !curLease.Valid || curLease.String != leaseID {
		return false, false, nil
	}

	nextAttempt := attemptCount + 1
	if !deadline.Time.After(now) {
		res, err := tx.ExecContext(ctx, s.rebind(`UPDATE artifact_app_requests
			SET state = ?, error_code = ?, completed_at = ?, attempt_count = ?,
				lease_id = NULL, lease_until = NULL, next_attempt_at = NULL,
				claim_run_id = NULL, claim_broker_id = NULL,
				relay_lease_id = NULL, relay_started_at = NULL,
				revision = revision + 1
			WHERE id = ? AND state = ? AND lease_id = ? AND revision = ?`),
			AppRequestStateExpired, AppErrorExpired, s.timeArg(now), nextAttempt,
			requestID, AppRequestStateClaimed, leaseID, rev)
		if err != nil {
			return false, false, fmt.Errorf("artifacts: expire app request on ambiguous attempt: %w", err)
		}
		n, err := res.RowsAffected()
		if err != nil || n != 1 {
			return false, false, err
		}
		return true, true, commit(tx)
	}

	if nextAttempt >= maxAttempts {
		res, err := tx.ExecContext(ctx, s.rebind(`UPDATE artifact_app_requests
			SET state = ?, error_code = ?, completed_at = ?, attempt_count = ?,
				lease_id = NULL, lease_until = NULL, next_attempt_at = NULL,
				claim_run_id = NULL, claim_broker_id = NULL,
				relay_lease_id = NULL, relay_started_at = NULL,
				revision = revision + 1
			WHERE id = ? AND state = ? AND lease_id = ? AND revision = ?`),
			AppRequestStateFailed, AppErrorDeliveryFailed, s.timeArg(now), nextAttempt,
			requestID, AppRequestStateClaimed, leaseID, rev)
		if err != nil {
			return false, false, fmt.Errorf("artifacts: fail app request on max attempts: %w", err)
		}
		n, err := res.RowsAffected()
		if err != nil || n != 1 {
			return false, false, err
		}
		return true, true, commit(tx)
	}

	if nextAttemptAt.IsZero() {
		nextAttemptAt = now.Add(appRetryBackoff(nextAttempt))
	}
	res, err := tx.ExecContext(ctx, s.rebind(`UPDATE artifact_app_requests
		SET state = ?, attempt_count = ?,
			lease_id = NULL, lease_until = NULL,
			claim_run_id = NULL, claim_broker_id = NULL,
			relay_lease_id = NULL, relay_started_at = NULL,
			next_attempt_at = ?,
			revision = revision + 1
		WHERE id = ? AND state = ? AND lease_id = ? AND revision = ?`),
		AppRequestStateQueued, nextAttempt, s.timeArg(nextAttemptAt.UTC().Truncate(time.Microsecond)),
		requestID, AppRequestStateClaimed, leaseID, rev)
	if err != nil {
		return false, false, fmt.Errorf("artifacts: requeue app request on ambiguous attempt: %w", err)
	}
	n, err := res.RowsAffected()
	if err != nil || n != 1 {
		return false, false, err
	}
	return false, true, commit(tx)
}

// FailClaimedAppRequest implements Store. It transitions a claimed request
// under leaseID to failed(errorCode), clearing lease and relay state without
// requiring the pre-relay claim revision.
func (s *sqlStore) FailClaimedAppRequest(ctx context.Context, requestID, leaseID, errorCode string, now time.Time) (bool, error) {
	if leaseID == "" {
		return false, nil
	}
	if now.IsZero() {
		now = time.Now()
	}
	now = now.UTC().Truncate(time.Microsecond)
	res, err := s.db.ExecContext(ctx, s.rebind(`UPDATE artifact_app_requests
		SET state = ?, error_code = ?, completed_at = ?,
			lease_id = NULL, lease_until = NULL, next_attempt_at = NULL,
			claim_run_id = NULL, claim_broker_id = NULL,
			relay_lease_id = NULL, relay_started_at = NULL,
			revision = revision + 1
		WHERE id = ? AND state = ? AND lease_id = ?`),
		AppRequestStateFailed, nullString(errorCode), s.timeArg(now),
		requestID, AppRequestStateClaimed, leaseID)
	if err != nil {
		return false, fmt.Errorf("artifacts: fail claimed app request: %w", err)
	}
	n, err := res.RowsAffected()
	return n == 1, err
}

// FailOrCancelAppRequest implements Store.
func (s *sqlStore) FailOrCancelAppRequest(ctx context.Context, requestID string, expectedRevision int, state, errorCode string, now time.Time) (bool, error) {
	if now.IsZero() {
		now = time.Now()
	}
	now = now.UTC().Truncate(time.Microsecond)
	q := `UPDATE artifact_app_requests
		SET state = ?, error_code = ?, completed_at = ?,
			lease_id = NULL, lease_until = NULL, next_attempt_at = NULL,
			claim_run_id = NULL, claim_broker_id = NULL,
			relay_lease_id = NULL, relay_started_at = NULL,
			revision = revision + 1
		WHERE id = ? AND state IN (?, ?, ?)`
	args := []any{state, nullString(errorCode), s.timeArg(now), requestID,
		AppRequestStateQueued, AppRequestStateClaimed, AppRequestStateSent}
	if expectedRevision > 0 {
		q += ` AND revision = ?`
		args = append(args, expectedRevision)
	}
	res, err := s.db.ExecContext(ctx, s.rebind(q), args...)
	if err != nil {
		return false, fmt.Errorf("artifacts: fail/cancel app request: %w", err)
	}
	n, err := res.RowsAffected()
	return n == 1, err
}

// ReserveAppRequestRelay implements Store. It atomically reserves relay_lease_id
// once for a claimed lease, returning ErrAppRelayInFlight on duplicate in-flight
// callbacks and alreadySent=true when the matching delivery was already sent or
// answered.
func (s *sqlStore) ReserveAppRequestRelay(ctx context.Context, requestID, deliveryID, leaseID, brokerID, runID string, now time.Time) (alreadySent bool, newRev int, err error) {
	if now.IsZero() {
		now = time.Now()
	}
	now = now.UTC().Truncate(time.Microsecond)

	tx, err := txdiag.BeginTx(ctx, s.db, nil)
	if err != nil {
		return false, 0, fmt.Errorf("artifacts: begin reserve app relay: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	if err := s.acquireSQLiteAppRequestWriteLock(ctx, tx); err != nil {
		return false, 0, err
	}

	var (
		state       string
		rev         int
		curDelivery string
		curLease    sql.NullString
		curBroker   sql.NullString
		curRun      sql.NullString
		curRelay    sql.NullString
		leaseUntil  dbTime
		deadline    dbTime
	)
	reserveQ := `SELECT state, revision, delivery_id, lease_id, claim_broker_id, claim_run_id, relay_lease_id, lease_until, deadline
		FROM artifact_app_requests WHERE id = ?`
	if s.dialect == dialectPostgres {
		reserveQ += ` FOR UPDATE`
	}
	err = tx.QueryRowContext(ctx, s.rebind(reserveQ), requestID).Scan(
		&state, &rev, &curDelivery, &curLease, &curBroker, &curRun, &curRelay, &leaseUntil, &deadline)
	if errors.Is(err, sql.ErrNoRows) {
		return false, 0, ErrNotFound
	}
	if err != nil {
		return false, 0, fmt.Errorf("artifacts: read app request for relay reserve: %w", err)
	}
	if curDelivery != deliveryID {
		return false, 0, ErrConflict
	}
	if state == AppRequestStateSent || state == AppRequestStateCompleted {
		return true, rev, nil
	}
	if state != AppRequestStateClaimed || !curLease.Valid || curLease.String != leaseID {
		return false, 0, ErrConflict
	}
	if curBroker.String != brokerID || curRun.String != runID {
		return false, 0, ErrConflict
	}
	if !deadline.Time.After(now) || !leaseUntil.Valid || !leaseUntil.Time.After(now) {
		return false, 0, ErrAppRequestExpired
	}
	if curRelay.Valid && curRelay.String == leaseID {
		return false, 0, ErrAppRelayInFlight
	}

	res, err := tx.ExecContext(ctx, s.rebind(`UPDATE artifact_app_requests
		SET relay_lease_id = ?, relay_started_at = ?, revision = revision + 1
		WHERE id = ? AND state = ? AND lease_id = ? AND revision = ? AND relay_lease_id IS NULL`),
		leaseID, s.timeArg(now), requestID, AppRequestStateClaimed, leaseID, rev)
	if err != nil {
		return false, 0, fmt.Errorf("artifacts: reserve app relay: %w", err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return false, 0, err
	}
	if n != 1 {
		return false, 0, ErrConflict
	}
	if err := commit(tx); err != nil {
		return false, 0, err
	}
	return false, rev + 1, nil
}

// FetchAppRequestForOwner implements Store. A fetch while claimed atomically
// marks sent under revision CAS to suppress retries. If recovery races and
// wins, this returns ErrConflict.
func (s *sqlStore) FetchAppRequestForOwner(ctx context.Context, artifactID, requestID, ownerAgentID string, now time.Time) (*AppRequest, error) {
	if now.IsZero() {
		now = time.Now()
	}
	now = now.UTC().Truncate(time.Microsecond)

	tx, err := txdiag.BeginTx(ctx, s.db, nil)
	if err != nil {
		return nil, fmt.Errorf("artifacts: begin owner fetch app request: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	if err := s.acquireSQLiteAppRequestWriteLock(ctx, tx); err != nil {
		return nil, err
	}

	fetchQ := `SELECT ` + appRequestSelectCols + `
		FROM artifact_app_requests r
		JOIN artifact_app_versions v ON v.version_id = r.version_id
		WHERE r.artifact_id = ? AND r.id = ? AND r.target_agent_id = ?`
	if s.dialect == dialectPostgres {
		fetchQ += ` FOR UPDATE OF r`
	}
	req, err := scanAppRequest(tx.QueryRowContext(ctx, s.rebind(fetchQ),
		artifactID, requestID, ownerAgentID))
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, fmt.Errorf("artifacts: owner fetch app request: %w", err)
	}
	if IsTerminalAppRequestState(req.State) {
		if err := commit(tx); err != nil {
			return nil, err
		}
		return req, nil
	}
	if !req.Deadline.After(now) {
		return nil, ErrAppRequestExpired
	}
	if req.State == AppRequestStateQueued {
		return nil, ErrConflict
	}
	if req.State == AppRequestStateClaimed {
		res, err := tx.ExecContext(ctx, s.rebind(`UPDATE artifact_app_requests
			SET state = ?, revision = revision + 1
			WHERE id = ? AND state = ? AND revision = ? AND deadline > ?`),
			AppRequestStateSent, req.ID, AppRequestStateClaimed, req.Revision, s.timeArg(now))
		if err != nil {
			return nil, fmt.Errorf("artifacts: mark app request sent on fetch: %w", err)
		}
		n, err := res.RowsAffected()
		if err != nil {
			return nil, err
		}
		if n != 1 {
			return nil, ErrConflict
		}
		req.State = AppRequestStateSent
		req.Revision++
	}
	if err := commit(tx); err != nil {
		return nil, err
	}
	return req, nil
}

// RespondAppRequest implements Store. First valid answer wins from claimed/sent
// before deadline; identical authorized replay returns (req, true, nil);
// conflicting terminal content returns ErrConflict.
func (s *sqlStore) RespondAppRequest(ctx context.Context, artifactID, requestID, ownerAgentID, canonicalResultJSON, errorCode, responseDigest string, now time.Time) (*AppRequest, bool, error) {
	return s.RespondAppRequestWithState(ctx, artifactID, requestID, ownerAgentID, canonicalResultJSON, errorCode, responseDigest, nil, now)
}

// RespondAppRequestWithState implements Store. When stateWrite is non-nil, it
// acquires the artifact write lock first (preserving artifact -> version ->
// request lock order), verifies that existing.VersionID is still the artifact's
// current ready enabled app version (SEC-12473-2), and atomically upserts
// artifact_app_state in the same transaction as completing the request.
func (s *sqlStore) RespondAppRequestWithState(ctx context.Context, artifactID, requestID, ownerAgentID, canonicalResultJSON, errorCode, responseDigest string, stateWrite *AppStateWrite, now time.Time) (*AppRequest, bool, error) {
	if now.IsZero() {
		now = time.Now()
	}
	now = now.UTC().Truncate(time.Microsecond)

	tx, err := txdiag.BeginTx(ctx, s.db, nil)
	if err != nil {
		return nil, false, fmt.Errorf("artifacts: begin respond app request: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	if stateWrite != nil {
		// Lock artifact row first (artifact -> version -> request lock order;
		// also acquires SQLite write intent before any reads).
		res, err := tx.ExecContext(ctx, s.rebind(`UPDATE artifact SET updated_at = updated_at WHERE id = ? AND deleted_at IS NULL`), artifactID)
		if err != nil {
			return nil, false, fmt.Errorf("artifacts: lock artifact for app respond: %w", err)
		}
		if n, err := res.RowsAffected(); err != nil || n != 1 {
			return nil, false, ErrNotFound
		}
	} else {
		if err := s.acquireSQLiteAppRequestWriteLock(ctx, tx); err != nil {
			return nil, false, err
		}
	}

	q := `SELECT ` + appRequestSelectCols + `
		FROM artifact_app_requests r
		JOIN artifact_app_versions v ON v.version_id = r.version_id
		WHERE r.artifact_id = ? AND r.id = ? AND r.target_agent_id = ?`
	if s.dialect == dialectPostgres {
		q += ` FOR UPDATE OF r`
	}
	req, err := scanAppRequest(tx.QueryRowContext(ctx, s.rebind(q), artifactID, requestID, ownerAgentID))
	if errors.Is(err, sql.ErrNoRows) {
		return nil, false, ErrNotFound
	}
	if err != nil {
		return nil, false, fmt.Errorf("artifacts: read app request for respond: %w", err)
	}

	if IsTerminalAppRequestState(req.State) {
		if req.ResponseDigest != "" && req.ResponseDigest == responseDigest {
			if err := commit(tx); err != nil {
				return nil, false, err
			}
			return req, true, nil
		}
		return nil, false, ErrConflict
	}
	if !req.Deadline.After(now) {
		return nil, false, ErrAppRequestExpired
	}
	if req.State != AppRequestStateClaimed && req.State != AppRequestStateSent {
		return nil, false, ErrConflict
	}

	var scopeKey string
	if stateWrite != nil {
		// SEC-12473-2: require existing.VersionID to match the artifact's
		// current ready enabled app version under the artifact write lock.
		var currentSeq sql.NullInt64
		if err := tx.QueryRowContext(ctx, s.rebind(`SELECT current_seq FROM artifact WHERE id = ? AND deleted_at IS NULL`), artifactID).Scan(&currentSeq); err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				return nil, false, ErrNotFound
			}
			return nil, false, fmt.Errorf("artifacts: read current_seq for app respond state: %w", err)
		}
		if !currentSeq.Valid || currentSeq.Int64 <= 0 {
			return nil, false, ErrAppVersionStale
		}
		var (
			curVersionID string
			curDisabled  dbTime
			curOwner     string
		)
		err := tx.QueryRowContext(ctx, s.rebind(`SELECT version_id, disabled_at, owner_agent_id
			FROM artifact_app_versions WHERE artifact_id = ? AND seq = ?`), artifactID, int(currentSeq.Int64)).Scan(&curVersionID, &curDisabled, &curOwner)
		if errors.Is(err, sql.ErrNoRows) {
			return nil, false, ErrAppVersionStale
		}
		if err != nil {
			return nil, false, fmt.Errorf("artifacts: read current app version for respond state: %w", err)
		}
		if curDisabled.Valid || curOwner != ownerAgentID {
			return nil, false, ErrAppVersionDisabled
		}
		if curVersionID != req.VersionID || (stateWrite.ExpectedVersionID != "" && curVersionID != stateWrite.ExpectedVersionID) {
			return nil, false, ErrAppVersionStale
		}
		switch stateWrite.Scope {
		case AppStateScopeShared:
			scopeKey = ""
		case AppStateScopeViewer:
			scopeKey = req.ViewerID
		default:
			return nil, false, ErrAppStateNotConfigured
		}
	}

	nextState := AppRequestStateCompleted
	if canonicalResultJSON == "" {
		nextState = AppRequestStateFailed
	}
	at := s.timeArg(now)
	res, err := tx.ExecContext(ctx, s.rebind(`UPDATE artifact_app_requests
		SET state = ?, result_json = ?, error_code = ?, response_digest = ?,
			completed_at = ?,
			lease_id = NULL, lease_until = NULL, next_attempt_at = NULL,
			claim_run_id = NULL, claim_broker_id = NULL,
			relay_lease_id = NULL, relay_started_at = NULL,
			revision = revision + 1
		WHERE id = ? AND state IN (?, ?) AND revision = ? AND deadline > ?`),
		nextState, nullString(canonicalResultJSON), nullString(errorCode), responseDigest,
		at, req.ID, AppRequestStateClaimed, AppRequestStateSent, req.Revision, at)
	if err != nil {
		return nil, false, fmt.Errorf("artifacts: update app request response: %w", err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return nil, false, err
	}
	if n != 1 {
		return nil, false, ErrConflict
	}

	if stateWrite != nil {
		if _, err := tx.ExecContext(ctx, s.rebind(`INSERT INTO artifact_app_state (artifact_id, scope_key, state_json, revision, updated_at)
			VALUES (?, ?, ?, 1, ?)
			ON CONFLICT (artifact_id, scope_key) DO UPDATE
			SET state_json = excluded.state_json,
				revision = artifact_app_state.revision + 1,
				updated_at = excluded.updated_at`),
			artifactID, scopeKey, stateWrite.CanonicalStateJSON, at); err != nil {
			return nil, false, fmt.Errorf("artifacts: upsert app state on respond: %w", err)
		}
	}

	if err := commit(tx); err != nil {
		return nil, false, err
	}
	req.State = nextState
	req.ResultJSON = canonicalResultJSON
	req.ErrorCode = errorCode
	req.ResponseDigest = responseDigest
	req.CompletedAt = &now
	req.LeaseID = ""
	req.LeaseUntil = nil
	req.NextAttemptAt = nil
	req.ClaimRunID = ""
	req.ClaimBrokerID = ""
	req.RelayLeaseID = ""
	req.RelayStartedAt = nil
	req.Revision++
	return req, false, nil
}

// GetAppState implements Store. Returns ErrNotFound when no snapshot exists
// for (artifactID, scopeKey).
func (s *sqlStore) GetAppState(ctx context.Context, artifactID, scopeKey string) (*AppState, error) {
	var (
		st        AppState
		updatedAt dbTime
	)
	err := s.db.QueryRowContext(ctx, s.rebind(`SELECT artifact_id, scope_key, state_json, revision, updated_at
		FROM artifact_app_state WHERE artifact_id = ? AND scope_key = ?`), artifactID, scopeKey).Scan(
		&st.ArtifactID, &st.ScopeKey, &st.StateJSON, &st.Revision, &updatedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, fmt.Errorf("artifacts: get app state: %w", err)
	}
	st.UpdatedAt = updatedAt.Time
	return &st, nil
}

// PutSharedAppState implements Store. Acquires the artifact write lock,
// verifies the current ready app version is enabled and declares
// state.scope == "shared", validates rawStateMap against the current version's
// state.fields via ValidateAppStatePayloadMap, and upserts (artifactID, ”).
func (s *sqlStore) PutSharedAppState(ctx context.Context, artifactID, ownerAgentID, projectID string, rawStateMap map[string]any, now time.Time) (*AppState, error) {
	if now.IsZero() {
		now = time.Now()
	}
	now = now.UTC().Truncate(time.Microsecond)

	tx, err := txdiag.BeginTx(ctx, s.db, nil)
	if err != nil {
		return nil, fmt.Errorf("artifacts: begin put shared app state: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	res, err := tx.ExecContext(ctx, s.rebind(`UPDATE artifact SET updated_at = updated_at WHERE id = ? AND deleted_at IS NULL`), artifactID)
	if err != nil {
		return nil, fmt.Errorf("artifacts: lock artifact for put app state: %w", err)
	}
	if n, err := res.RowsAffected(); err != nil || n != 1 {
		return nil, ErrNotFound
	}

	var (
		scopeKind, scopeRef, ownerKind, ownerRef string
		currentSeq                               sql.NullInt64
	)
	if err := tx.QueryRowContext(ctx, s.rebind(`SELECT scope_kind, scope_ref, owner_kind, owner_ref, current_seq
		FROM artifact WHERE id = ? AND deleted_at IS NULL`), artifactID).Scan(
		&scopeKind, &scopeRef, &ownerKind, &ownerRef, &currentSeq); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, ErrNotFound
		}
		return nil, fmt.Errorf("artifacts: read artifact for put app state: %w", err)
	}
	if scopeKind != ScopeKindProject || scopeRef != projectID || ownerKind != PrincipalKindAgent || ownerRef != ownerAgentID {
		return nil, ErrAppVersionDisabled
	}
	if !currentSeq.Valid || currentSeq.Int64 <= 0 {
		return nil, ErrAppVersionDisabled
	}

	var (
		appVer     AppVersion
		enabledAt  dbTime
		disabledAt dbTime
	)
	err = tx.QueryRowContext(ctx, s.rebind(`SELECT version_id, artifact_id, seq, project_id, owner_agent_id,
		manifest_digest, contract_json, enabled_at, disabled_at
		FROM artifact_app_versions WHERE artifact_id = ? AND seq = ?`), artifactID, int(currentSeq.Int64)).Scan(
		&appVer.VersionID, &appVer.ArtifactID, &appVer.Seq, &appVer.ProjectID, &appVer.OwnerAgentID,
		&appVer.ManifestDigest, &appVer.ContractJSON, &enabledAt, &disabledAt)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrAppVersionDisabled
	}
	if err != nil {
		return nil, fmt.Errorf("artifacts: read app version for put app state: %w", err)
	}
	appVer.EnabledAt = enabledAt.Time
	appVer.DisabledAt = disabledAt.ptr()
	if appVer.DisabledAt != nil || appVer.OwnerAgentID != ownerAgentID || appVer.ProjectID != projectID {
		return nil, ErrAppVersionDisabled
	}

	contract, err := appVer.ParseContract()
	if err != nil {
		return nil, err
	}
	if contract.State == nil || contract.State.Scope != AppStateScopeShared {
		return nil, ErrAppStateNotConfigured
	}

	canonical, _, err := ValidateAppStatePayloadMap(rawStateMap, contract.State.Fields)
	if err != nil {
		return nil, err
	}

	at := s.timeArg(now)
	if _, err := tx.ExecContext(ctx, s.rebind(`INSERT INTO artifact_app_state (artifact_id, scope_key, state_json, revision, updated_at)
		VALUES (?, '', ?, 1, ?)
		ON CONFLICT (artifact_id, scope_key) DO UPDATE
		SET state_json = excluded.state_json,
			revision = artifact_app_state.revision + 1,
			updated_at = excluded.updated_at`),
		artifactID, canonical, at); err != nil {
		return nil, fmt.Errorf("artifacts: upsert shared app state: %w", err)
	}

	var rev int
	if err := tx.QueryRowContext(ctx, s.rebind(`SELECT revision FROM artifact_app_state WHERE artifact_id = ? AND scope_key = ''`), artifactID).Scan(&rev); err != nil {
		return nil, fmt.Errorf("artifacts: read shared app state revision: %w", err)
	}
	if err := commit(tx); err != nil {
		return nil, err
	}
	return &AppState{
		ArtifactID: artifactID,
		ScopeKey:   "",
		StateJSON:  canonical,
		Revision:   rev,
		UpdatedAt:  now,
	}, nil
}

// RecoverExpiredAppLeases implements Store. A lease expiry is ambiguous and
// charges one attempt, requeuing with backoff or failing on exhaustion.
func (s *sqlStore) RecoverExpiredAppLeases(ctx context.Context, now time.Time, maxAttempts int, limit int) (int, error) {
	if now.IsZero() {
		now = time.Now()
	}
	now = now.UTC().Truncate(time.Microsecond)
	if maxAttempts <= 0 {
		maxAttempts = AppRequestMaxAmbiguousAttempts
	}
	if limit <= 0 {
		limit = 100
	}

	type expiredLease struct {
		id           string
		leaseID      string
		revision     int
		attemptCount int
	}
	rows, err := s.db.QueryContext(ctx, s.rebind(`SELECT id, lease_id, revision, attempt_count
		FROM artifact_app_requests
		WHERE state = ? AND lease_until IS NOT NULL AND lease_until <= ?
		ORDER BY lease_until ASC, id ASC
		LIMIT ?`), AppRequestStateClaimed, s.timeArg(now), limit)
	if err != nil {
		return 0, fmt.Errorf("artifacts: list expired app leases: %w", err)
	}
	var batch []expiredLease
	for rows.Next() {
		var item expiredLease
		var lid sql.NullString
		if err := rows.Scan(&item.id, &lid, &item.revision, &item.attemptCount); err != nil {
			_ = rows.Close()
			return 0, fmt.Errorf("artifacts: scan expired app lease: %w", err)
		}
		item.leaseID = lid.String
		batch = append(batch, item)
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return 0, fmt.Errorf("artifacts: list expired app leases rows: %w", err)
	}
	_ = rows.Close()

	recovered := 0
	for _, item := range batch {
		nextAt := now.Add(appRetryBackoff(item.attemptCount + 1))
		_, updated, err := s.RecordAppRequestAmbiguousAttempt(ctx, item.id, item.leaseID, maxAttempts, nextAt, now)
		if err != nil {
			return recovered, err
		}
		if updated {
			recovered++
		}
	}
	return recovered, nil
}

// SweepExpiredAppRequests implements Store.
func (s *sqlStore) SweepExpiredAppRequests(ctx context.Context, now time.Time, limit int) (int, error) {
	if now.IsZero() {
		now = time.Now()
	}
	now = now.UTC().Truncate(time.Microsecond)
	if limit <= 0 {
		limit = 100
	}
	type cand struct {
		id  string
		rev int
	}
	at := s.timeArg(now)
	rows, err := s.db.QueryContext(ctx, s.rebind(`SELECT id, revision FROM artifact_app_requests
		WHERE state IN (?, ?, ?) AND deadline <= ?
		ORDER BY deadline ASC, id ASC
		LIMIT ?`), AppRequestStateQueued, AppRequestStateClaimed, AppRequestStateSent, at, limit)
	if err != nil {
		return 0, fmt.Errorf("artifacts: list expired app requests: %w", err)
	}
	var batch []cand
	for rows.Next() {
		var c cand
		if err := rows.Scan(&c.id, &c.rev); err != nil {
			_ = rows.Close()
			return 0, fmt.Errorf("artifacts: scan expired app request: %w", err)
		}
		batch = append(batch, c)
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return 0, fmt.Errorf("artifacts: list expired app requests rows: %w", err)
	}
	_ = rows.Close()

	expired := 0
	for _, c := range batch {
		res, err := s.db.ExecContext(ctx, s.rebind(`UPDATE artifact_app_requests
			SET state = ?, error_code = ?, completed_at = ?,
				lease_id = NULL, lease_until = NULL, next_attempt_at = NULL,
				claim_run_id = NULL, claim_broker_id = NULL,
				relay_lease_id = NULL, relay_started_at = NULL,
				revision = revision + 1
			WHERE id = ? AND state IN (?, ?, ?) AND revision = ? AND deadline <= ?`),
			AppRequestStateExpired, AppErrorExpired, at,
			c.id, AppRequestStateQueued, AppRequestStateClaimed, AppRequestStateSent, c.rev, at)
		if err != nil {
			return expired, fmt.Errorf("artifacts: expire app request %s: %w", c.id, err)
		}
		if n, err := res.RowsAffected(); err == nil && n == 1 {
			expired++
		}
	}
	return expired, nil
}

// ScrubCompletedAppRequests implements Store.
func (s *sqlStore) ScrubCompletedAppRequests(ctx context.Context, cutoff, now time.Time, limit int) (int, error) {
	if now.IsZero() {
		now = time.Now()
	}
	now = now.UTC().Truncate(time.Microsecond)
	cutoff = cutoff.UTC().Truncate(time.Microsecond)
	if limit <= 0 {
		limit = 100
	}
	type cand struct {
		id  string
		rev int
	}
	rows, err := s.db.QueryContext(ctx, s.rebind(`SELECT id, revision FROM artifact_app_requests
		WHERE state IN (?, ?, ?, ?) AND completed_at IS NOT NULL AND completed_at <= ? AND scrubbed_at IS NULL
		ORDER BY completed_at ASC, id ASC
		LIMIT ?`),
		AppRequestStateCompleted, AppRequestStateFailed, AppRequestStateExpired, AppRequestStateCanceled,
		s.timeArg(cutoff), limit)
	if err != nil {
		return 0, fmt.Errorf("artifacts: list scrubbable app requests: %w", err)
	}
	var batch []cand
	for rows.Next() {
		var c cand
		if err := rows.Scan(&c.id, &c.rev); err != nil {
			_ = rows.Close()
			return 0, fmt.Errorf("artifacts: scan scrubbable app request: %w", err)
		}
		batch = append(batch, c)
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return 0, fmt.Errorf("artifacts: list scrubbable app requests rows: %w", err)
	}
	_ = rows.Close()

	scrubbed := 0
	at := s.timeArg(now)
	for _, c := range batch {
		res, err := s.db.ExecContext(ctx, s.rebind(`UPDATE artifact_app_requests
			SET input_json = NULL, result_json = NULL, authority_snapshot = NULL,
				error_code = NULL, scrubbed_at = ?, revision = revision + 1
			WHERE id = ? AND revision = ? AND scrubbed_at IS NULL`),
			at, c.id, c.rev)
		if err != nil {
			return scrubbed, fmt.Errorf("artifacts: scrub app request %s: %w", c.id, err)
		}
		if n, err := res.RowsAffected(); err == nil && n == 1 {
			scrubbed++
		}
	}
	return scrubbed, nil
}

// DeleteOldAppReceipts implements Store.
func (s *sqlStore) DeleteOldAppReceipts(ctx context.Context, cutoff time.Time, limit int) (int, error) {
	cutoff = cutoff.UTC().Truncate(time.Microsecond)
	if limit <= 0 {
		limit = 100
	}
	rows, err := s.db.QueryContext(ctx, s.rebind(`SELECT id FROM artifact_app_requests
		WHERE state IN (?, ?, ?, ?) AND created_at <= ?
		ORDER BY created_at ASC, id ASC
		LIMIT ?`),
		AppRequestStateCompleted, AppRequestStateFailed, AppRequestStateExpired, AppRequestStateCanceled,
		s.timeArg(cutoff), limit)
	if err != nil {
		return 0, fmt.Errorf("artifacts: list old app receipts: %w", err)
	}
	var ids []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			_ = rows.Close()
			return 0, fmt.Errorf("artifacts: scan old app receipt: %w", err)
		}
		ids = append(ids, id)
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return 0, fmt.Errorf("artifacts: list old app receipts rows: %w", err)
	}
	_ = rows.Close()

	deleted := 0
	for _, id := range ids {
		res, err := s.db.ExecContext(ctx, s.rebind(`DELETE FROM artifact_app_requests
			WHERE id = ? AND state IN (?, ?, ?, ?)`),
			id, AppRequestStateCompleted, AppRequestStateFailed, AppRequestStateExpired, AppRequestStateCanceled)
		if err != nil {
			return deleted, fmt.Errorf("artifacts: delete old app receipt %s: %w", id, err)
		}
		if n, err := res.RowsAffected(); err == nil && n == 1 {
			deleted++
		}
	}
	return deleted, nil
}
