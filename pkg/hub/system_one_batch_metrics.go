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

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/metric"

	"github.com/GoogleCloudPlatform/scion/pkg/ruleengine"
	systemoneprovider "github.com/GoogleCloudPlatform/scion/pkg/systemone/provider"
)

const (
	// MetricRuleBatchRequestsTotal counts executed batched rule-engine requests
	// by registered dialect and closed outcome token (A2 §7, O-7).
	MetricRuleBatchRequestsTotal = "rule_batch_requests_total"
	// MetricRuleBatchQuestions records the distribution of question counts per
	// executed batched rule-engine request (counts only; A2 §7, O-7).
	MetricRuleBatchQuestions = "rule_batch_questions"
	// MetricSystemOneBatchAttestationRevertsTotal counts per-process
	// served_version_mismatch reversions to singleton evaluation (Part G O-4(b)).
	MetricSystemOneBatchAttestationRevertsTotal = "system_one_batch_attestation_reverts_total"
)

// OTelSystemOneBatchMetrics records content-free, low-cardinality OTel metrics
// for multi-question rule-engine batching (ptone/scion#10061, A2 §7, O-7).
//
// Cardinality invariants:
//   - Never attach project_id, rule_id, batch_id, or user content.
//   - dialect is the closed registered dialect name, never a provider/model.
//   - outcome is one of the closed ruleengine.BatchOutcome* tokens.
type OTelSystemOneBatchMetrics struct {
	requests  metric.Int64Counter
	questions metric.Int64Histogram
	reverts   metric.Int64Counter
}

// NewOTelSystemOneBatchMetrics constructs the rule-batching OTel counters and
// question-count histogram from mp.
func NewOTelSystemOneBatchMetrics(mp metric.MeterProvider) (*OTelSystemOneBatchMetrics, error) {
	if mp == nil {
		return nil, errors.New("otel system one batch metrics: nil MeterProvider")
	}
	meter := mp.Meter(instrumentationScope)

	reqs, err := meter.Int64Counter(
		MetricRuleBatchRequestsTotal,
		metric.WithUnit("{request}"),
		metric.WithDescription("Total batched rule-engine requests by dialect and closed outcome."),
	)
	if err != nil {
		return nil, err
	}

	qs, err := meter.Int64Histogram(
		MetricRuleBatchQuestions,
		metric.WithUnit("{question}"),
		metric.WithDescription("Question count per batched rule-engine request."),
		metric.WithExplicitBucketBoundaries(1, 2, 4, 8, 12, 16, 24, 32),
	)
	if err != nil {
		return nil, err
	}

	revs, err := meter.Int64Counter(
		MetricSystemOneBatchAttestationRevertsTotal,
		metric.WithUnit("{revert}"),
		metric.WithDescription("Total System One batch attestation reversions to singleton on served_version_mismatch."),
	)
	if err != nil {
		return nil, err
	}

	return &OTelSystemOneBatchMetrics{
		requests:  reqs,
		questions: qs,
		reverts:   revs,
	}, nil
}

// SetSystemOneBatchMetrics wires the rule-batching OTel metrics recorder.
// Nil disables OTel metric emission.
func (s *Server) SetSystemOneBatchMetrics(m *OTelSystemOneBatchMetrics) {
	s.systemOneBatchMetrics.Store(m)
}

func (s *Server) recordRuleBatchReport(ctx context.Context, report ruleengine.BatchReport) {
	m := s.systemOneBatchMetrics.Load()
	if m == nil || len(report.Entries) == 0 {
		return
	}
	mCtx := spanFreeContext(ctx)
	for _, entry := range report.Entries {
		m.requests.Add(
			mCtx,
			1,
			metric.WithAttributes(
				attribute.String("dialect", entry.Dialect),
				attribute.String("outcome", entry.Outcome),
			),
		)
		m.questions.Record(
			mCtx,
			int64(entry.Summary.Questions),
			metric.WithAttributes(
				attribute.String("dialect", entry.Dialect),
			),
		)
	}
}

// recordSystemOneBatchRevert increments the attestation-revert counter.
// Cardinality constraint (Audit I-3): adapter and configured_model are bounded
// only while batch attestations remain compiled-in; if attestations ever become
// runtime- or admin-configurable, drop or bucket these labels before enabling.
func (s *Server) recordSystemOneBatchRevert(key systemoneprovider.BatchAttestationKey, _, _ string) {
	m := s.systemOneBatchMetrics.Load()
	if m == nil {
		return
	}
	m.reverts.Add(
		context.Background(),
		1,
		metric.WithAttributes(
			attribute.String("adapter", key.Adapter),
			attribute.String("configured_model", key.Model),
		),
	)
}
