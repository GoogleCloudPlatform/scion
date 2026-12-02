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
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	sdkmetric "go.opentelemetry.io/otel/sdk/metric"
	"go.opentelemetry.io/otel/sdk/metric/metricdata"

	"github.com/GoogleCloudPlatform/scion/pkg/api"
	"github.com/GoogleCloudPlatform/scion/pkg/experiments"
	"github.com/GoogleCloudPlatform/scion/pkg/secret"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/GoogleCloudPlatform/scion/pkg/systemone/egress"
	systemoneruntime "github.com/GoogleCloudPlatform/scion/pkg/systemone/runtime"
)

const (
	refusalSentinelRuleText   = "SENTINEL_REFUSAL_RULE_TEXT_9101"
	refusalSentinelInputText  = "SENTINEL_REFUSAL_INPUT_TEXT_9202"
	refusalSentinelSecretName = "SENTINEL_REFUSAL_SECRET_NAME_9303"
	refusalSentinelCredValue  = "sk-sentinel-refusal-cred-9404"
)

type refusalCountingSecretBackend struct {
	secret.SecretBackend
	reads atomic.Int64
}

func (c *refusalCountingSecretBackend) Get(ctx context.Context, key, scope, scopeID string) (*secret.SecretWithValue, error) {
	c.reads.Add(1)
	return c.SecretBackend.Get(ctx, key, scope, scopeID)
}

func (c *refusalCountingSecretBackend) GetMeta(ctx context.Context, key, scope, scopeID string) (*secret.SecretMeta, error) {
	c.reads.Add(1)
	return c.SecretBackend.GetMeta(ctx, key, scope, scopeID)
}

type refusalSyncLogBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *refusalSyncLogBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *refusalSyncLogBuffer) Reset() {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.buf.Reset()
}

func (b *refusalSyncLogBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

type refusalLogHarness struct {
	srv           *Server
	store         store.Store
	secrets       *refusalCountingSecretBackend
	providerCalls atomic.Int64
	tlsSrv        *httptest.Server
	logBuf        *refusalSyncLogBuffer
	member        *store.User
	viewer        *store.User
	project       *store.Project
	otherProject  *store.Project
}

func newRefusalLogHarness(t *testing.T) *refusalLogHarness {
	t.Helper()
	srv, s := testServer(t)
	ctx := context.Background()

	localBackend := secret.NewLocalBackend(s, srv.hubID, "refusal-log-test-signing-key")
	countingSecrets := &refusalCountingSecretBackend{SecretBackend: localBackend}
	srv.SetSecretBackend(countingSecrets)

	logBuf := &refusalSyncLogBuffer{}
	srv.SetAuditLogger(&LogAuditLogger{
		prefix: "[RefusalTestAudit]",
		log:    slog.New(slog.NewJSONHandler(logBuf, nil)),
	})

	h := &refusalLogHarness{
		srv:     srv,
		store:   s,
		secrets: countingSecrets,
		logBuf:  logBuf,
	}

	h.tlsSrv = httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		h.providerCalls.Add(1)
		w.WriteHeader(http.StatusInternalServerError)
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
		Email:       "refusal-member@example.com",
		DisplayName: "Refusal Member",
		Role:        store.UserRoleMember,
		Status:      "active",
	}
	require.NoError(t, s.CreateUser(ctx, h.member))

	h.viewer = &store.User{
		ID:          api.NewUUID(),
		Email:       "refusal-viewer@example.com",
		DisplayName: "Refusal Viewer",
		Role:        store.UserRoleMember,
		Status:      "active",
	}
	require.NoError(t, s.CreateUser(ctx, h.viewer))

	h.project = &store.Project{
		ID:      api.NewUUID(),
		Name:    "Refusal Eval Project",
		Slug:    "refusal-eval-proj-" + api.NewUUID()[:6],
		OwnerID: h.member.ID,
		Annotations: map[string]string{
			projectSettingSystemOneEvaluation: SystemOneEvaluationModeUsersAndAgents,
		},
	}
	require.NoError(t, s.CreateProject(ctx, h.project))
	refusalBindProjectRole(t, s, h.member.ID, h.project.ID, store.ProjectRoleMember)
	refusalBindProjectRole(t, s, h.viewer.ID, h.project.ID, store.ProjectRoleViewer)

	h.otherProject = &store.Project{
		ID:      api.NewUUID(),
		Name:    "Refusal Other Project",
		Slug:    "refusal-other-proj-" + api.NewUUID()[:6],
		OwnerID: h.member.ID,
		Annotations: map[string]string{
			projectSettingSystemOneEvaluation: SystemOneEvaluationModeUsersAndAgents,
		},
	}
	require.NoError(t, s.CreateProject(ctx, h.otherProject))
	refusalBindProjectRole(t, s, h.member.ID, h.otherProject.ID, store.ProjectRoleMember)

	setServerExperimentDefault(t, srv, experiments.SystemOne, true)
	setServerExperimentDefault(t, srv, experiments.SystemOneEvaluate, true)

	return h
}

func refusalBindProjectRole(t *testing.T, s store.Store, userID, projectID, roleName string) {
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

func (h *refusalLogHarness) seedInstance(t *testing.T, name string, opts map[string]string) {
	t.Helper()
	ctx := context.Background()
	instID := api.NewUUID()
	secretKey, err := h.srv.setSystemOneInstanceSecret(ctx, instID, refusalSentinelCredValue, h.member.ID)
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
	h.secrets.reads.Store(0)
}

func (h *refusalLogHarness) configureEval(t *testing.T, proj *store.Project, mode string, allowed, subset []string, defInst string) {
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

func (h *refusalLogHarness) seedAgent(t *testing.T, projectID string) (Identity, CredentialContext) {
	t.Helper()
	agentID := api.NewUUID()
	seedExecutionAgent(t, h.store, agentID, projectID, []string{h.member.ID}, []string{h.member.ID})
	agentIdent := &agentIdentityWrapper{AgentTokenClaims: &AgentTokenClaims{
		ProjectID: projectID,
		Scopes:    ScopesForRole(AgentRoleBaseline),
		Ancestry:  []string{h.member.ID},
	}}
	agentIdent.Subject = agentID
	return agentIdent, CredentialContext{Kind: CredentialKindAgentJWT, ID: "agent-jwt-cred-" + agentID[:8]}
}

func refusalDoIdentityReq(t *testing.T, srv *Server, ident Identity, cc CredentialContext, path string, body any) *httptest.ResponseRecorder {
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
	req := httptest.NewRequest(http.MethodPost, path, &buf)
	req.Header.Set("Content-Type", "application/json")
	ctx := req.Context()
	if ident != nil {
		ctx = contextWithIdentity(ctx, ident)
		ctx = contextWithCredentialContext(ctx, cc)
	}
	rec := httptest.NewRecorder()
	srv.mux.ServeHTTP(rec, req.WithContext(ctx))
	return rec
}

func refusalValidRuleJSON() json.RawMessage {
	return json.RawMessage(`{
		"dialect": "system_one",
		"inputs": ["input.text"],
		"spec": {
			"version": 1,
			"questions": [
				{"id": "is_urgent", "type": "binary", "instructions": "` + refusalSentinelRuleText + `"}
			],
			"output": {"question": "is_urgent"}
		}
	}`)
}

func refusalValidReq(instance string) SystemOneEvaluateRequest {
	inputText := refusalSentinelInputText
	return SystemOneEvaluateRequest{
		V:        SystemOneEvaluateVersion,
		Rule:     refusalValidRuleJSON(),
		Instance: instance,
		Input:    &SystemOneEvaluateInput{Text: &inputText},
	}
}

func parseRefusalLogLines(t *testing.T, raw string) []map[string]any {
	t.Helper()
	var out []map[string]any
	for _, line := range strings.Split(strings.TrimSpace(raw), "\n") {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		var entry map[string]any
		require.NoError(t, json.Unmarshal([]byte(line), &entry), "log line should be valid JSON: %s", line)
		if entry["event_type"] == "system_one_evaluation_refusal" {
			out = append(out, entry)
		}
	}
	return out
}

func assertRefusalLogContentFree(t *testing.T, rawLogs, endpointURL string) {
	t.Helper()
	assert.NotContains(t, rawLogs, refusalSentinelRuleText, "refusal log must never contain rule text")
	assert.NotContains(t, rawLogs, refusalSentinelInputText, "refusal log must never contain input text")
	assert.NotContains(t, rawLogs, refusalSentinelSecretName, "refusal log must never contain secret names")
	assert.NotContains(t, rawLogs, refusalSentinelCredValue, "refusal log must never contain credential values")
	if endpointURL != "" {
		assert.NotContains(t, rawLogs, endpointURL, "refusal log must never contain provider endpoint")
	}
}

// TestProjectSystemOneEvaluate_RefusalAttributionMatrix proves that for every
// authenticated refusal class on POST /api/v1/projects/{projectId}/system-one/evaluations:
//   - exactly one structured, content-free log line is emitted with caller_kind,
//     caller_id, project_id, and the closed refusal code;
//   - sentinel rule text, input text, secret names, credential values, and
//     provider endpoints are absent from the log output;
//   - unauthenticated 401 refusals emit zero refusal attribution lines;
//   - zero provider calls and zero secret reads occur on every refusal.
func TestProjectSystemOneEvaluate_RefusalAttributionMatrix(t *testing.T) {
	h := newRefusalLogHarness(t)
	h.seedInstance(t, "inst-hub", nil)
	h.seedInstance(t, "inst-proj-secret", map[string]string{
		"secret_scope": "project",
		"secret_ref":   refusalSentinelSecretName,
	})
	h.configureEval(t, h.project, SystemOneEvaluationModeUsersAndAgents,
		[]string{"inst-hub", "inst-proj-secret"},
		[]string{"inst-hub"},
		"inst-hub",
	)

	memberIdent := NewAuthenticatedUser(h.member.ID, h.member.Email, h.member.DisplayName, h.member.Role, string(ClientTypeAPI))
	memberCC := CredentialContext{Kind: CredentialKindInteractive, ID: "sess-refusal-member"}
	viewerIdent := NewAuthenticatedUser(h.viewer.ID, h.viewer.Email, h.viewer.DisplayName, h.viewer.Role, string(ClientTypeAPI))
	viewerCC := CredentialContext{Kind: CredentialKindInteractive, ID: "sess-refusal-viewer"}
	agentIdent, agentCC := h.seedAgent(t, h.project.ID)
	otherAgentIdent, otherAgentCC := h.seedAgent(t, h.otherProject.ID)

	evalPath := "/api/v1/projects/" + h.project.ID + "/system-one/evaluations"

	type tc struct {
		name           string
		setup          func(t *testing.T) (cleanup func())
		ident          Identity
		cc             CredentialContext
		path           string
		body           any
		wantStatus     int
		wantErrCode    string
		wantLogCount   int
		wantCallerKind string
		wantCallerID   string
		wantProjectID  string
		wantRefusal    string
	}

	cases := []tc{
		{
			name:         "unauthenticated_401_not_attributed",
			ident:        nil,
			path:         evalPath,
			body:         refusalValidReq("inst-hub"),
			wantStatus:   http.StatusUnauthorized,
			wantErrCode:  ErrCodeUnauthorized,
			wantLogCount: 0,
		},
		{
			name: "experiment_disabled_authenticated",
			setup: func(t *testing.T) func() {
				setServerExperimentDefault(t, h.srv, experiments.SystemOneEvaluate, false)
				return func() {
					setServerExperimentDefault(t, h.srv, experiments.SystemOneEvaluate, true)
				}
			},
			ident:          memberIdent,
			cc:             memberCC,
			path:           evalPath,
			body:           refusalValidReq("inst-hub"),
			wantStatus:     http.StatusNotFound,
			wantErrCode:    ErrCodeNotFound,
			wantLogCount:   1,
			wantCallerKind: "user",
			wantCallerID:   h.member.ID,
			wantProjectID:  h.project.ID,
			wantRefusal:    ErrCodeExperimentDisabled,
		},
		{
			name:           "missing_project_not_found",
			ident:          memberIdent,
			cc:             memberCC,
			path:           "/api/v1/projects/nonexistent-project-id/system-one/evaluations",
			body:           refusalValidReq("inst-hub"),
			wantStatus:     http.StatusNotFound,
			wantErrCode:    ErrCodeNotFound,
			wantLogCount:   1,
			wantCallerKind: "user",
			wantCallerID:   h.member.ID,
			wantProjectID:  "unresolved:len=22",
			wantRefusal:    ErrCodeNotFound,
		},
		{
			name:           "missing_project_uuid_not_found",
			ident:          memberIdent,
			cc:             memberCC,
			path:           "/api/v1/projects/11111111-2222-3333-4444-555555555555/system-one/evaluations",
			body:           refusalValidReq("inst-hub"),
			wantStatus:     http.StatusNotFound,
			wantErrCode:    ErrCodeNotFound,
			wantLogCount:   1,
			wantCallerKind: "user",
			wantCallerID:   h.member.ID,
			wantProjectID:  "11111111-2222-3333-4444-555555555555",
			wantRefusal:    ErrCodeNotFound,
		},
		{
			name:           "cross_project_agent_not_found",
			ident:          otherAgentIdent,
			cc:             otherAgentCC,
			path:           evalPath,
			body:           refusalValidReq("inst-hub"),
			wantStatus:     http.StatusNotFound,
			wantErrCode:    ErrCodeNotFound,
			wantLogCount:   1,
			wantCallerKind: "agent",
			wantCallerID:   otherAgentIdent.ID(),
			wantProjectID:  h.project.ID,
			wantRefusal:    ErrCodeNotFound,
		},
		{
			name:           "permission_denied_forbidden",
			ident:          viewerIdent,
			cc:             viewerCC,
			path:           evalPath,
			body:           refusalValidReq("inst-hub"),
			wantStatus:     http.StatusForbidden,
			wantErrCode:    ErrCodeForbidden,
			wantLogCount:   1,
			wantCallerKind: "user",
			wantCallerID:   h.viewer.ID,
			wantProjectID:  h.project.ID,
			wantRefusal:    ErrCodeForbidden,
		},
		{
			name: "opt_in_off_evaluation_not_enabled",
			setup: func(t *testing.T) func() {
				h.configureEval(t, h.project, SystemOneEvaluationModeOff, []string{"inst-hub"}, []string{"inst-hub"}, "inst-hub")
				return func() {
					h.configureEval(t, h.project, SystemOneEvaluationModeUsersAndAgents, []string{"inst-hub", "inst-proj-secret"}, []string{"inst-hub"}, "inst-hub")
				}
			},
			ident:          memberIdent,
			cc:             memberCC,
			path:           evalPath,
			body:           refusalValidReq("inst-hub"),
			wantStatus:     http.StatusForbidden,
			wantErrCode:    ErrCodeEvaluationNotEnabled,
			wantLogCount:   1,
			wantCallerKind: "user",
			wantCallerID:   h.member.ID,
			wantProjectID:  h.project.ID,
			wantRefusal:    ErrCodeEvaluationNotEnabled,
		},
		{
			name: "users_only_mode_refuses_agent",
			setup: func(t *testing.T) func() {
				h.configureEval(t, h.project, SystemOneEvaluationModeUsers, []string{"inst-hub"}, []string{"inst-hub"}, "inst-hub")
				return func() {
					h.configureEval(t, h.project, SystemOneEvaluationModeUsersAndAgents, []string{"inst-hub", "inst-proj-secret"}, []string{"inst-hub"}, "inst-hub")
				}
			},
			ident:          agentIdent,
			cc:             agentCC,
			path:           evalPath,
			body:           refusalValidReq("inst-hub"),
			wantStatus:     http.StatusForbidden,
			wantErrCode:    ErrCodeEvaluationNotEnabled,
			wantLogCount:   1,
			wantCallerKind: "agent",
			wantCallerID:   agentIdent.ID(),
			wantProjectID:  h.project.ID,
			wantRefusal:    ErrCodeEvaluationNotEnabled,
		},
		{
			name:           "validation_error_unknown_field",
			ident:          memberIdent,
			cc:             memberCC,
			path:           evalPath,
			body:           `{"v":1,"unknown_sentinel":"` + refusalSentinelInputText + `","rule":{"instructions":"` + refusalSentinelRuleText + `"}}`,
			wantStatus:     http.StatusBadRequest,
			wantErrCode:    ErrCodeValidationError,
			wantLogCount:   1,
			wantCallerKind: "user",
			wantCallerID:   h.member.ID,
			wantProjectID:  h.project.ID,
			wantRefusal:    ErrCodeValidationError,
		},
		{
			name:  "unsupported_version",
			ident: memberIdent,
			cc:    memberCC,
			path:  evalPath,
			body: SystemOneEvaluateRequest{
				V:        99,
				Rule:     refusalValidRuleJSON(),
				Instance: "inst-hub",
			},
			wantStatus:     http.StatusBadRequest,
			wantErrCode:    ErrCodeUnsupportedVersion,
			wantLogCount:   1,
			wantCallerKind: "user",
			wantCallerID:   h.member.ID,
			wantProjectID:  h.project.ID,
			wantRefusal:    ErrCodeUnsupportedVersion,
		},
		{
			name:  "invalid_rule_pool_binding",
			ident: memberIdent,
			cc:    memberCC,
			path:  evalPath,
			body: SystemOneEvaluateRequest{
				V: 1,
				Rule: json.RawMessage(`{
					"dialect": "system_one",
					"inputs": ["input.text"],
					"spec": {
						"version": 1,
						"binding": {"pool": "some-pool"},
						"questions": [{"id": "q1", "type": "binary", "instructions": "` + refusalSentinelRuleText + `"}],
						"output": {"question": "q1"}
					}
				}`),
				Instance: "inst-hub",
			},
			wantStatus:     http.StatusBadRequest,
			wantErrCode:    ErrCodeInvalidRule,
			wantLogCount:   1,
			wantCallerKind: "user",
			wantCallerID:   h.member.ID,
			wantProjectID:  h.project.ID,
			wantRefusal:    ErrCodeInvalidRule,
		},
		{
			name:  "unsupported_dialect",
			ident: memberIdent,
			cc:    memberCC,
			path:  evalPath,
			body: SystemOneEvaluateRequest{
				V:        1,
				Rule:     json.RawMessage(`{"dialect":"cel","spec":{"version":1,"questions":[{"id":"q1","type":"binary","instructions":"` + refusalSentinelRuleText + `"}]}}`),
				Instance: "inst-hub",
			},
			wantStatus:     http.StatusBadRequest,
			wantErrCode:    ErrCodeUnsupportedDialect,
			wantLogCount:   1,
			wantCallerKind: "user",
			wantCallerID:   h.member.ID,
			wantProjectID:  h.project.ID,
			wantRefusal:    ErrCodeUnsupportedDialect,
		},
		{
			name:  "input_too_large",
			ident: memberIdent,
			cc:    memberCC,
			path:  evalPath,
			body: func() SystemOneEvaluateRequest {
				huge := refusalSentinelInputText + strings.Repeat("a", 33*1024)
				return SystemOneEvaluateRequest{
					V:        1,
					Rule:     refusalValidRuleJSON(),
					Instance: "inst-hub",
					Input:    &SystemOneEvaluateInput{Text: &huge},
				}
			}(),
			wantStatus:     http.StatusBadRequest,
			wantErrCode:    ErrCodeInputTooLarge,
			wantLogCount:   1,
			wantCallerKind: "user",
			wantCallerID:   h.member.ID,
			wantProjectID:  h.project.ID,
			wantRefusal:    ErrCodeInputTooLarge,
		},
		{
			name: "instance_required",
			setup: func(t *testing.T) func() {
				h.configureEval(t, h.project, SystemOneEvaluationModeUsersAndAgents, []string{"inst-hub"}, []string{"inst-hub"}, "")
				return func() {
					h.configureEval(t, h.project, SystemOneEvaluationModeUsersAndAgents, []string{"inst-hub", "inst-proj-secret"}, []string{"inst-hub"}, "inst-hub")
				}
			},
			ident:          memberIdent,
			cc:             memberCC,
			path:           evalPath,
			body:           refusalValidReq(""),
			wantStatus:     http.StatusBadRequest,
			wantErrCode:    ErrCodeInstanceRequired,
			wantLogCount:   1,
			wantCallerKind: "user",
			wantCallerID:   h.member.ID,
			wantProjectID:  h.project.ID,
			wantRefusal:    ErrCodeInstanceRequired,
		},
		{
			name:           "instance_not_enabled_for_evaluation_project_scoped_secret",
			ident:          memberIdent,
			cc:             memberCC,
			path:           evalPath,
			body:           refusalValidReq("inst-proj-secret"),
			wantStatus:     http.StatusBadRequest,
			wantErrCode:    ErrCodeInstanceNotEnabledForEvaluation,
			wantLogCount:   1,
			wantCallerKind: "user",
			wantCallerID:   h.member.ID,
			wantProjectID:  h.project.ID,
			wantRefusal:    ErrCodeInstanceNotEnabledForEvaluation,
		},
		{
			name: "rate_limited_caller_bucket",
			setup: func(t *testing.T) func() {
				prev := h.srv.systemOneEvalCallerLimiter
				now := time.Now()
				lim := newKeysRateLimiterWithClock(systemOneEvalCallerRatePerSecond, 1, func() time.Time { return now })
				// Exhaust caller bucket before request.
				lim.Allow("user:" + h.member.ID + ":" + h.project.ID)
				h.srv.systemOneEvalCallerLimiter = lim
				return func() { h.srv.systemOneEvalCallerLimiter = prev }
			},
			ident:          memberIdent,
			cc:             memberCC,
			path:           evalPath,
			body:           refusalValidReq("inst-hub"),
			wantStatus:     http.StatusTooManyRequests,
			wantErrCode:    ErrCodeRateLimited,
			wantLogCount:   1,
			wantCallerKind: "user",
			wantCallerID:   h.member.ID,
			wantProjectID:  h.project.ID,
			wantRefusal:    ErrCodeRateLimited,
		},
		{
			name: "rate_limited_project_bucket",
			setup: func(t *testing.T) func() {
				prev := h.srv.systemOneEvalProjectLimiter
				now := time.Now()
				lim := newKeysRateLimiterWithClock(systemOneEvalProjectRatePerSecond, 1, func() time.Time { return now })
				lim.Allow(h.project.ID)
				h.srv.systemOneEvalProjectLimiter = lim
				return func() { h.srv.systemOneEvalProjectLimiter = prev }
			},
			ident:          agentIdent,
			cc:             agentCC,
			path:           evalPath,
			body:           refusalValidReq("inst-hub"),
			wantStatus:     http.StatusTooManyRequests,
			wantErrCode:    ErrCodeRateLimited,
			wantLogCount:   1,
			wantCallerKind: "agent",
			wantCallerID:   agentIdent.ID(),
			wantProjectID:  h.project.ID,
			wantRefusal:    ErrCodeRateLimited,
		},
		{
			name: "rate_limited_concurrency_limit",
			setup: func(t *testing.T) func() {
				// Hold the sole concurrency slot for h.project.ID.
				release, acquired, _ := h.srv.systemOneEvalConcurrency.acquire(context.Background(), h.project.ID, 0)
				require.True(t, acquired)
				return release
			},
			ident:          memberIdent,
			cc:             memberCC,
			path:           evalPath,
			body:           refusalValidReq("inst-hub"),
			wantStatus:     http.StatusTooManyRequests,
			wantErrCode:    ErrCodeRateLimited,
			wantLogCount:   1,
			wantCallerKind: "user",
			wantCallerID:   h.member.ID,
			wantProjectID:  h.project.ID,
			wantRefusal:    ErrCodeRateLimited,
		},
	}

	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			var cleanup func()
			if c.setup != nil {
				cleanup = c.setup(t)
				if cleanup != nil {
					defer cleanup()
				}
			}

			// Fresh refusal log limiter and clean counters per subtest.
			h.srv.systemOneEvalRefusalLogLimiter = newKeysRateLimiter(systemOneEvalRefusalLogRatePerSecond, systemOneEvalRefusalLogBurst)
			h.logBuf.Reset()
			h.providerCalls.Store(0)
			h.secrets.reads.Store(0)

			rec := refusalDoIdentityReq(t, h.srv, c.ident, c.cc, c.path, c.body)
			require.Equal(t, c.wantStatus, rec.Code, "body: %s", rec.Body.String())

			if c.wantErrCode != "" {
				var errResp ErrorResponse
				require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &errResp))
				assert.Equal(t, c.wantErrCode, errResp.Error.Code)
			}

			// Zero I/O invariants must hold on every refusal.
			assert.Equal(t, int64(0), h.providerCalls.Load(), "refusal must make 0 provider calls")
			assert.Equal(t, int64(0), h.secrets.reads.Load(), "refusal must make 0 secret reads")

			rawLogs := h.logBuf.String()
			assertRefusalLogContentFree(t, rawLogs, h.tlsSrv.URL)
			if c.cc.ID != "" {
				assert.NotContains(t, rawLogs, c.cc.ID, "refusal log must not include credential context / session ID")
			}

			lines := parseRefusalLogLines(t, rawLogs)
			require.Len(t, lines, c.wantLogCount, "raw logs: %s", rawLogs)
			if c.wantLogCount == 1 {
				entry := lines[0]
				assert.Equal(t, "system_one evaluation refused", entry["msg"])
				assert.Equal(t, "system_one.evaluate", entry["audit_action"])
				assert.Equal(t, c.wantRefusal, entry["refusal"])
				assert.Equal(t, c.wantCallerKind, entry["caller_kind"])
				assert.Equal(t, c.wantCallerID, entry["caller_id"])
				assert.Equal(t, c.wantProjectID, entry["project_id"])
			}
		})
	}
}

// TestProjectSystemOneEvaluate_RefusalAttributionBounded proves that repeated
// refusals from one caller are bounded by the per-caller token bucket
// (deterministic fake clock, no sleeps), while independent callers keep their
// own budget and OTel refusal metrics continue counting every refusal.
func TestProjectSystemOneEvaluate_RefusalAttributionBounded(t *testing.T) {
	h := newRefusalLogHarness(t)
	h.seedInstance(t, "inst-hub", nil)
	// Leave opt-in off so every call refuses with evaluation_not_enabled.
	h.configureEval(t, h.project, SystemOneEvaluationModeOff, []string{"inst-hub"}, []string{"inst-hub"}, "inst-hub")

	metricReader := sdkmetric.NewManualReader()
	mp := sdkmetric.NewMeterProvider(sdkmetric.WithReader(metricReader))
	t.Cleanup(func() { _ = mp.Shutdown(context.Background()) })
	evalMetrics, err := NewOTelSystemOneEvaluateMetrics(mp)
	require.NoError(t, err)
	h.srv.SetSystemOneEvaluateMetrics(evalMetrics)

	now := time.Date(2026, 11, 30, 12, 0, 0, 0, time.UTC)
	h.srv.systemOneEvalRefusalLogLimiter = newKeysRateLimiterWithClock(
		systemOneEvalRefusalLogRatePerSecond,
		systemOneEvalRefusalLogBurst,
		func() time.Time { return now },
	)

	memberIdent := NewAuthenticatedUser(h.member.ID, h.member.Email, h.member.DisplayName, h.member.Role, string(ClientTypeAPI))
	memberCC := CredentialContext{Kind: CredentialKindInteractive, ID: "sess-bound-member"}
	agentIdent, agentCC := h.seedAgent(t, h.project.ID)

	evalPath := "/api/v1/projects/" + h.project.ID + "/system-one/evaluations"
	reqBody := refusalValidReq("inst-hub")

	// 1. Fire 25 refusals from member at frozen t0 -> burst (10) lines emitted.
	const burstAttempts = 25
	for i := 0; i < burstAttempts; i++ {
		rec := refusalDoIdentityReq(t, h.srv, memberIdent, memberCC, evalPath, reqBody)
		require.Equal(t, http.StatusForbidden, rec.Code)
	}
	lines := parseRefusalLogLines(t, h.logBuf.String())
	assert.Len(t, lines, int(systemOneEvalRefusalLogBurst), "repeated refusals must not exceed burst bound")

	// 2. Advance clock by 6s (10 lines/min = 1 token per 6s) and fire 5 more -> +1 line.
	now = now.Add(6 * time.Second)
	const refillAttempts = 5
	for i := 0; i < refillAttempts; i++ {
		rec := refusalDoIdentityReq(t, h.srv, memberIdent, memberCC, evalPath, reqBody)
		require.Equal(t, http.StatusForbidden, rec.Code)
	}
	lines = parseRefusalLogLines(t, h.logBuf.String())
	assert.Len(t, lines, int(systemOneEvalRefusalLogBurst)+1, "refill should emit exactly one additional line")

	// 3. A different caller (agent) has its own independent bucket at the same frozen clock.
	const otherCallerAttempts = 3
	for i := 0; i < otherCallerAttempts; i++ {
		rec := refusalDoIdentityReq(t, h.srv, agentIdent, agentCC, evalPath, reqBody)
		require.Equal(t, http.StatusForbidden, rec.Code)
	}
	lines = parseRefusalLogLines(t, h.logBuf.String())
	assert.Len(t, lines, int(systemOneEvalRefusalLogBurst)+1+otherCallerAttempts, "second caller should have independent log bucket")

	// 4. Zero I/O and content-free invariants hold across all 33 refusals.
	assert.Equal(t, int64(0), h.providerCalls.Load())
	assert.Equal(t, int64(0), h.secrets.reads.Load())
	assertRefusalLogContentFree(t, h.logBuf.String(), h.tlsSrv.URL)

	// 5. OTel counter still recorded every refusal even when logs were rate-limited.
	var rm metricdata.ResourceMetrics
	require.NoError(t, metricReader.Collect(context.Background(), &rm))
	var refusedTotal int64
	for _, sm := range rm.ScopeMetrics {
		for _, m := range sm.Metrics {
			if m.Name != MetricSystemOneEvaluateRequestsTotal {
				continue
			}
			sum, ok := m.Data.(metricdata.Sum[int64])
			require.True(t, ok)
			for _, dp := range sum.DataPoints {
				refusedTotal += dp.Value
			}
		}
	}
	assert.Equal(t, int64(burstAttempts+refillAttempts+otherCallerAttempts), refusedTotal)
}

// TestProjectSystemOneEvaluate_DelegatedAgentRefused verifies the production
// mux path for delegated agent credentials (agent_delegated): routeGuard's
// delegated-credential admission refuses the request with 403
// credential_not_admitted before reaching the evaluation handler, with zero
// provider calls, zero secret reads, and zero evaluation-handler refusal lines.
// It also checks the handler's fail-closed caller-mode helper as defence in
// depth behind routeGuard.
func TestProjectSystemOneEvaluate_DelegatedAgentRefused(t *testing.T) {
	h := newRefusalLogHarness(t)
	h.seedInstance(t, "inst-hub", nil)
	h.configureEval(t, h.project, SystemOneEvaluationModeUsersAndAgents,
		[]string{"inst-hub"},
		[]string{"inst-hub"},
		"inst-hub",
	)

	delegated := NewDelegatedAgentIdentity(
		&store.AgentDelegatedCredential{
			ID:                   "dcred-eval-refusal-1",
			CeilingPermissionIDs: []string{"system_one.evaluate"},
		},
		&store.AgentDelegationGrant{
			ID:                "dgrant-eval-refusal-1",
			AgentID:           "delegated-agent-123",
			AgentProjectID:    h.project.ID,
			IssuerUserID:      h.member.ID,
			BoundaryKind:      string(BoundaryKindProject),
			BoundaryProjectID: h.project.ID,
		},
	)
	delegatedCC := credentialContextForIdentity(delegated)

	evalPath := "/api/v1/projects/" + h.project.ID + "/system-one/evaluations"
	h.logBuf.Reset()
	h.providerCalls.Store(0)
	h.secrets.reads.Store(0)

	rec := refusalDoIdentityReq(t, h.srv, delegated, delegatedCC, evalPath, refusalValidReq("inst-hub"))
	require.Equal(t, http.StatusForbidden, rec.Code, "body: %s", rec.Body.String())

	var errResp ErrorResponse
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &errResp))
	assert.Equal(t, agentDelegationCodeCredentialNotAdmitted, errResp.Error.Code)

	assert.Equal(t, int64(0), h.providerCalls.Load(), "delegated refusal must make 0 provider calls")
	assert.Equal(t, int64(0), h.secrets.reads.Load(), "delegated refusal must make 0 secret reads")
	assert.Empty(t, parseRefusalLogLines(t, h.logBuf.String()),
		"routeGuard refusal happens before the evaluation handler and emits 0 handler refusal lines")

	t.Run("defense_in_depth_handler_mode_helper", func(t *testing.T) {
		// Defence in depth behind routeGuard: even if a delegated identity
		// ever reached the handler's opt-in mode check, it fails closed.
		ctx := contextWithIdentity(context.Background(), delegated)
		callerKind := systemOneEvaluateCallerKind(ctx, delegated)
		assert.Equal(t, "agent_delegated", callerKind)

		for _, mode := range []string{
			SystemOneEvaluationModeOff,
			SystemOneEvaluationModeUsers,
			SystemOneEvaluationModeUsersAndAgents,
		} {
			assert.False(t, systemOneEvaluateModeAllowsCaller(mode, callerKind),
				"agent_delegated must fail closed in mode %q", mode)
		}
	})
}

// TestProjectSystemOneEvaluate_RefusalUnresolvedProjectIDBounded verifies that
// pre-resolution refusals (experiment_disabled and project not_found) never
// log arbitrary or oversized caller-supplied URL project segments verbatim:
// sentinel strings and 64 KiB segments are replaced with a bounded length form
// while canonical UUID segments are preserved.
func TestProjectSystemOneEvaluate_RefusalUnresolvedProjectIDBounded(t *testing.T) {
	h := newRefusalLogHarness(t)
	memberIdent := NewAuthenticatedUser(h.member.ID, h.member.Email, h.member.DisplayName, h.member.Role, string(ClientTypeAPI))
	memberCC := CredentialContext{Kind: CredentialKindInteractive, ID: "sess-unresolved-proj"}

	const sentinelSegment = "SENTINEL_UNRESOLVED_PROJECT_9505"
	hugeSegment := strings.Repeat("p", 64*1024)

	cases := []struct {
		name           string
		experimentOn   bool
		segment        string
		wantProjectID  string
		wantRefusal    string
		forbidVerbatim string
	}{
		{
			name:           "not_found_sentinel_not_logged_verbatim",
			experimentOn:   true,
			segment:        sentinelSegment,
			wantProjectID:  "unresolved:len=32",
			wantRefusal:    ErrCodeNotFound,
			forbidVerbatim: sentinelSegment,
		},
		{
			name:           "not_found_64kib_segment_bounded",
			experimentOn:   true,
			segment:        hugeSegment,
			wantProjectID:  "unresolved:len=65536",
			wantRefusal:    ErrCodeNotFound,
			forbidVerbatim: hugeSegment,
		},
		{
			name:           "experiment_disabled_sentinel_not_logged_verbatim",
			experimentOn:   false,
			segment:        sentinelSegment,
			wantProjectID:  "unresolved:len=32",
			wantRefusal:    ErrCodeExperimentDisabled,
			forbidVerbatim: sentinelSegment,
		},
		{
			name:           "experiment_disabled_64kib_segment_bounded",
			experimentOn:   false,
			segment:        hugeSegment,
			wantProjectID:  "unresolved:len=65536",
			wantRefusal:    ErrCodeExperimentDisabled,
			forbidVerbatim: hugeSegment,
		},
	}

	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			setServerExperimentDefault(t, h.srv, experiments.SystemOneEvaluate, c.experimentOn)
			defer setServerExperimentDefault(t, h.srv, experiments.SystemOneEvaluate, true)

			h.srv.systemOneEvalRefusalLogLimiter = newKeysRateLimiter(systemOneEvalRefusalLogRatePerSecond, systemOneEvalRefusalLogBurst)
			h.logBuf.Reset()
			h.providerCalls.Store(0)
			h.secrets.reads.Store(0)

			path := "/api/v1/projects/" + c.segment + "/system-one/evaluations"
			rec := refusalDoIdentityReq(t, h.srv, memberIdent, memberCC, path, refusalValidReq("inst-hub"))
			require.Equal(t, http.StatusNotFound, rec.Code)

			assert.Equal(t, int64(0), h.providerCalls.Load())
			assert.Equal(t, int64(0), h.secrets.reads.Load())

			rawLogs := h.logBuf.String()
			assert.NotContains(t, rawLogs, c.forbidVerbatim, "unresolved URL project segment must not appear verbatim in refusal logs")
			assert.Less(t, len(rawLogs), 4096, "refusal log line must remain bounded in size")

			lines := parseRefusalLogLines(t, rawLogs)
			require.Len(t, lines, 1, "raw logs: %s", rawLogs)
			assert.Equal(t, c.wantProjectID, lines[0]["project_id"])
			assert.Equal(t, c.wantRefusal, lines[0]["refusal"])
			assert.Equal(t, "user", lines[0]["caller_kind"])
			assert.Equal(t, h.member.ID, lines[0]["caller_id"])
		})
	}
}
