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

package mcpserver

import (
	"context"
	"fmt"
	"log/slog"
	"net/http"
	"sync"
	"time"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/metric"
	"go.opentelemetry.io/otel/metric/noop"
)

const (
	frontDoorInstrumentationName = "github.com/GoogleCloudPlatform/scion/pkg/mcpserver"

	// MetricFrontDoorRefusals is the OTel Int64Counter name for pre-dispatch
	// MCP front-door refusals.
	MetricFrontDoorRefusals = "scion.mcp.frontdoor.refusals"

	// Closed-enum OTel attribute / structured log keys for front-door refusals.
	AttrFrontDoorStage          = "stage"
	AttrFrontDoorHTTPStatus     = "http_status"
	AttrFrontDoorReason         = "reason"
	AttrFrontDoorMethodCategory = "method_category"

	// DefaultFrontDoorLogBurst is the default burst allowance per closed-enum
	// refusal key before front-door refusal log lines are rate-limited.
	DefaultFrontDoorLogBurst = 5
	// DefaultFrontDoorLogInterval is the default refill interval for one
	// front-door refusal log line per closed-enum refusal key.
	DefaultFrontDoorLogInterval = 10 * time.Second
)

// FrontDoorStage identifies the pre-dispatch front-door stage that refused a
// request. Values form a strictly bounded, closed enum.
type FrontDoorStage string

const (
	FrontDoorStageShutdown      FrontDoorStage = "shutdown"
	FrontDoorStageOrigin        FrontDoorStage = "origin"
	FrontDoorStageCredential    FrontDoorStage = "credential"
	FrontDoorStageExperiment    FrontDoorStage = "experiment"
	FrontDoorStagePrincipal     FrontDoorStage = "principal"
	FrontDoorStageOAuthResource FrontDoorStage = "oauth_resource"
	frontDoorStageUnknown       FrontDoorStage = "unknown"
)

// FrontDoorRefusalReason identifies why the front door refused a request.
// Values form a strictly bounded, closed enum.
type FrontDoorRefusalReason string

const (
	FrontDoorReasonShuttingDown                 FrontDoorRefusalReason = "shutting_down"
	FrontDoorReasonOriginNotAllowed             FrontDoorRefusalReason = "origin_not_allowed"
	FrontDoorReasonInvalidAuthScheme            FrontDoorRefusalReason = "invalid_auth_scheme"
	FrontDoorReasonMissingCredential            FrontDoorRefusalReason = "missing_credential"
	FrontDoorReasonAmbiguousCredentials         FrontDoorRefusalReason = "ambiguous_credentials"
	FrontDoorReasonUnsupportedDevToken          FrontDoorRefusalReason = "unsupported_dev_token"
	FrontDoorReasonUnsupportedDelegatedAgentTok FrontDoorRefusalReason = "unsupported_delegated_agent_token"
	FrontDoorReasonUnsupportedAgentJWT          FrontDoorRefusalReason = "unsupported_agent_jwt"
	FrontDoorReasonExperimentDisabled           FrontDoorRefusalReason = "experiment_disabled"
	FrontDoorReasonExperimentCheckFailed        FrontDoorRefusalReason = "experiment_check_failed"
	FrontDoorReasonUpstreamAuthFailed           FrontDoorRefusalReason = "upstream_auth_failed"
	FrontDoorReasonHubUnauthorized              FrontDoorRefusalReason = "hub_unauthorized"
	FrontDoorReasonHubForbidden                 FrontDoorRefusalReason = "hub_forbidden"
	FrontDoorReasonBackendUnavailable           FrontDoorRefusalReason = "backend_unavailable"
	FrontDoorReasonOAuthResourceMismatch        FrontDoorRefusalReason = "oauth_resource_mismatch"
	frontDoorReasonUnknown                      FrontDoorRefusalReason = "unknown"
)

// FrontDoorMethodCategory classifies the HTTP request method into a closed
// enum so arbitrary request methods never enter metrics or logs.
type FrontDoorMethodCategory string

const (
	FrontDoorMethodPost    FrontDoorMethodCategory = "post"
	FrontDoorMethodGet     FrontDoorMethodCategory = "get"
	FrontDoorMethodDelete  FrontDoorMethodCategory = "delete"
	FrontDoorMethodOptions FrontDoorMethodCategory = "options"
	FrontDoorMethodOther   FrontDoorMethodCategory = "other"
)

// FrontDoorRefusalKey uniquely identifies a bounded label tuple for a
// pre-dispatch front-door refusal.
type FrontDoorRefusalKey struct {
	Stage          FrontDoorStage
	HTTPStatus     int
	Reason         FrontDoorRefusalReason
	MethodCategory FrontDoorMethodCategory
}

type logTokenBucket struct {
	tokens     float64
	lastRefill time.Time
	suppressed int64
}

type frontDoorDiagnostics struct {
	mu       sync.Mutex
	counts   map[FrontDoorRefusalKey]int64
	buckets  map[FrontDoorRefusalKey]*logTokenBucket
	burst    int
	interval time.Duration
	now      func() time.Time
	counter  metric.Int64Counter
	logger   *slog.Logger
}

func newFrontDoorDiagnostics(mp metric.MeterProvider, logger *slog.Logger, burst int, interval time.Duration, now func() time.Time) (*frontDoorDiagnostics, error) {
	if mp == nil {
		mp = noop.NewMeterProvider()
	}
	if burst <= 0 {
		burst = DefaultFrontDoorLogBurst
	}
	if interval <= 0 {
		interval = DefaultFrontDoorLogInterval
	}
	if now == nil {
		now = time.Now
	}

	meter := mp.Meter(frontDoorInstrumentationName)
	counter, err := meter.Int64Counter(
		MetricFrontDoorRefusals,
		metric.WithUnit("{refusal}"),
		metric.WithDescription("Number of pre-dispatch MCP front-door request refusals, by stage, HTTP status, reason, and method category"),
	)
	if err != nil {
		return nil, fmt.Errorf("mcpserver: registering %s: %w", MetricFrontDoorRefusals, err)
	}

	return &frontDoorDiagnostics{
		counts:   make(map[FrontDoorRefusalKey]int64),
		buckets:  make(map[FrontDoorRefusalKey]*logTokenBucket),
		burst:    burst,
		interval: interval,
		now:      now,
		counter:  counter,
		logger:   logger,
	}, nil
}

func classifyHTTPMethod(method string) FrontDoorMethodCategory {
	switch method {
	case http.MethodPost:
		return FrontDoorMethodPost
	case http.MethodGet:
		return FrontDoorMethodGet
	case http.MethodDelete:
		return FrontDoorMethodDelete
	case http.MethodOptions:
		return FrontDoorMethodOptions
	default:
		return FrontDoorMethodOther
	}
}

func sanitizeFrontDoorStage(stage FrontDoorStage) FrontDoorStage {
	switch stage {
	case FrontDoorStageShutdown,
		FrontDoorStageOrigin,
		FrontDoorStageCredential,
		FrontDoorStageExperiment,
		FrontDoorStagePrincipal,
		FrontDoorStageOAuthResource:
		return stage
	default:
		return frontDoorStageUnknown
	}
}

func sanitizeFrontDoorReason(reason FrontDoorRefusalReason) FrontDoorRefusalReason {
	switch reason {
	case FrontDoorReasonShuttingDown,
		FrontDoorReasonOriginNotAllowed,
		FrontDoorReasonInvalidAuthScheme,
		FrontDoorReasonMissingCredential,
		FrontDoorReasonAmbiguousCredentials,
		FrontDoorReasonUnsupportedDevToken,
		FrontDoorReasonUnsupportedDelegatedAgentTok,
		FrontDoorReasonUnsupportedAgentJWT,
		FrontDoorReasonExperimentDisabled,
		FrontDoorReasonExperimentCheckFailed,
		FrontDoorReasonUpstreamAuthFailed,
		FrontDoorReasonHubUnauthorized,
		FrontDoorReasonHubForbidden,
		FrontDoorReasonBackendUnavailable,
		FrontDoorReasonOAuthResourceMismatch:
		return reason
	default:
		return frontDoorReasonUnknown
	}
}

func sanitizeFrontDoorHTTPStatus(status int) int {
	switch status {
	case http.StatusUnauthorized,
		http.StatusForbidden,
		http.StatusNotFound,
		http.StatusServiceUnavailable:
		return status
	default:
		return 0
	}
}

func sanitizeFrontDoorKey(stage FrontDoorStage, httpStatus int, reason FrontDoorRefusalReason, httpMethod string) FrontDoorRefusalKey {
	return FrontDoorRefusalKey{
		Stage:          sanitizeFrontDoorStage(stage),
		HTTPStatus:     sanitizeFrontDoorHTTPStatus(httpStatus),
		Reason:         sanitizeFrontDoorReason(reason),
		MethodCategory: classifyHTTPMethod(httpMethod),
	}
}

// record increments the exact refusal counter (in-process and OTel) once and
// emits a sanitized, rate-limited structured log line. It never accepts or
// logs request-derived strings, headers, bodies, credentials, caller identity,
// or raw error text.
func (d *frontDoorDiagnostics) record(ctx context.Context, stage FrontDoorStage, httpStatus int, reason FrontDoorRefusalReason, httpMethod string) {
	if d == nil {
		return
	}
	key := sanitizeFrontDoorKey(stage, httpStatus, reason, httpMethod)

	now := d.now()
	d.mu.Lock()
	d.counts[key]++
	shouldLog, suppressed := d.allowLogLocked(key, now)
	d.mu.Unlock()

	if d.counter != nil {
		d.counter.Add(ctx, 1, metric.WithAttributes(
			attribute.String(AttrFrontDoorStage, string(key.Stage)),
			attribute.Int(AttrFrontDoorHTTPStatus, key.HTTPStatus),
			attribute.String(AttrFrontDoorReason, string(key.Reason)),
			attribute.String(AttrFrontDoorMethodCategory, string(key.MethodCategory)),
		))
	}

	if shouldLog && d.logger != nil {
		attrs := []any{
			slog.String(AttrFrontDoorStage, string(key.Stage)),
			slog.Int(AttrFrontDoorHTTPStatus, key.HTTPStatus),
			slog.String(AttrFrontDoorReason, string(key.Reason)),
			slog.String(AttrFrontDoorMethodCategory, string(key.MethodCategory)),
		}
		if suppressed > 0 {
			attrs = append(attrs, slog.Int64("suppressed", suppressed))
		}
		d.logger.Warn("mcp front-door refusal", attrs...)
	}
}

func (d *frontDoorDiagnostics) allowLogLocked(key FrontDoorRefusalKey, now time.Time) (bool, int64) {
	b, ok := d.buckets[key]
	if !ok {
		b = &logTokenBucket{
			tokens:     float64(d.burst),
			lastRefill: now,
		}
		d.buckets[key] = b
	} else if elapsed := now.Sub(b.lastRefill); elapsed > 0 {
		refill := float64(elapsed) / float64(d.interval)
		b.tokens += refill
		if maxTokens := float64(d.burst); b.tokens > maxTokens {
			b.tokens = maxTokens
		}
		b.lastRefill = now
	}

	if b.tokens >= 1.0 {
		b.tokens -= 1.0
		suppressed := b.suppressed
		b.suppressed = 0
		return true, suppressed
	}
	b.suppressed++
	return false, 0
}

func (d *frontDoorDiagnostics) snapshot() map[FrontDoorRefusalKey]int64 {
	if d == nil {
		return map[FrontDoorRefusalKey]int64{}
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	out := make(map[FrontDoorRefusalKey]int64, len(d.counts))
	for k, v := range d.counts {
		out[k] = v
	}
	return out
}

func (d *frontDoorDiagnostics) total() int64 {
	if d == nil {
		return 0
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	var sum int64
	for _, v := range d.counts {
		sum += v
	}
	return sum
}
