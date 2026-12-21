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

//go:build !no_sqlite

package hub

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/config"
	"github.com/GoogleCloudPlatform/scion/pkg/config/pgprovider"
	"github.com/GoogleCloudPlatform/scion/pkg/ent/integrationupdate"
	"github.com/GoogleCloudPlatform/scion/pkg/eventbus"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/internal/hubstorefakes"
	"github.com/GoogleCloudPlatform/scion/pkg/messages"
	"github.com/GoogleCloudPlatform/scion/pkg/plugin"
	"github.com/GoogleCloudPlatform/scion/pkg/secret"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/GoogleCloudPlatform/scion/pkg/store/enttest"
	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// --- mock IntegrationManager ---

// --- Auth tests ---

// Auth tests for integrations endpoints.
//
// Authorization for these routes moved from inline handler checks to the
// route guard (PR-A5 permission conversion). The guard is tested in
// TestIntegrationsHooksPermissionConversion. The tests below verify the
// guard wiring by calling guarded() so the route metadata is applied.

func TestIntegrations_Unauthenticated(t *testing.T) {
	srv, _ := testServer(t)
	ctx := context.Background()
	handler := srv.guarded("/api/v1/admin/integrations", srv.handleAdminIntegrations)
	req := httptest.NewRequest(http.MethodGet, "/api/v1/admin/integrations", nil)
	req = req.WithContext(ctx)
	rr := httptest.NewRecorder()
	handler(rr, req)

	if rr.Code != http.StatusUnauthorized {
		t.Fatalf("expected 401, got %d", rr.Code)
	}
}

func TestIntegrations_NonAdmin(t *testing.T) {
	srv, s := testServer(t)
	ctx := context.Background()
	seedRoleDefinitions(ctx, s)
	memberU := &store.User{ID: tid("integ-member"), Email: "member@example.com", DisplayName: "Member", Role: "member", Status: "active"}
	if err := s.CreateUser(ctx, memberU); err != nil {
		t.Fatalf("create member: %v", err)
	}
	handler := srv.guarded("/api/v1/admin/integrations", srv.handleAdminIntegrations)
	member := NewAuthenticatedUser(tid("integ-member"), "member@example.com", "Member", "member", "cli")
	req := httptest.NewRequest(http.MethodGet, "/api/v1/admin/integrations", nil)
	req = req.WithContext(integSessionContext(ctx, member))
	rr := httptest.NewRecorder()
	handler(rr, req)

	if rr.Code != http.StatusForbidden {
		t.Fatalf("expected 403, got %d", rr.Code)
	}
}

func TestIntegrationByName_Unauthenticated(t *testing.T) {
	srv, _ := testServer(t)
	ctx := context.Background()
	handler := srv.guarded("/api/v1/admin/integrations/", srv.handleAdminIntegrationByName)
	req := httptest.NewRequest(http.MethodGet, "/api/v1/admin/integrations/telegram", nil)
	req = req.WithContext(ctx)
	rr := httptest.NewRecorder()
	handler(rr, req)

	if rr.Code != http.StatusUnauthorized {
		t.Fatalf("expected 401, got %d", rr.Code)
	}
}

func TestIntegrationByName_NonAdmin(t *testing.T) {
	srv, s := testServer(t)
	ctx := context.Background()
	seedRoleDefinitions(ctx, s)
	memberU := &store.User{ID: tid("integ-member2"), Email: "member2@example.com", DisplayName: "Member2", Role: "member", Status: "active"}
	if err := s.CreateUser(ctx, memberU); err != nil {
		t.Fatalf("create member: %v", err)
	}
	handler := srv.guarded("/api/v1/admin/integrations/", srv.handleAdminIntegrationByName)
	member := NewAuthenticatedUser(tid("integ-member2"), "member2@example.com", "Member2", "member", "cli")
	req := httptest.NewRequest(http.MethodGet, "/api/v1/admin/integrations/telegram", nil)
	req = req.WithContext(integSessionContext(ctx, member))
	rr := httptest.NewRecorder()
	handler(rr, req)

	if rr.Code != http.StatusForbidden {
		t.Fatalf("expected 403, got %d", rr.Code)
	}
}

// --- List endpoint ---

func TestListIntegrations_Empty(t *testing.T) {
	srv := &Server{authzService: NewAuthzService(nil, slog.Default())}
	admin := NewAuthenticatedUser("u1", "admin@example.com", "Admin", "admin", "cli")
	req := httptest.NewRequest(http.MethodGet, "/api/v1/admin/integrations", nil)
	req = req.WithContext(integSessionContext(req.Context(), admin))
	rr := httptest.NewRecorder()
	srv.handleAdminIntegrations(rr, req)

	if rr.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d", rr.Code)
	}

	var result []IntegrationSummary
	if err := json.NewDecoder(rr.Body).Decode(&result); err != nil {
		t.Fatalf("decode error: %v", err)
	}
	if len(result) != 0 {
		t.Fatalf("expected empty list, got %d", len(result))
	}
}

func TestListIntegrations_WithPlugins(t *testing.T) {
	mgr := newMockIntegrationManager()
	mgr.plugins["telegram"] = map[string]string{"webhook_listen": ":9094"}
	mgr.plugins["discord"] = map[string]string{"guild_id": "12345"}
	mgr.selfManaged["discord"] = true

	srv := &Server{authzService: NewAuthzService(nil, slog.Default())}
	srv.pluginManager = mgr

	admin := NewAuthenticatedUser("u1", "admin@example.com", "Admin", "admin", "cli")
	req := httptest.NewRequest(http.MethodGet, "/api/v1/admin/integrations", nil)
	req = req.WithContext(integSessionContext(req.Context(), admin))
	rr := httptest.NewRecorder()
	srv.handleAdminIntegrations(rr, req)

	if rr.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d: %s", rr.Code, rr.Body.String())
	}

	var result []IntegrationSummary
	if err := json.NewDecoder(rr.Body).Decode(&result); err != nil {
		t.Fatalf("decode error: %v", err)
	}
	if len(result) != 2 {
		t.Fatalf("expected 2 integrations, got %d", len(result))
	}

	byName := make(map[string]IntegrationSummary)
	for _, s := range result {
		byName[s.Name] = s
	}

	tg, ok := byName["telegram"]
	if !ok {
		t.Fatal("telegram not in list")
	}
	if tg.Platform != "telegram" {
		t.Errorf("expected platform telegram, got %s", tg.Platform)
	}
	if tg.SelfManaged {
		t.Error("telegram should not be self-managed")
	}
	if tg.Status == nil || tg.Status.Version != "v0.8.2" {
		t.Error("expected status with version v0.8.2")
	}

	dc, ok := byName["discord"]
	if !ok {
		t.Fatal("discord not in list")
	}
	if !dc.SelfManaged {
		t.Error("discord should be self-managed")
	}
}

func TestListIntegrations_MethodNotAllowed(t *testing.T) {
	srv := &Server{authzService: NewAuthzService(nil, slog.Default())}
	admin := NewAuthenticatedUser("u1", "admin@example.com", "Admin", "admin", "cli")
	req := httptest.NewRequest(http.MethodPost, "/api/v1/admin/integrations", nil)
	req = req.WithContext(integSessionContext(req.Context(), admin))
	rr := httptest.NewRecorder()
	srv.handleAdminIntegrations(rr, req)

	if rr.Code != http.StatusMethodNotAllowed {
		t.Fatalf("expected 405, got %d", rr.Code)
	}
}

// --- Detail endpoint ---

func TestGetIntegration_NotFound(t *testing.T) {
	mgr := newMockIntegrationManager()
	srv := &Server{authzService: NewAuthzService(nil, slog.Default())}
	srv.pluginManager = mgr

	admin := NewAuthenticatedUser("u1", "admin@example.com", "Admin", "admin", "cli")
	req := httptest.NewRequest(http.MethodGet, "/api/v1/admin/integrations/nonexistent", nil)
	req = req.WithContext(integSessionContext(req.Context(), admin))
	rr := httptest.NewRecorder()
	srv.handleAdminIntegrationByName(rr, req)

	if rr.Code != http.StatusNotFound {
		t.Fatalf("expected 404, got %d", rr.Code)
	}
}

func TestGetIntegration_OK(t *testing.T) {
	mgr := newMockIntegrationManager()
	mgr.plugins["telegram"] = map[string]string{
		"webhook_listen": ":9094",
		"hub_url":        "https://hub.example.com",
		"bot_token":      "should-be-filtered",
	}

	srv := &Server{authzService: NewAuthzService(nil, slog.Default())}
	srv.pluginManager = mgr

	admin := NewAuthenticatedUser("u1", "admin@example.com", "Admin", "admin", "cli")
	req := httptest.NewRequest(http.MethodGet, "/api/v1/admin/integrations/telegram", nil)
	req = req.WithContext(integSessionContext(req.Context(), admin))
	rr := httptest.NewRecorder()
	srv.handleAdminIntegrationByName(rr, req)

	if rr.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d: %s", rr.Code, rr.Body.String())
	}

	var detail IntegrationDetail
	if err := json.NewDecoder(rr.Body).Decode(&detail); err != nil {
		t.Fatalf("decode error: %v", err)
	}

	if detail.Name != "telegram" {
		t.Errorf("expected name telegram, got %s", detail.Name)
	}
	if detail.Platform != "telegram" {
		t.Errorf("expected platform telegram, got %s", detail.Platform)
	}
	if _, ok := detail.Settings["bot_token"]; ok {
		t.Error("bot_token should be filtered from settings")
	}
	if _, ok := detail.Settings["hub_url"]; ok {
		t.Error("hub_url should be filtered from settings")
	}
	if detail.Settings["webhook_listen"] != ":9094" {
		t.Errorf("expected webhook_listen :9094, got %s", detail.Settings["webhook_listen"])
	}
	if detail.Status == nil || !detail.Status.Connected {
		t.Error("expected connected status")
	}
}

func TestGetIntegration_MethodNotAllowed(t *testing.T) {
	srv, s := testServer(t)
	ctx := context.Background()
	seedRoleDefinitions(ctx, s)
	// CO1: Admin access requires role binding.
	createTestUserWithRole(t, s, tid("integ-admin-ma"), "admin-ma@example.com", "admin", store.SystemRoleSuperAdmin)

	admin := NewAuthenticatedUser(tid("integ-admin-ma"), "admin-ma@example.com", "Admin", "admin", "cli")
	req := httptest.NewRequest(http.MethodPut, "/api/v1/admin/integrations/telegram", nil)
	req = req.WithContext(integSessionContext(ctx, admin))
	rr := httptest.NewRecorder()
	srv.handleAdminIntegrationByName(rr, req)

	// PUT on a name with no action path (e.g. /integrations/telegram) is
	// not a supported method (only GET and DELETE are allowed).
	if rr.Code != http.StatusMethodNotAllowed {
		t.Fatalf("expected 405, got %d; body: %s", rr.Code, rr.Body.String())
	}
}

// TestUpdateIntegrationRouting_ByIDIsGetOnly pins the update routes
// (ptone/scion#2422): .../update/{id} is the status lookup and accepts only
// GET, so POST, PUT and DELETE there get 405 with Allow: GET and never start
// an update; only POST on the bare .../update starts one.
func TestUpdateIntegrationRouting_ByIDIsGetOnly(t *testing.T) {
	for _, method := range []string{http.MethodPost, http.MethodPut, http.MethodDelete} {
		t.Run(method+" by id", func(t *testing.T) {
			mgr := newMockIntegrationManager()
			mgr.plugins["telegram"] = map[string]string{}
			mgr.updateErr = fmt.Errorf("update must not run")
			srv, admin, ctx := integAdminServer(t, "upd-id-"+strings.ToLower(method))
			srv.config.MaintenanceConfig.RepoPath = "/some/repo"
			srv.pluginManager = mgr

			req := httptest.NewRequest(method, "/api/v1/admin/integrations/telegram/update/"+uuid.NewString(), nil)
			req = req.WithContext(integSessionContext(ctx, admin))
			rr := httptest.NewRecorder()
			srv.handleAdminIntegrationByName(rr, req)

			if rr.Code != http.StatusMethodNotAllowed {
				t.Fatalf("expected 405, got %d; body: %s", rr.Code, rr.Body.String())
			}
			if allow := rr.Header().Get("Allow"); allow != "GET" {
				t.Errorf("expected Allow header %q, got %q", "GET", allow)
			}
			if len(mgr.updateCalls) != 0 {
				t.Errorf("%s on the by-id path started an update: %v", method, mgr.updateCalls)
			}
		})
	}

	t.Run("GET by id reaches the status lookup", func(t *testing.T) {
		mgr := newMockIntegrationManager()
		mgr.plugins["telegram"] = map[string]string{}
		srv, admin, ctx := integAdminServer(t, "upd-id-get")
		srv.pluginManager = mgr

		req := httptest.NewRequest(http.MethodGet, "/api/v1/admin/integrations/telegram/update/"+uuid.NewString(), nil)
		req = req.WithContext(integSessionContext(ctx, admin))
		rr := httptest.NewRecorder()
		srv.handleAdminIntegrationByName(rr, req)

		if rr.Code == http.StatusMethodNotAllowed {
			t.Fatalf("GET on the by-id path must reach the status lookup, got 405; body: %s", rr.Body.String())
		}
		if len(mgr.updateCalls) != 0 {
			t.Errorf("GET on the by-id path started an update: %v", mgr.updateCalls)
		}
	})

	t.Run("POST on the bare path starts an update", func(t *testing.T) {
		mgr := newMockIntegrationManager()
		mgr.plugins["telegram"] = map[string]string{}
		// The build fails, so the request ends at UpdatePlugin with a 500
		// instead of going on to reconfigure the integration.
		mgr.updateErr = fmt.Errorf("go build failed")
		srv, admin, ctx := integAdminServer(t, "upd-bare-post")
		srv.config.MaintenanceConfig.RepoPath = "/some/repo"
		srv.pluginManager = mgr

		req := httptest.NewRequest(http.MethodPost, "/api/v1/admin/integrations/telegram/update", nil)
		req = req.WithContext(integSessionContext(ctx, admin))
		rr := httptest.NewRecorder()
		srv.handleAdminIntegrationByName(rr, req)

		if rr.Code == http.StatusMethodNotAllowed {
			t.Fatalf("POST on the bare update path got 405; body: %s", rr.Body.String())
		}
		if len(mgr.updateCalls) != 1 || mgr.updateCalls[0] != "telegram" {
			t.Errorf("expected one update of telegram, got %v", mgr.updateCalls)
		}
	})
}

// --- Health endpoint ---

func TestIntegrationHealth_OK(t *testing.T) {
	mgr := newMockIntegrationManager()
	mgr.plugins["telegram"] = map[string]string{}

	srv, s := testServer(t)
	ctx := context.Background()
	seedRoleDefinitions(ctx, s)
	createTestUserWithRole(t, s, tid("integ-health-admin"), "integ-health@example.com", "admin", store.SystemRoleSuperAdmin)
	srv.pluginManager = mgr

	admin := NewAuthenticatedUser(tid("integ-health-admin"), "integ-health@example.com", "Admin", "admin", "cli")
	req := httptest.NewRequest(http.MethodGet, "/api/v1/admin/integrations/telegram/health", nil)
	req = req.WithContext(integSessionContext(ctx, admin))
	rr := httptest.NewRecorder()
	srv.handleAdminIntegrationByName(rr, req)

	if rr.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d: %s", rr.Code, rr.Body.String())
	}

	var status IntegrationStatus
	if err := json.NewDecoder(rr.Body).Decode(&status); err != nil {
		t.Fatalf("decode error: %v", err)
	}
	if status.Health != "healthy" {
		t.Errorf("expected healthy, got %s", status.Health)
	}
	if !status.Connected {
		t.Error("expected connected")
	}
	if status.Version != "v0.8.2" {
		t.Errorf("expected version v0.8.2, got %s", status.Version)
	}
}

func TestIntegrationHealth_NotFound(t *testing.T) {
	mgr := newMockIntegrationManager()
	srv, s := testServer(t)
	ctx := context.Background()
	seedRoleDefinitions(ctx, s)
	createTestUserWithRole(t, s, tid("integ-health-nf"), "integ-health-nf@example.com", "admin", store.SystemRoleSuperAdmin)
	srv.pluginManager = mgr

	admin := NewAuthenticatedUser(tid("integ-health-nf"), "integ-health-nf@example.com", "Admin", "admin", "cli")
	req := httptest.NewRequest(http.MethodGet, "/api/v1/admin/integrations/nonexistent/health", nil)
	req = req.WithContext(integSessionContext(ctx, admin))
	rr := httptest.NewRecorder()
	srv.handleAdminIntegrationByName(rr, req)

	if rr.Code != http.StatusNotFound {
		t.Fatalf("expected 404, got %d", rr.Code)
	}
}

// --- Restart endpoint ---

func TestRestartIntegration_OK(t *testing.T) {
	mgr := newMockIntegrationManager()
	mgr.plugins["telegram"] = map[string]string{}

	srv, s := testServer(t)
	ctx := context.Background()
	seedRoleDefinitions(ctx, s)
	createTestUserWithRole(t, s, tid("integ-restart-admin"), "integ-restart@example.com", "admin", store.SystemRoleSuperAdmin)
	srv.pluginManager = mgr

	admin := NewAuthenticatedUser(tid("integ-restart-admin"), "integ-restart@example.com", "Admin", "admin", "cli")
	req := httptest.NewRequest(http.MethodPost, "/api/v1/admin/integrations/telegram/restart", nil)
	req = req.WithContext(integSessionContext(ctx, admin))
	rr := httptest.NewRecorder()
	srv.handleAdminIntegrationByName(rr, req)

	if rr.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d: %s", rr.Code, rr.Body.String())
	}

	if len(mgr.restartCalls) != 1 || mgr.restartCalls[0] != "telegram" {
		t.Errorf("expected RestartBrokerPlugin call for telegram, got %v", mgr.restartCalls)
	}
}

func TestRestartIntegration_WithSpokeWired(t *testing.T) {
	mgr := newMockIntegrationManager()
	mgr.plugins["discord"] = map[string]string{}

	// Create a FanOutEventBus with a discord spoke.
	inproc := eventbus.NewInProcessEventBus(slog.Default())
	discordBus := eventbus.NewInProcessEventBus(slog.Default())
	// The restarted plugin's bus, which the spoke refresh installs.
	mgr.brokers = map[string]eventbus.EventBus{"discord": eventbus.NewInProcessEventBus(slog.Default())}
	fanout := eventbus.NewFanOutEventBus([]eventbus.NamedEventBus{
		{Name: "inprocess", Bus: inproc},
		{Name: "discord", Bus: discordBus},
	}, slog.Default())

	proxy := NewMessageBrokerProxy(fanout, nil, nil, nil, slog.Default())

	srv, s := testServer(t)
	ctx := context.Background()
	seedRoleDefinitions(ctx, s)
	createTestUserWithRole(t, s, tid("integ-spoke-admin"), "integ-spoke@example.com", "admin", store.SystemRoleSuperAdmin)
	srv.pluginManager = mgr
	srv.SetMessageBrokerProxy(proxy)

	admin := NewAuthenticatedUser(tid("integ-spoke-admin"), "integ-spoke@example.com", "Admin", "admin", "cli")
	req := httptest.NewRequest(http.MethodPost, "/api/v1/admin/integrations/discord/restart", nil)
	req = req.WithContext(integSessionContext(ctx, admin))
	rr := httptest.NewRecorder()
	srv.handleAdminIntegrationByName(rr, req)

	if rr.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d: %s", rr.Code, rr.Body.String())
	}

	var resp map[string]interface{}
	if err := json.Unmarshal(rr.Body.Bytes(), &resp); err != nil {
		t.Fatalf("failed to unmarshal response: %v", err)
	}
	if resp["status"] != "ok" {
		t.Errorf("expected status 'ok', got %v", resp["status"])
	}
	// No warnings expected when spoke is wired.
	if _, hasWarnings := resp["warnings"]; hasWarnings {
		t.Errorf("expected no warnings when spoke is wired, got %v", resp["warnings"])
	}
}

func TestRestartIntegration_WithoutSpokeWired(t *testing.T) {
	mgr := newMockIntegrationManager()
	mgr.plugins["discord"] = map[string]string{}

	// Create a FanOutEventBus WITHOUT a discord spoke.
	inproc := eventbus.NewInProcessEventBus(slog.Default())
	fanout := eventbus.NewFanOutEventBus([]eventbus.NamedEventBus{
		{Name: "inprocess", Bus: inproc},
	}, slog.Default())

	proxy := NewMessageBrokerProxy(fanout, nil, nil, nil, slog.Default())

	// CO1: Use testServer for real store + authz; overlay custom integration components.
	srv, st := testServer(t)
	srv.pluginManager = mgr
	srv.SetMessageBrokerProxy(proxy)

	// Create admin user with super-admin role binding for hub.integrations.update.
	createTestUserWithRole(t, st, tid("u1"), "admin@example.com", "admin", store.SystemRoleSuperAdmin)
	admin := NewAuthenticatedUser(tid("u1"), "admin@example.com", "Admin", "admin", "cli")
	req := httptest.NewRequest(http.MethodPost, "/api/v1/admin/integrations/discord/restart", nil)
	req = req.WithContext(integSessionContext(req.Context(), admin))
	rr := httptest.NewRecorder()
	srv.handleAdminIntegrationByName(rr, req)

	if rr.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d: %s", rr.Code, rr.Body.String())
	}

	var resp map[string]interface{}
	if err := json.Unmarshal(rr.Body.Bytes(), &resp); err != nil {
		t.Fatalf("failed to unmarshal response: %v", err)
	}
	if resp["status"] != "ok" {
		t.Errorf("expected status 'ok', got %v", resp["status"])
	}
	// Warnings expected when spoke is NOT wired.
	warnings, ok := resp["warnings"].([]interface{})
	if !ok || len(warnings) == 0 {
		t.Fatalf("expected warnings when spoke is not wired, got %v", resp["warnings"])
	}
	warning := fmt.Sprintf("%v", warnings[0])
	if !strings.Contains(warning, "not wired") {
		t.Errorf("expected warning about spoke not being wired, got %q", warning)
	}
}

func TestValidateIntegrationWiring_NoProxy(t *testing.T) {
	srv := &Server{authzService: NewAuthzService(nil, slog.Default())}
	warnings := srv.validateIntegrationWiring("discord")
	if len(warnings) != 1 {
		t.Fatalf("expected 1 warning, got %d", len(warnings))
	}
	if !strings.Contains(warnings[0], "message broker not initialized") {
		t.Errorf("unexpected warning: %s", warnings[0])
	}
}

// --- ensureBrokerSpoke tests ---

func TestEnsureBrokerSpoke_AddsWhenMissing(t *testing.T) {
	mgr := newMockIntegrationManager()
	mgr.plugins["discord"] = map[string]string{}

	discordBus := eventbus.NewInProcessEventBus(slog.Default())
	mgr.brokers = map[string]eventbus.EventBus{"discord": discordBus}

	// FanOut has only the inprocess spoke — discord is missing.
	inproc := eventbus.NewInProcessEventBus(slog.Default())
	fanout := eventbus.NewFanOutEventBus([]eventbus.NamedEventBus{
		{Name: "inprocess", Bus: inproc},
	}, slog.Default())

	proxy := NewMessageBrokerProxy(fanout, nil, nil, nil, slog.Default())
	srv := &Server{authzService: NewAuthzService(nil, slog.Default())}
	srv.pluginManager = mgr
	srv.SetMessageBrokerProxy(proxy)

	if fanout.HasSpoke("discord") {
		t.Fatal("precondition failed: discord spoke should not exist yet")
	}

	srv.ensureBrokerSpoke(mgr, "discord")

	if !fanout.HasSpoke("discord") {
		t.Fatal("ensureBrokerSpoke should have added the discord spoke")
	}
}

func TestEnsureBrokerSpoke_NoopWhenAlreadyPresent(t *testing.T) {
	mgr := newMockIntegrationManager()
	mgr.plugins["discord"] = map[string]string{}

	discordBus := eventbus.NewInProcessEventBus(slog.Default())
	mgr.brokers = map[string]eventbus.EventBus{"discord": discordBus}

	// FanOut already has a discord spoke.
	inproc := eventbus.NewInProcessEventBus(slog.Default())
	existingDiscordBus := eventbus.NewInProcessEventBus(slog.Default())
	fanout := eventbus.NewFanOutEventBus([]eventbus.NamedEventBus{
		{Name: "inprocess", Bus: inproc},
		{Name: "discord", Bus: existingDiscordBus},
	}, slog.Default())

	proxy := NewMessageBrokerProxy(fanout, nil, nil, nil, slog.Default())
	srv := &Server{authzService: NewAuthzService(nil, slog.Default())}
	srv.pluginManager = mgr
	srv.SetMessageBrokerProxy(proxy)

	// Should be a no-op — HasSpoke returns true, AddSpoke is never called.
	srv.ensureBrokerSpoke(mgr, "discord")

	if !fanout.HasSpoke("discord") {
		t.Fatal("discord spoke should still exist")
	}
}

func TestEnsureBrokerSpoke_NoProxyIsNoop(t *testing.T) {
	mgr := newMockIntegrationManager()
	mgr.plugins["discord"] = map[string]string{}

	srv := &Server{authzService: NewAuthzService(nil, slog.Default())}
	srv.pluginManager = mgr
	// No proxy set — should not panic.
	srv.ensureBrokerSpoke(mgr, "discord")
}

func TestRestartIntegration_NotFound(t *testing.T) {
	mgr := newMockIntegrationManager()

	srv, s := testServer(t)
	ctx := context.Background()
	seedRoleDefinitions(ctx, s)
	createTestUserWithRole(t, s, tid("integ-notfound-admin"), "integ-notfound@example.com", "admin", store.SystemRoleSuperAdmin)
	srv.pluginManager = mgr

	admin := NewAuthenticatedUser(tid("integ-notfound-admin"), "integ-notfound@example.com", "Admin", "admin", "cli")
	req := httptest.NewRequest(http.MethodPost, "/api/v1/admin/integrations/nonexistent/restart", nil)
	req = req.WithContext(integSessionContext(ctx, admin))
	rr := httptest.NewRecorder()
	srv.handleAdminIntegrationByName(rr, req)

	if rr.Code != http.StatusNotFound {
		t.Fatalf("expected 404, got %d", rr.Code)
	}
}

func TestRestartIntegration_MethodNotAllowed(t *testing.T) {
	mgr := newMockIntegrationManager()
	mgr.plugins["telegram"] = map[string]string{}

	srv, s := testServer(t)
	ctx := context.Background()
	seedRoleDefinitions(ctx, s)
	createTestUserWithRole(t, s, tid("integ-methna-admin"), "integ-methna@example.com", "admin", store.SystemRoleSuperAdmin)
	srv.pluginManager = mgr

	admin := NewAuthenticatedUser(tid("integ-methna-admin"), "integ-methna@example.com", "Admin", "admin", "cli")
	req := httptest.NewRequest(http.MethodGet, "/api/v1/admin/integrations/telegram/restart", nil)
	req = req.WithContext(integSessionContext(ctx, admin))
	rr := httptest.NewRecorder()
	srv.handleAdminIntegrationByName(rr, req)

	if rr.Code != http.StatusMethodNotAllowed {
		t.Fatalf("expected 405, got %d", rr.Code)
	}
}

func TestReconfigureIntegration_PreservesRuntimeKeys(t *testing.T) {
	// Compute the deterministic broker_id that getPluginHubCreds produces.
	pluginBrokerNS := uuid.MustParse("5c104390-a1d0-5e9a-9b1e-5c104390a1d0")
	wantBrokerID := uuid.NewSHA1(pluginBrokerNS, []byte("plugin-broker-telegram")).String()

	mgr := newMockIntegrationManager()
	mgr.plugins["telegram"] = map[string]string{
		"hub_url":          "http://stale:9999",
		"broker_id":        "br-123",
		"hmac_key":         "s3cret",
		"plugin_name":      "telegram",
		"project_slug_map": "proj1:slug1",
		"database_url":     "postgres://localhost/scion",
		"database_driver":  "postgres",
		"webhook_listen":   ":9095",
	}

	srv := &Server{
		config: ServerConfig{HubEndpoint: "http://hub:8080"},
	}

	if err := srv.reconfigureIntegration(context.Background(), mgr, "telegram"); err != nil {
		t.Fatal(err)
	}

	if len(mgr.replaceConfigCalls) != 1 {
		t.Fatalf("expected 1 ReplaceBrokerConfig call, got %d", len(mgr.replaceConfigCalls))
	}

	wantKeys := map[string]string{
		"hub_url":     "http://hub:8080",
		"broker_id":   wantBrokerID,
		"plugin_name": "telegram",
	}
	for k, want := range wantKeys {
		got := mgr.lastReplacedConfig[k]
		if got != want {
			t.Errorf("runtime key %q: got %q, want %q", k, got, want)
		}
	}

	if got := mgr.lastReplacedConfig["webhook_listen"]; got != ":9095" {
		t.Errorf("non-runtime key webhook_listen: got %q, want %q", got, ":9095")
	}
}

func TestReconfigureIntegration_RuntimeKeysWithConfigFile(t *testing.T) {
	pluginBrokerNS := uuid.MustParse("5c104390-a1d0-5e9a-9b1e-5c104390a1d0")
	wantBrokerID := uuid.NewSHA1(pluginBrokerNS, []byte("plugin-broker-telegram")).String()

	tmpDir := t.TempDir()
	cfgFile := filepath.Join(tmpDir, "telegram.yaml")
	if err := os.WriteFile(cfgFile, []byte("webhook_listen: \":9095\"\nwebhook_path: /hook\n"), 0644); err != nil {
		t.Fatal(err)
	}

	mgr := newMockIntegrationManager()
	mgr.plugins["telegram"] = map[string]string{
		"config_file":      cfgFile,
		"hub_url":          "http://stale:9999",
		"broker_id":        "br-456",
		"hmac_key":         "key123",
		"plugin_name":      "telegram",
		"project_slug_map": "p:s",
	}

	srv := &Server{
		config: ServerConfig{HubEndpoint: "http://hub:8080"},
	}

	if err := srv.reconfigureIntegration(context.Background(), mgr, "telegram"); err != nil {
		t.Fatal(err)
	}

	cfg := mgr.lastReplacedConfig

	if cfg["hub_url"] != "http://hub:8080" {
		t.Errorf("hub_url should come from server config: got %q, want %q", cfg["hub_url"], "http://hub:8080")
	}
	if cfg["broker_id"] != wantBrokerID {
		t.Errorf("broker_id should be deterministic UUIDv5: got %q, want %q", cfg["broker_id"], wantBrokerID)
	}
	if cfg["webhook_listen"] != ":9095" {
		t.Errorf("config file key webhook_listen should be present: got %q", cfg["webhook_listen"])
	}
	if cfg["config_file"] != cfgFile {
		t.Errorf("config_file should be carried over: got %q, want %q", cfg["config_file"], cfgFile)
	}
}

// TestReconfigureIntegration_EmptyManagerConfig verifies that hub wiring keys
// are reconstructed from live sources even when the plugin manager's config
// map is empty (the scenario described in issue #430).
func TestReconfigureIntegration_EmptyManagerConfig(t *testing.T) {
	pluginBrokerNS := uuid.MustParse("5c104390-a1d0-5e9a-9b1e-5c104390a1d0")
	wantBrokerID := uuid.NewSHA1(pluginBrokerNS, []byte("plugin-broker-telegram")).String()

	mgr := newMockIntegrationManager()
	mgr.plugins["telegram"] = map[string]string{}

	srv := &Server{
		config: ServerConfig{HubEndpoint: "http://hub:8080"},
	}

	if err := srv.reconfigureIntegration(context.Background(), mgr, "telegram"); err != nil {
		t.Fatal(err)
	}

	cfg := mgr.lastReplacedConfig

	if cfg["hub_url"] != "http://hub:8080" {
		t.Errorf("hub_url should come from server config even with empty manager map: got %q", cfg["hub_url"])
	}
	if cfg["broker_id"] != wantBrokerID {
		t.Errorf("broker_id should be deterministic UUIDv5 even with empty manager map: got %q", cfg["broker_id"])
	}
	if cfg["plugin_name"] != "telegram" {
		t.Errorf("plugin_name should be set even with empty manager map: got %q", cfg["plugin_name"])
	}
	if cfg["hub_inbound_conversation"] != "1" {
		t.Errorf("hub_inbound_conversation should be advertised as \"1\": got %q", cfg["hub_inbound_conversation"])
	}
}

// --- Config PUT endpoint ---

func TestUpdateConfig_NoConfigFile(t *testing.T) {
	mgr := newMockIntegrationManager()
	mgr.plugins["telegram"] = map[string]string{}

	// CO1: Use testServer for real store + authz.
	srv, st := testServer(t)
	srv.pluginManager = mgr

	createTestUserWithRole(t, st, tid("u1"), "admin@example.com", "admin", store.SystemRoleSuperAdmin)
	admin := NewAuthenticatedUser(tid("u1"), "admin@example.com", "Admin", "admin", "cli")
	body := `{"settings":{"webhook_listen":":9095"}}`
	req := httptest.NewRequest(http.MethodPut, "/api/v1/admin/integrations/telegram/config", strings.NewReader(body))
	req = req.WithContext(integSessionContext(req.Context(), admin))
	rr := httptest.NewRecorder()
	srv.handleAdminIntegrationByName(rr, req)

	if rr.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 (no config file), got %d: %s", rr.Code, rr.Body.String())
	}
}

func TestUpdateConfig_WithConfigFile(t *testing.T) {
	dir := t.TempDir()
	configFile := dir + "/telegram.yaml"

	mgr := newMockIntegrationManager()
	mgr.plugins["telegram"] = map[string]string{
		"config_file":    configFile,
		"webhook_listen": ":9094",
	}

	// CO1: Use testServer for real store + authz.
	srv, st := testServer(t)
	srv.pluginManager = mgr

	createTestUserWithRole(t, st, tid("u1-wcf"), "admin-wcf@example.com", "admin", store.SystemRoleSuperAdmin)
	admin := NewAuthenticatedUser(tid("u1-wcf"), "admin-wcf@example.com", "Admin", "admin", "cli")
	body := `{"settings":{"webhook_listen":":9095","db_path":"/tmp/tg.db"}}`
	req := httptest.NewRequest(http.MethodPut, "/api/v1/admin/integrations/telegram/config", strings.NewReader(body))
	req = req.WithContext(integSessionContext(req.Context(), admin))
	rr := httptest.NewRecorder()
	srv.handleAdminIntegrationByName(rr, req)

	if rr.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d: %s", rr.Code, rr.Body.String())
	}

	if len(mgr.replaceConfigCalls) != 1 {
		t.Errorf("expected 1 ReplaceBrokerConfig call, got %d", len(mgr.replaceConfigCalls))
	}
}

// The config PUT merges settings key by key (ptone/scion#3913): a key the
// body omits keeps its stored value, a sent value (including "") replaces
// it, and a key sent as null is deleted from the stored config, so the
// plugin's own default applies again. The reconfigure push carries the
// same merged config.
func TestUpdateConfig_SettingsKeepOverwriteNullDelete(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	dir := t.TempDir()
	configFile := filepath.Join(dir, "telegram.yaml")
	seed := "webhook_listen: \":9094\"\ndb_path: /var/tg.db\ninbound_mode: webhook\nallowed_chat_ids: \"1,2\"\n"
	if err := os.WriteFile(configFile, []byte(seed), 0600); err != nil {
		t.Fatal(err)
	}

	mgr := newMockIntegrationManager()
	mgr.plugins["telegram"] = map[string]string{"config_file": configFile}

	srv, st := testServer(t)
	srv.pluginManager = mgr

	createTestUserWithRole(t, st, tid("u1-kond"), "admin-kond@example.com", "admin", store.SystemRoleSuperAdmin)
	admin := NewAuthenticatedUser(tid("u1-kond"), "admin-kond@example.com", "Admin", "admin", "cli")
	body := `{"settings":{"webhook_listen":":9095","db_path":null,"inbound_mode":""}}`
	req := httptest.NewRequest(http.MethodPut, "/api/v1/admin/integrations/telegram/config", strings.NewReader(body))
	req = req.WithContext(integSessionContext(req.Context(), admin))
	rr := httptest.NewRecorder()
	srv.handleAdminIntegrationByName(rr, req)
	require.Equal(t, http.StatusOK, rr.Code, rr.Body.String())

	provider, err := config.NewYAMLConfigProvider(configFile)
	require.NoError(t, err)
	stored, err := provider.Load(context.Background())
	require.NoError(t, err)
	assert.Equal(t, map[string]string{
		"webhook_listen":   ":9095", // sent: overwritten
		"inbound_mode":     "",      // sent as "": stored as ""
		"allowed_chat_ids": "1,2",   // omitted: kept
	}, stored, "db_path was sent as null and must be deleted")

	require.Len(t, mgr.replaceConfigCalls, 1)
	assert.NotContains(t, mgr.lastReplacedConfig, "db_path")
	assert.Equal(t, ":9095", mgr.lastReplacedConfig["webhook_listen"])
	assert.Equal(t, "1,2", mgr.lastReplacedConfig["allowed_chat_ids"])
}

// A settings key sent as null that is not stored is a no-op, and a body
// whose only setting is null still saves (it is a non-empty map).
func TestUpdateConfig_SettingsNullForUnstoredKeyIsNoOp(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	dir := t.TempDir()
	configFile := filepath.Join(dir, "telegram.yaml")
	if err := os.WriteFile(configFile, []byte("webhook_listen: \":9094\"\n"), 0600); err != nil {
		t.Fatal(err)
	}

	mgr := newMockIntegrationManager()
	mgr.plugins["telegram"] = map[string]string{"config_file": configFile}

	srv, st := testServer(t)
	srv.pluginManager = mgr

	createTestUserWithRole(t, st, tid("u1-knul"), "admin-knul@example.com", "admin", store.SystemRoleSuperAdmin)
	admin := NewAuthenticatedUser(tid("u1-knul"), "admin-knul@example.com", "Admin", "admin", "cli")
	body := `{"settings":{"db_path":null}}`
	req := httptest.NewRequest(http.MethodPut, "/api/v1/admin/integrations/telegram/config", strings.NewReader(body))
	req = req.WithContext(integSessionContext(req.Context(), admin))
	rr := httptest.NewRecorder()
	srv.handleAdminIntegrationByName(rr, req)
	require.Equal(t, http.StatusOK, rr.Code, rr.Body.String())

	provider, err := config.NewYAMLConfigProvider(configFile)
	require.NoError(t, err)
	stored, err := provider.Load(context.Background())
	require.NoError(t, err)
	assert.Equal(t, map[string]string{"webhook_listen": ":9094"}, stored)
}

// A config PUT for a plugin with no usable stored config stores the sent
// keys. The YAML case has no config file yet. The Postgres case has a row
// whose config is JSON null, which the provider loads as a nil map; the
// merge must not write into that nil map.
func TestUpdateConfig_NoStoredConfigStoresNewKeys(t *testing.T) {
	t.Run("yaml_missing_file", func(t *testing.T) {
		t.Setenv("HOME", t.TempDir())
		configFile := filepath.Join(t.TempDir(), "telegram.yaml")

		mgr := newMockIntegrationManager()
		mgr.plugins["telegram"] = map[string]string{"config_file": configFile}

		srv, st := testServer(t)
		srv.pluginManager = mgr

		createTestUserWithRole(t, st, tid("u1-nsc"), "admin-nsc@example.com", "admin", store.SystemRoleSuperAdmin)
		admin := NewAuthenticatedUser(tid("u1-nsc"), "admin-nsc@example.com", "Admin", "admin", "cli")
		body := `{"settings":{"webhook_listen":":9095","db_path":null}}`
		req := httptest.NewRequest(http.MethodPut, "/api/v1/admin/integrations/telegram/config", strings.NewReader(body))
		req = req.WithContext(integSessionContext(req.Context(), admin))
		rr := httptest.NewRecorder()
		srv.handleAdminIntegrationByName(rr, req)
		require.Equal(t, http.StatusOK, rr.Code, rr.Body.String())

		provider, err := config.NewYAMLConfigProvider(configFile)
		require.NoError(t, err)
		stored, err := provider.Load(context.Background())
		require.NoError(t, err)
		assert.Equal(t, map[string]string{"webhook_listen": ":9095"}, stored)
	})

	t.Run("postgres_null_config_row", func(t *testing.T) {
		if !enttest.Active() {
			t.Skip("requires Postgres backend; set SCION_TEST_POSTGRES_URL and build with -tags integration")
		}
		t.Setenv("HOME", t.TempDir())
		client := enttest.NewClient(t)
		ctx := context.Background()

		// Saving a nil map stores the JSON literal null, which Load
		// returns as a nil map with no error.
		provider := pgprovider.NewPostgresConfigProvider(client, "discord")
		require.NoError(t, provider.Save(ctx, nil))
		loaded, err := provider.Load(ctx)
		require.NoError(t, err)
		require.Nil(t, loaded, "precondition: a null config row loads as a nil map")

		mgr := newMockIntegrationManager()
		mgr.plugins["discord"] = map[string]string{}
		mgr.deploymentModes["discord"] = plugin.DeploymentModeHA

		srv, _, adminCtx := integAdminServer(t, "nsc-pg")
		srv.dbDriver = "postgres"
		srv.pluginManager = mgr
		srv.entClient = client

		body := `{"settings":{"guild_id":"12345"}}`
		req := httptest.NewRequest(http.MethodPut, "/api/v1/admin/integrations/discord/config", strings.NewReader(body))
		req = req.WithContext(adminCtx)
		rr := httptest.NewRecorder()
		srv.handleAdminIntegrationByName(rr, req)
		require.Equal(t, http.StatusOK, rr.Code, rr.Body.String())

		stored, err := provider.Load(ctx)
		require.NoError(t, err)
		assert.Equal(t, map[string]string{"guild_id": "12345"}, stored)
	})
}

func TestUpdateConfig_InstalledButNotLoaded(t *testing.T) {
	// Regression test for the PUT /config 404: a freshly installed plugin whose
	// LoadOne failed (required fields like bot_token missing) is registered in
	// settings.yaml but absent from the plugin manager. GET falls back to a
	// settings.yaml stub, and PUT must accept the same fallback — otherwise the
	// required fields can never be saved and the plugin can never activate.
	tmpHome := t.TempDir()
	t.Setenv("HOME", tmpHome)
	if err := os.MkdirAll(filepath.Join(tmpHome, ".scion"), 0700); err != nil {
		t.Fatal(err)
	}
	if err := config.AddPluginToSettings("telegram", "~/.scion/scion-telegram.yaml"); err != nil {
		t.Fatal(err)
	}

	mgr := newMockIntegrationManager() // telegram NOT loaded in the manager

	// CO1: Use testServer for real store + authz.
	srv, st := testServer(t)
	srv.pluginManager = mgr

	createTestUserWithRole(t, st, tid("u1-inbl"), "admin-inbl@example.com", "admin", store.SystemRoleSuperAdmin)
	admin := NewAuthenticatedUser(tid("u1-inbl"), "admin-inbl@example.com", "Admin", "admin", "cli")
	body := `{"settings":{"webhook_listen":":9095"}}`
	req := httptest.NewRequest(http.MethodPut, "/api/v1/admin/integrations/telegram/config", strings.NewReader(body))
	req = req.WithContext(integSessionContext(req.Context(), admin))
	rr := httptest.NewRecorder()
	srv.handleAdminIntegrationByName(rr, req)

	if rr.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d: %s", rr.Code, rr.Body.String())
	}

	data, err := os.ReadFile(filepath.Join(tmpHome, ".scion", "scion-telegram.yaml"))
	if err != nil {
		t.Fatalf("config file not written: %v", err)
	}
	if !strings.Contains(string(data), "webhook_listen") {
		t.Errorf("config file missing saved setting: %s", string(data))
	}

	if len(mgr.loadOneCalls) != 1 || mgr.loadOneCalls[0] != "telegram" {
		t.Errorf("expected activation LoadOne call for telegram, got %v", mgr.loadOneCalls)
	}
}

func TestUpdateConfig_InstalledButNotLoaded_ActivationFailureIsNonFatal(t *testing.T) {
	tmpHome := t.TempDir()
	t.Setenv("HOME", tmpHome)
	if err := os.MkdirAll(filepath.Join(tmpHome, ".scion"), 0700); err != nil {
		t.Fatal(err)
	}
	if err := config.AddPluginToSettings("telegram", "~/.scion/scion-telegram.yaml"); err != nil {
		t.Fatal(err)
	}

	mgr := newMockIntegrationManager()
	mgr.loadOneErr = fmt.Errorf("bot_token is required")

	// CO1: Use testServer for real store + authz.
	srv, st := testServer(t)
	srv.pluginManager = mgr

	createTestUserWithRole(t, st, tid("u1-actfail"), "admin-actfail@example.com", "admin", store.SystemRoleSuperAdmin)
	admin := NewAuthenticatedUser(tid("u1-actfail"), "admin-actfail@example.com", "Admin", "admin", "cli")
	body := `{"settings":{"webhook_listen":":9095"}}`
	req := httptest.NewRequest(http.MethodPut, "/api/v1/admin/integrations/telegram/config", strings.NewReader(body))
	req = req.WithContext(integSessionContext(req.Context(), admin))
	rr := httptest.NewRecorder()
	srv.handleAdminIntegrationByName(rr, req)

	// Config is persisted even if the plugin still can't load — must be 200.
	if rr.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d: %s", rr.Code, rr.Body.String())
	}
}

func TestUpdateConfig_InvalidBody(t *testing.T) {
	mgr := newMockIntegrationManager()
	mgr.plugins["telegram"] = map[string]string{}

	// CO1: Use testServer for real store + authz.
	srv, st := testServer(t)
	srv.pluginManager = mgr

	createTestUserWithRole(t, st, tid("u1-invbody"), "admin-invbody@example.com", "admin", store.SystemRoleSuperAdmin)
	admin := NewAuthenticatedUser(tid("u1-invbody"), "admin-invbody@example.com", "Admin", "admin", "cli")
	req := httptest.NewRequest(http.MethodPut, "/api/v1/admin/integrations/telegram/config", strings.NewReader("not json"))
	req = req.WithContext(integSessionContext(req.Context(), admin))
	rr := httptest.NewRecorder()
	srv.handleAdminIntegrationByName(rr, req)

	if rr.Code != http.StatusBadRequest {
		t.Fatalf("expected 400, got %d", rr.Code)
	}
}

func TestUpdateConfig_UnknownSecretKey(t *testing.T) {
	mgr := newMockIntegrationManager()
	mgr.plugins["telegram"] = map[string]string{}

	// CO1: Use testServer for real store + authz.
	srv, st := testServer(t)
	srv.pluginManager = mgr

	createTestUserWithRole(t, st, tid("u1-unksec"), "admin-unksec@example.com", "admin", store.SystemRoleSuperAdmin)
	admin := NewAuthenticatedUser(tid("u1-unksec"), "admin-unksec@example.com", "Admin", "admin", "cli")
	body := `{"secrets":{"unknown_key":"value"}}`
	req := httptest.NewRequest(http.MethodPut, "/api/v1/admin/integrations/telegram/config", strings.NewReader(body))
	req = req.WithContext(integSessionContext(req.Context(), admin))
	rr := httptest.NewRecorder()
	srv.handleAdminIntegrationByName(rr, req)

	if rr.Code != http.StatusUnprocessableEntity {
		t.Fatalf("expected 422, got %d: %s", rr.Code, rr.Body.String())
	}
	entries := settingsErrorEntries(t, rr)
	if entries[0].Field != "secrets.unknown_key" {
		t.Errorf("field = %q, want secrets.unknown_key", entries[0].Field)
	}
}

func TestUpdateConfig_NotFound(t *testing.T) {
	// Isolate from any real ~/.scion/settings.yaml so the settings.yaml
	// fallback doesn't find plugins from the host environment.
	t.Setenv("HOME", t.TempDir())

	mgr := newMockIntegrationManager()
	// CO1: Use testServer for real store + authz.
	srv, st := testServer(t)
	srv.pluginManager = mgr

	createTestUserWithRole(t, st, tid("u1-confnf"), "admin-confnf@example.com", "admin", store.SystemRoleSuperAdmin)
	admin := NewAuthenticatedUser(tid("u1-confnf"), "admin-confnf@example.com", "Admin", "admin", "cli")
	body := `{"settings":{}}`
	req := httptest.NewRequest(http.MethodPut, "/api/v1/admin/integrations/nonexistent/config", strings.NewReader(body))
	req = req.WithContext(integSessionContext(req.Context(), admin))
	rr := httptest.NewRecorder()
	srv.handleAdminIntegrationByName(rr, req)

	if rr.Code != http.StatusNotFound {
		t.Fatalf("expected 404, got %d", rr.Code)
	}
}

// --- Helper unit tests ---

func TestResolvePlatform(t *testing.T) {
	tests := []struct {
		name     string
		expected string
	}{
		{"telegram", "telegram"},
		{"discord", "discord"},
		{"slack", "slack"},
		{"chat-app", "gchat"},
		{"custom", "custom"},
	}
	for _, tt := range tests {
		if got := resolvePlatform(tt.name); got != tt.expected {
			t.Errorf("resolvePlatform(%q) = %q, want %q", tt.name, got, tt.expected)
		}
	}
}

func TestFilterSensitiveConfig(t *testing.T) {
	cfg := map[string]string{
		"webhook_listen": ":9094",
		"bot_token":      "secret-token",
		"hub_url":        "https://hub.example.com",
		"hmac_key":       "secret-hmac",
		"broker_id":      "br-123",
		"config_file":    "/etc/telegram.yaml",
		"db_path":        "/var/lib/tg.db",
	}

	filtered := filterSensitiveConfig("telegram", cfg)

	if _, ok := filtered["bot_token"]; ok {
		t.Error("bot_token should be filtered")
	}
	if _, ok := filtered["hub_url"]; ok {
		t.Error("hub_url should be filtered")
	}
	if _, ok := filtered["hmac_key"]; ok {
		t.Error("hmac_key should be filtered")
	}
	if _, ok := filtered["broker_id"]; ok {
		t.Error("broker_id should be filtered")
	}
	if _, ok := filtered["config_file"]; ok {
		t.Error("config_file should be filtered")
	}
	if filtered["webhook_listen"] != ":9094" {
		t.Errorf("expected webhook_listen :9094, got %s", filtered["webhook_listen"])
	}
	if filtered["db_path"] != "/var/lib/tg.db" {
		t.Errorf("expected db_path preserved, got %s", filtered["db_path"])
	}
}

func TestFilterSensitiveConfig_Slack(t *testing.T) {
	cfg := map[string]string{
		"socket_mode":     "true",
		"listen_address":  ":3000",
		"db_path":         "~/.scion/scion-slack.db",
		"agent_cache_ttl": "5m",
		"bot_token":       "xoxb-secret",
		"app_token":       "xapp-secret",
		"signing_secret":  "secret-signing",
		"hub_url":         "https://hub.example.com",
		"config_file":     "/etc/slack.yaml",
	}

	filtered := filterSensitiveConfig("slack", cfg)

	if _, ok := filtered["bot_token"]; ok {
		t.Error("bot_token should be filtered")
	}
	if _, ok := filtered["app_token"]; ok {
		t.Error("app_token should be filtered")
	}
	if _, ok := filtered["signing_secret"]; ok {
		t.Error("signing_secret should be filtered")
	}
	if _, ok := filtered["hub_url"]; ok {
		t.Error("hub_url should be filtered")
	}
	if _, ok := filtered["config_file"]; ok {
		t.Error("config_file should be filtered")
	}
	if filtered["socket_mode"] != "true" {
		t.Errorf("expected socket_mode true, got %s", filtered["socket_mode"])
	}
	if filtered["listen_address"] != ":3000" {
		t.Errorf("expected listen_address :3000, got %s", filtered["listen_address"])
	}
	if filtered["db_path"] != "~/.scion/scion-slack.db" {
		t.Errorf("expected db_path preserved, got %s", filtered["db_path"])
	}
	if filtered["agent_cache_ttl"] != "5m" {
		t.Errorf("expected agent_cache_ttl 5m, got %s", filtered["agent_cache_ttl"])
	}
}

func TestFilterSensitiveConfig_DatabaseSettings(t *testing.T) {
	cfg := map[string]string{
		"webhook_listen":   ":9094",
		"database_driver":  "postgres",
		"database_url":     "host=db.example.internal dbname=hub",
		"plugin_name":      "telegram",
		"project_slug_map": "p1:s1",
	}
	for key := range hubKeys {
		if _, ok := cfg[key]; !ok {
			cfg[key] = "value-" + key
		}
	}
	if len(cfg) != len(hubKeys)+1 {
		t.Fatalf("test input must hold every hub key plus webhook_listen, got %v", cfg)
	}

	filtered := filterSensitiveConfig("telegram", cfg)

	for _, key := range []string{"database_driver", "database_url", "plugin_name", "project_slug_map"} {
		if _, ok := filtered[key]; ok {
			t.Errorf("%s should be filtered", key)
		}
	}
	for key := range hubKeys {
		if _, ok := filtered[key]; ok {
			t.Errorf("hub key %s should be filtered", key)
		}
	}
	if filtered["webhook_listen"] != ":9094" {
		t.Errorf("expected webhook_listen :9094, got %s", filtered["webhook_listen"])
	}
	if len(filtered) != 1 {
		t.Errorf("expected only webhook_listen to remain, got %v", filtered)
	}
}

func TestPluginNameFromKey(t *testing.T) {
	tests := []struct {
		key      string
		expected string
	}{
		{"broker:telegram", "telegram"},
		{"broker:discord", "discord"},
		{"other:telegram", ""},
		{"invalid", ""},
	}
	for _, tt := range tests {
		if got := pluginNameFromKey(tt.key); got != tt.expected {
			t.Errorf("pluginNameFromKey(%q) = %q, want %q", tt.key, got, tt.expected)
		}
	}
}

// --- Unknown endpoint ---

func TestIntegrationByName_UnknownAction(t *testing.T) {
	mgr := newMockIntegrationManager()
	mgr.plugins["telegram"] = map[string]string{}
	srv := &Server{authzService: NewAuthzService(nil, slog.Default())}
	srv.pluginManager = mgr

	admin := NewAuthenticatedUser("u1", "admin@example.com", "Admin", "admin", "cli")
	req := httptest.NewRequest(http.MethodGet, "/api/v1/admin/integrations/telegram/unknown", nil)
	req = req.WithContext(integSessionContext(req.Context(), admin))
	rr := httptest.NewRecorder()
	srv.handleAdminIntegrationByName(rr, req)

	if rr.Code != http.StatusNotFound {
		t.Fatalf("expected 404, got %d", rr.Code)
	}
}

// --- Update endpoint ---

func TestUpdateIntegration_SelfManaged_SQLite(t *testing.T) {
	mgr := newMockIntegrationManager()
	mgr.plugins["telegram"] = map[string]string{}
	mgr.deploymentModes["telegram"] = plugin.DeploymentModeHA

	// CO1: Use testServer for real store + authz.
	srv, st := testServer(t)
	srv.pluginManager = mgr
	// dbDriver is empty → requirePostgres returns 409

	createTestUserWithRole(t, st, tid("u1-smsql"), "admin-smsql@example.com", "admin", store.SystemRoleSuperAdmin)
	admin := NewAuthenticatedUser(tid("u1-smsql"), "admin-smsql@example.com", "Admin", "admin", "cli")
	req := httptest.NewRequest(http.MethodPost, "/api/v1/admin/integrations/telegram/update", nil)
	req = req.WithContext(integSessionContext(req.Context(), admin))
	rr := httptest.NewRecorder()
	srv.handleAdminIntegrationByName(rr, req)

	if rr.Code != http.StatusConflict {
		t.Fatalf("expected 409 for self-managed on SQLite, got %d: %s", rr.Code, rr.Body.String())
	}
}

func TestUpdateIntegration_NotFound(t *testing.T) {
	mgr := newMockIntegrationManager()
	srv, admin, ctx := integAdminServer(t, "upd-nf")
	srv.pluginManager = mgr

	req := httptest.NewRequest(http.MethodPost, "/api/v1/admin/integrations/nonexistent/update", nil)
	req = req.WithContext(integSessionContext(ctx, admin))
	rr := httptest.NewRecorder()
	srv.handleAdminIntegrationByName(rr, req)

	if rr.Code != http.StatusNotFound {
		t.Fatalf("expected 404, got %d", rr.Code)
	}
}

func TestUpdateIntegration_NoRepoPath(t *testing.T) {
	mgr := newMockIntegrationManager()
	mgr.plugins["telegram"] = map[string]string{}

	srv, admin, ctx := integAdminServer(t, "upd-nrp")
	srv.pluginManager = mgr

	req := httptest.NewRequest(http.MethodPost, "/api/v1/admin/integrations/telegram/update", nil)
	req = req.WithContext(integSessionContext(ctx, admin))
	rr := httptest.NewRecorder()
	srv.handleAdminIntegrationByName(rr, req)

	if rr.Code != http.StatusInternalServerError {
		t.Fatalf("expected 500 (no repo path), got %d: %s", rr.Code, rr.Body.String())
	}
}

func TestUpdateIntegration_BuildError(t *testing.T) {
	mgr := newMockIntegrationManager()
	mgr.plugins["telegram"] = map[string]string{}
	mgr.updateErr = fmt.Errorf("go build failed: exit status 1")

	srv, admin, ctx := integAdminServer(t, "upd-bld")
	srv.config.MaintenanceConfig.RepoPath = "/some/repo"
	srv.pluginManager = mgr

	req := httptest.NewRequest(http.MethodPost, "/api/v1/admin/integrations/telegram/update", nil)
	req = req.WithContext(integSessionContext(ctx, admin))
	rr := httptest.NewRecorder()
	srv.handleAdminIntegrationByName(rr, req)

	if rr.Code != http.StatusInternalServerError {
		t.Fatalf("expected 500, got %d: %s", rr.Code, rr.Body.String())
	}
	// Error body should NOT contain raw error details
	if strings.Contains(rr.Body.String(), "go build failed") {
		t.Error("response should not leak internal error details")
	}
}

func TestUpdateIntegration_PermissionError_ExplicitPath(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	mgr := newMockIntegrationManager()
	mgr.plugins["discord"] = map[string]string{}
	mgr.updateErr = &plugin.PermissionError{
		Plugin:       "discord",
		BinaryPath:   "/usr/local/bin/scion-plugin-discord",
		PluginsDir:   "/var/lib/scion/.scion/plugins",
		ExplicitPath: true,
		Err:          os.ErrPermission,
	}

	srv, admin, ctx := integAdminServer(t, "upd-perm-exp")
	srv.config.MaintenanceConfig.RepoPath = "/opt/scion-src"
	srv.pluginManager = mgr

	req := httptest.NewRequest(http.MethodPost, "/api/v1/admin/integrations/discord/update", nil)
	req = req.WithContext(integSessionContext(ctx, admin))
	rr := httptest.NewRecorder()
	srv.handleAdminIntegrationByName(rr, req)

	require.Equal(t, http.StatusUnprocessableEntity, rr.Code, rr.Body.String())

	var errResp ErrorResponse
	require.NoError(t, json.NewDecoder(rr.Body).Decode(&errResp))
	assert.Equal(t, ErrCodeUnprocessable, errResp.Error.Code)
	assert.Contains(t, errResp.Error.Message, "/usr/local/bin/scion-plugin-discord")
	guidance, _ := errResp.Error.Details["guidance"].(string)
	assert.Contains(t, guidance, "server.plugins.broker.discord.path")
	assert.Contains(t, guidance, "scion server restart")
	assert.Contains(t, guidance, "Install")
	assert.Contains(t, guidance, "/var/lib/scion/.scion/plugins/broker")
	assert.Contains(t, guidance, "mktemp -d")
	assert.Contains(t, guidance, "sudo install -m 0755")
	assert.NotContains(t, guidance, "/tmp/scion-plugin-")
}

func TestUpdateIntegration_ReportsRelocation(t *testing.T) {
	t.Run("relocated", func(t *testing.T) {
		t.Setenv("HOME", t.TempDir())
		mgr := newMockIntegrationManager()
		mgr.plugins["discord"] = map[string]string{}
		mgr.updateResult = plugin.UpdateResult{
			BinaryPath:   "/var/lib/scion/.scion/plugins/broker/scion-plugin-discord",
			PreviousPath: "/usr/local/bin/scion-plugin-discord",
			Relocated:    true,
		}

		srv, admin, ctx := integAdminServer(t, "upd-reloc")
		srv.config.MaintenanceConfig.RepoPath = "/opt/scion-src"
		srv.pluginManager = mgr

		req := httptest.NewRequest(http.MethodPost, "/api/v1/admin/integrations/discord/update", nil)
		req = req.WithContext(integSessionContext(ctx, admin))
		rr := httptest.NewRecorder()
		srv.handleAdminIntegrationByName(rr, req)

		require.Equal(t, http.StatusOK, rr.Code, rr.Body.String())

		var body struct {
			Status        string   `json:"status"`
			RelocatedFrom string   `json:"relocated_from"`
			BinaryPath    string   `json:"binary_path"`
			Warnings      []string `json:"warnings"`
		}
		require.NoError(t, json.NewDecoder(rr.Body).Decode(&body))
		assert.Equal(t, "ok", body.Status)
		assert.Equal(t, "/usr/local/bin/scion-plugin-discord", body.RelocatedFrom)
		assert.Equal(t, "/var/lib/scion/.scion/plugins/broker/scion-plugin-discord", body.BinaryPath)
		require.Len(t, body.Warnings, 1)
		assert.Contains(t, body.Warnings[0], "/usr/local/bin/scion-plugin-discord")
		assert.Contains(t, body.Warnings[0], "/var/lib/scion/.scion/plugins/broker/scion-plugin-discord")
	})

	t.Run("in_place", func(t *testing.T) {
		t.Setenv("HOME", t.TempDir())
		mgr := newMockIntegrationManager()
		mgr.plugins["discord"] = map[string]string{}
		mgr.updateResult = plugin.UpdateResult{
			BinaryPath: "/var/lib/scion/.scion/plugins/broker/scion-plugin-discord",
			Relocated:  false,
		}

		srv, admin, ctx := integAdminServer(t, "upd-inplace")
		srv.config.MaintenanceConfig.RepoPath = "/opt/scion-src"
		srv.pluginManager = mgr

		req := httptest.NewRequest(http.MethodPost, "/api/v1/admin/integrations/discord/update", nil)
		req = req.WithContext(integSessionContext(ctx, admin))
		rr := httptest.NewRecorder()
		srv.handleAdminIntegrationByName(rr, req)

		require.Equal(t, http.StatusOK, rr.Code, rr.Body.String())

		var body map[string]interface{}
		require.NoError(t, json.NewDecoder(rr.Body).Decode(&body))
		assert.Equal(t, "ok", body["status"])
		assert.NotContains(t, body, "relocated_from")
		assert.NotContains(t, body, "warnings")
	})
}

func TestUpdateIntegration_PermissionError_PluginsDir(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	mgr := newMockIntegrationManager()
	mgr.plugins["discord"] = map[string]string{}
	mgr.updateErr = &plugin.PermissionError{
		Plugin:       "discord",
		BinaryPath:   "/var/lib/scion/.scion/plugins/broker/scion-plugin-discord",
		ExplicitPath: false,
		Err:          os.ErrPermission,
	}

	srv, admin, ctx := integAdminServer(t, "upd-perm-dir")
	srv.config.MaintenanceConfig.RepoPath = "/opt/scion-src"
	srv.pluginManager = mgr

	req := httptest.NewRequest(http.MethodPost, "/api/v1/admin/integrations/discord/update", nil)
	req = req.WithContext(integSessionContext(ctx, admin))
	rr := httptest.NewRecorder()
	srv.handleAdminIntegrationByName(rr, req)

	require.Equal(t, http.StatusUnprocessableEntity, rr.Code, rr.Body.String())

	var errResp ErrorResponse
	require.NoError(t, json.NewDecoder(rr.Body).Decode(&errResp))
	assert.Equal(t, ErrCodeUnprocessable, errResp.Error.Code)
	assert.Contains(t, errResp.Error.Message, "/var/lib/scion/.scion/plugins/broker")
	guidance, _ := errResp.Error.Details["guidance"].(string)
	assert.Contains(t, guidance, "sudo install -d -m 0755")
}

func TestInstallIntegration_OnPathDoesNotPinExplicitPath(t *testing.T) {
	tmpHome := t.TempDir()
	t.Setenv("HOME", tmpHome)

	binDir := t.TempDir()
	fakeBin := filepath.Join(binDir, "scion-plugin-discord")
	require.NoError(t, os.WriteFile(fakeBin, []byte("#!/bin/sh\n"), 0o755))
	t.Setenv("PATH", binDir+string(os.PathListSeparator)+os.Getenv("PATH"))

	mgr := newMockIntegrationManager()
	srv, admin, ctx := integAdminServer(t, "inst-path-nopin")
	srv.pluginManager = mgr

	req := httptest.NewRequest(http.MethodPost, "/api/v1/admin/integrations/discord/install", nil)
	req = req.WithContext(integSessionContext(ctx, admin))
	rr := httptest.NewRecorder()
	srv.handleAdminIntegrationByName(rr, req)

	require.Equal(t, http.StatusOK, rr.Code, rr.Body.String())
	require.Len(t, mgr.loadOneEntries, 1)
	assert.Empty(t, mgr.loadOneEntries[0].Path, "PATH-discovered install must not set an explicit Path in memory when settings.yaml omits path")
}

// --- Install endpoint ---

func TestInstallIntegration_NilPluginManager(t *testing.T) {
	srv, admin, ctx := integAdminServer(t, "inst-nil")
	// pluginManager intentionally left nil

	req := httptest.NewRequest(http.MethodPost, "/api/v1/admin/integrations/telegram/install", nil)
	req = req.WithContext(integSessionContext(ctx, admin))
	rr := httptest.NewRecorder()
	srv.handleAdminIntegrationByName(rr, req)

	if rr.Code != http.StatusInternalServerError {
		t.Fatalf("expected 500 for nil plugin manager, got %d: %s", rr.Code, rr.Body.String())
	}
}

func TestInstallIntegration_AlreadyInstalled(t *testing.T) {
	mgr := newMockIntegrationManager()
	mgr.plugins["telegram"] = map[string]string{}

	srv, admin, ctx := integAdminServer(t, "inst-dup")
	srv.pluginManager = mgr

	req := httptest.NewRequest(http.MethodPost, "/api/v1/admin/integrations/telegram/install", nil)
	req = req.WithContext(integSessionContext(ctx, admin))
	rr := httptest.NewRecorder()
	srv.handleAdminIntegrationByName(rr, req)

	if rr.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 for already-installed, got %d: %s", rr.Code, rr.Body.String())
	}
}

func TestInstallIntegration_UnknownPlugin(t *testing.T) {
	mgr := newMockIntegrationManager()

	srv, admin, ctx := integAdminServer(t, "inst-unk")
	srv.pluginManager = mgr

	req := httptest.NewRequest(http.MethodPost, "/api/v1/admin/integrations/evil-plugin/install", nil)
	req = req.WithContext(integSessionContext(ctx, admin))
	rr := httptest.NewRecorder()
	srv.handleAdminIntegrationByName(rr, req)

	if rr.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 for unknown plugin, got %d: %s", rr.Code, rr.Body.String())
	}
}

func TestInstallIntegration_PreservesExistingConfigFile(t *testing.T) {
	tmpHome := t.TempDir()
	t.Setenv("HOME", tmpHome)

	scionDir := filepath.Join(tmpHome, ".scion")
	if err := os.MkdirAll(scionDir, 0700); err != nil {
		t.Fatal(err)
	}
	configPath := filepath.Join(scionDir, "scion-telegram.yaml")
	originalContent := "bot_token: \"secret-keep-me\"\n"
	if err := os.WriteFile(configPath, []byte(originalContent), 0600); err != nil {
		t.Fatal(err)
	}

	repoDir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(repoDir, "extras", "scion-telegram"), 0755); err != nil {
		t.Fatal(err)
	}

	mgr := newMockIntegrationManager()

	srv, admin, ctx := integAdminServer(t, "inst-prs")
	srv.pluginManager = mgr
	srv.config.MaintenanceConfig.RepoPath = repoDir

	req := httptest.NewRequest(http.MethodPost, "/api/v1/admin/integrations/telegram/install", nil)
	req = req.WithContext(integSessionContext(ctx, admin))
	rr := httptest.NewRecorder()
	srv.handleAdminIntegrationByName(rr, req)

	if rr.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d: %s", rr.Code, rr.Body.String())
	}

	data, err := os.ReadFile(configPath)
	if err != nil {
		t.Fatalf("failed to read config file after install: %v", err)
	}
	if string(data) != originalContent {
		t.Errorf("config file was overwritten: got %q, want %q", string(data), originalContent)
	}
}

// --- Available integrations endpoint ---

func TestListAvailableIntegrations_NoRepoPath(t *testing.T) {
	srv, admin, ctx := integAdminServer(t, "avail-nrp")

	req := httptest.NewRequest(http.MethodGet, "/api/v1/admin/integrations/available", nil)
	req = req.WithContext(integSessionContext(ctx, admin))
	rr := httptest.NewRecorder()
	srv.handleAdminIntegrationByName(rr, req)

	if rr.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d: %s", rr.Code, rr.Body.String())
	}

	var result []AvailableIntegration
	if err := json.NewDecoder(rr.Body).Decode(&result); err != nil {
		t.Fatalf("decode error: %v", err)
	}
	if len(result) != 0 {
		t.Fatalf("expected empty list, got %d", len(result))
	}
}

func TestListAvailableIntegrations_WithSource(t *testing.T) {
	repoDir := t.TempDir()
	// Create source directories for telegram (available) but not discord
	if err := os.MkdirAll(filepath.Join(repoDir, "extras", "scion-telegram"), 0755); err != nil {
		t.Fatal(err)
	}

	mgr := newMockIntegrationManager()
	// telegram is NOT installed, discord is NOT installed either
	// but only telegram has a source dir

	srv, admin, ctx := integAdminServer(t, "avail-wsrc")
	srv.config.MaintenanceConfig.RepoPath = repoDir
	srv.pluginManager = mgr

	req := httptest.NewRequest(http.MethodGet, "/api/v1/admin/integrations/available", nil)
	req = req.WithContext(integSessionContext(ctx, admin))
	rr := httptest.NewRecorder()
	srv.handleAdminIntegrationByName(rr, req)

	if rr.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d: %s", rr.Code, rr.Body.String())
	}

	var result []AvailableIntegration
	if err := json.NewDecoder(rr.Body).Decode(&result); err != nil {
		t.Fatalf("decode error: %v", err)
	}
	if len(result) != 1 {
		t.Fatalf("expected 1 available, got %d", len(result))
	}
	if result[0].Name != "telegram" {
		t.Errorf("expected telegram, got %s", result[0].Name)
	}
}

func TestListAvailableIntegrations_IncludesSlack(t *testing.T) {
	repoDir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(repoDir, "extras", "scion-slack"), 0755); err != nil {
		t.Fatal(err)
	}

	mgr := newMockIntegrationManager()

	srv := &Server{authzService: NewAuthzService(nil, slog.Default())}
	srv.config.MaintenanceConfig.RepoPath = repoDir
	srv.pluginManager = mgr

	admin := NewAuthenticatedUser("u1", "admin@example.com", "Admin", "admin", "cli")
	req := httptest.NewRequest(http.MethodGet, "/api/v1/admin/integrations/available", nil)
	req = req.WithContext(integSessionContext(req.Context(), admin))
	rr := httptest.NewRecorder()
	srv.handleAdminIntegrationByName(rr, req)

	if rr.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d: %s", rr.Code, rr.Body.String())
	}

	var result []AvailableIntegration
	if err := json.NewDecoder(rr.Body).Decode(&result); err != nil {
		t.Fatalf("decode error: %v", err)
	}

	found := false
	for _, a := range result {
		if a.Name == "slack" && a.Platform == "slack" {
			found = true
			break
		}
	}
	if !found {
		t.Errorf("expected slack in available integrations, got %v", result)
	}
}

func TestListAvailableIntegrations_ExcludesInstalled(t *testing.T) {
	repoDir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(repoDir, "extras", "scion-telegram"), 0755); err != nil {
		t.Fatal(err)
	}

	mgr := newMockIntegrationManager()
	mgr.plugins["telegram"] = map[string]string{} // already installed

	srv := &Server{authzService: NewAuthzService(nil, slog.Default())}
	srv.config.MaintenanceConfig.RepoPath = repoDir
	srv.pluginManager = mgr

	admin := NewAuthenticatedUser("u1", "admin@example.com", "Admin", "admin", "cli")
	req := httptest.NewRequest(http.MethodGet, "/api/v1/admin/integrations/available", nil)
	req = req.WithContext(integSessionContext(req.Context(), admin))
	rr := httptest.NewRecorder()
	srv.handleAdminIntegrationByName(rr, req)

	if rr.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d: %s", rr.Code, rr.Body.String())
	}

	var result []AvailableIntegration
	if err := json.NewDecoder(rr.Body).Decode(&result); err != nil {
		t.Fatalf("decode error: %v", err)
	}
	if len(result) != 0 {
		t.Fatalf("expected 0 available (already installed), got %d", len(result))
	}
}

// --- Mode 3 (HA) integration tests ---

func TestRequirePostgres_SQLite(t *testing.T) {
	srv := &Server{authzService: NewAuthzService(nil, slog.Default())}
	// dbDriver is empty — SQLite or unconfigured
	rr := httptest.NewRecorder()
	ok := srv.requirePostgres(rr)

	if ok {
		t.Fatal("requirePostgres should return false for non-postgres driver")
	}
	if rr.Code != http.StatusConflict {
		t.Fatalf("expected 409, got %d", rr.Code)
	}
}

func TestRequirePostgres_Postgres(t *testing.T) {
	srv := &Server{dbDriver: "postgres"}
	rr := httptest.NewRecorder()
	ok := srv.requirePostgres(rr)

	if !ok {
		t.Fatal("requirePostgres should return true for postgres driver")
	}
	if rr.Code != http.StatusOK {
		t.Fatalf("expected 200 (default), got %d", rr.Code)
	}
}

func TestUpdateIntegration_HA_Accepted(t *testing.T) {
	if !enttest.Active() {
		t.Skip("requires Postgres backend; set SCION_TEST_POSTGRES_URL and build with -tags integration")
	}
	client := enttest.NewClient(t)

	mgr := newMockIntegrationManager()
	mgr.plugins["discord"] = map[string]string{}
	mgr.deploymentModes["discord"] = plugin.DeploymentModeHA

	srv, admin, ctx := integAdminServer(t, "ha-accepted")
	srv.dbDriver = "postgres"
	srv.pluginManager = mgr
	srv.entClient = client

	req := httptest.NewRequest(http.MethodPost, "/api/v1/admin/integrations/discord/update", nil)
	req = req.WithContext(ctx)
	rr := httptest.NewRecorder()
	srv.handleAdminIntegrationByName(rr, req)

	if rr.Code != http.StatusAccepted {
		t.Fatalf("expected 202, got %d: %s", rr.Code, rr.Body.String())
	}

	var resp map[string]string
	if err := json.NewDecoder(rr.Body).Decode(&resp); err != nil {
		t.Fatalf("decode: %v", err)
	}
	updateID := resp["update_id"]
	if updateID == "" {
		t.Fatal("expected update_id in response")
	}

	uid, err := uuid.Parse(updateID)
	if err != nil {
		t.Fatalf("update_id is not a valid UUID: %v", err)
	}

	row, err := client.IntegrationUpdate.Get(req.Context(), uid)
	if err != nil {
		t.Fatalf("failed to query created update row: %v", err)
	}
	if row.Integration != "discord" {
		t.Errorf("expected integration discord, got %s", row.Integration)
	}
	if string(row.State) != "requested" {
		t.Errorf("expected state requested, got %s", row.State)
	}
	if row.RequestedBy != admin.ID() {
		t.Errorf("expected requested_by %s, got %s", admin.ID(), row.RequestedBy)
	}
}

func TestGetUpdateStatus_ByID(t *testing.T) {
	if !enttest.Active() {
		t.Skip("requires Postgres backend; set SCION_TEST_POSTGRES_URL and build with -tags integration")
	}
	client := enttest.NewClient(t)

	mgr := newMockIntegrationManager()
	mgr.plugins["discord"] = map[string]string{}
	mgr.deploymentModes["discord"] = plugin.DeploymentModeHA

	srv, _, ctx := integAdminServer(t, "upd-byid")
	srv.dbDriver = "postgres"
	srv.pluginManager = mgr
	srv.entClient = client

	// First create an update via the HA flow
	createReq := httptest.NewRequest(http.MethodPost, "/api/v1/admin/integrations/discord/update", nil)
	createReq = createReq.WithContext(ctx)
	createRR := httptest.NewRecorder()
	srv.handleAdminIntegrationByName(createRR, createReq)

	if createRR.Code != http.StatusAccepted {
		t.Fatalf("create: expected 202, got %d: %s", createRR.Code, createRR.Body.String())
	}

	var createResp map[string]string
	if err := json.NewDecoder(createRR.Body).Decode(&createResp); err != nil {
		t.Fatalf("decode create response: %v", err)
	}
	updateID := createResp["update_id"]

	// Now GET the update status by ID
	getReq := httptest.NewRequest(http.MethodGet, "/api/v1/admin/integrations/discord/update/"+updateID, nil)
	getReq = getReq.WithContext(ctx)
	getRR := httptest.NewRecorder()
	srv.handleAdminIntegrationByName(getRR, getReq)

	if getRR.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d: %s", getRR.Code, getRR.Body.String())
	}

	var resp IntegrationUpdateResponse
	if err := json.NewDecoder(getRR.Body).Decode(&resp); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if resp.ID != updateID {
		t.Errorf("expected id %s, got %s", updateID, resp.ID)
	}
	if resp.Integration != "discord" {
		t.Errorf("expected integration discord, got %s", resp.Integration)
	}
	if resp.State != "requested" {
		t.Errorf("expected state requested, got %s", resp.State)
	}
}

func TestGetUpdateStatus_Latest(t *testing.T) {
	if !enttest.Active() {
		t.Skip("requires Postgres backend; set SCION_TEST_POSTGRES_URL and build with -tags integration")
	}
	client := enttest.NewClient(t)

	mgr := newMockIntegrationManager()
	mgr.plugins["discord"] = map[string]string{}
	mgr.deploymentModes["discord"] = plugin.DeploymentModeHA

	srv, _, ctx := integAdminServer(t, "upd-latest")
	srv.dbDriver = "postgres"
	srv.pluginManager = mgr
	srv.entClient = client

	// Create first update, then mark it completed so the 409 guard allows a second.
	req1 := httptest.NewRequest(http.MethodPost, "/api/v1/admin/integrations/discord/update", nil)
	req1 = req1.WithContext(ctx)
	rr1 := httptest.NewRecorder()
	srv.handleAdminIntegrationByName(rr1, req1)
	if rr1.Code != http.StatusAccepted {
		t.Fatalf("create 0: expected 202, got %d: %s", rr1.Code, rr1.Body.String())
	}
	var resp1 map[string]string
	if err := json.NewDecoder(rr1.Body).Decode(&resp1); err != nil {
		t.Fatalf("decode: %v", err)
	}
	firstID, _ := uuid.Parse(resp1["update_id"])
	client.IntegrationUpdate.UpdateOneID(firstID).
		SetState(integrationupdate.StateCompleted).
		SaveX(context.Background())

	// Create second update.
	req2 := httptest.NewRequest(http.MethodPost, "/api/v1/admin/integrations/discord/update", nil)
	req2 = req2.WithContext(ctx)
	rr2 := httptest.NewRecorder()
	srv.handleAdminIntegrationByName(rr2, req2)
	if rr2.Code != http.StatusAccepted {
		t.Fatalf("create 1: expected 202, got %d: %s", rr2.Code, rr2.Body.String())
	}

	getReq := httptest.NewRequest(http.MethodGet, "/api/v1/admin/integrations/discord/update/latest", nil)
	getReq = getReq.WithContext(ctx)
	getRR := httptest.NewRecorder()
	srv.handleAdminIntegrationByName(getRR, getReq)

	if getRR.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d: %s", getRR.Code, getRR.Body.String())
	}

	var resp IntegrationUpdateResponse
	if err := json.NewDecoder(getRR.Body).Decode(&resp); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if resp.Integration != "discord" {
		t.Errorf("expected integration discord, got %s", resp.Integration)
	}
	if resp.ID == "" {
		t.Error("expected a non-empty update ID")
	}
}

func TestGetUpdateStatus_NotFound(t *testing.T) {
	if !enttest.Active() {
		t.Skip("requires Postgres backend; set SCION_TEST_POSTGRES_URL and build with -tags integration")
	}
	client := enttest.NewClient(t)

	srv := &Server{dbDriver: "postgres"}
	srv.entClient = client

	mgr := newMockIntegrationManager()
	mgr.plugins["discord"] = map[string]string{}
	srv.pluginManager = mgr

	admin := NewAuthenticatedUser("u1", "admin@example.com", "Admin", "admin", "cli")
	req := httptest.NewRequest(http.MethodGet, "/api/v1/admin/integrations/discord/update/"+uuid.New().String(), nil)
	req = req.WithContext(integSessionContext(req.Context(), admin))
	rr := httptest.NewRecorder()
	srv.handleAdminIntegrationByName(rr, req)

	if rr.Code != http.StatusNotFound {
		t.Fatalf("expected 404, got %d: %s", rr.Code, rr.Body.String())
	}
}

func TestGetUpdateStatus_InvalidID(t *testing.T) {
	if !enttest.Active() {
		t.Skip("requires Postgres backend; set SCION_TEST_POSTGRES_URL and build with -tags integration")
	}
	client := enttest.NewClient(t)

	srv := &Server{dbDriver: "postgres"}
	srv.entClient = client

	mgr := newMockIntegrationManager()
	mgr.plugins["discord"] = map[string]string{}
	srv.pluginManager = mgr

	admin := NewAuthenticatedUser("u1", "admin@example.com", "Admin", "admin", "cli")
	req := httptest.NewRequest(http.MethodGet, "/api/v1/admin/integrations/discord/update/not-a-uuid", nil)
	req = req.WithContext(integSessionContext(req.Context(), admin))
	rr := httptest.NewRecorder()
	srv.handleAdminIntegrationByName(rr, req)

	if rr.Code != http.StatusBadRequest {
		t.Fatalf("expected 400, got %d: %s", rr.Code, rr.Body.String())
	}
}

func TestGetUpdateStatus_SQLiteReturns409(t *testing.T) {
	srv := &Server{authzService: NewAuthzService(nil, slog.Default())}
	mgr := newMockIntegrationManager()
	mgr.plugins["discord"] = map[string]string{}
	srv.pluginManager = mgr

	admin := NewAuthenticatedUser("u1", "admin@example.com", "Admin", "admin", "cli")
	req := httptest.NewRequest(http.MethodGet, "/api/v1/admin/integrations/discord/update/latest", nil)
	req = req.WithContext(integSessionContext(req.Context(), admin))
	rr := httptest.NewRecorder()
	srv.handleAdminIntegrationByName(rr, req)

	if rr.Code != http.StatusConflict {
		t.Fatalf("expected 409 for update status on SQLite, got %d: %s", rr.Code, rr.Body.String())
	}
}

func TestUpdateConfig_HA_Integration(t *testing.T) {
	if !enttest.Active() {
		t.Skip("requires Postgres backend; set SCION_TEST_POSTGRES_URL and build with -tags integration")
	}
	t.Setenv("HOME", t.TempDir())
	client := enttest.NewClient(t)

	mgr := newMockIntegrationManager()
	mgr.plugins["discord"] = map[string]string{}
	mgr.deploymentModes["discord"] = plugin.DeploymentModeHA

	srv, _, ctx := integAdminServer(t, "conf-ha")
	srv.dbDriver = "postgres"
	srv.pluginManager = mgr
	srv.entClient = client

	body := `{"settings":{"guild_id":"12345","application_id":"67890"}}`
	req := httptest.NewRequest(http.MethodPut, "/api/v1/admin/integrations/discord/config", strings.NewReader(body))
	req = req.WithContext(ctx)
	rr := httptest.NewRecorder()
	srv.handleAdminIntegrationByName(rr, req)

	if rr.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d: %s", rr.Code, rr.Body.String())
	}

	// Verify config was persisted to integration_configs table
	rows, err := client.IntegrationConfig.Query().All(req.Context())
	if err != nil {
		t.Fatalf("query integration configs: %v", err)
	}
	if len(rows) != 1 {
		t.Fatalf("expected 1 config row, got %d", len(rows))
	}
	if rows[0].Integration != "discord" {
		t.Errorf("expected integration discord, got %s", rows[0].Integration)
	}
}

func TestUpdateConfig_NonHA_NeedsConfigFile(t *testing.T) {
	mgr := newMockIntegrationManager()
	mgr.plugins["telegram"] = map[string]string{}
	// selfManaged is false → non-HA path

	srv, admin, ctx := integAdminServer(t, "conf-nonha")
	srv.dbDriver = "postgres"
	srv.pluginManager = mgr

	body := `{"settings":{"webhook_listen":":9095"}}`
	req := httptest.NewRequest(http.MethodPut, "/api/v1/admin/integrations/telegram/config", strings.NewReader(body))
	req = req.WithContext(integSessionContext(ctx, admin))
	rr := httptest.NewRecorder()
	srv.handleAdminIntegrationByName(rr, req)

	if rr.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 (no config file for non-HA), got %d: %s", rr.Code, rr.Body.String())
	}
}

func TestIsHAIntegration(t *testing.T) {
	mgr := newMockIntegrationManager()
	mgr.deploymentModes["discord"] = plugin.DeploymentModeHA

	srv := &Server{authzService: NewAuthzService(nil, slog.Default())}

	if !srv.isHAIntegration(mgr, "discord") {
		t.Error("expected discord (HA mode) to be HA")
	}
	if srv.isHAIntegration(mgr, "telegram") {
		t.Error("expected telegram (no mode set) to not be HA")
	}
}

func TestGetUpdateStatus_CrossIntegrationRejected(t *testing.T) {
	if !enttest.Active() {
		t.Skip("requires Postgres backend; set SCION_TEST_POSTGRES_URL and build with -tags integration")
	}
	client := enttest.NewClient(t)

	mgr := newMockIntegrationManager()
	mgr.plugins["discord"] = map[string]string{}
	mgr.plugins["telegram"] = map[string]string{}
	mgr.deploymentModes["discord"] = plugin.DeploymentModeHA
	mgr.deploymentModes["telegram"] = plugin.DeploymentModeHA

	srv, _, ctx := integAdminServer(t, "upd-cross")
	srv.dbDriver = "postgres"
	srv.pluginManager = mgr
	srv.entClient = client

	// Create an update for discord
	createReq := httptest.NewRequest(http.MethodPost, "/api/v1/admin/integrations/discord/update", nil)
	createReq = createReq.WithContext(ctx)
	createRR := httptest.NewRecorder()
	srv.handleAdminIntegrationByName(createRR, createReq)

	if createRR.Code != http.StatusAccepted {
		t.Fatalf("create: expected 202, got %d: %s", createRR.Code, createRR.Body.String())
	}

	var createResp map[string]string
	if err := json.NewDecoder(createRR.Body).Decode(&createResp); err != nil {
		t.Fatalf("decode: %v", err)
	}
	discordUpdateID := createResp["update_id"]

	// Try to GET that discord update via the telegram endpoint — should 404
	getReq := httptest.NewRequest(http.MethodGet, "/api/v1/admin/integrations/telegram/update/"+discordUpdateID, nil)
	getReq = getReq.WithContext(ctx)
	getRR := httptest.NewRecorder()
	srv.handleAdminIntegrationByName(getRR, getReq)

	if getRR.Code != http.StatusNotFound {
		t.Fatalf("expected 404 for cross-integration ID, got %d: %s", getRR.Code, getRR.Body.String())
	}
}

func TestUpdateConfig_HA_SetsUpdatedBy(t *testing.T) {
	if !enttest.Active() {
		t.Skip("requires Postgres backend; set SCION_TEST_POSTGRES_URL and build with -tags integration")
	}
	t.Setenv("HOME", t.TempDir())
	client := enttest.NewClient(t)

	mgr := newMockIntegrationManager()
	mgr.plugins["discord"] = map[string]string{}
	mgr.deploymentModes["discord"] = plugin.DeploymentModeHA

	srv, admin, ctx := integAdminServer(t, "conf-ha-updby")
	srv.dbDriver = "postgres"
	srv.pluginManager = mgr
	srv.entClient = client

	body := `{"settings":{"guild_id":"99999"}}`
	req := httptest.NewRequest(http.MethodPut, "/api/v1/admin/integrations/discord/config", strings.NewReader(body))
	req = req.WithContext(ctx)
	rr := httptest.NewRecorder()
	srv.handleAdminIntegrationByName(rr, req)

	if rr.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d: %s", rr.Code, rr.Body.String())
	}

	rows, err := client.IntegrationConfig.Query().All(req.Context())
	if err != nil {
		t.Fatalf("query: %v", err)
	}
	if len(rows) != 1 {
		t.Fatalf("expected 1 row, got %d", len(rows))
	}
	if rows[0].UpdatedBy != admin.ID() {
		t.Errorf("expected updated_by %s, got %q", admin.ID(), rows[0].UpdatedBy)
	}
}

// --- Deployment mode tests ---

func TestListIntegrations_DeploymentMode(t *testing.T) {
	mgr := newMockIntegrationManager()
	mgr.plugins["telegram"] = map[string]string{}
	mgr.plugins["discord"] = map[string]string{}
	mgr.selfManaged["discord"] = true

	srv := &Server{authzService: NewAuthzService(nil, slog.Default())}
	srv.pluginManager = mgr

	admin := NewAuthenticatedUser("u1", "admin@example.com", "Admin", "admin", "cli")
	req := httptest.NewRequest(http.MethodGet, "/api/v1/admin/integrations", nil)
	req = req.WithContext(integSessionContext(req.Context(), admin))
	rr := httptest.NewRecorder()
	srv.handleAdminIntegrations(rr, req)

	if rr.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d: %s", rr.Code, rr.Body.String())
	}

	var result []IntegrationSummary
	if err := json.NewDecoder(rr.Body).Decode(&result); err != nil {
		t.Fatalf("decode error: %v", err)
	}

	byName := make(map[string]IntegrationSummary)
	for _, s := range result {
		byName[s.Name] = s
	}

	if tg, ok := byName["telegram"]; ok {
		if tg.DeploymentMode != "plugin" {
			t.Errorf("telegram: expected deployment_mode=plugin, got %q", tg.DeploymentMode)
		}
	}

	if dc, ok := byName["discord"]; ok {
		if dc.DeploymentMode != "external" {
			t.Errorf("discord: expected deployment_mode=external, got %q", dc.DeploymentMode)
		}
	}
}

func TestGetIntegration_DeploymentMode(t *testing.T) {
	mgr := newMockIntegrationManager()
	mgr.plugins["telegram"] = map[string]string{}

	srv := &Server{authzService: NewAuthzService(nil, slog.Default())}
	srv.pluginManager = mgr

	admin := NewAuthenticatedUser("u1", "admin@example.com", "Admin", "admin", "cli")
	req := httptest.NewRequest(http.MethodGet, "/api/v1/admin/integrations/telegram", nil)
	req = req.WithContext(integSessionContext(req.Context(), admin))
	rr := httptest.NewRecorder()
	srv.handleAdminIntegrationByName(rr, req)

	if rr.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d: %s", rr.Code, rr.Body.String())
	}

	var detail IntegrationDetail
	if err := json.NewDecoder(rr.Body).Decode(&detail); err != nil {
		t.Fatalf("decode error: %v", err)
	}

	if detail.DeploymentMode != "plugin" {
		t.Errorf("expected deployment_mode=plugin, got %q", detail.DeploymentMode)
	}
}

func TestIsHAIntegration_Modes(t *testing.T) {
	mgr := newMockIntegrationManager()
	mgr.plugins["telegram"] = map[string]string{}
	mgr.plugins["discord"] = map[string]string{}
	mgr.deploymentModes["discord"] = plugin.DeploymentModeHA

	srv := &Server{authzService: NewAuthzService(nil, slog.Default())}
	srv.pluginManager = mgr

	if srv.isHAIntegration(mgr, "telegram") {
		t.Error("plugin-mode telegram should not be HA")
	}

	if !srv.isHAIntegration(mgr, "discord") {
		t.Error("HA-mode discord should be HA")
	}

	// selfManaged without deploymentModes should NOT be HA.
	mgr2 := newMockIntegrationManager()
	mgr2.selfManaged["slack"] = true
	if srv.isHAIntegration(mgr2, "slack") {
		t.Error("self-managed without HA mode should not be HA")
	}
}

func TestUpdateConfig_HA_SkipsReconfigure(t *testing.T) {
	if !enttest.Active() {
		t.Skip("requires Postgres backend; set SCION_TEST_POSTGRES_URL and build with -tags integration")
	}
	t.Setenv("HOME", t.TempDir())
	client := enttest.NewClient(t)

	mgr := newMockIntegrationManager()
	mgr.plugins["discord"] = map[string]string{}
	mgr.deploymentModes["discord"] = plugin.DeploymentModeHA

	srv, _, ctx := integAdminServer(t, "conf-ha-skip")
	srv.dbDriver = "postgres"
	srv.pluginManager = mgr
	srv.entClient = client

	body := `{"settings":{"guild_id":"12345"}}`
	req := httptest.NewRequest(http.MethodPut, "/api/v1/admin/integrations/discord/config", strings.NewReader(body))
	req = req.WithContext(ctx)
	rr := httptest.NewRecorder()
	srv.handleAdminIntegrationByName(rr, req)

	if rr.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d: %s", rr.Code, rr.Body.String())
	}

	if len(mgr.replaceConfigCalls) != 0 {
		t.Errorf("expected no ReplaceBrokerConfig calls for HA integration, got %v", mgr.replaceConfigCalls)
	}
}

func TestGetIntegration_HA_ReadsFromPostgres(t *testing.T) {
	if !enttest.Active() {
		t.Skip("requires Postgres backend; set SCION_TEST_POSTGRES_URL and build with -tags integration")
	}
	client := enttest.NewClient(t)

	mgr := newMockIntegrationManager()
	mgr.plugins["discord"] = map[string]string{
		"guild_id": "boot-value",
		"hub_url":  "https://hub.example.com",
	}
	mgr.deploymentModes["discord"] = plugin.DeploymentModeHA

	// Write config to Postgres — this is what PUT would have done.
	provider := pgprovider.NewPostgresConfigProvider(client, "discord")
	if err := provider.Save(context.Background(), map[string]string{
		"guild_id":       "db-value",
		"application_id": "app-from-db",
	}); err != nil {
		t.Fatalf("seed config: %v", err)
	}

	srv := &Server{dbDriver: "postgres"}
	srv.pluginManager = mgr
	srv.entClient = client

	admin := NewAuthenticatedUser("u1", "admin@example.com", "Admin", "admin", "cli")
	req := httptest.NewRequest(http.MethodGet, "/api/v1/admin/integrations/discord", nil)
	req = req.WithContext(integSessionContext(req.Context(), admin))
	rr := httptest.NewRecorder()
	srv.handleAdminIntegrationByName(rr, req)

	if rr.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d: %s", rr.Code, rr.Body.String())
	}

	var detail IntegrationDetail
	if err := json.NewDecoder(rr.Body).Decode(&detail); err != nil {
		t.Fatalf("decode: %v", err)
	}

	// Settings should reflect Postgres values, not boot-time map.
	if detail.Settings["guild_id"] != "db-value" {
		t.Errorf("guild_id: expected db-value, got %q", detail.Settings["guild_id"])
	}
	if detail.Settings["application_id"] != "app-from-db" {
		t.Errorf("application_id: expected app-from-db, got %q", detail.Settings["application_id"])
	}
	// Internal keys should be filtered out.
	if _, ok := detail.Settings["hub_url"]; ok {
		t.Error("hub_url should be filtered from settings")
	}
}

func TestInstallPlugin_PassesConfigFile(t *testing.T) {
	mgr := newMockIntegrationManager()

	if err := mgr.InstallPlugin("telegram", "/repo", "/plugins", "~/.scion/scion-telegram.yaml"); err != nil {
		t.Fatalf("InstallPlugin: %v", err)
	}

	cfg := mgr.GetPluginConfig("broker", "telegram")
	if cfg == nil {
		t.Fatal("expected non-nil config after install")
	}
	if cfg["config_file"] == "" {
		t.Error("expected config_file to be set after InstallPlugin with configFile parameter")
	}
	if cfg["config_file"] != "~/.scion/scion-telegram.yaml" {
		t.Errorf("expected config_file=~/.scion/scion-telegram.yaml, got %q", cfg["config_file"])
	}
}

func TestGetIntegration_ReadsFromConfigFile(t *testing.T) {
	dir := t.TempDir()
	configFile := filepath.Join(dir, "telegram.yaml")
	if err := os.WriteFile(configFile, []byte("webhook_listen: \":9095\"\ndb_path: /tmp/tg.db\n"), 0600); err != nil {
		t.Fatalf("write config: %v", err)
	}

	mgr := newMockIntegrationManager()
	mgr.plugins["telegram"] = map[string]string{
		"config_file":    configFile,
		"webhook_listen": ":9094",
		"hub_url":        "https://hub.example.com",
	}

	srv := &Server{authzService: NewAuthzService(nil, slog.Default())}
	srv.pluginManager = mgr

	admin := NewAuthenticatedUser("u1", "admin@example.com", "Admin", "admin", "cli")
	req := httptest.NewRequest(http.MethodGet, "/api/v1/admin/integrations/telegram", nil)
	req = req.WithContext(integSessionContext(req.Context(), admin))
	rr := httptest.NewRecorder()
	srv.handleAdminIntegrationByName(rr, req)

	if rr.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d: %s", rr.Code, rr.Body.String())
	}

	var detail IntegrationDetail
	if err := json.NewDecoder(rr.Body).Decode(&detail); err != nil {
		t.Fatalf("decode: %v", err)
	}

	// Settings should reflect the YAML file values, not the boot-time map.
	if detail.Settings["webhook_listen"] != ":9095" {
		t.Errorf("webhook_listen: expected :9095 (from file), got %q", detail.Settings["webhook_listen"])
	}
	if detail.Settings["db_path"] != "/tmp/tg.db" {
		t.Errorf("db_path: expected /tmp/tg.db, got %q", detail.Settings["db_path"])
	}
	if _, ok := detail.Settings["hub_url"]; ok {
		t.Error("hub_url should be filtered from settings")
	}
}

// --- KnownPlugin catalog tests ---

func TestLookupKnownPlugin_Found(t *testing.T) {
	for _, name := range []string{"telegram", "discord", "slack", "a2a-bridge"} {
		kp := lookupKnownPlugin(name)
		if kp == nil {
			t.Errorf("lookupKnownPlugin(%q) returned nil, want non-nil", name)
			continue
		}
		if kp.Name != name {
			t.Errorf("lookupKnownPlugin(%q).Name = %q", name, kp.Name)
		}
	}
}

func TestLookupKnownPlugin_NotFound(t *testing.T) {
	if kp := lookupKnownPlugin("nonexistent"); kp != nil {
		t.Errorf("lookupKnownPlugin(nonexistent) = %+v, want nil", kp)
	}
}

func TestKnownPluginCatalog_A2ABridgeIsSelfManaged(t *testing.T) {
	kp := lookupKnownPlugin("a2a-bridge")
	if kp == nil {
		t.Fatal("a2a-bridge not in catalog")
	}
	if !kp.SelfManaged {
		t.Error("a2a-bridge should be SelfManaged")
	}
	if kp.Platform != "a2a" {
		t.Errorf("a2a-bridge platform: got %q, want %q", kp.Platform, "a2a")
	}
	if kp.BinaryName != "scion-a2a-bridge" {
		t.Errorf("a2a-bridge BinaryName: got %q, want %q", kp.BinaryName, "scion-a2a-bridge")
	}
	if kp.SourceDir != "extras/scion-a2a-bridge" {
		t.Errorf("a2a-bridge SourceDir: got %q, want %q", kp.SourceDir, "extras/scion-a2a-bridge")
	}
}

func TestKnownPluginCatalog_ChatPluginsNotSelfManaged(t *testing.T) {
	for _, name := range []string{"telegram", "discord", "slack"} {
		kp := lookupKnownPlugin(name)
		if kp == nil {
			t.Fatalf("%s not in catalog", name)
		}
		if kp.SelfManaged {
			t.Errorf("%s should NOT be SelfManaged", name)
		}
	}
}

func TestKnownPluginSet_IncludesA2ABridge(t *testing.T) {
	if !knownPluginSet["a2a-bridge"] {
		t.Error("knownPluginSet should include a2a-bridge")
	}
}

func TestResolvePlatform_A2ABridge(t *testing.T) {
	if got := resolvePlatform("a2a-bridge"); got != "a2a" {
		t.Errorf("resolvePlatform(a2a-bridge) = %q, want %q", got, "a2a")
	}
}

func TestUpdateIntegration_SelfManagedRejected(t *testing.T) {
	mgr := newMockIntegrationManager()
	mgr.plugins["a2a-bridge"] = map[string]string{}
	mgr.selfManaged["a2a-bridge"] = true

	srv, admin, ctx := integAdminServer(t, "upd-smrej")
	srv.pluginManager = mgr

	req := httptest.NewRequest(http.MethodPost, "/api/v1/admin/integrations/a2a-bridge/update", nil)
	req = req.WithContext(integSessionContext(ctx, admin))
	rr := httptest.NewRecorder()
	srv.handleAdminIntegrationByName(rr, req)

	if rr.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 for self-managed update, got %d: %s", rr.Code, rr.Body.String())
	}
	if !strings.Contains(rr.Body.String(), "self-managed") {
		t.Errorf("error should mention self-managed: %s", rr.Body.String())
	}
}

func TestInstallIntegration_SelfManaged_CreatesAdminConfig(t *testing.T) {
	tmpHome := t.TempDir()
	t.Setenv("HOME", tmpHome)
	if err := os.MkdirAll(filepath.Join(tmpHome, ".scion"), 0700); err != nil {
		t.Fatal(err)
	}

	mgr := newMockIntegrationManager()

	srv, admin, ctx := integAdminServer(t, "inst-smcfg")
	srv.pluginManager = mgr
	srv.config.HubEndpoint = "http://hub.example.com:8080"

	req := httptest.NewRequest(http.MethodPost, "/api/v1/admin/integrations/a2a-bridge/install", nil)
	req = req.WithContext(integSessionContext(ctx, admin))
	rr := httptest.NewRecorder()
	srv.handleAdminIntegrationByName(rr, req)

	if rr.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d: %s", rr.Code, rr.Body.String())
	}

	// Verify admin config file was created.
	adminConfigPath := filepath.Join(tmpHome, ".scion", "scion-a2a-bridge-admin.yaml")
	data, err := os.ReadFile(adminConfigPath)
	if err != nil {
		t.Fatalf("admin config file not created: %v", err)
	}
	adminStr := string(data)
	if !strings.Contains(adminStr, "auth_scheme") {
		t.Errorf("admin config missing expected defaults: %s", adminStr)
	}
	if !strings.Contains(adminStr, "uat_cache_ttl") {
		t.Errorf("admin config missing uat_cache_ttl: %s", adminStr)
	}

	// Verify bridge bootstrap config template was created.
	bridgeConfigPath := filepath.Join(tmpHome, ".scion", "scion-a2a-bridge.yaml")
	bridgeData, err := os.ReadFile(bridgeConfigPath)
	if err != nil {
		t.Fatalf("bridge config file not created: %v", err)
	}
	bridgeStr := string(bridgeData)
	if !strings.Contains(bridgeStr, "http://hub.example.com:8080") {
		t.Errorf("bridge config missing hub endpoint: %s", bridgeStr)
	}
	if !strings.Contains(bridgeStr, "localhost:9090") {
		t.Errorf("bridge config missing plugin listen_address: %s", bridgeStr)
	}

	// Verify settings.yaml was updated with self-managed entry.
	settingsPath := filepath.Join(tmpHome, ".scion", "settings.yaml")
	settingsData, err := os.ReadFile(settingsPath)
	if err != nil {
		t.Fatalf("settings.yaml not created: %v", err)
	}
	settingsStr := string(settingsData)
	if !strings.Contains(settingsStr, "a2a-bridge") {
		t.Errorf("settings.yaml missing a2a-bridge entry: %s", settingsStr)
	}
	if !strings.Contains(settingsStr, "self_managed") {
		t.Errorf("settings.yaml missing self_managed field: %s", settingsStr)
	}

	// Verify the response includes setup instructions.
	var resp map[string]interface{}
	if err := json.NewDecoder(rr.Body).Decode(&resp); err != nil {
		t.Fatalf("decode error: %v", err)
	}
	if resp["status"] != "installed" {
		t.Errorf("expected status=installed, got %v", resp["status"])
	}
	setup, ok := resp["setup"].(map[string]interface{})
	if !ok {
		t.Fatal("expected setup object in response")
	}
	if setup["binary"] != "scion-a2a-bridge" {
		t.Errorf("expected binary=scion-a2a-bridge, got %v", setup["binary"])
	}
}

func TestCreateBridgeConfigTemplate(t *testing.T) {
	tmpHome := t.TempDir()
	t.Setenv("HOME", tmpHome)
	if err := os.MkdirAll(filepath.Join(tmpHome, ".scion"), 0700); err != nil {
		t.Fatal(err)
	}

	configPath := "~/.scion/scion-a2a-bridge.yaml"
	hubEndpoint := "https://my-hub.example.com:9443"

	if err := createBridgeConfigTemplate("a2a-bridge", configPath, hubEndpoint); err != nil {
		t.Fatalf("createBridgeConfigTemplate failed: %v", err)
	}

	resolvedPath := filepath.Join(tmpHome, ".scion", "scion-a2a-bridge.yaml")
	data, err := os.ReadFile(resolvedPath)
	if err != nil {
		t.Fatalf("bridge config file not created: %v", err)
	}

	content := string(data)

	// Verify hub endpoint is pre-filled.
	if !strings.Contains(content, hubEndpoint) {
		t.Errorf("bridge config missing hub endpoint %q: %s", hubEndpoint, content)
	}

	// Verify plugin listen address is set.
	if !strings.Contains(content, "localhost:9090") {
		t.Errorf("bridge config missing plugin listen_address: %s", content)
	}

	// Verify it contains commented-out defaults for operator reference.
	if !strings.Contains(content, "# bridge:") {
		t.Errorf("bridge config missing commented bridge section: %s", content)
	}
	if !strings.Contains(content, "operator-managed") {
		t.Errorf("bridge config missing operator-managed note: %s", content)
	}
}

func TestCreateBridgeConfigTemplate_PreservesExisting(t *testing.T) {
	tmpHome := t.TempDir()
	t.Setenv("HOME", tmpHome)

	scionDir := filepath.Join(tmpHome, ".scion")
	if err := os.MkdirAll(scionDir, 0700); err != nil {
		t.Fatal(err)
	}

	// Pre-create the bridge config with custom content.
	existingPath := filepath.Join(scionDir, "scion-a2a-bridge.yaml")
	originalContent := "hub:\n  endpoint: \"https://custom-hub:1234\"\n"
	if err := os.WriteFile(existingPath, []byte(originalContent), 0600); err != nil {
		t.Fatal(err)
	}

	// Install should NOT overwrite existing bridge config — verified via the
	// stat-before-create guard in handleInstallSelfManaged (the function itself
	// always writes). Here we verify the guard at the handler level.
	mgr := newMockIntegrationManager()
	srv, admin, ctx := integAdminServer(t, "brcfg-prsv")
	srv.pluginManager = mgr
	srv.config.HubEndpoint = "http://other-hub:8080"

	req := httptest.NewRequest(http.MethodPost, "/api/v1/admin/integrations/a2a-bridge/install", nil)
	req = req.WithContext(integSessionContext(ctx, admin))
	rr := httptest.NewRecorder()
	srv.handleAdminIntegrationByName(rr, req)

	if rr.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d: %s", rr.Code, rr.Body.String())
	}

	// Verify original content was preserved.
	data, err := os.ReadFile(existingPath)
	if err != nil {
		t.Fatalf("failed to read bridge config: %v", err)
	}
	if string(data) != originalContent {
		t.Errorf("bridge config was overwritten: got %q, want %q", string(data), originalContent)
	}
}

func TestInstallIntegration_SelfManaged_RegisteredButNotLoaded(t *testing.T) {
	// Test the installedPluginSettingsEntry(name) check path: plugin is
	// registered in settings.yaml but NOT loaded into the manager.
	tmpHome := t.TempDir()
	t.Setenv("HOME", tmpHome)
	if err := os.MkdirAll(filepath.Join(tmpHome, ".scion"), 0700); err != nil {
		t.Fatal(err)
	}

	// Seed settings.yaml with a2a-bridge entry (simulates a previous install
	// where the bridge process was never started, so LoadOne never succeeded).
	seed := "server:\n  plugins:\n    broker:\n      a2a-bridge:\n        address: localhost:9090\n        config_file: ~/.scion/scion-a2a-bridge-admin.yaml\n        mode: self-managed\n        self_managed: true\n"
	if err := os.WriteFile(filepath.Join(tmpHome, ".scion", "settings.yaml"), []byte(seed), 0644); err != nil {
		t.Fatal(err)
	}

	mgr := newMockIntegrationManager() // a2a-bridge NOT in mgr.plugins

	srv, admin, ctx := integAdminServer(t, "inst-rbnl")
	srv.pluginManager = mgr

	req := httptest.NewRequest(http.MethodPost, "/api/v1/admin/integrations/a2a-bridge/install", nil)
	req = req.WithContext(integSessionContext(ctx, admin))
	rr := httptest.NewRecorder()
	srv.handleAdminIntegrationByName(rr, req)

	if rr.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 for registered-but-not-loaded, got %d: %s", rr.Code, rr.Body.String())
	}
	if !strings.Contains(rr.Body.String(), "already installed") {
		t.Errorf("error should mention already installed: %s", rr.Body.String())
	}
}

func TestInstallIntegration_SelfManaged_AlreadyInstalled(t *testing.T) {
	tmpHome := t.TempDir()
	t.Setenv("HOME", tmpHome)
	if err := os.MkdirAll(filepath.Join(tmpHome, ".scion"), 0700); err != nil {
		t.Fatal(err)
	}

	mgr := newMockIntegrationManager()
	mgr.plugins["a2a-bridge"] = map[string]string{}

	// CO1: Use integAdminServer for real store + authz.
	srv, admin, ctx := integAdminServer(t, "inst-smai")
	srv.pluginManager = mgr

	req := httptest.NewRequest(http.MethodPost, "/api/v1/admin/integrations/a2a-bridge/install", nil)
	req = req.WithContext(integSessionContext(ctx, admin))
	rr := httptest.NewRecorder()
	srv.handleAdminIntegrationByName(rr, req)

	if rr.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 for already-installed, got %d: %s", rr.Code, rr.Body.String())
	}
}

func TestListAvailableIntegrations_IncludesA2ABridge(t *testing.T) {
	repoDir := t.TempDir()
	// Create source directory for a2a-bridge.
	if err := os.MkdirAll(filepath.Join(repoDir, "extras", "scion-a2a-bridge"), 0755); err != nil {
		t.Fatal(err)
	}

	mgr := newMockIntegrationManager()

	srv := &Server{authzService: NewAuthzService(nil, slog.Default())}
	srv.config.MaintenanceConfig.RepoPath = repoDir
	srv.pluginManager = mgr

	admin := NewAuthenticatedUser("u1", "admin@example.com", "Admin", "admin", "cli")
	req := httptest.NewRequest(http.MethodGet, "/api/v1/admin/integrations/available", nil)
	req = req.WithContext(integSessionContext(req.Context(), admin))
	rr := httptest.NewRecorder()
	srv.handleAdminIntegrationByName(rr, req)

	if rr.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d: %s", rr.Code, rr.Body.String())
	}

	var result []AvailableIntegration
	if err := json.NewDecoder(rr.Body).Decode(&result); err != nil {
		t.Fatalf("decode error: %v", err)
	}

	found := false
	for _, a := range result {
		if a.Name == "a2a-bridge" && a.Platform == "a2a" {
			found = true
			break
		}
	}
	if !found {
		t.Errorf("expected a2a-bridge in available integrations, got %v", result)
	}
}

func TestListAvailableIntegrations_IncludesDescription(t *testing.T) {
	repoDir := t.TempDir()
	// Create source directories for a2a-bridge and telegram.
	for _, d := range []string{"extras/scion-a2a-bridge", "extras/scion-telegram"} {
		if err := os.MkdirAll(filepath.Join(repoDir, d), 0755); err != nil {
			t.Fatal(err)
		}
	}

	mgr := newMockIntegrationManager()

	srv := &Server{authzService: NewAuthzService(nil, slog.Default())}
	srv.config.MaintenanceConfig.RepoPath = repoDir
	srv.pluginManager = mgr

	admin := NewAuthenticatedUser("u1", "admin@example.com", "Admin", "admin", "cli")
	req := httptest.NewRequest(http.MethodGet, "/api/v1/admin/integrations/available", nil)
	req = req.WithContext(integSessionContext(req.Context(), admin))
	rr := httptest.NewRecorder()
	srv.handleAdminIntegrationByName(rr, req)

	if rr.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d: %s", rr.Code, rr.Body.String())
	}

	var result []AvailableIntegration
	if err := json.NewDecoder(rr.Body).Decode(&result); err != nil {
		t.Fatalf("decode error: %v", err)
	}

	for _, a := range result {
		if a.Description == "" {
			t.Errorf("expected description for %s, got empty", a.Name)
		}
		if a.Name == "a2a-bridge" && !strings.Contains(a.Description, "External") {
			t.Errorf("a2a-bridge should have external-service description, got %q", a.Description)
		}
	}
}

// --- Self-managed rebuild (dev mode) ---

func TestUpdateIntegration_SelfManaged_DevModeRebuild_NoSource(t *testing.T) {
	mgr := newMockIntegrationManager()
	mgr.plugins["a2a-bridge"] = map[string]string{}
	mgr.selfManaged["a2a-bridge"] = true

	// CO1: Use integAdminServer for real store + authz.
	srv, admin, ctx := integAdminServer(t, "upd-smns")
	srv.pluginManager = mgr
	srv.config.MaintenanceConfig.RepoPath = t.TempDir() // RepoPath set but no source dir

	req := httptest.NewRequest(http.MethodPost, "/api/v1/admin/integrations/a2a-bridge/update", nil)
	req = req.WithContext(integSessionContext(ctx, admin))
	rr := httptest.NewRecorder()
	srv.handleAdminIntegrationByName(rr, req)

	if rr.Code != http.StatusNotFound {
		t.Fatalf("expected 404 (no source dir), got %d: %s", rr.Code, rr.Body.String())
	}
}

func TestUpdateIntegration_SelfManaged_NoRepoPath(t *testing.T) {
	mgr := newMockIntegrationManager()
	mgr.plugins["a2a-bridge"] = map[string]string{}
	mgr.selfManaged["a2a-bridge"] = true

	// CO1: Use integAdminServer for real store + authz.
	srv, admin, ctx := integAdminServer(t, "upd-smnrp")
	srv.pluginManager = mgr
	// No RepoPath set → should reject with guidance

	req := httptest.NewRequest(http.MethodPost, "/api/v1/admin/integrations/a2a-bridge/update", nil)
	req = req.WithContext(integSessionContext(ctx, admin))
	rr := httptest.NewRecorder()
	srv.handleAdminIntegrationByName(rr, req)

	if rr.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 (no repo path), got %d: %s", rr.Code, rr.Body.String())
	}
	if !strings.Contains(rr.Body.String(), "update the binary manually") {
		t.Error("expected guidance message about manual update")
	}
}

func TestUpdateIntegration_SelfManaged_DevModeRebuild_SourceExists(t *testing.T) {
	// Create a temp repo directory with the source structure.
	repoPath := t.TempDir()
	sourceDir := filepath.Join(repoPath, "extras", "scion-a2a-bridge", "cmd", "scion-a2a-bridge")
	if err := os.MkdirAll(sourceDir, 0755); err != nil {
		t.Fatal(err)
	}

	mgr := newMockIntegrationManager()
	mgr.plugins["a2a-bridge"] = map[string]string{}
	mgr.selfManaged["a2a-bridge"] = true

	// CO1: Use integAdminServer for real store + authz.
	srv, admin, ctx := integAdminServer(t, "upd-smse")
	srv.pluginManager = mgr
	srv.config.MaintenanceConfig.RepoPath = repoPath

	req := httptest.NewRequest(http.MethodPost, "/api/v1/admin/integrations/a2a-bridge/update", nil)
	req = req.WithContext(integSessionContext(ctx, admin))
	rr := httptest.NewRecorder()
	srv.handleAdminIntegrationByName(rr, req)

	// Build will fail because there's no real Go source, but the handler should
	// get past the source-dir check and reach the build step (500 from build failure).
	if rr.Code != http.StatusInternalServerError {
		t.Fatalf("expected 500 (build failure on empty source), got %d: %s", rr.Code, rr.Body.String())
	}
	// Error body should not leak internal build output
	if strings.Contains(rr.Body.String(), "go build") {
		t.Error("response should not leak internal build details")
	}
}

// --- broker plugin supervision ---

// supervisionStatusManager is a mockIntegrationManager that also reports
// supervisor state, as *plugin.Manager does.
type supervisionStatusManager struct {
	*mockIntegrationManager
	status map[string]plugin.SupervisionStatus
}

func (m *supervisionStatusManager) BrokerSupervision(name string) (plugin.SupervisionStatus, bool) {
	st, ok := m.status[name]
	return st, ok
}

func TestGetIntegrationStatus_SupervisionStates(t *testing.T) {
	mgr := &supervisionStatusManager{mockIntegrationManager: newMockIntegrationManager(), status: map[string]plugin.SupervisionStatus{
		"telegram": {State: plugin.SupervisionRestarting, Attempt: 2, DroppedThisOutage: 7},
		"discord":  {State: plugin.SupervisionFailing, Attempt: 6},
		"slack":    {State: plugin.SupervisionRunning},
	}}
	mgr.infoErr = fmt.Errorf("plugin RPCs must not be called while the session is lost")

	st := getIntegrationStatus(mgr, "telegram")
	assert.Equal(t, HealthStatusDegraded, st.Health)
	assert.False(t, st.Connected)
	assert.Contains(t, st.Message, "attempt 2")
	assert.Contains(t, st.Message, "7 messages dropped")

	st = getIntegrationStatus(mgr, "discord")
	assert.Equal(t, HealthStatusUnhealthy, st.Health)
	assert.False(t, st.Connected)
	assert.Contains(t, st.Message, "repeatedly failing to restart")

	// Running (and unsupervised) plugins are queried as before.
	mgr.infoErr = nil
	for _, name := range []string{"slack", "unsupervised"} {
		st = getIntegrationStatus(mgr, name)
		assert.Equal(t, HealthStatusHealthy, st.Health, name)
		assert.True(t, st.Connected, name)
	}
}

func TestGetPluginHubCreds_TransportKeys(t *testing.T) {
	srv, _ := testServer(t)
	creds := srv.getPluginHubCreds(context.Background(), "discord")
	assert.NotContains(t, creds, "transport_mode")
	assert.NotContains(t, creds, "transport_audience")

	srv.transportMode = "iap"
	srv.transportAudience = "/projects/1/global/backendServices/2"
	creds = srv.getPluginHubCreds(context.Background(), "discord")
	assert.Equal(t, "iap", creds["transport_mode"])
	assert.Equal(t, "/projects/1/global/backendServices/2", creds["transport_audience"])

	// The same values startup injects.
	mode, audience := srv.PluginTransportAuth()
	assert.Equal(t, creds["transport_mode"], mode)
	assert.Equal(t, creds["transport_audience"], audience)
}

func TestHubKeys_CoverEveryHubCredential(t *testing.T) {
	srv, _ := testServer(t)
	srv.transportMode = "iap"
	srv.transportAudience = "/projects/1/global/backendServices/2"
	srv.dbDriver = "postgres"
	srv.databaseDSN = "host=db.example.internal dbname=hub"

	creds := srv.getPluginHubCreds(context.Background(), "discord")
	require.Contains(t, creds, "transport_mode")
	require.Contains(t, creds, "transport_audience")
	for key := range creds {
		assert.True(t, hubKeys[key], "hub credential %s must be listed in hubKeys", key)
	}
}

func TestFilterSensitiveConfig_OmitsTransportKeys(t *testing.T) {
	filtered := filterSensitiveConfig("discord", map[string]string{
		"guild_id":           "g1",
		"transport_mode":     "iap",
		"transport_audience": "/projects/1/global/backendServices/2",
	})
	assert.NotContains(t, filtered, "transport_mode")
	assert.NotContains(t, filtered, "transport_audience")
	assert.Equal(t, map[string]string{"guild_id": "g1"}, filtered)
}

func TestResolveIntegrationMergedConfig_TransportKeysComeFromHub(t *testing.T) {
	configFile := filepath.Join(t.TempDir(), "discord.yaml")
	require.NoError(t, os.WriteFile(configFile, []byte("guild_id: from-file\n"), 0o600))

	mgr := newMockIntegrationManager()
	mgr.plugins["discord"] = map[string]string{
		"config_file":        configFile,
		"transport_mode":     "stale-mode",
		"transport_audience": "stale-audience",
	}
	srv, _ := testServer(t)

	// No hub transport: the cached values are not carried over.
	merged := srv.resolveIntegrationMergedConfig(context.Background(), mgr, "discord")
	assert.Equal(t, "from-file", merged["guild_id"])
	assert.NotContains(t, merged, "transport_mode")
	assert.NotContains(t, merged, "transport_audience")

	// Hub transport set: the live hub values win over the cached ones.
	srv.transportMode = "iap"
	srv.transportAudience = "/projects/1/global/backendServices/2"
	merged = srv.resolveIntegrationMergedConfig(context.Background(), mgr, "discord")
	assert.Equal(t, "iap", merged["transport_mode"])
	assert.Equal(t, "/projects/1/global/backendServices/2", merged["transport_audience"])
}

func TestResolveIntegrationMergedConfig_NoConfigFileDropsStaleHubKeys(t *testing.T) {
	mgr := newMockIntegrationManager()
	mgr.plugins["discord"] = map[string]string{
		"guild_id":           "inline-guild",
		"transport_mode":     "stale-mode",
		"transport_audience": "stale-audience",
		"database_driver":    "stale-driver",
		"database_url":       "stale-dsn",
		"public_url":         "https://stale.example.com",
		"plugin_name":        "stale-plugin",
	}
	srv, _ := testServer(t)

	// No config file and empty live hub values: non-hub inline keys survive,
	// stale hub-supplied keys are dropped rather than carried over from cache.
	merged := srv.resolveIntegrationMergedConfig(context.Background(), mgr, "discord")
	assert.Equal(t, "inline-guild", merged["guild_id"])
	assert.NotContains(t, merged, "transport_mode")
	assert.NotContains(t, merged, "transport_audience")
	assert.NotContains(t, merged, "database_driver")
	assert.NotContains(t, merged, "database_url")
	assert.NotContains(t, merged, "public_url")
	assert.Equal(t, "discord", merged["plugin_name"])
	// Verify the manager's cached map was not mutated in place.
	assert.Equal(t, "stale-mode", mgr.plugins["discord"]["transport_mode"])

	// Live hub values are still applied when non-empty.
	srv.transportMode = "iap"
	srv.transportAudience = "/projects/1/global/backendServices/2"
	merged = srv.resolveIntegrationMergedConfig(context.Background(), mgr, "discord")
	assert.Equal(t, "inline-guild", merged["guild_id"])
	assert.Equal(t, "iap", merged["transport_mode"])
	assert.Equal(t, "/projects/1/global/backendServices/2", merged["transport_audience"])
	assert.NotContains(t, merged, "database_driver")
	assert.NotContains(t, merged, "database_url")
	assert.NotContains(t, merged, "public_url")
}

// replayFailingBus is an EventBus whose Subscribe fails.
type replayFailingBus struct{}

func (replayFailingBus) Publish(context.Context, string, *messages.StructuredMessage) error {
	return nil
}

func (replayFailingBus) Subscribe(string, eventbus.EventHandler) (eventbus.Subscription, error) {
	return nil, fmt.Errorf("plugin session lost")
}

func (replayFailingBus) Close() error { return nil }

// replayAcceptingBus is an EventBus whose Subscribe accepts any pattern,
// including the nil handler the fan-out passes to non-inprocess spokes, as
// plugin adapters do.
type replayAcceptingBus struct{}

func (replayAcceptingBus) Publish(context.Context, string, *messages.StructuredMessage) error {
	return nil
}

func (replayAcceptingBus) Subscribe(string, eventbus.EventHandler) (eventbus.Subscription, error) {
	return replayAcceptingSub{}, nil
}

func (replayAcceptingBus) Close() error { return nil }

type replayAcceptingSub struct{}

func (replayAcceptingSub) Unsubscribe() error { return nil }

func TestRefreshBrokerSpoke_ReturnsReplayError(t *testing.T) {
	mgr := newMockIntegrationManager()
	mgr.plugins["discord"] = map[string]string{}
	mgr.brokers = map[string]eventbus.EventBus{"discord": replayFailingBus{}}

	fanout := eventbus.NewFanOutEventBus([]eventbus.NamedEventBus{
		{Name: "inprocess", Bus: eventbus.NewInProcessEventBus(slog.Default())},
		{Name: "discord", Bus: replayAcceptingBus{}},
	}, slog.Default())
	_, err := fanout.Subscribe("agent.>", func(context.Context, string, *messages.StructuredMessage) {})
	require.NoError(t, err)
	srv := &Server{authzService: NewAuthzService(nil, slog.Default())}
	srv.SetMessageBrokerProxy(NewMessageBrokerProxy(fanout, nil, nil, nil, slog.Default()))

	err = srv.refreshBrokerSpoke(mgr, "discord")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "plugin session lost")
	assert.True(t, fanout.HasSpoke("discord"))

	// A missing spoke is added (no subscription to replay fails here).
	mgr.brokers["telegram"] = replayAcceptingBus{}
	require.NoError(t, srv.refreshBrokerSpoke(mgr, "telegram"))
	assert.True(t, fanout.HasSpoke("telegram"))
}

// supervisionWiringRecorder is a mockIntegrationManager that records the
// supervisor wiring the hub registers, as *plugin.Manager accepts it.
type supervisionWiringRecorder struct {
	*mockIntegrationManager
	provider plugin.BrokerConfigProvider
	hooks    []plugin.BrokerRestartHook
}

func (m *supervisionWiringRecorder) SetBrokerConfigProvider(p plugin.BrokerConfigProvider) {
	m.provider = p
}

func (m *supervisionWiringRecorder) OnBrokerRestart(h plugin.BrokerRestartHook) {
	m.hooks = append(m.hooks, h)
}

func TestSetPluginManager_WiresBrokerSupervision(t *testing.T) {
	rec := &supervisionWiringRecorder{mockIntegrationManager: newMockIntegrationManager()}
	rec.plugins["discord"] = map[string]string{"guild_id": "inline"}
	newBus := eventbus.NewInProcessEventBus(slog.Default())
	rec.brokers = map[string]eventbus.EventBus{"discord": newBus}

	srv, _ := testServer(t)
	srv.transportMode = "iap"
	srv.transportAudience = "aud"
	fanout := eventbus.NewFanOutEventBus([]eventbus.NamedEventBus{
		{Name: "inprocess", Bus: eventbus.NewInProcessEventBus(slog.Default())},
		{Name: "discord", Bus: replayAcceptingBus{}},
	}, slog.Default())
	srv.SetMessageBrokerProxy(NewMessageBrokerProxy(fanout, nil, nil, nil, slog.Default()))
	srv.SetPluginManager(rec)

	require.NotNil(t, rec.provider, "config provider registered")
	cfg, err := rec.provider(context.Background(), "discord")
	require.NoError(t, err)
	assert.Equal(t, "inline", cfg["guild_id"], "plugin config carried")
	assert.Equal(t, "discord", cfg["plugin_name"], "hub credentials added")
	assert.Equal(t, "iap", cfg["transport_mode"])

	require.Len(t, rec.hooks, 1, "restart hook registered")
	require.NoError(t, rec.hooks[0]("discord"))
	assert.True(t, fanout.HasSpoke("discord"))
}

func TestRestartIntegration_ReportsSpokeRefreshFailure(t *testing.T) {
	mgr := newMockIntegrationManager()
	mgr.plugins["discord"] = map[string]string{}
	mgr.brokers = map[string]eventbus.EventBus{"discord": replayFailingBus{}}

	fanout := eventbus.NewFanOutEventBus([]eventbus.NamedEventBus{
		{Name: "inprocess", Bus: eventbus.NewInProcessEventBus(slog.Default())},
		{Name: "discord", Bus: replayAcceptingBus{}},
	}, slog.Default())
	_, err := fanout.Subscribe("agent.>", func(context.Context, string, *messages.StructuredMessage) {})
	require.NoError(t, err)

	srv, st := testServer(t)
	srv.pluginManager = mgr
	srv.SetMessageBrokerProxy(NewMessageBrokerProxy(fanout, nil, nil, nil, slog.Default()))
	createTestUserWithRole(t, st, tid("restart-refresh-admin"), "restart-refresh@example.com", "admin", store.SystemRoleSuperAdmin)
	admin := NewAuthenticatedUser(tid("restart-refresh-admin"), "restart-refresh@example.com", "Admin", "admin", "cli")
	req := httptest.NewRequest(http.MethodPost, "/api/v1/admin/integrations/discord/restart", nil)
	req = req.WithContext(integSessionContext(req.Context(), admin))
	rr := httptest.NewRecorder()
	srv.handleAdminIntegrationByName(rr, req)

	require.Equal(t, http.StatusOK, rr.Code, rr.Body.String())
	var resp map[string]interface{}
	require.NoError(t, json.Unmarshal(rr.Body.Bytes(), &resp))
	warnings, ok := resp["warnings"].([]interface{})
	require.True(t, ok, "warnings expected, got %v", resp)
	found := false
	for _, w := range warnings {
		if strings.Contains(fmt.Sprint(w), "message routing was not fully restored") {
			found = true
		}
	}
	assert.True(t, found, "refresh failure reported in %v", warnings)
}

// secretGetStub is a secret backend whose Get returns err.
type secretGetStub struct {
	secret.SecretBackend
	err error
}

func (b secretGetStub) Get(context.Context, string, string, string) (*secret.SecretWithValue, error) {
	return nil, b.err
}

// hmacWriteFailStore is a store with no broker secret whose broker secret
// write fails.
type hmacWriteFailStore struct{ store.Store }

func (hmacWriteFailStore) GetBrokerSecret(context.Context, string) (*store.BrokerSecret, error) {
	return nil, store.ErrNotFound
}

func (hmacWriteFailStore) CreateBrokerSecret(context.Context, *store.BrokerSecret) error {
	return errors.New("database is locked")
}

// listProjectsFailStore is a store whose ListProjects fails while its fault
// switch is armed.
type listProjectsFailStore struct {
	store.Store
	fault *storeFaultSwitch
}

func (l *listProjectsFailStore) ListProjects(ctx context.Context, f store.ProjectFilter, o store.ListOptions) (*store.ListResult[store.Project], error) {
	if l.fault.Active() {
		return nil, errors.New("database is locked")
	}
	return l.Store.ListProjects(ctx, f, o)
}

// brokerRowFailStore is a store whose plugin broker row look-up or create
// fails while its fault switch is armed.
type brokerRowFailStore struct {
	store.Store
	fault      *storeFaultSwitch
	failLookup bool // false: the look-up reports not found and the create fails
}

func (b *brokerRowFailStore) GetRuntimeBroker(ctx context.Context, id string) (*store.RuntimeBroker, error) {
	if b.fault.Active() {
		if b.failLookup {
			return nil, errors.New("database is locked")
		}
		return nil, store.ErrNotFound
	}
	return b.Store.GetRuntimeBroker(ctx, id)
}

func (b *brokerRowFailStore) CreateRuntimeBrokerClearingCredentials(ctx context.Context, r *store.RuntimeBroker) error {
	if b.fault.Active() {
		return errors.New("database is locked")
	}
	return b.Store.CreateRuntimeBrokerClearingCredentials(ctx, r)
}

// brokerRowFault arms a brokerRowFailStore and gives the server a broker
// auth service over the unwrapped store, so a secret it generated would be
// visible there.
func brokerRowFault(failLookup bool) func(t *testing.T, srv *Server, st store.Store, _ *supervisionWiringRecorder) {
	return func(t *testing.T, srv *Server, st store.Store, _ *supervisionWiringRecorder) {
		svc := NewBrokerAuthService(DefaultBrokerAuthConfig(), st)
		t.Cleanup(svc.Close)
		srv.brokerAuthService = svc
		_, fault := installStoreFault(t, srv, func(inner store.Store, f *storeFaultSwitch) *brokerRowFailStore {
			return &brokerRowFailStore{Store: inner, fault: f, failLookup: failLookup}
		})
		fault.Arm()
	}
}

func TestSupervisionConfigProvider_ReportsUnreadableInputs(t *testing.T) {
	for _, tc := range []struct {
		name    string
		setup   func(t *testing.T, srv *Server, st store.Store, rec *supervisionWiringRecorder)
		wantErr string // "" means no error
		wantIs  error  // when set, errors.Is(err, wantIs), no hmac_key and no stored broker secret
		notIs   error  // when set, the error must not match it
		wantKey bool   // a confirmed broker row: a hub key and the row, on a first and a second call
	}{
		{name: "unreadable config file", wantErr: "resolve config file", setup: func(t *testing.T, _ *Server, _ store.Store, rec *supervisionWiringRecorder) {
			bad := filepath.Join(t.TempDir(), "discord.yaml")
			require.NoError(t, os.WriteFile(bad, []byte("bot_token: [unterminated\n"), 0o600))
			rec.plugins["discord"] = map[string]string{"config_file": bad}
		}},
		{name: "secret backend failure", wantErr: "load secret for", setup: func(_ *testing.T, srv *Server, _ store.Store, _ *supervisionWiringRecorder) {
			srv.secretBackend = secretGetStub{err: errors.New("backend down")}
		}},
		{name: "missing secret is not an error", setup: func(_ *testing.T, srv *Server, _ store.Store, _ *supervisionWiringRecorder) {
			srv.secretBackend = secretGetStub{err: store.ErrNotFound}
		}},
		{name: "hmac key failure", wantErr: "hmac key", notIs: errPluginBrokerRow, setup: func(t *testing.T, srv *Server, st store.Store, _ *supervisionWiringRecorder) {
			svc := NewBrokerAuthService(DefaultBrokerAuthConfig(), hmacWriteFailStore{st})
			t.Cleanup(svc.Close)
			srv.brokerAuthService = svc
		}},
		{name: "broker row look-up failure", wantErr: "plugin broker row look-up failed", wantIs: errPluginBrokerRow, setup: brokerRowFault(true)},
		{name: "broker row create failure", wantErr: "plugin broker row create failed", wantIs: errPluginBrokerRow, setup: brokerRowFault(false)},
		{name: "broker row confirmed", wantKey: true, setup: func(t *testing.T, srv *Server, st store.Store, _ *supervisionWiringRecorder) {
			svc := NewBrokerAuthService(DefaultBrokerAuthConfig(), st)
			t.Cleanup(svc.Close)
			srv.brokerAuthService = svc
		}},
		{name: "project list failure", wantErr: "project slug map", setup: func(t *testing.T, srv *Server, _ store.Store, _ *supervisionWiringRecorder) {
			_, fault := installStoreFault(t, srv, func(inner store.Store, f *storeFaultSwitch) *listProjectsFailStore {
				return &listProjectsFailStore{Store: inner, fault: f}
			})
			fault.Arm()
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rec := &supervisionWiringRecorder{mockIntegrationManager: newMockIntegrationManager()}
			rec.plugins["discord"] = map[string]string{}
			srv, st := testServer(t)
			// Close the server's own broker auth service before dropping it:
			// Shutdown closes only srv.brokerAuthService, so a dropped service
			// would keep its nonce cache goroutine until the package exits,
			// which the package-exit goroutine guard counts.
			if svc := srv.brokerAuthService; svc != nil {
				svc.Close()
			}
			srv.brokerAuthService = nil
			tc.setup(t, srv, st, rec)
			srv.SetPluginManager(rec)
			require.NotNil(t, rec.provider)

			cfg, err := rec.provider(context.Background(), "discord")
			if tc.wantErr == "" {
				require.NoError(t, err)
			} else {
				require.Error(t, err, "an unreadable input fails the restart attempt")
				assert.Contains(t, err.Error(), tc.wantErr)
			}
			if tc.wantIs != nil {
				assert.ErrorIs(t, err, tc.wantIs)
				assert.Empty(t, cfg["hmac_key"], "no hub key without a confirmed broker row")
				require.NotEmpty(t, cfg["broker_id"])
				_, secretErr := st.GetBrokerSecret(context.Background(), cfg["broker_id"])
				assert.ErrorIs(t, secretErr, store.ErrNotFound, "no broker secret is generated without a confirmed broker row")
			}
			if tc.notIs != nil {
				require.NotErrorIs(t, err, tc.notIs)
			}
			if tc.wantKey {
				// The first call created the plugin's broker row; the second finds it present.
				again, err2 := rec.provider(context.Background(), "discord")
				require.NoError(t, err2)
				for i, c := range []map[string]string{cfg, again} {
					assert.NotEmpty(t, c["hmac_key"], "call %d: a confirmed broker row yields a hub key", i+1)
					_, rowErr := st.GetRuntimeBroker(context.Background(), c["broker_id"])
					assert.NoError(t, rowErr, "call %d: the plugin broker row exists", i+1)
				}
			}
			assert.Equal(t, "discord", cfg["plugin_name"])

			// The admin paths' lenient resolver returns the same map and no error.
			lenient := srv.resolveIntegrationMergedConfig(context.Background(), rec, "discord")
			assert.Equal(t, cfg["plugin_name"], lenient["plugin_name"])
			assert.Equal(t, cfg["hub_url"], lenient["hub_url"])
		})
	}
}

func TestRestartIntegration_ReportsConfigResolutionFailure(t *testing.T) {
	for _, tc := range []struct {
		name        string
		setup       func(t *testing.T, srv *Server, st store.Store, mgr *mockIntegrationManager)
		wantWarning string
		forbidSub   []string
	}{
		{
			name: "unreadable config file",
			setup: func(t *testing.T, _ *Server, _ store.Store, mgr *mockIntegrationManager) {
				bad := filepath.Join(t.TempDir(), "discord.yaml")
				require.NoError(t, os.WriteFile(bad, []byte("bot_token: [unterminated\n"), 0o600))
				mgr.plugins["discord"] = map[string]string{"config_file": bad}
			},
			wantWarning: `plugin "discord" restarted with incomplete configuration (failed: config file)`,
			forbidSub:   []string{"discord.yaml", "unterminated", "yaml"},
		},
		{
			name: "secret backend failure",
			setup: func(_ *testing.T, srv *Server, _ store.Store, _ *mockIntegrationManager) {
				srv.secretBackend = secretGetStub{err: errors.New("backend down: secret store unreachable")}
			},
			wantWarning: `plugin "discord" restarted with incomplete configuration (failed: secrets)`,
			forbidSub:   []string{"backend down", "secret store unreachable"},
		},
		{
			name: "plugin broker row failure",
			setup: func(t *testing.T, srv *Server, st store.Store, _ *mockIntegrationManager) {
				svc := NewBrokerAuthService(DefaultBrokerAuthConfig(), st)
				t.Cleanup(svc.Close)
				srv.brokerAuthService = svc
				_, fault := installStoreFault(t, srv, func(inner store.Store, f *storeFaultSwitch) *brokerRowFailStore {
					return &brokerRowFailStore{Store: inner, fault: f, failLookup: true}
				})
				fault.Arm()
			},
			wantWarning: `plugin "discord" restarted with incomplete configuration (failed: plugin broker row)`,
			forbidSub:   []string{"database is locked"},
		},
		{
			name: "hmac key failure",
			setup: func(t *testing.T, srv *Server, st store.Store, _ *mockIntegrationManager) {
				svc := NewBrokerAuthService(DefaultBrokerAuthConfig(), hmacWriteFailStore{st})
				t.Cleanup(svc.Close)
				srv.brokerAuthService = svc
			},
			wantWarning: `plugin "discord" restarted with incomplete configuration (failed: HMAC key)`,
			forbidSub:   []string{"database is locked"},
		},
		{
			name: "project slug map failure",
			setup: func(t *testing.T, srv *Server, _ store.Store, _ *mockIntegrationManager) {
				_, fault := installStoreFault(t, srv, func(inner store.Store, f *storeFaultSwitch) *listProjectsFailStore {
					return &listProjectsFailStore{Store: inner, fault: f}
				})
				fault.Arm()
			},
			wantWarning: `plugin "discord" restarted with incomplete configuration (failed: project slug map)`,
			forbidSub:   []string{"database is locked"},
		},
		{
			name: "multiple failed steps",
			setup: func(t *testing.T, srv *Server, _ store.Store, _ *mockIntegrationManager) {
				srv.secretBackend = secretGetStub{err: errors.New("backend down")}
				_, fault := installStoreFault(t, srv, func(inner store.Store, f *storeFaultSwitch) *listProjectsFailStore {
					return &listProjectsFailStore{Store: inner, fault: f}
				})
				fault.Arm()
			},
			wantWarning: `plugin "discord" restarted with incomplete configuration (failed: secrets, project slug map)`,
			forbidSub:   []string{"backend down", "database is locked"},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			mgr := newMockIntegrationManager()
			mgr.plugins["discord"] = map[string]string{}
			mgr.brokers = map[string]eventbus.EventBus{"discord": eventbus.NewInProcessEventBus(slog.Default())}

			fanout := eventbus.NewFanOutEventBus([]eventbus.NamedEventBus{
				{Name: "inprocess", Bus: eventbus.NewInProcessEventBus(slog.Default())},
				{Name: "discord", Bus: eventbus.NewInProcessEventBus(slog.Default())},
			}, slog.Default())

			srv, st := testServer(t)
			if svc := srv.brokerAuthService; svc != nil {
				svc.Close()
			}
			srv.brokerAuthService = nil
			srv.pluginManager = mgr
			srv.SetMessageBrokerProxy(NewMessageBrokerProxy(fanout, nil, nil, nil, slog.Default()))

			createTestUserWithRole(t, st, tid("restart-cfg-admin"), "restart-cfg@example.com", "admin", store.SystemRoleSuperAdmin)
			tc.setup(t, srv, st, mgr)

			admin := NewAuthenticatedUser(tid("restart-cfg-admin"), "restart-cfg@example.com", "Admin", "admin", "cli")
			req := httptest.NewRequest(http.MethodPost, "/api/v1/admin/integrations/discord/restart", nil)
			req = req.WithContext(integSessionContext(req.Context(), admin))
			rr := httptest.NewRecorder()
			srv.handleAdminIntegrationByName(rr, req)

			require.Equal(t, http.StatusOK, rr.Code, rr.Body.String())
			assert.Equal(t, []string{"discord"}, mgr.restartCalls)

			var resp map[string]interface{}
			require.NoError(t, json.Unmarshal(rr.Body.Bytes(), &resp))
			assert.Equal(t, "ok", resp["status"])

			warnings, ok := resp["warnings"].([]interface{})
			require.True(t, ok, "warnings expected, got %v", resp)
			assert.Equal(t, []interface{}{tc.wantWarning}, warnings)

			body := rr.Body.String()
			for _, forbidden := range tc.forbidSub {
				assert.NotContains(t, body, forbidden, "response must not leak raw store/filesystem error details")
			}
		})
	}
}

func TestDisableAndEnableIntegration_Lifecycle(t *testing.T) {
	tmpHome := t.TempDir()
	t.Setenv("HOME", tmpHome)
	scionDir := filepath.Join(tmpHome, ".scion")
	require.NoError(t, os.MkdirAll(scionDir, 0o700))

	cfgFile := filepath.Join(scionDir, "scion-telegram.yaml")
	require.NoError(t, os.WriteFile(cfgFile, []byte("inbound_mode: polling\nwebhook_url: https://example.com\n"), 0o600))
	require.NoError(t, config.AddPluginToSettings("telegram", cfgFile))

	mgr := newMockIntegrationManager()
	mgr.plugins["telegram"] = map[string]string{
		"config_file":  cfgFile,
		"inbound_mode": "polling",
	}
	mgr.brokers = map[string]eventbus.EventBus{
		"telegram": eventbus.NewInProcessEventBus(slog.Default()),
	}

	fanout := eventbus.NewFanOutEventBus([]eventbus.NamedEventBus{
		{Name: "inprocess", Bus: eventbus.NewInProcessEventBus(slog.Default())},
		{Name: "telegram", Bus: eventbus.NewInProcessEventBus(slog.Default())},
	}, slog.Default())
	require.True(t, fanout.HasSpoke("telegram"))

	srv, st := testServer(t)
	srv.pluginManager = mgr
	srv.SetMessageBrokerProxy(NewMessageBrokerProxy(fanout, nil, nil, nil, slog.Default()))

	createTestUserWithRole(t, st, tid("toggle-admin"), "toggle-admin@example.com", "admin", store.SystemRoleSuperAdmin)
	admin := NewAuthenticatedUser(tid("toggle-admin"), "toggle-admin@example.com", "Admin", "admin", "cli")

	doReq := func(method, path string, body string) *httptest.ResponseRecorder {
		var r *http.Request
		if body != "" {
			r = httptest.NewRequest(method, path, strings.NewReader(body))
		} else {
			r = httptest.NewRequest(method, path, nil)
		}
		r = r.WithContext(integSessionContext(r.Context(), admin))
		rr := httptest.NewRecorder()
		if path == "/api/v1/admin/integrations" {
			srv.handleAdminIntegrations(rr, r)
		} else {
			srv.handleAdminIntegrationByName(rr, r)
		}
		return rr
	}

	// 1. Disable the running integration.
	rr := doReq(http.MethodPost, "/api/v1/admin/integrations/telegram/disable", "")
	require.Equal(t, http.StatusOK, rr.Code, rr.Body.String())
	assert.False(t, mgr.HasPlugin("broker", "telegram"), "plugin should be unloaded")
	assert.Equal(t, []string{"telegram"}, mgr.unloadCalls)
	assert.False(t, fanout.HasSpoke("telegram"), "FanOut spoke should be removed")

	vs, err := config.LoadSingleFileVersioned(scionDir)
	require.NoError(t, err)
	assert.True(t, vs.Server.Plugins.Broker["telegram"].Disabled, "settings.yaml should persist disabled=true")
	assert.Equal(t, cfgFile, vs.Server.Plugins.Broker["telegram"].ConfigFile, "config_file must be preserved")

	// 2. List shows telegram as disabled.
	rr = doReq(http.MethodGet, "/api/v1/admin/integrations", "")
	require.Equal(t, http.StatusOK, rr.Code)
	var summaries []IntegrationSummary
	require.NoError(t, json.Unmarshal(rr.Body.Bytes(), &summaries))
	require.Len(t, summaries, 1)
	assert.Equal(t, "telegram", summaries[0].Name)
	assert.True(t, summaries[0].Disabled)
	require.NotNil(t, summaries[0].Status)
	assert.Equal(t, "disabled", summaries[0].Status.Health)
	assert.False(t, summaries[0].Status.Connected)

	// 3. Detail shows disabled status AND preserved settings.
	rr = doReq(http.MethodGet, "/api/v1/admin/integrations/telegram", "")
	require.Equal(t, http.StatusOK, rr.Code)
	var detail IntegrationDetail
	require.NoError(t, json.Unmarshal(rr.Body.Bytes(), &detail))
	assert.True(t, detail.Disabled)
	assert.Equal(t, "polling", detail.Settings["inbound_mode"])
	assert.Equal(t, "https://example.com", detail.Settings["webhook_url"])
	require.NotNil(t, detail.Status)
	assert.Equal(t, "disabled", detail.Status.Health)

	// 4. Health returns disabled status instead of 404.
	rr = doReq(http.MethodGet, "/api/v1/admin/integrations/telegram/health", "")
	require.Equal(t, http.StatusOK, rr.Code)
	var health IntegrationStatus
	require.NoError(t, json.Unmarshal(rr.Body.Bytes(), &health))
	assert.Equal(t, "disabled", health.Health)
	assert.False(t, health.Connected)

	// 5. Updating config while disabled saves changes without activating the plugin.
	rr = doReq(http.MethodPut, "/api/v1/admin/integrations/telegram/config", `{"settings":{"inbound_mode":"webhook"}}`)
	require.Equal(t, http.StatusOK, rr.Code, rr.Body.String())
	assert.False(t, mgr.HasPlugin("broker", "telegram"), "config save must not activate a disabled plugin")
	assert.Empty(t, mgr.loadOneCalls)
	assert.False(t, fanout.HasSpoke("telegram"))

	// 6. Restart and update are rejected while disabled.
	rr = doReq(http.MethodPost, "/api/v1/admin/integrations/telegram/restart", "")
	assert.Equal(t, http.StatusBadRequest, rr.Code)
	rr = doReq(http.MethodPost, "/api/v1/admin/integrations/telegram/update", "")
	assert.Equal(t, http.StatusBadRequest, rr.Code)

	// 7. Disabling again is idempotent.
	rr = doReq(http.MethodPost, "/api/v1/admin/integrations/telegram/disable", "")
	require.Equal(t, http.StatusOK, rr.Code)
	assert.False(t, mgr.HasPlugin("broker", "telegram"))
	assert.False(t, fanout.HasSpoke("telegram"))

	// 8. Re-enable loads the plugin with its preserved + updated config and re-wires the spoke.
	rr = doReq(http.MethodPost, "/api/v1/admin/integrations/telegram/enable", "")
	require.Equal(t, http.StatusOK, rr.Code, rr.Body.String())
	assert.True(t, mgr.HasPlugin("broker", "telegram"))
	require.Equal(t, []string{"telegram"}, mgr.loadOneCalls)
	require.Len(t, mgr.loadOneEntries, 1)
	assert.Equal(t, cfgFile, mgr.loadOneEntries[0].ConfigFile)
	assert.Equal(t, "webhook", mgr.loadOneEntries[0].Config["inbound_mode"])
	assert.Equal(t, "https://example.com", mgr.loadOneEntries[0].Config["webhook_url"])
	assert.True(t, fanout.HasSpoke("telegram"), "FanOut spoke should be re-wired on enable")

	vs, err = config.LoadSingleFileVersioned(scionDir)
	require.NoError(t, err)
	assert.False(t, vs.Server.Plugins.Broker["telegram"].Disabled, "settings.yaml should clear disabled flag")

	// 9. Enabling again is idempotent and does not reload.
	rr = doReq(http.MethodPost, "/api/v1/admin/integrations/telegram/enable", "")
	require.Equal(t, http.StatusOK, rr.Code)
	assert.Len(t, mgr.loadOneCalls, 1)
}

func TestEnableIntegration_RollbackOnFailure(t *testing.T) {
	for _, tc := range []struct {
		name  string
		setup func(mgr *mockIntegrationManager)
	}{
		{
			name: "LoadOne failure rolls back disabled flag",
			setup: func(mgr *mockIntegrationManager) {
				mgr.loadOneErr = errors.New("plugin start failed")
			},
		},
		{
			name: "spoke wiring failure unloads plugin and rolls back disabled flag",
			setup: func(mgr *mockIntegrationManager) {
				// Leave mgr.brokers nil so GetBroker fails during refreshBrokerSpoke.
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tmpHome := t.TempDir()
			t.Setenv("HOME", tmpHome)
			scionDir := filepath.Join(tmpHome, ".scion")
			require.NoError(t, os.MkdirAll(scionDir, 0o700))

			cfgFile := filepath.Join(scionDir, "scion-discord.yaml")
			require.NoError(t, os.WriteFile(cfgFile, []byte("guild_id: \"123\"\n"), 0o600))
			require.NoError(t, config.AddPluginToSettings("discord", cfgFile))
			require.NoError(t, config.SetPluginDisabled("discord", true))

			mgr := newMockIntegrationManager()
			tc.setup(mgr)

			fanout := eventbus.NewFanOutEventBus([]eventbus.NamedEventBus{
				{Name: "inprocess", Bus: eventbus.NewInProcessEventBus(slog.Default())},
			}, slog.Default())

			srv, st := testServer(t)
			srv.pluginManager = mgr
			srv.SetMessageBrokerProxy(NewMessageBrokerProxy(fanout, nil, nil, nil, slog.Default()))

			createTestUserWithRole(t, st, tid("rb-admin"), "rb-admin@example.com", "admin", store.SystemRoleSuperAdmin)
			admin := NewAuthenticatedUser(tid("rb-admin"), "rb-admin@example.com", "Admin", "admin", "cli")

			req := httptest.NewRequest(http.MethodPost, "/api/v1/admin/integrations/discord/enable", nil)
			req = req.WithContext(integSessionContext(req.Context(), admin))
			rr := httptest.NewRecorder()
			srv.handleAdminIntegrationByName(rr, req)

			require.Equal(t, http.StatusInternalServerError, rr.Code, rr.Body.String())
			assert.False(t, mgr.HasPlugin("broker", "discord"), "plugin must not remain loaded after rollback")
			assert.False(t, fanout.HasSpoke("discord"), "spoke must not remain wired after rollback")

			vs, err := config.LoadSingleFileVersioned(scionDir)
			require.NoError(t, err)
			assert.True(t, vs.Server.Plugins.Broker["discord"].Disabled, "disabled flag must be rolled back to true")
		})
	}
}

func TestDisableAndEnableIntegration_NotFoundAndMethodNotAllowed(t *testing.T) {
	tmpHome := t.TempDir()
	t.Setenv("HOME", tmpHome)

	srv, st := testServer(t)
	mgr := newMockIntegrationManager()
	mgr.plugins["telegram"] = map[string]string{}
	srv.pluginManager = mgr
	createTestUserWithRole(t, st, tid("nf-admin"), "nf-admin@example.com", "admin", store.SystemRoleSuperAdmin)
	admin := NewAuthenticatedUser(tid("nf-admin"), "nf-admin@example.com", "Admin", "admin", "cli")

	for _, action := range []string{"disable", "enable"} {
		// Unknown integration -> 404.
		req := httptest.NewRequest(http.MethodPost, "/api/v1/admin/integrations/nonexistent/"+action, nil)
		req = req.WithContext(integSessionContext(req.Context(), admin))
		rr := httptest.NewRecorder()
		srv.handleAdminIntegrationByName(rr, req)
		assert.Equal(t, http.StatusNotFound, rr.Code, "action=%s", action)

		// Wrong method -> 405.
		req = httptest.NewRequest(http.MethodGet, "/api/v1/admin/integrations/telegram/"+action, nil)
		req = req.WithContext(integSessionContext(req.Context(), admin))
		rr = httptest.NewRecorder()
		srv.handleAdminIntegrationByName(rr, req)
		assert.Equal(t, http.StatusMethodNotAllowed, rr.Code, "action=%s", action)

		// Trailing path segment -> 404.
		req = httptest.NewRequest(http.MethodPost, "/api/v1/admin/integrations/telegram/"+action+"/extra", nil)
		req = req.WithContext(integSessionContext(req.Context(), admin))
		rr = httptest.NewRecorder()
		srv.handleAdminIntegrationByName(rr, req)
		assert.Equal(t, http.StatusNotFound, rr.Code, "action=%s trailing segment", action)
	}
}

type blockingLoadIntegrationManager struct {
	*mockIntegrationManager
	mu          sync.Mutex
	loadEntered chan struct{}
	releaseLoad chan struct{}
	enterOnce   sync.Once
}

func (b *blockingLoadIntegrationManager) HasPlugin(pluginType, name string) bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.mockIntegrationManager.HasPlugin(pluginType, name)
}

func (b *blockingLoadIntegrationManager) GetPluginConfigFile(pluginType, name string) string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.mockIntegrationManager.GetPluginConfigFile(pluginType, name)
}

func (b *blockingLoadIntegrationManager) LoadOne(pluginType, name string, entry plugin.PluginEntry, pluginsDir string) error {
	b.enterOnce.Do(func() { close(b.loadEntered) })
	<-b.releaseLoad
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.mockIntegrationManager.LoadOne(pluginType, name, entry, pluginsDir)
}

func (b *blockingLoadIntegrationManager) UnloadPlugin(pluginType, name string) error {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.mockIntegrationManager.UnloadPlugin(pluginType, name)
}

func (b *blockingLoadIntegrationManager) GetBroker(name string) (eventbus.EventBus, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.mockIntegrationManager.GetBroker(name)
}

func (b *blockingLoadIntegrationManager) BrokerInfo(name string) (string, string, []string, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.mockIntegrationManager.BrokerInfo(name)
}

func TestDisableAndEnableIntegration_ConcurrentSerialized(t *testing.T) {
	tmpHome := t.TempDir()
	t.Setenv("HOME", tmpHome)
	scionDir := filepath.Join(tmpHome, ".scion")
	require.NoError(t, os.MkdirAll(scionDir, 0o700))

	cfgFile := filepath.Join(scionDir, "scion-telegram.yaml")
	require.NoError(t, os.WriteFile(cfgFile, []byte("inbound_mode: polling\n"), 0o600))
	require.NoError(t, config.AddPluginToSettings("telegram", cfgFile))
	require.NoError(t, config.SetPluginDisabled("telegram", true))

	base := newMockIntegrationManager()
	base.brokers = map[string]eventbus.EventBus{
		"telegram": eventbus.NewInProcessEventBus(slog.Default()),
	}
	mgr := &blockingLoadIntegrationManager{
		mockIntegrationManager: base,
		loadEntered:            make(chan struct{}),
		releaseLoad:            make(chan struct{}),
	}

	fanout := eventbus.NewFanOutEventBus([]eventbus.NamedEventBus{
		{Name: "inprocess", Bus: eventbus.NewInProcessEventBus(slog.Default())},
	}, slog.Default())

	srv, st := testServer(t)
	srv.pluginManager = mgr
	srv.SetMessageBrokerProxy(NewMessageBrokerProxy(fanout, nil, nil, nil, slog.Default()))

	createTestUserWithRole(t, st, tid("conc-admin"), "conc-admin@example.com", "admin", store.SystemRoleSuperAdmin)
	admin := NewAuthenticatedUser(tid("conc-admin"), "conc-admin@example.com", "Admin", "admin", "cli")

	enableDone := make(chan int, 1)
	go func() {
		req := httptest.NewRequest(http.MethodPost, "/api/v1/admin/integrations/telegram/enable", nil)
		req = req.WithContext(integSessionContext(req.Context(), admin))
		rr := httptest.NewRecorder()
		srv.handleAdminIntegrationByName(rr, req)
		enableDone <- rr.Code
	}()

	// Wait until enable has cleared disabled on disk and is blocked in LoadOne.
	<-mgr.loadEntered

	disableDone := make(chan int, 1)
	go func() {
		req := httptest.NewRequest(http.MethodPost, "/api/v1/admin/integrations/telegram/disable", nil)
		req = req.WithContext(integSessionContext(req.Context(), admin))
		rr := httptest.NewRecorder()
		srv.handleAdminIntegrationByName(rr, req)
		disableDone <- rr.Code
	}()

	// Allow disable to reach the lifecycle lock before releasing LoadOne.
	select {
	case code := <-disableDone:
		close(mgr.releaseLoad)
		<-enableDone
		t.Fatalf("disable completed (HTTP %d) while enable's LoadOne was still in flight — missing per-integration serialization", code)
	case <-time.After(30 * time.Millisecond):
	}

	close(mgr.releaseLoad)
	require.Equal(t, http.StatusOK, <-enableDone)
	require.Equal(t, http.StatusOK, <-disableDone)

	// Final state must agree across settings.yaml, pluginManager, and FanOutEventBus.
	vs, err := config.LoadSingleFileVersioned(scionDir)
	require.NoError(t, err)
	assert.True(t, vs.Server.Plugins.Broker["telegram"].Disabled, "settings.yaml must reflect final disable")
	assert.False(t, mgr.HasPlugin("broker", "telegram"), "plugin must not remain loaded after serialized disable")
	assert.False(t, fanout.HasSpoke("telegram"), "FanOut spoke must not remain wired after serialized disable")
}

type racingUnloadIntegrationManager struct {
	*mockIntegrationManager
	onUnload       func(name string)
	configProvider plugin.BrokerConfigProvider
	restartHook    plugin.BrokerRestartHook
}

func (r *racingUnloadIntegrationManager) UnloadPlugin(pluginType, name string) error {
	if r.onUnload != nil {
		r.onUnload(name)
	}
	return r.mockIntegrationManager.UnloadPlugin(pluginType, name)
}

func (r *racingUnloadIntegrationManager) SetBrokerConfigProvider(p plugin.BrokerConfigProvider) {
	r.configProvider = p
}

func (r *racingUnloadIntegrationManager) OnBrokerRestart(h plugin.BrokerRestartHook) {
	r.restartHook = h
}

func TestDisableIntegration_SupervisorRespawnRacePrunesSpoke(t *testing.T) {
	tmpHome := t.TempDir()
	t.Setenv("HOME", tmpHome)
	scionDir := filepath.Join(tmpHome, ".scion")
	require.NoError(t, os.MkdirAll(scionDir, 0o700))

	cfgFile := filepath.Join(scionDir, "scion-telegram.yaml")
	require.NoError(t, os.WriteFile(cfgFile, []byte("inbound_mode: polling\n"), 0o600))
	require.NoError(t, config.AddPluginToSettings("telegram", cfgFile))

	fanout := eventbus.NewFanOutEventBus([]eventbus.NamedEventBus{
		{Name: "inprocess", Bus: eventbus.NewInProcessEventBus(slog.Default())},
		{Name: "telegram", Bus: eventbus.NewInProcessEventBus(slog.Default())},
	}, slog.Default())

	base := newMockIntegrationManager()
	base.plugins["telegram"] = map[string]string{"config_file": cfgFile}
	base.brokers = map[string]eventbus.EventBus{
		"telegram": eventbus.NewInProcessEventBus(slog.Default()),
	}
	mgr := &racingUnloadIntegrationManager{
		mockIntegrationManager: base,
		// Simulate a concurrent supervisor restartAttempt adding a new spoke
		// after disable's pre-unload removeBrokerSpoke and before UnloadPlugin
		// acquires m.restartLock and tears down the respawned client.
		onUnload: func(name string) {
			_ = fanout.AddSpoke(eventbus.NamedEventBus{
				Name: name,
				Bus:  eventbus.NewInProcessEventBus(slog.Default()),
			})
		},
	}

	srv, st := testServer(t)
	srv.SetPluginManager(mgr)
	srv.SetMessageBrokerProxy(NewMessageBrokerProxy(fanout, nil, nil, nil, slog.Default()))

	createTestUserWithRole(t, st, tid("sup-race-admin"), "sup-race@example.com", "admin", store.SystemRoleSuperAdmin)
	admin := NewAuthenticatedUser(tid("sup-race-admin"), "sup-race@example.com", "Admin", "admin", "cli")

	req := httptest.NewRequest(http.MethodPost, "/api/v1/admin/integrations/telegram/disable", nil)
	req = req.WithContext(integSessionContext(req.Context(), admin))
	rr := httptest.NewRecorder()
	srv.handleAdminIntegrationByName(rr, req)

	require.Equal(t, http.StatusOK, rr.Code, rr.Body.String())
	assert.False(t, mgr.HasPlugin("broker", "telegram"), "plugin must be unloaded")
	assert.False(t, fanout.HasSpoke("telegram"), "post-unload reconcile must prune spoke added by racing supervisor respawn")

	// Also verify the registered supervisor callbacks refuse to respawn or re-wire
	// while settings.yaml has disabled: true.
	require.NotNil(t, mgr.configProvider)
	_, err := mgr.configProvider(t.Context(), "telegram")
	require.ErrorIs(t, err, errIntegrationDisabled)

	require.NotNil(t, mgr.restartHook)
	require.NoError(t, fanout.AddSpoke(eventbus.NamedEventBus{
		Name: "telegram",
		Bus:  eventbus.NewInProcessEventBus(slog.Default()),
	}))
	require.NoError(t, mgr.restartHook("telegram"))
	assert.False(t, fanout.HasSpoke("telegram"), "supervisor restart hook must not re-wire a disabled integration")
}

func TestInstallIntegration_RejectsDisabledIntegration(t *testing.T) {
	for _, name := range []string{"telegram", "a2a-bridge"} {
		t.Run(name, func(t *testing.T) {
			tmpHome := t.TempDir()
			t.Setenv("HOME", tmpHome)
			scionDir := filepath.Join(tmpHome, ".scion")
			require.NoError(t, os.MkdirAll(scionDir, 0o700))

			cfgFile := filepath.Join(scionDir, "scion-"+name+".yaml")
			require.NoError(t, os.WriteFile(cfgFile, []byte("inbound_mode: polling\n"), 0o600))
			require.NoError(t, config.AddPluginToSettings(name, cfgFile))
			require.NoError(t, config.SetPluginDisabled(name, true))

			mgr := newMockIntegrationManager()
			mgr.brokers = map[string]eventbus.EventBus{
				name: eventbus.NewInProcessEventBus(slog.Default()),
			}
			fanout := eventbus.NewFanOutEventBus([]eventbus.NamedEventBus{
				{Name: "inprocess", Bus: eventbus.NewInProcessEventBus(slog.Default())},
			}, slog.Default())

			srv, st := testServer(t)
			srv.pluginManager = mgr
			srv.SetMessageBrokerProxy(NewMessageBrokerProxy(fanout, nil, nil, nil, slog.Default()))

			createTestUserWithRole(t, st, tid("inst-dis-admin-"+name), "inst-dis-"+name+"@example.com", "admin", store.SystemRoleSuperAdmin)
			admin := NewAuthenticatedUser(tid("inst-dis-admin-"+name), "inst-dis-"+name+"@example.com", "Admin", "admin", "cli")

			req := httptest.NewRequest(http.MethodPost, "/api/v1/admin/integrations/"+name+"/install", nil)
			req = req.WithContext(integSessionContext(req.Context(), admin))
			rr := httptest.NewRecorder()
			srv.handleAdminIntegrationByName(rr, req)

			require.Equal(t, http.StatusBadRequest, rr.Code, rr.Body.String())
			assert.False(t, mgr.HasPlugin("broker", name), "install must not load a disabled integration")
			assert.False(t, fanout.HasSpoke(name), "install must not wire a spoke for a disabled integration")
			assert.Empty(t, mgr.installCalls)
			assert.Empty(t, mgr.loadOneCalls)

			vs, err := config.LoadSingleFileVersioned(scionDir)
			require.NoError(t, err)
			assert.True(t, vs.Server.Plugins.Broker[name].Disabled, "settings.yaml must preserve disabled=true")
		})
	}
}

type hookUpdateIntegrationManager struct {
	*mockIntegrationManager
	onUpdate func(name string)
}

func (h *hookUpdateIntegrationManager) UpdatePlugin(name string, repoPath string) (plugin.UpdateResult, error) {
	if h.onUpdate != nil {
		h.onUpdate(name)
	}
	return h.mockIntegrationManager.UpdatePlugin(name, repoPath)
}

func TestUpdateIntegration_ConcurrentDisableReconcilesDisabled(t *testing.T) {
	tmpHome := t.TempDir()
	t.Setenv("HOME", tmpHome)
	scionDir := filepath.Join(tmpHome, ".scion")
	require.NoError(t, os.MkdirAll(scionDir, 0o700))

	cfgFile := filepath.Join(scionDir, "scion-telegram.yaml")
	require.NoError(t, os.WriteFile(cfgFile, []byte("inbound_mode: polling\n"), 0o600))
	require.NoError(t, config.AddPluginToSettings("telegram", cfgFile))

	fanout := eventbus.NewFanOutEventBus([]eventbus.NamedEventBus{
		{Name: "inprocess", Bus: eventbus.NewInProcessEventBus(slog.Default())},
		{Name: "telegram", Bus: eventbus.NewInProcessEventBus(slog.Default())},
	}, slog.Default())

	base := newMockIntegrationManager()
	base.plugins["telegram"] = map[string]string{"config_file": cfgFile}
	base.brokers = map[string]eventbus.EventBus{
		"telegram": eventbus.NewInProcessEventBus(slog.Default()),
	}
	mgr := &hookUpdateIntegrationManager{
		mockIntegrationManager: base,
		// Simulate an admin disabling the integration while UpdatePlugin's build is in flight.
		onUpdate: func(name string) {
			require.NoError(t, config.SetPluginDisabled(name, true))
		},
	}

	srv, st := testServer(t)
	srv.config.MaintenanceConfig.RepoPath = t.TempDir()
	srv.pluginManager = mgr
	srv.SetMessageBrokerProxy(NewMessageBrokerProxy(fanout, nil, nil, nil, slog.Default()))

	createTestUserWithRole(t, st, tid("upd-dis-admin"), "upd-dis@example.com", "admin", store.SystemRoleSuperAdmin)
	admin := NewAuthenticatedUser(tid("upd-dis-admin"), "upd-dis@example.com", "Admin", "admin", "cli")

	req := httptest.NewRequest(http.MethodPost, "/api/v1/admin/integrations/telegram/update", nil)
	req = req.WithContext(integSessionContext(req.Context(), admin))
	rr := httptest.NewRecorder()
	srv.handleAdminIntegrationByName(rr, req)

	require.Equal(t, http.StatusOK, rr.Code, rr.Body.String())
	assert.False(t, mgr.HasPlugin("broker", "telegram"), "post-update reconcile must unload integration disabled during build")
	assert.False(t, fanout.HasSpoke("telegram"), "post-update reconcile must remove spoke for integration disabled during build")
}

// --- Delete / Unregister integration tests (ptone/scion#12042) ---

func TestDeleteIntegration_ManagedFullCleanup(t *testing.T) {
	tmpHome := t.TempDir()
	t.Setenv("HOME", tmpHome)
	scionDir := filepath.Join(tmpHome, ".scion")
	brokerBinDir := filepath.Join(scionDir, "plugins", "broker")
	require.NoError(t, os.MkdirAll(brokerBinDir, 0o700))

	cfgFile := filepath.Join(scionDir, "scion-telegram.yaml")
	require.NoError(t, os.WriteFile(cfgFile, []byte("inbound_mode: polling\n"), 0o600))
	binFile := filepath.Join(brokerBinDir, "scion-plugin-telegram")
	require.NoError(t, os.WriteFile(binFile, []byte("#!/bin/sh\n"), 0o755))

	require.NoError(t, config.AddPluginToSettings("telegram", "~/.scion/scion-telegram.yaml"))
	require.NoError(t, config.AddPluginToMessageBrokerTypes("telegram"))
	require.NoError(t, config.AddPluginToSettings("discord", "~/.scion/scion-discord.yaml"))
	require.NoError(t, config.AddPluginToMessageBrokerTypes("discord"))

	mgr := newMockIntegrationManager()
	mgr.plugins["telegram"] = map[string]string{"config_file": "~/.scion/scion-telegram.yaml"}
	mgr.brokers = map[string]eventbus.EventBus{
		"telegram": eventbus.NewInProcessEventBus(slog.Default()),
	}

	fanout := eventbus.NewFanOutEventBus([]eventbus.NamedEventBus{
		{Name: "inprocess", Bus: eventbus.NewInProcessEventBus(slog.Default())},
		{Name: "telegram", Bus: eventbus.NewInProcessEventBus(slog.Default())},
	}, slog.Default())
	require.True(t, fanout.HasSpoke("telegram"))

	srv, st := testServer(t)
	srv.pluginManager = mgr
	srv.SetMessageBrokerProxy(NewMessageBrokerProxy(fanout, nil, nil, nil, slog.Default()))

	ctx := context.Background()
	adminID := tid("del-admin")
	createTestUserWithRole(t, st, adminID, "del-admin@example.com", "admin", store.SystemRoleSuperAdmin)
	admin := NewAuthenticatedUser(adminID, "del-admin@example.com", "Admin", "admin", "cli")

	// Seed Hub-scoped secrets for telegram.
	require.NoError(t, srv.SetChatIntegrationSecret(ctx, config.SecretTelegramBotToken, "tok-123", "Telegram bot token", adminID))
	require.NoError(t, srv.SetChatIntegrationSecret(ctx, config.SecretTelegramWebhookKey, "wh-456", "Telegram webhook secret", adminID))
	require.True(t, srv.HasChatIntegrationSecret(ctx, config.SecretTelegramBotToken))

	// Seed deterministic plugin-telegram runtime broker + HMAC secret.
	brokerID := uuid.NewSHA1(pluginBrokerNS, []byte("plugin-broker-telegram")).String()
	require.NoError(t, srv.ensurePluginBroker(ctx, "telegram", brokerID))
	_, err := st.GetRuntimeBroker(ctx, brokerID)
	require.NoError(t, err)

	// DELETE /api/v1/admin/integrations/telegram
	req := httptest.NewRequest(http.MethodDelete, "/api/v1/admin/integrations/telegram", nil)
	req = req.WithContext(integSessionContext(req.Context(), admin))
	rr := httptest.NewRecorder()
	srv.handleAdminIntegrationByName(rr, req)

	require.Equal(t, http.StatusOK, rr.Code, rr.Body.String())
	var body map[string]interface{}
	require.NoError(t, json.Unmarshal(rr.Body.Bytes(), &body))
	assert.Equal(t, "ok", body["status"])
	assert.Equal(t, "telegram", body["name"])
	assert.Equal(t, false, body["self_managed"])
	assert.Equal(t, false, body["forced"])

	// Runtime unloaded and spoke removed.
	assert.False(t, mgr.HasPlugin("broker", "telegram"))
	assert.Equal(t, []string{"telegram"}, mgr.unloadCalls)
	assert.False(t, fanout.HasSpoke("telegram"))

	// Secrets deleted.
	assert.False(t, srv.HasChatIntegrationSecret(ctx, config.SecretTelegramBotToken))
	assert.False(t, srv.HasChatIntegrationSecret(ctx, config.SecretTelegramWebhookKey))

	// Plugin broker row revoked.
	_, err = st.GetRuntimeBroker(ctx, brokerID)
	assert.ErrorIs(t, err, store.ErrNotFound)

	// Hub-managed config file and plugin binary removed.
	_, err = os.Stat(cfgFile)
	assert.True(t, os.IsNotExist(err), "expected config file removed, got %v", err)
	_, err = os.Stat(binFile)
	assert.True(t, os.IsNotExist(err), "expected binary removed, got %v", err)

	// settings.yaml entry and message_broker.types removed while sibling discord preserved.
	vs, err := config.LoadSingleFileVersioned(scionDir)
	require.NoError(t, err)
	_, hasTelegram := vs.Server.Plugins.Broker["telegram"]
	assert.False(t, hasTelegram)
	_, hasDiscord := vs.Server.Plugins.Broker["discord"]
	assert.True(t, hasDiscord)
	assert.NotContains(t, vs.Server.MessageBroker.Types, "telegram")
	assert.Contains(t, vs.Server.MessageBroker.Types, "discord")

	// Mutation audit record emitted.
	audits, _, err := st.ListMutationAudits(ctx, store.MutationAuditFilter{
		MutationType: "integration.delete",
		TargetType:   "integration",
		TargetID:     "telegram",
	})
	require.NoError(t, err)
	require.Len(t, audits, 1)
	assert.Contains(t, audits[0].BeforeSummary, `"force":false`)

	// Second DELETE returns 404.
	req2 := httptest.NewRequest(http.MethodDelete, "/api/v1/admin/integrations/telegram", nil)
	req2 = req2.WithContext(integSessionContext(req2.Context(), admin))
	rr2 := httptest.NewRecorder()
	srv.handleAdminIntegrationByName(rr2, req2)
	assert.Equal(t, http.StatusNotFound, rr2.Code)
}

func TestDeleteIntegration_UnknownNonAdminAndValidation(t *testing.T) {
	tmpHome := t.TempDir()
	t.Setenv("HOME", tmpHome)
	require.NoError(t, os.MkdirAll(filepath.Join(tmpHome, ".scion"), 0o700))

	srv, st := testServer(t)
	mgr := newMockIntegrationManager()
	mgr.plugins["telegram"] = map[string]string{}
	srv.pluginManager = mgr

	ctx := context.Background()
	seedRoleDefinitions(ctx, st)

	adminID := tid("del-val-admin")
	createTestUserWithRole(t, st, adminID, "del-val-admin@example.com", "admin", store.SystemRoleSuperAdmin)
	admin := NewAuthenticatedUser(adminID, "del-val-admin@example.com", "Admin", "admin", "cli")

	memberID := tid("del-val-member")
	require.NoError(t, st.CreateUser(ctx, &store.User{
		ID: memberID, Email: "del-val-member@example.com", DisplayName: "Member", Role: "member", Status: "active",
	}))
	member := NewAuthenticatedUser(memberID, "del-val-member@example.com", "Member", "member", "cli")

	guarded := srv.guarded("/api/v1/admin/integrations/", srv.handleAdminIntegrationByName)

	// Unauthenticated -> 401.
	req := httptest.NewRequest(http.MethodDelete, "/api/v1/admin/integrations/telegram", nil)
	rr := httptest.NewRecorder()
	guarded(rr, req)
	assert.Equal(t, http.StatusUnauthorized, rr.Code)

	// Non-admin -> 403.
	req = httptest.NewRequest(http.MethodDelete, "/api/v1/admin/integrations/telegram", nil)
	req = req.WithContext(integSessionContext(req.Context(), member))
	rr = httptest.NewRecorder()
	guarded(rr, req)
	assert.Equal(t, http.StatusForbidden, rr.Code)
	assert.True(t, mgr.HasPlugin("broker", "telegram"), "non-admin refusal must not remove integration")

	// Unknown integration -> 404.
	req = httptest.NewRequest(http.MethodDelete, "/api/v1/admin/integrations/nonexistent", nil)
	req = req.WithContext(integSessionContext(req.Context(), admin))
	rr = httptest.NewRecorder()
	srv.handleAdminIntegrationByName(rr, req)
	assert.Equal(t, http.StatusNotFound, rr.Code)

	// Reserved "available" path -> 405.
	req = httptest.NewRequest(http.MethodDelete, "/api/v1/admin/integrations/available", nil)
	req = req.WithContext(integSessionContext(req.Context(), admin))
	rr = httptest.NewRecorder()
	srv.handleAdminIntegrationByName(rr, req)
	assert.Equal(t, http.StatusMethodNotAllowed, rr.Code)

	// Invalid force query parameter -> 400.
	req = httptest.NewRequest(http.MethodDelete, "/api/v1/admin/integrations/telegram?force=notabool", nil)
	req = req.WithContext(integSessionContext(req.Context(), admin))
	rr = httptest.NewRecorder()
	srv.handleAdminIntegrationByName(rr, req)
	assert.Equal(t, http.StatusBadRequest, rr.Code)
}

func TestDeleteIntegration_Guard409AndForcePreservesChatState(t *testing.T) {
	tmpHome := t.TempDir()
	t.Setenv("HOME", tmpHome)
	scionDir := filepath.Join(tmpHome, ".scion")
	require.NoError(t, os.MkdirAll(scionDir, 0o700))

	cfgFile := filepath.Join(scionDir, "scion-telegram.yaml")
	require.NoError(t, os.WriteFile(cfgFile, []byte("inbound_mode: polling\n"), 0o600))
	require.NoError(t, config.AddPluginToSettings("telegram", "~/.scion/scion-telegram.yaml"))
	require.NoError(t, config.AddPluginToSettings("slack", "~/.scion/scion-slack.yaml"))

	mgr := newMockIntegrationManager()
	mgr.plugins["telegram"] = map[string]string{"config_file": "~/.scion/scion-telegram.yaml"}
	mgr.plugins["slack"] = map[string]string{"config_file": "~/.scion/scion-slack.yaml"}

	srv, st := testServer(t)
	srv.pluginManager = mgr

	ctx := context.Background()
	adminID := tid("del-force-admin")
	createTestUserWithRole(t, st, adminID, "del-force-admin@example.com", "admin", store.SystemRoleSuperAdmin)
	admin := NewAuthenticatedUser(adminID, "del-force-admin@example.com", "Admin", "admin", "cli")

	projID := uuid.NewString()
	require.NoError(t, st.CreateProject(ctx, &store.Project{ID: projID, Name: "Force Proj", Slug: "force-proj"}))
	siblingProjID := uuid.NewString()
	require.NoError(t, st.CreateProject(ctx, &store.Project{ID: siblingProjID, Name: "Sibling Proj", Slug: "sibling-proj"}))

	// Create 1 active telegram group conversation + 1 message + enabled group chat trigger source,
	// plus 1 archived telegram conversation (should not count as active),
	// plus 1 active sibling-surface (discord) conversation + message + enabled group chat trigger source.
	activeConvID := uuid.NewString()
	require.NoError(t, st.CreateConversation(ctx, &store.Conversation{
		ID:          activeConvID,
		ProjectID:   &projID,
		Kind:        "group",
		Surface:     "telegram",
		ExternalRef: "tg-chat-100",
		DriftState:  "active",
	}))
	err := st.CreateMessage(ctx, &store.Message{
		ID:             uuid.NewString(),
		ProjectID:      projID,
		ConversationID: activeConvID,
		Sender:         "user:" + adminID,
		SenderID:       adminID,
		Recipient:      "group:" + activeConvID,
		RecipientID:    activeConvID,
		Msg:            "keep this history readable",
		Type:           "instruction",
	})
	require.NoError(t, err)
	require.NoError(t, st.UpsertChatTriggerProjectSource(ctx, &store.ChatTriggerProjectSource{
		ProjectID:    projID,
		GroupEnabled: true,
		UpdatedBy:    adminID,
	}))

	archivedAt := time.Now().UTC()
	archivedConvID := uuid.NewString()
	require.NoError(t, st.CreateConversation(ctx, &store.Conversation{
		ID:          archivedConvID,
		ProjectID:   &projID,
		Kind:        "group",
		Surface:     "telegram",
		ExternalRef: "tg-chat-archived",
		DriftState:  "active",
		ArchivedAt:  &archivedAt,
	}))

	siblingConvID := uuid.NewString()
	require.NoError(t, st.CreateConversation(ctx, &store.Conversation{
		ID:          siblingConvID,
		ProjectID:   &siblingProjID,
		Kind:        "group",
		Surface:     "discord",
		ExternalRef: "discord-chan-200",
		DriftState:  "active",
	}))
	require.NoError(t, st.CreateMessage(ctx, &store.Message{
		ID:             uuid.NewString(),
		ProjectID:      siblingProjID,
		ConversationID: siblingConvID,
		Sender:         "user:" + adminID,
		SenderID:       adminID,
		Recipient:      "group:" + siblingConvID,
		RecipientID:    siblingConvID,
		Msg:            "sibling discord history",
		Type:           "instruction",
	}))
	require.NoError(t, st.UpsertChatTriggerProjectSource(ctx, &store.ChatTriggerProjectSource{
		ProjectID:    siblingProjID,
		GroupEnabled: true,
		UpdatedBy:    adminID,
	}))

	// Bound state on telegram and discord must NOT block deleting an unrelated
	// integration (slack) without force.
	slackReq := httptest.NewRequest(http.MethodDelete, "/api/v1/admin/integrations/slack", nil)
	slackReq = slackReq.WithContext(integSessionContext(slackReq.Context(), admin))
	slackRR := httptest.NewRecorder()
	srv.handleAdminIntegrationByName(slackRR, slackReq)
	require.Equal(t, http.StatusOK, slackRR.Code, slackRR.Body.String())

	// Without force -> 409 Conflict describing only telegram's bound state (not discord's).
	req := httptest.NewRequest(http.MethodDelete, "/api/v1/admin/integrations/telegram", nil)
	req = req.WithContext(integSessionContext(req.Context(), admin))
	rr := httptest.NewRecorder()
	srv.handleAdminIntegrationByName(rr, req)

	require.Equal(t, http.StatusConflict, rr.Code, rr.Body.String())
	var errResp ErrorResponse
	require.NoError(t, json.Unmarshal(rr.Body.Bytes(), &errResp))
	assert.Equal(t, ErrCodeConflict, errResp.Error.Code)
	assert.Contains(t, errResp.Error.Message, "force=true")
	assert.Equal(t, float64(1), errResp.Error.Details["active_conversations"])
	assert.Equal(t, float64(1), errResp.Error.Details["trigger_sources"])
	assert.Equal(t, true, errResp.Error.Details["force_required"])
	assert.True(t, mgr.HasPlugin("broker", "telegram"), "409 guard must not unload plugin")

	// With force=true -> 200 OK, integration removed, chat history and chat trigger source preserved.
	req = httptest.NewRequest(http.MethodDelete, "/api/v1/admin/integrations/telegram?force=true", nil)
	req = req.WithContext(integSessionContext(req.Context(), admin))
	rr = httptest.NewRecorder()
	srv.handleAdminIntegrationByName(rr, req)

	require.Equal(t, http.StatusOK, rr.Code, rr.Body.String())
	assert.False(t, mgr.HasPlugin("broker", "telegram"))

	// Bound telegram conversation, message, and chat trigger project source are preserved readable.
	gotConv, err := st.GetConversation(ctx, activeConvID)
	require.NoError(t, err)
	assert.Equal(t, "telegram", gotConv.Surface)
	msgs, err := st.ListMessages(ctx, store.MessageFilter{ConversationID: activeConvID}, store.ListOptions{Limit: 10})
	require.NoError(t, err)
	require.Len(t, msgs.Items, 1)
	assert.Equal(t, "keep this history readable", msgs.Items[0].Msg)
	gotSource, err := st.GetChatTriggerProjectSource(ctx, projID)
	require.NoError(t, err)
	assert.True(t, gotSource.GroupEnabled)

	// Sibling-surface (discord) conversation, message, and chat trigger project source survive untouched.
	gotSiblingConv, err := st.GetConversation(ctx, siblingConvID)
	require.NoError(t, err)
	assert.Equal(t, "discord", gotSiblingConv.Surface)
	siblingMsgs, err := st.ListMessages(ctx, store.MessageFilter{ConversationID: siblingConvID}, store.ListOptions{Limit: 10})
	require.NoError(t, err)
	require.Len(t, siblingMsgs.Items, 1)
	assert.Equal(t, "sibling discord history", siblingMsgs.Items[0].Msg)
	gotSiblingSource, err := st.GetChatTriggerProjectSource(ctx, siblingProjID)
	require.NoError(t, err)
	assert.True(t, gotSiblingSource.GroupEnabled)

	// Audit record notes force=true.
	audits, _, err := st.ListMutationAudits(ctx, store.MutationAuditFilter{
		MutationType: "integration.delete",
		TargetType:   "integration",
		TargetID:     "telegram",
	})
	require.NoError(t, err)
	require.Len(t, audits, 1)
	assert.Contains(t, audits[0].BeforeSummary, `"force":true`)
}

func TestDeleteIntegration_SelfManagedUnregister(t *testing.T) {
	tmpHome := t.TempDir()
	t.Setenv("HOME", tmpHome)
	scionDir := filepath.Join(tmpHome, ".scion")
	require.NoError(t, os.MkdirAll(scionDir, 0o700))

	adminCfgFile := filepath.Join(scionDir, "scion-chat-app-admin.yaml")
	bootstrapCfgFile := filepath.Join(scionDir, "scion-chat-app.yaml")
	require.NoError(t, os.WriteFile(adminCfgFile, []byte("project_id: p1\n"), 0o600))
	require.NoError(t, os.WriteFile(bootstrapCfgFile, []byte("hub_endpoint: http://localhost:8080\n"), 0o600))
	require.NoError(t, config.AddSelfManagedPluginWithBrokerType(config.SelfManagedPluginEntry{
		Name:       "chat-app",
		Address:    "localhost:9090",
		ConfigFile: "~/.scion/scion-chat-app-admin.yaml",
	}))

	mgr := newMockIntegrationManager()
	mgr.plugins["chat-app"] = map[string]string{"config_file": "~/.scion/scion-chat-app-admin.yaml"}
	mgr.selfManaged["chat-app"] = true

	srv, st := testServer(t)
	srv.pluginManager = mgr

	ctx := context.Background()
	adminID := tid("del-sm-admin")
	createTestUserWithRole(t, st, adminID, "del-sm-admin@example.com", "admin", store.SystemRoleSuperAdmin)
	admin := NewAuthenticatedUser(adminID, "del-sm-admin@example.com", "Admin", "admin", "cli")

	require.NoError(t, srv.SetChatIntegrationSecret(ctx, config.SecretGChatSigningKey, "gchat-key", "Google Chat signing key", adminID))
	brokerID := uuid.NewSHA1(pluginBrokerNS, []byte("plugin-broker-chat-app")).String()
	require.NoError(t, srv.ensurePluginBroker(ctx, "chat-app", brokerID))

	req := httptest.NewRequest(http.MethodDelete, "/api/v1/admin/integrations/chat-app", nil)
	req = req.WithContext(integSessionContext(req.Context(), admin))
	rr := httptest.NewRecorder()
	srv.handleAdminIntegrationByName(rr, req)

	require.Equal(t, http.StatusOK, rr.Code, rr.Body.String())
	var body map[string]interface{}
	require.NoError(t, json.Unmarshal(rr.Body.Bytes(), &body))
	assert.Equal(t, true, body["self_managed"])

	// Hub-managed admin config removed, operator bootstrap config preserved.
	_, err := os.Stat(adminCfgFile)
	assert.True(t, os.IsNotExist(err), "expected admin config removed")
	_, err = os.Stat(bootstrapCfgFile)
	assert.NoError(t, err, "operator bootstrap config must be preserved")

	// Secret and broker row revoked.
	assert.False(t, srv.HasChatIntegrationSecret(ctx, config.SecretGChatSigningKey))
	_, err = st.GetRuntimeBroker(ctx, brokerID)
	assert.ErrorIs(t, err, store.ErrNotFound)

	// Audit record uses integration.unregister.
	audits, _, err := st.ListMutationAudits(ctx, store.MutationAuditFilter{
		MutationType: "integration.unregister",
		TargetType:   "integration",
		TargetID:     "chat-app",
	})
	require.NoError(t, err)
	require.Len(t, audits, 1)
}

func TestDeleteIntegration_PartialFailureIsRetrySafe(t *testing.T) {
	tmpHome := t.TempDir()
	t.Setenv("HOME", tmpHome)
	scionDir := filepath.Join(tmpHome, ".scion")
	require.NoError(t, os.MkdirAll(scionDir, 0o700))

	cfgFile := filepath.Join(scionDir, "scion-telegram.yaml")
	require.NoError(t, os.WriteFile(cfgFile, []byte("inbound_mode: polling\n"), 0o600))
	require.NoError(t, config.AddPluginToSettings("telegram", "~/.scion/scion-telegram.yaml"))

	srv, st, hook, fault := testServerWithStoreFault(t, func(inner store.Store, f *storeFaultSwitch) *hubstorefakes.HookStore {
		return &hubstorefakes.HookStore{Store: inner, Fault: f}
	})
	mgr := newMockIntegrationManager()
	mgr.plugins["telegram"] = map[string]string{"config_file": "~/.scion/scion-telegram.yaml"}
	srv.pluginManager = mgr

	ctx := context.Background()
	adminID := tid("del-retry-admin")
	createTestUserWithRole(t, st, adminID, "del-retry-admin@example.com", "admin", store.SystemRoleSuperAdmin)
	admin := NewAuthenticatedUser(adminID, "del-retry-admin@example.com", "Admin", "admin", "cli")

	require.NoError(t, srv.SetChatIntegrationSecret(ctx, config.SecretTelegramBotToken, "tok-retry", "Telegram bot token", adminID))

	// Inject failure on DeleteSecret: DELETE must fail with 500, leave
	// settings.yaml intact so retrying DELETE succeeds.
	hook.OnDeleteSecret = func(_ context.Context, _, _, _ string) error {
		return errors.New("injected secret store failure")
	}
	fault.Arm()

	req := httptest.NewRequest(http.MethodDelete, "/api/v1/admin/integrations/telegram", nil)
	req = req.WithContext(integSessionContext(req.Context(), admin))
	rr := httptest.NewRecorder()
	srv.handleAdminIntegrationByName(rr, req)

	require.Equal(t, http.StatusInternalServerError, rr.Code, rr.Body.String())
	assert.Contains(t, rr.Body.String(), "retrying DELETE")
	assert.NotNil(t, installedPluginSettingsEntry("telegram"), "settings.yaml entry must remain until cleanup finishes")

	// Clear fault and retry DELETE: must succeed and complete cleanup.
	hook.OnDeleteSecret = nil
	req2 := httptest.NewRequest(http.MethodDelete, "/api/v1/admin/integrations/telegram", nil)
	req2 = req2.WithContext(integSessionContext(req2.Context(), admin))
	rr2 := httptest.NewRecorder()
	srv.handleAdminIntegrationByName(rr2, req2)

	require.Equal(t, http.StatusOK, rr2.Code, rr2.Body.String())
	assert.Nil(t, installedPluginSettingsEntry("telegram"))
	assert.False(t, srv.HasChatIntegrationSecret(ctx, config.SecretTelegramBotToken))
	_, err := os.Stat(cfgFile)
	assert.True(t, os.IsNotExist(err))
}
