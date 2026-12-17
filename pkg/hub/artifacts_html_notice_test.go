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
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/GoogleCloudPlatform/scion/pkg/agent/state"
	"github.com/GoogleCloudPlatform/scion/pkg/artifacts"
	"github.com/GoogleCloudPlatform/scion/pkg/experiments"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/artifacthtml"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
)

func TestDeliverHTMLOwnerUserNotice(t *testing.T) {
	ctx := context.Background()
	srv, st := testServer(t)

	p := &store.Project{ID: uuid.NewString(), Name: "html-notice-user-proj", Slug: "html-notice-user-proj"}
	require.NoError(t, st.CreateProject(ctx, p))

	activeID := uuid.NewString()
	createTestUserWithProjectRole(t, st, activeID, "active-owner@test.com", p.ID, store.ProjectRoleMember)

	artID := uuid.NewString()
	msgText := "Ada posted 1 comment on HTML artifact " + artID + " (v1)."

	// 1. Permitted delivery first (non-vacuous baseline).
	err := deliverHTMLOwnerUserNotice(ctx, srv, artifacthtml.OwnerNoticePayload{
		DeliveryID:    uuid.NewString(),
		ArtifactID:    artID,
		ViewedSeq:     1,
		ActorKind:     artifacts.PrincipalKindUser,
		ActorRef:      uuid.NewString(),
		RecipientKind: artifacts.PrincipalKindUser,
		RecipientRef:  activeID,
		IsOwner:       true,
		CommentIDs:    []string{uuid.NewString()},
		MessageText:   msgText,
	})
	require.NoError(t, err)

	notifs, err := st.GetNotifications(ctx, store.SubscriberTypeUser, activeID, false)
	require.NoError(t, err)
	require.Len(t, notifs, 1)
	assert.Equal(t, store.NotificationKindArtifactReviewSummary, notifs[0].Kind)
	assert.Equal(t, artID, notifs[0].ResourceID)
	assert.Equal(t, msgText, notifs[0].Message)

	// 1b. Active mentioned user (IsOwner=false) receives artifact_review_mention.
	mentionID := uuid.NewString()
	createTestUserWithProjectRole(t, st, mentionID, "mentioned-user@test.com", p.ID, store.ProjectRoleMember)
	mentionMsg := "Ada mentioned you in 1 comment on HTML artifact " + artID + " (v1)."
	err = deliverHTMLOwnerUserNotice(ctx, srv, artifacthtml.OwnerNoticePayload{
		DeliveryID:    uuid.NewString(),
		ArtifactID:    artID,
		ProjectID:     p.ID,
		ViewedSeq:     1,
		RecipientKind: artifacts.PrincipalKindUser,
		RecipientRef:  mentionID,
		IsOwner:       false,
		MessageText:   mentionMsg,
	})
	require.NoError(t, err)
	mentionNotifs, err := st.GetNotifications(ctx, store.SubscriberTypeUser, mentionID, false)
	require.NoError(t, err)
	require.Len(t, mentionNotifs, 1)
	assert.Equal(t, store.NotificationKindArtifactReviewMention, mentionNotifs[0].Kind)
	assert.Equal(t, mentionMsg, mentionNotifs[0].Message)

	// 2. Suspended user -> suppressed, no notification created.
	suspendedUser := &store.User{
		ID:          uuid.NewString(),
		Email:       "suspended-owner@test.com",
		DisplayName: "Suspended Owner",
		Role:        store.UserRoleMember,
		Status:      "suspended",
	}
	require.NoError(t, st.CreateUser(ctx, suspendedUser))
	err = deliverHTMLOwnerUserNotice(ctx, srv, artifacthtml.OwnerNoticePayload{
		DeliveryID:    uuid.NewString(),
		ArtifactID:    artID,
		ViewedSeq:     1,
		RecipientKind: artifacts.PrincipalKindUser,
		RecipientRef:  suspendedUser.ID,
		MessageText:   msgText,
	})
	assert.ErrorIs(t, err, artifacthtml.ErrNoticeSuppressed)
	suspNotifs, err := st.GetNotifications(ctx, store.SubscriberTypeUser, suspendedUser.ID, false)
	require.NoError(t, err)
	assert.Empty(t, suspNotifs)

	// 3. Deleted user -> suppressed, no notification created.
	deletedUser := &store.User{
		ID:          uuid.NewString(),
		Email:       "deleted-owner@test.com",
		DisplayName: "Deleted Owner",
		Role:        store.UserRoleMember,
		Status:      "active",
	}
	require.NoError(t, st.CreateUser(ctx, deletedUser))
	require.NoError(t, st.DeleteUser(ctx, deletedUser.ID))
	err = deliverHTMLOwnerUserNotice(ctx, srv, artifacthtml.OwnerNoticePayload{
		DeliveryID:    uuid.NewString(),
		ArtifactID:    artID,
		ViewedSeq:     1,
		RecipientKind: artifacts.PrincipalKindUser,
		RecipientRef:  deletedUser.ID,
		MessageText:   msgText,
	})
	assert.ErrorIs(t, err, artifacthtml.ErrNoticeSuppressed)
	delNotifs, err := st.GetNotifications(ctx, store.SubscriberTypeUser, deletedUser.ID, false)
	require.NoError(t, err)
	assert.Empty(t, delNotifs)
}

type htmlNoticeTestDispatcher struct {
	*recordingDispatcher
	startMu    sync.Mutex
	startedIDs []string
}

func (d *htmlNoticeTestDispatcher) DispatchAgentStart(_ context.Context, agent *store.Agent, _ string, _ bool) error {
	d.startMu.Lock()
	d.startedIDs = append(d.startedIDs, agent.ID)
	d.startMu.Unlock()
	return nil
}

func (d *htmlNoticeTestDispatcher) startedCount() int {
	d.startMu.Lock()
	defer d.startMu.Unlock()
	return len(d.startedIDs)
}

func TestDeliverHTMLOwnerAgentNotice(t *testing.T) {
	ctx := context.Background()
	srv, st := testServer(t)
	setExperimentOverrides(t, srv, map[string]bool{
		experiments.IdleSuspend: true,
	})

	p := &store.Project{ID: uuid.NewString(), Name: "html-notice-agent-proj", Slug: "html-notice-agent-proj"}
	require.NoError(t, st.CreateProject(ctx, p))

	broker := &store.RuntimeBroker{
		ID:       uuid.NewString(),
		Name:     "html-notice-broker",
		Slug:     "html-notice-broker",
		Status:   store.BrokerStatusOnline,
		Endpoint: "http://127.0.0.1:9999",
	}
	require.NoError(t, st.CreateRuntimeBroker(ctx, broker))

	stewardID := uuid.NewString()
	createTestUserWithProjectRole(t, st, stewardID, "steward@test.com", p.ID, store.ProjectRoleOwner)

	disp := &htmlNoticeTestDispatcher{recordingDispatcher: &recordingDispatcher{}}
	srv.SetDispatcher(disp)

	artID := uuid.NewString()
	msgText := "Ada posted 1 comment on HTML artifact scion://artifact/" + artID + "@1 (no new version was published)."

	newAgent := func(slug string, phase state.Phase, suspendReason state.SuspendReason) *store.Agent {
		ag := &store.Agent{
			ID:              uuid.NewString(),
			Slug:            slug,
			Name:            slug,
			ProjectID:       p.ID,
			RuntimeBrokerID: broker.ID,
			Phase:           string(phase),
			Activity:        string(state.ActivityIdle),
			SuspendReason:   string(suspendReason),
			OwnerID:         stewardID,
			CreatedBy:       stewardID,
		}
		require.NoError(t, st.CreateAgent(ctx, ag))
		return ag
	}

	// 1. Permitted running agent delivery first (non-vacuous baseline).
	runningAg := newAgent("html-running-ag", state.PhaseRunning, "")
	err := deliverHTMLOwnerAgentNotice(ctx, srv, artifacthtml.OwnerNoticePayload{
		DeliveryID:    uuid.NewString(),
		ArtifactID:    artID,
		ViewedSeq:     1,
		RecipientKind: artifacts.PrincipalKindAgent,
		RecipientRef:  runningAg.ID,
		MessageText:   msgText,
	})
	require.NoError(t, err)
	disp.mu.Lock()
	deliveredCount := len(disp.calls)
	disp.mu.Unlock()
	assert.Equal(t, 1, deliveredCount, "expected running agent to receive notice")

	// 2. User-suspended agent -> suppressed, no wake queued, no dispatch.
	userSuspAg := newAgent("html-user-susp-ag", state.PhaseSuspended, state.SuspendReasonUser)
	err = deliverHTMLOwnerAgentNotice(ctx, srv, artifacthtml.OwnerNoticePayload{
		DeliveryID:    uuid.NewString(),
		ArtifactID:    artID,
		ViewedSeq:     1,
		RecipientKind: artifacts.PrincipalKindAgent,
		RecipientRef:  userSuspAg.ID,
		MessageText:   msgText,
	})
	assert.ErrorIs(t, err, artifacthtml.ErrNoticeSuppressed)
	disp.mu.Lock()
	assert.Equal(t, 1, len(disp.calls), "user-suspended agent must not receive dispatch")
	disp.mu.Unlock()
	assert.Equal(t, 0, disp.startedCount(), "user-suspended agent must never be woken")

	// 3. System-suspended (idle) owner agent -> auto-wake queued via queueAutoWake.
	sysSuspAg := newAgent("html-sys-susp-ag", state.PhaseSuspended, state.SuspendReasonIdle)
	require.True(t, srv.canAutoWakeActionAsker(ctx, sysSuspAg), "precondition: idle-suspended agent is auto-wake eligible")
	err = deliverHTMLOwnerAgentNotice(ctx, srv, artifacthtml.OwnerNoticePayload{
		DeliveryID:    uuid.NewString(),
		ArtifactID:    artID,
		ViewedSeq:     1,
		RecipientKind: artifacts.PrincipalKindAgent,
		RecipientRef:  sysSuspAg.ID,
		IsOwner:       true,
		MessageText:   msgText,
	})
	require.NoError(t, err)
	// queueAutoWake runs asynchronously; poll briefly for the start dispatch.
	require.Eventually(t, func() bool {
		return disp.startedCount() > 0
	}, 3*time.Second, 20*time.Millisecond, "expected system-suspended owner agent to be queued for auto-wake")
	startedAfterOwner := disp.startedCount()

	// 3b. SEC-4: System-suspended (idle) MERELY MENTIONED agent (IsOwner=false) ->
	// must NOT auto-wake (suppressed).
	mentionedSuspAg := newAgent("html-mentioned-susp-ag", state.PhaseSuspended, state.SuspendReasonIdle)
	require.True(t, srv.canAutoWakeActionAsker(ctx, mentionedSuspAg), "precondition: idle-suspended agent would be wake-eligible if owner")
	err = deliverHTMLOwnerAgentNotice(ctx, srv, artifacthtml.OwnerNoticePayload{
		DeliveryID:    uuid.NewString(),
		ArtifactID:    artID,
		ViewedSeq:     1,
		RecipientKind: artifacts.PrincipalKindAgent,
		RecipientRef:  mentionedSuspAg.ID,
		IsOwner:       false,
		MessageText:   msgText,
	})
	assert.ErrorIs(t, err, artifacthtml.ErrNoticeSuppressed, "merely mentioned system-suspended agent must be suppressed and never woken")
	assert.Equal(t, startedAfterOwner, disp.startedCount(), "merely mentioned agent must never trigger auto-wake")

	// 4. Deleted agent -> suppressed with NO steward fallback notification.
	deletedAg := newAgent("html-deleted-ag", state.PhaseStopped, "")
	require.NoError(t, st.DeleteAgent(ctx, deletedAg.ID))
	err = deliverHTMLOwnerAgentNotice(ctx, srv, artifacthtml.OwnerNoticePayload{
		DeliveryID:    uuid.NewString(),
		ArtifactID:    artID,
		ViewedSeq:     1,
		RecipientKind: artifacts.PrincipalKindAgent,
		RecipientRef:  deletedAg.ID,
		MessageText:   msgText,
	})
	assert.True(t, errors.Is(err, artifacthtml.ErrNoticeSuppressed), "expected ErrNoticeSuppressed for deleted agent, got %v", err)
	stewardNotifs, err := st.GetNotifications(ctx, store.SubscriberTypeUser, stewardID, false)
	require.NoError(t, err)
	assert.Empty(t, stewardNotifs, "deleted owner agent must not fall back to steward notification")
}
