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

package hub

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"strconv"
	"strings"
	"time"
	"unicode"

	"github.com/google/uuid"

	"github.com/GoogleCloudPlatform/scion/pkg/hub/jiraapp"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
)

// Stable Jira ASA API error codes.
const (
	ErrCodeJiraSiteNotConfigured     = "jira_site_not_configured"
	ErrCodeJiraASANameConflict       = "asa_name_conflict"
	ErrCodeJiraASAAccountIDConflict  = "asa_account_id_conflict"
	ErrCodeJiraASAAccountIDMismatch  = "asa_account_id_mismatch"
	ErrCodeJiraASAVersionConflict    = "version_conflict"
	ErrCodeJiraASAUpdatedRequired    = "updated_required"
	ErrCodeJiraASAConcurrentUpdate   = "concurrent_update"
	ErrCodeJiraASASecretBackendError = "secret_backend_error"
	ErrCodeJiraASAInUse              = "asa_in_use"
	jiraASAMaxNameLen                = 128
	jiraASAMaxClientIDLen            = 256
	jiraASAMaxSecretLen              = 8192
	jiraASALockWaitTimeout           = 2 * time.Second
	jiraASALockPollInterval          = 25 * time.Millisecond
)

var (
	errJiraASALockBusy = errors.New("concurrent mutation in progress for Atlassian service account")
	// Overridable in tests to exercise commit-deadline expiry without waiting 15s.
	jiraASACommitTimeout       = 15 * time.Second
	jiraASACompensationTimeout = 15 * time.Second
)

// JiraServiceAccountResponse is the API representation of a Hub-pool Atlassian
// service account (ASA). Secret values are never included.
type JiraServiceAccountResponse struct {
	ID                   string                         `json:"id"`
	Name                 string                         `json:"name"`
	ClientID             string                         `json:"client_id"`
	AccountID            string                         `json:"account_id"`
	DisplayName          string                         `json:"display_name"`
	GrantedScopes        []string                       `json:"granted_scopes"`
	MCPKeyPresent        bool                           `json:"mcp_key_present"`
	MCPReadKeyPresent    bool                           `json:"mcp_read_key_present"`
	MCPKeySetAt          *time.Time                     `json:"mcp_key_set_at,omitempty"`
	MCPReadKeySetAt      *time.Time                     `json:"mcp_read_key_set_at,omitempty"`
	Status               store.JiraServiceAccountStatus `json:"status"`
	AssignedProjectCount int                            `json:"assigned_project_count"`
	AssignedProjects     []string                       `json:"assigned_projects"`
	CreatedBy            string                         `json:"created_by,omitempty"`
	Created              time.Time                      `json:"created"`
	Updated              time.Time                      `json:"updated"`
}

// JiraServiceAccountListResponse is the API response for
// GET /api/v1/jira/service-accounts.
type JiraServiceAccountListResponse struct {
	ServiceAccounts []JiraServiceAccountResponse `json:"service_accounts"`
	Total           int                          `json:"total"`
}

// JiraServiceAccountCreateRequest is the request body for
// POST /api/v1/jira/service-accounts.
type JiraServiceAccountCreateRequest struct {
	Name          string `json:"name"`
	ClientID      string `json:"client_id"`
	ClientSecret  string `json:"client_secret"`
	MCPAPIKey     string `json:"mcp_api_key,omitempty"`
	MCPReadAPIKey string `json:"mcp_read_api_key,omitempty"`
}

// JiraServiceAccountUpdateRequest is the request body for
// PUT /api/v1/jira/service-accounts/{id}. Only non-nil fields are modified.
// Updated is required for optimistic concurrency.
type JiraServiceAccountUpdateRequest struct {
	Name               *string    `json:"name,omitempty"`
	ClientID           *string    `json:"client_id,omitempty"`
	ClientSecret       *string    `json:"client_secret,omitempty"`
	MCPAPIKey          *string    `json:"mcp_api_key,omitempty"`
	MCPReadAPIKey      *string    `json:"mcp_read_api_key,omitempty"`
	ClearMCPAPIKey     bool       `json:"clear_mcp_api_key,omitempty"`
	ClearMCPReadAPIKey bool       `json:"clear_mcp_read_api_key,omitempty"`
	Updated            *time.Time `json:"updated,omitempty"`
}

// parseCanonicalJiraASAID parses raw as a UUID (accepting uppercase, braced,
// and urn:uuid forms) and returns its canonical lowercase string form so lock
// keys, store queries, secret keys, and cache invalidations always agree.
func parseCanonicalJiraASAID(raw string) (string, bool) {
	u, err := uuid.Parse(strings.TrimSpace(raw))
	if err != nil {
		return "", false
	}
	return u.String(), true
}

// jiraASACommitContext detaches the credential-and-row commit sequence from
// request cancellation while bounding total commit duration so a client
// disconnect mid-write cannot orphan hub-scoped secrets or leave row presence
// flags out of sync with stored secrets.
func jiraASACommitContext(parent context.Context) (context.Context, context.CancelFunc) {
	return context.WithTimeout(context.WithoutCancel(parent), jiraASACommitTimeout)
}

// jiraASACompensationContext allocates a fresh detached, bounded context for
// rollback and cleanup steps so an expired commit context never prevents
// compensating secret restores or sweeps from completing.
func jiraASACompensationContext(parent context.Context) (context.Context, context.CancelFunc) {
	return context.WithTimeout(context.WithoutCancel(parent), jiraASACompensationTimeout)
}

func (s *Server) jiraASASemaphore(canonicalID string) chan struct{} {
	s.jiraASALocksMu.Lock()
	defer s.jiraASALocksMu.Unlock()
	if s.jiraASALocks == nil {
		s.jiraASALocks = make(map[string]chan struct{})
	}
	sem, ok := s.jiraASALocks[canonicalID]
	if !ok {
		sem = make(chan struct{}, 1)
		s.jiraASALocks[canonicalID] = sem
	}
	return sem
}

// acquireJiraASAMutationLock serializes credential and row mutations for a
// single Atlassian service account across both concurrent goroutines in this
// Hub process (including SQLite) and across multiple Hub replicas on Postgres
// via store.LockJiraASAMutation. Both the in-process semaphore wait and the
// cross-replica advisory lock wait share the same context cancellation and
// bounded jiraASALockWaitTimeout budget, returning errJiraASALockBusy on timeout.
func (s *Server) acquireJiraASAMutationLock(ctx context.Context, canonicalID string) (func(), error) {
	sem := s.jiraASASemaphore(canonicalID)
	deadline := time.NewTimer(jiraASALockWaitTimeout)
	defer deadline.Stop()

	select {
	case sem <- struct{}{}:
	case <-ctx.Done():
		return nil, ctx.Err()
	case <-deadline.C:
		return nil, errJiraASALockBusy
	}

	releaseLocal := func() { <-sem }

	locker, ok := s.store.(store.AdvisoryLocker)
	if !ok {
		return releaseLocal, nil
	}

	objID := store.StableProjectHash(canonicalID)
	for {
		acquired, releaseAdvisory, err := locker.TryAdvisoryLockObject(ctx, store.LockJiraASAMutation, objID)
		if err != nil {
			releaseLocal()
			return nil, fmt.Errorf("acquire jira Atlassian service account advisory lock: %w", err)
		}
		if acquired {
			return func() {
				if releaseErr := releaseAdvisory(); releaseErr != nil {
					slog.Warn("Failed to release Jira Atlassian service account advisory lock", "asa_id", canonicalID, "error", releaseErr)
				}
				releaseLocal()
			}, nil
		}
		_ = releaseAdvisory()

		select {
		case <-ctx.Done():
			releaseLocal()
			return nil, ctx.Err()
		case <-deadline.C:
			releaseLocal()
			return nil, errJiraASALockBusy
		case <-time.After(jiraASALockPollInterval):
		}
	}
}

type jiraASACommitMode int

const (
	jiraASACommitCreate jiraASACommitMode = iota
	jiraASACommitUpdate
	jiraASACommitDelete
)

type jiraASASecretMutation struct {
	field  string
	delete bool
	value  string
}

type jiraASASecretSnapshot struct {
	field   string
	present bool
	value   string
}

type jiraASACommitPlan struct {
	mode       jiraASACommitMode
	asaID      string
	userID     string
	mutations  []jiraASASecretMutation
	rowMissing bool // for modeDelete: sweep residual secrets only, then return ErrNotFound
	rowCommit  func(opCtx context.Context) error
	postCommit func(opCtx context.Context) // optional non-fatal follow-up (e.g. status write)
}

type jiraASACommitStage int

const (
	jiraASAStageNone jiraASACommitStage = iota
	jiraASAStageSnapshot
	jiraASAStageSecret
	jiraASAStageRow
)

type jiraASACommitError struct {
	stage jiraASACommitStage
	field string
	err   error
}

func (e *jiraASACommitError) Error() string { return e.err.Error() }
func (e *jiraASACommitError) Unwrap() error { return e.err }

// commitJiraASAMutation executes the secret-backend and store-row commit
// sequence for Atlassian service account create, update, and delete on a
// detached, bounded context (jiraASACommitContext), running every compensating
// cleanup or restore step on a fresh detached, bounded context
// (jiraASACompensationContext) so commit-deadline expiry never aborts rollback.
//
// Guarantees:
//   - External Atlassian/MCP probes run on the request context before entering
//     this helper. Once the first secret write/delete begins, client disconnect
//     or request cancellation cannot abort the remaining secret writes, the row
//     commit, or compensating rollback.
//   - Create: writes all secrets then inserts the row. Any secret or row
//     failure (including commit-context deadline expiry) runs
//     DeleteAllJiraASASecrets on a fresh compensation context so no secret
//     exists without a row.
//   - Update (called under acquireJiraASAMutationLock after re-read & OCC):
//     invalidates the minter cache before the first secret write and again
//     after commit; snapshots every mutated secret before touching the backend
//     (any non-NotFound snapshot error aborts before any mutation) and records
//     each field's snapshot in the restore set before attempting its write so
//     even a backend that persists then returns an error is restored. Any
//     secret write or row commit failure restores mutated secrets in reverse
//     order on a fresh compensation context (or runs DeleteAllJiraASASecrets if
//     the row disappeared with ErrNotFound), keeping mcp_*_present flags aligned
//     with stored keys and preserving client_secret on failed updates.
//   - Delete (called under acquireJiraASAMutationLock): invalidates the minter
//     cache before and after; executes rowCommit FIRST (inside a transaction
//     that locks the ASA row, checks/deletes links, and deletes the ASA row)
//     so a refused delete (409 asa_in_use) or DB failure NEVER wipes secrets
//     from a still-live ASA. Only after the DB row is gone does it sweep all
//     jira.asa.<id>.* secrets; if that sweep fails, the failure is logged with
//     asa_id and returned (500), and retrying DELETE /api/v1/jira/service-accounts/{id}
//     hits the rowMissing path and sweeps any residual secrets idempotently.
//   - Residual cases:
//     1. Compensation itself fails because the secret backend is unavailable:
//     logged with asa_id and field and the primary error is returned. For
//     update and delete, retrying PUT or DELETE (which sweeps all keys even
//     on 404) recovers consistency once the backend returns; for create,
//     DELETE /api/v1/jira/service-accounts/{id} with the logged asa_id
//     sweeps leftover keys.
//     2. Process restart between secret writes and row insert on POST: leaves
//     orphan secrets without a row; recovered by DELETE with the asa_id logged
//     before the first secret write (a periodic orphan sweep is planned for a
//     later phase).
func (s *Server) commitJiraASAMutation(reqCtx context.Context, plan jiraASACommitPlan) error {
	opCtx, cancel := jiraASACommitContext(reqCtx)
	defer cancel()

	switch plan.mode {
	case jiraASACommitCreate:
		for _, m := range plan.mutations {
			if err := s.SetJiraASASecret(opCtx, plan.asaID, m.field, m.value, plan.userID); err != nil {
				compCtx, compCancel := jiraASACompensationContext(reqCtx)
				if delErr := s.DeleteAllJiraASASecrets(compCtx, plan.asaID); delErr != nil {
					slog.Error("Failed to clean up Jira Atlassian service account secrets after secret write failure",
						"asa_id", plan.asaID, "field", m.field, "error", delErr)
				}
				compCancel()
				return &jiraASACommitError{stage: jiraASAStageSecret, field: m.field, err: err}
			}
		}
		if err := plan.rowCommit(opCtx); err != nil {
			compCtx, compCancel := jiraASACompensationContext(reqCtx)
			if delErr := s.DeleteAllJiraASASecrets(compCtx, plan.asaID); delErr != nil {
				slog.Error("Failed to clean up Jira Atlassian service account secrets after row create failure",
					"asa_id", plan.asaID, "error", delErr)
			}
			compCancel()
			return &jiraASACommitError{stage: jiraASAStageRow, err: err}
		}
		return nil

	case jiraASACommitUpdate:
		snaps := make([]jiraASASecretSnapshot, 0, len(plan.mutations))
		for _, m := range plan.mutations {
			snap, err := s.snapshotJiraASASecret(opCtx, plan.asaID, m.field)
			if err != nil {
				return &jiraASACommitError{stage: jiraASAStageSnapshot, field: m.field, err: err}
			}
			snaps = append(snaps, snap)
		}

		// Invalidate before the first secret write so an in-flight minter holding
		// the previous credentials cannot pass its generation check and overwrite
		// this rotation's status.
		s.InvalidateJiraASACache(plan.asaID)

		var applied []jiraASASecretSnapshot
		for i, m := range plan.mutations {
			// Register the field's prior snapshot BEFORE attempting the write so a
			// backend that persists and then returns an error/timeout is restored.
			applied = append(applied, snaps[i])
			var err error
			if m.delete {
				err = s.DeleteJiraASASecret(opCtx, plan.asaID, m.field)
			} else {
				err = s.SetJiraASASecret(opCtx, plan.asaID, m.field, m.value, plan.userID)
			}
			if err != nil {
				compCtx, compCancel := jiraASACompensationContext(reqCtx)
				s.restoreJiraASASecrets(compCtx, plan.asaID, plan.userID, applied)
				compCancel()
				return &jiraASACommitError{stage: jiraASAStageSecret, field: m.field, err: err}
			}
		}

		if err := plan.rowCommit(opCtx); err != nil {
			compCtx, compCancel := jiraASACompensationContext(reqCtx)
			if errors.Is(err, store.ErrNotFound) {
				if delErr := s.DeleteAllJiraASASecrets(compCtx, plan.asaID); delErr != nil {
					slog.Error("Failed to clean up Jira Atlassian service account secrets after row ErrNotFound",
						"asa_id", plan.asaID, "error", delErr)
				}
			} else {
				s.restoreJiraASASecrets(compCtx, plan.asaID, plan.userID, applied)
			}
			compCancel()
			return &jiraASACommitError{stage: jiraASAStageRow, err: err}
		}

		if plan.postCommit != nil {
			plan.postCommit(opCtx)
		}
		s.InvalidateJiraASACache(plan.asaID)
		return nil

	case jiraASACommitDelete:
		s.InvalidateJiraASACache(plan.asaID)
		if plan.rowMissing {
			compCtx, compCancel := jiraASACompensationContext(reqCtx)
			if delErr := s.DeleteAllJiraASASecrets(compCtx, plan.asaID); delErr != nil {
				slog.Warn("Failed to sweep residual Jira Atlassian service account secrets on missing row",
					"asa_id", plan.asaID, "error", delErr)
			}
			compCancel()
			s.InvalidateJiraASACache(plan.asaID)
			return &jiraASACommitError{stage: jiraASAStageRow, err: store.ErrNotFound}
		}
		// Row-first, sweep-after (R1): commit the DB delete (under row lock)
		// BEFORE irreversibly sweeping secrets so a concurrent AssignLink
		// (ErrJiraServiceAccountInUse) or DB error can never leave a live ASA
		// without its client_secret. If the post-delete secret sweep fails,
		// retrying DELETE with the same asa_id runs the rowMissing sweep above.
		if err := plan.rowCommit(opCtx); err != nil {
			return &jiraASACommitError{stage: jiraASAStageRow, err: err}
		}
		s.InvalidateJiraASACache(plan.asaID)
		if err := s.DeleteAllJiraASASecrets(opCtx, plan.asaID); err != nil {
			return &jiraASACommitError{stage: jiraASAStageSecret, err: err}
		}
		s.InvalidateJiraASACache(plan.asaID)
		return nil

	default:
		return fmt.Errorf("unknown jira ASA commit mode %d", plan.mode)
	}
}

// snapshotJiraASASecret loads the current value of a secret field before it is
// mutated so a mid-sequence failure or failed row commit can restore it.
// Missing secrets (store.ErrNotFound) return present=false with nil error; any
// other backend error is returned so callers abort before mutating secrets.
func (s *Server) snapshotJiraASASecret(ctx context.Context, canonicalID, field string) (jiraASASecretSnapshot, error) {
	var (
		val string
		err error
	)
	if field == JiraASASecretFieldClientSecret {
		val, err = s.loadJiraASAClientSecret(ctx, canonicalID)
	} else {
		val, err = s.loadJiraASAMCPKey(ctx, canonicalID, field)
	}
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			return jiraASASecretSnapshot{field: field, present: false}, nil
		}
		return jiraASASecretSnapshot{}, err
	}
	if val == "" {
		return jiraASASecretSnapshot{field: field, present: false}, nil
	}
	return jiraASASecretSnapshot{field: field, present: true, value: val}, nil
}

func (s *Server) restoreJiraASASecrets(ctx context.Context, canonicalID, userID string, snaps []jiraASASecretSnapshot) {
	for i := len(snaps) - 1; i >= 0; i-- {
		snap := snaps[i]
		if snap.present {
			if err := s.SetJiraASASecret(ctx, canonicalID, snap.field, snap.value, userID); err != nil {
				slog.Error("Failed to restore Jira Atlassian service account secret after update failure",
					"asa_id", canonicalID, "field", snap.field, "error", err)
			}
		} else {
			if err := s.DeleteJiraASASecret(ctx, canonicalID, snap.field); err != nil {
				slog.Error("Failed to remove newly written Jira Atlassian service account secret after update failure",
					"asa_id", canonicalID, "field", snap.field, "error", err)
			}
		}
	}
}

// recomputeJiraASAMCPErrorCode derives the single status.mcp_error_code from
// both per-key MCP probe outcomes after both are known so clearing or fixing a
// failing key never leaves a stale error code behind.
func recomputeJiraASAMCPErrorCode(
	mcpPresent, mcpReadPresent bool,
	mcpOK, mcpReadOK *bool,
	rwErrCode, roErrCode, prevErrCode string,
) string {
	if mcpPresent && mcpOK != nil && !*mcpOK {
		if rwErrCode != "" {
			return rwErrCode
		}
		if prevErrCode != "" {
			return prevErrCode
		}
	}
	if mcpReadPresent && mcpReadOK != nil && !*mcpReadOK {
		if roErrCode != "" {
			return roErrCode
		}
		if prevErrCode != "" {
			return prevErrCode
		}
	}
	return ""
}

func toJiraServiceAccountResponse(sa *store.JiraServiceAccount, assigned []jiraapp.AssignedProjectRef) JiraServiceAccountResponse {
	scopes := make([]string, len(sa.GrantedScopes))
	copy(scopes, sa.GrantedScopes)

	assignedProjects := make([]string, 0, len(assigned))
	for _, ref := range assigned {
		assignedProjects = append(assignedProjects, ref.Name)
	}

	return JiraServiceAccountResponse{
		ID:                   sa.ID,
		Name:                 sa.Name,
		ClientID:             sa.ClientID,
		AccountID:            sa.AccountID,
		DisplayName:          sa.DisplayName,
		GrantedScopes:        scopes,
		MCPKeyPresent:        sa.MCPKeyPresent,
		MCPReadKeyPresent:    sa.MCPReadKeyPresent,
		MCPKeySetAt:          sa.MCPKeySetAt,
		MCPReadKeySetAt:      sa.MCPReadKeySetAt,
		Status:               sa.Status,
		AssignedProjectCount: len(assignedProjects),
		AssignedProjects:     assignedProjects,
		CreatedBy:            sa.CreatedBy,
		Created:              sa.Created,
		Updated:              sa.Updated,
	}
}

func validateJiraASAName(raw string) (string, error) {
	name := strings.TrimSpace(raw)
	if name == "" {
		return "", fmt.Errorf("name is required")
	}
	if len(name) > jiraASAMaxNameLen {
		return "", fmt.Errorf("name must be at most %d characters", jiraASAMaxNameLen)
	}
	for _, r := range name {
		if unicode.IsControl(r) {
			return "", fmt.Errorf("name must not contain control characters")
		}
	}
	return name, nil
}

func validateJiraASAClientID(raw string) (string, error) {
	clientID := strings.TrimSpace(raw)
	if clientID == "" {
		return "", fmt.Errorf("client_id is required")
	}
	if len(clientID) > jiraASAMaxClientIDLen {
		return "", fmt.Errorf("client_id must be at most %d characters", jiraASAMaxClientIDLen)
	}
	for _, r := range clientID {
		if unicode.IsControl(r) {
			return "", fmt.Errorf("client_id must not contain control characters")
		}
	}
	return clientID, nil
}

func validateJiraASASecret(field, val string, required bool) error {
	if val == "" {
		if required {
			return fmt.Errorf("%s is required", field)
		}
		return nil
	}
	if strings.TrimSpace(val) == "" {
		return fmt.Errorf("%s must not be whitespace-only", field)
	}
	if len(val) > jiraASAMaxSecretLen {
		return fmt.Errorf("%s exceeds maximum length", field)
	}
	return nil
}

func jiraAppSafeErrorCodeAndMessage(err error) (string, string) {
	code := jiraapp.ErrorCodeOf(err)
	if code == "" {
		code = jiraapp.ErrCodeASAAuthFailed
	}
	var je *jiraapp.Error
	if errors.As(err, &je) && je.Message != "" {
		return code, je.Message
	}
	return code, "Atlassian service account verification failed"
}

func (s *Server) handleListJiraServiceAccounts(w http.ResponseWriter, r *http.Request) {
	if s.store == nil {
		writeError(w, http.StatusInternalServerError, ErrCodeInternalError, "store unavailable", nil)
		return
	}
	items, err := s.store.ListJiraServiceAccounts(r.Context())
	if err != nil {
		slog.Error("Failed to list Jira Atlassian service accounts", "error", err)
		writeError(w, http.StatusInternalServerError, ErrCodeInternalError, "failed to list Atlassian service accounts", nil)
		return
	}
	assignedByASA, err := s.JiraLinkService().ListAssignedProjectsByASA(r.Context())
	if err != nil {
		slog.Error("Failed to list assigned projects for Jira Atlassian service accounts", "error", err)
		writeError(w, http.StatusInternalServerError, ErrCodeInternalError, "failed to list Atlassian service account assignments", nil)
		return
	}
	resp := JiraServiceAccountListResponse{
		ServiceAccounts: make([]JiraServiceAccountResponse, 0, len(items)),
		Total:           len(items),
	}
	for i := range items {
		resp.ServiceAccounts = append(resp.ServiceAccounts, toJiraServiceAccountResponse(&items[i], assignedByASA[items[i].ID]))
	}
	writeJSON(w, http.StatusOK, resp)
}

func (s *Server) handleCreateJiraServiceAccount(w http.ResponseWriter, r *http.Request) {
	if s.store == nil {
		writeError(w, http.StatusInternalServerError, ErrCodeInternalError, "store unavailable", nil)
		return
	}
	var req JiraServiceAccountCreateRequest
	if err := readJSON(r, &req); err != nil {
		writeError(w, http.StatusBadRequest, ErrCodeInvalidRequest, "invalid request body", nil)
		return
	}

	name, err := validateJiraASAName(req.Name)
	if err != nil {
		ValidationError(w, err.Error(), map[string]interface{}{"field": "name"})
		return
	}
	clientID, err := validateJiraASAClientID(req.ClientID)
	if err != nil {
		ValidationError(w, err.Error(), map[string]interface{}{"field": "client_id"})
		return
	}
	if err := validateJiraASASecret("client_secret", req.ClientSecret, true); err != nil {
		ValidationError(w, err.Error(), map[string]interface{}{"field": "client_secret"})
		return
	}
	if err := validateJiraASASecret("mcp_api_key", req.MCPAPIKey, false); err != nil {
		ValidationError(w, err.Error(), map[string]interface{}{"field": "mcp_api_key"})
		return
	}
	if err := validateJiraASASecret("mcp_read_api_key", req.MCPReadAPIKey, false); err != nil {
		ValidationError(w, err.Error(), map[string]interface{}{"field": "mcp_read_api_key"})
		return
	}

	cfg := s.effectiveJiraConfig()
	if strings.TrimSpace(cfg.CloudID) == "" {
		writeError(w, http.StatusUnprocessableEntity, ErrCodeJiraSiteNotConfigured,
			"Jira Cloud site must be configured with a resolved cloud_id before registering an Atlassian service account", nil)
		return
	}

	ctx := r.Context()
	// Fail fast on duplicate name before calling Atlassian.
	if _, err := s.store.GetJiraServiceAccountByName(ctx, name); err == nil {
		writeError(w, http.StatusConflict, ErrCodeJiraASANameConflict,
			fmt.Sprintf("Atlassian service account named %q already exists", name),
			map[string]interface{}{"field": "name"})
		return
	} else if !errors.Is(err, store.ErrNotFound) {
		slog.Error("Failed to check Jira Atlassian service account name uniqueness", "error", err)
		writeError(w, http.StatusInternalServerError, ErrCodeInternalError, "failed to check Atlassian service account name", nil)
		return
	}

	// Step (1): Mint an unscoped token to verify credentials and capture granted_scopes.
	jc := s.JiraClient()
	minted, err := jc.MintToken(ctx, clientID, req.ClientSecret, jiraapp.AccessLevelRegistration)
	if err != nil {
		code, msg := jiraAppSafeErrorCodeAndMessage(err)
		writeError(w, http.StatusUnprocessableEntity, code, msg, nil)
		return
	}

	// Step (2): Resolve the Atlassian account_id and display_name via /rest/api/3/myself.
	myself, err := jc.GetMyself(ctx, cfg.CloudID, minted.AccessToken)
	if err != nil {
		code, msg := jiraAppSafeErrorCodeAndMessage(err)
		writeError(w, http.StatusUnprocessableEntity, code, msg, nil)
		return
	}

	if existing, err := s.store.GetJiraServiceAccountByAccountID(ctx, myself.AccountID); err == nil && existing != nil {
		writeError(w, http.StatusConflict, ErrCodeJiraASAAccountIDConflict,
			"this Atlassian service account is already registered in the pool",
			map[string]interface{}{"field": "account_id", "existing_name": existing.Name})
		return
	} else if err != nil && !errors.Is(err, store.ErrNotFound) {
		slog.Error("Failed to check Jira Atlassian service account account_id uniqueness", "error", err)
		writeError(w, http.StatusInternalServerError, ErrCodeInternalError, "failed to check Atlassian service account identity", nil)
		return
	}

	// Step (3): Non-blocking Rovo MCP initialize probe for any supplied MCP keys.
	var (
		rwProbeOK, roProbeOK           *bool
		rwProbeErrCode, roProbeErrCode string
	)
	if req.MCPAPIKey != "" {
		probe := jc.ProbeMCP(ctx, req.MCPAPIKey)
		ok := probe.OK
		rwProbeOK = &ok
		if !ok {
			rwProbeErrCode = probe.ErrorCode
		}
	}
	if req.MCPReadAPIKey != "" {
		probe := jc.ProbeMCP(ctx, req.MCPReadAPIKey)
		ok := probe.OK
		roProbeOK = &ok
		if !ok {
			roProbeErrCode = probe.ErrorCode
		}
	}

	// Capture checked_at after all Atlassian and MCP probes finish.
	now := s.jiraNow().UTC().Truncate(time.Microsecond)
	status := store.JiraServiceAccountStatus{
		State:        store.JiraASAStateOK,
		CheckedAt:    &now,
		MCPOK:        rwProbeOK,
		MCPReadOK:    roProbeOK,
		MCPErrorCode: recomputeJiraASAMCPErrorCode(req.MCPAPIKey != "", req.MCPReadAPIKey != "", rwProbeOK, roProbeOK, rwProbeErrCode, roProbeErrCode, ""),
	}
	var mcpKeySetAt, mcpReadKeySetAt *time.Time
	if req.MCPAPIKey != "" {
		t := now
		mcpKeySetAt = &t
	}
	if req.MCPReadAPIKey != "" {
		t := now
		mcpReadKeySetAt = &t
	}

	userID := ""
	if user := GetUserIdentityFromContext(ctx); user != nil {
		userID = user.ID()
	}

	asaID := uuid.New().String()
	slog.Info("Committing new Jira Atlassian service account credentials",
		"user", userID,
		"asa_id", asaID,
		"name", name,
	)
	mutations := []jiraASASecretMutation{
		{field: JiraASASecretFieldClientSecret, value: req.ClientSecret},
	}
	if req.MCPAPIKey != "" {
		mutations = append(mutations, jiraASASecretMutation{field: JiraASASecretFieldMCPAPIKey, value: req.MCPAPIKey})
	}
	if req.MCPReadAPIKey != "" {
		mutations = append(mutations, jiraASASecretMutation{field: JiraASASecretFieldMCPReadAPIKey, value: req.MCPReadAPIKey})
	}

	sa := &store.JiraServiceAccount{
		ID:                asaID,
		Name:              name,
		ClientID:          clientID,
		AccountID:         myself.AccountID,
		DisplayName:       myself.DisplayName,
		GrantedScopes:     minted.GrantedScopes,
		MCPKeyPresent:     req.MCPAPIKey != "",
		MCPReadKeyPresent: req.MCPReadAPIKey != "",
		MCPKeySetAt:       mcpKeySetAt,
		MCPReadKeySetAt:   mcpReadKeySetAt,
		Status:            status,
		CreatedBy:         userID,
		Created:           now,
		Updated:           now,
	}

	if err := s.commitJiraASAMutation(ctx, jiraASACommitPlan{
		mode:      jiraASACommitCreate,
		asaID:     asaID,
		userID:    userID,
		mutations: mutations,
		rowCommit: func(opCtx context.Context) error {
			if err := s.store.CreateJiraServiceAccount(opCtx, sa); err != nil {
				return err
			}
			s.invalidateJiraSelfActorCache()
			return nil
		},
	}); err != nil {
		var ce *jiraASACommitError
		if errors.As(err, &ce) && ce.stage == jiraASAStageSecret {
			slog.Error("Failed to store Jira Atlassian service account credential", "asa_id", asaID, "field", ce.field, "error", ce.err)
			writeError(w, http.StatusInternalServerError, ErrCodeInternalError, "failed to store Atlassian service account credentials", nil)
			return
		}
		if errors.Is(err, store.ErrJiraServiceAccountNameConflict) {
			writeError(w, http.StatusConflict, ErrCodeJiraASANameConflict,
				fmt.Sprintf("Atlassian service account named %q already exists", name),
				map[string]interface{}{"field": "name"})
			return
		}
		if errors.Is(err, store.ErrJiraServiceAccountAccountIDConflict) {
			writeError(w, http.StatusConflict, ErrCodeJiraASAAccountIDConflict,
				"this Atlassian service account is already registered in the pool",
				map[string]interface{}{"field": "account_id"})
			return
		}
		slog.Error("Failed to create Jira Atlassian service account row", "asa_id", asaID, "error", err)
		writeError(w, http.StatusInternalServerError, ErrCodeInternalError, "failed to create Atlassian service account", nil)
		return
	}

	slog.Info("Registered Jira Atlassian service account",
		"user", userID,
		"asa_id", sa.ID,
		"name", sa.Name,
		"account_id", sa.AccountID,
	)

	writeJSON(w, http.StatusCreated, toJiraServiceAccountResponse(sa, nil))
}

func (s *Server) handleUpdateJiraServiceAccount(w http.ResponseWriter, r *http.Request) {
	if s.store == nil {
		writeError(w, http.StatusInternalServerError, ErrCodeInternalError, "store unavailable", nil)
		return
	}
	rawID := strings.TrimSpace(r.PathValue("id"))
	if rawID == "" {
		writeError(w, http.StatusBadRequest, ErrCodeInvalidRequest, "Atlassian service account id is required", nil)
		return
	}
	asaID, ok := parseCanonicalJiraASAID(rawID)
	if !ok {
		writeError(w, http.StatusNotFound, ErrCodeNotFound, "Atlassian service account not found", nil)
		return
	}

	var req JiraServiceAccountUpdateRequest
	if err := readJSON(r, &req); err != nil {
		writeError(w, http.StatusBadRequest, ErrCodeInvalidRequest, "invalid request body", nil)
		return
	}

	if req.Updated == nil || req.Updated.IsZero() {
		writeError(w, http.StatusUnprocessableEntity, ErrCodeJiraASAUpdatedRequired,
			"updated timestamp is required for optimistic concurrency",
			map[string]interface{}{"field": "updated"})
		return
	}

	if req.ClearMCPAPIKey && req.MCPAPIKey != nil && *req.MCPAPIKey != "" {
		ValidationError(w, "cannot specify both mcp_api_key and clear_mcp_api_key", map[string]interface{}{"field": "mcp_api_key"})
		return
	}
	if req.ClearMCPReadAPIKey && req.MCPReadAPIKey != nil && *req.MCPReadAPIKey != "" {
		ValidationError(w, "cannot specify both mcp_read_api_key and clear_mcp_read_api_key", map[string]interface{}{"field": "mcp_read_api_key"})
		return
	}

	ctx := r.Context()
	existing, err := s.store.GetJiraServiceAccount(ctx, asaID)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			writeError(w, http.StatusNotFound, ErrCodeNotFound, "Atlassian service account not found", nil)
			return
		}
		slog.Error("Failed to load Jira Atlassian service account for update", "asa_id", asaID, "error", err)
		writeError(w, http.StatusInternalServerError, ErrCodeInternalError, "failed to load Atlassian service account", nil)
		return
	}

	expectedUpdated := req.Updated.UTC().Truncate(time.Microsecond)
	if !expectedUpdated.Equal(existing.Updated.UTC().Truncate(time.Microsecond)) {
		writeError(w, http.StatusConflict, ErrCodeJiraASAVersionConflict,
			"Atlassian service account was modified concurrently; refresh and retry", nil)
		return
	}

	var requestedName string
	if req.Name != nil {
		name, err := validateJiraASAName(*req.Name)
		if err != nil {
			ValidationError(w, err.Error(), map[string]interface{}{"field": "name"})
			return
		}
		if name != existing.Name {
			if other, err := s.store.GetJiraServiceAccountByName(ctx, name); err == nil && other != nil && other.ID != existing.ID {
				writeError(w, http.StatusConflict, ErrCodeJiraASANameConflict,
					fmt.Sprintf("Atlassian service account named %q already exists", name),
					map[string]interface{}{"field": "name"})
				return
			} else if err != nil && !errors.Is(err, store.ErrNotFound) {
				slog.Error("Failed to check Jira Atlassian service account name uniqueness", "error", err)
				writeError(w, http.StatusInternalServerError, ErrCodeInternalError, "failed to check Atlassian service account name", nil)
				return
			}
		}
		requestedName = name
	}

	oauthChanged := false
	newClientID := existing.ClientID
	if req.ClientID != nil {
		cid, err := validateJiraASAClientID(*req.ClientID)
		if err != nil {
			ValidationError(w, err.Error(), map[string]interface{}{"field": "client_id"})
			return
		}
		newClientID = cid
		if cid != existing.ClientID {
			oauthChanged = true
		}
	}

	newClientSecret := ""
	clientSecretProvided := false
	if req.ClientSecret != nil {
		if err := validateJiraASASecret("client_secret", *req.ClientSecret, true); err != nil {
			ValidationError(w, err.Error(), map[string]interface{}{"field": "client_secret"})
			return
		}
		newClientSecret = *req.ClientSecret
		clientSecretProvided = true
		oauthChanged = true
	}

	mcpKeyProvided := false
	newMCPKey := ""
	if req.MCPAPIKey != nil && *req.MCPAPIKey != "" {
		if err := validateJiraASASecret("mcp_api_key", *req.MCPAPIKey, false); err != nil {
			ValidationError(w, err.Error(), map[string]interface{}{"field": "mcp_api_key"})
			return
		}
		newMCPKey = *req.MCPAPIKey
		mcpKeyProvided = true
	}

	mcpReadKeyProvided := false
	newMCPReadKey := ""
	if req.MCPReadAPIKey != nil && *req.MCPReadAPIKey != "" {
		if err := validateJiraASASecret("mcp_read_api_key", *req.MCPReadAPIKey, false); err != nil {
			ValidationError(w, err.Error(), map[string]interface{}{"field": "mcp_read_api_key"})
			return
		}
		newMCPReadKey = *req.MCPReadAPIKey
		mcpReadKeyProvided = true
	}

	// Run all external Atlassian and MCP network probes on the request context
	// outside the mutation lock.
	jc := s.JiraClient()
	var (
		verifiedDisplayName string
		verifiedScopes      []string
		rwProbeOK           *bool
		roProbeOK           *bool
		rwProbeErrCode      string
		roProbeErrCode      string
	)
	if oauthChanged {
		cfg := s.effectiveJiraConfig()
		if strings.TrimSpace(cfg.CloudID) == "" {
			writeError(w, http.StatusUnprocessableEntity, ErrCodeJiraSiteNotConfigured,
				"Jira Cloud site must be configured with a resolved cloud_id before updating OAuth credentials", nil)
			return
		}
		secretToVerify := newClientSecret
		if !clientSecretProvided {
			loaded, err := s.loadJiraASAClientSecret(ctx, asaID)
			if err != nil {
				if errors.Is(err, store.ErrNotFound) {
					writeError(w, http.StatusUnprocessableEntity, jiraapp.ErrCodeASAAuthFailed,
						"existing client_secret could not be loaded; supply client_secret alongside client_id", nil)
					return
				}
				slog.Error("Failed to load Jira Atlassian service account client_secret during update", "asa_id", asaID, "error", err)
				writeError(w, http.StatusInternalServerError, ErrCodeJiraASASecretBackendError,
					"failed to load existing client_secret from secret backend", nil)
				return
			}
			secretToVerify = loaded
		}

		minted, err := jc.MintToken(ctx, newClientID, secretToVerify, jiraapp.AccessLevelRegistration)
		if err != nil {
			code, msg := jiraAppSafeErrorCodeAndMessage(err)
			writeError(w, http.StatusUnprocessableEntity, code, msg, nil)
			return
		}
		myself, err := jc.GetMyself(ctx, cfg.CloudID, minted.AccessToken)
		if err != nil {
			code, msg := jiraAppSafeErrorCodeAndMessage(err)
			writeError(w, http.StatusUnprocessableEntity, code, msg, nil)
			return
		}
		if myself.AccountID != existing.AccountID {
			writeError(w, http.StatusConflict, ErrCodeJiraASAAccountIDMismatch,
				"credentials belong to a different Atlassian service account; register a new Atlassian service account instead",
				map[string]interface{}{"field": "account_id"})
			return
		}
		verifiedDisplayName = myself.DisplayName
		verifiedScopes = minted.GrantedScopes
	}

	if mcpKeyProvided {
		probe := jc.ProbeMCP(ctx, newMCPKey)
		ok := probe.OK
		rwProbeOK = &ok
		if !ok {
			rwProbeErrCode = probe.ErrorCode
		}
	}
	if mcpReadKeyProvided {
		probe := jc.ProbeMCP(ctx, newMCPReadKey)
		ok := probe.OK
		roProbeOK = &ok
		if !ok {
			roProbeErrCode = probe.ErrorCode
		}
	}

	// Serialize secret writes/deletes and the row OCC update per canonical ASA
	// UUID across both goroutines and Hub replicas. Re-read the row under the
	// lock before touching any secret so a concurrent DELETE or winning PUT
	// aborts cleanly without mutating or orphaning secrets.
	releaseLock, err := s.acquireJiraASAMutationLock(ctx, asaID)
	if err != nil {
		if errors.Is(err, errJiraASALockBusy) {
			writeError(w, http.StatusConflict, ErrCodeJiraASAConcurrentUpdate,
				"another update or deletion is in progress for this Atlassian service account; retry", nil)
			return
		}
		slog.Error("Failed to acquire Jira Atlassian service account mutation lock for update", "asa_id", asaID, "error", err)
		writeError(w, http.StatusInternalServerError, ErrCodeInternalError, "failed to lock Atlassian service account for update", nil)
		return
	}
	defer releaseLock()

	current, err := s.store.GetJiraServiceAccount(ctx, asaID)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			writeError(w, http.StatusNotFound, ErrCodeNotFound, "Atlassian service account not found", nil)
			return
		}
		slog.Error("Failed to re-read Jira Atlassian service account under lock", "asa_id", asaID, "error", err)
		writeError(w, http.StatusInternalServerError, ErrCodeInternalError, "failed to load Atlassian service account", nil)
		return
	}
	if !expectedUpdated.Equal(current.Updated.UTC().Truncate(time.Microsecond)) {
		writeError(w, http.StatusConflict, ErrCodeJiraASAVersionConflict,
			"Atlassian service account was modified concurrently; refresh and retry", nil)
		return
	}

	// Compute checkedAt under the lock and bump past current.Status.CheckedAt
	// so a freshly verified credential rotation or MCP update is not dropped
	// when a verify using older credentials (or a replica with clock skew)
	// wrote status between PUT's probes and PUT's lock acquisition, while
	// preserving strictly monotonic checked_at.
	checkedAt := s.jiraNow().UTC().Truncate(time.Microsecond)
	if current.Status.CheckedAt != nil {
		prior := current.Status.CheckedAt.UTC().Truncate(time.Microsecond)
		if !checkedAt.After(prior) {
			checkedAt = prior.Add(time.Microsecond)
		}
	}

	next := *current
	if req.Name != nil {
		if requestedName != current.Name {
			if other, err := s.store.GetJiraServiceAccountByName(ctx, requestedName); err == nil && other != nil && other.ID != current.ID {
				writeError(w, http.StatusConflict, ErrCodeJiraASANameConflict,
					fmt.Sprintf("Atlassian service account named %q already exists", requestedName),
					map[string]interface{}{"field": "name"})
				return
			} else if err != nil && !errors.Is(err, store.ErrNotFound) {
				slog.Error("Failed to re-check Jira Atlassian service account name uniqueness under lock", "error", err)
				writeError(w, http.StatusInternalServerError, ErrCodeInternalError, "failed to check Atlassian service account name", nil)
				return
			}
		}
		next.Name = requestedName
	}
	if oauthChanged {
		next.ClientID = newClientID
	}

	var mutations []jiraASASecretMutation
	if clientSecretProvided {
		mutations = append(mutations, jiraASASecretMutation{field: JiraASASecretFieldClientSecret, value: newClientSecret})
	}
	if req.ClearMCPAPIKey {
		next.MCPKeyPresent = false
		next.MCPKeySetAt = nil
		mutations = append(mutations, jiraASASecretMutation{field: JiraASASecretFieldMCPAPIKey, delete: true})
	} else if mcpKeyProvided {
		next.MCPKeyPresent = true
		t := checkedAt
		next.MCPKeySetAt = &t
		mutations = append(mutations, jiraASASecretMutation{field: JiraASASecretFieldMCPAPIKey, value: newMCPKey})
	}
	if req.ClearMCPReadAPIKey {
		next.MCPReadKeyPresent = false
		next.MCPReadKeySetAt = nil
		mutations = append(mutations, jiraASASecretMutation{field: JiraASASecretFieldMCPReadAPIKey, delete: true})
	} else if mcpReadKeyProvided {
		next.MCPReadKeyPresent = true
		t := checkedAt
		next.MCPReadKeySetAt = &t
		mutations = append(mutations, jiraASASecretMutation{field: JiraASASecretFieldMCPReadAPIKey, value: newMCPReadKey})
	}

	userID := ""
	if user := GetUserIdentityFromContext(ctx); user != nil {
		userID = user.ID()
	}

	// Build optional derived status update (skipped for rename-only PUTs).
	statusMutated := oauthChanged || mcpKeyProvided || mcpReadKeyProvided || req.ClearMCPAPIKey || req.ClearMCPReadAPIKey
	var postCommit func(opCtx context.Context)
	if statusMutated {
		nextStatus := current.Status
		if current.Status.MCPOK != nil {
			v := *current.Status.MCPOK
			nextStatus.MCPOK = &v
		}
		if current.Status.MCPReadOK != nil {
			v := *current.Status.MCPReadOK
			nextStatus.MCPReadOK = &v
		}

		var (
			refreshedDisplayName *string
			refreshedScopes      *[]string
		)
		if oauthChanged {
			nextStatus.State = store.JiraASAStateOK
			nextStatus.LastErrorCode = ""
			dn := verifiedDisplayName
			refreshedDisplayName = &dn
			sc := append([]string(nil), verifiedScopes...)
			refreshedScopes = &sc
		}
		if req.ClearMCPAPIKey {
			nextStatus.MCPOK = nil
		} else if mcpKeyProvided {
			nextStatus.MCPOK = rwProbeOK
		}
		if req.ClearMCPReadAPIKey {
			nextStatus.MCPReadOK = nil
		} else if mcpReadKeyProvided {
			nextStatus.MCPReadOK = roProbeOK
		}
		nextStatus.MCPErrorCode = recomputeJiraASAMCPErrorCode(
			next.MCPKeyPresent, next.MCPReadKeyPresent,
			nextStatus.MCPOK, nextStatus.MCPReadOK,
			rwProbeErrCode, roProbeErrCode,
			current.Status.MCPErrorCode,
		)

		statusUpdate := store.JiraServiceAccountStatusUpdate{
			Status:        nextStatus,
			CheckedAt:     checkedAt,
			DisplayName:   refreshedDisplayName,
			GrantedScopes: refreshedScopes,
		}
		postCommit = func(opCtx context.Context) {
			if _, sErr := s.store.UpdateJiraServiceAccountStatus(opCtx, asaID, statusUpdate); sErr != nil {
				slog.Warn("Failed to persist derived Jira Atlassian service account status after config update",
					"asa_id", asaID, "error", sErr)
			}
		}
	}

	var final *store.JiraServiceAccount
	var reloadErr error
	if err := s.commitJiraASAMutation(ctx, jiraASACommitPlan{
		mode:      jiraASACommitUpdate,
		asaID:     asaID,
		userID:    userID,
		mutations: mutations,
		rowCommit: func(opCtx context.Context) error {
			if err := s.store.UpdateJiraServiceAccount(opCtx, &next, expectedUpdated); err != nil {
				return err
			}
			s.invalidateJiraSelfActorCache()
			return nil
		},
		postCommit: func(opCtx context.Context) {
			if postCommit != nil {
				postCommit(opCtx)
			}
			final, reloadErr = s.store.GetJiraServiceAccount(opCtx, asaID)
		},
	}); err != nil {
		var ce *jiraASACommitError
		if errors.As(err, &ce) {
			switch ce.stage {
			case jiraASAStageSnapshot:
				slog.Error("Failed to snapshot Jira Atlassian service account secret before update", "asa_id", asaID, "field", ce.field, "error", ce.err)
				writeError(w, http.StatusInternalServerError, ErrCodeInternalError, "failed to read existing Atlassian service account credentials", nil)
				return
			case jiraASAStageSecret:
				slog.Error("Failed to update Jira Atlassian service account secret", "asa_id", asaID, "field", ce.field, "error", ce.err)
				writeError(w, http.StatusInternalServerError, ErrCodeInternalError, "failed to store Atlassian service account credentials", nil)
				return
			}
		}
		if errors.Is(err, store.ErrNotFound) {
			writeError(w, http.StatusNotFound, ErrCodeNotFound, "Atlassian service account not found", nil)
			return
		}
		if errors.Is(err, store.ErrVersionConflict) {
			writeError(w, http.StatusConflict, ErrCodeJiraASAVersionConflict,
				"Atlassian service account was modified concurrently; refresh and retry", nil)
			return
		}
		if errors.Is(err, store.ErrJiraServiceAccountNameConflict) {
			writeError(w, http.StatusConflict, ErrCodeJiraASANameConflict,
				fmt.Sprintf("Atlassian service account named %q already exists", next.Name),
				map[string]interface{}{"field": "name"})
			return
		}
		if errors.Is(err, store.ErrJiraServiceAccountAccountIDConflict) {
			writeError(w, http.StatusConflict, ErrCodeJiraASAAccountIDConflict,
				"this Atlassian service account is already registered in the pool",
				map[string]interface{}{"field": "account_id"})
			return
		}
		slog.Error("Failed to update Jira Atlassian service account row", "asa_id", asaID, "error", err)
		writeError(w, http.StatusInternalServerError, ErrCodeInternalError, "failed to update Atlassian service account", nil)
		return
	}

	if reloadErr != nil || final == nil {
		slog.Error("Failed to reload Jira Atlassian service account after update", "asa_id", asaID, "error", reloadErr)
		writeError(w, http.StatusInternalServerError, ErrCodeInternalError, "failed to reload Atlassian service account", nil)
		return
	}

	slog.Info("Updated Jira Atlassian service account",
		"user", userID,
		"asa_id", final.ID,
		"name", final.Name,
		"oauth_changed", oauthChanged,
	)

	assigned, assignErr := s.JiraLinkService().ListAssignedProjectsForASA(ctx, final.ID)
	if assignErr != nil {
		slog.Warn("Failed to load assigned projects for Jira Atlassian service account after update", "asa_id", final.ID, "error", assignErr)
	}
	writeJSON(w, http.StatusOK, toJiraServiceAccountResponse(final, assigned))
}

func (s *Server) handleDeleteJiraServiceAccount(w http.ResponseWriter, r *http.Request) {
	if s.store == nil {
		writeError(w, http.StatusInternalServerError, ErrCodeInternalError, "store unavailable", nil)
		return
	}
	rawID := strings.TrimSpace(r.PathValue("id"))
	if rawID == "" {
		writeError(w, http.StatusBadRequest, ErrCodeInvalidRequest, "Atlassian service account id is required", nil)
		return
	}
	asaID, ok := parseCanonicalJiraASAID(rawID)
	if !ok {
		writeError(w, http.StatusNotFound, ErrCodeNotFound, "Atlassian service account not found", nil)
		return
	}

	force := false
	if rawForce := r.URL.Query().Get("force"); rawForce != "" {
		parsed, err := strconv.ParseBool(rawForce)
		if err != nil {
			ValidationError(w, "invalid force query parameter: must be a boolean", map[string]interface{}{
				"field": "force",
			})
			return
		}
		force = parsed
	}

	ctx := r.Context()
	releaseLock, err := s.acquireJiraASAMutationLock(ctx, asaID)
	if err != nil {
		if errors.Is(err, errJiraASALockBusy) {
			writeError(w, http.StatusConflict, ErrCodeJiraASAConcurrentUpdate,
				"another update or deletion is in progress for this Atlassian service account; retry", nil)
			return
		}
		slog.Error("Failed to acquire Jira Atlassian service account mutation lock for delete", "asa_id", asaID, "error", err)
		writeError(w, http.StatusInternalServerError, ErrCodeInternalError, "failed to lock Atlassian service account for deletion", nil)
		return
	}
	defer releaseLock()

	existing, err := s.store.GetJiraServiceAccount(ctx, asaID)
	rowMissing := false
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			rowMissing = true
		} else {
			slog.Error("Failed to load Jira Atlassian service account for delete", "asa_id", asaID, "error", err)
			writeError(w, http.StatusInternalServerError, ErrCodeInternalError, "failed to load Atlassian service account", nil)
			return
		}
	}

	if !rowMissing {
		assigned, assignErr := s.JiraLinkService().ListAssignedProjectsForASA(ctx, asaID)
		if assignErr != nil {
			slog.Error("Failed to check assigned projects for Jira Atlassian service account delete", "asa_id", asaID, "error", assignErr)
			writeError(w, http.StatusInternalServerError, ErrCodeInternalError, "failed to check Atlassian service account assignments", nil)
			return
		}
		if len(assigned) > 0 && !force {
			writeError(w, http.StatusConflict, ErrCodeJiraASAInUse,
				"Atlassian service account is assigned to one or more Scion projects; pass ?force=true to unlink them and delete the service account",
				map[string]interface{}{
					"assigned_project_count": len(assigned),
					"assigned_projects":      assigned,
				})
			return
		}
	}

	var unlinkedProjectIDs []string
	if err := s.commitJiraASAMutation(ctx, jiraASACommitPlan{
		mode:       jiraASACommitDelete,
		asaID:      asaID,
		rowMissing: rowMissing,
		rowCommit: func(opCtx context.Context) error {
			if force {
				deletedIDs, delErr := s.store.ForceDeleteJiraServiceAccount(opCtx, asaID)
				if delErr != nil {
					return delErr
				}
				s.invalidateJiraSelfActorCache()
				unlinkedProjectIDs = deletedIDs
				return nil
			}
			if err := s.store.DeleteJiraServiceAccount(opCtx, asaID); err != nil {
				return err
			}
			s.invalidateJiraSelfActorCache()
			return nil
		},
	}); err != nil {
		var ce *jiraASACommitError
		if errors.As(err, &ce) && ce.stage == jiraASAStageSecret {
			slog.Error("Failed to delete Jira Atlassian service account secrets after row deletion; retry DELETE with this asa_id to sweep orphan secrets",
				"asa_id", asaID, "error", ce.err)
			writeError(w, http.StatusInternalServerError, ErrCodeInternalError,
				"Atlassian service account row was deleted, but failed to delete its stored secrets; retry DELETE with asa_id to clean up",
				map[string]interface{}{"asa_id": asaID})
			return
		}
		if errors.Is(err, store.ErrNotFound) {
			writeError(w, http.StatusNotFound, ErrCodeNotFound, "Atlassian service account not found", nil)
			return
		}
		if errors.Is(err, store.ErrJiraServiceAccountInUse) {
			assigned, _ := s.JiraLinkService().ListAssignedProjectsForASA(ctx, asaID)
			writeError(w, http.StatusConflict, ErrCodeJiraASAInUse,
				"Atlassian service account is assigned to one or more Scion projects; pass ?force=true to unlink them and delete the service account",
				map[string]interface{}{
					"assigned_project_count": len(assigned),
					"assigned_projects":      assigned,
				})
			return
		}
		slog.Error("Failed to delete Jira Atlassian service account row", "asa_id", asaID, "error", err)
		writeError(w, http.StatusInternalServerError, ErrCodeInternalError, "failed to delete Atlassian service account", nil)
		return
	}

	userID := ""
	if user := GetUserIdentityFromContext(ctx); user != nil {
		userID = user.ID()
	}
	beforeSummary, _ := json.Marshal(map[string]any{
		"asa_id":               asaID,
		"asa_name":             existing.Name,
		"force":                force,
		"unlinked_project_ids": unlinkedProjectIDs,
	})
	s.emitMutationAudit(ctx, &store.MutationAuditRecord{
		MutationType:  "jira.service_account.delete",
		TargetType:    "jira_service_account",
		TargetID:      asaID,
		BeforeSummary: string(beforeSummary),
	})
	slog.Info("Deleted Jira Atlassian service account",
		"user", userID,
		"asa_id", asaID,
		"asa_name", existing.Name,
		"force", force,
	)

	w.WriteHeader(http.StatusNoContent)
}

func (s *Server) handleVerifyJiraServiceAccount(w http.ResponseWriter, r *http.Request) {
	if s.store == nil {
		writeError(w, http.StatusInternalServerError, ErrCodeInternalError, "store unavailable", nil)
		return
	}
	rawID := strings.TrimSpace(r.PathValue("id"))
	if rawID == "" {
		writeError(w, http.StatusBadRequest, ErrCodeInvalidRequest, "Atlassian service account id is required", nil)
		return
	}
	asaID, ok := parseCanonicalJiraASAID(rawID)
	if !ok {
		writeError(w, http.StatusNotFound, ErrCodeNotFound, "Atlassian service account not found", nil)
		return
	}

	ctx := r.Context()
	asa, err := s.store.GetJiraServiceAccount(ctx, asaID)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			writeError(w, http.StatusNotFound, ErrCodeNotFound, "Atlassian service account not found", nil)
			return
		}
		slog.Error("Failed to load Jira Atlassian service account for verify", "asa_id", asaID, "error", err)
		writeError(w, http.StatusInternalServerError, ErrCodeInternalError, "failed to load Atlassian service account", nil)
		return
	}

	cfg := s.effectiveJiraConfig()
	if strings.TrimSpace(cfg.CloudID) == "" {
		writeError(w, http.StatusUnprocessableEntity, ErrCodeJiraSiteNotConfigured,
			"Jira Cloud site must be configured with a resolved cloud_id before verifying an Atlassian service account", nil)
		return
	}

	initialUpdated := asa.Updated.UTC().Truncate(time.Microsecond)
	s.InvalidateJiraASACache(asaID)

	nextStatus := store.JiraServiceAccountStatus{
		State: store.JiraASAStateOK,
	}
	var refreshedDisplayName *string
	var refreshedScopes *[]string

	clientSecret, err := s.loadJiraASAClientSecret(ctx, asaID)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			nextStatus.State = store.JiraASAStateAuthFailed
			nextStatus.LastErrorCode = jiraapp.ErrCodeASAAuthFailed
		} else {
			nextStatus.State = store.JiraASAStateUnverified
			nextStatus.LastErrorCode = ErrCodeJiraASASecretBackendError
		}
	} else {
		jc := s.JiraClient()
		minted, err := jc.MintToken(ctx, asa.ClientID, clientSecret, jiraapp.AccessLevelRegistration)
		if err != nil {
			code, _ := jiraAppSafeErrorCodeAndMessage(err)
			if jiraapp.IsAuthFailure(err) {
				nextStatus.State = store.JiraASAStateAuthFailed
			} else {
				nextStatus.State = store.JiraASAStateUnverified
			}
			nextStatus.LastErrorCode = code
		} else {
			myself, err := jc.GetMyself(ctx, cfg.CloudID, minted.AccessToken)
			if err != nil {
				code, _ := jiraAppSafeErrorCodeAndMessage(err)
				if jiraapp.IsAuthFailure(err) {
					nextStatus.State = store.JiraASAStateAuthFailed
				} else {
					nextStatus.State = store.JiraASAStateUnverified
				}
				nextStatus.LastErrorCode = code
			} else if myself.AccountID != asa.AccountID {
				// Never silently re-point the row to a different Atlassian account.
				nextStatus.State = store.JiraASAStateAuthFailed
				nextStatus.LastErrorCode = ErrCodeJiraASAAccountIDMismatch
			} else {
				dn := myself.DisplayName
				refreshedDisplayName = &dn
				scopes := append([]string(nil), minted.GrantedScopes...)
				refreshedScopes = &scopes
			}
		}
	}

	// Non-blocking Rovo MCP probes on stored keys (never exposes raw keys).
	// A non-NotFound secret-backend error is recorded as secret_backend_error
	// rather than treating the key as absent; presence flags on the row are
	// never modified by verify.
	var (
		rwPresent, roPresent           bool
		rwProbeOK, roProbeOK           *bool
		rwProbeErrCode, roProbeErrCode string
	)
	if probe, present, probeErr := s.ProbeJiraASAMCPKey(ctx, asaID, JiraASASecretFieldMCPAPIKey); probeErr != nil {
		slog.Warn("Failed to load Jira Atlassian service account MCP key during verify", "asa_id", asaID, "field", JiraASASecretFieldMCPAPIKey, "error", probeErr)
		rwPresent = true
		ok := false
		rwProbeOK = &ok
		rwProbeErrCode = ErrCodeJiraASASecretBackendError
	} else if present {
		rwPresent = true
		ok := probe.OK
		rwProbeOK = &ok
		if !ok {
			rwProbeErrCode = probe.ErrorCode
		}
	}
	if probe, present, probeErr := s.ProbeJiraASAMCPKey(ctx, asaID, JiraASASecretFieldMCPReadAPIKey); probeErr != nil {
		slog.Warn("Failed to load Jira Atlassian service account MCP read key during verify", "asa_id", asaID, "field", JiraASASecretFieldMCPReadAPIKey, "error", probeErr)
		roPresent = true
		ok := false
		roProbeOK = &ok
		roProbeErrCode = ErrCodeJiraASASecretBackendError
	} else if present {
		roPresent = true
		ok := probe.OK
		roProbeOK = &ok
		if !ok {
			roProbeErrCode = probe.ErrorCode
		}
	}
	nextStatus.MCPOK = rwProbeOK
	nextStatus.MCPReadOK = roProbeOK
	nextStatus.MCPErrorCode = recomputeJiraASAMCPErrorCode(
		rwPresent, roPresent,
		rwProbeOK, roProbeOK,
		rwProbeErrCode, roProbeErrCode,
		"",
	)

	// Serialize the status write with PUT/DELETE on this ASA so a verify that
	// ran with pre-rotation credentials cannot overwrite a concurrent PUT's
	// fresh status with a stale auth_failed.
	releaseLock, err := s.acquireJiraASAMutationLock(ctx, asaID)
	if err != nil {
		if errors.Is(err, errJiraASALockBusy) {
			writeError(w, http.StatusConflict, ErrCodeJiraASAConcurrentUpdate,
				"another update or deletion is in progress for this Atlassian service account; retry", nil)
			return
		}
		slog.Error("Failed to acquire Jira Atlassian service account mutation lock for verify", "asa_id", asaID, "error", err)
		writeError(w, http.StatusInternalServerError, ErrCodeInternalError, "failed to lock Atlassian service account for verify", nil)
		return
	}
	defer releaseLock()

	current, err := s.store.GetJiraServiceAccount(ctx, asaID)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			writeError(w, http.StatusNotFound, ErrCodeNotFound, "Atlassian service account not found", nil)
			return
		}
		slog.Error("Failed to re-read Jira Atlassian service account before verify status write", "asa_id", asaID, "error", err)
		writeError(w, http.StatusInternalServerError, ErrCodeInternalError, "failed to load Atlassian service account", nil)
		return
	}
	if !current.Updated.UTC().Truncate(time.Microsecond).Equal(initialUpdated) {
		// A concurrent PUT modified this ASA (e.g. rotated credentials) while
		// verify was in flight with the older credentials; skip writing the
		// stale verify outcome and return the current row.
		assigned, _ := s.JiraLinkService().ListAssignedProjectsForASA(ctx, asaID)
		writeJSON(w, http.StatusOK, toJiraServiceAccountResponse(current, assigned))
		return
	}

	// Capture checked_at after all external checks complete.
	now := s.jiraNow().UTC().Truncate(time.Microsecond)
	if current.Status.CheckedAt != nil {
		stored := current.Status.CheckedAt.UTC().Truncate(time.Microsecond)
		if !now.After(stored) {
			now = stored.Add(time.Microsecond)
		}
	}
	nextStatus.CheckedAt = &now

	update := store.JiraServiceAccountStatusUpdate{
		Status:        nextStatus,
		CheckedAt:     now,
		DisplayName:   refreshedDisplayName,
		GrantedScopes: refreshedScopes,
	}
	if _, err := s.store.UpdateJiraServiceAccountStatus(ctx, asaID, update); err != nil {
		if errors.Is(err, store.ErrNotFound) {
			writeError(w, http.StatusNotFound, ErrCodeNotFound, "Atlassian service account not found", nil)
			return
		}
		slog.Error("Failed to persist Jira Atlassian service account verify status", "asa_id", asaID, "error", err)
		writeError(w, http.StatusInternalServerError, ErrCodeInternalError, "failed to update Atlassian service account status", nil)
		return
	}

	updated, err := s.store.GetJiraServiceAccount(ctx, asaID)
	if err != nil {
		slog.Error("Failed to reload Jira Atlassian service account after verify", "asa_id", asaID, "error", err)
		writeError(w, http.StatusInternalServerError, ErrCodeInternalError, "failed to reload Atlassian service account", nil)
		return
	}

	assigned, assignErr := s.JiraLinkService().ListAssignedProjectsForASA(ctx, asaID)
	if assignErr != nil {
		slog.Warn("Failed to load assigned projects for Jira Atlassian service account after verify", "asa_id", asaID, "error", assignErr)
	}
	writeJSON(w, http.StatusOK, toJiraServiceAccountResponse(updated, assigned))
}
