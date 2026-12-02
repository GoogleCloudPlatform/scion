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
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	sdkmetric "go.opentelemetry.io/otel/sdk/metric"
	"go.opentelemetry.io/otel/sdk/metric/metricdata"

	"github.com/GoogleCloudPlatform/scion/pkg/config"
	"github.com/GoogleCloudPlatform/scion/pkg/experiments"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/analyticsexport"
	"github.com/GoogleCloudPlatform/scion/pkg/storage"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/GoogleCloudPlatform/scion/pkg/telemetrycontract"
)

func setAnalyticsExportExperimentsForTest(t *testing.T, srv *Server, usageLedgerOn, analyticsExportOn bool) {
	t.Helper()
	var active []experiments.Experiment
	for _, e := range experiments.Default().All() {
		switch e.Name {
		case experiments.TokenomicsUsageLedger:
			e.Default = usageLedgerOn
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

type failToggleStorage struct {
	storage.Storage
	fail atomic.Bool
}

func (f *failToggleStorage) Upload(ctx context.Context, objectPath string, reader io.Reader, opts storage.UploadOptions) (*storage.Object, error) {
	if f.fail.Load() {
		return nil, errors.New("simulated GCS upload failure")
	}
	return f.Storage.Upload(ctx, objectPath, reader, opts)
}

func seedExpiredUsageEventsForExportRetentionTest(t *testing.T, st store.Store, hubID string, count int, baseEventTS, baseReceivedAt time.Time) {
	t.Helper()
	ctx := context.Background()
	proj := &store.Project{ID: uuid.NewString(), Name: "exp-ret-" + uuid.NewString()[:8], Slug: "exp-ret-" + uuid.NewString()[:8]}
	require.NoError(t, st.CreateProject(ctx, proj))
	agentID := uuid.NewString()
	runID := "run-" + uuid.NewString()
	_, err := st.EnsureRunAttribution(ctx, &store.RunAttribution{
		RunID:     runID,
		HubID:     hubID,
		ProjectID: proj.ID,
		AgentID:   agentID,
		Harness:   "claude",
	})
	require.NoError(t, err)

	tok := int64(100)
	events := make([]*store.UsageEvent, 0, count)
	for i := 0; i < count; i++ {
		events = append(events, &store.UsageEvent{
			HubID:         hubID,
			EventID:       uuid.NewString(),
			RunID:         runID,
			ProjectID:     proj.ID,
			AgentID:       agentID,
			Harness:       "claude",
			Model:         "claude-sonnet-4-6",
			ModelSource:   telemetrycontract.ModelSourceEvent,
			UsageSource:   store.UsageSourceNative,
			Status:        telemetrycontract.StatusSuccess,
			Calls:         1,
			Input:         &tok,
			TokenStatus:   telemetrycontract.TokenStatusReported,
			EventTS:       baseEventTS.Add(time.Duration(i) * time.Minute),
			ReceivedAt:    baseReceivedAt.Add(time.Duration(i) * time.Minute),
			ProducerEpoch: "ep-1",
			ProducerSeq:   int64(i + 1),
		})
	}
	res, err := st.IngestUsageBatch(ctx, &store.UsageIngestBatchInput{
		Events: events,
	})
	require.NoError(t, err)
	require.Equal(t, count, res.Accepted)
}

func TestAnalyticsExport_RetentionGuard_ExperimentOffVsOnAndFailure(t *testing.T) {
	ctx := context.Background()

	t.Run("experiment off does not block retention", func(t *testing.T) {
		srv, st := testServer(t)
		setAnalyticsExportExperimentsForTest(t, srv, true, false)

		now := time.Now().UTC().Truncate(time.Second)
		seedExpiredUsageEventsForExportRetentionTest(t, st, srv.HubID(), 3, now.Add(-60*24*time.Hour), now.Add(-10*time.Minute))

		sw := srv.UsageRetentionSweeper()
		sw.SetBatchYield(0)
		rep := sw.Run(ctx, config.DefaultResolvedTelemetryRetention())
		assert.False(t, rep.Skipped)
		assert.Zero(t, rep.ErrorCount)

		var usageRep *UsageRetentionTableReport
		for i := range rep.Tables {
			if rep.Tables[i].Table == "usage_events" {
				usageRep = &rep.Tables[i]
				break
			}
		}
		require.NotNil(t, usageRep)
		assert.False(t, usageRep.Skipped, "retention must not be blocked when tokenomics.analytics_export is off")
		assert.Equal(t, int64(3), usageRep.Deleted)
	})

	t.Run("experiment on with failing export blocks retention until exported", func(t *testing.T) {
		srv, st := testServer(t)
		setAnalyticsExportExperimentsForTest(t, srv, true, true)

		localStore, err := storage.NewLocal(storage.Config{
			Provider:  storage.ProviderLocal,
			LocalPath: t.TempDir(),
		})
		require.NoError(t, err)
		t.Cleanup(func() { _ = localStore.Close() })

		toggleStore := &failToggleStorage{Storage: localStore}
		toggleStore.fail.Store(true)
		srv.SetStorage(toggleStore)

		now := time.Now().UTC().Truncate(time.Second)
		// 4 expired rows, all older than the 2m lag window.
		seedExpiredUsageEventsForExportRetentionTest(t, st, srv.HubID(), 4, now.Add(-60*24*time.Hour), now.Add(-10*time.Minute))

		// 1. Export fails -> cursor remains nil -> retention must NOT delete any rows.
		exp := srv.AnalyticsExporter()
		require.NotNil(t, exp)
		oneBatchCfg := analyticsexport.Config{BatchSize: 2, LagWindow: 2 * time.Minute, TickInterval: 0, MaxBatchesPerTick: 1}
		expRepFail := exp.RunTick(ctx, oneBatchCfg)
		require.GreaterOrEqual(t, len(expRepFail.Streams), 1)
		require.Equal(t, analyticsexport.StreamUsageEvents, expRepFail.Streams[0].Stream)
		require.Error(t, expRepFail.Streams[0].Err)

		sw := srv.UsageRetentionSweeper()
		sw.SetBatchYield(0)
		retRep1 := sw.Run(ctx, config.DefaultResolvedTelemetryRetention())
		var usageRep1 *UsageRetentionTableReport
		for i := range retRep1.Tables {
			if retRep1.Tables[i].Table == "usage_events" {
				usageRep1 = &retRep1.Tables[i]
				break
			}
		}
		require.NotNil(t, usageRep1)
		assert.True(t, usageRep1.Skipped)
		assert.Equal(t, "export_cursor_unavailable", usageRep1.SkippedReason)
		assert.Equal(t, int64(0), usageRep1.Deleted, "failing export must prevent retention from deleting unexported rows")

		// Verify all 4 rows still exist in DB.
		remaining, err := st.ListUsageEventsForExport(ctx, nil, now, 10)
		require.NoError(t, err)
		assert.Len(t, remaining, 4)

		// 2. Export succeeds for first 2 rows, then fails before exporting the remaining 2.
		toggleStore.fail.Store(false)
		expRep1 := exp.RunTick(ctx, oneBatchCfg)
		require.NoError(t, expRep1.Streams[0].Err)
		assert.Equal(t, 2, expRep1.Streams[0].RowsExported)

		toggleStore.fail.Store(true)
		expRep2Fail := exp.RunTick(ctx, oneBatchCfg)
		require.Error(t, expRep2Fail.Streams[0].Err)

		// Reset retention pass state so Run executes again immediately.
		require.NoError(t, st.SaveUsageRetentionState(ctx, &store.UsageRetentionState{}))
		retRep2 := sw.Run(ctx, config.DefaultResolvedTelemetryRetention())
		var usageRep2 *UsageRetentionTableReport
		for i := range retRep2.Tables {
			if retRep2.Tables[i].Table == "usage_events" {
				usageRep2 = &retRep2.Tables[i]
				break
			}
		}
		require.NotNil(t, usageRep2)
		assert.False(t, usageRep2.Skipped)
		assert.Equal(t, int64(2), usageRep2.Deleted, "retention must delete only exported rows")

		// Remaining 2 unexported rows are still preserved.
		remaining2, err := st.ListUsageEventsForExport(ctx, nil, now, 10)
		require.NoError(t, err)
		assert.Len(t, remaining2, 2)

		// 3. Export recovers and exports the remaining 2 rows -> retention now deletes them.
		toggleStore.fail.Store(false)
		expRep3 := exp.RunTick(ctx, oneBatchCfg)
		require.NoError(t, expRep3.Streams[0].Err)
		assert.Equal(t, 2, expRep3.Streams[0].RowsExported)

		require.NoError(t, st.SaveUsageRetentionState(ctx, &store.UsageRetentionState{}))
		retRep3 := sw.Run(ctx, config.DefaultResolvedTelemetryRetention())
		var usageRep3 *UsageRetentionTableReport
		for i := range retRep3.Tables {
			if retRep3.Tables[i].Table == "usage_events" {
				usageRep3 = &retRep3.Tables[i]
				break
			}
		}
		require.NotNil(t, usageRep3)
		assert.Equal(t, int64(2), usageRep3.Deleted)

		remaining3, err := st.ListUsageEventsForExport(ctx, nil, now, 10)
		require.NoError(t, err)
		assert.Empty(t, remaining3)
	})
}

func TestAnalyticsExport_AdminSettingsLiveApplyAndValidation(t *testing.T) {
	srv, _ := testServerWithOps(t, nil)
	ops := srv.GetOperationalSettings()
	require.NotNil(t, ops)
	ops.server = srv

	// Defaults when unset.
	def := srv.analyticsExportConfig()
	assert.Equal(t, 5*time.Minute, def.TickInterval)
	assert.Equal(t, 5000, def.BatchSize)
	assert.Equal(t, 2*time.Minute, def.LagWindow)

	// Invalid tick_interval rejected with 422.
	rrBad := httptest.NewRecorder()
	srv.handlePutServerConfigDB(rrBad, adminRequest(http.MethodPut, "/api/v1/admin/server-config",
		`{"telemetry":{"analytics_export":{"tick_interval":"10s"}}}`), ops)
	assert.Equal(t, http.StatusUnprocessableEntity, rrBad.Code, rrBad.Body.String())

	// Valid settings accepted and live-applied.
	rrOK := httptest.NewRecorder()
	srv.handlePutServerConfigDB(rrOK, adminRequest(http.MethodPut, "/api/v1/admin/server-config",
		`{"telemetry":{"analytics_export":{"tick_interval":"10m","batch_size":2000,"lag_window":"90s"}}}`), ops)
	require.Equal(t, http.StatusOK, rrOK.Code, rrOK.Body.String())

	got := srv.analyticsExportConfig()
	assert.Equal(t, 10*time.Minute, got.TickInterval)
	assert.Equal(t, 2000, got.BatchSize)
	assert.Equal(t, 90*time.Second, got.LagWindow)
}

func TestAnalyticsExport_StorageUnavailableRecordsFailureAndLag(t *testing.T) {
	ctx := context.Background()
	srv, st := testServer(t)
	setAnalyticsExportExperimentsForTest(t, srv, true, true)
	srv.SetStorage(nil)

	now := time.Now().UTC().Truncate(time.Second)
	seedExpiredUsageEventsForExportRetentionTest(t, st, srv.HubID(), 1, now.Add(-time.Hour), now.Add(-5*time.Minute))

	reader := sdkmetric.NewManualReader()
	mp := sdkmetric.NewMeterProvider(sdkmetric.WithReader(reader))
	m, err := analyticsexport.NewMetrics(mp.Meter("test"))
	require.NoError(t, err)
	srv.mu.Lock()
	srv.analyticsExportMetrics = m
	srv.mu.Unlock()

	srv.analyticsExportHandler()(ctx)

	var rm metricdata.ResourceMetrics
	require.NoError(t, reader.Collect(ctx, &rm))

	var sawStorageUnavailable bool
	var sawLag bool
	for _, sm := range rm.ScopeMetrics {
		for _, metricItem := range sm.Metrics {
			switch metricItem.Name {
			case analyticsexport.MetricFailuresTotal:
				sum, ok := metricItem.Data.(metricdata.Sum[int64])
				if !ok {
					continue
				}
				for _, dp := range sum.DataPoints {
					stage, hasStage := dp.Attributes.Value("stage")
					if hasStage && stage.AsString() == analyticsexport.StageStorageUnavailable && dp.Value == 1 {
						sawStorageUnavailable = true
					}
				}
			case analyticsexport.MetricLagSeconds:
				g, ok := metricItem.Data.(metricdata.Gauge[float64])
				if !ok {
					continue
				}
				for _, dp := range g.DataPoints {
					streamAttr, hasStream := dp.Attributes.Value("stream")
					if hasStream && streamAttr.AsString() == analyticsexport.StreamUsageEvents && dp.Value >= 290 {
						sawLag = true
					}
				}
			}
		}
	}
	assert.True(t, sawStorageUnavailable, "expected failures_total with stage=storage_unavailable")
	assert.True(t, sawLag, "expected lag_seconds gauge to be recorded when storage is unavailable")
}

func TestAnalyticsExport_InvalidHubIDRecordsConfigInvalid(t *testing.T) {
	ctx := context.Background()
	srv, _ := testServer(t)
	setAnalyticsExportExperimentsForTest(t, srv, true, true)

	localStore, err := storage.NewLocal(storage.Config{
		Provider:  storage.ProviderLocal,
		LocalPath: t.TempDir(),
	})
	require.NoError(t, err)
	t.Cleanup(func() { _ = localStore.Close() })
	srv.SetStorage(localStore)

	reader := sdkmetric.NewManualReader()
	mp := sdkmetric.NewMeterProvider(sdkmetric.WithReader(reader))
	m, err := analyticsexport.NewMetrics(mp.Meter("test"))
	require.NoError(t, err)
	srv.mu.Lock()
	srv.hubID = "invalid/hub id"
	srv.analyticsExporter = nil
	srv.analyticsExportMetrics = m
	srv.mu.Unlock()

	srv.analyticsExportHandler()(ctx)

	var rm metricdata.ResourceMetrics
	require.NoError(t, reader.Collect(ctx, &rm))

	var sawConfigInvalid bool
	var sawStorageUnavailable bool
	for _, sm := range rm.ScopeMetrics {
		for _, metricItem := range sm.Metrics {
			if metricItem.Name != analyticsexport.MetricFailuresTotal {
				continue
			}
			sum, ok := metricItem.Data.(metricdata.Sum[int64])
			if !ok {
				continue
			}
			for _, dp := range sum.DataPoints {
				stage, hasStage := dp.Attributes.Value("stage")
				if !hasStage || dp.Value != 1 {
					continue
				}
				if stage.AsString() == analyticsexport.StageConfigInvalid {
					sawConfigInvalid = true
				}
				if stage.AsString() == analyticsexport.StageStorageUnavailable {
					sawStorageUnavailable = true
				}
			}
		}
	}
	assert.True(t, sawConfigInvalid, "expected failures_total with stage=config_invalid for invalid hub_id")
	assert.False(t, sawStorageUnavailable, "invalid hub_id must not be misreported as storage_unavailable")
}
