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
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/GoogleCloudPlatform/scion/pkg/api"
	"github.com/GoogleCloudPlatform/scion/pkg/experiments"
	"github.com/GoogleCloudPlatform/scion/pkg/secret"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/GoogleCloudPlatform/scion/pkg/systemone/egress"
	systemoneprovider "github.com/GoogleCloudPlatform/scion/pkg/systemone/provider"
	systemoneruntime "github.com/GoogleCloudPlatform/scion/pkg/systemone/runtime"
	"github.com/GoogleCloudPlatform/scion/pkg/systemone/spec"
)

type countingEvalInstSecretBackend struct {
	secret.SecretBackend
	reads atomic.Int64
}

func (c *countingEvalInstSecretBackend) Get(ctx context.Context, key, scope, scopeID string) (*secret.SecretWithValue, error) {
	c.reads.Add(1)
	return c.SecretBackend.Get(ctx, key, scope, scopeID)
}

func (c *countingEvalInstSecretBackend) GetMeta(ctx context.Context, key, scope, scopeID string) (*secret.SecretMeta, error) {
	c.reads.Add(1)
	return c.SecretBackend.GetMeta(ctx, key, scope, scopeID)
}

type evalInstTestHarness struct {
	srv           *Server
	store         store.Store
	secrets       *countingEvalInstSecretBackend
	providerCalls atomic.Int64
	tlsSrv        *httptest.Server
	member        *store.User
	viewer        *store.User
	project       *store.Project
	otherProject  *store.Project
}

func evalInstSetExperiments(t *testing.T, srv *Server, overrides map[string]bool) {
	t.Helper()
	for name, on := range overrides {
		setServerExperimentDefault(t, srv, name, on)
	}
}

func evalInstBindRole(t *testing.T, s store.Store, userID, projectID, roleName string) {
	t.Helper()
	ctx := context.Background()
	role, err := s.GetRoleDefinitionByName(ctx, roleName, store.RoleScopeProject)
	require.NoError(t, err)
	_, err = s.CreateRoleBinding(ctx, &store.RoleBinding{
		ID:               api.NewUUID(),
		RoleDefinitionID: role.ID,
		PrincipalType:    "user",
		PrincipalID:      userID,
		ScopeType:        store.RoleScopeProject,
		ScopeID:          projectID,
	})
	require.NoError(t, err)
}

func evalInstMintUAT(t *testing.T, srv *Server, user *store.User, boundary TokenBoundary, scopes ...string) string {
	t.Helper()
	ident := NewAuthenticatedUser(user.ID, user.Email, user.DisplayName, user.Role, string(ClientTypeAPI))
	ctx := contextWithIdentity(context.Background(), ident)
	ctx = contextWithCredentialContext(ctx, CredentialContext{Kind: CredentialKindInteractive, ID: "eval-inst-test-session"})
	key, _, err := srv.uatService.CreateTokenWithParams(ctx, CreateTokenParams{
		UserID:   user.ID,
		Name:     "eval-inst-" + api.NewUUID()[:8],
		Boundary: boundary,
		Scopes:   scopes,
	})
	require.NoError(t, err)
	return key
}

func evalInstDoBearerReq(t *testing.T, srv *Server, method, path, token string, body any) *httptest.ResponseRecorder {
	t.Helper()
	var buf bytes.Buffer
	if body != nil {
		require.NoError(t, json.NewEncoder(&buf).Encode(body))
	}
	req := httptest.NewRequest(method, path, &buf)
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	rec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, req)
	return rec
}

func evalInstDoIdentityReq(t *testing.T, srv *Server, ident Identity, cc CredentialContext, method, path string, body any) *httptest.ResponseRecorder {
	t.Helper()
	var buf bytes.Buffer
	if body != nil {
		require.NoError(t, json.NewEncoder(&buf).Encode(body))
	}
	req := httptest.NewRequest(method, path, &buf)
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	ctx := contextWithIdentity(req.Context(), ident)
	ctx = contextWithCredentialContext(ctx, cc)
	rec := httptest.NewRecorder()
	srv.mux.ServeHTTP(rec, req.WithContext(ctx))
	return rec
}

func evalInstDecodeError(t *testing.T, rec *httptest.ResponseRecorder) (string, string) {
	t.Helper()
	var env struct {
		Error struct {
			Code    string `json:"code"`
			Message string `json:"message"`
		} `json:"error"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &env); err != nil {
		return "", ""
	}
	return env.Error.Code, env.Error.Message
}

func evalInstDecodeErrorCode(t *testing.T, rec *httptest.ResponseRecorder) string {
	t.Helper()
	code, _ := evalInstDecodeError(t, rec)
	return code
}

func newEvalInstTestHarness(t *testing.T, handler http.HandlerFunc) *evalInstTestHarness {
	t.Helper()
	srv, s := testServer(t)
	ctx := context.Background()

	localBackend := secret.NewLocalBackend(s, srv.hubID, "eval-inst-secret-signing-key")
	countingSecrets := &countingEvalInstSecretBackend{SecretBackend: localBackend}
	srv.SetSecretBackend(countingSecrets)

	h := &evalInstTestHarness{
		srv:     srv,
		store:   s,
		secrets: countingSecrets,
	}

	if handler == nil {
		handler = func(w http.ResponseWriter, r *http.Request) {
			http.Error(w, "unexpected provider call", http.StatusInternalServerError)
		}
	}

	h.tlsSrv = httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		h.providerCalls.Add(1)
		handler(w, r)
	}))
	t.Cleanup(func() {
		h.tlsSrv.CloseClientConnections()
		h.tlsSrv.Close()
	})

	srv.SetSystemOneRuntimeOptionsForTesting(t,
		systemoneruntime.WithEgressOptionsForTesting(
			egress.WithLoopbackServerForTesting(h.tlsSrv.URL, h.tlsSrv.Client()),
		),
	)

	h.member = &store.User{
		ID:          api.NewUUID(),
		Email:       "s2-eval-member@example.com",
		DisplayName: "S2 Eval Member",
		Role:        store.UserRoleMember,
		Status:      "active",
	}
	require.NoError(t, s.CreateUser(ctx, h.member))

	h.viewer = &store.User{
		ID:          api.NewUUID(),
		Email:       "s2-eval-viewer@example.com",
		DisplayName: "S2 Eval Viewer",
		Role:        store.UserRoleMember,
		Status:      "active",
	}
	require.NoError(t, s.CreateUser(ctx, h.viewer))

	h.project = &store.Project{
		ID:      api.NewUUID(),
		Name:    "S2 Discovery Project A",
		Slug:    "s2-disc-a-" + api.NewUUID()[:6],
		OwnerID: h.member.ID,
		Annotations: map[string]string{
			projectSettingSystemOneEvaluation: SystemOneEvaluationModeUsersAndAgents,
		},
	}
	require.NoError(t, s.CreateProject(ctx, h.project))
	evalInstBindRole(t, s, h.member.ID, h.project.ID, "project-member")
	evalInstBindRole(t, s, h.viewer.ID, h.project.ID, "project-viewer")

	h.otherProject = &store.Project{
		ID:      api.NewUUID(),
		Name:    "S2 Discovery Project B",
		Slug:    "s2-disc-b-" + api.NewUUID()[:6],
		OwnerID: h.member.ID,
		Annotations: map[string]string{
			projectSettingSystemOneEvaluation: SystemOneEvaluationModeUsersAndAgents,
		},
	}
	require.NoError(t, s.CreateProject(ctx, h.otherProject))
	evalInstBindRole(t, s, h.member.ID, h.otherProject.ID, "project-member")

	evalInstSetExperiments(t, srv, map[string]bool{
		experiments.SystemOne:         true,
		experiments.SystemOneEvaluate: true,
	})

	return h
}

func (h *evalInstTestHarness) seedInstance(t *testing.T, inst *store.SystemOneInstance, secretVal string) *store.SystemOneInstance {
	t.Helper()
	ctx := context.Background()
	if inst.ID == "" {
		inst.ID = api.NewUUID()
	}
	if inst.Endpoint == "" {
		inst.Endpoint = h.tlsSrv.URL
	}
	if inst.Auth.Kind == "" {
		inst.Auth.Kind = store.SystemOneAuthKindAPIKey
	}
	if inst.Revision == 0 {
		inst.Revision = 1
	}
	if secretVal != "" {
		if inst.Auth.SecretName == "" {
			secretKey, err := h.srv.setSystemOneInstanceSecret(ctx, inst.ID, secretVal, h.member.ID)
			require.NoError(t, err)
			inst.Auth.SecretName = secretKey
		} else {
			_, _, err := h.secrets.SecretBackend.Set(ctx, &secret.SetSecretInput{
				Name:       inst.Auth.SecretName,
				Value:      secretVal,
				SecretType: store.SecretTypeInternal,
				Scope:      store.ScopeHub,
				ScopeID:    h.srv.hubID,
			})
			require.NoError(t, err)
		}
	}
	require.NoError(t, h.store.CreateSystemOneInstance(ctx, inst))
	h.secrets.reads.Store(0)
	return inst
}

func (h *evalInstTestHarness) configureProjectEval(t *testing.T, proj *store.Project, mode string, allowlist, subset []string, def string) {
	t.Helper()
	ctx := context.Background()
	_, _, err := h.store.SetProjectSystemOneInstances(ctx, proj.ID, allowlist)
	require.NoError(t, err)
	fresh, err := h.store.GetProject(ctx, proj.ID)
	require.NoError(t, err)
	if fresh.Annotations == nil {
		fresh.Annotations = make(map[string]string)
	}
	if mode == "" {
		delete(fresh.Annotations, projectSettingSystemOneEvaluation)
	} else {
		fresh.Annotations[projectSettingSystemOneEvaluation] = mode
	}
	setSystemOneEvaluationInstancesAnnotation(fresh.Annotations, subset)
	if def == "" {
		delete(fresh.Annotations, projectSettingSystemOneEvaluationDefaultInstance)
	} else {
		fresh.Annotations[projectSettingSystemOneEvaluationDefaultInstance] = def
	}
	require.NoError(t, h.store.UpdateProject(ctx, fresh))
}

func (h *evalInstTestHarness) memberIdent() Identity {
	return NewAuthenticatedUser(h.member.ID, h.member.Email, h.member.DisplayName, h.member.Role, string(ClientTypeAPI))
}

func (h *evalInstTestHarness) viewerIdent() Identity {
	return NewAuthenticatedUser(h.viewer.ID, h.viewer.Email, h.viewer.DisplayName, h.viewer.Role, string(ClientTypeAPI))
}

func (h *evalInstTestHarness) sessionCC() CredentialContext {
	return CredentialContext{Kind: CredentialKindInteractive, ID: "eval-inst-session"}
}

func (h *evalInstTestHarness) seedAgentIdent(t *testing.T, proj *store.Project, role AgentRole) (Identity, CredentialContext) {
	t.Helper()
	agentID := api.NewUUID()
	seedExecutionAgent(t, h.store, agentID, proj.ID, []string{h.member.ID}, []string{h.member.ID})
	agentIdent := &agentIdentityWrapper{AgentTokenClaims: &AgentTokenClaims{
		ProjectID: proj.ID,
		Scopes:    ScopesForRole(role),
		Ancestry:  []string{h.member.ID},
	}}
	agentIdent.Subject = agentID
	return agentIdent, CredentialContext{Kind: CredentialKindAgentJWT, ID: "ajwt-" + agentID[:8]}
}

// TestProjectSystemOneEvaluationInstances_CapabilityProjectionGolden verifies
// the exact JSON projection of discoverable evaluation instances against the
// checked-in golden fixture, including effective-cap clamping from raw 64 -> 8,
// is_default marking, MaxInputTokens clamping, and native_metrics projection.
func TestProjectSystemOneEvaluationInstances_CapabilityProjectionGolden(t *testing.T) {
	// Unit-check effective cap clamping across raw values via shared SingleSpecQuestionLimit.
	assert.Equal(t, 8, systemoneprovider.SingleSpecQuestionLimit(systemoneprovider.Capabilities{MaxQuestionsPerRequest: 64}), "raw 64 must clamp to spec.MaxQuestionsPerSpec (8)")
	assert.Equal(t, 8, systemoneprovider.SingleSpecQuestionLimit(systemoneprovider.Capabilities{MaxQuestionsPerRequest: 8}), "raw 8 stays 8")
	assert.Equal(t, 4, systemoneprovider.SingleSpecQuestionLimit(systemoneprovider.Capabilities{MaxQuestionsPerRequest: 4}), "more restrictive adapter cap (4) is preserved")
	assert.Equal(t, 8, systemoneprovider.SingleSpecQuestionLimit(systemoneprovider.Capabilities{MaxQuestionsPerRequest: 0}), "unspecified adapter cap defaults to spec.MaxQuestionsPerSpec (8)")
	assert.Equal(t, 8, systemoneprovider.SingleSpecQuestionLimit(systemoneprovider.Capabilities{MaxQuestionsPerRequest: -1}), "negative adapter cap defaults to spec.MaxQuestionsPerSpec (8)")

	h := newEvalInstTestHarness(t, nil)

	h.seedInstance(t, &store.SystemOneInstance{
		Name:                "gemini-main",
		Adapter:             "gemini_decisions",
		Model:               "gemini-decision-1",
		Endpoint:            "https://generativelanguage.googleapis.com/v1beta",
		Location:            "us-central1",
		Enabled:             true,
		AllowPrivateNetwork: false,
		Limits: store.SystemOneInstanceLimits{
			MaxInFlight: 10,
			RatePerSec:  5.0,
			CallTimeout: 3 * time.Second,
		},
	}, "synthetic-gemini-key")

	h.seedInstance(t, &store.SystemOneInstance{
		Name:                "typesafe-secondary",
		Adapter:             "typesafe",
		Model:               "jev-1.14.0",
		Endpoint:            h.tlsSrv.URL,
		Enabled:             true,
		AllowPrivateNetwork: true,
		Limits: store.SystemOneInstanceLimits{
			MaxInFlight:    8,
			RatePerSec:     2.0,
			MaxInputTokens: 16384,
			CallTimeout:    5 * time.Second,
		},
	}, "synthetic-typesafe-key")

	// Seed in unsorted order to verify deterministic sorted output.
	h.configureProjectEval(t, h.project, SystemOneEvaluationModeUsersAndAgents,
		[]string{"typesafe-secondary", "gemini-main"},
		[]string{"typesafe-secondary", "gemini-main"},
		"gemini-main")

	path := "/api/v1/projects/" + h.project.ID + "/system-one/evaluation-instances"
	rec := evalInstDoIdentityReq(t, h.srv, h.memberIdent(), h.sessionCC(), http.MethodGet, path, nil)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())

	// Pretty-print actual response and compare byte-for-byte with golden.
	var pretty bytes.Buffer
	require.NoError(t, json.Indent(&pretty, bytes.TrimSpace(rec.Body.Bytes()), "", "  "))
	pretty.WriteByte('\n')

	goldenPath := filepath.Join("testdata", "system-one-evaluation-instances-golden.json")
	goldenBytes, err := os.ReadFile(goldenPath)
	require.NoError(t, err, "read golden %s", goldenPath)
	assert.Equal(t, string(goldenBytes), pretty.String(), "discovery projection must match golden")

	assert.Equal(t, int64(0), h.providerCalls.Load(), "discovery must make 0 provider calls")
	assert.Equal(t, int64(0), h.secrets.reads.Load(), "discovery must make 0 secret reads")
}

// TestProjectSystemOneEvaluationInstances_SchemaExcludesSecretsAndEndpoints
// verifies that the discovery response contains strictly the documented
// credential-free fields and never leaks endpoint, location, auth, secret
// names/values, quota project, service account email, options, or operational
// limits.
func TestProjectSystemOneEvaluationInstances_SchemaExcludesSecretsAndEndpoints(t *testing.T) {
	h := newEvalInstTestHarness(t, nil)

	h.seedInstance(t, &store.SystemOneInstance{
		Name:     "sentinel-inst",
		Adapter:  "typesafe",
		Model:    "jev-1.14.0",
		Endpoint: "https://internal-endpoint.example.invalid/v1/secret-path",
		Location: "us-central1-sentinel",
		Auth: store.SystemOneInstanceAuth{
			Kind:       store.SystemOneAuthKindAPIKey,
			SecretName: "systemone.instance.sentinel-secret-name",
			HeaderName: "X-Secret-Header-Sentinel",
			Scopes:     []string{"https://www.googleapis.com/auth/cloud-platform"},
			Audience:   "https://aud.example.invalid",
		},
		Options: map[string]string{
			systemoneprovider.OptionSecretScope:  systemoneprovider.SecretScopeHub,
			systemoneprovider.OptionQuotaProject: "quota-proj-sentinel",
			"custom_option":                      "opt-sentinel-val",
		},
		Limits: store.SystemOneInstanceLimits{
			MaxInFlight: 99,
			RatePerSec:  42.5,
			CallTimeout: 7 * time.Second,
		},
		Enabled:             true,
		AllowPrivateNetwork: true,
	}, "super-secret-api-key-sentinel")

	h.configureProjectEval(t, h.project, SystemOneEvaluationModeUsersAndAgents,
		[]string{"sentinel-inst"}, []string{"sentinel-inst"}, "sentinel-inst")

	path := "/api/v1/projects/" + h.project.ID + "/system-one/evaluation-instances"
	rec := evalInstDoIdentityReq(t, h.srv, h.memberIdent(), h.sessionCC(), http.MethodGet, path, nil)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())

	rawBody := rec.Body.String()

	// Strict key allowlist check at every nesting level.
	var top map[string]json.RawMessage
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &top))
	allowedTopKeys := map[string]bool{"v": true, "instances": true}
	for k := range top {
		assert.True(t, allowedTopKeys[k], "unexpected top-level key %q", k)
	}

	var items []map[string]json.RawMessage
	require.NoError(t, json.Unmarshal(top["instances"], &items))
	require.Len(t, items, 1)

	allowedItemKeys := map[string]bool{
		"name": true, "adapter": true, "model": true,
		"revision": true, "is_default": true, "capabilities": true,
	}
	for k := range items[0] {
		assert.True(t, allowedItemKeys[k], "unexpected instance item key %q", k)
	}

	var caps map[string]json.RawMessage
	require.NoError(t, json.Unmarshal(items[0]["capabilities"], &caps))
	allowedCapKeys := map[string]bool{
		"primitives":                true,
		"max_questions_per_request": true,
		"max_input_tokens":          true,
		"returns_distribution":      true,
		"native_metrics":            true,
	}
	for k := range caps {
		assert.True(t, allowedCapKeys[k], "unexpected capabilities key %q", k)
	}

	var nativeMetrics []map[string]json.RawMessage
	require.NoError(t, json.Unmarshal(caps["native_metrics"], &nativeMetrics))
	require.NotEmpty(t, nativeMetrics)
	allowedMetricKeys := map[string]bool{
		"name": true, "unit": true, "min": true, "max": true, "higher_means": true,
	}
	for _, nm := range nativeMetrics {
		for k := range nm {
			assert.True(t, allowedMetricKeys[k], "unexpected native_metrics key %q", k)
		}
	}

	// Raw string exclusion assertions for sensitive keys and sentinel values.
	forbiddenSubstrings := []string{
		"endpoint",
		"location",
		"\"auth\"",
		"secret",
		"quota",
		"service_account",
		"serviceAccount",
		"max_in_flight",
		"maxInFlight",
		"rate_per_sec",
		"ratePerSec",
		"call_timeout",
		"callTimeout",
		"\"options\"",
		"\"source\"",
		"internal-endpoint.example.invalid",
		"us-central1-sentinel",
		"sentinel-secret-name",
		"super-secret-api-key-sentinel",
		"sa-sentinel",
		"quota-proj-sentinel",
		"opt-sentinel-val",
		"X-Secret-Header-Sentinel",
		"aud.example.invalid",
	}
	for _, forbidden := range forbiddenSubstrings {
		assert.NotContains(t, rawBody, forbidden, "discovery response must never contain %q", forbidden)
	}

	assert.Equal(t, int64(0), h.providerCalls.Load(), "discovery must make 0 provider calls")
	assert.Equal(t, int64(0), h.secrets.reads.Load(), "discovery must make 0 secret reads")
}

// TestProjectSystemOneEvaluationInstances_RefusalMatrixZeroIO verifies the S1
// refusal ordering, credential matrix, subset filtering (allowlist removal,
// disabled, project-scoped credentials), and two-project isolation on
// GET /api/v1/projects/{id}/system-one/evaluation-instances with 0 provider
// calls and 0 secret reads.
func TestProjectSystemOneEvaluationInstances_RefusalMatrixZeroIO(t *testing.T) {
	h := newEvalInstTestHarness(t, nil)

	h.seedInstance(t, &store.SystemOneInstance{
		Name:                "inst-hub-a",
		Adapter:             "typesafe",
		Model:               "jev-1.14.0",
		Enabled:             true,
		AllowPrivateNetwork: true,
	}, "key-hub-a")
	h.seedInstance(t, &store.SystemOneInstance{
		Name:                "inst-hub-b",
		Adapter:             "typesafe",
		Model:               "jev-1.14.0",
		Enabled:             true,
		AllowPrivateNetwork: true,
	}, "key-hub-b")
	h.seedInstance(t, &store.SystemOneInstance{
		Name:                "inst-disabled",
		Adapter:             "typesafe",
		Model:               "jev-1.14.0",
		Enabled:             false,
		AllowPrivateNetwork: true,
	}, "key-disabled")
	h.seedInstance(t, &store.SystemOneInstance{
		Name:                "inst-proj-secret",
		Adapter:             "typesafe",
		Model:               "jev-1.14.0",
		Enabled:             true,
		AllowPrivateNetwork: true,
		Options:             map[string]string{systemoneprovider.OptionSecretScope: systemoneprovider.SecretScopeProject},
	}, "key-proj-secret")
	h.seedInstance(t, &store.SystemOneInstance{
		Name:                "inst-proj-or-hub",
		Adapter:             "typesafe",
		Model:               "jev-1.14.0",
		Enabled:             true,
		AllowPrivateNetwork: true,
		Options:             map[string]string{systemoneprovider.OptionSecretScope: systemoneprovider.SecretScopeProjectOrHub},
	}, "key-proj-or-hub")
	h.seedInstance(t, &store.SystemOneInstance{
		Name:                "inst-removed-allowlist",
		Adapter:             "typesafe",
		Model:               "jev-1.14.0",
		Enabled:             true,
		AllowPrivateNetwork: true,
	}, "key-removed")

	// Project A allowlist omits inst-removed-allowlist; evaluation subset
	// references all of them so read-time re-intersection filters out
	// removed-from-allowlist, disabled, project-scoped, and project_or_hub.
	h.configureProjectEval(t, h.project, SystemOneEvaluationModeUsersAndAgents,
		[]string{"inst-hub-a", "inst-disabled", "inst-proj-secret", "inst-proj-or-hub"},
		[]string{"inst-hub-a", "inst-disabled", "inst-proj-secret", "inst-proj-or-hub", "inst-removed-allowlist"},
		"inst-hub-a")

	// Project B only has inst-hub-b.
	h.configureProjectEval(t, h.otherProject, SystemOneEvaluationModeUsersAndAgents,
		[]string{"inst-hub-b"}, []string{"inst-hub-b"}, "inst-hub-b")

	pathA := "/api/v1/projects/" + h.project.ID + "/system-one/evaluation-instances"
	pathB := "/api/v1/projects/" + h.otherProject.ID + "/system-one/evaluation-instances"

	assertZeroIO := func(t *testing.T) {
		t.Helper()
		assert.Equal(t, int64(0), h.providerCalls.Load(), "must make 0 provider calls")
		assert.Equal(t, int64(0), h.secrets.reads.Load(), "must make 0 secret reads")
	}

	t.Run("experiment_gates_404", func(t *testing.T) {
		evalInstSetExperiments(t, h.srv, map[string]bool{
			experiments.SystemOne:         false,
			experiments.SystemOneEvaluate: false,
		})
		rec := evalInstDoIdentityReq(t, h.srv, h.memberIdent(), h.sessionCC(), http.MethodGet, pathA, nil)
		assert.Equal(t, http.StatusNotFound, rec.Code)

		evalInstSetExperiments(t, h.srv, map[string]bool{
			experiments.SystemOne:         true,
			experiments.SystemOneEvaluate: false,
		})
		rec = evalInstDoIdentityReq(t, h.srv, h.memberIdent(), h.sessionCC(), http.MethodGet, pathA, nil)
		assert.Equal(t, http.StatusNotFound, rec.Code)

		evalInstSetExperiments(t, h.srv, map[string]bool{
			experiments.SystemOne:         false,
			experiments.SystemOneEvaluate: true,
		})
		rec = evalInstDoIdentityReq(t, h.srv, h.memberIdent(), h.sessionCC(), http.MethodGet, pathA, nil)
		assert.Equal(t, http.StatusNotFound, rec.Code)

		evalInstSetExperiments(t, h.srv, map[string]bool{
			experiments.SystemOne:         true,
			experiments.SystemOneEvaluate: true,
		})
		assertZeroIO(t)
	})

	t.Run("method_not_allowed_405", func(t *testing.T) {
		for _, m := range []string{http.MethodPost, http.MethodPut, http.MethodDelete} {
			rec := evalInstDoIdentityReq(t, h.srv, h.memberIdent(), h.sessionCC(), m, pathA, nil)
			assert.Equal(t, http.StatusMethodNotAllowed, rec.Code, "method %s must get 405", m)
		}
		assertZeroIO(t)
	})

	t.Run("unauthenticated_401_and_missing_project_404", func(t *testing.T) {
		rec := evalInstDoBearerReq(t, h.srv, http.MethodGet, pathA, "", nil)
		assert.Equal(t, http.StatusUnauthorized, rec.Code)

		missingPath := "/api/v1/projects/" + api.NewUUID() + "/system-one/evaluation-instances"
		rec = evalInstDoIdentityReq(t, h.srv, h.memberIdent(), h.sessionCC(), http.MethodGet, missingPath, nil)
		assert.Equal(t, http.StatusNotFound, rec.Code)
		assertZeroIO(t)
	})

	t.Run("permission_and_credential_matrix", func(t *testing.T) {
		// Project viewer lacks system_one.evaluate -> 403.
		rec := evalInstDoIdentityReq(t, h.srv, h.viewerIdent(), h.sessionCC(), http.MethodGet, pathA, nil)
		assert.Equal(t, http.StatusForbidden, rec.Code)

		// Unscoped UAT (lacks system_one:evaluate) -> 403.
		unscopedUAT := evalInstMintUAT(t, h.srv, h.member, TokenBoundary{Kind: BoundaryKindProject, ProjectID: h.project.ID}, "project:read")
		rec = evalInstDoBearerReq(t, h.srv, http.MethodGet, pathA, unscopedUAT, nil)
		assert.Equal(t, http.StatusForbidden, rec.Code)

		// Other-project UAT with system_one:evaluate -> 403.
		otherProjUAT := evalInstMintUAT(t, h.srv, h.member, TokenBoundary{Kind: BoundaryKindProject, ProjectID: h.otherProject.ID}, "system_one:evaluate")
		rec = evalInstDoBearerReq(t, h.srv, http.MethodGet, pathA, otherProjUAT, nil)
		assert.Equal(t, http.StatusForbidden, rec.Code)

		// Same-project UAT with system_one:evaluate -> 200.
		sameProjUAT := evalInstMintUAT(t, h.srv, h.member, TokenBoundary{Kind: BoundaryKindProject, ProjectID: h.project.ID}, "system_one:evaluate")
		rec = evalInstDoBearerReq(t, h.srv, http.MethodGet, pathA, sameProjUAT, nil)
		assert.Equal(t, http.StatusOK, rec.Code, rec.Body.String())

		// Hub-boundary UAT with system_one:evaluate -> 200.
		hubUAT := evalInstMintUAT(t, h.srv, h.member, TokenBoundary{Kind: BoundaryKindHub}, "system_one:evaluate")
		rec = evalInstDoBearerReq(t, h.srv, http.MethodGet, pathA, hubUAT, nil)
		assert.Equal(t, http.StatusOK, rec.Code, rec.Body.String())

		// Readonly agent -> 403.
		readonlyIdent, readonlyCC := h.seedAgentIdent(t, h.project, AgentRoleReadOnly)
		rec = evalInstDoIdentityReq(t, h.srv, readonlyIdent, readonlyCC, http.MethodGet, pathA, nil)
		assert.Equal(t, http.StatusForbidden, rec.Code)

		// Same-project baseline agent -> 200.
		baselineIdent, baselineCC := h.seedAgentIdent(t, h.project, AgentRoleBaseline)
		rec = evalInstDoIdentityReq(t, h.srv, baselineIdent, baselineCC, http.MethodGet, pathA, nil)
		assert.Equal(t, http.StatusOK, rec.Code, rec.Body.String())

		// Cross-project baseline agent -> 404 (isolation before authz).
		rec = evalInstDoIdentityReq(t, h.srv, baselineIdent, baselineCC, http.MethodGet, pathB, nil)
		assert.Equal(t, http.StatusNotFound, rec.Code)

		assertZeroIO(t)
	})

	t.Run("opt_in_modes_and_caller_kind", func(t *testing.T) {
		baselineIdent, baselineCC := h.seedAgentIdent(t, h.project, AgentRoleBaseline)

		// Mode off -> 403 evaluation_not_enabled for both user and agent.
		h.configureProjectEval(t, h.project, SystemOneEvaluationModeOff,
			[]string{"inst-hub-a"}, []string{"inst-hub-a"}, "inst-hub-a")
		rec := evalInstDoIdentityReq(t, h.srv, h.memberIdent(), h.sessionCC(), http.MethodGet, pathA, nil)
		assert.Equal(t, http.StatusForbidden, rec.Code)
		code, msg := evalInstDecodeError(t, rec)
		assert.Equal(t, ErrCodeEvaluationNotEnabled, code)
		assert.Equal(t,
			"standalone System One evaluation is not enabled for user callers in this project (project setting systemOneEvaluation is off)",
			msg)

		rec = evalInstDoIdentityReq(t, h.srv, baselineIdent, baselineCC, http.MethodGet, pathA, nil)
		assert.Equal(t, http.StatusForbidden, rec.Code)
		code, msg = evalInstDecodeError(t, rec)
		assert.Equal(t, ErrCodeEvaluationNotEnabled, code)
		assert.Equal(t,
			"standalone System One evaluation is not enabled for agent callers in this project (project setting systemOneEvaluation is off)",
			msg)

		// Mode users -> 200 for user, 403 evaluation_not_enabled for agent.
		h.configureProjectEval(t, h.project, SystemOneEvaluationModeUsers,
			[]string{"inst-hub-a"}, []string{"inst-hub-a"}, "inst-hub-a")
		rec = evalInstDoIdentityReq(t, h.srv, h.memberIdent(), h.sessionCC(), http.MethodGet, pathA, nil)
		assert.Equal(t, http.StatusOK, rec.Code, rec.Body.String())

		rec = evalInstDoIdentityReq(t, h.srv, baselineIdent, baselineCC, http.MethodGet, pathA, nil)
		assert.Equal(t, http.StatusForbidden, rec.Code)
		code, msg = evalInstDecodeError(t, rec)
		assert.Equal(t, ErrCodeEvaluationNotEnabled, code)
		assert.Equal(t,
			"standalone System One evaluation is not enabled for agent callers in this project (project setting systemOneEvaluation is users)",
			msg)

		// Restore users_and_agents with full filtering fixture.
		h.configureProjectEval(t, h.project, SystemOneEvaluationModeUsersAndAgents,
			[]string{"inst-hub-a", "inst-disabled", "inst-proj-secret", "inst-proj-or-hub"},
			[]string{"inst-hub-a", "inst-disabled", "inst-proj-secret", "inst-proj-or-hub", "inst-removed-allowlist"},
			"inst-hub-a")
		assertZeroIO(t)
	})

	t.Run("filtering_and_two_project_isolation", func(t *testing.T) {
		// Project A sees ONLY inst-hub-a (removed, disabled, project-scoped, project_or_hub excluded).
		recA := evalInstDoIdentityReq(t, h.srv, h.memberIdent(), h.sessionCC(), http.MethodGet, pathA, nil)
		require.Equal(t, http.StatusOK, recA.Code, recA.Body.String())
		var respA SystemOneEvaluationInstancesResponse
		require.NoError(t, json.Unmarshal(recA.Body.Bytes(), &respA))
		assert.Equal(t, SystemOneEvaluateVersion, respA.V)
		require.Len(t, respA.Instances, 1)
		assert.Equal(t, "inst-hub-a", respA.Instances[0].Name)
		assert.True(t, respA.Instances[0].IsDefault)

		// Project B sees ONLY inst-hub-b.
		recB := evalInstDoIdentityReq(t, h.srv, h.memberIdent(), h.sessionCC(), http.MethodGet, pathB, nil)
		require.Equal(t, http.StatusOK, recB.Code, recB.Body.String())
		var respB SystemOneEvaluationInstancesResponse
		require.NoError(t, json.Unmarshal(recB.Body.Bytes(), &respB))
		assert.Equal(t, SystemOneEvaluateVersion, respB.V)
		require.Len(t, respB.Instances, 1)
		assert.Equal(t, "inst-hub-b", respB.Instances[0].Name)
		assert.True(t, respB.Instances[0].IsDefault)

		// Empty effective set returns {"v":1,"instances":[]} (empty JSON array, never null).
		h.configureProjectEval(t, h.project, SystemOneEvaluationModeUsersAndAgents,
			[]string{}, []string{"inst-hub-a"}, "inst-hub-a")
		recEmpty := evalInstDoIdentityReq(t, h.srv, h.memberIdent(), h.sessionCC(), http.MethodGet, pathA, nil)
		require.Equal(t, http.StatusOK, recEmpty.Code, recEmpty.Body.String())
		assert.Contains(t, recEmpty.Body.String(), `"instances":[]`)

		assertZeroIO(t)
	})
}

// TestProjectSystemOneEvaluationInstances_QuestionCountBoundaryAgreement proves
// that discovery's advertised capabilities.max_questions_per_request, portable
// spec validation (spec.ValidatePortable), and the evaluate endpoint's spec
// validation all agree at 8 accepted / 9 refused even though the underlying
// adapter advertises raw MaxQuestionsPerRequest == 64 (ptone/scion#10139,
// design §4.7).
func TestProjectSystemOneEvaluationInstances_QuestionCountBoundaryAgreement(t *testing.T) {
	h := newEvalInstTestHarness(t, func(w http.ResponseWriter, r *http.Request) {
		var wireReq struct {
			Questions map[string]json.RawMessage `json:"questions"`
		}
		_ = json.NewDecoder(r.Body).Decode(&wireReq)
		answers := make(map[string]any, len(wireReq.Questions))
		for qid := range wireReq.Questions {
			answers[qid] = map[string]any{"type": "noul", "noul": 0.9}
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"model":   "jev-1.14.0",
			"answers": answers,
			"usage":   map[string]any{"input_tokens": 20, "output_tokens": 8},
		})
	})

	inst := h.seedInstance(t, &store.SystemOneInstance{
		Name:                "inst-boundary",
		Adapter:             "typesafe",
		Model:               "jev-1.14.0",
		Enabled:             true,
		AllowPrivateNetwork: true,
	}, "synthetic-boundary-key")
	h.configureProjectEval(t, h.project, SystemOneEvaluationModeUsersAndAgents,
		[]string{inst.Name}, []string{inst.Name}, inst.Name)

	// Confirm the raw adapter advertises 64 while discovery clamps to 8.
	adapter, ok := h.srv.SystemOneProviderRegistry().Lookup("typesafe")
	require.True(t, ok)
	rawCaps, err := adapter.Capabilities(systemoneprovider.InstanceView{
		Name:  inst.Name,
		Model: inst.Model,
	})
	require.NoError(t, err)
	require.Equal(t, 64, rawCaps.MaxQuestionsPerRequest, "precondition: typesafe adapter advertises raw 64")

	// 1. Discovery endpoint advertises effective cap == 8.
	discPath := "/api/v1/projects/" + h.project.ID + "/system-one/evaluation-instances"
	recDisc := evalInstDoIdentityReq(t, h.srv, h.memberIdent(), h.sessionCC(), http.MethodGet, discPath, nil)
	require.Equal(t, http.StatusOK, recDisc.Code, recDisc.Body.String())
	var discResp SystemOneEvaluationInstancesResponse
	require.NoError(t, json.Unmarshal(recDisc.Body.Bytes(), &discResp))
	require.Len(t, discResp.Instances, 1)
	discoveredCap := discResp.Instances[0].Capabilities.MaxQuestionsPerRequest
	assert.Equal(t, spec.MaxQuestionsPerSpec, discoveredCap)
	assert.Equal(t, 8, discoveredCap, "discovery must report effective cap 8, not raw 64")
	assert.Equal(t, int64(0), h.providerCalls.Load(), "discovery must make 0 provider calls")
	assert.Equal(t, int64(0), h.secrets.reads.Load(), "discovery must make 0 secret reads")

	buildSpec := func(n int) spec.Spec {
		qs := make([]spec.Question, n)
		for i := 0; i < n; i++ {
			qs[i] = spec.Question{
				ID:           fmt.Sprintf("q%d", i+1),
				Type:         spec.PrimitiveBinary,
				Instructions: fmt.Sprintf("Synthetic question %d?", i+1),
			}
		}
		return spec.Spec{
			Version:   spec.CurrentVersion,
			Binding:   spec.Binding{Instance: inst.Name},
			Questions: qs,
		}
	}

	// 2. Portable spec validation agrees: 8 accepted, 9 refused.
	sp8 := buildSpec(discoveredCap)
	require.NoError(t, spec.ValidatePortable(&sp8, rawCaps.SpecLimits()), "spec validation must accept %d questions", discoveredCap)

	sp9 := buildSpec(discoveredCap + 1)
	err9 := spec.ValidatePortable(&sp9, rawCaps.SpecLimits())
	require.Error(t, err9, "spec validation must reject %d questions", discoveredCap+1)
	assert.Contains(t, err9.Error(), "1..8", "unexpected validation error: %v", err9)

	// 3. Evaluate endpoint agrees (via spec validation): 8 accepted (200 success), 9 refused (400 invalid_rule, 0 I/O).
	evalPath := "/api/v1/projects/" + h.project.ID + "/system-one/evaluations"
	inputText := "boundary check input"

	marshalRule := func(sp spec.Spec) json.RawMessage {
		raw, mErr := json.Marshal(map[string]any{
			"dialect": "system_one",
			"spec":    sp,
			"inputs":  []string{"input.text"},
		})
		require.NoError(t, mErr)
		return raw
	}

	// 8 questions -> 200 success (and positive control: 1 provider call, >0 secret reads).
	rec8 := evalInstDoIdentityReq(t, h.srv, h.memberIdent(), h.sessionCC(), http.MethodPost, evalPath, SystemOneEvaluateRequest{
		V:     SystemOneEvaluateVersion,
		Rule:  marshalRule(sp8),
		Input: &SystemOneEvaluateInput{Text: &inputText},
	})
	require.Equal(t, http.StatusOK, rec8.Code, rec8.Body.String())
	var resp8 SystemOneEvaluateResponse
	require.NoError(t, json.Unmarshal(rec8.Body.Bytes(), &resp8))
	assert.Equal(t, "success", resp8.Class)
	assert.Len(t, resp8.Answers, 8)
	callsAfter8 := h.providerCalls.Load()
	readsAfter8 := h.secrets.reads.Load()
	assert.Equal(t, int64(1), callsAfter8, "8-question evaluation must make 1 provider call")
	assert.Greater(t, readsAfter8, int64(0), "positive control: 8-question evaluation must read hub secret")

	// 9 questions -> 400 invalid_rule, 0 additional provider calls, 0 additional secret reads.
	rec9 := evalInstDoIdentityReq(t, h.srv, h.memberIdent(), h.sessionCC(), http.MethodPost, evalPath, SystemOneEvaluateRequest{
		V:     SystemOneEvaluateVersion,
		Rule:  marshalRule(sp9),
		Input: &SystemOneEvaluateInput{Text: &inputText},
	})
	assert.Equal(t, http.StatusBadRequest, rec9.Code, rec9.Body.String())
	assert.Equal(t, ErrCodeInvalidRule, evalInstDecodeErrorCode(t, rec9))
	assert.Equal(t, callsAfter8, h.providerCalls.Load(), "9-question refusal must make 0 additional provider calls")
	assert.Equal(t, readsAfter8, h.secrets.reads.Load(), "9-question refusal must make 0 additional secret reads")
}
