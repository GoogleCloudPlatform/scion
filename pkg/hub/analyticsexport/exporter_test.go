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

	// Seed 5 events:
	// - 3 eligible before lag (receivedAt = baseNow - 10m, 2 of them sharing equal receivedAt)
	// - 1 eligible before lag (receivedAt = baseNow - 5m)
	// - 1 inside 2m lag window (receivedAt = baseNow - 30s) -> must NOT export until clock advances
	seedUsageEventRow(t, client, cs, "hub-test", projectID, agentID, runID, "evt-1", baseNow.Add(-24*time.Hour), baseNow.Add(-10*time.Minute), 101)
	seedUsageEventRow(t, client, cs, "hub-test", projectID, agentID, runID, "evt-2", baseNow.Add(-24*time.Hour), baseNow.Add(-10*time.Minute), 102)
	seedUsageEventRow(t, client, cs, "hub-test", projectID, agentID, runID, "evt-3", baseNow.Add(-24*time.Hour), baseNow.Add(-9*time.Minute), 103)
	seedUsageEventRow(t, client, cs, "hub-test", projectID, agentID, runID, "evt-4", baseNow.Add(-24*time.Hour), baseNow.Add(-5*time.Minute), 104)
	seedUsageEventRow(t, client, cs, "hub-test", projectID, agentID, runID, "evt-5-lagged", baseNow.Add(-2*time.Minute), baseNow.Add(-30*time.Second), 105)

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
		TickInterval: 5 * time.Minute,
		BatchSize:    2,
		LagWindow:    2 * time.Minute,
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

	// 3. Immediate tick before TickInterval elapses is skipped.
	currentNow = currentNow.Add(time.Minute)
	repSkip := exp.RunTick(ctx, cfg)
	require.Len(t, repSkip.Streams, 1)
	assert.True(t, repSkip.Streams[0].Skipped)
	assert.Equal(t, "tick_interval_not_elapsed", repSkip.Streams[0].SkippedReason)

	// 4. Simulate Hub restart: brand-new Exporter + UsageEventsStream on same DB & storage.
	// Advance clock by 5m (now = baseNow + 6m) so TickInterval has elapsed AND evt-5-lagged is now eligible!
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

	// Batch 3 (after another 5m) exports evt-5-lagged.
	currentNow = currentNow.Add(5 * time.Minute)
	rep3 := restartedExp.RunTick(ctx, cfg)
	require.NoError(t, rep3.Streams[0].Err)
	assert.Equal(t, 1, rep3.Streams[0].RowsExported)
	recs3 := readGzipNDJSON(t, localStore, rep3.Streams[0].ObjectPath)
	require.Len(t, recs3, 1)
	assert.Equal(t, "evt-5-lagged", recs3[0].EventID)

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
