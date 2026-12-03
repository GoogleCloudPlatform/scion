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

package trajectoryrepair

import (
	"context"
	"fmt"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/metric"
)

const instrumentationScope = "github.com/GoogleCloudPlatform/scion/pkg/hub"

// MetricManifestRepair is the OTel counter recording trajectory segment
// manifest repair outcomes by kind and outcome.
const MetricManifestRepair = "scion.hub.trajectory.manifest_repair"

// Metrics receives trajectory segment manifest repair outcome counts.
type Metrics interface {
	RecordRepair(ctx context.Context, kind, outcome string)
}

// OTelMetrics counts trajectory manifest repair outcomes as
// scion.hub.trajectory.manifest_repair{kind, outcome}.
type OTelMetrics struct {
	total metric.Int64Counter
}

// NewOTelMetrics creates the scion.hub.trajectory.manifest_repair counter.
func NewOTelMetrics(mp metric.MeterProvider) (*OTelMetrics, error) {
	if mp == nil {
		return nil, fmt.Errorf("otel trajectory manifest repair metrics: nil MeterProvider")
	}
	c, err := mp.Meter(instrumentationScope).Int64Counter(
		MetricManifestRepair,
		metric.WithUnit("{segment}"),
		metric.WithDescription("Trajectory segment manifest repair outcomes by candidate kind and outcome."),
	)
	if err != nil {
		return nil, fmt.Errorf("creating trajectory.manifest_repair counter: %w", err)
	}
	return &OTelMetrics{total: c}, nil
}

// RecordRepair implements Metrics.
func (m *OTelMetrics) RecordRepair(ctx context.Context, kind, outcome string) {
	m.total.Add(ctx, 1, metric.WithAttributes(
		attribute.String("kind", kind),
		attribute.String("outcome", outcome),
	))
}
