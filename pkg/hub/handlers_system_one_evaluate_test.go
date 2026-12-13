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
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"log/slog"
	"math"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	sdkmetric "go.opentelemetry.io/otel/sdk/metric"
	"go.opentelemetry.io/otel/sdk/metric/metricdata"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"

	"github.com/GoogleCloudPlatform/scion/pkg/api"
	"github.com/GoogleCloudPlatform/scion/pkg/experiments"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/internal/hubstorefakes"
	"github.com/GoogleCloudPlatform/scion/pkg/ruleengine"
	"github.com/GoogleCloudPlatform/scion/pkg/secret"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/GoogleCloudPlatform/scion/pkg/systemone"
	"github.com/GoogleCloudPlatform/scion/pkg/systemone/egress"
	systemoneprovider "github.com/GoogleCloudPlatform/scion/pkg/systemone/provider"
	systemoneruntime "github.com/GoogleCloudPlatform/scion/pkg/systemone/runtime"
	"github.com/GoogleCloudPlatform/scion/pkg/systemone/spec"
)

func setEvalExperimentOverrides(t *testing.T, srv *Server, overrides map[string]bool) {
	t.Helper()
	for name, on := range overrides {
		setServerExperimentDefault(t, srv, name, on)
	}
}

func bindEvalProjectRole(t *testing.T, s store.Store, userID, projectID, roleName string) {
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

func mintEvalUAT(t *testing.T, srv *Server, user *store.User, boundary TokenBoundary, scopes ...string) string {
	t.Helper()
	ident := NewAuthenticatedUser(user.ID, user.Email, user.DisplayName, user.Role, string(ClientTypeAPI))
	ctx := contextWithIdentity(context.Background(), ident)
	ctx = contextWithCredentialContext(ctx, CredentialContext{Kind: CredentialKindInteractive, ID: "eval-test-session"})
	key, _, err := srv.uatService.CreateTokenWithParams(ctx, CreateTokenParams{
		UserID:   user.ID,
		Name:     "eval-" + api.NewUUID()[:8],
		Boundary: boundary,
		Scopes:   scopes,
	})
	require.NoError(t, err)
	return key
}

func doEvalBearerReq(t *testing.T, srv *Server, method, path, token string, body any) *httptest.ResponseRecorder {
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

func doEvalIdentityReq(t *testing.T, srv *Server, ident Identity, cc CredentialContext, method, path string, body any) *httptest.ResponseRecorder {
	t.Helper()
	var buf bytes.Buffer
	if body != nil {
		switch v := body.(type) {
		case []byte:
			buf.Write(v)
		case string:
			buf.WriteString(v)
		default:
			require.NoError(t, json.NewEncoder(&buf).Encode(body))
		}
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

type countingEvalSecretBackend struct {
	secret.SecretBackend
	reads atomic.Int64
}

func (c *countingEvalSecretBackend) Get(ctx context.Context, key, scope, scopeID string) (*secret.SecretWithValue, error) {
	c.reads.Add(1)
	return c.SecretBackend.Get(ctx, key, scope, scopeID)
}

func (c *countingEvalSecretBackend) GetMeta(ctx context.Context, key, scope, scopeID string) (*secret.SecretMeta, error) {
	c.reads.Add(1)
	return c.SecretBackend.GetMeta(ctx, key, scope, scopeID)
}

func (c *countingEvalSecretBackend) reset() {
	c.reads.Store(0)
}

type recordingEvalAuditLogger struct {
	*LogAuditLogger
	mu     sync.Mutex
	events []*SystemOneEvaluationEvent
}

func (r *recordingEvalAuditLogger) LogSystemOneEvaluationEvent(ctx context.Context, event *SystemOneEvaluationEvent) error {
	r.mu.Lock()
	r.events = append(r.events, event)
	r.mu.Unlock()
	if r.LogAuditLogger != nil {
		return r.LogAuditLogger.LogSystemOneEvaluationEvent(ctx, event)
	}
	return nil
}

func (r *recordingEvalAuditLogger) snapshot() []*SystemOneEvaluationEvent {
	r.mu.Lock()
	defer r.mu.Unlock()
	out := make([]*SystemOneEvaluationEvent, len(r.events))
	copy(out, r.events)
	return out
}

type evalTestHarness struct {
	srv           *Server
	store         store.Store
	secrets       *countingEvalSecretBackend
	providerCalls atomic.Int64
	tlsSrv        *httptest.Server
	member        *store.User
	viewer        *store.User
	project       *store.Project
	otherProject  *store.Project
}

func newEvalTestHarness(t *testing.T, handler http.HandlerFunc) *evalTestHarness {
	t.Helper()
	srv, s := testServer(t)
	return attachEvalTestHarness(t, srv, s, handler)
}

func attachEvalTestHarness(t *testing.T, srv *Server, s store.Store, handler http.HandlerFunc) *evalTestHarness {
	t.Helper()
	ctx := context.Background()

	localBackend := secret.NewLocalBackend(s, srv.hubID, "eval-test-secret-signing-key")
	countingSecrets := &countingEvalSecretBackend{SecretBackend: localBackend}
	srv.SetSecretBackend(countingSecrets)

	h := &evalTestHarness{
		srv:     srv,
		store:   s,
		secrets: countingSecrets,
	}

	if handler == nil {
		handler = func(w http.ResponseWriter, r *http.Request) {
			var wireReq struct {
				Questions map[string]json.RawMessage `json:"questions"`
			}
			_ = json.NewDecoder(r.Body).Decode(&wireReq)
			answers := make(map[string]any, len(wireReq.Questions))
			for qid := range wireReq.Questions {
				switch qid {
				case "category":
					answers[qid] = map[string]any{
						"type":          "choice",
						"choice":        "auth",
						"confidence":    0.87,
						"probabilities": map[string]float64{"auth": 0.87, "billing": 0.09, "other": 0.04},
					}
				default:
					answers[qid] = map[string]any{"type": "noul", "noul": 0.91}
				}
			}
			if len(answers) == 0 {
				answers["is_urgent"] = map[string]any{"type": "noul", "noul": 0.91}
			}
			w.Header().Set("Content-Type", "application/json")
			w.Header().Set("X-TypeSafe-Request-Id", "req_synthetic_provider_9999")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"model":   "jev-1.14.0",
				"answers": answers,
				"usage":   map[string]any{"input_tokens": 25, "output_tokens": 5},
			})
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
		Email:       "s1b-eval-member@example.com",
		DisplayName: "Eval Member",
		Role:        store.UserRoleMember,
		Status:      "active",
	}
	require.NoError(t, s.CreateUser(ctx, h.member))

	h.viewer = &store.User{
		ID:          api.NewUUID(),
		Email:       "s1b-eval-viewer@example.com",
		DisplayName: "Eval Viewer",
		Role:        store.UserRoleMember,
		Status:      "active",
	}
	require.NoError(t, s.CreateUser(ctx, h.viewer))

	h.project = &store.Project{
		ID:      api.NewUUID(),
		Name:    "S1b Eval Project",
		Slug:    "s1b-eval-proj-" + api.NewUUID()[:6],
		OwnerID: h.member.ID,
		Annotations: map[string]string{
			projectSettingSystemOneEvaluation: SystemOneEvaluationModeUsersAndAgents,
		},
	}
	require.NoError(t, s.CreateProject(ctx, h.project))
	bindEvalProjectRole(t, s, h.member.ID, h.project.ID, store.ProjectRoleMember)
	bindEvalProjectRole(t, s, h.viewer.ID, h.project.ID, store.ProjectRoleViewer)

	h.otherProject = &store.Project{
		ID:      api.NewUUID(),
		Name:    "S1b Other Project",
		Slug:    "s1b-other-proj-" + api.NewUUID()[:6],
		OwnerID: h.member.ID,
		Annotations: map[string]string{
			projectSettingSystemOneEvaluation: SystemOneEvaluationModeUsersAndAgents,
		},
	}
	require.NoError(t, s.CreateProject(ctx, h.otherProject))
	bindEvalProjectRole(t, s, h.member.ID, h.otherProject.ID, store.ProjectRoleMember)

	setEvalExperimentOverrides(t, srv, map[string]bool{
		experiments.SystemOne:         true,
		experiments.SystemOneEvaluate: true,
	})

	return h
}

func (h *evalTestHarness) seedHubInstance(t *testing.T, name string, opts map[string]string) *store.SystemOneInstance {
	t.Helper()
	ctx := context.Background()
	instID := api.NewUUID()
	secretKey, err := h.srv.setSystemOneInstanceSecret(ctx, instID, "sk-synthetic-"+name, h.member.ID)
	require.NoError(t, err)
	inst := &store.SystemOneInstance{
		ID:       instID,
		Name:     name,
		Adapter:  "typesafe",
		Endpoint: h.tlsSrv.URL,
		Model:    "jev-1.14.0",
		Auth: store.SystemOneInstanceAuth{
			Kind:       store.SystemOneAuthKindAPIKey,
			SecretName: secretKey,
		},
		Enabled:  true,
		Revision: 1,
		Options:  opts,
	}
	require.NoError(t, h.store.CreateSystemOneInstance(ctx, inst))
	// Reset secret counter after setup.
	h.secrets.reset()
	return inst
}

func (h *evalTestHarness) configureProjectEval(t *testing.T, proj *store.Project, mode string, allowed, subset []string, defInst string) {
	t.Helper()
	ctx := context.Background()
	_, _, err := h.store.SetProjectSystemOneInstances(ctx, proj.ID, allowed)
	require.NoError(t, err)
	fresh, err := h.store.GetProject(ctx, proj.ID)
	require.NoError(t, err)
	if fresh.Annotations == nil {
		fresh.Annotations = make(map[string]string)
	}
	fresh.Annotations[projectSettingSystemOneEvaluation] = mode
	setSystemOneEvaluationInstancesAnnotation(fresh.Annotations, subset)
	if defInst != "" {
		fresh.Annotations[projectSettingSystemOneEvaluationDefaultInstance] = defInst
	} else {
		delete(fresh.Annotations, projectSettingSystemOneEvaluationDefaultInstance)
	}
	require.NoError(t, h.store.UpdateProject(ctx, fresh))
}

func (h *evalTestHarness) seedAgentIdent(t *testing.T, projectID string, role AgentRole) (Identity, CredentialContext) {
	t.Helper()
	agentID := api.NewUUID()
	seedExecutionAgent(t, h.store, agentID, projectID, []string{h.member.ID}, []string{h.member.ID})
	agentIdent := &agentIdentityWrapper{AgentTokenClaims: &AgentTokenClaims{
		ProjectID: projectID,
		Scopes:    ScopesForRole(role),
		Ancestry:  []string{h.member.ID},
	}}
	agentIdent.Subject = agentID
	return agentIdent, CredentialContext{Kind: CredentialKindAgentJWT, ID: "ajwt-" + agentID[:8]}
}

func binaryEvalRule(instance string) json.RawMessage {
	binding := ""
	if instance != "" {
		binding = fmt.Sprintf(`"binding":{"instance":%q},`, instance)
	}
	return json.RawMessage(`{
		"dialect": "system_one",
		"inputs": ["input.text"],
		"spec": {
			"version": 1,
			` + binding + `
			"questions": [
				{"id": "is_urgent", "type": "binary", "instructions": "Is this synthetic message urgent?"}
			],
			"output": {"question": "is_urgent"}
		}
	}`)
}

func decodeEvalAPIError(t *testing.T, rec *httptest.ResponseRecorder) (string, string) {
	t.Helper()
	var env struct {
		Error struct {
			Code    string `json:"code"`
			Message string `json:"message"`
		} `json:"error"`
	}
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &env), "body=%s", rec.Body.String())
	return env.Error.Code, env.Error.Message
}

func decodeEvalAPIErrorCode(t *testing.T, rec *httptest.ResponseRecorder) string {
	t.Helper()
	code, _ := decodeEvalAPIError(t, rec)
	return code
}

// TestProjectSystemOneEvaluate_StubAuthzAndExperimentGate pins the experiment
// gate, method dispatch, authz, and opt-in refusal ordering for
// POST /api/v1/projects/{id}/system-one/evaluations (ptone/scion#10138).
func TestProjectSystemOneEvaluate_StubAuthzAndExperimentGate(t *testing.T) {
	srv, s := testServer(t)
	ctx := context.Background()

	member := &store.User{
		ID:          api.NewUUID(),
		Email:       "s1a-eval-member@example.com",
		DisplayName: "Eval Member",
		Role:        store.UserRoleMember,
		Status:      "active",
	}
	require.NoError(t, s.CreateUser(ctx, member))

	viewer := &store.User{
		ID:          api.NewUUID(),
		Email:       "s1a-eval-viewer@example.com",
		DisplayName: "Eval Viewer",
		Role:        store.UserRoleMember,
		Status:      "active",
	}
	require.NoError(t, s.CreateUser(ctx, viewer))

	proj := &store.Project{
		ID:      api.NewUUID(),
		Name:    "S1a Eval Project",
		Slug:    "s1a-eval-proj",
		OwnerID: member.ID,
	}
	require.NoError(t, s.CreateProject(ctx, proj))
	bindEvalProjectRole(t, s, member.ID, proj.ID, store.ProjectRoleMember)
	bindEvalProjectRole(t, s, viewer.ID, proj.ID, store.ProjectRoleViewer)

	otherProj := &store.Project{
		ID:      api.NewUUID(),
		Name:    "S1a Other Project",
		Slug:    "s1a-other-proj",
		OwnerID: member.ID,
	}
	require.NoError(t, s.CreateProject(ctx, otherProj))
	bindEvalProjectRole(t, s, member.ID, otherProj.ID, store.ProjectRoleMember)

	path := "/api/v1/projects/" + proj.ID + "/system-one/evaluations"

	// 1. Default off -> 404 for both POST and GET.
	rec := doRequestAsUser(t, srv, member, http.MethodPost, path, map[string]any{})
	assert.Equal(t, http.StatusNotFound, rec.Code)
	rec = doRequestAsUser(t, srv, member, http.MethodGet, path, nil)
	assert.Equal(t, http.StatusNotFound, rec.Code)

	// 2. Only hub.system_one enabled -> still 404.
	setEvalExperimentOverrides(t, srv, map[string]bool{
		experiments.SystemOne:         true,
		experiments.SystemOneEvaluate: false,
	})
	rec = doRequestAsUser(t, srv, member, http.MethodPost, path, map[string]any{})
	assert.Equal(t, http.StatusNotFound, rec.Code)

	// 3. Only hub.system_one_evaluate enabled -> still 404.
	setEvalExperimentOverrides(t, srv, map[string]bool{
		experiments.SystemOne:         false,
		experiments.SystemOneEvaluate: true,
	})
	rec = doRequestAsUser(t, srv, member, http.MethodPost, path, map[string]any{})
	assert.Equal(t, http.StatusNotFound, rec.Code)

	// 4. Both enabled -> method dispatch + authz + opt-in gate active.
	setEvalExperimentOverrides(t, srv, map[string]bool{
		experiments.SystemOne:         true,
		experiments.SystemOneEvaluate: true,
	})

	// 4a. Non-POST -> 405.
	rec = doRequestAsUser(t, srv, member, http.MethodGet, path, nil)
	assert.Equal(t, http.StatusMethodNotAllowed, rec.Code)

	// 4b. Unauthenticated -> 401.
	rec = doRequestNoAuth(t, srv, http.MethodPost, path, map[string]any{})
	assert.Equal(t, http.StatusUnauthorized, rec.Code)

	// 4c. Viewer lacks system_one.evaluate -> 403 forbidden (not evaluation_not_enabled).
	rec = doRequestAsUser(t, srv, viewer, http.MethodPost, path, map[string]any{})
	assert.Equal(t, http.StatusForbidden, rec.Code)
	assert.NotEqual(t, ErrCodeEvaluationNotEnabled, decodeEvalAPIErrorCode(t, rec))

	// 4d. Member with session JWT holds system_one.evaluate -> passes authz, hits opt-in off (403 evaluation_not_enabled).
	rec = doRequestAsUser(t, srv, member, http.MethodPost, path, map[string]any{})
	assert.Equal(t, http.StatusForbidden, rec.Code)
	assert.Equal(t, ErrCodeEvaluationNotEnabled, decodeEvalAPIErrorCode(t, rec))

	// 4e. Scoped UAT: with system_one:evaluate on project/hub boundary -> passes authz (403 evaluation_not_enabled);
	// without scope or wrong project -> 403 permission denial.
	uatWithScope := mintEvalUAT(t, srv, member, projectBoundary(proj.ID), "system_one:evaluate")
	rec = doEvalBearerReq(t, srv, http.MethodPost, path, uatWithScope, map[string]any{})
	assert.Equal(t, http.StatusForbidden, rec.Code)
	assert.Equal(t, ErrCodeEvaluationNotEnabled, decodeEvalAPIErrorCode(t, rec))

	uatHubWithScope := mintEvalUAT(t, srv, member, hubBoundary(), "system_one:evaluate")
	rec = doEvalBearerReq(t, srv, http.MethodPost, path, uatHubWithScope, map[string]any{})
	assert.Equal(t, http.StatusForbidden, rec.Code)
	assert.Equal(t, ErrCodeEvaluationNotEnabled, decodeEvalAPIErrorCode(t, rec))

	uatNoScope := mintEvalUAT(t, srv, member, projectBoundary(proj.ID), "project:read")
	rec = doEvalBearerReq(t, srv, http.MethodPost, path, uatNoScope, map[string]any{})
	assert.Equal(t, http.StatusForbidden, rec.Code)
	assert.NotEqual(t, ErrCodeEvaluationNotEnabled, decodeEvalAPIErrorCode(t, rec))

	uatOtherProj := mintEvalUAT(t, srv, member, projectBoundary(otherProj.ID), "system_one:evaluate")
	rec = doEvalBearerReq(t, srv, http.MethodPost, path, uatOtherProj, map[string]any{})
	assert.Equal(t, http.StatusForbidden, rec.Code)
	assert.NotEqual(t, ErrCodeEvaluationNotEnabled, decodeEvalAPIErrorCode(t, rec))

	// 4f. Agent JWTs:
	// - baseline & full in same project carry ScopeSystemOneEvaluate -> pass authz, hit evaluation_not_enabled
	// - readonly in same project lacks ScopeSystemOneEvaluate -> 403 permission denial
	// - baseline in other project -> 404 (project isolation)
	for _, tc := range []struct {
		name     string
		projID   string
		role     AgentRole
		wantCode int
		wantErr  string
	}{
		{name: "same_project_baseline", projID: proj.ID, role: AgentRoleBaseline, wantCode: http.StatusForbidden, wantErr: ErrCodeEvaluationNotEnabled},
		{name: "same_project_full", projID: proj.ID, role: AgentRoleFull, wantCode: http.StatusForbidden, wantErr: ErrCodeEvaluationNotEnabled},
		{name: "same_project_readonly", projID: proj.ID, role: AgentRoleReadOnly, wantCode: http.StatusForbidden},
		{name: "other_project_baseline", projID: otherProj.ID, role: AgentRoleBaseline, wantCode: http.StatusNotFound},
	} {
		t.Run(tc.name, func(t *testing.T) {
			agentID := api.NewUUID()
			seedExecutionAgent(t, s, agentID, tc.projID, []string{member.ID}, []string{member.ID})
			agentIdent := &agentIdentityWrapper{AgentTokenClaims: &AgentTokenClaims{
				ProjectID: tc.projID,
				Scopes:    ScopesForRole(tc.role),
				Ancestry:  []string{member.ID},
			}}
			agentIdent.Subject = agentID
			rec := doEvalIdentityReq(t, srv, agentIdent, CredentialContext{
				Kind: CredentialKindAgentJWT,
				ID:   "ajwt-" + tc.name,
			}, http.MethodPost, path, map[string]any{})
			assert.Equal(t, tc.wantCode, rec.Code)
			if tc.wantErr != "" {
				assert.Equal(t, tc.wantErr, decodeEvalAPIErrorCode(t, rec))
			} else if tc.wantCode == http.StatusForbidden {
				assert.NotEqual(t, ErrCodeEvaluationNotEnabled, decodeEvalAPIErrorCode(t, rec))
			}
		})
	}
}

// TestProjectSystemOneEvaluate_RefusalMatrixZeroIO verifies every refusal class
// in design §§4.3, 4.4, 4.6, 4.9, 12 makes 0 provider calls and 0 secret reads.
func TestProjectSystemOneEvaluate_RefusalMatrixZeroIO(t *testing.T) {
	h := newEvalTestHarness(t, nil)
	ctx := context.Background()

	h.seedHubInstance(t, "inst-hub", nil)
	h.seedHubInstance(t, "inst-not-subset", nil)
	h.seedHubInstance(t, "inst-removed-allowlist", nil)
	h.seedHubInstance(t, "inst-proj-secret", map[string]string{
		"secret_scope": "project",
		"secret_name":  "proj_api_key",
	})

	h.configureProjectEval(t, h.project, SystemOneEvaluationModeUsersAndAgents,
		[]string{"inst-hub", "inst-not-subset", "inst-proj-secret"},
		[]string{"inst-hub", "inst-removed-allowlist", "inst-proj-secret"},
		"inst-hub",
	)

	path := "/api/v1/projects/" + h.project.ID + "/system-one/evaluations"
	sampleText := "synthetic test input"
	validReq := func(inst string) SystemOneEvaluateRequest {
		return SystemOneEvaluateRequest{
			V:        1,
			Rule:     binaryEvalRule(inst),
			Input:    &SystemOneEvaluateInput{Text: &sampleText},
			Instance: inst,
		}
	}

	assertZeroIO := func(t *testing.T) {
		t.Helper()
		assert.Zero(t, h.providerCalls.Load(), "refusal must make 0 provider calls")
		assert.Zero(t, h.secrets.reads.Load(), "refusal must make 0 secret reads")
	}

	t.Run("experiment_off", func(t *testing.T) {
		setEvalExperimentOverrides(t, h.srv, map[string]bool{experiments.SystemOneEvaluate: false})
		t.Cleanup(func() {
			setEvalExperimentOverrides(t, h.srv, map[string]bool{experiments.SystemOneEvaluate: true})
		})
		rec := doRequestAsUser(t, h.srv, h.member, http.MethodPost, path, validReq("inst-hub"))
		assert.Equal(t, http.StatusNotFound, rec.Code)
		assertZeroIO(t)
	})

	t.Run("no_permission", func(t *testing.T) {
		rec := doRequestAsUser(t, h.srv, h.viewer, http.MethodPost, path, validReq("inst-hub"))
		assert.Equal(t, http.StatusForbidden, rec.Code)
		assertZeroIO(t)
	})

	t.Run("agent_other_project", func(t *testing.T) {
		agentIdent, cc := h.seedAgentIdent(t, h.otherProject.ID, AgentRoleBaseline)
		rec := doEvalIdentityReq(t, h.srv, agentIdent, cc, http.MethodPost, path, validReq("inst-hub"))
		assert.Equal(t, http.StatusNotFound, rec.Code)
		assertZeroIO(t)
	})

	t.Run("delegated_agent_credential_refused", func(t *testing.T) {
		delegatedIdent := NewDelegatedAgentIdentity(
			&store.AgentDelegatedCredential{
				ID:                   "adt-cred-" + api.NewUUID()[:8],
				CeilingPermissionIDs: []string{"system_one.evaluate"},
			},
			&store.AgentDelegationGrant{
				ID:                "adt-grant-" + api.NewUUID()[:8],
				AgentID:           api.NewUUID(),
				AgentProjectID:    h.project.ID,
				IssuerUserID:      h.member.ID,
				BoundaryKind:      string(BoundaryKindProject),
				BoundaryProjectID: h.project.ID,
			},
		)
		rec := doEvalIdentityReq(t, h.srv, delegatedIdent, credentialContextForIdentity(delegatedIdent), http.MethodPost, path, validReq("inst-hub"))
		assert.Equal(t, http.StatusForbidden, rec.Code, rec.Body.String())
		assert.Equal(t, agentDelegationCodeCredentialNotAdmitted, decodeEvalAPIErrorCode(t, rec))
		assertZeroIO(t)
	})

	t.Run("opt_in_off", func(t *testing.T) {
		h.configureProjectEval(t, h.project, SystemOneEvaluationModeOff,
			[]string{"inst-hub"}, []string{"inst-hub"}, "inst-hub")
		t.Cleanup(func() {
			h.configureProjectEval(t, h.project, SystemOneEvaluationModeUsersAndAgents,
				[]string{"inst-hub", "inst-not-subset", "inst-proj-secret"},
				[]string{"inst-hub", "inst-removed-allowlist", "inst-proj-secret"},
				"inst-hub")
		})
		rec := doRequestAsUser(t, h.srv, h.member, http.MethodPost, path, validReq("inst-hub"))
		assert.Equal(t, http.StatusForbidden, rec.Code)
		code, msg := decodeEvalAPIError(t, rec)
		assert.Equal(t, ErrCodeEvaluationNotEnabled, code)
		assert.Equal(t,
			"standalone System One evaluation is not enabled for user callers in this project (project setting systemOneEvaluation is off)",
			msg)
		assertZeroIO(t)
	})

	t.Run("users_mode_with_agent_caller", func(t *testing.T) {
		h.configureProjectEval(t, h.project, SystemOneEvaluationModeUsers,
			[]string{"inst-hub"}, []string{"inst-hub"}, "inst-hub")
		t.Cleanup(func() {
			h.configureProjectEval(t, h.project, SystemOneEvaluationModeUsersAndAgents,
				[]string{"inst-hub", "inst-not-subset", "inst-proj-secret"},
				[]string{"inst-hub", "inst-removed-allowlist", "inst-proj-secret"},
				"inst-hub")
		})
		agentIdent, cc := h.seedAgentIdent(t, h.project.ID, AgentRoleBaseline)
		rec := doEvalIdentityReq(t, h.srv, agentIdent, cc, http.MethodPost, path, validReq("inst-hub"))
		assert.Equal(t, http.StatusForbidden, rec.Code)
		code, msg := decodeEvalAPIError(t, rec)
		assert.Equal(t, ErrCodeEvaluationNotEnabled, code)
		assert.Equal(t,
			"standalone System One evaluation is not enabled for agent callers in this project (project setting systemOneEvaluation is users)",
			msg)
		assertZeroIO(t)
	})

	t.Run("instance_not_in_subset", func(t *testing.T) {
		rec := doRequestAsUser(t, h.srv, h.member, http.MethodPost, path, validReq("inst-not-subset"))
		assert.Equal(t, http.StatusBadRequest, rec.Code)
		assert.Equal(t, ErrCodeInstanceNotEnabledForEvaluation, decodeEvalAPIErrorCode(t, rec))
		assertZeroIO(t)
	})

	t.Run("instance_removed_from_allowlist", func(t *testing.T) {
		rec := doRequestAsUser(t, h.srv, h.member, http.MethodPost, path, validReq("inst-removed-allowlist"))
		assert.Equal(t, http.StatusBadRequest, rec.Code)
		assert.Equal(t, ErrCodeInstanceNotEnabledForEvaluation, decodeEvalAPIErrorCode(t, rec))
		assertZeroIO(t)
	})

	t.Run("project_scoped_credential_instance_handler_refusal", func(t *testing.T) {
		rec := doRequestAsUser(t, h.srv, h.member, http.MethodPost, path, validReq("inst-proj-secret"))
		assert.Equal(t, http.StatusBadRequest, rec.Code)
		assert.Equal(t, ErrCodeInstanceNotEnabledForEvaluation, decodeEvalAPIErrorCode(t, rec))
		assertZeroIO(t)
	})

	t.Run("no_resolvable_instance", func(t *testing.T) {
		h.configureProjectEval(t, h.project, SystemOneEvaluationModeUsersAndAgents,
			[]string{"inst-hub"}, []string{"inst-hub"}, "")
		t.Cleanup(func() {
			h.configureProjectEval(t, h.project, SystemOneEvaluationModeUsersAndAgents,
				[]string{"inst-hub", "inst-not-subset", "inst-proj-secret"},
				[]string{"inst-hub", "inst-removed-allowlist", "inst-proj-secret"},
				"inst-hub")
		})
		rec := doRequestAsUser(t, h.srv, h.member, http.MethodPost, path, validReq(""))
		assert.Equal(t, http.StatusBadRequest, rec.Code)
		assert.Equal(t, ErrCodeInstanceRequired, decodeEvalAPIErrorCode(t, rec))
		assertZeroIO(t)
	})

	t.Run("default_outside_subset", func(t *testing.T) {
		h.configureProjectEval(t, h.project, SystemOneEvaluationModeUsersAndAgents,
			[]string{"inst-hub"}, []string{"inst-hub"}, "inst-removed-allowlist")
		t.Cleanup(func() {
			h.configureProjectEval(t, h.project, SystemOneEvaluationModeUsersAndAgents,
				[]string{"inst-hub", "inst-not-subset", "inst-proj-secret"},
				[]string{"inst-hub", "inst-removed-allowlist", "inst-proj-secret"},
				"inst-hub")
		})
		rec := doRequestAsUser(t, h.srv, h.member, http.MethodPost, path, validReq(""))
		assert.Equal(t, http.StatusBadRequest, rec.Code)
		assert.Equal(t, ErrCodeInstanceNotEnabledForEvaluation, decodeEvalAPIErrorCode(t, rec))
		assertZeroIO(t)
	})

	t.Run("invalid_spec_and_pool_binding", func(t *testing.T) {
		badReq := SystemOneEvaluateRequest{
			V:        1,
			Rule:     json.RawMessage(`{"dialect":"system_one","inputs":["input.text"],"spec":{"version":1,"questions":[]}}`),
			Input:    &SystemOneEvaluateInput{Text: &sampleText},
			Instance: "inst-hub",
		}
		rec := doRequestAsUser(t, h.srv, h.member, http.MethodPost, path, badReq)
		assert.Equal(t, http.StatusBadRequest, rec.Code)
		assert.Equal(t, ErrCodeInvalidRule, decodeEvalAPIErrorCode(t, rec))
		assertZeroIO(t)

		poolReq := SystemOneEvaluateRequest{
			V: 1,
			Rule: json.RawMessage(`{
				"dialect":"system_one",
				"inputs":["input.text"],
				"spec":{"version":1,"binding":{"pool":"any-pool"},"questions":[{"id":"q1","type":"binary","instructions":"ok?"}]}
			}`),
			Input: &SystemOneEvaluateInput{Text: &sampleText},
		}
		rec = doRequestAsUser(t, h.srv, h.member, http.MethodPost, path, poolReq)
		assert.Equal(t, http.StatusBadRequest, rec.Code)
		assert.Equal(t, ErrCodeInvalidRule, decodeEvalAPIErrorCode(t, rec))
		assertZeroIO(t)
	})

	t.Run("unsupported_dialect", func(t *testing.T) {
		celReq := SystemOneEvaluateRequest{
			V:        1,
			Rule:     json.RawMessage(`{"dialect":"cel","spec":{"version":1,"questions":[{"id":"q1","type":"binary","instructions":"ok?"}]}}`),
			Input:    &SystemOneEvaluateInput{Text: &sampleText},
			Instance: "inst-hub",
		}
		rec := doRequestAsUser(t, h.srv, h.member, http.MethodPost, path, celReq)
		assert.Equal(t, http.StatusBadRequest, rec.Code)
		assert.Equal(t, ErrCodeUnsupportedDialect, decodeEvalAPIErrorCode(t, rec))
		assertZeroIO(t)
	})

	t.Run("oversize_input_and_body", func(t *testing.T) {
		overText := strings.Repeat("a", spec.EvaluateFieldMaxBytes+1)
		rec := doRequestAsUser(t, h.srv, h.member, http.MethodPost, path, SystemOneEvaluateRequest{
			V:        1,
			Rule:     binaryEvalRule("inst-hub"),
			Input:    &SystemOneEvaluateInput{Text: &overText},
			Instance: "inst-hub",
		})
		assert.Equal(t, http.StatusBadRequest, rec.Code)
		assert.Equal(t, ErrCodeInputTooLarge, decodeEvalAPIErrorCode(t, rec))
		assertZeroIO(t)

		overBody := `{"v":1,"pad":"` + strings.Repeat("x", MaxSystemOneEvaluateBodyBytes+10) + `"}`
		userIdent := NewAuthenticatedUser(h.member.ID, h.member.Email, h.member.DisplayName, h.member.Role, string(ClientTypeAPI))
		rec = doEvalIdentityReq(t, h.srv, userIdent, CredentialContext{Kind: CredentialKindInteractive, ID: "sess-over"}, http.MethodPost, path, overBody)
		assert.Equal(t, http.StatusBadRequest, rec.Code)
		assert.Equal(t, ErrCodeInputTooLarge, decodeEvalAPIErrorCode(t, rec))
		assertZeroIO(t)
	})

	t.Run("unknown_field", func(t *testing.T) {
		raw := `{"v":1,"rule":` + string(binaryEvalRule("inst-hub")) + `,"bogus_field":true}`
		userIdent := NewAuthenticatedUser(h.member.ID, h.member.Email, h.member.DisplayName, h.member.Role, string(ClientTypeAPI))
		rec := doEvalIdentityReq(t, h.srv, userIdent, CredentialContext{Kind: CredentialKindInteractive, ID: "sess-unk"}, http.MethodPost, path, raw)
		assert.Equal(t, http.StatusBadRequest, rec.Code)
		assert.Equal(t, ErrCodeValidationError, decodeEvalAPIErrorCode(t, rec))
		assertZeroIO(t)
	})

	t.Run("unsupported_version", func(t *testing.T) {
		for _, badV := range []int{0, 2} {
			req := validReq("inst-hub")
			req.V = badV
			rec := doRequestAsUser(t, h.srv, h.member, http.MethodPost, path, req)
			assert.Equal(t, http.StatusBadRequest, rec.Code)
			assert.Equal(t, ErrCodeUnsupportedVersion, decodeEvalAPIErrorCode(t, rec))
			assertZeroIO(t)
		}
	})

	t.Run("case_variant_binding_smuggling", func(t *testing.T) {
		smuggleRules := []struct {
			name string
			rule json.RawMessage
		}{
			{
				name: "binding_level_case_variants",
				rule: json.RawMessage(`{
					"dialect": "system_one",
					"inputs": ["input.text"],
					"spec": {
						"version": 1,
						"binding": {"Instance": "inst-not-subset", "INSTANCE": "inst-hub"},
						"questions": [{"id": "is_urgent", "type": "binary", "instructions": "Is this urgent?"}],
						"output": {"question": "is_urgent"}
					}
				}`),
			},
			{
				name: "spec_level_binding_case_variants",
				rule: json.RawMessage(`{
					"dialect": "system_one",
					"inputs": ["input.text"],
					"spec": {
						"version": 1,
						"Binding": {"instance": "inst-not-subset"},
						"BINDING": {"instance": "inst-hub"},
						"questions": [{"id": "is_urgent", "type": "binary", "instructions": "Is this urgent?"}],
						"output": {"question": "is_urgent"}
					}
				}`),
			},
			{
				name: "non_canonical_single_instance_key",
				rule: json.RawMessage(`{
					"dialect": "system_one",
					"inputs": ["input.text"],
					"spec": {
						"version": 1,
						"binding": {"Instance": "inst-hub"},
						"questions": [{"id": "is_urgent", "type": "binary", "instructions": "Is this urgent?"}],
						"output": {"question": "is_urgent"}
					}
				}`),
			},
			{
				name: "non_canonical_single_binding_key",
				rule: json.RawMessage(`{
					"dialect": "system_one",
					"inputs": ["input.text"],
					"spec": {
						"version": 1,
						"Binding": {"instance": "inst-hub"},
						"questions": [{"id": "is_urgent", "type": "binary", "instructions": "Is this urgent?"}],
						"output": {"question": "is_urgent"}
					}
				}`),
			},
			{
				name: "long_s_binding_instance_key",
				rule: json.RawMessage(`{
					"dialect": "system_one",
					"inputs": ["input.text"],
					"spec": {
						"version": 1,
						"binding": {"in\u017ftance": "inst-not-subset", "instance": "inst-hub"},
						"questions": [{"id": "is_urgent", "type": "binary", "instructions": "Is this urgent?"}],
						"output": {"question": "is_urgent"}
					}
				}`),
			},
			{
				name: "long_s_envelope_spec_key",
				rule: json.RawMessage(`{
					"dialect": "system_one",
					"inputs": ["input.text"],
					"\u017fpec": {
						"version": 1,
						"binding": {"instance": "inst-not-subset"},
						"questions": [{"id": "is_urgent", "type": "binary", "instructions": "Is this urgent?"}],
						"output": {"question": "is_urgent"}
					}
				}`),
			},
		}

		for _, tc := range smuggleRules {
			t.Run(tc.name, func(t *testing.T) {
				for i := 0; i < 50; i++ {
					rec := doRequestAsUser(t, h.srv, h.member, http.MethodPost, path, SystemOneEvaluateRequest{
						V:     1,
						Rule:  tc.rule,
						Input: &SystemOneEvaluateInput{Text: &sampleText},
					})
					require.Equal(t, http.StatusBadRequest, rec.Code, "iter=%d body=%s", i, rec.Body.String())
					require.Equal(t, ErrCodeInvalidRule, decodeEvalAPIErrorCode(t, rec), "iter=%d", i)
					assertZeroIO(t)
				}
			})
		}
	})

	t.Run("rate_limited_per_caller", func(t *testing.T) {
		now := time.Now()
		orig := h.srv.systemOneEvalCallerLimiter
		h.srv.systemOneEvalCallerLimiter = newKeysRateLimiterWithClock(systemOneEvalCallerRatePerSecond, 1, func() time.Time { return now })
		t.Cleanup(func() { h.srv.systemOneEvalCallerLimiter = orig })

		// Pre-exhaust the caller bucket directly so the HTTP refusal itself makes 0 I/O.
		key := "user:" + h.member.ID + ":" + h.project.ID
		allowed, _ := h.srv.systemOneEvalCallerLimiter.Allow(key)
		require.True(t, allowed)

		rec := doRequestAsUser(t, h.srv, h.member, http.MethodPost, path, validReq("inst-hub"))
		assert.Equal(t, http.StatusTooManyRequests, rec.Code)
		assert.Equal(t, ErrCodeRateLimited, decodeEvalAPIErrorCode(t, rec))
		assert.NotEmpty(t, rec.Header().Get("Retry-After"))
		assertZeroIO(t)
	})

	t.Run("rate_limited_per_project", func(t *testing.T) {
		now := time.Now()
		orig := h.srv.systemOneEvalProjectLimiter
		h.srv.systemOneEvalProjectLimiter = newKeysRateLimiterWithClock(systemOneEvalProjectRatePerSecond, 1, func() time.Time { return now })
		t.Cleanup(func() { h.srv.systemOneEvalProjectLimiter = orig })

		allowed, _ := h.srv.systemOneEvalProjectLimiter.Allow(h.project.ID)
		require.True(t, allowed)

		rec := doRequestAsUser(t, h.srv, h.member, http.MethodPost, path, validReq("inst-hub"))
		assert.Equal(t, http.StatusTooManyRequests, rec.Code)
		assert.Equal(t, ErrCodeRateLimited, decodeEvalAPIErrorCode(t, rec))
		assert.NotEmpty(t, rec.Header().Get("Retry-After"))
		assertZeroIO(t)
	})

	t.Run("concurrency_exceeded", func(t *testing.T) {
		origWait := h.srv.config.SystemOneAdmissionWait
		h.srv.config.SystemOneAdmissionWait = 20 * time.Millisecond
		t.Cleanup(func() { h.srv.config.SystemOneAdmissionWait = origWait })

		release, acquired, _ := h.srv.systemOneEvalConcurrency.acquire(ctx, h.project.ID, time.Second)
		require.True(t, acquired)
		defer release()

		rec := doRequestAsUser(t, h.srv, h.member, http.MethodPost, path, validReq("inst-hub"))
		assert.Equal(t, http.StatusTooManyRequests, rec.Code)
		assert.Equal(t, ErrCodeRateLimited, decodeEvalAPIErrorCode(t, rec))
		assert.NotEmpty(t, rec.Header().Get("Retry-After"))
		assertZeroIO(t)
	})
}

// TestProjectSystemOneEvaluate_TOCTOUProjectScopedRuntimeGuard proves design
// §4.6 enforcement (3): if an instance is switched to project-scoped
// credentials between the handler check and the runtime's own instance read,
// WithHubScopedCredentialsOnly fails closed with no_eligible_instance, 0 secret
// reads, and 0 provider calls.
func TestProjectSystemOneEvaluate_TOCTOUProjectScopedRuntimeGuard(t *testing.T) {
	var calls atomic.Int32
	srv, s, _, fault := testServerWithStoreFault(t, func(inner store.Store, f *storeFaultSwitch) *hubstorefakes.HookStore {
		return &hubstorefakes.HookStore{
			Store: inner,
			Fault: f,
			OnGetSystemOneInstanceByName: func(ctx context.Context, name string) (*store.SystemOneInstance, error) {
				inst, err := inner.GetSystemOneInstanceByName(ctx, name)
				if err != nil || inst == nil || name != "inst-toctou" {
					return inst, err
				}
				if calls.Add(1) >= 4 { // 1: EffectiveConfig, 2: handler live check, 3: Compile/ValidateCompiled, 4: Runtime.Evaluate
					cp := *inst
					cp.Options = map[string]string{
						"secret_scope": "project",
						"secret_name":  "switched_proj_secret",
					}
					return &cp, nil
				}
				return inst, nil
			},
		}
	})
	h := attachEvalTestHarness(t, srv, s, nil)
	h.seedHubInstance(t, "inst-toctou", nil)
	h.configureProjectEval(t, h.project, SystemOneEvaluationModeUsersAndAgents,
		[]string{"inst-toctou"}, []string{"inst-toctou"}, "inst-toctou")

	fault.Arm()

	text := "synthetic toctou check"
	path := "/api/v1/projects/" + h.project.ID + "/system-one/evaluations"
	rec := doRequestAsUser(t, h.srv, h.member, http.MethodPost, path, SystemOneEvaluateRequest{
		V:        1,
		Rule:     binaryEvalRule("inst-toctou"),
		Input:    &SystemOneEvaluateInput{Text: &text},
		Instance: "inst-toctou",
	})

	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	var resp SystemOneEvaluateResponse
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &resp))
	assert.Equal(t, SystemOneEvaluateVersion, resp.V)
	assert.Equal(t, string(systemone.ClassFailed), resp.Class)
	assert.Equal(t, string(systemoneprovider.FailNoEligibleInstance), resp.Reason)
	assert.Nil(t, resp.Outcome)
	assert.GreaterOrEqual(t, calls.Load(), int32(4), "expected runtime to reach its own instance read")
	assert.Zero(t, h.secrets.reads.Load(), "runtime guard must trip BEFORE secret reads")
	assert.Zero(t, h.providerCalls.Load(), "runtime guard must trip BEFORE provider calls")
}

// TestProjectSystemOneEvaluate_InstanceResolutionOrderAndInlineChoice verifies
// request > spec > project default precedence (design §4.3) and an HTTP-level
// inline-options choice question (design §4.2 D6).
func TestProjectSystemOneEvaluate_InstanceResolutionOrderAndInlineChoice(t *testing.T) {
	h := newEvalTestHarness(t, nil)
	h.seedHubInstance(t, "inst-default", nil)
	h.seedHubInstance(t, "inst-spec", nil)
	h.seedHubInstance(t, "inst-req", nil)
	h.configureProjectEval(t, h.project, SystemOneEvaluationModeUsersAndAgents,
		[]string{"inst-default", "inst-spec", "inst-req"},
		[]string{"inst-default", "inst-spec", "inst-req"},
		"inst-default",
	)

	path := "/api/v1/projects/" + h.project.ID + "/system-one/evaluations"
	text := "synthetic precedence check"

	// 1. Default only (request="" and spec.binding.instance="").
	rec := doRequestAsUser(t, h.srv, h.member, http.MethodPost, path, SystemOneEvaluateRequest{
		V:     1,
		Rule:  binaryEvalRule(""),
		Input: &SystemOneEvaluateInput{Text: &text},
	})
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	var resp1 SystemOneEvaluateResponse
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &resp1))
	assert.Equal(t, string(systemone.ClassSuccess), resp1.Class)
	assert.Equal(t, "inst-default", resp1.Instance.Name)
	require.NotNil(t, resp1.Outcome)
	assert.Equal(t, string(spec.KindJudgmentBool), resp1.Outcome.Kind)
	require.NotNil(t, resp1.Outcome.Bool)
	assert.True(t, *resp1.Outcome.Bool)

	// 2. Spec beats default.
	rec = doRequestAsUser(t, h.srv, h.member, http.MethodPost, path, SystemOneEvaluateRequest{
		V:     1,
		Rule:  binaryEvalRule("inst-spec"),
		Input: &SystemOneEvaluateInput{Text: &text},
	})
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	var resp2 SystemOneEvaluateResponse
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &resp2))
	assert.Equal(t, string(systemone.ClassSuccess), resp2.Class)
	assert.Equal(t, "inst-spec", resp2.Instance.Name)

	// 3. Request beats spec and default.
	rec = doRequestAsUser(t, h.srv, h.member, http.MethodPost, path, SystemOneEvaluateRequest{
		V:        1,
		Rule:     binaryEvalRule("inst-spec"),
		Instance: "inst-req",
		Input:    &SystemOneEvaluateInput{Text: &text},
	})
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	var resp3 SystemOneEvaluateResponse
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &resp3))
	assert.Equal(t, string(systemone.ClassSuccess), resp3.Class)
	assert.Equal(t, "inst-req", resp3.Instance.Name)

	// 4. Inline-options choice question + input.json over HTTP.
	choiceRule := json.RawMessage(`{
		"dialect": "system_one",
		"inputs": ["input.text", "input.json"],
		"spec": {
			"version": 1,
			"questions": [
				{
					"id": "category",
					"type": "choice",
					"instructions": "Classify the synthetic ticket.",
					"options": [
						{"id": "auth", "description": "Auth"},
						{"id": "billing", "description": "Billing"},
						{"id": "other", "description": "Other"}
					]
				}
			],
			"output": {"question": "category"}
		}
	}`)
	rec = doRequestAsUser(t, h.srv, h.member, http.MethodPost, path, SystemOneEvaluateRequest{
		V:    1,
		Rule: choiceRule,
		Input: &SystemOneEvaluateInput{
			Text: &text,
			JSON: json.RawMessage(`{"service":"login","priority":1}`),
		},
	})
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	var resp4 SystemOneEvaluateResponse
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &resp4))
	assert.Equal(t, string(systemone.ClassSuccess), resp4.Class)
	require.NotNil(t, resp4.Outcome)
	assert.Equal(t, string(spec.KindJudgmentChoice), resp4.Outcome.Kind)
	assert.Equal(t, "auth", resp4.Outcome.String)
	require.Contains(t, resp4.Answers, "category")
	require.NotNil(t, resp4.Answers["category"].Choice)
	assert.Equal(t, "auth", *resp4.Answers["category"].Choice)
}

// TestProjectSystemOneEvaluate_TwoProjectIsolation proves an agent in project A
// cannot evaluate in project B by URL, request body instance, or spec binding.
func TestProjectSystemOneEvaluate_TwoProjectIsolation(t *testing.T) {
	h := newEvalTestHarness(t, nil)
	h.seedHubInstance(t, "inst-proj-a", nil)
	h.seedHubInstance(t, "inst-proj-b", nil)
	h.configureProjectEval(t, h.project, SystemOneEvaluationModeUsersAndAgents,
		[]string{"inst-proj-a"}, []string{"inst-proj-a"}, "inst-proj-a")
	h.configureProjectEval(t, h.otherProject, SystemOneEvaluationModeUsersAndAgents,
		[]string{"inst-proj-b"}, []string{"inst-proj-b"}, "inst-proj-b")

	agentA, ccA := h.seedAgentIdent(t, h.project.ID, AgentRoleBaseline)
	text := "synthetic isolation check"
	pathA := "/api/v1/projects/" + h.project.ID + "/system-one/evaluations"
	pathB := "/api/v1/projects/" + h.otherProject.ID + "/system-one/evaluations"

	// 1. Agent A -> Project B URL -> 404, 0 calls, 0 secret reads.
	rec := doEvalIdentityReq(t, h.srv, agentA, ccA, http.MethodPost, pathB, SystemOneEvaluateRequest{
		V:        1,
		Rule:     binaryEvalRule("inst-proj-b"),
		Instance: "inst-proj-b",
		Input:    &SystemOneEvaluateInput{Text: &text},
	})
	assert.Equal(t, http.StatusNotFound, rec.Code)
	assert.Zero(t, h.providerCalls.Load())
	assert.Zero(t, h.secrets.reads.Load())

	// 2. Agent A -> Project A URL with Project B's instance in request body -> 400, 0 calls, 0 secret reads.
	rec = doEvalIdentityReq(t, h.srv, agentA, ccA, http.MethodPost, pathA, SystemOneEvaluateRequest{
		V:        1,
		Rule:     binaryEvalRule(""),
		Instance: "inst-proj-b",
		Input:    &SystemOneEvaluateInput{Text: &text},
	})
	assert.Equal(t, http.StatusBadRequest, rec.Code)
	assert.Equal(t, ErrCodeInstanceNotEnabledForEvaluation, decodeEvalAPIErrorCode(t, rec))
	assert.Zero(t, h.providerCalls.Load())
	assert.Zero(t, h.secrets.reads.Load())

	// 3. Agent A -> Project A URL with Project B's instance in spec.binding.instance -> 400, 0 calls, 0 secret reads.
	rec = doEvalIdentityReq(t, h.srv, agentA, ccA, http.MethodPost, pathA, SystemOneEvaluateRequest{
		V:     1,
		Rule:  binaryEvalRule("inst-proj-b"),
		Input: &SystemOneEvaluateInput{Text: &text},
	})
	assert.Equal(t, http.StatusBadRequest, rec.Code)
	assert.Equal(t, ErrCodeInstanceNotEnabledForEvaluation, decodeEvalAPIErrorCode(t, rec))
	assert.Zero(t, h.providerCalls.Load())
	assert.Zero(t, h.secrets.reads.Load())

	// 4. Agent A -> Project A URL with Project A's instance -> 200 success.
	rec = doEvalIdentityReq(t, h.srv, agentA, ccA, http.MethodPost, pathA, SystemOneEvaluateRequest{
		V:     1,
		Rule:  binaryEvalRule("inst-proj-a"),
		Input: &SystemOneEvaluateInput{Text: &text},
	})
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	assert.Equal(t, int64(1), h.providerCalls.Load())
	assert.Greater(t, h.secrets.reads.Load(), int64(0),
		"positive control: successful evaluation must exercise the counting secret backend so zero-read refusal assertions cannot be vacuous")
}

// TestProjectSystemOneEvaluate_ResponseExcludesAuthAndSecrets proves the
// agent-visible HTTP response never exposes auth provenance, provider_request_id,
// endpoint, location, or secret names/values (design §§4.4, 6, 12).
func TestProjectSystemOneEvaluate_ResponseExcludesAuthAndSecrets(t *testing.T) {
	h := newEvalTestHarness(t, nil)

	inst := h.seedHubInstance(t, "inst-secret-check", nil)
	h.configureProjectEval(t, h.project, SystemOneEvaluationModeUsersAndAgents,
		[]string{"inst-secret-check"}, []string{"inst-secret-check"}, "inst-secret-check")

	path := "/api/v1/projects/" + h.project.ID + "/system-one/evaluations"
	text := "synthetic schema exclusion check"
	rec := doRequestAsUser(t, h.srv, h.member, http.MethodPost, path, SystemOneEvaluateRequest{
		V:     1,
		Rule:  binaryEvalRule("inst-secret-check"),
		Input: &SystemOneEvaluateInput{Text: &text},
	})
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())

	rawBody := rec.Body.String()
	for _, forbidden := range []string{
		`"auth"`,
		`"provider_request_id"`,
		`"endpoint"`,
		`"location"`,
		`"secret_ref"`,
		`"service_account_email"`,
		`"quota_project"`,
		"req_synthetic_provider_9999",
		inst.Auth.SecretName,
		"sk-synthetic-inst-secret-check",
		h.tlsSrv.URL,
	} {
		assert.NotContains(t, rawBody, forbidden, "response must not expose %q", forbidden)
	}

	var topKeys map[string]json.RawMessage
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &topKeys))
	assert.Contains(t, topKeys, "v")
	assert.Contains(t, topKeys, "eval_id")
	assert.Contains(t, topKeys, "class")
	assert.Contains(t, topKeys, "outcome")
	assert.Contains(t, topKeys, "answers")
	assert.Contains(t, topKeys, "usage")
	assert.Contains(t, topKeys, "timing")
	assert.Contains(t, topKeys, "instance")
	assert.Contains(t, topKeys, "input")
	assert.NotContains(t, topKeys, "auth")
}

// TestProjectSystemOneEvaluate_GateCapacityUnaffected proves a saturating
// standalone caller holds at most 1 of the 4 per-project in-flight runtime
// slots per replica, leaving >= 3 slots available simultaneously for the
// message-policy gate (design §§4.9, 12).
func TestProjectSystemOneEvaluate_GateCapacityUnaffected(t *testing.T) {
	standaloneStarted := make(chan struct{})
	releaseStandalone := make(chan struct{})
	allThreeGateInFlight := make(chan struct{})
	releaseGate := make(chan struct{})

	var (
		releaseStandaloneOnce sync.Once
		releaseGateOnce       sync.Once
		allThreeGateOnce      sync.Once
		blockFirst            atomic.Bool
		gateInFlight          atomic.Int32
	)
	blockFirst.Store(true)

	closeReleaseStandalone := func() { releaseStandaloneOnce.Do(func() { close(releaseStandalone) }) }
	closeReleaseGate := func() { releaseGateOnce.Do(func() { close(releaseGate) }) }
	// Unblock any in-flight fake TLS handler goroutines before t.Cleanup runs httptest.Server.Close.
	defer closeReleaseStandalone()
	defer closeReleaseGate()

	h := newEvalTestHarness(t, func(w http.ResponseWriter, r *http.Request) {
		if blockFirst.CompareAndSwap(true, false) {
			close(standaloneStarted)
			select {
			case <-releaseStandalone:
			case <-r.Context().Done():
				return
			}
		} else {
			if gateInFlight.Add(1) == 3 {
				allThreeGateOnce.Do(func() { close(allThreeGateInFlight) })
			}
			select {
			case <-releaseGate:
			case <-r.Context().Done():
				return
			}
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{
		  "model": "jev-1.14.0",
		  "answers": {"is_urgent": {"type": "noul", "noul": 0.9}},
		  "usage": {"input_tokens": 10, "output_tokens": 2}
		}`))
	})
	h.srv.config.SystemOneAdmissionWait = 30 * time.Millisecond
	h.seedHubInstance(t, "inst-cap", nil)
	h.configureProjectEval(t, h.project, SystemOneEvaluationModeUsersAndAgents,
		[]string{"inst-cap"}, []string{"inst-cap"}, "inst-cap")

	path := "/api/v1/projects/" + h.project.ID + "/system-one/evaluations"
	text := "synthetic capacity test"

	// 1. Start a blocking standalone request occupying the 1 standalone slot.
	doneStandalone := make(chan *httptest.ResponseRecorder, 1)
	go func() {
		doneStandalone <- doRequestAsUser(t, h.srv, h.member, http.MethodPost, path, SystemOneEvaluateRequest{
			V:     1,
			Rule:  binaryEvalRule("inst-cap"),
			Input: &SystemOneEvaluateInput{Text: &text},
		})
	}()
	select {
	case <-standaloneStarted:
	case <-time.After(2 * time.Second):
		t.Fatal("standalone evaluation did not reach provider within 2s")
	}

	// 2. A second standalone caller in the same project gets 429 rate_limited.
	secondStandalone := doRequestAsUser(t, h.srv, h.member, http.MethodPost, path, SystemOneEvaluateRequest{
		V:     1,
		Rule:  binaryEvalRule("inst-cap"),
		Input: &SystemOneEvaluateInput{Text: &text},
	})
	assert.Equal(t, http.StatusTooManyRequests, secondStandalone.Code)
	assert.Equal(t, ErrCodeRateLimited, decodeEvalAPIErrorCode(t, secondStandalone))

	// 3. Simultaneously run 3 message-policy gate evaluations on the shared
	// SystemOneRuntime for the SAME project while the standalone caller is
	// still holding its slot. All 3 must enter the fake provider at the SAME
	// time before any is released (proving >= 3 of 4 slots are concurrently available).
	compiled, err := spec.Compile(binaryEvalRule("inst-cap"), spec.CompileOptions{
		Kind:        spec.KindJudgmentBool,
		Environment: func() *spec.ContentEnvironment { e := spec.EvaluateContentEnv(); return &e }(),
	})
	require.NoError(t, err)

	var wg sync.WaitGroup
	errs := make([]error, 3)
	for i := 0; i < 3; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			evalCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			evalCtx = systemone.WithProjectID(evalCtx, h.project.ID)
			_, evalErr := h.srv.SystemOneRuntime().Evaluate(evalCtx, compiled, systemone.Input{
				Fields: []systemoneprovider.InputField{{
					Name:  spec.EvaluateFieldText,
					Kind:  spec.FieldKindText,
					Value: text,
					Trust: spec.TrustUntrusted,
				}},
			}, systemoneruntime.EvalOptions{
				Consumer:       "message_policy",
				RuleID:         fmt.Sprintf("mp-gate-%d", idx),
				ProjectID:      h.project.ID,
				RequireProject: true,
			})
			errs[idx] = evalErr
		}(i)
	}

	select {
	case <-allThreeGateInFlight:
	case <-time.After(3 * time.Second):
		closeReleaseGate()
		closeReleaseStandalone()
		wg.Wait()
		t.Fatalf("expected all 3 message_policy gate evaluations in flight simultaneously alongside standalone caller; got %d", gateInFlight.Load())
	}

	closeReleaseGate()
	wg.Wait()
	for i, evalErr := range errs {
		assert.NoError(t, evalErr, "gate slot %d must not be starved by standalone caller", i)
	}

	closeReleaseStandalone()
	select {
	case firstRec := <-doneStandalone:
		assert.Equal(t, http.StatusOK, firstRec.Code, firstRec.Body.String())
		var firstResp SystemOneEvaluateResponse
		require.NoError(t, json.Unmarshal(firstRec.Body.Bytes(), &firstResp), firstRec.Body.String())
		assert.Equal(t, "success", firstResp.Class)
	case <-time.After(3 * time.Second):
		t.Fatal("standalone evaluation did not finish promptly after release")
	}
}

// TestProjectSystemOneEvaluate_CancellationNoRetry proves request context
// cancellation aborts the in-flight provider call with class=failed,
// reason=canceled, and starts no retry (design §§4.5, 12).
func TestProjectSystemOneEvaluate_CancellationNoRetry(t *testing.T) {
	inFlight := make(chan struct{})
	stopHandler := make(chan struct{})
	defer close(stopHandler)
	h := newEvalTestHarness(t, func(w http.ResponseWriter, r *http.Request) {
		select {
		case <-inFlight:
		default:
			close(inFlight)
		}
		select {
		case <-r.Context().Done():
		case <-stopHandler:
		}
	})
	h.seedHubInstance(t, "inst-cancel", nil)
	h.configureProjectEval(t, h.project, SystemOneEvaluationModeUsersAndAgents,
		[]string{"inst-cancel"}, []string{"inst-cancel"}, "inst-cancel")

	text := "synthetic cancellation test"
	bodyBytes, err := json.Marshal(SystemOneEvaluateRequest{
		V:     1,
		Rule:  binaryEvalRule("inst-cancel"),
		Input: &SystemOneEvaluateInput{Text: &text},
	})
	require.NoError(t, err)

	reqCtx, cancel := context.WithCancel(context.Background())
	userIdent := NewAuthenticatedUser(h.member.ID, h.member.Email, h.member.DisplayName, h.member.Role, string(ClientTypeAPI))
	reqCtx = contextWithIdentity(reqCtx, userIdent)
	reqCtx = contextWithCredentialContext(reqCtx, CredentialContext{Kind: CredentialKindInteractive, ID: "sess-cancel"})

	path := "/api/v1/projects/" + h.project.ID + "/system-one/evaluations"
	req := httptest.NewRequest(http.MethodPost, path, bytes.NewReader(bodyBytes)).WithContext(reqCtx)
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()

	done := make(chan struct{})
	go func() {
		defer close(done)
		h.srv.mux.ServeHTTP(rec, req)
	}()

	<-inFlight
	cancelAt := time.Now()
	cancel()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("handler did not return promptly after request ctx cancel")
	}
	assert.Less(t, time.Since(cancelAt), 2*time.Second, "handler must abandon in-flight provider call promptly on cancel")

	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	var resp SystemOneEvaluateResponse
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &resp))
	assert.Equal(t, string(systemone.ClassFailed), resp.Class)
	assert.Equal(t, string(systemoneprovider.FailCanceled), resp.Reason)
	assert.Nil(t, resp.Outcome)
	assert.Equal(t, int64(1), h.providerCalls.Load(), "cancellation must not start a retry")
}

// TestProjectSystemOneEvaluate_Seam3RuleRefAuditTraceMetrics proves triggers-arch
// seam condition 3 (brief §2 item 5, design §5 condition 3):
//   - (a) RuleRef{Consumer:"system_one_evaluate", RuleID:"", ContentHash:<submitted rule hash>}
//     and no cache/group/metric label is derived from empty RuleID (nor project_id);
//   - (b) caller principal is recorded as the attributed/egress identity on the
//     audit record and in OTel trace provenance (for both user and agent callers);
//   - (c) ContentHash is the only content-derived value in trace and audit
//     (never rule text, input, or answers).
func TestProjectSystemOneEvaluate_Seam3RuleRefAuditTraceMetrics(t *testing.T) {
	h := newEvalTestHarness(t, nil)
	h.seedHubInstance(t, "inst-seam3-a", nil)
	h.seedHubInstance(t, "inst-seam3-b", nil)
	h.configureProjectEval(t, h.project, SystemOneEvaluationModeUsersAndAgents,
		[]string{"inst-seam3-a", "inst-seam3-b"},
		[]string{"inst-seam3-a", "inst-seam3-b"},
		"inst-seam3-a",
	)

	// Wire recording audit logger backed by a JSON slog buffer so we can inspect
	// both the typed SystemOneEvaluationEvent and the serialized slog output.
	var slogBuf bytes.Buffer
	baseAudit := &LogAuditLogger{
		prefix: "[TestAudit]",
		log:    slog.New(slog.NewJSONHandler(&slogBuf, nil)),
	}
	auditRec := &recordingEvalAuditLogger{LogAuditLogger: baseAudit}
	h.srv.SetAuditLogger(auditRec)

	// Wire OTel metrics reader.
	metricReader := sdkmetric.NewManualReader()
	mp := sdkmetric.NewMeterProvider(sdkmetric.WithReader(metricReader))
	t.Cleanup(func() { _ = mp.Shutdown(context.Background()) })
	evalMetrics, err := NewOTelSystemOneEvaluateMetrics(mp)
	require.NoError(t, err)
	h.srv.SetSystemOneEvaluateMetrics(evalMetrics)

	// Wire in-memory OTel span exporter on package-level tracer.
	spanExporter := tracetest.NewInMemoryExporter()
	tp := sdktrace.NewTracerProvider(sdktrace.WithSyncer(spanExporter))
	t.Cleanup(func() { _ = tp.Shutdown(context.Background()) })
	prevTP := otel.GetTracerProvider()
	prevTracer := tracer
	otel.SetTracerProvider(tp)
	tracer = tp.Tracer("scion-hub")
	t.Cleanup(func() {
		otel.SetTracerProvider(prevTP)
		tracer = prevTracer
	})

	const (
		sentinelRuleText  = "SENTINEL_RULE_INSTRUCTIONS_NEVER_LOG_7721"
		sentinelInputText = "SENTINEL_CALLER_INPUT_TEXT_NEVER_LOG_8832"
	)
	var compactedRule bytes.Buffer
	require.NoError(t, json.Compact(&compactedRule, []byte(`{
		"dialect": "system_one",
		"inputs": ["input.text"],
		"spec": {
			"version": 1,
			"questions": [
				{"id": "is_urgent", "type": "binary", "instructions": "`+sentinelRuleText+`"}
			],
			"output": {"question": "is_urgent"}
		}
	}`)))
	rawRule := json.RawMessage(compactedRule.Bytes())
	sum := sha256.Sum256(bytes.TrimSpace(rawRule))
	expectedHash := "sha256:" + hex.EncodeToString(sum[:])
	inputText := sentinelInputText
	path := "/api/v1/projects/" + h.project.ID + "/system-one/evaluations"

	// 1. Call as user with request instance override "inst-seam3-b".
	rec := doRequestAsUser(t, h.srv, h.member, http.MethodPost, path, SystemOneEvaluateRequest{
		V:        1,
		Rule:     rawRule,
		Instance: "inst-seam3-b",
		Input:    &SystemOneEvaluateInput{Text: &inputText},
	})
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())

	// 2. Call as same-project baseline agent with default instance "inst-seam3-a".
	agentIdent, agentCC := h.seedAgentIdent(t, h.project.ID, AgentRoleBaseline)
	rec = doEvalIdentityReq(t, h.srv, agentIdent, agentCC, http.MethodPost, path, SystemOneEvaluateRequest{
		V:     1,
		Rule:  rawRule,
		Input: &SystemOneEvaluateInput{Text: &inputText},
	})
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())

	// Verify audit events: RuleRef, caller attribution, server-side auth, and zero content leakage.
	events := auditRec.snapshot()
	require.Len(t, events, 2)

	// User call audit checks.
	assert.Equal(t, systemone.EvaluateConsumerName, events[0].Consumer)
	assert.Equal(t, systemone.EvaluateConsumerName, events[0].Rule.Consumer)
	assert.Equal(t, systemone.DialectName, events[0].Rule.Dialect)
	assert.Equal(t, "", events[0].Rule.RuleID, "seam 3(a): RuleID must be empty")
	assert.Equal(t, expectedHash, events[0].Rule.ContentHash, "seam 3: ContentHash must be hash of submitted rule, independent of resolved instance")
	assert.Equal(t, "user", events[0].CallerKind, "seam 3(b): caller principal kind")
	assert.Equal(t, h.member.ID, events[0].CallerID, "seam 3(b): caller principal ID")
	assert.Equal(t, "inst-seam3-b", events[0].InstanceName)
	assert.NotNil(t, events[0].Auth, "server-side audit retains auth provenance")
	assert.NotEmpty(t, events[0].Input.SHA256)

	// Agent call audit checks: same submitted rule -> identical ContentHash despite different resolved instance.
	assert.Equal(t, "", events[1].Rule.RuleID)
	assert.Equal(t, expectedHash, events[1].Rule.ContentHash)
	assert.Equal(t, "agent", events[1].CallerKind)
	assert.Equal(t, agentIdent.ID(), events[1].CallerID)
	assert.Equal(t, "inst-seam3-a", events[1].InstanceName)

	// Seam 3(c): neither serialized audit events nor slog JSON contain rule text or input text.
	auditJSON, err := json.Marshal(events)
	require.NoError(t, err)
	for _, corpus := range []string{string(auditJSON), slogBuf.String()} {
		assert.NotContains(t, corpus, sentinelRuleText)
		assert.NotContains(t, corpus, sentinelInputText)
		assert.Contains(t, corpus, expectedHash)
	}

	// Verify OTel trace spans: caller principal + ContentHash present, no rule_id or content.
	spans := spanExporter.GetSpans()
	var evalSpans []tracetest.SpanStub
	for _, sp := range spans {
		if sp.Name == "hub.system_one.evaluate" {
			evalSpans = append(evalSpans, sp)
		}
	}
	require.Len(t, evalSpans, 2)
	for i, sp := range evalSpans {
		attrMap := make(map[string]string, len(sp.Attributes))
		for _, kv := range sp.Attributes {
			attrMap[string(kv.Key)] = kv.Value.String()
			assert.NotEqual(t, "system_one.rule_id", string(kv.Key), "seam 3(a): no rule_id attribute in trace")
			assert.NotEqual(t, "rule_id", string(kv.Key), "seam 3(a): no rule_id attribute in trace")
			assert.NotContains(t, kv.Value.String(), sentinelRuleText, "seam 3(c): no rule text in trace")
			assert.NotContains(t, kv.Value.String(), sentinelInputText, "seam 3(c): no input text in trace")
		}
		assert.Equal(t, systemone.EvaluateConsumerName, attrMap["system_one.consumer"])
		assert.Equal(t, expectedHash, attrMap["system_one.rule_content_hash"])
		if i == 0 {
			assert.Equal(t, "user", attrMap["system_one.caller_kind"])
			assert.Equal(t, h.member.ID, attrMap["system_one.caller_id"])
		} else {
			assert.Equal(t, "agent", attrMap["system_one.caller_kind"])
			assert.Equal(t, agentIdent.ID(), attrMap["system_one.caller_id"])
		}
	}

	// Verify OTel metrics: counters & histogram present, NEVER labeled by project_id or rule_id.
	var rm metricdata.ResourceMetrics
	require.NoError(t, metricReader.Collect(context.Background(), &rm))
	seenMetrics := make(map[string]bool)
	for _, sm := range rm.ScopeMetrics {
		for _, m := range sm.Metrics {
			seenMetrics[m.Name] = true
			checkAttrSet := func(set attribute.Set) {
				for _, kv := range set.ToSlice() {
					k := string(kv.Key)
					assert.NotEqual(t, "project_id", k, "metric %s must not carry project_id label", m.Name)
					assert.NotEqual(t, "rule_id", k, "metric %s must not carry rule_id label", m.Name)
				}
			}
			switch d := m.Data.(type) {
			case metricdata.Sum[int64]:
				for _, dp := range d.DataPoints {
					checkAttrSet(dp.Attributes)
				}
			case metricdata.Histogram[float64]:
				for _, dp := range d.DataPoints {
					checkAttrSet(dp.Attributes)
				}
			}
		}
	}
	assert.True(t, seenMetrics[MetricSystemOneEvaluateRequestsTotal], "expected requests counter")
	assert.True(t, seenMetrics[MetricSystemOneEvaluateTokensTotal], "expected tokens counter")
	assert.True(t, seenMetrics[MetricSystemOneEvaluateDurationSeconds], "expected duration histogram")
}

// TestProjectSystemOneEvaluate_QuestionCountCeilingAgreement checks the
// effective question-count ceiling (8 accepted, 9 refused with 0 I/O).
func TestProjectSystemOneEvaluate_QuestionCountCeilingAgreement(t *testing.T) {
	h := newEvalTestHarness(t, func(w http.ResponseWriter, r *http.Request) {
		answers := make(map[string]any, 8)
		for i := 1; i <= 8; i++ {
			answers[fmt.Sprintf("q%d", i)] = map[string]any{"type": "noul", "noul": 0.9}
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"model":   "jev-1.14.0",
			"answers": answers,
			"usage":   map[string]any{"input_tokens": 20, "output_tokens": 8},
		})
	})
	h.seedHubInstance(t, "inst-qmax", nil)
	h.configureProjectEval(t, h.project, SystemOneEvaluationModeUsersAndAgents,
		[]string{"inst-qmax"}, []string{"inst-qmax"}, "inst-qmax")

	buildRule := func(n int) json.RawMessage {
		qs := make([]map[string]any, n)
		for i := 0; i < n; i++ {
			qs[i] = map[string]any{
				"id":           fmt.Sprintf("q%d", i+1),
				"type":         "binary",
				"instructions": fmt.Sprintf("Synthetic question %d?", i+1),
			}
		}
		b, err := json.Marshal(map[string]any{
			"dialect": "system_one",
			"inputs":  []string{"input.text"},
			"spec": map[string]any{
				"version":   1,
				"questions": qs,
			},
		})
		require.NoError(t, err)
		return b
	}

	path := "/api/v1/projects/" + h.project.ID + "/system-one/evaluations"
	text := "synthetic ceiling check"

	// 9 questions -> refused 400 invalid_rule, 0 provider calls, 0 secret reads.
	rec9 := doRequestAsUser(t, h.srv, h.member, http.MethodPost, path, SystemOneEvaluateRequest{
		V:     1,
		Rule:  buildRule(9),
		Input: &SystemOneEvaluateInput{Text: &text},
	})
	assert.Equal(t, http.StatusBadRequest, rec9.Code)
	assert.Equal(t, ErrCodeInvalidRule, decodeEvalAPIErrorCode(t, rec9))
	assert.Zero(t, h.providerCalls.Load())
	assert.Zero(t, h.secrets.reads.Load())

	// 8 questions -> accepted 200 success.
	rec8 := doRequestAsUser(t, h.srv, h.member, http.MethodPost, path, SystemOneEvaluateRequest{
		V:     1,
		Rule:  buildRule(8),
		Input: &SystemOneEvaluateInput{Text: &text},
	})
	require.Equal(t, http.StatusOK, rec8.Code, rec8.Body.String())
	var resp SystemOneEvaluateResponse
	require.NoError(t, json.Unmarshal(rec8.Body.Bytes(), &resp))
	assert.Equal(t, string(systemone.ClassSuccess), resp.Class)
	assert.Len(t, resp.Answers, 8)
}

// TestProjectSystemOneEvaluate_EmptyRequiredRefusedZeroIO proves patching
// spec.binding.instance does not perform a lossy struct round-trip: an explicit
// "required": [] survives into spec.Compile and is refused with 400 invalid_rule
// with 0 provider calls and 0 secret reads (review2 O1).
func TestProjectSystemOneEvaluate_EmptyRequiredRefusedZeroIO(t *testing.T) {
	h := newEvalTestHarness(t, nil)
	h.seedHubInstance(t, "inst-req-empty", nil)
	h.configureProjectEval(t, h.project, SystemOneEvaluationModeUsersAndAgents,
		[]string{"inst-req-empty"}, []string{"inst-req-empty"}, "inst-req-empty")

	path := "/api/v1/projects/" + h.project.ID + "/system-one/evaluations"
	text := "synthetic empty required check"
	ruleWithEmptyRequired := json.RawMessage(`{
		"dialect": "system_one",
		"inputs": ["input.text"],
		"spec": {
			"version": 1,
			"questions": [
				{"id": "is_urgent", "type": "binary", "instructions": "Is this synthetic message urgent?"}
			],
			"required": []
		}
	}`)

	rec := doRequestAsUser(t, h.srv, h.member, http.MethodPost, path, SystemOneEvaluateRequest{
		V:     1,
		Rule:  ruleWithEmptyRequired,
		Input: &SystemOneEvaluateInput{Text: &text},
	})
	assert.Equal(t, http.StatusBadRequest, rec.Code, rec.Body.String())
	assert.Equal(t, ErrCodeInvalidRule, decodeEvalAPIErrorCode(t, rec))
	assert.Zero(t, h.providerCalls.Load(), "refusal must make 0 provider calls")
	assert.Zero(t, h.secrets.reads.Load(), "refusal must make 0 secret reads")
}

// TestProjectSystemOneEvaluate_HugeTimeoutMSClamped proves timeout_ms is
// clamped against maxEvalTime before converting to time.Duration, so a huge
// value cannot overflow into a negative timeout and fail immediately (review2 N2).
func TestProjectSystemOneEvaluate_HugeTimeoutMSClamped(t *testing.T) {
	assert.Equal(t, 3*time.Second, clampEvaluateTimeout(math.MaxInt, 3*time.Second))
	assert.Equal(t, 3*time.Second, clampEvaluateTimeout(10_000_000_000_000, 3*time.Second))
	assert.Equal(t, 500*time.Millisecond, clampEvaluateTimeout(500, 3*time.Second))
	assert.Equal(t, 3*time.Second, clampEvaluateTimeout(0, 3*time.Second))

	h := newEvalTestHarness(t, nil)
	h.seedHubInstance(t, "inst-timeout", nil)
	h.configureProjectEval(t, h.project, SystemOneEvaluationModeUsersAndAgents,
		[]string{"inst-timeout"}, []string{"inst-timeout"}, "inst-timeout")

	path := "/api/v1/projects/" + h.project.ID + "/system-one/evaluations"
	text := "synthetic huge timeout check"
	rec := doRequestAsUser(t, h.srv, h.member, http.MethodPost, path, SystemOneEvaluateRequest{
		V:         1,
		Rule:      binaryEvalRule("inst-timeout"),
		Input:     &SystemOneEvaluateInput{Text: &text},
		TimeoutMS: math.MaxInt,
	})
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	var resp SystemOneEvaluateResponse
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &resp))
	assert.Equal(t, string(systemone.ClassSuccess), resp.Class)
}

// TestVerifyCompiledSystemOneBinding unit-tests the post-compile defence-in-depth
// assertion (security audit Delta 3 M1): matching instance with empty pool
// passes; mismatched instance, non-empty pool, or missing compiled spec fails
// closed.
func TestVerifyCompiledSystemOneBinding(t *testing.T) {
	h := newEvalTestHarness(t, nil)
	h.seedHubInstance(t, "inst-hub", nil)
	h.configureProjectEval(t, h.project, SystemOneEvaluationModeUsersAndAgents,
		[]string{"inst-hub"}, []string{"inst-hub"}, "inst-hub")

	compileCtx := systemone.WithHubScopedCredentialsOnly(systemone.WithProjectID(context.Background(), h.project.ID))
	compiled, err := h.srv.RuleEngine().Compile(
		compileCtx,
		systemone.DialectName,
		string(binaryEvalRule("inst-hub")),
		ruleengine.Kind(spec.KindJudgmentBool),
		ruleengine.EnvironmentRef{
			Name:         spec.EvaluateEnvironmentName,
			Consumer:     systemone.EvaluateConsumerName,
			MaxRuleBytes: MaxSystemOneEvaluateRuleBytes,
		},
	)
	require.NoError(t, err)

	assert.NoError(t, verifyCompiledSystemOneBinding(compiled, "inst-hub"))
	assert.Error(t, verifyCompiledSystemOneBinding(compiled, "inst-other"))
	assert.Error(t, verifyCompiledSystemOneBinding(ruleengine.Compiled{}, "inst-hub"))
	assert.Error(t, verifyCompiledSpecBinding(&spec.Compiled{
		Spec: spec.Spec{
			Binding: spec.Binding{Instance: "inst-hub", Pool: "any-pool"},
		},
	}, "inst-hub"))
	assert.Error(t, verifyCompiledSpecBinding(nil, "inst-hub"))
}

// TestProjectSystemOneEvaluate_EvaluationNotEnabledMessage pins the 403
// evaluation_not_enabled message for every refused (callerKind, mode) pair
// the handler can produce, keeping the error code unchanged and content-free.
func TestProjectSystemOneEvaluate_EvaluationNotEnabledMessage(t *testing.T) {
	h := newEvalTestHarness(t, nil)
	h.seedHubInstance(t, "inst-hub", nil)

	path := "/api/v1/projects/" + h.project.ID + "/system-one/evaluations"
	text := "test input"
	body := SystemOneEvaluateRequest{
		V:     1,
		Rule:  binaryEvalRule("inst-hub"),
		Input: &SystemOneEvaluateInput{Text: &text},
	}

	agentIdent, agentCC := h.seedAgentIdent(t, h.project.ID, AgentRoleBaseline)

	cases := []struct {
		name    string
		mode    string
		call    func() *httptest.ResponseRecorder
		wantMsg string
	}{
		{
			name: "user_caller_mode_off",
			mode: SystemOneEvaluationModeOff,
			call: func() *httptest.ResponseRecorder {
				return doRequestAsUser(t, h.srv, h.member, http.MethodPost, path, body)
			},
			wantMsg: "standalone System One evaluation is not enabled for user callers in this project (project setting systemOneEvaluation is off)",
		},
		{
			name: "agent_caller_mode_off",
			mode: SystemOneEvaluationModeOff,
			call: func() *httptest.ResponseRecorder {
				return doEvalIdentityReq(t, h.srv, agentIdent, agentCC, http.MethodPost, path, body)
			},
			wantMsg: "standalone System One evaluation is not enabled for agent callers in this project (project setting systemOneEvaluation is off)",
		},
		{
			name: "agent_caller_mode_users",
			mode: SystemOneEvaluationModeUsers,
			call: func() *httptest.ResponseRecorder {
				return doEvalIdentityReq(t, h.srv, agentIdent, agentCC, http.MethodPost, path, body)
			},
			wantMsg: "standalone System One evaluation is not enabled for agent callers in this project (project setting systemOneEvaluation is users)",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			h.configureProjectEval(t, h.project, tc.mode,
				[]string{"inst-hub"}, []string{"inst-hub"}, "inst-hub")
			rec := tc.call()
			require.Equal(t, http.StatusForbidden, rec.Code, rec.Body.String())
			code, msg := decodeEvalAPIError(t, rec)
			assert.Equal(t, ErrCodeEvaluationNotEnabled, code)
			assert.Equal(t, tc.wantMsg, msg)
			assert.NotContains(t, msg, h.member.ID)
			assert.NotContains(t, msg, h.member.Email)
			assert.NotContains(t, msg, agentIdent.ID())
			assert.NotContains(t, msg, h.project.ID)
		})
	}
}
