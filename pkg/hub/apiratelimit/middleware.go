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
	"fmt"
	"log/slog"
	"net/http"
	"strconv"
	"strings"
	"sync"

	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/metric"

	"github.com/GoogleCloudPlatform/scion/pkg/hub/apierr"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/internal/principal"
)

const rejectionsMetricName = "scion.hub.api.ratelimit.rejections"

var (
	rejectionCounterOnce sync.Once
	rejectionCounter     metric.Int64Counter
)

func recordRejectionMetric(ctx context.Context, res Result) {
	rejectionCounterOnce.Do(func() {
		meter := otel.Meter("scion.hub.apiratelimit")
		c, err := meter.Int64Counter(
			rejectionsMetricName,
			metric.WithDescription("Count of Hub HTTP API requests rejected by API rate limiting"),
		)
		if err != nil {
			slog.Warn("apiratelimit: failed to create OTel rejection counter", "error", err)
			return
		}
		rejectionCounter = c
	})
	if rejectionCounter != nil {
		rejectionCounter.Add(ctx, 1, metric.WithAttributes(
			attribute.String("scope", res.Scope),
			attribute.String("limit", res.Limit),
		))
	}
}

// MiddlewareOptions injects Hub context hooks into the API rate-limit
// middleware while keeping pkg/hub/apiratelimit a leaf package.
type MiddlewareOptions struct {
	// IsEnabled returns whether the hub.api_rate_limits experiment is active.
	// When nil or returning false, the middleware is a single boolean no-op.
	IsEnabled func() bool

	// GetIdentity extracts the authenticated principal (if any) from ctx.
	GetIdentity func(ctx context.Context) principal.Identity

	// IsBroker reports whether ctx carries an authenticated Runtime Broker.
	IsBroker func(ctx context.Context) bool

	// IsPlatformAdmin reports whether ctx carries an unscoped local platform
	// admin (for /api/v1/admin/* lockout-prevention exemption).
	IsPlatformAdmin func(ctx context.Context) bool

	// ResolveProjectID normalizes a raw path segment (e.g. "{uuid}__{slug}")
	// into a canonical project UUID. If nil, the raw segment is used as-is.
	ResolveProjectID func(raw string) string

	// PathForLog returns a redacted/normalized path safe for structured logs.
	// If nil, a static coarse route pattern is logged instead of raw URL paths.
	PathForLog func(r *http.Request) string
}

// Middleware returns an HTTP middleware enforcing Limiter on /api/v1/*
// requests according to opts.
func Middleware(limiter *Limiter, opts MiddlewareOptions) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		if limiter == nil {
			return next
		}
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if opts.IsEnabled == nil || !opts.IsEnabled() {
				next.ServeHTTP(w, r)
				return
			}

			path := r.URL.Path
			if !strings.HasPrefix(path, "/api/v1/") {
				next.ServeHTTP(w, r)
				return
			}

			ctx := r.Context()

			// Mandatory control-plane exemptions (§3.5).
			if opts.IsBroker != nil && opts.IsBroker(ctx) {
				next.ServeHTTP(w, r)
				return
			}
			if isAdminPath(path) && opts.IsPlatformAdmin != nil && opts.IsPlatformAdmin(ctx) {
				next.ServeHTTP(w, r)
				return
			}
			if IsExemptPath(r.Method, path) {
				next.ServeHTTP(w, r)
				return
			}

			var ident principal.Identity
			if opts.GetIdentity != nil {
				ident = opts.GetIdentity(ctx)
			}

			projectID := ResolveProjectID(path, ident, opts.ResolveProjectID)
			res := limiter.AllowWithContext(ctx, projectID)
			if res.Allowed {
				next.ServeHTTP(w, r)
				return
			}

			recordRejectionMetric(ctx, res)

			principalType := "anonymous"
			if ident != nil {
				principalType = ident.Type()
			}
			logPath := ""
			if opts.PathForLog != nil {
				logPath = opts.PathForLog(r)
			}
			slog.Warn("API rate limit exceeded",
				"scope", res.Scope,
				"scope_id", res.ScopeID,
				"limit", res.Limit,
				"retry_after_s", res.RetryAfterSeconds,
				"principal_type", principalType,
				"method", r.Method,
				"path", logPath,
			)

			WriteRateLimitError(w, res)
		})
	}
}

// WriteRateLimitError writes the HTTP 429 Too Many Requests refusal response
// with Retry-After, X-RateLimit-Limit, X-RateLimit-Scope headers and the
// structured rate_limited JSON error body (§3.7).
func WriteRateLimitError(w http.ResponseWriter, res Result) {
	w.Header().Set("Retry-After", strconv.Itoa(res.RetryAfterSeconds))
	w.Header().Set("X-RateLimit-Limit", strconv.Itoa(res.RequestsPerMinute))
	w.Header().Set("X-RateLimit-Scope", res.Scope)

	msg := fmt.Sprintf(
		"API rate limit exceeded (%s, scope: %s, limit: %d requests/min); retry in %ds",
		res.Limit, res.Scope, res.RequestsPerMinute, res.RetryAfterSeconds,
	)
	details := map[string]interface{}{
		"limit":             res.Limit,
		"scope":             res.Scope,
		"requestsPerMinute": res.RequestsPerMinute,
		"burst":             res.Burst,
		"retryAfterSeconds": res.RetryAfterSeconds,
	}
	if res.Scope == ScopeProject && res.ScopeID != "" {
		details["scopeId"] = res.ScopeID
	}

	apierr.WriteError(w, http.StatusTooManyRequests, apierr.ErrCodeRateLimited, msg, details)
}

func isAdminPath(path string) bool {
	return path == "/api/v1/admin" || strings.HasPrefix(path, "/api/v1/admin/")
}

// IsExemptPath reports whether (method, path) is an unconditionally exempt
// control-plane, telemetry-ingest, or auth/bootstrap route (§3.5).
// Non-/api/v1/ paths, authenticated brokers, and platform admin /api/v1/admin/*
// requests are checked separately by the middleware.
func IsExemptPath(method, path string) bool {
	rest, ok := strings.CutPrefix(path, "/api/v1/")
	if !ok {
		return true
	}
	rest = strings.TrimSuffix(rest, "/")
	if rest == "" {
		return false
	}

	// Auth / bootstrap safety.
	if method == http.MethodGet && rest == "settings/public" {
		return true
	}
	if method == http.MethodPost && rest == "auth/logout" {
		return true
	}

	parts := strings.Split(rest, "/")
	switch len(parts) {
	case 2:
		// DELETE /api/v1/agents/{id}
		return method == http.MethodDelete && parts[0] == "agents" && parts[1] != ""
	case 3:
		// POST /api/v1/agents/{id}/stop|suspend
		return method == http.MethodPost && parts[0] == "agents" && parts[1] != "" &&
			(parts[2] == "stop" || parts[2] == "suspend")
	case 4:
		// POST /api/v1/agents/{id}/usage/events
		if method == http.MethodPost && parts[0] == "agents" && parts[1] != "" &&
			parts[2] == "usage" && parts[3] == "events" {
			return true
		}
		// DELETE /api/v1/projects/{projectId}/agents/{id}
		return method == http.MethodDelete && parts[0] == "projects" && parts[1] != "" &&
			parts[2] == "agents" && parts[3] != ""
	case 5:
		// POST /api/v1/projects/{projectId}/agents/{id}/stop|suspend
		return method == http.MethodPost && parts[0] == "projects" && parts[1] != "" &&
			parts[2] == "agents" && parts[3] != "" &&
			(parts[4] == "stop" || parts[4] == "suspend")
	case 6:
		// POST /api/v1/brokers/{id}/agents/{agentId}/usage/events
		return method == http.MethodPost && parts[0] == "brokers" && parts[1] != "" &&
			parts[2] == "agents" && parts[3] != "" &&
			parts[4] == "usage" && parts[5] == "events"
	default:
		return false
	}
}

// ExtractProjectIDFromPath extracts the raw project ID segment from a
// /api/v1/projects/{rawID}[/...] path, excluding non-ID sub-routes
// ("register" and "import").
func ExtractProjectIDFromPath(path string) string {
	rest, ok := strings.CutPrefix(path, "/api/v1/projects/")
	if !ok || rest == "" {
		return ""
	}
	rawID, _, _ := strings.Cut(rest, "/")
	if rawID == "" || rawID == "register" || rawID == "import" {
		return ""
	}
	return rawID
}

// ResolveProjectID attributes a request to a project ID without any DB query
// using the §3.4 priority order:
//  1. /api/v1/projects/{rawID}/... (normalized via normalize)
//  2. Authenticated AgentIdentity.ProjectID()
//  3. Project-scoped ScopedUserIdentity boundary ProjectID
//  4. "" (Hub-wide bucket only)
func ResolveProjectID(path string, ident principal.Identity, normalize func(string) string) string {
	if rawID := ExtractProjectIDFromPath(path); rawID != "" {
		if normalize != nil {
			return normalize(rawID)
		}
		return rawID
	}
	if ident == nil {
		return ""
	}
	if agentIdent, ok := ident.(principal.AgentIdentity); ok && agentIdent != nil {
		return agentIdent.ProjectID()
	}
	if scoped, ok := ident.(*principal.ScopedUserIdentity); ok && scoped != nil {
		if b := scoped.Boundary(); b.Kind == principal.BoundaryKindProject {
			return b.ProjectID
		}
	}
	return ""
}
