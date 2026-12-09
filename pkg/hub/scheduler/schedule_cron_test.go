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

package scheduler

import (
	"bufio"
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"log"
	"log/slog"
	"net/http"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/api"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/internal/hubstorefakes"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/internal/hubtest"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/internal/hubtestutil"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/internal/schedcron"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

var zonePrefixedExprs = []string{
	"CRON_TZ=Asia/Tokyo 0 9 * * *",
	"TZ=Asia/Tokyo 0 9 * * *",
}

// seedSchedule writes a schedule row straight to the store, bypassing the
// handler's validation, the way a row created before UTC-only cron looks.
func seedSchedule(t *testing.T, s store.Store, projectID, name, cronExpr, status string) store.Schedule {
	t.Helper()
	next := time.Now().UTC().Add(-time.Minute)
	sc := store.Schedule{
		ID:        api.NewUUID(),
		ProjectID: projectID,
		Name:      name,
		CronExpr:  cronExpr,
		EventType: "message",
		Payload:   `{"agentName":"worker","message":"hello"}`,
		Status:    status,
		NextRunAt: &next,
	}
	require.NoError(t, s.CreateSchedule(context.Background(), &sc))
	return sc
}

func errorMessage(t *testing.T, body []byte) string {
	t.Helper()
	var resp struct {
		Error struct {
			Message string `json:"message"`
		} `json:"error"`
	}
	require.NoError(t, json.Unmarshal(body, &resp), string(body))
	return resp.Error.Message
}

func captureJSONLogs(t *testing.T) *bytes.Buffer {
	t.Helper()
	var buf bytes.Buffer
	prev := slog.Default()
	prevWriter, prevFlags := log.Writer(), log.Flags()
	slog.SetDefault(slog.New(slog.NewJSONHandler(&buf, &slog.HandlerOptions{Level: slog.LevelDebug})))
	t.Cleanup(func() {
		slog.SetDefault(prev)
		log.SetOutput(prevWriter)
		log.SetFlags(prevFlags)
	})
	return &buf
}

// zonePrefixWarnings returns the captured "schedule paused" warning records.
func zonePrefixWarnings(t *testing.T, buf *bytes.Buffer) []map[string]any {
	t.Helper()
	var out []map[string]any
	sc := bufio.NewScanner(bytes.NewReader(buf.Bytes()))
	sc.Buffer(make([]byte, 0, 64*1024), 1024*1024)
	for sc.Scan() {
		var rec map[string]any
		if json.Unmarshal(sc.Bytes(), &rec) != nil {
			continue
		}
		if rec["level"] == "WARN" && strings.HasPrefix(fmt.Sprint(rec["msg"]), "schedule paused: cron zone prefixes are not supported") {
			out = append(out, rec)
		}
	}
	return out
}

func TestSchedule_CreateRejectsZonePrefix(t *testing.T) {
	f := setupScheduleTest(t)

	for i, expr := range zonePrefixedExprs {
		rec := f.doSchedule(t, f.admin, http.MethodPost, "",
			CreateScheduleRequest{
				Name: fmt.Sprintf("prefixed-%d", i), CronExpr: expr, EventType: "message",
				AgentName: "worker", Message: "hello",
			})
		require.Equal(t, http.StatusBadRequest, rec.Code, expr)
		assert.Equal(t, schedcron.CronZonePrefixMessage, errorMessage(t, rec.Body.Bytes()), expr)
	}

	rec := f.doSchedule(t, f.admin, http.MethodGet, "", nil)
	require.Equal(t, http.StatusOK, rec.Code)
	var resp ListSchedulesResponse
	require.NoError(t, json.NewDecoder(rec.Body).Decode(&resp))
	assert.Equal(t, 0, resp.TotalCount, "nothing is stored for a rejected create")
}

func TestSchedule_CreateDescriptorsStillRejected(t *testing.T) {
	f := setupScheduleTest(t)

	for i, expr := range []string{"@every 1h", "@daily"} {
		rec := f.doSchedule(t, f.admin, http.MethodPost, "",
			CreateScheduleRequest{
				Name: fmt.Sprintf("descriptor-%d", i), CronExpr: expr, EventType: "message",
				AgentName: "worker", Message: "hello",
			})
		require.Equal(t, http.StatusBadRequest, rec.Code, expr)
		msg := errorMessage(t, rec.Body.Bytes())
		assert.Contains(t, msg, "invalid cron expression: parser does not accept descriptors", expr)
	}
}

func TestSchedule_CreatePlainEvaluatesInUTC(t *testing.T) {
	f := setupScheduleTest(t)

	rec := f.doSchedule(t, f.admin, http.MethodPost, "",
		CreateScheduleRequest{
			Name: "plain", CronExpr: "17 9 * * *", EventType: "message",
			AgentName: "worker", Message: "hello",
		})
	require.Equal(t, http.StatusCreated, rec.Code, rec.Body.String())
	var created store.Schedule
	require.NoError(t, json.NewDecoder(rec.Body).Decode(&created))
	require.NotNil(t, created.NextRunAt)
	next := created.NextRunAt.UTC()
	assert.Equal(t, 9, next.Hour())
	assert.Equal(t, 17, next.Minute())
}

func TestSchedule_UpdateRejectsZonePrefix(t *testing.T) {
	f := setupScheduleTest(t)
	plain := seedSchedule(t, f.store, f.projectID, "plain", "0 * * * *", store.ScheduleStatusActive)

	for _, expr := range zonePrefixedExprs {
		rec := f.doSchedule(t, f.admin, http.MethodPatch, plain.ID,
			UpdateScheduleRequest{CronExpr: expr})
		require.Equal(t, http.StatusBadRequest, rec.Code, expr)
		assert.Equal(t, schedcron.CronZonePrefixMessage, errorMessage(t, rec.Body.Bytes()), expr)
	}

	got, err := f.store.GetSchedule(context.Background(), plain.ID)
	require.NoError(t, err)
	assert.Equal(t, "0 * * * *", got.CronExpr, "a rejected update stores nothing")
}

func TestSchedule_PrefixedRowEnableResume(t *testing.T) {
	f := setupScheduleTest(t)
	ctx := context.Background()

	for i, expr := range zonePrefixedExprs {
		row := seedSchedule(t, f.store, f.projectID, fmt.Sprintf("legacy-%d", i), expr, store.ScheduleStatusPaused)

		// Resume: 400 with the UTC message, not 500.
		rec := f.doSchedule(t, f.admin, http.MethodPost, row.ID+"/resume", nil)
		require.Equal(t, http.StatusBadRequest, rec.Code, rec.Body.String())
		assert.Equal(t, schedcron.CronZonePrefixMessage, errorMessage(t, rec.Body.Bytes()))

		// Enable through update: 400 too.
		rec = f.doSchedule(t, f.admin, http.MethodPatch, row.ID, UpdateScheduleRequest{Status: store.ScheduleStatusActive})
		require.Equal(t, http.StatusBadRequest, rec.Code, rec.Body.String())
		assert.Equal(t, schedcron.CronZonePrefixMessage, errorMessage(t, rec.Body.Bytes()))

		got, err := f.store.GetSchedule(ctx, row.ID)
		require.NoError(t, err)
		assert.Equal(t, store.ScheduleStatusPaused, got.Status)

		// A metadata-only update (name, or the unchanged expression resent)
		// does not re-parse and is still allowed.
		rec = f.doSchedule(t, f.admin, http.MethodPatch, row.ID,
			UpdateScheduleRequest{Name: fmt.Sprintf("renamed-%d", i), CronExpr: expr})
		require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())

		// Editing the expression to UTC and enabling in one request works.
		rec = f.doSchedule(t, f.admin, http.MethodPatch, row.ID,
			UpdateScheduleRequest{CronExpr: "0 0 * * *", Status: store.ScheduleStatusActive})
		require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
		got, err = f.store.GetSchedule(ctx, row.ID)
		require.NoError(t, err)
		assert.Equal(t, store.ScheduleStatusActive, got.Status)
		assert.Equal(t, "0 0 * * *", got.CronExpr)
	}

	// Edit to UTC, then resume as a separate step.
	row := seedSchedule(t, f.store, f.projectID, "legacy-resume", zonePrefixedExprs[0], store.ScheduleStatusPaused)
	rec := f.doSchedule(t, f.admin, http.MethodPatch, row.ID, UpdateScheduleRequest{CronExpr: "0 0 * * *"})
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	rec = f.doSchedule(t, f.admin, http.MethodPost, row.ID+"/resume", nil)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
}

func TestPauseZonePrefixedSchedules_SeededRow(t *testing.T) {
	f := setupScheduleTest(t)
	ctx := context.Background()
	logs := captureJSONLogs(t)

	prefixed := seedSchedule(t, f.store, f.projectID, "prefixed", zonePrefixedExprs[0], store.ScheduleStatusActive)
	plain := seedSchedule(t, f.store, f.projectID, "plain", "0 * * * *", store.ScheduleStatusActive)
	pausedPlain := seedSchedule(t, f.store, f.projectID, "paused-plain", "0 * * * *", store.ScheduleStatusPaused)

	f.svc.PauseZonePrefixedSchedules(ctx)

	got, err := f.store.GetSchedule(ctx, prefixed.ID)
	require.NoError(t, err)
	assert.Equal(t, store.ScheduleStatusPaused, got.Status)
	got, err = f.store.GetSchedule(ctx, plain.ID)
	require.NoError(t, err)
	assert.Equal(t, store.ScheduleStatusActive, got.Status)
	got, err = f.store.GetSchedule(ctx, pausedPlain.ID)
	require.NoError(t, err)
	assert.Equal(t, store.ScheduleStatusPaused, got.Status)

	warnings := zonePrefixWarnings(t, logs)
	require.Len(t, warnings, 1)
	assert.Equal(t, prefixed.ID, warnings[0]["schedule_id"])
	assert.Equal(t, f.projectID, warnings[0]["project_id"])
	assert.Equal(t, zonePrefixedExprs[0], warnings[0]["cron_expr"])

	// Idempotent: a second start finds nothing to do.
	logs.Reset()
	f.svc.PauseZonePrefixedSchedules(ctx)
	assert.Empty(t, zonePrefixWarnings(t, logs))
}

func TestPauseZonePrefixedSchedules_ManyBatches(t *testing.T) {
	f := setupScheduleTest(t)
	ctx := context.Background()
	logs := captureJSONLogs(t)
	setZonePrefixBatchSize(t, 50)

	// 450 active rows across the project, 152 of them prefixed (every
	// third row, plus k = 199 and 399): four batches of 50 with a partial
	// last batch, mixed with plain rows the pass must leave alone.
	const n = 450
	base := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	isPrefixed := func(k int) bool { return k%3 == 2 || k == 199 || k == 399 }
	ids := make([]string, n) // indexed by k
	want := 0
	for k := 0; k < n; k++ {
		expr := "0 * * * *"
		if isPrefixed(k) {
			expr = zonePrefixedExprs[k%2]
			want++
		}
		sc := store.Schedule{
			ID:        api.NewUUID(),
			ProjectID: f.projectID,
			Name:      fmt.Sprintf("row-%03d", k),
			CronExpr:  expr,
			EventType: "message",
			Payload:   `{"agentName":"worker","message":"hello"}`,
			Status:    store.ScheduleStatusActive,
			CreatedAt: base.Add(time.Duration(n-k) * time.Second),
		}
		require.NoError(t, f.store.CreateSchedule(ctx, &sc))
		ids[k] = sc.ID
	}
	require.Greater(t, want, 3*50, "more than three batches of prefixed rows")

	runZonePrefixPass(t, f.svc)

	for k := 0; k < n; k++ {
		got, err := f.store.GetSchedule(ctx, ids[k])
		require.NoError(t, err)
		if isPrefixed(k) {
			assert.Equal(t, store.ScheduleStatusPaused, got.Status, "prefixed row k=%d", k)
		} else {
			assert.Equal(t, store.ScheduleStatusActive, got.Status, "plain row k=%d", k)
		}
	}
	assert.Len(t, zonePrefixWarnings(t, logs), want)

	logs.Reset()
	f.svc.PauseZonePrefixedSchedules(ctx)
	assert.Empty(t, zonePrefixWarnings(t, logs))
}

func TestSchedule_ListCursorPaging(t *testing.T) {
	f := setupScheduleTest(t)

	created := make([]string, 0, 5)
	for i := 0; i < 5; i++ {
		created = append(created, seedSchedule(t, f.store, f.projectID, fmt.Sprintf("page-%d", i), "0 * * * *", store.ScheduleStatusActive).ID)
	}

	listPath := "/api/v1/projects/" + f.projectID + "/schedules"
	var seen []string
	cursor := ""
	for i := 0; i < 10; i++ {
		q := url.Values{"limit": {"2"}}
		if cursor != "" {
			q.Set("cursor", cursor)
		}
		rec := doSchedulerRequest(t, f.deps, f.svc, f.admin, http.MethodGet, listPath+"?"+q.Encode(), nil)
		require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
		var resp ListSchedulesResponse
		require.NoError(t, json.NewDecoder(rec.Body).Decode(&resp))
		assert.Equal(t, 5, resp.TotalCount)
		for _, sc := range resp.Schedules {
			seen = append(seen, sc.ID)
		}
		if resp.NextCursor == "" {
			break
		}
		cursor = resp.NextCursor
	}
	assert.ElementsMatch(t, created, seen, "every row once, no page repeated")
	assert.Len(t, seen, 5)

	for _, bad := range []string{"not-a-cursor!!", created[0]} {
		rec := doSchedulerRequest(t, f.deps, f.svc, f.admin, http.MethodGet, listPath+"?cursor="+url.QueryEscape(bad), nil)
		assert.Equal(t, http.StatusBadRequest, rec.Code, "cursor %q: %s", bad, rec.Body.String())
	}
}

// setZonePrefixBatchSize lowers the startup pass batch size for one test.
func setZonePrefixBatchSize(t *testing.T, n int) {
	t.Helper()
	prev := ZonePrefixPassBatchSize
	ZonePrefixPassBatchSize = n
	t.Cleanup(func() { ZonePrefixPassBatchSize = prev })
}

// runZonePrefixPass runs the startup pass and fails if it does not return.
func runZonePrefixPass(t *testing.T, svc Service) {
	t.Helper()
	done := make(chan struct{})
	go func() {
		defer close(done)
		svc.PauseZonePrefixedSchedules(context.Background())
	}()
	select {
	case <-done:
	case <-time.After(30 * time.Second):
		t.Fatal("PauseZonePrefixedSchedules did not terminate")
	}
}

// capturedErrors returns the captured ERROR records whose message starts
// with prefix.
func capturedErrors(t *testing.T, buf *bytes.Buffer, prefix string) []map[string]any {
	t.Helper()
	var out []map[string]any
	sc := bufio.NewScanner(bytes.NewReader(buf.Bytes()))
	sc.Buffer(make([]byte, 0, 64*1024), 1024*1024)
	for sc.Scan() {
		var rec map[string]any
		if json.Unmarshal(sc.Bytes(), &rec) != nil {
			continue
		}
		if rec["level"] == "ERROR" && strings.HasPrefix(fmt.Sprint(rec["msg"]), prefix) {
			out = append(out, rec)
		}
	}
	return out
}

// setupLegacyScheduleTest is setupScheduleTest on an in-memory SQLite
// database with a known DSN, plus a second raw connection to it, so a test
// can write created text the way a pre-normalization hub did.
func setupLegacyScheduleTest(t *testing.T) (*scheduleTestFixture, *sql.DB) {
	t.Helper()
	name := strings.NewReplacer("/", "_", " ", "_").Replace(t.Name())
	dsn := "file:legacy_" + name + "?mode=memory&cache=shared"
	st, err := hubtestutil.NewTestStoreAt(t, dsn)
	require.NoError(t, err)
	db, err := sql.Open("sqlite", dsn)
	require.NoError(t, err)
	db.SetMaxOpenConns(1)
	t.Cleanup(func() { _ = db.Close() })
	f := setupScheduleTest(t, hubtest.WithStore(st))
	return f, db
}

// TestPauseZonePrefixedSchedules_LegacyCreatedText covers SQLite rows whose
// created column still holds local-zone text from a pre-normalization hub.
// That text breaks the created keyset (east of UTC it skips rows, west of
// UTC it stops advancing); the pass must not depend on it.
func TestPauseZonePrefixedSchedules_LegacyCreatedText(t *testing.T) {
	for _, zone := range []string{"Asia/Tokyo", "America/New_York"} {
		t.Run(zone, func(t *testing.T) {
			loc, err := time.LoadLocation(zone)
			require.NoError(t, err)
			f, db := setupLegacyScheduleTest(t)
			setZonePrefixBatchSize(t, 3)
			logs := captureJSONLogs(t)

			// 13 rows, 7 prefixed: more than two batches of 3.
			const n = 13
			base := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
			isPrefixed := func(k int) bool { return k%2 == 0 }
			ids := make([]string, n)
			for k := 0; k < n; k++ {
				expr := "0 * * * *"
				if isPrefixed(k) {
					expr = zonePrefixedExprs[k%len(zonePrefixedExprs)]
				}
				ids[k] = seedSchedule(t, f.store, f.projectID, fmt.Sprintf("legacy-%02d", k), expr, store.ScheduleStatusActive).ID
				legacy := base.Add(time.Duration(k) * time.Minute).In(loc).String()
				_, err := db.Exec("UPDATE schedules SET created = ? WHERE id = ?", legacy, ids[k])
				require.NoError(t, err)
			}

			runZonePrefixPass(t, f.svc)

			want := 0
			for k := 0; k < n; k++ {
				got, err := f.store.GetSchedule(context.Background(), ids[k])
				require.NoError(t, err)
				if isPrefixed(k) {
					want++
					assert.Equal(t, store.ScheduleStatusPaused, got.Status, "prefixed row k=%d", k)
				} else {
					assert.Equal(t, store.ScheduleStatusActive, got.Status, "plain row k=%d", k)
				}
			}
			assert.Len(t, zonePrefixWarnings(t, logs), want)
		})
	}
}

func TestPauseZonePrefixedSchedules_PauseFailureTerminates(t *testing.T) {
	var (
		hook   *hubstorefakes.HookStore
		failID string
	)
	f := setupScheduleTest(t, hubtest.WithStoreFault(func(h *hubstorefakes.HookStore) {
		h.Fault = &hubtestutil.StoreFaultSwitch{}
		hook = h
		h.OnUpdateScheduleStatus = func(ctx context.Context, id, status, reason string) error {
			if id == failID {
				return fmt.Errorf("injected pause failure")
			}
			return h.Store.UpdateScheduleStatus(ctx, id, status, reason)
		}
	}))
	setZonePrefixBatchSize(t, 1)
	logs := captureJSONLogs(t)

	var ids []string
	for i := 0; i < 4; i++ {
		ids = append(ids, seedSchedule(t, f.store, f.projectID, fmt.Sprintf("fail-%d", i), zonePrefixedExprs[0], store.ScheduleStatusActive).ID)
	}
	failID = ids[1]
	hook.Fault.Arm()

	runZonePrefixPass(t, f.svc)

	for i, id := range ids {
		got, err := f.store.GetSchedule(context.Background(), id)
		require.NoError(t, err)
		if i == 1 {
			assert.Equal(t, store.ScheduleStatusActive, got.Status, "the row whose pause failed stays active")
		} else {
			assert.Equal(t, store.ScheduleStatusPaused, got.Status, "row %d", i)
		}
	}
	assert.Len(t, zonePrefixWarnings(t, logs), 3)
	require.Len(t, capturedErrors(t, logs, "schedule zone-prefix check: failed to pause schedule"), 1)
	summary := capturedErrors(t, logs, "schedule zone-prefix check: some prefixed schedules could not be paused")
	require.Len(t, summary, 1)
	assert.EqualValues(t, 1, summary[0]["count"])
}

// The store's prefix match is LIKE, which SQLite matches case-insensitively.
// Rows it returns that are not zone-prefixed must not stall the pass or hide
// real prefixed rows behind them.
func TestPauseZonePrefixedSchedules_LooseStoreMatchTerminates(t *testing.T) {
	f := setupScheduleTest(t)
	setZonePrefixBatchSize(t, 1)

	var loose, real []string
	for i := 0; i < 3; i++ {
		loose = append(loose, seedSchedule(t, f.store, f.projectID, fmt.Sprintf("loose-%d", i), "cron_tz=Asia/Tokyo 0 9 * * *", store.ScheduleStatusActive).ID)
		real = append(real, seedSchedule(t, f.store, f.projectID, fmt.Sprintf("real-%d", i), zonePrefixedExprs[i%2], store.ScheduleStatusActive).ID)
	}

	runZonePrefixPass(t, f.svc)

	for _, id := range real {
		got, err := f.store.GetSchedule(context.Background(), id)
		require.NoError(t, err)
		assert.Equal(t, store.ScheduleStatusPaused, got.Status)
	}
	for _, id := range loose {
		got, err := f.store.GetSchedule(context.Background(), id)
		require.NoError(t, err)
		assert.Equal(t, store.ScheduleStatusActive, got.Status, "not a zone prefix; the evaluator reports it as an invalid expression")
	}
}

func TestPauseZonePrefixedSchedules_NoopPauseTerminates(t *testing.T) {
	var (
		hook  *hubstorefakes.HookStore
		calls int
	)
	f := setupScheduleTest(t, hubtest.WithStoreFault(func(h *hubstorefakes.HookStore) {
		h.Fault = &hubtestutil.StoreFaultSwitch{}
		hook = h
		h.OnUpdateScheduleStatus = func(context.Context, string, string, string) error {
			calls++
			return nil
		}
	}))
	logs := captureJSONLogs(t)

	row := seedSchedule(t, f.store, f.projectID, "noop-pause", zonePrefixedExprs[0], store.ScheduleStatusActive)
	hook.Fault.Arm()

	runZonePrefixPass(t, f.svc)

	assert.Equal(t, 1, calls, "the row is handled once")
	assert.Len(t, zonePrefixWarnings(t, logs), 1, "one warning, not a stream")
	require.Len(t, capturedErrors(t, logs, "schedule zone-prefix check: stopped, the store returned no new rows"), 1)
	got, err := f.store.GetSchedule(context.Background(), row.ID)
	require.NoError(t, err)
	assert.Equal(t, store.ScheduleStatusActive, got.Status, "the no-op store did not write")
}
