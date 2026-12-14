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

	"github.com/GoogleCloudPlatform/scion/pkg/config"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/internal/hubstorefakes"
	"github.com/GoogleCloudPlatform/scion/pkg/secret"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/stretchr/testify/require"
)

// passthrough is a simple handler that writes 200 OK.
var passthrough = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write([]byte("OK"))
})

func newTestWebServerWithMaintenance(enabled bool, message string) *WebServer {
	ws := &WebServer{
		config:      WebServerConfig{},
		mux:         http.NewServeMux(),
		maintenance: NewMaintenanceState(enabled, message),
	}
	return ws
}

// setWebSessionUser is a test helper to set the web session user in context.
func setWebSessionUser(ctx context.Context, user *webSessionUser) context.Context {
	return context.WithValue(ctx, webUserContextKey{}, user)
}

func adminContext(r *http.Request) *http.Request {
	admin := NewAuthenticatedUser("u1", "admin@example.com", "Admin", "admin", "cli")
	return r.WithContext(contextWithIdentity(r.Context(), admin))
}

func getServerConfigDB(t *testing.T, srv *Server, ops *OperationalSettings) ServerConfigDBResponse {
	t.Helper()
	rr := httptest.NewRecorder()
	srv.handleGetServerConfigDB(rr, adminRequest(http.MethodGet, "/api/v1/admin/server-config", ""), ops)
	require.Equal(t, http.StatusOK, rr.Code, rr.Body.String())
	var resp ServerConfigDBResponse
	require.NoError(t, json.Unmarshal(rr.Body.Bytes(), &resp))
	return resp
}

func sectionRowRaw(t *testing.T, f *fakeHubSettingStore, section string) map[string]interface{} {
	t.Helper()
	f.mu.Lock()
	row := f.settings[section]
	f.mu.Unlock()
	require.NotNil(t, row, "%s row missing", section)
	var m map[string]interface{}
	require.NoError(t, json.Unmarshal(row.Value, &m))
	return m
}

// githubAppRowRaw returns the stored github_app row as a generic map, so
// tests see keys the section struct does not model.
func githubAppRowRaw(t *testing.T, f *fakeHubSettingStore) map[string]interface{} {
	t.Helper()
	f.mu.Lock()
	row := f.settings["github_app"]
	f.mu.Unlock()
	require.NotNil(t, row, "github_app row missing")
	var m map[string]interface{}
	require.NoError(t, json.Unmarshal(row.Value, &m))
	return m
}

// newTestDBServer creates a test Server configured in postgres mode with a
// fakeHubSettingStore and OperationalSettings wired up for testing.
func newTestDBServer(t *testing.T) (*Server, *fakeHubSettingStore, *OperationalSettings) {
	t.Helper()
	return newTestDBServerWithStore(t, nil)
}

// memHubSecretStore is a minimal thread-safe in-memory store.SecretStore
// (no store.Store embed) backing LocalBackend for newTestDBServer tests.
type memHubSecretStore struct {
	store.SecretStore
	mu      sync.Mutex
	secrets map[string]*store.Secret
}

func newMemHubSecretStore() *memHubSecretStore {
	return &memHubSecretStore{secrets: make(map[string]*store.Secret)}
}

func memHubSecKey(scope, scopeID, key string) string {
	return scope + "|" + scopeID + "|" + key
}

func (m *memHubSecretStore) GetSecret(_ context.Context, key, scope, scopeID string) (*store.Secret, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	s, ok := m.secrets[memHubSecKey(scope, scopeID, key)]
	if !ok {
		return nil, store.ErrNotFound
	}
	cp := *s
	return &cp, nil
}

func (m *memHubSecretStore) GetSecretValue(_ context.Context, key, scope, scopeID string) (string, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	s, ok := m.secrets[memHubSecKey(scope, scopeID, key)]
	if !ok {
		return "", store.ErrNotFound
	}
	return s.EncryptedValue, nil
}

func (m *memHubSecretStore) UpsertSecret(_ context.Context, s *store.Secret) (bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	k := memHubSecKey(s.Scope, s.ScopeID, s.Key)
	existing, ok := m.secrets[k]
	cp := *s
	if ok {
		cp.Version = existing.Version + 1
		s.Version = cp.Version
		m.secrets[k] = &cp
		return false, nil
	}
	if cp.Version == 0 {
		cp.Version = 1
	}
	s.Version = cp.Version
	m.secrets[k] = &cp
	return true, nil
}

func (m *memHubSecretStore) DeleteSecret(_ context.Context, key, scope, scopeID string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	k := memHubSecKey(scope, scopeID, key)
	if _, ok := m.secrets[k]; !ok {
		return store.ErrNotFound
	}
	delete(m.secrets, k)
	return nil
}

// newTestDBServerWithStore is newTestDBServer with st as the server's store,
// set when the server is built.
func newTestDBServerWithStore(t *testing.T, st store.Store) (*Server, *fakeHubSettingStore, *OperationalSettings) {
	t.Helper()
	fakeStore := newFakeHubSettingStore()
	fileK := emptyKoanf()
	envK := emptyKoanf()

	ops := NewOperationalSettings(fakeStore, fileK, envK)

	const testHubID = "test-hub"
	srv := &Server{
		dbDriver:      "postgres",
		hubID:         testHubID,
		maintenance:   NewMaintenanceState(false, ""),
		store:         st,
		secretBackend: secret.NewLocalBackend(newMemHubSecretStore(), testHubID, "test-shared-secret"),
	}
	srv.SetOperationalSettings(ops)

	return srv, fakeStore, ops
}

func adminRequest(method, url, body string) *http.Request {
	var r *http.Request
	if body != "" {
		r = httptest.NewRequest(method, url, strings.NewReader(body))
		r.Header.Set("Content-Type", "application/json")
	} else {
		r = httptest.NewRequest(method, url, nil)
	}
	admin := NewAuthenticatedUser("u1", "admin@example.com", "Admin", "admin", "cli")
	// An interactive session, as the auth middleware records it for a
	// signed-in admin: settings writes refuse every other credential kind
	// for keys outside the configuration set.
	ctx := contextWithCredentialContext(contextWithIdentity(r.Context(), admin), CredentialContext{Kind: CredentialKindInteractive})
	return r.WithContext(ctx)
}

func putServerConfigDB(t *testing.T, srv *Server, ops *OperationalSettings, body string) *httptest.ResponseRecorder {
	t.Helper()
	rr := httptest.NewRecorder()
	srv.handlePutServerConfigDB(rr, adminRequest(http.MethodPut, "/api/v1/admin/server-config", body), ops)
	return rr
}

// putServerConfigFile sends a file-mode server-config PUT. If srv is nil, a
// zero-value Server is used.
func putServerConfigFile(t *testing.T, srv *Server, body string) *httptest.ResponseRecorder {
	t.Helper()
	if srv == nil {
		srv = &Server{}
	}
	rr := httptest.NewRecorder()
	srv.handlePutServerConfig(rr, adminRequest(http.MethodPut, "/api/v1/admin/server-config", body))
	return rr
}

// captureWarnLogs routes the default slog logger to a buffer for the test.
func captureWarnLogs(t *testing.T) *bytes.Buffer {
	t.Helper()
	var buf bytes.Buffer
	prev := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&buf, &slog.HandlerOptions{Level: slog.LevelWarn})))
	t.Cleanup(func() { slog.SetDefault(prev) })
	return &buf
}

// sdsWriteGlobalNFSBlock writes a global settings file whose
// server.shared_dir_storage carries a complete nfs block (backend local).
func sdsWriteGlobalNFSBlock(t *testing.T) {
	t.Helper()
	tmpHome := t.TempDir()
	t.Setenv("HOME", tmpHome)
	dir := filepath.Join(tmpHome, ".scion")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "settings.yaml"), []byte(`schema_version: "1"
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
}

func sdsGetProfilesDB(t *testing.T, srv *Server, ops *OperationalSettings) map[string]config.V1ProfileConfig {
	t.Helper()
	rr := httptest.NewRecorder()
	srv.handleGetServerConfigDB(rr, adminRequest(http.MethodGet, "/api/v1/admin/server-config", ""), ops)
	if rr.Code != http.StatusOK {
		t.Fatalf("GET: expected 200, got %d: %s", rr.Code, rr.Body.String())
	}
	var resp ServerConfigDBResponse
	if err := json.Unmarshal(rr.Body.Bytes(), &resp); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	return resp.Profiles
}

const (
	rtWebhook    = "https://hooks.example.test/services/T000/B000/real"
	rtPrivateKey = "-----BEGIN RSA PRIVATE KEY-----\nreal\n-----END RSA PRIVATE KEY-----\n"
	rtWebhookSec = "whsec_real"
	rtOAuthSec   = "oauth-real-secret"
)

// setTempScionHome points HOME at a fresh temp dir with a .scion directory
// and returns the settings.yaml path.
func setTempScionHome(t *testing.T) string {
	t.Helper()
	home := t.TempDir()
	t.Setenv("HOME", home)
	if err := os.MkdirAll(filepath.Join(home, ".scion"), 0700); err != nil {
		t.Fatal(err)
	}
	return filepath.Join(home, ".scion", "settings.yaml")
}

// getServerSection decodes the "server" object of a GET response body.
func getServerSection(t *testing.T, body []byte) map[string]interface{} {
	t.Helper()
	var resp map[string]interface{}
	if err := json.Unmarshal(body, &resp); err != nil {
		t.Fatalf("decode GET body: %v", err)
	}
	server, ok := resp["server"].(map[string]interface{})
	if !ok {
		t.Fatalf("GET body has no server object: %s", body)
	}
	return server
}

// fileModePutServerConfig issues a file-mode PUT with HOME pointed at a temp
// dir and returns the recorder and the settings.yaml path.
func fileModePutServerConfig(t *testing.T, srv *Server, body string) (*httptest.ResponseRecorder, string) {
	t.Helper()
	tmpHome := t.TempDir()
	t.Setenv("HOME", tmpHome)
	if err := os.MkdirAll(filepath.Join(tmpHome, ".scion"), 0700); err != nil {
		t.Fatal(err)
	}
	rr := httptest.NewRecorder()
	srv.handleAdminServerConfig(rr, adminRequest(http.MethodPut, "/api/v1/admin/server-config", body))
	return rr, filepath.Join(tmpHome, ".scion", "settings.yaml")
}

// settingsAuditStore records the mutation audit records a settings write
// makes, for tests whose server has no other store. A change to the stored
// public URL is recorded before it is written and is not made when the
// record cannot be written (ptone/scion#3905), so such a save needs a store.
// Its other store methods are not implemented. Tests give it to the server
// when the server is built (newTestDBServerWithStore, or store: in the
// Server literal).
type settingsAuditStore struct {
	hook *hubstorefakes.HookStore
	mu   sync.Mutex
	recs []*store.MutationAuditRecord
}

func newSettingsAuditStore() *settingsAuditStore {
	s := &settingsAuditStore{}
	s.hook = &hubstorefakes.HookStore{
		OnCreateMutationAudit: func(_ context.Context, rec *store.MutationAuditRecord) error {
			s.mu.Lock()
			defer s.mu.Unlock()
			s.recs = append(s.recs, rec)
			return nil
		},
		// ListRuntimeBrokers reports no brokers: the admin settings GET lists
		// them for the image_registry provenance (ptone/scion#3916).
		OnListRuntimeBrokers: func(context.Context, store.RuntimeBrokerFilter, store.ListOptions) (*store.ListResult[store.RuntimeBroker], error) {
			return &store.ListResult[store.RuntimeBroker]{}, nil
		},
	}
	return s
}

func (s *settingsAuditStore) asStore() store.Store { return s.hook }

// records returns the audit records written so far.
func (s *settingsAuditStore) records() []*store.MutationAuditRecord {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]*store.MutationAuditRecord(nil), s.recs...)
}
