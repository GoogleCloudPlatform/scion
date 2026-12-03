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

//go:build !no_sqlite

package analyticsexport

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/otel/attribute"
	sdkmetric "go.opentelemetry.io/otel/sdk/metric"
	"go.opentelemetry.io/otel/sdk/metric/metricdata"

	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/GoogleCloudPlatform/scion/pkg/store/entadapter"
	"github.com/GoogleCloudPlatform/scion/pkg/store/enttest"
	"github.com/GoogleCloudPlatform/scion/pkg/telemetrycontract"
	"github.com/GoogleCloudPlatform/scion/pkg/telemetryemit"
)

type fakeCloudLoggingSink struct {
	mu       sync.Mutex
	payloads [][]byte
	eventIDs []string
	emitFn   func(ctx context.Context, eventID string, payload []byte) error
}

func (s *fakeCloudLoggingSink) Emit(ctx context.Context, payload []byte) error {
	var head struct {
		EventID string `json:"event_id"`
	}
	_ = json.Unmarshal(payload, &head)

	s.mu.Lock()
	fn := s.emitFn
	s.mu.Unlock()

	if fn != nil {
		if err := fn(ctx, head.EventID, payload); err != nil {
			return err
		}
	}

	s.mu.Lock()
	s.payloads = append(s.payloads, append([]byte(nil), payload...))
	s.eventIDs = append(s.eventIDs, head.EventID)
	s.mu.Unlock()
	return nil
}

func (s *fakeCloudLoggingSink) snapshotIDs() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]string(nil), s.eventIDs...)
}

func (s *fakeCloudLoggingSink) snapshotPayloads() [][]byte {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([][]byte, len(s.payloads))
	for i, p := range s.payloads {
		out[i] = append([]byte(nil), p...)
	}
	return out
}

func newTestForwarderStore(t *testing.T) (*entadapter.CompositeStore, string, string, string) {
	t.Helper()
	ctx := context.Background()
	client := enttest.NewClient(t)
	cs := entadapter.NewCompositeStore(client)
	t.Cleanup(func() { _ = cs.Close() })

	proj := &store.Project{
		ID:   uuid.NewString(),
		Name: "clfwd-" + uuid.NewString()[:8],
		Slug: "clfwd-" + uuid.NewString()[:8],
	}
	require.NoError(t, cs.CreateProject(ctx, proj))
	agentID := uuid.NewString()
	runID := "run-" + uuid.NewString()
	billingUser := "user-pii-should-not-leak"
	_, err := cs.EnsureRunAttribution(ctx, &store.RunAttribution{
		RunID:         runID,
		HubID:         "hub-clfwd-1",
		ProjectID:     proj.ID,
		AgentID:       agentID,
		BillingUserID: &billingUser,
		BrokerID:      "broker-1",
		Harness:       "claude",
	})
	require.NoError(t, err)
	return cs, proj.ID, agentID, runID
}

func seedForwarderUsageEvent(
	t *testing.T,
	cs *entadapter.CompositeStore,
	projectID, agentID, runID, eventID string,
	eventTS, receivedAt time.Time,
	seq int64,
	mutate func(*store.UsageEvent),
) {
	t.Helper()
	in := int64(120)
	out := int64(45)
	reqID := "rid1:" + eventID
	sessHash := "deadbeef"
	billingUser := "user-pii-should-not-leak"
	costMicros := int64(500)
	costCurrency := "USD"
	costSource := "harness"
	ev := &store.UsageEvent{
		HubID:                "hub-clfwd-1",
		EventID:              eventID,
		RunID:                runID,
		ProjectID:            projectID,
		AgentID:              agentID,
		BillingUserID:        &billingUser,
		BrokerID:             "broker-1",
		Harness:              "claude",
		Model:                "claude-sonnet-4-6",
		ModelSource:          telemetrycontract.ModelSourceEvent,
		UsageSource:          store.UsageSourceNative,
		SourceKind:           "claude.api_request",
		SourceIdentity:       telemetrycontract.SourceIdentityRequestID,
		NativeRequestID:      &reqID,
		SessionIDHash:        &sessHash,
		Status:               telemetrycontract.StatusSuccess,
		Calls:                1,
		Input:                &in,
		Output:               &out,
		TokenStatus:          telemetrycontract.TokenStatusReported,
		ReportedCostMicros:   &costMicros,
		ReportedCostCurrency: &costCurrency,
		ReportedCostSource:   &costSource,
		EventTS:              eventTS,
		ReceivedAt:           receivedAt,
		ProducerEpoch:        "ep-1",
		ProducerSeq:          seq,
	}
	if mutate != nil {
		mutate(ev)
	}
	res, err := cs.IngestUsageBatch(context.Background(), &store.UsageIngestBatchInput{
		Events: []*store.UsageEvent{ev},
	})
	require.NoError(t, err)
	require.Equal(t, 1, res.Accepted)
}

// primeForwarderCursor persists a cursor an hour in the past, standing in for a
// forwarder that has been enabled for a while. Without a cursor the first tick
// starts forward-only (see TestCloudLoggingUsageForwarder_FirstEnableIsForwardOnly).
func primeForwarderCursor(t *testing.T, cs *entadapter.CompositeStore, age time.Duration) {
	t.Helper()
	err := cs.SaveUsageCloudLoggingForwarderState(context.Background(), &store.UsageCloudLoggingForwarderState{
		Cursor: &store.UsageExportCursor{ReceivedAt: time.Now().UTC().Add(-age)},
	})
	require.NoError(t, err)
}

func TestCloudLoggingUsageForwarder_OrderingLagPayloadAndRestartResume(t *testing.T) {
	ctx := context.Background()
	cs, projectID, agentID, runID := newTestForwarderStore(t)
	primeForwarderCursor(t, cs, time.Hour)

	now := time.Now().UTC().Truncate(time.Second)
	t1 := now.Add(-10 * time.Minute)
	t2 := now.Add(-8 * time.Minute) // equal received_at tie
	t3 := now.Add(-1 * time.Minute) // inside 2m lag window

	// Insert intentionally out of event_id order.
	seedForwarderUsageEvent(t, cs, projectID, agentID, runID, "evt-1", t1.Add(-time.Second), t1, 1, nil)
	seedForwarderUsageEvent(t, cs, projectID, agentID, runID, "evt-2c", t2.Add(-time.Second), t2, 2, nil)
	seedForwarderUsageEvent(t, cs, projectID, agentID, runID, "evt-2a", t2.Add(-time.Second), t2, 3, nil)
	seedForwarderUsageEvent(t, cs, projectID, agentID, runID, "evt-2b", t2.Add(-time.Second), t2, 4, nil)
	seedForwarderUsageEvent(t, cs, projectID, agentID, runID, "evt-3-lagged", t3.Add(-time.Second), t3, 5, nil)

	sink := &fakeCloudLoggingSink{}
	reader := sdkmetric.NewManualReader()
	mp := sdkmetric.NewMeterProvider(sdkmetric.WithReader(reader))
	metrics, err := NewCloudLoggingForwarderMetrics(mp.Meter("test"))
	require.NoError(t, err)

	clockNow := now
	fwd1, err := NewCloudLoggingUsageForwarder("hub-clfwd-1", cs, sink,
		WithForwarderClock(func(context.Context) (time.Time, error) { return clockNow, nil }),
		WithForwarderMetrics(metrics),
		WithForwarderProducerBuild("v1.0.0-test"),
	)
	require.NoError(t, err)

	// Cursor is the primed one before any tick.
	cur0, err := fwd1.UsageExportCursor(ctx)
	require.NoError(t, err)
	require.NotNil(t, cur0)

	// First tick: batch size 2, max 1 batch -> forwards evt-1, evt-2a only.
	cfg := CloudLoggingForwarderConfig{
		BatchSize:         2,
		MaxBatchesPerTick: 1,
		LagWindow:         2 * time.Minute,
		MaxBacklogAge:     72 * time.Hour,
		MaxBacklogRows:    100_000,
		EmitConcurrency:   1,
	}
	rep1 := fwd1.RunTick(ctx, cfg)
	require.NoError(t, rep1.Err)
	assert.Equal(t, int64(2), rep1.Forwarded)
	assert.Equal(t, []string{"evt-1", "evt-2a"}, sink.snapshotIDs())

	// Simulate Hub restart: create a brand-new forwarder over the same store.
	fwd2, err := NewCloudLoggingUsageForwarder("hub-clfwd-1", cs, sink,
		WithForwarderClock(func(context.Context) (time.Time, error) { return clockNow, nil }),
		WithForwarderMetrics(metrics),
		WithForwarderProducerBuild("v1.0.0-test"),
	)
	require.NoError(t, err)

	// Second tick: resumes after evt-2a -> forwards evt-2b, evt-2c; excludes evt-3-lagged.
	rep2 := fwd2.RunTick(ctx, cfg)
	require.NoError(t, rep2.Err)
	assert.Equal(t, int64(2), rep2.Forwarded)
	assert.Equal(t, []string{"evt-1", "evt-2a", "evt-2b", "evt-2c"}, sink.snapshotIDs())
	assert.GreaterOrEqual(t, rep2.Lag, 50*time.Second, "lag should reflect evt-3-lagged")

	// Advance clock past lag window -> evt-3-lagged becomes eligible.
	clockNow = now.Add(2 * time.Minute)
	rep3 := fwd2.RunTick(ctx, cfg)
	require.NoError(t, rep3.Err)
	assert.Equal(t, int64(1), rep3.Forwarded)
	assert.Equal(t, int64(0), rep3.Trimmed)
	assert.Equal(t, time.Duration(0), rep3.Lag)
	assert.Equal(t, []string{"evt-1", "evt-2a", "evt-2b", "evt-2c", "evt-3-lagged"}, sink.snapshotIDs())

	// Validate every emitted payload against telemetrycontract.UsageEvent.
	payloads := sink.snapshotPayloads()
	require.Len(t, payloads, 5)
	for i, raw := range payloads {
		assert.LessOrEqual(t, len(raw), telemetryemit.MaxCloudLoggingEntryBytes)
		assert.NotContains(t, string(raw), "user-pii-should-not-leak", "billing_user_id must not leak into agent.usage payload")
		assert.NotContains(t, string(raw), `"session_id"`, "session_id must be omitted")
		var decoded telemetrycontract.UsageEvent
		require.NoError(t, telemetrycontract.Unmarshal(raw, &decoded), "payload %d must satisfy telemetrycontract.UsageEvent", i)
		assert.Equal(t, telemetrycontract.EventTypeUsage, decoded.EventType)
		assert.Equal(t, "hub-clfwd-1", decoded.HubID)
		assert.Equal(t, "v1.0.0-test", decoded.ProducerBuild)
		assert.Equal(t, runID, decoded.RunID)
		assert.Equal(t, "claude", decoded.Harness)
	}

	// Verify OTel forwarded_total == 5 and lag_seconds == 0.
	var rm metricdata.ResourceMetrics
	require.NoError(t, reader.Collect(ctx, &rm))
	assert.Equal(t, int64(5), sumCounterValue(rm, MetricCloudLoggingForwardedTotal, nil))
}

func TestCloudLoggingUsageForwarder_TransientAndBlockedFailuresRetryWithoutLoss(t *testing.T) {
	ctx := context.Background()
	cs, projectID, agentID, runID := newTestForwarderStore(t)
	primeForwarderCursor(t, cs, time.Hour)

	now := time.Now().UTC().Truncate(time.Second)
	for i, id := range []string{"evt-a", "evt-b", "evt-c", "evt-d"} {
		ts := now.Add(-time.Duration(10-i) * time.Minute)
		seedForwarderUsageEvent(t, cs, projectID, agentID, runID, id, ts.Add(-time.Second), ts, int64(i+1), nil)
	}

	var failMode string
	var sinkCalls int
	sink := &fakeCloudLoggingSink{
		emitFn: func(_ context.Context, eventID string, _ []byte) error {
			sinkCalls++
			if failMode == "transient_first" && eventID == "evt-a" {
				return telemetryemit.Transient("unavailable", errors.New("backend unavailable"))
			}
			if failMode == "transient_c" && eventID == "evt-c" {
				return telemetryemit.Transient("unavailable", errors.New("backend unavailable"))
			}
			if failMode == "blocked_c" && eventID == "evt-c" {
				return telemetryemit.Blocked(telemetryemit.ReasonPermission, errors.New("permission denied"))
			}
			if failMode == "circuit_open_c" && eventID == "evt-c" {
				return telemetryemit.Transient(telemetryemit.ReasonCircuitOpen, errors.New("circuit open"))
			}
			return nil
		},
	}

	reader := sdkmetric.NewManualReader()
	mp := sdkmetric.NewMeterProvider(sdkmetric.WithReader(reader))
	metrics, err := NewCloudLoggingForwarderMetrics(mp.Meter("test"))
	require.NoError(t, err)

	fwd, err := NewCloudLoggingUsageForwarder("hub-clfwd-1", cs, sink,
		WithForwarderClock(func(context.Context) (time.Time, error) { return now, nil }),
		WithForwarderMetrics(metrics),
	)
	require.NoError(t, err)

	cfg := CloudLoggingForwarderConfig{
		BatchSize:         10,
		MaxBatchesPerTick: 2,
		LagWindow:         2 * time.Minute,
		MaxBacklogAge:     72 * time.Hour,
		MaxBacklogRows:    100_000,
		EmitConcurrency:   1,
	}

	// 1. Transient failure on very first event -> cursor MUST remain at the primed start (no advance before emit!).
	failMode = "transient_first"
	rep0 := fwd.RunTick(ctx, cfg)
	require.Error(t, rep0.Err)
	assert.Equal(t, int64(0), rep0.Forwarded)
	cur0, err := fwd.UsageExportCursor(ctx)
	require.NoError(t, err)
	require.NotNil(t, cur0)
	assert.Equal(t, "", cur0.EventID, "cursor must not advance past the primed start when first emit fails transiently")

	// 2. Succeed on evt-a and evt-b, fail transiently on evt-c -> cursor advances to evt-b ONLY.
	failMode = "transient_c"
	rep1 := fwd.RunTick(ctx, cfg)
	require.Error(t, rep1.Err)
	assert.Equal(t, int64(2), rep1.Forwarded)
	assert.Equal(t, []string{"evt-a", "evt-b"}, sink.snapshotIDs())

	cur1, err := fwd.UsageExportCursor(ctx)
	require.NoError(t, err)
	require.NotNil(t, cur1)
	assert.Equal(t, "evt-b", cur1.EventID, "cursor must stop at last successfully emitted event")

	// 3. Blocked error on evt-c -> stops immediately (1 sink call, not retried), cursor stays at evt-b.
	sinkCalls = 0
	failMode = "blocked_c"
	rep2 := fwd.RunTick(ctx, cfg)
	require.Error(t, rep2.Err)
	assert.Equal(t, 1, sinkCalls, "blocked sink must stop tick immediately")
	cur2, err := fwd.UsageExportCursor(ctx)
	require.NoError(t, err)
	require.NotNil(t, cur2)
	assert.Equal(t, "evt-b", cur2.EventID)

	// 3b. Circuit-open error on evt-c -> also stops immediately without in-tick retry, cursor stays at evt-b.
	sinkCalls = 0
	failMode = "circuit_open_c"
	rep2b := fwd.RunTick(ctx, cfg)
	require.Error(t, rep2b.Err)
	assert.Equal(t, 1, sinkCalls, "circuit_open must stop tick immediately without in-tick retry")
	cur2b, err := fwd.UsageExportCursor(ctx)
	require.NoError(t, err)
	require.NotNil(t, cur2b)
	assert.Equal(t, "evt-b", cur2b.EventID)

	// 4. Sink recovers -> evt-c and evt-d are delivered without loss.
	failMode = ""
	rep3 := fwd.RunTick(ctx, cfg)
	require.NoError(t, rep3.Err)
	assert.Equal(t, int64(2), rep3.Forwarded)
	assert.Equal(t, []string{"evt-a", "evt-b", "evt-c", "evt-d"}, sink.snapshotIDs())

	cur3, err := fwd.UsageExportCursor(ctx)
	require.NoError(t, err)
	require.NotNil(t, cur3)
	assert.Equal(t, "evt-d", cur3.EventID)

	var rm metricdata.ResourceMetrics
	require.NoError(t, reader.Collect(ctx, &rm))
	assert.Equal(t, int64(2), sumCounterValue(rm, MetricCloudLoggingFailuresTotal, map[string]string{"class": "transient", "reason": "unavailable"}))
	assert.Equal(t, int64(1), sumCounterValue(rm, MetricCloudLoggingFailuresTotal, map[string]string{"class": "transient", "reason": telemetryemit.ReasonCircuitOpen}))
	assert.Equal(t, int64(1), sumCounterValue(rm, MetricCloudLoggingFailuresTotal, map[string]string{"class": "blocked", "reason": "permission"}))
}

func TestCloudLoggingUsageForwarder_PermanentFailureAndSizeCap(t *testing.T) {
	ctx := context.Background()
	cs, projectID, agentID, runID := newTestForwarderStore(t)
	primeForwarderCursor(t, cs, time.Hour)

	now := time.Now().UTC().Truncate(time.Second)
	seedForwarderUsageEvent(t, cs, projectID, agentID, runID, "evt-ok-1", now.Add(-10*time.Minute), now.Add(-10*time.Minute), 1, nil)
	seedForwarderUsageEvent(t, cs, projectID, agentID, runID, "evt-perm-reject", now.Add(-9*time.Minute), now.Add(-9*time.Minute), 2, nil)
	// Oversized event: malformed_fields pushing payload past 250 KiB.
	hugeField := strings.Repeat("x", telemetryemit.MaxCloudLoggingEntryBytes)
	seedForwarderUsageEvent(t, cs, projectID, agentID, runID, "evt-too-large", now.Add(-8*time.Minute), now.Add(-8*time.Minute), 3, func(ev *store.UsageEvent) {
		ev.TokenStatus = telemetrycontract.TokenStatusMalformed
		ev.MalformedFields = []string{hugeField}
	})
	seedForwarderUsageEvent(t, cs, projectID, agentID, runID, "evt-ok-2", now.Add(-7*time.Minute), now.Add(-7*time.Minute), 4, nil)

	sink := &fakeCloudLoggingSink{
		emitFn: func(_ context.Context, eventID string, _ []byte) error {
			if eventID == "evt-perm-reject" {
				return telemetryemit.Permanent(telemetryemit.ReasonInvalidArgument, errors.New("bad argument"))
			}
			if eventID == "evt-too-large" {
				t.Errorf("oversized event should be rejected before calling sink")
			}
			return nil
		},
	}

	reader := sdkmetric.NewManualReader()
	mp := sdkmetric.NewMeterProvider(sdkmetric.WithReader(reader))
	metrics, err := NewCloudLoggingForwarderMetrics(mp.Meter("test"))
	require.NoError(t, err)

	fwd, err := NewCloudLoggingUsageForwarder("hub-clfwd-1", cs, sink,
		WithForwarderClock(func(context.Context) (time.Time, error) { return now, nil }),
		WithForwarderMetrics(metrics),
	)
	require.NoError(t, err)

	rep := fwd.RunTick(ctx, DefaultCloudLoggingForwarderConfig())
	require.NoError(t, rep.Err)
	assert.Equal(t, int64(2), rep.Forwarded)
	assert.Equal(t, int64(2), rep.PermanentFailures)
	assert.Equal(t, int64(2), rep.Trimmed)
	// DefaultCloudLoggingForwarderConfig emits concurrently within a batch;
	// cursor ordering is checked below.
	assert.ElementsMatch(t, []string{"evt-ok-1", "evt-ok-2"}, sink.snapshotIDs())

	cur, err := fwd.UsageExportCursor(ctx)
	require.NoError(t, err)
	require.NotNil(t, cur)
	assert.Equal(t, "evt-ok-2", cur.EventID)

	var rm metricdata.ResourceMetrics
	require.NoError(t, reader.Collect(ctx, &rm))
	assert.Equal(t, int64(1), sumCounterValue(rm, MetricCloudLoggingTrimmedTotal, map[string]string{"reason": CLTrimReasonPermanentFailure}))
	assert.Equal(t, int64(1), sumCounterValue(rm, MetricCloudLoggingTrimmedTotal, map[string]string{"reason": CLTrimReasonTooLarge}))
}

func TestCloudLoggingUsageForwarder_BacklogBoundAndTrimVisibility(t *testing.T) {
	ctx := context.Background()
	cs, projectID, agentID, runID := newTestForwarderStore(t)
	primeForwarderCursor(t, cs, 4*time.Hour)

	now := time.Now().UTC().Truncate(time.Second)
	// 2 events older than 1h (age bound), 4 events within 1h (exceeding row bound of 2).
	seedForwarderUsageEvent(t, cs, projectID, agentID, runID, "evt-old-1", now.Add(-3*time.Hour), now.Add(-3*time.Hour), 1, nil)
	seedForwarderUsageEvent(t, cs, projectID, agentID, runID, "evt-old-2", now.Add(-2*time.Hour), now.Add(-2*time.Hour), 2, nil)
	seedForwarderUsageEvent(t, cs, projectID, agentID, runID, "evt-rec-1", now.Add(-30*time.Minute), now.Add(-30*time.Minute), 3, nil)
	seedForwarderUsageEvent(t, cs, projectID, agentID, runID, "evt-rec-2", now.Add(-20*time.Minute), now.Add(-20*time.Minute), 4, nil)
	seedForwarderUsageEvent(t, cs, projectID, agentID, runID, "evt-rec-3", now.Add(-10*time.Minute), now.Add(-10*time.Minute), 5, nil)
	seedForwarderUsageEvent(t, cs, projectID, agentID, runID, "evt-rec-4", now.Add(-5*time.Minute), now.Add(-5*time.Minute), 6, nil)

	sinkDown := true
	sink := &fakeCloudLoggingSink{
		emitFn: func(_ context.Context, _ string, _ []byte) error {
			if sinkDown {
				return telemetryemit.Transient("unavailable", errors.New("cloud logging outage"))
			}
			return nil
		},
	}

	reader := sdkmetric.NewManualReader()
	mp := sdkmetric.NewMeterProvider(sdkmetric.WithReader(reader))
	metrics, err := NewCloudLoggingForwarderMetrics(mp.Meter("test"))
	require.NoError(t, err)

	fwd, err := NewCloudLoggingUsageForwarder("hub-clfwd-1", cs, sink,
		WithForwarderClock(func(context.Context) (time.Time, error) { return now, nil }),
		WithForwarderMetrics(metrics),
	)
	require.NoError(t, err)

	cfg := CloudLoggingForwarderConfig{
		BatchSize:         10,
		MaxBatchesPerTick: 2,
		LagWindow:         2 * time.Minute,
		MaxBacklogAge:     1 * time.Hour,
		MaxBacklogRows:    2,
		EmitConcurrency:   1,
	}

	// While sink is down, age trim skips evt-old-1..2 (2 rows) and row trim skips evt-rec-1..2 (2 rows),
	// advancing cursor to evt-rec-2 so backlog is bounded to evt-rec-3..4.
	repDown := fwd.RunTick(ctx, cfg)
	require.Error(t, repDown.Err)
	assert.Equal(t, int64(0), repDown.Forwarded)
	assert.Equal(t, int64(4), repDown.Trimmed)

	cur, err := fwd.UsageExportCursor(ctx)
	require.NoError(t, err)
	require.NotNil(t, cur)
	assert.Equal(t, "evt-rec-2", cur.EventID)

	// Sink recovers -> only the bounded remaining 2 events (evt-rec-3, evt-rec-4) are forwarded.
	sinkDown = false
	repRecover := fwd.RunTick(ctx, cfg)
	require.NoError(t, repRecover.Err)
	assert.Equal(t, int64(2), repRecover.Forwarded)
	assert.Equal(t, int64(0), repRecover.Trimmed)
	assert.Equal(t, []string{"evt-rec-3", "evt-rec-4"}, sink.snapshotIDs())

	var rm metricdata.ResourceMetrics
	require.NoError(t, reader.Collect(ctx, &rm))
	assert.Equal(t, int64(2), sumCounterValue(rm, MetricCloudLoggingTrimmedTotal, map[string]string{"reason": CLTrimReasonAge}))
	assert.Equal(t, int64(2), sumCounterValue(rm, MetricCloudLoggingTrimmedTotal, map[string]string{"reason": CLTrimReasonMaxRows}))
}

func sumCounterValue(rm metricdata.ResourceMetrics, name string, wantAttrs map[string]string) int64 {
	var total int64
	for _, sm := range rm.ScopeMetrics {
		for _, m := range sm.Metrics {
			if m.Name != name {
				continue
			}
			sum, ok := m.Data.(metricdata.Sum[int64])
			if !ok {
				continue
			}
			for _, dp := range sum.DataPoints {
				matched := true
				for k, v := range wantAttrs {
					got, ok := dp.Attributes.Value(attributeKey(k))
					if !ok || got.AsString() != v {
						matched = false
						break
					}
				}
				if matched {
					total += dp.Value
				}
			}
		}
	}
	return total
}

func attributeKey(k string) attribute.Key { return attribute.Key(k) }

func TestCloudLoggingUsageForwarder_ForwardsStoredProvenanceAndMarksLegacyRows(t *testing.T) {
	ctx := context.Background()
	cs, projectID, agentID, runID := newTestForwarderStore(t)
	primeForwarderCursor(t, cs, time.Hour)

	now := time.Now().UTC().Truncate(time.Second)
	rcv := now.Add(-10 * time.Minute)
	str := func(s string) *string { return &s }
	boolp := func(b bool) *bool { return &b }
	i64 := func(v int64) *int64 { return &v }

	// Codex-style: input derived from an inclusive count, with producer source_schema_version.
	seedForwarderUsageEvent(t, cs, projectID, agentID, runID, "evt-a-derived", rcv, rcv, 1, func(ev *store.UsageEvent) {
		ev.InputDerivation = str(telemetrycontract.InputDerivationDerived)
		ev.IdentityAmbiguous = boolp(false)
		ev.SourceOccurrence = i64(1)
		ev.SourceEventID = str("rid1:evt-a-derived")
		ev.SourceSchemaVersion = str("codex-2")
	})
	// Composite identity, second occurrence, ambiguous; stored provenance without
	// persisted source_schema_version (transitional row) falls back to "1".
	seedForwarderUsageEvent(t, cs, projectID, agentID, runID, "evt-b-composite", rcv, rcv, 2, func(ev *store.UsageEvent) {
		ev.SourceIdentity = telemetrycontract.SourceIdentityComposite
		ev.NativeRequestID = nil
		ev.InputDerivation = str(telemetrycontract.InputDerivationReported)
		ev.IdentityAmbiguous = boolp(true)
		ev.SourceOccurrence = i64(2)
		ev.SourceEventID = str("cmp1:abc")
	})
	// Pre-migration row: NULL provenance, composite identity.
	seedForwarderUsageEvent(t, cs, projectID, agentID, runID, "evt-c-legacy", rcv, rcv, 3, func(ev *store.UsageEvent) {
		ev.SourceIdentity = telemetrycontract.SourceIdentityComposite
		ev.NativeRequestID = nil
	})
	// Pre-migration row: NULL provenance, request_id identity.
	seedForwarderUsageEvent(t, cs, projectID, agentID, runID, "evt-d-legacy-req", rcv, rcv, 4, nil)

	sink := &fakeCloudLoggingSink{}
	fwd, err := NewCloudLoggingUsageForwarder("hub-clfwd-1", cs, sink,
		WithForwarderClock(func(context.Context) (time.Time, error) { return now, nil }),
	)
	require.NoError(t, err)
	rep := fwd.RunTick(ctx, CloudLoggingForwarderConfig{BatchSize: 10, MaxBatchesPerTick: 1, LagWindow: 2 * time.Minute, MaxBacklogAge: 72 * time.Hour, MaxBacklogRows: 100_000})
	require.NoError(t, rep.Err)
	require.Equal(t, int64(4), rep.Forwarded)

	got := map[string]telemetrycontract.UsageEvent{}
	for _, raw := range sink.snapshotPayloads() {
		var ev telemetrycontract.UsageEvent
		require.NoError(t, telemetrycontract.Unmarshal(raw, &ev))
		got[ev.EventID] = ev
	}

	d := got["evt-a-derived"]
	assert.Equal(t, telemetrycontract.InputDerivationDerived, d.InputDerivation)
	assert.False(t, d.IdentityAmbiguous)
	assert.Equal(t, int64(1), d.SourceOccurrence)
	assert.Equal(t, "codex-2", d.SourceSchemaVersion)

	c := got["evt-b-composite"]
	assert.True(t, c.IdentityAmbiguous)
	assert.Equal(t, int64(2), c.SourceOccurrence)
	assert.Equal(t, "cmp1:abc", c.SourceEventID)
	assert.Equal(t, "1", c.SourceSchemaVersion, "transitional row with stored provenance but NULL source_schema_version falls back to \"1\"")

	l := got["evt-c-legacy"]
	assert.Equal(t, SourceSchemaVersionHubSynthesized, l.SourceSchemaVersion)
	assert.True(t, l.IdentityAmbiguous, "synthesized composite identity must be conservative")
	assert.Equal(t, int64(1), l.SourceOccurrence)

	lr := got["evt-d-legacy-req"]
	assert.Equal(t, SourceSchemaVersionHubSynthesized, lr.SourceSchemaVersion)
	assert.False(t, lr.IdentityAmbiguous, "request_id identity is unambiguous")
}

func TestCloudLoggingUsageForwarder_FirstEnableIsForwardOnly(t *testing.T) {
	ctx := context.Background()
	cs, projectID, agentID, runID := newTestForwarderStore(t)

	now := time.Now().UTC().Truncate(time.Second)
	// Historical ledger rows predating the enable must NOT be replayed.
	old := now.Add(-30 * time.Hour)
	seedForwarderUsageEvent(t, cs, projectID, agentID, runID, "evt-hist-1", old, old, 1, nil)
	seedForwarderUsageEvent(t, cs, projectID, agentID, runID, "evt-hist-2", old.Add(time.Minute), old.Add(time.Minute), 2, nil)

	sink := &fakeCloudLoggingSink{}
	clock := now
	fwd, err := NewCloudLoggingUsageForwarder("hub-clfwd-1", cs, sink,
		WithForwarderClock(func(context.Context) (time.Time, error) { return clock, nil }),
	)
	require.NoError(t, err)
	cfg := CloudLoggingForwarderConfig{BatchSize: 10, MaxBatchesPerTick: 1, LagWindow: 2 * time.Minute, MaxBacklogAge: 72 * time.Hour, MaxBacklogRows: 100_000}

	rep := fwd.RunTick(ctx, cfg)
	require.NoError(t, rep.Err)
	assert.Equal(t, int64(0), rep.Forwarded)
	assert.Equal(t, int64(0), rep.Trimmed)
	assert.Empty(t, sink.snapshotIDs())
	cur, err := fwd.UsageExportCursor(ctx)
	require.NoError(t, err)
	require.NotNil(t, cur, "initial cursor must be persisted on first enable")
	assert.WithinDuration(t, now.Add(-cfg.LagWindow), cur.ReceivedAt, time.Second)

	// A row received after enable is forwarded once it clears the lag window.
	fresh := now.Add(30 * time.Second)
	seedForwarderUsageEvent(t, cs, projectID, agentID, runID, "evt-fresh", fresh, fresh, 3, nil)
	clock = now.Add(5 * time.Minute)
	rep = fwd.RunTick(ctx, cfg)
	require.NoError(t, rep.Err)
	assert.Equal(t, []string{"evt-fresh"}, sink.snapshotIDs())
}

// A backlog with a slow sink must not hold the tick (and therefore a shared
// scheduler slot) anywhere near the 55s scheduler budget, and writes within a
// batch must actually run concurrently. Assertions are logical (in-flight
// counts, backlog remaining) or use generous wall-clock slack so the test does
// not depend on machine speed.
func TestCloudLoggingUsageForwarder_TickWallTimeBoundedAndConcurrent(t *testing.T) {
	ctx := context.Background()
	cs, projectID, agentID, runID := newTestForwarderStore(t)
	primeForwarderCursor(t, cs, time.Hour)

	now := time.Now().UTC().Truncate(time.Second)
	rcv := now.Add(-10 * time.Minute)
	// 500 rows x 40ms / 8 in flight needs at least 2.5s even on an idle
	// machine, over 6x the 400ms tick budget.
	const rows = 500
	for i := 0; i < rows; i++ {
		seedForwarderUsageEvent(t, cs, projectID, agentID, runID, fmt.Sprintf("evt-%04d", i), rcv, rcv.Add(time.Duration(i)*time.Millisecond), int64(i+1), nil)
	}

	const latency = 40 * time.Millisecond
	var inFlight, maxInFlight atomic.Int64
	sink := &fakeCloudLoggingSink{emitFn: func(ctx context.Context, _ string, _ []byte) error {
		n := inFlight.Add(1)
		defer inFlight.Add(-1)
		for {
			m := maxInFlight.Load()
			if n <= m || maxInFlight.CompareAndSwap(m, n) {
				break
			}
		}
		select {
		case <-time.After(latency):
			return nil
		case <-ctx.Done():
			return ctx.Err()
		}
	}}
	fwd, err := NewCloudLoggingUsageForwarder("hub-clfwd-1", cs, sink,
		WithForwarderClock(func(context.Context) (time.Time, error) { return now, nil }))
	require.NoError(t, err)

	cfg := CloudLoggingForwarderConfig{
		BatchSize: 20, MaxBatchesPerTick: 50, LagWindow: 2 * time.Minute,
		MaxBacklogAge: 72 * time.Hour, MaxBacklogRows: 100_000,
		MaxTickDuration: 400 * time.Millisecond, EmitConcurrency: 8,
	}
	// Run like the scheduler: a long parent context (55s) that must not be used up.
	parent, cancel := context.WithTimeout(ctx, 55*time.Second)
	defer cancel()
	start := time.Now()
	rep := fwd.RunTick(parent, cfg)
	wall := time.Since(start)

	t.Logf("forwarded %d rows in %s (latency %s, max in flight %d)", rep.Forwarded, wall, latency, maxInFlight.Load())
	require.NoError(t, rep.Err, "hitting the tick budget is not an error")
	assert.Greater(t, maxInFlight.Load(), int64(1), "emits within a batch must run concurrently")
	assert.LessOrEqual(t, maxInFlight.Load(), int64(cfg.EmitConcurrency), "in-flight emits must stay within EmitConcurrency")
	// The tick stops at its budget instead of draining the backlog; generous
	// slack over MaxTickDuration, far below the 55s scheduler context.
	assert.Less(t, wall, 3*time.Second, "tick must release its scheduler slot near MaxTickDuration, got %s", wall)
	assert.Less(t, rep.Forwarded, int64(rows), "backlog must remain after a capped tick")

	// Everything committed is a contiguous, in-order prefix of the backlog.
	committed := func(n int64) string {
		if n == 0 {
			return "" // the primed cursor has no event id
		}
		return fmt.Sprintf("evt-%04d", n-1)
	}
	cur, err := fwd.UsageExportCursor(ctx)
	require.NoError(t, err)
	require.NotNil(t, cur)
	assert.Equal(t, committed(rep.Forwarded), cur.EventID)

	// A second tick makes further progress with no gap.
	rep2 := fwd.RunTick(parent, cfg)
	require.NoError(t, rep2.Err)
	cur2, err := fwd.UsageExportCursor(ctx)
	require.NoError(t, err)
	assert.Equal(t, committed(rep.Forwarded+rep2.Forwarded), cur2.EventID)
}

// With concurrent writes finishing out of order, the cursor must stop before a
// transiently failed row (no gap), later rows may be re-sent, and a permanently
// rejected row is skipped past.
func TestCloudLoggingUsageForwarder_ConcurrentOutOfOrderCompletionNeverOpensGap(t *testing.T) {
	ctx := context.Background()
	cs, projectID, agentID, runID := newTestForwarderStore(t)
	primeForwarderCursor(t, cs, time.Hour)

	now := time.Now().UTC().Truncate(time.Second)
	rcv := now.Add(-10 * time.Minute)
	id := func(i int) string { return fmt.Sprintf("evt-%02d", i) }
	for i := 0; i < 10; i++ {
		seedForwarderUsageEvent(t, cs, projectID, agentID, runID, id(i), rcv, rcv.Add(time.Duration(i)*time.Millisecond), int64(i+1), nil)
	}

	failTransient := true
	var mu sync.Mutex
	sink := &fakeCloudLoggingSink{emitFn: func(_ context.Context, eventID string, _ []byte) error {
		// Later rows finish first.
		var n int
		_, _ = fmt.Sscanf(eventID, "evt-%02d", &n)
		time.Sleep(time.Duration(10-n) * 5 * time.Millisecond)
		mu.Lock()
		defer mu.Unlock()
		switch {
		case eventID == id(5) && failTransient:
			return telemetryemit.Transient("unavailable", errors.New("brownout"))
		case eventID == id(2):
			return telemetryemit.Permanent("rejected", errors.New("bad entry"))
		}
		return nil
	}}
	fwd, err := NewCloudLoggingUsageForwarder("hub-clfwd-1", cs, sink,
		WithForwarderClock(func(context.Context) (time.Time, error) { return now, nil }))
	require.NoError(t, err)
	cfg := CloudLoggingForwarderConfig{BatchSize: 10, MaxBatchesPerTick: 1, LagWindow: 2 * time.Minute,
		MaxBacklogAge: 72 * time.Hour, MaxBacklogRows: 100_000, EmitConcurrency: 10}

	rep := fwd.RunTick(ctx, cfg)
	require.Error(t, rep.Err)
	assert.Equal(t, int64(4), rep.Forwarded, "rows 0,1,3,4 forwarded in the committed prefix; row 2 skipped")
	assert.Equal(t, int64(1), rep.PermanentFailures)
	cur, err := fwd.UsageExportCursor(ctx)
	require.NoError(t, err)
	require.NotNil(t, cur)
	assert.Equal(t, id(4), cur.EventID, "cursor must stop right before the transiently failed row")

	// Recovery: the failed row and everything after it is delivered; nothing is lost.
	mu.Lock()
	failTransient = false
	mu.Unlock()
	rep2 := fwd.RunTick(ctx, cfg)
	require.NoError(t, rep2.Err)
	assert.Equal(t, int64(5), rep2.Forwarded)
	delivered := map[string]bool{}
	for _, d := range sink.snapshotIDs() {
		delivered[d] = true
	}
	for i := 0; i < 10; i++ {
		if i == 2 {
			assert.False(t, delivered[id(i)], "permanently rejected row is never recorded as delivered")
			continue
		}
		assert.True(t, delivered[id(i)], "row %d must be delivered", i)
	}
	cur, err = fwd.UsageExportCursor(ctx)
	require.NoError(t, err)
	assert.Equal(t, id(9), cur.EventID)
}

// blockingFetchStore makes the batch fetch run until the tick budget ends.
type blockingFetchStore struct{ *entadapter.CompositeStore }

func (b blockingFetchStore) ListUsageEventsForExport(ctx context.Context, _ *store.UsageExportCursor, _ time.Time, _ int) ([]*store.UsageEvent, error) {
	<-ctx.Done()
	return nil, ctx.Err()
}

// Running out of tick budget during the batch fetch is a normal budget stop,
// not a store failure.
func TestCloudLoggingUsageForwarder_BudgetExpiryDuringFetchIsNotAStoreFailure(t *testing.T) {
	cs, _, _, _ := newTestForwarderStore(t)
	primeForwarderCursor(t, cs, time.Hour)
	reader := sdkmetric.NewManualReader()
	metrics, err := NewCloudLoggingForwarderMetrics(sdkmetric.NewMeterProvider(sdkmetric.WithReader(reader)).Meter("test"))
	require.NoError(t, err)
	fwd, err := NewCloudLoggingUsageForwarder("hub-clfwd-1", blockingFetchStore{cs}, &fakeCloudLoggingSink{},
		WithForwarderMetrics(metrics))
	require.NoError(t, err)

	rep := fwd.RunTick(context.Background(), CloudLoggingForwarderConfig{MaxTickDuration: 200 * time.Millisecond, LagWindow: time.Minute})
	assert.NoError(t, rep.Err)

	var rm metricdata.ResourceMetrics
	require.NoError(t, reader.Collect(context.Background(), &rm))
	assert.Zero(t, sumCounterValue(rm, MetricCloudLoggingFailuresTotal, map[string]string{"reason": CLFailureReasonFetch}))
}

func TestCloudLoggingUsageForwarder_SameEventIDDifferentHub(t *testing.T) {
	ctx := context.Background()
	cs, projectID, agentID, runID := newTestForwarderStore(t)

	ts := time.Now().UTC().Truncate(time.Second).Add(-10 * time.Minute)
	in := int64(100)
	// Seed two rows from different hubs sharing (received_at, event_id).
	for _, hubID := range []string{"hub-2", "hub-1"} {
		_, err := cs.IngestUsageBatch(ctx, &store.UsageIngestBatchInput{
			AgentID: agentID,
			Events: []*store.UsageEvent{
				{
					HubID:         hubID,
					EventID:       "evt-shared-clfwd",
					RunID:         runID,
					ProjectID:     projectID,
					AgentID:       agentID,
					Harness:       "claude",
					Model:         "claude-sonnet-4-6",
					ModelSource:   telemetrycontract.ModelSourceEvent,
					UsageSource:   telemetrycontract.UsageSourceNative,
					Status:        telemetrycontract.StatusSuccess,
					Calls:         1,
					Input:         &in,
					TokenStatus:   telemetrycontract.TokenStatusReported,
					EventTS:       ts.Add(-time.Second),
					ReceivedAt:    ts,
					ProducerEpoch: "ep-" + hubID,
					ProducerSeq:   1,
				},
			},
		})
		require.NoError(t, err)
	}

	primeForwarderCursor(t, cs, time.Hour)
	sink := &fakeCloudLoggingSink{}
	fwd, err := NewCloudLoggingUsageForwarder("hub-1", cs, sink)
	require.NoError(t, err)

	// Force batch size 1 so the boundary falls between hub-1 and hub-2.
	cfg := CloudLoggingForwarderConfig{
		BatchSize:         1,
		MaxBatchesPerTick: 1,
		LagWindow:         time.Minute,
	}

	rep1 := fwd.RunTick(ctx, cfg)
	require.NoError(t, rep1.Err)
	assert.Equal(t, int64(1), rep1.Forwarded)
	cur1, err := fwd.UsageExportCursor(ctx)
	require.NoError(t, err)
	require.NotNil(t, cur1)
	assert.Equal(t, "evt-shared-clfwd", cur1.EventID)
	assert.Equal(t, "hub-1", cur1.HubID)

	rep2 := fwd.RunTick(ctx, cfg)
	require.NoError(t, rep2.Err)
	assert.Equal(t, int64(1), rep2.Forwarded)
	cur2, err := fwd.UsageExportCursor(ctx)
	require.NoError(t, err)
	require.NotNil(t, cur2)
	assert.Equal(t, "evt-shared-clfwd", cur2.EventID)
	assert.Equal(t, "hub-2", cur2.HubID)
}

// A non-blocked transient sink error is retried within the tick budget rather
// than ending the tick; blocked errors still stop immediately without retry.
func TestCloudLoggingUsageForwarder_RetriesTransientSinkErrorWithinTick(t *testing.T) {
	ctx := context.Background()
	cs, projectID, agentID, runID := newTestForwarderStore(t)
	primeForwarderCursor(t, cs, time.Hour)

	now := time.Now().UTC().Truncate(time.Second)
	rcv := now.Add(-10 * time.Minute)
	for i := 0; i < 6; i++ {
		seedForwarderUsageEvent(t, cs, projectID, agentID, runID, fmt.Sprintf("evt-r-%02d", i), rcv, rcv.Add(time.Duration(i)*time.Millisecond), int64(i+1), nil)
	}

	var mu sync.Mutex
	attempts := map[string]int{}
	sink := &fakeCloudLoggingSink{
		emitFn: func(_ context.Context, eventID string, _ []byte) error {
			mu.Lock()
			attempts[eventID]++
			n := attempts[eventID]
			mu.Unlock()
			// Fail evt-r-01 once and evt-r-04 twice transiently before succeeding.
			if eventID == "evt-r-01" && n == 1 {
				return telemetryemit.Transient("unavailable", errors.New("hiccup 1"))
			}
			if eventID == "evt-r-04" && n <= 2 {
				return telemetryemit.Transient("resource_exhausted", errors.New("hiccup 2"))
			}
			return nil
		},
	}

	reader := sdkmetric.NewManualReader()
	metrics, err := NewCloudLoggingForwarderMetrics(sdkmetric.NewMeterProvider(sdkmetric.WithReader(reader)).Meter("test"))
	require.NoError(t, err)

	fwd, err := NewCloudLoggingUsageForwarder("hub-clfwd-1", cs, sink,
		WithForwarderClock(func(context.Context) (time.Time, error) { return now, nil }),
		WithForwarderMetrics(metrics),
	)
	require.NoError(t, err)

	cfg := CloudLoggingForwarderConfig{
		BatchSize:         3, // 2 batches so we also verify the tick continues to batch 2
		MaxBatchesPerTick: 5,
		LagWindow:         2 * time.Minute,
		MaxBacklogAge:     72 * time.Hour,
		MaxBacklogRows:    100_000,
		MaxTickDuration:   5 * time.Second,
		EmitConcurrency:   3,
	}

	rep := fwd.RunTick(ctx, cfg)
	require.NoError(t, rep.Err, "recoverable transient errors must not fail or end the tick")
	assert.Equal(t, int64(6), rep.Forwarded, "all 6 rows across both batches must forward in one tick")

	cur, err := fwd.UsageExportCursor(ctx)
	require.NoError(t, err)
	require.NotNil(t, cur)
	assert.Equal(t, "evt-r-05", cur.EventID)

	mu.Lock()
	assert.Equal(t, 2, attempts["evt-r-01"])
	assert.Equal(t, 3, attempts["evt-r-04"])
	mu.Unlock()

	var rm metricdata.ResourceMetrics
	require.NoError(t, reader.Collect(ctx, &rm))
	assert.Equal(t, int64(6), sumCounterValue(rm, MetricCloudLoggingForwardedTotal, nil))
	assert.Equal(t, int64(0), sumCounterValue(rm, MetricCloudLoggingFailuresTotal, map[string]string{"class": "transient"}),
		"rows that recover on in-tick retry must not increment failures_total")
}

// Retries for transient sink errors must stay within MaxTickDuration rather
// than blocking past the tick budget. Uses a 1s backoff (at the backoff cap)
// against a 200ms tick and bounds wall time well below 1s so a backoff sleep
// that ignores ctx cancellation fails the test.
func TestCloudLoggingUsageForwarder_TransientRetryRespectsTickBudget(t *testing.T) {
	ctx := context.Background()
	cs, projectID, agentID, runID := newTestForwarderStore(t)
	primeForwarderCursor(t, cs, time.Hour)

	now := time.Now().UTC().Truncate(time.Second)
	rcv := now.Add(-10 * time.Minute)
	seedForwarderUsageEvent(t, cs, projectID, agentID, runID, "evt-budget-retry", rcv, rcv, 1, nil)

	var calls atomic.Int64
	sink := &fakeCloudLoggingSink{
		emitFn: func(_ context.Context, _ string, _ []byte) error {
			calls.Add(1)
			return telemetryemit.Transient("unavailable", errors.New("still down"))
		},
	}

	fwd, err := NewCloudLoggingUsageForwarder("hub-clfwd-1", cs, sink,
		WithForwarderClock(func(context.Context) (time.Time, error) { return now, nil }),
	)
	require.NoError(t, err)

	cfg := CloudLoggingForwarderConfig{
		BatchSize:         10,
		MaxBatchesPerTick: 1,
		LagWindow:         2 * time.Minute,
		MaxTickDuration:   200 * time.Millisecond,
		EmitConcurrency:   1,
		EmitMaxRetries:    10,
		EmitRetryBackoff:  1 * time.Second,
	}

	start := time.Now()
	rep := fwd.RunTick(ctx, cfg)
	wall := time.Since(start)

	require.Error(t, rep.Err)
	assert.Equal(t, int64(0), rep.Forwarded)
	assert.Equal(t, int64(1), calls.Load(), "tick budget should expire during the first backoff sleep")
	assert.Less(t, wall, 850*time.Millisecond, "retry backoff must abort when MaxTickDuration expires, got %s", wall)
}
