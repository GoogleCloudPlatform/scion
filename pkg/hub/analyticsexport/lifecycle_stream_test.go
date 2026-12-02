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
	"go.opentelemetry.io/otel/attribute"
	sdkmetric "go.opentelemetry.io/otel/sdk/metric"
	"go.opentelemetry.io/otel/sdk/metric/metricdata"

	"github.com/GoogleCloudPlatform/scion/pkg/hub/analyticsexport"
	"github.com/GoogleCloudPlatform/scion/pkg/storage"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/GoogleCloudPlatform/scion/pkg/store/entadapter"
	"github.com/GoogleCloudPlatform/scion/pkg/store/enttest"
)

// uploadProbeStorage invokes onUpload before delegating to the wrapped storage,
// allowing tests to assert queue state BEFORE/DURING the object write.
type uploadProbeStorage struct {
	storage.Storage
	onUpload func(objectPath string)
	failNext atomic.Bool
	failErr  error
}

func (s *uploadProbeStorage) Upload(ctx context.Context, objectPath string, reader io.Reader, opts storage.UploadOptions) (*storage.Object, error) {
	if s.onUpload != nil {
		s.onUpload(objectPath)
	}
	if s.failNext.Load() {
		return nil, s.failErr
	}
	return s.Storage.Upload(ctx, objectPath, reader, opts)
}

func readRawGzipLines(t *testing.T, st storage.Storage, objectPath string) [][]byte {
	t.Helper()
	rc, _, err := st.Download(context.Background(), objectPath)
	require.NoError(t, err)
	defer func() { _ = rc.Close() }()

	gz, err := gzip.NewReader(rc)
	require.NoError(t, err)
	defer func() { _ = gz.Close() }()

	var lines [][]byte
	sc := bufio.NewScanner(gz)
	sc.Buffer(make([]byte, 0, 64*1024), 4*1024*1024)
	for sc.Scan() {
		lines = append(lines, bytes.Clone(sc.Bytes()))
	}
	require.NoError(t, sc.Err())
	return lines
}

func newLifecycleTestStore(t *testing.T) *entadapter.CompositeStore {
	t.Helper()
	client := enttest.NewClient(t)
	cs := entadapter.NewCompositeStore(client)
	t.Cleanup(func() { _ = cs.Close() })
	return cs
}

func enqueueLifecycleItem(t *testing.T, cs *entadapter.CompositeStore, dedupKey, projectID string, payload []byte, createdAt time.Time) {
	t.Helper()
	_, err := cs.EnqueueDurableItem(context.Background(), nil, store.DurableQueueRow{
		Kind:          store.DurableQueueKindAnalyticsLifecycleExport,
		DedupKey:      dedupKey,
		ProjectID:     projectID,
		Payload:       payload,
		CreatedAt:     createdAt,
		NotBefore:     createdAt,
		NextAttemptAt: createdAt,
	})
	require.NoError(t, err)
}

func findMetricInt64Sum(rm metricdata.ResourceMetrics, name, stream, extraKey, extraVal string) (int64, bool) {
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
				sVal, sOK := dp.Attributes.Value("stream")
				if !sOK || sVal.AsString() != stream {
					continue
				}
				if extraKey != "" {
					eVal, eOK := dp.Attributes.Value(attribute.Key(extraKey))
					if !eOK || eVal.AsString() != extraVal {
						continue
					}
				}
				return dp.Value, true
			}
		}
	}
	return 0, false
}

func TestLifecycleStream_ExportPathVerbatimGzipAndAckAfterWrite(t *testing.T) {
	ctx := context.Background()
	cs := newLifecycleTestStore(t)

	localDir := filepath.Join(t.TempDir(), "gcs")
	localSt, err := storage.NewLocal(storage.Config{Provider: storage.ProviderLocal, LocalPath: localDir, Bucket: "local-test-bucket"})
	require.NoError(t, err)
	t.Cleanup(func() { _ = localSt.Close() })

	baseTime := time.Now().UTC().Truncate(time.Second)
	eventTime := baseTime.Add(-24 * time.Hour) // event date differs from export write date

	// Deliberately use non-alphabetical JSON key order to prove verbatim bytes
	// (no re-serialization that changes bytes or field order).
	line1 := []byte(`{"z_order":1,"schema_version":1,"event_type":"agent.lifecycle","event_id":"ev-1","transition":"created","agent_id":"a1"}`)
	line2 := []byte(`{"z_order":2,"schema_version":1,"event_type":"agent.lifecycle","event_id":"ev-2","transition":"started","agent_id":"a1"}`)
	enqueueLifecycleItem(t, cs, "ev-1", "proj-1", line1, eventTime)
	enqueueLifecycleItem(t, cs, "ev-2", "proj-1", line2, eventTime.Add(time.Second))

	var pendingDuringUpload int64 = -1
	probeSt := &uploadProbeStorage{
		Storage: localSt,
		onUpload: func(_ string) {
			st, err := cs.DurableQueueStats(ctx, store.DurableQueueKindAnalyticsLifecycleExport, "", baseTime)
			require.NoError(t, err)
			pendingDuringUpload = st.Pending
		},
	}

	reader := sdkmetric.NewManualReader()
	mp := sdkmetric.NewMeterProvider(sdkmetric.WithReader(reader))
	metrics, err := analyticsexport.NewMetrics(mp.Meter("test"))
	require.NoError(t, err)

	stream := analyticsexport.NewLifecycleEventsStream(
		cs,
		analyticsexport.WithLifecycleMetrics(metrics),
		analyticsexport.WithLifecycleRetryBackoff(0, 0),
	)
	exp, err := analyticsexport.NewExporter(
		"hub-alpha",
		probeSt,
		analyticsexport.WithClock(func(context.Context) (time.Time, error) { return baseTime, nil }),
		analyticsexport.WithULIDGenerator(func(time.Time) (string, error) { return "01J00000000000000000000001", nil }),
		analyticsexport.WithMetrics(metrics),
	)
	require.NoError(t, err)
	exp.RegisterStream(stream)

	cfg := analyticsexport.Config{TickInterval: 0, BatchSize: 100, MaxBatchesPerTick: 5}
	rep := exp.RunTick(ctx, cfg)
	require.Len(t, rep.Streams, 1)
	sr := rep.Streams[0]
	require.NoError(t, sr.Err)
	assert.Equal(t, analyticsexport.StreamLifecycleEvents, sr.Stream)
	assert.Equal(t, 2, sr.RowsExported)
	assert.Equal(t, 1, sr.BatchesExported)

	// Path layout: dt = UTC date of export write (baseTime), not eventTime.
	wantPath := "hub-alpha/analytics/v1/lifecycle_events/dt=" + baseTime.UTC().Format("2006-01-02") + "/01J00000000000000000000001.jsonl.gz"
	assert.Equal(t, wantPath, sr.ObjectPath)

	// Ack-after-write invariant: during Upload, both items must still be pending (not acked yet).
	assert.Equal(t, int64(2), pendingDuringUpload, "items must not be acked before object write succeeds")

	// After RunTick, both items are completed/deleted.
	stAfter, err := cs.DurableQueueStats(ctx, store.DurableQueueKindAnalyticsLifecycleExport, "", baseTime)
	require.NoError(t, err)
	assert.Zero(t, stAfter.Pending)

	// Gzip readability + verbatim lines.
	gotLines := readRawGzipLines(t, localSt, sr.ObjectPath)
	require.Len(t, gotLines, 2)
	assert.Equal(t, line1, gotLines[0], "line 1 must be exported verbatim")
	assert.Equal(t, line2, gotLines[1], "line 2 must be exported verbatim")

	// OTel metrics labeled with stream=lifecycle_events.
	var rm metricdata.ResourceMetrics
	require.NoError(t, reader.Collect(ctx, &rm))
	rowsVal, ok := findMetricInt64Sum(rm, analyticsexport.MetricRowsTotal, analyticsexport.StreamLifecycleEvents, "", "")
	assert.True(t, ok)
	assert.Equal(t, int64(2), rowsVal)
	objVal, ok := findMetricInt64Sum(rm, analyticsexport.MetricObjectsTotal, analyticsexport.StreamLifecycleEvents, "", "")
	assert.True(t, ok)
	assert.Equal(t, int64(1), objVal)
}

func TestLifecycleStream_RetryAfterWriteFailureAndRestartResume(t *testing.T) {
	ctx := context.Background()
	cs := newLifecycleTestStore(t)

	localDir := filepath.Join(t.TempDir(), "gcs")
	localSt, err := storage.NewLocal(storage.Config{Provider: storage.ProviderLocal, LocalPath: localDir, Bucket: "local-test-bucket"})
	require.NoError(t, err)
	t.Cleanup(func() { _ = localSt.Close() })

	now := time.Now().UTC().Truncate(time.Second)
	line := []byte(`{"schema_version":1,"event_type":"agent.lifecycle","event_id":"ev-retry","transition":"stopped"}`)
	enqueueLifecycleItem(t, cs, "ev-retry", "proj-1", line, now.Add(-time.Minute))

	probeSt := &uploadProbeStorage{
		Storage: localSt,
		failErr: errors.New("injected gcs 503"),
	}
	probeSt.failNext.Store(true)

	stream1 := analyticsexport.NewLifecycleEventsStream(
		cs,
		analyticsexport.WithLifecycleLeaseOwner("replica-1"),
		analyticsexport.WithLifecycleRetryBackoff(10*time.Second, time.Minute),
	)
	exp1, err := analyticsexport.NewExporter(
		"hub-alpha",
		probeSt,
		analyticsexport.WithClock(func(context.Context) (time.Time, error) { return now, nil }),
	)
	require.NoError(t, err)
	exp1.RegisterStream(stream1)

	cfg := analyticsexport.Config{TickInterval: 0, BatchSize: 100}
	rep1 := exp1.RunTick(ctx, cfg)
	require.Len(t, rep1.Streams, 1)
	require.Error(t, rep1.Streams[0].Err)
	assert.Equal(t, analyticsexport.StageWrite, rep1.Streams[0].Stage)

	// Item must still be in queue (released, not deleted).
	stMid, err := cs.DurableQueueStats(ctx, store.DurableQueueKindAnalyticsLifecycleExport, "", now)
	require.NoError(t, err)
	assert.Equal(t, int64(1), stMid.Pending)
	assert.Zero(t, stMid.Leased, "failed upload must release lease")

	// Simulate Hub restart: brand-new Exporter + LifecycleEventsStream (different owner),
	// after retry backoff has elapsed, with storage healthy again.
	probeSt.failNext.Store(false)
	later := now.Add(30 * time.Second)
	stream2 := analyticsexport.NewLifecycleEventsStream(
		cs,
		analyticsexport.WithLifecycleLeaseOwner("replica-2"),
		analyticsexport.WithLifecycleRetryBackoff(10*time.Second, time.Minute),
	)
	exp2, err := analyticsexport.NewExporter(
		"hub-alpha",
		probeSt,
		analyticsexport.WithClock(func(context.Context) (time.Time, error) { return later, nil }),
	)
	require.NoError(t, err)
	exp2.RegisterStream(stream2)

	rep2 := exp2.RunTick(ctx, cfg)
	require.Len(t, rep2.Streams, 1)
	require.NoError(t, rep2.Streams[0].Err)
	assert.Equal(t, 1, rep2.Streams[0].RowsExported)

	gotLines := readRawGzipLines(t, localSt, rep2.Streams[0].ObjectPath)
	require.Len(t, gotLines, 1)
	assert.Equal(t, line, gotLines[0])

	stAfter, err := cs.DurableQueueStats(ctx, store.DurableQueueKindAnalyticsLifecycleExport, "", later)
	require.NoError(t, err)
	assert.Zero(t, stAfter.Pending)
}

func TestLifecycleStream_UnknownTransitionPassthrough(t *testing.T) {
	ctx := context.Background()
	cs := newLifecycleTestStore(t)

	localDir := filepath.Join(t.TempDir(), "gcs")
	localSt, err := storage.NewLocal(storage.Config{Provider: storage.ProviderLocal, LocalPath: localDir, Bucket: "local-test-bucket"})
	require.NoError(t, err)
	t.Cleanup(func() { _ = localSt.Close() })

	now := time.Now().UTC().Truncate(time.Second)
	// Future additive transitions unknown to this binary's closed enum must
	// export verbatim without failing validation.
	activityLine := []byte(`{"schema_version":1,"event_type":"agent.lifecycle","event_id":"ev-act","transition":"activity_changed","activity":"completed","previous_activity":"executing"}`)
	futureLine := []byte(`{"schema_version":1,"event_type":"agent.lifecycle","event_id":"ev-fut","transition":"future_v99_transition","future_field":42}`)
	enqueueLifecycleItem(t, cs, "ev-act", "proj-1", activityLine, now.Add(-2*time.Second))
	enqueueLifecycleItem(t, cs, "ev-fut", "proj-1", futureLine, now.Add(-time.Second))

	stream := analyticsexport.NewLifecycleEventsStream(cs)
	exp, err := analyticsexport.NewExporter(
		"hub-alpha",
		localSt,
		analyticsexport.WithClock(func(context.Context) (time.Time, error) { return now, nil }),
	)
	require.NoError(t, err)
	exp.RegisterStream(stream)

	rep := exp.RunTick(ctx, analyticsexport.Config{TickInterval: 0, BatchSize: 100})
	require.Len(t, rep.Streams, 1)
	require.NoError(t, rep.Streams[0].Err)
	assert.Equal(t, 2, rep.Streams[0].RowsExported)

	gotLines := readRawGzipLines(t, localSt, rep.Streams[0].ObjectPath)
	require.Len(t, gotLines, 2)
	assert.Equal(t, activityLine, gotLines[0])
	assert.Equal(t, futureLine, gotLines[1])
}

func TestLifecycleStream_PoisonIsolationAndTrim(t *testing.T) {
	ctx := context.Background()
	cs := newLifecycleTestStore(t)

	localDir := filepath.Join(t.TempDir(), "gcs")
	localSt, err := storage.NewLocal(storage.Config{Provider: storage.ProviderLocal, LocalPath: localDir, Bucket: "local-test-bucket"})
	require.NoError(t, err)
	t.Cleanup(func() { _ = localSt.Close() })

	now := time.Now().UTC().Truncate(time.Second)
	good1 := []byte(`{"schema_version":1,"event_type":"agent.lifecycle","event_id":"ev-good-1","transition":"created"}`)
	badJSON := []byte(`{not-valid-json`)
	badArray := []byte(`[1,2,3]`)
	badEnvelope := []byte(`{"only":"missing-envelope"}`)
	good2 := []byte(`{"schema_version":1,"event_type":"agent.lifecycle","event_id":"ev-good-2","transition":"started"}`)

	enqueueLifecycleItem(t, cs, "ev-good-1", "proj-1", good1, now.Add(-5*time.Second))
	enqueueLifecycleItem(t, cs, "ev-bad-1", "proj-1", badJSON, now.Add(-4*time.Second))
	enqueueLifecycleItem(t, cs, "ev-bad-2", "proj-1", badArray, now.Add(-3*time.Second))
	enqueueLifecycleItem(t, cs, "ev-bad-3", "proj-1", badEnvelope, now.Add(-2*time.Second))
	enqueueLifecycleItem(t, cs, "ev-good-2", "proj-1", good2, now.Add(-1*time.Second))

	reader := sdkmetric.NewManualReader()
	mp := sdkmetric.NewMeterProvider(sdkmetric.WithReader(reader))
	metrics, err := analyticsexport.NewMetrics(mp.Meter("test"))
	require.NoError(t, err)

	stream := analyticsexport.NewLifecycleEventsStream(
		cs,
		analyticsexport.WithLifecycleMetrics(metrics),
		analyticsexport.WithLifecycleMaxAge(2*time.Hour),
		analyticsexport.WithLifecycleMaxRows(3),
	)
	probeSt := &uploadProbeStorage{Storage: localSt, failErr: errors.New("storage down")}
	exp, err := analyticsexport.NewExporter(
		"hub-alpha",
		probeSt,
		analyticsexport.WithClock(func(context.Context) (time.Time, error) { return now, nil }),
		analyticsexport.WithMetrics(metrics),
	)
	require.NoError(t, err)
	exp.RegisterStream(stream)

	// Tick 1: valid events export; 3 malformed items dead-lettered and trimmed by Maintain.
	rep := exp.RunTick(ctx, analyticsexport.Config{TickInterval: 0, BatchSize: 100})
	require.Len(t, rep.Streams, 1)
	require.NoError(t, rep.Streams[0].Err)
	assert.Equal(t, 2, rep.Streams[0].RowsExported)

	gotLines := readRawGzipLines(t, localSt, rep.Streams[0].ObjectPath)
	require.Len(t, gotLines, 2)
	assert.Equal(t, good1, gotLines[0])
	assert.Equal(t, good2, gotLines[1])

	stAfter, err := cs.DurableQueueStats(ctx, store.DurableQueueKindAnalyticsLifecycleExport, "", now)
	require.NoError(t, err)
	assert.Zero(t, stAfter.Pending, "poison items should be trimmed by Maintain after dead-lettering")

	// Tick 2: while storage is failing, age & overflow bounds still trim unexported items.
	probeSt.failNext.Store(true)
	oldTime := now.Add(-5 * time.Hour)
	enqueueLifecycleItem(t, cs, "ev-old", "proj-1", []byte(`{"schema_version":1,"event_type":"agent.lifecycle","event_id":"ev-old","transition":"created"}`), oldTime)
	for i := 0; i < 5; i++ {
		id := "ev-ovf-" + uuid.NewString()
		enqueueLifecycleItem(t, cs, id, "proj-1", []byte(`{"schema_version":1,"event_type":"agent.lifecycle","event_id":"`+id+`","transition":"created"}`), now.Add(-time.Duration(5-i)*time.Second))
	}
	repFail := exp.RunTick(ctx, analyticsexport.Config{TickInterval: 0, BatchSize: 100})
	require.Len(t, repFail.Streams, 1)
	require.Error(t, repFail.Streams[0].Err)
	assert.True(t, strings.Contains(repFail.Streams[0].Err.Error(), "storage down"))

	// Maintain ran despite upload failure: old item + 2 overflow items dropped, leaving <= MaxRows (3).
	stTrimmed, err := cs.DurableQueueStats(ctx, store.DurableQueueKindAnalyticsLifecycleExport, "", now)
	require.NoError(t, err)
	assert.LessOrEqual(t, stTrimmed.Pending, int64(3), "queue must be bounded by MaxRows even when uploads fail")

	var rm metricdata.ResourceMetrics
	require.NoError(t, reader.Collect(ctx, &rm))
	poisonFailures, ok := findMetricInt64Sum(rm, analyticsexport.MetricFailuresTotal, analyticsexport.StreamLifecycleEvents, "stage", analyticsexport.StagePoison)
	assert.True(t, ok)
	assert.Equal(t, int64(3), poisonFailures)

	poisonDropped, ok := findMetricInt64Sum(rm, analyticsexport.MetricDroppedTotal, analyticsexport.StreamLifecycleEvents, "reason", analyticsexport.DropReasonPoison)
	assert.True(t, ok)
	assert.Equal(t, int64(3), poisonDropped)

	ageDropped, ok := findMetricInt64Sum(rm, analyticsexport.MetricDroppedTotal, analyticsexport.StreamLifecycleEvents, "reason", analyticsexport.DropReasonAge)
	assert.True(t, ok)
	assert.Equal(t, int64(1), ageDropped)

	overflowDropped, ok := findMetricInt64Sum(rm, analyticsexport.MetricDroppedTotal, analyticsexport.StreamLifecycleEvents, "reason", analyticsexport.DropReasonOverflow)
	assert.True(t, ok)
	assert.Equal(t, int64(2), overflowDropped)
}

func TestLifecycleStream_LeaseUsesFreshClockPerBatchClaim(t *testing.T) {
	ctx := context.Background()
	cs := newLifecycleTestStore(t)

	tickStart := time.Now().UTC().Truncate(time.Second)
	claimTime := tickStart.Add(3 * time.Minute) // exceeds 2m lease duration from tickStart
	leaseDur := 2 * time.Minute

	line := []byte(`{"schema_version":1,"event_type":"agent.lifecycle","event_id":"ev-fresh-lease","transition":"created"}`)
	enqueueLifecycleItem(t, cs, "ev-fresh-lease", "proj-1", line, tickStart.Add(-time.Minute))

	stream := analyticsexport.NewLifecycleEventsStream(
		cs,
		analyticsexport.WithLifecycleLeaseOwner("replica-fresh"),
		analyticsexport.WithLifecycleLeaseDuration(leaseDur),
		analyticsexport.WithLifecycleClock(func(context.Context) (time.Time, error) { return claimTime, nil }),
	)

	// Pass tickStart as the exporter's tick-start timestamp; NextBatch must
	// lease from claimTime (current DB time) so the lease is still live at claimTime.
	batch, err := stream.NextBatch(ctx, tickStart, analyticsexport.Config{BatchSize: 10})
	require.NoError(t, err)
	require.Len(t, batch.Rows, 1)

	// At claimTime + 1m (3m+1m after tickStart, well past tickStart+2m), the
	// item must still be leased (not re-claimable by another replica).
	otherClaim, err := cs.ClaimDurableItems(
		ctx,
		store.DurableQueueKindAnalyticsLifecycleExport,
		"replica-other",
		claimTime.Add(time.Minute),
		claimTime.Add(3*time.Minute),
		10,
		1,
	)
	require.NoError(t, err)
	assert.Empty(t, otherClaim, "lease computed from current DB time must not already be expired after a slow preceding stream")

	// After claimTime + leaseDur + 1s, the lease expires as expected.
	expiredClaim, err := cs.ClaimDurableItems(
		ctx,
		store.DurableQueueKindAnalyticsLifecycleExport,
		"replica-other",
		claimTime.Add(leaseDur+time.Second),
		claimTime.Add(leaseDur+2*time.Minute),
		10,
		1,
	)
	require.NoError(t, err)
	assert.Len(t, expiredClaim, 1)
}
