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
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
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

func TestLimiter_AtomicTwoScope_ExistingProjectHubRefusalAndConcurrentRace(t *testing.T) {
	t.Run("projExisting hub refusal does not burn remaining project burst", func(t *testing.T) {
		clk := newFakeClock(time.Date(2026, 12, 31, 12, 0, 0, 0, time.UTC))
		// Hub: 60 rpm (1/s), burst 2. Project: 6 rpm (0.1/s), burst 3.
		lim := NewLimiter(Config{
			HubRequestsPerMinute:            60,
			HubBurst:                        2,
			DefaultProjectRequestsPerMinute: 6,
			DefaultProjectBurst:             3,
		}, WithClock(clk.Now))

		// Let proj-b succeed once while Hub has tokens, creating its projExisting
		// bucket with 2 remaining burst tokens (Hub now has 1 token left).
		if res := lim.Allow("proj-b"); !res.Allowed {
			t.Fatalf("proj-b initial req should succeed: %+v", res)
		}

		// Exhaust the last Hub token via proj-a.
		if res := lim.Allow("proj-a"); !res.Allowed {
			t.Fatalf("proj-a req should consume final Hub token: %+v", res)
		}

		// Send 10 requests for proj-b while Hub is exhausted: every refusal must
		// be at ScopeHub and must NOT deduct from proj-b's 2 remaining tokens.
		for i := range 10 {
			res := lim.Allow("proj-b")
			if res.Allowed || res.Scope != ScopeHub || res.Limit != LimitHub {
				t.Fatalf("proj-b hub-exhausted req %d: want hub refusal, got %+v", i, res)
			}
		}

		// Refill Hub 1 token at a time (1s adds only 0.1 token to proj-b at 6 rpm):
		// proj-b must still have its 2 remaining burst tokens intact!
		clk.Advance(1 * time.Second)
		if res := lim.Allow("proj-b"); !res.Allowed {
			t.Fatalf("proj-b remaining burst 1/2 should pass after Hub refill: %+v", res)
		}
		clk.Advance(1 * time.Second)
		if res := lim.Allow("proj-b"); !res.Allowed {
			t.Fatalf("proj-b remaining burst 2/2 should pass after Hub refill: %+v", res)
		}

		// After another 1s Hub refill, proj-b has ~0.3 tokens and must now fail at ScopeProject.
		clk.Advance(1 * time.Second)
		res := lim.Allow("proj-b")
		if res.Allowed || res.Scope != ScopeProject || res.Limit != LimitProject || res.ScopeID != "proj-b" {
			t.Fatalf("proj-b post-burst req should fail at project scope, got %+v", res)
		}
	})

	t.Run("concurrent race across projects, hub exhaustion, config reload, and invalidation", func(t *testing.T) {
		var loaderCalls atomic.Int64
		lim := NewLimiter(
			Config{
				HubRequestsPerMinute:            600,
				HubBurst:                        20,
				DefaultProjectRequestsPerMinute: 600,
				DefaultProjectBurst:             10,
			},
			WithProjectConfigLoader(func(_ context.Context, projectID string) (ProjectRateConfig, error) {
				loaderCalls.Add(1)
				if projectID == "proj-override" {
					return ProjectRateConfig{HasRPM: true, RPM: 300, HasBurst: true, Burst: 5}, nil
				}
				return ProjectRateConfig{}, nil
			}),
		)

		var wg sync.WaitGroup
		projects := []string{"proj-a", "proj-b", "proj-override", ""}
		for g := range 8 {
			wg.Add(1)
			go func(id int) {
				defer wg.Done()
				for i := range 100 {
					pid := projects[(id+i)%len(projects)]
					_ = lim.AllowWithContext(context.Background(), pid)
					if i%25 == 0 {
						lim.InvalidateProject(pid)
					}
					if id == 0 && i%30 == 0 {
						lim.UpdateConfig(Config{
							HubRequestsPerMinute:            600,
							HubBurst:                        15 + (i % 10),
							DefaultProjectRequestsPerMinute: 600,
							DefaultProjectBurst:             8,
							MaxProjectRequestsPerMinute:     400,
						})
					}
				}
			}(g)
		}
		wg.Wait()
		if loaderCalls.Load() == 0 {
			t.Fatal("expected project config loader to be invoked")
		}
	})
}

func TestLimiter_HubHotReloadLowerBurstClampsInPlace(t *testing.T) {
	clk := newFakeClock(time.Date(2026, 12, 31, 12, 0, 0, 0, time.UTC))
	// Hub-only limiter (no project limit) to isolate Hub bucket clamping.
	lim := NewLimiter(Config{
		HubRequestsPerMinute: 60,
		HubBurst:             10,
	}, WithClock(clk.Now))

	// Initialize Hub bucket (9 tokens remaining), then refill back to full 10.
	if res := lim.Allow(""); !res.Allowed {
		t.Fatalf("initial Hub req failed: %+v", res)
	}
	clk.Advance(1 * time.Minute)

	// Lower hub_burst from 10 to 2 via UpdateConfig: current Hub tokens must
	// clamp to 2 in place.
	lim.UpdateConfig(Config{
		HubRequestsPerMinute: 60,
		HubBurst:             2,
	})
	for i := range 2 {
		if res := lim.Allow(""); !res.Allowed {
			t.Fatalf("clamped Hub req %d should pass: %+v", i, res)
		}
	}
	res := lim.Allow("")
	if res.Allowed || res.Scope != ScopeHub || res.Limit != LimitHub || res.Burst != 2 {
		t.Fatalf("3rd Hub req after lowering hub_burst to 2 must be refused at hub scope with burst=2, got %+v", res)
	}
}

func TestLimiter_EffectiveProjectLimitAndRuntimeCeilingClamp(t *testing.T) {
	cases := []struct {
		name      string
		cfg       Config
		override  ProjectRateConfig
		wantRPM   int
		wantBurst int
	}{
		{
			name:      "inherit hub default",
			cfg:       Config{DefaultProjectRequestsPerMinute: 120, DefaultProjectBurst: 200},
			override:  ProjectRateConfig{},
			wantRPM:   120,
			wantBurst: 200,
		},
		{
			name:      "project override without ceiling",
			cfg:       Config{DefaultProjectRequestsPerMinute: 120, DefaultProjectBurst: 200},
			override:  ProjectRateConfig{HasRPM: true, RPM: 500, HasBurst: true, Burst: 750},
			wantRPM:   500,
			wantBurst: 750,
		},
		{
			name:      "project explicit 0 unlimited without ceiling",
			cfg:       Config{DefaultProjectRequestsPerMinute: 120},
			override:  ProjectRateConfig{HasRPM: true, RPM: 0},
			wantRPM:   0,
			wantBurst: 0,
		},
		{
			name:      "project explicit 0 unlimited clamped by hub ceiling",
			cfg:       Config{DefaultProjectRequestsPerMinute: 60, MaxProjectRequestsPerMinute: 100},
			override:  ProjectRateConfig{HasRPM: true, RPM: 0},
			wantRPM:   100,
			wantBurst: 100,
		},
		{
			name:      "project override exceeding lowered hub ceiling clamped",
			cfg:       Config{DefaultProjectRequestsPerMinute: 60, MaxProjectRequestsPerMinute: 100},
			override:  ProjectRateConfig{HasRPM: true, RPM: 500},
			wantRPM:   100,
			wantBurst: 100,
		},
		{
			name:      "project override below hub ceiling kept",
			cfg:       Config{DefaultProjectRequestsPerMinute: 60, MaxProjectRequestsPerMinute: 200},
			override:  ProjectRateConfig{HasRPM: true, RPM: 150, HasBurst: true, Burst: 180},
			wantRPM:   150,
			wantBurst: 180,
		},
		{
			name:      "project override burst 0 defaults to effective rpm",
			cfg:       Config{DefaultProjectRequestsPerMinute: 60, DefaultProjectBurst: 300},
			override:  ProjectRateConfig{HasRPM: true, RPM: 40, HasBurst: true, Burst: 0},
			wantRPM:   40,
			wantBurst: 40,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			rpm, burst := tc.cfg.EffectiveProjectLimit(tc.override)
			if rpm != tc.wantRPM || burst != tc.wantBurst {
				t.Fatalf("EffectiveProjectLimit() = (%d, %d), want (%d, %d)", rpm, burst, tc.wantRPM, tc.wantBurst)
			}
		})
	}
}

func TestLimiter_ProjectConfigCacheTTLInvalidationAndBounds(t *testing.T) {
	clk := newFakeClock(time.Date(2026, 12, 31, 12, 0, 0, 0, time.UTC))

	var mu sync.Mutex
	storeData := map[string]ProjectRateConfig{
		"proj-custom": {HasRPM: true, RPM: 60, HasBurst: true, Burst: 2},
	}
	var loadCounts = map[string]int{}
	var failProject string

	lim := NewLimiter(
		Config{DefaultProjectRequestsPerMinute: 60, DefaultProjectBurst: 5},
		WithClock(clk.Now),
		WithProjectConfigCacheTTL(30*time.Second),
		WithProjectConfigCacheMaxEntries(2),
		WithProjectConfigLoader(func(_ context.Context, projectID string) (ProjectRateConfig, error) {
			mu.Lock()
			defer mu.Unlock()
			loadCounts[projectID]++
			if projectID == failProject {
				return ProjectRateConfig{}, errors.New("transient store error")
			}
			return storeData[projectID], nil
		}),
	)

	// 1. Cache miss loads proj-custom (burst=2); subsequent hits make 0 DB calls.
	for i := range 2 {
		if res := lim.Allow("proj-custom"); !res.Allowed {
			t.Fatalf("proj-custom req %d: %+v", i, res)
		}
	}
	if res := lim.Allow("proj-custom"); res.Allowed || res.Scope != ScopeProject || res.Burst != 2 {
		t.Fatalf("proj-custom 3rd req should be refused with burst=2, got %+v", res)
	}
	if got := loadCounts["proj-custom"]; got != 1 {
		t.Fatalf("expected exactly 1 loader call on cache hit, got %d", got)
	}

	// 2. Negative entry ("inherit Hub default") is cached: 0 extra DB calls.
	for i := range 3 {
		if res := lim.Allow("proj-inherit"); !res.Allowed {
			t.Fatalf("proj-inherit req %d: %+v", i, res)
		}
	}
	if got := loadCounts["proj-inherit"]; got != 1 {
		t.Fatalf("expected negative entry to be cached (1 load), got %d", got)
	}

	// 3. Immediate invalidation forces reload on next request.
	mu.Lock()
	storeData["proj-custom"] = ProjectRateConfig{HasRPM: true, RPM: 0} // explicit unlimited
	mu.Unlock()
	lim.InvalidateProject("proj-custom")
	if res := lim.Allow("proj-custom"); !res.Allowed {
		t.Fatalf("proj-custom should immediately become unlimited after InvalidateProject: %+v", res)
	}
	if got := loadCounts["proj-custom"]; got != 2 {
		t.Fatalf("expected 2 loader calls after InvalidateProject, got %d", got)
	}

	// 4. Runtime ceiling lowering clamps explicit-unlimited project immediately
	// without migrating annotations or even invalidating the config cache!
	lim.UpdateConfig(Config{
		DefaultProjectRequestsPerMinute: 60,
		MaxProjectRequestsPerMinute:     1,
	})
	if res := lim.Allow("proj-custom"); !res.Allowed {
		t.Fatalf("proj-custom 1st req under ceiling=1 should pass: %+v", res)
	}
	if res := lim.Allow("proj-custom"); res.Allowed || res.Scope != ScopeProject || res.RequestsPerMinute != 1 {
		t.Fatalf("proj-custom 2nd req under ceiling=1 must be clamped to 1 rpm, got %+v", res)
	}
	// Still cached — no extra DB load needed for runtime ceiling clamp.
	if got := loadCounts["proj-custom"]; got != 2 {
		t.Fatalf("runtime ceiling clamp should not require DB reload, got %d", got)
	}

	// 5. TTL expiry refreshes cache after 30s.
	clk.Advance(31 * time.Second)
	_ = lim.Allow("proj-inherit")
	if got := loadCounts["proj-inherit"]; got != 2 {
		t.Fatalf("expected reload after TTL expiry, got %d", got)
	}

	// 6. Bounded LRU eviction keeps cache <= maxEntries (2).
	_ = lim.Allow("proj-third")
	if got := lim.CachedProjectConfigs(); got != 2 {
		t.Fatalf("CachedProjectConfigs = %d, want bounded at 2", got)
	}

	// 7. Transient loader error falls back to Hub default without caching error.
	mu.Lock()
	failProject = "proj-err"
	mu.Unlock()
	_ = lim.Allow("proj-err")
	_ = lim.Allow("proj-err")
	if got := loadCounts["proj-err"]; got != 2 {
		t.Fatalf("transient error must not be cached; want 2 load attempts, got %d", got)
	}

	// 8. ForgetProject clears both config cache and active token bucket.
	lim.ForgetProject("proj-custom")
	if res := lim.Allow("proj-custom"); !res.Allowed {
		t.Fatalf("proj-custom after ForgetProject should start fresh: %+v", res)
	}
	if got := loadCounts["proj-custom"]; got != 3 {
		t.Fatalf("expected reload after ForgetProject, got %d", got)
	}
}

func TestLimiter_SlugCanonicalResolutionSharedBucketAndAliasInvalidation(t *testing.T) {
	clk := newFakeClock(time.Date(2026, 12, 31, 12, 0, 0, 0, time.UTC))

	const (
		canonicalUUID = "11111111-2222-3333-4444-555555555555"
		projectSlug   = "my-project-slug"
	)

	var mu sync.Mutex
	currentCfg := ProjectRateConfig{
		CanonicalID: canonicalUUID,
		HasRPM:      true,
		RPM:         1,
		HasBurst:    true,
		Burst:       1,
	}
	loadCounts := map[string]int{}

	lim := NewLimiter(
		Config{DefaultProjectRequestsPerMinute: 60, DefaultProjectBurst: 10},
		WithClock(clk.Now),
		WithProjectConfigLoader(func(_ context.Context, key string) (ProjectRateConfig, error) {
			mu.Lock()
			defer mu.Unlock()
			loadCounts[key]++
			if key == canonicalUUID || key == projectSlug {
				return currentCfg, nil
			}
			return ProjectRateConfig{}, nil
		}),
	)

	// 1. First request via bare slug consumes the single burst token in the
	//    canonical UUID's shared bucket.
	if res := lim.Allow(projectSlug); !res.Allowed {
		t.Fatalf("1st request via bare slug should pass: %+v", res)
	}
	if got := lim.TrackedProjects(); got != 1 {
		t.Fatalf("TrackedProjects = %d, want 1", got)
	}

	// 2. Second request via canonical UUID hits the SAME bucket and is refused
	//    with scopeId == canonicalUUID.
	res := lim.Allow(canonicalUUID)
	if res.Allowed || res.Scope != ScopeProject || res.ScopeID != canonicalUUID || res.RequestsPerMinute != 1 {
		t.Fatalf("2nd request via UUID must share slug bucket and return canonicalUUID scopeId, got %+v", res)
	}

	// 3. Another request via bare slug also reports scopeId == canonicalUUID
	//    and hits the cache without extra store lookups.
	res = lim.Allow(projectSlug)
	if res.Allowed || res.Scope != ScopeProject || res.ScopeID != canonicalUUID {
		t.Fatalf("3rd request via bare slug must report canonicalUUID scopeId, got %+v", res)
	}
	if got := loadCounts[projectSlug]; got != 1 {
		t.Fatalf("slug entry should be cached (1 load), got %d", got)
	}
	if got := lim.TrackedProjects(); got != 1 {
		t.Fatalf("slug and UUID must share 1 bucket, got %d", got)
	}

	// 4. InvalidateProject(canonicalUUID) must immediately evict BOTH the UUID
	//    cache entry AND the slug alias cache entry.
	mu.Lock()
	currentCfg = ProjectRateConfig{
		CanonicalID: canonicalUUID,
		HasRPM:      true,
		RPM:         0, // explicit unlimited
	}
	mu.Unlock()
	lim.InvalidateProject(canonicalUUID)
	if got := lim.CachedProjectConfigs(); got != 0 {
		t.Fatalf("CachedProjectConfigs after InvalidateProject(canonicalUUID) = %d, want 0", got)
	}
	if res := lim.Allow(projectSlug); !res.Allowed {
		t.Fatalf("bare slug must immediately observe updated unlimited config after InvalidateProject: %+v", res)
	}
	if got := loadCounts[projectSlug]; got != 2 {
		t.Fatalf("expected slug reload after InvalidateProject, got %d", got)
	}

	// 5. ForgetProject(canonicalUUID) evicts both slug alias cache and bucket.
	mu.Lock()
	currentCfg = ProjectRateConfig{
		CanonicalID: canonicalUUID,
		HasRPM:      true,
		RPM:         1,
		HasBurst:    true,
		Burst:       1,
	}
	mu.Unlock()
	lim.InvalidateProject(canonicalUUID)
	if res := lim.Allow(projectSlug); !res.Allowed {
		t.Fatalf("re-seed via slug: %+v", res)
	}
	lim.ForgetProject(canonicalUUID)
	if got := lim.CachedProjectConfigs(); got != 0 {
		t.Fatalf("CachedProjectConfigs after ForgetProject = %d, want 0", got)
	}
	if got := lim.TrackedProjects(); got != 0 {
		t.Fatalf("TrackedProjects after ForgetProject = %d, want 0", got)
	}
}

func TestLimiter_InFlightLoadRacingWithInvalidateDoesNotCacheStaleConfig(t *testing.T) {
	clk := newFakeClock(time.Date(2026, 12, 31, 12, 0, 0, 0, time.UTC))

	loadStarted := make(chan struct{})
	releaseLoad := make(chan struct{})
	var callNum atomic.Int32

	lim := NewLimiter(
		Config{DefaultProjectRequestsPerMinute: 60, DefaultProjectBurst: 10},
		WithClock(clk.Now),
		WithProjectConfigLoader(func(_ context.Context, projectID string) (ProjectRateConfig, error) {
			n := callNum.Add(1)
			if n == 1 {
				close(loadStarted)
				<-releaseLoad
				// Stale config read before PUT /settings committed.
				return ProjectRateConfig{CanonicalID: projectID, HasRPM: true, RPM: 1, HasBurst: true, Burst: 1}, nil
			}
			// Fresh config read after PUT /settings committed.
			return ProjectRateConfig{CanonicalID: projectID, HasRPM: true, RPM: 0}, nil
		}),
	)

	done := make(chan Result, 1)
	go func() {
		done <- lim.Allow("proj-race")
	}()

	// Wait until the first load is in flight, then invalidate before it finishes.
	<-loadStarted
	lim.InvalidateProject("proj-race")
	close(releaseLoad)

	if res := <-done; !res.Allowed {
		t.Fatalf("in-flight request should still complete with its loaded config: %+v", res)
	}

	// The stale result must NOT have been inserted into cfgCache.
	if got := lim.CachedProjectConfigs(); got != 0 {
		t.Fatalf("stale in-flight load must not repopulate cfgCache after InvalidateProject; got %d entries", got)
	}

	// The next request must miss the cache, load the fresh unlimited config,
	// and succeed (even though the first call consumed the stale burst=1 token).
	for i := range 3 {
		if res := lim.Allow("proj-race"); !res.Allowed {
			t.Fatalf("post-invalidation request %d must use fresh unlimited config: %+v", i, res)
		}
	}
	if got := callNum.Load(); got != 2 {
		t.Fatalf("expected exactly 2 loader calls (1 stale + 1 fresh cached), got %d", got)
	}
	if got := lim.CachedProjectConfigs(); got != 1 {
		t.Fatalf("fresh config should be cached (1 entry), got %d", got)
	}
}
