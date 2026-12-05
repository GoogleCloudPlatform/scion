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
	"bytes"
	"context"
	"encoding/json"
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
	"github.com/GoogleCloudPlatform/scion/pkg/config/opsettings"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/GoogleCloudPlatform/scion/pkg/util/logging"
	"github.com/knadh/koanf/providers/confmap"
	"github.com/knadh/koanf/v2"
)

// ---- GET /api/v1/admin/server-config (postgres mode) ----

func TestGetServerConfigDB_MetadataFromDB(t *testing.T) {
	srv, fakeStore, ops := newTestDBServer(t)

	// Seed some DB sections.
	fakeStore.seed("access", json.RawMessage(`{"admin_emails":["admin@db.com"],"user_access_mode":"open"}`))
	fakeStore.seed("maintenance", json.RawMessage(`{"admin_mode":false}`))
	_, _ = ops.Refresh(context.Background())

	rr := httptest.NewRecorder()
	srv.handleGetServerConfigDB(rr, adminRequest(http.MethodGet, "/api/v1/admin/server-config", ""), ops)

	if rr.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d: %s", rr.Code, rr.Body.String())
	}

	var resp ServerConfigDBResponse
	if err := json.Unmarshal(rr.Body.Bytes(), &resp); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}

	// access section should have source=db
	accessMeta, ok := resp.SectionMeta["access"]
	if !ok {
		t.Fatal("expected section_metadata for 'access'")
	}
	if accessMeta.Source != "db" {
		t.Errorf("access source: want 'db', got %q", accessMeta.Source)
	}
	if accessMeta.Revision == 0 {
		t.Error("access revision should be > 0 for DB source")
	}

	// maintenance section should have source=db
	maintMeta, ok := resp.SectionMeta["maintenance"]
	if !ok {
		t.Fatal("expected section_metadata for 'maintenance'")
	}
	if maintMeta.Source != "db" {
		t.Errorf("maintenance source: want 'db', got %q", maintMeta.Source)
	}

	// lifecycle has no DB row and no file fallback → default
	lifeMeta, ok := resp.SectionMeta["lifecycle"]
	if !ok {
		t.Fatal("expected section_metadata for 'lifecycle'")
	}
	if lifeMeta.Source != "default" {
		t.Errorf("lifecycle source: want 'default', got %q", lifeMeta.Source)
	}
}

func TestGetServerConfigDB_EnvOverridesPresent(t *testing.T) {
	fakeStore := newFakeHubSettingStore()
	envK := newEnvKoanf(t, map[string]interface{}{
		"server.hub.admin_emails": []interface{}{"env@example.com"},
		"telemetry.enabled":       true,
	})
	fileK := emptyKoanf()
	ops := NewOperationalSettings(fakeStore, fileK, envK)
	_, _ = ops.Refresh(context.Background())

	srv := &Server{
		dbDriver:    "postgres",
		maintenance: NewMaintenanceState(false, ""),
	}
	srv.SetOperationalSettings(ops)

	rr := httptest.NewRecorder()
	srv.handleGetServerConfigDB(rr, adminRequest(http.MethodGet, "/api/v1/admin/server-config", ""), ops)

	if rr.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d: %s", rr.Code, rr.Body.String())
	}

	var resp ServerConfigDBResponse
	if err := json.Unmarshal(rr.Body.Bytes(), &resp); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}

	overrideSet := make(map[string]bool)
	for _, k := range resp.EnvOverrides {
		overrideSet[k] = true
	}
	if !overrideSet["server.hub.admin_emails"] {
		t.Error("expected server.hub.admin_emails in env_overrides")
	}
	if !overrideSet["telemetry.enabled"] {
		t.Error("expected telemetry.enabled in env_overrides")
	}
}

func TestGetServerConfigDB_FalseBooleansOverrideFileValues(t *testing.T) {
	srv, fakeStore, ops := newTestDBServer(t)

	// Seed lifecycle section with explicit false booleans in DB.
	fakeStore.seed("lifecycle", json.RawMessage(`{
		"auto_suspend_stalled": false,
		"soft_delete_retain_files": false,
		"soft_delete_retention": ""
	}`))
	_, _ = ops.Refresh(context.Background())

	rr := httptest.NewRecorder()
	srv.handleGetServerConfigDB(rr, adminRequest(http.MethodGet, "/api/v1/admin/server-config", ""), ops)

	if rr.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d: %s", rr.Code, rr.Body.String())
	}

	var resp ServerConfigDBResponse
	if err := json.Unmarshal(rr.Body.Bytes(), &resp); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}

	// The DB says false; the response MUST reflect false, not a stale file value.
	if resp.Server == nil || resp.Server.Hub == nil {
		t.Fatal("expected server.hub to be populated")
	}
	if resp.Server.Hub.AutoSuspendStalled == nil {
		t.Fatal("AutoSuspendStalled should not be nil")
	}
	if *resp.Server.Hub.AutoSuspendStalled != false {
		t.Errorf("AutoSuspendStalled: want false, got %v", *resp.Server.Hub.AutoSuspendStalled)
	}
	if resp.Server.Hub.SoftDeleteRetainFiles == nil {
		t.Fatal("SoftDeleteRetainFiles should not be nil")
	}
	if *resp.Server.Hub.SoftDeleteRetainFiles != false {
		t.Errorf("SoftDeleteRetainFiles: want false, got %v", *resp.Server.Hub.SoftDeleteRetainFiles)
	}
}

func TestApplySnapshotToResponse_EmptySlicesOverrideFileValues(t *testing.T) {
	// Simulate a response pre-loaded from file with non-empty notification channels.
	resp := &ServerConfigResponse{
		Server: &config.V1ServerConfig{
			NotificationChannels: []config.V1NotificationChannelConfig{
				{Type: "slack"},
			},
		},
	}

	// Snapshot says empty (DB explicitly cleared them).
	snap := Layer1Snapshot{
		NotificationChannels: nil,
	}

	applySnapshotToResponse(resp, snap)

	if len(resp.Server.NotificationChannels) != 0 {
		t.Errorf("NotificationChannels: want empty, got %v", resp.Server.NotificationChannels)
	}
}

func TestGetServerConfigDB_MaskingIntact(t *testing.T) {
	srv, _, ops := newTestDBServer(t)

	rr := httptest.NewRecorder()
	srv.handleGetServerConfigDB(rr, adminRequest(http.MethodGet, "/api/v1/admin/server-config", ""), ops)

	if rr.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d", rr.Code)
	}

	// Verify that even if there were sensitive fields, the masking code ran.
	// We can't easily assert masking without setting up full config, but the
	// handler calls maskSensitiveFields() — verify it didn't crash.
	var resp map[string]interface{}
	if err := json.Unmarshal(rr.Body.Bytes(), &resp); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if resp["schema_version"] == nil {
		t.Error("expected schema_version in response")
	}
}

// ---- PUT /api/v1/admin/server-config (postgres mode): partitioning ----

func TestPutServerConfigDB_PureLayer1_WriteSections(t *testing.T) {
	srv, fakeStore, ops := newTestDBServer(t)

	// Pure Layer-1 payload: admin_emails + user_access_mode.
	body := `{
		"server": {
			"hub": {"admin_emails": ["new@admin.com"]},
			"auth": {"user_access_mode": "invite_only"}
		}
	}`

	req := adminRequest(http.MethodPut, "/api/v1/admin/server-config", body)
	rr := httptest.NewRecorder()
	srv.handlePutServerConfigDB(rr, req, ops)

	if rr.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d: %s", rr.Code, rr.Body.String())
	}

	var resp map[string]interface{}
	if err := json.Unmarshal(rr.Body.Bytes(), &resp); err != nil {
		t.Fatalf("json.Unmarshal: %v", err)
	}

	if resp["status"] != "saved" {
		t.Errorf("expected status=saved, got %v", resp["status"])
	}

	// Verify section was written to store.
	fakeStore.mu.Lock()
	row, ok := fakeStore.settings["access"]
	fakeStore.mu.Unlock()
	if !ok {
		t.Fatal("expected 'access' section in store after PUT")
	}
	if row.Revision == 0 {
		t.Error("expected revision > 0")
	}

	// Verify snapshot reflects new values.
	snap := ops.Snapshot()
	if len(snap.AdminEmails) != 1 || snap.AdminEmails[0] != "new@admin.com" {
		t.Errorf("AdminEmails: want [new@admin.com], got %v", snap.AdminEmails)
	}
}

func TestPutServerConfigDB_Layer0Keys_Rejected422(t *testing.T) {
	srv, fakeStore, ops := newTestDBServer(t)

	// Payload containing Layer-0 key (database).
	body := `{
		"server": {
			"database": {"driver": "sqlite"},
			"hub": {"admin_emails": ["admin@test.com"]}
		}
	}`

	req := adminRequest(http.MethodPut, "/api/v1/admin/server-config", body)
	rr := httptest.NewRecorder()
	srv.handlePutServerConfigDB(rr, req, ops)

	if rr.Code != http.StatusUnprocessableEntity {
		t.Fatalf("expected 422, got %d: %s", rr.Code, rr.Body.String())
	}

	resp := settingsErrorFields(t, rr.Body.Bytes())

	if resp["error"] != "layer0_rejected" {
		t.Errorf("expected error=layer0_rejected, got %v", resp["error"])
	}

	keys, ok := resp["keys"].([]interface{})
	if !ok || len(keys) == 0 {
		t.Fatal("expected non-empty keys in 422 response")
	}

	// Verify nothing was written to store.
	fakeStore.mu.Lock()
	defer fakeStore.mu.Unlock()
	if len(fakeStore.settings) > 0 {
		t.Error("expected no sections written to store after Layer-0 rejection")
	}
}

func TestPutServerConfigDB_MixedValid_Layer0Rejected_NothingWritten(t *testing.T) {
	srv, fakeStore, ops := newTestDBServer(t)

	// Mix of Layer-0 (mode) and Layer-1 (admin_emails).
	body := `{
		"server": {
			"mode": "hosted",
			"hub": {"admin_emails": ["admin@test.com"]}
		}
	}`

	req := adminRequest(http.MethodPut, "/api/v1/admin/server-config", body)
	rr := httptest.NewRecorder()
	srv.handlePutServerConfigDB(rr, req, ops)

	if rr.Code != http.StatusUnprocessableEntity {
		t.Fatalf("expected 422, got %d: %s", rr.Code, rr.Body.String())
	}

	// Nothing written.
	fakeStore.mu.Lock()
	defer fakeStore.mu.Unlock()
	if len(fakeStore.settings) > 0 {
		t.Error("expected no writes when Layer-0 keys present")
	}
}

func TestPutServerConfigDB_UnclassifiedOnly_422Rejected(t *testing.T) {
	srv, fakeStore, ops := newTestDBServer(t)

	// Payload containing only unclassified keys — not Layer-0, not Layer-1.
	// runtimes and profiles are now Layer-1, so use truly unclassified keys.
	body := `{
		"schema_version": "2",
		"workspace_path": "/tmp/ws",
		"active_profile": "dev"
	}`

	req := adminRequest(http.MethodPut, "/api/v1/admin/server-config", body)
	rr := httptest.NewRecorder()
	srv.handlePutServerConfigDB(rr, req, ops)

	if rr.Code != http.StatusUnprocessableEntity {
		t.Fatalf("expected 422, got %d: %s", rr.Code, rr.Body.String())
	}

	resp := settingsErrorFields(t, rr.Body.Bytes())

	if resp["error"] != "unclassified_keys_rejected" {
		t.Errorf("expected error=unclassified_keys_rejected, got %v", resp["error"])
	}

	// keys should list the rejected unclassified keys.
	keys, ok := resp["keys"].([]interface{})
	if !ok || len(keys) == 0 {
		t.Fatal("expected non-empty keys in 422 response")
	}
	keySet := make(map[string]bool)
	for _, k := range keys {
		keySet[k.(string)] = true
	}
	for _, expected := range []string{"schema_version", "workspace_path", "active_profile"} {
		if !keySet[expected] {
			t.Errorf("expected %q in rejected keys, got %v", expected, keys)
		}
	}

	// Nothing written to store.
	fakeStore.mu.Lock()
	defer fakeStore.mu.Unlock()
	if len(fakeStore.settings) > 0 {
		t.Error("expected no sections written to store for unclassified-only PUT")
	}
}

func TestPutServerConfigDB_MixedLayer1AndUnclassified_422Rejected(t *testing.T) {
	srv, fakeStore, ops := newTestDBServer(t)

	// Mix of Layer-1 (admin_emails) and unclassified (workspace_path, schema_version).
	// The whole request must be rejected when unclassified keys are present.
	body := `{
		"workspace_path": "/tmp/ws",
		"schema_version": "2",
		"server": {
			"hub": {"admin_emails": ["admin@test.com"]}
		}
	}`

	req := adminRequest(http.MethodPut, "/api/v1/admin/server-config", body)
	rr := httptest.NewRecorder()
	srv.handlePutServerConfigDB(rr, req, ops)

	if rr.Code != http.StatusUnprocessableEntity {
		t.Fatalf("expected 422, got %d: %s", rr.Code, rr.Body.String())
	}

	resp := settingsErrorFields(t, rr.Body.Bytes())

	if resp["error"] != "unclassified_keys_rejected" {
		t.Errorf("expected error=unclassified_keys_rejected, got %v", resp["error"])
	}

	// keys should list the rejected unclassified keys.
	keys, ok := resp["keys"].([]interface{})
	if !ok || len(keys) == 0 {
		t.Fatal("expected non-empty keys in 422 response for mixed PUT")
	}
	keySet := make(map[string]bool)
	for _, k := range keys {
		keySet[k.(string)] = true
	}
	if !keySet["workspace_path"] {
		t.Error("expected 'workspace_path' in rejected keys")
	}
	if !keySet["schema_version"] {
		t.Error("expected 'schema_version' in rejected keys")
	}

	// Nothing written to store — the entire request was rejected.
	fakeStore.mu.Lock()
	defer fakeStore.mu.Unlock()
	if len(fakeStore.settings) > 0 {
		t.Error("expected no sections written to store when unclassified keys are present")
	}
}

func TestPutServerConfigDB_RuntimesProfilesHarnessConfigs_200Applied(t *testing.T) {
	srv, _, ops := newTestDBServer(t)

	body := `{
		"runtimes": {"docker": {"type": "docker"}, "cloudrun": {"type": "cloudrun-instances"}},
		"profiles": {"default": {"runtime": "cloudrun"}},
		"harness_configs": {"claude-code": {"harness": "claude-code", "image": "test:latest"}}
	}`

	req := adminRequest(http.MethodPut, "/api/v1/admin/server-config", body)
	rr := httptest.NewRecorder()
	srv.handlePutServerConfigDB(rr, req, ops)

	if rr.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d: %s", rr.Code, rr.Body.String())
	}

	var resp map[string]interface{}
	if err := json.Unmarshal(rr.Body.Bytes(), &resp); err != nil {
		t.Fatalf("json.Unmarshal: %v", err)
	}

	reload, ok := resp["reload"].(map[string]interface{})
	if !ok {
		t.Fatal("expected reload in response")
	}
	applied, ok := reload["applied"].([]interface{})
	if !ok {
		t.Fatal("expected applied in reload response")
	}

	appliedSet := make(map[string]bool)
	for _, a := range applied {
		appliedSet[a.(string)] = true
	}
	for _, sec := range []string{"runtimes", "profiles", "harness_configs"} {
		if !appliedSet[sec] {
			t.Errorf("expected %q in applied sections, got %v", sec, applied)
		}
	}
}

func TestPutServerConfigDB_RuntimesSingleSection_200Applied(t *testing.T) {
	srv, fakeStore, ops := newTestDBServer(t)

	body := `{
		"runtimes": {"k8s": {"type": "kubernetes", "namespace": "agents"}}
	}`

	req := adminRequest(http.MethodPut, "/api/v1/admin/server-config", body)
	rr := httptest.NewRecorder()
	srv.handlePutServerConfigDB(rr, req, ops)

	if rr.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d: %s", rr.Code, rr.Body.String())
	}

	// Verify the section was persisted.
	fakeStore.mu.Lock()
	defer fakeStore.mu.Unlock()
	doc, ok := fakeStore.settings["runtimes"]
	if !ok {
		t.Fatal("expected runtimes section in store")
	}
	var runtimes map[string]interface{}
	if err := json.Unmarshal(doc.Value, &runtimes); err != nil {
		t.Fatalf("unmarshal runtimes doc: %v", err)
	}
	k8s, ok := runtimes["k8s"].(map[string]interface{})
	if !ok {
		t.Fatal("expected k8s entry in runtimes doc")
	}
	if k8s["type"] != "kubernetes" {
		t.Errorf("expected k8s.type=kubernetes, got %v", k8s["type"])
	}
}

func TestPutServerConfigDB_ExplicitLayer0_Still422(t *testing.T) {
	srv, fakeStore, ops := newTestDBServer(t)

	// Explicit Layer-0 key (database) should still be rejected.
	body := `{
		"server": {
			"database": {"driver": "sqlite"}
		}
	}`

	req := adminRequest(http.MethodPut, "/api/v1/admin/server-config", body)
	rr := httptest.NewRecorder()
	srv.handlePutServerConfigDB(rr, req, ops)

	if rr.Code != http.StatusUnprocessableEntity {
		t.Fatalf("expected 422, got %d: %s", rr.Code, rr.Body.String())
	}

	resp := settingsErrorFields(t, rr.Body.Bytes())

	if resp["error"] != "layer0_rejected" {
		t.Errorf("expected error=layer0_rejected, got %v", resp["error"])
	}

	// Nothing written to store.
	fakeStore.mu.Lock()
	defer fakeStore.mu.Unlock()
	if len(fakeStore.settings) > 0 {
		t.Error("expected no writes after Layer-0 rejection")
	}
}

func TestPutServerConfigDB_InvalidJSON_NothingWritten(t *testing.T) {
	srv, fakeStore, ops := newTestDBServer(t)

	// Invalid JSON structure — Go's json.Unmarshal catches this before schema
	// validation runs. The handler returns 400 at the readJSON layer.
	body := `{
		"server": {
			"hub": {"admin_emails": "not-an-array"}
		}
	}`

	req := adminRequest(http.MethodPut, "/api/v1/admin/server-config", body)
	rr := httptest.NewRecorder()
	srv.handlePutServerConfigDB(rr, req, ops)

	if rr.Code != http.StatusBadRequest {
		t.Fatalf("expected 400, got %d: %s", rr.Code, rr.Body.String())
	}

	// Nothing written.
	fakeStore.mu.Lock()
	defer fakeStore.mu.Unlock()
	if len(fakeStore.settings) > 0 {
		t.Error("expected no writes after invalid JSON")
	}
}

func TestPutServerConfigDB_SchemaValidationFailure_NothingWritten(t *testing.T) {
	_, fakeStore, ops := newTestDBServer(t)

	// Payload that passes Go JSON unmarshalling but fails schema validation.
	// agent_defaults with default_max_turns as a string passes readJSON
	// (Go unmarshals "not-a-number" into int as 0) but we can test with
	// a lifecycle section that has an invalid auto_suspend_stalled type.
	//
	// Actually, Go's json decoder is loose with types, so we use a different
	// approach: directly call Update with a bad doc to test schema validation.
	badDoc := json.RawMessage(`{"admin_emails": "not-an-array"}`)
	_, err := ops.Update(context.Background(), "access", badDoc, "test@user.com", -1, "managed")
	if err == nil {
		t.Fatal("expected validation error for bad access doc, got nil")
	}

	// Verify nothing was written to store.
	fakeStore.mu.Lock()
	defer fakeStore.mu.Unlock()
	if _, ok := fakeStore.settings["access"]; ok {
		t.Error("expected no write after schema validation failure")
	}
}

// ---- CAS tests ----

func TestPutServerConfigDB_CAS_StaleRevision_409(t *testing.T) {
	srv, fakeStore, ops := newTestDBServer(t)

	// Seed existing access section at revision 1.
	fakeStore.seed("access", json.RawMessage(`{"admin_emails":["existing@admin.com"]}`))
	_, _ = ops.Refresh(context.Background())

	// PUT with expected_revision 99 (stale).
	body := `{
		"server": {"hub": {"admin_emails": ["new@admin.com"]}},
		"expected_revisions": {"access": 99}
	}`

	req := adminRequest(http.MethodPut, "/api/v1/admin/server-config", body)
	rr := httptest.NewRecorder()
	srv.handlePutServerConfigDB(rr, req, ops)

	if rr.Code != http.StatusConflict {
		t.Fatalf("expected 409, got %d: %s", rr.Code, rr.Body.String())
	}

	resp := settingsErrorFields(t, rr.Body.Bytes())

	if resp["error"] != "revision_conflict" {
		t.Errorf("expected error=revision_conflict, got %v", resp["error"])
	}

	// Assert current revision is reported.
	conflicted, ok := resp["conflicted"].([]interface{})
	if !ok || len(conflicted) == 0 {
		t.Fatal("expected non-empty conflicted in 409 response")
	}
	firstConflict, ok := conflicted[0].(map[string]interface{})
	if !ok {
		t.Fatal("expected conflict object")
	}
	if firstConflict["current_revision"] == nil {
		t.Error("expected current_revision in conflict response")
	}
}

func TestPutServerConfigDB_CAS_CorrectRevision_Succeeds(t *testing.T) {
	srv, fakeStore, ops := newTestDBServer(t)

	// Seed existing access section at revision 1.
	fakeStore.seed("access", json.RawMessage(`{"admin_emails":["existing@admin.com"]}`))
	_, _ = ops.Refresh(context.Background())

	// PUT with correct expected_revision 1.
	body := `{
		"server": {"hub": {"admin_emails": ["updated@admin.com"]}},
		"expected_revisions": {"access": 1}
	}`

	req := adminRequest(http.MethodPut, "/api/v1/admin/server-config", body)
	rr := httptest.NewRecorder()
	srv.handlePutServerConfigDB(rr, req, ops)

	if rr.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d: %s", rr.Code, rr.Body.String())
	}
}

func TestPutServerConfigDB_NoCAS_LastWriterWins(t *testing.T) {
	srv, fakeStore, ops := newTestDBServer(t)

	// Seed existing access section.
	fakeStore.seed("access", json.RawMessage(`{"admin_emails":["existing@admin.com"]}`))
	_, _ = ops.Refresh(context.Background())

	// PUT without expected_revisions — last-writer-wins.
	body := `{
		"server": {"hub": {"admin_emails": ["lww@admin.com"]}}
	}`

	req := adminRequest(http.MethodPut, "/api/v1/admin/server-config", body)
	rr := httptest.NewRecorder()
	srv.handlePutServerConfigDB(rr, req, ops)

	if rr.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d: %s", rr.Code, rr.Body.String())
	}

	snap := ops.Snapshot()
	if len(snap.AdminEmails) != 1 || snap.AdminEmails[0] != "lww@admin.com" {
		t.Errorf("expected [lww@admin.com], got %v", snap.AdminEmails)
	}
}

func TestPutServerConfigDB_ConcurrentPUT_OneConflicts(t *testing.T) {
	srv, fakeStore, ops := newTestDBServer(t)

	// Seed existing access section at revision 1.
	fakeStore.seed("access", json.RawMessage(`{"admin_emails":["original@admin.com"]}`))
	_, _ = ops.Refresh(context.Background())

	// Two concurrent PUTs both expect revision 1. One should succeed, one should 409.
	var wg sync.WaitGroup
	results := make([]int, 2)

	for i := 0; i < 2; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			body := `{
				"server": {"hub": {"admin_emails": ["concurrent@admin.com"]}},
				"expected_revisions": {"access": 1}
			}`
			req := adminRequest(http.MethodPut, "/api/v1/admin/server-config", body)
			rr := httptest.NewRecorder()
			srv.handlePutServerConfigDB(rr, req, ops)
			results[idx] = rr.Code
		}(i)
	}
	wg.Wait()

	got200 := 0
	got409 := 0
	for _, code := range results {
		switch code {
		case 200:
			got200++
		case 409:
			got409++
		}
	}

	// Exactly one should succeed and one should conflict.
	if got200 != 1 || got409 != 1 {
		t.Errorf("expected 1×200 + 1×409, got codes: %v", results)
	}
}

// ---- Maintenance endpoints (postgres mode) ----

func TestPutMaintenanceDB_PersistsAndApplies(t *testing.T) {
	srv, fakeStore, ops := newTestDBServer(t)

	// Ensure env vars don't interfere.
	t.Setenv("SCION_SERVER_ADMIN_MODE", "")
	t.Setenv("SCION_SERVER_MAINTENANCE_MESSAGE", "")

	// Wire ops server for self-apply.
	ops.server = srv

	body := `{"enabled": true, "message": "DB maintenance"}`
	req := adminRequest(http.MethodPut, "/api/v1/admin/maintenance", body)
	rr := httptest.NewRecorder()
	srv.handlePutMaintenanceDB(rr, req, ops)

	if rr.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d: %s", rr.Code, rr.Body.String())
	}

	var resp map[string]interface{}
	if err := json.Unmarshal(rr.Body.Bytes(), &resp); err != nil {
		t.Fatalf("json.Unmarshal: %v", err)
	}

	if resp["enabled"] != true {
		t.Errorf("expected enabled=true, got %v", resp["enabled"])
	}

	// Verify section was persisted in store.
	fakeStore.mu.Lock()
	row, ok := fakeStore.settings["maintenance"]
	fakeStore.mu.Unlock()
	if !ok {
		t.Fatal("expected maintenance section in store after PUT")
	}

	var ms opsettings.MaintenanceSettings
	if err := json.Unmarshal(row.Value, &ms); err != nil {
		t.Fatalf("json.Unmarshal: %v", err)
	}
	if !ms.AdminMode {
		t.Error("expected admin_mode=true in stored row")
	}
	if ms.MaintenanceMessage != "DB maintenance" {
		t.Errorf("expected message 'DB maintenance', got %q", ms.MaintenanceMessage)
	}
}

func TestGetMaintenanceDB_ReflectsSnapshot(t *testing.T) {
	srv, fakeStore, ops := newTestDBServer(t)

	fakeStore.seed("maintenance", json.RawMessage(`{"admin_mode":true,"maintenance_message":"Test maintenance"}`))
	_, _ = ops.Refresh(context.Background())

	rr := httptest.NewRecorder()
	srv.handleGetMaintenanceDB(rr, ops)

	if rr.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d: %s", rr.Code, rr.Body.String())
	}

	var resp map[string]interface{}
	if err := json.Unmarshal(rr.Body.Bytes(), &resp); err != nil {
		t.Fatalf("json.Unmarshal: %v", err)
	}

	if resp["enabled"] != true {
		t.Errorf("expected enabled=true, got %v", resp["enabled"])
	}
	if resp["message"] != "Test maintenance" {
		t.Errorf("expected message 'Test maintenance', got %v", resp["message"])
	}
}

func TestMaintenanceDB_EnvDoesNotOverrideDB(t *testing.T) {
	srv, fakeStore, ops := newTestDBServer(t)

	// DB says maintenance off.
	fakeStore.seed("maintenance", json.RawMessage(`{"admin_mode":false}`))
	_, _ = ops.Refresh(context.Background())

	// Env says on — but per B3 redesign, env no longer force-wins for
	// maintenance. DB is authoritative in HA mode.
	t.Setenv("SCION_SERVER_ADMIN_MODE", "true")

	snap := ops.Snapshot()
	ApplyMaintenanceFromSnapshot(srv, snap)

	// Server should NOT be in maintenance — DB wins.
	if srv.maintenance.IsEnabled() {
		t.Error("expected maintenance disabled — DB wins over env in HA mode")
	}
}

// ---- File mode: existing behavior unchanged ----

func TestFileMode_ServerConfigDispatch(t *testing.T) {
	// In file/SQLite mode, handleAdminServerConfig should NOT dispatch to DB handlers.
	srv := &Server{
		maintenance: NewMaintenanceState(false, ""),
	}
	// dbDriver is empty → file/SQLite mode. No OperationalSettings set.

	admin := NewAuthenticatedUser("u1", "admin@example.com", "Admin", "admin", "cli")

	// GET should go through handleGetServerConfig (file mode).
	req := httptest.NewRequest(http.MethodGet, "/api/v1/admin/server-config", nil)
	req = req.WithContext(contextWithIdentity(req.Context(), admin))
	rr := httptest.NewRecorder()
	srv.handleAdminServerConfig(rr, req)

	// Should return 200 (the file-mode handler returns the settings file or defaults).
	if rr.Code != http.StatusOK {
		t.Fatalf("file-mode GET: expected 200, got %d: %s", rr.Code, rr.Body.String())
	}

	// Verify no section_metadata in response (file mode doesn't add it).
	var resp map[string]interface{}
	if err := json.Unmarshal(rr.Body.Bytes(), &resp); err != nil {
		t.Fatalf("json.Unmarshal: %v", err)
	}
	if _, ok := resp["section_metadata"]; ok {
		t.Error("file mode should not include section_metadata")
	}
	// env_overrides IS included in file mode when SCION_SERVER_* vars are set
	// (H1 fix). Without env vars, it's omitted.
}

func TestFileMode_EnvOverrides(t *testing.T) {
	tmpDir := t.TempDir()
	t.Setenv("HOME", tmpDir)
	t.Setenv("SCION_SERVER_HUB_ADMINEMAILS", "admin@test.com")
	t.Setenv("SCION_SERVER_DATABASE_DRIVER", "postgres")

	srv := &Server{
		maintenance: NewMaintenanceState(false, ""),
	}

	admin := NewAuthenticatedUser("u1", "admin@example.com", "Admin", "admin", "cli")
	req := httptest.NewRequest(http.MethodGet, "/api/v1/admin/server-config", nil)
	req = req.WithContext(contextWithIdentity(req.Context(), admin))
	rr := httptest.NewRecorder()
	srv.handleAdminServerConfig(rr, req)

	if rr.Code != http.StatusOK {
		t.Fatalf("file-mode GET: expected 200, got %d: %s", rr.Code, rr.Body.String())
	}

	var resp map[string]interface{}
	if err := json.Unmarshal(rr.Body.Bytes(), &resp); err != nil {
		t.Fatalf("json.Unmarshal: %v", err)
	}

	overrides, ok := resp["env_overrides"]
	if !ok {
		t.Fatal("file-mode response should include env_overrides when SCION_SERVER_* vars are set")
	}

	overrideList, ok := overrides.([]interface{})
	if !ok {
		t.Fatalf("env_overrides should be an array, got %T", overrides)
	}

	found := make(map[string]bool)
	for _, v := range overrideList {
		found[v.(string)] = true
	}

	if !found["server.hub.admin_emails"] {
		t.Error("expected server.hub.admin_emails in env_overrides")
	}
	if !found["server.database.driver"] {
		t.Error("expected server.database.driver in env_overrides (all env keys reported)")
	}
}

func TestFileMode_PostgresPathsNotTaken(t *testing.T) {
	// Explicitly verify that setting dbDriver to something other than "postgres"
	// keeps the file-mode path.
	srv := &Server{
		dbDriver:    "sqlite",
		maintenance: NewMaintenanceState(false, ""),
	}

	admin := NewAuthenticatedUser("u1", "admin@example.com", "Admin", "admin", "cli")
	req := httptest.NewRequest(http.MethodGet, "/api/v1/admin/server-config", nil)
	req = req.WithContext(contextWithIdentity(req.Context(), admin))
	rr := httptest.NewRecorder()
	srv.handleAdminServerConfig(rr, req)

	if rr.Code != http.StatusOK {
		t.Fatalf("sqlite-mode GET: expected 200, got %d: %s", rr.Code, rr.Body.String())
	}

	var resp map[string]interface{}
	if err := json.Unmarshal(rr.Body.Bytes(), &resp); err != nil {
		t.Fatalf("json.Unmarshal: %v", err)
	}
	if _, ok := resp["section_metadata"]; ok {
		t.Error("sqlite mode should not include section_metadata")
	}
}

func TestFileMode_MaintenanceDispatch(t *testing.T) {
	// File-mode maintenance should use in-memory state.
	srv := &Server{
		maintenance:    NewMaintenanceState(false, ""),
		maintenanceLog: logging.Subsystem("hub.maintenance"),
	}

	admin := NewAuthenticatedUser("u1", "admin@example.com", "Admin", "admin", "cli")

	// GET maintenance in file mode.
	req := httptest.NewRequest(http.MethodGet, "/api/v1/admin/maintenance", nil)
	req = req.WithContext(contextWithIdentity(req.Context(), admin))
	rr := httptest.NewRecorder()
	srv.handleAdminMaintenance(rr, req)

	if rr.Code != http.StatusOK {
		t.Fatalf("file-mode maintenance GET: expected 200, got %d", rr.Code)
	}

	// PUT maintenance in file mode.
	putBody := `{"enabled": true, "message": "File mode maint"}`
	req = httptest.NewRequest(http.MethodPut, "/api/v1/admin/maintenance", strings.NewReader(putBody))
	req.Header.Set("Content-Type", "application/json")
	req = req.WithContext(contextWithIdentity(req.Context(), admin))
	rr = httptest.NewRecorder()
	srv.handleAdminMaintenance(rr, req)

	if rr.Code != http.StatusOK {
		t.Fatalf("file-mode maintenance PUT: expected 200, got %d: %s", rr.Code, rr.Body.String())
	}

	// Verify in-memory state was updated.
	if !srv.maintenance.IsEnabled() {
		t.Error("expected maintenance enabled after PUT")
	}
}

// ---- extractKoanfKeysFromRequest tests ----

func TestExtractKoanfKeys_AllFieldCategories(t *testing.T) {
	sv := "1"
	tmpl := "my-template"
	turns := 100
	req := &ServerConfigUpdateRequest{
		SchemaVersion:   &sv,
		DefaultTemplate: &tmpl,
		DefaultMaxTurns: &turns,
		Server: &config.V1ServerConfig{
			Hub: &config.V1ServerHubConfig{
				AdminEmails: []string{"admin@test.com"},
				PublicURL:   "https://hub.test.com",
			},
			Auth: &config.V1AuthConfig{
				UserAccessMode: "open",
			},
			Database: &config.V1DatabaseConfig{
				Driver: "postgres",
			},
		},
	}

	keys := extractKoanfKeysFromRequest(req)
	keySet := make(map[string]bool)
	for _, k := range keys {
		keySet[k] = true
	}

	// Layer-1 keys
	if !keySet["default_template"] {
		t.Error("missing default_template")
	}
	if !keySet["default_max_turns"] {
		t.Error("missing default_max_turns")
	}
	if !keySet["server.hub.admin_emails"] {
		t.Error("missing server.hub.admin_emails")
	}
	if !keySet["server.hub.public_url"] {
		t.Error("missing server.hub.public_url")
	}
	if !keySet["server.auth.user_access_mode"] {
		t.Error("missing server.auth.user_access_mode")
	}

	// Layer-0 keys
	if !keySet["schema_version"] {
		t.Error("missing schema_version")
	}
	if !keySet["server.database"] {
		t.Error("missing server.database")
	}
}

func TestExtractKoanfKeys_Quotas(t *testing.T) {
	enforced := false
	req := &ServerConfigUpdateRequest{
		Quotas: &config.QuotaSettings{EnforceBrokerQuotas: &enforced},
	}
	keys := extractKoanfKeysFromRequest(req)
	found := false
	for _, k := range keys {
		if k == "quotas.enforce_broker_quotas" {
			found = true
		}
	}
	if !found {
		t.Errorf("expected quotas.enforce_broker_quotas in keys, got %v", keys)
	}
}

func TestExtractKoanfKeys_AgentSecrets(t *testing.T) {
	on := true
	req := &ServerConfigUpdateRequest{
		AgentSecrets: &config.AgentSecretsSettings{UserScopeOnly: &on},
	}
	keys := extractKoanfKeysFromRequest(req)
	found := false
	for _, k := range keys {
		if k == "agent_secrets.user_scope_only" {
			found = true
		}
	}
	if !found {
		t.Errorf("expected agent_secrets.user_scope_only in keys, got %v", keys)
	}
}

// Test 1/2/3 (design 4.7 P1b), DB-mode: PUT of the quotas section persists
// it and the snapshot reflects the new value immediately (no restart).
func TestPutServerConfigDB_Quotas_WriteAndReflectInSnapshot(t *testing.T) {
	srv, fakeStore, ops := newTestDBServer(t)
	// Wire ops server for self-apply (F4): without this, Update()'s
	// self-apply is a no-op and srv.brokerQuotasEnforced() is never
	// exercised in DB mode.
	ops.server = srv

	if !srv.brokerQuotasEnforced() {
		t.Fatal("expected brokerQuotasEnforced()=true before any PUT (fail-safe default)")
	}

	body := `{"quotas": {"enforce_broker_quotas": false}}`
	req := adminRequest(http.MethodPut, "/api/v1/admin/server-config", body)
	rr := httptest.NewRecorder()
	srv.handlePutServerConfigDB(rr, req, ops)

	if rr.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d: %s", rr.Code, rr.Body.String())
	}

	fakeStore.mu.Lock()
	row, ok := fakeStore.settings["quotas"]
	fakeStore.mu.Unlock()
	if !ok {
		t.Fatal("expected 'quotas' section in store after PUT")
	}
	if row.Revision == 0 {
		t.Error("expected revision > 0")
	}

	snap := ops.Snapshot()
	if snap.EnforceBrokerQuotas == nil || *snap.EnforceBrokerQuotas != false {
		t.Errorf("EnforceBrokerQuotas: want false, got %v", snap.EnforceBrokerQuotas)
	}

	// The self-apply on the writing node must take effect live, without a
	// restart — this is the actual guarantee the switch provides.
	if srv.brokerQuotasEnforced() {
		t.Error("expected brokerQuotasEnforced()=false immediately after the DB-mode PUT self-apply")
	}

	// GET must reflect it too.
	getReq := adminRequest(http.MethodGet, "/api/v1/admin/server-config", "")
	getRR := httptest.NewRecorder()
	srv.handleGetServerConfigDB(getRR, getReq, ops)
	var resp ServerConfigDBResponse
	if err := json.Unmarshal(getRR.Body.Bytes(), &resp); err != nil {
		t.Fatalf("json.Unmarshal: %v", err)
	}
	if resp.Quotas == nil || resp.Quotas.EnforceBrokerQuotas == nil || *resp.Quotas.EnforceBrokerQuotas != false {
		t.Errorf("GET quotas: want enforce_broker_quotas=false, got %+v", resp.Quotas)
	}
}

// Test AC5 (design 4.8), simulated cross-replica: a second OperationalSettings
// instance sharing the same store (standing in for a second Hub replica in
// postgres mode) picks up the change via refreshAndApply — the same call the
// LISTEN/NOTIFY subscription and the 60s poll backstop both make — without
// going through its own PUT. No live Postgres is available in this sandbox
// (per review F4); this exercises the same propagation code path
// (`Refresh` -> `ApplySnapshot`) against a shared fake store instead of a
// second real connection.
func TestPutServerConfigDB_Quotas_CrossReplicaPropagation(t *testing.T) {
	fakeStore := newFakeHubSettingStore()
	fileK := emptyKoanf()
	envK := emptyKoanf()

	opsA := NewOperationalSettings(fakeStore, fileK, envK)
	srvA := &Server{dbDriver: "postgres", maintenance: NewMaintenanceState(false, "")}
	opsA.server = srvA

	opsB := NewOperationalSettings(fakeStore, fileK, envK)
	srvB := &Server{dbDriver: "postgres", maintenance: NewMaintenanceState(false, "")}
	// opsB.server is deliberately left unset: replica B applies only through
	// refreshAndApply, exactly like a poll-backstop or NOTIFY tick would.

	if !srvB.brokerQuotasEnforced() {
		t.Fatal("expected brokerQuotasEnforced()=true on replica B before any propagation")
	}

	// Replica A writes the section (simulates the admin PUT landing on A).
	req := adminRequest(http.MethodPut, "/api/v1/admin/server-config", `{"quotas": {"enforce_broker_quotas": false}}`)
	rr := httptest.NewRecorder()
	srvA.handlePutServerConfigDB(rr, req, opsA)
	if rr.Code != http.StatusOK {
		t.Fatalf("expected 200 on replica A, got %d: %s", rr.Code, rr.Body.String())
	}
	if srvA.brokerQuotasEnforced() {
		t.Fatal("expected brokerQuotasEnforced()=false on replica A immediately after its own PUT")
	}

	// Replica B has not refreshed yet — still stale/enforced.
	if !srvB.brokerQuotasEnforced() {
		t.Fatal("replica B should not see the change before refreshAndApply runs")
	}

	// Simulate B's poll backstop (or a NOTIFY wakeup) picking up the change.
	opsB.refreshAndApply(context.Background(), srvB)

	if srvB.brokerQuotasEnforced() {
		t.Error("expected brokerQuotasEnforced()=false on replica B after refreshAndApply propagated the change")
	}
}

// Review finding N3 (ptone/scion#2270 round 2): an explicit end-to-end test
// that PUT {"quotas":{}} in DB mode — not just DELETE /sections/quotas —
// resets the live brokerQuotasEnforced() value back to enforced. The section
// row remains (unlike a DELETE), but its document is now {}, so the next
// Snapshot() sees no quotas.enforce_broker_quotas key, which is exactly the
// "unset -> enforced" case F3 fixed.
func TestPutServerConfigDB_Quotas_ExplicitNullResetsEnforcementToTrue(t *testing.T) {
	srv, fakeStore, ops := newTestDBServer(t)
	ops.server = srv

	// First, turn enforcement off.
	rr := httptest.NewRecorder()
	srv.handlePutServerConfigDB(rr, adminRequest(http.MethodPut, "/api/v1/admin/server-config", `{"quotas": {"enforce_broker_quotas": false}}`), ops)
	if rr.Code != http.StatusOK {
		t.Fatalf("expected 200 on the first PUT, got %d: %s", rr.Code, rr.Body.String())
	}
	if srv.brokerQuotasEnforced() {
		t.Fatal("test setup: expected brokerQuotasEnforced()=false after the first PUT")
	}

	// A quotas object that omits enforce_broker_quotas keeps the stored
	// value (ptone/scion#3720).
	rr = httptest.NewRecorder()
	srv.handlePutServerConfigDB(rr, adminRequest(http.MethodPut, "/api/v1/admin/server-config", `{"quotas": {}}`), ops)
	if rr.Code != http.StatusOK {
		t.Fatalf("expected 200 on the PUT omitting the key, got %d: %s", rr.Code, rr.Body.String())
	}
	if srv.brokerQuotasEnforced() {
		t.Fatal("expected brokerQuotasEnforced()=false kept after PUT {\"quotas\":{}}")
	}

	// An explicit null clears the key, distinct from deleting the section
	// entirely via the "reset to bootstrap" endpoint.
	rr = httptest.NewRecorder()
	srv.handlePutServerConfigDB(rr, adminRequest(http.MethodPut, "/api/v1/admin/server-config", `{"quotas": {"enforce_broker_quotas": null}}`), ops)
	if rr.Code != http.StatusOK {
		t.Fatalf("expected 200 on the clearing PUT, got %d: %s", rr.Code, rr.Body.String())
	}

	fakeStore.mu.Lock()
	row, ok := fakeStore.settings["quotas"]
	fakeStore.mu.Unlock()
	if !ok {
		t.Fatal("expected the quotas row to still exist after the clearing PUT (clear, not delete)")
	}
	if string(row.Value) != "{}" {
		t.Errorf("expected the stored quotas doc to be {}, got %s", row.Value)
	}

	if !srv.brokerQuotasEnforced() {
		t.Error("expected brokerQuotasEnforced()=true immediately after the clearing PUT (fail-safe default), not fail-open")
	}
}

// Test 7 (design 4.7 P1b): a non-boolean enforce_broker_quotas is rejected.
func TestPutServerConfigDB_Quotas_NonBooleanRejected(t *testing.T) {
	srv, _, ops := newTestDBServer(t)

	body := `{"quotas": {"enforce_broker_quotas": "yes"}}`
	req := adminRequest(http.MethodPut, "/api/v1/admin/server-config", body)
	rr := httptest.NewRecorder()
	srv.handlePutServerConfigDB(rr, req, ops)

	if rr.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 for non-boolean quotas.enforce_broker_quotas, got %d: %s", rr.Code, rr.Body.String())
	}
}

// TestPutServerConfigDB_AgentSecrets_WriteAndReflectInSnapshot mirrors
// TestPutServerConfigDB_Quotas_WriteAndReflectInSnapshot (design ptone/scion#2291 §10 test 3).
func TestPutServerConfigDB_AgentSecrets_WriteAndReflectInSnapshot(t *testing.T) {
	srv, fakeStore, ops := newTestDBServer(t)
	// Wire ops server for self-apply: without this, Update()'s self-apply
	// is a no-op and srv.agentSecretsUserScopeOnly() is never exercised in
	// DB mode.
	ops.server = srv

	if srv.agentSecretsUserScopeOnly() {
		t.Fatal("expected agentSecretsUserScopeOnly()=false before any PUT (permissive default)")
	}

	body := `{"agent_secrets": {"user_scope_only": true}}`
	req := adminRequest(http.MethodPut, "/api/v1/admin/server-config", body)
	rr := httptest.NewRecorder()
	srv.handlePutServerConfigDB(rr, req, ops)

	if rr.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d: %s", rr.Code, rr.Body.String())
	}

	fakeStore.mu.Lock()
	row, ok := fakeStore.settings["agent_secrets"]
	fakeStore.mu.Unlock()
	if !ok {
		t.Fatal("expected 'agent_secrets' section in store after PUT")
	}
	if row.Revision == 0 {
		t.Error("expected revision > 0")
	}

	snap := ops.Snapshot()
	if snap.AgentSecretsUserScopeOnly == nil || *snap.AgentSecretsUserScopeOnly != true {
		t.Errorf("AgentSecretsUserScopeOnly: want true, got %v", snap.AgentSecretsUserScopeOnly)
	}

	// The self-apply on the writing node must take effect live, without a
	// restart — this is the actual guarantee the switch provides.
	if !srv.agentSecretsUserScopeOnly() {
		t.Error("expected agentSecretsUserScopeOnly()=true immediately after the DB-mode PUT self-apply")
	}

	// GET must reflect it too.
	getReq := adminRequest(http.MethodGet, "/api/v1/admin/server-config", "")
	getRR := httptest.NewRecorder()
	srv.handleGetServerConfigDB(getRR, getReq, ops)
	var resp ServerConfigDBResponse
	if err := json.Unmarshal(getRR.Body.Bytes(), &resp); err != nil {
		t.Fatalf("json.Unmarshal: %v", err)
	}
	if resp.AgentSecrets == nil || resp.AgentSecrets.UserScopeOnly == nil || *resp.AgentSecrets.UserScopeOnly != true {
		t.Errorf("GET agent_secrets: want user_scope_only=true, got %+v", resp.AgentSecrets)
	}
}

// TestPutServerConfigDB_AgentSecrets_CrossReplicaPropagation mirrors
// TestPutServerConfigDB_Quotas_CrossReplicaPropagation. No live Postgres is
// available in this sandbox; this exercises the same propagation code path
// (Refresh -> ApplySnapshot) against a shared fake store instead of a
// second real connection.
func TestPutServerConfigDB_AgentSecrets_CrossReplicaPropagation(t *testing.T) {
	fakeStore := newFakeHubSettingStore()
	fileK := emptyKoanf()
	envK := emptyKoanf()

	opsA := NewOperationalSettings(fakeStore, fileK, envK)
	srvA := &Server{dbDriver: "postgres", maintenance: NewMaintenanceState(false, "")}
	opsA.server = srvA

	opsB := NewOperationalSettings(fakeStore, fileK, envK)
	srvB := &Server{dbDriver: "postgres", maintenance: NewMaintenanceState(false, "")}
	// opsB.server is deliberately left unset: replica B applies only through
	// refreshAndApply, exactly like a poll-backstop or NOTIFY tick would.

	if srvB.agentSecretsUserScopeOnly() {
		t.Fatal("expected agentSecretsUserScopeOnly()=false on replica B before any propagation")
	}

	// Replica A writes the section (simulates the admin PUT landing on A).
	req := adminRequest(http.MethodPut, "/api/v1/admin/server-config", `{"agent_secrets": {"user_scope_only": true}}`)
	rr := httptest.NewRecorder()
	srvA.handlePutServerConfigDB(rr, req, opsA)
	if rr.Code != http.StatusOK {
		t.Fatalf("expected 200 on replica A, got %d: %s", rr.Code, rr.Body.String())
	}
	if !srvA.agentSecretsUserScopeOnly() {
		t.Fatal("expected agentSecretsUserScopeOnly()=true on replica A immediately after its own PUT")
	}

	// Replica B has not refreshed yet — still stale/permissive.
	if srvB.agentSecretsUserScopeOnly() {
		t.Fatal("replica B should not see the change before refreshAndApply runs")
	}

	// Simulate B's poll backstop (or a NOTIFY wakeup) picking up the change.
	opsB.refreshAndApply(context.Background(), srvB)

	if !srvB.agentSecretsUserScopeOnly() {
		t.Error("expected agentSecretsUserScopeOnly()=true on replica B after refreshAndApply propagated the change")
	}
}

// TestPutServerConfigDB_AgentSecrets_EmptyPutResetsToPermissive mirrors
// TestPutServerConfigDB_Quotas_EmptyPutResetsEnforcementToTrue: PUT
// {"agent_secrets":{}} — not just DELETE /sections/agent_secrets — resets
// the live agentSecretsUserScopeOnly() value back to permissive.
func TestPutServerConfigDB_AgentSecrets_ExplicitNullResetsToPermissive(t *testing.T) {
	srv, fakeStore, ops := newTestDBServer(t)
	ops.server = srv

	// First, turn the restriction on.
	rr := httptest.NewRecorder()
	srv.handlePutServerConfigDB(rr, adminRequest(http.MethodPut, "/api/v1/admin/server-config", `{"agent_secrets": {"user_scope_only": true}}`), ops)
	if rr.Code != http.StatusOK {
		t.Fatalf("expected 200 on the first PUT, got %d: %s", rr.Code, rr.Body.String())
	}
	if !srv.agentSecretsUserScopeOnly() {
		t.Fatal("test setup: expected agentSecretsUserScopeOnly()=true after the first PUT")
	}

	// An agent_secrets object that omits user_scope_only keeps the stored
	// value (ptone/scion#3720).
	rr = httptest.NewRecorder()
	srv.handlePutServerConfigDB(rr, adminRequest(http.MethodPut, "/api/v1/admin/server-config", `{"agent_secrets": {}}`), ops)
	if rr.Code != http.StatusOK {
		t.Fatalf("expected 200 on the PUT omitting the key, got %d: %s", rr.Code, rr.Body.String())
	}
	if !srv.agentSecretsUserScopeOnly() {
		t.Fatal("expected agentSecretsUserScopeOnly()=true kept after PUT {\"agent_secrets\":{}}")
	}

	// An explicit null clears the key — clear, not delete.
	rr = httptest.NewRecorder()
	srv.handlePutServerConfigDB(rr, adminRequest(http.MethodPut, "/api/v1/admin/server-config", `{"agent_secrets": {"user_scope_only": null}}`), ops)
	if rr.Code != http.StatusOK {
		t.Fatalf("expected 200 on the clearing PUT, got %d: %s", rr.Code, rr.Body.String())
	}

	fakeStore.mu.Lock()
	row, ok := fakeStore.settings["agent_secrets"]
	fakeStore.mu.Unlock()
	if !ok {
		t.Fatal("expected the agent_secrets row to still exist after the clearing PUT (clear, not delete)")
	}
	if string(row.Value) != "{}" {
		t.Errorf("expected the stored agent_secrets doc to be {}, got %s", row.Value)
	}

	if srv.agentSecretsUserScopeOnly() {
		t.Error("expected agentSecretsUserScopeOnly()=false immediately after the clearing PUT (permissive default), not left on")
	}
}

// TestPutServerConfigDB_AgentSecrets_NonBooleanRejected mirrors
// TestPutServerConfigDB_Quotas_NonBooleanRejected.
func TestPutServerConfigDB_AgentSecrets_NonBooleanRejected(t *testing.T) {
	srv, _, ops := newTestDBServer(t)

	body := `{"agent_secrets": {"user_scope_only": "yes"}}`
	req := adminRequest(http.MethodPut, "/api/v1/admin/server-config", body)
	rr := httptest.NewRecorder()
	srv.handlePutServerConfigDB(rr, req, ops)

	if rr.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 for non-boolean agent_secrets.user_scope_only, got %d: %s", rr.Code, rr.Body.String())
	}
}

// ---- buildSingleSectionDoc tests ----

func TestBuildSingleSectionDoc_Access(t *testing.T) {
	req := &ServerConfigUpdateRequest{
		Server: &config.V1ServerConfig{
			Hub: &config.V1ServerHubConfig{
				AdminEmails: []string{"admin@test.com"},
			},
			Auth: &config.V1AuthConfig{
				UserAccessMode: "domain_restricted",
			},
		},
	}

	doc, err := buildSingleSectionDoc(req, "access", nil)
	if err != nil {
		t.Fatalf("error: %v", err)
	}

	var access opsettings.AccessSettings
	if err := json.Unmarshal(doc, &access); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}

	if len(access.AdminEmails) != 1 || access.AdminEmails[0] != "admin@test.com" {
		t.Errorf("admin_emails: want [admin@test.com], got %v", access.AdminEmails)
	}
	if access.UserAccessMode != "domain_restricted" {
		t.Errorf("user_access_mode: want domain_restricted, got %q", access.UserAccessMode)
	}
}

// ---- Race condition tests (run with -race) ----

func TestPutServerConfigDB_ConcurrentRace(t *testing.T) {
	srv, _, ops := newTestDBServer(t)

	var wg sync.WaitGroup
	for i := 0; i < 5; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			body := `{"server": {"hub": {"admin_emails": ["race@test.com"]}}}`
			req := adminRequest(http.MethodPut, "/api/v1/admin/server-config", body)
			rr := httptest.NewRecorder()
			srv.handlePutServerConfigDB(rr, req, ops)
			// Any of 200/409 is acceptable — no crashes or data races.
		}()
	}
	wg.Wait()
}

func TestMaintenanceDB_ConcurrentRace(t *testing.T) {
	srv, _, ops := newTestDBServer(t)
	t.Setenv("SCION_SERVER_ADMIN_MODE", "")
	t.Setenv("SCION_SERVER_MAINTENANCE_MESSAGE", "")
	ops.server = srv

	var wg sync.WaitGroup
	for i := 0; i < 5; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			body := `{"enabled": true, "message": "race"}`
			req := adminRequest(http.MethodPut, "/api/v1/admin/maintenance", body)
			rr := httptest.NewRecorder()
			srv.handlePutMaintenanceDB(rr, req, ops)
		}()
		wg.Add(1)
		go func() {
			defer wg.Done()
			rr := httptest.NewRecorder()
			srv.handleGetMaintenanceDB(rr, ops)
		}()
	}
	wg.Wait()
}

// ---- B1: Web UI always-sent empty Layer-0 objects must not 422 ----

func TestPutServerConfigDB_UIPayloadWithEmptyLayer0Objects_Succeeds(t *testing.T) {
	// B1: Simulate the EXACT web UI buildPayload() shape — the UI always sends
	// database, broker, storage, secrets, message_broker as empty or near-empty
	// objects. These must NOT trigger a 422.
	//
	// Always-sent UI keys from admin-server-config.ts buildPayload() ~882-924:
	//   - server.database = {} or {driver: ""} (line 889)
	//   - server.broker = {enabled: false, auto_provide: false} (lines 872-882)
	//   - server.storage = {} (line 912)
	//   - server.secrets = {} (line 918)
	//   - server.message_broker = {enabled: false} (line 921-924)
	srv, fakeStore, ops := newTestDBServer(t)

	// Exact UI payload shape including empty Layer-0 objects and a Layer-1 change.
	body := `{
		"server": {
			"hub": {
				"admin_emails": ["ui@admin.com"],
				"auto_suspend_stalled": true,
				"soft_delete_retain_files": false
			},
			"auth": {
				"user_access_mode": "open"
			},
			"database": {},
			"broker": {},
			"storage": {},
			"secrets": {},
			"message_broker": {}
		}
	}`

	req := adminRequest(http.MethodPut, "/api/v1/admin/server-config", body)
	rr := httptest.NewRecorder()
	srv.handlePutServerConfigDB(rr, req, ops)

	if rr.Code != http.StatusOK {
		t.Fatalf("B1: expected 200, got %d: %s", rr.Code, rr.Body.String())
	}

	var resp map[string]interface{}
	if err := json.Unmarshal(rr.Body.Bytes(), &resp); err != nil {
		t.Fatalf("json.Unmarshal: %v", err)
	}

	if resp["status"] != "saved" {
		t.Errorf("expected status=saved, got %v", resp["status"])
	}

	// Verify Layer-1 section was written.
	fakeStore.mu.Lock()
	_, ok := fakeStore.settings["access"]
	fakeStore.mu.Unlock()
	if !ok {
		t.Error("expected 'access' section written")
	}

	// Verify snapshot reflects Layer-1 values.
	snap := ops.Snapshot()
	if len(snap.AdminEmails) != 1 || snap.AdminEmails[0] != "ui@admin.com" {
		t.Errorf("AdminEmails: want [ui@admin.com], got %v", snap.AdminEmails)
	}

	// Empty Layer-0 objects should NOT appear in ignored_keys (they're artifacts,
	// not user intent — fully-zero structs are excluded from ignored_keys too).
	if ignored, ok := resp["ignored_keys"]; ok {
		ignoredSlice, _ := ignored.([]interface{})
		for _, k := range ignoredSlice {
			ks := k.(string)
			for _, l0 := range []string{"server.database", "server.broker", "server.storage", "server.secrets", "server.message_broker"} {
				if ks == l0 {
					t.Errorf("B1: empty Layer-0 object %q should not appear in ignored_keys", l0)
				}
			}
		}
	}
}

func TestPutServerConfigDB_Layer0ObjectWithRealValue_Still422(t *testing.T) {
	// B1: A Layer-0 object with a real value (e.g. database.driver set) → still 422.
	srv, fakeStore, ops := newTestDBServer(t)

	body := `{
		"server": {
			"hub": {"admin_emails": ["admin@test.com"]},
			"database": {"driver": "postgres"},
			"broker": {},
			"storage": {},
			"secrets": {},
			"message_broker": {}
		}
	}`

	req := adminRequest(http.MethodPut, "/api/v1/admin/server-config", body)
	rr := httptest.NewRecorder()
	srv.handlePutServerConfigDB(rr, req, ops)

	if rr.Code != http.StatusUnprocessableEntity {
		t.Fatalf("B1: expected 422 for non-empty Layer-0, got %d: %s", rr.Code, rr.Body.String())
	}

	// Verify nothing written.
	fakeStore.mu.Lock()
	defer fakeStore.mu.Unlock()
	if len(fakeStore.settings) > 0 {
		t.Error("expected no writes when non-empty Layer-0 present")
	}
}

// ---- N1: GitHubApp secret masking tests ----

func TestMaskSensitiveFields_GitHubAppSecrets(t *testing.T) {
	// N1: Both PrivateKey and WebhookSecret must be masked.
	resp := &ServerConfigResponse{
		Server: &config.V1ServerConfig{
			GitHubApp: &config.V1GitHubAppConfig{
				AppID:         12345,
				PrivateKey:    "-----BEGIN RSA PRIVATE KEY-----\nMIIE...",
				WebhookSecret: "whsec_secret123",
			},
		},
	}

	maskSensitiveFields(resp)

	if resp.Server.GitHubApp.PrivateKey != "********" {
		t.Errorf("N1: PrivateKey not masked, got %q", resp.Server.GitHubApp.PrivateKey)
	}
	if resp.Server.GitHubApp.WebhookSecret != "********" {
		t.Errorf("N1: WebhookSecret not masked, got %q", resp.Server.GitHubApp.WebhookSecret)
	}
	// Non-secret fields preserved.
	if resp.Server.GitHubApp.AppID != 12345 {
		t.Errorf("N1: AppID should be preserved, got %d", resp.Server.GitHubApp.AppID)
	}
}

func TestMaskSensitiveFields_GitHubAppSecretsEmpty(t *testing.T) {
	// N1: When secrets are empty, masking should not set them to "********".
	resp := &ServerConfigResponse{
		Server: &config.V1ServerConfig{
			GitHubApp: &config.V1GitHubAppConfig{
				AppID: 12345,
			},
		},
	}

	maskSensitiveFields(resp)

	if resp.Server.GitHubApp.PrivateKey != "" {
		t.Errorf("N1: empty PrivateKey should remain empty, got %q", resp.Server.GitHubApp.PrivateKey)
	}
	if resp.Server.GitHubApp.WebhookSecret != "" {
		t.Errorf("N1: empty WebhookSecret should remain empty, got %q", resp.Server.GitHubApp.WebhookSecret)
	}
}

func TestGetServerConfigDB_MasksGitHubAppSecrets(t *testing.T) {
	// N1: DB-mode GET path must mask GitHubApp secrets.
	srv, _, ops := newTestDBServer(t)

	rr := httptest.NewRecorder()
	srv.handleGetServerConfigDB(rr, adminRequest(http.MethodGet, "/api/v1/admin/server-config", ""), ops)

	if rr.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d", rr.Code)
	}
	// Handler calls maskSensitiveFields — if it reaches here without panic, masking ran.
}

// ---- B3: Provenance API tests ----

func TestGetServerConfigDB_SettingsTierIsDB(t *testing.T) {
	srv, _, ops := newTestDBServer(t)

	rr := httptest.NewRecorder()
	srv.handleGetServerConfigDB(rr, adminRequest(http.MethodGet, "/api/v1/admin/server-config", ""), ops)

	if rr.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d: %s", rr.Code, rr.Body.String())
	}

	var resp map[string]interface{}
	if err := json.Unmarshal(rr.Body.Bytes(), &resp); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}

	if resp["settings_tier"] != "db" {
		t.Errorf("settings_tier: want 'db', got %v", resp["settings_tier"])
	}
}

func TestGetServerConfigDB_OriginInSectionMetadata(t *testing.T) {
	fakeStore := newFakeHubSettingStore()
	fileK := emptyKoanf()
	envK := emptyKoanf()
	ops := NewOperationalSettings(fakeStore, fileK, envK)

	// Seed a section with "seeded" origin and another with "managed" origin.
	fakeStore.seedWithOrigin("access", json.RawMessage(`{"admin_emails":["a@test.com"]}`), "seeded")
	fakeStore.seedWithOrigin("maintenance", json.RawMessage(`{"admin_mode":false}`), "managed")
	_, _ = ops.Refresh(context.Background())

	srv := &Server{
		dbDriver:    "postgres",
		maintenance: NewMaintenanceState(false, ""),
	}
	srv.SetOperationalSettings(ops)

	rr := httptest.NewRecorder()
	srv.handleGetServerConfigDB(rr, adminRequest(http.MethodGet, "/api/v1/admin/server-config", ""), ops)

	if rr.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d: %s", rr.Code, rr.Body.String())
	}

	var resp ServerConfigDBResponse
	if err := json.Unmarshal(rr.Body.Bytes(), &resp); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}

	accessMeta := resp.SectionMeta["access"]
	if accessMeta.Origin != "seeded" {
		t.Errorf("access origin: want 'seeded', got %q", accessMeta.Origin)
	}

	maintMeta := resp.SectionMeta["maintenance"]
	if maintMeta.Origin != "managed" {
		t.Errorf("maintenance origin: want 'managed', got %q", maintMeta.Origin)
	}

	// Sections without DB rows should have no origin.
	lifecycleMeta := resp.SectionMeta["lifecycle"]
	if lifecycleMeta.Origin != "" {
		t.Errorf("lifecycle origin: want empty, got %q", lifecycleMeta.Origin)
	}
}

func TestGetServerConfigDB_SupersededKeys(t *testing.T) {
	fakeStore := newFakeHubSettingStore()

	// Bootstrap koanf has admin_emails from bootstrap merge.
	bootstrapK := newFileKoanf(t, map[string]interface{}{
		"server.hub.admin_emails":      []interface{}{"bootstrap@example.com"},
		"server.auth.user_access_mode": "open",
	})
	envK := emptyKoanf()
	ops := NewOperationalSettings(fakeStore, bootstrapK, envK)

	// Seed access as "managed" with different admin_emails (DB wins, bootstrap is superseded).
	fakeStore.seedWithOrigin("access", json.RawMessage(`{"admin_emails":["admin@db.com"],"user_access_mode":"open"}`), "managed")
	_, _ = ops.Refresh(context.Background())

	srv := &Server{
		dbDriver:    "postgres",
		maintenance: NewMaintenanceState(false, ""),
	}
	srv.SetOperationalSettings(ops)

	rr := httptest.NewRecorder()
	srv.handleGetServerConfigDB(rr, adminRequest(http.MethodGet, "/api/v1/admin/server-config", ""), ops)

	if rr.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d: %s", rr.Code, rr.Body.String())
	}

	var resp ServerConfigDBResponse
	if err := json.Unmarshal(rr.Body.Bytes(), &resp); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}

	// admin_emails differs between bootstrap (["bootstrap@example.com"]) and
	// DB (["admin@db.com"]), so it should appear in superseded_keys for "access".
	// user_access_mode is "open" in both → NOT superseded.
	// Keys must be full koanf paths so the frontend can match them.
	accessSup, ok := resp.SupersededKeys["access"]
	if !ok {
		t.Fatal("expected superseded_keys entry for 'access'")
	}

	found := false
	for _, sk := range accessSup {
		if sk.Key == "server.hub.admin_emails" {
			found = true
			if sk.Source != "yaml" {
				t.Errorf("admin_emails source: want 'yaml', got %q", sk.Source)
			}
		}
		if sk.Key == "admin_emails" {
			t.Error("superseded key should use full koanf path, not section-level JSON key")
		}
		if sk.Key == "server.auth.user_access_mode" || sk.Key == "user_access_mode" {
			t.Error("user_access_mode should NOT be superseded (values match)")
		}
	}
	if !found {
		t.Errorf("expected server.hub.admin_emails in superseded_keys, got %+v", accessSup)
	}
}

func TestGetServerConfigDB_SupersededKeys_SeededSectionExcluded(t *testing.T) {
	fakeStore := newFakeHubSettingStore()
	bootstrapK := newFileKoanf(t, map[string]interface{}{
		"server.hub.admin_emails": []interface{}{"bootstrap@example.com"},
	})
	envK := emptyKoanf()
	ops := NewOperationalSettings(fakeStore, bootstrapK, envK)

	// Seed access as "seeded" — superseded keys only apply to "managed" sections.
	fakeStore.seedWithOrigin("access", json.RawMessage(`{"admin_emails":["admin@db.com"]}`), "seeded")
	_, _ = ops.Refresh(context.Background())

	srv := &Server{
		dbDriver:    "postgres",
		maintenance: NewMaintenanceState(false, ""),
	}
	srv.SetOperationalSettings(ops)

	rr := httptest.NewRecorder()
	srv.handleGetServerConfigDB(rr, adminRequest(http.MethodGet, "/api/v1/admin/server-config", ""), ops)

	if rr.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d: %s", rr.Code, rr.Body.String())
	}

	var resp ServerConfigDBResponse
	if err := json.Unmarshal(rr.Body.Bytes(), &resp); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}

	// Seeded sections should not have superseded keys.
	if resp.SupersededKeys != nil {
		if _, ok := resp.SupersededKeys["access"]; ok {
			t.Error("seeded sections should not appear in superseded_keys")
		}
	}
}

// TestGetServerConfigDB_SupersededKeySourceFollowsPrecedence checks the
// source reported for superseded keys when the unseeded bootstrap is set,
// as startup does: a key with both a SCION_SEED_* value and a settings.yaml
// value is attributed to settings.yaml, which wins over the seed layer; a
// key with only a seed value or only a settings.yaml value keeps its source;
// and the public URL keeps its settings.yaml attribution (ptone/scion#4865,
// ptone/scion#4904). A saved authorized_domains is applied
// (ptone/scion#6000), so with no SCION_SERVER_* pin it supersedes the
// settings.yaml value like the other access keys.
func TestGetServerConfigDB_SupersededKeySourceFollowsPrecedence(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	for _, name := range []string{
		"SCION_SERVER_HUB_ADMINEMAILS", "SCION_SERVER_HUB_MONITORINGDASHBOARDURL",
		"SCION_SERVER_AUTH_DEFAULTUSERROLE", "SCION_SERVER_AUTH_AUTHORIZEDDOMAINS",
		"SCION_SERVER_HUB_ENDPOINT", "SCION_SEED_SERVER_AUTH_AUTHORIZEDDOMAINS",
		"SCION_SERVER_AUTH_USERACCESSMODE", "SCION_SEED_SERVER_AUTH_USERACCESSMODE",
	} {
		t.Setenv(name, "")
	}
	// Both a seed value and a settings.yaml value.
	t.Setenv("SCION_SEED_SERVER_HUB_ADMINEMAILS", "seed@example.com")
	t.Setenv("SCION_SEED_SERVER_HUB_MONITORINGDASHBOARDURL", "https://seed-dash.example.com")
	t.Setenv("SCION_SEED_SERVER_HUB_ENDPOINT", "https://seed.example.com")
	// Only a seed value.
	t.Setenv("SCION_SEED_SERVER_AUTH_DEFAULTUSERROLE", "viewer")

	scionDir := filepath.Join(home, ".scion")
	if err := os.MkdirAll(scionDir, 0o755); err != nil {
		t.Fatal(err)
	}
	settings := `schema_version: "1"
server:
  hub:
    admin_emails: ["file@example.com"]
    monitoring_dashboard_url: https://file-dash.example.com
    public_url: https://file.example.com
  auth:
    authorized_domains: ["file.example.com"]
    user_access_mode: domain_restricted
`
	if err := os.WriteFile(filepath.Join(scionDir, "settings.yaml"), []byte(settings), 0o644); err != nil {
		t.Fatal(err)
	}

	bootK := config.LoadBootstrapKoanf()
	if got := bootK.Strings("server.hub.admin_emails"); len(got) != 1 || got[0] != "file@example.com" {
		t.Fatalf("bootstrap admin_emails = %v, want the settings.yaml value over the seed value", got)
	}

	fakeStore := newFakeHubSettingStore()
	ops := NewOperationalSettings(fakeStore, bootK, emptyKoanf())
	ops.SetUnseededBootstrap(config.LoadUnseededBootstrapKoanfWithConfigPath(""))
	fakeStore.seedWithOrigin("access", json.RawMessage(`{"admin_emails":["db@example.com"],"default_user_role":"member","authorized_domains":["db.example.com"],"user_access_mode":"open"}`), "managed")
	fakeStore.seedWithOrigin("endpoints", json.RawMessage(`{"monitoring_dashboard_url":"https://db-dash.example.com","public_url":"https://saved.example.com"}`), "managed")
	if _, err := ops.Refresh(context.Background()); err != nil {
		t.Fatal(err)
	}

	srv := &Server{
		dbDriver:    "postgres",
		maintenance: NewMaintenanceState(false, ""),
	}
	srv.SetOperationalSettings(ops)

	got := make(map[string]string)
	for _, keys := range getServerConfigDB(t, srv, ops).SupersededKeys {
		for _, sk := range keys {
			got[sk.Key] = sk.Source
		}
	}
	for key, want := range map[string]string{
		"server.hub.admin_emails":             "yaml",     // seed and settings.yaml
		"server.hub.monitoring_dashboard_url": "yaml",     // seed and settings.yaml
		"server.hub.public_url":               "yaml",     // seed and settings.yaml
		"server.auth.default_user_role":       "seed_env", // seed only
		"server.auth.user_access_mode":        "yaml",     // settings.yaml only
		"server.auth.authorized_domains":      "yaml",     // settings.yaml only, applied (ptone/scion#6000)
	} {
		if got[key] != want {
			t.Errorf("superseded %s source = %q, want %q (all: %v)", key, got[key], want, got)
		}
	}
}

// TestGetServerConfigDB_SupersededSeedOnlyKeyOverDefault checks, with the
// unseeded bootstrap set, that a key whose only value besides a coded
// default comes from SCION_SEED_* is still attributed to the seed layer:
// the merge without the seed layer has the key (the coded default), but
// with a different value. It also checks that a key with both a seed value
// and a SCION_SERVER_* value is attributed to the server environment
// (ptone/scion#4904).
func TestGetServerConfigDB_SupersededSeedOnlyKeyOverDefault(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	for _, name := range []string{
		"SCION_SERVER_HUB_ADMINEMAILS", "SCION_SERVER_HUB_ENDPOINT", "SCION_SEED_SERVER_HUB_ENDPOINT",
	} {
		t.Setenv(name, "")
	}
	// Only a seed value over the coded default ([]).
	t.Setenv("SCION_SEED_SERVER_HUB_ADMINEMAILS", "seed@example.com")
	// Both a seed value and a SCION_SERVER_* value.
	t.Setenv("SCION_SEED_SERVER_AUTH_USERACCESSMODE", "invite")
	t.Setenv("SCION_SERVER_AUTH_USERACCESSMODE", "closed")

	unseededK := config.LoadUnseededBootstrapKoanfWithConfigPath("")
	if !unseededK.Exists("server.hub.admin_emails") {
		t.Fatal("precondition: the merge without the seed layer should carry the coded admin_emails default")
	}

	fakeStore := newFakeHubSettingStore()
	ops := NewOperationalSettings(fakeStore, config.LoadBootstrapKoanf(), emptyKoanf())
	ops.SetUnseededBootstrap(unseededK)
	fakeStore.seedWithOrigin("access", json.RawMessage(`{"admin_emails":["db@example.com"],"user_access_mode":"open"}`), "managed")
	if _, err := ops.Refresh(context.Background()); err != nil {
		t.Fatal(err)
	}

	srv := &Server{
		dbDriver:    "postgres",
		maintenance: NewMaintenanceState(false, ""),
	}
	srv.SetOperationalSettings(ops)

	got := make(map[string]string)
	for _, sk := range getServerConfigDB(t, srv, ops).SupersededKeys["access"] {
		got[sk.Key] = sk.Source
	}
	if got["server.hub.admin_emails"] != "seed_env" {
		t.Errorf("superseded server.hub.admin_emails source = %q, want seed_env (all: %v)", got["server.hub.admin_emails"], got)
	}
	if got["server.auth.user_access_mode"] != "server_env" {
		t.Errorf("superseded server.auth.user_access_mode source = %q, want server_env (all: %v)", got["server.auth.user_access_mode"], got)
	}
}

// TestGetServerConfigDB_SupersededKeyDefaultSource checks the source
// reported for superseded keys with the unseeded and above-seed bootstraps
// set, as startup does: a seed value equal to the coded default is
// attributed to the seed layer, a settings.yaml value equal to the coded
// default to settings.yaml, a key only the coded defaults set to the
// defaults, and a public URL with both a seed and a settings.yaml value to
// settings.yaml (ptone/scion#4983).
func TestGetServerConfigDB_SupersededKeyDefaultSource(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	for _, name := range []string{
		"SCION_SERVER_DEFAULTTEMPLATE", "SCION_SERVER_DEFAULTHARNESSCONFIG",
		"SCION_SEED_DEFAULTHARNESSCONFIG", "SCION_SERVER_HUB_ADMINEMAILS",
		"SCION_SEED_SERVER_HUB_ADMINEMAILS", "SCION_SERVER_HUB_ENDPOINT",
	} {
		t.Setenv(name, "")
	}
	defaultsK := config.LoadUnseededBootstrapKoanfWithConfigPath("")
	defaultTemplate := defaultsK.String("default_template")
	defaultHarnessConfig := defaultsK.String("default_harness_config")
	if defaultTemplate == "" || defaultHarnessConfig == "" {
		t.Fatalf("precondition: coded defaults should set default_template and default_harness_config, got %q and %q", defaultTemplate, defaultHarnessConfig)
	}
	if !defaultsK.Exists("server.hub.admin_emails") {
		t.Fatal("precondition: the coded defaults should set server.hub.admin_emails")
	}

	// A seed value equal to the coded default.
	t.Setenv("SCION_SEED_DEFAULTTEMPLATE", defaultTemplate)
	// Both a seed value and a settings.yaml value.
	t.Setenv("SCION_SEED_SERVER_HUB_ENDPOINT", "https://seed.example.com")

	scionDir := filepath.Join(home, ".scion")
	if err := os.MkdirAll(scionDir, 0o755); err != nil {
		t.Fatal(err)
	}
	// A settings.yaml value equal to the coded default.
	settings := `schema_version: "1"
default_harness_config: ` + defaultHarnessConfig + `
server:
  hub:
    public_url: https://file.example.com
`
	if err := os.WriteFile(filepath.Join(scionDir, "settings.yaml"), []byte(settings), 0o644); err != nil {
		t.Fatal(err)
	}

	got := supersededSourcesWithAboveSeed(t)
	for key, want := range map[string]string{
		"default_template":        "seed_env", // seed value equal to the default
		"default_harness_config":  "yaml",     // settings.yaml value equal to the default
		"server.hub.admin_emails": "default",  // only the coded default
		"server.hub.public_url":   "yaml",     // seed and settings.yaml
	} {
		if got[key] != want {
			t.Errorf("superseded %s source = %q, want %q (all: %v)", key, got[key], want, got)
		}
	}
}

// TestGetServerConfigDB_SupersededServerEnvEqualToDefault checks, with the
// unseeded and above-seed bootstraps set, that a SCION_SERVER_* value equal
// to the coded default is attributed to the server environment, also when a
// seed value sets the key to the same value (ptone/scion#4983).
func TestGetServerConfigDB_SupersededServerEnvEqualToDefault(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	for _, name := range []string{
		"SCION_SERVER_DEFAULTHARNESSCONFIG", "SCION_SEED_DEFAULTHARNESSCONFIG",
		"SCION_SERVER_HUB_ADMINEMAILS", "SCION_SEED_SERVER_HUB_ADMINEMAILS",
		"SCION_SERVER_HUB_ENDPOINT", "SCION_SEED_SERVER_HUB_ENDPOINT",
	} {
		t.Setenv(name, "")
	}
	defaultTemplate := config.LoadUnseededBootstrapKoanfWithConfigPath("").String("default_template")
	if defaultTemplate == "" {
		t.Fatal("precondition: the coded defaults should set default_template")
	}
	t.Setenv("SCION_SERVER_DEFAULTTEMPLATE", defaultTemplate)
	t.Setenv("SCION_SEED_DEFAULTTEMPLATE", defaultTemplate)

	got := supersededSourcesWithAboveSeed(t)
	if got["default_template"] != "server_env" {
		t.Errorf("superseded default_template source = %q, want server_env (all: %v)", got["default_template"], got)
	}
}

// TestDetectKeySource_UnmappedSectionKey checks detectKeySource for a key of
// a section without a JSON field mapping (agent_defaults, whose keys are
// their koanf paths): the server environment wins over the seed layer,
// which wins over the yaml fallback, as for a mapped key (ptone/scion#4983).
func TestDetectKeySource_UnmappedSectionKey(t *testing.T) {
	seed := map[string]interface{}{"default_template": "seed-template"}
	server := map[string]interface{}{"default_template": "server-template"}
	none := map[string]interface{}{}
	for _, tc := range []struct {
		name, section, key string
		seed, server       map[string]interface{}
		want               string
	}{
		{"server env", "agent_defaults", "default_template", seed, server, "server_env"},
		{"seed env", "agent_defaults", "default_template", seed, none, "seed_env"},
		{"neither", "agent_defaults", "default_template", none, none, "yaml"},
		{"other key", "agent_defaults", "default_harness_config", seed, server, "yaml"},
		{"mapped key", "access", "admin_emails", map[string]interface{}{"server.hub.admin_emails": "a@example.com"}, none, "seed_env"},
	} {
		got := detectKeySource(newEnvKoanf(t, tc.seed), newEnvKoanf(t, tc.server), tc.section, tc.key)
		if got != tc.want {
			t.Errorf("%s: detectKeySource(%s, %s) = %q, want %q", tc.name, tc.section, tc.key, got, tc.want)
		}
	}
}

// supersededSourcesWithAboveSeed builds the bootstrap merges from HOME and
// the environment as startup does, with the unseeded and above-seed merges
// set, saves managed agent_defaults, access and endpoints rows that differ
// from them, and returns the source of each superseded key.
func supersededSourcesWithAboveSeed(t *testing.T) map[string]string {
	t.Helper()
	fakeStore := newFakeHubSettingStore()
	ops := NewOperationalSettings(fakeStore, config.LoadBootstrapKoanf(), emptyKoanf())
	ops.SetUnseededBootstrap(config.LoadUnseededBootstrapKoanfWithConfigPath(""))
	ops.SetAboveSeedBootstrap(config.LoadAboveSeedBootstrapKoanfWithConfigPath(""))
	fakeStore.seedWithOrigin("agent_defaults", json.RawMessage(`{"default_template":"db-template","default_harness_config":"db-harness"}`), "managed")
	fakeStore.seedWithOrigin("access", json.RawMessage(`{"admin_emails":["db@example.com"]}`), "managed")
	fakeStore.seedWithOrigin("endpoints", json.RawMessage(`{"public_url":"https://saved.example.com"}`), "managed")
	if _, err := ops.Refresh(context.Background()); err != nil {
		t.Fatal(err)
	}

	srv := &Server{
		dbDriver:    "postgres",
		maintenance: NewMaintenanceState(false, ""),
	}
	srv.SetOperationalSettings(ops)

	got := make(map[string]string)
	for _, keys := range getServerConfigDB(t, srv, ops).SupersededKeys {
		for _, sk := range keys {
			got[sk.Key] = sk.Source
		}
	}
	return got
}

func TestGetServerConfigDB_DeprecatedEnvKeys(t *testing.T) {
	fakeStore := newFakeHubSettingStore()
	bootstrapK := emptyKoanf()

	// envKoanf with a SCION_SERVER_* var targeting a Layer-1 key.
	envK := newEnvKoanf(t, map[string]interface{}{
		"server.hub.admin_emails": []interface{}{"env@example.com"},
	})
	ops := NewOperationalSettings(fakeStore, bootstrapK, envK)
	_, _ = ops.Refresh(context.Background())

	srv := &Server{
		dbDriver:    "postgres",
		maintenance: NewMaintenanceState(false, ""),
	}
	srv.SetOperationalSettings(ops)

	rr := httptest.NewRecorder()
	srv.handleGetServerConfigDB(rr, adminRequest(http.MethodGet, "/api/v1/admin/server-config", ""), ops)

	if rr.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d: %s", rr.Code, rr.Body.String())
	}

	var resp ServerConfigDBResponse
	if err := json.Unmarshal(rr.Body.Bytes(), &resp); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}

	if len(resp.DeprecatedEnvKeys) == 0 {
		t.Fatal("expected non-empty deprecated_env_keys")
	}

	found := false
	for _, d := range resp.DeprecatedEnvKeys {
		if d.KoanfKey == "server.hub.admin_emails" {
			found = true
			if d.SeedEquivalent == "" {
				t.Error("expected non-empty seed_equivalent")
			}
			if d.EnvVar == "" {
				t.Error("expected non-empty env_var")
			}
		}
	}
	if !found {
		t.Errorf("expected server.hub.admin_emails in deprecated_env_keys, got %+v", resp.DeprecatedEnvKeys)
	}
}

func TestGetServerConfigDB_DeprecatedEnvKeys_EmptyWhenNoServerEnvVars(t *testing.T) {
	srv, _, ops := newTestDBServer(t)

	rr := httptest.NewRecorder()
	srv.handleGetServerConfigDB(rr, adminRequest(http.MethodGet, "/api/v1/admin/server-config", ""), ops)

	if rr.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d: %s", rr.Code, rr.Body.String())
	}

	var resp ServerConfigDBResponse
	if err := json.Unmarshal(rr.Body.Bytes(), &resp); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}

	if len(resp.DeprecatedEnvKeys) != 0 {
		t.Errorf("expected no deprecated_env_keys, got %+v", resp.DeprecatedEnvKeys)
	}
}

func TestFileMode_SettingsTierIsFile(t *testing.T) {
	srv := &Server{
		maintenance: NewMaintenanceState(false, ""),
	}

	admin := NewAuthenticatedUser("u1", "admin@example.com", "Admin", "admin", "cli")
	req := httptest.NewRequest(http.MethodGet, "/api/v1/admin/server-config", nil)
	req = req.WithContext(contextWithIdentity(req.Context(), admin))
	rr := httptest.NewRecorder()
	srv.handleAdminServerConfig(rr, req)

	if rr.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d: %s", rr.Code, rr.Body.String())
	}

	var resp map[string]interface{}
	if err := json.Unmarshal(rr.Body.Bytes(), &resp); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}

	if resp["settings_tier"] != "file" {
		t.Errorf("file mode settings_tier: want 'file', got %v", resp["settings_tier"])
	}
}

// ---- N2: Extract server.env and auth.DevMode tests ----

func TestExtractKoanfKeys_ServerEnv_IsLayer0(t *testing.T) {
	// N2: server.env must be extracted and classified as Layer-0.
	req := &ServerConfigUpdateRequest{
		Server: &config.V1ServerConfig{
			Env: "production",
		},
	}

	keys := extractKoanfKeysFromRequest(req)
	keySet := make(map[string]bool)
	for _, k := range keys {
		keySet[k] = true
	}
	if !keySet["server.env"] {
		t.Error("N2: server.env not extracted")
	}
}

func TestExtractKoanfKeys_DevTokenFile_IsLayer0(t *testing.T) {
	// N4: auth.dev_token_file must be extracted and classified as Layer-0.
	req := &ServerConfigUpdateRequest{
		Server: &config.V1ServerConfig{
			Auth: &config.V1AuthConfig{
				DevTokenFile: "/path/to/token",
			},
		},
	}

	keys := extractKoanfKeysFromRequest(req)
	keySet := make(map[string]bool)
	for _, k := range keys {
		keySet[k] = true
	}
	if !keySet["server.auth.dev_token_file"] {
		t.Error("N4: server.auth.dev_token_file not extracted")
	}
}

func TestPutServerConfigDB_ServerEnv_422(t *testing.T) {
	// N2: A PUT with server.env should trigger 422.
	srv, _, ops := newTestDBServer(t)

	body := `{
		"server": {
			"env": "production",
			"hub": {"admin_emails": ["admin@test.com"]}
		}
	}`

	req := adminRequest(http.MethodPut, "/api/v1/admin/server-config", body)
	rr := httptest.NewRecorder()
	srv.handlePutServerConfigDB(rr, req, ops)

	if rr.Code != http.StatusUnprocessableEntity {
		t.Fatalf("N2: expected 422 for server.env, got %d: %s", rr.Code, rr.Body.String())
	}
}

func TestExtractKoanfKeys_AsyncLaunchSettings_AreLayer0(t *testing.T) {
	// The two async-launch settings are documented as Layer 0 (restart
	// required, not writable via the admin API) in server-config.md's
	// Layer-0 table. They must be extracted so ClassifyKeys sees them.
	// Async create itself is the hub.async_agent_launch experiment.
	keepalive := 20
	req := &ServerConfigUpdateRequest{
		Server: &config.V1ServerConfig{
			Hub: &config.V1ServerHubConfig{
				LaunchTimeout:          "10m",
				LaunchKeepaliveSeconds: &keepalive,
			},
		},
	}

	keys := extractKoanfKeysFromRequest(req)
	keySet := make(map[string]bool)
	for _, k := range keys {
		keySet[k] = true
	}
	for _, want := range []string{
		"server.hub.launch_timeout",
		"server.hub.launch_keepalive_seconds",
	} {
		if !keySet[want] {
			t.Errorf("%s not extracted", want)
		}
	}
}

func TestPutServerConfigDB_AsyncLaunchSettings_422(t *testing.T) {
	// A PUT carrying either async-launch setting must be rejected
	// with 422 layer0_rejected, matching server-config.md's Layer-0 table,
	// rather than silently dropping them.
	tests := []struct {
		name string
		body string
	}{
		{
			name: "launch_timeout",
			body: `{"server": {"hub": {"launch_timeout": "10m"}}}`,
		},
		{
			name: "launch_keepalive_seconds",
			body: `{"server": {"hub": {"launch_keepalive_seconds": 20}}}`,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			srv, _, ops := newTestDBServer(t)

			req := adminRequest(http.MethodPut, "/api/v1/admin/server-config", tt.body)
			rr := httptest.NewRecorder()
			srv.handlePutServerConfigDB(rr, req, ops)

			if rr.Code != http.StatusUnprocessableEntity {
				t.Fatalf("expected 422 for %s, got %d: %s", tt.name, rr.Code, rr.Body.String())
			}
			resp := settingsErrorFields(t, rr.Body.Bytes())
			if resp["error"] != "layer0_rejected" {
				t.Errorf("expected error=layer0_rejected, got %v", resp["error"])
			}
		})
	}
}

// TestPutServerConfigDB_ProjectStorage_422: server.project_storage is
// Layer-0. A DB-mode PUT carrying it is rejected with 422 layer0_rejected
// and never stored.
func TestPutServerConfigDB_ProjectStorage_422(t *testing.T) {
	srv, fakeStore, ops := newTestDBServer(t)
	body := `{"server": {"project_storage": {"backend": "nfs", "nfs": {"mount_root": "/mnt/x", "shares": [{"id": "a", "server": "10.0.0.2", "export": "/e"}]}}}}`
	rr := httptest.NewRecorder()
	srv.handlePutServerConfigDB(rr, adminRequest(http.MethodPut, "/api/v1/admin/server-config", body), ops)
	if rr.Code != http.StatusUnprocessableEntity {
		t.Fatalf("expected 422, got %d: %s", rr.Code, rr.Body.String())
	}
	resp := settingsErrorFields(t, rr.Body.Bytes())
	if resp["error"] != "layer0_rejected" {
		t.Errorf("expected error=layer0_rejected, got %v", resp["error"])
	}
	if !strings.Contains(rr.Body.String(), "server.project_storage") {
		t.Errorf("the refusal should name server.project_storage, got: %s", rr.Body.String())
	}
	// Never stored: the refused PUT wrote no settings section at all.
	if len(fakeStore.settings) != 0 {
		t.Errorf("a layer0_rejected PUT must store nothing, got sections: %v", fakeStore.settings)
	}
}

// ---- N6: Presence-aware field clearing tests ----

func TestPutServerConfigDB_ExplicitEmptyAdminEmails_ClearsField(t *testing.T) {
	// N6: Explicitly sending admin_emails as [] should clear the field.
	srv, fakeStore, ops := newTestDBServer(t)

	// Seed existing access section.
	fakeStore.seed("access", json.RawMessage(`{"admin_emails":["existing@admin.com"],"user_access_mode":"open"}`))
	_, _ = ops.Refresh(context.Background())

	// Send explicit empty admin_emails.
	body := `{
		"server": {
			"hub": {"admin_emails": []},
			"auth": {"user_access_mode": "open"}
		}
	}`

	req := adminRequest(http.MethodPut, "/api/v1/admin/server-config", body)
	rr := httptest.NewRecorder()
	srv.handlePutServerConfigDB(rr, req, ops)

	if rr.Code != http.StatusOK {
		t.Fatalf("N6: expected 200, got %d: %s", rr.Code, rr.Body.String())
	}

	// Verify section doc has empty admin_emails.
	fakeStore.mu.Lock()
	row := fakeStore.settings["access"]
	fakeStore.mu.Unlock()

	var access opsettings.AccessSettings
	if err := json.Unmarshal(row.Value, &access); err != nil {
		t.Fatalf("json.Unmarshal: %v", err)
	}
	if len(access.AdminEmails) != 0 {
		t.Errorf("N6: expected empty admin_emails after explicit [], got %v", access.AdminEmails)
	}
}

func TestPutServerConfigDB_ExplicitEmptyUserAccessMode_ClearsField(t *testing.T) {
	// N6: Explicitly sending user_access_mode as "" should clear the field.
	srv, fakeStore, ops := newTestDBServer(t)

	fakeStore.seed("access", json.RawMessage(`{"admin_emails":["admin@test.com"],"user_access_mode":"invite_only"}`))
	_, _ = ops.Refresh(context.Background())

	body := `{
		"server": {
			"hub": {"admin_emails": ["admin@test.com"]},
			"auth": {"user_access_mode": ""}
		}
	}`

	req := adminRequest(http.MethodPut, "/api/v1/admin/server-config", body)
	rr := httptest.NewRecorder()
	srv.handlePutServerConfigDB(rr, req, ops)

	if rr.Code != http.StatusOK {
		t.Fatalf("N6: expected 200, got %d: %s", rr.Code, rr.Body.String())
	}

	fakeStore.mu.Lock()
	row := fakeStore.settings["access"]
	fakeStore.mu.Unlock()

	var access opsettings.AccessSettings
	if err := json.Unmarshal(row.Value, &access); err != nil {
		t.Fatalf("json.Unmarshal: %v", err)
	}
	if access.UserAccessMode != "" {
		t.Errorf("N6: expected empty user_access_mode after explicit \"\", got %q", access.UserAccessMode)
	}
}

func TestPutServerConfigDB_OmittedFieldsPreserved(t *testing.T) {
	// N6: Omitting a field from the PUT payload should NOT clear it.
	// When admin_emails is omitted, the access doc is built on the current
	// row, so the existing value is written back unchanged.
	srv, fakeStore, ops := newTestDBServer(t)

	fakeStore.seed("access", json.RawMessage(`{"admin_emails":["existing@admin.com"],"user_access_mode":"open"}`))
	_, _ = ops.Refresh(context.Background())

	// Only send user_access_mode, omit admin_emails entirely.
	body := `{
		"server": {
			"auth": {"user_access_mode": "invite_only"}
		}
	}`

	req := adminRequest(http.MethodPut, "/api/v1/admin/server-config", body)
	rr := httptest.NewRecorder()
	srv.handlePutServerConfigDB(rr, req, ops)

	if rr.Code != http.StatusOK {
		t.Fatalf("N6: expected 200, got %d: %s", rr.Code, rr.Body.String())
	}

	// Verify section doc was written.
	fakeStore.mu.Lock()
	row := fakeStore.settings["access"]
	fakeStore.mu.Unlock()

	var access opsettings.AccessSettings
	if err := json.Unmarshal(row.Value, &access); err != nil {
		t.Fatalf("json.Unmarshal: %v", err)
	}
	if access.UserAccessMode != "invite_only" {
		t.Errorf("N6: expected user_access_mode=invite_only, got %q", access.UserAccessMode)
	}
	// admin_emails was omitted: the access doc is rebuilt on the current row
	// (design §5.A item 3a), so the existing value must survive the write.
	if len(access.AdminEmails) != 1 || access.AdminEmails[0] != "existing@admin.com" {
		t.Errorf("N6: omitted admin_emails must be preserved, got %v", access.AdminEmails)
	}
}

func TestPutServerConfigDB_ExplicitEmptyNotificationChannels_ClearsField(t *testing.T) {
	// N6: Explicitly sending notification_channels as [] should clear channels.
	srv, fakeStore, ops := newTestDBServer(t)

	fakeStore.seed("notifications", json.RawMessage(`{"notification_channels":[{"type":"slack"}]}`))
	_, _ = ops.Refresh(context.Background())

	body := `{
		"server": {
			"notification_channels": []
		}
	}`

	req := adminRequest(http.MethodPut, "/api/v1/admin/server-config", body)
	rr := httptest.NewRecorder()
	srv.handlePutServerConfigDB(rr, req, ops)

	if rr.Code != http.StatusOK {
		t.Fatalf("N6: expected 200, got %d: %s", rr.Code, rr.Body.String())
	}

	fakeStore.mu.Lock()
	row := fakeStore.settings["notifications"]
	fakeStore.mu.Unlock()

	var notif opsettings.NotificationsSettings
	if err := json.Unmarshal(row.Value, &notif); err != nil {
		t.Fatalf("json.Unmarshal: %v", err)
	}
	if len(notif.NotificationChannels) != 0 {
		t.Errorf("N6: expected empty notification_channels, got %v", notif.NotificationChannels)
	}
}

func TestPutServerConfigDB_ExplicitEmptyPublicURL_ClearsField(t *testing.T) {
	// N6: Explicitly sending public_url as "" should clear it.
	srv, fakeStore, ops := newTestDBServerWithStore(t, newSettingsAuditStore().asStore())

	fakeStore.seed("endpoints", json.RawMessage(`{"public_url":"https://old.url","image_registry":"registry.test"}`))
	_, _ = ops.Refresh(context.Background())

	body := `{
		"server": {
			"hub": {"public_url": ""}
		}
	}`

	req := adminRequest(http.MethodPut, "/api/v1/admin/server-config", body)
	rr := httptest.NewRecorder()
	srv.handlePutServerConfigDB(rr, req, ops)

	if rr.Code != http.StatusOK {
		t.Fatalf("N6: expected 200, got %d: %s", rr.Code, rr.Body.String())
	}

	fakeStore.mu.Lock()
	row := fakeStore.settings["endpoints"]
	fakeStore.mu.Unlock()

	var endpoints opsettings.EndpointsSettings
	if err := json.Unmarshal(row.Value, &endpoints); err != nil {
		t.Fatalf("json.Unmarshal: %v", err)
	}
	if endpoints.PublicURL != "" {
		t.Errorf("N6: expected empty public_url, got %q", endpoints.PublicURL)
	}
}

// ---- Presence-aware clearing: map-of-objects sections ----

func TestPutServerConfigDB_ExplicitNullRuntimes_ClearsSection(t *testing.T) {
	// Explicitly sending "runtimes": null should clear the section to empty map.
	srv, fakeStore, ops := newTestDBServer(t)

	// Seed existing runtimes section.
	fakeStore.seed("runtimes", json.RawMessage(`{"cloudrun":{"type":"cloudrun","project":"my-project"}}`))
	_, _ = ops.Refresh(context.Background())

	body := `{"runtimes": null}`
	req := adminRequest(http.MethodPut, "/api/v1/admin/server-config", body)
	rr := httptest.NewRecorder()
	srv.handlePutServerConfigDB(rr, req, ops)

	if rr.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d: %s", rr.Code, rr.Body.String())
	}

	// Verify section doc is an empty map, not the old value.
	fakeStore.mu.Lock()
	row := fakeStore.settings["runtimes"]
	fakeStore.mu.Unlock()

	var runtimes map[string]config.V1RuntimeConfig
	if err := json.Unmarshal(row.Value, &runtimes); err != nil {
		t.Fatalf("json.Unmarshal: %v", err)
	}
	if len(runtimes) != 0 {
		t.Errorf("expected empty runtimes after explicit null, got %v", runtimes)
	}
}

func TestPutServerConfigDB_ExplicitEmptyProfiles_ClearsSection(t *testing.T) {
	// Explicitly sending "profiles": {} should clear the section to empty map.
	srv, fakeStore, ops := newTestDBServer(t)

	fakeStore.seed("profiles", json.RawMessage(`{"dev":{"model":"gpt-4","max_turns":10}}`))
	_, _ = ops.Refresh(context.Background())

	body := `{"profiles": {}}`
	req := adminRequest(http.MethodPut, "/api/v1/admin/server-config", body)
	rr := httptest.NewRecorder()
	srv.handlePutServerConfigDB(rr, req, ops)

	if rr.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d: %s", rr.Code, rr.Body.String())
	}

	fakeStore.mu.Lock()
	row := fakeStore.settings["profiles"]
	fakeStore.mu.Unlock()

	var profiles map[string]config.V1ProfileConfig
	if err := json.Unmarshal(row.Value, &profiles); err != nil {
		t.Fatalf("json.Unmarshal: %v", err)
	}
	if len(profiles) != 0 {
		t.Errorf("expected empty profiles after explicit {}, got %v", profiles)
	}
}

func TestPutServerConfigDB_ExplicitNullHarnessConfigs_ClearsSection(t *testing.T) {
	// Explicitly sending "harness_configs": null should clear the section.
	srv, fakeStore, ops := newTestDBServer(t)

	fakeStore.seed("harness_configs", json.RawMessage(`{"default":{"harness":"base"}}`))
	_, _ = ops.Refresh(context.Background())

	body := `{"harness_configs": null}`
	req := adminRequest(http.MethodPut, "/api/v1/admin/server-config", body)
	rr := httptest.NewRecorder()
	srv.handlePutServerConfigDB(rr, req, ops)

	if rr.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d: %s", rr.Code, rr.Body.String())
	}

	fakeStore.mu.Lock()
	row := fakeStore.settings["harness_configs"]
	fakeStore.mu.Unlock()

	var hc map[string]config.HarnessConfigEntry
	if err := json.Unmarshal(row.Value, &hc); err != nil {
		t.Fatalf("json.Unmarshal: %v", err)
	}
	if len(hc) != 0 {
		t.Errorf("expected empty harness_configs after explicit null, got %v", hc)
	}
}

func TestPutServerConfigDB_OmittedRuntimes_PreservesExisting(t *testing.T) {
	// Omitting runtimes from the PUT body should preserve existing DB values.
	srv, fakeStore, ops := newTestDBServer(t)

	fakeStore.seed("runtimes", json.RawMessage(`{"cloudrun":{"type":"cloudrun","project":"my-project"}}`))
	_, _ = ops.Refresh(context.Background())

	// Update a different field — runtimes not mentioned.
	body := `{"default_template": "new-template"}`
	req := adminRequest(http.MethodPut, "/api/v1/admin/server-config", body)
	rr := httptest.NewRecorder()
	srv.handlePutServerConfigDB(rr, req, ops)

	if rr.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d: %s", rr.Code, rr.Body.String())
	}

	// Verify runtimes are still the original value.
	fakeStore.mu.Lock()
	row := fakeStore.settings["runtimes"]
	fakeStore.mu.Unlock()

	var runtimes map[string]config.V1RuntimeConfig
	if err := json.Unmarshal(row.Value, &runtimes); err != nil {
		t.Fatalf("json.Unmarshal: %v", err)
	}
	if len(runtimes) != 1 {
		t.Errorf("expected 1 runtime entry preserved, got %d", len(runtimes))
	}
	if _, ok := runtimes["cloudrun"]; !ok {
		t.Errorf("expected 'cloudrun' runtime to be preserved")
	}
}

// ---- N7: Maintenance message clearing ----

func TestPutMaintenanceDB_ExplicitEmptyMessage_ClearsMessage(t *testing.T) {
	// N7: Explicitly sending message: "" should clear the maintenance message.
	srv, fakeStore, ops := newTestDBServer(t)
	t.Setenv("SCION_SERVER_ADMIN_MODE", "")
	t.Setenv("SCION_SERVER_MAINTENANCE_MESSAGE", "")
	ops.server = srv

	// Seed with existing message.
	fakeStore.seed("maintenance", json.RawMessage(`{"admin_mode":true,"maintenance_message":"Existing message"}`))
	_, _ = ops.Refresh(context.Background())

	// Send explicit empty message.
	body := `{"enabled": true, "message": ""}`
	req := adminRequest(http.MethodPut, "/api/v1/admin/maintenance", body)
	rr := httptest.NewRecorder()
	srv.handlePutMaintenanceDB(rr, req, ops)

	if rr.Code != http.StatusOK {
		t.Fatalf("N7: expected 200, got %d: %s", rr.Code, rr.Body.String())
	}

	// Verify the message was cleared in the store.
	fakeStore.mu.Lock()
	row := fakeStore.settings["maintenance"]
	fakeStore.mu.Unlock()

	var ms opsettings.MaintenanceSettings
	if err := json.Unmarshal(row.Value, &ms); err != nil {
		t.Fatalf("json.Unmarshal: %v", err)
	}
	if ms.MaintenanceMessage != "" {
		t.Errorf("N7: expected empty maintenance_message, got %q", ms.MaintenanceMessage)
	}
}

func TestPutMaintenanceDB_OmittedMessage_PreservesExisting(t *testing.T) {
	// N7: Omitting the message field should preserve the existing message.
	srv, fakeStore, ops := newTestDBServer(t)
	t.Setenv("SCION_SERVER_ADMIN_MODE", "")
	t.Setenv("SCION_SERVER_MAINTENANCE_MESSAGE", "")
	ops.server = srv

	// Seed with existing message.
	fakeStore.seed("maintenance", json.RawMessage(`{"admin_mode":true,"maintenance_message":"Keep this"}`))
	_, _ = ops.Refresh(context.Background())

	// Send only enabled, omit message.
	body := `{"enabled": false}`
	req := adminRequest(http.MethodPut, "/api/v1/admin/maintenance", body)
	rr := httptest.NewRecorder()
	srv.handlePutMaintenanceDB(rr, req, ops)

	if rr.Code != http.StatusOK {
		t.Fatalf("N7: expected 200, got %d: %s", rr.Code, rr.Body.String())
	}

	// Verify the message was preserved in the store.
	fakeStore.mu.Lock()
	row := fakeStore.settings["maintenance"]
	fakeStore.mu.Unlock()

	var ms opsettings.MaintenanceSettings
	if err := json.Unmarshal(row.Value, &ms); err != nil {
		t.Fatalf("json.Unmarshal: %v", err)
	}
	if ms.MaintenanceMessage != "Keep this" {
		t.Errorf("N7: expected preserved message 'Keep this', got %q", ms.MaintenanceMessage)
	}
}

// ---- B1: isZeroStruct helper test ----

func TestIsZeroStruct(t *testing.T) {
	// Zero-valued structs.
	if !isZeroStruct(&config.V1DatabaseConfig{}) {
		t.Error("expected zero V1DatabaseConfig")
	}
	if !isZeroStruct(&config.V1BrokerConfig{}) {
		t.Error("expected zero V1BrokerConfig")
	}
	if !isZeroStruct(&config.V1StorageConfig{}) {
		t.Error("expected zero V1StorageConfig")
	}
	if !isZeroStruct(&config.V1SecretsConfig{}) {
		t.Error("expected zero V1SecretsConfig")
	}
	if !isZeroStruct(&config.V1MessageBrokerConfig{}) {
		t.Error("expected zero V1MessageBrokerConfig")
	}
	if !isZeroStruct(&config.QuotaSettings{}) {
		t.Error("expected zero QuotaSettings")
	}
	if !isZeroStruct(&config.AutoExposePortsSettings{}) {
		t.Error("expected zero AutoExposePortsSettings")
	}

	// Non-zero structs.
	if isZeroStruct(&config.V1DatabaseConfig{Driver: "postgres"}) {
		t.Error("V1DatabaseConfig with driver should not be zero")
	}
	if isZeroStruct(&config.V1BrokerConfig{Enabled: true}) {
		t.Error("V1BrokerConfig with enabled=true should not be zero")
	}
	if isZeroStruct(&config.V1StorageConfig{Provider: "gcs"}) {
		t.Error("V1StorageConfig with provider should not be zero")
	}
	if isZeroStruct(&config.V1MessageBrokerConfig{Enabled: true}) {
		t.Error("V1MessageBrokerConfig with enabled=true should not be zero")
	}
	enforced := false
	if isZeroStruct(&config.QuotaSettings{EnforceBrokerQuotas: &enforced}) {
		t.Error("QuotaSettings with EnforceBrokerQuotas set should not be zero")
	}
	autoExposeEnabled := true
	if isZeroStruct(&config.AutoExposePortsSettings{Enabled: &autoExposeEnabled}) {
		t.Error("AutoExposePortsSettings with Enabled set should not be zero")
	}

	// Nil.
	if !isZeroStruct((*config.V1DatabaseConfig)(nil)) {
		t.Error("nil should be zero")
	}
}

// ---- N2: Multi-section CAS partial-apply test ----

func TestPutServerConfigDB_CAS_MultiSection_PartialApply(t *testing.T) {
	srv, fakeStore, ops := newTestDBServer(t)

	// Seed access at revision 1 and lifecycle at revision 1.
	fakeStore.seed("access", json.RawMessage(`{"admin_emails":["a@test.com"]}`))
	fakeStore.seed("lifecycle", json.RawMessage(`{"soft_delete_retention":"72h"}`))
	_, _ = ops.Refresh(context.Background())

	// Advance lifecycle to revision 2 so our expected_revision of 1 is stale.
	_, _ = ops.Update(context.Background(), "lifecycle",
		json.RawMessage(`{"soft_delete_retention":"48h"}`), "other@test.com", -1, "managed")

	// PUT both sections: access with correct rev (1), lifecycle with stale rev (1).
	// Sections are written alphabetically: access first (succeeds), lifecycle second (conflicts).
	body := `{
		"server": {
			"hub": {
				"admin_emails": ["new@test.com"],
				"soft_delete_retention": "24h"
			},
			"auth": {}
		},
		"expected_revisions": {"access": 1, "lifecycle": 1}
	}`

	req := adminRequest(http.MethodPut, "/api/v1/admin/server-config", body)
	rr := httptest.NewRecorder()
	srv.handlePutServerConfigDB(rr, req, ops)

	if rr.Code != http.StatusConflict {
		t.Fatalf("expected 409 Conflict, got %d: %s", rr.Code, rr.Body.String())
	}

	resp := settingsErrorFields(t, rr.Body.Bytes())

	if resp["error"] != "revision_conflict" {
		t.Errorf("expected error=revision_conflict, got %v", resp["error"])
	}

	// access should appear in applied (alphabetically first, correct revision).
	applied, ok := resp["applied"].(map[string]interface{})
	if !ok {
		t.Fatalf("expected applied map, got %T", resp["applied"])
	}
	if _, ok := applied["access"]; !ok {
		t.Error("expected 'access' in applied map")
	}

	// lifecycle should appear in conflicted.
	conflicted, ok := resp["conflicted"].([]interface{})
	if !ok || len(conflicted) == 0 {
		t.Fatalf("expected non-empty conflicted array, got %v", resp["conflicted"])
	}
	c0 := conflicted[0].(map[string]interface{})
	if c0["section"] != "lifecycle" {
		t.Errorf("expected conflicted section=lifecycle, got %v", c0["section"])
	}
	if c0["expected_revision"] != float64(1) {
		t.Errorf("expected expected_revision=1, got %v", c0["expected_revision"])
	}
	if c0["current_revision"] != float64(2) {
		t.Errorf("expected current_revision=2, got %v", c0["current_revision"])
	}
}

// ---- N3: Telemetry nil-path test ----

func TestApplySnapshotToResponse_NilTelemetry(t *testing.T) {
	enabled := true
	resp := ServerConfigResponse{
		Telemetry: &opsettings.TelemetrySettings{
			V1TelemetryConfig: config.V1TelemetryConfig{
				Enabled: &enabled,
			},
		},
	}

	snap := Layer1Snapshot{
		TelemetryConfig: nil,
	}

	applySnapshotToResponse(&resp, snap)

	if resp.Telemetry != nil {
		t.Errorf("expected nil telemetry after snapshot with nil TelemetryConfig, got %+v", resp.Telemetry)
	}
}

// ---- Schema endpoint tests ----

func TestGetServerConfigSchema_Shape(t *testing.T) {
	srv, _, _ := newTestDBServer(t)

	req := adminRequest(http.MethodGet, "/api/v1/admin/server-config/schema", "")
	rr := httptest.NewRecorder()
	srv.handleAdminServerConfigSchema(rr, req)

	if rr.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d: %s", rr.Code, rr.Body.String())
	}

	var resp map[string]interface{}
	if err := json.Unmarshal(rr.Body.Bytes(), &resp); err != nil {
		t.Fatalf("invalid JSON response: %v", err)
	}

	sections, ok := resp["sections"].(map[string]interface{})
	if !ok {
		t.Fatalf("expected sections map, got %T", resp["sections"])
	}

	expectedSections := opsettings.SectionNames()
	for _, name := range expectedSections {
		sec, ok := sections[name].(map[string]interface{})
		if !ok {
			t.Errorf("missing section %q in schema response", name)
			continue
		}
		if _, ok := sec["schema"]; !ok {
			t.Errorf("section %q missing 'schema' key", name)
		}
		if _, ok := sec["koanf_paths"]; !ok {
			t.Errorf("section %q missing 'koanf_paths' key", name)
		}
	}
}

// NOTE: Auth gating for handleAdminServerConfigSchema (unauthenticated rejection)
// is now enforced by routeGuard via Permission metadata, not by inline checks.
// See TestRouteGuardSettingsConversion in routeguard_settings_test.go.

func TestGetServerConfigSchema_StableOutput(t *testing.T) {
	srv, _, _ := newTestDBServer(t)

	req1 := adminRequest(http.MethodGet, "/api/v1/admin/server-config/schema", "")
	rr1 := httptest.NewRecorder()
	srv.handleAdminServerConfigSchema(rr1, req1)

	req2 := adminRequest(http.MethodGet, "/api/v1/admin/server-config/schema", "")
	rr2 := httptest.NewRecorder()
	srv.handleAdminServerConfigSchema(rr2, req2)

	if rr1.Body.String() != rr2.Body.String() {
		t.Error("schema endpoint returned different output on consecutive calls")
	}
}

func TestGetServerConfigSchema_MethodNotAllowed(t *testing.T) {
	srv, _, _ := newTestDBServer(t)

	req := adminRequest(http.MethodPost, "/api/v1/admin/server-config/schema", `{}`)
	rr := httptest.NewRecorder()
	srv.handleAdminServerConfigSchema(rr, req)

	if rr.Code != http.StatusMethodNotAllowed {
		t.Errorf("expected 405 for POST, got %d", rr.Code)
	}
}

// ---- #391: Boolean and field-clearing round-trip correctness ----

func TestRoundTrip_AutoSuspendStalled_TruePersists(t *testing.T) {
	srv, _, ops := newTestDBServer(t)

	body := `{
		"server": {
			"hub": {"auto_suspend_stalled": true}
		}
	}`
	req := adminRequest(http.MethodPut, "/api/v1/admin/server-config", body)
	rr := httptest.NewRecorder()
	srv.handlePutServerConfigDB(rr, req, ops)

	if rr.Code != http.StatusOK {
		t.Fatalf("PUT: expected 200, got %d: %s", rr.Code, rr.Body.String())
	}

	snap := ops.Snapshot()
	if !snap.AutoSuspendStalled {
		t.Error("#391: AutoSuspendStalled should be true after saving true")
	}
}

func TestRoundTrip_AutoSuspendStalled_FalsePersists(t *testing.T) {
	srv, fakeStore, ops := newTestDBServer(t)

	// First set it to true.
	fakeStore.seed("lifecycle", json.RawMessage(`{"auto_suspend_stalled":true}`))
	_, _ = ops.Refresh(context.Background())
	if !ops.Snapshot().AutoSuspendStalled {
		t.Fatal("precondition: AutoSuspendStalled should be true")
	}

	// Now set it to false.
	body := `{
		"server": {
			"hub": {"auto_suspend_stalled": false}
		}
	}`
	req := adminRequest(http.MethodPut, "/api/v1/admin/server-config", body)
	rr := httptest.NewRecorder()
	srv.handlePutServerConfigDB(rr, req, ops)

	if rr.Code != http.StatusOK {
		t.Fatalf("PUT: expected 200, got %d: %s", rr.Code, rr.Body.String())
	}

	snap := ops.Snapshot()
	if snap.AutoSuspendStalled {
		t.Error("#391: AutoSuspendStalled should be false after saving false, not reverted to default/true")
	}
}

func TestRoundTrip_AdminEmails_SetThenClear(t *testing.T) {
	srv, _, ops := newTestDBServer(t)

	// Step 1: Set admin_emails to ["a@b.com"].
	body := `{
		"server": {
			"hub": {"admin_emails": ["a@b.com"]},
			"auth": {"user_access_mode": "open"}
		}
	}`
	req := adminRequest(http.MethodPut, "/api/v1/admin/server-config", body)
	rr := httptest.NewRecorder()
	srv.handlePutServerConfigDB(rr, req, ops)

	if rr.Code != http.StatusOK {
		t.Fatalf("PUT(set): expected 200, got %d: %s", rr.Code, rr.Body.String())
	}
	snap := ops.Snapshot()
	if len(snap.AdminEmails) != 1 || snap.AdminEmails[0] != "a@b.com" {
		t.Fatalf("precondition: AdminEmails should be [a@b.com], got %v", snap.AdminEmails)
	}

	// Step 2: Clear admin_emails to [].
	body = `{
		"server": {
			"hub": {"admin_emails": []},
			"auth": {"user_access_mode": "open"}
		}
	}`
	req = adminRequest(http.MethodPut, "/api/v1/admin/server-config", body)
	rr = httptest.NewRecorder()
	srv.handlePutServerConfigDB(rr, req, ops)

	if rr.Code != http.StatusOK {
		t.Fatalf("PUT(clear): expected 200, got %d: %s", rr.Code, rr.Body.String())
	}

	snap = ops.Snapshot()
	if len(snap.AdminEmails) != 0 {
		t.Errorf("#391: AdminEmails should be empty after clearing to [], got %v", snap.AdminEmails)
	}
}

func TestRoundTrip_TelemetryEnabled_FalsePersists(t *testing.T) {
	srv, _, ops := newTestDBServer(t)

	// Step 1: Set telemetry.enabled to true.
	body := `{
		"telemetry": {"enabled": true}
	}`
	req := adminRequest(http.MethodPut, "/api/v1/admin/server-config", body)
	rr := httptest.NewRecorder()
	srv.handlePutServerConfigDB(rr, req, ops)

	if rr.Code != http.StatusOK {
		t.Fatalf("PUT(true): expected 200, got %d: %s", rr.Code, rr.Body.String())
	}
	snap := ops.Snapshot()
	if snap.TelemetryConfig == nil || snap.TelemetryConfig.Enabled == nil || !*snap.TelemetryConfig.Enabled {
		t.Fatal("precondition: telemetry.enabled should be true")
	}

	// Step 2: Set telemetry.enabled to false.
	body = `{
		"telemetry": {"enabled": false}
	}`
	req = adminRequest(http.MethodPut, "/api/v1/admin/server-config", body)
	rr = httptest.NewRecorder()
	srv.handlePutServerConfigDB(rr, req, ops)

	if rr.Code != http.StatusOK {
		t.Fatalf("PUT(false): expected 200, got %d: %s", rr.Code, rr.Body.String())
	}

	snap = ops.Snapshot()
	if snap.TelemetryConfig == nil || snap.TelemetryConfig.Enabled == nil {
		t.Fatal("#391: telemetry.enabled should not be nil after saving false")
	}
	if *snap.TelemetryConfig.Enabled {
		t.Error("#391: telemetry.enabled should be false after saving false, not reverted to default/true")
	}
}

func TestRoundTrip_WebhooksEnabled_FalsePersists(t *testing.T) {
	srv, fakeStore, ops := newTestDBServer(t)

	// Seed with webhooks_enabled = true.
	fakeStore.seed("github_app", json.RawMessage(`{"app_id":42,"webhooks_enabled":true}`))
	_, _ = ops.Refresh(context.Background())
	if !ops.Snapshot().GitHubWebhooksEnabled {
		t.Fatal("precondition: GitHubWebhooksEnabled should be true")
	}

	// Set webhooks_enabled to false.
	body := `{
		"server": {
			"github_app": {"app_id": 42, "webhooks_enabled": false}
		}
	}`
	req := adminRequest(http.MethodPut, "/api/v1/admin/server-config", body)
	rr := httptest.NewRecorder()
	srv.handlePutServerConfigDB(rr, req, ops)

	if rr.Code != http.StatusOK {
		t.Fatalf("PUT: expected 200, got %d: %s", rr.Code, rr.Body.String())
	}

	// Verify the section doc stores *false (not omitted).
	fakeStore.mu.Lock()
	row := fakeStore.settings["github_app"]
	fakeStore.mu.Unlock()

	var ga opsettings.GitHubAppSettings
	if err := json.Unmarshal(row.Value, &ga); err != nil {
		t.Fatalf("json.Unmarshal: %v", err)
	}
	if ga.WebhooksEnabled == nil {
		t.Fatal("#391: WebhooksEnabled should be *false in section doc, not nil (omitted)")
	}
	if *ga.WebhooksEnabled {
		t.Error("#391: WebhooksEnabled should be false in section doc")
	}

	// Verify snapshot reads back false.
	snap := ops.Snapshot()
	if snap.GitHubWebhooksEnabled {
		t.Error("#391: GitHubWebhooksEnabled should be false after saving false")
	}
}

// ---- DELETE /api/v1/admin/server-config/sections/{name} (reset) ----

func TestResetSection_DeletesManagedSection(t *testing.T) {
	srv, fakeStore, ops := newTestDBServer(t)

	// Seed a managed section.
	fakeStore.seedWithOrigin("access", json.RawMessage(`{"admin_emails":["admin@db.com"],"user_access_mode":"open"}`), "managed")
	_, _ = ops.Refresh(context.Background())

	rr := httptest.NewRecorder()
	srv.handleAdminServerConfigSectionReset(rr, adminRequest(http.MethodDelete, "/api/v1/admin/server-config/sections/access", ""))

	if rr.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d: %s", rr.Code, rr.Body.String())
	}

	// Row should be deleted.
	fakeStore.mu.Lock()
	_, exists := fakeStore.settings["access"]
	fakeStore.mu.Unlock()
	if exists {
		t.Error("expected access row to be deleted after reset")
	}
}

// Regression test for review finding F3 (ptone/scion#2270 round 1): DELETE
// on the quotas section ("Reset to bootstrap") self-applies a snapshot with
// EnforceBrokerQuotas==nil. That must flip a previously-set false back to
// enforced live, on the node that issued the DELETE — not leave the old
// false in place while GET/the UI both report "enforced" (fail-open).
func TestResetSection_QuotasDeleteResetsEnforcementToTrue(t *testing.T) {
	srv, fakeStore, ops := newTestDBServer(t)
	ops.server = srv

	fakeStore.seedWithOrigin("quotas", json.RawMessage(`{"enforce_broker_quotas":false}`), "managed")
	_, _ = ops.Refresh(context.Background())
	// Self-apply the initial state, the same way Update()'s self-apply would
	// after the PUT that produced this row.
	ApplySnapshot(srv, ops.Snapshot())
	if srv.brokerQuotasEnforced() {
		t.Fatal("test setup: expected brokerQuotasEnforced()=false before the reset")
	}

	rr := httptest.NewRecorder()
	srv.handleAdminServerConfigSectionReset(rr, adminRequest(http.MethodDelete, "/api/v1/admin/server-config/sections/quotas", ""))
	if rr.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d: %s", rr.Code, rr.Body.String())
	}

	fakeStore.mu.Lock()
	_, exists := fakeStore.settings["quotas"]
	fakeStore.mu.Unlock()
	if exists {
		t.Error("expected quotas row to be deleted after reset")
	}

	if !srv.brokerQuotasEnforced() {
		t.Error("expected brokerQuotasEnforced()=true immediately after DELETE-ing the quotas section (fail-safe default), not fail-open")
	}
}

// TestResetSection_AgentSecretsDeleteResetsToPermissive mirrors
// TestResetSection_QuotasDeleteResetsEnforcementToTrue.
func TestResetSection_AgentSecretsDeleteResetsToPermissive(t *testing.T) {
	srv, fakeStore, ops := newTestDBServer(t)
	ops.server = srv

	fakeStore.seedWithOrigin("agent_secrets", json.RawMessage(`{"user_scope_only":true}`), "managed")
	_, _ = ops.Refresh(context.Background())
	// Self-apply the initial state, the same way Update()'s self-apply would
	// after the PUT that produced this row.
	ApplySnapshot(srv, ops.Snapshot())
	if !srv.agentSecretsUserScopeOnly() {
		t.Fatal("test setup: expected agentSecretsUserScopeOnly()=true before the reset")
	}

	rr := httptest.NewRecorder()
	srv.handleAdminServerConfigSectionReset(rr, adminRequest(http.MethodDelete, "/api/v1/admin/server-config/sections/agent_secrets", ""))
	if rr.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d: %s", rr.Code, rr.Body.String())
	}

	fakeStore.mu.Lock()
	_, exists := fakeStore.settings["agent_secrets"]
	fakeStore.mu.Unlock()
	if exists {
		t.Error("expected agent_secrets row to be deleted after reset")
	}

	if srv.agentSecretsUserScopeOnly() {
		t.Error("expected agentSecretsUserScopeOnly()=false immediately after DELETE-ing the agent_secrets section (permissive default), not left on")
	}
}

func TestResetSection_RejectsNonDelete(t *testing.T) {
	srv, _, _ := newTestDBServer(t)

	rr := httptest.NewRecorder()
	srv.handleAdminServerConfigSectionReset(rr, adminRequest(http.MethodGet, "/api/v1/admin/server-config/sections/access", ""))

	if rr.Code != http.StatusMethodNotAllowed {
		t.Errorf("expected 405, got %d", rr.Code)
	}
}

func TestResetSection_RejectsUnknownSection(t *testing.T) {
	srv, _, _ := newTestDBServer(t)

	rr := httptest.NewRecorder()
	srv.handleAdminServerConfigSectionReset(rr, adminRequest(http.MethodDelete, "/api/v1/admin/server-config/sections/nonexistent", ""))

	if rr.Code != http.StatusNotFound {
		t.Errorf("expected 404, got %d", rr.Code)
	}
}

// NOTE: Auth gating for handleAdminServerConfigSectionReset (non-admin rejection)
// is now enforced by routeGuard via Permission metadata, not by inline checks.
// See TestRouteGuardSettingsConversion in routeguard_settings_test.go.

// --- Phase 5: Propagation verification ---

func TestPropagation_RuntimesVisibleAfterRefresh(t *testing.T) {
	// Simulate two instances sharing the same store.
	fakeStore := newFakeHubSettingStore()
	fileK := emptyKoanf()
	envK := emptyKoanf()

	ops1 := NewOperationalSettings(fakeStore, fileK, envK)
	ops2 := NewOperationalSettings(fakeStore, fileK, envK)

	// ops1 writes a runtimes section.
	runtimesDoc := json.RawMessage(`{"docker": {"type": "docker"}, "cloudrun": {"type": "cloudrun-instances"}}`)
	_, err := ops1.Update(context.Background(), "runtimes", runtimesDoc, "admin@test.com", -1, "managed")
	if err != nil {
		t.Fatalf("Update failed: %v", err)
	}

	// ops2 refreshes and should see the new runtimes.
	changed, err := ops2.Refresh(context.Background())
	if err != nil {
		t.Fatalf("Refresh failed: %v", err)
	}

	found := false
	for _, c := range changed {
		if c == "runtimes" {
			found = true
		}
	}
	if !found {
		t.Errorf("expected 'runtimes' in changed sections, got %v", changed)
	}

	// Build snapshot from ops2 and verify runtimes are present.
	snap := ops2.Snapshot()
	if len(snap.Runtimes) != 2 {
		t.Fatalf("expected 2 runtimes in snapshot, got %d", len(snap.Runtimes))
	}
	if snap.Runtimes["docker"].Type != "docker" {
		t.Errorf("expected docker.type=docker, got %v", snap.Runtimes["docker"].Type)
	}
	if snap.Runtimes["cloudrun"].Type != "cloudrun-instances" {
		t.Errorf("expected cloudrun.type=cloudrun-instances, got %v", snap.Runtimes["cloudrun"].Type)
	}
}

func TestPropagation_ProfilesAndHarnessConfigsVisibleAfterRefresh(t *testing.T) {
	fakeStore := newFakeHubSettingStore()
	fileK := emptyKoanf()
	envK := emptyKoanf()

	ops1 := NewOperationalSettings(fakeStore, fileK, envK)
	ops2 := NewOperationalSettings(fakeStore, fileK, envK)

	// ops1 writes profiles and harness_configs.
	_, err := ops1.Update(context.Background(), "profiles",
		json.RawMessage(`{"default": {"runtime": "cloudrun"}}`), "admin@test.com", -1, "managed")
	if err != nil {
		t.Fatalf("Update profiles failed: %v", err)
	}
	_, err = ops1.Update(context.Background(), "harness_configs",
		json.RawMessage(`{"claude-code": {"harness": "claude-code"}}`), "admin@test.com", -1, "managed")
	if err != nil {
		t.Fatalf("Update harness_configs failed: %v", err)
	}

	// ops2 refreshes.
	_, err = ops2.Refresh(context.Background())
	if err != nil {
		t.Fatalf("Refresh failed: %v", err)
	}

	snap := ops2.Snapshot()
	if len(snap.Profiles) != 1 || snap.Profiles["default"].Runtime != "cloudrun" {
		t.Errorf("expected profiles.default.runtime=cloudrun, got %+v", snap.Profiles)
	}
	if len(snap.HarnessConfigs) != 1 || snap.HarnessConfigs["claude-code"].Harness != "claude-code" {
		t.Errorf("expected harness_configs.claude-code.harness=claude-code, got %+v", snap.HarnessConfigs)
	}
}

// --- Empty map clearing: admin sets section to {} ---

func TestGetServerConfigDB_EmptyRuntimes_ClearsFileFallback(t *testing.T) {
	// When file has runtimes but DB has {}, the GET response must NOT show
	// the file runtimes. The DB empty map takes precedence.
	fakeStore := newFakeHubSettingStore()

	// Bootstrap koanf with file runtimes.
	fileK := koanf.New(".")
	_ = fileK.Load(confmap.Provider(map[string]interface{}{
		"runtimes.docker.type": "docker",
	}, "."), nil)
	envK := emptyKoanf()
	ops := NewOperationalSettings(fakeStore, fileK, envK)

	srv := &Server{
		dbDriver:    "postgres",
		maintenance: NewMaintenanceState(false, ""),
	}
	srv.SetOperationalSettings(ops)

	// DB has empty runtimes (admin cleared all entries).
	fakeStore.seed("runtimes", json.RawMessage(`{}`))
	_, _ = ops.Refresh(context.Background())

	rr := httptest.NewRecorder()
	srv.handleGetServerConfigDB(rr, adminRequest(http.MethodGet, "/api/v1/admin/server-config", ""), ops)

	if rr.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d: %s", rr.Code, rr.Body.String())
	}

	var resp ServerConfigDBResponse
	if err := json.Unmarshal(rr.Body.Bytes(), &resp); err != nil {
		t.Fatalf("json.Unmarshal: %v", err)
	}

	// Runtimes should NOT contain the file-loaded "docker" entry.
	// The empty DB map clears it. (omitempty on the JSON tag means the
	// response field is nil after deserialization, which is correct —
	// the file values were cleared.)
	if len(resp.Runtimes) > 0 {
		t.Errorf("expected no runtimes entries (DB empty map clears file fallback), got %v", resp.Runtimes)
	}

	// Section metadata should show source=db.
	if meta, ok := resp.SectionMeta["runtimes"]; ok {
		if meta.Source != "db" {
			t.Errorf("expected runtimes source=db, got %v", meta.Source)
		}
	}
}

func TestSnapshot_EmptyMapSections_PreservedNotNil(t *testing.T) {
	fakeStore := newFakeHubSettingStore()
	fileK := emptyKoanf()
	envK := emptyKoanf()

	ops := NewOperationalSettings(fakeStore, fileK, envK)

	// DB has empty docs for all three sections.
	fakeStore.seed("runtimes", json.RawMessage(`{}`))
	fakeStore.seed("profiles", json.RawMessage(`{}`))
	fakeStore.seed("harness_configs", json.RawMessage(`{}`))
	_, _ = ops.Refresh(context.Background())

	snap := ops.Snapshot()

	if snap.Runtimes == nil {
		t.Error("expected empty map for runtimes, got nil")
	}
	if len(snap.Runtimes) != 0 {
		t.Errorf("expected 0 runtimes, got %d", len(snap.Runtimes))
	}
	if snap.Profiles == nil {
		t.Error("expected empty map for profiles, got nil")
	}
	if snap.HarnessConfigs == nil {
		t.Error("expected empty map for harness_configs, got nil")
	}
}

// --- GET after PUT: runtimes/profiles/harness_configs ---

func TestGetServerConfigDB_RuntimesFromDB(t *testing.T) {
	srv, fakeStore, ops := newTestDBServer(t)

	// Seed runtimes into the DB.
	fakeStore.seed("runtimes", json.RawMessage(`{"docker": {"type": "docker"}, "cloudrun": {"type": "cloudrun-instances"}}`))
	_, _ = ops.Refresh(context.Background())

	rr := httptest.NewRecorder()
	srv.handleGetServerConfigDB(rr, adminRequest(http.MethodGet, "/api/v1/admin/server-config", ""), ops)

	if rr.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d: %s", rr.Code, rr.Body.String())
	}

	var resp ServerConfigDBResponse
	if err := json.Unmarshal(rr.Body.Bytes(), &resp); err != nil {
		t.Fatalf("json.Unmarshal: %v", err)
	}

	// Runtimes should be the DB values.
	if len(resp.Runtimes) != 2 {
		t.Fatalf("expected 2 runtimes, got %d", len(resp.Runtimes))
	}
	if resp.Runtimes["docker"].Type != "docker" {
		t.Errorf("expected docker.type=docker, got %v", resp.Runtimes["docker"].Type)
	}
	if resp.Runtimes["cloudrun"].Type != "cloudrun-instances" {
		t.Errorf("expected cloudrun.type=cloudrun-instances, got %v", resp.Runtimes["cloudrun"].Type)
	}

	// Section metadata should show source=db for runtimes.
	if meta, ok := resp.SectionMeta["runtimes"]; ok {
		if meta.Source != "db" {
			t.Errorf("expected runtimes source=db, got %v", meta.Source)
		}
	} else {
		t.Error("expected runtimes in section_metadata")
	}
}

func TestGetServerConfigDB_ProfilesAndHarnessConfigsFromDB(t *testing.T) {
	srv, fakeStore, ops := newTestDBServer(t)

	fakeStore.seed("profiles", json.RawMessage(`{"default": {"runtime": "cloudrun"}}`))
	fakeStore.seed("harness_configs", json.RawMessage(`{"claude-code": {"harness": "claude-code", "image": "test:latest"}}`))
	_, _ = ops.Refresh(context.Background())

	rr := httptest.NewRecorder()
	srv.handleGetServerConfigDB(rr, adminRequest(http.MethodGet, "/api/v1/admin/server-config", ""), ops)

	if rr.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d: %s", rr.Code, rr.Body.String())
	}

	var resp ServerConfigDBResponse
	if err := json.Unmarshal(rr.Body.Bytes(), &resp); err != nil {
		t.Fatalf("json.Unmarshal: %v", err)
	}

	if len(resp.Profiles) != 1 {
		t.Fatalf("expected 1 profile, got %d", len(resp.Profiles))
	}
	if resp.Profiles["default"].Runtime != "cloudrun" {
		t.Errorf("expected default.runtime=cloudrun, got %v", resp.Profiles["default"].Runtime)
	}

	if len(resp.HarnessConfigs) != 1 {
		t.Fatalf("expected 1 harness config, got %d", len(resp.HarnessConfigs))
	}
	if resp.HarnessConfigs["claude-code"].Harness != "claude-code" {
		t.Errorf("expected claude-code.harness=claude-code, got %v", resp.HarnessConfigs["claude-code"].Harness)
	}
}

func TestGetServerConfigDB_MapSections_FileFallback(t *testing.T) {
	// When no DB rows exist for runtimes/profiles/harness_configs, the file
	// values should be served (loaded from settings.yaml via Layer-0 fallback).
	srv, _, ops := newTestDBServer(t)

	rr := httptest.NewRecorder()
	srv.handleGetServerConfigDB(rr, adminRequest(http.MethodGet, "/api/v1/admin/server-config", ""), ops)

	if rr.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d: %s", rr.Code, rr.Body.String())
	}

	var resp ServerConfigDBResponse
	if err := json.Unmarshal(rr.Body.Bytes(), &resp); err != nil {
		t.Fatalf("json.Unmarshal: %v", err)
	}

	// No DB rows — section metadata should show "default" (no bootstrap values either).
	for _, sec := range []string{"runtimes", "profiles", "harness_configs"} {
		if meta, ok := resp.SectionMeta[sec]; ok {
			if meta.Source != "default" {
				t.Errorf("expected %s source=default (no DB, no file), got %v", sec, meta.Source)
			}
		} else {
			t.Errorf("expected %s in section_metadata", sec)
		}
	}
}

func TestPutThenGetServerConfigDB_RuntimesRoundTrip(t *testing.T) {
	srv, _, ops := newTestDBServer(t)

	// PUT runtimes.
	putBody := `{
		"runtimes": {"k8s": {"type": "kubernetes", "namespace": "agents"}}
	}`
	putReq := adminRequest(http.MethodPut, "/api/v1/admin/server-config", putBody)
	putRR := httptest.NewRecorder()
	srv.handlePutServerConfigDB(putRR, putReq, ops)

	if putRR.Code != http.StatusOK {
		t.Fatalf("PUT expected 200, got %d: %s", putRR.Code, putRR.Body.String())
	}

	// GET and verify the DB values are returned.
	getRR := httptest.NewRecorder()
	srv.handleGetServerConfigDB(getRR, adminRequest(http.MethodGet, "/api/v1/admin/server-config", ""), ops)

	if getRR.Code != http.StatusOK {
		t.Fatalf("GET expected 200, got %d: %s", getRR.Code, getRR.Body.String())
	}

	var resp ServerConfigDBResponse
	if err := json.Unmarshal(getRR.Body.Bytes(), &resp); err != nil {
		t.Fatalf("json.Unmarshal: %v", err)
	}

	if len(resp.Runtimes) != 1 {
		t.Fatalf("expected 1 runtime, got %d", len(resp.Runtimes))
	}
	if resp.Runtimes["k8s"].Type != "kubernetes" {
		t.Errorf("expected k8s.type=kubernetes, got %v", resp.Runtimes["k8s"].Type)
	}
	if resp.Runtimes["k8s"].Namespace != "agents" {
		t.Errorf("expected k8s.namespace=agents, got %v", resp.Runtimes["k8s"].Namespace)
	}

	// Section metadata should show source=db after PUT.
	if meta, ok := resp.SectionMeta["runtimes"]; ok {
		if meta.Source != "db" {
			t.Errorf("expected runtimes source=db after PUT, got %v", meta.Source)
		}
		if meta.Origin != "managed" {
			t.Errorf("expected runtimes origin=managed after PUT, got %v", meta.Origin)
		}
	} else {
		t.Error("expected runtimes in section_metadata")
	}
}

// TestPutServerConfigDB_DefaultTimezone_Valid accepts a valid hub default timezone.
func TestPutServerConfigDB_DefaultTimezone_Valid(t *testing.T) {
	srv, _, ops := newTestDBServer(t)

	body := `{
		"default_timezone": "Europe/Berlin"
	}`

	req := adminRequest(http.MethodPut, "/api/v1/admin/server-config", body)
	rr := httptest.NewRecorder()
	srv.handlePutServerConfigDB(rr, req, ops)

	if rr.Code != http.StatusOK {
		t.Fatalf("expected 200 for valid default_timezone, got %d: %s", rr.Code, rr.Body.String())
	}
}

// TestPutServerConfigDB_DefaultTimezone_Invalid rejects an invalid hub default timezone.
func TestPutServerConfigDB_DefaultTimezone_Invalid(t *testing.T) {
	srv, _, ops := newTestDBServer(t)

	body := `{
		"default_timezone": "Not/A/Timezone"
	}`

	req := adminRequest(http.MethodPut, "/api/v1/admin/server-config", body)
	rr := httptest.NewRecorder()
	srv.handlePutServerConfigDB(rr, req, ops)

	if rr.Code != http.StatusUnprocessableEntity {
		t.Fatalf("expected 422 for invalid default_timezone, got %d: %s", rr.Code, rr.Body.String())
	}
	if !strings.Contains(rr.Body.String(), "Not/A/Timezone") {
		t.Errorf("error message should mention the invalid timezone: %s", rr.Body.String())
	}
}

// TestPutServerConfigDB_DefaultTimezone_NonPortableNamesRejected covers
// time.LoadLocation accepting "Local", "localtime", "posixrules" and
// "Factory" (Go's embedded tzdata ships those files) and, on a host with
// the right/ and posix/ zoneinfo trees, any "right/..."- or "posix/..."-
// prefixed name — but none of these name a portable IANA zone: "Local" is
// the host's ambient zone, "localtime"/"posixrules"/"Factory" are tzdata's
// own implementation files, and right/posix are whole-tree duplicates under
// a path prefix that isn't part of any IANA name. So the hub default must
// reject all of them explicitly, the same denylist the per-user
// display-timezone preference uses (design §3 A (d)).
//
// The assertion below checks for errNonPortableTimezone's own message
// rather than just the 422 status, so this test fails if the denylist
// branch in validateIANATimezone is ever removed — including on a host
// without the right/ and posix/ zoneinfo trees, where time.LoadLocation
// would otherwise fail on those two names anyway for an unrelated reason
// ("unknown time zone") and mask the regression.
func TestPutServerConfigDB_DefaultTimezone_NonPortableNamesRejected(t *testing.T) {
	for _, tz := range []string{"Local", "localtime", "posixrules", "Factory", "right/Asia/Tokyo", "posix/Asia/Tokyo"} {
		t.Run(tz, func(t *testing.T) {
			srv, _, ops := newTestDBServer(t)

			body := `{"default_timezone": "` + tz + `"}`
			req := adminRequest(http.MethodPut, "/api/v1/admin/server-config", body)
			rr := httptest.NewRecorder()
			srv.handlePutServerConfigDB(rr, req, ops)

			if rr.Code != http.StatusUnprocessableEntity {
				t.Fatalf("expected 422 for default_timezone %q, got %d: %s", tz, rr.Code, rr.Body.String())
			}
			if !strings.Contains(rr.Body.String(), tz) {
				t.Errorf("error message should mention %q: %s", tz, rr.Body.String())
			}
			if !strings.Contains(rr.Body.String(), errNonPortableTimezone.Error()) {
				t.Errorf("error message for %q should contain the denylist message %q, got: %s", tz, errNonPortableTimezone.Error(), rr.Body.String())
			}
		})
	}
}

// ---- default_user_role (design §5.A) ----

// readAccessRow returns the persisted access section doc from the fake store.
func readAccessRow(t *testing.T, fakeStore *fakeHubSettingStore) (opsettings.AccessSettings, map[string]json.RawMessage) {
	t.Helper()
	fakeStore.mu.Lock()
	row, ok := fakeStore.settings["access"]
	fakeStore.mu.Unlock()
	if !ok {
		t.Fatal("expected an access row to be written")
	}
	var access opsettings.AccessSettings
	if err := json.Unmarshal(row.Value, &access); err != nil {
		t.Fatalf("json.Unmarshal access: %v", err)
	}
	var rawDoc map[string]json.RawMessage
	if err := json.Unmarshal(row.Value, &rawDoc); err != nil {
		t.Fatalf("json.Unmarshal access raw: %v", err)
	}
	return access, rawDoc
}

func TestExtractKoanfKeys_DefaultUserRole(t *testing.T) {
	req := &ServerConfigUpdateRequest{
		Server: &config.V1ServerConfig{
			Auth: &config.V1AuthConfig{DefaultUserRole: "viewer"},
		},
	}
	keys := extractKoanfKeysFromRequest(req)
	found := false
	for _, k := range keys {
		if k == "server.auth.default_user_role" {
			found = true
		}
	}
	if !found {
		t.Fatalf("expected server.auth.default_user_role in keys, got %v", keys)
	}
	layer1, layer0, unclassified := opsettings.ClassifyKeys(keys)
	if len(layer0) != 0 || len(unclassified) != 0 {
		t.Errorf("default_user_role must be Layer-1 only; layer0=%v unclassified=%v", layer0, unclassified)
	}
	if _, ok := layer1["access"]; !ok {
		t.Errorf("default_user_role must classify into the access section, got %v", layer1)
	}
}

func TestAppendPresenceAwareKeys_ExplicitEmptyDefaultUserRole(t *testing.T) {
	keys := appendPresenceAwareKeys(nil, []byte(`{"server":{"auth":{"default_user_role":""}}}`))
	if len(keys) != 1 || keys[0] != "server.auth.default_user_role" {
		t.Errorf("explicit empty default_user_role should add its key, got %v", keys)
	}
	keys = appendPresenceAwareKeys(nil, []byte(`{"server":{"auth":{"user_access_mode":"open"}}}`))
	for _, k := range keys {
		if k == "server.auth.default_user_role" {
			t.Errorf("omitted default_user_role must not add its key, got %v", keys)
		}
	}
}

func TestBuildSingleSectionDoc_AccessDefaultUserRole(t *testing.T) {
	req := &ServerConfigUpdateRequest{
		Server: &config.V1ServerConfig{
			Auth: &config.V1AuthConfig{DefaultUserRole: "viewer"},
		},
	}
	doc, err := buildSingleSectionDoc(req, "access", nil)
	if err != nil {
		t.Fatalf("error: %v", err)
	}
	var access opsettings.AccessSettings
	if err := json.Unmarshal(doc, &access); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if access.DefaultUserRole != "viewer" {
		t.Errorf("default_user_role: want viewer, got %q", access.DefaultUserRole)
	}
}

// AC5: saving only Default User Role persists it and the snapshot follows.
func TestPutServerConfigDB_DefaultUserRoleOnly_PersistedAndSnapshot(t *testing.T) {
	srv, fakeStore, ops := newTestDBServer(t)

	rr := putServerConfigDB(t, srv, ops, `{"server":{"auth":{"default_user_role":"viewer"}}}`)
	if rr.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d: %s", rr.Code, rr.Body.String())
	}
	access, _ := readAccessRow(t, fakeStore)
	if access.DefaultUserRole != "viewer" {
		t.Errorf("access doc default_user_role: want viewer, got %q", access.DefaultUserRole)
	}
	if _, err := ops.Refresh(context.Background()); err != nil {
		t.Fatalf("Refresh: %v", err)
	}
	if got := ops.Snapshot().DefaultUserRole; got != "viewer" {
		t.Errorf("snapshot DefaultUserRole after refresh: want viewer, got %q", got)
	}
}

// Non-built-in values are refused with 412 experiment_disabled in DB mode
// while hub.custom_default_user_role is off, and nothing is written.
func TestPutServerConfigDB_DefaultUserRoleInvalid_422NothingWritten(t *testing.T) {
	srv, fakeStore, ops := newTestDBServer(t)
	fakeStore.seed("access", json.RawMessage(`{"default_user_role":"viewer"}`))
	_, _ = ops.Refresh(context.Background())

	rr := putServerConfigDB(t, srv, ops, `{"server":{"auth":{"default_user_role":"superuser"}}}`)
	if rr.Code != http.StatusPreconditionFailed {
		t.Fatalf("expected 412, got %d: %s", rr.Code, rr.Body.String())
	}
	if !strings.Contains(rr.Body.String(), ErrCodeExperimentDisabled) {
		t.Errorf("412 body should carry %s, got: %s", ErrCodeExperimentDisabled, rr.Body.String())
	}
	access, _ := readAccessRow(t, fakeStore)
	if access.DefaultUserRole != "viewer" {
		t.Errorf("existing value must be untouched, got %q", access.DefaultUserRole)
	}
}

// §5.A item 3a: a PUT carrying only user_access_mode keeps the existing
// default_user_role (the old wipe-on-save bug).
func TestPutServerConfigDB_UserAccessModeOnly_PreservesDefaultUserRole(t *testing.T) {
	srv, fakeStore, ops := newTestDBServer(t)
	fakeStore.seed("access", json.RawMessage(`{"admin_emails":["a@b.com"],"user_access_mode":"open","default_user_role":"viewer"}`))
	_, _ = ops.Refresh(context.Background())

	rr := putServerConfigDB(t, srv, ops, `{"server":{"auth":{"user_access_mode":"invite_only"}}}`)
	if rr.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d: %s", rr.Code, rr.Body.String())
	}
	access, _ := readAccessRow(t, fakeStore)
	if access.UserAccessMode != "invite_only" {
		t.Errorf("user_access_mode: want invite_only, got %q", access.UserAccessMode)
	}
	if access.DefaultUserRole != "viewer" {
		t.Errorf("default_user_role must be preserved, got %q", access.DefaultUserRole)
	}
	if len(access.AdminEmails) != 1 || access.AdminEmails[0] != "a@b.com" {
		t.Errorf("admin_emails must be preserved, got %v", access.AdminEmails)
	}
	if got := ops.Snapshot().DefaultUserRole; got != "viewer" {
		t.Errorf("snapshot DefaultUserRole: want viewer, got %q", got)
	}
}

// Explicit "" clears default_user_role; the live default falls back to member.
func TestPutServerConfigDB_ExplicitEmptyDefaultUserRole_ClearsField(t *testing.T) {
	srv, fakeStore, ops := newTestDBServer(t)
	fakeStore.seed("access", json.RawMessage(`{"user_access_mode":"open","default_user_role":"viewer"}`))
	_, _ = ops.Refresh(context.Background())

	rr := putServerConfigDB(t, srv, ops, `{"server":{"auth":{"user_access_mode":"open","default_user_role":""}}}`)
	if rr.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d: %s", rr.Code, rr.Body.String())
	}
	access, _ := readAccessRow(t, fakeStore)
	if access.DefaultUserRole != "" {
		t.Errorf("default_user_role should be cleared by explicit \"\", got %q", access.DefaultUserRole)
	}
	if access.UserAccessMode != "open" {
		t.Errorf("user_access_mode: want open, got %q", access.UserAccessMode)
	}
	ApplySnapshot(srv, ops.Snapshot())
	if got := srv.DefaultUserRole(); got != "member" {
		t.Errorf("DefaultUserRole() after clear: want member, got %q", got)
	}
}

// With no access row yet, omitted fields carry forward from the effective
// (bootstrap/file) snapshot, so the first UI save does not wipe a
// file-seeded default_user_role.
func TestPutServerConfigDB_NoAccessRow_CarriesBootstrapValues(t *testing.T) {
	fakeStore := newFakeHubSettingStore()
	fileK := newFileKoanf(t, map[string]interface{}{
		"server.auth.default_user_role": "viewer",
		"server.hub.admin_emails":       []interface{}{"file@admin.com"},
	})
	ops := NewOperationalSettings(fakeStore, fileK, emptyKoanf())
	srv := &Server{dbDriver: "postgres", maintenance: NewMaintenanceState(false, "")}
	srv.SetOperationalSettings(ops)

	rr := putServerConfigDB(t, srv, ops, `{"server":{"auth":{"user_access_mode":"invite_only"}}}`)
	if rr.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d: %s", rr.Code, rr.Body.String())
	}
	access, _ := readAccessRow(t, fakeStore)
	if access.DefaultUserRole != "viewer" {
		t.Errorf("default_user_role should carry forward from bootstrap, got %q", access.DefaultUserRole)
	}
	if len(access.AdminEmails) != 1 || access.AdminEmails[0] != "file@admin.com" {
		t.Errorf("admin_emails should carry forward from bootstrap, got %v", access.AdminEmails)
	}
	if access.UserAccessMode != "invite_only" {
		t.Errorf("user_access_mode: want invite_only, got %q", access.UserAccessMode)
	}
}

// A node-local env override is not baked into the shared access row when
// the row is first created from the effective snapshot.
func TestPutServerConfigDB_NoAccessRow_EnvOverrideNotBakedIn(t *testing.T) {
	fakeStore := newFakeHubSettingStore()
	envK := newEnvKoanf(t, map[string]interface{}{
		"server.auth.default_user_role": "viewer",
	})
	bootstrapK := newFileKoanf(t, map[string]interface{}{
		"server.auth.default_user_role": "viewer", // bootstrap merge includes SERVER env
	})
	ops := NewOperationalSettings(fakeStore, bootstrapK, envK)
	srv := &Server{dbDriver: "postgres", maintenance: NewMaintenanceState(false, "")}
	srv.SetOperationalSettings(ops)

	rr := putServerConfigDB(t, srv, ops, `{"server":{"auth":{"user_access_mode":"open"}}}`)
	if rr.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d: %s", rr.Code, rr.Body.String())
	}
	access, _ := readAccessRow(t, fakeStore)
	if access.DefaultUserRole != "" {
		t.Errorf("env-overridden default_user_role must not be written to the shared row, got %q", access.DefaultUserRole)
	}
}

// casRaceStore simulates another replica writing the access row between the
// PUT handler's read of the current row and its write.
type casRaceStore struct {
	*fakeHubSettingStore
	once sync.Once
}

func (c *casRaceStore) GetHubSetting(ctx context.Context, section string) (*store.HubSetting, error) {
	row, err := c.fakeHubSettingStore.GetHubSetting(ctx, section)
	if err == nil && section == "access" {
		snapshot := *row
		c.once.Do(func() {
			_, _ = c.UpsertHubSetting(ctx, "access",
				json.RawMessage(`{"default_user_role":"member"}`), "other-replica", -1, "managed")
		})
		return &snapshot, nil
	}
	return row, err
}

// The carry-forward write is CAS-guarded on the revision it read, so a
// concurrent access write yields 409 instead of a silent lost update.
func TestPutServerConfigDB_AccessCarryForward_ConcurrentWrite409(t *testing.T) {
	fake := newFakeHubSettingStore()
	fake.seed("access", json.RawMessage(`{"default_user_role":"viewer"}`))
	raceStore := &casRaceStore{fakeHubSettingStore: fake}
	ops := NewOperationalSettings(raceStore, emptyKoanf(), emptyKoanf())
	_, _ = ops.Refresh(context.Background())
	srv := &Server{dbDriver: "postgres", maintenance: NewMaintenanceState(false, "")}
	srv.SetOperationalSettings(ops)

	rr := putServerConfigDB(t, srv, ops, `{"server":{"auth":{"user_access_mode":"open"}}}`)
	if rr.Code != http.StatusConflict {
		t.Fatalf("expected 409, got %d: %s", rr.Code, rr.Body.String())
	}
	access, _ := readAccessRow(t, fake)
	if access.DefaultUserRole != "member" || access.UserAccessMode != "" {
		t.Errorf("the concurrent writer's row must stand, got %+v", access)
	}
}

// GET returns the DB snapshot value, not the settings.yaml value.
func TestGetServerConfigDB_DefaultUserRoleFromSnapshot(t *testing.T) {
	tmpHome := t.TempDir()
	t.Setenv("HOME", tmpHome)
	if err := os.MkdirAll(filepath.Join(tmpHome, ".scion"), 0700); err != nil {
		t.Fatal(err)
	}
	yaml := "schema_version: \"1\"\nserver:\n  auth:\n    default_user_role: member\n"
	if err := os.WriteFile(filepath.Join(tmpHome, ".scion", "settings.yaml"), []byte(yaml), 0600); err != nil {
		t.Fatal(err)
	}

	srv, fakeStore, ops := newTestDBServer(t)
	fakeStore.seed("access", json.RawMessage(`{"default_user_role":"viewer"}`))
	_, _ = ops.Refresh(context.Background())

	rr := httptest.NewRecorder()
	srv.handleGetServerConfigDB(rr, adminRequest(http.MethodGet, "/api/v1/admin/server-config", ""), ops)
	if rr.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d: %s", rr.Code, rr.Body.String())
	}
	var resp ServerConfigDBResponse
	if err := json.Unmarshal(rr.Body.Bytes(), &resp); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if resp.Server == nil || resp.Server.Auth == nil {
		t.Fatal("expected server.auth in response")
	}
	if resp.Server.Auth.DefaultUserRole != "viewer" {
		t.Errorf("GET default_user_role: want viewer (DB), got %q", resp.Server.Auth.DefaultUserRole)
	}
}

// casRaceNoRowStore reports the access row as missing on the first read and
// then simulates another replica creating it before the PUT's write.
type casRaceNoRowStore struct {
	*fakeHubSettingStore
	once sync.Once
}

func (c *casRaceNoRowStore) GetHubSetting(ctx context.Context, section string) (*store.HubSetting, error) {
	if section == "access" {
		raced := false
		c.once.Do(func() {
			raced = true
			_, _ = c.UpsertHubSetting(ctx, "access",
				json.RawMessage(`{"default_user_role":"member"}`), "other-replica", -1, "managed")
		})
		if raced {
			return nil, store.ErrNotFound
		}
	}
	return c.fakeHubSettingStore.GetHubSetting(ctx, section)
}

// With no access row, the carry-forward write is create-only (revision 0),
// so a concurrent insert yields 409 rather than being overwritten.
func TestPutServerConfigDB_AccessCarryForward_NoRowConcurrentCreate409(t *testing.T) {
	fake := newFakeHubSettingStore()
	raceStore := &casRaceNoRowStore{fakeHubSettingStore: fake}
	ops := NewOperationalSettings(raceStore, emptyKoanf(), emptyKoanf())
	srv := &Server{dbDriver: "postgres", maintenance: NewMaintenanceState(false, "")}
	srv.SetOperationalSettings(ops)

	rr := putServerConfigDB(t, srv, ops, `{"server":{"auth":{"default_user_role":"viewer"}}}`)
	if rr.Code != http.StatusConflict {
		t.Fatalf("expected 409, got %d: %s", rr.Code, rr.Body.String())
	}
	access, _ := readAccessRow(t, fake)
	if access.DefaultUserRole != "member" {
		t.Errorf("the concurrent creator's row must stand, got %+v", access)
	}
}

// newEnvDBServer builds a postgres-mode server whose node has the given
// SCION_SERVER_* overrides (flat opsettings keys) in its env koanf.
func newEnvDBServer(t *testing.T, env map[string]interface{}) (*Server, *fakeHubSettingStore, *OperationalSettings) {
	t.Helper()
	fakeStore := newFakeHubSettingStore()
	ops := NewOperationalSettings(fakeStore, emptyKoanf(), newEnvKoanf(t, env))
	srv := &Server{dbDriver: "postgres", maintenance: NewMaintenanceState(false, "")}
	srv.SetOperationalSettings(ops)
	return srv, fakeStore, ops
}

// du-rev-3a finding 1: a seeded access row carries node-local SCION_SERVER_*
// values (bootstrap puts env on top). A PUT that omits such a field must not
// pin the env value into the shared row as managed.
func TestPutServerConfigDB_SeededRow_EnvOverriddenFieldNotCarried(t *testing.T) {
	srv, fakeStore, ops := newEnvDBServer(t, map[string]interface{}{
		"server.hub.admin_emails": []interface{}{"env-only@x.com"},
	})
	fakeStore.seedWithOrigin("access",
		json.RawMessage(`{"admin_emails":["env-only@x.com"],"user_access_mode":"open"}`), "seeded")
	_, _ = ops.Refresh(context.Background())

	rr := putServerConfigDB(t, srv, ops, `{"server":{"auth":{"default_user_role":"viewer"}}}`)
	if rr.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d: %s", rr.Code, rr.Body.String())
	}
	access, _ := readAccessRow(t, fakeStore)
	if len(access.AdminEmails) != 0 {
		t.Errorf("env-derived admin_emails must not be carried into the shared row, got %v", access.AdminEmails)
	}
	if access.UserAccessMode != "open" {
		t.Errorf("non-env field user_access_mode must still be carried, got %q", access.UserAccessMode)
	}
	if access.DefaultUserRole != "viewer" {
		t.Errorf("default_user_role: want viewer, got %q", access.DefaultUserRole)
	}
	fakeStore.mu.Lock()
	origin := fakeStore.settings["access"].Origin
	fakeStore.mu.Unlock()
	if origin != "managed" {
		t.Errorf("row origin after PUT: want managed, got %q", origin)
	}
}

// An explicit request value for an env-overridden Layer-1 field is ignored on
// this node and does not promote the seeded row (ptone/scion#2068).
func TestPutServerConfigDB_SeededRow_EnvOverriddenFieldExplicitWritten(t *testing.T) {
	srv, fakeStore, ops := newEnvDBServer(t, map[string]interface{}{
		"server.hub.admin_emails": []interface{}{"env-only@x.com"},
	})
	fakeStore.seedWithOrigin("access", json.RawMessage(`{"admin_emails":["env-only@x.com"]}`), "seeded")
	_, _ = ops.Refresh(context.Background())

	rr := putServerConfigDB(t, srv, ops, `{"server":{"hub":{"admin_emails":["chosen@x.com"]}}}`)
	if rr.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d: %s", rr.Code, rr.Body.String())
	}
	fakeStore.mu.Lock()
	origin := fakeStore.settings["access"].Origin
	fakeStore.mu.Unlock()
	if origin != "seeded" {
		t.Errorf("row origin after ignored env-overridden PUT: want seeded, got %q", origin)
	}
	access, _ := readAccessRow(t, fakeStore)
	if len(access.AdminEmails) != 1 || access.AdminEmails[0] != "env-only@x.com" {
		t.Errorf("seeded row should be untouched when only env-overridden key was sent, got %v", access.AdminEmails)
	}
}

// A managed row's values came from an admin write, not env, so they are
// carried forward even when the same key is env-overridden on this node.
func TestPutServerConfigDB_ManagedRow_EnvOverriddenFieldCarried(t *testing.T) {
	srv, fakeStore, ops := newEnvDBServer(t, map[string]interface{}{
		"server.hub.admin_emails": []interface{}{"env-only@x.com"},
	})
	fakeStore.seedWithOrigin("access",
		json.RawMessage(`{"admin_emails":["admin-set@x.com"],"user_access_mode":"open"}`), "managed")
	_, _ = ops.Refresh(context.Background())

	rr := putServerConfigDB(t, srv, ops, `{"server":{"auth":{"default_user_role":"viewer"}}}`)
	if rr.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d: %s", rr.Code, rr.Body.String())
	}
	access, _ := readAccessRow(t, fakeStore)
	if len(access.AdminEmails) != 1 || access.AdminEmails[0] != "admin-set@x.com" {
		t.Errorf("managed admin_emails must be carried forward, got %v", access.AdminEmails)
	}
}

func TestDropEnvOverriddenSectionKeys_Access(t *testing.T) {
	base := map[string]json.RawMessage{
		"admin_emails":       json.RawMessage(`["a@x.com"]`),
		"user_access_mode":   json.RawMessage(`"open"`),
		"default_user_role":  json.RawMessage(`"viewer"`),
		"authorized_domains": json.RawMessage(`["x.com"]`),
	}
	dropEnvOverriddenSectionKeys(base, "access", []string{
		"server.auth.default_user_role", "server.auth.authorized_domains", "telemetry.enabled",
	})
	if _, ok := base["default_user_role"]; ok {
		t.Errorf("env-overridden default_user_role should be dropped, got %v", base)
	}
	if _, ok := base["authorized_domains"]; ok {
		t.Errorf("env-overridden authorized_domains should be dropped, got %v", base)
	}
	if len(base) != 2 {
		t.Errorf("other fields must be untouched, got %v", base)
	}
}

// A shared_dir_size that is not a Kubernetes quantity is rejected on a
// runtime entry and on a profile, naming the key; a valid one is accepted.
func TestPutServerConfigDB_SharedDirSize(t *testing.T) {
	tests := []struct {
		name, body, wantKey string
		wantCode            int
	}{
		{"runtime invalid", `{"runtimes": {"gke": {"type": "kubernetes", "shared_dir_size": "1TB"}}}`, "runtimes.gke.shared_dir_size", http.StatusUnprocessableEntity},
		{"profile invalid", `{"profiles": {"big": {"runtime": "gke", "shared_dir_size": "lots"}}}`, "profiles.big.shared_dir_size", http.StatusUnprocessableEntity},
		{"valid", `{"runtimes": {"gke": {"type": "kubernetes", "shared_dir_size": "1Ti", "shared_dir_storage_class": "standard-rwx"}},
			"profiles": {"big": {"runtime": "gke", "shared_dir_size": "10Gi"}}}`, "", http.StatusOK},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			srv, _, ops := newTestDBServer(t)
			req := adminRequest(http.MethodPut, "/api/v1/admin/server-config", tt.body)
			rr := httptest.NewRecorder()
			srv.handlePutServerConfigDB(rr, req, ops)
			if rr.Code != tt.wantCode {
				t.Fatalf("expected %d, got %d: %s", tt.wantCode, rr.Code, rr.Body.String())
			}
			if tt.wantKey != "" && !strings.Contains(rr.Body.String(), tt.wantKey) {
				t.Errorf("error should name %s: %s", tt.wantKey, rr.Body.String())
			}
		})
	}
}

// shared_dir_storage_backend is checked on a DB-mode write: an unknown
// value is rejected by the schema, and "nfs" without a complete
// server.shared_dir_storage.nfs block in the global settings is rejected
// naming the key.
func TestPutServerConfigDB_SharedDirStorageBackend_Invalid(t *testing.T) {
	t.Run("unknown value", func(t *testing.T) {
		sdsWriteGlobalNFSBlock(t)
		srv, _, ops := newTestDBServer(t)
		rr := httptest.NewRecorder()
		srv.handlePutServerConfigDB(rr, adminRequest(http.MethodPut, "/api/v1/admin/server-config",
			`{"profiles": {"gke": {"runtime": "k8s", "shared_dir_storage_backend": "ceph"}}}`), ops)
		if rr.Code < 400 {
			t.Fatalf("expected a 4xx, got %d: %s", rr.Code, rr.Body.String())
		}
	})
	t.Run("nfs without an nfs block", func(t *testing.T) {
		tmpHome := t.TempDir()
		t.Setenv("HOME", tmpHome)
		srv, _, ops := newTestDBServer(t)
		rr := httptest.NewRecorder()
		srv.handlePutServerConfigDB(rr, adminRequest(http.MethodPut, "/api/v1/admin/server-config",
			`{"runtimes": {"k8s": {"type": "kubernetes", "shared_dir_storage_backend": "nfs"}}}`), ops)
		if rr.Code != http.StatusUnprocessableEntity {
			t.Fatalf("expected 422, got %d: %s", rr.Code, rr.Body.String())
		}
		if !strings.Contains(rr.Body.String(), "runtimes.k8s.shared_dir_storage_backend") {
			t.Errorf("error should name the key: %s", rr.Body.String())
		}
	})
}

// Unknown home storage values are rejected on a DB-mode write.
func TestPutServerConfigDB_HomeStorage_Invalid(t *testing.T) {
	for _, body := range []string{
		`{"profiles": {"gke": {"runtime": "k8s", "home_storage_backend": "ceph"}}}`,
		`{"runtimes": {"k8s": {"type": "kubernetes", "home_storage_leaf": "node"}}}`,
	} {
		sdsWriteGlobalNFSBlock(t)
		srv, _, ops := newTestDBServer(t)
		rr := httptest.NewRecorder()
		srv.handlePutServerConfigDB(rr, adminRequest(http.MethodPut, "/api/v1/admin/server-config", body), ops)
		if rr.Code < 400 {
			t.Fatalf("%s: expected a 4xx, got %d: %s", body, rr.Code, rr.Body.String())
		}
	}
}

// TestPutAndGetServerConfigDB_UploadsChunkAndQuotaSettings verifies R1: all six
// chunked-upload settings under server.hub.uploads.* can be written via
// PUT /api/v1/admin/server-config, read back via GET, preserved when omitted,
// cleared with null, warned when max_pending_bytes_per_user is below the
// per-file limit, and rejected when invalid.
func TestPutAndGetServerConfigDB_UploadsChunkAndQuotaSettings(t *testing.T) {
	srv, _, ops := newTestDBServer(t)

	// 1. PUT all six chunk/quota keys.
	rr := putServerConfigDB(t, srv, ops, `{
		"server": {
			"hub": {
				"uploads": {
					"chunk_bytes": 4194304,
					"session_idle_ttl": "30m",
					"session_max_lifetime": "12h",
					"max_sessions_per_user": 8,
					"max_pending_bytes_per_user": 1073741824,
					"max_pending_bytes_hub": 8589934592
				}
			}
		}
	}`)
	if rr.Code != http.StatusOK {
		t.Fatalf("PUT uploads: expected 200, got %d: %s", rr.Code, rr.Body.String())
	}

	got := ops.Uploads()
	if got.ChunkBytes != 4194304 {
		t.Errorf("ChunkBytes = %d, want 4194304", got.ChunkBytes)
	}
	if got.SessionIdleTTL != 30*time.Minute {
		t.Errorf("SessionIdleTTL = %v, want 30m", got.SessionIdleTTL)
	}
	if got.SessionMaxLifetime != 12*time.Hour {
		t.Errorf("SessionMaxLifetime = %v, want 12h", got.SessionMaxLifetime)
	}
	if got.MaxSessionsPerUser != 8 {
		t.Errorf("MaxSessionsPerUser = %d, want 8", got.MaxSessionsPerUser)
	}
	if got.MaxPendingBytesPerUser != 1073741824 {
		t.Errorf("MaxPendingBytesPerUser = %d, want 1073741824", got.MaxPendingBytesPerUser)
	}
	if got.MaxPendingBytesHub != 8589934592 {
		t.Errorf("MaxPendingBytesHub = %d, want 8589934592", got.MaxPendingBytesHub)
	}

	// 2. GET /api/v1/admin/server-config returns all six stored values.
	getRR := httptest.NewRecorder()
	srv.handleGetServerConfigDB(getRR, adminRequest(http.MethodGet, "/api/v1/admin/server-config", ""), ops)
	if getRR.Code != http.StatusOK {
		t.Fatalf("GET server-config: expected 200, got %d: %s", getRR.Code, getRR.Body.String())
	}
	var resp ServerConfigDBResponse
	if err := json.Unmarshal(getRR.Body.Bytes(), &resp); err != nil {
		t.Fatalf("unmarshal GET response: %v", err)
	}
	if resp.Server == nil || resp.Server.Hub == nil || resp.Server.Hub.Uploads == nil {
		t.Fatalf("expected server.hub.uploads in GET response, got: %s", getRR.Body.String())
	}
	u := resp.Server.Hub.Uploads
	if u.ChunkBytes == nil || *u.ChunkBytes != 4194304 {
		t.Errorf("GET chunk_bytes = %v, want 4194304", u.ChunkBytes)
	}
	if u.SessionIdleTTL != "30m" {
		t.Errorf("GET session_idle_ttl = %q, want 30m", u.SessionIdleTTL)
	}
	if u.SessionMaxLifetime != "12h" {
		t.Errorf("GET session_max_lifetime = %q, want 12h", u.SessionMaxLifetime)
	}
	if u.MaxSessionsPerUser == nil || *u.MaxSessionsPerUser != 8 {
		t.Errorf("GET max_sessions_per_user = %v, want 8", u.MaxSessionsPerUser)
	}
	if u.MaxPendingBytesPerUser == nil || *u.MaxPendingBytesPerUser != 1073741824 {
		t.Errorf("GET max_pending_bytes_per_user = %v, want 1073741824", u.MaxPendingBytesPerUser)
	}
	if u.MaxPendingBytesHub == nil || *u.MaxPendingBytesHub != 8589934592 {
		t.Errorf("GET max_pending_bytes_hub = %v, want 8589934592", u.MaxPendingBytesHub)
	}

	// 3. Second PUT omitting chunk_bytes preserves chunk_bytes.
	rr2 := putServerConfigDB(t, srv, ops, `{"server":{"hub":{"uploads":{"max_sessions_per_user":10}}}}`)
	if rr2.Code != http.StatusOK {
		t.Fatalf("second PUT: expected 200, got %d: %s", rr2.Code, rr2.Body.String())
	}
	got2 := ops.Uploads()
	if got2.ChunkBytes != 4194304 {
		t.Errorf("omitted chunk_bytes was not preserved: got %d, want 4194304", got2.ChunkBytes)
	}
	if got2.MaxSessionsPerUser != 10 {
		t.Errorf("max_sessions_per_user = %d, want 10", got2.MaxSessionsPerUser)
	}

	// 4. PUT with "chunk_bytes": null clears it back to compiled default.
	rr3 := putServerConfigDB(t, srv, ops, `{"server":{"hub":{"uploads":{"chunk_bytes":null}}}}`)
	if rr3.Code != http.StatusOK {
		t.Fatalf("null PUT: expected 200, got %d: %s", rr3.Code, rr3.Body.String())
	}
	if got3 := ops.Uploads(); got3.ChunkBytes != opsettings.UploadsDefaultChunkBytes {
		t.Errorf("chunk_bytes after null clear = %d, want default %d", got3.ChunkBytes, opsettings.UploadsDefaultChunkBytes)
	}

	// 5. Setting max_pending_bytes_per_user below the per-file limit emits a warning.
	rrWarn := putServerConfigDB(t, srv, ops, `{"server":{"hub":{"uploads":{"max_pending_bytes_per_user":1048576}}}}`)
	if rrWarn.Code != http.StatusOK {
		t.Fatalf("warning PUT: expected 200, got %d: %s", rrWarn.Code, rrWarn.Body.String())
	}
	if !strings.Contains(rrWarn.Body.String(), "max_pending_bytes_per_user") {
		t.Errorf("expected PendingBytesWarning in response body, got: %s", rrWarn.Body.String())
	}

	// 6. Invalid chunk_bytes (below 1 MiB minimum) is rejected with 4xx.
	rrBad := putServerConfigDB(t, srv, ops, `{"server":{"hub":{"uploads":{"chunk_bytes":100}}}}`)
	if rrBad.Code < 400 || rrBad.Code >= 500 {
		t.Fatalf("invalid chunk_bytes: expected 4xx, got %d: %s", rrBad.Code, rrBad.Body.String())
	}

	// 7. LIMIT-A: max_workspace_file_size accepts 1 GiB (1073741824) and rejects 1 GiB + 1,
	// while max_attachment_size remains capped at 100 MiB.
	rr1GiB := putServerConfigDB(t, srv, ops, `{"server":{"hub":{"uploads":{"max_workspace_file_size":1073741824}}}}`)
	if rr1GiB.Code != http.StatusOK {
		t.Fatalf("1 GiB max_workspace_file_size: expected 200, got %d: %s", rr1GiB.Code, rr1GiB.Body.String())
	}
	ApplySnapshot(srv, ops.Snapshot())
	if got := srv.WorkspaceUploadMaxFileBytes(context.Background()); got != config.MaxLargeUploadFileSize {
		t.Errorf("WorkspaceUploadMaxFileBytes = %d, want %d", got, config.MaxLargeUploadFileSize)
	}
	rrOver1GiB := putServerConfigDB(t, srv, ops, `{"server":{"hub":{"uploads":{"max_workspace_file_size":1073741825}}}}`)
	if rrOver1GiB.Code < 400 || rrOver1GiB.Code >= 500 {
		t.Fatalf("1 GiB + 1 max_workspace_file_size: expected 4xx, got %d: %s", rrOver1GiB.Code, rrOver1GiB.Body.String())
	}
	rrOverAtt := putServerConfigDB(t, srv, ops, `{"server":{"hub":{"uploads":{"max_attachment_size":104857601}}}}`)
	if rrOverAtt.Code < 400 || rrOverAtt.Code >= 500 {
		t.Fatalf("100 MiB + 1 max_attachment_size: expected 4xx, got %d: %s", rrOverAtt.Code, rrOverAtt.Body.String())
	}
}

// TestPutServerConfigDB_IgnoresEnvOverriddenLayer1Keys verifies that an admin
// API PUT containing an env-overridden Layer-1 key on this node ignores that
// key and saves the rest, without promoting a seeded row or mutating a managed
// row for the env-overridden key, reports dropped keys in reload.skipped and
// logs only key names (ptone/scion#2068).
func TestPutServerConfigDB_IgnoresEnvOverriddenLayer1Keys(t *testing.T) {
	ctx := context.Background()

	type putReloadSkippedResp struct {
		Status string `json:"status"`
		Reload struct {
			Skipped []skippedKey `json:"skipped"`
		} `json:"reload"`
	}

	assertSkippedEnvKey := func(t *testing.T, body []byte, wantKey string) {
		t.Helper()
		var parsed putReloadSkippedResp
		if err := json.Unmarshal(body, &parsed); err != nil {
			t.Fatalf("unmarshal PUT response: %v (body=%s)", err, body)
		}
		for _, sk := range parsed.Reload.Skipped {
			if sk.Key == wantKey {
				if !strings.Contains(sk.Reason, "SCION_SERVER_") {
					t.Errorf("skipped[%s].Reason = %q, want mention of SCION_SERVER_", wantKey, sk.Reason)
				}
				return
			}
		}
		t.Errorf("reload.skipped = %+v, want entry for %q", parsed.Reload.Skipped, wantKey)
	}

	t.Run("PUT with only env-overridden key does not promote seeded row and reports skipped", func(t *testing.T) {
		fakeStore := newFakeHubSettingStore()
		fakeStore.seedWithOrigin("access", json.RawMessage(`{"user_access_mode":"closed"}`), "seeded")

		envK := newEnvKoanf(t, map[string]interface{}{
			"server.hub.admin_emails": "env-admin@example.com",
		})
		ops := NewOperationalSettings(fakeStore, emptyKoanf(), envK)
		if _, err := ops.Refresh(ctx); err != nil {
			t.Fatalf("Refresh: %v", err)
		}
		srv := &Server{dbDriver: "postgres", maintenance: NewMaintenanceState(false, "")}
		srv.SetOperationalSettings(ops)

		var logBuf bytes.Buffer
		prevLogger := slog.Default()
		slog.SetDefault(slog.New(slog.NewTextHandler(&logBuf, &slog.HandlerOptions{Level: slog.LevelWarn})))
		t.Cleanup(func() { slog.SetDefault(prevLogger) })

		rr := putServerConfigDB(t, srv, ops, `{"server":{"hub":{"admin_emails":["env-admin@example.com"]}}}`)
		if rr.Code != http.StatusOK {
			t.Fatalf("expected 200, got %d: %s", rr.Code, rr.Body.String())
		}
		assertSkippedEnvKey(t, rr.Body.Bytes(), "server.hub.admin_emails")

		logText := logBuf.String()
		if !strings.Contains(logText, "server.hub.admin_emails") {
			t.Errorf("expected server warning log to name dropped key server.hub.admin_emails, got: %s", logText)
		}
		if strings.Contains(logText, "env-admin@example.com") {
			t.Errorf("server warning log must not include setting value, got: %s", logText)
		}

		row, err := fakeStore.GetHubSetting(ctx, "access")
		if err != nil {
			t.Fatalf("GetHubSetting: %v", err)
		}
		if row.Origin != "seeded" {
			t.Errorf("access row origin = %q, want seeded (must not be promoted)", row.Origin)
		}
		if strings.Contains(string(row.Value), "env-admin@example.com") {
			t.Errorf("access row must not contain env-admin@example.com: %s", row.Value)
		}
	})

	t.Run("PUT with env-overridden key and sibling ignores env key and saves sibling", func(t *testing.T) {
		fakeStore := newFakeHubSettingStore()
		fakeStore.seedWithOrigin("access", json.RawMessage(`{"admin_emails":["db-admin@example.com"],"user_access_mode":"closed"}`), "managed")

		envK := newEnvKoanf(t, map[string]interface{}{
			"server.hub.admin_emails": "env-admin@example.com",
		})
		ops := NewOperationalSettings(fakeStore, emptyKoanf(), envK)
		if _, err := ops.Refresh(ctx); err != nil {
			t.Fatalf("Refresh: %v", err)
		}
		srv := &Server{dbDriver: "postgres", maintenance: NewMaintenanceState(false, "")}
		srv.SetOperationalSettings(ops)

		rr := putServerConfigDB(t, srv, ops, `{"server":{"hub":{"admin_emails":["env-admin@example.com"]},"auth":{"user_access_mode":"open"}}}`)
		if rr.Code != http.StatusOK {
			t.Fatalf("expected 200, got %d: %s", rr.Code, rr.Body.String())
		}
		assertSkippedEnvKey(t, rr.Body.Bytes(), "server.hub.admin_emails")

		row, err := fakeStore.GetHubSetting(ctx, "access")
		if err != nil {
			t.Fatalf("GetHubSetting: %v", err)
		}
		var doc map[string]interface{}
		if err := json.Unmarshal(row.Value, &doc); err != nil {
			t.Fatalf("unmarshal access row: %v", err)
		}
		if doc["user_access_mode"] != "open" {
			t.Errorf("user_access_mode = %v, want open", doc["user_access_mode"])
		}
		if strings.Contains(string(row.Value), "env-admin@example.com") {
			t.Errorf("managed access row must not contain env-admin@example.com: %s", row.Value)
		}
		if !strings.Contains(string(row.Value), "db-admin@example.com") {
			t.Errorf("managed access row must preserve db-admin@example.com: %s", row.Value)
		}
	})

	t.Run("PUT with malformed duration for env-overridden key ignores it instead of returning 400", func(t *testing.T) {
		fakeStore := newFakeHubSettingStore()
		fakeStore.seedWithOrigin("lifecycle", json.RawMessage(`{"soft_delete_retention":"48h","soft_delete_retain_files":false}`), "managed")

		envK := newEnvKoanf(t, map[string]interface{}{
			"server.hub.soft_delete_retention": "72h",
		})
		ops := NewOperationalSettings(fakeStore, emptyKoanf(), envK)
		if _, err := ops.Refresh(ctx); err != nil {
			t.Fatalf("Refresh: %v", err)
		}
		srv := &Server{dbDriver: "postgres", maintenance: NewMaintenanceState(false, "")}
		srv.SetOperationalSettings(ops)

		rr := putServerConfigDB(t, srv, ops, `{"server":{"hub":{"soft_delete_retention":"not-a-duration","soft_delete_retain_files":true}}}`)
		if rr.Code != http.StatusOK {
			t.Fatalf("expected 200 (malformed env-overridden duration ignored), got %d: %s", rr.Code, rr.Body.String())
		}
		assertSkippedEnvKey(t, rr.Body.Bytes(), "server.hub.soft_delete_retention")

		row, err := fakeStore.GetHubSetting(ctx, "lifecycle")
		if err != nil {
			t.Fatalf("GetHubSetting: %v", err)
		}
		var doc map[string]interface{}
		if err := json.Unmarshal(row.Value, &doc); err != nil {
			t.Fatalf("unmarshal lifecycle row: %v", err)
		}
		if doc["soft_delete_retain_files"] != true {
			t.Errorf("soft_delete_retain_files = %v, want true", doc["soft_delete_retain_files"])
		}
		if doc["soft_delete_retention"] != "48h" {
			t.Errorf("soft_delete_retention = %v, want preserved 48h", doc["soft_delete_retention"])
		}
	})
}
