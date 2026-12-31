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

// Package authrefresh implements the Layer 2 key-scoped CAS auth-refresh
// write-back endpoint: POST /api/v1/agents/{agentID}/auth-refresh/{key}
// (ptone/scion#13098).
package authrefresh

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/GoogleCloudPlatform/scion/pkg/api"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/apierr"
	"github.com/GoogleCloudPlatform/scion/pkg/secret"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
)

const (
	// MaxRequestBodyBytes caps the JSON HTTP request body size (128 KiB).
	MaxRequestBodyBytes = 128 * 1024
	// MaxDecodedPayloadBytes caps the decoded credential file payload size (64 KiB).
	MaxDecodedPayloadBytes = 64 * 1024

	// DefaultMinInterval is the default minimum interval between accepted
	// writes per (agentID, key).
	DefaultMinInterval = 5 * time.Minute
	// DefaultMaxPerHour is the default maximum accepted writes per hour per
	// (agentID, key).
	DefaultMaxPerHour = 12
)

// CallerAgent describes the authenticated agent JWT caller.
type CallerAgent struct {
	ID           string
	ProjectID    string
	OriginUserID string
}

// AuditEvent is emitted on every accepted auth-refresh write-back.
// It NEVER contains credential bytes or token values.
type AuditEvent struct {
	AgentID    string
	ProjectID  string
	Scope      string
	ScopeID    string
	Key        string
	OldVersion int
	NewVersion int
}

// Deps supplies the Hub dependencies required by the auth-refresh handler.
type Deps struct {
	ExperimentEnabled          func() bool
	SecretBackend              func() secret.SecretBackend
	CallerAgent                func(ctx context.Context) (CallerAgent, bool)
	AgentStandingForbidden     func(ctx context.Context, w http.ResponseWriter, agentID string) bool
	GetAgent                   func(ctx context.Context, agentID string) (*store.Agent, error)
	IsShellAgent               func(agent *store.Agent) bool
	ResolveHarnessAuthMeta     func(ctx context.Context, agent *store.Agent) *api.HarnessAuthMetadata
	AuthorizeUserSecretRefresh func(ctx context.Context, agent *store.Agent, meta secret.SecretMeta) bool
	RecordAudit                func(ctx context.Context, evt AuditEvent)
}

// RefreshRequest is the JSON request body for POST /api/v1/agents/{id}/auth-refresh/{key}.
type RefreshRequest struct {
	Scope       string `json:"scope"`
	BaseVersion int    `json:"base_version"`
	Value       string `json:"value"`
}

// RefreshResponse is the JSON 200 OK response body.
type RefreshResponse struct {
	Key       string    `json:"key"`
	Scope     string    `json:"scope"`
	Version   int       `json:"version"`
	UpdatedAt time.Time `json:"updated_at"`
}

// RateLimiter enforces per-(agentID, key) minimum interval and hourly burst limits.
type RateLimiter struct {
	mu          sync.Mutex
	minInterval time.Duration
	maxPerHour  int
	now         func() time.Time
	history     map[string][]time.Time
}

// NewRateLimiter creates a RateLimiter with the given minimum interval and
// maximum writes per hour. Zero values use defaults.
func NewRateLimiter(minInterval time.Duration, maxPerHour int) *RateLimiter {
	if minInterval <= 0 {
		minInterval = DefaultMinInterval
	}
	if maxPerHour <= 0 {
		maxPerHour = DefaultMaxPerHour
	}
	return &RateLimiter{
		minInterval: minInterval,
		maxPerHour:  maxPerHour,
		now:         time.Now,
		history:     make(map[string][]time.Time),
	}
}

// Check reports whether a write for (agentID, key) is currently allowed.
// If denied, retryAfter is the suggested wait duration.
func (l *RateLimiter) Check(agentID, key string) (allowed bool, retryAfter time.Duration) {
	if l == nil {
		return true, 0
	}
	now := l.now()
	k := agentID + "\x00" + key

	l.mu.Lock()
	defer l.mu.Unlock()

	ts := pruneOlderThan(l.history[k], now.Add(-time.Hour))
	if len(ts) == 0 {
		delete(l.history, k)
		return true, 0
	}
	l.history[k] = ts

	last := ts[len(ts)-1]
	if elapsed := now.Sub(last); elapsed < l.minInterval {
		return false, l.minInterval - elapsed
	}
	if len(ts) >= l.maxPerHour {
		oldest := ts[0]
		wait := time.Hour - now.Sub(oldest)
		if wait < time.Second {
			wait = time.Second
		}
		return false, wait
	}
	return true, 0
}

// Record logs an accepted write for (agentID, key).
func (l *RateLimiter) Record(agentID, key string) {
	if l == nil {
		return
	}
	now := l.now()
	k := agentID + "\x00" + key

	l.mu.Lock()
	defer l.mu.Unlock()

	ts := pruneOlderThan(l.history[k], now.Add(-time.Hour))
	l.history[k] = append(ts, now)
}

func pruneOlderThan(ts []time.Time, cutoff time.Time) []time.Time {
	idx := 0
	for idx < len(ts) && ts[idx].Before(cutoff) {
		idx++
	}
	if idx == 0 {
		return ts
	}
	return append([]time.Time(nil), ts[idx:]...)
}

// Handler serves POST /api/v1/agents/{agentID}/auth-refresh/{key}.
type Handler struct {
	deps    Deps
	limiter *RateLimiter
}

// NewHandler creates an auth-refresh Handler with default rate limits.
func NewHandler(deps Deps) *Handler {
	return NewHandlerWithLimiter(deps, NewRateLimiter(DefaultMinInterval, DefaultMaxPerHour))
}

// NewHandlerWithLimiter creates an auth-refresh Handler with a custom RateLimiter.
func NewHandlerWithLimiter(deps Deps, limiter *RateLimiter) *Handler {
	return &Handler{
		deps:    deps,
		limiter: limiter,
	}
}

// Handle processes POST /api/v1/agents/{agentID}/auth-refresh/{key}.
// All 7 fail-closed gates are enforced in order.
func (h *Handler) Handle(w http.ResponseWriter, r *http.Request, agentID, key string) {
	if r.Method != http.MethodPost {
		apierr.MethodNotAllowed(w, http.MethodPost)
		return
	}

	ctx := r.Context()

	// Gate 1: hub.auth_secret_refresh_writeback experiment must be enabled.
	if h.deps.ExperimentEnabled == nil || !h.deps.ExperimentEnabled() {
		writeJSONError(w, http.StatusForbidden, "experiment_disabled", "Auth secret refresh write-back experiment is not enabled")
		return
	}

	if key == "" {
		apierr.BadRequest(w, "Secret key is required")
		return
	}

	// Gate 2: Valid matching agent JWT + good standing + non-shell harness.
	if h.deps.CallerAgent == nil {
		apierr.Unauthorized(w)
		return
	}
	caller, ok := h.deps.CallerAgent(ctx)
	if !ok {
		apierr.WriteError(w, http.StatusUnauthorized, apierr.ErrCodeUnauthorized, "This endpoint requires agent authentication", nil)
		return
	}
	if caller.ID != agentID {
		apierr.WriteError(w, http.StatusForbidden, apierr.ErrCodeForbidden, "Agent token does not match the agent ID in the URL", nil)
		return
	}
	if caller.ProjectID == "" {
		apierr.WriteError(w, http.StatusForbidden, apierr.ErrCodeForbidden, "Agent token is missing project scope", nil)
		return
	}
	if h.deps.AgentStandingForbidden != nil && h.deps.AgentStandingForbidden(ctx, w, agentID) {
		return
	}

	if h.deps.GetAgent == nil {
		apierr.InternalError(w)
		return
	}
	agent, err := h.deps.GetAgent(ctx, agentID)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			apierr.NotFound(w, "Agent")
			return
		}
		apierr.InternalError(w)
		return
	}
	if agent.ProjectID != caller.ProjectID {
		apierr.WriteError(w, http.StatusForbidden, apierr.ErrCodeForbidden, "Agent project does not match token project", nil)
		return
	}
	if h.deps.IsShellAgent != nil && h.deps.IsShellAgent(agent) {
		writeJSONError(w, http.StatusForbidden, "shell_agent_not_allowed", "Auth secret refresh write-back is disabled for shell agents")
		return
	}

	// Gate 3: Harness-key binding — key must match a required_files entry with
	// refreshable == true for this agent's own harness.
	var authMeta *api.HarnessAuthMetadata
	if h.deps.ResolveHarnessAuthMeta != nil {
		authMeta = h.deps.ResolveHarnessAuthMeta(ctx, agent)
	}
	if !IsRefreshableKeyForHarness(authMeta, key) {
		writeJSONError(w, http.StatusForbidden, "key_not_refreshable", "Key is not a refreshable auth credential file for this agent's harness")
		return
	}

	var sb secret.SecretBackend
	if h.deps.SecretBackend != nil {
		sb = h.deps.SecretBackend()
	}
	if sb == nil {
		apierr.WriteError(w, http.StatusNotImplemented, apierr.ErrCodeNotImplemented, "No secret backend is configured", nil)
		return
	}

	// Decode and validate request body (capped at 128 KiB).
	limitedBody := io.LimitReader(r.Body, MaxRequestBodyBytes+1)
	rawBody, err := io.ReadAll(limitedBody)
	if err != nil {
		apierr.BadRequest(w, "Failed to read request body")
		return
	}
	if len(rawBody) > MaxRequestBodyBytes {
		writeJSONError(w, http.StatusRequestEntityTooLarge, "payload_too_large", "Request body exceeds maximum allowed size")
		return
	}

	var req RefreshRequest
	if err := json.Unmarshal(rawBody, &req); err != nil {
		apierr.BadRequest(w, "Invalid JSON request body")
		return
	}
	if req.BaseVersion < 1 {
		apierr.BadRequest(w, "base_version must be >= 1")
		return
	}
	if req.Value == "" {
		apierr.BadRequest(w, "value is required")
		return
	}

	decoded, err := base64.StdEncoding.DecodeString(req.Value)
	if err != nil {
		apierr.BadRequest(w, "value must be valid base64")
		return
	}

	// Gate 4: Scope resolution & explicit per-secret opt-in (allow_auth_refresh == true).
	// Compatible with agent_secrets.user_scope_only because the human explicitly
	// opted in this single secret via allow_auth_refresh.
	scope := req.Scope
	if scope == "" {
		scope = store.ScopeProject
	}
	var scopeID string
	switch scope {
	case store.ScopeProject:
		scopeID = agent.ProjectID
	case store.ScopeUser:
		if caller.OriginUserID == "" {
			writeJSONError(w, http.StatusForbidden, "origin_user_required", "User-scoped auth refresh requires an originating user in agent identity")
			return
		}
		scopeID = caller.OriginUserID
	default:
		apierr.BadRequest(w, "scope must be \"project\" or \"user\"")
		return
	}

	meta, err := sb.GetMeta(ctx, key, scope, scopeID)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			apierr.NotFound(w, "Secret")
			return
		}
		apierr.InternalError(w)
		return
	}
	if !meta.AllowAuthRefresh {
		writeJSONError(w, http.StatusForbidden, "auth_refresh_not_enabled", "Secret is not opted in to auth refresh write-back")
		return
	}
	if scope == store.ScopeUser {
		if h.deps.AuthorizeUserSecretRefresh == nil || !h.deps.AuthorizeUserSecretRefresh(ctx, agent, *meta) {
			writeJSONError(w, http.StatusForbidden, "user_secret_refresh_forbidden", "Agent is not authorized to refresh this user-scoped secret")
			return
		}
	}

	// Gate 5: SecretTypeFile + non-empty <= 64 KiB valid UTF-8 JSON object + anti-downgrade check.
	if meta.SecretType != store.SecretTypeFile {
		writeJSONError(w, http.StatusForbidden, "secret_not_file_type", "Auth refresh write-back is only permitted for file secrets")
		return
	}
	newObj, err := validateJSONObjectPayload(decoded)
	if err != nil {
		writeJSONError(w, http.StatusUnprocessableEntity, "invalid_payload", err.Error())
		return
	}

	existingObj, err := fetchExistingJSONObject(ctx, sb, *meta)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			apierr.NotFound(w, "Secret")
			return
		}
		apierr.InternalError(w)
		return
	}
	if err := checkAntiDowngrade(existingObj, newObj); err != nil {
		writeJSONError(w, http.StatusUnprocessableEntity, "payload_downgrade_rejected", err.Error())
		return
	}

	// Gate 7 (pre-write): Per-(agentID, key) rate limit.
	if allowed, retryAfter := h.limiter.Check(agentID, key); !allowed {
		secs := int(retryAfter.Seconds())
		if secs < 1 {
			secs = 1
		}
		w.Header().Set("Retry-After", fmt.Sprintf("%d", secs))
		writeJSONError(w, http.StatusTooManyRequests, "rate_limited", "Auth refresh rate limit exceeded for this agent and key")
		return
	}

	// Gate 6: Compare-and-swap via SecretBackend.SetIfVersion.
	updated, err := sb.SetIfVersion(ctx, &secret.SetSecretInput{
		Name:      key,
		Scope:     scope,
		ScopeID:   scopeID,
		Value:     string(decoded),
		UpdatedBy: "agent:" + agentID,
	}, req.BaseVersion)
	if err != nil {
		var conflict *secret.VersionConflictError
		if errors.As(err, &conflict) {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusConflict)
			_ = json.NewEncoder(w).Encode(map[string]any{
				"code":            "stale_base_version",
				"message":         "Secret version has advanced since base_version",
				"current_version": conflict.CurrentVersion,
			})
			return
		}
		if errors.Is(err, store.ErrNotFound) {
			apierr.NotFound(w, "Secret")
			return
		}
		apierr.InternalError(w)
		return
	}

	// Gate 7 (post-write): Record rate limit hit and emit audit event (NEVER log payload values).
	h.limiter.Record(agentID, key)

	evt := AuditEvent{
		AgentID:    agentID,
		ProjectID:  agent.ProjectID,
		Scope:      scope,
		ScopeID:    scopeID,
		Key:        key,
		OldVersion: req.BaseVersion,
		NewVersion: updated.Version,
	}
	slog.Info("secret.auth_refresh",
		"agent_id", evt.AgentID,
		"project_id", evt.ProjectID,
		"scope", evt.Scope,
		"key", evt.Key,
		"old_version", evt.OldVersion,
		"new_version", evt.NewVersion,
	)
	if h.deps.RecordAudit != nil {
		h.deps.RecordAudit(ctx, evt)
	}

	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusOK)
	_ = json.NewEncoder(w).Encode(RefreshResponse{
		Key:       updated.Name,
		Scope:     updated.Scope,
		Version:   updated.Version,
		UpdatedAt: updated.Updated.UTC(),
	})
}

// IsRefreshableKeyForHarness reports whether key matches a required_files entry
// with Refreshable == true in authMeta.
func IsRefreshableKeyForHarness(authMeta *api.HarnessAuthMetadata, key string) bool {
	if authMeta == nil || key == "" {
		return false
	}
	for _, tm := range authMeta.Types {
		for _, rf := range tm.RequiredFiles {
			if rf.Refreshable && rf.Name == key {
				return true
			}
		}
	}
	return false
}

func validateJSONObjectPayload(decoded []byte) (map[string]any, error) {
	if len(decoded) == 0 {
		return nil, errors.New("decoded payload must not be empty")
	}
	if len(decoded) > MaxDecodedPayloadBytes {
		return nil, errors.New("decoded payload exceeds maximum allowed size of 64 KiB")
	}
	if !utf8.Valid(decoded) {
		return nil, errors.New("decoded payload must be valid UTF-8")
	}
	var obj map[string]any
	if err := json.Unmarshal(decoded, &obj); err != nil || obj == nil {
		return nil, errors.New("decoded payload must be a valid JSON object")
	}
	if len(obj) == 0 {
		return nil, errors.New("decoded payload JSON object must not be empty")
	}
	return obj, nil
}

func fetchExistingJSONObject(ctx context.Context, sb secret.SecretBackend, meta secret.SecretMeta) (map[string]any, error) {
	results, err := sb.FetchValues(ctx, []secret.SecretMeta{meta})
	if err != nil {
		return nil, err
	}
	res, ok := results[meta.ID]
	if !ok {
		return nil, store.ErrNotFound
	}
	if res.Err != nil {
		return nil, res.Err
	}
	var existing map[string]any
	if err := json.Unmarshal([]byte(res.Value), &existing); err != nil {
		// Existing secret was not a JSON object; skip structural comparison.
		return nil, nil
	}
	return existing, nil
}

// checkAntiDowngrade rejects payloads that downgrade an OAuth credential to an
// API-key payload or share no top-level JSON structure with the existing secret.
func checkAntiDowngrade(existingObj, newObj map[string]any) error {
	if len(existingObj) == 0 {
		return nil
	}
	// Reject auth_mode downgrade from OAuth to apikey / api_key.
	if newMode, ok := newObj["auth_mode"].(string); ok {
		normNew := strings.ToLower(strings.TrimSpace(newMode))
		if normNew == "apikey" || normNew == "api_key" {
			existingMode, _ := existingObj["auth_mode"].(string)
			normExisting := strings.ToLower(strings.TrimSpace(existingMode))
			if normExisting != "apikey" && normExisting != "api_key" {
				return errors.New("cannot overwrite OAuth credential with api-key auth_mode")
			}
		}
	}
	// Reject replacing a payload that carries OAuth token fields with an
	// unrelated JSON object that shares zero top-level keys.
	shared := false
	for k := range existingObj {
		if _, ok := newObj[k]; ok {
			shared = true
			break
		}
	}
	if !shared {
		return errors.New("refreshed payload does not match existing credential structure")
	}
	return nil
}

func writeJSONError(w http.ResponseWriter, status int, code, message string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(map[string]any{
		"code":    code,
		"message": message,
	})
}
