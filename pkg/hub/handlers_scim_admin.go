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
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/config/opsettings"
	"github.com/GoogleCloudPlatform/scion/pkg/credentialmeta"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/auditevent"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/google/uuid"
)

const (
	scimTokenRandomBytes      = 32
	scimTokenPrefixChars      = 8
	scimTokenMaxNameBytes     = 128
	scimTokenListDefaultLimit = 100
	scimTokenListMaxLimit     = 500

	scimAuditTypeConfigUpdate = "scim_config_update"
	// scimAuditTypeConfigNotApplied records that a change recorded as
	// scimAuditTypeConfigUpdate was not written.
	scimAuditTypeConfigNotApplied = "scim_config_update_not_applied"
	scimAuditTypeTokenCreate      = "scim_token_create"
	scimAuditTypeTokenRevoke      = "scim_token_revoke"
	scimAuditTypeTokenDelete      = "scim_token_delete"

	// scimConfigAuditSurface is the ExecutorID of scim config audit
	// records (the save path of PUT /api/v1/admin/scim/config).
	scimConfigAuditSurface = "admin-scim-config"
	// scimTokenAuditKind and scimTokenAuditSurface identify the admin API
	// surface on SCIM bearer token create/revoke/delete mutation audit records.
	scimTokenAuditKind    = "scim_admin"
	scimTokenAuditSurface = "admin-scim-tokens"
	// scimSettingsKey is the scim section's key in a server-config body.
	scimSettingsKey = "server.scim"
)

var errSCIMTokenLimitExceeded = errors.New("maximum number of active SCIM tokens reached")

// SCIMConfigResponse is the API response for GET/PUT /api/v1/admin/scim/config.
type SCIMConfigResponse struct {
	Enabled            bool   `json:"enabled"`
	DefaultRole        string `json:"default_role"`
	MaxTokens          int    `json:"max_tokens"`
	TokenMaxExpiryDays int    `json:"token_max_expiry_days"`
	RateLimitPerMinute int    `json:"rate_limit_per_minute"`
	DeleteMode         string `json:"delete_mode"`
}

// SCIMConfigUpdateRequest is the API request body for PUT /api/v1/admin/scim/config.
// Only non-nil fields are modified.
type SCIMConfigUpdateRequest struct {
	Enabled            *bool   `json:"enabled,omitempty"`
	DefaultRole        *string `json:"default_role,omitempty"`
	MaxTokens          *int    `json:"max_tokens,omitempty"`
	TokenMaxExpiryDays *int    `json:"token_max_expiry_days,omitempty"`
	RateLimitPerMinute *int    `json:"rate_limit_per_minute,omitempty"`
	DeleteMode         *string `json:"delete_mode,omitempty"`
}

// SCIMTokenCreateRequest is the API request body for POST /api/v1/admin/scim/tokens.
type SCIMTokenCreateRequest struct {
	Name          string     `json:"name"`
	ExpiresAt     *time.Time `json:"expires_at,omitempty"`
	ExpiresInDays *int       `json:"expires_in_days,omitempty"`
}

// SCIMTokenResponse represents a SCIM bearer token metadata record in list and
// creation responses. KeyHash and raw bearer material are never present here.
type SCIMTokenResponse struct {
	ID        string     `json:"id"`
	Name      string     `json:"name"`
	Prefix    string     `json:"prefix"`
	CreatedBy string     `json:"created_by,omitempty"`
	Created   time.Time  `json:"created"`
	ExpiresAt *time.Time `json:"expires_at,omitempty"`
	LastUsed  *time.Time `json:"last_used,omitempty"`
	Revoked   bool       `json:"revoked"`
	RevokedAt *time.Time `json:"revoked_at,omitempty"`
	RevokedBy string     `json:"revoked_by,omitempty"`
}

// SCIMTokenCreateResponse is the one-time response returned by
// POST /api/v1/admin/scim/tokens containing the raw bearer token.
type SCIMTokenCreateResponse struct {
	SCIMTokenResponse
	Token string `json:"token"`
}

// SCIMTokenListResponse is the paginated response returned by
// GET /api/v1/admin/scim/tokens.
type SCIMTokenListResponse struct {
	Items      []SCIMTokenResponse `json:"items"`
	NextCursor string              `json:"nextCursor,omitempty"`
	TotalCount int                 `json:"totalCount"`
}

func (s *Server) scimNow() time.Time {
	if s.scimNowFn != nil {
		return s.scimNowFn()
	}
	return time.Now()
}

func scimServerConfigToEffective(cfg SCIMServerConfig) opsettings.SCIMConfig {
	en := cfg.Enabled
	settings := opsettings.SCIMSettings{
		Enabled:     &en,
		DefaultRole: cfg.DefaultRole,
		DeleteMode:  cfg.DeleteMode,
	}
	if cfg.MaxTokens != 0 {
		v := cfg.MaxTokens
		settings.MaxTokens = &v
	}
	if cfg.TokenMaxExpiryDays != 0 {
		v := cfg.TokenMaxExpiryDays
		settings.TokenMaxExpiryDays = &v
	}
	if cfg.RateLimitPerMinute != 0 {
		v := cfg.RateLimitPerMinute
		settings.RateLimitPerMinute = &v
	}
	return settings.Effective()
}

func (s *Server) effectiveSCIMConfig() opsettings.SCIMConfig {
	s.mu.RLock()
	cfg := s.config.SCIMConfig
	s.mu.RUnlock()
	return scimServerConfigToEffective(cfg)
}

// scimStoredConfig returns the scim section in effect resolved against the
// compiled defaults: its stored document when the section has a row, else
// the bootstrap settings, as Snapshot reads it. An unreadable document
// resolves to the defaults.
func scimStoredConfig(ops *OperationalSettings) opsettings.SCIMConfig {
	var settings opsettings.SCIMSettings
	if raw, ok := ops.rawSection(opsettings.SCIMSectionName); ok && len(raw) > 0 {
		if err := json.Unmarshal(raw, &settings); err != nil {
			return opsettings.DefaultSCIMConfig()
		}
	}
	return settings.Effective()
}

// rejectSCIMSettingsWrite answers 400 and returns true when a server-config
// write body carries the scim section (server.scim, matched the way the
// typed decode matches member names, an explicit null included). Only PUT
// /api/v1/admin/scim/config writes it: gated on hub.scim.update
// (super-admin), it compare-and-sets the section revision and records the
// change in the mutation audit before writing it. The server-config routes
// are gated on hub.config.update and do none of that, so they must not be a
// second write path (as for chat_retention).
func rejectSCIMSettingsWrite(w http.ResponseWriter, rawBody []byte) bool {
	if len(matchedSettingsKeys(settingsBodyKeyPaths(rawBody), []string{scimSettingsKey})) == 0 {
		return false
	}
	writeError(w, http.StatusBadRequest, "validation_failed", "use PUT /api/v1/admin/scim/config", nil)
	return true
}

func scimConfigResponseFromEffective(eff opsettings.SCIMConfig) SCIMConfigResponse {
	return SCIMConfigResponse{
		Enabled:            eff.Enabled,
		DefaultRole:        eff.DefaultRole,
		MaxTokens:          eff.MaxTokens,
		TokenMaxExpiryDays: eff.TokenMaxExpiryDays,
		RateLimitPerMinute: eff.RateLimitPerMinute,
		DeleteMode:         eff.DeleteMode,
	}
}

func scimTokenToResponse(tok store.SCIMToken) SCIMTokenResponse {
	return SCIMTokenResponse{
		ID:        tok.ID,
		Name:      tok.Name,
		Prefix:    tok.Prefix,
		CreatedBy: tok.CreatedBy,
		Created:   tok.Created,
		ExpiresAt: tok.ExpiresAt,
		LastUsed:  tok.LastUsed,
		Revoked:   tok.Revoked,
		RevokedAt: tok.RevokedAt,
		RevokedBy: tok.RevokedBy,
	}
}

func scimPrincipalFromContext(ctx context.Context) *auditevent.IdentityRef {
	if user := GetUserIdentityFromContext(ctx); user != nil && user.ID() != "" {
		return &auditevent.IdentityRef{Kind: auditevent.IdentityUser, ID: user.ID()}
	}
	return nil
}

func scimActorLabelFromContext(ctx context.Context) string {
	if user := GetUserIdentityFromContext(ctx); user != nil {
		if email := strings.TrimSpace(user.Email()); email != "" {
			return email
		}
		return user.ID()
	}
	return ""
}

func scimConfigAuditSummary(eff opsettings.SCIMConfig) string {
	b, _ := json.Marshal(scimConfigResponseFromEffective(eff))
	return string(b)
}

func scimTokenAuditSummary(tok *store.SCIMToken) string {
	b, _ := json.Marshal(struct {
		ID        string     `json:"id"`
		Prefix    string     `json:"prefix"`
		ExpiresAt *time.Time `json:"expires_at,omitempty"`
		Revoked   bool       `json:"revoked"`
	}{
		ID:        tok.ID,
		Prefix:    tok.Prefix,
		ExpiresAt: tok.ExpiresAt,
		Revoked:   tok.Revoked,
	})
	return string(b)
}

func validateSCIMTokenName(raw string) (string, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return "", fmt.Errorf("name is required")
	}
	if len(trimmed) > scimTokenMaxNameBytes {
		return "", fmt.Errorf("name must be at most %d bytes", scimTokenMaxNameBytes)
	}
	if credentialmeta.HasUnsafeRune(trimmed) {
		return "", fmt.Errorf("name must not contain control or formatting characters")
	}
	if credentialmeta.LooksSecret(trimmed) {
		return "", fmt.Errorf("name must not resemble a bearer token or credential value")
	}
	return trimmed, nil
}

// handleGetSCIMConfig handles GET /api/v1/admin/scim/config.
func (s *Server) handleGetSCIMConfig(w http.ResponseWriter, _ *http.Request) {
	eff := s.effectiveSCIMConfig()
	writeJSON(w, http.StatusOK, scimConfigResponseFromEffective(eff))
}

// handleUpdateSCIMConfig handles PUT /api/v1/admin/scim/config, the only
// write path of the "scim" operational settings section (server-config
// refuses it: rejectSCIMSettingsWrite). Omitted fields keep their value.
// Like PUT /api/v1/admin/chat-retention, every save is written with a
// compare-and-set on the section revision it was read at, and a change is
// recorded in the mutation audit before it is written: a save that cannot be
// audited is refused, and one that fails after its record is recorded as not
// applied.
func (s *Server) handleUpdateSCIMConfig(w http.ResponseWriter, r *http.Request) {
	ops := s.GetOperationalSettings()
	if ops == nil {
		writeError(w, http.StatusNotImplemented, "not_implemented",
			"Updating SCIM settings requires DB-backed operational settings", nil)
		return
	}
	var req SCIMConfigUpdateRequest
	if err := readJSONStrict(w, r, &req); err != nil {
		writeError(w, http.StatusBadRequest, ErrCodeInvalidRequest, "Invalid request body: "+err.Error(), nil)
		return
	}

	ctx := r.Context()
	// The revision is read before the document it guards, so a write that
	// lands in between fails the compare-and-set below instead of being
	// overwritten with values read before it.
	curRev := ops.SectionRevision(opsettings.SCIMSectionName)
	before := scimStoredConfig(ops)
	next := before
	var changedFields []string

	if req.Enabled != nil {
		if *req.Enabled != before.Enabled {
			changedFields = append(changedFields, "enabled")
		}
		next.Enabled = *req.Enabled
	}
	if req.DefaultRole != nil {
		if *req.DefaultRole == "" {
			ValidationError(w, `default_role must be "member" or "viewer"`, map[string]interface{}{"field": "default_role"})
			return
		}
		if *req.DefaultRole != before.DefaultRole {
			changedFields = append(changedFields, "default_role")
		}
		next.DefaultRole = *req.DefaultRole
	}
	if req.MaxTokens != nil {
		if *req.MaxTokens != before.MaxTokens {
			changedFields = append(changedFields, "max_tokens")
		}
		next.MaxTokens = *req.MaxTokens
	}
	if req.TokenMaxExpiryDays != nil {
		if *req.TokenMaxExpiryDays != before.TokenMaxExpiryDays {
			changedFields = append(changedFields, "token_max_expiry_days")
		}
		next.TokenMaxExpiryDays = *req.TokenMaxExpiryDays
	}
	if req.RateLimitPerMinute != nil {
		if *req.RateLimitPerMinute != before.RateLimitPerMinute {
			changedFields = append(changedFields, "rate_limit_per_minute")
		}
		next.RateLimitPerMinute = *req.RateLimitPerMinute
	}
	if req.DeleteMode != nil {
		if *req.DeleteMode == "" {
			ValidationError(w, `delete_mode must be "safe_delete" or "deactivate"`, map[string]interface{}{"field": "delete_mode"})
			return
		}
		if *req.DeleteMode != before.DeleteMode {
			changedFields = append(changedFields, "delete_mode")
		}
		next.DeleteMode = *req.DeleteMode
	}

	en := next.Enabled
	maxTokens := next.MaxTokens
	tokenMaxExpiryDays := next.TokenMaxExpiryDays
	rateLimit := next.RateLimitPerMinute
	settingsDoc := opsettings.SCIMSettings{
		Enabled:            &en,
		DefaultRole:        next.DefaultRole,
		MaxTokens:          &maxTokens,
		TokenMaxExpiryDays: &tokenMaxExpiryDays,
		RateLimitPerMinute: &rateLimit,
		DeleteMode:         next.DeleteMode,
	}
	if errs := settingsDoc.Validate(); len(errs) > 0 {
		ValidationError(w, errs[0].Message, map[string]interface{}{"field": errs[0].Path})
		return
	}

	docBytes, err := json.Marshal(settingsDoc)
	if err != nil {
		slog.Error("Failed to marshal SCIM settings", "error", err)
		InternalError(w)
		return
	}

	// A save that changes nothing writes nothing: no section write, audit
	// record or event.
	if next == before {
		writeJSON(w, http.StatusOK, scimConfigResponseFromEffective(s.effectiveSCIMConfig()))
		return
	}
	// Recorded before the write: a save that cannot be audited is refused.
	if err := s.auditSCIMConfigChange(ctx, scimAuditTypeConfigUpdate, before, next); err != nil {
		slog.Error("PUT scim config: audit record failed; settings not changed", "error", err)
		writeError(w, http.StatusInternalServerError, ErrCodeInternalError,
			"Failed to record the SCIM configuration change; settings not changed", nil)
		return
	}
	if _, err := ops.Update(ctx, opsettings.SCIMSectionName, json.RawMessage(docBytes), scimActorLabelFromContext(ctx), curRev, "managed"); err != nil {
		if aerr := s.auditSCIMConfigChange(ctx, scimAuditTypeConfigNotApplied, before, next); aerr != nil {
			slog.Error("PUT scim config: not-applied audit record failed", "error", aerr)
		}
		switch {
		case errors.Is(err, store.ErrRevisionConflict):
			writeError(w, http.StatusConflict, "revision_conflict",
				"The SCIM configuration was modified concurrently. Please refresh and retry.", nil)
		case errors.Is(err, ErrSectionValidation):
			writeError(w, http.StatusBadRequest, ErrCodeInvalidRequest, err.Error(), nil)
		default:
			slog.Error("Failed to update SCIM configuration", "error", err)
			writeError(w, http.StatusInternalServerError, ErrCodeInternalError, "Failed to update SCIM configuration", nil)
		}
		return
	}

	// Apply through ApplySnapshot so this save uses the canonical
	// snapshot-revision ordering (s.settingsApply) and Layer-1 apply rules
	// rather than mutating s.config.SCIMConfig directly.
	ApplySnapshot(s, ops.Snapshot())

	s.emitSCIMAuditEvent(ctx, auditevent.SCIMEventInput{
		Action:        auditevent.SCIMActionConfigUpdate,
		Principal:     scimPrincipalFromContext(ctx),
		ResourceID:    opsettings.SCIMSectionName,
		ChangedFields: changedFields,
		SourceIP:      s.ResolveClientIP(r),
	})

	writeJSON(w, http.StatusOK, scimConfigResponseFromEffective(s.effectiveSCIMConfig()))
}

// auditSCIMConfigChange writes one mutation audit record for a change of the
// scim section, as auditChatRetentionChange does for chat_retention.
func (s *Server) auditSCIMConfigChange(ctx context.Context, mutation string, before, next opsettings.SCIMConfig) error {
	if s.store == nil {
		return errors.New("no store for the audit record")
	}
	rec := &store.MutationAuditRecord{
		MutationType:  mutation,
		TargetType:    auditevent.SCIMResourceConfig,
		TargetID:      opsettings.SCIMSectionName,
		BeforeSummary: scimConfigAuditSummary(before),
		AfterSummary:  scimConfigAuditSummary(next),
		ExecutorKind:  gcpIAMSurfaceKind,
		ExecutorID:    scimConfigAuditSurface,
		Timestamp:     s.scimNow().UTC(),
	}
	auditActorFromContext(ctx).ApplyActor(rec)
	if rec.ActorPrincipalKind == "" || rec.ActorPrincipalID == "" {
		return errors.New("recording scim change: no actor")
	}
	if err := s.store.CreateMutationAudit(ctx, rec); err != nil {
		return fmt.Errorf("recording scim change: %w", err)
	}
	return nil
}

// handleListSCIMTokens handles GET /api/v1/admin/scim/tokens.
func (s *Server) handleListSCIMTokens(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	includeRevoked := false
	if raw := q.Get("include_revoked"); raw != "" {
		parsed, err := strconv.ParseBool(raw)
		if err != nil {
			ValidationError(w, "invalid include_revoked query parameter: must be a boolean", map[string]interface{}{
				"field": "include_revoked",
			})
			return
		}
		includeRevoked = parsed
	}

	limit := scimTokenListDefaultLimit
	if raw := q.Get("limit"); raw != "" {
		n, err := strconv.Atoi(raw)
		if err != nil || n < 1 || n > scimTokenListMaxLimit {
			ValidationError(w, fmt.Sprintf("invalid limit query parameter: must be an integer between 1 and %d", scimTokenListMaxLimit), map[string]interface{}{
				"field": "limit",
			})
			return
		}
		limit = n
	}

	opts := store.ListOptions{
		Limit:  limit,
		Cursor: strings.TrimSpace(q.Get("cursor")),
	}

	res, err := s.store.ListSCIMTokens(r.Context(), includeRevoked, opts)
	if err != nil {
		if errors.Is(err, store.ErrInvalidCursor) {
			ValidationError(w, "invalid cursor query parameter", map[string]interface{}{
				"field": "cursor",
			})
			return
		}
		slog.Error("Failed to list SCIM tokens", "error", err)
		InternalError(w)
		return
	}

	items := make([]SCIMTokenResponse, 0, len(res.Items))
	for _, tok := range res.Items {
		items = append(items, scimTokenToResponse(tok))
	}
	writeJSON(w, http.StatusOK, SCIMTokenListResponse{
		Items:      items,
		NextCursor: res.NextCursor,
		TotalCount: res.TotalCount,
	})
}

// handleCreateSCIMToken handles POST /api/v1/admin/scim/tokens.
func (s *Server) handleCreateSCIMToken(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")

	var req SCIMTokenCreateRequest
	if err := readJSONStrict(w, r, &req); err != nil {
		writeError(w, http.StatusBadRequest, ErrCodeInvalidRequest, "Invalid request body: "+err.Error(), nil)
		return
	}

	name, err := validateSCIMTokenName(req.Name)
	if err != nil {
		ValidationError(w, err.Error(), map[string]interface{}{"field": "name"})
		return
	}

	if req.ExpiresAt != nil && req.ExpiresInDays != nil {
		ValidationError(w, "expires_at and expires_in_days are mutually exclusive", map[string]interface{}{"field": "expires_at"})
		return
	}

	eff := s.effectiveSCIMConfig()
	now := s.scimNow().UTC()
	maxExpiry := time.Duration(eff.TokenMaxExpiryDays) * 24 * time.Hour
	maxAllowedAt := now.Add(maxExpiry)

	var expiresAt time.Time
	switch {
	case req.ExpiresAt != nil:
		exp := req.ExpiresAt.UTC()
		if !exp.After(now) {
			ValidationError(w, "expires_at must be in the future", map[string]interface{}{"field": "expires_at"})
			return
		}
		if exp.After(maxAllowedAt) {
			ValidationError(w, fmt.Sprintf("expires_at exceeds maximum lifetime of %d days", eff.TokenMaxExpiryDays), map[string]interface{}{"field": "expires_at"})
			return
		}
		expiresAt = exp
	case req.ExpiresInDays != nil:
		if *req.ExpiresInDays < 1 || *req.ExpiresInDays > eff.TokenMaxExpiryDays {
			ValidationError(w, fmt.Sprintf("expires_in_days must be between 1 and %d", eff.TokenMaxExpiryDays), map[string]interface{}{"field": "expires_in_days"})
			return
		}
		expiresAt = now.Add(time.Duration(*req.ExpiresInDays) * 24 * time.Hour)
	default:
		defaultDur := store.SCIMTokenDefaultExpiry
		if defaultDur > maxExpiry {
			defaultDur = maxExpiry
		}
		expiresAt = now.Add(defaultDur)
	}

	rawRandom := make([]byte, scimTokenRandomBytes)
	if _, err := rand.Read(rawRandom); err != nil {
		slog.Error("Failed to generate SCIM token entropy", "error", err)
		InternalError(w)
		return
	}
	encoded := base64.RawURLEncoding.EncodeToString(rawRandom)
	fullToken := store.SCIMTokenPrefix + encoded
	prefix := store.SCIMTokenPrefix + encoded[:scimTokenPrefixChars]
	sum := sha256.Sum256([]byte(fullToken))
	keyHash := hex.EncodeToString(sum[:])

	ctx := r.Context()
	createdBy := scimActorLabelFromContext(ctx)
	auditActor := auditActorFromContext(ctx)

	expCopy := expiresAt
	tok := &store.SCIMToken{
		ID:        uuid.NewString(),
		Name:      name,
		Prefix:    prefix,
		KeyHash:   keyHash,
		CreatedBy: createdBy,
		Created:   now,
		ExpiresAt: &expCopy,
	}

	txErr := s.store.WithTx(ctx, func(tx store.Store) error {
		activeCount, countErr := tx.CountActiveSCIMTokens(ctx, now)
		if countErr != nil {
			return fmt.Errorf("count active SCIM tokens: %w", countErr)
		}
		if activeCount >= eff.MaxTokens {
			return errSCIMTokenLimitExceeded
		}
		if err := tx.CreateSCIMToken(ctx, tok); err != nil {
			return fmt.Errorf("create SCIM token: %w", err)
		}
		auditRec := &store.MutationAuditRecord{
			MutationType: scimAuditTypeTokenCreate,
			TargetType:   auditevent.SCIMResourceToken,
			TargetID:     tok.ID,
			AfterSummary: scimTokenAuditSummary(tok),
			ExecutorKind: scimTokenAuditKind,
			ExecutorID:   scimTokenAuditSurface,
			Timestamp:    now,
		}
		auditActor.ApplyActor(auditRec)
		if err := tx.CreateMutationAudit(ctx, auditRec); err != nil {
			return fmt.Errorf("record SCIM token create audit: %w", err)
		}
		return nil
	})
	if txErr != nil {
		if errors.Is(txErr, errSCIMTokenLimitExceeded) {
			Conflict(w, fmt.Sprintf("active SCIM token limit reached (%d)", eff.MaxTokens))
			return
		}
		slog.Error("Failed to create SCIM token", "error", txErr)
		InternalError(w)
		return
	}

	s.emitSCIMAuditEvent(ctx, auditevent.SCIMEventInput{
		Action:     auditevent.SCIMActionTokenCreate,
		Principal:  scimPrincipalFromContext(ctx),
		ResourceID: tok.ID,
		SourceIP:   s.ResolveClientIP(r),
	})

	writeJSON(w, http.StatusCreated, SCIMTokenCreateResponse{
		SCIMTokenResponse: scimTokenToResponse(*tok),
		Token:             fullToken,
	})
}

// handleRevokeSCIMToken handles POST /api/v1/admin/scim/tokens/{id}/revoke.
// Revoking a token that is already revoked, or that a concurrent request
// revokes first, answers 204 and changes nothing: no write, no second audit
// record or event.
func (s *Server) handleRevokeSCIMToken(w http.ResponseWriter, r *http.Request) {
	id := strings.TrimSpace(r.PathValue("id"))
	if id == "" {
		ValidationError(w, "token id is required", map[string]interface{}{"field": "id"})
		return
	}

	ctx := r.Context()
	now := s.scimNow().UTC()
	revokedBy := scimActorLabelFromContext(ctx)
	auditActor := auditActorFromContext(ctx)

	// tokenID is the stored, canonical ID: the path may name the token in
	// any form uuid.Parse accepts.
	var tokenID string
	alreadyRevoked := false
	txErr := s.store.WithTx(ctx, func(tx store.Store) error {
		existing, err := tx.GetSCIMToken(ctx, id)
		if err != nil {
			return err
		}
		tokenID = existing.ID
		if existing.Revoked {
			alreadyRevoked = true
			return nil
		}
		beforeSummary := scimTokenAuditSummary(existing)
		revoked, err := tx.RevokeSCIMToken(ctx, tokenID, revokedBy, now)
		if err != nil {
			return err
		}
		if !revoked {
			// A concurrent revocation committed after the read above.
			alreadyRevoked = true
			return nil
		}
		afterTok := *existing
		afterTok.Revoked = true
		afterTok.RevokedAt = &now
		afterTok.RevokedBy = revokedBy
		auditRec := &store.MutationAuditRecord{
			MutationType:  scimAuditTypeTokenRevoke,
			TargetType:    auditevent.SCIMResourceToken,
			TargetID:      tokenID,
			BeforeSummary: beforeSummary,
			AfterSummary:  scimTokenAuditSummary(&afterTok),
			ExecutorKind:  scimTokenAuditKind,
			ExecutorID:    scimTokenAuditSurface,
			Timestamp:     now,
		}
		auditActor.ApplyActor(auditRec)
		if err := tx.CreateMutationAudit(ctx, auditRec); err != nil {
			return fmt.Errorf("record SCIM token revoke audit: %w", err)
		}
		return nil
	})
	if txErr != nil {
		if errors.Is(txErr, store.ErrNotFound) {
			NotFound(w, "SCIM token")
			return
		}
		slog.Error("Failed to revoke SCIM token", "token_id", id, "error", txErr)
		InternalError(w)
		return
	}
	if alreadyRevoked {
		w.WriteHeader(http.StatusNoContent)
		return
	}

	s.emitSCIMAuditEvent(ctx, auditevent.SCIMEventInput{
		Action:     auditevent.SCIMActionTokenRevoke,
		Principal:  scimPrincipalFromContext(ctx),
		ResourceID: tokenID,
		SourceIP:   s.ResolveClientIP(r),
	})

	w.WriteHeader(http.StatusNoContent)
}

// handleDeleteSCIMToken handles DELETE /api/v1/admin/scim/tokens/{id}.
func (s *Server) handleDeleteSCIMToken(w http.ResponseWriter, r *http.Request) {
	id := strings.TrimSpace(r.PathValue("id"))
	if id == "" {
		ValidationError(w, "token id is required", map[string]interface{}{"field": "id"})
		return
	}

	ctx := r.Context()
	now := s.scimNow().UTC()
	auditActor := auditActorFromContext(ctx)

	// tokenID is the stored, canonical ID (see handleRevokeSCIMToken).
	var tokenID string
	txErr := s.store.WithTx(ctx, func(tx store.Store) error {
		existing, err := tx.GetSCIMToken(ctx, id)
		if err != nil {
			return err
		}
		tokenID = existing.ID
		beforeSummary := scimTokenAuditSummary(existing)
		if err := tx.DeleteSCIMToken(ctx, tokenID); err != nil {
			return err
		}
		auditRec := &store.MutationAuditRecord{
			MutationType:  scimAuditTypeTokenDelete,
			TargetType:    auditevent.SCIMResourceToken,
			TargetID:      tokenID,
			BeforeSummary: beforeSummary,
			ExecutorKind:  scimTokenAuditKind,
			ExecutorID:    scimTokenAuditSurface,
			Timestamp:     now,
		}
		auditActor.ApplyActor(auditRec)
		if err := tx.CreateMutationAudit(ctx, auditRec); err != nil {
			return fmt.Errorf("record SCIM token delete audit: %w", err)
		}
		return nil
	})
	if txErr != nil {
		if errors.Is(txErr, store.ErrNotFound) {
			NotFound(w, "SCIM token")
			return
		}
		slog.Error("Failed to delete SCIM token", "token_id", id, "error", txErr)
		InternalError(w)
		return
	}

	s.emitSCIMAuditEvent(ctx, auditevent.SCIMEventInput{
		Action:     auditevent.SCIMActionTokenDelete,
		Principal:  scimPrincipalFromContext(ctx),
		ResourceID: tokenID,
		SourceIP:   s.ResolveClientIP(r),
	})

	w.WriteHeader(http.StatusNoContent)
}
