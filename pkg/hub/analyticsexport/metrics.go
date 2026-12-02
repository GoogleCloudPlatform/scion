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

const meterName = "github.com/GoogleCloudPlatform/scion/pkg/hub/analyticsexport"

// OTel metric names emitted by the Hub analytics exporter.
const (
	MetricRowsTotal     = "scion.analytics_export.rows_total"
	MetricObjectsTotal  = "scion.analytics_export.objects_total"
	MetricFailuresTotal = "scion.analytics_export.failures_total"
	MetricLagSeconds    = "scion.analytics_export.lag_seconds"
	MetricQueueDepth    = "scion.analytics_export.queue_depth"
	MetricDroppedTotal  = "scion.analytics_export.dropped_total"
)

// Failure stages recorded on MetricFailuresTotal.
const (
	StageFetch              = "fetch"
	StageEncode             = "encode"
	StageWrite              = "write"
	StageAck                = "ack"
	StagePoison             = "poison"
	StageTrim               = "trim"
	StageStorageUnavailable = "storage_unavailable"
	StageConfigInvalid      = "config_invalid"
	StageDependencyDisabled = "dependency_disabled"
)

// Drop reasons recorded on MetricDroppedTotal.
const (
	DropReasonAge      = "age"
	DropReasonOverflow = "overflow"
	DropReasonPoison   = "poison"
)

// Metrics holds the OTel instruments for the Hub analytics exporter.
type Metrics struct {
	rowsTotal     metric.Int64Counter
	objectsTotal  metric.Int64Counter
	failuresTotal metric.Int64Counter
	lagSeconds    metric.Float64Gauge
	queueDepth    metric.Int64Gauge
	droppedTotal  metric.Int64Counter
}

// NewMetrics constructs Metrics on meter (defaulting to the global OTel meter
// provider when meter is nil).
func NewMetrics(meter metric.Meter) (*Metrics, error) {
	if meter == nil {
		meter = otel.GetMeterProvider().Meter(meterName)
	}
	rowsTotal, err := meter.Int64Counter(
		MetricRowsTotal,
		metric.WithDescription("Total rows exported to analytics object storage"),
		metric.WithUnit("{row}"),
	)
	if err != nil {
		return nil, fmt.Errorf("create %s: %w", MetricRowsTotal, err)
	}
	objectsTotal, err := meter.Int64Counter(
		MetricObjectsTotal,
		metric.WithDescription("Total gzipped NDJSON objects written to analytics object storage"),
		metric.WithUnit("{object}"),
	)
	if err != nil {
		return nil, fmt.Errorf("create %s: %w", MetricObjectsTotal, err)
	}
	failuresTotal, err := meter.Int64Counter(
		MetricFailuresTotal,
		metric.WithDescription("Total analytics export failures by stream and stage"),
		metric.WithUnit("{error}"),
	)
	if err != nil {
		return nil, fmt.Errorf("create %s: %w", MetricFailuresTotal, err)
	}
	lagSeconds, err := meter.Float64Gauge(
		MetricLagSeconds,
		metric.WithDescription("Age in seconds of the oldest unexported record for the stream"),
		metric.WithUnit("s"),
	)
	if err != nil {
		return nil, fmt.Errorf("create %s: %w", MetricLagSeconds, err)
	}
	queueDepth, err := meter.Int64Gauge(
		MetricQueueDepth,
		metric.WithDescription("Number of pending unexported items in the stream queue"),
		metric.WithUnit("{item}"),
	)
	if err != nil {
		return nil, fmt.Errorf("create %s: %w", MetricQueueDepth, err)
	}
	droppedTotal, err := meter.Int64Counter(
		MetricDroppedTotal,
		metric.WithDescription("Total unexported items dropped by queue trim or poison bounds"),
		metric.WithUnit("{item}"),
	)
	if err != nil {
		return nil, fmt.Errorf("create %s: %w", MetricDroppedTotal, err)
	}
	return &Metrics{
		rowsTotal:     rowsTotal,
		objectsTotal:  objectsTotal,
		failuresTotal: failuresTotal,
		lagSeconds:    lagSeconds,
		queueDepth:    queueDepth,
		droppedTotal:  droppedTotal,
	}, nil
}

func (m *Metrics) recordExport(ctx context.Context, stream string, rows int) {
	if m == nil {
		return
	}
	attrs := metric.WithAttributes(attribute.String("stream", stream))
	m.rowsTotal.Add(ctx, int64(rows), attrs)
	m.objectsTotal.Add(ctx, 1, attrs)
}

// RecordFailure increments MetricFailuresTotal for stream and stage.
func (m *Metrics) RecordFailure(ctx context.Context, stream, stage string) {
	m.recordFailure(ctx, stream, stage)
}

// RecordLag records MetricLagSeconds for stream.
func (m *Metrics) RecordLag(ctx context.Context, stream string, lag time.Duration) {
	m.recordLag(ctx, stream, lag)
}

// RecordQueueDepth records MetricQueueDepth for stream.
func (m *Metrics) RecordQueueDepth(ctx context.Context, stream string, depth int64) {
	if m == nil {
		return
	}
	if depth < 0 {
		depth = 0
	}
	m.queueDepth.Record(ctx, depth, metric.WithAttributes(
		attribute.String("stream", stream),
	))
}

// RecordDropped increments MetricDroppedTotal for stream and reason.
func (m *Metrics) RecordDropped(ctx context.Context, stream, reason string, count int) {
	if m == nil || count <= 0 {
		return
	}
	m.droppedTotal.Add(ctx, int64(count), metric.WithAttributes(
		attribute.String("stream", stream),
		attribute.String("reason", reason),
	))
}

func (m *Metrics) recordFailure(ctx context.Context, stream, stage string) {
	if m == nil {
		return
	}
	m.failuresTotal.Add(ctx, 1, metric.WithAttributes(
		attribute.String("stream", stream),
		attribute.String("stage", stage),
	))
}

func (m *Metrics) recordLag(ctx context.Context, stream string, lag time.Duration) {
	if m == nil {
		return
	}
	if lag < 0 {
		lag = 0
	}
	m.lagSeconds.Record(ctx, lag.Seconds(), metric.WithAttributes(
		attribute.String("stream", stream),
	))
}
