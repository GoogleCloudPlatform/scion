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
	"bytes"
	"context"
	"errors"
	"io"
	"log/slog"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/otel/attribute"
	sdkmetric "go.opentelemetry.io/otel/sdk/metric"
	"go.opentelemetry.io/otel/sdk/metric/metricdata"

	"github.com/GoogleCloudPlatform/scion/pkg/storage"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/GoogleCloudPlatform/scion/pkg/telemetrycontract"
)

func TestOTelMetrics_RecordsOutcomes(t *testing.T) {
	_, err := NewOTelMetrics(nil)
	require.Error(t, err)

	reader := sdkmetric.NewManualReader()
	mp := sdkmetric.NewMeterProvider(sdkmetric.WithReader(reader))
	t.Cleanup(func() { _ = mp.Shutdown(context.Background()) })

	rec, err := NewOTelMetrics(mp)
	require.NoError(t, err)

	ctx := context.Background()
	localStor, err := storage.NewLocal(storage.Config{LocalPath: t.TempDir()})
	require.NoError(t, err)
	fs := newFakeRepairStore()

	now := time.Date(2026, 12, 3, 12, 0, 0, 0, time.UTC)
	committedAt := now.Add(-30 * time.Minute)

	// 1. Committed stamped.
	segStamped, attrStamped, compStamped := makeCommittedFixture(t, "seg-01", "a1", "r1", []byte("stamped\n"), committedAt, store.TrajectoryManifestStateUnknown)
	_, err = localStor.Upload(ctx, segStamped.ObjectPath, bytes.NewReader(compStamped), storage.UploadOptions{ContentType: "application/gzip"})
	require.NoError(t, err)
	require.NoError(t, UploadManifest(ctx, localStor, segStamped.ManifestPath, segStamped, attrStamped, nil, committedAt))
	fs.putSegment(segStamped)
	fs.attributions[attrStamped.RunID] = attrStamped

	// 2. Committed rebuilt.
	segRebuilt, attrRebuilt, compRebuilt := makeCommittedFixture(t, "seg-02", "a2", "r2", []byte("rebuilt\n"), committedAt, store.TrajectoryManifestStateUnknown)
	_, err = localStor.Upload(ctx, segRebuilt.ObjectPath, bytes.NewReader(compRebuilt), storage.UploadOptions{ContentType: "application/gzip"})
	require.NoError(t, err)
	fs.putSegment(segRebuilt)
	fs.attributions[attrRebuilt.RunID] = attrRebuilt

	// 3. Committed unrecoverable (object missing).
	segUnrec, attrUnrec, _ := makeCommittedFixture(t, "seg-03", "a3", "r3", []byte("missing\n"), committedAt, store.TrajectoryManifestStateUnknown)
	fs.putSegment(segUnrec)
	fs.attributions[attrUnrec.RunID] = attrUnrec

	// 4. Committed transient error.
	segErr, attrErr, _ := makeCommittedFixture(t, "seg-04", "a4", "r4", []byte("err\n"), committedAt, store.TrajectoryManifestStateUnknown)
	fs.putSegment(segErr)
	fs.attributions[attrErr.RunID] = attrErr

	// 5. Legacy pending -> none.
	segNone, _, _ := makeCommittedFixture(t, "seg-05", "a5", "r5", []byte("none\n"), committedAt, store.TrajectoryManifestStateUnknown)
	segNone.Status = telemetrycontract.TrajectorySegmentStatusPending
	segNone.CommittedAt = nil
	segNone.ManifestPath = ""
	fs.putSegment(segNone)

	// 6. Legacy pending -> reconciled.
	segRec, attrRec, compRec := makeCommittedFixture(t, "seg-06", "a6", "r6", []byte("reconciled\n"), committedAt, store.TrajectoryManifestStateUnknown)
	_, err = localStor.Upload(ctx, segRec.ObjectPath, bytes.NewReader(compRec), storage.UploadOptions{ContentType: "application/gzip"})
	require.NoError(t, err)
	require.NoError(t, UploadManifest(ctx, localStor, segRec.ManifestPath, segRec, attrRec, nil, committedAt))
	segRec.Status = telemetrycontract.TrajectorySegmentStatusPending
	segRec.CommittedAt = nil
	segRec.ManifestPath = ""
	fs.putSegment(segRec)

	faultStor := &faultStorage{
		Storage:   localStor,
		existsErr: map[string]error{segErr.ManifestPath: errors.New("boom")},
	}

	sw := NewSweeper(
		fs,
		func() storage.Storage { return faultStor },
		WithNow(func() time.Time { return now }),
		WithMetrics(rec),
		WithLogger(slog.New(slog.NewTextHandler(io.Discard, nil))),
	)
	stats := sw.RunTick(ctx)
	assert.Equal(t, TickStats{
		Stamped:       1,
		Rebuilt:       1,
		Reconciled:    1,
		None:          1,
		Unrecoverable: 1,
		Error:         1,
	}, stats)

	var rm metricdata.ResourceMetrics
	require.NoError(t, reader.Collect(ctx, &rm))

	counts := make(map[[2]string]int64)
	for _, sm := range rm.ScopeMetrics {
		for _, m := range sm.Metrics {
			if m.Name != MetricManifestRepair {
				continue
			}
			sum, ok := m.Data.(metricdata.Sum[int64])
			require.True(t, ok)
			for _, dp := range sum.DataPoints {
				k, _ := dp.Attributes.Value(attribute.Key("kind"))
				o, _ := dp.Attributes.Value(attribute.Key("outcome"))
				counts[[2]string{k.AsString(), o.AsString()}] += dp.Value
			}
		}
	}

	assert.Equal(t, map[[2]string]int64{
		{KindCommitted, OutcomeStamped}:        1,
		{KindCommitted, OutcomeRebuilt}:        1,
		{KindCommitted, OutcomeUnrecoverable}:  1,
		{KindCommitted, OutcomeError}:          1,
		{KindLegacyPending, OutcomeNone}:       1,
		{KindLegacyPending, OutcomeReconciled}: 1,
	}, counts)
}
