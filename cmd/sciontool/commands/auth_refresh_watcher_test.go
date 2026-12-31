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

package commands

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/api"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/authrefresh"
	"github.com/GoogleCloudPlatform/scion/pkg/sciontool/hub"
	"github.com/GoogleCloudPlatform/scion/pkg/secret"
	"github.com/GoogleCloudPlatform/scion/pkg/stagedsecrets"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
)

// e2eSecretBackend is a thread-safe in-memory CAS SecretBackend for driving
// authrefresh.Handler end-to-end with real HTTP clients in sciontool tests.
type e2eSecretBackend struct {
	mu      sync.Mutex
	records map[string]*e2eSecretRow
}

type e2eSecretRow struct {
	meta  secret.SecretMeta
	value string
}

func newE2ESecretBackend() *e2eSecretBackend {
	return &e2eSecretBackend{records: make(map[string]*e2eSecretRow)}
}

func (b *e2eSecretBackend) key(name, scope, scopeID string) string {
	return scope + ":" + scopeID + ":" + name
}

func (b *e2eSecretBackend) seed(meta secret.SecretMeta, val string) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if meta.ID == "" {
		meta.ID = "id-" + b.key(meta.Name, meta.Scope, meta.ScopeID)
	}
	meta.Updated = time.Now().UTC()
	b.records[b.key(meta.Name, meta.Scope, meta.ScopeID)] = &e2eSecretRow{meta: meta, value: val}
}

func (b *e2eSecretBackend) humanRotate(name, scope, scopeID, val string) secret.SecretMeta {
	b.mu.Lock()
	defer b.mu.Unlock()
	r := b.records[b.key(name, scope, scopeID)]
	r.value = val
	r.meta.Version++
	r.meta.Updated = time.Now().UTC()
	r.meta.UpdatedBy = "user:human"
	return r.meta
}

func (b *e2eSecretBackend) Get(_ context.Context, name, scope, scopeID string) (*secret.SecretWithValue, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	r, ok := b.records[b.key(name, scope, scopeID)]
	if !ok {
		return nil, store.ErrNotFound
	}
	return &secret.SecretWithValue{SecretMeta: r.meta, Value: r.value}, nil
}

func (b *e2eSecretBackend) FetchValues(_ context.Context, metas []secret.SecretMeta) (map[string]secret.FetchResult, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	out := make(map[string]secret.FetchResult, len(metas))
	for _, m := range metas {
		r, ok := b.records[b.key(m.Name, m.Scope, m.ScopeID)]
		if !ok || r.meta.ID != m.ID || r.meta.Version != m.Version {
			out[m.ID] = secret.FetchResult{Err: store.ErrNotFound}
			continue
		}
		out[m.ID] = secret.FetchResult{Value: r.value}
	}
	return out, nil
}

func (b *e2eSecretBackend) Set(_ context.Context, _ *secret.SetSecretInput) (bool, *secret.SecretMeta, error) {
	return false, nil, nil
}
func (b *e2eSecretBackend) SetIfNotExists(_ context.Context, _ *secret.SetSecretInput) (bool, *secret.SecretMeta, error) {
	return false, nil, nil
}
func (b *e2eSecretBackend) SetIfVersion(_ context.Context, in *secret.SetSecretInput, expectedVersion int) (*secret.SecretMeta, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	r, ok := b.records[b.key(in.Name, in.Scope, in.ScopeID)]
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
func (b *e2eSecretBackend) Delete(_ context.Context, _, _, _ string) error { return nil }
func (b *e2eSecretBackend) List(_ context.Context, _ secret.Filter) ([]secret.SecretMeta, error) {
	return nil, nil
}
func (b *e2eSecretBackend) GetMeta(_ context.Context, name, scope, scopeID string) (*secret.SecretMeta, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	r, ok := b.records[b.key(name, scope, scopeID)]
	if !ok {
		return nil, store.ErrNotFound
	}
	cp := r.meta
	return &cp, nil
}
func (b *e2eSecretBackend) UpdateMeta(_ context.Context, _ *secret.UpdateMetaInput) (*secret.SecretMeta, error) {
	return nil, nil
}
func (b *e2eSecretBackend) Resolve(_ context.Context, _, _, _ string, _ *secret.ResolveOpts) ([]secret.SecretWithValue, error) {
	return nil, nil
}
func (b *e2eSecretBackend) HubID() string { return "hub-e2e" }
func (b *e2eSecretBackend) HoldPending(_ context.Context, _ string, _ []byte) (string, error) {
	return "", nil
}
func (b *e2eSecretBackend) ReadPending(_ context.Context, _ string) ([]byte, error) { return nil, nil }
func (b *e2eSecretBackend) DropPending(_ context.Context, _ string) error           { return nil }
func (b *e2eSecretBackend) ListHeldPending(_ context.Context) ([]secret.HeldPendingValue, error) {
	return nil, nil
}

// TestAuthRefreshWatcher_TwoConcurrentAgentsAndHumanRotation exercises the
// complete Layer 2 CAS lifecycle end-to-end over HTTP:
//  1. Agent A and Agent B both start from Hub secret v5.
//  2. Agent A refreshes ~/.codex/auth.json -> advances Hub v5 -> v6 and persists base_version=6.
//  3. Agent B refreshes its ~/.codex/auth.json -> receives 409 stale_base_version and pauses.
//  4. Human rotates Hub secret v6 -> v7; on next resume both agents receive fresh base_version=7.
func TestAuthRefreshWatcher_TwoConcurrentAgentsAndHumanRotation(t *testing.T) {
	// Use a 0700 self-owned temp root so dirfd trusted-chain checks succeed.
	homeParent, err := os.MkdirTemp("", "auth-refresh-e2e-*")
	if err != nil {
		t.Fatalf("MkdirTemp: %v", err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(homeParent) })
	if err := os.Chmod(homeParent, 0700); err != nil {
		t.Fatalf("Chmod: %v", err)
	}
	homeA := filepath.Join(homeParent, "agent-a")
	homeB := filepath.Join(homeParent, "agent-b")
	if err := os.MkdirAll(homeA, 0700); err != nil {
		t.Fatalf("mkdir homeA: %v", err)
	}
	if err := os.MkdirAll(homeB, 0700); err != nil {
		t.Fatalf("mkdir homeB: %v", err)
	}

	backend := newE2ESecretBackend()
	v5Payload := `{"auth_mode":"chatgpt","tokens":{"access_token":"tok-v5","refresh_token":"rt-v5"}}`
	backend.seed(secret.SecretMeta{
		Name:             "CODEX_AUTH",
		SecretType:       store.SecretTypeFile,
		Target:           "~/.codex/auth.json",
		Scope:            store.ScopeProject,
		ScopeID:          "proj-1",
		AllowAuthRefresh: true,
		Version:          5,
	}, v5Payload)

	codexMeta := &api.HarnessAuthMetadata{
		Types: map[string]api.HarnessAuthTypeMetadata{
			"codex-auth": {
				RequiredFiles: []api.HarnessAuthFileRequirement{
					{Name: "CODEX_AUTH", TargetSuffix: ".codex/auth.json", Refreshable: true},
				},
			},
		},
	}

	var totalPosts atomic.Int32
	var audits []authrefresh.AuditEvent
	var auditMu sync.Mutex

	handler := authrefresh.NewHandlerWithLimiter(authrefresh.Deps{
		ExperimentEnabled: func() bool { return true },
		SecretBackend:     func() secret.SecretBackend { return backend },
		CallerAgent: func(ctx context.Context) (authrefresh.CallerAgent, bool) {
			agentID, _ := ctx.Value(ctxKeyAgentID{}).(string)
			if agentID == "" {
				return authrefresh.CallerAgent{}, false
			}
			return authrefresh.CallerAgent{ID: agentID, ProjectID: "proj-1"}, true
		},
		AgentStandingForbidden: func(context.Context, http.ResponseWriter, string) bool { return false },
		GetAgent: func(_ context.Context, id string) (*store.Agent, error) {
			return &store.Agent{ID: id, ProjectID: "proj-1"}, nil
		},
		IsShellAgent:           func(*store.Agent) bool { return false },
		ResolveHarnessAuthMeta: func(context.Context, *store.Agent) *api.HarnessAuthMetadata { return codexMeta },
		RecordAudit: func(_ context.Context, evt authrefresh.AuditEvent) {
			auditMu.Lock()
			audits = append(audits, evt)
			auditMu.Unlock()
		},
	}, authrefresh.NewRateLimiter(time.Nanosecond, 100))

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		totalPosts.Add(1)
		// Parse /api/v1/agents/{id}/auth-refresh/{key}
		parts := strings.Split(strings.TrimPrefix(r.URL.Path, "/api/v1/agents/"), "/")
		if len(parts) != 3 || parts[1] != "auth-refresh" {
			http.NotFound(w, r)
			return
		}
		tok := r.Header.Get("X-Scion-Agent-Token")
		if tok == "" {
			tok = strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
		}
		ctx := context.WithValue(r.Context(), ctxKeyAgentID{}, tok)
		handler.Handle(w, r.WithContext(ctx), parts[0], parts[2])
	}))
	defer srv.Close()

	// Helper to stage a secret version into an agent home and seed watcher state.
	stageAndSeed := func(home, agentID string, ver int, payload string) *authRefreshWatcher {
		target := filepath.Join(home, ".codex", "auth.json")
		staged := &stagedsecrets.Staged{
			FileSecrets: []stagedsecrets.FileSecret{{
				Name:             "CODEX_AUTH",
				Target:           target,
				Value:            base64.StdEncoding.EncodeToString([]byte(payload)),
				UpdatedAt:        time.Now().UTC(),
				RefreshWriteback: true,
				Version:          ver,
				Scope:            "project",
			}},
		}
		if err := stagedsecrets.Write(home, staged); err != nil {
			t.Fatalf("stagedsecrets.Write(%s): %v", agentID, err)
		}
		seedAuthRefreshState(home, staged, 0, 0)
		client := hub.NewClientWithConfig(srv.URL, agentID, agentID) // token == agentID in test server
		w := newAuthRefreshWatcher(home, client, 0, 0)
		if w == nil {
			t.Fatalf("newAuthRefreshWatcher(%s) returned nil", agentID)
		}
		return w
	}

	watcherA := stageAndSeed(homeA, "agent-a", 5, v5Payload)
	watcherB := stageAndSeed(homeB, "agent-b", 5, v5Payload)

	// No change yet -> CheckOnce should not POST.
	watcherA.CheckOnce(context.Background())
	if got := totalPosts.Load(); got != 0 {
		t.Fatalf("expected 0 POSTs before file change, got %d", got)
	}

	// Agent A refreshes ~/.codex/auth.json -> advances Hub v5 -> v6.
	v6Payload := `{"auth_mode":"chatgpt","tokens":{"access_token":"tok-v6-A","refresh_token":"rt-v6-A"}}`
	targetA := filepath.Join(homeA, ".codex", "auth.json")
	if err := os.WriteFile(targetA, []byte(v6Payload), 0600); err != nil {
		t.Fatalf("write targetA: %v", err)
	}
	watcherA.CheckOnce(context.Background())

	sv, err := backend.Get(context.Background(), "CODEX_AUTH", store.ScopeProject, "proj-1")
	if err != nil {
		t.Fatalf("backend.Get: %v", err)
	}
	if sv.Version != 6 || sv.Value != v6Payload {
		t.Fatalf("after Agent A refresh: version=%d val=%q, want 6 / v6Payload", sv.Version, sv.Value)
	}
	stateA, err := loadAuthRefreshState(homeA)
	if err != nil || len(stateA.Targets) != 1 || stateA.Targets[0].BaseVersion != 6 || stateA.Targets[0].Paused {
		t.Fatalf("persisted stateA = %+v (err=%v), want base_version=6 paused=false", stateA, err)
	}

	// Agent B refreshes its ~/.codex/auth.json from v5 -> receives 409 stale_base_version and pauses.
	v6BPayload := `{"auth_mode":"chatgpt","tokens":{"access_token":"tok-v6-B","refresh_token":"rt-v6-B"}}`
	targetB := filepath.Join(homeB, ".codex", "auth.json")
	if err := os.WriteFile(targetB, []byte(v6BPayload), 0600); err != nil {
		t.Fatalf("write targetB: %v", err)
	}
	watcherB.CheckOnce(context.Background())

	// Hub must still hold Agent A's v6 payload (no clobber!).
	sv, _ = backend.Get(context.Background(), "CODEX_AUTH", store.ScopeProject, "proj-1")
	if sv.Version != 6 || sv.Value != v6Payload {
		t.Fatalf("after Agent B conflict: version=%d val=%q, want 6 / v6Payload", sv.Version, sv.Value)
	}
	stateB, err := loadAuthRefreshState(homeB)
	if err != nil || len(stateB.Targets) != 1 || !stateB.Targets[0].Paused {
		t.Fatalf("persisted stateB = %+v (err=%v), want paused=true", stateB, err)
	}

	// Subsequent CheckOnce on paused Agent B must NOT POST.
	postsBefore := totalPosts.Load()
	watcherB.CheckOnce(context.Background())
	if totalPosts.Load() != postsBefore {
		t.Fatalf("paused Agent B unexpectedly made another POST")
	}

	// Human rotates Hub secret v6 -> v7; on next resume Agent B gets fresh v7 and unpauses.
	v7Payload := `{"auth_mode":"chatgpt","tokens":{"access_token":"tok-v7-human","refresh_token":"rt-v7-human"}}`
	m7 := backend.humanRotate("CODEX_AUTH", store.ScopeProject, "proj-1", v7Payload)
	if m7.Version != 7 {
		t.Fatalf("humanRotate version = %d, want 7", m7.Version)
	}

	watcherBResumed := stageAndSeed(homeB, "agent-b", 7, v7Payload)
	gotDiskB, err := os.ReadFile(targetB)
	if err != nil || string(gotDiskB) != v7Payload {
		t.Fatalf("resumed Agent B disk file = %q (err=%v), want v7Payload", string(gotDiskB), err)
	}
	stateBResumed, err := loadAuthRefreshState(homeB)
	if err != nil || stateBResumed.Targets[0].BaseVersion != 7 || stateBResumed.Targets[0].Paused {
		t.Fatalf("resumed stateB = %+v (err=%v), want base_version=7 paused=false", stateBResumed, err)
	}

	// Agent B can now advance v7 -> v8!
	v8Payload := `{"auth_mode":"chatgpt","tokens":{"access_token":"tok-v8-B","refresh_token":"rt-v8-B"}}`
	if err := os.WriteFile(targetB, []byte(v8Payload), 0600); err != nil {
		t.Fatalf("write targetB v8: %v", err)
	}
	watcherBResumed.CheckOnce(context.Background())
	sv, _ = backend.Get(context.Background(), "CODEX_AUTH", store.ScopeProject, "proj-1")
	if sv.Version != 8 || sv.Value != v8Payload {
		t.Fatalf("after resumed Agent B refresh: version=%d val=%q, want 8 / v8Payload", sv.Version, sv.Value)
	}

	auditMu.Lock()
	defer auditMu.Unlock()
	if len(audits) != 2 {
		t.Fatalf("audit count = %d, want 2 (v5->v6 and v7->v8)", len(audits))
	}
}

type ctxKeyAgentID struct{}

type failingAuthRefreshClient struct {
	calls atomic.Int32
	err   error
}

func (f *failingAuthRefreshClient) RefreshAuthSecret(_ context.Context, _, _ string, _ int, _ []byte) (*hub.AuthRefreshResult, error) {
	f.calls.Add(1)
	return &hub.AuthRefreshResult{StatusCode: http.StatusForbidden}, f.err
}

func TestAuthRefreshWatcher_SymlinkRefusedAndErrorBackoff(t *testing.T) {
	home, err := os.MkdirTemp("", "auth-refresh-sec-*")
	if err != nil {
		t.Fatalf("MkdirTemp: %v", err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(home) })
	if err := os.Chmod(home, 0700); err != nil {
		t.Fatalf("Chmod: %v", err)
	}

	target := filepath.Join(home, ".codex", "auth.json")
	orig := `{"tokens":{"access_token":"v1"}}`
	staged := &stagedsecrets.Staged{
		FileSecrets: []stagedsecrets.FileSecret{{
			Name:             "CODEX_AUTH",
			Target:           target,
			Value:            base64.StdEncoding.EncodeToString([]byte(orig)),
			RefreshWriteback: true,
			Version:          1,
			Scope:            "project",
		}},
	}
	if err := stagedsecrets.Write(home, staged); err != nil {
		t.Fatalf("stagedsecrets.Write: %v", err)
	}
	seedAuthRefreshState(home, staged, 0, 0)

	// 1. Plant a symlink at target -> watcher must refuse to follow it (0 POSTs).
	outside := filepath.Join(home, "outside.json")
	_ = os.WriteFile(outside, []byte(`{"tokens":{"access_token":"stolen"}}`), 0600)
	_ = os.Remove(target)
	if err := os.Symlink(outside, target); err != nil {
		t.Fatalf("Symlink: %v", err)
	}
	fc := &failingAuthRefreshClient{err: os.ErrPermission}
	w := newAuthRefreshWatcher(home, fc, 0, 0)
	now := time.Date(2027, 1, 1, 0, 0, 0, 0, time.UTC)
	w.now = func() time.Time { return now }

	w.CheckOnce(context.Background())
	if fc.calls.Load() != 0 {
		t.Fatalf("watcher followed symlink: calls=%d, want 0", fc.calls.Load())
	}

	// 2. Replace with regular changed file -> 403 error triggers exponential backoff.
	_ = os.Remove(target)
	_ = os.WriteFile(target, []byte(`{"tokens":{"access_token":"v2"}}`), 0600)
	w.CheckOnce(context.Background())
	if fc.calls.Load() != 1 {
		t.Fatalf("first attempt calls=%d, want 1", fc.calls.Load())
	}
	// Immediate retry within 1m backoff window -> skipped.
	now = now.Add(30 * time.Second)
	w.CheckOnce(context.Background())
	if fc.calls.Load() != 1 {
		t.Fatalf("during backoff calls=%d, want 1", fc.calls.Load())
	}
	// After 1m backoff expires -> retries once (and backs off to 2m).
	now = now.Add(31 * time.Second)
	// Touch mtime so stat change isn't skipped.
	_ = os.WriteFile(target, []byte(`{"tokens":{"access_token":"v2b"}}`), 0600)
	w.CheckOnce(context.Background())
	if fc.calls.Load() != 2 {
		t.Fatalf("after backoff calls=%d, want 2", fc.calls.Load())
	}

	// 3. Invalid JSON is skipped without calling Hub.
	now = now.Add(10 * time.Minute)
	_ = os.WriteFile(target, []byte(`not valid json`), 0600)
	w.CheckOnce(context.Background())
	if fc.calls.Load() != 2 {
		t.Fatalf("invalid JSON triggered POST: calls=%d, want 2", fc.calls.Load())
	}
	_ = json.Valid([]byte(orig))
}
