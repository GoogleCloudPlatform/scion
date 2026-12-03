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

package hub

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	sdkmetric "go.opentelemetry.io/otel/sdk/metric"
	"go.opentelemetry.io/otel/sdk/metric/metricdata"

	"github.com/GoogleCloudPlatform/scion/pkg/agent/state"
	"github.com/GoogleCloudPlatform/scion/pkg/config"
	"github.com/GoogleCloudPlatform/scion/pkg/experiments"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/analyticsexport"
	"github.com/GoogleCloudPlatform/scion/pkg/storage"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/GoogleCloudPlatform/scion/pkg/telemetrycontract"
	"github.com/GoogleCloudPlatform/scion/pkg/telemetryemit"
)

func setCloudLoggingForwarderExperimentsForTest(t *testing.T, srv *Server, usageLedgerOn, analyticsExportOn, clForwarderOn bool) {
	t.Helper()
	var active []experiments.Experiment
	for _, e := range experiments.Default().All() {
		switch e.Name {
		case experiments.TokenomicsUsageLedger:
			e.Default = usageLedgerOn
		case experiments.TokenomicsAnalyticsExport:
			e.Default = analyticsExportOn
		case experiments.TokenomicsCloudLoggingUsageForwarder:
			e.Default = clForwarderOn
		}
		active = append(active, e)
	}
	reg, err := experiments.NewRegistry(active, nil)
	require.NoError(t, err)
	srv.mu.Lock()
	srv.experiments = reg
	srv.mu.Unlock()
}

type hubTestCLSink struct {
	mu       sync.Mutex
	fail     bool
	failErr  error
	calls    atomic.Int64
	eventIDs []string
	onEmit   func()
}

func (s *hubTestCLSink) Emit(_ context.Context, payload []byte) error {
	s.calls.Add(1)
	s.mu.Lock()
	onEmit := s.onEmit
	fail := s.fail
	failErr := s.failErr
	s.mu.Unlock()
	if onEmit != nil {
		onEmit()
	}
	if fail {
		if failErr != nil {
			return failErr
		}
		return telemetryemit.Transient("unavailable", errors.New("simulated cloud logging outage"))
	}
	var head struct {
		EventID string `json:"event_id"`
	}
	_ = json.Unmarshal(payload, &head)
	s.mu.Lock()
	s.eventIDs = append(s.eventIDs, head.EventID)
	s.mu.Unlock()
	return nil
}

func (s *hubTestCLSink) setFail(fail bool) {
	s.mu.Lock()
	s.fail = fail
	s.mu.Unlock()
}

func (s *hubTestCLSink) ids() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]string(nil), s.eventIDs...)
}

func findUsageRetentionReport(t *testing.T, rep UsageRetentionRunReport) *UsageRetentionTableReport {
	t.Helper()
	for i := range rep.Tables {
		if rep.Tables[i].Table == "usage_events" {
			return &rep.Tables[i]
		}
	}
	t.Fatalf("usage_events table report not found in %+v", rep.Tables)
	return nil
}

func TestCloudLoggingUsageForwarder_GateOffNoBehaviorChange(t *testing.T) {
	ctx := context.Background()
	srv, st := testServer(t)
	setCloudLoggingForwarderExperimentsForTest(t, srv, true, false, false)

	sink := &hubTestCLSink{}
	srv.SetUsageCloudLoggingSink(sink)

	now := time.Now().UTC().Truncate(time.Second)
	seedExpiredUsageEventsForExportRetentionTest(t, st, srv.HubID(), 3, now.Add(-10*time.Minute), now.Add(-10*time.Minute))

	// Tick while gate is OFF must make zero sink calls and write no cursor state.
	srv.usageCloudLoggingForwarderHandler()(ctx)
	assert.Zero(t, sink.calls.Load(), "gate off must make zero sink calls")
	state, err := st.GetUsageCloudLoggingForwarderState(ctx)
	require.NoError(t, err)
	assert.Nil(t, state.Cursor, "gate off must not persist cursor state")
	assert.Nil(t, state.LastForwardedAt)
}

func TestCloudLoggingUsageForwarder_NoSinkLogsOnceRecordsMetricAndNeverFailsIngest(t *testing.T) {
	ctx := context.Background()
	srv, st := testServer(t)
	setCloudLoggingForwarderExperimentsForTest(t, srv, true, false, true)
	srv.SetUsageCloudLoggingSink(nil)

	now := time.Now().UTC().Truncate(time.Second)
	seedExpiredUsageEventsForExportRetentionTest(t, st, srv.HubID(), 1, now.Add(-time.Hour), now.Add(-5*time.Minute))

	reader := sdkmetric.NewManualReader()
	mp := sdkmetric.NewMeterProvider(sdkmetric.WithReader(reader))
	m, err := analyticsexport.NewCloudLoggingForwarderMetrics(mp.Meter("test"))
	require.NoError(t, err)
	srv.mu.Lock()
	srv.usageCloudLoggingForwarderMetrics = m
	srv.mu.Unlock()

	// First tick sets usageCloudLoggingSinkWarned=true and records failure + lag.
	srv.usageCloudLoggingForwarderHandler()(ctx)
	srv.mu.RLock()
	warnedAfterFirst := srv.usageCloudLoggingSinkWarned
	srv.mu.RUnlock()
	assert.True(t, warnedAfterFirst, "expected sink-unavailable warning state to be set on first tick")

	// Second tick still records metric without resetting warned flag.
	srv.usageCloudLoggingForwarderHandler()(ctx)

	var rm metricdata.ResourceMetrics
	require.NoError(t, reader.Collect(ctx, &rm))

	var sinkUnavailableCount int64
	var sawLag bool
	for _, sm := range rm.ScopeMetrics {
		for _, item := range sm.Metrics {
			switch item.Name {
			case analyticsexport.MetricCloudLoggingFailuresTotal:
				sum, ok := item.Data.(metricdata.Sum[int64])
				if !ok {
					continue
				}
				for _, dp := range sum.DataPoints {
					reason, ok := dp.Attributes.Value("reason")
					if ok && reason.AsString() == analyticsexport.CLFailureReasonSinkUnavailable {
						sinkUnavailableCount += dp.Value
					}
				}
			case analyticsexport.MetricCloudLoggingLagSeconds:
				g, ok := item.Data.(metricdata.Gauge[float64])
				if ok && len(g.DataPoints) > 0 && g.DataPoints[0].Value >= 290 {
					sawLag = true
				}
			}
		}
	}
	assert.Equal(t, int64(2), sinkUnavailableCount, "expected failures_total(sink_unavailable) on both ticks")
	assert.True(t, sawLag, "expected lag_seconds gauge to be recorded when sink is unavailable")

	// Configuring a sink resets warned flag.
	srv.SetUsageCloudLoggingSink(&hubTestCLSink{})
	srv.mu.RLock()
	warnedAfterSink := srv.usageCloudLoggingSinkWarned
	srv.mu.RUnlock()
	assert.False(t, warnedAfterSink, "setting a sink must reset the one-shot warning flag")
}

func TestCloudLoggingUsageForwarder_IngestDoesNoCloudLoggingIO(t *testing.T) {
	ctx := context.Background()
	srv, st := testServer(t)
	srv.SetHubID("hub-clfwd-ingest")
	setCloudLoggingForwarderExperimentsForTest(t, srv, true, false, true)
	srv.reconcileUsageLedger(ctx)

	// Install a sink that fails the test immediately if called during HTTP ingest.
	inIngest := atomic.Bool{}
	inIngest.Store(true)
	sink := &hubTestCLSink{
		onEmit: func() {
			if inIngest.Load() {
				t.Errorf("ingest HTTP handler must NEVER perform synchronous Cloud Logging I/O")
			}
		},
	}
	srv.SetUsageCloudLoggingSink(sink)
	primeCloudLoggingForwarderCursor(t, st, time.Hour)

	proj := &store.Project{ID: tid("clfwd-ing-proj"), Name: "clfwd-ing", Slug: "clfwd-ing"}
	require.NoError(t, st.CreateProject(ctx, proj))
	ag := &store.Agent{
		ID:        tid("clfwd-ing-agent"),
		Slug:      "clfwd-ing-agent",
		Name:      "clfwd-ing-agent",
		ProjectID: proj.ID,
		Phase:     string(state.PhaseRunning),
	}
	require.NoError(t, st.CreateAgent(ctx, ag))
	runID := "run-clfwd-" + uuid.NewString()[:8]
	_, err := st.SetAgentRunID(ctx, ag.ID, runID, nil)
	require.NoError(t, err)
	_, err = st.EnsureRunAttribution(ctx, &store.RunAttribution{
		RunID:     runID,
		HubID:     srv.HubID(),
		ProjectID: proj.ID,
		AgentID:   ag.ID,
		Harness:   "claude",
	})
	require.NoError(t, err)

	tok := srv.generateRecordedAgentToken(t, ag.ID, proj.ID, []AgentTokenScope{ScopeAgentStatusUpdate}, nil)
	evTS := time.Now().UTC().Add(-time.Minute).Truncate(time.Second)
	wireEv := makeWireUsageEvent(srv.HubID(), ag.ID, proj.ID, runID, "evt-ingest-async-1", 1, evTS, 100, 50)
	reqBody := telemetrycontract.UsageIngestRequest{
		RunID:         runID,
		ProducerEpoch: "ep-1",
		ProducerSeq:   1,
		Events:        []telemetrycontract.UsageEvent{wireEv},
	}
	bodyBytes, err := json.Marshal(reqBody)
	require.NoError(t, err)

	req := httptest.NewRequest(http.MethodPost, telemetrycontract.UsageIngestAgentPath(ag.ID), bytes.NewReader(bodyBytes))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Scion-Agent-Token", tok)
	rec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, req)

	inIngest.Store(false)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	assert.Zero(t, sink.calls.Load(), "HTTP ingest handler must not invoke Cloud Logging sink synchronously")

	// Forwarder picks up the committed event asynchronously once eligible (LagWindow=0 in this tick).
	fwd := srv.UsageCloudLoggingForwarder()
	require.NotNil(t, fwd)
	rep := fwd.RunTick(ctx, analyticsexport.CloudLoggingForwarderConfig{
		BatchSize:         10,
		MaxBatchesPerTick: 1,
		LagWindow:         0,
		MaxBacklogAge:     72 * time.Hour,
		MaxBacklogRows:    100_000,
		EmitConcurrency:   1,
	})
	require.NoError(t, rep.Err)
	assert.Equal(t, int64(1), rep.Forwarded)
	assert.Equal(t, []string{"evt-ingest-async-1"}, sink.ids())
}

// primeCloudLoggingForwarderCursor persists a forwarder cursor in the past,
// standing in for a forwarder that has been enabled for a while. A forwarder
// with no cursor starts forward-only on its first tick.
func primeCloudLoggingForwarderCursor(t *testing.T, st store.Store, ago time.Duration) {
	t.Helper()
	require.NoError(t, st.SaveUsageCloudLoggingForwarderState(context.Background(), &store.UsageCloudLoggingForwarderState{
		Cursor: &store.UsageExportCursor{ReceivedAt: time.Now().UTC().Add(-ago)},
	}))
}

func TestCloudLoggingUsageForwarder_RetentionMinCursorMatrix(t *testing.T) {
	ctx := context.Background()

	t.Run("neither enabled sweeps by age only", func(t *testing.T) {
		srv, st := testServer(t)
		setCloudLoggingForwarderExperimentsForTest(t, srv, true, false, false)

		now := time.Now().UTC().Truncate(time.Second)
		seedExpiredUsageEventsForExportRetentionTest(t, st, srv.HubID(), 4, now.Add(-60*24*time.Hour), now.Add(-10*time.Minute))

		sw := srv.UsageRetentionSweeper()
		sw.SetBatchYield(0)
		rep := sw.Run(ctx, config.DefaultResolvedTelemetryRetention())
		usageRep := findUsageRetentionReport(t, rep)
		assert.False(t, usageRep.Skipped)
		assert.Equal(t, int64(4), usageRep.Deleted)
	})

	t.Run("forwarder only enabled blocks while failing and sweeps up to forwarder cursor", func(t *testing.T) {
		srv, st := testServer(t)
		setCloudLoggingForwarderExperimentsForTest(t, srv, true, false, true)

		sink := &hubTestCLSink{fail: true}
		srv.SetUsageCloudLoggingSink(sink)

		now := time.Now().UTC().Truncate(time.Second)
		seedExpiredUsageEventsForExportRetentionTest(t, st, srv.HubID(), 4, now.Add(-60*24*time.Hour), now.Add(-10*time.Minute))
		primeCloudLoggingForwarderCursor(t, st, time.Hour)

		fwd := srv.UsageCloudLoggingForwarder()
		require.NotNil(t, fwd)
		cfg := analyticsexport.CloudLoggingForwarderConfig{
			BatchSize:         2,
			MaxBatchesPerTick: 1,
			LagWindow:         2 * time.Minute,
			MaxBacklogAge:     72 * time.Hour,
			MaxBacklogRows:    100_000,
			EmitConcurrency:   1,
		}

		// 1. Forwarder failing -> cursor stays at its start (before every row)
		// -> retention deletes nothing.
		fwdRepFail := fwd.RunTick(ctx, cfg)
		require.Error(t, fwdRepFail.Err)

		sw := srv.UsageRetentionSweeper()
		sw.SetBatchYield(0)
		ret1 := sw.Run(ctx, config.DefaultResolvedTelemetryRetention())
		u1 := findUsageRetentionReport(t, ret1)
		assert.Equal(t, int64(0), u1.Deleted, "retention must not delete rows the failing forwarder has not forwarded")

		// 2. Forwarder forwards first 2 rows, then fails -> retention deletes ONLY 2 rows.
		sink.setFail(false)
		fwdRep1 := fwd.RunTick(ctx, cfg)
		require.NoError(t, fwdRep1.Err)
		assert.Equal(t, int64(2), fwdRep1.Forwarded)

		sink.setFail(true)
		fwdRep2Fail := fwd.RunTick(ctx, cfg)
		require.Error(t, fwdRep2Fail.Err)

		require.NoError(t, st.SaveUsageRetentionState(ctx, &store.UsageRetentionState{}))
		ret2 := sw.Run(ctx, config.DefaultResolvedTelemetryRetention())
		u2 := findUsageRetentionReport(t, ret2)
		assert.False(t, u2.Skipped)
		assert.Equal(t, int64(2), u2.Deleted, "retention must delete only rows up to forwarder cursor")

		rem, err := st.ListUsageEventsForExport(ctx, nil, now, 10)
		require.NoError(t, err)
		assert.Len(t, rem, 2)

		// 3. Forwarder recovers and forwards remaining 2 -> retention deletes them.
		sink.setFail(false)
		fwdRep3 := fwd.RunTick(ctx, cfg)
		require.NoError(t, fwdRep3.Err)
		assert.Equal(t, int64(2), fwdRep3.Forwarded)

		require.NoError(t, st.SaveUsageRetentionState(ctx, &store.UsageRetentionState{}))
		ret3 := sw.Run(ctx, config.DefaultResolvedTelemetryRetention())
		u3 := findUsageRetentionReport(t, ret3)
		assert.Equal(t, int64(2), u3.Deleted)
	})

	t.Run("GCS only enabled ignores forwarder cursor", func(t *testing.T) {
		srv, st := testServer(t)
		setCloudLoggingForwarderExperimentsForTest(t, srv, true, true, false)

		localStore, err := storage.NewLocal(storage.Config{
			Provider:  storage.ProviderLocal,
			LocalPath: t.TempDir(),
		})
		require.NoError(t, err)
		t.Cleanup(func() { _ = localStore.Close() })
		srv.SetStorage(localStore)

		now := time.Now().UTC().Truncate(time.Second)
		seedExpiredUsageEventsForExportRetentionTest(t, st, srv.HubID(), 4, now.Add(-60*24*time.Hour), now.Add(-10*time.Minute))

		// Export all 4 rows via GCS while forwarder cursor is nil (gate off).
		exp := srv.AnalyticsExporter()
		require.NotNil(t, exp)
		expRep := exp.RunTick(ctx, analyticsexport.Config{BatchSize: 10, LagWindow: 2 * time.Minute, TickInterval: 0, MaxBatchesPerTick: 1})
		require.NoError(t, expRep.Streams[0].Err)
		assert.Equal(t, 4, expRep.Streams[0].RowsExported)

		sw := srv.UsageRetentionSweeper()
		sw.SetBatchYield(0)
		ret := sw.Run(ctx, config.DefaultResolvedTelemetryRetention())
		u := findUsageRetentionReport(t, ret)
		assert.False(t, u.Skipped)
		assert.Equal(t, int64(4), u.Deleted)
	})

	t.Run("both enabled uses minimum of GCS and forwarder cursors", func(t *testing.T) {
		srv, st := testServer(t)
		setCloudLoggingForwarderExperimentsForTest(t, srv, true, true, true)

		localStore, err := storage.NewLocal(storage.Config{
			Provider:  storage.ProviderLocal,
			LocalPath: t.TempDir(),
		})
		require.NoError(t, err)
		t.Cleanup(func() { _ = localStore.Close() })
		srv.SetStorage(localStore)

		sink := &hubTestCLSink{fail: true}
		srv.SetUsageCloudLoggingSink(sink)

		now := time.Now().UTC().Truncate(time.Second)
		seedExpiredUsageEventsForExportRetentionTest(t, st, srv.HubID(), 4, now.Add(-60*24*time.Hour), now.Add(-10*time.Minute))

		primeCloudLoggingForwarderCursor(t, st, time.Hour)

		// 1. GCS exports all 4 rows, but forwarder is failing (cursor before every row) -> retention MUST delete nothing.
		exp := srv.AnalyticsExporter()
		require.NotNil(t, exp)
		expRep := exp.RunTick(ctx, analyticsexport.Config{BatchSize: 10, LagWindow: 2 * time.Minute, TickInterval: 0, MaxBatchesPerTick: 1})
		require.NoError(t, expRep.Streams[0].Err)
		assert.Equal(t, 4, expRep.Streams[0].RowsExported)

		sw := srv.UsageRetentionSweeper()
		sw.SetBatchYield(0)
		ret1 := sw.Run(ctx, config.DefaultResolvedTelemetryRetention())
		u1 := findUsageRetentionReport(t, ret1)
		assert.Equal(t, int64(0), u1.Deleted, "retention must not delete when GCS exported all rows but the forwarder has forwarded none")

		// 2. Forwarder forwards only 2 rows -> min(GCS=4, CL=2) = 2 -> retention deletes ONLY 2 rows.
		sink.setFail(false)
		fwd := srv.UsageCloudLoggingForwarder()
		require.NotNil(t, fwd)
		fwdRep := fwd.RunTick(ctx, analyticsexport.CloudLoggingForwarderConfig{
			BatchSize:         2,
			MaxBatchesPerTick: 1,
			LagWindow:         2 * time.Minute,
			MaxBacklogAge:     72 * time.Hour,
			MaxBacklogRows:    100_000,
			EmitConcurrency:   1,
		})
		require.NoError(t, fwdRep.Err)
		assert.Equal(t, int64(2), fwdRep.Forwarded)

		require.NoError(t, st.SaveUsageRetentionState(ctx, &store.UsageRetentionState{}))
		ret2 := sw.Run(ctx, config.DefaultResolvedTelemetryRetention())
		u2 := findUsageRetentionReport(t, ret2)
		assert.False(t, u2.Skipped)
		assert.Equal(t, int64(2), u2.Deleted, "retention must use min(GCS, forwarder) cursor")

		rem, err := st.ListUsageEventsForExport(ctx, nil, now, 10)
		require.NoError(t, err)
		assert.Len(t, rem, 2, "2 unforwarded rows must remain protected even though GCS already exported them")

		// 3. Forwarder forwards remaining 2 rows -> retention deletes remaining 2 rows.
		fwdRep2 := fwd.RunTick(ctx, analyticsexport.CloudLoggingForwarderConfig{
			BatchSize:         10,
			MaxBatchesPerTick: 1,
			LagWindow:         2 * time.Minute,
			MaxBacklogAge:     72 * time.Hour,
			MaxBacklogRows:    100_000,
			EmitConcurrency:   1,
		})
		require.NoError(t, fwdRep2.Err)
		assert.Equal(t, int64(2), fwdRep2.Forwarded)

		require.NoError(t, st.SaveUsageRetentionState(ctx, &store.UsageRetentionState{}))
		ret3 := sw.Run(ctx, config.DefaultResolvedTelemetryRetention())
		u3 := findUsageRetentionReport(t, ret3)
		assert.Equal(t, int64(2), u3.Deleted)
	})

	t.Run("both enabled uses GCS cursor when GCS lags behind forwarder", func(t *testing.T) {
		srv, st := testServer(t)
		setCloudLoggingForwarderExperimentsForTest(t, srv, true, true, true)

		localStore, err := storage.NewLocal(storage.Config{
			Provider:  storage.ProviderLocal,
			LocalPath: t.TempDir(),
		})
		require.NoError(t, err)
		t.Cleanup(func() { _ = localStore.Close() })
		srv.SetStorage(localStore)

		sink := &hubTestCLSink{}
		srv.SetUsageCloudLoggingSink(sink)

		now := time.Now().UTC().Truncate(time.Second)
		seedExpiredUsageEventsForExportRetentionTest(t, st, srv.HubID(), 4, now.Add(-60*24*time.Hour), now.Add(-10*time.Minute))

		primeCloudLoggingForwarderCursor(t, st, time.Hour)

		// Forwarder forwards all 4 rows; GCS exports only 1 row -> min(GCS=1, CL=4) = 1.
		fwd := srv.UsageCloudLoggingForwarder()
		require.NotNil(t, fwd)
		fwdRep := fwd.RunTick(ctx, analyticsexport.CloudLoggingForwarderConfig{
			BatchSize:         10,
			MaxBatchesPerTick: 1,
			LagWindow:         2 * time.Minute,
			MaxBacklogAge:     72 * time.Hour,
			MaxBacklogRows:    100_000,
			EmitConcurrency:   1,
		})
		require.NoError(t, fwdRep.Err)
		assert.Equal(t, int64(4), fwdRep.Forwarded)

		exp := srv.AnalyticsExporter()
		require.NotNil(t, exp)
		expRep := exp.RunTick(ctx, analyticsexport.Config{BatchSize: 1, LagWindow: 2 * time.Minute, TickInterval: 0, MaxBatchesPerTick: 1})
		require.NoError(t, expRep.Streams[0].Err)
		assert.Equal(t, 1, expRep.Streams[0].RowsExported)

		sw := srv.UsageRetentionSweeper()
		sw.SetBatchYield(0)
		ret := sw.Run(ctx, config.DefaultResolvedTelemetryRetention())
		u := findUsageRetentionReport(t, ret)
		assert.False(t, u.Skipped)
		assert.Equal(t, int64(1), u.Deleted, "retention must respect lagging GCS cursor when forwarder is ahead")

		rem, err := st.ListUsageEventsForExport(ctx, nil, now, 10)
		require.NoError(t, err)
		assert.Len(t, rem, 3)
	})
}

// The forwarder's retention guard holds usage_events only while a forwarder can
// actually run. Gate on with no sink, or with an invalid hub_id, must not hold
// retention forever.
func TestCloudLoggingUsageForwarder_RetentionGuardRequiresRunnableForwarder(t *testing.T) {
	ctx := context.Background()
	const rows = 4

	run := func(t *testing.T, srv *Server, st store.Store) *UsageRetentionTableReport {
		t.Helper()
		sw := srv.UsageRetentionSweeper()
		sw.SetBatchYield(0)
		rep := sw.Run(ctx, config.DefaultResolvedTelemetryRetention())
		return findUsageRetentionReport(t, rep)
	}

	t.Run("gate on and no sink: retention deletes old rows", func(t *testing.T) {
		srv, st := testServer(t)
		setCloudLoggingForwarderExperimentsForTest(t, srv, true, false, true)
		srv.SetUsageCloudLoggingSink(nil)
		now := time.Now().UTC().Truncate(time.Second)
		seedExpiredUsageEventsForExportRetentionTest(t, st, srv.HubID(), rows, now.Add(-60*24*time.Hour), now.Add(-10*time.Minute))

		u := run(t, srv, st)
		assert.False(t, u.Skipped)
		assert.Equal(t, int64(rows), u.Deleted)
		srv.mu.RLock()
		warned := srv.usageCloudLoggingRetentionWarned
		srv.mu.RUnlock()
		assert.True(t, warned, "release of the guard must be logged once")
	})

	t.Run("gate on and invalid hub_id: retention deletes old rows", func(t *testing.T) {
		srv, st := testServer(t)
		setCloudLoggingForwarderExperimentsForTest(t, srv, true, false, true)
		srv.SetUsageCloudLoggingSink(&hubTestCLSink{})
		now := time.Now().UTC().Truncate(time.Second)
		seedExpiredUsageEventsForExportRetentionTest(t, st, srv.HubID(), rows, now.Add(-60*24*time.Hour), now.Add(-10*time.Minute))
		srv.SetHubID("not a valid hub id")

		u := run(t, srv, st)
		assert.False(t, u.Skipped)
		assert.Equal(t, int64(rows), u.Deleted)
	})

	t.Run("gate on and sink present: guard holds until the forwarder has a cursor", func(t *testing.T) {
		srv, st := testServer(t)
		setCloudLoggingForwarderExperimentsForTest(t, srv, true, false, true)
		srv.SetUsageCloudLoggingSink(&hubTestCLSink{})
		now := time.Now().UTC().Truncate(time.Second)
		seedExpiredUsageEventsForExportRetentionTest(t, st, srv.HubID(), rows, now.Add(-60*24*time.Hour), now.Add(-10*time.Minute))

		u := run(t, srv, st)
		assert.True(t, u.Skipped)
		assert.Equal(t, "export_cursor_unavailable", u.SkippedReason)
		assert.Equal(t, int64(0), u.Deleted)
	})
}

type fixedExportCursor struct{ cur *store.UsageExportCursor }

func (f fixedExportCursor) UsageExportCursor(context.Context) (*store.UsageExportCursor, error) {
	return f.cur, nil
}

// The forwarder's first-enable cursor (T, "") means "everything received at or
// before T". When another exporter's cursor is (T, "x") at exactly the same
// received_at, the minimum must be (T, "x"): rows after "x" are not yet shipped
// by that exporter and must survive retention.
func TestUsageRetention_MinCursorEmptyEventIDOrdersAfterRowsAtSameTimestamp(t *testing.T) {
	ctx := context.Background()
	srv, st := testServer(t)
	setCloudLoggingForwarderExperimentsForTest(t, srv, true, false, false)

	now := time.Now().UTC().Truncate(time.Second)
	ts := now.Add(-10 * time.Minute)
	oldEventTS := now.Add(-60 * 24 * time.Hour)

	proj := &store.Project{ID: uuid.NewString(), Name: "eq-" + uuid.NewString()[:8], Slug: "eq-" + uuid.NewString()[:8]}
	require.NoError(t, st.CreateProject(ctx, proj))
	agentID, runID := uuid.NewString(), "run-"+uuid.NewString()
	_, err := st.EnsureRunAttribution(ctx, &store.RunAttribution{RunID: runID, HubID: srv.HubID(), ProjectID: proj.ID, AgentID: agentID, Harness: "claude"})
	require.NoError(t, err)
	tok := int64(1)
	var evs []*store.UsageEvent
	for i, id := range []string{"a", "x", "z"} {
		evs = append(evs, &store.UsageEvent{
			HubID: srv.HubID(), EventID: id, RunID: runID, ProjectID: proj.ID, AgentID: agentID,
			Harness: "claude", Model: "claude-sonnet-4-6", ModelSource: telemetrycontract.ModelSourceEvent,
			UsageSource: store.UsageSourceNative, Status: telemetrycontract.StatusSuccess, Calls: 1, Input: &tok,
			TokenStatus: telemetrycontract.TokenStatusReported, EventTS: oldEventTS, ReceivedAt: ts,
			ProducerEpoch: "ep-1", ProducerSeq: int64(i + 1),
		})
	}
	res, err := st.IngestUsageBatch(ctx, &store.UsageIngestBatchInput{Events: evs})
	require.NoError(t, err)
	require.Equal(t, 3, res.Accepted)

	// Provider order must not matter.
	for _, forwarderFirst := range []bool{true, false} {
		sw := NewUsageRetentionSweeper(st, st.DBNow)
		sw.SetBatchYield(0)
		sw.SetEnabledCheck(func() bool { return true })
		gcs := fixedExportCursor{&store.UsageExportCursor{ReceivedAt: ts, EventID: "x"}}
		fwd := fixedExportCursor{&store.UsageExportCursor{ReceivedAt: ts}}
		if forwarderFirst {
			sw.AddGatedExportCursorProvider(fwd, nil)
			sw.AddGatedExportCursorProvider(gcs, nil)
		} else {
			sw.AddGatedExportCursorProvider(gcs, nil)
			sw.AddGatedExportCursorProvider(fwd, nil)
		}
		cur, skip, err := sw.resolveExportCursor(ctx)
		require.NoError(t, err)
		require.False(t, skip)
		require.NotNil(t, cur)
		assert.Equal(t, "x", cur.EventID, "forwarderFirst=%v: min cursor must be the GCS (T, x), not the forwarder's (T, \"\")", forwarderFirst)
	}

	sw := NewUsageRetentionSweeper(st, st.DBNow)
	sw.SetBatchYield(0)
	sw.SetEnabledCheck(func() bool { return true })
	sw.AddGatedExportCursorProvider(fixedExportCursor{&store.UsageExportCursor{ReceivedAt: ts}}, nil)
	sw.AddGatedExportCursorProvider(fixedExportCursor{&store.UsageExportCursor{ReceivedAt: ts, EventID: "x"}}, nil)
	rep := sw.Run(ctx, config.DefaultResolvedTelemetryRetention())
	u := findUsageRetentionReport(t, rep)
	assert.Equal(t, int64(2), u.Deleted, "rows a and x are at or before (T, x); z must survive")
	rem, err := st.ListUsageEventsForExport(ctx, nil, now, 10)
	require.NoError(t, err)
	require.Len(t, rem, 1)
	assert.Equal(t, "z", rem[0].EventID)
}

func TestUsageExportCursorBefore_HubIDTieBreaker(t *testing.T) {
	ts := time.Date(2026, 9, 15, 12, 0, 0, 0, time.UTC)
	cHub1 := &store.UsageExportCursor{ReceivedAt: ts, EventID: "x", HubID: "hub-1"}
	cHub2 := &store.UsageExportCursor{ReceivedAt: ts, EventID: "x", HubID: "hub-2"}
	cLegacy := &store.UsageExportCursor{ReceivedAt: ts, EventID: "x"}
	cTSOnly := &store.UsageExportCursor{ReceivedAt: ts}

	// Strictly ordered: (T, x, hub-1) < (T, x, hub-2) < (T, x, "") < (T, "", "").
	ordered := []*store.UsageExportCursor{cHub1, cHub2, cLegacy, cTSOnly}
	for i := range ordered {
		assert.False(t, usageExportCursorBefore(ordered[i], ordered[i]), "irreflexive at %d", i)
		for j := i + 1; j < len(ordered); j++ {
			assert.True(t, usageExportCursorBefore(ordered[i], ordered[j]), "expected %d < %d", i, j)
			assert.False(t, usageExportCursorBefore(ordered[j], ordered[i]), "expected !(%d < %d)", j, i)
		}
	}
}
