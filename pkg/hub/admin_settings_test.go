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
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	yamlv3 "gopkg.in/yaml.v3"

	"github.com/GoogleCloudPlatform/scion/pkg/config"
)

// NOTE: Auth gating for handleAdminServerConfig (non-admin and unauthenticated
// rejection) is now enforced by routeGuard via Permission metadata, not by inline
// checks. See TestRouteGuardSettingsConversion in routeguard_settings_test.go.

func TestHandleAdminServerConfig_MethodNotAllowed(t *testing.T) {
	srv := &Server{}

	admin := NewAuthenticatedUser("u1", "admin@example.com", "Admin", "admin", "cli")
	req := httptest.NewRequest(http.MethodDelete, "/api/v1/admin/server-config", nil)
	req = req.WithContext(contextWithIdentity(req.Context(), admin))
	rr := httptest.NewRecorder()
	srv.handleAdminServerConfig(rr, req)

	if rr.Code != http.StatusMethodNotAllowed {
		t.Fatalf("expected 405, got %d", rr.Code)
	}
}

func TestHandleAdminServerConfig_Get(t *testing.T) {
	srv := &Server{}

	admin := NewAuthenticatedUser("u1", "admin@example.com", "Admin", "admin", "cli")
	req := httptest.NewRequest(http.MethodGet, "/api/v1/admin/server-config", nil)
	req = req.WithContext(contextWithIdentity(req.Context(), admin))
	rr := httptest.NewRecorder()
	srv.handleAdminServerConfig(rr, req)

	// Should return 200 with at least schema_version, even if settings.yaml doesn't exist
	if rr.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d: %s", rr.Code, rr.Body.String())
	}

	var body ServerConfigResponse
	if err := json.NewDecoder(rr.Body).Decode(&body); err != nil {
		t.Fatalf("failed to decode response: %v", err)
	}

	if body.SchemaVersion == "" {
		t.Error("expected non-empty schema_version")
	}
}

func TestMaskSensitiveFields(t *testing.T) {
	sc := serverConfigForMaskTest()
	resp := &ServerConfigResponse{
		Server: &sc,
	}

	maskSensitiveFields(resp)

	if resp.Server.Auth.DevToken != "********" {
		t.Errorf("expected masked dev token, got %s", resp.Server.Auth.DevToken)
	}
	if resp.Server.Broker.BrokerToken != "********" {
		t.Errorf("expected masked broker token, got %s", resp.Server.Broker.BrokerToken)
	}
	if resp.Server.Database.URL != "********" {
		t.Errorf("expected masked db URL, got %s", resp.Server.Database.URL)
	}
}

func TestApplySettingsUpdates_PreservesServerKeys(t *testing.T) {
	// Simulate existing settings.yaml with a github_app section
	raw := map[string]interface{}{
		"schema_version": "1",
		"server": map[string]interface{}{
			"mode":      "workstation",
			"log_level": "info",
			"github_app": map[string]interface{}{
				"app_id":           12345,
				"webhooks_enabled": true,
				"installation_url": "https://github.com/apps/my-app",
			},
		},
	}

	// Update request changes log_level but doesn't include github_app
	body := []byte(`{"server":{"log_level":"debug"}}`)
	var req ServerConfigUpdateRequest
	if err := json.Unmarshal(body, &req); err != nil {
		t.Fatal(err)
	}

	applySettingsUpdatesFromBody(raw, &req, body)

	serverMap, ok := raw["server"].(map[string]interface{})
	if !ok {
		t.Fatal("expected server to be a map")
	}

	// github_app should be preserved
	ghApp, ok := serverMap["github_app"]
	if !ok {
		t.Fatal("github_app was lost from server config after update")
	}
	ghAppMap, ok := ghApp.(map[string]interface{})
	if !ok {
		t.Fatalf("expected github_app to be a map, got %T", ghApp)
	}
	if ghAppMap["app_id"] != 12345 {
		t.Errorf("expected app_id 12345, got %v", ghAppMap["app_id"])
	}
	if ghAppMap["webhooks_enabled"] != true {
		t.Errorf("expected webhooks_enabled true, got %v", ghAppMap["webhooks_enabled"])
	}

	// Updated field should be present
	if serverMap["log_level"] != "debug" {
		t.Errorf("expected log_level debug, got %v", serverMap["log_level"])
	}
}

func TestApplySettingsUpdates_AutoExposePortsNilEnabled(t *testing.T) {
	// Following DB mode: {} (or a nil Enabled with no raw body) keeps the
	// stored value; an explicit null clears the field and removes the
	// now-empty auto_expose_ports section.
	raw := map[string]interface{}{
		"schema_version": "1",
		"auto_expose_ports": map[string]interface{}{
			"enabled": true,
		},
	}

	req := &ServerConfigUpdateRequest{
		AutoExposePorts: &config.AutoExposePortsSettings{
			Enabled: nil,
		},
	}

	applySettingsUpdates(raw, req)

	aepMap, ok := raw["auto_expose_ports"].(map[string]interface{})
	if !ok || aepMap["enabled"] != true {
		t.Fatalf("expected auto_expose_ports.enabled=true to be preserved on empty struct, got %#v", raw["auto_expose_ports"])
	}

	body := []byte(`{"auto_expose_ports":{"enabled":null}}`)
	var clearReq ServerConfigUpdateRequest
	if err := json.Unmarshal(body, &clearReq); err != nil {
		t.Fatal(err)
	}
	applySettingsUpdatesFromBody(raw, &clearReq, body)

	if _, ok := raw["auto_expose_ports"]; ok {
		t.Error("expected auto_expose_ports key to be deleted when enabled is explicitly null")
	}
}

func TestApplySettingsUpdates_AutoExposePortsWithEnabled(t *testing.T) {
	// When AutoExposePorts is provided with a non-nil Enabled, the key should
	// be set normally.
	raw := map[string]interface{}{
		"schema_version": "1",
	}

	enabled := true
	req := &ServerConfigUpdateRequest{
		AutoExposePorts: &config.AutoExposePortsSettings{
			Enabled: &enabled,
		},
	}

	applySettingsUpdates(raw, req)

	aep, ok := raw["auto_expose_ports"]
	if !ok {
		t.Fatal("expected auto_expose_ports key to be present")
	}
	aepMap, ok := aep.(map[string]interface{})
	if !ok {
		t.Fatalf("expected auto_expose_ports to be a map, got %T", aep)
	}
	if aepMap["enabled"] != true {
		t.Errorf("expected enabled=true, got %v", aepMap["enabled"])
	}
}

func TestApplySettingsUpdates_AutoExposePortsNilRequest(t *testing.T) {
	// When AutoExposePorts itself is nil in the request, the existing value
	// should be preserved (no change).
	raw := map[string]interface{}{
		"schema_version": "1",
		"auto_expose_ports": map[string]interface{}{
			"enabled": true,
		},
	}

	req := &ServerConfigUpdateRequest{
		AutoExposePorts: nil,
	}

	applySettingsUpdates(raw, req)

	if _, ok := raw["auto_expose_ports"]; !ok {
		t.Error("expected auto_expose_ports to be preserved when request field is nil")
	}
}

// File-mode auto_expose_ports merges field by field like DB mode: {} keeps the
// stored value (and does not create an empty block when none is stored),
// explicit null clears the field and removes the empty section, and a sent
// field updates the section.
func TestApplySettingsUpdates_AutoExposePortsSectionGenericZeroCheck(t *testing.T) {
	raw := map[string]interface{}{
		"schema_version":    "1",
		"auto_expose_ports": map[string]interface{}{"enabled": true},
	}
	emptyBody := []byte(`{"auto_expose_ports":{}}`)
	var emptyReq ServerConfigUpdateRequest
	if err := json.Unmarshal(emptyBody, &emptyReq); err != nil {
		t.Fatal(err)
	}
	applySettingsUpdatesFromBody(raw, &emptyReq, emptyBody)
	if aep, ok := raw["auto_expose_ports"].(map[string]interface{}); !ok || aep["enabled"] != true {
		t.Errorf("expected auto_expose_ports.enabled=true to be kept on {}, got %#v", raw["auto_expose_ports"])
	}

	// Explicit null clears the field and removes the empty section.
	nullBody := []byte(`{"auto_expose_ports":{"enabled":null}}`)
	var nullReq ServerConfigUpdateRequest
	if err := json.Unmarshal(nullBody, &nullReq); err != nil {
		t.Fatal(err)
	}
	applySettingsUpdatesFromBody(raw, &nullReq, nullBody)
	if _, ok := raw["auto_expose_ports"]; ok {
		t.Error("expected auto_expose_ports to be deleted when enabled is explicitly null")
	}

	// Sending {} when no section is stored must not persist an empty block.
	rawEmpty := map[string]interface{}{"schema_version": "1"}
	applySettingsUpdatesFromBody(rawEmpty, &emptyReq, emptyBody)
	if _, ok := rawEmpty["auto_expose_ports"]; ok {
		t.Errorf("expected {} with no stored section not to persist auto_expose_ports, got %#v", rawEmpty["auto_expose_ports"])
	}

	// Any field being set must keep the section.
	enabled := true
	raw2 := map[string]interface{}{"schema_version": "1"}
	applySettingsUpdates(raw2, &ServerConfigUpdateRequest{AutoExposePorts: &config.AutoExposePortsSettings{Enabled: &enabled}})
	if _, ok := raw2["auto_expose_ports"]; !ok {
		t.Error("expected auto_expose_ports to be kept when a field of AutoExposePortsSettings is set")
	}
}

func TestApplySettingsUpdates_QuotasNilEnforceBrokerQuotas(t *testing.T) {
	// Following DB mode: {} (or nil EnforceBrokerQuotas with no raw body) keeps
	// the stored value; explicit null clears the field and removes the empty
	// quotas section.
	raw := map[string]interface{}{
		"schema_version": "1",
		"quotas": map[string]interface{}{
			"enforce_broker_quotas": false,
		},
	}

	req := &ServerConfigUpdateRequest{
		Quotas: &config.QuotaSettings{
			EnforceBrokerQuotas: nil,
		},
	}

	applySettingsUpdates(raw, req)

	qMap, ok := raw["quotas"].(map[string]interface{})
	if !ok || qMap["enforce_broker_quotas"] != false {
		t.Fatalf("expected quotas.enforce_broker_quotas=false to be preserved on empty struct, got %#v", raw["quotas"])
	}

	body := []byte(`{"quotas":{"enforce_broker_quotas":null}}`)
	var clearReq ServerConfigUpdateRequest
	if err := json.Unmarshal(body, &clearReq); err != nil {
		t.Fatal(err)
	}
	applySettingsUpdatesFromBody(raw, &clearReq, body)

	if _, ok := raw["quotas"]; ok {
		t.Error("expected quotas key to be deleted when enforce_broker_quotas is explicitly null")
	}
}

func TestApplySettingsUpdates_QuotasWithEnforceBrokerQuotas(t *testing.T) {
	// When Quotas is provided with a non-nil EnforceBrokerQuotas, the key
	// should be set normally.
	raw := map[string]interface{}{
		"schema_version": "1",
	}

	enforced := false
	req := &ServerConfigUpdateRequest{
		Quotas: &config.QuotaSettings{
			EnforceBrokerQuotas: &enforced,
		},
	}

	applySettingsUpdates(raw, req)

	q, ok := raw["quotas"]
	if !ok {
		t.Fatal("expected quotas key to be present")
	}
	qMap, ok := q.(map[string]interface{})
	if !ok {
		t.Fatalf("expected quotas to be a map, got %T", q)
	}
	if qMap["enforce_broker_quotas"] != false {
		t.Errorf("expected enforce_broker_quotas=false, got %v", qMap["enforce_broker_quotas"])
	}
}

func TestApplySettingsUpdates_QuotasNilRequest(t *testing.T) {
	// When Quotas itself is nil in the request, the existing value should be
	// preserved (no change).
	raw := map[string]interface{}{
		"schema_version": "1",
		"quotas": map[string]interface{}{
			"enforce_broker_quotas": false,
		},
	}

	req := &ServerConfigUpdateRequest{
		Quotas: nil,
	}

	applySettingsUpdates(raw, req)

	if _, ok := raw["quotas"]; !ok {
		t.Error("expected quotas to be preserved when request field is nil")
	}
}

// File-mode quotas merges field by field like DB mode: {} keeps the stored
// value (and does not create an empty block when none is stored), explicit null
// clears the field and removes the empty section, and a sent field updates the
// section.
func TestApplySettingsUpdates_QuotasSectionGenericZeroCheck(t *testing.T) {
	raw := map[string]interface{}{
		"schema_version": "1",
		"quotas":         map[string]interface{}{"enforce_broker_quotas": true},
	}
	emptyBody := []byte(`{"quotas":{}}`)
	var emptyReq ServerConfigUpdateRequest
	if err := json.Unmarshal(emptyBody, &emptyReq); err != nil {
		t.Fatal(err)
	}
	applySettingsUpdatesFromBody(raw, &emptyReq, emptyBody)
	if q, ok := raw["quotas"].(map[string]interface{}); !ok || q["enforce_broker_quotas"] != true {
		t.Errorf("expected quotas.enforce_broker_quotas=true to be kept on {}, got %#v", raw["quotas"])
	}

	// Explicit null clears the field and removes the empty section.
	nullBody := []byte(`{"quotas":{"enforce_broker_quotas":null}}`)
	var nullReq ServerConfigUpdateRequest
	if err := json.Unmarshal(nullBody, &nullReq); err != nil {
		t.Fatal(err)
	}
	applySettingsUpdatesFromBody(raw, &nullReq, nullBody)
	if _, ok := raw["quotas"]; ok {
		t.Error("expected quotas to be deleted when enforce_broker_quotas is explicitly null")
	}

	// Sending {} when no section is stored must not persist an empty block.
	rawEmpty := map[string]interface{}{"schema_version": "1"}
	applySettingsUpdatesFromBody(rawEmpty, &emptyReq, emptyBody)
	if _, ok := rawEmpty["quotas"]; ok {
		t.Errorf("expected {} with no stored section not to persist quotas, got %#v", rawEmpty["quotas"])
	}

	// Any field being set must keep the section.
	enabled := true
	raw2 := map[string]interface{}{"schema_version": "1"}
	applySettingsUpdates(raw2, &ServerConfigUpdateRequest{Quotas: &config.QuotaSettings{EnforceBrokerQuotas: &enabled}})
	if _, ok := raw2["quotas"]; !ok {
		t.Error("expected quotas to be kept when a field of QuotaSettings is set")
	}
}

// TestSingleFieldSettingsStructsGuard fails when AutoExposePortsSettings,
// QuotaSettings, AgentSecretsSettings or BrokerPolicySettings gains a second
// field, so partial-merge tests (sending or clearing one field while keeping
// the other) are added alongside the new field.
func TestSingleFieldSettingsStructsGuard(t *testing.T) {
	for _, tc := range []struct {
		name string
		typ  reflect.Type
	}{
		{"config.AutoExposePortsSettings", reflect.TypeOf(config.AutoExposePortsSettings{})},
		{"config.QuotaSettings", reflect.TypeOf(config.QuotaSettings{})},
		{"config.AgentSecretsSettings", reflect.TypeOf(config.AgentSecretsSettings{})},
		{"config.BrokerPolicySettings", reflect.TypeOf(config.BrokerPolicySettings{})},
	} {
		if n := tc.typ.NumField(); n != 1 {
			t.Errorf("%s has %d fields, want 1: add a partial-merge test case for the new field, then update the expected field count in TestSingleFieldSettingsStructsGuard", tc.name, n)
		}
	}
}

// TestApplySettingsUpdates_AgentSecretsNilUserScopeOnly mirrors
// TestApplySettingsUpdates_QuotasNilEnforceBrokerQuotas: {} (or nil
// UserScopeOnly with no raw body) keeps the stored value, while explicit null
// clears the field and removes the empty agent_secrets section.
func TestApplySettingsUpdates_AgentSecretsNilUserScopeOnly(t *testing.T) {
	raw := map[string]interface{}{
		"schema_version": "1",
		"agent_secrets": map[string]interface{}{
			"user_scope_only": true,
		},
	}

	req := &ServerConfigUpdateRequest{
		AgentSecrets: &config.AgentSecretsSettings{
			UserScopeOnly: nil,
		},
	}

	applySettingsUpdates(raw, req)

	asMap, ok := raw["agent_secrets"].(map[string]interface{})
	if !ok || asMap["user_scope_only"] != true {
		t.Fatalf("expected agent_secrets.user_scope_only=true to be preserved on empty struct, got %#v", raw["agent_secrets"])
	}

	body := []byte(`{"agent_secrets":{"user_scope_only":null}}`)
	var clearReq ServerConfigUpdateRequest
	if err := json.Unmarshal(body, &clearReq); err != nil {
		t.Fatal(err)
	}
	applySettingsUpdatesFromBody(raw, &clearReq, body)

	if _, ok := raw["agent_secrets"]; ok {
		t.Error("expected agent_secrets key to be deleted when user_scope_only is explicitly null")
	}
}

// TestApplySettingsUpdates_AgentSecretsWithUserScopeOnly mirrors
// TestApplySettingsUpdates_QuotasWithEnforceBrokerQuotas.
func TestApplySettingsUpdates_AgentSecretsWithUserScopeOnly(t *testing.T) {
	raw := map[string]interface{}{
		"schema_version": "1",
	}

	on := true
	req := &ServerConfigUpdateRequest{
		AgentSecrets: &config.AgentSecretsSettings{
			UserScopeOnly: &on,
		},
	}

	applySettingsUpdates(raw, req)

	as, ok := raw["agent_secrets"]
	if !ok {
		t.Fatal("expected agent_secrets key to be present")
	}
	asMap, ok := as.(map[string]interface{})
	if !ok {
		t.Fatalf("expected agent_secrets to be a map, got %T", as)
	}
	if asMap["user_scope_only"] != true {
		t.Errorf("expected user_scope_only=true, got %v", asMap["user_scope_only"])
	}
}

// TestApplySettingsUpdates_AgentSecretsNilRequest mirrors
// TestApplySettingsUpdates_QuotasNilRequest.
func TestApplySettingsUpdates_AgentSecretsNilRequest(t *testing.T) {
	raw := map[string]interface{}{
		"schema_version": "1",
		"agent_secrets": map[string]interface{}{
			"user_scope_only": true,
		},
	}

	req := &ServerConfigUpdateRequest{
		AgentSecrets: nil,
	}

	applySettingsUpdates(raw, req)

	if _, ok := raw["agent_secrets"]; !ok {
		t.Error("expected agent_secrets to be preserved when request field is nil")
	}
}

// TestApplySettingsUpdates_AgentSecretsSectionGenericZeroCheck mirrors
// TestApplySettingsUpdates_QuotasSectionGenericZeroCheck: {} keeps the stored
// value (and does not create an empty block when none is stored), explicit null
// clears the field and removes the empty section, and a sent field updates the
// section.
func TestApplySettingsUpdates_AgentSecretsSectionGenericZeroCheck(t *testing.T) {
	raw := map[string]interface{}{
		"schema_version": "1",
		"agent_secrets":  map[string]interface{}{"user_scope_only": true},
	}
	emptyBody := []byte(`{"agent_secrets":{}}`)
	var emptyReq ServerConfigUpdateRequest
	if err := json.Unmarshal(emptyBody, &emptyReq); err != nil {
		t.Fatal(err)
	}
	applySettingsUpdatesFromBody(raw, &emptyReq, emptyBody)
	if as, ok := raw["agent_secrets"].(map[string]interface{}); !ok || as["user_scope_only"] != true {
		t.Errorf("expected agent_secrets.user_scope_only=true to be kept on {}, got %#v", raw["agent_secrets"])
	}

	nullBody := []byte(`{"agent_secrets":{"user_scope_only":null}}`)
	var nullReq ServerConfigUpdateRequest
	if err := json.Unmarshal(nullBody, &nullReq); err != nil {
		t.Fatal(err)
	}
	applySettingsUpdatesFromBody(raw, &nullReq, nullBody)
	if _, ok := raw["agent_secrets"]; ok {
		t.Error("expected agent_secrets to be deleted when user_scope_only is explicitly null")
	}

	rawEmpty := map[string]interface{}{"schema_version": "1"}
	applySettingsUpdatesFromBody(rawEmpty, &emptyReq, emptyBody)
	if _, ok := rawEmpty["agent_secrets"]; ok {
		t.Errorf("expected {} with no stored section not to persist agent_secrets, got %#v", rawEmpty["agent_secrets"])
	}

	on := true
	raw2 := map[string]interface{}{"schema_version": "1"}
	applySettingsUpdates(raw2, &ServerConfigUpdateRequest{AgentSecrets: &config.AgentSecretsSettings{UserScopeOnly: &on}})
	if _, ok := raw2["agent_secrets"]; !ok {
		t.Error("expected agent_secrets to be kept when a field of AgentSecretsSettings is set")
	}
}

// TestApplySettingsUpdates_BrokerPolicyMerge verifies broker_policy follows
// the same file-mode merge rules as the other single-field sections: {} keeps
// the stored value, explicit null clears the field and removes the empty
// section, and {} with no stored section does not persist an empty block.
func TestApplySettingsUpdates_BrokerPolicyMerge(t *testing.T) {
	raw := map[string]interface{}{
		"schema_version": "1",
		"broker_policy":  map[string]interface{}{"admin_managed_only": true},
	}
	emptyBody := []byte(`{"broker_policy":{}}`)
	var emptyReq ServerConfigUpdateRequest
	if err := json.Unmarshal(emptyBody, &emptyReq); err != nil {
		t.Fatal(err)
	}
	applySettingsUpdatesFromBody(raw, &emptyReq, emptyBody)
	if bp, ok := raw["broker_policy"].(map[string]interface{}); !ok || bp["admin_managed_only"] != true {
		t.Errorf("expected broker_policy.admin_managed_only=true to be kept on {}, got %#v", raw["broker_policy"])
	}

	nullBody := []byte(`{"broker_policy":{"admin_managed_only":null}}`)
	var nullReq ServerConfigUpdateRequest
	if err := json.Unmarshal(nullBody, &nullReq); err != nil {
		t.Fatal(err)
	}
	applySettingsUpdatesFromBody(raw, &nullReq, nullBody)
	if _, ok := raw["broker_policy"]; ok {
		t.Error("expected broker_policy to be deleted when admin_managed_only is explicitly null")
	}

	rawEmpty := map[string]interface{}{"schema_version": "1"}
	applySettingsUpdatesFromBody(rawEmpty, &emptyReq, emptyBody)
	if _, ok := rawEmpty["broker_policy"]; ok {
		t.Errorf("expected {} with no stored section not to persist broker_policy, got %#v", rawEmpty["broker_policy"])
	}

	on := true
	raw2 := map[string]interface{}{"schema_version": "1"}
	applySettingsUpdates(raw2, &ServerConfigUpdateRequest{BrokerPolicy: &config.BrokerPolicySettings{AdminManagedOnly: &on}})
	if bp, ok := raw2["broker_policy"].(map[string]interface{}); !ok || bp["admin_managed_only"] != true {
		t.Errorf("expected broker_policy.admin_managed_only=true, got %#v", raw2["broker_policy"])
	}
}

// TestPutServerConfig_FileMode_SingleFieldSectionsMerge verifies end-to-end
// through handleAdminServerConfig (file mode) that all four single-field
// sections match DB mode: {} keeps the current stored value, explicit null
// clears the field (removing the empty section), top-level null leaves the
// stored section untouched, explicit false is stored rather than cleared, and
// {} with no stored section does not persist an empty block.
func TestPutServerConfig_FileMode_SingleFieldSectionsMerge(t *testing.T) {
	sections := []struct {
		section   string
		field     string
		caseSec   string
		caseField string
		seedVal   bool
	}{
		{"auto_expose_ports", "enabled", "Auto_Expose_Ports", "Enabled", true},
		{"quotas", "enforce_broker_quotas", "Quotas", "Enforce_Broker_Quotas", false},
		{"agent_secrets", "user_scope_only", "Agent_Secrets", "User_Scope_Only", true},
		{"broker_policy", "admin_managed_only", "Broker_Policy", "Admin_Managed_Only", true},
	}

	readYAML := func(t *testing.T, path string) map[string]interface{} {
		t.Helper()
		data, err := os.ReadFile(path)
		if err != nil {
			t.Fatalf("read settings.yaml: %v", err)
		}
		var doc map[string]interface{}
		if err := yamlv3.Unmarshal(data, &doc); err != nil {
			t.Fatalf("parse settings.yaml: %v", err)
		}
		return doc
	}

	for _, tc := range sections {
		t.Run(tc.section, func(t *testing.T) {
			seed := "schema_version: \"1\"\n" + tc.section + ":\n  " + tc.field + ": "
			if tc.seedVal {
				seed += "true\n"
			} else {
				seed += "false\n"
			}

			t.Run("empty_object_keeps_stored_value", func(t *testing.T) {
				settingsPath := setTempScionHome(t)
				if err := os.WriteFile(settingsPath, []byte(seed), 0600); err != nil {
					t.Fatal(err)
				}
				rr := httptest.NewRecorder()
				(&Server{}).handleAdminServerConfig(rr, adminRequest(http.MethodPut, "/api/v1/admin/server-config",
					`{"`+tc.section+`":{}}`))
				if rr.Code != http.StatusOK {
					t.Fatalf("expected 200, got %d: %s", rr.Code, rr.Body.String())
				}
				doc := readYAML(t, settingsPath)
				secMap, ok := doc[tc.section].(map[string]interface{})
				if !ok || secMap[tc.field] != tc.seedVal {
					t.Errorf("%s.%s = %#v, want %v (doc=%#v)", tc.section, tc.field, secMap[tc.field], tc.seedVal, doc)
				}
			})

			t.Run("explicit_null_clears_field_and_removes_section", func(t *testing.T) {
				settingsPath := setTempScionHome(t)
				if err := os.WriteFile(settingsPath, []byte(seed), 0600); err != nil {
					t.Fatal(err)
				}
				rr := httptest.NewRecorder()
				(&Server{}).handleAdminServerConfig(rr, adminRequest(http.MethodPut, "/api/v1/admin/server-config",
					`{"`+tc.section+`":{"`+tc.field+`":null}}`))
				if rr.Code != http.StatusOK {
					t.Fatalf("expected 200, got %d: %s", rr.Code, rr.Body.String())
				}
				doc := readYAML(t, settingsPath)
				if _, exists := doc[tc.section]; exists {
					t.Errorf("expected %s section removed after explicit null, got %#v", tc.section, doc[tc.section])
				}
			})

			t.Run("case_variant_explicit_null_clears_field", func(t *testing.T) {
				settingsPath := setTempScionHome(t)
				if err := os.WriteFile(settingsPath, []byte(seed), 0600); err != nil {
					t.Fatal(err)
				}
				rr := httptest.NewRecorder()
				(&Server{}).handleAdminServerConfig(rr, adminRequest(http.MethodPut, "/api/v1/admin/server-config",
					`{"`+tc.caseSec+`":{"`+tc.caseField+`":null}}`))
				if rr.Code != http.StatusOK {
					t.Fatalf("expected 200, got %d: %s", rr.Code, rr.Body.String())
				}
				doc := readYAML(t, settingsPath)
				if _, exists := doc[tc.section]; exists {
					t.Errorf("expected %s section removed after case-variant explicit null, got %#v", tc.section, doc[tc.section])
				}
			})

			t.Run("top_level_null_keeps_stored_section", func(t *testing.T) {
				settingsPath := setTempScionHome(t)
				if err := os.WriteFile(settingsPath, []byte(seed), 0600); err != nil {
					t.Fatal(err)
				}
				rr := httptest.NewRecorder()
				(&Server{}).handleAdminServerConfig(rr, adminRequest(http.MethodPut, "/api/v1/admin/server-config",
					`{"`+tc.section+`":null}`))
				if rr.Code != http.StatusOK {
					t.Fatalf("expected 200, got %d: %s", rr.Code, rr.Body.String())
				}
				doc := readYAML(t, settingsPath)
				secMap, ok := doc[tc.section].(map[string]interface{})
				if !ok || secMap[tc.field] != tc.seedVal {
					t.Errorf("%s.%s = %#v, want %v (doc=%#v)", tc.section, tc.field, secMap[tc.field], tc.seedVal, doc)
				}
			})

			t.Run("explicit_false_is_stored_not_cleared", func(t *testing.T) {
				settingsPath := setTempScionHome(t)
				if err := os.WriteFile(settingsPath, []byte(seed), 0600); err != nil {
					t.Fatal(err)
				}
				rr := httptest.NewRecorder()
				(&Server{}).handleAdminServerConfig(rr, adminRequest(http.MethodPut, "/api/v1/admin/server-config",
					`{"`+tc.section+`":{"`+tc.field+`":false}}`))
				if rr.Code != http.StatusOK {
					t.Fatalf("expected 200, got %d: %s", rr.Code, rr.Body.String())
				}
				doc := readYAML(t, settingsPath)
				secMap, ok := doc[tc.section].(map[string]interface{})
				if !ok || secMap[tc.field] != false {
					t.Errorf("%s.%s = %#v, want false (doc=%#v)", tc.section, tc.field, secMap[tc.field], doc)
				}
			})

			t.Run("empty_object_without_stored_section_writes_no_empty_block", func(t *testing.T) {
				settingsPath := setTempScionHome(t)
				if err := os.WriteFile(settingsPath, []byte("schema_version: \"1\"\n"), 0600); err != nil {
					t.Fatal(err)
				}
				rr := httptest.NewRecorder()
				(&Server{}).handleAdminServerConfig(rr, adminRequest(http.MethodPut, "/api/v1/admin/server-config",
					`{"`+tc.section+`":{}}`))
				if rr.Code != http.StatusOK {
					t.Fatalf("expected 200, got %d: %s", rr.Code, rr.Body.String())
				}
				doc := readYAML(t, settingsPath)
				if _, exists := doc[tc.section]; exists {
					t.Errorf("expected no empty %s block, got %#v", tc.section, doc[tc.section])
				}
			})
		})
	}
}

// TestHandlePutServerConfig_AgentSecretsUserScopeOnly_PersistedAndAppliedWithoutRestart
// mirrors TestHandlePutServerConfig_EnforceBrokerQuotas_PersistedAndAppliedWithoutRestart:
// a file-mode admin PUT writes settings.yaml and applies the new value live,
// with no restart (design ptone/scion#2291 §5.2).
func TestHandlePutServerConfig_AgentSecretsUserScopeOnly_PersistedAndAppliedWithoutRestart(t *testing.T) {
	srv := &Server{}
	if srv.agentSecretsUserScopeOnly() {
		t.Fatal("expected agentSecretsUserScopeOnly()=false before any PUT (permissive default)")
	}

	rr, settingsPath := fileModePutServerConfig(t, srv,
		`{"server":{"hub":{"port":9810}},"agent_secrets":{"user_scope_only":true}}`)
	if rr.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d: %s", rr.Code, rr.Body.String())
	}

	data, err := os.ReadFile(settingsPath)
	if err != nil {
		t.Fatalf("settings.yaml not written: %v", err)
	}
	var raw map[string]interface{}
	if err := yamlv3.Unmarshal(data, &raw); err != nil {
		t.Fatalf("parse settings.yaml: %v", err)
	}
	agentSecrets, _ := raw["agent_secrets"].(map[string]interface{})
	if got, ok := agentSecrets["user_scope_only"].(bool); !ok || got != true {
		t.Errorf("persisted agent_secrets.user_scope_only = %v, want true (settings.yaml: %s)", agentSecrets["user_scope_only"], data)
	}

	// No restart: the in-memory config must already reflect the new value.
	if !srv.agentSecretsUserScopeOnly() {
		t.Error("expected agentSecretsUserScopeOnly()=true immediately after PUT, without a restart")
	}

	// GET must reflect the persisted value too (design §10 test 3: "GET
	// includes agent_secrets").
	getRR := httptest.NewRecorder()
	srv.handleGetServerConfig(getRR)
	if getRR.Code != http.StatusOK {
		t.Fatalf("GET expected 200, got %d: %s", getRR.Code, getRR.Body.String())
	}
	var getResp ServerConfigResponse
	if err := json.NewDecoder(getRR.Body).Decode(&getResp); err != nil {
		t.Fatalf("failed to decode GET response: %v", err)
	}
	if getResp.AgentSecrets == nil || getResp.AgentSecrets.UserScopeOnly == nil || !*getResp.AgentSecrets.UserScopeOnly {
		t.Errorf("GET response AgentSecrets = %+v, want UserScopeOnly=true", getResp.AgentSecrets)
	}
}

// TestHandlePutServerConfig_BrokerPolicyExperimentDisabled verifies that the
// file-mode (non-DB) PUT /api/v1/admin/server-config path returns 412
// experiment_disabled when setting broker_policy.admin_managed_only=true while
// experiment hub.admin_managed_brokers is off, while allowing echoes of an
// already-stored true value and clears (ptone/scion#7829).
func TestHandlePutServerConfig_BrokerPolicyExperimentDisabled(t *testing.T) {
	srv := &Server{}

	// Experiment is off by default: setting admin_managed_only=true returns 412.
	rr, settingsPath := fileModePutServerConfig(t, srv,
		`{"broker_policy":{"admin_managed_only":true}}`)
	if rr.Code != http.StatusPreconditionFailed {
		t.Fatalf("expected 412 experiment_disabled, got %d: %s", rr.Code, rr.Body.String())
	}
	var errEnv struct {
		Error struct {
			Code    string                 `json:"code"`
			Details map[string]interface{} `json:"details"`
		} `json:"error"`
	}
	if err := json.Unmarshal(rr.Body.Bytes(), &errEnv); err != nil {
		t.Fatalf("decode error body: %v (%s)", err, rr.Body.String())
	}
	if errEnv.Error.Code != ErrCodeExperimentDisabled {
		t.Errorf("error code = %q, want %q", errEnv.Error.Code, ErrCodeExperimentDisabled)
	}
	if got := errEnv.Error.Details["experiment"]; got != "hub.admin_managed_brokers" {
		t.Errorf("details.experiment = %v, want %q", got, "hub.admin_managed_brokers")
	}
	if srv.brokerPolicyAdminManagedOnlyConfigured() {
		t.Error("refused PUT must not enable broker_policy.admin_managed_only in memory")
	}
	if data, err := os.ReadFile(settingsPath); err == nil {
		var raw map[string]interface{}
		if yamlv3.Unmarshal(data, &raw) == nil {
			if _, exists := raw["broker_policy"]; exists {
				t.Errorf("refused PUT must not write broker_policy to settings.yaml: %s", data)
			}
		}
	}

	// If settings.yaml already stores admin_managed_only=true, echoing true or
	// clearing it while the experiment is off must succeed (200).
	if err := os.WriteFile(settingsPath, []byte("schema_version: \"1\"\nbroker_policy:\n  admin_managed_only: true\n"), 0644); err != nil {
		t.Fatalf("seed settings.yaml: %v", err)
	}
	echoReq := adminRequest(http.MethodPut, "/api/v1/admin/server-config",
		`{"broker_policy":{"admin_managed_only":true}}`)
	echoRR := httptest.NewRecorder()
	srv.handlePutServerConfig(echoRR, echoReq)
	if echoRR.Code != http.StatusOK {
		t.Fatalf("echo of stored true expected 200, got %d: %s", echoRR.Code, echoRR.Body.String())
	}

	clearReq := adminRequest(http.MethodPut, "/api/v1/admin/server-config",
		`{"broker_policy":{"admin_managed_only":null}}`)
	clearRR := httptest.NewRecorder()
	srv.handlePutServerConfig(clearRR, clearReq)
	if clearRR.Code != http.StatusOK {
		t.Fatalf("clear expected 200, got %d: %s", clearRR.Code, clearRR.Body.String())
	}
	if srv.brokerPolicyAdminManagedOnlyConfigured() {
		t.Error("expected broker_policy.admin_managed_only cleared after null PUT")
	}
}

// TestApplySettingsUpdates_ClearFieldsToBlank is a regression test for
// ptone/scion#860: clearing a field to blank in the admin UI should delete
// the key from settings.yaml, not preserve the old value.
//
// Round-trip: set value → save → clear to blank → save → confirm deleted.
func TestApplySettingsUpdates_ClearFieldsToBlank(t *testing.T) {
	// Step 1: Start with existing settings containing the fields we'll clear.
	raw := map[string]interface{}{
		"schema_version":          "1",
		"default_max_duration":    "2h",
		"default_max_turns":       200,
		"default_max_model_calls": 500,
		"default_model":           "gemini-2.0-flash",
	}

	// Verify they're present. default_thinking_level is not cleared by 0
	// (the PUT handler rejects 0; an explicit null clears it), see
	// TestServerConfigFile_ThinkingLevel.
	for _, key := range []string{
		"default_max_duration", "default_max_turns",
		"default_max_model_calls", "default_model",
	} {
		if _, ok := raw[key]; !ok {
			t.Fatalf("precondition: expected %q to be present", key)
		}
	}

	// Step 2: Send an update with empty/zero values to clear each field.
	emptyStr := ""
	zeroInt := 0
	req := &ServerConfigUpdateRequest{
		DefaultMaxDuration:   &emptyStr,
		DefaultMaxTurns:      &zeroInt,
		DefaultMaxModelCalls: &zeroInt,
		DefaultModel:         &emptyStr,
	}

	applySettingsUpdates(raw, req)

	// Step 3: Verify all fields are deleted from the raw map.
	for _, key := range []string{
		"default_max_duration", "default_max_turns",
		"default_max_model_calls", "default_model",
	} {
		if _, ok := raw[key]; ok {
			t.Errorf("expected %q to be deleted after clearing to blank, but it still exists with value %v", key, raw[key])
		}
	}

	// schema_version should still be present (not affected).
	if _, ok := raw["schema_version"]; !ok {
		t.Error("schema_version should be preserved")
	}
}

// TestApplySettingsUpdates_OmittedFieldsPreserved verifies that when a field
// is NOT included in the update request (nil pointer), the existing value is
// preserved. This is the complement of TestApplySettingsUpdates_ClearFieldsToBlank.
func TestApplySettingsUpdates_OmittedFieldsPreserved(t *testing.T) {
	raw := map[string]interface{}{
		"schema_version":       "1",
		"default_max_duration": "2h",
		"default_max_turns":    200,
		"default_model":        "gemini-2.0-flash",
	}

	// Request with nil pointers — fields are omitted, not cleared.
	req := &ServerConfigUpdateRequest{
		DefaultMaxDuration: nil,
		DefaultMaxTurns:    nil,
		DefaultModel:       nil,
	}

	applySettingsUpdates(raw, req)

	// All fields should be preserved.
	if raw["default_max_duration"] != "2h" {
		t.Errorf("expected default_max_duration to be preserved as '2h', got %v", raw["default_max_duration"])
	}
	if raw["default_max_turns"] != 200 {
		t.Errorf("expected default_max_turns to be preserved as 200, got %v", raw["default_max_turns"])
	}
	if raw["default_model"] != "gemini-2.0-flash" {
		t.Errorf("expected default_model to be preserved as 'gemini-2.0-flash', got %v", raw["default_model"])
	}
}

func serverConfigForMaskTest() config.V1ServerConfig {
	return config.V1ServerConfig{
		Auth: &config.V1AuthConfig{
			DevToken: "secret-token-123",
		},
		Broker: &config.V1BrokerConfig{
			BrokerToken: "broker-secret-456",
		},
		Database: &config.V1DatabaseConfig{
			Driver: "sqlite",
			URL:    "/path/to/db",
		},
	}
}

// Design D6 & ptone/scion#8288: when hub.custom_default_user_role is off,
// file-mode PUT refuses any default_user_role outside member/viewer with
// 412 experiment_disabled and writes nothing.
func TestHandlePutServerConfig_DefaultUserRole_InvalidRejected(t *testing.T) {
	for _, v := range []string{"superuser", "admin", "Viewer"} {
		t.Run(v, func(t *testing.T) {
			srv := &Server{}
			rr, settingsPath := fileModePutServerConfig(t, srv,
				`{"server":{"auth":{"default_user_role":"`+v+`"}}}`)
			if rr.Code != http.StatusPreconditionFailed {
				t.Fatalf("expected 412, got %d: %s", rr.Code, rr.Body.String())
			}
			if !strings.Contains(rr.Body.String(), ErrCodeExperimentDisabled) {
				t.Errorf("412 body should carry %s, got: %s", ErrCodeExperimentDisabled, rr.Body.String())
			}
			if _, err := os.Stat(settingsPath); !os.IsNotExist(err) {
				data, _ := os.ReadFile(settingsPath)
				t.Errorf("nothing should be persisted for a refused value, got settings.yaml: %s", data)
			}
		})
	}
}

// File-mode PUT of a valid default_user_role persists it to settings.yaml and
// applies it live via reloadSettings.
func TestHandlePutServerConfig_DefaultUserRole_ViewerPersistedAndApplied(t *testing.T) {
	srv := &Server{}
	rr, settingsPath := fileModePutServerConfig(t, srv,
		`{"server":{"auth":{"default_user_role":"viewer"}}}`)
	if rr.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d: %s", rr.Code, rr.Body.String())
	}
	data, err := os.ReadFile(settingsPath)
	if err != nil {
		t.Fatalf("settings.yaml not written: %v", err)
	}
	var raw map[string]interface{}
	if err := yamlv3.Unmarshal(data, &raw); err != nil {
		t.Fatalf("parse settings.yaml: %v", err)
	}
	server, _ := raw["server"].(map[string]interface{})
	auth, _ := server["auth"].(map[string]interface{})
	if got, _ := auth["default_user_role"].(string); got != "viewer" {
		t.Errorf("persisted default_user_role = %q, want viewer (settings.yaml: %s)", got, data)
	}
	if got := srv.DefaultUserRole(); got != "viewer" {
		t.Errorf("live DefaultUserRole() = %q after reload, want viewer", got)
	}
}

// Test 8 (design 4.7 P1b): file-mode PUT of quotas.enforce_broker_quotas
// persists it to settings.yaml and applies it live via reloadSettings,
// without a restart.
func TestHandlePutServerConfig_EnforceBrokerQuotas_PersistedAndAppliedWithoutRestart(t *testing.T) {
	srv := &Server{}
	if !srv.brokerQuotasEnforced() {
		t.Fatal("expected brokerQuotasEnforced()=true before any PUT (fail-safe default)")
	}

	// A real settings.yaml always has a "server" key (hub port, etc.) by the
	// time an admin edits Layer-1 settings; include one here so the file-mode
	// reload path (loadServerFromSettingsFile) recognizes the file as
	// versioned settings, exactly like a deployed hub's settings.yaml would.
	rr, settingsPath := fileModePutServerConfig(t, srv,
		`{"server":{"hub":{"port":9810}},"quotas":{"enforce_broker_quotas":false}}`)
	if rr.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d: %s", rr.Code, rr.Body.String())
	}

	data, err := os.ReadFile(settingsPath)
	if err != nil {
		t.Fatalf("settings.yaml not written: %v", err)
	}
	var raw map[string]interface{}
	if err := yamlv3.Unmarshal(data, &raw); err != nil {
		t.Fatalf("parse settings.yaml: %v", err)
	}
	quotas, _ := raw["quotas"].(map[string]interface{})
	if got, ok := quotas["enforce_broker_quotas"].(bool); !ok || got != false {
		t.Errorf("persisted quotas.enforce_broker_quotas = %v, want false (settings.yaml: %s)", quotas["enforce_broker_quotas"], data)
	}

	// No restart: the in-memory config must already reflect the new value.
	if srv.brokerQuotasEnforced() {
		t.Error("expected brokerQuotasEnforced()=false immediately after PUT, without a restart")
	}
}

// ---- default_timezone, file mode ----
//
// Before this fix, a file-mode default_timezone PUT persisted to
// settings.yaml and returned 200, but GlobalConfig had no DefaultTimezone
// field and BuildLayer1SnapshotFromFile never set
// Layer1Snapshot.DefaultTimezone, so hubAgentDefaults().DefaultTimezone (what
// agent create actually reads) stayed "" forever — the control did nothing.
// See TestHTTPAgentDispatcher_TZInjection_HubDefault_FileMode in
// httpdispatcher_test.go for the dispatch-level proof that the fix reaches
// DispatchAgentCreate's ResolvedEnv["TZ"].

// TestHandlePutServerConfig_DefaultTimezone_PersistedAndAppliedWithoutRestart
// mirrors TestHandlePutServerConfig_EnforceBrokerQuotas_PersistedAndAppliedWithoutRestart
// for default_timezone: a file-mode admin PUT writes settings.yaml and
// applies the new value live, with no restart.
func TestHandlePutServerConfig_DefaultTimezone_PersistedAndAppliedWithoutRestart(t *testing.T) {
	srv := &Server{}
	if got := srv.hubAgentDefaults().DefaultTimezone; got != "" {
		t.Fatalf("expected hubAgentDefaults().DefaultTimezone=\"\" before any PUT, got %q", got)
	}

	rr, settingsPath := fileModePutServerConfig(t, srv,
		`{"server":{"hub":{"port":9810}},"default_timezone":"Asia/Tokyo"}`)
	if rr.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d: %s", rr.Code, rr.Body.String())
	}

	data, err := os.ReadFile(settingsPath)
	if err != nil {
		t.Fatalf("settings.yaml not written: %v", err)
	}
	var raw map[string]interface{}
	if err := yamlv3.Unmarshal(data, &raw); err != nil {
		t.Fatalf("parse settings.yaml: %v", err)
	}
	if got, _ := raw["default_timezone"].(string); got != "Asia/Tokyo" {
		t.Errorf("persisted default_timezone = %q, want Asia/Tokyo (settings.yaml: %s)", raw["default_timezone"], data)
	}

	// No restart: the in-memory config must already reflect the new value,
	// through the same accessor agent create reads (hubAgentDefaultsProvider).
	if got := srv.hubAgentDefaults().DefaultTimezone; got != "Asia/Tokyo" {
		t.Errorf("hubAgentDefaults().DefaultTimezone = %q immediately after PUT, want Asia/Tokyo (no restart)", got)
	}
}

// TestHandlePutServerConfig_DefaultTimezone_ClearedPersistsEmpty is the
// round-trip complement: clearing a previously-set file-mode
// default_timezone must remove it from settings.yaml and from
// hubAgentDefaults(), not just leave the old value live. Both PUTs land in
// the same settings.yaml (HOME is set once, directly — not via
// fileModePutServerConfig, which repoints HOME at a fresh temp dir on every
// call).
func TestHandlePutServerConfig_DefaultTimezone_ClearedPersistsEmpty(t *testing.T) {
	tmpHome := t.TempDir()
	t.Setenv("HOME", tmpHome)
	if err := os.MkdirAll(filepath.Join(tmpHome, ".scion"), 0700); err != nil {
		t.Fatal(err)
	}
	settingsPath := filepath.Join(tmpHome, ".scion", "settings.yaml")

	srv := &Server{}
	put := func(body string) *httptest.ResponseRecorder {
		rr := httptest.NewRecorder()
		srv.handleAdminServerConfig(rr, adminRequest(http.MethodPut, "/api/v1/admin/server-config", body))
		return rr
	}

	if rr := put(`{"server":{"hub":{"port":9810}},"default_timezone":"Asia/Tokyo"}`); rr.Code != http.StatusOK {
		t.Fatalf("set: expected 200, got %d: %s", rr.Code, rr.Body.String())
	}
	if got := srv.hubAgentDefaults().DefaultTimezone; got != "Asia/Tokyo" {
		t.Fatalf("precondition: hubAgentDefaults().DefaultTimezone = %q, want Asia/Tokyo", got)
	}

	if rr := put(`{"server":{"hub":{"port":9810}},"default_timezone":""}`); rr.Code != http.StatusOK {
		t.Fatalf("clear: expected 200, got %d: %s", rr.Code, rr.Body.String())
	}

	data, err := os.ReadFile(settingsPath)
	if err != nil {
		t.Fatalf("settings.yaml not written: %v", err)
	}
	var raw map[string]interface{}
	if err := yamlv3.Unmarshal(data, &raw); err != nil {
		t.Fatalf("parse settings.yaml: %v", err)
	}
	if v, ok := raw["default_timezone"]; ok {
		t.Errorf("expected default_timezone to be deleted from settings.yaml after clearing, got %v", v)
	}
	if got := srv.hubAgentDefaults().DefaultTimezone; got != "" {
		t.Errorf("hubAgentDefaults().DefaultTimezone = %q after clearing, want \"\" (no restart)", got)
	}
}

// TestHandlePutServerConfig_DefaultTimezone_InvalidRejected is the file-mode
// complement of the DB-mode validation: handlePutServerConfig must apply
// the same IANA-name check for default_timezone as the DB-mode handler, so
// an invalid name — or one of the tzdata names LoadLocation accepts but
// that do not name a portable zone (Local, localtime, posixrules, Factory)
// — is rejected rather than written to settings.yaml silently.
func TestHandlePutServerConfig_DefaultTimezone_InvalidRejected(t *testing.T) {
	for _, tz := range []string{"Not/A/Timezone", "Local", "localtime", "posixrules", "Factory"} {
		t.Run(tz, func(t *testing.T) {
			srv := &Server{}
			rr, settingsPath := fileModePutServerConfig(t, srv,
				`{"server":{"hub":{"port":9810}},"default_timezone":"`+tz+`"}`)
			if rr.Code != http.StatusUnprocessableEntity {
				t.Fatalf("expected 422, got %d: %s", rr.Code, rr.Body.String())
			}
			if !strings.Contains(rr.Body.String(), "default_timezone") || !strings.Contains(rr.Body.String(), tz) {
				t.Errorf("422 body should name default_timezone and the invalid value %q, got: %s", tz, rr.Body.String())
			}
			if _, err := os.Stat(settingsPath); !os.IsNotExist(err) {
				data, _ := os.ReadFile(settingsPath)
				t.Errorf("nothing should be persisted for an invalid value, got settings.yaml: %s", data)
			}
			if got := srv.hubAgentDefaults().DefaultTimezone; got != "" {
				t.Errorf("hubAgentDefaults().DefaultTimezone = %q after a rejected PUT, want \"\"", got)
			}
		})
	}
}

// TestHandlePutServerConfig_DefaultTimezone_ValidPersisted is the file-mode
// complement of TestPutServerConfigDB_DefaultTimezone_Valid, extended with
// the aliases the picker's alias handling cares about (both spellings of
// Kathmandu/Katmandu are real IANA names, and the server stores whichever
// string the client sent verbatim, with no canonicalization).
func TestHandlePutServerConfig_DefaultTimezone_ValidPersisted(t *testing.T) {
	for _, tz := range []string{"Europe/Berlin", "Asia/Kathmandu", "Asia/Katmandu", "UTC"} {
		t.Run(tz, func(t *testing.T) {
			srv := &Server{}
			rr, settingsPath := fileModePutServerConfig(t, srv,
				`{"server":{"hub":{"port":9810}},"default_timezone":"`+tz+`"}`)
			if rr.Code != http.StatusOK {
				t.Fatalf("expected 200, got %d: %s", rr.Code, rr.Body.String())
			}
			data, err := os.ReadFile(settingsPath)
			if err != nil {
				t.Fatalf("settings.yaml not written: %v", err)
			}
			var raw map[string]interface{}
			if err := yamlv3.Unmarshal(data, &raw); err != nil {
				t.Fatalf("parse settings.yaml: %v", err)
			}
			if got, _ := raw["default_timezone"].(string); got != tz {
				t.Errorf("persisted default_timezone = %q, want %q (settings.yaml: %s)", raw["default_timezone"], tz, data)
			}
			if got := srv.hubAgentDefaults().DefaultTimezone; got != tz {
				t.Errorf("hubAgentDefaults().DefaultTimezone = %q, want %q (no restart)", got, tz)
			}
		})
	}
}

// TestApplySettingsUpdates_ClearTopLevelStrings covers ptone/scion#2535: an
// explicit "" for a top-level string setting must delete the key from
// settings.yaml (not persist an empty string), and a nil pointer must leave
// the stored value unchanged.
func TestApplySettingsUpdates_ClearTopLevelStrings(t *testing.T) {
	keys := []string{
		"active_profile",
		"default_template",
		"default_harness_config",
		"image_registry",
		"workspace_path",
		"default_max_agent_role",
		"default_agent_role",
		"default_runtime_broker",
	}
	newRaw := func() map[string]interface{} {
		raw := map[string]interface{}{"schema_version": "1"}
		for _, k := range keys {
			raw[k] = "old-" + k
		}
		return raw
	}
	empty := func() *string { s := ""; return &s }

	t.Run("empty string deletes", func(t *testing.T) {
		raw := newRaw()
		applySettingsUpdates(raw, &ServerConfigUpdateRequest{
			ActiveProfile:        empty(),
			DefaultTemplate:      empty(),
			DefaultHarnessConfig: empty(),
			ImageRegistry:        empty(),
			WorkspacePath:        empty(),
			DefaultMaxAgentRole:  empty(),
			DefaultAgentRole:     empty(),
			DefaultRuntimeBroker: empty(),
		})
		for _, k := range keys {
			if v, ok := raw[k]; ok {
				t.Errorf("expected %s to be deleted, got %q", k, v)
			}
		}
	})

	t.Run("nil leaves unchanged", func(t *testing.T) {
		raw := newRaw()
		applySettingsUpdates(raw, &ServerConfigUpdateRequest{})
		for _, k := range keys {
			if raw[k] != "old-"+k {
				t.Errorf("expected %s unchanged, got %v", k, raw[k])
			}
		}
	})

	t.Run("non-empty sets", func(t *testing.T) {
		raw := newRaw()
		v := "new"
		applySettingsUpdates(raw, &ServerConfigUpdateRequest{ActiveProfile: &v, WorkspacePath: &v})
		if raw["active_profile"] != "new" || raw["workspace_path"] != "new" {
			t.Errorf("expected values set, got %v / %v", raw["active_profile"], raw["workspace_path"])
		}
	})
}

// TestHandlePutServerConfig_ClearTopLevelStrings_RoundTrip is the
// handler-level complement of TestApplySettingsUpdates_ClearTopLevelStrings
// (ptone/scion#2535): a file-mode PUT that sends "" for each top-level
// string setting must remove those keys from the written settings.yaml,
// while a key the request omits is left as it was.
func TestHandlePutServerConfig_ClearTopLevelStrings_RoundTrip(t *testing.T) {
	keys := []string{
		"active_profile",
		"default_template",
		"default_harness_config",
		"image_registry",
		"workspace_path",
		"default_max_agent_role",
		"default_agent_role",
		"default_runtime_broker",
	}

	tmpHome := t.TempDir()
	t.Setenv("HOME", tmpHome)
	scionDir := filepath.Join(tmpHome, ".scion")
	if err := os.MkdirAll(scionDir, 0700); err != nil {
		t.Fatal(err)
	}
	settingsPath := filepath.Join(scionDir, "settings.yaml")

	seed := map[string]interface{}{
		"schema_version": "1",
		"default_model":  "keep-model",
	}
	for _, k := range keys {
		seed[k] = "old-" + k
	}
	seedData, err := yamlv3.Marshal(seed)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(settingsPath, seedData, 0600); err != nil {
		t.Fatal(err)
	}

	body := map[string]string{}
	for _, k := range keys {
		body[k] = ""
	}
	bodyJSON, err := json.Marshal(body)
	if err != nil {
		t.Fatal(err)
	}

	srv := &Server{}
	rr := httptest.NewRecorder()
	srv.handleAdminServerConfig(rr, adminRequest(http.MethodPut, "/api/v1/admin/server-config", string(bodyJSON)))
	if rr.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d: %s", rr.Code, rr.Body.String())
	}

	data, err := os.ReadFile(settingsPath)
	if err != nil {
		t.Fatalf("settings.yaml not readable: %v", err)
	}
	var raw map[string]interface{}
	if err := yamlv3.Unmarshal(data, &raw); err != nil {
		t.Fatalf("parse settings.yaml: %v", err)
	}
	for _, k := range keys {
		if v, ok := raw[k]; ok {
			t.Errorf("expected %s to be absent from settings.yaml after clearing, got %v", k, v)
		}
	}
	if got, _ := raw["default_model"].(string); got != "keep-model" {
		t.Errorf("default_model was not in the request and should be unchanged, got %v (settings.yaml: %s)", raw["default_model"], data)
	}
}

// File-mode GET does not report default_harness_auth (VersionedSettings has no
// field for it), so file-mode PUT must never delete or overwrite a pre-existing
// default_harness_auth in settings.yaml — even if a client echoes "" for it.
func TestHandlePutServerConfig_FileMode_PreservesDefaultHarnessAuth(t *testing.T) {
	tmpHome := t.TempDir()
	t.Setenv("HOME", tmpHome)
	scionDir := filepath.Join(tmpHome, ".scion")
	if err := os.MkdirAll(scionDir, 0700); err != nil {
		t.Fatal(err)
	}
	settingsPath := filepath.Join(scionDir, "settings.yaml")
	seed := "schema_version: \"1\"\ndefault_harness_auth: vertex-ai\ndefault_model: m0\n"
	if err := os.WriteFile(settingsPath, []byte(seed), 0600); err != nil {
		t.Fatal(err)
	}

	srv := &Server{}
	getRR := httptest.NewRecorder()
	srv.handleAdminServerConfig(getRR, adminRequest(http.MethodGet, "/api/v1/admin/server-config", ""))
	if getRR.Code != http.StatusOK {
		t.Fatalf("GET: expected 200, got %d: %s", getRR.Code, getRR.Body.String())
	}
	var view map[string]any
	if err := json.Unmarshal(getRR.Body.Bytes(), &view); err != nil {
		t.Fatalf("decode GET: %v", err)
	}
	if _, ok := view["default_harness_auth"]; ok {
		t.Fatalf("precondition: file-mode GET unexpectedly returned default_harness_auth=%v", view["default_harness_auth"])
	}

	// An unrelated PUT (even if carrying default_harness_auth: "") must preserve
	// the pre-existing default_harness_auth in settings.yaml.
	putRR := httptest.NewRecorder()
	srv.handleAdminServerConfig(putRR, adminRequest(http.MethodPut, "/api/v1/admin/server-config", `{"default_model":"m1","default_harness_auth":""}`))
	if putRR.Code != http.StatusOK {
		t.Fatalf("PUT: expected 200, got %d: %s", putRR.Code, putRR.Body.String())
	}

	data, err := os.ReadFile(settingsPath)
	if err != nil {
		t.Fatalf("read settings.yaml: %v", err)
	}
	var raw map[string]any
	if err := yamlv3.Unmarshal(data, &raw); err != nil {
		t.Fatalf("parse settings.yaml: %v", err)
	}
	if got, _ := raw["default_harness_auth"].(string); got != "vertex-ai" {
		t.Errorf("default_harness_auth = %q, want %q (settings.yaml: %s)", got, "vertex-ai", data)
	}
	if got, _ := raw["default_model"].(string); got != "m1" {
		t.Errorf("default_model = %q, want %q", got, "m1")
	}
}

// File-mode PUT rejects a shared_dir_size that is not a Kubernetes quantity,
// naming the key, and writes nothing.
func TestHandlePutServerConfig_SharedDirSize_InvalidRejected(t *testing.T) {
	for body, key := range map[string]string{
		`{"runtimes":{"gke":{"type":"kubernetes","shared_dir_size":"1TB"}}}`: "runtimes.gke.shared_dir_size",
		`{"profiles":{"big":{"runtime":"gke","shared_dir_size":"lots"}}}`:    "profiles.big.shared_dir_size",
	} {
		t.Run(key, func(t *testing.T) {
			srv := &Server{}
			rr, settingsPath := fileModePutServerConfig(t, srv, body)
			if rr.Code != http.StatusUnprocessableEntity {
				t.Fatalf("expected 422, got %d: %s", rr.Code, rr.Body.String())
			}
			if !strings.Contains(rr.Body.String(), key) {
				t.Errorf("422 body should name %s, got: %s", key, rr.Body.String())
			}
			if _, err := os.Stat(settingsPath); !os.IsNotExist(err) {
				data, _ := os.ReadFile(settingsPath)
				t.Errorf("nothing should be persisted for an invalid value, got settings.yaml: %s", data)
			}
		})
	}
}

// File-mode PUT accepts a valid shared_dir_size and persists it.
func TestHandlePutServerConfig_SharedDirSize_ValidPersisted(t *testing.T) {
	srv := &Server{}
	rr, settingsPath := fileModePutServerConfig(t, srv,
		`{"runtimes":{"gke":{"type":"kubernetes","shared_dir_size":"1Ti"}}}`)
	if rr.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d: %s", rr.Code, rr.Body.String())
	}
	data, err := os.ReadFile(settingsPath)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(data), "shared_dir_size: 1Ti") {
		t.Errorf("settings.yaml should carry the size, got: %s", data)
	}
}

// File-mode PUT rejects the removed storage overrides on runtime and
// profile entries, naming the key and volumes:, and writes nothing.
func TestHandlePutServerConfig_RemovedStorageOverridesRejected(t *testing.T) {
	for body, key := range map[string]string{
		`{"runtimes":{"k8s":{"type":"kubernetes","shared_dir_storage_backend":"nfs"}}}`:          "runtimes.k8s.shared_dir_storage_backend",
		`{"profiles":{"gke":{"runtime":"k8s","shared_dir_storage_backends":{"cache":"local"}}}}`: "profiles.gke.shared_dir_storage_backends",
		`{"profiles":{"gke":{"runtime":"k8s","home_storage_backend":"nfs"}}}`:                    "profiles.gke.home_storage_backend",
		`{"runtimes":{"k8s":{"type":"kubernetes","home_storage_leaf":"broker"}}}`:                "runtimes.k8s.home_storage_leaf",
	} {
		t.Run(key, func(t *testing.T) {
			srv := &Server{}
			rr, settingsPath := fileModePutServerConfig(t, srv, body)
			if rr.Code != http.StatusUnprocessableEntity {
				t.Fatalf("expected 422, got %d: %s", rr.Code, rr.Body.String())
			}
			if !strings.Contains(rr.Body.String(), key) || !strings.Contains(rr.Body.String(), "volumes:") {
				t.Errorf("422 body should name %s and volumes:, got: %s", key, rr.Body.String())
			}
			if _, err := os.Stat(settingsPath); !os.IsNotExist(err) {
				data, _ := os.ReadFile(settingsPath)
				t.Errorf("nothing should be persisted, got settings.yaml: %s", data)
			}
		})
	}
}

// File-mode PUT rejects an unknown shared_dir_storage_backend, and an nfs
// override with no nfs block in the request or the current settings,
// naming the key and writing nothing.
func TestHandlePutServerConfig_SharedDirStorageBackend_InvalidRejected(t *testing.T) {
	for body, key := range map[string]string{
		`{"profiles":{"gke":{"runtime":"k8s","shared_dir_storage_backend":"ceph"}}}`:    "profiles.gke.shared_dir_storage_backend",
		`{"runtimes":{"k8s":{"type":"kubernetes","shared_dir_storage_backend":"nfs"}}}`: "runtimes.k8s.shared_dir_storage_backend",
	} {
		t.Run(key, func(t *testing.T) {
			srv := &Server{}
			rr, settingsPath := fileModePutServerConfig(t, srv, body)
			if rr.Code != http.StatusUnprocessableEntity {
				t.Fatalf("expected 422, got %d: %s", rr.Code, rr.Body.String())
			}
			if !strings.Contains(rr.Body.String(), key) {
				t.Errorf("422 body should name %s, got: %s", key, rr.Body.String())
			}
			if _, err := os.Stat(settingsPath); !os.IsNotExist(err) {
				data, _ := os.ReadFile(settingsPath)
				t.Errorf("nothing should be persisted for an invalid value, got settings.yaml: %s", data)
			}
		})
	}
}

// sdsWriteFileWithNFSOverride writes a global settings.yaml whose gke
// profile selects nfs, with a complete nfs block, and returns its path.
func sdsWriteFileWithNFSOverride(t *testing.T) string {
	t.Helper()
	tmpHome := t.TempDir()
	t.Setenv("HOME", tmpHome)
	dir := filepath.Join(tmpHome, ".scion")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	settingsPath := filepath.Join(dir, "settings.yaml")
	if err := os.WriteFile(settingsPath, []byte(`schema_version: "1"
runtimes:
  k8s:
    type: kubernetes
profiles:
  gke:
    runtime: k8s
    shared_dir_storage_backend: nfs
server:
  shared_dir_storage:
    backend: local
    nfs:
      mount_root: /srv/nfs
      shares:
        - id: share-1
          pv_name: pv-1
`), 0o600); err != nil {
		t.Fatal(err)
	}
	return settingsPath
}

// A file-mode PUT of server.shared_dir_storage is accepted when the merged
// result is consistent: a new complete nfs block, or a request that also
// drops the stored nfs override.
func TestHandlePutServerConfig_SharedDirStorage_MergedResultAccepted(t *testing.T) {
	for name, body := range map[string]string{
		"new complete nfs block": `{"server":{"shared_dir_storage":{"backend":"local","nfs":{"mount_root":"/mnt/other","shares":[{"id":"share-2","pv_name":"pv-2"}]}}}}`,
		"override dropped too":   `{"server":{"shared_dir_storage":{"backend":"local"}},"profiles":{"gke":{"runtime":"k8s"}}}`,
	} {
		t.Run(name, func(t *testing.T) {
			settingsPath := sdsWriteFileWithNFSOverride(t)
			srv := &Server{}
			rr := httptest.NewRecorder()
			srv.handleAdminServerConfig(rr, adminRequest(http.MethodPut, "/api/v1/admin/server-config", body))
			if rr.Code != http.StatusOK {
				data, _ := os.ReadFile(settingsPath)
				t.Fatalf("expected 200, got %d: %s; settings.yaml: %s", rr.Code, rr.Body.String(), data)
			}
		})
	}
}
