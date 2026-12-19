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
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"go/ast"
	"go/parser"
	"go/token"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/config"
	"github.com/GoogleCloudPlatform/scion/pkg/config/opsettings"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/internal/authz"
	"github.com/GoogleCloudPlatform/scion/pkg/keyring"
	"github.com/GoogleCloudPlatform/scion/pkg/secret"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const tiaHubID = "ti-a0-hub"

// Broker ids are UUIDs in the store.
const (
	tiaPluginBrokerID    = "0a0a0a0a-0000-4000-8000-000000000001"
	tiaColocatedBrokerID = "0a0a0a0a-0000-4000-8000-000000000002"
	tiaRemoteBrokerID    = "0a0a0a0a-0000-4000-8000-000000000003"
	tiaRemoteOnlineID    = "0a0a0a0a-0000-4000-8000-000000000004"
	tiaStaleOfflineID    = "0a0a0a0a-0000-4000-8000-000000000005"
)

// tiaGateServerConfig is a server config that passes the test admin gate.
func tiaGateServerConfig() ServerConfig {
	cfg := testServerConfig()
	cfg.HubID = tiaHubID
	cfg.HubIDPinned = true
	cfg.EnableTestIdentities = true
	cfg.Workstation = false
	cfg.WebSessionKeySource = signingKeySourceGenerated
	cfg.TestAdminGate = TestAdminGateConfig{
		HubAdmin:        true,
		HubID:           tiaHubID,
		HubClass:        config.HubClassTest,
		MarkerHubID:     tiaHubID,
		MarkerClass:     config.HubClassTest,
		MarkerCreatedAt: time.Date(2026, 10, 11, 0, 0, 0, 0, time.UTC),
	}
	cfg.TestMode = TestModeConfig{Level: TestModeAdmin, HubID: tiaHubID, HubClass: config.HubClassTest, MarkerHubID: tiaHubID, MarkerClass: config.HubClassTest}
	return cfg
}

// tiaCaptureAudit redirects the test admin audit sink output for the test.
func tiaCaptureAudit(t *testing.T) *bytes.Buffer {
	t.Helper()
	var buf bytes.Buffer
	prev := testAdminAuditOutput
	testAdminAuditOutput = &buf
	t.Cleanup(func() { testAdminAuditOutput = prev })
	return &buf
}

// tiaNewServer builds a server with cfg on a fresh migrated SQLite store.
func tiaNewServer(t *testing.T, cfg ServerConfig) (*Server, store.Store, error) {
	t.Helper()
	s, err := newTestStore(t, ":memory:")
	require.NoError(t, err)
	t.Cleanup(func() { _ = s.Close() })
	srv, err := newTestHubServer(t, cfg, s)
	if err == nil {
		waitUserScopedDataSweep(t, srv)
	}
	return srv, s, err
}

// enableTestAdminGateForTest turns the gate on for a server built without
// it. Test-only: production code assigns testAdminGate once, in New.
func enableTestAdminGateForTest(srv *Server) {
	srv.testAdminGate = testAdminGate{hubAdmin: true, hubID: tiaHubID, hubClass: config.HubClassTest}
}

// --- Gate capture and named refusals in New --------------------------------

func TestTestAdminGate_NewCapturesImmutableGate(t *testing.T) {
	tiaCaptureAudit(t)
	srv, _, err := tiaNewServer(t, tiaGateServerConfig())
	require.NoError(t, err)
	assert.True(t, srv.TestAdminTierOn())
	assert.True(t, srv.testAdminTierEnabled(testAdminKindHubAdmin))
	assert.False(t, srv.testAdminTierEnabled(testAdminKindSuperAdmin))
	assert.False(t, srv.testAdminTierEnabled(testAdminKind("human")))

	// The phase-W status route reads the same gate (unauthenticated).
	rec := doRequestNoAuth(t, srv, http.MethodGet, "/api/v1/test-infra/status", nil)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	assert.Equal(t, `{"testIdentities":true,"testHubAdmin":true,"testSuperAdmin":false,"testIdentityWebSessions":false,"testIdentityWebSessionsUnavailableReason":"web_session_key_unavailable","testAdminWebSessions":false,"testIssuerAudience":""}`, strings.TrimSpace(rec.Body.String()))
}

// Admin tier A2: with a complete test-admin policy classification, New
// admits --test-mode=super-admin (G3) and captures both kinds; the status
// route and the startup banner show the super-admin kind. With an
// incomplete classification New refuses with the G3 error.
func TestTestAdminGate_NewAdmitsSuperAdminWithCompletePolicy(t *testing.T) {
	buf := tiaCaptureAudit(t)
	cfg := tiaGateServerConfig()
	cfg.TestAdminGate.SuperAdmin = true
	cfg.TestMode.Level = TestModeSuperAdmin
	srv, _, err := tiaNewServer(t, cfg)
	require.NoError(t, err)
	assert.True(t, srv.testAdminTierEnabled(testAdminKindHubAdmin))
	assert.True(t, srv.testAdminTierEnabled(testAdminKindSuperAdmin))
	rec := doRequestNoAuth(t, srv, http.MethodGet, "/api/v1/test-infra/status", nil)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	assert.Equal(t, `{"testIdentities":true,"testHubAdmin":true,"testSuperAdmin":true,"testIdentityWebSessions":false,"testIdentityWebSessionsUnavailableReason":"web_session_key_unavailable","testAdminWebSessions":false,"testIssuerAudience":""}`, strings.TrimSpace(rec.Body.String()))
	require.NoError(t, srv.emitTestAdminGateStart())
	assert.Contains(t, buf.String(), "hub-admin and super-admin authority")
	assert.Contains(t, buf.String(), `"test_super_admin"`)

	// An incomplete classification refuses the super-admin kind.
	prev := authz.TestAdminPermissionPolicy["hub.config.update"]
	delete(authz.TestAdminPermissionPolicy, "hub.config.update")
	t.Cleanup(func() { authz.TestAdminPermissionPolicy["hub.config.update"] = prev })
	srv, _, err = tiaNewServer(t, cfg)
	require.Error(t, err)
	assert.Nil(t, srv)
	assert.True(t, errors.Is(err, ErrTestSuperAdminRequiresPolicyRegistry), "got %v", err)
}

func TestTestAdminGate_OffByDefault(t *testing.T) {
	srv, _ := testServer(t)
	assert.False(t, srv.TestAdminTierOn())
	assert.False(t, srv.testAdminTierEnabled(testAdminKindHubAdmin))
	assert.False(t, srv.testAdminTierEnabled(testAdminKindSuperAdmin))
}

func TestTestAdminGate_NewRefusesEachConditionWithNamedError(t *testing.T) {
	cases := []struct {
		name   string
		mutate func(*ServerConfig)
		want   error
	}{
		{"G3 super-admin without the hub-admin kind", func(c *ServerConfig) {
			c.TestAdminGate.SuperAdmin = true
			c.TestAdminGate.HubAdmin = false
		}, ErrTestAdminInconsistent},
		{"G1 test identities off", func(c *ServerConfig) { c.EnableTestIdentities = false }, ErrTestAdminRequiresTestIdentities},
		{"G2 hub id mismatch", func(c *ServerConfig) { c.TestAdminGate.HubID = "other-hub" }, ErrTestAdminHubIDMismatch},
		{"G2 empty hub id", func(c *ServerConfig) { c.TestAdminGate.HubID = "" }, ErrTestAdminHubIDMismatch},
		{"G10 workstation", func(c *ServerConfig) { c.Workstation = true }, ErrTestAdminWorkstationHub},
		{"G4 class absent", func(c *ServerConfig) { c.TestAdminGate.HubClass = "" }, ErrTestAdminHubClassNotTest},
		{"G4 class not exact", func(c *ServerConfig) { c.TestAdminGate.HubClass = "Test" }, ErrTestAdminHubClassNotTest},
		{"G6 marker absent", func(c *ServerConfig) { c.TestAdminGate.MarkerHubID = "" }, ErrTestAdminMarkerAbsent},
		{"G6 marker hub mismatch", func(c *ServerConfig) { c.TestAdminGate.MarkerHubID = "other-hub" }, ErrTestAdminMarkerHubMismatch},
		{"G6 marker class", func(c *ServerConfig) { c.TestAdminGate.MarkerClass = "prod" }, ErrTestAdminMarkerClassNotTest},
		{"G7 web session key from shared secret", func(c *ServerConfig) { c.WebSessionKeySource = signingKeySourceSharedSecret }, ErrTestAdminSigningKeyNotHubLocal},
		{"G7 web session key unresolved", func(c *ServerConfig) { c.WebSessionKeySource = "" }, ErrTestAdminSigningKeyNotHubLocal},
		{"G8 federation enabled", func(c *ServerConfig) { c.Federation.Enabled = true }, ErrTestAdminFederationConfigured},
		{"G8 trusted issuer", func(c *ServerConfig) {
			c.Federation.TrustedIssuers = []config.TrustedIssuerConfig{{IssuerURL: "https://issuer.example.invalid"}}
		}, ErrTestAdminFederationConfigured},
		{"G7 shared signing secret", func(c *ServerConfig) { c.SharedSigningSecret = "synthetic-test-secret" }, ErrTestAdminSharedSigningSecret},
		{"G7 pre-configured user key", func(c *ServerConfig) { c.UserTokenConfig.SigningKey = bytes.Repeat([]byte{1}, 32) }, ErrTestAdminPreconfiguredSigningKey},
		{"G7 pre-configured agent key", func(c *ServerConfig) { c.AgentTokenConfig.SigningKey = bytes.Repeat([]byte{2}, 32) }, ErrTestAdminPreconfiguredSigningKey},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			buf := tiaCaptureAudit(t)
			cfg := tiaGateServerConfig()
			tc.mutate(&cfg)
			srv, _, err := tiaNewServer(t, cfg)
			require.Error(t, err)
			assert.Nil(t, srv)
			assert.True(t, errors.Is(err, tc.want), "got %v, want %v", err, tc.want)
			var named *TestAdminGateError
			require.True(t, errors.As(err, &named))
			assert.NotEmpty(t, named.Name)
			assert.Empty(t, buf.String(), "a refused gate writes no banner")
		})
	}
}

func TestTestAdminGate_NewRefusesWithoutStore(t *testing.T) {
	err := validateTestAdminGateConfig(tiaGateServerConfig(), false)
	assert.True(t, errors.Is(err, ErrTestAdminRequiresUserStore), "got %v", err)
}

// --- G7: signingKeySource for every key class -----------------------------

func TestSigningKeySource_EveryClassHubLocalAfterNew(t *testing.T) {
	tiaCaptureAudit(t)
	cfg := tiaGateServerConfig()
	cfg.OIDCConfig.Enabled = true
	cfg.OIDCConfig.IssuerURL = "https://hub.example.invalid"
	srv, _, err := tiaNewServer(t, cfg)
	require.NoError(t, err, "a hub with store-resolved keys passes G7, OIDC included")

	classes := testAdminSigningKeyClasses(true)
	got := map[string]bool{}
	for _, c := range classes {
		got[c.Class] = true
		src := srv.signingKeySource(c.KeyName)
		assert.True(t, signingKeySourceIsHubLocal(src), "%s source %q", c.Class, src)
	}
	for _, want := range []string{"user_jwt", "agent_token", "oidc", "download_url", "artifact_view_url", "artifact_app_binding", "attachment_delivery", "port_view_url", "list_cursor", "conduit_grant", "web_session"} {
		assert.True(t, got[want], "class %s is checked", want)
	}
	assert.Len(t, testAdminSigningKeyClasses(false), len(classes)-1, "OIDC is checked only when enabled")
}

func TestSigningKeySource_SharedAndPreconfiguredLabels(t *testing.T) {
	cfg := testServerConfig()
	cfg.SharedSigningSecret = "synthetic-test-secret"
	srv, _, err := tiaNewServer(t, cfg)
	require.NoError(t, err)
	for _, k := range []string{SecretKeyUserSigningKey, SecretKeyAgentSigningKey, SecretKeyDownloadSigningKey, SecretKeyArtifactViewKey, SecretKeyArtifactAppBindingKey, SecretKeyAttachmentDeliveryKey, SecretKeyListCursorKey, SecretKeyPortViewKey} {
		assert.Equal(t, signingKeySourceSharedSecret, srv.signingKeySource(k), k)
	}
	assert.Equal(t, signingKeySourceUnresolved, srv.signingKeySource(SecretKeyOIDCSigningKey), "OIDC off: unresolved")
	assert.Equal(t, signingKeySourceSharedScope, srv.signingKeySource(conduitGrantKeySecretName),
		"with a shared secret the conduit grant ring is persisted under the shared conduit scope")
	assert.Equal(t, signingKeySourceUnresolved, srv.signingKeySource(webSessionKeyName), "no web session label given")

	cfg = testServerConfig()
	cfg.UserTokenConfig.SigningKey = bytes.Repeat([]byte{7}, 32)
	srv, _, err = tiaNewServer(t, cfg)
	require.NoError(t, err)
	assert.Equal(t, signingKeySourceConfig, srv.signingKeySource(SecretKeyUserSigningKey))
}

// The conduit grant ring label follows the same predicate the ring store
// uses: persisted (shared conduit scope) exactly when an encryption key
// exists, else memory-only.
func TestSigningKeySource_ConduitGrantRing(t *testing.T) {
	assert.Equal(t, signingKeySourceEphemeral, conduitGrantKeySource(nil))
	assert.Equal(t, signingKeySourceSharedScope, conduitGrantKeySource(secret.NewLegacyValueCipher("fake-test-shared-secret")))

	tiaCaptureAudit(t)
	srv, _, err := tiaNewServer(t, tiaGateServerConfig())
	require.NoError(t, err)
	assert.Equal(t, signingKeySourceEphemeral, srv.signingKeySource(conduitGrantKeySecretName))
	_, isMemory := srv.conduitGrantKeySet().store.(*memoryConduitGrantKeyStore)
	assert.True(t, isMemory, "the ring the hub actually builds matches the recorded label")
	assert.Equal(t, signingKeySourceGenerated, srv.signingKeySource(webSessionKeyName))
}

func TestSigningKeySource_HubLocalClassification(t *testing.T) {
	for src, want := range map[string]bool{
		signingKeySourceSecretBackend: true,
		signingKeySourceStore:         true,
		signingKeySourceGenerated:     true,
		signingKeySourceEphemeral:     true,
		signingKeySourceConfig:        false,
		signingKeySourceSharedSecret:  false,
		signingKeySourceLegacyStore:   false,
		signingKeySourceUnresolved:    false,
		signingKeySourceSharedScope:   false,
		"":                            false,
	} {
		assert.Equal(t, want, signingKeySourceIsHubLocal(src), "source %q", src)
	}
}

// Each key class, one at a time, refuses the gate when its source is not
// hub-local.
func TestSigningKeySource_VerifyRefusesEachClass(t *testing.T) {
	for _, c := range testAdminSigningKeyClasses(false) {
		for _, bad := range []string{signingKeySourceSharedSecret, signingKeySourceConfig, signingKeySourceLegacyStore, signingKeySourceSharedScope} {
			t.Run(c.Class+"/"+bad, func(t *testing.T) {
				srv := &Server{}
				for _, other := range testAdminSigningKeyClasses(false) {
					srv.recordSigningKeySource(other.KeyName, signingKeySourceStore)
				}
				require.NoError(t, srv.verifyTestAdminSigningKeys(false))
				srv.recordSigningKeySource(c.KeyName, bad)
				err := srv.verifyTestAdminSigningKeys(false)
				require.True(t, errors.Is(err, ErrTestAdminSigningKeyNotHubLocal), "got %v", err)
				assert.Contains(t, err.Error(), c.Class)
			})
		}
	}
	t.Run("oidc/unresolved", func(t *testing.T) {
		srv := &Server{}
		for _, other := range testAdminSigningKeyClasses(false) {
			srv.recordSigningKeySource(other.KeyName, signingKeySourceStore)
		}
		err := srv.verifyTestAdminSigningKeys(true)
		require.True(t, errors.Is(err, ErrTestAdminSigningKeyNotHubLocal), "got %v", err)
		assert.Contains(t, err.Error(), "oidc")
	})
	t.Run("unrecorded class is unresolved", func(t *testing.T) {
		srv := &Server{}
		err := srv.verifyTestAdminSigningKeys(false)
		require.True(t, errors.Is(err, ErrTestAdminSigningKeyNotHubLocal), "got %v", err)
	})
}

// --- Immutability ------------------------------------------------------------

func TestTestAdminGate_NoExportedMutator(t *testing.T) {
	gt := reflect.TypeOf(testAdminGate{})
	for i := 0; i < gt.NumField(); i++ {
		assert.False(t, gt.Field(i).IsExported(), "testAdminGate field %s must be unexported", gt.Field(i).Name)
	}
	assert.Equal(t, 0, gt.NumMethod(), "testAdminGate has no exported methods")
	assert.Equal(t, 0, reflect.PointerTo(gt).NumMethod(), "*testAdminGate has no exported methods")

	// Every exported *Server method that mentions the test admin tier is a
	// read or a startup check; none sets the gate.
	allowed := map[string]bool{"TestAdminTierOn": true, "VerifyTestAdminBrokerSet": true, "VerifyTestAdminFederationOff": true}
	st := reflect.TypeOf(&Server{})
	for i := 0; i < st.NumMethod(); i++ {
		name := st.Method(i).Name
		if strings.Contains(name, "TestAdmin") {
			assert.True(t, allowed[name], "unexpected exported test admin method %s", name)
		}
	}

	// In production code the gate field is assigned exactly once, in New.
	assignments := 0
	fset := token.NewFileSet()
	// pkgmove:scan-covers guardScanSubdirs
	// scanned through guardScanSubdirs; guards testAdminGate assignments.
	files, err := globGuardScanDirs(".", "*.go")
	require.NoError(t, err)
	for _, path := range files {
		if strings.HasSuffix(path, "_test.go") {
			continue
		}
		f, err := parser.ParseFile(fset, path, nil, 0)
		require.NoError(t, err)
		ast.Inspect(f, func(n ast.Node) bool {
			fn, ok := n.(*ast.FuncDecl)
			if !ok {
				return true
			}
			ast.Inspect(fn, func(m ast.Node) bool {
				as, ok := m.(*ast.AssignStmt)
				if !ok {
					return true
				}
				for _, lhs := range as.Lhs {
					if sel, ok := lhs.(*ast.SelectorExpr); ok && sel.Sel.Name == "testAdminGate" {
						assignments++
						assert.Equal(t, "New", fn.Name.Name, "%s assigns testAdminGate outside New", fset.Position(as.Pos()))
					}
				}
				return true
			})
			return false
		})
	}
	assert.Equal(t, 1, assignments, "testAdminGate is assigned exactly once in production code")
}

// --- Marker: no route, no handler-reachable writer ---------------------------

func TestTestInfraMarker_NoRouteOrHubCodeTouchesIt(t *testing.T) {
	// Route names: no route is named after the marker or test-infra, except
	// the read-only test-infra status route (phase W), which returns three
	// gate bools and never reads the marker.
	allowed := map[string]bool{"GET /api/v1/test-infra/status": true}
	for key, meta := range routeMetadataTable {
		if allowed[key] {
			continue
		}
		for _, s := range []string{key, meta.Pattern, meta.RouteID} {
			l := strings.ToLower(s)
			for _, banned := range []string{"marker", "test-infra", "test_infra", "testinfra"} {
				assert.False(t, strings.Contains(l, banned), "route %q must not touch the test infrastructure marker", s)
			}
		}
	}
	// The enforcing half: no production file in pkg/hub (any subpackage) or
	// pkg/store references the marker's ent entity or the pkg/testinfra
	// writers (Mark, Unmark, Delegate), so no handler can reach them. The
	// one exception is the read-only binding read of the offline delegation
	// redeem gate (phase DL), pinned below: it may name the entity, and
	// nothing else may.
	const bindingReader = "../store/entadapter/test_infra_binding_read.go"
	sawBindingReader := false
	for _, dir := range []string{".", "../store"} {
		// pkgmove:scan-covers pkg/hub/...
		// recursive walk of pkg/hub (".", no SkipDir; ../store is walked on its own): covers every directory below it.
		err := filepath.Walk(dir, func(path string, info os.FileInfo, err error) error {
			if err != nil {
				return err
			}
			if info.IsDir() || !strings.HasSuffix(path, ".go") || strings.HasSuffix(path, "_test.go") {
				return nil
			}
			data, err := os.ReadFile(path)
			if err != nil {
				return err
			}
			src := string(data)
			// The offline-delegation writer's enum value never appears in
			// hub or store production code: only pkg/testinfra writes an
			// offline delegation.
			assert.False(t, strings.Contains(src, "GrantorKindTestInfraOffline"), "%s references the offline grantor kind enum (only pkg/testinfra writes it)", path)
			if filepath.ToSlash(path) == bindingReader {
				sawBindingReader = true
				// Read-only, and never the web session key or attested
				// facts (DL advisor condition (b)).
				for _, banned := range []string{"pkg/testinfra", "WebSessionKey", "Attested", "Create()", "Update()", "UpdateOne", "Delete()", "DeleteOne", "Exec("} {
					assert.False(t, strings.Contains(src, banned), "%s must stay a read-only binding read; it references %s", path, banned)
				}
				assert.Contains(t, src, "Select(testinframarker.FieldHubID, testinframarker.FieldClass, testinframarker.FieldCreatedAt)",
					"%s selects exactly the hub id, class and creation time", path)
				return nil
			}
			for _, banned := range []string{"TestInfraMarker", "testinframarker", "pkg/testinfra"} {
				assert.False(t, strings.Contains(src, banned), "%s references %s", path, banned)
			}
			return nil
		})
		require.NoError(t, err)
	}
	assert.True(t, sawBindingReader, "the binding reader %s exists and was scanned", bindingReader)
}

// --- G4 / G8: settings write paths -------------------------------------------

// tiaErrorKeys decodes the keys detail of a 422.
func tiaErrorKeys(t *testing.T, rr *httptest.ResponseRecorder) []string {
	t.Helper()
	require.Equal(t, http.StatusUnprocessableEntity, rr.Code, rr.Body.String())
	var resp ErrorResponse
	require.NoError(t, json.Unmarshal(rr.Body.Bytes(), &resp), rr.Body.String())
	raw, _ := resp.Error.Details["keys"].([]interface{})
	out := make([]string, 0, len(raw))
	for _, k := range raw {
		out = append(out, k.(string))
	}
	return out
}

var tiaHubClassBodies = map[string]string{
	"nested":          `{"server":{"hub":{"class":"test"}}}`,
	"flat dotted":     `{"server.hub.class":"test"}`,
	"partly dotted":   `{"server.hub":{"class":"test"}}`,
	"case folded":     `{"Server":{"HUB":{"Class":"test"}}}`,
	"empty value":     `{"server":{"hub":{"class":""}}}`,
	"null value":      `{"server":{"hub":{"class":null}}}`,
	"with other keys": `{"default_model":"m1","server":{"hub":{"class":"test","auto_suspend_stalled":true}}}`,
}

func TestNeverAPIWritable_HubClassRefusedInFileMode(t *testing.T) {
	for name, body := range tiaHubClassBodies {
		t.Run(name, func(t *testing.T) {
			srv := &Server{}
			rr, settingsPath := fileModePutServerConfig(t, srv, body)
			assert.Equal(t, []string{config.HubClassKey}, tiaErrorKeys(t, rr))
			_, err := os.Stat(settingsPath)
			assert.True(t, os.IsNotExist(err), "a refused PUT writes no settings file")
		})
	}
}

func TestNeverAPIWritable_HubClassRefusedInDBAndWorkstationMode(t *testing.T) {
	for _, workstation := range []bool{false, true} {
		for name, body := range tiaHubClassBodies {
			t.Run(map[bool]string{false: "db", true: "workstation"}[workstation]+"/"+name, func(t *testing.T) {
				settingsPath := workstationHome(t)
				srv, st, _ := newSQLiteHubInMode(t, workstation, nil)
				require.Equal(t, workstation, srv.layer0Editable())
				before := hubSettingRevisions(t, st)
				rr := putServerConfig(t, srv, body)
				assert.Equal(t, []string{config.HubClassKey}, tiaErrorKeys(t, rr))
				data, err := os.ReadFile(settingsPath)
				require.NoError(t, err)
				assert.NotContains(t, string(data), "class")
				assert.Equal(t, before, hubSettingRevisions(t, st), "a refused PUT writes no DB row")
			})
		}
	}
}

func TestNeverAPIWritable_HubClassHasNoDBSection(t *testing.T) {
	layer1, layer0, _ := opsettings.ClassifyKeys([]string{config.HubClassKey})
	assert.Empty(t, layer1, "no Layer-1 section can store server.hub.class")
	assert.Equal(t, []string{config.HubClassKey}, layer0)
}

func TestNeverAPIWritable_GetDoesNotEchoHubClass(t *testing.T) {
	tmpHome := t.TempDir()
	t.Setenv("HOME", tmpHome)
	settingsPath := filepath.Join(tmpHome, ".scion", "settings.yaml")
	require.NoError(t, os.MkdirAll(filepath.Dir(settingsPath), 0o700))
	require.NoError(t, os.WriteFile(settingsPath, []byte("schema_version: \"1\"\nserver:\n  hub:\n    class: test\n"), 0o644))
	srv := &Server{}
	getRR := httptest.NewRecorder()
	srv.handleGetServerConfig(getRR)
	require.Equal(t, http.StatusOK, getRR.Code, getRR.Body.String())
	assert.NotContains(t, getRR.Body.String(), `"class"`)
	// The GET body echoes back cleanly.
	echo := httptest.NewRecorder()
	srv.handleAdminServerConfig(echo, adminRequest(http.MethodPut, "/api/v1/admin/server-config", getRR.Body.String()))
	assert.Equal(t, http.StatusOK, echo.Code, echo.Body.String())
	data, err := os.ReadFile(settingsPath)
	require.NoError(t, err)
	assert.Contains(t, string(data), "class: test", "the file value is preserved")
}

var tiaFederationBodies = map[string]string{
	"top-level":       `{"federation":{"enabled":false}}`,
	"settings layout": `{"server":{"federation":{"enabled":true}}}`,
	"flat dotted":     `{"server.federation.enabled":true}`,
}

func TestFederationRefusedWhileTierOn_FileMode(t *testing.T) {
	for name, body := range tiaFederationBodies {
		t.Run(name, func(t *testing.T) {
			srv := &Server{}
			enableTestAdminGateForTest(srv)
			rr, _ := fileModePutServerConfig(t, srv, body)
			keys := tiaErrorKeys(t, rr)
			require.NotEmpty(t, keys)
			assert.Contains(t, rr.Body.String(), errTestAdminFederationRefused.Error())
		})
	}
}

func TestFederationRefusedWhileTierOn_DBAndWorkstationMode(t *testing.T) {
	for _, workstation := range []bool{false, true} {
		for name, body := range tiaFederationBodies {
			t.Run(map[bool]string{false: "db", true: "workstation"}[workstation]+"/"+name, func(t *testing.T) {
				workstationHome(t)
				srv, st, _ := newSQLiteHubInMode(t, workstation, nil)
				enableTestAdminGateForTest(srv)
				before := hubSettingRevisions(t, st)
				// adminRequest carries a super-admin identity: the refusal
				// applies to every caller.
				rr := putServerConfig(t, srv, body)
				require.NotEmpty(t, tiaErrorKeys(t, rr))
				assert.Equal(t, before, hubSettingRevisions(t, st))
			})
		}
	}
}

func TestFederationAllowedPastGateWhileTierOff(t *testing.T) {
	srv := &Server{}
	assert.Empty(t, srv.gateProtectedSettingsKeys([]byte(`{"federation":{"enabled":false}}`)))
	enableTestAdminGateForTest(srv)
	assert.Equal(t, []string{"federation"}, srv.gateProtectedSettingsKeys([]byte(`{"federation":{"enabled":false}}`)))
}

func TestFederationSectionResetRefusedWhileTierOn(t *testing.T) {
	workstationHome(t)
	srv, _, _ := newSQLiteHubInMode(t, false, nil)
	enableTestAdminGateForTest(srv)
	rr := httptest.NewRecorder()
	srv.handleAdminServerConfigSectionReset(rr, adminRequest(http.MethodDelete, "/api/v1/admin/server-config/sections/federation", ""))
	assert.Equal(t, http.StatusUnprocessableEntity, rr.Code, rr.Body.String())
}

func TestFederationSnapshotNotInstalledWhileTierOn(t *testing.T) {
	workstationHome(t)
	srv, _, _ := newSQLiteHubInMode(t, false, nil)
	enableTestAdminGateForTest(srv)
	ApplySnapshot(srv, Layer1Snapshot{FederationConfig: &config.FederationConfig{
		Enabled:        true,
		TrustedIssuers: []config.TrustedIssuerConfig{{IssuerURL: "https://issuer.example.invalid", JWKSURL: "https://issuer.example.invalid/jwks"}},
	}})
	assert.Nil(t, srv.federationAuth.Load(), "no federation authenticator while the tier is on")
}

// --- Health summary ----------------------------------------------------------

func TestHealthSummary_TestAdminIndicators(t *testing.T) {
	for _, on := range []bool{false, true} {
		srv, _ := testServer(t)
		if on {
			enableTestAdminGateForTest(srv)
		}
		rec := doRequest(t, srv, http.MethodGet, "/api/v1/admin/health/summary", nil)
		require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
		var resp HealthSummaryResponse
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &resp))
		assert.Equal(t, on, resp.Hub.TestAdminIdentitiesEnabled)
		assert.False(t, resp.Hub.TestSuperAdminIdentitiesEnabled, "the super-admin kind is refused by this binary")
		require.NotNil(t, resp.Hub.LiveTestAdminIdentities)
		assert.Equal(t, 0, *resp.Hub.LiveTestAdminIdentities)
		body := rec.Body.String()
		for _, k := range []string{`"test_admin_identities_enabled"`, `"test_super_admin_identities_enabled"`, `"live_test_admin_identities"`, `"test_identities_enabled"`} {
			assert.Contains(t, body, k)
		}
	}
}

// --- Banner ------------------------------------------------------------------

func TestTestAdminBanner_EmittedThroughSinkAtLogLevelError(t *testing.T) {
	buf := tiaCaptureAudit(t)
	var slogBuf bytes.Buffer
	prev := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&slogBuf, &slog.HandlerOptions{Level: slog.LevelError})))
	t.Cleanup(func() { slog.SetDefault(prev) })

	_, _, err := tiaNewServer(t, tiaGateServerConfig())
	require.NoError(t, err)

	out := buf.String()
	require.True(t, strings.HasPrefix(out, testAdminAuditTag+" "), "tagged line: %q", out)
	lines := strings.Split(strings.TrimSpace(out), "\n")
	require.Len(t, lines, 1, "A0 emits only the gate-start line")
	var rec map[string]any
	require.NoError(t, json.Unmarshal([]byte(strings.TrimPrefix(lines[0], testAdminAuditTag+" ")), &rec))
	assert.Equal(t, testAdminAuditEventGateStart, rec["event"])
	assert.Equal(t, "WARN", rec["level"])
	assert.Equal(t, tiaHubID, rec["hub_id"])
	assert.Equal(t, config.HubClassTest, rec["hub_class"])
	assert.Equal(t, "2026-10-11T00:00:00Z", rec["marker_created_at"])
	assert.Equal(t, []any{string(testAdminKindHubAdmin)}, rec["kinds"])
	assert.Equal(t, "off", rec["federation"])
	sources, ok := rec["signing_key_sources"].(map[string]any)
	require.True(t, ok, "signing_key_sources present")
	for _, c := range testAdminSigningKeyClasses(false) {
		src, _ := sources[c.Class].(string)
		assert.True(t, signingKeySourceIsHubLocal(src), "%s: %q", c.Class, src)
	}
	assert.NotContains(t, slogBuf.String(), "TEST ADMIN TIER", "the banner does not go through slog")
}

type tiaFailWriter struct{}

func (tiaFailWriter) Write([]byte) (int, error) { return 0, errors.New("synthetic write failure") }

func TestTestAdminBanner_WriteFailureRefusesStartup(t *testing.T) {
	prev := testAdminAuditOutput
	testAdminAuditOutput = tiaFailWriter{}
	t.Cleanup(func() { testAdminAuditOutput = prev })
	_, _, err := tiaNewServer(t, tiaGateServerConfig())
	require.Error(t, err)
	assert.Contains(t, err.Error(), "startup banner")
}

// --- Broker check ------------------------------------------------------------

func tiaBroker(t *testing.T, s store.Store, id, status string, labels map[string]string) {
	t.Helper()
	require.NoError(t, s.CreateRuntimeBroker(context.Background(), &store.RuntimeBroker{
		ID: id, Name: "broker-" + id[len(id)-4:], Slug: "broker-" + id[len(id)-4:], Status: status, Labels: labels,
		Created: time.Now(), Updated: time.Now(),
	}))
}

func TestTestAdminBroker_RemoteRegistrationRefusedWhileTierOn(t *testing.T) {
	srv, _ := testServer(t)
	enableTestAdminGateForTest(srv)
	srv.SetEmbeddedBrokerID(tiaColocatedBrokerID)

	for _, body := range []map[string]interface{}{
		{"name": "remote-broker"},
		{"name": "remote-broker", "brokerId": tiaRemoteBrokerID},
	} {
		rec := doRequestLoopback(t, srv, http.MethodPost, "/api/v1/brokers", body)
		require.Equal(t, http.StatusForbidden, rec.Code, rec.Body.String())
		assert.Contains(t, rec.Body.String(), ErrCodeTestAdminRemoteBrokerRefused)
	}

	rec := doRequestNoAuthLoopback(t, srv, http.MethodPost, "/api/v1/brokers/join",
		map[string]interface{}{"brokerId": tiaRemoteBrokerID, "joinToken": "synthetic-join-token"})
	require.Equal(t, http.StatusForbidden, rec.Code, rec.Body.String())
	assert.Contains(t, rec.Body.String(), ErrCodeTestAdminRemoteBrokerRefused)
}

func TestTestAdminBroker_ColocatedRegistrationAllowed(t *testing.T) {
	srv, _ := testServer(t)
	enableTestAdminGateForTest(srv)
	srv.SetEmbeddedBrokerID(tiaColocatedBrokerID)

	rr := httptest.NewRecorder()
	assert.False(t, srv.refuseTestAdminBrokerRegistration(rr, tiaColocatedBrokerID), "the co-located broker is admitted")
	rr = httptest.NewRecorder()
	assert.True(t, srv.refuseTestAdminBrokerRegistration(rr, tiaRemoteBrokerID))
	assert.Equal(t, http.StatusForbidden, rr.Code)

	// Through the HTTP route the co-located id passes the gate (whatever
	// the registration itself then answers, it is not the gate refusal).
	rec := doRequestLoopback(t, srv, http.MethodPost, "/api/v1/brokers",
		map[string]interface{}{"name": "colocated", "brokerId": tiaColocatedBrokerID})
	assert.NotContains(t, rec.Body.String(), ErrCodeTestAdminRemoteBrokerRefused, rec.Body.String())
}

func TestTestAdminBroker_RegistrationUnaffectedWhileTierOff(t *testing.T) {
	srv, _ := testServer(t)
	rr := httptest.NewRecorder()
	assert.False(t, srv.refuseTestAdminBrokerRegistration(rr, tiaRemoteBrokerID))
	rec := doRequestLoopback(t, srv, http.MethodPost, "/api/v1/brokers", map[string]interface{}{"name": "remote-broker"})
	assert.Equal(t, http.StatusCreated, rec.Code, rec.Body.String())
}

func TestTestAdminBroker_AuthenticationAdmission(t *testing.T) {
	srv, s := testServer(t)
	tiaBroker(t, s, tiaPluginBrokerID, store.BrokerStatusOnline, map[string]string{pluginBrokerLabel: "chat"})
	srv.RegisterInProcessPluginBroker(tiaPluginBrokerID)
	ctx := context.Background()

	// Tier off: nothing is refused here.
	assert.NoError(t, srv.testAdminBrokerAdmission(ctx, tiaRemoteBrokerID))

	enableTestAdminGateForTest(srv)
	srv.SetEmbeddedBrokerID(tiaColocatedBrokerID)
	assert.NoError(t, srv.testAdminBrokerAdmission(ctx, tiaColocatedBrokerID))
	assert.NoError(t, srv.testAdminBrokerAdmission(ctx, tiaPluginBrokerID), "plugin records this process provisioned")
	assert.ErrorIs(t, srv.testAdminBrokerAdmission(ctx, tiaRemoteBrokerID), ErrTestAdminRemoteBrokerRefused)
	assert.ErrorIs(t, srv.testAdminBrokerAdmission(ctx, ""), ErrTestAdminRemoteBrokerRefused)

	// The HMAC validator consults the admission before any credential.
	require.NotNil(t, srv.brokerAuthService)
	req := httptest.NewRequest(http.MethodGet, "/api/v1/runtime-brokers/connect", nil)
	req.Header.Set(HeaderBrokerID, tiaRemoteBrokerID)
	_, err := srv.brokerAuthService.ValidateBrokerSignature(ctx, req)
	assert.ErrorIs(t, err, ErrTestAdminRemoteBrokerRefused)
	_, err = srv.brokerAuthService.ValidateBrokerSignatureWithRotation(ctx, req)
	assert.ErrorIs(t, err, ErrTestAdminRemoteBrokerRefused)
}

func TestTestAdminBroker_StartupBrokerSetCheck(t *testing.T) {
	buf := tiaCaptureAudit(t)
	srv, s := testServer(t)
	ctx := context.Background()
	tiaBroker(t, s, tiaColocatedBrokerID, store.BrokerStatusOnline, nil)
	tiaBroker(t, s, tiaPluginBrokerID, store.BrokerStatusOnline, map[string]string{pluginBrokerLabel: "chat"})
	srv.RegisterInProcessPluginBroker(tiaPluginBrokerID)
	tiaBroker(t, s, tiaStaleOfflineID, store.BrokerStatusOffline, nil)

	// Tier off: no check.
	tiaBroker(t, s, tiaRemoteOnlineID, store.BrokerStatusOnline, nil)
	assert.NoError(t, srv.VerifyTestAdminBrokerSet(ctx))

	enableTestAdminGateForTest(srv)
	srv.SetEmbeddedBrokerID(tiaColocatedBrokerID)
	err := srv.VerifyTestAdminBrokerSet(ctx)
	require.ErrorIs(t, err, ErrTestAdminRemoteBrokerActive)
	assert.Contains(t, err.Error(), tiaRemoteOnlineID)

	require.NoError(t, s.DeleteRuntimeBroker(ctx, tiaRemoteOnlineID))
	assert.NoError(t, srv.VerifyTestAdminBrokerSet(ctx), "co-located, plugin and offline brokers pass")
	out := buf.String()
	assert.Contains(t, out, testAdminAuditEventBrokerSet)
	assert.Contains(t, out, tiaColocatedBrokerID)
	assert.Contains(t, out, tiaPluginBrokerID)
}

// B1 regression: a broker whose record carries the plugin label but that
// this process did not provision is neither admitted nor skipped.
func TestTestAdminBroker_ForgedPluginLabelNotTrusted(t *testing.T) {
	tiaCaptureAudit(t)
	srv, s := testServer(t)
	ctx := context.Background()
	forged := map[string]string{pluginBrokerLabel: "x"}
	tiaBroker(t, s, tiaRemoteOnlineID, store.BrokerStatusOnline, forged)
	tiaBroker(t, s, tiaStaleOfflineID, store.BrokerStatusOffline, forged)
	enableTestAdminGateForTest(srv)
	srv.SetEmbeddedBrokerID(tiaColocatedBrokerID)

	for _, id := range []string{tiaRemoteOnlineID, tiaStaleOfflineID} {
		assert.ErrorIs(t, srv.testAdminBrokerAdmission(ctx, id), ErrTestAdminRemoteBrokerRefused, id)
	}
	err := srv.VerifyTestAdminBrokerSet(ctx)
	require.ErrorIs(t, err, ErrTestAdminRemoteBrokerActive)
	assert.Contains(t, err.Error(), tiaRemoteOnlineID)
}

// While the tier is on, no API caller may write the plugin label: not on a
// broker update, not on registration.
func TestTestAdminBroker_PluginLabelReservedWhileTierOn(t *testing.T) {
	srv, s := testServer(t)
	tiaBroker(t, s, tiaRemoteBrokerID, store.BrokerStatusOffline, nil)
	body := map[string]interface{}{"labels": map[string]string{pluginBrokerLabel: "x"}}

	// Tier off: the existing behaviour is unchanged.
	rr := httptest.NewRecorder()
	assert.False(t, srv.refuseTestAdminPluginLabel(rr, map[string]string{pluginBrokerLabel: "x"}))

	enableTestAdminGateForTest(srv)
	rec := doRequest(t, srv, http.MethodPatch, "/api/v1/runtime-brokers/"+tiaRemoteBrokerID, body)
	require.Equal(t, http.StatusUnprocessableEntity, rec.Code, rec.Body.String())
	b, err := s.GetRuntimeBroker(context.Background(), tiaRemoteBrokerID)
	require.NoError(t, err)
	_, has := b.Labels[pluginBrokerLabel]
	assert.False(t, has, "the label was not written")

	rr = httptest.NewRecorder()
	assert.True(t, srv.refuseTestAdminPluginLabel(rr, map[string]string{pluginBrokerLabel: "x"}))
	assert.Equal(t, http.StatusUnprocessableEntity, rr.Code)
	rr = httptest.NewRecorder()
	assert.False(t, srv.refuseTestAdminPluginLabel(rr, map[string]string{"team": "a"}))
}

// N5: when the co-located broker failed to register, the startup refusal
// names that failure.
func TestTestAdminBroker_StartupCheckNamesColocatedRegistrationFailure(t *testing.T) {
	tiaCaptureAudit(t)
	srv, s := testServer(t)
	tiaBroker(t, s, tiaColocatedBrokerID, store.BrokerStatusOnline, nil)
	enableTestAdminGateForTest(srv)
	srv.EmbeddedBrokerRegistrationFailed(errors.New("synthetic registration failure"))
	err := srv.VerifyTestAdminBrokerSet(context.Background())
	require.ErrorIs(t, err, ErrTestAdminRemoteBrokerActive)
	assert.Contains(t, err.Error(), "co-located broker failed to register")
	assert.Contains(t, err.Error(), "synthetic registration failure")
}

func TestVerifyTestAdminFederationOff(t *testing.T) {
	workstationHome(t)
	srv, _, _ := newSQLiteHubInMode(t, false, nil)
	assert.NoError(t, srv.VerifyTestAdminFederationOff(), "tier off: no check")
	srv.config.Federation.Enabled = true
	assert.NoError(t, srv.VerifyTestAdminFederationOff(), "tier off: no check")

	enableTestAdminGateForTest(srv)
	assert.ErrorIs(t, srv.VerifyTestAdminFederationOff(), ErrTestAdminFederationConfigured)
	srv.config.Federation = config.FederationConfig{}
	assert.NoError(t, srv.VerifyTestAdminFederationOff())
}

// --- Signing-key completeness (advisor A1-adv) --------------------------------

// tiaSecretKeyClasses classifies every SecretKey* constant in pkg/hub.
var tiaSecretKeyClasses = map[string]string{
	"SecretKeyUserSigningKey":        "user_jwt",
	"SecretKeyAgentSigningKey":       "agent_token",
	"SecretKeyDownloadSigningKey":    "download_url",
	"SecretKeyArtifactViewKey":       "artifact_view_url",
	"SecretKeyArtifactAppBindingKey": "artifact_app_binding",
	"SecretKeyArtifactLinkTokenKEK":  "exempt: dedicated KEK for envelope-encrypting artifact share-link tokens at rest; signs no credential",
	"SecretKeyAttachmentDeliveryKey": "attachment_delivery",
	"SecretKeyPortViewKey":           "port_view_url",
	"SecretKeyListCursorKey":         "list_cursor",
	"SecretKeyGitHubScopeKey":        "exempt: keys GitHub cooldown/cache scope identifiers; signs no credential",
	"SecretKeyOIDCSigningKey":        "oidc",
	"SecretKeyOIDCKeyset":            "oidc", // the same manager's persisted keyset
}

// tiaKeyMaterialPrimitives are calls that create, load or use signing,
// sealing or MAC key material, keyed by import path and function. Calls
// are resolved through each file's imports (path, not local name), so an
// aliased import is still seen. Every call site under pkg/hub (all
// subpackages) must be classified.
var tiaKeyMaterialPrimitives = map[string]bool{
	"crypto/hmac.New":                                                   true,
	"crypto/rsa.GenerateKey":                                            true,
	"crypto/ed25519.GenerateKey":                                        true,
	"crypto/ed25519.NewKeyFromSeed":                                     true,
	"crypto/ecdsa.GenerateKey":                                          true,
	"crypto/aes.NewCipher":                                              true,
	"crypto/cipher.NewGCM":                                              true,
	"crypto/x509.ParsePKCS1PrivateKey":                                  true,
	"crypto/x509.ParsePKCS8PrivateKey":                                  true,
	"crypto/x509.ParseECPrivateKey":                                     true,
	"golang.org/x/crypto/chacha20poly1305.New":                          true,
	"github.com/go-jose/go-jose/v4.NewSigner":                           true,
	"github.com/gorilla/sessions.NewCookieStore":                        true,
	"github.com/gorilla/securecookie.New":                               true,
	"github.com/GoogleCloudPlatform/scion/pkg/conduit/grant.NewRingKey": true,
	// keyring.CookieCodecs builds the web session cookie codecs (securecookie
	// keys derived per keyring generation) outside pkg/hub (ptone/scion#1530).
	"github.com/GoogleCloudPlatform/scion/pkg/keyring.CookieCodecs": true,
}

// tiaDefaultImportNames are the package names of the primitive import
// paths, used when a file imports one without an explicit name.
var tiaDefaultImportNames = map[string]string{
	"crypto/hmac": "hmac", "crypto/rsa": "rsa", "crypto/ed25519": "ed25519", "crypto/ecdsa": "ecdsa",
	"crypto/aes": "aes", "crypto/cipher": "cipher", "crypto/x509": "x509",
	"golang.org/x/crypto/chacha20poly1305":                   "chacha20poly1305",
	"github.com/go-jose/go-jose/v4":                          "jose",
	"github.com/gorilla/sessions":                            "sessions",
	"github.com/gorilla/securecookie":                        "securecookie",
	"github.com/GoogleCloudPlatform/scion/pkg/conduit/grant": "grant",
	"github.com/GoogleCloudPlatform/scion/pkg/keyring":       "keyring",
}

// tiaKeyMaterialSites maps "path:function:importpath.Func" (path relative
// to pkg/hub) to a signing-key class of testAdminSigningKeyClasses, or to
// "exempt: <reason>" for key material that never signs a credential a test
// identity could carry elsewhere.
var tiaKeyMaterialSites = map[string]string{
	"agenttoken.go:NewAgentTokenService:github.com/go-jose/go-jose/v4.NewSigner":                    "agent_token",
	"usertoken.go:NewUserTokenService:github.com/go-jose/go-jose/v4.NewSigner":                      "user_jwt",
	"agenttoken.go:newRingAgentTokenService:github.com/go-jose/go-jose/v4.NewSigner":                "agent_token",
	"usertoken.go:newRingUserTokenService:github.com/go-jose/go-jose/v4.NewSigner":                  "user_jwt",
	"oidckeys/oidckeys.go:NewOIDCKeyManager:github.com/go-jose/go-jose/v4.NewSigner":                "oidc",
	"oidckeys/oidckeys.go:RotateKey:github.com/go-jose/go-jose/v4.NewSigner":                        "oidc",
	"oidckeys/oidckeys.go:refreshKeysFromDB:github.com/go-jose/go-jose/v4.NewSigner":                "oidc",
	"oidckeys/oidckeys.go:GenerateRSAKeyPair:crypto/rsa.GenerateKey":                                "oidc",
	"oidckeys/oidckeys.go:DecodePEMPrivateKey:crypto/x509.ParsePKCS8PrivateKey":                     "oidc",
	"download_signing.go:computeSkillFileHMAC:crypto/hmac.New":                                      "download_url",
	"internal/portview/capability.go:mac:crypto/hmac.New":                                           "port_view_url",
	"internal/portview/capability.go:macKeyed:crypto/hmac.New":                                      "port_view_url",
	"download_signing.go:computeSkillFileHMACv2:crypto/hmac.New":                                    "download_url",
	"handlers_trajectory_segments.go:computeTrajectoryUploadHMAC:crypto/hmac.New":                   "download_url",
	"handlers_trajectory_segments.go:computeTrajectoryUploadHMACv2:crypto/hmac.New":                 "download_url",
	"handlers_trajectory_read.go:computeTrajectoryDownloadHMAC:crypto/hmac.New":                     "download_url",
	"handlers_trajectory_read.go:computeTrajectoryDownloadHMACv2:crypto/hmac.New":                   "download_url",
	"attachment_delivery.go:deliveryMACv2:crypto/hmac.New":                                          "attachment_delivery",
	"attachment_delivery.go:deliveryMAC:crypto/hmac.New":                                            "attachment_delivery",
	"list_cursor_sealer.go:listCursorAEAD:crypto/aes.NewCipher":                                     "list_cursor",
	"list_cursor_sealer.go:listCursorAEAD:crypto/cipher.NewGCM":                                     "list_cursor",
	"conduit_grants.go:bootstrap:github.com/GoogleCloudPlatform/scion/pkg/conduit/grant.NewRingKey": "conduit_grant",
	"conduit_grants.go:rotate:github.com/GoogleCloudPlatform/scion/pkg/conduit/grant.NewRingKey":    "conduit_grant",
	"web.go:NewWebServer:github.com/GoogleCloudPlatform/scion/pkg/keyring.CookieCodecs":             "web_session",
	"handlers_test_identity_web.go:newTestIdentityWebState:github.com/gorilla/securecookie.New":     "exempt: test identity web session marker key, hub-local by construction (generated at test-infra mark, stored with the DB marker, never derived from any shared secret; DEC-8)",
	"brokerauth.go:computeHMAC:crypto/hmac.New":                                                     "exempt: per-broker HMAC secret, generated per broker; authenticates a broker to this hub, never a user",
	"authz/accessconstraint/access_constraint_preview.go:issueToken:crypto/hmac.New":                "exempt: preview token key, random per process and memory-only",
	"authz/accessconstraint/access_constraint_preview.go:ValidateToken:crypto/hmac.New":             "exempt: preview token key, random per process and memory-only",
	"conduit_admission.go:newConduitAdmissionAEAD:crypto/aes.NewCipher":                             "exempt: admission token key, derived only from the shared signing secret or the keyring signing ring (source keyring), both of which the test admin tier refuses (G7), so it is never live there; it seals relay admission tokens, never a credential a test identity could carry",
	"conduit_admission.go:newConduitAdmissionAEAD:crypto/cipher.NewGCM":                             "exempt: admission token key, derived only from the shared signing secret or the keyring signing ring (source keyring), both of which the test admin tier refuses (G7), so it is never live there; it seals relay admission tokens, never a credential a test identity could carry",
	"githubapp/githubapp.go:GenerateJWT:github.com/go-jose/go-jose/v4.NewSigner":                    "exempt: GitHub App key; signs requests to GitHub, never a hub credential",
	"github_credential.go:secretCredentialScope:crypto/hmac.New":                                    "exempt: keys GitHub cooldown/cache scope identifiers; signs no credential",
	"githubapp/githubapp.go:ParsePrivateKey:crypto/x509.ParsePKCS1PrivateKey":                       "exempt: GitHub App key; signs requests to GitHub, never a hub credential",
	"githubapp/githubapp.go:ParsePrivateKey:crypto/x509.ParsePKCS8PrivateKey":                       "exempt: GitHub App key; signs requests to GitHub, never a hub credential",
	"trigger/source/hmac.go:VerifyHMACSHA256Hex:crypto/hmac.New":                                    "exempt: canonical prefixed HMAC-SHA256 verifier (shared by githubapp.VerifyWebhookSignature, trigger/github, and trigger github_v1); signs no hub credential",
	"git_ssh_key.go:generateProjectSSHKey:crypto/ed25519.GenerateKey":                               "exempt: generates a project-scoped Git SSH keypair stored in the project secret backend; signs no hub credential",
	"trigger/signature.go:computeScionV1MAC:crypto/hmac.New":                                        "exempt: computes/verifies inbound webhook scion_v1 HMAC-SHA256 with per-endpoint secret; signs no hub credential",
	"trigger/verifier_github_v1.go:SignGitHubV1:crypto/hmac.New":                                    "exempt: computes inbound webhook github_v1 HMAC-SHA256 for live test send with per-endpoint secret; signs no hub credential",
	"trigger/verifier_stripe_v1.go:computeStripeV1MAC:crypto/hmac.New":                              "exempt: computes/verifies inbound webhook stripe_v1 HMAC-SHA256 with per-endpoint secret; signs no hub credential",
	"internal/linkcipher/cipher.go:aesGCMSeal:crypto/aes.NewCipher":                                 "exempt: envelope encryption at rest for artifact share-link tokens under a dedicated KEK; signs no hub credential",
	"internal/linkcipher/cipher.go:aesGCMSeal:crypto/cipher.NewGCM":                                 "exempt: envelope encryption at rest for artifact share-link tokens under a dedicated KEK; signs no hub credential",
	"internal/linkcipher/cipher.go:aesGCMOpen:crypto/aes.NewCipher":                                 "exempt: envelope decryption at rest for artifact share-link tokens under a dedicated KEK; signs no hub credential",
	"internal/linkcipher/cipher.go:aesGCMOpen:crypto/cipher.NewGCM":                                 "exempt: envelope decryption at rest for artifact share-link tokens under a dedicated KEK; signs no hub credential",
}

// Every signing-key source in pkg/hub (all subpackages) is classified:
// SecretKey* constants, ensureSigningKey call sites, and key-material
// primitives that do not go through a SecretKey* constant (the conduit
// grant ring and the web session cookie key were found that way). A new
// source fails this test until it is added to testAdminSigningKeyClasses
// or exempted with a reason.
func TestSigningKeySource_EveryKeySourceClassified(t *testing.T) {
	classes := map[string]bool{}
	for _, c := range testAdminSigningKeyClasses(true) {
		classes[c.Class] = true
	}
	checkClass := func(where, class string) {
		if strings.HasPrefix(class, "exempt: ") {
			return
		}
		assert.True(t, classes[class], "%s maps to %q, which testAdminSigningKeyClasses does not check", where, class)
	}

	fset := token.NewFileSet()
	seenConst := map[string]bool{}
	seenSite := map[string]bool{}
	// pkgmove:scan-covers pkg/hub/...
	// recursive walk of pkg/hub (".", no SkipDir): covers every directory below it.
	err := filepath.Walk(".", func(path string, info os.FileInfo, err error) error {
		if err != nil {
			return err
		}
		if info.IsDir() || !strings.HasSuffix(path, ".go") || strings.HasSuffix(path, "_test.go") {
			return nil
		}
		f, err := parser.ParseFile(fset, path, nil, 0)
		if err != nil {
			return err
		}
		rel := filepath.ToSlash(path)
		// Local name -> import path, for the primitive packages.
		imports := map[string]string{}
		for _, is := range f.Imports {
			ip, err := strconv.Unquote(is.Path.Value)
			require.NoError(t, err)
			name, known := tiaDefaultImportNames[ip]
			if is.Name != nil {
				name, known = is.Name.Name, true
			}
			if known {
				imports[name] = ip
			}
		}
		for _, decl := range f.Decls {
			switch d := decl.(type) {
			case *ast.GenDecl:
				if d.Tok != token.CONST {
					continue
				}
				for _, spec := range d.Specs {
					for _, name := range spec.(*ast.ValueSpec).Names {
						if strings.HasPrefix(name.Name, "SecretKey") {
							seenConst[name.Name] = true
							class, ok := tiaSecretKeyClasses[name.Name]
							if assert.True(t, ok, "%s: unclassified signing-key constant %s", rel, name.Name) {
								checkClass(name.Name, class)
							}
						}
					}
				}
			case *ast.FuncDecl:
				ast.Inspect(d, func(n ast.Node) bool {
					call, ok := n.(*ast.CallExpr)
					if !ok {
						return true
					}
					sel, ok := call.Fun.(*ast.SelectorExpr)
					if !ok {
						return true
					}
					if sel.Sel.Name == "ensureSigningKey" && len(call.Args) >= 2 {
						arg, ok := call.Args[1].(*ast.Ident)
						if assert.True(t, ok, "%s: ensureSigningKey key name must be a SecretKey* constant", fset.Position(call.Pos())) {
							_, known := tiaSecretKeyClasses[arg.Name]
							assert.True(t, known, "%s: ensureSigningKey(%s) is not classified", fset.Position(call.Pos()), arg.Name)
						}
					}
					if pkg, ok := sel.X.(*ast.Ident); ok {
						if ip, ok := imports[pkg.Name]; ok && tiaKeyMaterialPrimitives[ip+"."+sel.Sel.Name] {
							key := rel + ":" + d.Name.Name + ":" + ip + "." + sel.Sel.Name
							seenSite[key] = true
							class, ok := tiaKeyMaterialSites[key]
							if assert.True(t, ok, "%s: unclassified key material %s", fset.Position(call.Pos()), key) {
								checkClass(key, class)
							}
						}
					}
					return true
				})
			}
		}
		return nil
	})
	require.NoError(t, err)
	for name := range tiaSecretKeyClasses {
		assert.True(t, seenConst[name], "stale constant classification %s", name)
	}
	for key := range tiaKeyMaterialSites {
		assert.True(t, seenSite[key], "stale key-material classification %s", key)
	}
	// Every checked class is reached by at least one source.
	reached := map[string]bool{}
	for _, c := range tiaSecretKeyClasses {
		reached[c] = true
	}
	for _, c := range tiaKeyMaterialSites {
		reached[c] = true
	}
	for c := range classes {
		assert.True(t, reached[c], "class %s has no classified source", c)
	}
}

// The admitted broker set grows only from cmd: no production pkg/hub file
// (any subpackage) calls RegisterInProcessPluginBroker; only its own
// definition names it.
func TestRegisterInProcessPluginBroker_CalledOnlyFromCmd(t *testing.T) {
	fset := token.NewFileSet()
	// pkgmove:scan-covers pkg/hub/...
	// recursive walk of pkg/hub (".", no SkipDir): covers every directory below it.
	err := filepath.Walk(".", func(path string, info os.FileInfo, err error) error {
		if err != nil {
			return err
		}
		if info.IsDir() || !strings.HasSuffix(path, ".go") || strings.HasSuffix(path, "_test.go") {
			return nil
		}
		f, err := parser.ParseFile(fset, path, nil, 0)
		if err != nil {
			return err
		}
		ast.Inspect(f, func(n ast.Node) bool {
			if sel, ok := n.(*ast.SelectorExpr); ok && sel.Sel.Name == "RegisterInProcessPluginBroker" {
				t.Errorf("%s: pkg/hub must not call RegisterInProcessPluginBroker", fset.Position(sel.Pos()))
			}
			return true
		})
		return nil
	})
	require.NoError(t, err)
}

// Advisor B1 shape: the plugin label is never stored from a client, in any
// tier state; an existing hub-set value survives a PATCH.
func TestReservedPluginLabelNeverStoredFromClient(t *testing.T) {
	srv, s := testServer(t)
	ctx := context.Background()
	assert.Equal(t, map[string]string{"team": "a", "scion.io/broker-type": "external"},
		registrationLabels(map[string]string{"team": "a", pluginBrokerLabel: "x"}))
	assert.Nil(t, stripReservedBrokerLabels(nil))

	// PATCH on an ordinary broker: the label is dropped.
	tiaBroker(t, s, tiaRemoteBrokerID, store.BrokerStatusOffline, nil)
	rec := doRequest(t, srv, http.MethodPatch, "/api/v1/runtime-brokers/"+tiaRemoteBrokerID,
		map[string]interface{}{"labels": map[string]string{"team": "a", pluginBrokerLabel: "x"}})
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	b, err := s.GetRuntimeBroker(ctx, tiaRemoteBrokerID)
	require.NoError(t, err)
	assert.Equal(t, map[string]string{"team": "a"}, b.Labels)

	// PATCH on a hub-provisioned plugin record: the stored value is kept.
	tiaBroker(t, s, tiaPluginBrokerID, store.BrokerStatusOnline, map[string]string{pluginBrokerLabel: "chat"})
	rec = doRequest(t, srv, http.MethodPatch, "/api/v1/runtime-brokers/"+tiaPluginBrokerID,
		map[string]interface{}{"labels": map[string]string{"team": "b", pluginBrokerLabel: "other"}})
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	b, err = s.GetRuntimeBroker(ctx, tiaPluginBrokerID)
	require.NoError(t, err)
	assert.Equal(t, map[string]string{"team": "b", pluginBrokerLabel: "chat"}, b.Labels)

	// Registration: the label is not stored.
	rec = doRequestLoopback(t, srv, http.MethodPost, "/api/v1/brokers",
		map[string]interface{}{"name": "labelled-broker", "labels": map[string]string{"team": "c", pluginBrokerLabel: "x"}})
	require.Equal(t, http.StatusCreated, rec.Code, rec.Body.String())
	var resp CreateBrokerRegistrationResponse
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &resp))
	b, err = s.GetRuntimeBroker(ctx, resp.BrokerID)
	require.NoError(t, err)
	_, has := b.Labels[pluginBrokerLabel]
	assert.False(t, has, "registration must not store the plugin label")
	assert.Equal(t, "c", b.Labels["team"])
}

// G7 at construction in keyring mode: the hub re-check refuses with
// keyring_signing, before (and whatever) SharedSigningSecret says; the
// source-order guard TestValidateTestAdminGateConfig_KeyringRefusalPrecedesSharedSecret
// pins that the shared secret is not read on that path. The legacy adapter
// is legacy mode: the shared-secret refusal still applies there.
func TestTestAdminGate_KeyringModeRefusesBeforeSharedSecret(t *testing.T) {
	ka, _ := krRollout(t)
	for name, mutate := range map[string]func(*ServerConfig){
		"keyring file": func(c *ServerConfig) { c.Keyring = ka; c.KeyringConfigured = true },
		"keyring file and a shared secret": func(c *ServerConfig) {
			c.Keyring = ka
			c.KeyringConfigured = true
			c.SharedSigningSecret = "synthetic-test-secret"
		},
		"configured, not loaded": func(c *ServerConfig) { c.KeyringConfigured = true },
	} {
		t.Run(name, func(t *testing.T) {
			cfg := tiaGateServerConfig()
			mutate(&cfg)
			err := validateTestAdminGateConfig(cfg, true)
			require.Error(t, err)
			assert.True(t, errors.Is(err, ErrTestAdminKeyringSigning), "got %v", err)
		})
	}
	cfg := tiaGateServerConfig()
	cfg.Keyring = keyring.Legacy("synthetic-test-secret")
	cfg.SharedSigningSecret = "synthetic-test-secret"
	err := validateTestAdminGateConfig(cfg, true)
	require.Error(t, err)
	assert.True(t, errors.Is(err, ErrTestAdminSharedSigningSecret), "got %v", err)
}
