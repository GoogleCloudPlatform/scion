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

package analyticsexport_test

import (
	"bufio"
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json"
	"errors"
	"io"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	sdkmetric "go.opentelemetry.io/otel/sdk/metric"
	"go.opentelemetry.io/otel/sdk/metric/metricdata"

	"github.com/GoogleCloudPlatform/scion/pkg/ent"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/analyticsexport"
	"github.com/GoogleCloudPlatform/scion/pkg/storage"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/GoogleCloudPlatform/scion/pkg/store/entadapter"
	"github.com/GoogleCloudPlatform/scion/pkg/store/enttest"
	"github.com/GoogleCloudPlatform/scion/pkg/telemetrycontract"
)

// failingUploadStorage wraps a storage.Storage and optionally fails Upload.
type failingUploadStorage struct {
	storage.Storage
	failNext atomic.Bool
	err      error
}

func (f *failingUploadStorage) Upload(ctx context.Context, objectPath string, reader io.Reader, opts storage.UploadOptions) (*storage.Object, error) {
	if f.failNext.Load() {
		return nil, f.err
	}
	return f.Storage.Upload(ctx, objectPath, reader, opts)
}

func seedUsageEventRow(t *testing.T, client *ent.Client, cs *entadapter.CompositeStore, hubID, projectID, agentID, runID, eventID string, eventTS, receivedAt time.Time, input int64) {
	t.Helper()
	ctx := context.Background()
	_, err := client.UsageEvent.Create().
		SetHubID(hubID).
		SetEventID(eventID).
		SetRunID(runID).
		SetProjectID(projectID).
		SetAgentID(agentID).
		SetHarness("claude").
		SetModel("claude-sonnet-4-6").
		SetModelSource(telemetrycontract.ModelSourceEvent).
		SetUsageSource(store.UsageSourceNative).
		SetStatus(telemetrycontract.StatusSuccess).
		SetCalls(1).
		SetInput(input).
		SetTokenStatus(telemetrycontract.TokenStatusReported).
		SetEventTs(eventTS).
		SetReceivedAt(receivedAt).
		Save(ctx)
	require.NoError(t, err)
	_ = cs
}

func seedExportFixture(t *testing.T) (*ent.Client, *entadapter.CompositeStore, string, string, string) {
	t.Helper()
	ctx := context.Background()
	client := enttest.NewClient(t)
	cs := entadapter.NewCompositeStore(client)
	t.Cleanup(func() { _ = cs.Close() })

	projectID := uuid.NewString()
	require.NoError(t, cs.CreateProject(ctx, &store.Project{
		ID:   projectID,
		Name: "analytics-export-test",
		Slug: "analytics-export-test-" + projectID[:8],
	}))
	agentID := uuid.NewString()
	runID := "run-" + uuid.NewString()
	_, err := cs.EnsureRunAttribution(ctx, &store.RunAttribution{
		RunID:      runID,
		Generation: 1,
		HubID:      "hub-test",
		ProjectID:  projectID,
		AgentID:    agentID,
		Harness:    "claude",
	})
	require.NoError(t, err)
	return client, cs, projectID, agentID, runID
}

func readGzipNDJSON(t *testing.T, st storage.Storage, objectPath string) []telemetrycontract.UsageExportRecordV1 {
	t.Helper()
	rc, _, err := st.Download(context.Background(), objectPath)
	require.NoError(t, err)
	defer func() { _ = rc.Close() }()

	gz, err := gzip.NewReader(rc)
	require.NoError(t, err)
	defer func() { _ = gz.Close() }()

	var out []telemetrycontract.UsageExportRecordV1
	scanner := bufio.NewScanner(gz)
	for scanner.Scan() {
		line := bytes.TrimSpace(scanner.Bytes())
		if len(line) == 0 {
			continue
		}
		var rec telemetrycontract.UsageExportRecordV1
		require.NoError(t, json.Unmarshal(line, &rec))
		out = append(out, rec)
	}
	require.NoError(t, scanner.Err())
	return out
}

func TestExporter_LocalStorage_EndToEnd_RestartNoOverwriteAndMetrics(t *testing.T) {
	ctx := context.Background()
	client, cs, projectID, agentID, runID := seedExportFixture(t)

	localDir := t.TempDir()
	localStore, err := storage.NewLocal(storage.Config{
		Provider:  storage.ProviderLocal,
		LocalPath: localDir,
		Bucket:    "local-test-bucket",
	})
	require.NoError(t, err)
	t.Cleanup(func() { _ = localStore.Close() })

	wrappedStore := &failingUploadStorage{
		Storage: localStore,
		err:     errors.New("injected storage outage"),
	}

	// Clock starts relative to wall clock (never hardcoded calendar date compared against time.Now()).
	baseNow := time.Now().UTC().Truncate(time.Second)
	currentNow := baseNow
	clock := func(context.Context) (time.Time, error) { return currentNow, nil }

	// Seed 5 events (BatchSize=2 with MaxBatchesPerTick=1 below tests restart
	// paging across ticks; lag window enforcement is verified directly by
	// TestUsageEventsStream_LagWindowEnforced).
	seedUsageEventRow(t, client, cs, "hub-test", projectID, agentID, runID, "evt-1", baseNow.Add(-24*time.Hour), baseNow.Add(-10*time.Minute), 101)
	seedUsageEventRow(t, client, cs, "hub-test", projectID, agentID, runID, "evt-2", baseNow.Add(-24*time.Hour), baseNow.Add(-10*time.Minute), 102)
	seedUsageEventRow(t, client, cs, "hub-test", projectID, agentID, runID, "evt-3", baseNow.Add(-24*time.Hour), baseNow.Add(-9*time.Minute), 103)
	seedUsageEventRow(t, client, cs, "hub-test", projectID, agentID, runID, "evt-4", baseNow.Add(-24*time.Hour), baseNow.Add(-5*time.Minute), 104)
	seedUsageEventRow(t, client, cs, "hub-test", projectID, agentID, runID, "evt-5", baseNow.Add(-2*time.Minute), baseNow.Add(-30*time.Second), 105)

	reader := sdkmetric.NewManualReader()
	mp := sdkmetric.NewMeterProvider(sdkmetric.WithReader(reader))
	metrics, err := analyticsexport.NewMetrics(mp.Meter("test"))
	require.NoError(t, err)

	usageStream := analyticsexport.NewUsageEventsStream(cs)
	exp, err := analyticsexport.NewExporter("hub-test", wrappedStore,
		analyticsexport.WithClock(clock),
		analyticsexport.WithMetrics(metrics),
	)
	require.NoError(t, err)
	exp.RegisterStream(usageStream)

	cfg := analyticsexport.Config{
		TickInterval:      5 * time.Minute,
		BatchSize:         2,
		LagWindow:         2 * time.Minute,
		MaxBatchesPerTick: 1,
	}

	// 1. Storage write failure must NOT advance cursor and must record failure metric.
	wrappedStore.failNext.Store(true)
	repFail := exp.RunTick(ctx, cfg)
	require.Len(t, repFail.Streams, 1)
	require.Error(t, repFail.Streams[0].Err)
	assert.Equal(t, analyticsexport.StageWrite, repFail.Streams[0].Stage)

	curAfterFail, err := usageStream.UsageExportCursor(ctx)
	require.NoError(t, err)
	assert.Nil(t, curAfterFail, "cursor must not advance when object write fails")

	// 2. Clear failure: batch 1 exports evt-1 and evt-2 (equal received_at tie).
	wrappedStore.failNext.Store(false)
	rep1 := exp.RunTick(ctx, cfg)
	require.Len(t, rep1.Streams, 1)
	require.NoError(t, rep1.Streams[0].Err)
	assert.Equal(t, 2, rep1.Streams[0].RowsExported)

	objPath1 := rep1.Streams[0].ObjectPath
	expectedPrefix := "hub-test/analytics/v1/usage_events/dt=" + baseNow.UTC().Format("2006-01-02") + "/"
	assert.True(t, strings.HasPrefix(objPath1, expectedPrefix), "object path %q must start with %q (write date, not event date)", objPath1, expectedPrefix)
	assert.True(t, strings.HasSuffix(objPath1, ".jsonl.gz"))
	ulidPart := strings.TrimSuffix(filepath.Base(objPath1), ".jsonl.gz")
	assert.True(t, analyticsexport.IsValidULID(ulidPart), "basename %q must be a valid ULID", ulidPart)

	recs1 := readGzipNDJSON(t, localStore, objPath1)
	require.Len(t, recs1, 2)
	assert.Equal(t, "evt-1", recs1[0].EventID)
	assert.Equal(t, "evt-2", recs1[1].EventID)
	assert.Equal(t, 1, recs1[0].SchemaVersion)

	// 3. Simulate Hub restart: brand-new Exporter + UsageEventsStream on same DB & storage.
	// Advance clock by 6m (now = baseNow + 6m) so TickInterval has elapsed AND evt-5 is eligible.
	currentNow = baseNow.Add(6 * time.Minute)
	restartedStream := analyticsexport.NewUsageEventsStream(cs)
	restartedExp, err := analyticsexport.NewExporter("hub-test", localStore,
		analyticsexport.WithClock(clock),
		analyticsexport.WithMetrics(metrics),
	)
	require.NoError(t, err)
	restartedExp.RegisterStream(restartedStream)

	// Batch 2 exports evt-3 and evt-4.
	rep2 := restartedExp.RunTick(ctx, cfg)
	require.NoError(t, rep2.Streams[0].Err)
	assert.Equal(t, 2, rep2.Streams[0].RowsExported)
	recs2 := readGzipNDJSON(t, localStore, rep2.Streams[0].ObjectPath)
	require.Len(t, recs2, 2)
	assert.Equal(t, "evt-3", recs2[0].EventID)
	assert.Equal(t, "evt-4", recs2[1].EventID)

	// Batch 3 exports evt-5 (partial batch -> returns to steady state).
	currentNow = currentNow.Add(5 * time.Minute)
	rep3 := restartedExp.RunTick(ctx, cfg)
	require.NoError(t, rep3.Streams[0].Err)
	assert.Equal(t, 1, rep3.Streams[0].RowsExported)
	recs3 := readGzipNDJSON(t, localStore, rep3.Streams[0].ObjectPath)
	require.Len(t, recs3, 1)
	assert.Equal(t, "evt-5", recs3[0].EventID)

	// Immediate tick before TickInterval elapses at steady state is skipped.
	currentNow = currentNow.Add(time.Minute)
	repSkip := restartedExp.RunTick(ctx, cfg)
	require.Len(t, repSkip.Streams, 1)
	assert.True(t, repSkip.Streams[0].Skipped)
	assert.Equal(t, "tick_interval_not_elapsed", repSkip.Streams[0].SkippedReason)

	// Batch 4 (caught up): empty batch writes NO object.
	currentNow = currentNow.Add(5 * time.Minute)
	repEmpty := restartedExp.RunTick(ctx, cfg)
	require.NoError(t, repEmpty.Streams[0].Err)
	assert.True(t, repEmpty.Streams[0].Skipped)
	assert.Equal(t, "empty_batch", repEmpty.Streams[0].SkippedReason)
	assert.Empty(t, repEmpty.Streams[0].ObjectPath)

	listed, err := localStore.List(ctx, storage.ListOptions{Prefix: "hub-test/analytics/v1/usage_events/"})
	require.NoError(t, err)
	assert.Len(t, listed.Objects, 3, "empty tick must not write any object")

	// 5. No-overwrite test: colliding ULID must fail with ErrPreconditionFailed and leave existing object intact.
	// Seed evt-6-collide after the cursor (baseNow - 30s) and <= baseNow so it is eligible at baseNow.
	fixedULID := ulidPart // collides with objPath1 on the same UTC date!
	collideExp, err := analyticsexport.NewExporter("hub-test", localStore,
		analyticsexport.WithClock(func(context.Context) (time.Time, error) { return baseNow, nil }),
		analyticsexport.WithULIDGenerator(func(time.Time) (string, error) { return fixedULID, nil }),
	)
	require.NoError(t, err)
	collideExp.RegisterStream(restartedStream)
	seedUsageEventRow(t, client, cs, "hub-test", projectID, agentID, runID, "evt-6-collide", baseNow.Add(-time.Hour), baseNow.Add(-10*time.Second), 106)
	repCollide := collideExp.RunTick(ctx, analyticsexport.Config{BatchSize: 10, LagWindow: 0, TickInterval: 0})
	require.ErrorIs(t, repCollide.Streams[0].Err, storage.ErrPreconditionFailed)
	assert.Equal(t, analyticsexport.StageWrite, repCollide.Streams[0].Stage)

	// Existing object at objPath1 must be unmodified.
	recs1After := readGzipNDJSON(t, localStore, objPath1)
	assert.Equal(t, recs1, recs1After, "no-overwrite must preserve existing object content")

	// 6. Verify OTel metrics were recorded.
	var rm metricdata.ResourceMetrics
	require.NoError(t, reader.Collect(ctx, &rm))
	found := map[string]bool{}
	for _, sm := range rm.ScopeMetrics {
		for _, m := range sm.Metrics {
			found[m.Name] = true
		}
	}
	assert.True(t, found[analyticsexport.MetricRowsTotal], "missing rows_total metric")
	assert.True(t, found[analyticsexport.MetricObjectsTotal], "missing objects_total metric")
	assert.True(t, found[analyticsexport.MetricFailuresTotal], "missing failures_total metric")
	assert.True(t, found[analyticsexport.MetricLagSeconds], "missing lag_seconds metric")
}

// fakeSecondStream verifies that additional streams (such as lifecycle_events)
// plug cleanly into Exporter without modifying the framework.
type fakeSecondStream struct {
	name   string
	rows   [][]byte
	acked  bool
	served bool
}

func (f *fakeSecondStream) Name() string { return f.name }

func (f *fakeSecondStream) NextBatch(_ context.Context, _ time.Time, _ analyticsexport.Config) (analyticsexport.Batch, error) {
	if f.served {
		return analyticsexport.Batch{}, nil
	}
	return analyticsexport.Batch{
		Rows: f.rows,
		Ack: func(_ context.Context, _ analyticsexport.WriteResult) error {
			f.acked = true
			f.served = true
			return nil
		},
	}, nil
}

func (f *fakeSecondStream) UnexportedLag(_ context.Context, _ time.Time) (time.Duration, error) {
	return 0, nil
}

func TestExporter_PluggableSecondStream(t *testing.T) {
	ctx := context.Background()
	localStore, err := storage.NewLocal(storage.Config{
		Provider:  storage.ProviderLocal,
		LocalPath: t.TempDir(),
	})
	require.NoError(t, err)
	t.Cleanup(func() { _ = localStore.Close() })

	exp, err := analyticsexport.NewExporter("hub-plug", localStore)
	require.NoError(t, err)

	second := &fakeSecondStream{
		name: "lifecycle_events",
		rows: [][]byte{[]byte(`{"event_type":"agent.lifecycle","event_id":"lc-1"}`)},
	}
	exp.RegisterStream(second)

	rep := exp.RunTick(ctx, analyticsexport.Config{BatchSize: 100})
	require.Len(t, rep.Streams, 1)
	require.NoError(t, rep.Streams[0].Err)
	assert.True(t, second.acked)
	assert.Contains(t, rep.Streams[0].ObjectPath, "hub-plug/analytics/v1/lifecycle_events/dt=")
}

// TestUsageEventsStream_LagWindowEnforced pins the commit-order lag window on
// UsageEventsStream with BatchSize larger than all seeded rows so dropping,
// zeroing, or sign-flipping cfg.LagWindow fails immediately.
func TestUsageEventsStream_LagWindowEnforced(t *testing.T) {
	ctx := context.Background()
	client, cs, projectID, agentID, runID := seedExportFixture(t)

	localStore, err := storage.NewLocal(storage.Config{
		Provider:  storage.ProviderLocal,
		LocalPath: t.TempDir(),
	})
	require.NoError(t, err)
	t.Cleanup(func() { _ = localStore.Close() })

	baseNow := time.Now().UTC().Truncate(time.Second)
	currentNow := baseNow

	// 4 eligible rows (received_at <= baseNow - 2m), 1 lagged row (baseNow - 30s),
	// and 1 future-skewed row (baseNow + 30s). BatchSize=10 fits all 6 rows.
	seedUsageEventRow(t, client, cs, "hub-lag", projectID, agentID, runID, "evt-1", baseNow.Add(-10*time.Minute), baseNow.Add(-10*time.Minute), 1)
	seedUsageEventRow(t, client, cs, "hub-lag", projectID, agentID, runID, "evt-2", baseNow.Add(-5*time.Minute), baseNow.Add(-5*time.Minute), 2)
	seedUsageEventRow(t, client, cs, "hub-lag", projectID, agentID, runID, "evt-3", baseNow.Add(-3*time.Minute), baseNow.Add(-3*time.Minute), 3)
	seedUsageEventRow(t, client, cs, "hub-lag", projectID, agentID, runID, "evt-4-boundary", baseNow.Add(-2*time.Minute), baseNow.Add(-2*time.Minute), 4)
	seedUsageEventRow(t, client, cs, "hub-lag", projectID, agentID, runID, "evt-5-lagged", baseNow.Add(-30*time.Second), baseNow.Add(-30*time.Second), 5)
	seedUsageEventRow(t, client, cs, "hub-lag", projectID, agentID, runID, "evt-6-future", baseNow.Add(30*time.Second), baseNow.Add(30*time.Second), 6)

	exp, err := analyticsexport.NewExporter("hub-lag", localStore,
		analyticsexport.WithClock(func(context.Context) (time.Time, error) { return currentNow, nil }),
	)
	require.NoError(t, err)
	exp.RegisterStream(analyticsexport.NewUsageEventsStream(cs))

	cfg := analyticsexport.Config{
		TickInterval: 0,
		BatchSize:    10,
		LagWindow:    2 * time.Minute,
	}

	// Tick 1 at baseNow: MUST export only evt-1..evt-4, holding back evt-5-lagged and evt-6-future.
	rep1 := exp.RunTick(ctx, cfg)
	require.Len(t, rep1.Streams, 1)
	require.NoError(t, rep1.Streams[0].Err)
	assert.Equal(t, 4, rep1.Streams[0].RowsExported)
	recs1 := readGzipNDJSON(t, localStore, rep1.Streams[0].ObjectPath)
	require.Len(t, recs1, 4)
	assert.Equal(t, []string{"evt-1", "evt-2", "evt-3", "evt-4-boundary"}, []string{
		recs1[0].EventID, recs1[1].EventID, recs1[2].EventID, recs1[3].EventID,
	})

	// Tick 2 at baseNow + 90s: evt-5-lagged is now exactly 2m old (eligible); evt-6-future still held back.
	currentNow = baseNow.Add(90 * time.Second)
	rep2 := exp.RunTick(ctx, cfg)
	require.NoError(t, rep2.Streams[0].Err)
	assert.Equal(t, 1, rep2.Streams[0].RowsExported)
	recs2 := readGzipNDJSON(t, localStore, rep2.Streams[0].ObjectPath)
	require.Len(t, recs2, 1)
	assert.Equal(t, "evt-5-lagged", recs2[0].EventID)

	// Tick 3 at baseNow + 150s: evt-6-future is now 2m old and exported.
	currentNow = baseNow.Add(150 * time.Second)
	rep3 := exp.RunTick(ctx, cfg)
	require.NoError(t, rep3.Streams[0].Err)
	assert.Equal(t, 1, rep3.Streams[0].RowsExported)
	recs3 := readGzipNDJSON(t, localStore, rep3.Streams[0].ObjectPath)
	require.Len(t, recs3, 1)
	assert.Equal(t, "evt-6-future", recs3[0].EventID)
}

func TestExporter_CatchUpModeDrainsBacklogAndReturnsToSteadyState(t *testing.T) {
	ctx := context.Background()
	client, cs, projectID, agentID, runID := seedExportFixture(t)

	localStore, err := storage.NewLocal(storage.Config{
		Provider:  storage.ProviderLocal,
		LocalPath: t.TempDir(),
	})
	require.NoError(t, err)
	t.Cleanup(func() { _ = localStore.Close() })

	baseNow := time.Now().UTC().Truncate(time.Second)
	currentNow := baseNow

	for i := 1; i <= 7; i++ {
		seedUsageEventRow(t, client, cs, "hub-cu", projectID, agentID, runID,
			"evt-"+string(rune('0'+i)),
			baseNow.Add(-20*time.Minute),
			baseNow.Add(-15*time.Minute+time.Duration(i)*time.Second),
			int64(i))
	}

	exp, err := analyticsexport.NewExporter("hub-cu", localStore,
		analyticsexport.WithClock(func(context.Context) (time.Time, error) { return currentNow, nil }),
	)
	require.NoError(t, err)
	exp.RegisterStream(analyticsexport.NewUsageEventsStream(cs))

	cfg := analyticsexport.Config{
		TickInterval:      5 * time.Minute,
		BatchSize:         2,
		LagWindow:         30 * time.Second,
		MaxBatchesPerTick: 2,
	}

	// Tick 1: drains 2 full batches (4 rows, 2 objects), hits MaxBatchesPerTick cap -> CatchingUp=true.
	rep1 := exp.RunTick(ctx, cfg)
	require.NoError(t, rep1.Streams[0].Err)
	assert.Equal(t, 2, rep1.Streams[0].BatchesExported)
	assert.Equal(t, 4, rep1.Streams[0].RowsExported)
	assert.True(t, rep1.Streams[0].CatchingUp)

	// Tick 2 only 1m later (< 5m TickInterval): bypasses TickInterval because CatchingUp=true.
	// Drains batch 3 (2 rows, full) + batch 4 (1 row, partial -> caught up!).
	currentNow = currentNow.Add(time.Minute)
	rep2 := exp.RunTick(ctx, cfg)
	require.NoError(t, rep2.Streams[0].Err)
	assert.False(t, rep2.Streams[0].Skipped)
	assert.Equal(t, 2, rep2.Streams[0].BatchesExported)
	assert.Equal(t, 3, rep2.Streams[0].RowsExported)

	// Tick 3 only 1m later (< 5m TickInterval): steady state resumed -> skipped!
	currentNow = currentNow.Add(time.Minute)
	rep3 := exp.RunTick(ctx, cfg)
	assert.True(t, rep3.Streams[0].Skipped)
	assert.Equal(t, "tick_interval_not_elapsed", rep3.Streams[0].SkippedReason)

	// All 7 rows exported across 4 objects.
	listed, err := localStore.List(ctx, storage.ListOptions{Prefix: "hub-cu/analytics/v1/usage_events/"})
	require.NoError(t, err)
	assert.Len(t, listed.Objects, 4)
}

func readGaugeValue(t *testing.T, reader *sdkmetric.ManualReader, metricName string) (float64, bool) {
	t.Helper()
	var rm metricdata.ResourceMetrics
	require.NoError(t, reader.Collect(context.Background(), &rm))
	for _, sm := range rm.ScopeMetrics {
		for _, m := range sm.Metrics {
			if m.Name != metricName {
				continue
			}
			g, ok := m.Data.(metricdata.Gauge[float64])
			if ok && len(g.DataPoints) > 0 {
				return g.DataPoints[0].Value, true
			}
		}
	}
	return 0, false
}

func TestExporter_LagGaugeGrowsUnderPersistentWriteFailure(t *testing.T) {
	ctx := context.Background()
	client, cs, projectID, agentID, runID := seedExportFixture(t)

	localStore, err := storage.NewLocal(storage.Config{
		Provider:  storage.ProviderLocal,
		LocalPath: t.TempDir(),
	})
	require.NoError(t, err)
	t.Cleanup(func() { _ = localStore.Close() })

	failingStore := &failingUploadStorage{
		Storage: localStore,
		err:     errors.New("persistent GCS outage"),
	}
	failingStore.failNext.Store(true)

	baseNow := time.Now().UTC().Truncate(time.Second)
	currentNow := baseNow
	seedUsageEventRow(t, client, cs, "hub-lagfail", projectID, agentID, runID, "evt-stuck", baseNow.Add(-10*time.Minute), baseNow.Add(-5*time.Minute), 42)

	reader := sdkmetric.NewManualReader()
	mp := sdkmetric.NewMeterProvider(sdkmetric.WithReader(reader))
	metrics, err := analyticsexport.NewMetrics(mp.Meter("test"))
	require.NoError(t, err)

	exp, err := analyticsexport.NewExporter("hub-lagfail", failingStore,
		analyticsexport.WithClock(func(context.Context) (time.Time, error) { return currentNow, nil }),
		analyticsexport.WithMetrics(metrics),
	)
	require.NoError(t, err)
	exp.RegisterStream(analyticsexport.NewUsageEventsStream(cs))

	cfg := analyticsexport.Config{BatchSize: 10, LagWindow: 30 * time.Second, TickInterval: 0}

	// Failure tick 1: lag should be 300s (5m).
	rep1 := exp.RunTick(ctx, cfg)
	require.Error(t, rep1.Streams[0].Err)
	assert.Equal(t, analyticsexport.StageWrite, rep1.Streams[0].Stage)
	lag1, ok := readGaugeValue(t, reader, analyticsexport.MetricLagSeconds)
	require.True(t, ok, "lag_seconds must be recorded on write failure")
	assert.InDelta(t, 300.0, lag1, 1.0)

	// Failure tick 2 (+3m): lag must grow to 480s (8m).
	currentNow = baseNow.Add(3 * time.Minute)
	rep2 := exp.RunTick(ctx, cfg)
	require.Error(t, rep2.Streams[0].Err)
	lag2, ok := readGaugeValue(t, reader, analyticsexport.MetricLagSeconds)
	require.True(t, ok)
	assert.InDelta(t, 480.0, lag2, 1.0)
	assert.Greater(t, lag2, lag1)
}

type releaseProbeStream struct {
	name          string
	rows          [][]byte
	ackErr        error
	ackCalls      int
	releaseCalls  int
	lastReleaseEr error
	done          bool
}

func (s *releaseProbeStream) Name() string { return s.name }

func (s *releaseProbeStream) NextBatch(_ context.Context, _ time.Time, _ analyticsexport.Config) (analyticsexport.Batch, error) {
	if s.done {
		return analyticsexport.Batch{}, nil
	}
	return analyticsexport.Batch{
		Rows: s.rows,
		Ack: func(_ context.Context, _ analyticsexport.WriteResult) error {
			s.ackCalls++
			if s.ackErr != nil {
				return s.ackErr
			}
			s.done = true
			return nil
		},
		Release: func(_ context.Context, err error) {
			s.releaseCalls++
			s.lastReleaseEr = err
		},
	}, nil
}

func (s *releaseProbeStream) UnexportedLag(_ context.Context, _ time.Time) (time.Duration, error) {
	return 0, nil
}

func TestExporter_BatchReleaseAndStageAckAtLeastOnce(t *testing.T) {
	ctx := context.Background()

	t.Run("encode failure calls Release and skips Ack", func(t *testing.T) {
		localStore, err := storage.NewLocal(storage.Config{Provider: storage.ProviderLocal, LocalPath: t.TempDir()})
		require.NoError(t, err)
		t.Cleanup(func() { _ = localStore.Close() })

		st := &releaseProbeStream{name: "lifecycle_events", rows: [][]byte{[]byte("bad\nrow")}}
		exp, err := analyticsexport.NewExporter("hub-rel", localStore)
		require.NoError(t, err)
		exp.RegisterStream(st)

		rep := exp.RunTick(ctx, analyticsexport.Config{BatchSize: 10})
		require.Error(t, rep.Streams[0].Err)
		assert.Equal(t, analyticsexport.StageEncode, rep.Streams[0].Stage)
		assert.Equal(t, 0, st.ackCalls)
		assert.Equal(t, 1, st.releaseCalls)
		assert.Error(t, st.lastReleaseEr)
	})

	t.Run("write failure calls Release and skips Ack", func(t *testing.T) {
		localStore, err := storage.NewLocal(storage.Config{Provider: storage.ProviderLocal, LocalPath: t.TempDir()})
		require.NoError(t, err)
		t.Cleanup(func() { _ = localStore.Close() })

		failing := &failingUploadStorage{Storage: localStore, err: errors.New("write err")}
		failing.failNext.Store(true)

		st := &releaseProbeStream{name: "lifecycle_events", rows: [][]byte{[]byte(`{"id":"1"}`)}}
		exp, err := analyticsexport.NewExporter("hub-rel", failing)
		require.NoError(t, err)
		exp.RegisterStream(st)

		rep := exp.RunTick(ctx, analyticsexport.Config{BatchSize: 10})
		require.Error(t, rep.Streams[0].Err)
		assert.Equal(t, analyticsexport.StageWrite, rep.Streams[0].Stage)
		assert.Equal(t, 0, st.ackCalls)
		assert.Equal(t, 1, st.releaseCalls)
		assert.Error(t, st.lastReleaseEr)
	})

	t.Run("StageAck failure calls Release and next tick re-exports into a new object", func(t *testing.T) {
		localStore, err := storage.NewLocal(storage.Config{Provider: storage.ProviderLocal, LocalPath: t.TempDir()})
		require.NoError(t, err)
		t.Cleanup(func() { _ = localStore.Close() })

		st := &releaseProbeStream{
			name:   "lifecycle_events",
			rows:   [][]byte{[]byte(`{"event_id":"lc-ack-retry"}`)},
			ackErr: errors.New("db commit lost"),
		}
		exp, err := analyticsexport.NewExporter("hub-rel", localStore)
		require.NoError(t, err)
		exp.RegisterStream(st)

		// Tick 1: object written, Ack fails -> StageAck + Release called.
		rep1 := exp.RunTick(ctx, analyticsexport.Config{BatchSize: 10})
		require.Error(t, rep1.Streams[0].Err)
		assert.Equal(t, analyticsexport.StageAck, rep1.Streams[0].Stage)
		assert.NotEmpty(t, rep1.Streams[0].ObjectPath)
		assert.Equal(t, 1, st.ackCalls)
		assert.Equal(t, 1, st.releaseCalls)

		exists1, err := localStore.Exists(ctx, rep1.Streams[0].ObjectPath)
		require.NoError(t, err)
		assert.True(t, exists1, "first object must remain written before ack failed")

		// Tick 2: Ack succeeds -> re-exports into a NEW object, Release NOT called again.
		st.ackErr = nil
		rep2 := exp.RunTick(ctx, analyticsexport.Config{BatchSize: 10})
		require.NoError(t, rep2.Streams[0].Err)
		assert.Equal(t, 1, rep2.Streams[0].RowsExported)
		assert.NotEqual(t, rep1.Streams[0].ObjectPath, rep2.Streams[0].ObjectPath)
		assert.Equal(t, 2, st.ackCalls)
		assert.Equal(t, 1, st.releaseCalls, "Release must not be called on successful ack")
	})
}

type cancelAfterUploadStorage struct {
	storage.Storage
	cancel     context.CancelFunc
	failUpload bool
}

func (c *cancelAfterUploadStorage) Upload(ctx context.Context, objectPath string, reader io.Reader, opts storage.UploadOptions) (*storage.Object, error) {
	if c.failUpload {
		c.cancel()
		return nil, errors.New("upload failed at deadline")
	}
	obj, err := c.Storage.Upload(ctx, objectPath, reader, opts)
	c.cancel()
	return obj, err
}

func TestExporter_ShortTickBudgetSkipsAndDetachAckReleaseOnCancel(t *testing.T) {
	t.Run("short remaining deadline skips starting a new batch", func(t *testing.T) {
		localStore, err := storage.NewLocal(storage.Config{Provider: storage.ProviderLocal, LocalPath: t.TempDir()})
		require.NoError(t, err)
		t.Cleanup(func() { _ = localStore.Close() })

		st := &releaseProbeStream{name: "lifecycle_events", rows: [][]byte{[]byte(`{"id":"1"}`)}}
		exp, err := analyticsexport.NewExporter("hub-budget", localStore)
		require.NoError(t, err)
		exp.RegisterStream(st)

		shortCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()

		rep := exp.RunTick(shortCtx, analyticsexport.Config{BatchSize: 10})
		require.Len(t, rep.Streams, 1)
		assert.NoError(t, rep.Streams[0].Err)
		assert.True(t, rep.Streams[0].Skipped)
		assert.Equal(t, "insufficient_tick_budget", rep.Streams[0].SkippedReason)
		assert.Equal(t, 0, st.ackCalls)
	})

	t.Run("cancel after Upload still runs Ack with live detached context", func(t *testing.T) {
		localStore, err := storage.NewLocal(storage.Config{Provider: storage.ProviderLocal, LocalPath: t.TempDir()})
		require.NoError(t, err)
		t.Cleanup(func() { _ = localStore.Close() })

		tickCtx, cancel := context.WithCancel(context.Background())
		defer cancel()

		wrap := &cancelAfterUploadStorage{Storage: localStore, cancel: cancel}
		var ackCtxErr error
		var acked bool
		st := &ctxCheckStream{
			name: "lifecycle_events",
			rows: [][]byte{[]byte(`{"id":"ack-live"}`)},
			onAck: func(ctx context.Context) error {
				ackCtxErr = ctx.Err()
				acked = true
				return nil
			},
		}
		exp, err := analyticsexport.NewExporter("hub-cancel-ack", wrap)
		require.NoError(t, err)
		exp.RegisterStream(st)

		rep := exp.RunTick(tickCtx, analyticsexport.Config{BatchSize: 10})
		require.NoError(t, rep.Streams[0].Err)
		assert.True(t, acked, "Ack must still execute after Upload even when tick ctx was cancelled")
		assert.NoError(t, ackCtxErr, "Ack must receive a live detached context")
	})

	t.Run("cancel during failed Upload still runs Release with live detached context", func(t *testing.T) {
		localStore, err := storage.NewLocal(storage.Config{Provider: storage.ProviderLocal, LocalPath: t.TempDir()})
		require.NoError(t, err)
		t.Cleanup(func() { _ = localStore.Close() })

		tickCtx, cancel := context.WithCancel(context.Background())
		defer cancel()

		wrap := &cancelAfterUploadStorage{Storage: localStore, cancel: cancel, failUpload: true}
		var relCtxErr error
		var released bool
		st := &ctxCheckStream{
			name: "lifecycle_events",
			rows: [][]byte{[]byte(`{"id":"rel-live"}`)},
			onRelease: func(ctx context.Context, _ error) {
				relCtxErr = ctx.Err()
				released = true
			},
		}
		exp, err := analyticsexport.NewExporter("hub-cancel-rel", wrap)
		require.NoError(t, err)
		exp.RegisterStream(st)

		rep := exp.RunTick(tickCtx, analyticsexport.Config{BatchSize: 10})
		require.Error(t, rep.Streams[0].Err)
		assert.True(t, released, "Release must still execute when Upload fails after ctx cancel")
		assert.NoError(t, relCtxErr, "Release must receive a live detached context")
	})
}

type ctxCheckStream struct {
	name      string
	rows      [][]byte
	onAck     func(context.Context) error
	onRelease func(context.Context, error)
}

func (s *ctxCheckStream) Name() string { return s.name }
func (s *ctxCheckStream) NextBatch(_ context.Context, _ time.Time, _ analyticsexport.Config) (analyticsexport.Batch, error) {
	return analyticsexport.Batch{
		Rows: s.rows,
		Ack: func(ctx context.Context, _ analyticsexport.WriteResult) error {
			if s.onAck != nil {
				return s.onAck(ctx)
			}
			return nil
		},
		Release: s.onRelease,
	}, nil
}
func (s *ctxCheckStream) UnexportedLag(_ context.Context, _ time.Time) (time.Duration, error) {
	return 0, nil
}

func TestExporter_TickIntervalTolerance(t *testing.T) {
	ctx := context.Background()
	localStore, err := storage.NewLocal(storage.Config{Provider: storage.ProviderLocal, LocalPath: t.TempDir()})
	require.NoError(t, err)
	t.Cleanup(func() { _ = localStore.Close() })

	baseNow := time.Now().UTC().Truncate(time.Second)
	currentNow := baseNow

	st := &ctxCheckStream{name: "lifecycle_events", rows: [][]byte{[]byte(`{"id":"1"}`)}}
	exp, err := analyticsexport.NewExporter("hub-tol", localStore,
		analyticsexport.WithClock(func(context.Context) (time.Time, error) { return currentNow, nil }),
	)
	require.NoError(t, err)
	exp.RegisterStream(st)

	cfg := analyticsexport.Config{BatchSize: 10, TickInterval: 5 * time.Minute}

	// Tick 1 at baseNow runs (partial batch -> steady state).
	rep1 := exp.RunTick(ctx, cfg)
	require.NoError(t, rep1.Streams[0].Err)
	assert.Equal(t, 1, rep1.Streams[0].RowsExported)

	// 4m50s later (10s early, outside 5s tolerance): skipped.
	currentNow = baseNow.Add(4*time.Minute + 50*time.Second)
	rep2 := exp.RunTick(ctx, cfg)
	assert.True(t, rep2.Streams[0].Skipped)
	assert.Equal(t, "tick_interval_not_elapsed", rep2.Streams[0].SkippedReason)

	// 4m57s later (3s early, inside 5s tolerance): runs!
	currentNow = baseNow.Add(4*time.Minute + 57*time.Second)
	rep3 := exp.RunTick(ctx, cfg)
	require.NoError(t, rep3.Streams[0].Err)
	assert.False(t, rep3.Streams[0].Skipped)
	assert.Equal(t, 1, rep3.Streams[0].RowsExported)
}
