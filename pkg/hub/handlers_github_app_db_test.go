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
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"

	"github.com/GoogleCloudPlatform/scion/pkg/config/opsettings"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
)

// In postgres mode the GitHub App admin API must write the DB-owned
// `github_app` section, not settings.yaml. Writing only to the pod-local file
// loses the change on restart and lets any later ApplySnapshot revert it to the
// stale DB value (#1103).
func TestUpdateGitHubApp_PersistsToDBInPostgresMode(t *testing.T) {
	settingsPath := tempSettingsHome(t)
	srv, fakeStore, ops := newTestDBServer(t)

	// The DB already holds a github_app section, as seeded from the image's
	// settings.yaml at boot. private_key_path has no field in the update
	// request, so it exercises the carry-over of an untouched field.
	fakeStore.seed("github_app", json.RawMessage(
		`{"app_id":111,"webhooks_enabled":false,"private_key_path":"/etc/ghapp/key.pem"}`))
	if _, err := ops.Refresh(context.Background()); err != nil {
		t.Fatal(err)
	}
	ApplySnapshot(srv, ops.Snapshot())
	if got := srv.config.GitHubAppConfig.AppID; got != 111 {
		t.Fatalf("precondition: want in-memory app_id 111 from DB, got %d", got)
	}

	rr := httptest.NewRecorder()
	srv.handleUpdateGitHubApp(rr, adminRequest(http.MethodPut, "/api/v1/github-app", githubAppUpdateBody))
	if rr.Code != http.StatusOK {
		t.Fatalf("update failed: %d %s", rr.Code, rr.Body.String())
	}

	// The DB section now carries the operator's values.
	rec, err := fakeStore.GetHubSetting(context.Background(), "github_app")
	if err != nil {
		t.Fatalf("github_app row missing: %v", err)
	}
	var got opsettings.GitHubAppSettings
	if err := json.Unmarshal(rec.Value, &got); err != nil {
		t.Fatalf("unmarshal github_app section: %v", err)
	}
	if got.AppID != 999 {
		t.Errorf("DB app_id = %d, want 999", got.AppID)
	}
	if got.APIBaseURL != "https://ghe.example.com/api/v3" {
		t.Errorf("DB api_base_url = %q, want the updated value", got.APIBaseURL)
	}
	if got.InstallationURL != "https://github.com/apps/x" {
		t.Errorf("DB installation_url = %q, want the updated value", got.InstallationURL)
	}
	if got.WebhooksEnabled == nil || !*got.WebhooksEnabled {
		t.Errorf("DB webhooks_enabled = %v, want true", got.WebhooksEnabled)
	}
	// The request carries no private_key_path; the existing value must survive.
	if got.PrivateKeyPath != "/etc/ghapp/key.pem" {
		t.Errorf("DB private_key_path = %q, want the pre-existing value to be preserved", got.PrivateKeyPath)
	}
	if rec.Origin != "managed" {
		t.Errorf("DB origin = %q, want %q", rec.Origin, "managed")
	}
	if rec.UpdatedBy != "admin@example.com" {
		t.Errorf("DB updated_by = %q, want the caller's email", rec.UpdatedBy)
	}

	// An unrelated section change made by another admin or replica triggers a
	// full ApplySnapshot. The operator's change must survive it.
	fakeStore.seed("lifecycle", json.RawMessage(`{"auto_suspend_stalled":true}`))
	ops.refreshAndApply(context.Background(), srv)
	if got := srv.config.GitHubAppConfig.AppID; got != 999 {
		t.Errorf("in-memory app_id reverted to %d after unrelated snapshot apply, want 999", got)
	}

	// settings.yaml is not the durable home in postgres mode.
	data, err := os.ReadFile(settingsPath)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(data), "app_id") {
		t.Errorf("settings.yaml was written in postgres mode:\n%s", data)
	}
}

// An operator can pre-stage private_key_path in settings.yaml before the App
// itself exists, leaving app_id at 0. ApplySnapshot skips the whole github_app
// block while app_id is 0, so the in-memory PrivateKeyPath is still empty when
// the first PUT arrives. The write must fall back to the snapshot rather than
// persist the empty in-memory value over the pre-staged path (#1103).
func TestUpdateGitHubApp_PreservesPreStagedKeyPathWhenAppIDZero(t *testing.T) {
	tempSettingsHome(t)

	// settings.yaml carries the key path; app_id is not set yet.
	fakeStore := newFakeHubSettingStore()
	fileK := newFileKoanf(t, map[string]interface{}{
		"server.github_app.private_key_path": "/etc/ghapp/prestaged.pem",
	})
	ops := NewOperationalSettings(fakeStore, fileK, emptyKoanf())
	srv := &Server{dbDriver: "postgres", maintenance: NewMaintenanceState(false, "")}
	srv.SetOperationalSettings(ops)

	if _, err := ops.Refresh(context.Background()); err != nil {
		t.Fatal(err)
	}
	ApplySnapshot(srv, ops.Snapshot())
	if got := srv.config.GitHubAppConfig.PrivateKeyPath; got != "" {
		t.Fatalf("precondition: ApplySnapshot should skip github_app while app_id is 0, got path %q", got)
	}

	rr := httptest.NewRecorder()
	srv.handleUpdateGitHubApp(rr, adminRequest(http.MethodPut, "/api/v1/github-app", githubAppUpdateBody))
	if rr.Code != http.StatusOK {
		t.Fatalf("update failed: %d %s", rr.Code, rr.Body.String())
	}

	rec, err := fakeStore.GetHubSetting(context.Background(), "github_app")
	if err != nil {
		t.Fatalf("github_app row missing: %v", err)
	}
	var got opsettings.GitHubAppSettings
	if err := json.Unmarshal(rec.Value, &got); err != nil {
		t.Fatalf("unmarshal github_app section: %v", err)
	}
	if got.AppID != 999 {
		t.Errorf("DB app_id = %d, want 999", got.AppID)
	}
	if got.PrivateKeyPath != "/etc/ghapp/prestaged.pem" {
		t.Errorf("DB private_key_path = %q, want the pre-staged path to survive the first write", got.PrivateKeyPath)
	}
}

// failingHubSettingStore stands in for a DB outage: reads work, writes do not.
type failingHubSettingStore struct {
	*fakeHubSettingStore
}

func (f *failingHubSettingStore) UpsertHubSetting(context.Context, string, json.RawMessage, string, int64, string) (*store.HubSetting, error) {
	return nil, errors.New("db unavailable")
}

// A failed DB write must surface as a 500. In postgres mode the DB is the sole
// durable store, so a swallowed failure means the value is reverted at the next
// refresh with the client believing it was saved.
func TestUpdateGitHubApp_DBWriteFailureReturns500(t *testing.T) {
	tempSettingsHome(t)

	failing := &failingHubSettingStore{newFakeHubSettingStore()}
	ops := NewOperationalSettings(failing, emptyKoanf(), emptyKoanf())
	srv := &Server{dbDriver: "postgres", maintenance: NewMaintenanceState(false, "")}
	srv.SetOperationalSettings(ops)

	rr := httptest.NewRecorder()
	srv.handleUpdateGitHubApp(rr, adminRequest(http.MethodPut, "/api/v1/github-app", githubAppUpdateBody))
	if rr.Code != http.StatusInternalServerError {
		t.Fatalf("expected 500 when the DB write fails, got %d: %s", rr.Code, rr.Body.String())
	}
}

// A hub with no OperationalSettings service (every DB driver, SQLite included,
// wires one since #1432, so this is only a bare Server) keeps settings.yaml as
// the durable home for the non-sensitive fields.
func TestUpdateGitHubApp_PersistsToFileWithoutOperationalSettings(t *testing.T) {
	settingsPath := tempSettingsHome(t)
	srv := &Server{}

	rr := httptest.NewRecorder()
	srv.handleUpdateGitHubApp(rr, adminRequest(http.MethodPut, "/api/v1/github-app", githubAppUpdateBody))
	if rr.Code != http.StatusOK {
		t.Fatalf("update failed: %d %s", rr.Code, rr.Body.String())
	}

	data, err := os.ReadFile(settingsPath)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(data), "app_id: 999") {
		t.Errorf("expected settings.yaml to contain app_id: 999, got:\n%s", data)
	}
}

// Clearing app_id in DB mode when settings.yaml supplies startup values reverts
// app_id, api_base_url, installation_url, and webhooks_enabled to startup via
// ApplySnapshot. PUT and GET /api/v1/github-app must return the post-apply
// effective values with "file" provenance for reverted fields, and
// computeSupersededKeys must not mark those active startup keys as superseded.
func TestGitHubApp_ClearAppIDFallsBackToFileProvenanceAndSupersededKeys(t *testing.T) {
	tempSettingsHome(t)

	fakeStore := newFakeHubSettingStore()
	fileK := newFileKoanf(t, map[string]interface{}{
		"server.github_app.app_id":           int64(123),
		"server.github_app.api_base_url":     "https://ghe.yaml.example/api/v3",
		"server.github_app.webhooks_enabled": true,
	})
	ops := NewOperationalSettings(fakeStore, fileK, emptyKoanf())
	ops.SetAboveSeedBootstrap(fileK)

	srv := &Server{
		dbDriver:    "postgres",
		maintenance: NewMaintenanceState(false, ""),
		config: ServerConfig{
			GitHubAppConfig: GitHubAppServerConfig{
				AppID:           123,
				APIBaseURL:      "https://ghe.yaml.example/api/v3",
				WebhooksEnabled: true,
			},
		},
	}
	srv.recordStartupLayer1Values()
	srv.SetOperationalSettings(ops)
	ops.server = srv

	// Step 1: Save DB-managed values (non-zero app_id) -> all active fields report "database".
	rr := httptest.NewRecorder()
	srv.handleUpdateGitHubApp(rr, adminRequest(http.MethodPut, "/api/v1/github-app",
		`{"app_id":999,"api_base_url":"https://ghe.db.example/api/v3","installation_url":"https://github.com/apps/db","webhooks_enabled":false}`))
	if rr.Code != http.StatusOK {
		t.Fatalf("PUT non-zero app_id failed: %d %s", rr.Code, rr.Body.String())
	}
	var setResp GitHubAppConfigResponse
	if err := json.Unmarshal(rr.Body.Bytes(), &setResp); err != nil {
		t.Fatalf("decode PUT response: %v", err)
	}
	if setResp.AppID != 999 {
		t.Fatalf("PUT app_id = %d, want 999", setResp.AppID)
	}
	wantDBSources := map[string]string{
		"app_id":           "database",
		"api_base_url":     "database",
		"installation_url": "database",
		"webhooks_enabled": "database",
	}
	for k, want := range wantDBSources {
		if got := setResp.FieldSources[k]; got != want {
			t.Errorf("PUT (DB active) field_sources[%q] = %q, want %q", k, got, want)
		}
	}

	// Step 2: Clear app_id (0) -> ApplySnapshot reverts to settings.yaml startup values.
	rr = httptest.NewRecorder()
	srv.handleUpdateGitHubApp(rr, adminRequest(http.MethodPut, "/api/v1/github-app",
		`{"app_id":0,"api_base_url":"","installation_url":"","webhooks_enabled":false}`))
	if rr.Code != http.StatusOK {
		t.Fatalf("PUT clear app_id failed: %d %s", rr.Code, rr.Body.String())
	}
	var clearResp GitHubAppConfigResponse
	if err := json.Unmarshal(rr.Body.Bytes(), &clearResp); err != nil {
		t.Fatalf("decode clear PUT response: %v", err)
	}
	// PUT must return post-apply effective values, not the stale cleared 0/"".
	if clearResp.AppID != 123 {
		t.Errorf("PUT post-apply app_id = %d, want 123 (reverted startup value)", clearResp.AppID)
	}
	if clearResp.APIBaseURL != "https://ghe.yaml.example/api/v3" {
		t.Errorf("PUT post-apply api_base_url = %q, want startup value", clearResp.APIBaseURL)
	}
	if !clearResp.WebhooksEnabled {
		t.Errorf("PUT post-apply webhooks_enabled = false, want true (startup value)")
	}
	if clearResp.InstallationURL != "" {
		t.Errorf("PUT post-apply installation_url = %q, want empty", clearResp.InstallationURL)
	}
	wantFallbackSources := map[string]string{
		"app_id":           "file",
		"api_base_url":     "file",
		"installation_url": "default",
		"webhooks_enabled": "file",
	}
	for k, want := range wantFallbackSources {
		if got := clearResp.FieldSources[k]; got != want {
			t.Errorf("PUT (fallback) field_sources[%q] = %q, want %q", k, got, want)
		}
	}
	if _, hasSecret := clearResp.FieldSources["private_key"]; hasSecret {
		t.Errorf("field_sources must never include private_key")
	}
	if _, hasSecret := clearResp.FieldSources["webhook_secret"]; hasSecret {
		t.Errorf("field_sources must never include webhook_secret")
	}

	// Step 3: GET /api/v1/github-app matches the post-apply PUT response.
	getRR := httptest.NewRecorder()
	srv.handleGetGitHubApp(getRR, adminRequest(http.MethodGet, "/api/v1/github-app", ""))
	if getRR.Code != http.StatusOK {
		t.Fatalf("GET failed: %d %s", getRR.Code, getRR.Body.String())
	}
	var getResp GitHubAppConfigResponse
	if err := json.Unmarshal(getRR.Body.Bytes(), &getResp); err != nil {
		t.Fatalf("decode GET response: %v", err)
	}
	if getResp.AppID != 123 || getResp.APIBaseURL != "https://ghe.yaml.example/api/v3" || !getResp.WebhooksEnabled {
		t.Errorf("GET effective config mismatch: %+v", getResp)
	}
	for k, want := range wantFallbackSources {
		if got := getResp.FieldSources[k]; got != want {
			t.Errorf("GET field_sources[%q] = %q, want %q", k, got, want)
		}
	}

	// Step 4: computeSupersededKeys must not mark reverted startup keys as superseded.
	superseded := srv.computeSupersededKeys(ops)
	if ghSup := superseded["github_app"]; len(ghSup) != 0 {
		t.Errorf("computeSupersededKeys[github_app] = %+v, want empty when app_id == 0 falls back to startup", ghSup)
	}
}

// Clearing app_id when SCION_SEED_* environment variables supply startup values
// reports "env" provenance, while a field also set in settings.yaml reports
// "file" (yaml > seed_env precedence).
func TestGitHubApp_ClearAppIDFallsBackToEnvProvenance(t *testing.T) {
	tempSettingsHome(t)
	t.Setenv("SCION_SEED_SERVER_GITHUB_APP_APP_ID", "456")
	t.Setenv("SCION_SEED_SERVER_GITHUB_APP_API_BASE_URL", "https://ghe.env.example/api/v3")
	t.Setenv("SCION_SEED_SERVER_GITHUB_APP_INSTALLATION_URL", "https://github.com/apps/env-seed")

	fakeStore := newFakeHubSettingStore()
	// settings.yaml sets installation_url (wins over seed env), while app_id and
	// api_base_url come solely from SCION_SEED_*.
	bootK := newFileKoanf(t, map[string]interface{}{
		"server.github_app.app_id":           int64(456),
		"server.github_app.api_base_url":     "https://ghe.env.example/api/v3",
		"server.github_app.installation_url": "https://github.com/apps/yaml-wins",
	})
	aboveSeedK := newFileKoanf(t, map[string]interface{}{
		"server.github_app.installation_url": "https://github.com/apps/yaml-wins",
	})
	ops := NewOperationalSettings(fakeStore, bootK, emptyKoanf())
	ops.SetAboveSeedBootstrap(aboveSeedK)

	srv := &Server{
		dbDriver:    "postgres",
		maintenance: NewMaintenanceState(false, ""),
		config: ServerConfig{
			GitHubAppConfig: GitHubAppServerConfig{
				AppID:           456,
				APIBaseURL:      "https://ghe.env.example/api/v3",
				InstallationURL: "https://github.com/apps/yaml-wins",
			},
		},
	}
	srv.recordStartupLayer1Values()
	srv.SetOperationalSettings(ops)
	ops.server = srv

	rr := httptest.NewRecorder()
	srv.handleUpdateGitHubApp(rr, adminRequest(http.MethodPut, "/api/v1/github-app",
		`{"app_id":0,"api_base_url":"","installation_url":"","webhooks_enabled":false}`))
	if rr.Code != http.StatusOK {
		t.Fatalf("PUT clear failed: %d %s", rr.Code, rr.Body.String())
	}
	var resp GitHubAppConfigResponse
	if err := json.Unmarshal(rr.Body.Bytes(), &resp); err != nil {
		t.Fatalf("decode PUT response: %v", err)
	}
	if resp.AppID != 456 {
		t.Errorf("app_id = %d, want 456", resp.AppID)
	}
	wantSources := map[string]string{
		"app_id":           "env",
		"api_base_url":     "env",
		"installation_url": "file",
		"webhooks_enabled": "default",
	}
	for k, want := range wantSources {
		if got := resp.FieldSources[k]; got != want {
			t.Errorf("field_sources[%q] = %q, want %q", k, got, want)
		}
	}
}

// Clearing api_base_url or installation_url while app_id remains non-zero stays
// cleared across refresh/ApplySnapshot, reports "default" for the cleared URLs
// (never "file"/"env"), and marks those startup keys as superseded.
func TestGitHubApp_ClearOptionalURLsWithNonZeroAppIDStaysCleared(t *testing.T) {
	tempSettingsHome(t)

	fakeStore := newFakeHubSettingStore()
	fileK := newFileKoanf(t, map[string]interface{}{
		"server.github_app.app_id":           int64(123),
		"server.github_app.api_base_url":     "https://ghe.yaml.example/api/v3",
		"server.github_app.installation_url": "https://github.com/apps/yaml",
		"server.github_app.webhooks_enabled": true,
	})
	ops := NewOperationalSettings(fakeStore, fileK, emptyKoanf())
	ops.SetAboveSeedBootstrap(fileK)

	srv := &Server{
		dbDriver:    "postgres",
		maintenance: NewMaintenanceState(false, ""),
		config: ServerConfig{
			GitHubAppConfig: GitHubAppServerConfig{
				AppID:           123,
				APIBaseURL:      "https://ghe.yaml.example/api/v3",
				InstallationURL: "https://github.com/apps/yaml",
				WebhooksEnabled: true,
			},
		},
	}
	srv.recordStartupLayer1Values()
	srv.SetOperationalSettings(ops)
	ops.server = srv

	rr := httptest.NewRecorder()
	srv.handleUpdateGitHubApp(rr, adminRequest(http.MethodPut, "/api/v1/github-app",
		`{"app_id":999,"api_base_url":"","installation_url":"","webhooks_enabled":false}`))
	if rr.Code != http.StatusOK {
		t.Fatalf("PUT failed: %d %s", rr.Code, rr.Body.String())
	}
	var resp GitHubAppConfigResponse
	if err := json.Unmarshal(rr.Body.Bytes(), &resp); err != nil {
		t.Fatalf("decode PUT response: %v", err)
	}
	if resp.AppID != 999 || resp.APIBaseURL != "" || resp.InstallationURL != "" || resp.WebhooksEnabled {
		t.Errorf("unexpected effective config: %+v", resp)
	}
	wantSources := map[string]string{
		"app_id":           "database",
		"api_base_url":     "default",
		"installation_url": "default",
		"webhooks_enabled": "database",
	}
	for k, want := range wantSources {
		if got := resp.FieldSources[k]; got != want {
			t.Errorf("field_sources[%q] = %q, want %q", k, got, want)
		}
	}

	// Survives subsequent refreshAndApply (simulating restart/refresh).
	ops.refreshAndApply(context.Background(), srv)
	getRR := httptest.NewRecorder()
	srv.handleGetGitHubApp(getRR, adminRequest(http.MethodGet, "/api/v1/github-app", ""))
	if getRR.Code != http.StatusOK {
		t.Fatalf("GET failed: %d %s", getRR.Code, getRR.Body.String())
	}
	var getResp GitHubAppConfigResponse
	if err := json.Unmarshal(getRR.Body.Bytes(), &getResp); err != nil {
		t.Fatalf("decode GET response: %v", err)
	}
	if getResp.APIBaseURL != "" || getResp.InstallationURL != "" {
		t.Errorf("cleared optional URLs reverted after refresh: %+v", getResp)
	}

	// With non-zero app_id, DB overrides startup keys so they ARE superseded.
	superseded := srv.computeSupersededKeys(ops)
	if len(superseded["github_app"]) == 0 {
		t.Errorf("expected github_app superseded keys when app_id != 0 overrides startup values")
	}
}

// File-only mode (ops == nil) reports "file"/"env"/"default" and never "database".
func TestGitHubApp_FileOnlyModeFieldSources(t *testing.T) {
	srv := &Server{
		config: ServerConfig{
			GitHubAppConfig: GitHubAppServerConfig{
				AppID:      321,
				APIBaseURL: "https://ghe.local/api/v3",
			},
		},
	}
	rr := httptest.NewRecorder()
	srv.handleGetGitHubApp(rr, adminRequest(http.MethodGet, "/api/v1/github-app", ""))
	if rr.Code != http.StatusOK {
		t.Fatalf("GET failed: %d %s", rr.Code, rr.Body.String())
	}
	var resp GitHubAppConfigResponse
	if err := json.Unmarshal(rr.Body.Bytes(), &resp); err != nil {
		t.Fatalf("decode GET response: %v", err)
	}
	wantSources := map[string]string{
		"app_id":           "file",
		"api_base_url":     "file",
		"installation_url": "default",
		"webhooks_enabled": "default",
	}
	for k, want := range wantSources {
		if got := resp.FieldSources[k]; got != want {
			t.Errorf("file-only field_sources[%q] = %q, want %q", k, got, want)
		}
	}
}
