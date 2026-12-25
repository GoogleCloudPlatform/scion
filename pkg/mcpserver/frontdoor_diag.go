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
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"sync"
	"syscall"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/apiclient"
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
	AttrFrontDoorCause          = "cause"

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

// FrontDoorRefusalCause classifies the sanitized root cause of Hub-side
// front-door refusals (experiment check and principal resolution failures)
// into a strictly bounded, closed enum without exposing raw error text,
// addresses, headers, bodies, or credentials.
type FrontDoorRefusalCause string

const (
	FrontDoorCauseNone              FrontDoorRefusalCause = ""
	FrontDoorCauseUpstream401       FrontDoorRefusalCause = "upstream_401"
	FrontDoorCauseUpstream403       FrontDoorRefusalCause = "upstream_403"
	FrontDoorCauseUpstream429       FrontDoorRefusalCause = "upstream_429"
	FrontDoorCauseUpstream4xx       FrontDoorRefusalCause = "upstream_4xx"
	FrontDoorCauseUpstream5xx       FrontDoorRefusalCause = "upstream_5xx"
	FrontDoorCauseUpstreamOther     FrontDoorRefusalCause = "upstream_other"
	FrontDoorCauseTimeout           FrontDoorRefusalCause = "timeout"
	FrontDoorCauseCanceled          FrontDoorRefusalCause = "canceled"
	FrontDoorCauseTLSError          FrontDoorRefusalCause = "tls_error"
	FrontDoorCauseDNSError          FrontDoorRefusalCause = "dns_error"
	FrontDoorCauseConnectionRefused FrontDoorRefusalCause = "connection_refused"
	FrontDoorCauseTransportError    FrontDoorRefusalCause = "transport_error"
	FrontDoorCauseUnknown           FrontDoorRefusalCause = "unknown"
)

// FrontDoorRefusalKey uniquely identifies a bounded label tuple for a
// pre-dispatch front-door refusal.
type FrontDoorRefusalKey struct {
	Stage          FrontDoorStage
	HTTPStatus     int
	Reason         FrontDoorRefusalReason
	MethodCategory FrontDoorMethodCategory
	Cause          FrontDoorRefusalCause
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

func sanitizeFrontDoorCause(cause FrontDoorRefusalCause) FrontDoorRefusalCause {
	switch cause {
	case FrontDoorCauseNone,
		FrontDoorCauseUpstream401,
		FrontDoorCauseUpstream403,
		FrontDoorCauseUpstream429,
		FrontDoorCauseUpstream4xx,
		FrontDoorCauseUpstream5xx,
		FrontDoorCauseUpstreamOther,
		FrontDoorCauseTimeout,
		FrontDoorCauseCanceled,
		FrontDoorCauseTLSError,
		FrontDoorCauseDNSError,
		FrontDoorCauseConnectionRefused,
		FrontDoorCauseTransportError,
		FrontDoorCauseUnknown:
		return cause
	default:
		return FrontDoorCauseUnknown
	}
}

// classifyHubFrontDoorError maps a Hub-side front-door error to a closed-enum
// cause without retaining any raw error text, hostnames, headers, or payloads.
func classifyHubFrontDoorError(err error) FrontDoorRefusalCause {
	if err == nil {
		return FrontDoorCauseUnknown
	}
	var apiErr *apiclient.APIError
	if errors.As(err, &apiErr) {
		switch {
		case apiErr.StatusCode == http.StatusUnauthorized:
			return FrontDoorCauseUpstream401
		case apiErr.StatusCode == http.StatusForbidden:
			return FrontDoorCauseUpstream403
		case apiErr.StatusCode == http.StatusTooManyRequests:
			return FrontDoorCauseUpstream429
		case apiErr.StatusCode >= 400 && apiErr.StatusCode < 500:
			return FrontDoorCauseUpstream4xx
		case apiErr.StatusCode >= 500 && apiErr.StatusCode < 600:
			return FrontDoorCauseUpstream5xx
		default:
			return FrontDoorCauseUpstreamOther
		}
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return FrontDoorCauseTimeout
	}
	if errors.Is(err, context.Canceled) {
		return FrontDoorCauseCanceled
	}
	var (
		tlsCertVerifyErr *tls.CertificateVerificationError
		tlsRecordErr     tls.RecordHeaderError
		tlsAlertErr      tls.AlertError
		x509InvalidErr   x509.CertificateInvalidError
		x509AuthErr      x509.UnknownAuthorityError
		x509HostErr      x509.HostnameError
		x509RootsErr     x509.SystemRootsError
	)
	if errors.As(err, &tlsCertVerifyErr) ||
		errors.As(err, &tlsRecordErr) ||
		errors.As(err, &tlsAlertErr) ||
		errors.As(err, &x509InvalidErr) ||
		errors.As(err, &x509AuthErr) ||
		errors.As(err, &x509HostErr) ||
		errors.As(err, &x509RootsErr) {
		return FrontDoorCauseTLSError
	}
	var dnsErr *net.DNSError
	if errors.As(err, &dnsErr) {
		return FrontDoorCauseDNSError
	}
	if errors.Is(err, syscall.ECONNREFUSED) {
		return FrontDoorCauseConnectionRefused
	}
	var netErr net.Error
	if errors.As(err, &netErr) {
		if netErr.Timeout() {
			return FrontDoorCauseTimeout
		}
		return FrontDoorCauseTransportError
	}
	var urlErr *url.Error
	if errors.As(err, &urlErr) {
		return FrontDoorCauseTransportError
	}
	return FrontDoorCauseUnknown
}

func sanitizeFrontDoorKey(stage FrontDoorStage, httpStatus int, reason FrontDoorRefusalReason, httpMethod string, cause FrontDoorRefusalCause) FrontDoorRefusalKey {
	return FrontDoorRefusalKey{
		Stage:          sanitizeFrontDoorStage(stage),
		HTTPStatus:     sanitizeFrontDoorHTTPStatus(httpStatus),
		Reason:         sanitizeFrontDoorReason(reason),
		MethodCategory: classifyHTTPMethod(httpMethod),
		Cause:          sanitizeFrontDoorCause(cause),
	}
}

// record increments the exact refusal counter (in-process and OTel) once and
// emits a sanitized, rate-limited structured log line. It never accepts or
// logs request-derived strings, headers, bodies, credentials, caller identity,
// or raw error text.
func (d *frontDoorDiagnostics) record(ctx context.Context, stage FrontDoorStage, httpStatus int, reason FrontDoorRefusalReason, httpMethod string, cause FrontDoorRefusalCause) {
	if d == nil {
		return
	}
	key := sanitizeFrontDoorKey(stage, httpStatus, reason, httpMethod, cause)

	now := d.now()
	d.mu.Lock()
	d.counts[key]++
	shouldLog, suppressed := d.allowLogLocked(key, now)
	d.mu.Unlock()

	if d.counter != nil {
		metricAttrs := []attribute.KeyValue{
			attribute.String(AttrFrontDoorStage, string(key.Stage)),
			attribute.Int(AttrFrontDoorHTTPStatus, key.HTTPStatus),
			attribute.String(AttrFrontDoorReason, string(key.Reason)),
			attribute.String(AttrFrontDoorMethodCategory, string(key.MethodCategory)),
		}
		if key.Cause != FrontDoorCauseNone {
			metricAttrs = append(metricAttrs, attribute.String(AttrFrontDoorCause, string(key.Cause)))
		}
		d.counter.Add(ctx, 1, metric.WithAttributes(metricAttrs...))
	}

	if shouldLog && d.logger != nil {
		attrs := []any{
			slog.String(AttrFrontDoorStage, string(key.Stage)),
			slog.Int(AttrFrontDoorHTTPStatus, key.HTTPStatus),
			slog.String(AttrFrontDoorReason, string(key.Reason)),
			slog.String(AttrFrontDoorMethodCategory, string(key.MethodCategory)),
		}
		if key.Cause != FrontDoorCauseNone {
			attrs = append(attrs, slog.String(AttrFrontDoorCause, string(key.Cause)))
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
