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
	"bufio"
	"compress/gzip"
	"context"
	"encoding/json"
	"path/filepath"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	sdkmetric "go.opentelemetry.io/otel/sdk/metric"
	"go.opentelemetry.io/otel/sdk/metric/metricdata"

	"github.com/GoogleCloudPlatform/scion/pkg/experiments"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/analyticsexport"
	"github.com/GoogleCloudPlatform/scion/pkg/storage"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
	tc "github.com/GoogleCloudPlatform/scion/pkg/telemetrycontract"
	"github.com/GoogleCloudPlatform/scion/pkg/telemetryemit"
)

func setLifecycleExportExperimentsForTest(t *testing.T, srv *Server, lifecycleOn, analyticsExportOn bool) {
	t.Helper()
	var active []experiments.Experiment
	for _, e := range experiments.Default().All() {
		switch e.Name {
		case experiments.LifecycleEvents:
			e.Default = lifecycleOn
		case experiments.TokenomicsAnalyticsExport:
			e.Default = analyticsExportOn
		}
		active = append(active, e)
	}
	reg, err := experiments.NewRegistry(active, nil)
	require.NoError(t, err)
	srv.mu.Lock()
	srv.experiments = reg
	srv.mu.Unlock()
}

func TestLifecycleAnalyticsExport_NoSinkDerivesAndExportsWithoutOutbox(t *testing.T) {
	ctx := context.Background()
	srv, ls, projectID, _, _ := lifecycleTestServer(t, true)

	// Remove the Cloud Logging sink completely.
	counters := telemetryemit.NewMemoryCounters()
	srv.SetLifecycleEventsSink(nil, counters)

	// Configure local file:// storage for analytics export.
	localDir := filepath.Join(t.TempDir(), "gcs")
	localSt, err := storage.NewLocal(storage.Config{Provider: storage.ProviderLocal, LocalPath: localDir, Bucket: "local-test-bucket"})
	require.NoError(t, err)
	t.Cleanup(func() { _ = localSt.Close() })
	srv.mu.Lock()
	srv.storage = localSt
	srv.mu.Unlock()

	// Enable both hub.lifecycle_events and tokenomics.analytics_export.
	setLifecycleExportExperimentsForTest(t, srv, true, true)
	srv.startLifecycleEvents(ctx)
	t.Cleanup(func() { srv.stopLifecycleEvents(context.Background()) })

	require.True(t, ls.AgentWriteObserverInstalled(), "observer must be installed when analytics_export is on even without a Cloud Logging sink")

	// Creating an agent must derive lifecycle events into durable_queue_items
	// without writing any undrained rows to agent_lifecycle_outbox.
	agentID := lifecycleCreateAgent(t, srv, projectID, "lc-no-sink-export")

	hasOutbox, err := ls.LifecycleOutboxHasRows(ctx)
	require.NoError(t, err)
	assert.False(t, hasOutbox, "no-sink export mode must not write agent_lifecycle_outbox rows")

	dq, ok := srv.store.(store.DurableQueueStore)
	require.True(t, ok)
	statsBefore, err := dq.DurableQueueStats(ctx, store.DurableQueueKindAnalyticsLifecycleExport, "", time.Now().UTC())
	require.NoError(t, err)
	require.GreaterOrEqual(t, statsBefore.Pending, int64(1), "lifecycle events must be queued for export")

	// Export via AnalyticsExporter.
	exp := srv.AnalyticsExporter()
	require.NotNil(t, exp)
	rep := exp.RunTick(ctx, analyticsexport.Config{TickInterval: 0, BatchSize: 100})

	var lcRep *analyticsexport.StreamRunReport
	for i := range rep.Streams {
		if rep.Streams[i].Stream == analyticsexport.StreamLifecycleEvents {
			lcRep = &rep.Streams[i]
			break
		}
	}
	require.NotNil(t, lcRep, "lifecycle_events stream must be registered on AnalyticsExporter")
	require.NoError(t, lcRep.Err)
	require.GreaterOrEqual(t, lcRep.RowsExported, 1)
	require.NotEmpty(t, lcRep.ObjectPath)

	// Verify exported gzip NDJSON contains the agent's created lifecycle event.
	rc, _, err := localSt.Download(ctx, lcRep.ObjectPath)
	require.NoError(t, err)
	defer func() { _ = rc.Close() }()
	gz, err := gzip.NewReader(rc)
	require.NoError(t, err)
	defer func() { _ = gz.Close() }()

	sc := bufio.NewScanner(gz)
	foundCreated := false
	for sc.Scan() {
		var ev tc.LifecycleEvent
		require.NoError(t, json.Unmarshal(sc.Bytes(), &ev))
		if ev.AgentID == agentID && ev.Transition == tc.TransitionCreated {
			foundCreated = true
		}
	}
	require.NoError(t, sc.Err())
	assert.True(t, foundCreated, "exported lifecycle_events object must contain the created event")

	statsAfter, err := dq.DurableQueueStats(ctx, store.DurableQueueKindAnalyticsLifecycleExport, "", time.Now().UTC())
	require.NoError(t, err)
	assert.Zero(t, statsAfter.Pending, "exported items must be acked after write")

	// Turning tokenomics.analytics_export back off with no sink must uninstall
	// the observer (restoring disabled_no_sink behavior).
	setLifecycleExportExperimentsForTest(t, srv, true, false)
	srv.reconcileLifecycleEvents(ctx)
	assert.False(t, ls.AgentWriteObserverInstalled(), "turning off analytics_export without a sink must uninstall observer")
}

func TestLifecycleAnalyticsExport_DependencyWarningOnceWhenLifecycleOff(t *testing.T) {
	ctx := context.Background()
	srv, _, _, _, _ := lifecycleTestServer(t, true)

	localDir := filepath.Join(t.TempDir(), "gcs")
	localSt, err := storage.NewLocal(storage.Config{Provider: storage.ProviderLocal, LocalPath: localDir, Bucket: "local-test-bucket"})
	require.NoError(t, err)
	t.Cleanup(func() { _ = localSt.Close() })

	reader := sdkmetric.NewManualReader()
	mp := sdkmetric.NewMeterProvider(sdkmetric.WithReader(reader))
	metrics, err := analyticsexport.NewMetrics(mp.Meter("test"))
	require.NoError(t, err)

	srv.mu.Lock()
	srv.storage = localSt
	srv.analyticsExportMetrics = metrics
	srv.mu.Unlock()

	// analytics_export ON, hub.lifecycle_events OFF.
	setLifecycleExportExperimentsForTest(t, srv, false, true)

	handler := srv.analyticsExportHandler()
	handler(ctx)
	handler(ctx)

	var rm metricdata.ResourceMetrics
	require.NoError(t, reader.Collect(ctx, &rm))

	var depCount int64
	for _, sm := range rm.ScopeMetrics {
		for _, m := range sm.Metrics {
			if m.Name != analyticsexport.MetricFailuresTotal {
				continue
			}
			sum, ok := m.Data.(metricdata.Sum[int64])
			if !ok {
				continue
			}
			for _, dp := range sum.DataPoints {
				sVal, _ := dp.Attributes.Value("stream")
				stVal, _ := dp.Attributes.Value("stage")
				if sVal.AsString() == analyticsexport.StreamLifecycleEvents && stVal.AsString() == analyticsexport.StageDependencyDisabled {
					depCount += dp.Value
				}
			}
		}
	}
	assert.Equal(t, int64(1), depCount, "dependency_disabled metric must be recorded once while hub.lifecycle_events remains off")
}

func TestLifecycleAnalyticsExport_StorageUnavailableTrimsQueue(t *testing.T) {
	ctx := context.Background()
	srv, _, projectID, _, _ := lifecycleTestServer(t, true)
	srv.SetStorage(nil)

	reader := sdkmetric.NewManualReader()
	mp := sdkmetric.NewMeterProvider(sdkmetric.WithReader(reader))
	metrics, err := analyticsexport.NewMetrics(mp.Meter("test"))
	require.NoError(t, err)

	dq, ok := srv.store.(store.DurableQueueStore)
	require.True(t, ok)

	stream := analyticsexport.NewLifecycleEventsStream(
		dq,
		analyticsexport.WithLifecycleMaxRows(3),
		analyticsexport.WithLifecycleClock(srv.store.DBNow),
		analyticsexport.WithLifecycleMetrics(metrics),
	)
	srv.mu.Lock()
	srv.analyticsExportMetrics = metrics
	srv.analyticsLifecycleStream = stream
	srv.mu.Unlock()

	setLifecycleExportExperimentsForTest(t, srv, true, true)

	now := time.Now().UTC().Truncate(time.Second)
	for i := 0; i < 5; i++ {
		id := "ev-nostore-" + uuid.NewString()
		_, err := dq.EnqueueDurableItem(ctx, nil, store.DurableQueueRow{
			Kind:          store.DurableQueueKindAnalyticsLifecycleExport,
			DedupKey:      id,
			ProjectID:     projectID,
			Payload:       []byte(`{"schema_version":1,"event_type":"agent.lifecycle","event_id":"` + id + `","transition":"created"}`),
			CreatedAt:     now.Add(-time.Duration(5-i) * time.Second),
			NotBefore:     now.Add(-time.Duration(5-i) * time.Second),
			NextAttemptAt: now.Add(-time.Duration(5-i) * time.Second),
		})
		require.NoError(t, err)
	}

	// One handler tick with storage == nil must still invoke Maintain and trim
	// overflow items down to MaxRows (3) while recording dropped_total{reason="overflow"}.
	srv.analyticsExportHandler()(ctx)

	stats, err := dq.DurableQueueStats(ctx, store.DurableQueueKindAnalyticsLifecycleExport, "", now)
	require.NoError(t, err)
	assert.LessOrEqual(t, stats.Pending, int64(3), "storage-unavailable tick must trim queue to MaxRows")

	var rm metricdata.ResourceMetrics
	require.NoError(t, reader.Collect(ctx, &rm))

	var overflowDropped int64
	for _, sm := range rm.ScopeMetrics {
		for _, m := range sm.Metrics {
			if m.Name != analyticsexport.MetricDroppedTotal {
				continue
			}
			sum, ok := m.Data.(metricdata.Sum[int64])
			if !ok {
				continue
			}
			for _, dp := range sum.DataPoints {
				sVal, _ := dp.Attributes.Value("stream")
				rVal, _ := dp.Attributes.Value("reason")
				if sVal.AsString() == analyticsexport.StreamLifecycleEvents && rVal.AsString() == analyticsexport.DropReasonOverflow {
					overflowDropped += dp.Value
				}
			}
		}
	}
	assert.Equal(t, int64(2), overflowDropped, "storage-unavailable trim must record dropped_total{reason=overflow}")
}

func TestAnalyticsExport_MessageEventsProductionWiring(t *testing.T) {
	ctx := context.Background()
	srv, st := testServer(t)

	localDir := filepath.Join(t.TempDir(), "gcs")
	localStor, err := storage.NewLocal(storage.Config{Provider: storage.ProviderLocal, LocalPath: localDir, Bucket: "local-test-bucket"})
	require.NoError(t, err)
	t.Cleanup(func() { _ = localStor.Close() })
	srv.mu.Lock()
	srv.hubID = "hub-p1a-wire"
	srv.storage = localStor
	srv.mu.Unlock()

	setLifecycleExportExperimentsForTest(t, srv, false, true)

	// 1. AnalyticsExporter() must register StreamMessageEvents.
	exp := srv.AnalyticsExporter()
	require.NotNil(t, exp)
	rep := exp.RunTick(ctx, analyticsexport.DefaultConfig())
	foundMsgStream := false
	for _, sr := range rep.Streams {
		if sr.Stream == analyticsexport.StreamMessageEvents {
			foundMsgStream = true
			break
		}
	}
	assert.True(t, foundMsgStream, "AnalyticsExporter() must register message_events stream")

	// 2. wireMessageExportGuard wires the real MessageEventsStream onto
	// chatRetentionSweeper; when experiment is on, an unexported expired row
	// is held, and when experiment is off, it is purged normally.
	proj := &store.Project{ID: uuid.NewString(), Name: "p1a-proj", Slug: "p1a-proj"}
	require.NoError(t, st.CreateProject(ctx, proj))

	now := time.Now().UTC()
	cutoff := now.Add(-7 * 24 * time.Hour)
	expiredTS := cutoff.Add(-2 * time.Hour) // 2h past expiry (<7d max-hold cap)

	msgID := uuid.NewString()
	require.NoError(t, st.CreateMessage(ctx, &store.Message{
		ID:            msgID,
		ProjectID:     proj.ID,
		Sender:        "user:alice@example.com",
		Recipient:     "agent:worker-1",
		Msg:           "unexported failed msg",
		Type:          "instruction",
		DispatchState: store.MessageDispatchFailed,
		CreatedAt:     expiredTS,
	}))

	// Put cursor behind expiredTS so the row is unexported.
	msStore, ok := st.(store.MessageAnalyticsExportStore)
	require.True(t, ok)
	require.NoError(t, msStore.SaveMessageAnalyticsExportState(ctx, &store.MessageAnalyticsExportState{
		Cursor: &store.MessageExportCursor{CreatedAt: expiredTS.Add(-time.Hour)},
	}))

	// Use the fake chat retention store on a real sweeper wired via wireMessageExportGuard.
	h := newChatRetentionUnitHarness()
	h.st.add(msgID, expiredTS, proj.ID, store.MessageDispatchFailed)
	wireMessageExportGuard(srv, h.sw)
	require.NotNil(t, h.sw.messageExportCursor, "wireMessageExportGuard must attach MessageEventsStream")

	// Experiment ON: held back (0 purged).
	res, err := h.sw.PurgeFailed(ctx, cutoff, chatRetentionTestConfig(nil))
	require.NoError(t, err)
	assert.Zero(t, res.Total().Failed, "experiment ON must hold unexported expired message")
	assert.Len(t, h.st.msgs, 1)

	// Doctor attention reports degraded warning for the >1h hold.
	att := messageExportHoldAttention(ctx, srv, now)
	require.NotNil(t, att, "doctor must report warning when unexported expired message is held >1h")
	assert.Equal(t, HealthAttentionWarning, att.Severity)

	// Experiment OFF: purges normally.
	setLifecycleExportExperimentsForTest(t, srv, false, false)
	res, err = h.sw.PurgeFailed(ctx, cutoff, chatRetentionTestConfig(nil))
	require.NoError(t, err)
	assert.Equal(t, int64(1), res.Total().Failed, "experiment OFF must purge expired message normally")
	assert.Empty(t, h.st.msgs)
}
