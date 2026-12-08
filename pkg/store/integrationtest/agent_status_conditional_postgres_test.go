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

//go:build integration

package integrationtest

import (
	"context"
	"testing"

	"github.com/GoogleCloudPlatform/scion/pkg/ent/entc"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/GoogleCloudPlatform/scion/pkg/store/entadapter"
	"github.com/GoogleCloudPlatform/scion/pkg/store/enttest"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestUpdateAgentStatus_ConditionalEcho_ReadCommitted_Postgres verifies the
// Postgres READ COMMITTED race from ptone/scion#11401 against a real Postgres
// server with two concurrent connections:
//
//   - Tx 1 (modeling writeReincarnationStep inside WithTx) reads the agent row
//     with an unlocked GetAgent, seeing beforeCS / beforeRS.
//   - A concurrent writer on a second connection commits UpdateAgentStatus with
//     newer ContainerStatus and RuntimeState (which does not bump
//     state_version).
//   - Tx 1 then runs UpdateAgent (which succeeds because state_version is
//     unchanged) followed by UpdateAgentStatus carrying ContainerStatusIf and
//     RuntimeStateIf.
//
// Under Postgres READ COMMITTED, UpdateAgentStatus's SELECT ... FOR UPDATE
// re-reads the committed row, sees the concurrent status update, and preserves
// both ContainerStatus and RuntimeState while persisting the UpdateAgent
// mutation and ClearMessageIf.
func TestUpdateAgentStatus_ConditionalEcho_ReadCommitted_Postgres(t *testing.T) {
	requirePG(t)
	ctx := context.Background()
	client, err := entc.OpenPostgres(enttest.NewSchemaURL(t), entc.PoolConfig{MaxOpenConns: 4})
	require.NoError(t, err, "open postgres ent client")
	cs := entadapter.NewCompositeStore(client)
	t.Cleanup(func() { _ = cs.Close() })
	p := seedProject(t, cs)

	cases := []struct {
		name               string
		slug               string
		initialStatus      string
		initialRuntime     string
		interleaved        bool
		interleavedStatus  string
		interleavedRuntime string
		wantStatus         string
		wantRuntime        string
	}{
		{
			name:               "raced_non_empty_before_start",
			slug:               "pg-cond-raced-nonempty",
			initialStatus:      "Up 1 hour",
			initialRuntime:     "container:old",
			interleaved:        true,
			interleavedStatus:  "Up 5 seconds",
			interleavedRuntime: "container:raced",
			wantStatus:         "Up 5 seconds",
			wantRuntime:        "container:raced",
		},
		{
			name:               "raced_empty_before_start",
			slug:               "pg-cond-raced-empty",
			initialStatus:      "",
			initialRuntime:     "",
			interleaved:        true,
			interleavedStatus:  "Up 5 seconds",
			interleavedRuntime: "container:raced",
			wantStatus:         "Up 5 seconds",
			wantRuntime:        "container:raced",
		},
		{
			name:           "unraced_applies_echo",
			slug:           "pg-cond-unraced",
			initialStatus:  "Up 1 hour",
			initialRuntime: "container:old",
			interleaved:    false,
			wantStatus:     "Up 1 second",
			wantRuntime:    "container:new",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			const notice = "migrating to generation 2"
			a := makeAgent(p.ID, tc.slug)
			a.Phase = "starting"
			a.ContainerStatus = tc.initialStatus
			a.RuntimeState = tc.initialRuntime
			a.Message = notice
			a.Generation = 1
			require.NoError(t, cs.CreateAgent(ctx, a))

			beforeCS := tc.initialStatus
			beforeRS := tc.initialRuntime

			err := cs.WithTx(ctx, func(tx store.Store) error {
				// Step 1: unlocked read inside Tx 1 (mirrors writeReincarnationStep).
				row, gerr := tx.GetAgent(ctx, a.ID)
				if gerr != nil {
					return gerr
				}
				assert.Equal(t, tc.initialStatus, row.ContainerStatus)
				assert.Equal(t, tc.initialRuntime, row.RuntimeState)

				// Step 2: concurrent status report commits on a separate Postgres
				// connection before Tx 1 locks the row.
				if tc.interleaved {
					errCh := make(chan error, 1)
					go func() {
						errCh <- cs.UpdateAgentStatus(ctx, a.ID, store.AgentStatusUpdate{
							ContainerStatus: tc.interleavedStatus,
							RuntimeState:    tc.interleavedRuntime,
						})
					}()
					if rerr := <-errCh; rerr != nil {
						return rerr
					}
				}

				// Step 3: Tx 1 writes config/generation via UpdateAgent (succeeds
				// because UpdateAgentStatus did not bump state_version) and then
				// conditionally writes the start echo via UpdateAgentStatus.
				row.Generation = 2
				if uerr := tx.UpdateAgent(ctx, row); uerr != nil {
					return uerr
				}
				return tx.UpdateAgentStatus(ctx, a.ID, store.AgentStatusUpdate{
					ContainerStatus:   "Up 1 second",
					ContainerStatusIf: &beforeCS,
					RuntimeState:      "container:new",
					RuntimeStateIf:    &beforeRS,
					ClearMessageIf:    notice,
				})
			})
			require.NoError(t, err)

			final, err := cs.GetAgent(ctx, a.ID)
			require.NoError(t, err)
			assert.Equal(t, 2, final.Generation, "UpdateAgent generation bump must commit")
			assert.Empty(t, final.Message, "ClearMessageIf must still clear the transient notice")
			assert.Equal(t, tc.wantStatus, final.ContainerStatus)
			assert.Equal(t, tc.wantRuntime, final.RuntimeState)
		})
	}
}
