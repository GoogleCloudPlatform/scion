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
	"encoding/json"
	"fmt"
	"log/slog"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/config"
	"github.com/GoogleCloudPlatform/scion/pkg/experiments"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/scim"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/trigger"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
)

const defaultMaintenanceMessage = "System offline for maintenance"

// MaintenanceState holds runtime maintenance mode state shared between
// the Hub API server and the Web frontend server. It is safe for
// concurrent access.
type MaintenanceState struct {
	mu      sync.RWMutex
	enabled bool
	message string
}

// NewMaintenanceState creates a MaintenanceState with the given initial values.
func NewMaintenanceState(enabled bool, message string) *MaintenanceState {
	return &MaintenanceState{
		enabled: enabled,
		message: message,
	}
}

// IsEnabled returns whether maintenance mode is currently active.
func (ms *MaintenanceState) IsEnabled() bool {
	ms.mu.RLock()
	defer ms.mu.RUnlock()
	return ms.enabled
}

// Message returns the current maintenance message, falling back to the
// default if none is set.
func (ms *MaintenanceState) Message() string {
	ms.mu.RLock()
	defer ms.mu.RUnlock()
	if ms.message == "" {
		return defaultMaintenanceMessage
	}
	return ms.message
}

// State returns the enabled flag and the raw message (no default fallback)
// under one lock, so a caller sees a consistent pair.
func (ms *MaintenanceState) State() (enabled bool, message string) {
	ms.mu.RLock()
	defer ms.mu.RUnlock()
	return ms.enabled, ms.message
}

// SetEnabled enables or disables maintenance mode.
func (ms *MaintenanceState) SetEnabled(v bool) {
	ms.mu.Lock()
	defer ms.mu.Unlock()
	ms.enabled = v
}

// SetMessage updates the maintenance message.
func (ms *MaintenanceState) SetMessage(msg string) {
	ms.mu.Lock()
	defer ms.mu.Unlock()
	ms.message = msg
}

// Set updates both enabled and message atomically.
func (ms *MaintenanceState) Set(enabled bool, message string) {
	ms.mu.Lock()
	defer ms.mu.Unlock()
	ms.enabled = enabled
	ms.message = message
}

// adminModeMiddleware restricts Hub API access to admin users only when
// maintenance mode is enabled. Non-admin users receive a 503 JSON response.
// Agents and brokers are allowed through so that system operations continue
// uninterrupted. The middleware checks the runtime MaintenanceState on every
// request, so toggling maintenance mode takes effect immediately.
func adminModeMiddleware(state *MaintenanceState) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if !state.IsEnabled() {
				next.ServeHTTP(w, r)
				return
			}

			// SCIM 2.0 endpoints must return RFC 7644 application/scim+json
			// 503 with Retry-After during maintenance mode so IdP provisioning
			// engines back off and retry.
			if isSCIMPath(r.URL.Path) {
				w.Header().Set("Retry-After", strconv.Itoa(shutdownRetryAfterSeconds))
				scim.WriteError(w, &scim.ProtocolError{
					Status: http.StatusServiceUnavailable,
					Detail: state.Message(),
				})
				return
			}

			// Allow unauthenticated public settings GET so /login JS boot, Vite
			// dev, and CLI auth login can read branding during maintenance mode.
			if r.Method == http.MethodGet && r.URL.Path == "/api/v1/settings/public" {
				next.ServeHTTP(w, r)
				return
			}

			// Allow agents through — system operations must continue.
			if agent := GetAgentIdentityFromContext(r.Context()); agent != nil {
				next.ServeHTTP(w, r)
				return
			}

			// Allow brokers through — system operations must continue.
			if broker := GetBrokerIdentityFromContext(r.Context()); broker != nil {
				next.ServeHTTP(w, r)
				return
			}

			// Allow admin users through. Maintenance admission uses real (stored)
			// admin status (ptone/scion#8648 D4, RealByDesign) so an admin in
			// view-as-member mode stays admitted and can always reach Exit;
			// downstream handlers still evaluate effective member authority.
			if user := GetUserIdentityFromContext(r.Context()); IsUnscopedLocalPlatformAdmin(unclampedUserForMaintenance(user)) {
				next.ServeHTTP(w, r)
				return
			}

			// Block everyone else with 503.
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusServiceUnavailable)
			_ = json.NewEncoder(w).Encode(map[string]string{
				"error":   "system_maintenance",
				"message": state.Message(),
			})
		})
	}
}

// isMaintenanceBypassRoute reports whether path is exempt from the web
// maintenance-mode gate, applying the same escaped/decoded path normalization
// as isPublicRoute so middleware classification agrees with http.ServeMux.
func isMaintenanceBypassRoute(path string) bool {
	raw, decoded, ok := normalizePublicRoutePath(path)
	if !ok {
		return false
	}
	// Allow Hub API and SCIM 2.0 routes through — they have their own admin
	// mode middleware via the Hub's applyMiddleware chain.
	if strings.HasPrefix(raw, "/api/v1/") || raw == "/scim/v2" || strings.HasPrefix(raw, "/scim/v2/") {
		return true
	}
	if strings.Contains(decoded, "\\") || cleanStaticPath(decoded) != decoded {
		return false
	}
	switch {
	case strings.HasPrefix(raw, "/auth/") || raw == "/login":
		// Allow auth routes so admins can log in.
		return true
	case raw == "/healthz":
		// Allow health checks.
		return true
	case (isStaticAssetPath(raw) && isStaticAssetPath(decoded)) || (strings.HasPrefix(raw, "/brand/") && !strings.Contains(raw, "%")) || isAppIconPath(raw):
		// Allow static assets and branding assets (required for login and maintenance pages).
		return true
	default:
		return false
	}
}

// isMaintenanceBypassRequest reports whether r targets a maintenance-exempt
// web route, checking the escaped request path that http.ServeMux routes on.
func isMaintenanceBypassRequest(r *http.Request) bool {
	if r == nil || r.URL == nil {
		return false
	}
	return isMaintenanceBypassRoute(r.URL.EscapedPath())
}

// adminModeWebMiddleware restricts web frontend access to admin users only
// when maintenance mode is enabled. Auth routes and health checks are always
// allowed through so admins can log in. Non-admin users see a self-contained
// HTML maintenance page.
func (ws *WebServer) adminModeWebMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if ws.maintenance == nil || !ws.maintenance.IsEnabled() {
			next.ServeHTTP(w, r)
			return
		}

		if isMaintenanceBypassRequest(r) {
			next.ServeHTTP(w, r)
			return
		}

		// Allow admin users through. Maintenance admission uses real (stored)
		// admin status (ptone/scion#8648 D4, RealByDesign) so an admin in
		// view-as-member mode stays admitted and can always reach Exit.
		if user := getWebSessionUser(r.Context()); user != nil {
			if realRole := user.realRole(); realRole == "admin" {
				next.ServeHTTP(w, r)
				return
			}
		}

		// Block everyone else with a maintenance page.
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		w.Header().Set("Cache-Control", "no-cache, no-store, must-revalidate")
		w.WriteHeader(http.StatusServiceUnavailable)
		_, _ = fmt.Fprint(w, maintenancePageHTMLWithBranding(ws.resolvedBranding(), ws.maintenance.Message()))
	})
}

// appIconPaths are the root-level app icon and web app manifest files
// from web/public/. Browsers fetch them without credentials (the
// manifest is a CORS request with no cookies), so they must load on the
// maintenance-mode login page too. Keep this list exact rather than
// allowing every root-level file.
var appIconPaths = map[string]bool{
	"/favicon.ico":           true,
	"/favicon.svg":           true,
	"/apple-touch-icon.png":  true,
	"/icon-192.png":          true,
	"/icon-512.png":          true,
	"/icon-maskable-512.png": true,
	"/manifest.webmanifest":  true,
}

// isAppIconPath reports whether path is one of appIconPaths.
func isAppIconPath(path string) bool {
	return appIconPaths[path]
}

// handleAdminMaintenance handles GET and PUT /api/v1/admin/maintenance.
// GET returns the current maintenance state; PUT updates it.
// Authorization: routeGuard checks hub.admin_mode.read; PUT also needs
// hub.admin_mode.update, checked here.
func (s *Server) handleAdminMaintenance(w http.ResponseWriter, r *http.Request) {
	if r.Method == http.MethodPut && !s.requireUpdateOnReadGuardedRoute(w, r, "hub.admin_mode.update") {
		return
	}
	// Whenever OperationalSettings is wired (any DB driver, SQLite included),
	// delegate to DB-backed handlers: maintenance is durable (persisted in
	// hub_settings) and, on postgres, cluster-wide (LISTEN/NOTIFY). An
	// in-memory-only write on a DB-backed hub would be reverted by the next
	// ops.Update re-applying the maintenance row (ptone/scion#1091). Only a hub with no
	// OperationalSettings keeps the in-memory state.
	if ops := s.GetOperationalSettings(); ops != nil {
		switch r.Method {
		case http.MethodGet:
			s.handleGetMaintenanceDB(w, ops)
		case http.MethodPut:
			s.handlePutMaintenanceDB(w, r, ops)
		default:
			MethodNotAllowed(w, http.MethodGet, http.MethodPut)
		}
		return
	}

	switch r.Method {
	case http.MethodGet:
		writeJSON(w, http.StatusOK, map[string]interface{}{
			"enabled": s.maintenance.IsEnabled(),
			"message": s.maintenance.Message(),
		})

	case http.MethodPut:
		var body struct {
			Enabled *bool  `json:"enabled"`
			Message string `json:"message"`
		}
		if err := readJSON(r, &body); err != nil {
			writeError(w, http.StatusBadRequest, ErrCodeInvalidRequest, "Invalid request body", nil)
			return
		}
		if body.Enabled != nil {
			s.maintenance.SetEnabled(*body.Enabled)
		}
		if body.Message != "" {
			s.maintenance.SetMessage(body.Message)
		}
		writeJSON(w, http.StatusOK, map[string]interface{}{
			"enabled": s.maintenance.IsEnabled(),
			"message": s.maintenance.Message(),
		})

	default:
		MethodNotAllowed(w, http.MethodGet, http.MethodPut)
	}
}

// AdminDurableQueueStatus reports one durable queue kind's depth, active lease
// count, and oldest-item age in GET /api/v1/admin/scheduler (§6.5).
type AdminDurableQueueStatus struct {
	Kind             string  `json:"kind"`
	Pending          int64   `json:"pending"`
	Leased           int64   `json:"leased"`
	OldestAgeSeconds float64 `json:"oldestAgeSeconds"`
}

func (s *Server) adminDurableQueues(r *http.Request, now time.Time) ([]AdminDurableQueueStatus, bool) {
	if !s.experimentEnabled(experiments.Triggers) {
		return nil, false
	}
	dqs, ok := s.store.(store.DurableQueueStore)
	if !ok || dqs == nil {
		return nil, false
	}
	stats, err := dqs.DurableQueueStats(r.Context(), trigger.EventQueueKind, "", now)
	if err != nil {
		slog.Warn("admin scheduler: failed to sample durable queue stats",
			"kind", trigger.EventQueueKind, "error", err)
		return nil, false
	}
	oldestAgeSec := 0.0
	if stats.Oldest != nil {
		if age := now.Sub(*stats.Oldest); age > 0 {
			oldestAgeSec = age.Seconds()
		}
	}
	return []AdminDurableQueueStatus{{
		Kind:             trigger.EventQueueKind,
		Pending:          stats.Pending,
		Leased:           stats.Leased,
		OldestAgeSeconds: oldestAgeSec,
	}}, true
}

// handleAdminScheduler handles GET /api/v1/admin/scheduler.
// Returns the scheduler's current status including recurring handlers,
// event handlers, and active one-shot timer count.
// Authorization: enforced by routeGuard via hub.scheduler.read permission.
func (s *Server) handleAdminScheduler(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		MethodNotAllowed(w, http.MethodGet)
		return
	}

	if s.scheduler == nil {
		writeJSON(w, http.StatusOK, map[string]interface{}{
			"status": "not_initialized",
		})
		return
	}

	status := s.scheduler.Status()

	// Fetch recent scheduled events across all projects.
	var events []store.ScheduledEvent
	if s.store != nil {
		result, err := s.store.ListScheduledEvents(r.Context(), store.ScheduledEventFilter{}, store.ListOptions{Limit: 50})
		if err == nil && result != nil {
			events = result.Items
		}
	}

	// Fetch recurring schedules across all projects.
	var schedules []store.Schedule
	if s.store != nil {
		result, err := s.store.ListSchedules(r.Context(), store.ScheduleFilter{}, store.ListOptions{Limit: 100})
		if err == nil && result != nil {
			schedules = result.Items
		}
	}

	now := time.Now().UTC()

	// Exec argv is never shown here (D3): the admin view reveals nothing.
	rev := s.noExecRevealer(r.Context())
	resp := map[string]interface{}{
		"scheduler":          status,
		"scheduledEvents":    s.scheduledEventResponses(r.Context(), rev, events),
		"recurringSchedules": scheduleResponses(rev, schedules),
		"serverTime":         now,
	}
	if queues, ok := s.adminDurableQueues(r, now); ok {
		resp["durableQueues"] = queues
	}
	writeJSON(w, http.StatusOK, resp)
}

// maintenancePageHTML returns a self-contained HTML maintenance page using
// stock Scion branding.
func maintenancePageHTML(message string) string {
	return maintenancePageHTMLWithBranding(nil, message)
}

// maintenancePageHTMLWithBranding returns a self-contained HTML maintenance
// page with Hub branding applied, using the shared renderErrorPage template.
func maintenancePageHTMLWithBranding(b *config.ResolvedBranding, message string) string {
	return renderErrorPageWithBranding(b, brandPageTitle(b, "Maintenance"), "&#128295;", "maintenance", "Under Maintenance", message)
}
