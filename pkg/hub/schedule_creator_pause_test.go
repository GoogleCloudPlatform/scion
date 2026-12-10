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
	"fmt"
	"net/http"
	"testing"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/agent/state"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/internal/hubstorefakes"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Tests for pausing a schedule whose authority agent is deleted, with
// status reason creator_deleted (ptone/scion#5403).

// creatorPauseSchedule returns a due schedule whose recorded authority is
// agentID (an agent revision, revision 1).
func creatorPauseSchedule(name, projectID, agentID, status string) *store.Schedule {
	evt := withMockAgentRevision(store.ScheduledEvent{}, agentID)
	due := time.Now().Add(-time.Minute).UTC()
	return &store.Schedule{
		ID:                   tid("creator-pause-" + name),
		ProjectID:            projectID,
		Name:                 name,
		CronExpr:             "0 9 * * *",
		EventType:            "message",
		Payload:              `{"agentName":"all","message":"hi"}`,
		Status:               status,
		NextRunAt:            &due,
		CreatedBy:            agentID,
		InitiatorAttribution: evt.InitiatorAttribution,
		AuthorityCeiling:     evt.AuthorityCeiling,
	}
}

func mustGetSchedule(t *testing.T, s store.Store, id string) *store.Schedule {
	t.Helper()
	sc, err := s.GetSchedule(context.Background(), id)
	require.NoError(t, err)
	return sc
}

func scheduleEventCount(t *testing.T, s store.Store, projectID, scheduleID string) int {
	t.Helper()
	res, err := s.ListScheduledEvents(context.Background(), store.ScheduledEventFilter{
		ProjectID: projectID, ScheduleID: scheduleID,
	}, store.ListOptions{Limit: 100})
	require.NoError(t, err)
	return len(res.Items)
}

// Deleting an agent, hard or soft, pauses the active schedules whose
// authority is that agent with creator_deleted. A schedule authored by a
// user or by another agent stays active, and one a user already paused
// keeps no reason.
func TestScheduleCreatorPause_AgentDeletePausesAuthoredSchedules(t *testing.T) {
	cases := []struct {
		name      string
		retention time.Duration
	}{
		{"hard", 0},
		{"soft", time.Hour},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			srv, s, _, _ := engineTestServer(t)
			srv.config.SoftDeleteRetention = tc.retention
			ctx := context.Background()
			agent := setupBrokerAgentInPhase(t, s, "cpause-"+tc.name, state.PhaseStopped)
			other := &store.Agent{
				ID: tid("cpause-other-" + tc.name), Slug: "cpause-other-" + tc.name,
				Name: "cpause-other", ProjectID: agent.ProjectID, Phase: string(state.PhaseStopped),
			}
			require.NoError(t, s.CreateAgent(ctx, other))

			authored := creatorPauseSchedule(tc.name+"-authored", agent.ProjectID, agent.ID, store.ScheduleStatusActive)
			userPaused := creatorPauseSchedule(tc.name+"-user-paused", agent.ProjectID, agent.ID, store.ScheduleStatusPaused)
			byOther := creatorPauseSchedule(tc.name+"-other", agent.ProjectID, other.ID, store.ScheduleStatusActive)
			byUser := creatorPauseSchedule(tc.name+"-user", agent.ProjectID, agent.ID, store.ScheduleStatusActive)
			userRev := withSessionRevision(store.ScheduledEvent{}, DevUserID)
			byUser.InitiatorAttribution = userRev.InitiatorAttribution
			byUser.AuthorityCeiling = userRev.AuthorityCeiling
			for _, sc := range []*store.Schedule{authored, userPaused, byOther, byUser} {
				require.NoError(t, s.CreateSchedule(ctx, sc))
			}

			rec := doRequest(t, srv, http.MethodDelete, "/api/v1/agents/"+agent.ID, nil)
			require.Equal(t, http.StatusNoContent, rec.Code, rec.Body.String())

			require.Eventually(t, func() bool {
				return mustGetSchedule(t, s, authored.ID).Status == store.ScheduleStatusPaused
			}, 5*time.Second, 10*time.Millisecond, "the agent's schedule is paused")
			got := mustGetSchedule(t, s, authored.ID)
			assert.Equal(t, store.ScheduleStatusReasonCreatorDeleted, got.StatusReason)
			assert.Equal(t, 1, got.AuthorizationRevision, "a system pause does not re-record authority")

			got = mustGetSchedule(t, s, userPaused.ID)
			assert.Equal(t, store.ScheduleStatusPaused, got.Status)
			assert.Empty(t, got.StatusReason, "a schedule already paused is not touched")

			for _, sc := range []*store.Schedule{byOther, byUser} {
				got = mustGetSchedule(t, s, sc.ID)
				assert.Equal(t, store.ScheduleStatusActive, got.Status, sc.Name)
				assert.Empty(t, got.StatusReason, sc.Name)
			}
		})
	}
}

// A due schedule whose authority agent is gone (hard-deleted or
// soft-deleted) is paused with creator_deleted when it comes due: no event
// is created and no run or error is recorded.
func TestScheduleCreatorPause_FireWithDeletedCreatorPauses(t *testing.T) {
	cases := []struct {
		name  string
		setup func(t *testing.T, s store.Store, projectID string) string
	}{
		{"hard deleted", func(t *testing.T, s store.Store, projectID string) string {
			require.NoError(t, s.DeleteAgent(context.Background(), authzHelperAgentID))
			return authzHelperAgentID
		}},
		{"soft deleted", func(t *testing.T, s store.Store, projectID string) string {
			id := tid("cpause-soft-deleted-agent")
			require.NoError(t, s.CreateAgent(context.Background(), &store.Agent{
				ID: id, Slug: "cpause-soft-deleted", Name: "cpause-soft-deleted",
				ProjectID: projectID, Phase: string(state.PhaseStopped), DeletedAt: time.Now(),
			}))
			return id
		}},
		{"never existed", func(t *testing.T, s store.Store, projectID string) string {
			return tid("cpause-missing-agent")
		}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			srv, s, projectID := setupScheduleTest(t)
			ctx := context.Background()
			agentID := tc.setup(t, s, projectID)
			sc := creatorPauseSchedule("fire", projectID, agentID, store.ScheduleStatusActive)
			require.NoError(t, s.CreateSchedule(ctx, sc))

			srv.executeSchedule(ctx, *mustGetSchedule(t, s, sc.ID), time.Now().UTC())

			got := mustGetSchedule(t, s, sc.ID)
			assert.Equal(t, store.ScheduleStatusPaused, got.Status)
			assert.Equal(t, store.ScheduleStatusReasonCreatorDeleted, got.StatusReason)
			assert.Zero(t, got.RunCount, "no run is recorded")
			assert.Zero(t, got.ErrorCount, "no refusal is recorded")
			assert.Empty(t, got.LastRunError)
			assert.Zero(t, scheduleEventCount(t, s, projectID, sc.ID), "no event is created")
		})
	}
}

// Positive control for the backstop: a schedule whose authority agent is
// live fires (an event is created and a run recorded) and stays active.
func TestScheduleCreatorPause_FireWithLiveCreatorFires(t *testing.T) {
	srv, s, projectID := setupScheduleTest(t)
	ctx := context.Background()
	sc := creatorPauseSchedule("live", projectID, authzHelperAgentID, store.ScheduleStatusActive)
	require.NoError(t, s.CreateSchedule(ctx, sc))

	srv.executeSchedule(ctx, *mustGetSchedule(t, s, sc.ID), time.Now().UTC())
	srv.scheduledDetachedFires.wg.Wait()

	got := mustGetSchedule(t, s, sc.ID)
	assert.Equal(t, store.ScheduleStatusActive, got.Status)
	assert.Empty(t, got.StatusReason)
	assert.Equal(t, 1, got.RunCount)
	assert.Equal(t, 1, scheduleEventCount(t, s, projectID, sc.ID))
}

// The existing zone-prefix auto-pause now records cron_zone_unsupported.
func TestScheduleCreatorPause_ZonePrefixPauseRecordsReason(t *testing.T) {
	srv, s, projectID := setupScheduleTest(t)
	ctx := context.Background()
	sc := creatorPauseSchedule("zone", projectID, authzHelperAgentID, store.ScheduleStatusActive)
	sc.CronExpr = "CRON_TZ=Asia/Tokyo 0 9 * * *"
	require.NoError(t, s.CreateSchedule(ctx, sc))

	srv.executeSchedule(ctx, *mustGetSchedule(t, s, sc.ID), time.Now().UTC())

	got := mustGetSchedule(t, s, sc.ID)
	assert.Equal(t, store.ScheduleStatusPaused, got.Status)
	assert.Equal(t, store.ScheduleStatusReasonCronZoneUnsupported, got.StatusReason)
}

func newFailingUpdateScheduleStore(inner store.Store, fault *storeFaultSwitch) *hubstorefakes.HookStore {
	return &hubstorefakes.HookStore{
		Store: inner,
		Fault: fault,
		OnUpdateSchedule: func(context.Context, *store.Schedule, store.ScheduleFieldMask, int, bool, *store.InitiatorAttribution) error {
			return errors.New("injected update failure")
		},
	}
}

// When the backstop's pause fails with any other error, the schedule fires as
// before: the fire is refused, recorded as a failed event and counted, and
// the schedule stays active with no reason, so the pause is retried at its
// next run.
func TestScheduleCreatorPause_BackstopPauseErrorFallsBackToFire(t *testing.T) {
	srv, s, projectID, _, fault := setupScheduleTestWithStore(t, newFailingUpdateScheduleStore)
	fault.Arm()
	ctx := context.Background()
	sc := creatorPauseSchedule("fallback", projectID, authzHelperAgentID, store.ScheduleStatusActive)
	require.NoError(t, s.CreateSchedule(ctx, sc))
	require.NoError(t, s.DeleteAgent(ctx, authzHelperAgentID))

	srv.executeSchedule(ctx, *mustGetSchedule(t, s, sc.ID), time.Now().UTC())
	srv.scheduledDetachedFires.wg.Wait()

	got := mustGetSchedule(t, s, sc.ID)
	assert.Equal(t, store.ScheduleStatusActive, got.Status, "a failed pause leaves the schedule active")
	assert.Empty(t, got.StatusReason, "a failed pause records no reason")
	assert.Equal(t, 1, got.RunCount, "the fallback fire is recorded")
	assert.Equal(t, 1, got.ErrorCount, "the fallback fire is refused")
	res, err := s.ListScheduledEvents(ctx, store.ScheduledEventFilter{ProjectID: projectID, ScheduleID: sc.ID}, store.ListOptions{Limit: 10})
	require.NoError(t, err)
	require.Len(t, res.Items, 1, "the fallback fire creates one event")
	assert.Equal(t, store.ScheduledEventFailed, res.Items[0].Status, "the fallback event is failed")
}

// The delete hook pages through every active schedule in the project: with
// more than one page of them, the agent's schedules on every page are paused
// and the others are left active.
func TestScheduleCreatorPause_AgentDeletePagesAllSchedules(t *testing.T) {
	srv, s, _, _ := engineTestServer(t)
	ctx := context.Background()
	agent := setupBrokerAgentInPhase(t, s, "cpause-pages", state.PhaseStopped)
	total := scheduleCreatorPausePageSize + 5
	var authored, others []string
	for i := 0; i < total; i++ {
		sc := creatorPauseSchedule(fmt.Sprintf("pages-%03d", i), agent.ProjectID, agent.ID, store.ScheduleStatusActive)
		if i%2 == 1 {
			userRev := withSessionRevision(store.ScheduledEvent{}, DevUserID)
			sc.InitiatorAttribution = userRev.InitiatorAttribution
			sc.AuthorityCeiling = userRev.AuthorityCeiling
			others = append(others, sc.ID)
		} else {
			authored = append(authored, sc.ID)
		}
		require.NoError(t, s.CreateSchedule(ctx, sc))
	}

	rec := doRequest(t, srv, http.MethodDelete, "/api/v1/agents/"+agent.ID, nil)
	require.Equal(t, http.StatusNoContent, rec.Code, rec.Body.String())

	last := authored[len(authored)-1]
	require.Eventually(t, func() bool {
		return mustGetSchedule(t, s, last).Status == store.ScheduleStatusPaused
	}, 10*time.Second, 10*time.Millisecond, "the last page's schedule is paused")
	for _, id := range authored {
		got := mustGetSchedule(t, s, id)
		assert.Equal(t, store.ScheduleStatusPaused, got.Status, "authored schedule %s is paused", id)
		assert.Equal(t, store.ScheduleStatusReasonCreatorDeleted, got.StatusReason, "authored schedule %s has the reason", id)
	}
	for _, id := range others {
		assert.Equal(t, store.ScheduleStatusActive, mustGetSchedule(t, s, id).Status, "user schedule %s stays active", id)
	}
}

// targetPauseMessageSchedule returns a due message schedule with the given
// payload and recorded user authority (DevUserID, revision 1).
func targetPauseMessageSchedule(name, projectID, payload, status string) *store.Schedule {
	userRev := withSessionRevision(store.ScheduledEvent{}, DevUserID)
	due := time.Now().Add(-time.Minute).UTC()
	return &store.Schedule{
		ID:                   tid("target-pause-" + name),
		ProjectID:            projectID,
		Name:                 name,
		CronExpr:             "0 9 * * *",
		EventType:            "message",
		Payload:              payload,
		Status:               status,
		NextRunAt:            &due,
		CreatedBy:            DevUserID,
		InitiatorAttribution: userRev.InitiatorAttribution,
		AuthorityCeiling:     userRev.AuthorityCeiling,
	}
}

// Deleting an agent, hard or soft, pauses active recurring message schedules
// targeting that agent (by same-project agentName/slug or by agentId across
// projects) with status reason target_deleted, even when authored by another
// principal (ptone/scion#8927). Self-targeted schedules record target_deleted
// rather than creator_deleted. Decoys, schedules targeting other live agents,
// and already user-paused schedules are untouched.
func TestScheduleTargetPause_AgentDeletePausesMessageSchedules(t *testing.T) {
	cases := []struct {
		name      string
		retention time.Duration
	}{
		{"hard", 0},
		{"soft", time.Hour},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			srv, s, _, _ := engineTestServer(t)
			srv.config.SoftDeleteRetention = tc.retention
			ctx := context.Background()

			target := setupBrokerAgentInPhase(t, s, "tpause-"+tc.name, state.PhaseStopped)
			other := &store.Agent{
				ID: tid("tpause-other-" + tc.name), Slug: "tpause-other-" + tc.name,
				Name: "tpause-other", ProjectID: target.ProjectID, Phase: string(state.PhaseStopped),
			}
			require.NoError(t, s.CreateAgent(ctx, other))

			otherProj := &store.Project{
				ID:   tid("tpause-other-proj-" + tc.name),
				Name: "Other Target Pause Project",
				Slug: "tpause-other-proj-" + tc.name,
			}
			require.NoError(t, s.CreateProject(ctx, otherProj))

			bySlug := targetPauseMessageSchedule(tc.name+"-by-slug", target.ProjectID,
				fmt.Sprintf(`{"agentName":%q,"message":"hi"}`, target.Slug), store.ScheduleStatusActive)
			byID := targetPauseMessageSchedule(tc.name+"-by-id", target.ProjectID,
				fmt.Sprintf(`{"agentId":%q,"message":"hi"}`, target.ID), store.ScheduleStatusActive)
			crossProjByID := targetPauseMessageSchedule(tc.name+"-cross-id", otherProj.ID,
				fmt.Sprintf(`{"agentId":%q,"message":"hi"}`, target.ID), store.ScheduleStatusActive)
			selfTargeted := creatorPauseSchedule(tc.name+"-self", target.ProjectID, target.ID, store.ScheduleStatusActive)
			selfTargeted.Payload = fmt.Sprintf(`{"agentName":%q,"message":"self"}`, target.Slug)

			// Decoy: agentId points at live `other`, even though agentName matches `target.Slug`.
			decoy := targetPauseMessageSchedule(tc.name+"-decoy", target.ProjectID,
				fmt.Sprintf(`{"agentId":%q,"agentName":%q,"message":"decoy"}`, other.ID, target.Slug), store.ScheduleStatusActive)
			// Cross-project slug match must not match target in another project.
			crossProjSameSlug := targetPauseMessageSchedule(tc.name+"-cross-slug", otherProj.ID,
				fmt.Sprintf(`{"agentName":%q,"message":"other-proj"}`, target.Slug), store.ScheduleStatusActive)
			otherTarget := targetPauseMessageSchedule(tc.name+"-other-target", target.ProjectID,
				fmt.Sprintf(`{"agentName":%q,"message":"other"}`, other.Slug), store.ScheduleStatusActive)
			userPaused := targetPauseMessageSchedule(tc.name+"-user-paused", target.ProjectID,
				fmt.Sprintf(`{"agentName":%q,"message":"paused"}`, target.Slug), store.ScheduleStatusPaused)

			for _, sc := range []*store.Schedule{
				bySlug, byID, crossProjByID, selfTargeted,
				decoy, crossProjSameSlug, otherTarget, userPaused,
			} {
				require.NoError(t, s.CreateSchedule(ctx, sc))
			}

			rec := doRequest(t, srv, http.MethodDelete, "/api/v1/agents/"+target.ID, nil)
			require.Equal(t, http.StatusNoContent, rec.Code, rec.Body.String())

			shouldPause := []*store.Schedule{bySlug, byID, crossProjByID, selfTargeted}
			require.Eventually(t, func() bool {
				for _, sc := range shouldPause {
					if mustGetSchedule(t, s, sc.ID).Status != store.ScheduleStatusPaused {
						return false
					}
				}
				return true
			}, 5*time.Second, 10*time.Millisecond, "all message schedules targeting the deleted agent are paused")

			for _, sc := range shouldPause {
				got := mustGetSchedule(t, s, sc.ID)
				assert.Equal(t, store.ScheduleStatusPaused, got.Status, sc.Name)
				assert.Equal(t, store.ScheduleStatusReasonTargetDeleted, got.StatusReason, sc.Name)
				assert.Equal(t, 1, got.AuthorizationRevision, "%s: system pause does not re-record authority", sc.Name)
			}

			for _, sc := range []*store.Schedule{decoy, crossProjSameSlug, otherTarget} {
				got := mustGetSchedule(t, s, sc.ID)
				assert.Equal(t, store.ScheduleStatusActive, got.Status, sc.Name)
				assert.Empty(t, got.StatusReason, sc.Name)
			}

			gotPaused := mustGetSchedule(t, s, userPaused.ID)
			assert.Equal(t, store.ScheduleStatusPaused, gotPaused.Status)
			assert.Empty(t, gotPaused.StatusReason, "already user-paused schedule keeps empty reason")
		})
	}
}

// Evaluator fire-time backstop for recurring message schedules whose target
// agent is hard-deleted, soft-deleted, or never existed (ptone/scion#8927):
// executeSchedule pauses the schedule with target_deleted without creating an
// event, for both agentName and agentId payloads, while a live target fires
// normally.
func TestScheduleTargetPause_FireWithDeletedMessageTargetPauses(t *testing.T) {
	modes := []struct {
		name    string
		payload func(agentID, slug string) string
	}{
		{"by_slug", func(_, slug string) string {
			return fmt.Sprintf(`{"agentName":%q,"message":"hi"}`, slug)
		}},
		{"by_id", func(agentID, _ string) string {
			return fmt.Sprintf(`{"agentId":%q,"message":"hi"}`, agentID)
		}},
	}
	targetStates := []struct {
		name  string
		setup func(t *testing.T, s store.Store, projectID string) (agentID, slug string)
	}{
		{"hard_deleted", func(t *testing.T, s store.Store, projectID string) (string, string) {
			id := tid("tpause-fire-hard")
			slug := "tpause-fire-hard"
			require.NoError(t, s.CreateAgent(context.Background(), &store.Agent{
				ID: id, Slug: slug, Name: slug, ProjectID: projectID, Phase: string(state.PhaseStopped),
			}))
			require.NoError(t, s.DeleteAgent(context.Background(), id))
			return id, slug
		}},
		{"soft_deleted", func(t *testing.T, s store.Store, projectID string) (string, string) {
			id := tid("tpause-fire-soft")
			slug := "tpause-fire-soft"
			require.NoError(t, s.CreateAgent(context.Background(), &store.Agent{
				ID: id, Slug: slug, Name: slug, ProjectID: projectID, Phase: string(state.PhaseStopped),
				DeletedAt: time.Now().UTC(),
			}))
			return id, slug
		}},
		{"never_existed", func(t *testing.T, _ store.Store, _ string) (string, string) {
			return tid("tpause-fire-missing"), "tpause-fire-missing"
		}},
	}

	for _, mode := range modes {
		for _, ts := range targetStates {
			t.Run(mode.name+"/"+ts.name, func(t *testing.T) {
				srv, s, projectID := setupScheduleTest(t)
				ctx := context.Background()
				agentID, slug := ts.setup(t, s, projectID)
				sc := targetPauseMessageSchedule(mode.name+"-"+ts.name, projectID, mode.payload(agentID, slug), store.ScheduleStatusActive)
				require.NoError(t, s.CreateSchedule(ctx, sc))

				srv.executeSchedule(ctx, *mustGetSchedule(t, s, sc.ID), time.Now().UTC())

				got := mustGetSchedule(t, s, sc.ID)
				assert.Equal(t, store.ScheduleStatusPaused, got.Status)
				assert.Equal(t, store.ScheduleStatusReasonTargetDeleted, got.StatusReason)
				assert.Zero(t, got.RunCount, "no run is recorded")
				assert.Zero(t, got.ErrorCount, "no refusal is recorded")
				assert.Empty(t, got.LastRunError)
				assert.Zero(t, scheduleEventCount(t, s, projectID, sc.ID), "no event is created")
			})
		}

		t.Run(mode.name+"/live_target_fires", func(t *testing.T) {
			srv, s, projectID := setupScheduleTest(t)
			ctx := context.Background()
			live, err := s.GetAgentBySlug(ctx, projectID, "all")
			require.NoError(t, err)
			sc := targetPauseMessageSchedule(mode.name+"-live", projectID, mode.payload(live.ID, live.Slug), store.ScheduleStatusActive)
			require.NoError(t, s.CreateSchedule(ctx, sc))

			srv.executeSchedule(ctx, *mustGetSchedule(t, s, sc.ID), time.Now().UTC())
			srv.scheduledDetachedFires.wg.Wait()

			got := mustGetSchedule(t, s, sc.ID)
			assert.Equal(t, store.ScheduleStatusActive, got.Status)
			assert.Empty(t, got.StatusReason)
			assert.Equal(t, 1, got.RunCount)
			assert.Equal(t, 1, scheduleEventCount(t, s, projectID, sc.ID))
		})
	}
}

// When the target-gone backstop fails to pause a message schedule targeting a
// soft-deleted agent by agentId, the fallback fire is refused and recorded as
// a failed event (error), never success.
func TestScheduleTargetPause_BackstopPauseErrorFallsBackToRefusedFire(t *testing.T) {
	srv, s, projectID, _, fault := setupScheduleTestWithStore(t, newFailingUpdateScheduleStore)
	fault.Arm()
	ctx := context.Background()

	softDeleted := &store.Agent{
		ID: tid("tpause-fallback-soft"), Slug: "tpause-fallback-soft", Name: "tpause-fallback-soft",
		ProjectID: projectID, Phase: string(state.PhaseStopped), DeletedAt: time.Now().UTC(),
	}
	require.NoError(t, s.CreateAgent(ctx, softDeleted))
	sc := targetPauseMessageSchedule("fallback-soft", projectID,
		fmt.Sprintf(`{"agentId":%q,"message":"hi"}`, softDeleted.ID), store.ScheduleStatusActive)
	require.NoError(t, s.CreateSchedule(ctx, sc))

	srv.executeSchedule(ctx, *mustGetSchedule(t, s, sc.ID), time.Now().UTC())
	srv.scheduledDetachedFires.wg.Wait()

	got := mustGetSchedule(t, s, sc.ID)
	assert.Equal(t, store.ScheduleStatusActive, got.Status)
	assert.Empty(t, got.StatusReason)
	assert.Equal(t, 1, got.RunCount)
	assert.Equal(t, 1, got.ErrorCount)
	assert.Equal(t, store.ScheduleRunError, got.LastRunStatus)
	res, err := s.ListScheduledEvents(ctx, store.ScheduledEventFilter{ProjectID: projectID, ScheduleID: sc.ID}, store.ListOptions{Limit: 10})
	require.NoError(t, err)
	require.Len(t, res.Items, 1)
	assert.Equal(t, store.ScheduledEventFailed, res.Items[0].Status)
}
