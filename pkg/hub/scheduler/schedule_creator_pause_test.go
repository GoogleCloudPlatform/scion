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
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"net/http"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/hub/internal/hubstorefakes"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/internal/hubtest"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/internal/hubtestutil"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// creatorPauseSchedule returns a due schedule whose recorded authority is
// agentID (an agent revision, revision 1).
func creatorPauseSchedule(name, projectID, agentID, status string) *store.Schedule {
	due := time.Now().Add(-time.Minute).UTC()
	return &store.Schedule{
		ID:        hubtestutil.TID("creator-pause-" + name),
		ProjectID: projectID,
		Name:      name,
		CronExpr:  "0 9 * * *",
		EventType: "message",
		Payload:   `{"agentName":"all","message":"hi"}`,
		Status:    status,
		NextRunAt: &due,
		CreatedBy: agentID,
		InitiatorAttribution: store.InitiatorAttribution{
			InitiatorPrincipalKind:  store.DelegationPrincipalAgent,
			InitiatorPrincipalID:    agentID,
			InitiatorCredentialKind: store.InitiatorCredentialKindAgent,
			AttributionVersion:      1,
			AuthorizationRevision:   1,
		},
		AuthorityCeiling: store.EffectCeiling{
			Kind: store.EffectCeilingPrincipal,
		},
	}
}

func mustGetSchedule(t *testing.T, s store.Store, id string) *store.Schedule {
	t.Helper()
	sc, err := s.GetSchedule(context.Background(), id)
	require.NoError(t, err)
	return sc
}

// warnRecordHandler records the records logged at warn level or above.
type warnRecordHandler struct {
	mu   sync.Mutex
	recs []slog.Record
}

func (h *warnRecordHandler) Enabled(_ context.Context, l slog.Level) bool {
	return l >= slog.LevelWarn
}

func (h *warnRecordHandler) Handle(_ context.Context, r slog.Record) error {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.recs = append(h.recs, r.Clone())
	return nil
}

func (h *warnRecordHandler) WithAttrs([]slog.Attr) slog.Handler { return h }
func (h *warnRecordHandler) WithGroup(string) slog.Handler      { return h }

func (h *warnRecordHandler) records() []slog.Record {
	h.mu.Lock()
	defer h.mu.Unlock()
	return append([]slog.Record(nil), h.recs...)
}

// Resuming a schedule paused with creator_deleted clears the reason and
// re-records the authority to the resumer in the same write.
func TestScheduleCreatorPause_ResumeClearsReasonAndReRecordsAuthority(t *testing.T) {
	f := setupScheduleTest(t)
	ctx := context.Background()
	sc := creatorPauseSchedule("resume", f.projectID, f.authorAgent.ID, store.ScheduleStatusActive)
	require.NoError(t, f.store.CreateSchedule(ctx, sc))
	require.NoError(t, f.store.DeleteAgent(ctx, f.authorAgent.ID))
	require.True(t, f.svc.PauseScheduleIfAuthorityGone(ctx, *mustGetSchedule(t, f.store, sc.ID), nil))
	require.Equal(t, store.ScheduleStatusReasonCreatorDeleted, mustGetSchedule(t, f.store, sc.ID).StatusReason)

	rec := f.doSchedule(t, f.admin, http.MethodPost, sc.ID+"/resume", nil)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	var body map[string]any
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &body))
	assert.Equal(t, store.ScheduleStatusActive, body["status"])
	assert.NotContains(t, body, "statusReason", "an empty reason is omitted")

	got := mustGetSchedule(t, f.store, sc.ID)
	assert.Equal(t, store.ScheduleStatusActive, got.Status)
	assert.Empty(t, got.StatusReason, "resume clears the reason")
	assert.Equal(t, 2, got.AuthorizationRevision)
	assert.NotEqual(t, f.authorAgent.ID, got.InitiatorPrincipalID, "authority is re-recorded to the resumer")
	assert.NotEqual(t, store.DelegationPrincipalAgent, got.InitiatorPrincipalKind)
}

// An enable through PATCH (status active) is a user status write: it
// clears the reason.
func TestScheduleCreatorPause_PatchEnableClearsReason(t *testing.T) {
	f := setupScheduleTest(t)
	ctx := context.Background()
	sc := creatorPauseSchedule("patch", f.projectID, f.authorAgent.ID, store.ScheduleStatusPaused)
	sc.StatusReason = store.ScheduleStatusReasonCreatorDeleted
	require.NoError(t, f.store.CreateSchedule(ctx, sc))

	rec := f.doSchedule(t, f.admin, http.MethodPatch, sc.ID,
		UpdateScheduleRequest{Status: store.ScheduleStatusActive})
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())

	got := mustGetSchedule(t, f.store, sc.ID)
	assert.Equal(t, store.ScheduleStatusActive, got.Status)
	assert.Empty(t, got.StatusReason)
}

// The system pause is conditioned on the revision it read: once a resume
// has re-recorded the authority (bumping the revision), a pause built from
// the earlier read does not land.
func TestScheduleCreatorPause_ConcurrentResumeWins(t *testing.T) {
	f := setupScheduleTest(t)
	ctx := context.Background()
	sc := creatorPauseSchedule("race", f.projectID, f.authorAgent.ID, store.ScheduleStatusActive)
	require.NoError(t, f.store.CreateSchedule(ctx, sc))
	stale := *mustGetSchedule(t, f.store, sc.ID)

	// A re-attributing write lands first (as a resume's does).
	fresh := mustGetSchedule(t, f.store, sc.ID)
	newAttr := store.InitiatorAttribution{
		InitiatorPrincipalKind:  store.DelegationPrincipalUser,
		InitiatorPrincipalID:    f.admin.ID(),
		InitiatorCredentialKind: store.InitiatorCredentialKindSession,
		AttributionVersion:      1,
		AuthorizationRevision:   2,
	}
	fresh.AuthorityCeiling = store.EffectCeiling{Kind: store.EffectCeilingPrincipal}
	require.NoError(t, f.store.UpdateSchedule(ctx, fresh, store.ScheduleFieldMask{}, 1, true, &newAttr))

	err := f.svc.PauseScheduleWithReason(ctx, stale, store.ScheduleStatusReasonCreatorDeleted)
	require.ErrorIs(t, err, store.ErrRevisionConflict)
	got := mustGetSchedule(t, f.store, sc.ID)
	assert.Equal(t, store.ScheduleStatusActive, got.Status)
	assert.Empty(t, got.StatusReason)
}

// The schedule list API carries statusReason for a system-paused schedule
// and omits it otherwise.
func TestScheduleCreatorPause_ListShowsReason(t *testing.T) {
	f := setupScheduleTest(t)
	ctx := context.Background()
	paused := creatorPauseSchedule("list-paused", f.projectID, f.authorAgent.ID, store.ScheduleStatusPaused)
	paused.StatusReason = store.ScheduleStatusReasonCreatorDeleted
	active := creatorPauseSchedule("list-active", f.projectID, f.authorAgent.ID, store.ScheduleStatusActive)
	require.NoError(t, f.store.CreateSchedule(ctx, paused))
	require.NoError(t, f.store.CreateSchedule(ctx, active))

	rec := f.doSchedule(t, f.admin, http.MethodGet, "", nil)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	var resp struct {
		Schedules []map[string]any `json:"schedules"`
	}
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &resp))
	byName := map[string]map[string]any{}
	for _, sc := range resp.Schedules {
		byName[sc["name"].(string)] = sc
	}
	require.Contains(t, byName, "list-paused")
	require.Contains(t, byName, "list-active")
	assert.Equal(t, "paused", byName["list-paused"]["status"])
	assert.Equal(t, store.ScheduleStatusReasonCreatorDeleted, byName["list-paused"]["statusReason"])
	assert.NotContains(t, byName["list-active"], "statusReason")

	rec = f.doSchedule(t, f.admin, http.MethodGet, paused.ID, nil)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	var one map[string]any
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &one))
	assert.Equal(t, store.ScheduleStatusReasonCreatorDeleted, one["statusReason"])
}

// When the delete step's context is done partway through pausing, the
// delete hook stops: no further schedule write is attempted after the
// cancel, and it logs one warning with the number of schedules left
// unpaused (the evaluator backstop pauses those when they come due).
func TestScheduleCreatorPause_AgentDeleteStopsOnDoneContext(t *testing.T) {
	var updates atomic.Int32
	var cancelMu sync.Mutex
	var cancelFn context.CancelFunc
	f := setupScheduleTest(t, hubtest.WithStoreFault(func(h *hubstorefakes.HookStore) {
		h.OnUpdateSchedule = func(ctx context.Context, sched *store.Schedule, fields store.ScheduleFieldMask, prevRevision int, prevRevisionKnown bool, attr *store.InitiatorAttribution) error {
			first := updates.Add(1) == 1
			err := h.Store.UpdateSchedule(ctx, sched, fields, prevRevision, prevRevisionKnown, attr)
			if first {
				cancelMu.Lock()
				fn := cancelFn
				cancelMu.Unlock()
				if fn != nil {
					fn()
				}
			}
			return err
		}
	}))
	const total = 4
	var ids []string
	for i := 0; i < total; i++ {
		sc := creatorPauseSchedule(fmt.Sprintf("done-ctx-%d", i), f.projectID, f.authorAgent.ID, store.ScheduleStatusActive)
		require.NoError(t, f.store.CreateSchedule(context.Background(), sc))
		ids = append(ids, sc.ID)
	}
	logs := &warnRecordHandler{}
	f.deps.logger = slog.New(logs)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	cancelMu.Lock()
	cancelFn = cancel
	cancelMu.Unlock()
	f.svc.PauseSchedulesAuthoredByAgent(ctx, &store.Agent{ID: f.authorAgent.ID, ProjectID: f.projectID})

	assert.Equal(t, int32(1), updates.Load(), "no schedule write is attempted after the context is done")
	paused := 0
	for _, id := range ids {
		if mustGetSchedule(t, f.store, id).Status == store.ScheduleStatusPaused {
			paused++
		}
	}
	assert.Equal(t, 1, paused, "only the write before the cancel pauses a schedule")
	recs := logs.records()
	require.Len(t, recs, 1, "one warning is logged for the stopped loop")
	var unpaused int64 = -1
	recs[0].Attrs(func(a slog.Attr) bool {
		if a.Key == "unpaused" {
			unpaused = a.Value.Int64()
		}
		return true
	})
	assert.Equal(t, int64(total-1), unpaused, "the warning counts the schedules left unpaused")
}
