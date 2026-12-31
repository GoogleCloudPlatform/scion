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

package apiratelimit

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/hub/apierr"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/internal/principal"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/permissions"
)

type fakeClock struct {
	mu  sync.Mutex
	now time.Time
}

func newFakeClock(start time.Time) *fakeClock {
	return &fakeClock{now: start}
}

func (c *fakeClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}

func (c *fakeClock) Advance(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.now = c.now.Add(d)
}

type stubAgentIdentity struct {
	id        string
	projectID string
}

func (a *stubAgentIdentity) ID() string                              { return a.id }
func (a *stubAgentIdentity) Type() string                            { return "agent" }
func (a *stubAgentIdentity) ProjectID() string                       { return a.projectID }
func (a *stubAgentIdentity) Scopes() []principal.AgentTokenScope     { return nil }
func (a *stubAgentIdentity) HasScope(principal.AgentTokenScope) bool { return false }
func (a *stubAgentIdentity) Ancestry() []string                      { return nil }
func (a *stubAgentIdentity) OriginUserID() string                    { return "" }
func (a *stubAgentIdentity) TokenID() string                         { return "tok-1" }

func TestLimiter_UnlimitedWhenZero(t *testing.T) {
	clk := newFakeClock(time.Date(2026, 12, 31, 12, 0, 0, 0, time.UTC))
	lim := NewLimiter(Config{}, WithClock(clk.Now))

	for i := range 100 {
		if res := lim.Allow("proj-1"); !res.Allowed {
			t.Fatalf("request %d unexpectedly rejected when limits are 0: %+v", i, res)
		}
	}
}

func TestLimiter_HubRefillAndBurst(t *testing.T) {
	clk := newFakeClock(time.Date(2026, 12, 31, 12, 0, 0, 0, time.UTC))
	// 60 rpm = 1 token/sec, burst 3.
	lim := NewLimiter(Config{HubRequestsPerMinute: 60, HubBurst: 3}, WithClock(clk.Now))

	for i := range 3 {
		if res := lim.Allow(""); !res.Allowed {
			t.Fatalf("burst request %d should be allowed: %+v", i, res)
		}
	}

	res := lim.Allow("")
	if res.Allowed {
		t.Fatal("4th request should be refused")
	}
	if res.Scope != ScopeHub || res.Limit != LimitHub || res.ScopeID != "" {
		t.Fatalf("unexpected refusal metadata: %+v", res)
	}
	if res.RequestsPerMinute != 60 || res.Burst != 3 || res.RetryAfterSeconds != 1 {
		t.Fatalf("unexpected refusal counts: %+v", res)
	}

	// Half a second is not enough for 1 token.
	clk.Advance(500 * time.Millisecond)
	if res := lim.Allow(""); res.Allowed {
		t.Fatal("expected refusal at 0.5s")
	}

	// Another 0.5s refills to 1.0 token.
	clk.Advance(500 * time.Millisecond)
	if res := lim.Allow(""); !res.Allowed {
		t.Fatalf("expected allow after 1s refill: %+v", res)
	}
}

func TestLimiter_DefaultBurstEqualsRPM(t *testing.T) {
	clk := newFakeClock(time.Date(2026, 12, 31, 12, 0, 0, 0, time.UTC))
	lim := NewLimiter(Config{HubRequestsPerMinute: 5}, WithClock(clk.Now))

	for i := range 5 {
		if res := lim.Allow(""); !res.Allowed {
			t.Fatalf("request %d should be allowed with default burst=rpm", i)
		}
	}
	res := lim.Allow("")
	if res.Allowed {
		t.Fatal("6th request should be refused")
	}
	if res.Burst != 5 || res.RetryAfterSeconds != 12 {
		t.Fatalf("expected burst=5 retryAfter=12s (60/5), got %+v", res)
	}
}

func TestLimiter_AtomicTwoScope_NoCrossScopeTokenBurn(t *testing.T) {
	t.Run("project refusal does not drain hub bucket", func(t *testing.T) {
		clk := newFakeClock(time.Date(2026, 12, 31, 12, 0, 0, 0, time.UTC))
		lim := NewLimiter(Config{
			HubRequestsPerMinute:            60,
			HubBurst:                        3,
			DefaultProjectRequestsPerMinute: 60,
			DefaultProjectBurst:             2,
		}, WithClock(clk.Now))

		// Project A consumes 2 tokens (Hub now has 1 token left).
		for i := range 2 {
			if res := lim.Allow("proj-a"); !res.Allowed {
				t.Fatalf("proj-a req %d: %+v", i, res)
			}
		}

		// Project A floods 10 more requests: all refused at project scope,
		// must NOT burn the remaining Hub token!
		for i := range 10 {
			res := lim.Allow("proj-a")
			if res.Allowed {
				t.Fatalf("proj-a flood req %d should be refused", i)
			}
			if res.Scope != ScopeProject || res.Limit != LimitProject || res.ScopeID != "proj-a" {
				t.Fatalf("proj-a flood req %d: want project refusal, got %+v", i, res)
			}
		}

		// Project B must still get the 1 remaining Hub token.
		if res := lim.Allow("proj-b"); !res.Allowed {
			t.Fatalf("proj-b should still have 1 Hub token available, got %+v", res)
		}
		// Now Hub is exhausted (0 tokens).
		res := lim.Allow("proj-b")
		if res.Allowed || res.Scope != ScopeHub || res.Limit != LimitHub {
			t.Fatalf("proj-b 2nd req should fail at hub scope, got %+v", res)
		}
	})

	t.Run("hub refusal does not drain project bucket", func(t *testing.T) {
		clk := newFakeClock(time.Date(2026, 12, 31, 12, 0, 0, 0, time.UTC))
		// Hub: 60 rpm (1/s), burst 1. Project: 6 rpm (0.1/s), burst 2.
		lim := NewLimiter(Config{
			HubRequestsPerMinute:            60,
			HubBurst:                        1,
			DefaultProjectRequestsPerMinute: 6,
			DefaultProjectBurst:             2,
		}, WithClock(clk.Now))

		// Exhaust Hub bucket via proj-a.
		if res := lim.Allow("proj-a"); !res.Allowed {
			t.Fatalf("proj-a req 1: %+v", res)
		}

		// proj-b hits Hub refusal 5 times — must NOT consume proj-b's 2 tokens!
		for i := range 5 {
			res := lim.Allow("proj-b")
			if res.Allowed || res.Scope != ScopeHub || res.Limit != LimitHub || res.ScopeID != "" {
				t.Fatalf("proj-b req %d: expected hub refusal, got %+v", i, res)
			}
		}

		// Advance 2s: Hub refills 1 token (capped at burst 1); proj-b refills 0.2.
		// If proj-b had been burned during Hub refusals, it would have < 2 tokens.
		// Advance 1s, send 1 req, advance 1s, send 1 req: both must succeed!
		clk.Advance(1 * time.Second)
		if res := lim.Allow("proj-b"); !res.Allowed {
			t.Fatalf("proj-b should still have full burst after Hub refill (1/2): %+v", res)
		}
		clk.Advance(1 * time.Second)
		if res := lim.Allow("proj-b"); !res.Allowed {
			t.Fatalf("proj-b should still have 2nd burst token (2/2): %+v", res)
		}
		// 3rd request after 1s Hub refill must now fail at project scope.
		clk.Advance(1 * time.Second)
		res := lim.Allow("proj-b")
		if res.Allowed || res.Scope != ScopeProject {
			t.Fatalf("proj-b 3rd req should now fail at project scope, got %+v", res)
		}
	})
}

func TestLimiter_CeilingConsistencyRule(t *testing.T) {
	cases := []struct {
		name      string
		cfg       Config
		wantRPM   int
		wantBurst int
	}{
		{
			name:      "no default no ceiling is unlimited",
			cfg:       Config{},
			wantRPM:   0,
			wantBurst: 0,
		},
		{
			name:      "default 0 with ceiling clamps to ceiling",
			cfg:       Config{MaxProjectRequestsPerMinute: 120},
			wantRPM:   120,
			wantBurst: 120,
		},
		{
			name:      "default exceeding ceiling clamps to ceiling",
			cfg:       Config{DefaultProjectRequestsPerMinute: 500, MaxProjectRequestsPerMinute: 120},
			wantRPM:   120,
			wantBurst: 120,
		},
		{
			name:      "default below ceiling kept",
			cfg:       Config{DefaultProjectRequestsPerMinute: 60, DefaultProjectBurst: 90, MaxProjectRequestsPerMinute: 120},
			wantRPM:   60,
			wantBurst: 90,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			rpm, burst := tc.cfg.EffectiveDefaultProjectLimit()
			if rpm != tc.wantRPM || burst != tc.wantBurst {
				t.Fatalf("EffectiveDefaultProjectLimit() = (%d, %d), want (%d, %d)", rpm, burst, tc.wantRPM, tc.wantBurst)
			}
		})
	}
}

func TestLimiter_HotReloadClampsInPlace(t *testing.T) {
	clk := newFakeClock(time.Date(2026, 12, 31, 12, 0, 0, 0, time.UTC))
	lim := NewLimiter(Config{
		HubRequestsPerMinute:            60,
		HubBurst:                        10,
		DefaultProjectRequestsPerMinute: 60,
		DefaultProjectBurst:             10,
	}, WithClock(clk.Now))

	// Spend 8 tokens (2 left in both Hub and proj-1).
	for i := range 8 {
		if res := lim.Allow("proj-1"); !res.Allowed {
			t.Fatalf("req %d: %+v", i, res)
		}
	}

	// Hot-reload raising burst to 100 MUST NOT reset tokens to 100!
	lim.UpdateConfig(Config{
		HubRequestsPerMinute:            60,
		HubBurst:                        100,
		DefaultProjectRequestsPerMinute: 60,
		DefaultProjectBurst:             100,
	})
	for i := range 2 {
		if res := lim.Allow("proj-1"); !res.Allowed {
			t.Fatalf("remaining token %d should pass: %+v", i, res)
		}
	}
	if res := lim.Allow("proj-1"); res.Allowed {
		t.Fatal("hot-reload raising capacity must not refill exhausted bucket to full burst")
	}

	// Refill fully, then hot-reload lowering burst from 100 to 2: must clamp to 2!
	clk.Advance(5 * time.Minute)
	lim.UpdateConfig(Config{
		HubRequestsPerMinute:            60,
		HubBurst:                        2,
		DefaultProjectRequestsPerMinute: 60,
		DefaultProjectBurst:             2,
	})
	for i := range 2 {
		if res := lim.Allow("proj-1"); !res.Allowed {
			t.Fatalf("clamped token %d should pass: %+v", i, res)
		}
	}
	if res := lim.Allow("proj-1"); res.Allowed {
		t.Fatal("3rd request after lowering burst to 2 must be refused")
	}
}

func TestLimiter_LRUEvictionAndOverflowBucket(t *testing.T) {
	clk := newFakeClock(time.Date(2026, 12, 31, 12, 0, 0, 0, time.UTC))
	lim := NewLimiter(
		Config{
			DefaultProjectRequestsPerMinute: 60,
			DefaultProjectBurst:             2,
		},
		WithClock(clk.Now),
		WithMaxProjectEntries(4),
		WithIdleTTL(10*time.Minute),
		WithOverflowMultipliers(1.0, 1), // overflow burst = 2*1 = 2
	)

	// Fill all 4 slots with active (non-refilled) projects.
	for i := range 4 {
		pid := fmt.Sprintf("proj-%d", i)
		if res := lim.Allow(pid); !res.Allowed {
			t.Fatalf("seed %s: %+v", pid, res)
		}
	}
	if got := lim.TrackedProjects(); got != 4 {
		t.Fatalf("TrackedProjects = %d, want 4", got)
	}

	// 5th & 6th active projects cannot evict any non-refilled entry, so they
	// share the bounded overflow bucket (capacity 2).
	if res := lim.Allow("overflow-a"); !res.Allowed {
		t.Fatalf("overflow-a should pass: %+v", res)
	}
	if res := lim.Allow("overflow-b"); !res.Allowed {
		t.Fatalf("overflow-b should pass: %+v", res)
	}
	if res := lim.Allow("overflow-c"); res.Allowed || res.Scope != ScopeProject || res.ScopeID != "overflow-c" {
		t.Fatalf("overflow-c should be refused by shared overflow bucket, got %+v", res)
	}
	if got := lim.TrackedProjects(); got != 4 {
		t.Fatalf("TrackedProjects must stay bounded at 4, got %d", got)
	}

	// Advance past idleTTL so LRU-tail entries become evictable.
	clk.Advance(11 * time.Minute)
	if res := lim.Allow("proj-fresh"); !res.Allowed {
		t.Fatalf("proj-fresh should evict stale entry and pass: %+v", res)
	}
	if got := lim.TrackedProjects(); got != 4 {
		t.Fatalf("TrackedProjects after eviction = %d, want 4", got)
	}
}

func TestMiddleware_ContractExemptionsAndAttribution(t *testing.T) {
	t.Run("disabled experiment is no-op", func(t *testing.T) {
		clk := newFakeClock(time.Date(2026, 12, 31, 12, 0, 0, 0, time.UTC))
		lim := NewLimiter(Config{HubRequestsPerMinute: 1, HubBurst: 1}, WithClock(clk.Now))
		mw := Middleware(lim, MiddlewareOptions{
			IsEnabled: func() bool { return false },
		})
		h := mw(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(http.StatusOK)
		}))

		for i := range 5 {
			rec := httptest.NewRecorder()
			h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/v1/projects", nil))
			if rec.Code != http.StatusOK {
				t.Fatalf("req %d: got %d, want 200 while experiment disabled", i, rec.Code)
			}
		}
	})

	t.Run("429 response contract for project and hub scopes", func(t *testing.T) {
		clk := newFakeClock(time.Date(2026, 12, 31, 12, 0, 0, 0, time.UTC))
		lim := NewLimiter(Config{
			HubRequestsPerMinute:            60,
			HubBurst:                        2,
			DefaultProjectRequestsPerMinute: 30,
			DefaultProjectBurst:             1,
		}, WithClock(clk.Now))

		mw := Middleware(lim, MiddlewareOptions{
			IsEnabled: func() bool { return true },
			ResolveProjectID: func(raw string) string {
				id, _, _ := strings.Cut(raw, "__")
				return id
			},
			PathForLog: func(*http.Request) string { return "/api/v1/projects/{id}/agents" },
		})
		h := mw(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(http.StatusOK)
		}))

		// First request to proj-uuid__my-slug succeeds.
		rec1 := httptest.NewRecorder()
		h.ServeHTTP(rec1, httptest.NewRequest(http.MethodGet, "/api/v1/projects/proj-uuid__my-slug/agents", nil))
		if rec1.Code != http.StatusOK {
			t.Fatalf("req 1: got %d, want 200", rec1.Code)
		}

		// Second request to same project hits 429 project scope.
		rec2 := httptest.NewRecorder()
		h.ServeHTTP(rec2, httptest.NewRequest(http.MethodGet, "/api/v1/projects/proj-uuid__my-slug/agents", nil))
		if rec2.Code != http.StatusTooManyRequests {
			t.Fatalf("req 2: got %d, want 429", rec2.Code)
		}
		if got := rec2.Header().Get("Retry-After"); got != "2" {
			t.Fatalf("Retry-After = %q, want 2", got)
		}
		if got := rec2.Header().Get("X-RateLimit-Limit"); got != "30" {
			t.Fatalf("X-RateLimit-Limit = %q, want 30", got)
		}
		if got := rec2.Header().Get("X-RateLimit-Scope"); got != ScopeProject {
			t.Fatalf("X-RateLimit-Scope = %q, want %q", got, ScopeProject)
		}
		var errResp apierr.ErrorResponse
		if err := json.Unmarshal(rec2.Body.Bytes(), &errResp); err != nil {
			t.Fatalf("decode 429 body: %v", err)
		}
		if errResp.Error.Code != apierr.ErrCodeRateLimited {
			t.Fatalf("error.code = %q, want %q", errResp.Error.Code, apierr.ErrCodeRateLimited)
		}
		if errResp.Error.Details["limit"] != LimitProject ||
			errResp.Error.Details["scope"] != ScopeProject ||
			errResp.Error.Details["scopeId"] != "proj-uuid" {
			t.Fatalf("unexpected project 429 details: %+v", errResp.Error.Details)
		}

		// Another project uses remaining Hub token; next non-project request hits Hub 429.
		rec3 := httptest.NewRecorder()
		h.ServeHTTP(rec3, httptest.NewRequest(http.MethodGet, "/api/v1/projects/other-uuid/agents", nil))
		if rec3.Code != http.StatusOK {
			t.Fatalf("req 3: got %d, want 200", rec3.Code)
		}
		rec4 := httptest.NewRecorder()
		h.ServeHTTP(rec4, httptest.NewRequest(http.MethodGet, "/api/v1/agents", nil))
		if rec4.Code != http.StatusTooManyRequests {
			t.Fatalf("req 4: got %d, want 429", rec4.Code)
		}
		if got := rec4.Header().Get("X-RateLimit-Scope"); got != ScopeHub {
			t.Fatalf("X-RateLimit-Scope = %q, want %q", got, ScopeHub)
		}
		var hubErr apierr.ErrorResponse
		if err := json.Unmarshal(rec4.Body.Bytes(), &hubErr); err != nil {
			t.Fatalf("decode hub 429 body: %v", err)
		}
		if _, hasScopeID := hubErr.Error.Details["scopeId"]; hasScopeID {
			t.Fatalf("hub 429 must omit scopeId, got %+v", hubErr.Error.Details)
		}
		if hubErr.Error.Details["limit"] != LimitHub || hubErr.Error.Details["scope"] != ScopeHub {
			t.Fatalf("unexpected hub 429 details: %+v", hubErr.Error.Details)
		}
	})

	t.Run("exemptions pass even when exhausted", func(t *testing.T) {
		clk := newFakeClock(time.Date(2026, 12, 31, 12, 0, 0, 0, time.UTC))
		lim := NewLimiter(Config{HubRequestsPerMinute: 1, HubBurst: 1}, WithClock(clk.Now))
		// Exhaust the single Hub token.
		if !lim.Allow("").Allowed {
			t.Fatal("expected initial token")
		}

		exemptReqs := []struct {
			name   string
			method string
			path   string
			broker bool
			admin  bool
		}{
			{"healthz", http.MethodGet, "/healthz", false, false},
			{"readyz", http.MethodGet, "/readyz", false, false},
			{"metrics", http.MethodGet, "/metrics", false, false},
			{"scim", http.MethodGet, "/scim/v2/Users", false, false},
			{"webhooks", http.MethodPost, "/webhooks/abc", false, false},
			{"broker auth", http.MethodGet, "/api/v1/agents", true, false},
			{"platform admin recovery", http.MethodPut, "/api/v1/admin/server-config", false, true},
			{"agent stop", http.MethodPost, "/api/v1/agents/a1/stop", false, false},
			{"agent suspend", http.MethodPost, "/api/v1/agents/a1/suspend", false, false},
			{"agent delete", http.MethodDelete, "/api/v1/agents/a1", false, false},
			{"project agent stop", http.MethodPost, "/api/v1/projects/p1/agents/a1/stop", false, false},
			{"project agent suspend", http.MethodPost, "/api/v1/projects/p1/agents/a1/suspend", false, false},
			{"project agent delete", http.MethodDelete, "/api/v1/projects/p1/agents/a1", false, false},
			{"agent usage events", http.MethodPost, "/api/v1/agents/a1/usage/events", false, false},
			{"broker usage events", http.MethodPost, "/api/v1/brokers/b1/agents/a1/usage/events", false, false},
			{"public settings", http.MethodGet, "/api/v1/settings/public", false, false},
			{"auth logout", http.MethodPost, "/api/v1/auth/logout", false, false},
		}

		for _, tc := range exemptReqs {
			t.Run(tc.name, func(t *testing.T) {
				mw := Middleware(lim, MiddlewareOptions{
					IsEnabled:       func() bool { return true },
					IsBroker:        func(context.Context) bool { return tc.broker },
					IsPlatformAdmin: func(context.Context) bool { return tc.admin },
				})
				h := mw(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
					w.WriteHeader(http.StatusOK)
				}))
				rec := httptest.NewRecorder()
				h.ServeHTTP(rec, httptest.NewRequest(tc.method, tc.path, nil))
				if rec.Code != http.StatusOK {
					t.Fatalf("%s %s: got %d, want 200 (exempt)", tc.method, tc.path, rec.Code)
				}
			})
		}

		// Non-admin calling /api/v1/admin/server-config must NOT be exempt.
		mw := Middleware(lim, MiddlewareOptions{
			IsEnabled:       func() bool { return true },
			IsPlatformAdmin: func(context.Context) bool { return false },
		})
		h := mw(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(http.StatusOK)
		}))
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequest(http.MethodPut, "/api/v1/admin/server-config", nil))
		if rec.Code != http.StatusTooManyRequests {
			t.Fatalf("non-admin /api/v1/admin/server-config: got %d, want 429", rec.Code)
		}
	})
}

func TestResolveProjectID(t *testing.T) {
	norm := func(raw string) string {
		id, _, _ := strings.Cut(raw, "__")
		return id
	}
	baseUser := principal.NewAuthenticatedUser("u1", "u1@example.com", "User 1", "member", "api")
	projScoped := principal.NewScopedUserIdentityWithBoundary(
		baseUser,
		principal.TokenBoundary{Kind: principal.BoundaryKindProject, ProjectID: "scoped-proj"},
		nil, "cred-1", permissions.FrozenPermissionCeiling{},
	)
	hubScoped := principal.NewScopedUserIdentityWithBoundary(
		baseUser,
		principal.TokenBoundary{Kind: principal.BoundaryKindHub},
		nil, "cred-2", permissions.FrozenPermissionCeiling{},
	)
	agentIdent := &stubAgentIdentity{id: "a1", projectID: "agent-proj"}

	if got := ResolveProjectID("/api/v1/projects/p1__slug/agents", agentIdent, norm); got != "p1" {
		t.Fatalf("path should win over agent identity: got %q, want p1", got)
	}
	if got := ResolveProjectID("/api/v1/projects/register", nil, norm); got != "" {
		t.Fatalf("register must not be attributed as project ID: got %q", got)
	}
	if got := ResolveProjectID("/api/v1/projects/import", nil, norm); got != "" {
		t.Fatalf("import must not be attributed as project ID: got %q", got)
	}
	if got := ResolveProjectID("/api/v1/messages", agentIdent, norm); got != "agent-proj" {
		t.Fatalf("agent identity attribution: got %q, want agent-proj", got)
	}
	if got := ResolveProjectID("/api/v1/agents", projScoped, norm); got != "scoped-proj" {
		t.Fatalf("project-scoped UAT attribution: got %q, want scoped-proj", got)
	}
	if got := ResolveProjectID("/api/v1/agents", hubScoped, norm); got != "" {
		t.Fatalf("hub-scoped UAT should return empty projectID, got %q", got)
	}
	if got := ResolveProjectID("/api/v1/agents", baseUser, norm); got != "" {
		t.Fatalf("plain user on non-project path should return empty projectID, got %q", got)
	}
}
