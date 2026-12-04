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
	"testing"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/agent/state"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/GoogleCloudPlatform/scion/pkg/store/entadapter"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// The phase gate shared by direct messages, group sends and the message
// broker proxy accepts an initializing agent: the message is delivered into
// the broker buffer, which waits for harness readiness. No new rejection.
func TestValidateAgentDeliverable_InitializingDelivers(t *testing.T) {
	for _, activity := range []string{"initializing", "working", ""} {
		a := &store.Agent{ID: "a1", Slug: "a1", Phase: string(state.PhaseRunning), Activity: activity}
		assert.Nil(t, validateAgentDeliverable(a), "activity %q", activity)
		assert.Nil(t, validateGroupMemberDeliverable(a), "activity %q", activity)
	}
}

// Auto-suspend skips an agent whose stall began while it was initializing,
// and still suspends one that stalled while working.
func TestAutoSuspend_SkipsStalledWhileInitializing(t *testing.T) {
	srv, s := testServer(t)
	disp := newGatedStopDispatcher()
	close(disp.release)
	srv.SetDispatcher(disp)
	ctx := context.Background()

	initAgent := newStalledBrokerAgent(t, s, "as-init")
	workAgent := newStalledBrokerAgent(t, s, "as-work")
	db := s.(*entadapter.CompositeStore).DB()
	for id, from := range map[string]string{initAgent.ID: "initializing", workAgent.ID: "working"} {
		_, err := db.ExecContext(ctx, "UPDATE agents SET stalled_from_activity = ? WHERE id = ?", from, id)
		require.NoError(t, err)
	}
	a, err := s.GetAgent(ctx, initAgent.ID)
	require.NoError(t, err)
	require.Equal(t, "initializing", a.StalledFromActivity)
	b, err := s.GetAgent(ctx, workAgent.ID)
	require.NoError(t, err)

	srv.autoSuspendStalledAgents(ctx, []store.Agent{*a, *b})

	assert.Equal(t, []string{workAgent.ID}, disp.stopped())
	gotInit, err := s.GetAgent(ctx, initAgent.ID)
	require.NoError(t, err)
	assert.Equal(t, string(state.PhaseRunning), gotInit.Phase, "stalled-while-initializing agent stays running")
}

// A wake DM with interrupt to a suspended agent that is still initializing
// when the wake wait ends is held in Hub DB (hold_kind=ready) rather than
// dispatched into broker memory. An agent that reports working delivers
// immediately and keeps the interrupt.
func TestExecuteAgentDM_WakeInterrupt_InitializingIsHeld(t *testing.T) {
	orig := wakeReadyTimeout
	wakeReadyTimeout = 1500 * time.Millisecond
	t.Cleanup(func() { wakeReadyTimeout = orig })

	for _, tc := range []struct {
		activity      string
		wantHeld      bool
		wantInterrupt bool
	}{
		{"initializing", true, false},
		{"working", false, true},
	} {
		t.Run(tc.activity, func(t *testing.T) {
			srv, s, sender, target := createWakeDMFixtures(t, string(state.PhaseSuspended))
			disp := &wakeTrackingDispatcher{}
			srv.SetDispatcher(disp)

			// The resumed container reports running with the activity.
			go func() {
				time.Sleep(200 * time.Millisecond)
				_ = s.UpdateAgentStatus(context.Background(), target.ID, store.AgentStatusUpdate{
					Phase:    string(state.PhaseRunning),
					Activity: tc.activity,
				})
			}()

			result, dmErr := srv.ExecuteAgentDM(context.Background(), &AgentDMInput{
				SenderAgent:    sender,
				SenderIdentity: wakeDMSenderIdentity(sender, ScopeProjectRead, ScopeAgentLifecycle),
				TargetAgent:    target,
				Msg:            "stop and look",
				Type:           "instruction",
				ProjectID:      sender.ProjectID,
				Wake:           true,
				Interrupt:      true,
			})
			require.Nil(t, dmErr)
			require.NotNil(t, result)
			assert.Equal(t, AgentDMAccepted, result.Outcome)

			msgs := disp.getMessageCalls()
			if tc.wantHeld {
				assert.True(t, result.Held, "still-initializing wake must hold instead of dispatching")
				assert.Empty(t, msgs, "still-initializing wake must not dispatch into broker memory")
				return
			}
			require.Len(t, msgs, 1, "the message is delivered")
			assert.Equal(t, tc.wantInterrupt, msgs[0].Interrupt)
		})
	}
}
