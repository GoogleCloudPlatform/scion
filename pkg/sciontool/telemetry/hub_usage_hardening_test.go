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

package telemetry

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/sciontool/log"
	"github.com/GoogleCloudPlatform/scion/pkg/telemetrycontract"
	commonpb "go.opentelemetry.io/proto/otlp/common/v1"
	logspb "go.opentelemetry.io/proto/otlp/logs/v1"
	metricpb "go.opentelemetry.io/proto/otlp/metrics/v1"
	resourcepb "go.opentelemetry.io/proto/otlp/resource/v1"
)

// --- Item 2: Surface hub_analytics health in snapshot and diagnostics ---

func TestHubAnalyticsHealth_StatesBacklogDeadLettersAndDiagnostics(t *testing.T) {
	t.Setenv("SCION_AGENT_ID", "ag-health-hub")
	t.Setenv("SCION_PROJECT_ID", "proj-health-hub")
	t.Setenv("SCION_HARNESS", "claude")
	t.Setenv("SCION_USAGE_SOURCE", "native")

	// Capture sciontool log output to verify logDeliverySnapshotDisk emits hub_analytics=.
	logFile := filepath.Join(t.TempDir(), "agent.log")
	log.SetLogPath(logFile)
	t.Cleanup(func() { log.SetLogPath("/tmp/agent.log") })

	// 1. GCP-only (no Hub sink) omits hub_analytics completely.
	t.Run("no hub sink omits hub_analytics", func(t *testing.T) {
		p := NewWithConfig(&Config{Enabled: true, CloudEnabled: false, GRPCPort: 0, HTTPPort: 0})
		p.SetAnalyticsOutbox(t.TempDir(), -1, -1)
		if err := p.Start(context.Background()); err != nil {
			t.Fatalf("Start: %v", err)
		}
		defer func() {
			stopCtx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
			defer cancel()
			_ = p.Stop(stopCtx)
		}()
		if _, ok := p.HubAnalyticsDiagnostics(); ok {
			t.Fatal("HubAnalyticsDiagnostics() = ok:true, want false when Hub sink is not configured")
		}
		if got := p.hubAnalyticsSnapshotLine(false); got != "disabled" {
			t.Fatalf("hubAnalyticsSnapshotLine(false) = %q, want disabled", got)
		}
	})

	// 2. Active -> dead letter + last_drain_at -> degraded + backlog -> revoked.
	t.Run("lifecycle states backlog dead letters and diagnostics", func(t *testing.T) {
		var mode atomic.Int32 // 0=ok+reject1, 1=transient-fail, 2=404-revoke
		p := NewWithConfig(&Config{Enabled: true, CloudEnabled: false, GRPCPort: 0, HTTPPort: 0})
		p.SetAnalyticsOutbox(t.TempDir(), -1, -1)
		p.SetHubUsageSink(HubUsageSinkConfig{
			Post: func(_ context.Context, req telemetrycontract.UsageIngestRequest) (*telemetrycontract.UsageIngestResponse, error) {
				switch mode.Load() {
				case 0:
					resp := &telemetrycontract.UsageIngestResponse{Accepted: len(req.Events)}
					if len(req.Events) >= 2 {
						resp.Accepted = len(req.Events) - 1
						resp.Rejected = []telemetrycontract.UsageIngestRejection{{
							Index:   1,
							EventID: req.Events[1].EventID,
							Code:    "invalid_event",
							Reason:  "bad test event",
						}}
					}
					return resp, nil
				case 1:
					return nil, errors.New("hub temporary 503")
				default:
					return nil, ErrUsageIngestRevoked
				}
			},
			RunID:             "run-hub-health",
			HubID:             "hub-health-1",
			DrainInterval:     time.Hour,
			HeartbeatInterval: time.Hour,
		})

		ctx := context.Background()
		if err := p.Start(ctx); err != nil {
			t.Fatalf("Start: %v", err)
		}
		defer func() {
			stopCtx, cancel := context.WithTimeout(ctx, 3*time.Second)
			defer cancel()
			_ = p.Stop(stopCtx)
		}()

		// Stop background loop so we drive RunOnce deterministically.
		p.analytics.drainer.Stop(ctx)

		// Initially active with zero backlog and no drain yet.
		ha, ok := p.HubAnalyticsDiagnostics()
		if !ok {
			t.Fatal("HubAnalyticsDiagnostics() = false, want true")
		}
		if ha.State != telemetrycontract.HubAnalyticsStateActive {
			t.Fatalf("initial state = %q, want active", ha.State)
		}
		if ha.LastDrainAt != "" {
			t.Fatalf("initial LastDrainAt = %q, want empty", ha.LastDrainAt)
		}
		if ha.PendingBytes == nil || *ha.PendingBytes != 0 {
			t.Fatalf("initial PendingBytes = %v, want 0", ha.PendingBytes)
		}

		// Record 2 events and drain: 1 accepted, 1 rejected -> dead letter.
		for i := 0; i < 2; i++ {
			if _, err := p.analytics.native.Record(UsageObservation{
				SourceKind:      "claude.api_request",
				Identity:        telemetrycontract.SourceIdentityRequestID,
				SourceEventID:   "req_aaaaaaaaaaaaaaaa" + string(rune('1'+i)),
				Model:           "claude-sonnet-4-6",
				Status:          telemetrycontract.StatusSuccess,
				Calls:           1,
				Input:           int64Ptr(10),
				InputDerivation: telemetrycontract.InputDerivationReported,
				TokenStatus:     telemetrycontract.TokenStatusReported,
			}); err != nil {
				t.Fatalf("Record(%d): %v", i, err)
			}
		}
		p.analytics.drainer.RunOnce(ctx)

		ha, ok = p.HubAnalyticsDiagnostics()
		if !ok {
			t.Fatal("HubAnalyticsDiagnostics() = false after drain")
		}
		if ha.State != telemetrycontract.HubAnalyticsStateActive {
			t.Fatalf("state after drain = %q, want active", ha.State)
		}
		if ha.LastDrainAt == "" {
			t.Fatal("expected LastDrainAt populated after successful non-empty drain")
		}
		if ha.Delivered != 1 {
			t.Fatalf("Delivered = %d, want 1", ha.Delivered)
		}
		if ha.DeadLetters != 1 || ha.DeadLettersTotal == nil || *ha.DeadLettersTotal != 1 {
			t.Fatalf("dead letters = (%d, %v), want (1, 1)", ha.DeadLetters, ha.DeadLettersTotal)
		}

		// Record another event and fail transiently -> degraded with backlog.
		mode.Store(1)
		if _, err := p.analytics.native.Record(UsageObservation{
			SourceKind:      "claude.api_request",
			Identity:        telemetrycontract.SourceIdentityRequestID,
			SourceEventID:   "req_bbbbbbbbbbbbbbbb1",
			Model:           "claude-sonnet-4-6",
			Status:          telemetrycontract.StatusSuccess,
			Calls:           1,
			Input:           int64Ptr(15),
			InputDerivation: telemetrycontract.InputDerivationReported,
			TokenStatus:     telemetrycontract.TokenStatusReported,
		}); err != nil {
			t.Fatalf("Record(degraded): %v", err)
		}
		p.analytics.drainer.RunOnce(ctx)

		ha, ok = p.HubAnalyticsDiagnostics()
		if !ok {
			t.Fatal("HubAnalyticsDiagnostics() = false when degraded")
		}
		if ha.State != telemetrycontract.HubAnalyticsStateDegraded {
			t.Fatalf("state after transient failure = %q, want degraded", ha.State)
		}
		if ha.RetryBackoffMs <= 0 {
			t.Fatalf("RetryBackoffMs = %d, want > 0", ha.RetryBackoffMs)
		}
		if ha.PendingBytes == nil || *ha.PendingBytes <= 0 {
			t.Fatalf("PendingBytes = %v, want > 0", ha.PendingBytes)
		}
		if ha.SendFailures == 0 {
			t.Fatalf("SendFailures = %d, want > 0", ha.SendFailures)
		}

		// Verify diagnostic log snapshots surface hub_analytics (both inline and disk).
		p.logDeliverySnapshotDisk(true, false)
		p.logDeliverySnapshotDisk(true, true)
		logBytes, err := os.ReadFile(logFile)
		if err != nil {
			t.Fatalf("read log file: %v", err)
		}
		logText := string(logBytes)
		if !strings.Contains(logText, "hub_analytics={State:degraded") || !strings.Contains(logText, "disk=not_read") {
			t.Fatalf("expected inline hub_analytics snapshot in log, got:\n%s", logText)
		}
		if !strings.Contains(logText, "DeadLettersTotal:1") {
			t.Fatalf("expected disk hub_analytics snapshot with DeadLettersTotal:1 in log, got:\n%s", logText)
		}

		// Now revoke (404) -> state=revoked.
		mode.Store(2)
		p.analytics.drainer.mu.Lock()
		p.analytics.drainer.hubRetryAfter = time.Time{}
		p.analytics.drainer.mu.Unlock()
		p.analytics.drainer.RunOnce(ctx)

		ha, ok = p.HubAnalyticsDiagnostics()
		if !ok {
			t.Fatal("HubAnalyticsDiagnostics() = false when revoked")
		}
		if ha.State != telemetrycontract.HubAnalyticsStateRevoked {
			t.Fatalf("state after 404 = %q, want revoked", ha.State)
		}
	})
}

// --- Item 3: Flush-then-flip at suppression switches & deadlock proof ---

func sumMetricValues(rms []*metricpb.ResourceMetrics, name string) (points int, total int64) {
	for _, rm := range rms {
		for _, sm := range rm.GetScopeMetrics() {
			for _, m := range sm.GetMetrics() {
				if m.GetName() != name {
					continue
				}
				for _, dp := range m.GetSum().GetDataPoints() {
					points++
					total += dp.GetAsInt()
				}
			}
		}
	}
	return points, total
}

func TestPipeline_FlushThenFlip_SuppressFalseToTrueAndInverse(t *testing.T) {
	t.Run("false to true exports pre-flip increment directly once and strips post-flip", func(t *testing.T) {
		t.Setenv("SCION_AGENT_ID", "ag-ftf-1")
		t.Setenv("SCION_PROJECT_ID", "proj-ftf-1")
		t.Setenv("SCION_HARNESS", "claude")
		t.Setenv("SCION_USAGE_SOURCE", "native")

		addr, backend := startCaptureOTLPBackend(t)
		p := NewWithConfig(&Config{
			Enabled:      true,
			CloudEnabled: true,
			Endpoint:     addr,
			Protocol:     "grpc",
			Insecure:     true,
			GRPCPort:     0,
			HTTPPort:     0,
		})
		p.SetAnalyticsOutbox(t.TempDir(), -1, -1)
		var hubSuppress atomic.Bool
		p.SetHubUsageSink(HubUsageSinkConfig{
			Post: func(_ context.Context, req telemetrycontract.UsageIngestRequest) (*telemetrycontract.UsageIngestResponse, error) {
				return &telemetrycontract.UsageIngestResponse{
					Accepted:           len(req.Events),
					SuppressDirectOTel: hubSuppress.Load(),
				}, nil
			},
			RunID:              "run-ftf-1",
			HubID:              "hub-ftf-1",
			SuppressDirectOTel: false,
			DrainInterval:      time.Hour,
			HeartbeatInterval:  time.Hour,
		})

		ctx := context.Background()
		if err := p.Start(ctx); err != nil {
			t.Fatalf("Start: %v", err)
		}
		p.analytics.drainer.Stop(ctx)
		if p.SuppressDirectOTel() {
			t.Fatal("expected initial SuppressDirectOTel=false")
		}

		deriver := p.usageDeriver.Load()
		if deriver == nil {
			t.Fatal("expected active usage deriver")
		}

		// Record a delta directly onto the deriver's OTel counters WITHOUT
		// triggering ForceFlush so it sits pending before the periodic reader
		// (60s) fires.
		deriver.record(ctx, usageIncrement{
			Model:  "claude-sonnet-4-6",
			Status: telemetrycontract.StatusSuccess,
			Calls:  1,
			Tokens: map[string]int64{telemetrycontract.TokenTypeInput: 42},
		})

		// Flip false -> true via Hub heartbeat revalidation before periodic
		// reader fires. Flush-then-flip must push the pending 1 call / 42 tokens
		// through handleMetrics under the OLD suppress=false decision.
		hubSuppress.Store(true)
		if err := p.analytics.drainer.hubSink.SendHeartbeat(ctx, ""); err != nil {
			t.Fatalf("SendHeartbeat: %v", err)
		}
		if !p.SuppressDirectOTel() {
			t.Fatal("expected SuppressDirectOTel=true after heartbeat flip")
		}

		// Now derive a second increment under suppress=true and flush it:
		// it must be stripped by handleMetrics.
		deriver.record(ctx, usageIncrement{
			Model:  "claude-sonnet-4-6",
			Status: telemetrycontract.StatusSuccess,
			Calls:  1,
			Tokens: map[string]int64{telemetrycontract.TokenTypeInput: 99},
		})
		if err := deriver.ForceFlush(ctx); err != nil {
			t.Fatalf("ForceFlush post-flip: %v", err)
		}

		stopCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
		defer cancel()
		if err := p.Stop(stopCtx); err != nil {
			t.Fatalf("Stop: %v", err)
		}

		backend.mu.Lock()
		defer backend.mu.Unlock()
		callPts, callSum := sumMetricValues(backend.metrics, telemetrycontract.MetricAPICalls)
		tokPts, tokSum := sumMetricValues(backend.metrics, telemetrycontract.MetricUsageTokens)
		if callPts != 1 || callSum != 1 {
			t.Fatalf("gen_ai.api.calls exported = (%d points, sum %d), want (1, 1)", callPts, callSum)
		}
		if tokPts != 1 || tokSum != 42 {
			t.Fatalf("scion.usage.tokens exported = (%d points, sum %d), want (1, 42)", tokPts, tokSum)
		}
	})

	t.Run("true to false strips pre-flip increment and exports post-flip directly", func(t *testing.T) {
		t.Setenv("SCION_AGENT_ID", "ag-ftf-2")
		t.Setenv("SCION_PROJECT_ID", "proj-ftf-2")
		t.Setenv("SCION_HARNESS", "claude")
		t.Setenv("SCION_USAGE_SOURCE", "native")

		addr, backend := startCaptureOTLPBackend(t)
		p := NewWithConfig(&Config{
			Enabled:      true,
			CloudEnabled: true,
			Endpoint:     addr,
			Protocol:     "grpc",
			Insecure:     true,
			GRPCPort:     0,
			HTTPPort:     0,
		})
		p.SetAnalyticsOutbox(t.TempDir(), -1, -1)
		var hubSuppress atomic.Bool
		hubSuppress.Store(true)
		p.SetHubUsageSink(HubUsageSinkConfig{
			Post: func(_ context.Context, req telemetrycontract.UsageIngestRequest) (*telemetrycontract.UsageIngestResponse, error) {
				return &telemetrycontract.UsageIngestResponse{
					Accepted:           len(req.Events),
					SuppressDirectOTel: hubSuppress.Load(),
				}, nil
			},
			RunID:              "run-ftf-2",
			HubID:              "hub-ftf-2",
			SuppressDirectOTel: true,
			DrainInterval:      time.Hour,
			HeartbeatInterval:  time.Hour,
		})

		ctx := context.Background()
		if err := p.Start(ctx); err != nil {
			t.Fatalf("Start: %v", err)
		}
		p.analytics.drainer.Stop(ctx)
		if !p.SuppressDirectOTel() {
			t.Fatal("expected initial SuppressDirectOTel=true")
		}

		deriver := p.usageDeriver.Load()
		if deriver == nil {
			t.Fatal("expected active usage deriver")
		}

		// Record a pending delta under suppress=true before periodic reader fires.
		deriver.record(ctx, usageIncrement{
			Model:  "claude-sonnet-4-6",
			Status: telemetrycontract.StatusSuccess,
			Calls:  1,
			Tokens: map[string]int64{telemetrycontract.TokenTypeInput: 77},
		})

		// Flip true -> false via Hub heartbeat revalidation. Flush-then-flip
		// must flush and strip the 77 tokens under the OLD suppress=true decision.
		hubSuppress.Store(false)
		if err := p.analytics.drainer.hubSink.SendHeartbeat(ctx, ""); err != nil {
			t.Fatalf("SendHeartbeat: %v", err)
		}
		if p.SuppressDirectOTel() {
			t.Fatal("expected SuppressDirectOTel=false after heartbeat flip")
		}

		// Derive a second increment under suppress=false and flush it:
		// ONLY this post-flip increment (1 call, 19 tokens) must be exported.
		deriver.record(ctx, usageIncrement{
			Model:  "claude-sonnet-4-6",
			Status: telemetrycontract.StatusSuccess,
			Calls:  1,
			Tokens: map[string]int64{telemetrycontract.TokenTypeInput: 19},
		})
		if err := deriver.ForceFlush(ctx); err != nil {
			t.Fatalf("ForceFlush post-flip: %v", err)
		}

		stopCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
		defer cancel()
		if err := p.Stop(stopCtx); err != nil {
			t.Fatalf("Stop: %v", err)
		}

		backend.mu.Lock()
		defer backend.mu.Unlock()
		callPts, callSum := sumMetricValues(backend.metrics, telemetrycontract.MetricAPICalls)
		tokPts, tokSum := sumMetricValues(backend.metrics, telemetrycontract.MetricUsageTokens)
		if callPts != 1 || callSum != 1 {
			t.Fatalf("gen_ai.api.calls exported = (%d points, sum %d), want (1, 1)", callPts, callSum)
		}
		if tokPts != 1 || tokSum != 19 {
			t.Fatalf("scion.usage.tokens exported = (%d points, sum %d), want (1, 19)", tokPts, tokSum)
		}
	})
}

// TestPipeline_FlushThenFlip_NoDeadlock proves that holding suppressMu.Lock()
// across UsageDeriver.ForceFlush (which round-trips through the loopback
// receiver into Pipeline.handleMetrics) cannot deadlock under concurrent
// log/metric derivation, including Copilot's metric-sourced rule where
// handleMetrics invokes ProcessResourceMetrics.
func TestPipeline_FlushThenFlip_NoDeadlock(t *testing.T) {
	for _, harness := range []string{"claude", "copilot"} {
		t.Run(harness, func(t *testing.T) {
			t.Setenv("SCION_AGENT_ID", "ag-dl-"+harness)
			t.Setenv("SCION_PROJECT_ID", "proj-dl-"+harness)
			t.Setenv("SCION_HARNESS", harness)
			t.Setenv("SCION_USAGE_SOURCE", "native")

			addr, _ := startCaptureOTLPBackend(t)
			p := NewWithConfig(&Config{
				Enabled:      true,
				CloudEnabled: true,
				Endpoint:     addr,
				Protocol:     "grpc",
				Insecure:     true,
				GRPCPort:     0,
				HTTPPort:     0,
			})
			p.SetAnalyticsOutbox(t.TempDir(), -1, -1)
			ctx := context.Background()
			if err := p.Start(ctx); err != nil {
				t.Fatalf("Start: %v", err)
			}
			defer func() {
				stopCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
				defer cancel()
				_ = p.Stop(stopCtx)
			}()

			done := make(chan struct{})
			go func() {
				defer close(done)
				var wg sync.WaitGroup
				wg.Add(2)
				// Goroutine 1: rapid suppression flips (each takes suppressMu.Lock
				// and calls UsageDeriver.ForceFlush over loopback -> handleMetrics).
				go func() {
					defer wg.Done()
					for i := 0; i < 20; i++ {
						p.setSuppressDirectOTel(i%2 == 0)
					}
				}()
				// Goroutine 2: concurrent log/metric intake triggering UsageDeriver.
				go func() {
					defer wg.Done()
					for i := 0; i < 20; i++ {
						if harness == "claude" {
							_ = p.handleLogs(ctx, []*logspb.ResourceLogs{{
								ScopeLogs: []*logspb.ScopeLogs{{
									Scope: &commonpb.InstrumentationScope{Name: claudeUsageScope},
									LogRecords: []*logspb.LogRecord{{
										TimeUnixNano: uint64(time.Now().UnixNano()) + uint64(i),
										Attributes: []*commonpb.KeyValue{
											metricStringLabel("event.name", "api_request"),
											metricStringLabel("model", "claude-sonnet-4-6"),
											{Key: "input_tokens", Value: &commonpb.AnyValue{Value: &commonpb.AnyValue_IntValue{IntValue: 10}}},
										},
									}},
								}},
							}})
						} else {
							now := uint64(time.Now().UnixNano()) + uint64(i)
							_ = p.handleMetrics(ctx, []*metricpb.ResourceMetrics{{
								Resource: &resourcepb.Resource{
									Attributes: []*commonpb.KeyValue{
										metricStringLabel("service.name", "github-copilot"),
									},
								},
								ScopeMetrics: []*metricpb.ScopeMetrics{{
									Scope: &commonpb.InstrumentationScope{Name: "github.copilot"},
									Metrics: []*metricpb.Metric{{
										Name: "github.copilot.api.calls",
										Data: &metricpb.Metric_Sum{
											Sum: &metricpb.Sum{
												AggregationTemporality: metricpb.AggregationTemporality_AGGREGATION_TEMPORALITY_DELTA,
												IsMonotonic:            true,
												DataPoints: []*metricpb.NumberDataPoint{{
													StartTimeUnixNano: now - 1000,
													TimeUnixNano:      now,
													Value:             &metricpb.NumberDataPoint_AsInt{AsInt: 1},
													Attributes:        []*commonpb.KeyValue{metricStringLabel("model", "gpt-4.1")},
												}},
											},
										},
									}},
								}},
							}})
						}
					}
				}()
				wg.Wait()
			}()

			select {
			case <-done:
			case <-time.After(5 * time.Second):
				t.Fatalf("deadlock detected during concurrent %s derivation and flush-then-flip suppression switches", harness)
			}
		})
	}
}

func TestHealthEvent_HubAnalyticsJSONRoundTrip(t *testing.T) {
	ev := &telemetrycontract.HealthEvent{
		Envelope:                telemetrycontract.NewEnvelope(telemetrycontract.EventTypeHealth, "h1-0123456789abcdef0123456789abcdef", "sciontool/agent/a", time.Now().UTC(), time.Now().UTC()),
		PipelineRunID:           "run-json",
		HealthSeq:               1,
		Trigger:                 telemetrycontract.HealthTriggerStart,
		Harness:                 "claude",
		UsageSourceOrigin:       telemetrycontract.UsageSourceOriginUnset,
		UsageCollection:         telemetrycontract.UsageCollectionDisabled,
		UsageDisabledReason:     telemetrycontract.UsageDisabledSourceUnset,
		UsageCapabilities:       []string{},
		UsageRulesVersion:       "1",
		AnalyticsState:          telemetrycontract.AnalyticsStateDisabled,
		AnalyticsDisabledReason: telemetrycontract.AnalyticsDisabledNoGCPExporter,
		DeliveryState:           "disabled",
		HubAnalytics: &telemetrycontract.HealthHubAnalytics{
			State:       telemetrycontract.HubAnalyticsStateDegraded,
			StatsFailed: true,
		},
	}
	ev.HubID, ev.AgentID = "hub-1", "a"
	b, err := telemetrycontract.Marshal(ev)
	if err != nil {
		t.Fatalf("Marshal: %v", err)
	}
	var raw map[string]any
	if err := json.Unmarshal(b, &raw); err != nil {
		t.Fatalf("json.Unmarshal: %v", err)
	}
	ha, ok := raw["hub_analytics"].(map[string]any)
	if !ok {
		t.Fatalf("expected nested hub_analytics object in JSON, got %s", b)
	}
	if ha["state"] != "degraded" || ha["stats_failed"] != true {
		t.Fatalf("unexpected hub_analytics payload: %v", ha)
	}
}

// O1: Deterministic test pinning UsageDeriver's withSuppressGuard read lock.
// Blocks inside recordAnalytics (via UsageAnalytics's onRecord hook), starts
// setSuppressDirectOTel(true), and asserts the flip cannot complete until the
// guarded recordAnalytics+record section returns. Removing withSuppressGuard
// allows setSuppressDirectOTel(true) to finish immediately while recordAnalytics
// is still blocked, failing the test.
func TestPipeline_SuppressGuardSerializesRecordAndFlip(t *testing.T) {
	t.Setenv("SCION_AGENT_ID", "ag-guard-1")
	t.Setenv("SCION_PROJECT_ID", "proj-guard-1")
	t.Setenv("SCION_HARNESS", "claude")
	t.Setenv("SCION_USAGE_SOURCE", "native")

	addr, backend := startCaptureOTLPBackend(t)
	p := NewWithConfig(&Config{
		Enabled:      true,
		CloudEnabled: true,
		Endpoint:     addr,
		Protocol:     "grpc",
		Insecure:     true,
		GRPCPort:     0,
		HTTPPort:     0,
	})
	p.SetAnalyticsOutbox(t.TempDir(), -1, -1)
	p.SetHubUsageSink(HubUsageSinkConfig{
		Post: func(_ context.Context, req telemetrycontract.UsageIngestRequest) (*telemetrycontract.UsageIngestResponse, error) {
			return &telemetrycontract.UsageIngestResponse{Accepted: len(req.Events)}, nil
		},
		RunID:              "run-guard-1",
		HubID:              "hub-guard-1",
		SuppressDirectOTel: false,
		DrainInterval:      time.Hour,
		HeartbeatInterval:  time.Hour,
	})

	ctx := context.Background()
	if err := p.Start(ctx); err != nil {
		t.Fatalf("Start: %v", err)
	}
	p.analytics.drainer.Stop(ctx)

	enteredRecord := make(chan struct{})
	releaseRecord := make(chan struct{})
	var enteredOnce sync.Once
	p.analytics.native.setRunAndActivity("run-guard-1", func(time.Time) {
		enteredOnce.Do(func() {
			close(enteredRecord)
			<-releaseRecord
		})
	})

	logDone := make(chan error, 1)
	go func() {
		logDone <- p.handleLogs(ctx, []*logspb.ResourceLogs{{
			ScopeLogs: []*logspb.ScopeLogs{{
				Scope: &commonpb.InstrumentationScope{Name: claudeUsageScope},
				LogRecords: []*logspb.LogRecord{{
					TimeUnixNano: uint64(time.Now().UnixNano()),
					Attributes: []*commonpb.KeyValue{
						metricStringLabel("event.name", "api_request"),
						metricStringLabel("model", "claude-sonnet-4-6"),
						{Key: "input_tokens", Value: &commonpb.AnyValue{Value: &commonpb.AnyValue_IntValue{IntValue: 33}}},
					},
				}},
			}},
		}})
	}()

	select {
	case <-enteredRecord:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for handleLogs to enter recordAnalytics")
	}

	flipDone := make(chan struct{})
	go func() {
		p.setSuppressDirectOTel(true)
		close(flipDone)
	}()

	// While recordAnalytics+record holds suppressMu.RLock(), setSuppressDirectOTel
	// must wait and cannot complete.
	select {
	case <-flipDone:
		close(releaseRecord)
		t.Fatal("setSuppressDirectOTel completed while recordAnalytics+record was still in flight; suppressGuard is not serializing them")
	case <-time.After(50 * time.Millisecond):
	}

	close(releaseRecord)

	select {
	case err := <-logDone:
		if err != nil {
			t.Fatalf("handleLogs: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("handleLogs timed out after releasing recordAnalytics")
	}
	select {
	case <-flipDone:
	case <-time.After(5 * time.Second):
		t.Fatal("setSuppressDirectOTel timed out after releasing recordAnalytics")
	}

	if !p.SuppressDirectOTel() {
		t.Fatal("expected SuppressDirectOTel=true after flip completed")
	}

	stopCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	if err := p.Stop(stopCtx); err != nil {
		t.Fatalf("Stop: %v", err)
	}

	// The in-flight increment derived under suppress=false must have been
	// exported directly (not stripped by the concurrent flip to true).
	backend.mu.Lock()
	defer backend.mu.Unlock()
	callPts, callSum := sumMetricValues(backend.metrics, telemetrycontract.MetricAPICalls)
	tokPts, tokSum := sumMetricValues(backend.metrics, telemetrycontract.MetricUsageTokens)
	if callPts != 1 || callSum != 1 {
		t.Fatalf("gen_ai.api.calls exported = (%d points, sum %d), want (1, 1)", callPts, callSum)
	}
	if tokPts != 1 || tokSum != 33 {
		t.Fatalf("scion.usage.tokens exported = (%d points, sum %d), want (1, 33)", tokPts, tokSum)
	}
}

// O2: When ForceFlush fails or times out before a suppression switch,
// setSuppressDirectOTel still performs the best-effort flip, logs at Warn, and
// increments UsageDiagnostics.SuppressFlushFailed.
func TestPipeline_FlushThenFlip_FailedFlushWarnsAndCountsInUsageDiagnostics(t *testing.T) {
	t.Setenv("SCION_AGENT_ID", "ag-flushfail-1")
	t.Setenv("SCION_PROJECT_ID", "proj-flushfail-1")
	t.Setenv("SCION_HARNESS", "claude")
	t.Setenv("SCION_USAGE_SOURCE", "native")

	origTimeout := usageDeriverFlushTimeout
	usageDeriverFlushTimeout = 150 * time.Millisecond
	t.Cleanup(func() { usageDeriverFlushTimeout = origTimeout })

	logFile := filepath.Join(t.TempDir(), "agent.log")
	log.SetLogPath(logFile)
	t.Cleanup(func() { log.SetLogPath("/tmp/agent.log") })

	p := NewWithConfig(&Config{
		Enabled:      true,
		CloudEnabled: false,
		GRPCPort:     0,
		HTTPPort:     0,
	})
	p.SetAnalyticsOutbox(t.TempDir(), -1, -1)
	ctx := context.Background()
	if err := p.Start(ctx); err != nil {
		t.Fatalf("Start: %v", err)
	}
	defer func() {
		stopCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
		defer cancel()
		_ = p.Stop(stopCtx)
	}()

	// Stop the loopback receiver so the deriver's pre-flip ForceFlush fails.
	if err := p.receiver.Stop(ctx); err != nil {
		t.Fatalf("receiver.Stop: %v", err)
	}

	deriver := p.usageDeriver.Load()
	if deriver == nil {
		t.Fatal("expected active usage deriver")
	}
	deriver.record(ctx, usageIncrement{
		Model:  "claude-sonnet-4-6",
		Status: telemetrycontract.StatusSuccess,
		Calls:  1,
		Tokens: map[string]int64{telemetrycontract.TokenTypeInput: 10},
	})

	p.setSuppressDirectOTel(true)

	if !p.SuppressDirectOTel() {
		t.Fatal("expected best-effort flip to still set SuppressDirectOTel=true when ForceFlush fails")
	}
	if got := p.UsageDiagnostics().SuppressFlushFailed; got != 1 {
		t.Fatalf("UsageDiagnostics().SuppressFlushFailed = %d, want 1", got)
	}
	logBytes, err := os.ReadFile(logFile)
	if err != nil {
		t.Fatalf("read log file: %v", err)
	}
	if !strings.Contains(string(logBytes), "[WARN] Usage deriver flush before suppression switch failed") {
		t.Fatalf("expected WARN log for failed pre-flip flush, got:\n%s", string(logBytes))
	}
}
