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

package analyticsexport

import (
	"context"
	"fmt"
	"time"

	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/metric"
)

// OTel metric names emitted by the Hub Cloud Logging agent.usage forwarder.
const (
	MetricCloudLoggingForwardedTotal = "scion.cloud_logging_usage_forwarder.forwarded_total"
	MetricCloudLoggingFailuresTotal  = "scion.cloud_logging_usage_forwarder.failures_total"
	MetricCloudLoggingTrimmedTotal   = "scion.cloud_logging_usage_forwarder.trimmed_total"
	MetricCloudLoggingLagSeconds     = "scion.cloud_logging_usage_forwarder.lag_seconds"
)

// Failure classes and reasons recorded on MetricCloudLoggingFailuresTotal.
const (
	CLFailureClassConfig = "config"
	CLFailureClassStore  = "store"

	CLFailureReasonSinkUnavailable = "sink_unavailable"
	CLFailureReasonConfigInvalid   = "config_invalid"
	CLFailureReasonLoadState       = "load_state"
	CLFailureReasonSaveState       = "save_state"
	CLFailureReasonFetch           = "fetch"
	CLFailureReasonTrim            = "trim"
)

// Trim reasons recorded on MetricCloudLoggingTrimmedTotal.
const (
	CLTrimReasonAge              = "age"
	CLTrimReasonMaxRows          = "max_rows"
	CLTrimReasonPermanentFailure = "permanent_failure"
	CLTrimReasonTooLarge         = "too_large"
)

// CloudLoggingForwarderMetrics holds the OTel instruments for the Cloud Logging
// agent.usage forwarder.
type CloudLoggingForwarderMetrics struct {
	forwardedTotal metric.Int64Counter
	failuresTotal  metric.Int64Counter
	trimmedTotal   metric.Int64Counter
	lagSeconds     metric.Float64Gauge
}

// NewCloudLoggingForwarderMetrics constructs CloudLoggingForwarderMetrics on
// meter (defaulting to the global OTel meter provider when meter is nil).
func NewCloudLoggingForwarderMetrics(meter metric.Meter) (*CloudLoggingForwarderMetrics, error) {
	if meter == nil {
		meter = otel.GetMeterProvider().Meter(meterName)
	}
	forwardedTotal, err := meter.Int64Counter(
		MetricCloudLoggingForwardedTotal,
		metric.WithDescription("Total usage_events forwarded to Cloud Logging as agent.usage events"),
		metric.WithUnit("{event}"),
	)
	if err != nil {
		return nil, fmt.Errorf("create %s: %w", MetricCloudLoggingForwardedTotal, err)
	}
	failuresTotal, err := meter.Int64Counter(
		MetricCloudLoggingFailuresTotal,
		metric.WithDescription("Total Cloud Logging usage forwarder failures by class and reason"),
		metric.WithUnit("{error}"),
	)
	if err != nil {
		return nil, fmt.Errorf("create %s: %w", MetricCloudLoggingFailuresTotal, err)
	}
	trimmedTotal, err := meter.Int64Counter(
		MetricCloudLoggingTrimmedTotal,
		metric.WithDescription("Total unforwarded usage_events trimmed or permanently skipped by the Cloud Logging forwarder"),
		metric.WithUnit("{event}"),
	)
	if err != nil {
		return nil, fmt.Errorf("create %s: %w", MetricCloudLoggingTrimmedTotal, err)
	}
	lagSeconds, err := meter.Float64Gauge(
		MetricCloudLoggingLagSeconds,
		metric.WithDescription("Age in seconds of the oldest unforwarded usage_events row for Cloud Logging"),
		metric.WithUnit("s"),
	)
	if err != nil {
		return nil, fmt.Errorf("create %s: %w", MetricCloudLoggingLagSeconds, err)
	}
	return &CloudLoggingForwarderMetrics{
		forwardedTotal: forwardedTotal,
		failuresTotal:  failuresTotal,
		trimmedTotal:   trimmedTotal,
		lagSeconds:     lagSeconds,
	}, nil
}

// RecordForwarded adds count to MetricCloudLoggingForwardedTotal.
func (m *CloudLoggingForwarderMetrics) RecordForwarded(ctx context.Context, count int64) {
	if m == nil || count <= 0 {
		return
	}
	m.forwardedTotal.Add(ctx, count)
}

// RecordFailure increments MetricCloudLoggingFailuresTotal for class and reason.
func (m *CloudLoggingForwarderMetrics) RecordFailure(ctx context.Context, class, reason string) {
	if m == nil {
		return
	}
	m.failuresTotal.Add(ctx, 1, metric.WithAttributes(
		attribute.String("class", class),
		attribute.String("reason", reason),
	))
}

// RecordTrimmed adds count to MetricCloudLoggingTrimmedTotal with reason.
func (m *CloudLoggingForwarderMetrics) RecordTrimmed(ctx context.Context, count int64, reason string) {
	if m == nil || count <= 0 {
		return
	}
	m.trimmedTotal.Add(ctx, count, metric.WithAttributes(
		attribute.String("reason", reason),
	))
}

// RecordLag records MetricCloudLoggingLagSeconds.
func (m *CloudLoggingForwarderMetrics) RecordLag(ctx context.Context, lag time.Duration) {
	if m == nil {
		return
	}
	if lag < 0 {
		lag = 0
	}
	m.lagSeconds.Record(ctx, lag.Seconds())
}
