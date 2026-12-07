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
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"net/http"
	"sync"
	"testing"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/agent/state"
	"github.com/GoogleCloudPlatform/scion/pkg/api"
	"github.com/GoogleCloudPlatform/scion/pkg/durablequeue"
	"github.com/GoogleCloudPlatform/scion/pkg/experiments"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/trigger"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type triggerHistoryFireJSON struct {
	ID            string `json:"id"`
	EventID       string `json:"eventId"`
	Status        string `json:"status"`
	Error         string `json:"error"`
	ResultRef     string `json:"resultRef"`
	TargetAgentID string `json:"targetAgentId"`
	DeliveredVia  string `json:"deliveredVia"`
}

type triggerHistoryRespJSON struct {
	Fires []triggerHistoryFireJSON `json:"fires"`
}

func getTriggerHistoryJSON(t *testing.T, f *triggerDispatchAgentFixture, authCtx context.Context, triggerID string) []triggerHistoryFireJSON {
	t.Helper()
	rec := f.doJSON(t, authCtx, http.MethodGet,
		fmt.Sprintf("/api/v1/projects/%s/triggers/%s/history", f.sched.proj.ID, triggerID), nil)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	var resp triggerHistoryRespJSON
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &resp))
	return resp.Fires
}

func seedOfflineStartTargetAgent(t *testing.T, f *triggerDispatchAgentFixture, slug string, phase state.Phase) *store.Agent {
	t.Helper()
	ctx := context.Background()
	ag := &store.Agent{
		ID:              api.NewUUID(),
		Slug:            slug,
		Name:            slug,
		ProjectID:       f.sched.proj.ID,
		OwnerID:         f.sched.creator.ID,
		RuntimeBrokerID: f.sched.broker.ID,
		Phase:           string(phase),
	}
	if phase == state.PhaseRunning {
		ag.Activity = string(state.ActivityIdle)
	}
	require.NoError(t, f.sched.store.CreateAgent(ctx, ag))
	return ag
}

// TestTriggerOfflineStart_Oracle_A_StoppedTargetStartsFromTemplate verifies oracle (a):
// stopped target + offline=start => exactly one agent started from the template,
// event delivered as its first message (task), and fire records delivered_via=dispatch_agent.
func TestTriggerOfflineStart_Oracle_A_StoppedTargetStartsFromTemplate(t *testing.T) {
	f := newTriggerDispatchAgentFixture(t, "offline-start-a")
	ctx := context.Background()
	userCtx := f.userAuth(t, f.sched.creator)
	ep := f.createEndpoint(t, userCtx, "offline-start-a-ep")

	stoppedTarget := seedOfflineStartTargetAgent(t, f, "stopped-worker", state.PhaseStopped)

	rec := f.doJSON(t, userCtx, http.MethodPost,
		fmt.Sprintf("/api/v1/projects/%s/triggers", f.sched.proj.ID),
		CreateTriggerRequest{
			Name:   "offline-start-stopped",
			Source: TriggerSourceSpec{Kind: store.TriggerSourceKindWebhook, ID: ep.ID},
			Match:  &TriggerMatchSpec{Types: []string{"webhook.received"}},
			Action: TriggerActionSpec{
				Type:     store.TriggerActionMessage,
				AgentID:  stoppedTarget.ID,
				Message:  "Handle alert for ${event.subject}",
				Offline:  "start",
				Template: "triage-worker",
			},
		})
	require.Equal(t, http.StatusCreated, rec.Code, rec.Body.String())
	var tr TriggerResponse
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &tr))
	assert.Equal(t, "start", tr.Action.Offline)
	assert.Equal(t, "triage-worker", tr.Action.Template)

	hookRec := f.postSignedWebhook(t, ep, "deliv-a-1", "received", "chat:conv-a1", []byte(`{"text":"help"}`))
	require.Equal(t, http.StatusAccepted, hookRec.Code, hookRec.Body.String())

	f.drainOneTriggerEvent(t)

	f.client.mu.Lock()
	calls := append([]*RemoteCreateAgentRequest(nil), f.client.calls...)
	f.client.mu.Unlock()
	require.Len(t, calls, 1, "stopped target with offline=start must create exactly one agent")
	assert.Equal(t, "triage-worker", calls[0].Config.Template)
	assert.Contains(t, calls[0].Config.Task, "Handle alert for ")
	assert.Contains(t, calls[0].Config.Task, "chat:conv-a1")

	fires := getTriggerHistoryJSON(t, f, userCtx, tr.ID)
	require.Len(t, fires, 1)
	assert.Equal(t, store.TriggerFireStatusFired, fires[0].Status)
	assert.Equal(t, "dispatch_agent", fires[0].DeliveredVia)
	assert.NotEmpty(t, fires[0].TargetAgentID)
	assert.NotEqual(t, stoppedTarget.ID, fires[0].TargetAgentID)

	// Verify no message was sent to the stopped agent directly.
	ag, err := f.sched.store.GetAgent(ctx, fires[0].TargetAgentID)
	require.NoError(t, err)
	assert.Equal(t, "triage-worker", ag.Template)
}

// TestTriggerOfflineStart_Oracle_B_SuspendedTargetUnchanged verifies oracle (b):
// suspended target + offline=start => wake behaviour unchanged (no new agent started).
func TestTriggerOfflineStart_Oracle_B_SuspendedTargetUnchanged(t *testing.T) {
	f := newTriggerDispatchAgentFixture(t, "offline-start-b")
	ctx := context.Background()
	userCtx := f.userAuth(t, f.sched.creator)
	ep := f.createEndpoint(t, userCtx, "offline-start-b-ep")

	t.Run("suspended with wake=true wakes existing target without creating new agent", func(t *testing.T) {
		suspTarget := seedOfflineStartTargetAgent(t, f, "susp-wake-worker", state.PhaseSuspended)

		rec := f.doJSON(t, userCtx, http.MethodPost,
			fmt.Sprintf("/api/v1/projects/%s/triggers", f.sched.proj.ID),
			CreateTriggerRequest{
				Name:   "offline-start-susp-wake",
				Source: TriggerSourceSpec{Kind: store.TriggerSourceKindWebhook, ID: ep.ID},
				Match:  &TriggerMatchSpec{Types: []string{"webhook.susp_wake"}},
				Action: TriggerActionSpec{
					Type:     store.TriggerActionMessage,
					AgentID:  suspTarget.ID,
					Message:  "Wake up for ${event.subject}",
					Wake:     true,
					Offline:  "start",
					Template: "triage-worker",
				},
			})
		require.Equal(t, http.StatusCreated, rec.Code, rec.Body.String())
		var tr TriggerResponse
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &tr))

		// Transition the agent to running once StartAgent is called by wake.
		f.client.mu.Lock()
		beforeCreates := len(f.client.calls)
		f.client.mu.Unlock()

		// Make wake succeed by updating phase to running in a background watcher or mock.
		// Using mockRuntimeBrokerClient: StartAgent succeeds immediately; update store phase
		// when wake polls.
		doneWatch := make(chan struct{})
		go func() {
			defer close(doneWatch)
			deadline := time.Now().Add(5 * time.Second)
			for time.Now().Before(deadline) {
				if f.client.StartCalled() {
					_ = f.sched.store.UpdateAgentStatus(ctx, suspTarget.ID, store.AgentStatusUpdate{
						Phase:    string(state.PhaseRunning),
						Activity: string(state.ActivityIdle),
						Restore:  true,
					})
					return
				}
				time.Sleep(10 * time.Millisecond)
			}
		}()

		hookRec := f.postSignedWebhook(t, ep, "deliv-b-1", "susp_wake", "chat:conv-b1", []byte(`{}`))
		require.Equal(t, http.StatusAccepted, hookRec.Code, hookRec.Body.String())
		f.drainOneTriggerEvent(t)
		<-doneWatch

		f.client.mu.Lock()
		afterCreates := len(f.client.calls)
		f.client.mu.Unlock()
		assert.Equal(t, beforeCreates, afterCreates, "suspended target must NOT create a new agent")

		fires := getTriggerHistoryJSON(t, f, userCtx, tr.ID)
		require.Len(t, fires, 1)
		assert.Equal(t, store.TriggerFireStatusFired, fires[0].Status)
		assert.Equal(t, "message", fires[0].DeliveredVia)
		assert.Equal(t, suspTarget.ID, fires[0].TargetAgentID)
	})

	t.Run("suspended with wake=false does not create a new agent", func(t *testing.T) {
		suspTarget := seedOfflineStartTargetAgent(t, f, "susp-nowake-worker", state.PhaseSuspended)

		rec := f.doJSON(t, userCtx, http.MethodPost,
			fmt.Sprintf("/api/v1/projects/%s/triggers", f.sched.proj.ID),
			CreateTriggerRequest{
				Name:   "offline-start-susp-nowake",
				Source: TriggerSourceSpec{Kind: store.TriggerSourceKindWebhook, ID: ep.ID},
				Match:  &TriggerMatchSpec{Types: []string{"webhook.susp_nowake"}},
				Action: TriggerActionSpec{
					Type:     store.TriggerActionMessage,
					AgentID:  suspTarget.ID,
					Message:  "No wake for ${event.subject}",
					Wake:     false,
					Offline:  "start",
					Template: "triage-worker",
				},
			})
		require.Equal(t, http.StatusCreated, rec.Code, rec.Body.String())
		var tr TriggerResponse
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &tr))

		f.client.mu.Lock()
		beforeCreates := len(f.client.calls)
		f.client.mu.Unlock()

		hookRec := f.postSignedWebhook(t, ep, "deliv-b-2", "susp_nowake", "chat:conv-b2", []byte(`{}`))
		require.Equal(t, http.StatusAccepted, hookRec.Code, hookRec.Body.String())
		f.drainOneTriggerEvent(t)

		f.client.mu.Lock()
		afterCreates := len(f.client.calls)
		f.client.mu.Unlock()
		assert.Equal(t, beforeCreates, afterCreates, "suspended target with wake=false must NOT create a new agent")

		fires := getTriggerHistoryJSON(t, f, userCtx, tr.ID)
		require.Len(t, fires, 1)
		assert.NotEqual(t, store.TriggerFireStatusFired, fires[0].Status)
		assert.Empty(t, fires[0].DeliveredVia)
	})
}

// TestTriggerOfflineStart_Oracle_C_RunningTargetNormalMessage verifies oracle (c):
// running target + offline=start => normal message delivery, delivered_via=message, 0 agents created.
func TestTriggerOfflineStart_Oracle_C_RunningTargetNormalMessage(t *testing.T) {
	f := newTriggerDispatchAgentFixture(t, "offline-start-c")
	userCtx := f.userAuth(t, f.sched.creator)
	ep := f.createEndpoint(t, userCtx, "offline-start-c-ep")

	runningTarget := seedOfflineStartTargetAgent(t, f, "running-worker", state.PhaseRunning)

	rec := f.doJSON(t, userCtx, http.MethodPost,
		fmt.Sprintf("/api/v1/projects/%s/triggers", f.sched.proj.ID),
		CreateTriggerRequest{
			Name:   "offline-start-running",
			Source: TriggerSourceSpec{Kind: store.TriggerSourceKindWebhook, ID: ep.ID},
			Match:  &TriggerMatchSpec{Types: []string{"webhook.received"}},
			Action: TriggerActionSpec{
				Type:     store.TriggerActionMessage,
				AgentID:  runningTarget.ID,
				Message:  "Hello running target for ${event.subject}",
				Offline:  "start",
				Template: "triage-worker",
			},
		})
	require.Equal(t, http.StatusCreated, rec.Code, rec.Body.String())
	var tr TriggerResponse
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &tr))

	hookRec := f.postSignedWebhook(t, ep, "deliv-c-1", "received", "chat:conv-c1", []byte(`{}`))
	require.Equal(t, http.StatusAccepted, hookRec.Code, hookRec.Body.String())
	f.drainOneTriggerEvent(t)

	f.client.mu.Lock()
	created := len(f.client.calls)
	f.client.mu.Unlock()
	assert.Equal(t, 0, created, "running target must not create a new agent")

	fires := getTriggerHistoryJSON(t, f, userCtx, tr.ID)
	require.Len(t, fires, 1)
	assert.Equal(t, store.TriggerFireStatusFired, fires[0].Status)
	assert.Equal(t, "message", fires[0].DeliveredVia)
	assert.Equal(t, runningTarget.ID, fires[0].TargetAgentID)
}

// TestTriggerOfflineStart_Oracle_D_LifecycleRefusedIsAuditedTerminalNoRetry verifies oracle (d):
// a start refused by lifecycle permission (or role ladder) at fire time is an audited
// terminal outcome (status=refused), NOT a retrying error, and creates NO fire_retry queue row.
func TestTriggerOfflineStart_Oracle_D_LifecycleRefusedIsAuditedTerminalNoRetry(t *testing.T) {
	f := newTriggerDispatchAgentFixture(t, "offline-start-d")
	ctx := context.Background()
	userCtx := f.userAuth(t, f.sched.creator)
	ep := f.createEndpoint(t, userCtx, "offline-start-d-ep")

	stoppedTarget := seedOfflineStartTargetAgent(t, f, "refused-start-worker", state.PhaseStopped)

	// Create trigger while creator has full owner permissions.
	rec := f.doJSON(t, userCtx, http.MethodPost,
		fmt.Sprintf("/api/v1/projects/%s/triggers", f.sched.proj.ID),
		CreateTriggerRequest{
			Name:   "offline-start-refused",
			Source: TriggerSourceSpec{Kind: store.TriggerSourceKindWebhook, ID: ep.ID},
			Match:  &TriggerMatchSpec{Types: []string{"webhook.received"}},
			Action: TriggerActionSpec{
				Type:     store.TriggerActionMessage,
				AgentID:  stoppedTarget.ID,
				Message:  "Should be refused on start",
				Offline:  "start",
				Template: "triage-worker",
			},
		})
	require.Equal(t, http.StatusCreated, rec.Code, rec.Body.String())
	var tr TriggerResponse
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &tr))

	// Downgrade creator to a project role that retains agent.message (so
	// firecore and authorizeMessageFire admit the fire) but lacks agent.create
	// (so authorizeOfflineStart refuses the start by lifecycle permission).
	bindings, err := f.sched.store.ListRoleBindingsForPrincipal(ctx, store.RoleBindingPrincipalUser, f.sched.creator.ID)
	require.NoError(t, err)
	for _, b := range bindings {
		require.NoError(t, f.sched.store.DeleteRoleBinding(ctx, b.ID))
	}
	msgOnlyRole, err := f.sched.store.CreateRoleDefinition(ctx, &store.RoleDefinition{
		ID:          api.NewUUID(),
		Name:        "msg-only-no-create-" + api.NewUUID()[:8],
		ScopeType:   store.RoleScopeProject,
		Permissions: []string{"project.read", "agent.read", "agent.message"},
	})
	require.NoError(t, err)
	_, err = f.sched.store.CreateRoleBinding(ctx, &store.RoleBinding{
		ID:               api.NewUUID(),
		RoleDefinitionID: msgOnlyRole.ID,
		PrincipalType:    store.RoleBindingPrincipalUser,
		PrincipalID:      f.sched.creator.ID,
		ScopeType:        store.RoleScopeProject,
		ScopeID:          f.sched.proj.ID,
	})
	require.NoError(t, err)
	// Also transfer project OwnerID so creator has no implicit owner grant.
	proj, err := f.sched.store.GetProject(ctx, f.sched.proj.ID)
	require.NoError(t, err)
	otherOwner := &store.User{
		ID:          api.NewUUID(),
		Email:       "other-owner-d@example.com",
		DisplayName: "Other Owner",
		Role:        store.UserRoleMember,
		Status:      "active",
		Created:     time.Now().UTC(),
	}
	require.NoError(t, f.sched.store.CreateUser(ctx, otherOwner))
	proj.OwnerID = otherOwner.ID
	require.NoError(t, f.sched.store.UpdateProject(ctx, proj))
	require.NoError(t, f.sched.srv.createProjectOwnerRoleBinding(ctx, f.sched.proj.ID, otherOwner.ID))

	hookRec := f.postSignedWebhook(t, ep, "deliv-d-1", "received", "chat:conv-d1", []byte(`{}`))
	require.Equal(t, http.StatusAccepted, hookRec.Code, hookRec.Body.String())
	f.drainOneTriggerEvent(t)

	f.client.mu.Lock()
	created := len(f.client.calls)
	f.client.mu.Unlock()
	assert.Equal(t, 0, created, "refused start must create zero agents")

	otherCtx := f.userAuth(t, otherOwner)
	fires := getTriggerHistoryJSON(t, f, otherCtx, tr.ID)
	require.Len(t, fires, 1)
	assert.Equal(t, store.TriggerFireStatusRefused, fires[0].Status, "lifecycle-refused start must be terminal refused, not waiting/retrying")
	assert.Empty(t, fires[0].DeliveredVia)

	// Assert zero trigger.fire_retry queue items exist for this fire.
	dqStore, ok := f.sched.store.(store.DurableQueueStore)
	require.True(t, ok)
	claimed, err := dqStore.ClaimDurableItems(
		ctx,
		trigger.FireRetryQueueKind,
		"oracle-check",
		time.Now().UTC().Add(time.Hour),
		time.Now().UTC().Add(2*time.Hour),
		10,
		0,
	)
	require.NoError(t, err)
	assert.Empty(t, claimed, "lifecycle-refused start must not enqueue a fire_retry item")
}

// TestTriggerOfflineStart_Oracle_E_ConcurrentEventsSameSubjectReuseStartsOneAgent verifies oracle (e):
// two concurrent events on the same subject (chat:<conversation>) with on-subject reuse
// serialize via existing subject claims so exactly one agent is created.
func TestTriggerOfflineStart_Oracle_E_ConcurrentEventsSameSubjectReuseStartsOneAgent(t *testing.T) {
	f := newTriggerDispatchAgentFixture(t, "offline-start-e")
	ctx := context.Background()
	userCtx := f.userAuth(t, f.sched.creator)
	ep := f.createEndpoint(t, userCtx, "offline-start-e-ep")

	stoppedTarget := seedOfflineStartTargetAgent(t, f, "conc-worker", state.PhaseStopped)

	rec := f.doJSON(t, userCtx, http.MethodPost,
		fmt.Sprintf("/api/v1/projects/%s/triggers", f.sched.proj.ID),
		CreateTriggerRequest{
			Name:   "offline-start-reuse-conc",
			Source: TriggerSourceSpec{Kind: store.TriggerSourceKindWebhook, ID: ep.ID},
			Match:  &TriggerMatchSpec{Types: []string{"webhook.received"}},
			Subject: &TriggerSubjectSpec{
				Mode: store.TriggerSubjectModeReuse,
			},
			Action: TriggerActionSpec{
				Type:     store.TriggerActionMessage,
				AgentID:  stoppedTarget.ID,
				Message:  "Chat message for ${event.subject}",
				Offline:  "start",
				Template: "triage-worker",
			},
		})
	require.Equal(t, http.StatusCreated, rec.Code, rec.Body.String())
	var tr TriggerResponse
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &tr))

	// Post two events for the same conversation subject.
	hook1 := f.postSignedWebhook(t, ep, "deliv-e-1", "received", "chat:conv-shared", []byte(`{"n":1}`))
	require.Equal(t, http.StatusAccepted, hook1.Code, hook1.Body.String())
	hook2 := f.postSignedWebhook(t, ep, "deliv-e-2", "received", "chat:conv-shared", []byte(`{"n":2}`))
	require.Equal(t, http.StatusAccepted, hook2.Code, hook2.Body.String())

	// Drain both concurrently with two dispatchers to prove subject claims serialize them.
	q := f.sched.srv.TriggerEventQueue()
	require.NotNil(t, q)
	dqStore, ok := f.sched.store.(store.DurableQueueStore)
	require.True(t, ok)

	tDisp1, err := f.sched.srv.newTriggerDispatcher(q)
	require.NoError(t, err)
	tDisp2, err := f.sched.srv.newTriggerDispatcher(q)
	require.NoError(t, err)

	nowClaim := time.Now().UTC()
	items, err := dqStore.ClaimDurableItems(
		ctx,
		trigger.EventQueueKind,
		"oracle-e-conc",
		nowClaim,
		nowClaim.Add(time.Minute),
		2,
		0,
	)
	require.NoError(t, err)
	require.Len(t, items, 2)

	results := make([]durablequeue.Result, 2)
	var wg sync.WaitGroup
	start := make(chan struct{})
	for i, it := range items {
		wg.Add(1)
		disp := tDisp1
		if i == 1 {
			disp = tDisp2
		}
		go func(idx int, d *trigger.Dispatcher, qItem store.DurableQueueRow) {
			defer wg.Done()
			<-start
			results[idx] = d.HandleItem(ctx, durablequeue.Item{
				Seq:      qItem.Seq,
				Kind:     qItem.Kind,
				Payload:  qItem.Payload,
				DedupKey: qItem.DedupKey,
				Attempts: qItem.Attempts,
			}, nil)
		}(i, disp, it)
	}
	close(start)
	wg.Wait()

	// If one event was deferred due to the in-flight claim race, mark the started
	// agent running and re-drive the deferred event so both complete.
	f.client.mu.Lock()
	createdCalls := append([]*RemoteCreateAgentRequest(nil), f.client.calls...)
	f.client.mu.Unlock()
	require.Len(t, createdCalls, 1, "two concurrent events for one subject with reuse must start exactly ONE agent")

	createdAgentID := createdCalls[0].ID
	require.NoError(t, f.sched.store.UpdateAgentStatus(ctx, createdAgentID, store.AgentStatusUpdate{
		Phase:    string(state.PhaseRunning),
		Activity: string(state.ActivityIdle),
		Restore:  true,
	}))

	for i, res := range results {
		if !res.Done {
			// Advance dispatcher clock past ReuseDeferBackoff so the deferred
			// fire promotes and delivers to the bound reused agent.
			retryNow := res.RetryAt.Add(time.Second)
			if retryNow.IsZero() {
				retryNow = time.Now().UTC().Add(time.Minute)
			}
			tDispRetry, dErr := trigger.NewDispatcher(trigger.DispatcherConfig{
				Core:          serverTriggerCore{srv: f.sched.srv},
				Store:         f.sched.store,
				SubjectClaims: trigger.NewSubjectClaims(f.sched.store, f.sched.store, func() time.Time { return retryNow }),
				Now:           func() time.Time { return retryNow },
			})
			require.NoError(t, dErr)
			res2 := tDispRetry.HandleItem(ctx, durablequeue.Item{
				Seq:      items[i].Seq,
				Kind:     items[i].Kind,
				Payload:  items[i].Payload,
				DedupKey: items[i].DedupKey,
				Attempts: items[i].Attempts + 1,
			}, nil)
			require.True(t, res2.Done, "deferred second event must complete on reuse retry (err=%v retryAt=%v)", res2.Err, res2.RetryAt)
		}
	}

	f.client.mu.Lock()
	finalCreated := len(f.client.calls)
	f.client.mu.Unlock()
	assert.Equal(t, 1, finalCreated, "total created agents must remain 1 after second event finishes")

	fires := getTriggerHistoryJSON(t, f, userCtx, tr.ID)
	require.Len(t, fires, 2)
	var dispatchCount, messageCount int
	for _, fire := range fires {
		assert.Equal(t, store.TriggerFireStatusFired, fire.Status)
		assert.Equal(t, createdAgentID, fire.TargetAgentID)
		switch fire.DeliveredVia {
		case "dispatch_agent":
			dispatchCount++
		case "message":
			messageCount++
		}
	}
	assert.Equal(t, 1, dispatchCount, "first event must record delivered_via=dispatch_agent")
	assert.Equal(t, 1, messageCount, "second event must record delivered_via=message on the reused agent")
}

// TestTriggerOfflineStart_Oracle_F_MissingTemplateReturns400 verifies oracle (f):
// offline=start without a template returns HTTP 400 at create and update.
func TestTriggerOfflineStart_Oracle_F_MissingTemplateReturns400(t *testing.T) {
	f := newTriggerDispatchAgentFixture(t, "offline-start-f")
	ctx := context.Background()
	existingBindings, err := f.sched.store.ListRoleBindingsForPrincipal(ctx, store.RoleBindingPrincipalUser, f.sched.creator.ID)
	require.NoError(t, err)
	for _, b := range existingBindings {
		require.NoError(t, f.sched.store.DeleteRoleBinding(ctx, b.ID))
	}
	require.NoError(t, f.sched.srv.createProjectOwnerRoleBinding(ctx, f.sched.proj.ID, f.sched.creator.ID))
	userCtx := f.userAuth(t, f.sched.creator)
	ep := f.createEndpoint(t, userCtx, "offline-start-f-ep")

	target := seedOfflineStartTargetAgent(t, f, "missing-tmpl-worker", state.PhaseRunning)

	t.Run("create without template returns 400", func(t *testing.T) {
		rec := f.doJSON(t, userCtx, http.MethodPost,
			fmt.Sprintf("/api/v1/projects/%s/triggers", f.sched.proj.ID),
			CreateTriggerRequest{
				Name:   "offline-start-no-tmpl",
				Source: TriggerSourceSpec{Kind: store.TriggerSourceKindWebhook, ID: ep.ID},
				Action: TriggerActionSpec{
					Type:    store.TriggerActionMessage,
					AgentID: target.ID,
					Message: "Missing template",
					Offline: "start",
				},
			})
		require.Equal(t, http.StatusBadRequest, rec.Code, rec.Body.String())
		assert.Contains(t, rec.Body.String(), "template")
	})

	t.Run("update to offline=start without template returns 400", func(t *testing.T) {
		createRec := f.doJSON(t, userCtx, http.MethodPost,
			fmt.Sprintf("/api/v1/projects/%s/triggers", f.sched.proj.ID),
			CreateTriggerRequest{
				Name:   "offline-start-update-no-tmpl",
				Source: TriggerSourceSpec{Kind: store.TriggerSourceKindWebhook, ID: ep.ID},
				Action: TriggerActionSpec{
					Type:    store.TriggerActionMessage,
					AgentID: target.ID,
					Message: "Initially skip",
					Offline: MessageOfflineSkip,
				},
			})
		require.Equal(t, http.StatusCreated, createRec.Code, createRec.Body.String())
		var tr TriggerResponse
		require.NoError(t, json.Unmarshal(createRec.Body.Bytes(), &tr))

		patchRec := f.doJSON(t, userCtx, http.MethodPatch,
			fmt.Sprintf("/api/v1/projects/%s/triggers/%s", f.sched.proj.ID, tr.ID),
			UpdateTriggerRequest{
				Action: &TriggerActionSpec{
					Type:    store.TriggerActionMessage,
					AgentID: target.ID,
					Message: "Switched to start without template",
					Offline: "start",
				},
			})
		require.Equal(t, http.StatusBadRequest, patchRec.Code, patchRec.Body.String())
		assert.Contains(t, patchRec.Body.String(), "template")
	})
}

// TestTriggerOfflineStart_Oracle_C1_AbsentBySlug verifies arch contract condition C1:
// offline:start with a target named by slug:
//   - (i) an absent target is created in the trigger's project under that name;
//   - (ii) a soft-deleted agent with the same slug is NOT resurrected (its deleted_at
//     remains non-zero and a brand-new agent with a new UUID is created under that slug);
//   - (iii) a running agent with the same slug gets a normal message (delivered_via=message).
func TestTriggerOfflineStart_Oracle_C1_AbsentBySlug(t *testing.T) {
	f := newTriggerDispatchAgentFixture(t, "offline-start-c1")
	ctx := context.Background()
	userCtx := f.userAuth(t, f.sched.creator)
	ep := f.createEndpoint(t, userCtx, "offline-start-c1-ep")

	t.Run("(i) absent target named by slug creates agent in trigger project under that name", func(t *testing.T) {
		rec := f.doJSON(t, userCtx, http.MethodPost,
			fmt.Sprintf("/api/v1/projects/%s/triggers", f.sched.proj.ID),
			CreateTriggerRequest{
				Name:   "offline-start-c1-absent",
				Source: TriggerSourceSpec{Kind: store.TriggerSourceKindWebhook, ID: ep.ID},
				Match:  &TriggerMatchSpec{Types: []string{"webhook.c1_absent"}},
				Action: TriggerActionSpec{
					Type:      store.TriggerActionMessage,
					AgentName: "absent-slug-bot",
					Message:   "Hello absent slug ${event.subject}",
					Offline:   MessageOfflineStart,
					Template:  "triage-worker",
				},
			})
		require.Equal(t, http.StatusCreated, rec.Code, rec.Body.String())
		var tr TriggerResponse
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &tr))
		assert.Empty(t, tr.Action.AgentID)
		assert.Equal(t, "absent-slug-bot", tr.Action.AgentName)

		f.client.mu.Lock()
		beforeCreates := len(f.client.calls)
		f.client.mu.Unlock()

		hookRec := f.postSignedWebhook(t, ep, "deliv-c1-1", "c1_absent", "chat:conv-c1-1", []byte(`{}`))
		require.Equal(t, http.StatusAccepted, hookRec.Code, hookRec.Body.String())
		f.drainOneTriggerEvent(t)

		f.client.mu.Lock()
		newCalls := append([]*RemoteCreateAgentRequest(nil), f.client.calls[beforeCreates:]...)
		f.client.mu.Unlock()
		require.Len(t, newCalls, 1)
		assert.Equal(t, "absent-slug-bot", newCalls[0].Slug)
		assert.Equal(t, "triage-worker", newCalls[0].Config.Template)

		fires := getTriggerHistoryJSON(t, f, userCtx, tr.ID)
		require.Len(t, fires, 1)
		assert.Equal(t, store.TriggerFireStatusFired, fires[0].Status)
		assert.Equal(t, store.TriggerFireDeliveredViaDispatchAgent, fires[0].DeliveredVia)

		created, err := f.sched.store.GetAgent(ctx, fires[0].TargetAgentID)
		require.NoError(t, err)
		assert.Equal(t, f.sched.proj.ID, created.ProjectID)
		assert.Equal(t, "absent-slug-bot", created.Slug)
	})

	t.Run("(ii) soft-deleted agent with same slug is NOT resurrected; new agent is created", func(t *testing.T) {
		deletedAgent := seedOfflineStartTargetAgent(t, f, "softdel-slug-bot", state.PhaseStopped)
		deletedAt := time.Now().UTC().Truncate(time.Second)
		markAgentSoftDeletedAt(t, ctx, f.sched.store, deletedAgent.ID, deletedAt)

		rec := f.doJSON(t, userCtx, http.MethodPost,
			fmt.Sprintf("/api/v1/projects/%s/triggers", f.sched.proj.ID),
			CreateTriggerRequest{
				Name:   "offline-start-c1-softdel",
				Source: TriggerSourceSpec{Kind: store.TriggerSourceKindWebhook, ID: ep.ID},
				Match:  &TriggerMatchSpec{Types: []string{"webhook.c1_softdel"}},
				Action: TriggerActionSpec{
					Type:      store.TriggerActionMessage,
					AgentName: "softdel-slug-bot",
					Message:   "Start fresh for soft-deleted slug",
					Offline:   MessageOfflineStart,
					Template:  "triage-worker",
				},
			})
		require.Equal(t, http.StatusCreated, rec.Code, rec.Body.String())
		var tr TriggerResponse
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &tr))
		assert.Empty(t, tr.Action.AgentID, "soft-deleted target must not be bound by ID")

		f.client.mu.Lock()
		beforeCreates := len(f.client.calls)
		f.client.mu.Unlock()

		hookRec := f.postSignedWebhook(t, ep, "deliv-c1-2", "c1_softdel", "chat:conv-c1-2", []byte(`{}`))
		require.Equal(t, http.StatusAccepted, hookRec.Code, hookRec.Body.String())
		f.drainOneTriggerEvent(t)

		f.client.mu.Lock()
		newCalls := append([]*RemoteCreateAgentRequest(nil), f.client.calls[beforeCreates:]...)
		f.client.mu.Unlock()
		require.Len(t, newCalls, 1)

		fires := getTriggerHistoryJSON(t, f, userCtx, tr.ID)
		require.Len(t, fires, 1)
		assert.Equal(t, store.TriggerFireStatusFired, fires[0].Status)
		assert.Equal(t, store.TriggerFireDeliveredViaDispatchAgent, fires[0].DeliveredVia)
		assert.NotEqual(t, deletedAgent.ID, fires[0].TargetAgentID, "must create a new agent row, not resurrect the soft-deleted agent")

		// Confirm the soft-deleted row remains soft-deleted.
		oldRow, err := f.sched.store.GetAgent(ctx, deletedAgent.ID)
		require.NoError(t, err)
		assert.False(t, oldRow.DeletedAt.IsZero(), "soft-deleted agent row must remain soft-deleted")

		// Confirm the new agent exists in the trigger's project. Because the
		// soft-deleted row still holds the (project_id, slug) uniqueness slot,
		// NameConflict defaults to suffix and creates a brand-new suffixed slug.
		newRow, err := f.sched.store.GetAgent(ctx, fires[0].TargetAgentID)
		require.NoError(t, err)
		assert.True(t, newRow.DeletedAt.IsZero())
		assert.Equal(t, f.sched.proj.ID, newRow.ProjectID)
		assert.True(t, newRow.Slug == "softdel-slug-bot" || len(newRow.Slug) > len("softdel-slug-bot-") && newRow.Slug[:len("softdel-slug-bot-")] == "softdel-slug-bot-",
			"expected new agent slug to be softdel-slug-bot or softdel-slug-bot-<hex>, got %q", newRow.Slug)
	})

	t.Run("(iii) running agent with same slug gets a normal message", func(t *testing.T) {
		runningAgent := seedOfflineStartTargetAgent(t, f, "running-slug-bot", state.PhaseRunning)

		rec := f.doJSON(t, userCtx, http.MethodPost,
			fmt.Sprintf("/api/v1/projects/%s/triggers", f.sched.proj.ID),
			CreateTriggerRequest{
				Name:   "offline-start-c1-running",
				Source: TriggerSourceSpec{Kind: store.TriggerSourceKindWebhook, ID: ep.ID},
				Match:  &TriggerMatchSpec{Types: []string{"webhook.c1_running"}},
				Action: TriggerActionSpec{
					Type:      store.TriggerActionMessage,
					AgentName: "running-slug-bot",
					Message:   "Deliver directly to running slug",
					Offline:   MessageOfflineStart,
					Template:  "triage-worker",
				},
			})
		require.Equal(t, http.StatusCreated, rec.Code, rec.Body.String())
		var tr TriggerResponse
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &tr))

		f.client.mu.Lock()
		beforeCreates := len(f.client.calls)
		f.client.mu.Unlock()

		hookRec := f.postSignedWebhook(t, ep, "deliv-c1-3", "c1_running", "chat:conv-c1-3", []byte(`{}`))
		require.Equal(t, http.StatusAccepted, hookRec.Code, hookRec.Body.String())
		f.drainOneTriggerEvent(t)

		f.client.mu.Lock()
		afterCreates := len(f.client.calls)
		f.client.mu.Unlock()
		assert.Equal(t, beforeCreates, afterCreates, "running target by slug must not create a new agent")

		fires := getTriggerHistoryJSON(t, f, userCtx, tr.ID)
		require.Len(t, fires, 1)
		assert.Equal(t, store.TriggerFireStatusFired, fires[0].Status)
		assert.Equal(t, store.TriggerFireDeliveredViaMessage, fires[0].DeliveredVia)
		assert.Equal(t, runningAgent.ID, fires[0].TargetAgentID)
	})
}

// TestTriggerOfflineStart_Oracle_C2_ChatSourceAcceptedAndNonReplayWebhookRefused verifies arch
// contract condition C2:
//   - offline:start is ACCEPTED on a chat-source trigger (chat is ReplayProtected) and fires
//     end-to-end on a chat event;
//   - offline:start is REFUSED with 400 source_not_replay_protected (same as dispatch_agent)
//     on a non-replay-protected webhook endpoint.
func TestTriggerOfflineStart_Oracle_C2_ChatSourceAcceptedAndNonReplayWebhookRefused(t *testing.T) {
	f := newTriggerDispatchAgentFixture(t, "offline-start-c2")
	ctx := context.Background()
	userCtx := f.userAuth(t, f.sched.creator)

	// Enable both hub.triggers and hub.chat_triggers.
	var active []experiments.Experiment
	for _, e := range f.sched.srv.experimentRegistry().All() {
		if e.Name == experiments.Triggers || e.Name == experiments.ChatTriggers {
			e.Default = true
		}
		active = append(active, e)
	}
	reg, err := experiments.NewRegistry(active, nil)
	require.NoError(t, err)
	f.sched.srv.experiments = reg

	t.Run("chat-source trigger accepts offline=start and fires on chat event", func(t *testing.T) {
		projID := f.sched.proj.ID
		conv := &store.Conversation{
			ID:          api.NewUUID(),
			Kind:        "group",
			Surface:     "native",
			DisplayName: "ops-chat",
			ProjectID:   &projID,
		}
		require.NoError(t, f.sched.store.CreateConversation(ctx, conv))
		require.NoError(t, f.sched.store.AddParticipant(ctx, &store.ConversationParticipant{
			ID:             api.NewUUID(),
			ConversationID: conv.ID,
			PrincipalKind:  "user",
			PrincipalID:    f.sched.creator.ID,
			Role:           "member",
			JoinedAt:       time.Now().UTC(),
		}))
		require.NoError(t, f.sched.store.CreateChatTriggerBinding(ctx, &store.ChatTriggerBinding{
			ID:             api.NewUUID(),
			ProjectID:      projID,
			ConversationID: conv.ID,
			BoundBy:        f.sched.creator.ID,
			CreatedAt:      time.Now().UTC(),
		}))

		stoppedTarget := seedOfflineStartTargetAgent(t, f, "chat-stopped-bot", state.PhaseStopped)

		rec := f.doJSON(t, userCtx, http.MethodPost,
			fmt.Sprintf("/api/v1/projects/%s/triggers", projID),
			CreateTriggerRequest{
				Name:   "chat-offline-start",
				Source: TriggerSourceSpec{Kind: store.TriggerSourceKindChat, ID: conv.ID},
				Match:  &TriggerMatchSpec{Types: []string{"chat.message.text"}},
				Action: TriggerActionSpec{
					Type:     store.TriggerActionMessage,
					AgentID:  stoppedTarget.ID,
					Message:  "Chat alert on ${event.subject}",
					Offline:  MessageOfflineStart,
					Template: "triage-worker",
				},
			})
		require.Equal(t, http.StatusCreated, rec.Code, rec.Body.String())
		var tr TriggerResponse
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &tr))
		assert.Equal(t, MessageOfflineStart, tr.Action.Offline)
		assert.Equal(t, "triage-worker", tr.Action.Template)

		// Emit a real chat trigger event through the production emission adapter and drain it.
		now := time.Now().UTC().Truncate(time.Second)
		f.sched.srv.emitChatTriggerEvent(ctx, chatTriggerEmitInput{
			ProjectID:      projID,
			ConversationID: conv.ID,
			MessageID:      api.NewUUID(),
			CreatedAt:      now,
			MessageType:    "chat",
			Body:           "prod is down",
			SenderKind:     "user",
			SenderID:       f.sched.creator.ID,
			SenderName:     f.sched.creator.DisplayName,
		})

		f.client.mu.Lock()
		beforeCreates := len(f.client.calls)
		f.client.mu.Unlock()

		f.drainOneTriggerEvent(t)

		f.client.mu.Lock()
		newCalls := append([]*RemoteCreateAgentRequest(nil), f.client.calls[beforeCreates:]...)
		f.client.mu.Unlock()
		require.Len(t, newCalls, 1, "chat-driven offline=start fire must start one agent")
		assert.Equal(t, "triage-worker", newCalls[0].Config.Template)

		fires := getTriggerHistoryJSON(t, f, userCtx, tr.ID)
		require.Len(t, fires, 1)
		assert.Equal(t, store.TriggerFireStatusFired, fires[0].Status)
		assert.Equal(t, store.TriggerFireDeliveredViaDispatchAgent, fires[0].DeliveredVia)
	})

	t.Run("non-replay-protected webhook endpoint refuses offline=start with 400 source_not_replay_protected", func(t *testing.T) {
		// Create a webhook endpoint with signatureMode="github_v1" (HMAC body-only, non-replay-protected).
		epRec := f.doJSON(t, userCtx, http.MethodPost,
			fmt.Sprintf("/api/v1/projects/%s/webhook-endpoints", f.sched.proj.ID),
			map[string]any{
				"name":          "no-replay-ep",
				"signatureMode": store.WebhookSignatureModeGitHubV1,
			})
		require.Equal(t, http.StatusCreated, epRec.Code, epRec.Body.String())
		var ep WebhookEndpointCreatedResponse
		require.NoError(t, json.Unmarshal(epRec.Body.Bytes(), &ep))

		target := seedOfflineStartTargetAgent(t, f, "noreplay-target", state.PhaseRunning)

		rec := f.doJSON(t, userCtx, http.MethodPost,
			fmt.Sprintf("/api/v1/projects/%s/triggers", f.sched.proj.ID),
			CreateTriggerRequest{
				Name:   "offline-start-no-replay",
				Source: TriggerSourceSpec{Kind: store.TriggerSourceKindWebhook, ID: ep.ID},
				Action: TriggerActionSpec{
					Type:     store.TriggerActionMessage,
					AgentID:  target.ID,
					Message:  "Should be refused on non-replay endpoint",
					Offline:  MessageOfflineStart,
					Template: "triage-worker",
				},
			})
		require.Equal(t, http.StatusBadRequest, rec.Code, rec.Body.String())
		assert.Contains(t, rec.Body.String(), "source_not_replay_protected")
	})
}

// TestTriggerOfflineStart_Oracle_R2_WebhookDowngradeRefusedWith409 verifies R2:
// downgrading a replay-protected webhook endpoint's signatureMode to a
// non-replay-protected mode while an active message+offline:start trigger
// depends on it returns 409 replay_protected_triggers_exist. Pausing the
// trigger allows the downgrade; attempting to resume it then fails with 400
// source_not_replay_protected.
func TestTriggerOfflineStart_Oracle_R2_WebhookDowngradeRefusedWith409(t *testing.T) {
	f := newTriggerDispatchAgentFixture(t, "offline-start-r2")
	ctx := context.Background()
	r2Role, err := f.sched.store.CreateRoleDefinition(ctx, &store.RoleDefinition{
		ID:          api.NewUUID(),
		Name:        "r2-ep-admin-" + api.NewUUID()[:8],
		ScopeType:   store.RoleScopeProject,
		Permissions: []string{"webhook_endpoint.update", "trigger.update"},
	})
	require.NoError(t, err)
	_, err = f.sched.store.CreateRoleBinding(ctx, &store.RoleBinding{
		ID:               api.NewUUID(),
		RoleDefinitionID: r2Role.ID,
		PrincipalType:    store.RoleBindingPrincipalUser,
		PrincipalID:      f.sched.creator.ID,
		ScopeType:        store.RoleScopeProject,
		ScopeID:          f.sched.proj.ID,
	})
	require.NoError(t, err)
	userCtx := f.userAuth(t, f.sched.creator)
	ep := f.createEndpoint(t, userCtx, "offline-start-r2-ep")

	stoppedTarget := seedOfflineStartTargetAgent(t, f, "r2-worker", state.PhaseStopped)

	rec := f.doJSON(t, userCtx, http.MethodPost,
		fmt.Sprintf("/api/v1/projects/%s/triggers", f.sched.proj.ID),
		CreateTriggerRequest{
			Name:   "offline-start-r2-trig",
			Source: TriggerSourceSpec{Kind: store.TriggerSourceKindWebhook, ID: ep.ID},
			Action: TriggerActionSpec{
				Type:     store.TriggerActionMessage,
				AgentID:  stoppedTarget.ID,
				Message:  "Handle event",
				Offline:  MessageOfflineStart,
				Template: "triage-worker",
			},
		})
	require.Equal(t, http.StatusCreated, rec.Code, rec.Body.String())
	var tr TriggerResponse
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &tr))

	// Attempt to downgrade signatureMode while trigger is active -> 409.
	patchRec := f.doJSON(t, userCtx, http.MethodPatch,
		fmt.Sprintf("/api/v1/projects/%s/webhook-endpoints/%s", f.sched.proj.ID, ep.ID),
		map[string]any{"signatureMode": store.WebhookSignatureModeGitHubV1})
	require.Equal(t, http.StatusConflict, patchRec.Code, patchRec.Body.String())
	assert.Contains(t, patchRec.Body.String(), "replay_protected_triggers_exist")

	// Pause the trigger -> downgrade must now succeed.
	pauseRec := f.doJSON(t, userCtx, http.MethodPost,
		fmt.Sprintf("/api/v1/projects/%s/triggers/%s/pause", f.sched.proj.ID, tr.ID),
		nil)
	require.Equal(t, http.StatusOK, pauseRec.Code, pauseRec.Body.String())

	patchRec2 := f.doJSON(t, userCtx, http.MethodPatch,
		fmt.Sprintf("/api/v1/projects/%s/webhook-endpoints/%s", f.sched.proj.ID, ep.ID),
		map[string]any{"signatureMode": store.WebhookSignatureModeGitHubV1})
	require.Equal(t, http.StatusOK, patchRec2.Code, patchRec2.Body.String())

	// Attempting to resume the trigger on the downgraded endpoint -> 400 source_not_replay_protected.
	resumeRec := f.doJSON(t, userCtx, http.MethodPost,
		fmt.Sprintf("/api/v1/projects/%s/triggers/%s/resume", f.sched.proj.ID, tr.ID),
		nil)
	require.Equal(t, http.StatusBadRequest, resumeRec.Code, resumeRec.Body.String())
	assert.Contains(t, resumeRec.Body.String(), "source_not_replay_protected")
}

// TestTriggerOfflineStart_Oracle_R3_GitHubOwnAppBotSenderRefused verifies R3:
// an own-App bot sender event on a GitHub trigger with message+offline:start
// is refused by the action-keyed PreFireRefusal / githubBotSenderRefusal guard
// with 0 agents created and the exact same audited refusal outcome as
// dispatch_agent.
func TestTriggerOfflineStart_Oracle_R3_GitHubOwnAppBotSenderRefused(t *testing.T) {
	f := newTriggerDispatchAgentFixture(t, "offline-start-r3")
	ctx := context.Background()
	userCtx := f.userAuth(t, f.sched.creator)

	// Enable hub.triggers and hub.github_triggers and configure own GitHub App identity.
	var active []experiments.Experiment
	for _, e := range f.sched.srv.experimentRegistry().All() {
		if e.Name == experiments.Triggers || e.Name == experiments.GitHubTriggers {
			e.Default = true
		}
		active = append(active, e)
	}
	reg, err := experiments.NewRegistry(active, nil)
	require.NoError(t, err)
	f.sched.srv.experiments = reg

	f.sched.srv.config.GitHubAppConfig.AppID = 778899
	f.sched.srv.config.GitHubAppConfig.AppSlug = "scion-bot"
	f.sched.srv.config.GitHubAppConfig.WebhooksEnabled = true

	const instID int64 = 8301
	createAssocInstallation(t, f.sched.store, instID, "acme", "acme/widgets")
	admin := createAssocAdmin(t, f.sched.store, "r3-admin")
	proj, err := f.sched.store.GetProject(ctx, f.sched.proj.ID)
	require.NoError(t, err)
	const remote = "https://github.com/acme/widgets"
	proj.GitRemote = remote
	instCopy := instID
	proj.GitHubInstallationID = &instCopy
	proj.GitHubAppStatus = &store.GitHubAppProjectStatus{
		State:       store.GitHubAppStateOK,
		LastChecked: time.Now().UTC(),
	}
	require.NoError(t, f.sched.store.UpdateProject(ctx, proj))
	setAdminBinding(t, f.sched.store, proj, instID, "github.com/acme/widgets", admin.ID)
	f.sched.srv.invalidateGitHubAssociation(proj.ID)

	stoppedTarget := seedOfflineStartTargetAgent(t, f, "r3-stopped-worker", state.PhaseStopped)

	rec := f.doJSON(t, userCtx, http.MethodPost,
		fmt.Sprintf("/api/v1/projects/%s/triggers", f.sched.proj.ID),
		CreateTriggerRequest{
			Name:   "gh-offline-start-bot-guard",
			Source: TriggerSourceSpec{Kind: store.TriggerSourceKindGitHub, ID: ""},
			Match:  &TriggerMatchSpec{Types: []string{"github.issue_comment.created"}},
			Action: TriggerActionSpec{
				Type:        store.TriggerActionMessage,
				AgentID:     stoppedTarget.ID,
				Message:     "Handle issue comment",
				Offline:     MessageOfflineStart,
				Template:    "triage-worker",
				GithubToken: DispatchAgentGitHubTokenInstallation,
			},
		})
	require.Equal(t, http.StatusCreated, rec.Code, rec.Body.String())
	var tr TriggerResponse
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &tr))

	// Enqueue a GitHub event authored by the Hub's own GitHub App bot.
	evID := api.NewUUID()
	now := time.Now().UTC().Truncate(time.Second)
	ev := &store.TriggerEvent{
		ID:           evID,
		ProjectID:    f.sched.proj.ID,
		SourceKind:   store.TriggerSourceKindGitHub,
		SourceID:     "8301",
		Type:         "github.issue_comment.created",
		Subject:      "github:acme/widgets#42",
		DedupKey:     "gh-deliv-r3-1",
		BodySHA256:   "sha-r3-1",
		Payload:      `{"action":"created"}`,
		PayloadBytes: 20,
		Attributes: map[string]string{
			"sender_type":          "Bot",
			"sender":               "scion-bot[bot]",
			"performed_via_app_id": "778899",
		},
		OccurredAt: now,
		ReceivedAt: now,
	}
	require.NoError(t, f.sched.store.CreateTriggerEvent(ctx, ev))
	rawQPayload, err := json.Marshal(trigger.EventQueuePayload{
		Version: trigger.EventQueuePayloadVersion,
		EventID: ev.ID,
	})
	require.NoError(t, err)
	dqStore, ok := f.sched.store.(store.DurableQueueStore)
	require.True(t, ok)
	_, err = dqStore.EnqueueDurableItem(ctx, nil, store.DurableQueueRow{
		Kind:          trigger.EventQueueKind,
		DedupKey:      ev.ID,
		ProjectID:     f.sched.proj.ID,
		Payload:       rawQPayload,
		CreatedAt:     now,
		NotBefore:     now,
		NextAttemptAt: now,
	})
	require.NoError(t, err)

	f.client.mu.Lock()
	beforeCreates := len(f.client.calls)
	f.client.mu.Unlock()

	f.drainOneTriggerEvent(t)

	f.client.mu.Lock()
	afterCreates := len(f.client.calls)
	f.client.mu.Unlock()
	assert.Equal(t, beforeCreates, afterCreates, "own-App bot sender must create zero agents")

	fires := getTriggerHistoryJSON(t, f, userCtx, tr.ID)
	require.Len(t, fires, 1)
	assert.Equal(t, store.TriggerFireStatusRefused, fires[0].Status)
	assert.Equal(t, "github own app event", fires[0].Error)
	assert.Empty(t, fires[0].DeliveredVia)
}

// TestTriggerOfflineStart_Oracle_SkipModeConcurrentStartsOneAgent verifies
// skip-mode concurrency for message+offline:start: two concurrent events on the
// same subject with subject_mode=skip serialize via persistent subject claims
// so exactly one agent is created and the second fire is skipped (subject busy).
func TestTriggerOfflineStart_Oracle_SkipModeConcurrentStartsOneAgent(t *testing.T) {
	f := newTriggerDispatchAgentFixture(t, "offline-start-skip-conc")
	userCtx := f.userAuth(t, f.sched.creator)
	ep := f.createEndpoint(t, userCtx, "offline-start-skip-conc-ep")

	stoppedTarget := seedOfflineStartTargetAgent(t, f, "skip-conc-worker", state.PhaseStopped)

	rec := f.doJSON(t, userCtx, http.MethodPost,
		fmt.Sprintf("/api/v1/projects/%s/triggers", f.sched.proj.ID),
		CreateTriggerRequest{
			Name:   "offline-start-skip-conc",
			Source: TriggerSourceSpec{Kind: store.TriggerSourceKindWebhook, ID: ep.ID},
			Match:  &TriggerMatchSpec{Types: []string{"webhook.received"}},
			Subject: &TriggerSubjectSpec{
				Mode: store.TriggerSubjectModeSkip,
			},
			Action: TriggerActionSpec{
				Type:     store.TriggerActionMessage,
				AgentID:  stoppedTarget.ID,
				Message:  "Skip-mode concurrent event",
				Offline:  MessageOfflineStart,
				Template: "triage-worker",
			},
		})
	require.Equal(t, http.StatusCreated, rec.Code, rec.Body.String())
	var tr TriggerResponse
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &tr))

	const subj = "chat:conv-skip-conc-1"
	h1 := f.postSignedWebhook(t, ep, "deliv-skip-1", "received", subj, []byte(`{"seq":1}`))
	require.Equal(t, http.StatusAccepted, h1.Code, h1.Body.String())
	h2 := f.postSignedWebhook(t, ep, "deliv-skip-2", "received", subj, []byte(`{"seq":2}`))
	require.Equal(t, http.StatusAccepted, h2.Code, h2.Body.String())

	ctx := context.Background()
	q := f.sched.srv.TriggerEventQueue()
	require.NotNil(t, q)
	dqStore, ok := f.sched.store.(store.DurableQueueStore)
	require.True(t, ok)

	tDisp1, err := f.sched.srv.newTriggerDispatcher(q)
	require.NoError(t, err)
	tDisp2, err := f.sched.srv.newTriggerDispatcher(q)
	require.NoError(t, err)

	nowClaim := time.Now().UTC()
	items, err := dqStore.ClaimDurableItems(
		ctx,
		trigger.EventQueueKind,
		"oracle-skip-conc",
		nowClaim,
		nowClaim.Add(time.Minute),
		2,
		0,
	)
	require.NoError(t, err)
	require.Len(t, items, 2)

	f.client.mu.Lock()
	beforeCreates := len(f.client.calls)
	f.client.mu.Unlock()

	var wg sync.WaitGroup
	start := make(chan struct{})
	for i, it := range items {
		wg.Add(1)
		disp := tDisp1
		if i == 1 {
			disp = tDisp2
		}
		go func(d *trigger.Dispatcher, qItem store.DurableQueueRow) {
			defer wg.Done()
			<-start
			_ = d.HandleItem(ctx, durablequeue.Item{
				Seq:      qItem.Seq,
				Kind:     qItem.Kind,
				Payload:  qItem.Payload,
				DedupKey: qItem.DedupKey,
				Attempts: qItem.Attempts,
			}, nil)
		}(disp, it)
	}
	close(start)
	wg.Wait()

	f.client.mu.Lock()
	newCalls := append([]*RemoteCreateAgentRequest(nil), f.client.calls[beforeCreates:]...)
	f.client.mu.Unlock()
	require.Len(t, newCalls, 1, "two concurrent skip-mode events on same subject must start exactly one agent")

	fires := getTriggerHistoryJSON(t, f, userCtx, tr.ID)
	require.Len(t, fires, 2)
	var firedCount, skippedCount int
	for _, fr := range fires {
		switch fr.Status {
		case store.TriggerFireStatusFired:
			firedCount++
			assert.Equal(t, store.TriggerFireDeliveredViaDispatchAgent, fr.DeliveredVia)
		case store.TriggerFireStatusSkipped:
			skippedCount++
			assert.Equal(t, trigger.ErrFireSubjectBusy, fr.Error)
		default:
			t.Fatalf("unexpected fire status %q (error=%q)", fr.Status, fr.Error)
		}
	}
	assert.Equal(t, 1, firedCount, "exactly one fire must succeed")
	assert.Equal(t, 1, skippedCount, "second concurrent fire must be skipped as subject busy")
}

// TestTriggerOfflineStart_Oracle_O1_AuthoringRefusedWithoutAgentCreate verifies O1:
// a caller holding trigger.create/update + agent.message but NOT agent.create
// is refused across create, update, and resume for message+offline:start.
func TestTriggerOfflineStart_Oracle_O1_AuthoringRefusedWithoutAgentCreate(t *testing.T) {
	f := newTriggerDispatchAgentFixture(t, "offline-start-o1")
	ctx := context.Background()
	ownerCtx := f.userAuth(t, f.sched.creator)
	ep := f.createEndpoint(t, ownerCtx, "offline-start-o1-ep")
	stoppedTarget := seedOfflineStartTargetAgent(t, f, "o1-worker", state.PhaseStopped)

	// Create a non-owner user with trigger + message permissions, but NO agent.create.
	limitedUser := &store.User{
		ID:          api.NewUUID(),
		Email:       "limited-o1@example.com",
		DisplayName: "Limited O1 User",
		Role:        store.UserRoleMember,
		Status:      "active",
		Created:     time.Now().UTC(),
	}
	require.NoError(t, f.sched.store.CreateUser(ctx, limitedUser))
	limitedRole, err := f.sched.store.CreateRoleDefinition(ctx, &store.RoleDefinition{
		ID:        api.NewUUID(),
		Name:      "trigger-msg-no-agent-create-" + api.NewUUID()[:8],
		ScopeType: store.RoleScopeProject,
		Permissions: []string{
			"project.read",
			"webhook_endpoint.read",
			"trigger.read",
			"trigger.create",
			"trigger.update",
			"agent.read",
			"agent.message",
		},
	})
	require.NoError(t, err)
	_, err = f.sched.store.CreateRoleBinding(ctx, &store.RoleBinding{
		ID:               api.NewUUID(),
		RoleDefinitionID: limitedRole.ID,
		PrincipalType:    store.RoleBindingPrincipalUser,
		PrincipalID:      limitedUser.ID,
		ScopeType:        store.RoleScopeProject,
		ScopeID:          f.sched.proj.ID,
	})
	require.NoError(t, err)
	limitedCtx := f.userAuth(t, limitedUser)

	// (1) CREATE with offline=start -> 403 Forbidden.
	createRec := f.doJSON(t, limitedCtx, http.MethodPost,
		fmt.Sprintf("/api/v1/projects/%s/triggers", f.sched.proj.ID),
		CreateTriggerRequest{
			Name:   "o1-create-offline-start",
			Source: TriggerSourceSpec{Kind: store.TriggerSourceKindWebhook, ID: ep.ID},
			Action: TriggerActionSpec{
				Type:     store.TriggerActionMessage,
				AgentID:  stoppedTarget.ID,
				Message:  "Should be refused on create",
				Offline:  MessageOfflineStart,
				Template: "triage-worker",
			},
		})
	assert.Equal(t, http.StatusForbidden, createRec.Code, createRec.Body.String())

	// (2) UPDATE an existing offline=skip trigger to offline=start -> 403 Forbidden.
	skipRec := f.doJSON(t, limitedCtx, http.MethodPost,
		fmt.Sprintf("/api/v1/projects/%s/triggers", f.sched.proj.ID),
		CreateTriggerRequest{
			Name:   "o1-skip-then-upgrade",
			Source: TriggerSourceSpec{Kind: store.TriggerSourceKindWebhook, ID: ep.ID},
			Action: TriggerActionSpec{
				Type:    store.TriggerActionMessage,
				AgentID: stoppedTarget.ID,
				Message: "Initially skip",
				Offline: MessageOfflineSkip,
			},
		})
	require.Equal(t, http.StatusCreated, skipRec.Code, skipRec.Body.String())
	var skipTrig TriggerResponse
	require.NoError(t, json.Unmarshal(skipRec.Body.Bytes(), &skipTrig))

	updateRec := f.doJSON(t, limitedCtx, http.MethodPatch,
		fmt.Sprintf("/api/v1/projects/%s/triggers/%s", f.sched.proj.ID, skipTrig.ID),
		UpdateTriggerRequest{
			Action: &TriggerActionSpec{
				Type:     store.TriggerActionMessage,
				AgentID:  stoppedTarget.ID,
				Message:  "Upgrade to start",
				Offline:  MessageOfflineStart,
				Template: "triage-worker",
			},
		})
	assert.Equal(t, http.StatusForbidden, updateRec.Code, updateRec.Body.String())

	// (3) RESUME a paused offline=start trigger (created by owner) -> 403 Forbidden.
	ownerTrigRec := f.doJSON(t, ownerCtx, http.MethodPost,
		fmt.Sprintf("/api/v1/projects/%s/triggers", f.sched.proj.ID),
		CreateTriggerRequest{
			Name:   "o1-owner-offline-start",
			Source: TriggerSourceSpec{Kind: store.TriggerSourceKindWebhook, ID: ep.ID},
			Action: TriggerActionSpec{
				Type:     store.TriggerActionMessage,
				AgentID:  stoppedTarget.ID,
				Message:  "Owner created",
				Offline:  MessageOfflineStart,
				Template: "triage-worker",
			},
		})
	require.Equal(t, http.StatusCreated, ownerTrigRec.Code, ownerTrigRec.Body.String())
	var ownerTrig TriggerResponse
	require.NoError(t, json.Unmarshal(ownerTrigRec.Body.Bytes(), &ownerTrig))

	pauseRec := f.doJSON(t, limitedCtx, http.MethodPost,
		fmt.Sprintf("/api/v1/projects/%s/triggers/%s/pause", f.sched.proj.ID, ownerTrig.ID),
		nil)
	require.Equal(t, http.StatusOK, pauseRec.Code, pauseRec.Body.String())

	resumeRec := f.doJSON(t, limitedCtx, http.MethodPost,
		fmt.Sprintf("/api/v1/projects/%s/triggers/%s/resume", f.sched.proj.ID, ownerTrig.ID),
		nil)
	assert.Equal(t, http.StatusForbidden, resumeRec.Code, resumeRec.Body.String())
}

// TestTriggerOfflineStart_Oracle_O2_ReuseModeFailureReleasesSubjectClaim verifies O2:
// when a reuse-mode message+offline:start fire fails after acquiring the
// subject claim (e.g. template render error inside fireTriggerDispatchAgent),
// the subject claim is released so a subsequent event on the same subject can
// proceed instead of stalling on an orphaned unbound claim.
func TestTriggerOfflineStart_Oracle_O2_ReuseModeFailureReleasesSubjectClaim(t *testing.T) {
	f := newTriggerDispatchAgentFixture(t, "offline-start-o2")
	ctx := context.Background()
	userCtx := f.userAuth(t, f.sched.creator)
	ep := f.createEndpoint(t, userCtx, "offline-start-o2-ep")

	stoppedTarget := seedOfflineStartTargetAgent(t, f, "o2-worker", state.PhaseStopped)

	// Template uses ${event.payload.req_field}; event 1 omits it so template render
	// refuses AFTER claims.Claim is acquired inside fireTriggerDispatchAgent.
	rec := f.doJSON(t, userCtx, http.MethodPost,
		fmt.Sprintf("/api/v1/projects/%s/triggers", f.sched.proj.ID),
		CreateTriggerRequest{
			Name:   "offline-start-o2-reuse",
			Source: TriggerSourceSpec{Kind: store.TriggerSourceKindWebhook, ID: ep.ID},
			Match:  &TriggerMatchSpec{Types: []string{"webhook.received"}},
			Subject: &TriggerSubjectSpec{
				Mode: store.TriggerSubjectModeReuse,
			},
			Action: TriggerActionSpec{
				Type:     store.TriggerActionMessage,
				AgentID:  stoppedTarget.ID,
				Message:  "Handle ${event.payload.req_field}",
				Offline:  MessageOfflineStart,
				Template: "triage-worker",
			},
		})
	require.Equal(t, http.StatusCreated, rec.Code, rec.Body.String())
	var tr TriggerResponse
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &tr))

	const subj = "chat:conv-o2-1"

	// Event 1: missing req_field -> refused after claim acquisition -> claim must be released.
	h1 := f.postSignedWebhook(t, ep, "deliv-o2-1", "received", subj, []byte(`{}`))
	require.Equal(t, http.StatusAccepted, h1.Code, h1.Body.String())
	f.drainOneTriggerEvent(t)

	// Verify no active subject claim remains after the refused fire.
	claim, err := f.sched.store.GetActiveTriggerSubjectClaim(ctx, tr.ID, 0, subj)
	if err != nil {
		require.ErrorIs(t, err, store.ErrNotFound, "unexpected error looking up subject claim")
	}
	assert.Nil(t, claim, "refused/failed reuse-mode offline:start must release its subject claim")

	// Event 2: includes req_field -> must succeed and start one agent (not deferred on orphaned claim).
	f.client.mu.Lock()
	beforeCreates := len(f.client.calls)
	f.client.mu.Unlock()

	h2 := f.postSignedWebhook(t, ep, "deliv-o2-2", "received", subj, []byte(`{"req_field":"ok"}`))
	require.Equal(t, http.StatusAccepted, h2.Code, h2.Body.String())
	f.drainOneTriggerEvent(t)

	f.client.mu.Lock()
	newCalls := append([]*RemoteCreateAgentRequest(nil), f.client.calls[beforeCreates:]...)
	f.client.mu.Unlock()
	require.Len(t, newCalls, 1, "subsequent event on same subject must proceed after claim release")
}

// TestTriggerOfflineStart_Oracle_R5_DeletedIDBoundTargetStartsOnceThenDelivers
// verifies C3 / R5: an ID-bound offline:start trigger authored against a live
// target is NOT paused when that target is deleted, starts exactly ONE agent on
// the first event, and delivers the second event to that running agent
// (delivered_via=message) in both subject mode "none" and "reuse".
func TestTriggerOfflineStart_Oracle_R5_DeletedIDBoundTargetStartsOnceThenDelivers(t *testing.T) {
	modes := []struct {
		name    string
		tag     string
		subject *TriggerSubjectSpec
	}{
		{name: "subject_mode_none", tag: "none", subject: nil},
		{name: "subject_mode_reuse", tag: "reuse", subject: &TriggerSubjectSpec{Mode: store.TriggerSubjectModeReuse}},
	}

	for _, tc := range modes {
		t.Run(tc.name, func(t *testing.T) {
			f := newTriggerDispatchAgentFixture(t, "offline-start-r5-"+tc.tag)
			ctx := context.Background()
			userCtx := f.userAuth(t, f.sched.creator)
			ep := f.createEndpoint(t, userCtx, "offline-start-r5-ep-"+tc.tag)

			slug := "r5-worker-" + tc.tag
			liveTarget := seedOfflineStartTargetAgent(t, f, slug, state.PhaseRunning)

			// Author an ID-bound offline:start trigger against the live target.
			rec := f.doJSON(t, userCtx, http.MethodPost,
				fmt.Sprintf("/api/v1/projects/%s/triggers", f.sched.proj.ID),
				CreateTriggerRequest{
					Name:    "offline-start-r5-" + tc.tag,
					Source:  TriggerSourceSpec{Kind: store.TriggerSourceKindWebhook, ID: ep.ID},
					Match:   &TriggerMatchSpec{Types: []string{"webhook.received"}},
					Subject: tc.subject,
					Action: TriggerActionSpec{
						Type:     store.TriggerActionMessage,
						AgentID:  liveTarget.ID,
						Message:  "Handle R5 alert for ${event.subject}",
						Offline:  MessageOfflineStart,
						Template: "triage-worker",
					},
				})
			require.Equal(t, http.StatusCreated, rec.Code, rec.Body.String())
			var tr TriggerResponse
			require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &tr))

			// Confirm the trigger was stored ID-bound with both agentId and agentName.
			storedStart, err := f.sched.store.GetTrigger(ctx, tr.ID)
			require.NoError(t, err)
			storedActs, err := triggerActions(*storedStart)
			require.NoError(t, err)
			require.Len(t, storedActs, 1)
			var storedPayload MessageEventPayload
			require.NoError(t, json.Unmarshal([]byte(storedActs[0].Payload), &storedPayload))
			require.Equal(t, liveTarget.ID, storedPayload.AgentID)
			require.Equal(t, slug, storedPayload.AgentName)

			// Seed a same-slug running agent in a DIFFERENT project so we prove
			// C3(b) slug re-resolution stays strictly scoped to the trigger's project.
			otherProj := &store.Project{
				ID:      api.NewUUID(),
				Slug:    "other-proj-r5-" + tc.tag,
				Name:    "Other Project R5 " + tc.tag,
				OwnerID: f.sched.creator.ID,
				Created: time.Now().UTC(),
				Updated: time.Now().UTC(),
			}
			require.NoError(t, f.sched.store.CreateProject(ctx, otherProj))
			otherProjAgent := &store.Agent{
				ID:              api.NewUUID(),
				Slug:            slug,
				Name:            slug,
				ProjectID:       otherProj.ID,
				OwnerID:         f.sched.creator.ID,
				RuntimeBrokerID: f.sched.broker.ID,
				Phase:           string(state.PhaseRunning),
				Activity:        string(state.ActivityIdle),
			}
			require.NoError(t, f.sched.store.CreateAgent(ctx, otherProjAgent))

			// Author a sibling offline:skip trigger targeting the same agent as a
			// deterministic sentinel proving pauseTriggersTargetingAgent ran.
			sentinelRec := f.doJSON(t, userCtx, http.MethodPost,
				fmt.Sprintf("/api/v1/projects/%s/triggers", f.sched.proj.ID),
				CreateTriggerRequest{
					Name:   "offline-skip-r5-sentinel-" + tc.tag,
					Source: TriggerSourceSpec{Kind: store.TriggerSourceKindWebhook, ID: ep.ID},
					Match:  &TriggerMatchSpec{Types: []string{"webhook.sentinel"}},
					Action: TriggerActionSpec{
						Type:    store.TriggerActionMessage,
						AgentID: liveTarget.ID,
						Message: "Sentinel skip",
						Offline: MessageOfflineSkip,
					},
				})
			require.Equal(t, http.StatusCreated, sentinelRec.Code, sentinelRec.Body.String())
			var sentinelTr TriggerResponse
			require.NoError(t, json.Unmarshal(sentinelRec.Body.Bytes(), &sentinelTr))

			// Delete the target agent through the real HTTP delete endpoint.
			delRec := f.doJSON(t, userCtx, http.MethodDelete, "/api/v1/agents/"+liveTarget.ID, nil)
			require.Equal(t, http.StatusNoContent, delRec.Code, delRec.Body.String())

			// Wait for the delete engine's pauseTriggersTargetingAgent tail step to
			// complete by observing the sentinel offline:skip trigger transition to
			// paused (target_deleted).
			require.Eventually(t, func() bool {
				got, gErr := f.sched.store.GetTrigger(ctx, sentinelTr.ID)
				return gErr == nil &&
					got.Status == store.TriggerStatusPaused &&
					got.StatusReason == store.TriggerStatusReasonTargetDeleted
			}, 5*time.Second, 10*time.Millisecond, "sentinel offline:skip trigger should pause with target_deleted")

			// Fix (a): the ID-bound offline:start trigger must NOT be paused.
			afterDelete, err := f.sched.store.GetTrigger(ctx, tr.ID)
			require.NoError(t, err)
			require.Equal(t, store.TriggerStatusActive, afterDelete.Status,
				"ID-bound offline:start trigger must remain active after target deletion")
			assert.Empty(t, afterDelete.StatusReason)

			const subj = "chat:conv-r5"

			// Event 1: target ID is deleted and no agent with slug exists -> starts one agent.
			h1 := f.postSignedWebhook(t, ep, "deliv-r5-1-"+tc.tag, "received", subj, []byte(`{"seq":1}`))
			require.Equal(t, http.StatusAccepted, h1.Code, h1.Body.String())
			f.drainOneTriggerEvent(t)

			f.client.mu.Lock()
			callsAfter1 := append([]*RemoteCreateAgentRequest(nil), f.client.calls...)
			f.client.mu.Unlock()
			require.Len(t, callsAfter1, 1, "first event after target deletion must start exactly one agent")
			createdAgentID := callsAfter1[0].ID
			require.NotEmpty(t, createdAgentID)
			require.NotEqual(t, liveTarget.ID, createdAgentID)
			require.NotEqual(t, otherProjAgent.ID, createdAgentID,
				"slug re-resolve must stay scoped to the trigger's project")

			createdAgent, err := f.sched.store.GetAgent(ctx, createdAgentID)
			require.NoError(t, err)
			require.Equal(t, slug, createdAgent.Slug, "started agent must take the target slug")

			// Mark the newly started agent running so Event 2 can deliver a message to it.
			require.NoError(t, f.sched.store.UpdateAgentStatus(ctx, createdAgentID, store.AgentStatusUpdate{
				Phase:    string(state.PhaseRunning),
				Activity: string(state.ActivityIdle),
				Restore:  true,
			}))

			// Event 2: bound AgentID is still dead, so Fix (b) re-resolves by slug (in
			// none mode) or reuse claim delivers (in reuse mode) to the running agent.
			h2 := f.postSignedWebhook(t, ep, "deliv-r5-2-"+tc.tag, "received", subj, []byte(`{"seq":2}`))
			require.Equal(t, http.StatusAccepted, h2.Code, h2.Body.String())
			f.drainOneTriggerEvent(t)

			f.client.mu.Lock()
			callsAfter2 := append([]*RemoteCreateAgentRequest(nil), f.client.calls...)
			f.client.mu.Unlock()
			require.Len(t, callsAfter2, 1, "second event must NOT start a second agent")

			fires := getTriggerHistoryJSON(t, f, userCtx, tr.ID)
			require.Len(t, fires, 2, "expected 2 fire records")
			var dispatchFires, messageFires int
			for _, fr := range fires {
				require.Equal(t, store.TriggerFireStatusFired, fr.Status, "fire error=%q", fr.Error)
				assert.Equal(t, createdAgentID, fr.TargetAgentID)
				switch fr.DeliveredVia {
				case store.TriggerFireDeliveredViaDispatchAgent:
					dispatchFires++
				case store.TriggerFireDeliveredViaMessage:
					messageFires++
				default:
					t.Fatalf("unexpected delivered_via %q", fr.DeliveredVia)
				}
			}
			assert.Equal(t, 1, dispatchFires, "first event must record delivered_via=dispatch_agent")
			assert.Equal(t, 1, messageFires, "second event must record delivered_via=message")
		})
	}

	// C3 acceptance addition (i): pauseTriggersAuthoredByAgent still pauses a
	// self-targeted agent-authored offline:start trigger with creator_deleted
	// when the authoring agent is deleted.
	t.Run("self_targeted_agent_authored_paused_as_creator_deleted", func(t *testing.T) {
		f := newTriggerDispatchAgentFixture(t, "offline-start-r5-self")
		ctx := context.Background()
		userCtx := f.userAuth(t, f.sched.creator)
		ep := f.createEndpoint(t, userCtx, "offline-start-r5-self-ep")

		authorAgent := seedOfflineStartTargetAgent(t, f, "r5-self-author", state.PhaseRunning)
		payloadBytes, err := json.Marshal(MessageEventPayload{
			AgentID:   authorAgent.ID,
			AgentName: authorAgent.Slug,
			Message:   "self-targeted offline start",
			Offline:   MessageOfflineStart,
			Template:  "triage-worker",
		})
		require.NoError(t, err)

		selfTrig := &store.Trigger{
			ID:             api.NewUUID(),
			ProjectID:      f.sched.proj.ID,
			Name:           "r5-self-authored-offline-start",
			SourceKind:     store.TriggerSourceKindWebhook,
			SourceID:       ep.ID,
			MatchTypes:     []string{"webhook.received"},
			MatchDialect:   store.TriggerDialectCEL,
			ActionType:     store.TriggerActionMessage,
			ActionPayload:  string(payloadBytes),
			SubjectDialect: store.TriggerDialectCEL,
			SubjectMode:    store.TriggerSubjectModeNew,
			Status:         store.TriggerStatusActive,
			CreatedBy:      authorAgent.ID,
			InitiatorAttribution: store.InitiatorAttribution{
				AttributionVersion:      1,
				InitiatorPrincipalKind:  store.DelegationPrincipalAgent,
				InitiatorPrincipalID:    authorAgent.ID,
				InitiatorCredentialKind: store.InitiatorCredentialKindAgent,
				AuthorizationRevision:   1,
			},
			AuthorityCeiling: store.EffectCeiling{
				Version: 1,
				Kind:    store.EffectCeilingPrincipal,
			},
		}
		require.NoError(t, f.sched.store.CreateTrigger(ctx, selfTrig))

		delRec := f.doJSON(t, userCtx, http.MethodDelete, "/api/v1/agents/"+authorAgent.ID, nil)
		require.Equal(t, http.StatusNoContent, delRec.Code, delRec.Body.String())

		require.Eventually(t, func() bool {
			got, gErr := f.sched.store.GetTrigger(ctx, selfTrig.ID)
			return gErr == nil &&
				got.Status == store.TriggerStatusPaused &&
				got.StatusReason == store.TriggerStatusReasonCreatorDeleted
		}, 5*time.Second, 10*time.Millisecond,
			"self-targeted agent-authored offline:start trigger must pause with creator_deleted when creator is deleted")
	})

	// C3 acceptance addition (ii): when a dead AgentID re-resolves by slug to a
	// live agent in the trigger's project, authorizeMessageFire + standing still
	// run on the found agent (a held target is refused, not bypassed or recreated).
	t.Run("slug_reresolve_enforces_authorizeMessageFire_and_standing", func(t *testing.T) {
		f := newTriggerDispatchAgentFixture(t, "offline-start-r5-authz")
		ctx := context.Background()
		userCtx := f.userAuth(t, f.sched.creator)
		ep := f.createEndpoint(t, userCtx, "offline-start-r5-authz-ep")

		// Create a non-owner author with TWO project role bindings:
		//   1) baseRole: project admission + trigger/agent authoring + agent.create
		//   2) msgRole:  agent.message only
		// Deleting only the agent.message binding keeps project admission AND
		// agent.create intact so resolveRecordedAuthority succeeds, Authorize
		// enters the C3(b) slug re-resolve to replacement, and authorizeMessageFire
		// refuses the fire (whereas bypassing slug re-resolve would fall through
		// to authorizeOfflineStart and succeed because authorUser still has
		// agent.create).
		authorUser := &store.User{
			ID:          api.NewUUID(),
			Email:       "r5-authz-author@example.com",
			DisplayName: "R5 Authz Author",
			Role:        store.UserRoleMember,
			Status:      "active",
			Created:     time.Now().UTC(),
		}
		require.NoError(t, f.sched.store.CreateUser(ctx, authorUser))
		baseRole, err := f.sched.store.CreateRoleDefinition(ctx, &store.RoleDefinition{
			ID:        api.NewUUID(),
			Name:      "r5-author-base-role-" + api.NewUUID()[:8],
			ScopeType: store.RoleScopeProject,
			Permissions: []string{
				"project.read",
				"webhook_endpoint.read",
				"trigger.read",
				"trigger.create",
				"agent.read",
				"agent.create",
			},
		})
		require.NoError(t, err)
		_, err = f.sched.store.CreateRoleBinding(ctx, &store.RoleBinding{
			ID:               api.NewUUID(),
			RoleDefinitionID: baseRole.ID,
			PrincipalType:    store.RoleBindingPrincipalUser,
			PrincipalID:      authorUser.ID,
			ScopeType:        store.RoleScopeProject,
			ScopeID:          f.sched.proj.ID,
		})
		require.NoError(t, err)
		msgRole, err := f.sched.store.CreateRoleDefinition(ctx, &store.RoleDefinition{
			ID:          api.NewUUID(),
			Name:        "r5-author-msg-role-" + api.NewUUID()[:8],
			ScopeType:   store.RoleScopeProject,
			Permissions: []string{"agent.message"},
		})
		require.NoError(t, err)
		msgBinding, err := f.sched.store.CreateRoleBinding(ctx, &store.RoleBinding{
			ID:               api.NewUUID(),
			RoleDefinitionID: msgRole.ID,
			PrincipalType:    store.RoleBindingPrincipalUser,
			PrincipalID:      authorUser.ID,
			ScopeType:        store.RoleScopeProject,
			ScopeID:          f.sched.proj.ID,
		})
		require.NoError(t, err)
		authorCtx := f.userAuth(t, authorUser)

		const slug = "r5-authz-worker"
		origTarget := seedOfflineStartTargetAgent(t, f, slug, state.PhaseRunning)

		rec := f.doJSON(t, authorCtx, http.MethodPost,
			fmt.Sprintf("/api/v1/projects/%s/triggers", f.sched.proj.ID),
			CreateTriggerRequest{
				Name:   "offline-start-r5-authz",
				Source: TriggerSourceSpec{Kind: store.TriggerSourceKindWebhook, ID: ep.ID},
				Match:  &TriggerMatchSpec{Types: []string{"webhook.received"}},
				Action: TriggerActionSpec{
					Type:     store.TriggerActionMessage,
					AgentID:  origTarget.ID,
					Message:  "Check authz on slug re-resolve",
					Offline:  MessageOfflineStart,
					Template: "triage-worker",
				},
			})
		require.Equal(t, http.StatusCreated, rec.Code, rec.Body.String())
		var tr TriggerResponse
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &tr))

		// Delete origTarget and create a replacement running agent with the same slug.
		delRec := f.doJSON(t, userCtx, http.MethodDelete, "/api/v1/agents/"+origTarget.ID, nil)
		require.Equal(t, http.StatusNoContent, delRec.Code, delRec.Body.String())
		require.Eventually(t, func() bool {
			_, gErr := f.sched.store.GetAgent(ctx, origTarget.ID)
			return gErr != nil
		}, 5*time.Second, 10*time.Millisecond)
		replacement := seedOfflineStartTargetAgent(t, f, slug, state.PhaseRunning)

		// Revoke ONLY agent.message (keeping project admission and agent.create)
		// so resolveRecordedAuthority passes and authorizeMessageFire denies
		// sending to the slug-resolved replacement agent.
		require.NoError(t, f.sched.store.DeleteRoleBinding(ctx, msgBinding.ID))

		var logBuf r5LockedLogBuffer
		prevLogger := slog.Default()
		slog.SetDefault(slog.New(slog.NewTextHandler(&logBuf, &slog.HandlerOptions{Level: slog.LevelWarn})))
		t.Cleanup(func() { slog.SetDefault(prevLogger) })

		f.client.mu.Lock()
		beforeCreates := len(f.client.calls)
		f.client.mu.Unlock()

		h := f.postSignedWebhook(t, ep, "deliv-r5-authz-1", "received", "chat:conv-r5-authz", []byte(`{}`))
		require.Equal(t, http.StatusAccepted, h.Code, h.Body.String())
		f.drainOneTriggerEvent(t)

		f.client.mu.Lock()
		afterCreates := len(f.client.calls)
		f.client.mu.Unlock()
		assert.Equal(t, beforeCreates, afterCreates, "revoked author must NOT create a new agent")

		fires := getTriggerHistoryJSON(t, f, userCtx, tr.ID)
		require.Len(t, fires, 1)
		assert.Equal(t, store.TriggerFireStatusRefused, fires[0].Status,
			"slug re-resolve must run authorizeMessageFire on replacement agent %s and refuse revoked author", replacement.ID)
		assert.Equal(t, errScheduledMessageRefused.Error(), fires[0].Error)
		logs := logBuf.String()
		assert.Contains(t, logs, "Scheduler: scheduled message refused at fire time",
			"refusal must originate from authorizeMessageFire inside messageAction.Authorize")
		assert.Contains(t, logs, "agent_id="+replacement.ID,
			"authorizeMessageFire refusal must target the slug-resolved replacement agent")
		assert.NotContains(t, logs, "lacks admission to the project",
			"authorUser must retain project admission so resolveRecordedAuthority does not short-circuit")
	})
}

type r5LockedLogBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *r5LockedLogBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *r5LockedLogBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

// TestTriggerOfflineStart_Oracle_C5_AgentRoleSourceAndAuditParity verifies C5:
//  1. A spoofed client-supplied agentRoleSource ("ladder" / "installation_default")
//     with an over-cap agentRole returns 403 (matching dispatch_agent).
//  2. An arbitrary client-supplied agentRoleSource ("bogus") is ignored on POST.
//  3. A PATCH changing agentRole on message+offline:start emits exactly one
//     trigger_agent_role_change audit record.
func TestTriggerOfflineStart_Oracle_C5_AgentRoleSourceAndAuditParity(t *testing.T) {
	f := newTriggerDispatchAgentFixture(t, "offline-start-c5")
	ctx := context.Background()
	userCtx := f.userAuth(t, f.sched.creator)
	ep := f.createEndpoint(t, userCtx, "offline-start-c5-ep")

	// Cap the project max agent role at baseline so requesting "full" is over-cap.
	proj, err := f.sched.store.GetProject(ctx, f.sched.proj.ID)
	require.NoError(t, err)
	if proj.Annotations == nil {
		proj.Annotations = map[string]string{}
	}
	proj.Annotations[projectSettingMaxAgentRole] = string(AgentRoleBaseline)
	require.NoError(t, f.sched.store.UpdateProject(ctx, proj))

	// Grant trigger.update to creator so PATCH tests are authorized.
	updateRole, err := f.sched.store.CreateRoleDefinition(ctx, &store.RoleDefinition{
		ID:          api.NewUUID(),
		Name:        "c5-trigger-update-" + api.NewUUID()[:8],
		ScopeType:   store.RoleScopeProject,
		Permissions: []string{"trigger.update"},
	})
	require.NoError(t, err)
	_, err = f.sched.store.CreateRoleBinding(ctx, &store.RoleBinding{
		ID:               api.NewUUID(),
		RoleDefinitionID: updateRole.ID,
		PrincipalType:    store.RoleBindingPrincipalUser,
		PrincipalID:      f.sched.creator.ID,
		ScopeType:        store.RoleScopeProject,
		ScopeID:          f.sched.proj.ID,
	})
	require.NoError(t, err)

	target := seedOfflineStartTargetAgent(t, f, "c5-worker", state.PhaseStopped)

	t.Run("spoofed_agentRoleSource_with_over_cap_role_returns_403", func(t *testing.T) {
		for _, spoofed := range []string{AgentRoleSourceLadder, AgentRoleSourceInstallationDefault} {
			t.Run(spoofed, func(t *testing.T) {
				// Confirm dispatch_agent returns 403 for the same over-cap request.
				daRec := f.doJSON(t, userCtx, http.MethodPost,
					fmt.Sprintf("/api/v1/projects/%s/triggers", f.sched.proj.ID),
					CreateTriggerRequest{
						Name:   "c5-da-spoof-" + spoofed,
						Source: TriggerSourceSpec{Kind: store.TriggerSourceKindWebhook, ID: ep.ID},
						Action: TriggerActionSpec{
							Type:            store.TriggerActionDispatchAgent,
							Template:        "triage-worker",
							Task:            "over-cap dispatch_agent",
							AgentRole:       string(AgentRoleFull),
							AgentRoleSource: spoofed,
						},
					})
				require.Equal(t, http.StatusForbidden, daRec.Code, daRec.Body.String())

				// message+offline:start must also return 403 (never silently clamp).
				msgRec := f.doJSON(t, userCtx, http.MethodPost,
					fmt.Sprintf("/api/v1/projects/%s/triggers", f.sched.proj.ID),
					CreateTriggerRequest{
						Name:   "c5-msg-spoof-" + spoofed,
						Source: TriggerSourceSpec{Kind: store.TriggerSourceKindWebhook, ID: ep.ID},
						Action: TriggerActionSpec{
							Type:            store.TriggerActionMessage,
							AgentID:         target.ID,
							Message:         "over-cap offline start",
							Offline:         MessageOfflineStart,
							Template:        "triage-worker",
							AgentRole:       string(AgentRoleFull),
							AgentRoleSource: spoofed,
						},
					})
				require.Equal(t, http.StatusForbidden, msgRec.Code,
					"spoofed agentRoleSource=%q with over-cap agentRole must return 403, got %d: %s",
					spoofed, msgRec.Code, msgRec.Body.String())
			})
		}
	})

	t.Run("arbitrary_agentRoleSource_ignored_and_patch_emits_role_change_audit", func(t *testing.T) {
		// POST with arbitrary agentRoleSource="bogus" and omitted agentRole ->
		// ignored; nextDispatchRole resolves defaulted role with source="ladder".
		createRec := f.doJSON(t, userCtx, http.MethodPost,
			fmt.Sprintf("/api/v1/projects/%s/triggers", f.sched.proj.ID),
			CreateTriggerRequest{
				Name:   "c5-bogus-source",
				Source: TriggerSourceSpec{Kind: store.TriggerSourceKindWebhook, ID: ep.ID},
				Action: TriggerActionSpec{
					Type:            store.TriggerActionMessage,
					AgentID:         target.ID,
					Message:         "bogus source test",
					Offline:         MessageOfflineStart,
					Template:        "triage-worker",
					AgentRoleSource: "bogus",
				},
			})
		require.Equal(t, http.StatusCreated, createRec.Code, createRec.Body.String())
		var created TriggerResponse
		require.NoError(t, json.Unmarshal(createRec.Body.Bytes(), &created))
		assert.Equal(t, string(AgentRoleBaseline), created.Action.AgentRole)
		assert.Equal(t, AgentRoleSourceLadder, created.Action.AgentRoleSource,
			"arbitrary agentRoleSource must be ignored and replaced by ladder default")

		// POST with arbitrary agentRoleSource="bogus" and valid explicit agentRole ->
		// ignored; nextDispatchRole stores source="explicit".
		explicitRec := f.doJSON(t, userCtx, http.MethodPost,
			fmt.Sprintf("/api/v1/projects/%s/triggers", f.sched.proj.ID),
			CreateTriggerRequest{
				Name:   "c5-bogus-source-explicit",
				Source: TriggerSourceSpec{Kind: store.TriggerSourceKindWebhook, ID: ep.ID},
				Action: TriggerActionSpec{
					Type:            store.TriggerActionMessage,
					AgentID:         target.ID,
					Message:         "bogus source explicit role",
					Offline:         MessageOfflineStart,
					Template:        "triage-worker",
					AgentRole:       string(AgentRoleReadOnly),
					AgentRoleSource: "bogus",
				},
			})
		require.Equal(t, http.StatusCreated, explicitRec.Code, explicitRec.Body.String())
		var explicitResp TriggerResponse
		require.NoError(t, json.Unmarshal(explicitRec.Body.Bytes(), &explicitResp))
		assert.Equal(t, string(AgentRoleReadOnly), explicitResp.Action.AgentRole)
		assert.Equal(t, AgentRoleSourceExplicit, explicitResp.Action.AgentRoleSource,
			"arbitrary agentRoleSource must be ignored and replaced by explicit")

		// PATCH changing agentRole from readonly -> baseline on message+offline:start
		// must emit exactly one trigger_agent_role_change audit record.
		patchRec := f.doJSON(t, userCtx, http.MethodPatch,
			fmt.Sprintf("/api/v1/projects/%s/triggers/%s", f.sched.proj.ID, explicitResp.ID),
			UpdateTriggerRequest{
				Action: &TriggerActionSpec{
					Type:      store.TriggerActionMessage,
					AgentID:   target.ID,
					Message:   "bogus source explicit role",
					Offline:   MessageOfflineStart,
					Template:  "triage-worker",
					AgentRole: string(AgentRoleBaseline),
				},
			})
		require.Equal(t, http.StatusOK, patchRec.Code, patchRec.Body.String())
		var patched TriggerResponse
		require.NoError(t, json.Unmarshal(patchRec.Body.Bytes(), &patched))
		assert.Equal(t, string(AgentRoleBaseline), patched.Action.AgentRole)
		assert.Equal(t, AgentRoleSourceExplicit, patched.Action.AgentRoleSource)

		audits, _, err := f.sched.store.ListMutationAudits(ctx, store.MutationAuditFilter{
			MutationType: mutationTypeTriggerAgentRoleChange,
			TargetID:     explicitResp.ID,
		})
		require.NoError(t, err)
		require.Len(t, audits, 1, "PATCH role change on message+offline:start must emit exactly one trigger_agent_role_change audit")

		var summary triggerAgentRoleChangeAuditSummary
		require.NoError(t, json.Unmarshal([]byte(audits[0].AfterSummary), &summary))
		assert.True(t, summary.Paired)
		assert.Equal(t, string(AgentRoleReadOnly), summary.AgentRoleBefore)
		assert.Equal(t, string(AgentRoleBaseline), summary.AgentRoleAfter)
		assert.Equal(t, AgentRoleSourceExplicit, summary.AgentRoleSourceBefore)
		assert.Equal(t, AgentRoleSourceExplicit, summary.AgentRoleSourceAfter)
		assert.Equal(t, string(dispatchRoleCauseExplicitSet), summary.Cause)
	})
}
