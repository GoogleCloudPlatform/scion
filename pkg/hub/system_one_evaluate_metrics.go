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

package hub

import (
	"context"
	"errors"
	"time"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/metric"

	"github.com/GoogleCloudPlatform/scion/pkg/systemone"
	systemoneprovider "github.com/GoogleCloudPlatform/scion/pkg/systemone/provider"
)

const (
	// MetricSystemOneEvaluateRequestsTotal counts standalone System One
	// evaluation requests by outcome and refusal code (no project_id or rule_id
	// label; ptone/scion#10138, design §4.10, §5 condition 3).
	MetricSystemOneEvaluateRequestsTotal = "system_one_evaluate_requests_total"
	// MetricSystemOneEvaluateTokensTotal counts reported input and output tokens
	// consumed by standalone System One evaluations (no project_id or rule_id label).
	MetricSystemOneEvaluateTokensTotal = "system_one_evaluate_tokens_total"
	// MetricSystemOneEvaluateDurationSeconds records latency of executed
	// standalone System One evaluations in seconds (no project_id or rule_id label).
	MetricSystemOneEvaluateDurationSeconds = "system_one_evaluate_duration_seconds"
)

// OTelSystemOneEvaluateMetrics records OTel metrics for standalone System One
// evaluations (ptone/scion#10138, design §4.10, D5).
//
// Cardinality & seam invariants:
//   - Never attach a project_id label (unbounded cardinality).
//   - Never attach a rule_id label (empty for standalone evaluations; seam 3(a)).
type OTelSystemOneEvaluateMetrics struct {
	requests metric.Int64Counter
	tokens   metric.Int64Counter
	duration metric.Float64Histogram
}

// NewOTelSystemOneEvaluateMetrics constructs the standalone System One
// evaluation OTel counters and latency histogram from mp.
func NewOTelSystemOneEvaluateMetrics(mp metric.MeterProvider) (*OTelSystemOneEvaluateMetrics, error) {
	if mp == nil {
		return nil, errors.New("otel system one evaluate metrics: nil MeterProvider")
	}
	meter := mp.Meter(instrumentationScope)

	reqs, err := meter.Int64Counter(
		MetricSystemOneEvaluateRequestsTotal,
		metric.WithUnit("{request}"),
		metric.WithDescription("Total standalone System One evaluation requests by outcome and refusal code."),
	)
	if err != nil {
		return nil, err
	}

	toks, err := meter.Int64Counter(
		MetricSystemOneEvaluateTokensTotal,
		metric.WithUnit("{token}"),
		metric.WithDescription("Total provider-reported tokens consumed by standalone System One evaluations."),
	)
	if err != nil {
		return nil, err
	}

	dur, err := meter.Float64Histogram(
		MetricSystemOneEvaluateDurationSeconds,
		metric.WithUnit("s"),
		metric.WithDescription("Duration of executed standalone System One evaluations."),
		metric.WithExplicitBucketBoundaries(0.01, 0.05, 0.1, 0.25, 0.5, 1, 2, 3, 5, 10, 30),
	)
	if err != nil {
		return nil, err
	}

	return &OTelSystemOneEvaluateMetrics{
		requests: reqs,
		tokens:   toks,
		duration: dur,
	}, nil
}

// SetSystemOneEvaluateMetrics wires the standalone System One evaluation OTel
// metrics recorder. Nil disables OTel metric emission.
func (s *Server) SetSystemOneEvaluateMetrics(m *OTelSystemOneEvaluateMetrics) {
	s.systemOneEvalMetrics.Store(m)
}

func (s *Server) recordSystemOneEvaluateRefusal(ctx context.Context, projectID, refusalCode string) {
	if m := s.systemOneEvalMetrics.Load(); m != nil {
		m.requests.Add(
			spanFreeContext(ctx),
			1,
			metric.WithAttributes(
				attribute.String("outcome", "refused"),
				attribute.String("refusal", refusalCode),
			),
		)
	}
	s.logSystemOneEvaluateRefusal(ctx, projectID, refusalCode)
}

func (s *Server) recordSystemOneEvaluateOutcome(
	ctx context.Context,
	class systemone.Class,
	elapsed time.Duration,
	usage *systemoneprovider.Usage,
) {
	m := s.systemOneEvalMetrics.Load()
	if m == nil {
		return
	}
	outcome := string(class)
	if outcome == "" {
		outcome = string(systemone.ClassFailed)
	}
	mctx := spanFreeContext(ctx)
	m.requests.Add(
		mctx,
		1,
		metric.WithAttributes(
			attribute.String("outcome", outcome),
			attribute.String("refusal", ""),
		),
	)
	secs := elapsed.Seconds()
	if secs < 0 {
		secs = 0
	}
	m.duration.Record(
		mctx,
		secs,
		metric.WithAttributes(
			attribute.String("outcome", outcome),
		),
	)
	if usage != nil {
		if usage.InputTokens > 0 {
			m.tokens.Add(
				mctx,
				int64(usage.InputTokens),
				metric.WithAttributes(
					attribute.String("direction", "input"),
					attribute.String("consumer", systemone.EvaluateConsumerName),
				),
			)
		}
		if usage.OutputTokens > 0 {
			m.tokens.Add(
				mctx,
				int64(usage.OutputTokens),
				metric.WithAttributes(
					attribute.String("direction", "output"),
					attribute.String("consumer", systemone.EvaluateConsumerName),
				),
			)
		}
	}
}
