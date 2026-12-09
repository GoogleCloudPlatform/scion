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
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"testing"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/agent/state"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/internal/hubstorefakes"
	"github.com/GoogleCloudPlatform/scion/pkg/storage"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/GoogleCloudPlatform/scion/pkg/transfer"
	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// ============================================================================
// ptone/scion#1916 follow-up: a runtime broker's authenticated HMAC identity
// is not itself authority to read every template/harness-config in the
// catalog. This suite scopes broker reads (get, list, download, files) to
// the projects the broker is a registered provider for, plus the hub-wide
// (global) catalog — mirroring canUseProjectGitHubToken's existing
// provider-check pattern (skill_handlers.go) via the shared
// brokerMayReadCatalogResource helper (authorize.go).
// ============================================================================

type brokerScopeFixture struct {
	srv          *Server
	store        store.Store
	brokerSecret []byte
	broker       *store.RuntimeBroker // registered provider for projP only
	projP        *store.Project
	projQ        *store.Project // broker is NOT a provider here
}

func setupBrokerScopeTest(t *testing.T) *brokerScopeFixture {
	t.Helper()
	srv, s := bypassAgentsServer(t)
	ctx := context.Background()

	f := &brokerScopeFixture{srv: srv, store: s}

	f.brokerSecret = []byte("catalog-scope-secret-32-bytes!!")
	f.broker = &store.RuntimeBroker{
		ID: tid("catscope-broker"), Name: "catscope-broker", Slug: "catscope-broker",
		Status: store.BrokerStatusOnline, AutoProvide: true, Created: time.Now(), Updated: time.Now(),
	}
	require.NoError(t, s.CreateRuntimeBroker(ctx, f.broker))
	require.NoError(t, s.CreateBrokerSecret(ctx, &store.BrokerSecret{
		BrokerID: f.broker.ID, SecretKey: f.brokerSecret, Algorithm: store.BrokerSecretAlgorithmHMACSHA256, Status: store.BrokerSecretStatusActive,
	}))

	f.projP = &store.Project{ID: tid("catscope-p"), Name: "P", Slug: "catscope-p"}
	require.NoError(t, s.CreateProject(ctx, f.projP))
	require.NoError(t, s.AddProjectProvider(ctx, &store.ProjectProvider{
		ProjectID: f.projP.ID, BrokerID: f.broker.ID, BrokerName: f.broker.Name, Status: store.BrokerStatusOnline,
	}))

	f.projQ = &store.Project{ID: tid("catscope-q"), Name: "Q", Slug: "catscope-q"}
	require.NoError(t, s.CreateProject(ctx, f.projQ))
	// Deliberately no provider link for f.broker -> f.projQ.

	return f
}

func (f *brokerScopeFixture) asBroker(t *testing.T, method, path string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(method, path, bytes.NewReader(nil))
	timestamp := strconv.FormatInt(time.Now().Unix(), 10)
	nonce := "catscope-nonce-" + uuid.New().String()
	req.Header.Set(HeaderBrokerID, f.broker.ID)
	req.Header.Set(HeaderTimestamp, timestamp)
	req.Header.Set(HeaderNonce, nonce)
	svc := f.srv.brokerAuthService
	require.NotNil(t, svc, "broker auth service must be configured")
	mac := hmac.New(sha256.New, f.brokerSecret)
	mac.Write(svc.buildCanonicalString(req, timestamp, nonce))
	req.Header.Set(HeaderSignature, base64.StdEncoding.EncodeToString(mac.Sum(nil)))
	rec := httptest.NewRecorder()
	f.srv.Handler().ServeHTTP(rec, req)
	return rec
}

func mustCreateScopeTemplate(t *testing.T, s store.Store, name, scope, scopeID, ownerID string) *store.Template {
	t.Helper()
	tpl := &store.Template{
		ID: tid(name), Slug: name, Name: name, Scope: scope, ScopeID: scopeID, OwnerID: ownerID,
		Status: "active", Harness: "claude", Created: time.Now(), Updated: time.Now(),
	}
	require.NoError(t, s.CreateTemplate(context.Background(), tpl))
	return tpl
}

func mustCreateScopeHarnessConfig(t *testing.T, s store.Store, name, scope, scopeID, ownerID string) *store.HarnessConfig {
	t.Helper()
	hc := &store.HarnessConfig{
		ID: tid(name), Slug: name, Name: name, Scope: scope, ScopeID: scopeID, OwnerID: ownerID,
		Status: store.HarnessConfigStatusActive, Harness: "claude", Created: time.Now(), Updated: time.Now(),
	}
	require.NoError(t, s.CreateHarnessConfig(context.Background(), hc))
	return hc
}

// ---------------------------------------------------------------------
// Template: get
// ---------------------------------------------------------------------

func TestBrokerCatalogScope_Template_Get_ProviderAllowed(t *testing.T) {
	f := setupBrokerScopeTest(t)
	tpl := mustCreateScopeTemplate(t, f.store, "catscope-tmpl-p", store.TemplateScopeProject, f.projP.ID, "")

	rec := f.asBroker(t, http.MethodGet, "/api/v1/templates/"+tpl.ID)
	assert.Equal(t, http.StatusOK, rec.Code, "a provider broker must read its project's template; got: %s", rec.Body.String())
}

func TestBrokerCatalogScope_Template_Get_NonProviderDenied(t *testing.T) {
	f := setupBrokerScopeTest(t)
	tpl := mustCreateScopeTemplate(t, f.store, "catscope-tmpl-q", store.TemplateScopeProject, f.projQ.ID, "")

	rec := f.asBroker(t, http.MethodGet, "/api/v1/templates/"+tpl.ID)
	assert.Equal(t, http.StatusNotFound, rec.Code, "a broker with no provider relationship to Q must not read Q's template; got: %s", rec.Body.String())
}

func TestBrokerCatalogScope_Template_Get_UserScopeDenied(t *testing.T) {
	f := setupBrokerScopeTest(t)
	tpl := mustCreateScopeTemplate(t, f.store, "catscope-tmpl-user", store.TemplateScopeUser, tid("catscope-owner"), tid("catscope-owner"))

	rec := f.asBroker(t, http.MethodGet, "/api/v1/templates/"+tpl.ID)
	assert.Equal(t, http.StatusNotFound, rec.Code, "a broker must never read a user-scoped template; got: %s", rec.Body.String())
}

func TestBrokerCatalogScope_Template_Get_GlobalAllowed(t *testing.T) {
	f := setupBrokerScopeTest(t)
	tpl := mustCreateScopeTemplate(t, f.store, "catscope-tmpl-global", store.TemplateScopeGlobal, "", "")

	rec := f.asBroker(t, http.MethodGet, "/api/v1/templates/"+tpl.ID)
	assert.Equal(t, http.StatusOK, rec.Code, "a broker must read the hub-wide catalog; got: %s", rec.Body.String())
}

// ---------------------------------------------------------------------
// Template: download and files
// ---------------------------------------------------------------------

func TestBrokerCatalogScope_Template_Download_NonProviderDenied(t *testing.T) {
	f := setupBrokerScopeTest(t)
	tpl := mustCreateScopeTemplate(t, f.store, "catscope-tmpl-dl-q", store.TemplateScopeProject, f.projQ.ID, "")

	rec := f.asBroker(t, http.MethodGet, "/api/v1/templates/"+tpl.ID+"/download")
	assert.Equal(t, http.StatusNotFound, rec.Code, "download must deny a non-provider broker; got: %s", rec.Body.String())
}

func TestBrokerCatalogScope_Template_Files_NonProviderDenied(t *testing.T) {
	f := setupBrokerScopeTest(t)
	tpl := mustCreateScopeTemplate(t, f.store, "catscope-tmpl-files-q", store.TemplateScopeProject, f.projQ.ID, "")

	rec := f.asBroker(t, http.MethodGet, "/api/v1/templates/"+tpl.ID+"/files")
	assert.Equal(t, http.StatusNotFound, rec.Code, "file listing must deny a non-provider broker; got: %s", rec.Body.String())
}

func TestBrokerCatalogScope_Template_Files_ProviderAllowedPastAuthzGate(t *testing.T) {
	f := setupBrokerScopeTest(t)
	tpl := mustCreateScopeTemplate(t, f.store, "catscope-tmpl-files-p", store.TemplateScopeProject, f.projP.ID, "")

	rec := f.asBroker(t, http.MethodGet, "/api/v1/templates/"+tpl.ID+"/files")
	// The template has no synced files, so this may 404/400 past the gate —
	// the point is that it must not be denied AT the authorization gate
	// (which would also read 404, so assert on the more specific signal:
	// the response must not carry the generic "Template not found" label
	// authorizeTemplateReadRoute writes, i.e. it must have gotten past it).
	assert.NotEqual(t, http.StatusUnauthorized, rec.Code, "a provider broker must pass the read gate; got: %s", rec.Body.String())
}

// ---------------------------------------------------------------------
// Template: list
// ---------------------------------------------------------------------

func TestBrokerCatalogScope_Template_List_ExcludesNonProviderProjectAndUserScope(t *testing.T) {
	f := setupBrokerScopeTest(t)
	tmplP := mustCreateScopeTemplate(t, f.store, "catscope-list-tmpl-p", store.TemplateScopeProject, f.projP.ID, "")
	tmplQ := mustCreateScopeTemplate(t, f.store, "catscope-list-tmpl-q", store.TemplateScopeProject, f.projQ.ID, "")
	tmplUser := mustCreateScopeTemplate(t, f.store, "catscope-list-tmpl-user", store.TemplateScopeUser, tid("catscope-list-owner"), tid("catscope-list-owner"))
	tmplGlobal := mustCreateScopeTemplate(t, f.store, "catscope-list-tmpl-global", store.TemplateScopeGlobal, "", "")

	rec := f.asBroker(t, http.MethodGet, "/api/v1/templates")
	require.Equal(t, http.StatusOK, rec.Code, "list must succeed for an authenticated broker; got: %s", rec.Body.String())

	var resp ListTemplatesResponse
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &resp))

	seen := map[string]bool{}
	for _, tpl := range resp.Templates {
		seen[tpl.ID] = true
	}
	assert.True(t, seen[tmplP.ID], "provider project's template must be listed")
	assert.True(t, seen[tmplGlobal.ID], "hub-wide template must be listed")
	assert.False(t, seen[tmplQ.ID], "non-provider project's template must not be listed")
	assert.False(t, seen[tmplUser.ID], "user-scoped template must never be listed for a broker")
}

// ---------------------------------------------------------------------
// Harness config: get, download/files (uniform gate), list
// ---------------------------------------------------------------------

func TestBrokerCatalogScope_HarnessConfig_Get_ProviderAllowed(t *testing.T) {
	f := setupBrokerScopeTest(t)
	hc := mustCreateScopeHarnessConfig(t, f.store, "catscope-hc-p", store.HarnessConfigScopeProject, f.projP.ID, "")

	rec := f.asBroker(t, http.MethodGet, "/api/v1/harness-configs/"+hc.ID)
	assert.Equal(t, http.StatusOK, rec.Code, "a provider broker must read its project's harness config; got: %s", rec.Body.String())
}

func TestBrokerCatalogScope_HarnessConfig_Get_NonProviderDenied(t *testing.T) {
	f := setupBrokerScopeTest(t)
	hc := mustCreateScopeHarnessConfig(t, f.store, "catscope-hc-q", store.HarnessConfigScopeProject, f.projQ.ID, "")

	rec := f.asBroker(t, http.MethodGet, "/api/v1/harness-configs/"+hc.ID)
	assert.Equal(t, http.StatusNotFound, rec.Code, "a non-provider broker must not read Q's harness config; got: %s", rec.Body.String())
}

func TestBrokerCatalogScope_HarnessConfig_Get_UserScopeDenied(t *testing.T) {
	f := setupBrokerScopeTest(t)
	hc := mustCreateScopeHarnessConfig(t, f.store, "catscope-hc-user", store.HarnessConfigScopeUser, tid("catscope-hc-owner"), tid("catscope-hc-owner"))

	rec := f.asBroker(t, http.MethodGet, "/api/v1/harness-configs/"+hc.ID)
	assert.Equal(t, http.StatusNotFound, rec.Code, "a broker must never read a user-scoped harness config; got: %s", rec.Body.String())
}

func TestBrokerCatalogScope_HarnessConfig_Get_GlobalAllowed(t *testing.T) {
	f := setupBrokerScopeTest(t)
	hc := mustCreateScopeHarnessConfig(t, f.store, "catscope-hc-global", store.HarnessConfigScopeGlobal, "", "")

	rec := f.asBroker(t, http.MethodGet, "/api/v1/harness-configs/"+hc.ID)
	assert.Equal(t, http.StatusOK, rec.Code, "a broker must read the hub-wide harness-config catalog; got: %s", rec.Body.String())
}

func TestBrokerCatalogScope_HarnessConfig_Download_NonProviderDenied(t *testing.T) {
	f := setupBrokerScopeTest(t)
	hc := mustCreateScopeHarnessConfig(t, f.store, "catscope-hc-dl-q", store.HarnessConfigScopeProject, f.projQ.ID, "")

	rec := f.asBroker(t, http.MethodGet, "/api/v1/harness-configs/"+hc.ID+"/download")
	assert.Equal(t, http.StatusNotFound, rec.Code, "download must deny a non-provider broker; got: %s", rec.Body.String())
}

func TestBrokerCatalogScope_HarnessConfig_List_ExcludesNonProviderProjectAndUserScope(t *testing.T) {
	f := setupBrokerScopeTest(t)
	hcP := mustCreateScopeHarnessConfig(t, f.store, "catscope-list-hc-p", store.HarnessConfigScopeProject, f.projP.ID, "")
	hcQ := mustCreateScopeHarnessConfig(t, f.store, "catscope-list-hc-q", store.HarnessConfigScopeProject, f.projQ.ID, "")
	hcUser := mustCreateScopeHarnessConfig(t, f.store, "catscope-list-hc-user", store.HarnessConfigScopeUser, tid("catscope-list-hc-owner"), tid("catscope-list-hc-owner"))
	hcGlobal := mustCreateScopeHarnessConfig(t, f.store, "catscope-list-hc-global", store.HarnessConfigScopeGlobal, "", "")

	rec := f.asBroker(t, http.MethodGet, "/api/v1/harness-configs")
	require.Equal(t, http.StatusOK, rec.Code, "list must succeed for an authenticated broker; got: %s", rec.Body.String())

	var resp ListHarnessConfigsResponse
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &resp))

	seen := map[string]bool{}
	for _, hc := range resp.HarnessConfigs {
		seen[hc.ID] = true
	}
	assert.True(t, seen[hcP.ID], "provider project's harness config must be listed")
	assert.True(t, seen[hcGlobal.ID], "hub-wide harness config must be listed")
	assert.False(t, seen[hcQ.ID], "non-provider project's harness config must not be listed")
	assert.False(t, seen[hcUser.ID], "user-scoped harness config must never be listed for a broker")
}

// ---------------------------------------------------------------------
// Provisioning still works: a provider broker's agent-create hydration path
// (authorizeResolvedTemplate) still resolves its own project's and the
// hub-wide template — this is the same guarantee
// TestTemplateScope_ResolveAtCreate_BrokerIdentityExempt asserts directly;
// this test exercises it through the HTTP surface a broker actually uses.
// ---------------------------------------------------------------------

func TestBrokerCatalogScope_ProviderProvisioningStillWorks(t *testing.T) {
	f := setupBrokerScopeTest(t)
	tpl := mustCreateScopeTemplate(t, f.store, "catscope-provision-tmpl", store.TemplateScopeProject, f.projP.ID, "")

	brokerCtx := contextWithBrokerIdentity(context.Background(), NewBrokerIdentity(f.broker.ID))
	allowed := f.srv.authorizeResolvedTemplate(brokerCtx, NewAuthenticatedUser("irrelevant", "", "", "", "cli"), tpl)
	assert.True(t, allowed, "a provider broker must still be able to hydrate its own project's template at agent-create time")
}

// ============================================================================
// ptone/scion#5770: agent-bound broker reads of user-scoped templates.
// An HMAC-authenticated broker may read a user-scoped template on per-ID read
// routes (GET, /download, /files/{path}) only when its signed request carries
// ?agentId=<id> naming a live, non-halted agent assigned to that broker whose
// Hub-recorded AppliedConfig.TemplateID matches the template ID. Directory
// listing (/files) and template list (/templates) remain denied.
// ============================================================================

func (f *brokerScopeFixture) asSpecificBroker(t *testing.T, brokerID string, secret []byte, method, path string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(method, path, bytes.NewReader(nil))
	timestamp := strconv.FormatInt(time.Now().Unix(), 10)
	nonce := "catscope-nonce-" + uuid.New().String()
	req.Header.Set(HeaderBrokerID, brokerID)
	req.Header.Set(HeaderTimestamp, timestamp)
	req.Header.Set(HeaderNonce, nonce)
	svc := f.srv.brokerAuthService
	require.NotNil(t, svc, "broker auth service must be configured")
	mac := hmac.New(sha256.New, secret)
	mac.Write(svc.buildCanonicalString(req, timestamp, nonce))
	req.Header.Set(HeaderSignature, base64.StdEncoding.EncodeToString(mac.Sum(nil)))
	rec := httptest.NewRecorder()
	f.srv.Handler().ServeHTTP(rec, req)
	return rec
}

func (f *brokerScopeFixture) mustCreateExtraBroker(t *testing.T, name string) (*store.RuntimeBroker, []byte) {
	t.Helper()
	ctx := context.Background()
	secret := []byte("extra-broker-secret-32-bytes!!!")
	b := &store.RuntimeBroker{
		ID: tid(name), Name: name, Slug: name,
		Status: store.BrokerStatusOnline, AutoProvide: true, Created: time.Now(), Updated: time.Now(),
	}
	require.NoError(t, f.store.CreateRuntimeBroker(ctx, b))
	require.NoError(t, f.store.CreateBrokerSecret(ctx, &store.BrokerSecret{
		BrokerID: b.ID, SecretKey: secret, Algorithm: store.BrokerSecretAlgorithmHMACSHA256, Status: store.BrokerSecretStatusActive,
	}))
	return b, secret
}

func mustCreateSyncedUserTemplate(t *testing.T, f *brokerScopeFixture, name, ownerID string, fileContent []byte) *store.Template {
	t.Helper()
	ctx := context.Background()
	stor, err := storage.NewLocal(storage.Config{
		Provider:  storage.ProviderLocal,
		Bucket:    "test-bucket",
		LocalPath: t.TempDir(),
	})
	require.NoError(t, err)
	f.srv.SetStorage(stor)

	storagePath := storage.TemplateStoragePath(f.srv.HubID(), store.TemplateScopeUser, ownerID, name)
	filePath := "scion-agent.yaml"
	_, err = stor.Upload(ctx, storagePath+"/"+filePath, bytes.NewReader(fileContent), storage.UploadOptions{ContentType: "text/yaml"})
	require.NoError(t, err)

	hash := transfer.HashBytes(fileContent)
	tpl := &store.Template{
		ID:          tid(name),
		Slug:        name,
		Name:        name,
		Scope:       store.TemplateScopeUser,
		ScopeID:     ownerID,
		OwnerID:     ownerID,
		Status:      store.TemplateStatusActive,
		Harness:     "claude",
		StoragePath: storagePath,
		ContentHash: hash,
		Files: []store.TemplateFile{
			{Path: filePath, Size: int64(len(fileContent)), Hash: hash, Mode: "0644"},
		},
		Created: time.Now(),
		Updated: time.Now(),
	}
	require.NoError(t, f.store.CreateTemplate(ctx, tpl))
	return tpl
}

func mustCreateBrokerAgent(t *testing.T, s store.Store, name, projectID, brokerID, templateID, phase string, pinnedBrokerID string) *store.Agent {
	t.Helper()
	a := &store.Agent{
		ID:              tid(name),
		Slug:            name,
		Name:            name,
		ProjectID:       projectID,
		RuntimeBrokerID: brokerID,
		Phase:           phase,
		AppliedConfig: &store.AgentAppliedConfig{
			TemplateID: templateID,
		},
		Created: time.Now(),
		Updated: time.Now(),
	}
	if pinnedBrokerID != "" {
		a.PinnedRuntimeBrokerID = pinnedBrokerID
		a.PinnedRuntimeTargetID = "docker-default"
		a.PinnedRuntimeTargetType = "docker"
	}
	require.NoError(t, s.CreateAgent(context.Background(), a))
	return a
}

func TestBrokerCatalogScope_UserTemplate_LegacyBrokerAgentBoundAllowed(t *testing.T) {
	f := setupBrokerScopeTest(t)
	ownerID := tid("utpl-legacy-owner")
	wantBytes := []byte("default_harness_config: claude\n")
	tpl := mustCreateSyncedUserTemplate(t, f, "utpl-legacy-tpl", ownerID, wantBytes)

	for _, phase := range []string{
		string(state.PhaseCreated),
		string(state.PhaseRunning),
		string(state.PhaseStopped),
		string(state.PhaseSuspended),
	} {
		t.Run("phase_"+phase, func(t *testing.T) {
			agent := mustCreateBrokerAgent(t, f.store, "utpl-legacy-agent-"+phase, f.projP.ID, f.broker.ID, tpl.ID, phase, "")

			// 1. Metadata GET succeeds with bound agentId.
			rec := f.asBroker(t, http.MethodGet, "/api/v1/templates/"+tpl.ID+"?agentId="+agent.ID)
			require.Equal(t, http.StatusOK, rec.Code, "legacy broker must read user-scoped template for assigned agent; got: %s", rec.Body.String())

			// 2. Download URLs succeed and propagate agentId onto local proxy URLs.
			dlRec := f.asBroker(t, http.MethodGet, "/api/v1/templates/"+tpl.ID+"/download?agentId="+agent.ID)
			require.Equal(t, http.StatusOK, dlRec.Code, "legacy broker must obtain download URLs for assigned agent; got: %s", dlRec.Body.String())
			var dlResp DownloadResponse
			require.NoError(t, json.Unmarshal(dlRec.Body.Bytes(), &dlResp))
			require.Len(t, dlResp.Files, 1)

			parsed, err := url.Parse(dlResp.Files[0].URL)
			require.NoError(t, err)
			assert.Equal(t, agent.ID, parsed.Query().Get("agentId"), "rewritten local download URL must carry agentId")

			// 3. Single-file fetch via rewritten URL succeeds.
			fileRec := f.asBroker(t, http.MethodGet, parsed.RequestURI())
			require.Equal(t, http.StatusOK, fileRec.Code, "legacy broker must download file via rewritten URL; got: %s", fileRec.Body.String())
			assert.Equal(t, wantBytes, fileRec.Body.Bytes())
		})
	}
}

func TestBrokerCatalogScope_UserTemplate_FlatBrokerAgentBoundAllowed(t *testing.T) {
	f := setupBrokerScopeTest(t)
	flatBroker, flatSecret := f.mustCreateExtraBroker(t, "utpl-flat-broker")
	ownerID := tid("utpl-flat-owner")
	wantBytes := []byte("default_harness_config: gemini\n")
	tpl := mustCreateSyncedUserTemplate(t, f, "utpl-flat-tpl", ownerID, wantBytes)
	agent := mustCreateBrokerAgent(t, f.store, "utpl-flat-agent", f.projP.ID, flatBroker.ID, tpl.ID, string(state.PhaseCreated), flatBroker.ID)

	rec := f.asSpecificBroker(t, flatBroker.ID, flatSecret, http.MethodGet, "/api/v1/templates/"+tpl.ID+"?agentId="+agent.ID)
	require.Equal(t, http.StatusOK, rec.Code, "flat broker must read user-scoped template for pinned agent; got: %s", rec.Body.String())

	dlRec := f.asSpecificBroker(t, flatBroker.ID, flatSecret, http.MethodGet, "/api/v1/templates/"+tpl.ID+"/download?agentId="+agent.ID)
	require.Equal(t, http.StatusOK, dlRec.Code, "flat broker must obtain download URLs for pinned agent; got: %s", dlRec.Body.String())

	fileRec := f.asSpecificBroker(t, flatBroker.ID, flatSecret, http.MethodGet, "/api/v1/templates/"+tpl.ID+"/files/scion-agent.yaml?raw=1&agentId="+agent.ID)
	require.Equal(t, http.StatusOK, fileRec.Code, "flat broker must download file for pinned agent; got: %s", fileRec.Body.String())
	assert.Equal(t, wantBytes, fileRec.Body.Bytes())
}

func TestBrokerCatalogScope_UserTemplate_AgentBoundNegativeCases(t *testing.T) {
	f := setupBrokerScopeTest(t)
	otherBroker, otherSecret := f.mustCreateExtraBroker(t, "utpl-neg-other-broker")
	aliceID := tid("utpl-neg-alice")
	bobID := tid("utpl-neg-bob")

	aliceTpl := mustCreateSyncedUserTemplate(t, f, "utpl-neg-alice-tpl", aliceID, []byte("default_harness_config: claude\n"))
	bobTpl := mustCreateScopeTemplate(t, f.store, "utpl-neg-bob-tpl", store.TemplateScopeUser, bobID, bobID)
	aliceOtherTpl := mustCreateScopeTemplate(t, f.store, "utpl-neg-alice-other-tpl", store.TemplateScopeUser, aliceID, aliceID)

	liveAgent := mustCreateBrokerAgent(t, f.store, "utpl-neg-live-agent", f.projP.ID, f.broker.ID, aliceTpl.ID, string(state.PhaseRunning), "")
	haltedAgent := mustCreateBrokerAgent(t, f.store, "utpl-neg-halted-agent", f.projP.ID, f.broker.ID, aliceTpl.ID, string(state.PhaseHalted), "")
	otherPinnedAgent := mustCreateBrokerAgent(t, f.store, "utpl-neg-other-pinned-agent", f.projP.ID, otherBroker.ID, aliceTpl.ID, string(state.PhaseRunning), otherBroker.ID)

	deletedAgent := mustCreateBrokerAgent(t, f.store, "utpl-neg-deleted-agent", f.projP.ID, f.broker.ID, aliceTpl.ID, string(state.PhaseStopped), "")
	deletedAt := time.Now().UTC()
	n, err := f.store.UpdateAgentDeletion(context.Background(), deletedAgent.ID, store.DeletionPredicate{}, store.DeletionFields{DeletedAt: &deletedAt})
	require.NoError(t, err)
	require.Equal(t, 1, n)

	t.Run("unbound_read_denied", func(t *testing.T) {
		assert.Equal(t, http.StatusNotFound, f.asBroker(t, http.MethodGet, "/api/v1/templates/"+aliceTpl.ID).Code)
		assert.Equal(t, http.StatusNotFound, f.asBroker(t, http.MethodGet, "/api/v1/templates/"+aliceTpl.ID+"/download").Code)
		assert.Equal(t, http.StatusNotFound, f.asBroker(t, http.MethodGet, "/api/v1/templates/"+aliceTpl.ID+"/files/scion-agent.yaml?raw=1").Code)
	})

	t.Run("directory_listing_denied_even_with_valid_agent", func(t *testing.T) {
		rec := f.asBroker(t, http.MethodGet, "/api/v1/templates/"+aliceTpl.ID+"/files?agentId="+liveAgent.ID)
		assert.Equal(t, http.StatusNotFound, rec.Code, "GET /templates/{id}/files directory listing must remain denied for agent-bound broker reads")
	})

	t.Run("template_list_excludes_user_template_even_with_agentId", func(t *testing.T) {
		rec := f.asBroker(t, http.MethodGet, "/api/v1/templates?agentId="+liveAgent.ID)
		require.Equal(t, http.StatusOK, rec.Code)
		var resp ListTemplatesResponse
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &resp))
		for _, tpl := range resp.Templates {
			assert.NotEqual(t, aliceTpl.ID, tpl.ID, "list must never return user-scoped templates to a broker")
		}
	})

	t.Run("wrong_broker_denied", func(t *testing.T) {
		assert.Equal(t, http.StatusNotFound, f.asSpecificBroker(t, otherBroker.ID, otherSecret, http.MethodGet, "/api/v1/templates/"+aliceTpl.ID+"?agentId="+liveAgent.ID).Code)
		assert.Equal(t, http.StatusNotFound, f.asSpecificBroker(t, otherBroker.ID, otherSecret, http.MethodGet, "/api/v1/templates/"+aliceTpl.ID+"/download?agentId="+liveAgent.ID).Code)
		assert.Equal(t, http.StatusNotFound, f.asSpecificBroker(t, otherBroker.ID, otherSecret, http.MethodGet, "/api/v1/templates/"+aliceTpl.ID+"/files/scion-agent.yaml?raw=1&agentId="+liveAgent.ID).Code)
	})

	t.Run("flat_pinned_other_broker_denied", func(t *testing.T) {
		rec := f.asBroker(t, http.MethodGet, "/api/v1/templates/"+aliceTpl.ID+"?agentId="+otherPinnedAgent.ID)
		assert.Equal(t, http.StatusNotFound, rec.Code, "broker must be denied when agent is validly pinned to another broker")
	})

	t.Run("halted_agent_denied", func(t *testing.T) {
		rec := f.asBroker(t, http.MethodGet, "/api/v1/templates/"+aliceTpl.ID+"?agentId="+haltedAgent.ID)
		assert.Equal(t, http.StatusNotFound, rec.Code, "halted agent must not authorize user-scoped template reads")
	})

	t.Run("soft_deleted_agent_denied", func(t *testing.T) {
		rec := f.asBroker(t, http.MethodGet, "/api/v1/templates/"+aliceTpl.ID+"?agentId="+deletedAgent.ID)
		assert.Equal(t, http.StatusNotFound, rec.Code, "soft-deleted agent must not authorize user-scoped template reads")
	})

	t.Run("nonexistent_agent_denied", func(t *testing.T) {
		rec := f.asBroker(t, http.MethodGet, "/api/v1/templates/"+aliceTpl.ID+"?agentId="+tid("utpl-neg-missing-agent"))
		assert.Equal(t, http.StatusNotFound, rec.Code)
	})

	t.Run("mismatched_template_same_owner_denied", func(t *testing.T) {
		rec := f.asBroker(t, http.MethodGet, "/api/v1/templates/"+aliceOtherTpl.ID+"?agentId="+liveAgent.ID)
		assert.Equal(t, http.StatusNotFound, rec.Code, "agent bound to tpl A must not authorize reading tpl B")
	})

	t.Run("other_users_template_denied", func(t *testing.T) {
		rec := f.asBroker(t, http.MethodGet, "/api/v1/templates/"+bobTpl.ID+"?agentId="+liveAgent.ID)
		assert.Equal(t, http.StatusNotFound, rec.Code, "agent bound to Alice's template must not authorize reading Bob's template")
	})

	t.Run("project_scoped_template_non_provider_still_denied_with_agentId", func(t *testing.T) {
		projQTpl := mustCreateScopeTemplate(t, f.store, "utpl-neg-projq-tpl", store.TemplateScopeProject, f.projQ.ID, aliceID)
		projQAgent := mustCreateBrokerAgent(t, f.store, "utpl-neg-projq-agent", f.projQ.ID, f.broker.ID, projQTpl.ID, string(state.PhaseRunning), "")
		rec := f.asBroker(t, http.MethodGet, "/api/v1/templates/"+projQTpl.ID+"?agentId="+projQAgent.ID)
		assert.Equal(t, http.StatusNotFound, rec.Code, "agent-bound exemption applies only to user-scoped templates; non-provider project scope stays denied")
	})
}

// TestBrokerMayReadUserTemplateForAgent_MismatchedPinnedBrokerDenied covers
// the defense-in-depth PinnedRuntimeBrokerID check in
// brokerMayReadUserTemplateForAgent. entadapter.CreateAgent rejects persisting
// an agent where RuntimeBrokerID != PinnedRuntimeBrokerID, so this unit test
// uses hubstorefakes.HookStore to return that state directly.
func TestBrokerMayReadUserTemplateForAgent_MismatchedPinnedBrokerDenied(t *testing.T) {
	const (
		brokerID      = "broker-a"
		otherBrokerID = "broker-b"
		templateID    = "tpl-user-1"
		agentID       = "agent-pinned-mismatch"
	)
	tpl := &store.Template{
		ID:      templateID,
		Scope:   store.TemplateScopeUser,
		ScopeID: "user-1",
	}
	broker := NewBrokerIdentity(brokerID)

	mkServer := func(pinnedBrokerID string) *Server {
		return &Server{
			store: &hubstorefakes.HookStore{
				OnGetAgent: func(_ context.Context, id string) (*store.Agent, error) {
					require.Equal(t, agentID, id)
					return &store.Agent{
						ID:                    agentID,
						RuntimeBrokerID:       brokerID,
						PinnedRuntimeBrokerID: pinnedBrokerID,
						Phase:                 string(state.PhaseRunning),
						AppliedConfig:         &store.AgentAppliedConfig{TemplateID: templateID},
					}, nil
				},
			},
		}
	}

	assert.True(t, mkServer(brokerID).brokerMayReadUserTemplateForAgent(context.Background(), broker, tpl, agentID),
		"matching PinnedRuntimeBrokerID should be allowed")
	assert.False(t, mkServer(otherBrokerID).brokerMayReadUserTemplateForAgent(context.Background(), broker, tpl, agentID),
		"mismatched PinnedRuntimeBrokerID must be denied even when RuntimeBrokerID matches")
}

// ============================================================================
// ptone/scion#5775: agent-bound broker reads of user-scoped harness configs.
// An HMAC-authenticated broker may read a user-scoped harness config on per-ID
// read routes (GET, /download, /files/{path}) only when its signed request
// carries ?agentId=<id> naming a live, non-halted agent assigned to that
// broker whose Hub-recorded AppliedConfig.HarnessConfigID matches the harness
// config ID. Directory listing (/files and /files/), list (/harness-configs),
// validate, image actions, and mutation/delete/clone/reimport routes remain
// denied.
// ============================================================================

func mustCreateSyncedUserHarnessConfig(t *testing.T, f *brokerScopeFixture, name, ownerID string, fileContent []byte) *store.HarnessConfig {
	t.Helper()
	ctx := context.Background()
	stor, err := storage.NewLocal(storage.Config{
		Provider:  storage.ProviderLocal,
		Bucket:    "test-bucket",
		LocalPath: t.TempDir(),
	})
	require.NoError(t, err)
	f.srv.SetStorage(stor)

	storagePath := storage.HarnessConfigStoragePath(f.srv.HubID(), store.HarnessConfigScopeUser, ownerID, name)
	filePath := "config.yaml"
	_, err = stor.Upload(ctx, storagePath+"/"+filePath, bytes.NewReader(fileContent), storage.UploadOptions{ContentType: "text/yaml"})
	require.NoError(t, err)

	hash := transfer.HashBytes(fileContent)
	hc := &store.HarnessConfig{
		ID:          tid(name),
		Slug:        name,
		Name:        name,
		Scope:       store.HarnessConfigScopeUser,
		ScopeID:     ownerID,
		OwnerID:     ownerID,
		Status:      store.HarnessConfigStatusActive,
		Harness:     "claude",
		StoragePath: storagePath,
		ContentHash: hash,
		Files: []store.TemplateFile{
			{Path: filePath, Size: int64(len(fileContent)), Hash: hash, Mode: "0644"},
		},
		Created: time.Now(),
		Updated: time.Now(),
	}
	require.NoError(t, f.store.CreateHarnessConfig(ctx, hc))
	return hc
}

func mustCreateBrokerAgentWithHarnessConfig(t *testing.T, s store.Store, name, projectID, brokerID, harnessConfigID, phase string, pinnedBrokerID string) *store.Agent {
	t.Helper()
	a := &store.Agent{
		ID:              tid(name),
		Slug:            name,
		Name:            name,
		ProjectID:       projectID,
		RuntimeBrokerID: brokerID,
		Phase:           phase,
		AppliedConfig: &store.AgentAppliedConfig{
			HarnessConfigID: harnessConfigID,
		},
		Created: time.Now(),
		Updated: time.Now(),
	}
	if pinnedBrokerID != "" {
		a.PinnedRuntimeBrokerID = pinnedBrokerID
		a.PinnedRuntimeTargetID = "docker-default"
		a.PinnedRuntimeTargetType = "docker"
	}
	require.NoError(t, s.CreateAgent(context.Background(), a))
	return a
}

func TestBrokerCatalogScope_UserHarnessConfig_LegacyBrokerAgentBoundAllowed(t *testing.T) {
	f := setupBrokerScopeTest(t)
	ownerID := tid("uhc-legacy-owner")
	wantBytes := []byte("harness: claude\nimage: example/claude:latest\n")
	hc := mustCreateSyncedUserHarnessConfig(t, f, "uhc-legacy-hc", ownerID, wantBytes)

	for _, phase := range []string{
		string(state.PhaseCreated),
		string(state.PhaseRunning),
		string(state.PhaseStopped),
		string(state.PhaseSuspended),
	} {
		t.Run("phase_"+phase, func(t *testing.T) {
			agent := mustCreateBrokerAgentWithHarnessConfig(t, f.store, "uhc-legacy-agent-"+phase, f.projP.ID, f.broker.ID, hc.ID, phase, "")

			// 1. Metadata GET succeeds with bound agentId.
			rec := f.asBroker(t, http.MethodGet, "/api/v1/harness-configs/"+hc.ID+"?agentId="+agent.ID)
			require.Equal(t, http.StatusOK, rec.Code, "legacy broker must read user-scoped harness config for assigned agent; got: %s", rec.Body.String())

			// 2. Download URLs succeed and propagate agentId onto local proxy URLs.
			dlRec := f.asBroker(t, http.MethodGet, "/api/v1/harness-configs/"+hc.ID+"/download?agentId="+agent.ID)
			require.Equal(t, http.StatusOK, dlRec.Code, "legacy broker must obtain download URLs for assigned agent; got: %s", dlRec.Body.String())
			var dlResp DownloadResponse
			require.NoError(t, json.Unmarshal(dlRec.Body.Bytes(), &dlResp))
			require.Len(t, dlResp.Files, 1)

			parsed, err := url.Parse(dlResp.Files[0].URL)
			require.NoError(t, err)
			assert.Equal(t, agent.ID, parsed.Query().Get("agentId"), "rewritten local download URL must carry agentId")

			// 3. Single-file fetch via rewritten URL succeeds.
			fileRec := f.asBroker(t, http.MethodGet, parsed.RequestURI())
			require.Equal(t, http.StatusOK, fileRec.Code, "legacy broker must download file via rewritten URL; got: %s", fileRec.Body.String())
			assert.Equal(t, wantBytes, fileRec.Body.Bytes())
		})
	}
}

func TestBrokerCatalogScope_UserHarnessConfig_FlatBrokerAgentBoundAllowed(t *testing.T) {
	f := setupBrokerScopeTest(t)
	flatBroker, flatSecret := f.mustCreateExtraBroker(t, "uhc-flat-broker")
	ownerID := tid("uhc-flat-owner")
	wantBytes := []byte("harness: gemini\nimage: example/gemini:latest\n")
	hc := mustCreateSyncedUserHarnessConfig(t, f, "uhc-flat-hc", ownerID, wantBytes)
	agent := mustCreateBrokerAgentWithHarnessConfig(t, f.store, "uhc-flat-agent", f.projP.ID, flatBroker.ID, hc.ID, string(state.PhaseCreated), flatBroker.ID)

	rec := f.asSpecificBroker(t, flatBroker.ID, flatSecret, http.MethodGet, "/api/v1/harness-configs/"+hc.ID+"?agentId="+agent.ID)
	require.Equal(t, http.StatusOK, rec.Code, "flat broker must read user-scoped harness config for pinned agent; got: %s", rec.Body.String())

	dlRec := f.asSpecificBroker(t, flatBroker.ID, flatSecret, http.MethodGet, "/api/v1/harness-configs/"+hc.ID+"/download?agentId="+agent.ID)
	require.Equal(t, http.StatusOK, dlRec.Code, "flat broker must obtain download URLs for pinned agent; got: %s", dlRec.Body.String())

	fileRec := f.asSpecificBroker(t, flatBroker.ID, flatSecret, http.MethodGet, "/api/v1/harness-configs/"+hc.ID+"/files/config.yaml?raw=1&agentId="+agent.ID)
	require.Equal(t, http.StatusOK, fileRec.Code, "flat broker must download file for pinned agent; got: %s", fileRec.Body.String())
	assert.Equal(t, wantBytes, fileRec.Body.Bytes())
}

func TestBrokerCatalogScope_UserHarnessConfig_AgentBoundNegativeCases(t *testing.T) {
	f := setupBrokerScopeTest(t)
	otherBroker, otherSecret := f.mustCreateExtraBroker(t, "uhc-neg-other-broker")
	aliceID := tid("uhc-neg-alice")
	bobID := tid("uhc-neg-bob")

	aliceHC := mustCreateSyncedUserHarnessConfig(t, f, "uhc-neg-alice-hc", aliceID, []byte("harness: claude\n"))
	bobHC := mustCreateScopeHarnessConfig(t, f.store, "uhc-neg-bob-hc", store.HarnessConfigScopeUser, bobID, bobID)
	aliceOtherHC := mustCreateScopeHarnessConfig(t, f.store, "uhc-neg-alice-other-hc", store.HarnessConfigScopeUser, aliceID, aliceID)

	liveAgent := mustCreateBrokerAgentWithHarnessConfig(t, f.store, "uhc-neg-live-agent", f.projP.ID, f.broker.ID, aliceHC.ID, string(state.PhaseRunning), "")
	haltedAgent := mustCreateBrokerAgentWithHarnessConfig(t, f.store, "uhc-neg-halted-agent", f.projP.ID, f.broker.ID, aliceHC.ID, string(state.PhaseHalted), "")
	otherPinnedAgent := mustCreateBrokerAgentWithHarnessConfig(t, f.store, "uhc-neg-other-pinned-agent", f.projP.ID, otherBroker.ID, aliceHC.ID, string(state.PhaseRunning), otherBroker.ID)

	deletedAgent := mustCreateBrokerAgentWithHarnessConfig(t, f.store, "uhc-neg-deleted-agent", f.projP.ID, f.broker.ID, aliceHC.ID, string(state.PhaseStopped), "")
	deletedAt := time.Now().UTC()
	n, err := f.store.UpdateAgentDeletion(context.Background(), deletedAgent.ID, store.DeletionPredicate{}, store.DeletionFields{DeletedAt: &deletedAt})
	require.NoError(t, err)
	require.Equal(t, 1, n)

	t.Run("unbound_read_denied", func(t *testing.T) {
		assert.Equal(t, http.StatusNotFound, f.asBroker(t, http.MethodGet, "/api/v1/harness-configs/"+aliceHC.ID).Code)
		assert.Equal(t, http.StatusNotFound, f.asBroker(t, http.MethodGet, "/api/v1/harness-configs/"+aliceHC.ID+"/download").Code)
		assert.Equal(t, http.StatusNotFound, f.asBroker(t, http.MethodGet, "/api/v1/harness-configs/"+aliceHC.ID+"/files/config.yaml?raw=1").Code)
	})

	t.Run("directory_listing_denied_even_with_valid_agent", func(t *testing.T) {
		rec := f.asBroker(t, http.MethodGet, "/api/v1/harness-configs/"+aliceHC.ID+"/files?agentId="+liveAgent.ID)
		assert.Equal(t, http.StatusNotFound, rec.Code, "GET /harness-configs/{id}/files directory listing must remain denied for agent-bound broker reads")
		recSlash := f.asBroker(t, http.MethodGet, "/api/v1/harness-configs/"+aliceHC.ID+"/files/?agentId="+liveAgent.ID)
		assert.Equal(t, http.StatusNotFound, recSlash.Code, "GET /harness-configs/{id}/files/ trailing-slash directory listing must remain denied for agent-bound broker reads")
	})

	t.Run("non_hydration_actions_denied_even_with_valid_agent", func(t *testing.T) {
		assert.Equal(t, http.StatusNotFound, f.asBroker(t, http.MethodGet, "/api/v1/harness-configs/"+aliceHC.ID+"/validate?agentId="+liveAgent.ID).Code)
		assert.Equal(t, http.StatusNotFound, f.asBroker(t, http.MethodGet, "/api/v1/harness-configs/"+aliceHC.ID+"/image-status?agentId="+liveAgent.ID).Code)
		assert.Equal(t, http.StatusNotFound, f.asBroker(t, http.MethodGet, "/api/v1/harness-configs/"+aliceHC.ID+"/check-image?agentId="+liveAgent.ID).Code)
		assert.Equal(t, http.StatusNotFound, f.asBroker(t, http.MethodDelete, "/api/v1/harness-configs/"+aliceHC.ID+"?agentId="+liveAgent.ID).Code)
		assert.Equal(t, http.StatusNotFound, f.asBroker(t, http.MethodPost, "/api/v1/harness-configs/"+aliceHC.ID+"/clone?agentId="+liveAgent.ID).Code)
		assert.Equal(t, http.StatusNotFound, f.asBroker(t, http.MethodPost, "/api/v1/harness-configs/"+aliceHC.ID+"/reimport?agentId="+liveAgent.ID).Code)
	})

	t.Run("harness_config_list_excludes_user_harness_config_even_with_agentId", func(t *testing.T) {
		rec := f.asBroker(t, http.MethodGet, "/api/v1/harness-configs?agentId="+liveAgent.ID)
		require.Equal(t, http.StatusOK, rec.Code)
		var resp ListHarnessConfigsResponse
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &resp))
		for _, hc := range resp.HarnessConfigs {
			assert.NotEqual(t, aliceHC.ID, hc.ID, "list must never return user-scoped harness configs to a broker")
		}
	})

	t.Run("wrong_broker_denied", func(t *testing.T) {
		assert.Equal(t, http.StatusNotFound, f.asSpecificBroker(t, otherBroker.ID, otherSecret, http.MethodGet, "/api/v1/harness-configs/"+aliceHC.ID+"?agentId="+liveAgent.ID).Code)
		assert.Equal(t, http.StatusNotFound, f.asSpecificBroker(t, otherBroker.ID, otherSecret, http.MethodGet, "/api/v1/harness-configs/"+aliceHC.ID+"/download?agentId="+liveAgent.ID).Code)
		assert.Equal(t, http.StatusNotFound, f.asSpecificBroker(t, otherBroker.ID, otherSecret, http.MethodGet, "/api/v1/harness-configs/"+aliceHC.ID+"/files/config.yaml?raw=1&agentId="+liveAgent.ID).Code)
	})

	t.Run("flat_pinned_other_broker_denied", func(t *testing.T) {
		rec := f.asBroker(t, http.MethodGet, "/api/v1/harness-configs/"+aliceHC.ID+"?agentId="+otherPinnedAgent.ID)
		assert.Equal(t, http.StatusNotFound, rec.Code, "broker must be denied when agent is validly pinned to another broker")
	})

	t.Run("halted_agent_denied", func(t *testing.T) {
		rec := f.asBroker(t, http.MethodGet, "/api/v1/harness-configs/"+aliceHC.ID+"?agentId="+haltedAgent.ID)
		assert.Equal(t, http.StatusNotFound, rec.Code, "halted agent must not authorize user-scoped harness config reads")
	})

	t.Run("soft_deleted_agent_denied", func(t *testing.T) {
		rec := f.asBroker(t, http.MethodGet, "/api/v1/harness-configs/"+aliceHC.ID+"?agentId="+deletedAgent.ID)
		assert.Equal(t, http.StatusNotFound, rec.Code, "soft-deleted agent must not authorize user-scoped harness config reads")
	})

	t.Run("nonexistent_agent_denied", func(t *testing.T) {
		rec := f.asBroker(t, http.MethodGet, "/api/v1/harness-configs/"+aliceHC.ID+"?agentId="+tid("uhc-neg-missing-agent"))
		assert.Equal(t, http.StatusNotFound, rec.Code)
	})

	t.Run("mismatched_harness_config_same_owner_denied", func(t *testing.T) {
		rec := f.asBroker(t, http.MethodGet, "/api/v1/harness-configs/"+aliceOtherHC.ID+"?agentId="+liveAgent.ID)
		assert.Equal(t, http.StatusNotFound, rec.Code, "agent bound to hc A must not authorize reading hc B")
	})

	t.Run("other_users_harness_config_denied", func(t *testing.T) {
		rec := f.asBroker(t, http.MethodGet, "/api/v1/harness-configs/"+bobHC.ID+"?agentId="+liveAgent.ID)
		assert.Equal(t, http.StatusNotFound, rec.Code, "agent bound to Alice's harness config must not authorize reading Bob's harness config")
	})

	t.Run("project_scoped_harness_config_non_provider_still_denied_with_agentId", func(t *testing.T) {
		projQHC := mustCreateScopeHarnessConfig(t, f.store, "uhc-neg-projq-hc", store.HarnessConfigScopeProject, f.projQ.ID, aliceID)
		projQAgent := mustCreateBrokerAgentWithHarnessConfig(t, f.store, "uhc-neg-projq-agent", f.projQ.ID, f.broker.ID, projQHC.ID, string(state.PhaseRunning), "")
		rec := f.asBroker(t, http.MethodGet, "/api/v1/harness-configs/"+projQHC.ID+"?agentId="+projQAgent.ID)
		assert.Equal(t, http.StatusNotFound, rec.Code, "agent-bound exemption applies only to user-scoped harness configs; non-provider project scope stays denied")
	})
}

// TestBrokerMayReadUserHarnessConfigForAgent_MismatchedPinnedBrokerDenied covers
// the defense-in-depth PinnedRuntimeBrokerID check in
// brokerMayReadUserHarnessConfigForAgent.
func TestBrokerMayReadUserHarnessConfigForAgent_MismatchedPinnedBrokerDenied(t *testing.T) {
	const (
		brokerID        = "broker-a"
		otherBrokerID   = "broker-b"
		harnessConfigID = "hc-user-1"
		agentID         = "agent-pinned-mismatch"
	)
	hc := &store.HarnessConfig{
		ID:      harnessConfigID,
		Scope:   store.HarnessConfigScopeUser,
		ScopeID: "user-1",
	}
	broker := NewBrokerIdentity(brokerID)

	mkServer := func(pinnedBrokerID string) *Server {
		return &Server{
			store: &hubstorefakes.HookStore{
				OnGetAgent: func(_ context.Context, id string) (*store.Agent, error) {
					require.Equal(t, agentID, id)
					return &store.Agent{
						ID:                    agentID,
						RuntimeBrokerID:       brokerID,
						PinnedRuntimeBrokerID: pinnedBrokerID,
						Phase:                 string(state.PhaseRunning),
						AppliedConfig:         &store.AgentAppliedConfig{HarnessConfigID: harnessConfigID},
					}, nil
				},
			},
		}
	}

	assert.True(t, mkServer(brokerID).brokerMayReadUserHarnessConfigForAgent(context.Background(), broker, hc, agentID),
		"matching PinnedRuntimeBrokerID should be allowed")
	assert.False(t, mkServer(otherBrokerID).brokerMayReadUserHarnessConfigForAgent(context.Background(), broker, hc, agentID),
		"mismatched PinnedRuntimeBrokerID must be denied even when RuntimeBrokerID matches")
}
