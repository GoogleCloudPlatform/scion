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

package voice

import (
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode"

	"github.com/google/uuid"

	"github.com/GoogleCloudPlatform/scion/pkg/hub/internal/sourceref"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
)

const (
	maxProactiveHTTPBodyBytes = 32 * 1024
	defaultUpdatesPageLimit   = 50
	maxUpdatesPageLimit       = 200
)

// ProactiveHTTPHandler serves the human-only revisioned Voice proactive
// preferences, device permissions, update feed, and item action endpoints.
type ProactiveHTTPHandler struct {
	deps    ProactiveDeps
	metrics *ProactiveMetrics
}

// NewProactiveHTTPHandler constructs a ProactiveHTTPHandler.
func NewProactiveHTTPHandler(deps ProactiveDeps) *ProactiveHTTPHandler {
	return &ProactiveHTTPHandler{
		deps:    deps,
		metrics: DefaultProactiveMetrics(),
	}
}

// SetMetrics overrides the content-free ProactiveMetrics collector used by
// this handler (primarily for isolated tests).
func (h *ProactiveHTTPHandler) SetMetrics(m *ProactiveMetrics) {
	if h == nil {
		return
	}
	h.metrics = m
}

func (h *ProactiveHTTPHandler) activeMetrics() *ProactiveMetrics {
	if h == nil || h.metrics == nil {
		return DefaultProactiveMetrics()
	}
	return h.metrics
}

type proactivePreferencesResponse struct {
	*store.VoiceProactivePreferences
	TimezoneVerified bool `json:"timezone_verified"`
}

type putProactivePreferencesRequest struct {
	Enabled           bool     `json:"enabled"`
	DeliveryMode      string   `json:"delivery_mode"`
	AllowedProjectIDs []string `json:"allowed_project_ids"`
	ProjectScope      string   `json:"project_scope"`
	AllowedAgentIDs   []string `json:"allowed_agent_ids"`
	AgentScope        string   `json:"agent_scope"`
	MutedAgentIDs     []string `json:"muted_agent_ids"`
	AllowedCategories []string `json:"allowed_categories"`
	QuietHoursEnabled bool     `json:"quiet_hours_enabled"`
	QuietStartMinute  *int     `json:"quiet_start_minute,omitempty"`
	QuietEndMinute    *int     `json:"quiet_end_minute,omitempty"`
	QuietTimezone     string   `json:"quiet_timezone"`
	ExpectedRevision  *int64   `json:"expected_revision"`
}

type putDevicePermissionRequest struct {
	DeviceLabel        string `json:"device_label"`
	AllowAnnouncements bool   `json:"allow_announcements"`
	Muted              bool   `json:"muted"`
	ExpectedRevision   *int64 `json:"expected_revision"`
}

type proactiveUpdateView struct {
	*store.VoiceProactiveUpdate
	DecisionStatus string               `json:"decision_status,omitempty"`
	SourceRef      *sourceref.SnakeView `json:"source_ref,omitempty"`
}

// listProactiveUpdatesResponse is the JSON payload for GET /api/v1/voice/updates.
// UnreadPendingCount is page-scoped: it counts only authorized unread rows
// present in Updates on this response page, not across all unseen pages.
type listProactiveUpdatesResponse struct {
	Updates            []proactiveUpdateView `json:"updates"`
	NextCursor         int64                 `json:"next_cursor"`
	ServerTime         string                `json:"server_time"`
	UnreadPendingCount int                   `json:"unread_pending_count"`
}

type postUpdateActionRequest struct {
	Action           string `json:"action"`
	LaterMode        string `json:"later_mode,omitempty"` // "1h" | "next_session"
	ExpectedRevision *int64 `json:"expected_revision"`
	InstallationID   string `json:"installation_id,omitempty"`
	DeviceID         string `json:"device_id,omitempty"`
	SessionID        string `json:"session_id,omitempty"`
	SessionEpoch     uint64 `json:"session_epoch,omitempty"`
	LeaseGeneration  int64  `json:"lease_generation,omitempty"`
}

type postUpdateActionResponse struct {
	Update              *store.VoiceProactiveUpdate `json:"update"`
	PreferencesRevision *int64                      `json:"preferences_revision,omitempty"`
}

func (h *ProactiveHTTPHandler) admitHuman(w http.ResponseWriter, r *http.Request) (AuthSnapshot, bool) {
	if !h.deps.ExperimentEnabled() {
		writeJSONError(w, http.StatusNotFound, "experiment_disabled", "Voice mode is not enabled on this hub")
		return AuthSnapshot{}, false
	}
	if r.Method == http.MethodGet || r.Method == http.MethodHead || r.Method == http.MethodOptions {
		if strings.EqualFold(strings.TrimSpace(r.Header.Get("Sec-Fetch-Site")), "cross-site") {
			writeJSONError(w, http.StatusForbidden, "forbidden", "cross-site request rejected")
			return AuthSnapshot{}, false
		}
	} else if !h.deps.CheckOrigin(r) {
		writeJSONError(w, http.StatusForbidden, "forbidden", "cross-site request rejected")
		return AuthSnapshot{}, false
	}
	admit := h.deps.AdmitUserRequest(r)
	if admit.Status != http.StatusOK {
		writeJSONError(w, admit.Status, admit.Code, admit.Message)
		return AuthSnapshot{}, false
	}
	return admit.Snapshot, true
}

func decodeBoundedJSON(r *http.Request, dst any) error {
	dec := json.NewDecoder(io.LimitReader(r.Body, maxProactiveHTTPBodyBytes))
	dec.DisallowUnknownFields()
	if err := dec.Decode(dst); err != nil {
		return err
	}
	var extra any
	if err := dec.Decode(&extra); err != io.EOF {
		return errors.New("unexpected trailing JSON content")
	}
	return nil
}

func writeJSONOK(w http.ResponseWriter, payload any) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(http.StatusOK)
	_ = json.NewEncoder(w).Encode(payload)
}

func validateInstallationID(id string) bool {
	if id == "" || len(id) > maxProactiveInstallationLen {
		return false
	}
	for _, r := range id {
		if unicode.IsSpace(r) || unicode.IsControl(r) || r > 127 {
			return false
		}
	}
	return true
}

func normalizeUUIDList(in []string) ([]string, error) {
	if len(in) == 0 {
		return []string{}, nil
	}
	out := make([]string, 0, len(in))
	for _, raw := range in {
		u, err := uuid.Parse(strings.TrimSpace(raw))
		if err != nil {
			return nil, errors.New("invalid UUID in scope list")
		}
		s := u.String()
		if !slices.Contains(out, s) {
			out = append(out, s)
		}
	}
	return out, nil
}

// HandlePreferences serves GET and PUT /api/v1/voice/proactive/preferences.
func (h *ProactiveHTTPHandler) HandlePreferences(w http.ResponseWriter, r *http.Request) {
	snap, ok := h.admitHuman(w, r)
	if !ok {
		return
	}
	switch r.Method {
	case http.MethodGet:
		h.handleGetPreferences(w, r, snap)
	case http.MethodPut:
		h.handlePutPreferences(w, r, snap)
	default:
		w.Header().Set("Allow", "GET, PUT")
		writeJSONError(w, http.StatusMethodNotAllowed, "method_not_allowed", "method not allowed")
	}
}

func (h *ProactiveHTTPHandler) handleGetPreferences(w http.ResponseWriter, r *http.Request, snap AuthSnapshot) {
	prefs, err := h.deps.Store().GetPreferences(r.Context(), snap.UserID)
	if err != nil {
		writeJSONError(w, http.StatusInternalServerError, "internal_error", "failed to load proactive preferences")
		return
	}
	writeJSONOK(w, proactivePreferencesResponse{
		VoiceProactivePreferences: prefs,
		TimezoneVerified:          IsVerifiedTimezone(prefs.QuietTimezone),
	})
}

func (h *ProactiveHTTPHandler) handlePutPreferences(w http.ResponseWriter, r *http.Request, snap AuthSnapshot) {
	var req putProactivePreferencesRequest
	if err := decodeBoundedJSON(r, &req); err != nil {
		writeJSONError(w, http.StatusBadRequest, "invalid_request", "invalid JSON body: "+err.Error())
		return
	}
	if req.ExpectedRevision == nil || *req.ExpectedRevision < 0 {
		writeJSONError(w, http.StatusBadRequest, "invalid_request", "expected_revision is required")
		return
	}

	if req.DeliveryMode == "" {
		req.DeliveryMode = store.VoiceProactiveDeliveryCardsOnly
	}
	if req.DeliveryMode != store.VoiceProactiveDeliveryCardsOnly && req.DeliveryMode != store.VoiceProactiveDeliverySpoken {
		writeJSONError(w, http.StatusBadRequest, "invalid_request", "invalid delivery_mode")
		return
	}

	if req.ProjectScope == "" {
		req.ProjectScope = store.VoiceProactiveProjectScopeNone
	}
	switch req.ProjectScope {
	case store.VoiceProactiveProjectScopeNone,
		store.VoiceProactiveProjectScopeSelected,
		store.VoiceProactiveProjectScopeAll:
	default:
		writeJSONError(w, http.StatusBadRequest, "invalid_request", "invalid project_scope")
		return
	}

	if req.AgentScope == "" {
		req.AgentScope = store.VoiceProactiveAgentScopeAllInProjects
	}
	switch req.AgentScope {
	case store.VoiceProactiveAgentScopeAllInProjects,
		store.VoiceProactiveAgentScopeSelected:
	default:
		writeJSONError(w, http.StatusBadRequest, "invalid_request", "invalid agent_scope")
		return
	}

	projIDs, err := normalizeUUIDList(req.AllowedProjectIDs)
	if err != nil {
		writeJSONError(w, http.StatusBadRequest, "invalid_request", "allowed_project_ids: "+err.Error())
		return
	}
	agentIDs, err := normalizeUUIDList(req.AllowedAgentIDs)
	if err != nil {
		writeJSONError(w, http.StatusBadRequest, "invalid_request", "allowed_agent_ids: "+err.Error())
		return
	}
	mutedIDs, err := normalizeUUIDList(req.MutedAgentIDs)
	if err != nil {
		writeJSONError(w, http.StatusBadRequest, "invalid_request", "muted_agent_ids: "+err.Error())
		return
	}

	cats := make([]string, 0, len(req.AllowedCategories))
	for _, c := range req.AllowedCategories {
		if !IsValidProactiveCategory(c) {
			writeJSONError(w, http.StatusBadRequest, "invalid_request", "invalid category in allowed_categories")
			return
		}
		if !slices.Contains(cats, c) {
			cats = append(cats, c)
		}
	}

	if req.QuietStartMinute != nil && (*req.QuietStartMinute < 0 || *req.QuietStartMinute > 1439) {
		writeJSONError(w, http.StatusBadRequest, "invalid_request", "quiet_start_minute must be 0..1439")
		return
	}
	if req.QuietEndMinute != nil && (*req.QuietEndMinute < 0 || *req.QuietEndMinute > 1439) {
		writeJSONError(w, http.StatusBadRequest, "invalid_request", "quiet_end_minute must be 0..1439")
		return
	}
	tz := strings.TrimSpace(req.QuietTimezone)
	if len(tz) > maxProactiveTimezoneLen {
		writeJSONError(w, http.StatusBadRequest, "invalid_request", "quiet_timezone exceeds max length")
		return
	}

	toSave := &store.VoiceProactivePreferences{
		OwnerUserID:       snap.UserID,
		Enabled:           req.Enabled,
		DeliveryMode:      req.DeliveryMode,
		AllowedProjectIDs: projIDs,
		ProjectScope:      req.ProjectScope,
		AllowedAgentIDs:   agentIDs,
		AgentScope:        req.AgentScope,
		MutedAgentIDs:     mutedIDs,
		AllowedCategories: cats,
		QuietHoursEnabled: req.QuietHoursEnabled,
		QuietStartMinute:  req.QuietStartMinute,
		QuietEndMinute:    req.QuietEndMinute,
		QuietTimezone:     tz,
	}

	var saved *store.VoiceProactivePreferences
	err = h.deps.WithTx(r.Context(), func(_ store.Store, txProactive ProactiveStore) error {
		var saveErr error
		saved, saveErr = txProactive.SavePreferences(r.Context(), toSave, *req.ExpectedRevision)
		if saveErr != nil {
			return saveErr
		}
		if !saved.Enabled || saved.DeliveryMode == store.VoiceProactiveDeliveryCardsOnly {
			if cancelErr := txProactive.CancelPendingSpeechForUser(r.Context(), snap.UserID, time.Now().UTC()); cancelErr != nil {
				return cancelErr
			}
		}
		return nil
	})
	if err != nil {
		if errors.Is(err, store.ErrRevisionConflict) {
			writeJSONError(w, http.StatusConflict, "revision_conflict", "preferences were modified concurrently; reload and retry")
			return
		}
		writeJSONError(w, http.StatusInternalServerError, "internal_error", "failed to save proactive preferences")
		return
	}

	if !saved.Enabled || saved.DeliveryMode == store.VoiceProactiveDeliveryCardsOnly || saved.QuietHoursEnabled {
		h.deps.PublishWake(r.Context(), snap.UserID, ProactiveWakeEvent{
			Kind: "prefs_changed",
		})
	}

	writeJSONOK(w, proactivePreferencesResponse{
		VoiceProactivePreferences: saved,
		TimezoneVerified:          IsVerifiedTimezone(saved.QuietTimezone),
	})
}

// HandleDevicePermission serves GET and PUT
// /api/v1/voice/proactive/devices/{installationId}.
func (h *ProactiveHTTPHandler) HandleDevicePermission(w http.ResponseWriter, r *http.Request) {
	snap, ok := h.admitHuman(w, r)
	if !ok {
		return
	}
	installationID := r.PathValue("installationId")
	if !validateInstallationID(installationID) {
		writeJSONError(w, http.StatusBadRequest, "invalid_request", "invalid installationId")
		return
	}

	switch r.Method {
	case http.MethodGet:
		perm, err := h.deps.Store().GetDevicePermission(r.Context(), snap.UserID, installationID)
		if err != nil {
			writeJSONError(w, http.StatusInternalServerError, "internal_error", "failed to load device permission")
			return
		}
		writeJSONOK(w, perm)

	case http.MethodPut:
		var req putDevicePermissionRequest
		if err := decodeBoundedJSON(r, &req); err != nil {
			writeJSONError(w, http.StatusBadRequest, "invalid_request", "invalid JSON body: "+err.Error())
			return
		}
		if req.ExpectedRevision == nil || *req.ExpectedRevision < 0 {
			writeJSONError(w, http.StatusBadRequest, "invalid_request", "expected_revision is required")
			return
		}
		label := strings.TrimSpace(req.DeviceLabel)
		if len(label) > maxProactiveDeviceLabelLen {
			writeJSONError(w, http.StatusBadRequest, "invalid_request", "device_label exceeds max length")
			return
		}

		saved, err := h.deps.Store().SaveDevicePermission(r.Context(), &store.VoiceDevicePermission{
			OwnerUserID:        snap.UserID,
			InstallationID:     installationID,
			DeviceLabel:        label,
			AllowAnnouncements: req.AllowAnnouncements,
			Muted:              req.Muted,
		}, *req.ExpectedRevision)
		if err != nil {
			if errors.Is(err, store.ErrRevisionConflict) {
				writeJSONError(w, http.StatusConflict, "revision_conflict", "device permission was modified concurrently; reload and retry")
				return
			}
			writeJSONError(w, http.StatusInternalServerError, "internal_error", "failed to save device permission")
			return
		}
		if saved.Muted || !saved.AllowAnnouncements {
			h.deps.PublishWake(r.Context(), snap.UserID, ProactiveWakeEvent{
				Kind:           "device_changed",
				InstallationID: installationID,
			})
		}
		writeJSONOK(w, saved)

	default:
		w.Header().Set("Allow", "GET, PUT")
		writeJSONError(w, http.StatusMethodNotAllowed, "method_not_allowed", "method not allowed")
	}
}

// HandleListUpdates serves GET /api/v1/voice/updates.
//
// Contract for unread_pending_count: the field counts only authorized unread
// rows included on the returned page (rows that pass VerifyUpdateSourceAccess
// and isUnreadProactiveBadgeRow). This applies to both delta responses
// (cursor > 0) and paginated initial responses (cursor == 0 when additional
// rows exist beyond limit); the handler intentionally avoids a full scan across
// unseen pages. Clients that paginate or merge deltas (such as the web client)
// recompute their badge from accumulated/merged rows.
func (h *ProactiveHTTPHandler) HandleListUpdates(w http.ResponseWriter, r *http.Request) {
	snap, ok := h.admitHuman(w, r)
	if !ok {
		return
	}
	if r.Method != http.MethodGet {
		w.Header().Set("Allow", http.MethodGet)
		writeJSONError(w, http.StatusMethodNotAllowed, "method_not_allowed", "method not allowed")
		return
	}

	rawQuery := r.URL.Query()
	for k := range rawQuery {
		switch k {
		case "cursor", "limit", "include_archived":
		default:
			writeJSONError(w, http.StatusBadRequest, "invalid_request", "unsupported query parameter")
			return
		}
	}

	var cursor int64
	if raw := rawQuery.Get("cursor"); raw != "" {
		v, err := strconv.ParseInt(raw, 10, 64)
		if err != nil || v < 0 {
			writeJSONError(w, http.StatusBadRequest, "invalid_request", "invalid cursor")
			return
		}
		cursor = v
	}

	limit := defaultUpdatesPageLimit
	if raw := rawQuery.Get("limit"); raw != "" {
		v, err := strconv.Atoi(raw)
		if err != nil || v <= 0 || v > maxUpdatesPageLimit {
			writeJSONError(w, http.StatusBadRequest, "invalid_request", "invalid limit")
			return
		}
		limit = v
	}

	includeArchived := false
	if raw := rawQuery.Get("include_archived"); raw != "" {
		v, err := strconv.ParseBool(raw)
		if err != nil {
			writeJSONError(w, http.StatusBadRequest, "invalid_request", "invalid include_archived")
			return
		}
		includeArchived = v
	}

	rows, err := h.deps.Store().ListUpdates(r.Context(), snap.UserID, store.VoiceProactiveUpdateListOptions{
		Cursor:          cursor,
		Limit:           limit,
		IncludeArchived: includeArchived,
	})
	if err != nil {
		writeJSONError(w, http.StatusInternalServerError, "internal_error", "failed to list proactive updates")
		return
	}

	now := time.Now().UTC()
	nextCursor := cursor
	views := make([]proactiveUpdateView, 0, len(rows))
	unreadPending := 0

	for _, row := range rows {
		if row.CursorSeq > nextCursor {
			nextCursor = row.CursorSeq
		}
		if !row.ExpiresAt.After(now) {
			continue
		}
		access, err := h.deps.VerifyUpdateSourceAccess(r.Context(), snap, row)
		if err != nil || !access.Allowed {
			continue
		}
		viewRow := redactProactiveUpdateForHTTP(row, access)
		views = append(views, proactiveUpdateView{
			VoiceProactiveUpdate: viewRow,
			DecisionStatus:       access.DecisionStatus,
			SourceRef:            access.SourceRef.ToSnake(),
		})
		if isUnreadProactiveBadgeRow(row, now) {
			unreadPending++
		}
	}

	writeJSONOK(w, listProactiveUpdatesResponse{
		Updates:            views,
		NextCursor:         nextCursor,
		ServerTime:         now.Format(time.RFC3339),
		UnreadPendingCount: unreadPending,
	})
}

// isUnreadProactiveBadgeRow reports whether row satisfies the non-access
// portion of the Updates badge unread definition shared by
// GET /api/v1/voice/updates and HubProactiveTriager.CountUnreadUpdates:
// strictly future expiry (matching HTTP, manual Play, and digest), open topic,
// unseen, and in an unread delivery status (pending, card_only, or catch_up).
// Snoozed, spoken, interrupted, claiming, dismissed, resolved, superseded, and
// expired rows are excluded.
func isUnreadProactiveBadgeRow(row *store.VoiceProactiveUpdate, now time.Time) bool {
	if row == nil {
		return false
	}
	if !row.ExpiresAt.After(now) {
		return false
	}
	if row.TopicState != "" && row.TopicState != store.VoiceProactiveTopicOpen {
		return false
	}
	if row.SeenAt != nil {
		return false
	}
	switch row.DeliveryStatus {
	case store.VoiceProactiveStatusPending,
		store.VoiceProactiveStatusCardOnly,
		store.VoiceProactiveStatusCatchUp:
		return true
	default:
		return false
	}
}

func isActiveProactiveDeliveryStatus(status string) bool {
	switch status {
	case store.VoiceProactiveStatusPending,
		store.VoiceProactiveStatusClaiming,
		store.VoiceProactiveStatusCatchUp,
		store.VoiceProactiveStatusCardOnly,
		store.VoiceProactiveStatusSnoozed,
		store.VoiceProactiveStatusSpoken,
		store.VoiceProactiveStatusInterrupted:
		return true
	default:
		return false
	}
}

// ApplyProactiveUpdateAction validates and computes the next state of an update
// item according to the explicit delivery_status and topic_state transition table:
//   - later, dismiss, play: require an active status (pending, claiming,
//     catch_up, card_only, snoozed, spoken, interrupted), topic_state == "open",
//     and an unexpired row.
//   - undo_dismiss: requires dismissed, topic_state == "open", and an unexpired
//     row; restores to card_only without re-announcing.
//   - mark_seen, mute_source: permitted on active, dismissed, closed-topic, and
//     terminal (resolved, superseded, expired) rows; neither mutates
//     delivery_status on terminal, closed-topic, or dismissed rows.
//
// Any disallowed transition returns ErrProactiveActionConflict.
func ApplyProactiveUpdateAction(existing *store.VoiceProactiveUpdate, action, laterMode string, now time.Time) (*store.VoiceProactiveUpdate, error) {
	if existing == nil {
		return nil, ErrProactiveActionConflict
	}
	expired := existing.DeliveryStatus == store.VoiceProactiveStatusExpired || (!existing.ExpiresAt.IsZero() && now.After(existing.ExpiresAt))
	topicClosed := existing.TopicState != store.VoiceProactiveTopicOpen
	effectiveStatus := existing.DeliveryStatus
	if expired {
		effectiveStatus = store.VoiceProactiveStatusExpired
	}

	next := *existing
	switch action {
	case "mark_seen":
		ts := now
		next.SeenAt = &ts
		return &next, nil

	case "mute_source":
		ts := now
		next.ActedOnAt = &ts
		if !expired && !topicClosed && (existing.DeliveryStatus == store.VoiceProactiveStatusPending || existing.DeliveryStatus == store.VoiceProactiveStatusClaiming) {
			next.DeliveryStatus = store.VoiceProactiveStatusCardOnly
		}
		return &next, nil

	case "later":
		if expired || topicClosed || !isActiveProactiveDeliveryStatus(effectiveStatus) {
			return nil, ErrProactiveActionConflict
		}
		next.DeliveryStatus = store.VoiceProactiveStatusSnoozed
		if laterMode == "1h" {
			until := now.Add(time.Hour)
			next.SnoozeUntil = &until
			next.SnoozeNextSession = false
		} else {
			next.SnoozeUntil = nil
			next.SnoozeNextSession = true
		}
		return &next, nil

	case "dismiss":
		if expired || topicClosed || !isActiveProactiveDeliveryStatus(effectiveStatus) {
			return nil, ErrProactiveActionConflict
		}
		ts := now
		next.DeliveryStatus = store.VoiceProactiveStatusDismissed
		next.DismissedAt = &ts
		return &next, nil

	case "undo_dismiss":
		if expired || topicClosed || effectiveStatus != store.VoiceProactiveStatusDismissed {
			return nil, ErrProactiveActionConflict
		}
		next.DeliveryStatus = store.VoiceProactiveStatusCardOnly
		next.DismissedAt = nil
		return &next, nil

	case "play":
		if expired || topicClosed || !isActiveProactiveDeliveryStatus(effectiveStatus) {
			return nil, ErrProactiveActionConflict
		}
		ts := now
		next.ActedOnAt = &ts
		return &next, nil

	default:
		return nil, ErrProactiveInvalidAction
	}
}

// HandleUpdateAction serves POST /api/v1/voice/updates/{id}/action.
func (h *ProactiveHTTPHandler) HandleUpdateAction(w http.ResponseWriter, r *http.Request) {
	snap, ok := h.admitHuman(w, r)
	if !ok {
		return
	}
	if r.Method != http.MethodPost {
		w.Header().Set("Allow", http.MethodPost)
		writeJSONError(w, http.StatusMethodNotAllowed, "method_not_allowed", "method not allowed")
		return
	}

	updateID := r.PathValue("id")
	if _, err := uuid.Parse(updateID); err != nil {
		writeJSONError(w, http.StatusBadRequest, "invalid_request", "invalid update id")
		return
	}

	var req postUpdateActionRequest
	if err := decodeBoundedJSON(r, &req); err != nil {
		writeJSONError(w, http.StatusBadRequest, "invalid_request", "invalid JSON body: "+err.Error())
		return
	}
	if req.ExpectedRevision == nil || *req.ExpectedRevision <= 0 {
		writeJSONError(w, http.StatusBadRequest, "invalid_request", "expected_revision is required")
		return
	}

	switch req.Action {
	case "mark_seen", "later", "dismiss", "undo_dismiss", "mute_source", "play":
	default:
		writeJSONError(w, http.StatusBadRequest, "invalid_request", "invalid action")
		return
	}
	if req.Action == "later" {
		if req.LaterMode == "" {
			req.LaterMode = "1h"
		}
		if req.LaterMode != "1h" && req.LaterMode != "next_session" {
			writeJSONError(w, http.StatusBadRequest, "invalid_request", "later_mode must be 1h or next_session")
			return
		}
	}
	req.InstallationID = strings.TrimSpace(req.InstallationID)
	if req.InstallationID != "" && !validateInstallationID(req.InstallationID) {
		writeJSONError(w, http.StatusBadRequest, "invalid_request", "invalid installation_id")
		return
	}
	req.DeviceID = strings.TrimSpace(req.DeviceID)
	if req.DeviceID != "" && !validateInstallationID(req.DeviceID) {
		writeJSONError(w, http.StatusBadRequest, "invalid_request", "invalid device_id")
		return
	}
	req.SessionID = strings.TrimSpace(req.SessionID)
	if req.SessionID != "" && !validateInstallationID(req.SessionID) {
		writeJSONError(w, http.StatusBadRequest, "invalid_request", "invalid session_id")
		return
	}
	if req.LeaseGeneration < 0 {
		writeJSONError(w, http.StatusBadRequest, "invalid_request", "invalid lease_generation")
		return
	}

	existing, err := h.deps.Store().GetUpdate(r.Context(), snap.UserID, updateID)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			writeJSONError(w, http.StatusNotFound, "not_found", "proactive update not found")
			return
		}
		writeJSONError(w, http.StatusInternalServerError, "internal_error", "failed to load proactive update")
		return
	}

	now := time.Now().UTC().Truncate(time.Microsecond)
	access, err := h.deps.VerifyUpdateSourceAccess(r.Context(), snap, existing)
	if err != nil || !access.Allowed {
		writeJSONError(w, http.StatusNotFound, "not_found", "proactive update source is no longer accessible")
		return
	}

	if existing.Revision != *req.ExpectedRevision {
		writeJSONError(w, http.StatusConflict, "revision_conflict", "update was modified concurrently; reload and retry")
		return
	}

	next, err := ApplyProactiveUpdateAction(existing, req.Action, req.LaterMode, now)
	if err != nil {
		if errors.Is(err, ErrProactiveActionConflict) {
			writeJSONError(w, http.StatusConflict, "action_conflict", "action is not permitted for this update state")
			return
		}
		writeJSONError(w, http.StatusBadRequest, "invalid_request", "invalid action")
		return
	}

	var updated *store.VoiceProactiveUpdate
	var prefsRev *int64

	err = h.deps.WithTx(r.Context(), func(_ store.Store, txProactive ProactiveStore) error {
		var uErr error
		updated, uErr = txProactive.UpdateItemCAS(r.Context(), next, *req.ExpectedRevision)
		if uErr != nil {
			return uErr
		}
		if req.Action == "mute_source" {
			prefs, mErr := txProactive.MuteAgentSource(r.Context(), snap.UserID, existing.SenderAgentID)
			if mErr != nil {
				return mErr
			}
			rev := prefs.Revision
			prefsRev = &rev
		}
		return nil
	})
	if err != nil {
		if errors.Is(err, store.ErrRevisionConflict) {
			writeJSONError(w, http.StatusConflict, "revision_conflict", "update was modified concurrently; reload and retry")
			return
		}
		writeJSONError(w, http.StatusInternalServerError, "internal_error", "failed to apply update action")
		return
	}

	if req.Action == "play" {
		h.deps.PublishWake(r.Context(), snap.UserID, ProactiveWakeEvent{
			Kind:            "update_changed",
			Action:          "play",
			UpdateID:        updated.ID,
			Revision:        updated.Revision,
			PlayToken:       uuid.NewString(),
			CursorSeq:       updated.CursorSeq,
			TopicState:      updated.TopicState,
			InstallationID:  req.InstallationID,
			DeviceID:        req.DeviceID,
			SessionID:       req.SessionID,
			SessionEpoch:    req.SessionEpoch,
			LeaseGeneration: req.LeaseGeneration,
		})
		h.activeMetrics().RecordManualPlay()
	} else {
		h.deps.PublishWake(r.Context(), snap.UserID, ProactiveWakeEvent{
			Kind:       "update_changed",
			CursorSeq:  updated.CursorSeq,
			TopicState: updated.TopicState,
		})
	}
	if req.Action == "mute_source" {
		h.deps.PublishWake(r.Context(), snap.UserID, ProactiveWakeEvent{
			Kind: "prefs_changed",
		})
	}

	// Re-verify live source access after CAS commits so any sensitivity flip,
	// revocation, or lookup error during the transaction withholds Summary in
	// the response without repeating the already-committed action.
	responseAccess := access
	postAccess, postErr := h.deps.VerifyUpdateSourceAccess(r.Context(), snap, updated)
	if postErr != nil || !postAccess.Allowed {
		responseAccess.Sensitive = true
	} else {
		responseAccess.Sensitive = access.Sensitive || postAccess.Sensitive
		if postAccess.SenderAgentSlug != "" {
			responseAccess.SenderAgentSlug = postAccess.SenderAgentSlug
		}
		if postAccess.ProjectSlug != "" {
			responseAccess.ProjectSlug = postAccess.ProjectSlug
		}
	}

	writeJSONOK(w, postUpdateActionResponse{
		Update:              redactProactiveUpdateForHTTP(updated, responseAccess),
		PreferencesRevision: prefsRev,
	})
}

// redactProactiveUpdateForHTTP returns a shallow copy of row with live slug
// overrides applied and Summary scrubbed to "" when access.Sensitive is true,
// preserving the wire shape and leaving stored rows untouched.
func redactProactiveUpdateForHTTP(row *store.VoiceProactiveUpdate, access SourceAccessResult) *store.VoiceProactiveUpdate {
	if row == nil {
		return nil
	}
	cp := *row
	if access.SenderAgentSlug != "" {
		cp.SenderAgentSlug = access.SenderAgentSlug
	}
	if access.ProjectSlug != "" {
		cp.ProjectSlug = access.ProjectSlug
	}
	if access.Sensitive {
		cp.Summary = ""
	}
	return &cp
}
