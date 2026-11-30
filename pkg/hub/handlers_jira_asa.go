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
	ErrCodeJiraSiteNotConfigured    = "jira_site_not_configured"
	ErrCodeJiraASANameConflict      = "asa_name_conflict"
	ErrCodeJiraASAAccountIDConflict = "asa_account_id_conflict"
	ErrCodeJiraASAAccountIDMismatch = "asa_account_id_mismatch"
	ErrCodeJiraASAVersionConflict   = "version_conflict"
	jiraASAMaxNameLen               = 128
	jiraASAMaxClientIDLen           = 256
	jiraASAMaxSecretLen             = 8192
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

func toJiraServiceAccountResponse(sa *store.JiraServiceAccount) JiraServiceAccountResponse {
	scopes := make([]string, len(sa.GrantedScopes))
	copy(scopes, sa.GrantedScopes)

	// TODO(jira-A3): Populate assigned_project_count and assigned_projects from
	// jira_project_links once Phase A3 adds project link persistence.
	assignedProjects := []string{}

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

func parseIfUnmodifiedSince(raw string) (time.Time, error) {
	raw = strings.TrimSpace(raw)
	for _, layout := range []string{time.RFC3339Nano, time.RFC3339, http.TimeFormat} {
		if ts, err := time.Parse(layout, raw); err == nil {
			return ts.UTC(), nil
		}
	}
	return time.Time{}, fmt.Errorf("invalid If-Unmodified-Since header: expected RFC3339 or HTTP-date")
}

func (s *Server) handleListJiraServiceAccounts(w http.ResponseWriter, r *http.Request) {
	if s.store == nil {
		writeError(w, http.StatusInternalServerError, ErrCodeInternalError, "store unavailable", nil)
		return
	}
	items, err := s.store.ListJiraServiceAccounts(r.Context())
	if err != nil {
		slog.Error("Failed to list Jira service accounts", "error", err)
		writeError(w, http.StatusInternalServerError, ErrCodeInternalError, "failed to list Atlassian service accounts", nil)
		return
	}
	resp := JiraServiceAccountListResponse{
		ServiceAccounts: make([]JiraServiceAccountResponse, 0, len(items)),
		Total:           len(items),
	}
	for i := range items {
		resp.ServiceAccounts = append(resp.ServiceAccounts, toJiraServiceAccountResponse(&items[i]))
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
		slog.Error("Failed to check Jira service account name uniqueness", "error", err)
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
		slog.Error("Failed to check Jira service account account_id uniqueness", "error", err)
		writeError(w, http.StatusInternalServerError, ErrCodeInternalError, "failed to check Atlassian service account identity", nil)
		return
	}

	// Step (3): Non-blocking Rovo MCP initialize probe for any supplied MCP keys.
	now := s.jiraNow().UTC().Truncate(time.Microsecond)
	status := store.JiraServiceAccountStatus{
		State:     store.JiraASAStateOK,
		CheckedAt: &now,
	}
	var mcpKeySetAt, mcpReadKeySetAt *time.Time
	if req.MCPAPIKey != "" {
		probe := jc.ProbeMCP(ctx, req.MCPAPIKey)
		ok := probe.OK
		status.MCPOK = &ok
		if !ok && probe.ErrorCode != "" {
			status.MCPErrorCode = probe.ErrorCode
		}
		t := now
		mcpKeySetAt = &t
	}
	if req.MCPReadAPIKey != "" {
		probe := jc.ProbeMCP(ctx, req.MCPReadAPIKey)
		ok := probe.OK
		status.MCPReadOK = &ok
		if !ok && status.MCPErrorCode == "" && probe.ErrorCode != "" {
			status.MCPErrorCode = probe.ErrorCode
		}
		t := now
		mcpReadKeySetAt = &t
	}

	userID := ""
	if user := GetUserIdentityFromContext(ctx); user != nil {
		userID = user.ID()
	}

	asaID := uuid.New().String()

	// Write secrets BEFORE the row (§3.3). Clean up all just-written secrets if
	// any secret write or the subsequent row write fails.
	if err := s.SetJiraASASecret(ctx, asaID, JiraASASecretFieldClientSecret, req.ClientSecret, userID); err != nil {
		slog.Error("Failed to store Jira ASA client_secret", "asa_id", asaID, "error", err)
		writeError(w, http.StatusInternalServerError, ErrCodeInternalError, "failed to store Atlassian service account credentials", nil)
		return
	}
	if req.MCPAPIKey != "" {
		if err := s.SetJiraASASecret(ctx, asaID, JiraASASecretFieldMCPAPIKey, req.MCPAPIKey, userID); err != nil {
			_ = s.DeleteAllJiraASASecrets(ctx, asaID)
			slog.Error("Failed to store Jira ASA mcp_api_key", "asa_id", asaID, "error", err)
			writeError(w, http.StatusInternalServerError, ErrCodeInternalError, "failed to store Atlassian service account credentials", nil)
			return
		}
	}
	if req.MCPReadAPIKey != "" {
		if err := s.SetJiraASASecret(ctx, asaID, JiraASASecretFieldMCPReadAPIKey, req.MCPReadAPIKey, userID); err != nil {
			_ = s.DeleteAllJiraASASecrets(ctx, asaID)
			slog.Error("Failed to store Jira ASA mcp_read_api_key", "asa_id", asaID, "error", err)
			writeError(w, http.StatusInternalServerError, ErrCodeInternalError, "failed to store Atlassian service account credentials", nil)
			return
		}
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

	if err := s.store.CreateJiraServiceAccount(ctx, sa); err != nil {
		if delErr := s.DeleteAllJiraASASecrets(ctx, asaID); delErr != nil {
			slog.Warn("Failed to clean up Jira ASA secrets after row create failure", "asa_id", asaID, "error", delErr)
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
		slog.Error("Failed to create Jira service account row", "asa_id", asaID, "error", err)
		writeError(w, http.StatusInternalServerError, ErrCodeInternalError, "failed to create Atlassian service account", nil)
		return
	}

	slog.Info("Registered Jira Atlassian service account",
		"user", userID,
		"asa_id", sa.ID,
		"name", sa.Name,
		"account_id", sa.AccountID,
	)

	writeJSON(w, http.StatusCreated, toJiraServiceAccountResponse(sa))
}

func (s *Server) handleUpdateJiraServiceAccount(w http.ResponseWriter, r *http.Request) {
	if s.store == nil {
		writeError(w, http.StatusInternalServerError, ErrCodeInternalError, "store unavailable", nil)
		return
	}
	asaID := strings.TrimSpace(r.PathValue("id"))
	if asaID == "" {
		writeError(w, http.StatusBadRequest, ErrCodeInvalidRequest, "service account id is required", nil)
		return
	}

	var req JiraServiceAccountUpdateRequest
	if err := readJSON(r, &req); err != nil {
		writeError(w, http.StatusBadRequest, ErrCodeInvalidRequest, "invalid request body", nil)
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
		slog.Error("Failed to load Jira service account for update", "asa_id", asaID, "error", err)
		writeError(w, http.StatusInternalServerError, ErrCodeInternalError, "failed to load Atlassian service account", nil)
		return
	}

	// Resolve optimistic-concurrency timestamp from body.updated or If-Unmodified-Since.
	expectedUpdated := existing.Updated
	if req.Updated != nil {
		expectedUpdated = req.Updated.UTC().Truncate(time.Microsecond)
	} else if rawHeader := r.Header.Get("If-Unmodified-Since"); strings.TrimSpace(rawHeader) != "" {
		parsed, err := parseIfUnmodifiedSince(rawHeader)
		if err != nil {
			ValidationError(w, err.Error(), map[string]interface{}{"field": "If-Unmodified-Since"})
			return
		}
		expectedUpdated = parsed.Truncate(time.Microsecond)
	}
	if !expectedUpdated.Equal(existing.Updated.UTC().Truncate(time.Microsecond)) {
		writeError(w, http.StatusConflict, ErrCodeJiraASAVersionConflict,
			"Atlassian service account was modified concurrently; refresh and retry", nil)
		return
	}

	next := *existing
	next.GrantedScopes = append([]string(nil), existing.GrantedScopes...)
	if existing.Status.CheckedAt != nil {
		t := *existing.Status.CheckedAt
		next.Status.CheckedAt = &t
	}
	if existing.Status.MCPOK != nil {
		v := *existing.Status.MCPOK
		next.Status.MCPOK = &v
	}
	if existing.Status.MCPReadOK != nil {
		v := *existing.Status.MCPReadOK
		next.Status.MCPReadOK = &v
	}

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
				slog.Error("Failed to check Jira service account name uniqueness", "error", err)
				writeError(w, http.StatusInternalServerError, ErrCodeInternalError, "failed to check Atlassian service account name", nil)
				return
			}
		}
		next.Name = name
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

	now := s.jiraNow().UTC().Truncate(time.Microsecond)
	jc := s.JiraClient()

	// Re-verify OAuth credentials when client_id or client_secret changes.
	if oauthChanged {
		cfg := s.effectiveJiraConfig()
		if strings.TrimSpace(cfg.CloudID) == "" {
			writeError(w, http.StatusUnprocessableEntity, ErrCodeJiraSiteNotConfigured,
				"Jira Cloud site must be configured with a resolved cloud_id before updating OAuth credentials", nil)
			return
		}
		secretToVerify := newClientSecret
		if !clientSecretProvided {
			loaded, err := s.loadJiraASAClientSecret(ctx, existing.ID)
			if err != nil {
				writeError(w, http.StatusUnprocessableEntity, jiraapp.ErrCodeASAAuthFailed,
					"existing client_secret could not be loaded; supply client_secret alongside client_id", nil)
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
				"credentials belong to a different Atlassian service account; register a new service account instead",
				map[string]interface{}{"field": "account_id"})
			return
		}
		next.ClientID = newClientID
		next.DisplayName = myself.DisplayName
		next.GrantedScopes = minted.GrantedScopes
		next.Status.State = store.JiraASAStateOK
		t := now
		next.Status.CheckedAt = &t
		next.Status.LastErrorCode = ""
	}

	// Probe any newly supplied MCP keys (non-blocking) before mutating secrets.
	if req.ClearMCPAPIKey {
		next.MCPKeyPresent = false
		next.MCPKeySetAt = nil
		next.Status.MCPOK = nil
		if !next.MCPReadKeyPresent && !mcpReadKeyProvided {
			next.Status.MCPErrorCode = ""
		}
	} else if mcpKeyProvided {
		probe := jc.ProbeMCP(ctx, newMCPKey)
		ok := probe.OK
		next.Status.MCPOK = &ok
		if !ok && probe.ErrorCode != "" {
			next.Status.MCPErrorCode = probe.ErrorCode
		} else if ok && (next.Status.MCPReadOK == nil || *next.Status.MCPReadOK) {
			next.Status.MCPErrorCode = ""
		}
		next.MCPKeyPresent = true
		t := now
		next.MCPKeySetAt = &t
	}

	if req.ClearMCPReadAPIKey {
		next.MCPReadKeyPresent = false
		next.MCPReadKeySetAt = nil
		next.Status.MCPReadOK = nil
		if !next.MCPKeyPresent {
			next.Status.MCPErrorCode = ""
		}
	} else if mcpReadKeyProvided {
		probe := jc.ProbeMCP(ctx, newMCPReadKey)
		ok := probe.OK
		next.Status.MCPReadOK = &ok
		if !ok && probe.ErrorCode != "" {
			if next.Status.MCPOK == nil || *next.Status.MCPOK {
				next.Status.MCPErrorCode = probe.ErrorCode
			}
		} else if ok && (next.Status.MCPOK == nil || *next.Status.MCPOK) {
			next.Status.MCPErrorCode = ""
		}
		next.MCPReadKeyPresent = true
		t := now
		next.MCPReadKeySetAt = &t
	}

	userID := ""
	if user := GetUserIdentityFromContext(ctx); user != nil {
		userID = user.ID()
	}

	// Write/clear secrets before updating the row (§3.3).
	if clientSecretProvided {
		if err := s.SetJiraASASecret(ctx, existing.ID, JiraASASecretFieldClientSecret, newClientSecret, userID); err != nil {
			slog.Error("Failed to update Jira ASA client_secret", "asa_id", existing.ID, "error", err)
			writeError(w, http.StatusInternalServerError, ErrCodeInternalError, "failed to store Atlassian service account credentials", nil)
			return
		}
	}
	if req.ClearMCPAPIKey {
		if err := s.DeleteJiraASASecret(ctx, existing.ID, JiraASASecretFieldMCPAPIKey); err != nil {
			slog.Error("Failed to clear Jira ASA mcp_api_key", "asa_id", existing.ID, "error", err)
			writeError(w, http.StatusInternalServerError, ErrCodeInternalError, "failed to clear MCP API key", nil)
			return
		}
	} else if mcpKeyProvided {
		if err := s.SetJiraASASecret(ctx, existing.ID, JiraASASecretFieldMCPAPIKey, newMCPKey, userID); err != nil {
			slog.Error("Failed to update Jira ASA mcp_api_key", "asa_id", existing.ID, "error", err)
			writeError(w, http.StatusInternalServerError, ErrCodeInternalError, "failed to store MCP API key", nil)
			return
		}
	}
	if req.ClearMCPReadAPIKey {
		if err := s.DeleteJiraASASecret(ctx, existing.ID, JiraASASecretFieldMCPReadAPIKey); err != nil {
			slog.Error("Failed to clear Jira ASA mcp_read_api_key", "asa_id", existing.ID, "error", err)
			writeError(w, http.StatusInternalServerError, ErrCodeInternalError, "failed to clear read-only MCP API key", nil)
			return
		}
	} else if mcpReadKeyProvided {
		if err := s.SetJiraASASecret(ctx, existing.ID, JiraASASecretFieldMCPReadAPIKey, newMCPReadKey, userID); err != nil {
			slog.Error("Failed to update Jira ASA mcp_read_api_key", "asa_id", existing.ID, "error", err)
			writeError(w, http.StatusInternalServerError, ErrCodeInternalError, "failed to store read-only MCP API key", nil)
			return
		}
	}

	if err := s.store.UpdateJiraServiceAccount(ctx, &next, expectedUpdated); err != nil {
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
		slog.Error("Failed to update Jira service account row", "asa_id", existing.ID, "error", err)
		writeError(w, http.StatusInternalServerError, ErrCodeInternalError, "failed to update Atlassian service account", nil)
		return
	}

	s.InvalidateJiraASACache(existing.ID)

	slog.Info("Updated Jira Atlassian service account",
		"user", userID,
		"asa_id", next.ID,
		"name", next.Name,
		"oauth_changed", oauthChanged,
	)

	writeJSON(w, http.StatusOK, toJiraServiceAccountResponse(&next))
}

func (s *Server) handleDeleteJiraServiceAccount(w http.ResponseWriter, r *http.Request) {
	if s.store == nil {
		writeError(w, http.StatusInternalServerError, ErrCodeInternalError, "store unavailable", nil)
		return
	}
	asaID := strings.TrimSpace(r.PathValue("id"))
	if asaID == "" {
		writeError(w, http.StatusBadRequest, ErrCodeInvalidRequest, "service account id is required", nil)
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
	existing, err := s.store.GetJiraServiceAccount(ctx, asaID)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			writeError(w, http.StatusNotFound, ErrCodeNotFound, "Atlassian service account not found", nil)
			return
		}
		slog.Error("Failed to load Jira service account for delete", "asa_id", asaID, "error", err)
		writeError(w, http.StatusInternalServerError, ErrCodeInternalError, "failed to load Atlassian service account", nil)
		return
	}

	// TODO(jira-A3): Check jira_project_links referencing asaID. When links exist
	// and !force, return 409 Conflict listing the assigned projects. When
	// force==true, delete referencing links/bindings and the ASA row atomically
	// inside a single transaction before removing hub-scoped secrets below.
	_ = force

	if err := s.store.DeleteJiraServiceAccount(ctx, asaID); err != nil {
		if errors.Is(err, store.ErrNotFound) {
			writeError(w, http.StatusNotFound, ErrCodeNotFound, "Atlassian service account not found", nil)
			return
		}
		slog.Error("Failed to delete Jira service account row", "asa_id", asaID, "error", err)
		writeError(w, http.StatusInternalServerError, ErrCodeInternalError, "failed to delete Atlassian service account", nil)
		return
	}

	if err := s.DeleteAllJiraASASecrets(ctx, asaID); err != nil {
		slog.Error("Failed to delete Jira ASA secrets after row removal", "asa_id", asaID, "error", err)
		writeError(w, http.StatusInternalServerError, ErrCodeInternalError, "failed to delete Atlassian service account secrets", nil)
		return
	}

	s.InvalidateJiraASACache(asaID)

	userID := ""
	if user := GetUserIdentityFromContext(ctx); user != nil {
		userID = user.ID()
	}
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
	asaID := strings.TrimSpace(r.PathValue("id"))
	if asaID == "" {
		writeError(w, http.StatusBadRequest, ErrCodeInvalidRequest, "service account id is required", nil)
		return
	}

	ctx := r.Context()
	asa, err := s.store.GetJiraServiceAccount(ctx, asaID)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			writeError(w, http.StatusNotFound, ErrCodeNotFound, "Atlassian service account not found", nil)
			return
		}
		slog.Error("Failed to load Jira service account for verify", "asa_id", asaID, "error", err)
		writeError(w, http.StatusInternalServerError, ErrCodeInternalError, "failed to load Atlassian service account", nil)
		return
	}

	cfg := s.effectiveJiraConfig()
	if strings.TrimSpace(cfg.CloudID) == "" {
		writeError(w, http.StatusUnprocessableEntity, ErrCodeJiraSiteNotConfigured,
			"Jira Cloud site must be configured with a resolved cloud_id before verifying an Atlassian service account", nil)
		return
	}

	s.InvalidateJiraASACache(asa.ID)

	now := s.jiraNow().UTC().Truncate(time.Microsecond)
	// Ensure checked_at strictly advances past any stored checked_at for an
	// explicit admin-triggered verify (within microsecond resolution).
	if asa.Status.CheckedAt != nil {
		stored := asa.Status.CheckedAt.UTC().Truncate(time.Microsecond)
		if !now.After(stored) {
			now = stored.Add(time.Microsecond)
		}
	}

	nextStatus := store.JiraServiceAccountStatus{
		State:     store.JiraASAStateOK,
		CheckedAt: &now,
	}
	var refreshedDisplayName *string
	var refreshedScopes *[]string

	clientSecret, err := s.loadJiraASAClientSecret(ctx, asa.ID)
	if err != nil {
		nextStatus.State = store.JiraASAStateAuthFailed
		nextStatus.LastErrorCode = jiraapp.ErrCodeASAAuthFailed
	} else {
		jc := s.JiraClient()
		minted, err := jc.MintToken(ctx, asa.ClientID, clientSecret, jiraapp.AccessLevelRegistration)
		if err != nil {
			code, _ := jiraAppSafeErrorCodeAndMessage(err)
			nextStatus.State = store.JiraASAStateAuthFailed
			nextStatus.LastErrorCode = code
		} else {
			myself, err := jc.GetMyself(ctx, cfg.CloudID, minted.AccessToken)
			if err != nil {
				code, _ := jiraAppSafeErrorCodeAndMessage(err)
				nextStatus.State = store.JiraASAStateAuthFailed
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
	if probe, present := s.ProbeJiraASAMCPKey(ctx, asa.ID, JiraASASecretFieldMCPAPIKey); present {
		ok := probe.OK
		nextStatus.MCPOK = &ok
		if !ok && probe.ErrorCode != "" {
			nextStatus.MCPErrorCode = probe.ErrorCode
		}
	}
	if probe, present := s.ProbeJiraASAMCPKey(ctx, asa.ID, JiraASASecretFieldMCPReadAPIKey); present {
		ok := probe.OK
		nextStatus.MCPReadOK = &ok
		if !ok && nextStatus.MCPErrorCode == "" && probe.ErrorCode != "" {
			nextStatus.MCPErrorCode = probe.ErrorCode
		}
	}

	update := store.JiraServiceAccountStatusUpdate{
		Status:        nextStatus,
		CheckedAt:     now,
		DisplayName:   refreshedDisplayName,
		GrantedScopes: refreshedScopes,
	}
	if _, err := s.store.UpdateJiraServiceAccountStatus(ctx, asa.ID, update); err != nil {
		if errors.Is(err, store.ErrNotFound) {
			writeError(w, http.StatusNotFound, ErrCodeNotFound, "Atlassian service account not found", nil)
			return
		}
		slog.Error("Failed to persist Jira service account verify status", "asa_id", asa.ID, "error", err)
		writeError(w, http.StatusInternalServerError, ErrCodeInternalError, "failed to update Atlassian service account status", nil)
		return
	}

	updated, err := s.store.GetJiraServiceAccount(ctx, asa.ID)
	if err != nil {
		slog.Error("Failed to reload Jira service account after verify", "asa_id", asa.ID, "error", err)
		writeError(w, http.StatusInternalServerError, ErrCodeInternalError, "failed to reload Atlassian service account", nil)
		return
	}

	writeJSON(w, http.StatusOK, toJiraServiceAccountResponse(updated))
}
