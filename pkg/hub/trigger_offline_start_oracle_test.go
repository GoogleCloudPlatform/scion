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
	"encoding/json"
	"fmt"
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
				if f.client.startCalled {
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
