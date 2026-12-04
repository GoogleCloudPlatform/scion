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

	"github.com/GoogleCloudPlatform/scion/pkg/agent/state"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestUpdateAgentAfterDispatch_PreRunningStatusAdvance_PersistsBrokerEcho
// verifies the R1 hub scenario (ptone/scion#10606): when a pre-start hook
// advances the row to starting or cloning via UpdateAgentStatus (without
// bumping state_version) before a synchronous broker dispatch returns
// phase=provisioning, updateAgentAfterDispatch must persist the broker echo
// (Image, AppliedConfig/Profile, RuntimeState, ContainerStatus) while leaving
// phase at starting/cloning — both on the direct write and when a concurrent
// version bump forces the single re-read-and-merge retry.
func TestUpdateAgentAfterDispatch_PreRunningStatusAdvance_PersistsBrokerEcho(t *testing.T) {
	for _, tc := range []struct {
		name           string
		advanceTo      state.Phase
		bumpConcurrent bool
	}{
		{"starting without version bump", state.PhaseStarting, false},
		{"cloning without version bump", state.PhaseCloning, false},
		{"starting with concurrent version bump retry", state.PhaseStarting, true},
		{"cloning with concurrent version bump retry", state.PhaseCloning, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			srv, s := testServer(t)
			_, _, agent := setupOnlineBrokerAgent(t, s, "dispatch-r1-"+string(tc.advanceTo))

			// Put the agent in created phase as it would be before dispatch returns.
			require.NoError(t, s.UpdateAgentStatus(ctx, agent.ID, store.AgentStatusUpdate{
				Phase: string(state.PhaseCreated),
			}))

			dispatched := mustGetAgent(t, s, agent.ID)

			if tc.bumpConcurrent {
				// Simulate a concurrent metadata write that bumps state_version,
				// forcing updateAgentAfterDispatch down its re-read + merge retry.
				other := mustGetAgent(t, s, agent.ID)
				other.Labels = map[string]string{"concurrent": "yes"}
				require.NoError(t, s.UpdateAgent(ctx, other))
			}

			// Pre-start status report advances launch phase without bumping state_version.
			require.NoError(t, s.UpdateAgentStatus(ctx, agent.ID, store.AgentStatusUpdate{
				Phase:   string(tc.advanceTo),
				Message: "pre-start hook",
			}))

			// Synchronous broker response echoes provisioning plus runtime/config fields.
			dispatched.Phase = string(state.PhaseProvisioning)
			dispatched.Image = "gcr.io/example/scion:dispatched"
			dispatched.Runtime = "cloudrun"
			dispatched.ContainerStatus = "Creating"
			dispatched.RuntimeState = "provisioning"
			dispatched.AppliedConfig = &store.AgentAppliedConfig{
				Profile: "cloudrun",
				Image:   "gcr.io/example/scion:dispatched",
			}

			require.NoError(t, srv.updateAgentAfterDispatch(ctx, dispatched))

			got := mustGetAgent(t, s, agent.ID)
			assert.Equal(t, string(tc.advanceTo), got.Phase, "launch progress must not rewind to provisioning")
			assert.Equal(t, "pre-start hook", got.Message, "stored launch progress message preserved")
			assert.Equal(t, "gcr.io/example/scion:dispatched", got.Image)
			assert.Equal(t, "cloudrun", got.Runtime)
			assert.Equal(t, "Creating", got.ContainerStatus)
			assert.Equal(t, "provisioning", got.RuntimeState)
			require.NotNil(t, got.AppliedConfig)
			assert.Equal(t, "cloudrun", got.AppliedConfig.Profile)
			if tc.bumpConcurrent {
				assert.Equal(t, "yes", got.Labels["concurrent"], "concurrent write preserved on retry")
			}
		})
	}
}
