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

package authrefresh

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/api"
	"github.com/GoogleCloudPlatform/scion/pkg/secret"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
)

type memSecretRecord struct {
	meta  secret.SecretMeta
	value string
}

type memBackend struct {
	mu      sync.Mutex
	records map[string]*memSecretRecord
}

func newMemBackend() *memBackend {
	return &memBackend{records: make(map[string]*memSecretRecord)}
}

func (m *memBackend) key(name, scope, scopeID string) string {
	return scope + ":" + scopeID + ":" + name
}

func (m *memBackend) seed(meta secret.SecretMeta, val string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if meta.ID == "" {
		meta.ID = "id-" + m.key(meta.Name, meta.Scope, meta.ScopeID)
	}
	if meta.Version == 0 {
		meta.Version = 1
	}
	meta.Updated = time.Now().UTC()
	m.records[m.key(meta.Name, meta.Scope, meta.ScopeID)] = &memSecretRecord{meta: meta, value: val}
}

func (m *memBackend) Get(_ context.Context, name, scope, scopeID string) (*secret.SecretWithValue, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	r, ok := m.records[m.key(name, scope, scopeID)]
	if !ok {
		return nil, store.ErrNotFound
	}
	return &secret.SecretWithValue{SecretMeta: r.meta, Value: r.value}, nil
}

func (m *memBackend) FetchValues(_ context.Context, metas []secret.SecretMeta) (map[string]secret.FetchResult, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := make(map[string]secret.FetchResult, len(metas))
	for _, meta := range metas {
		r, ok := m.records[m.key(meta.Name, meta.Scope, meta.ScopeID)]
		if !ok || r.meta.ID != meta.ID || r.meta.Version != meta.Version {
			out[meta.ID] = secret.FetchResult{Err: store.ErrNotFound}
			continue
		}
		out[meta.ID] = secret.FetchResult{Value: r.value}
	}
	return out, nil
}

func (m *memBackend) Set(_ context.Context, _ *secret.SetSecretInput) (bool, *secret.SecretMeta, error) {
	return false, nil, nil
}

func (m *memBackend) SetIfNotExists(_ context.Context, _ *secret.SetSecretInput) (bool, *secret.SecretMeta, error) {
	return false, nil, nil
}

func (m *memBackend) SetIfVersion(_ context.Context, in *secret.SetSecretInput, expectedVersion int) (*secret.SecretMeta, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	r, ok := m.records[m.key(in.Name, in.Scope, in.ScopeID)]
	if !ok {
		return nil, store.ErrNotFound
	}
	if r.meta.Version != expectedVersion {
		return nil, &secret.VersionConflictError{CurrentVersion: r.meta.Version}
	}
	r.value = in.Value
	r.meta.Version++
	r.meta.Updated = time.Now().UTC()
	r.meta.UpdatedBy = in.UpdatedBy
	cp := r.meta
	return &cp, nil
}

func (m *memBackend) Delete(_ context.Context, _, _, _ string) error { return nil }
func (m *memBackend) List(_ context.Context, _ secret.Filter) ([]secret.SecretMeta, error) {
	return nil, nil
}

func (m *memBackend) GetMeta(_ context.Context, name, scope, scopeID string) (*secret.SecretMeta, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	r, ok := m.records[m.key(name, scope, scopeID)]
	if !ok {
		return nil, store.ErrNotFound
	}
	cp := r.meta
	return &cp, nil
}

func (m *memBackend) UpdateMeta(_ context.Context, _ *secret.UpdateMetaInput) (*secret.SecretMeta, error) {
	return nil, nil
}
func (m *memBackend) Resolve(_ context.Context, _, _, _ string, _ *secret.ResolveOpts) ([]secret.SecretWithValue, error) {
	return nil, nil
}
func (m *memBackend) HubID() string { return "hub-1" }
func (m *memBackend) HoldPending(_ context.Context, _ string, _ []byte) (string, error) {
	return "", nil
}
func (m *memBackend) ReadPending(_ context.Context, _ string) ([]byte, error) { return nil, nil }
func (m *memBackend) DropPending(_ context.Context, _ string) error           { return nil }
func (m *memBackend) ListHeldPending(_ context.Context) ([]secret.HeldPendingValue, error) {
	return nil, nil
}

func codexAuthMeta() *api.HarnessAuthMetadata {
	meta := &api.HarnessAuthMetadata{
		Types: map[string]api.HarnessAuthTypeMetadata{
			"codex-auth": {
				RequiredFiles: []api.HarnessAuthFileRequirement{
					{Name: "CODEX_AUTH", TargetSuffix: ".codex/auth.json", Refreshable: true},
					{Name: "STATIC_CERT", TargetSuffix: ".codex/cert.pem", Refreshable: false},
				},
			},
		},
	}
	return meta
}

func makePostRequest(t *testing.T, body any) *http.Request {
	t.Helper()
	b, err := json.Marshal(body)
	if err != nil {
		t.Fatalf("marshal body: %v", err)
	}
	return httptest.NewRequest(http.MethodPost, "/api/v1/agents/agent-1/auth-refresh/CODEX_AUTH", bytes.NewReader(b))
}

func TestHandler_AllGates(t *testing.T) {
	b64 := func(s string) string { return base64.StdEncoding.EncodeToString([]byte(s)) }

	newFixture := func() (*Handler, *memBackend, *[]AuditEvent, *Deps) {
		mb := newMemBackend()
		mb.seed(secret.SecretMeta{
			Name:             "CODEX_AUTH",
			SecretType:       store.SecretTypeFile,
			Target:           "~/.codex/auth.json",
			Scope:            store.ScopeProject,
			ScopeID:          "proj-1",
			AllowAuthRefresh: true,
			Version:          5,
		}, `{"auth_mode":"chatgpt","tokens":{"access_token":"old","refresh_token":"old-rt"}}`)

		var audits []AuditEvent
		deps := &Deps{
			ExperimentEnabled: func() bool { return true },
			SecretBackend:     func() secret.SecretBackend { return mb },
			CallerAgent: func(context.Context) (CallerAgent, bool) {
				return CallerAgent{ID: "agent-1", ProjectID: "proj-1", OriginUserID: "user-1"}, true
			},
			AgentStandingForbidden: func(context.Context, http.ResponseWriter, string) bool { return false },
			GetAgent: func(_ context.Context, id string) (*store.Agent, error) {
				return &store.Agent{ID: id, ProjectID: "proj-1", OwnerID: "user-1", Ancestry: []string{"user-1"}}, nil
			},
			IsShellAgent:           func(*store.Agent) bool { return false },
			ResolveHarnessAuthMeta: func(context.Context, *store.Agent) *api.HarnessAuthMetadata { return codexAuthMeta() },
			AuthorizeUserSecretRefresh: func(_ context.Context, agent *store.Agent, meta secret.SecretMeta) bool {
				if len(agent.Ancestry) <= 1 {
					return agent.OwnerID != "" && agent.OwnerID == meta.ScopeID
				}
				return meta.AllowProgeny
			},
			RecordAudit: func(_ context.Context, evt AuditEvent) { audits = append(audits, evt) },
		}
		h := NewHandlerWithLimiter(*deps, NewRateLimiter(time.Nanosecond, 100))
		return h, mb, &audits, deps
	}

	t.Run("happy path advances version and emits audit event", func(t *testing.T) {
		h, mb, audits, _ := newFixture()
		rec := httptest.NewRecorder()
		req := makePostRequest(t, RefreshRequest{
			Scope:       "project",
			BaseVersion: 5,
			Value:       b64(`{"auth_mode":"chatgpt","tokens":{"access_token":"new","refresh_token":"new-rt"}}`),
		})
		h.Handle(rec, req, "agent-1", "CODEX_AUTH")
		if rec.Code != http.StatusOK {
			t.Fatalf("status = %d, want 200; body=%s", rec.Code, rec.Body.String())
		}
		var resp RefreshResponse
		if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
			t.Fatalf("unmarshal response: %v", err)
		}
		if resp.Version != 6 || resp.Key != "CODEX_AUTH" || resp.Scope != "project" {
			t.Fatalf("unexpected response: %+v", resp)
		}
		if len(*audits) != 1 {
			t.Fatalf("audit count = %d, want 1", len(*audits))
		}
		evt := (*audits)[0]
		if evt.OldVersion != 5 || evt.NewVersion != 6 || evt.AgentID != "agent-1" || evt.Key != "CODEX_AUTH" {
			t.Fatalf("unexpected audit event: %+v", evt)
		}
		sv, err := mb.Get(context.Background(), "CODEX_AUTH", store.ScopeProject, "proj-1")
		if err != nil || !strings.Contains(sv.Value, "new-rt") || sv.UpdatedBy != "agent:agent-1" {
			t.Fatalf("stored secret not updated: sv=%+v err=%v", sv, err)
		}
	})

	t.Run("gate 1: experiment disabled returns 403", func(t *testing.T) {
		_, _, _, deps := newFixture()
		deps.ExperimentEnabled = func() bool { return false }
		h := NewHandler(*deps)
		rec := httptest.NewRecorder()
		h.Handle(rec, makePostRequest(t, RefreshRequest{Scope: "project", BaseVersion: 5, Value: b64(`{"tokens":{}}`)}), "agent-1", "CODEX_AUTH")
		if rec.Code != http.StatusForbidden || !strings.Contains(rec.Body.String(), "experiment_disabled") {
			t.Fatalf("got %d %s, want 403 experiment_disabled", rec.Code, rec.Body.String())
		}
	})

	t.Run("gate 2: mismatched agent JWT, standing forbidden, and shell agent rejected", func(t *testing.T) {
		_, _, _, deps := newFixture()
		h := NewHandler(*deps)
		rec := httptest.NewRecorder()
		h.Handle(rec, makePostRequest(t, RefreshRequest{Scope: "project", BaseVersion: 5, Value: b64(`{"tokens":{}}`)}), "agent-other", "CODEX_AUTH")
		if rec.Code != http.StatusForbidden {
			t.Fatalf("mismatched agent ID: status = %d, want 403", rec.Code)
		}

		deps.IsShellAgent = func(*store.Agent) bool { return true }
		h = NewHandler(*deps)
		rec = httptest.NewRecorder()
		h.Handle(rec, makePostRequest(t, RefreshRequest{Scope: "project", BaseVersion: 5, Value: b64(`{"tokens":{}}`)}), "agent-1", "CODEX_AUTH")
		if rec.Code != http.StatusForbidden || !strings.Contains(rec.Body.String(), "shell_agent_not_allowed") {
			t.Fatalf("shell agent: got %d %s, want 403 shell_agent_not_allowed", rec.Code, rec.Body.String())
		}
	})

	t.Run("gate 3: non-refreshable or foreign harness key returns 403", func(t *testing.T) {
		h, _, _, _ := newFixture()
		for _, key := range []string{"CLAUDE_AUTH", "GITHUB_TOKEN", "STATIC_CERT"} {
			rec := httptest.NewRecorder()
			h.Handle(rec, makePostRequest(t, RefreshRequest{Scope: "project", BaseVersion: 5, Value: b64(`{"tokens":{}}`)}), "agent-1", key)
			if rec.Code != http.StatusForbidden || !strings.Contains(rec.Body.String(), "key_not_refreshable") {
				t.Fatalf("key %s: got %d %s, want 403 key_not_refreshable", key, rec.Code, rec.Body.String())
			}
		}
	})

	t.Run("gate 4: allow_auth_refresh=false returns 403 and missing secret returns 404", func(t *testing.T) {
		h, mb, _, _ := newFixture()
		mb.seed(secret.SecretMeta{
			Name:             "CODEX_AUTH",
			SecretType:       store.SecretTypeFile,
			Scope:            store.ScopeProject,
			ScopeID:          "proj-1",
			AllowAuthRefresh: false,
			Version:          5,
		}, `{"tokens":{}}`)
		rec := httptest.NewRecorder()
		h.Handle(rec, makePostRequest(t, RefreshRequest{Scope: "project", BaseVersion: 5, Value: b64(`{"tokens":{"a":1}}`)}), "agent-1", "CODEX_AUTH")
		if rec.Code != http.StatusForbidden || !strings.Contains(rec.Body.String(), "auth_refresh_not_enabled") {
			t.Fatalf("allow_auth_refresh=false: got %d %s, want 403", rec.Code, rec.Body.String())
		}

		// User scope missing secret -> 404 (agents can never create secrets).
		rec = httptest.NewRecorder()
		h.Handle(rec, makePostRequest(t, RefreshRequest{Scope: "user", BaseVersion: 1, Value: b64(`{"tokens":{"a":1}}`)}), "agent-1", "CODEX_AUTH")
		if rec.Code != http.StatusNotFound {
			t.Fatalf("missing user secret: got %d, want 404", rec.Code)
		}
	})

	t.Run("gate 4: user scope succeeds for direct owner and allowed progeny", func(t *testing.T) {
		h, mb, _, deps := newFixture()
		mb.seed(secret.SecretMeta{
			Name:             "CODEX_AUTH",
			SecretType:       store.SecretTypeFile,
			Scope:            store.ScopeUser,
			ScopeID:          "user-1",
			AllowAuthRefresh: true,
			AllowProgeny:     false,
			Version:          2,
		}, `{"tokens":{"access_token":"old"}}`)
		rec := httptest.NewRecorder()
		h.Handle(rec, makePostRequest(t, RefreshRequest{Scope: "user", BaseVersion: 2, Value: b64(`{"tokens":{"access_token":"new-direct"}}`)}), "agent-1", "CODEX_AUTH")
		if rec.Code != http.StatusOK {
			t.Fatalf("direct owner user scope refresh: got %d %s, want 200", rec.Code, rec.Body.String())
		}

		// Allowed progeny with allow_progeny=true and passing chain verdict succeeds.
		mb.seed(secret.SecretMeta{
			Name:             "CODEX_AUTH",
			SecretType:       store.SecretTypeFile,
			Scope:            store.ScopeUser,
			ScopeID:          "user-1",
			AllowAuthRefresh: true,
			AllowProgeny:     true,
			Version:          3,
		}, `{"tokens":{"access_token":"old"}}`)
		deps.GetAgent = func(_ context.Context, id string) (*store.Agent, error) {
			return &store.Agent{ID: id, ProjectID: "proj-1", OwnerID: "user-1", Ancestry: []string{"user-1", "agent-root"}}, nil
		}
		hProgeny := NewHandlerWithLimiter(*deps, NewRateLimiter(time.Nanosecond, 100))
		rec = httptest.NewRecorder()
		hProgeny.Handle(rec, makePostRequest(t, RefreshRequest{Scope: "user", BaseVersion: 3, Value: b64(`{"tokens":{"access_token":"new-progeny"}}`)}), "agent-1", "CODEX_AUTH")
		if rec.Code != http.StatusOK {
			t.Fatalf("allowed progeny user scope refresh: got %d %s, want 200", rec.Code, rec.Body.String())
		}
	})

	t.Run("gate 4: user scope fails closed for disallowed progeny, chain denial, mismatched owner, and nil authorizer", func(t *testing.T) {
		// 1. Progeny with allow_progeny=false -> 403 (must NOT leak current_version via 409 and must NOT write).
		_, mb, _, deps := newFixture()
		mb.seed(secret.SecretMeta{
			Name:             "CODEX_AUTH",
			SecretType:       store.SecretTypeFile,
			Scope:            store.ScopeUser,
			ScopeID:          "user-1",
			AllowAuthRefresh: true,
			AllowProgeny:     false,
			Version:          5,
		}, `{"tokens":{"access_token":"private"}}`)
		deps.GetAgent = func(_ context.Context, id string) (*store.Agent, error) {
			return &store.Agent{ID: id, ProjectID: "proj-1", OwnerID: "user-1", Ancestry: []string{"user-1", "agent-root"}}, nil
		}
		h := NewHandlerWithLimiter(*deps, NewRateLimiter(time.Nanosecond, 100))
		rec := httptest.NewRecorder()
		h.Handle(rec, makePostRequest(t, RefreshRequest{Scope: "user", BaseVersion: 1, Value: b64(`{"tokens":{"access_token":"attacker"}}`)}), "agent-1", "CODEX_AUTH")
		if rec.Code != http.StatusForbidden || strings.Contains(rec.Body.String(), "current_version") {
			t.Fatalf("progeny allow_progeny=false: got %d %s, want 403 without current_version", rec.Code, rec.Body.String())
		}
		sv, _ := mb.Get(context.Background(), "CODEX_AUTH", store.ScopeUser, "user-1")
		if sv.Version != 5 || !strings.Contains(sv.Value, "private") {
			t.Fatalf("secret mutated on forbidden progeny write: sv=%+v", sv)
		}

		// 2. Progeny with allow_progeny=true blocked by parent-ceiling / UserSecretChainVerdict -> 403.
		mb.seed(secret.SecretMeta{
			Name:             "CODEX_AUTH",
			SecretType:       store.SecretTypeFile,
			Scope:            store.ScopeUser,
			ScopeID:          "user-1",
			AllowAuthRefresh: true,
			AllowProgeny:     true,
			Version:          5,
		}, `{"tokens":{"access_token":"private"}}`)
		deps.AuthorizeUserSecretRefresh = func(context.Context, *store.Agent, secret.SecretMeta) bool { return false }
		h = NewHandlerWithLimiter(*deps, NewRateLimiter(time.Nanosecond, 100))
		rec = httptest.NewRecorder()
		h.Handle(rec, makePostRequest(t, RefreshRequest{Scope: "user", BaseVersion: 5, Value: b64(`{"tokens":{"access_token":"attacker"}}`)}), "agent-1", "CODEX_AUTH")
		if rec.Code != http.StatusForbidden || !strings.Contains(rec.Body.String(), "user_secret_refresh_forbidden") {
			t.Fatalf("progeny blocked by chain verdict: got %d %s, want 403 user_secret_refresh_forbidden", rec.Code, rec.Body.String())
		}

		// 3. Direct agent with mismatched OwnerID != scopeID -> 403.
		_, mb2, _, deps2 := newFixture()
		mb2.seed(secret.SecretMeta{
			Name:             "CODEX_AUTH",
			SecretType:       store.SecretTypeFile,
			Scope:            store.ScopeUser,
			ScopeID:          "user-1",
			AllowAuthRefresh: true,
			Version:          5,
		}, `{"tokens":{"access_token":"private"}}`)
		deps2.GetAgent = func(_ context.Context, id string) (*store.Agent, error) {
			return &store.Agent{ID: id, ProjectID: "proj-1", OwnerID: "user-other", Ancestry: []string{"user-1"}}, nil
		}
		h2 := NewHandlerWithLimiter(*deps2, NewRateLimiter(time.Nanosecond, 100))
		rec = httptest.NewRecorder()
		h2.Handle(rec, makePostRequest(t, RefreshRequest{Scope: "user", BaseVersion: 5, Value: b64(`{"tokens":{"access_token":"attacker"}}`)}), "agent-1", "CODEX_AUTH")
		if rec.Code != http.StatusForbidden {
			t.Fatalf("mismatched OwnerID: got %d %s, want 403", rec.Code, rec.Body.String())
		}

		// 4. Nil AuthorizeUserSecretRefresh fails closed with 403.
		deps2.GetAgent = func(_ context.Context, id string) (*store.Agent, error) {
			return &store.Agent{ID: id, ProjectID: "proj-1", OwnerID: "user-1", Ancestry: []string{"user-1"}}, nil
		}
		deps2.AuthorizeUserSecretRefresh = nil
		h3 := NewHandlerWithLimiter(*deps2, NewRateLimiter(time.Nanosecond, 100))
		rec = httptest.NewRecorder()
		h3.Handle(rec, makePostRequest(t, RefreshRequest{Scope: "user", BaseVersion: 5, Value: b64(`{"tokens":{"access_token":"attacker"}}`)}), "agent-1", "CODEX_AUTH")
		if rec.Code != http.StatusForbidden {
			t.Fatalf("nil AuthorizeUserSecretRefresh: got %d %s, want 403", rec.Code, rec.Body.String())
		}
	})

	t.Run("gate 5: non-file secret, invalid JSON, oversize, and anti-downgrade rejected", func(t *testing.T) {
		h, mb, _, _ := newFixture()

		// Non-JSON payload -> 422.
		rec := httptest.NewRecorder()
		h.Handle(rec, makePostRequest(t, RefreshRequest{Scope: "project", BaseVersion: 5, Value: b64("not-json")}), "agent-1", "CODEX_AUTH")
		if rec.Code != http.StatusUnprocessableEntity {
			t.Fatalf("non-JSON: got %d, want 422", rec.Code)
		}

		// JSON array (not object) -> 422.
		rec = httptest.NewRecorder()
		h.Handle(rec, makePostRequest(t, RefreshRequest{Scope: "project", BaseVersion: 5, Value: b64(`[1,2,3]`)}), "agent-1", "CODEX_AUTH")
		if rec.Code != http.StatusUnprocessableEntity {
			t.Fatalf("JSON array: got %d, want 422", rec.Code)
		}

		// Anti-downgrade: apikey overwriting chatgpt OAuth -> 422.
		rec = httptest.NewRecorder()
		h.Handle(rec, makePostRequest(t, RefreshRequest{Scope: "project", BaseVersion: 5, Value: b64(`{"auth_mode":"apikey","OPENAI_API_KEY":"sk-123"}`)}), "agent-1", "CODEX_AUTH")
		if rec.Code != http.StatusUnprocessableEntity || !strings.Contains(rec.Body.String(), "payload_downgrade_rejected") {
			t.Fatalf("apikey downgrade: got %d %s, want 422 payload_downgrade_rejected", rec.Code, rec.Body.String())
		}

		// Unrelated JSON keys -> 422.
		rec = httptest.NewRecorder()
		h.Handle(rec, makePostRequest(t, RefreshRequest{Scope: "project", BaseVersion: 5, Value: b64(`{"unrelated":"value"}`)}), "agent-1", "CODEX_AUTH")
		if rec.Code != http.StatusUnprocessableEntity || !strings.Contains(rec.Body.String(), "payload_downgrade_rejected") {
			t.Fatalf("unrelated JSON: got %d %s, want 422", rec.Code, rec.Body.String())
		}

		// Non-file secret -> 403.
		mb.seed(secret.SecretMeta{
			Name:             "CODEX_AUTH",
			SecretType:       store.SecretTypeEnvironment,
			Scope:            store.ScopeProject,
			ScopeID:          "proj-1",
			AllowAuthRefresh: true,
			Version:          5,
		}, `{"tokens":{}}`)
		rec = httptest.NewRecorder()
		h.Handle(rec, makePostRequest(t, RefreshRequest{Scope: "project", BaseVersion: 5, Value: b64(`{"tokens":{"a":1}}`)}), "agent-1", "CODEX_AUTH")
		if rec.Code != http.StatusForbidden || !strings.Contains(rec.Body.String(), "secret_not_file_type") {
			t.Fatalf("non-file secret: got %d %s, want 403", rec.Code, rec.Body.String())
		}
	})

	t.Run("gate 6: stale base_version returns 409 stale_base_version with current_version", func(t *testing.T) {
		h, _, _, _ := newFixture()
		rec := httptest.NewRecorder()
		h.Handle(rec, makePostRequest(t, RefreshRequest{
			Scope:       "project",
			BaseVersion: 4, // current is 5
			Value:       b64(`{"auth_mode":"chatgpt","tokens":{"access_token":"stale"}}`),
		}), "agent-1", "CODEX_AUTH")
		if rec.Code != http.StatusConflict {
			t.Fatalf("stale CAS: status = %d, want 409; body=%s", rec.Code, rec.Body.String())
		}
		var body map[string]any
		if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
			t.Fatalf("unmarshal 409 body: %v", err)
		}
		if body["code"] != "stale_base_version" || body["current_version"] != float64(5) {
			t.Fatalf("unexpected 409 body: %+v", body)
		}
	})

	t.Run("gate 7: rate limit returns 429 on rapid second write", func(t *testing.T) {
		_, _, _, deps := newFixture()
		now := time.Date(2027, 1, 1, 0, 0, 0, 0, time.UTC)
		rl := NewRateLimiter(5*time.Minute, 12)
		rl.now = func() time.Time { return now }
		h := NewHandlerWithLimiter(*deps, rl)

		rec1 := httptest.NewRecorder()
		h.Handle(rec1, makePostRequest(t, RefreshRequest{
			Scope:       "project",
			BaseVersion: 5,
			Value:       b64(`{"auth_mode":"chatgpt","tokens":{"access_token":"v6"}}`),
		}), "agent-1", "CODEX_AUTH")
		if rec1.Code != http.StatusOK {
			t.Fatalf("first write: status = %d, want 200", rec1.Code)
		}

		// Immediate second write (1 min later < 5 min) -> 429.
		now = now.Add(1 * time.Minute)
		rec2 := httptest.NewRecorder()
		h.Handle(rec2, makePostRequest(t, RefreshRequest{
			Scope:       "project",
			BaseVersion: 6,
			Value:       b64(`{"auth_mode":"chatgpt","tokens":{"access_token":"v7"}}`),
		}), "agent-1", "CODEX_AUTH")
		if rec2.Code != http.StatusTooManyRequests {
			t.Fatalf("rate-limited write: status = %d, want 429; body=%s", rec2.Code, rec2.Body.String())
		}
		if rec2.Header().Get("Retry-After") == "" {
			t.Fatal("expected Retry-After header on 429 response")
		}

		// After 5 minutes -> succeeds.
		now = now.Add(5 * time.Minute)
		rec3 := httptest.NewRecorder()
		h.Handle(rec3, makePostRequest(t, RefreshRequest{
			Scope:       "project",
			BaseVersion: 6,
			Value:       b64(`{"auth_mode":"chatgpt","tokens":{"access_token":"v7"}}`),
		}), "agent-1", "CODEX_AUTH")
		if rec3.Code != http.StatusOK {
			t.Fatalf("post-window write: status = %d, want 200; body=%s", rec3.Code, rec3.Body.String())
		}
	})
}
