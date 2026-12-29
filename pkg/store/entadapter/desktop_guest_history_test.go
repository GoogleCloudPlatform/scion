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

package entadapter

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/GoogleCloudPlatform/scion/pkg/conduit/registry"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/GoogleCloudPlatform/scion/pkg/store/enttest"
)

// TestDesktopGuest_ConnectionHistoryAcrossRotationUsesTheRealEpochAllocator
// drives the guest store against the production registry allocator on one
// database: the connection epoch of a desktop allocation only advances, across
// clean release, abrupt loss and a Start/Restart rotation, a delayed event of
// an older connection never touches a newer one, and the allocation's epoch
// row is removed only by the terminal forget.
func TestDesktopGuest_ConnectionHistoryAcrossRotationUsesTheRealEpochAllocator(t *testing.T) {
	for _, providerFirst := range []bool{false, true} {
		t.Run(fmt.Sprintf("providerFirst=%v", providerFirst), func(t *testing.T) {
			ctx := context.Background()
			client := enttest.NewClient(t)
			st := NewCompositeStore(client)
			rs := NewConduitRegistryStore(client)
			reg := registry.New(rs, registry.Config{})
			gen, err := reg.RegisterRelay(ctx, registry.RelayInstance{InstanceID: "relay-1", InternalEndpoint: "http://relay-1:9811"})
			require.NoError(t, err)

			proj := &store.Project{ID: uuid.NewString(), Name: "hist-" + uuid.NewString()[:8], Slug: "hist-" + uuid.NewString()[:8]}
			require.NoError(t, st.CreateProject(ctx, proj))
			op, dsk, alloc := uuid.NewString(), uuid.NewString(), uuid.NewString()
			in := &store.DesktopCreateIntent{ID: op, ProjectID: proj.ID, CallerKind: store.DesktopPrincipalHuman, CallerID: "alice",
				RequestID: "req-" + op, ParamsHash: "h", ParamsJSON: `{}`, DesktopID: dsk, AllocationID: alloc, Incarnation: 1,
				BrokerID: "b1", DesiredState: store.DesktopIntentDesiredRunning, CapacityIntent: `{"kind":"desktop"}`}
			d := &store.Desktop{ID: dsk, ProjectID: proj.ID, Name: "d", Status: store.DesktopStatusProvisioning, BrokerID: "b1",
				AllocationID: alloc, OperationID: op, SessionGeneration: 1, ControlGeneration: 1, ControlPaused: true, CreatedByID: "alice"}
			_, created, err := st.BeginDesktopCreate(ctx, in, d, &store.DesktopParticipant{PrincipalID: "alice",
				PrincipalKind: store.DesktopPrincipalHuman, Role: store.DesktopRoleOwner})
			require.NoError(t, err)
			require.True(t, created)

			now := time.Now().UTC()
			launch := func(inc int64) store.DesktopGuestLaunch {
				return store.DesktopGuestLaunch{ProjectID: proj.ID, DesktopID: dsk, AllocationID: alloc, Incarnation: inc,
					OperationID: op, BrokerID: "b1", Scope: store.DesktopGuestScopeConduit}
			}
			confirm := func() {
				_, err := client.Desktop.UpdateOneID(dsk).SetStatus(store.DesktopStatusRunning).SetQuarantined(false).
					SetQuarantineReason("").SetDispatchState(store.DesktopDispatchConfirmed).Save(ctx)
				require.NoError(t, err)
			}
			// connect registers a transport session with the production
			// allocator and binds the epoch it returns, as the relay does.
			sessions := 0
			connect := func(bindID string, l store.DesktopGuestLaunch, tok string) (string, int64) {
				sessions++
				sid := fmt.Sprintf("sess-%d", sessions)
				_, err := st.AdmitDesktopGuestConnection(ctx, store.DesktopGuestAdmit{BindingID: bindID, Launch: l, TokenHash: tok, SessionID: sid, Now: now})
				require.NoError(t, err)
				epoch, err := reg.InsertSessionWithNextEpoch(ctx, registry.SessionRecord{SessionID: sid, PrincipalKind: registry.PrincipalDesktop,
					PrincipalID: alloc, ProjectID: proj.ID, ExecScope: dsk, RelayInstanceID: "relay-1", RelayGeneration: gen,
					Transport: registry.TransportWS, EndpointIncarnation: fmt.Sprintf("%s-%d", uuid.NewString()[:4], sessions)})
				require.NoError(t, err)
				_, err = st.BindDesktopGuestEpoch(ctx, bindID, sid, epoch, l)
				require.NoError(t, err)
				return sid, epoch
			}
			counter := func() int64 {
				ps, err := rs.ListPrincipalSessions(ctx, registry.PrincipalDesktop, alloc)
				require.NoError(t, err)
				return ps.CurrentEpoch
			}
			bootstrap := func(id string, l store.DesktopGuestLaunch) {
				_, err := st.IssueDesktopGuestBootstrap(ctx, store.DesktopGuestIssue{BindingID: id, Launch: l, SecretHash: "h-" + id, ExpiresAt: now.Add(time.Minute), Now: now})
				require.NoError(t, err)
				_, err = st.RedeemDesktopGuestBootstrap(ctx, store.DesktopGuestRedeem{BindingID: id, Launch: l, SecretHash: "h-" + id,
					TokenHash: "t-" + id, TokenExpiresAt: now.Add(time.Minute), Now: now})
				require.NoError(t, err)
			}
			eligible := func(id, sid string, epoch int64, l store.DesktopGuestLaunch) bool {
				m, err := st.EvaluateDesktopGuestMedia(ctx, id, sid, epoch, l, now)
				require.NoError(t, err)
				return m.Eligible
			}

			// Run 1: B connects, then releases cleanly.
			l1 := launch(1)
			if providerFirst {
				confirm()
			}
			bootstrap("g1", l1)
			sidB, epB := connect("g1", l1, "t-g1")
			assert.EqualValues(t, 1, epB)
			if !providerFirst {
				assert.False(t, eligible("g1", sidB, epB, l1), "no media before the provider confirms")
				confirm()
			}
			assert.True(t, eligible("g1", sidB, epB, l1))
			released, err := st.ReleaseDesktopGuestConnection(ctx, "g1", sidB)
			require.NoError(t, err)
			require.True(t, released)
			ok, err := reg.DeleteSessionCAS(ctx, sidB, "relay-1", gen)
			require.NoError(t, err)
			assert.True(t, ok)
			b1, err := st.GetDesktopGuestBinding(ctx, "g1")
			require.NoError(t, err)
			assert.Empty(t, b1.SessionID, "an orderly release leaves no live session")
			assert.EqualValues(t, 0, b1.ConnectionEpoch)
			assert.EqualValues(t, 1, counter(), "the allocator keeps the last accepted epoch through release")
			assert.False(t, eligible("g1", sidB, epB, l1))

			// A Restart rotates the run; its connection continues the same counter.
			_, err = client.Desktop.UpdateOneID(dsk).SetIncarnation(2).SetQuarantined(true).SetQuarantineReason("start outcome unresolved").Save(ctx)
			require.NoError(t, err)
			l2 := launch(2)
			bootstrap("g2", l2)
			sidC, epC := connect("g2", l2, "t-g2")
			assert.EqualValues(t, 2, epC, "the epoch strictly advances across the rotation")
			assert.False(t, eligible("g2", sidC, epC, l2), "pending start: no media")
			confirm()
			assert.True(t, eligible("g2", sidC, epC, l2))

			// Delayed events of the old run's connection are inert.
			released, err = st.ReleaseDesktopGuestConnection(ctx, "g1", sidB)
			require.NoError(t, err)
			assert.False(t, released)
			_, err = st.BindDesktopGuestEpoch(ctx, "g1", sidB, epB, l1)
			require.Error(t, err)
			assert.True(t, eligible("g2", sidC, epC, l2))

			// Abrupt loss of C (no release), then D reconnects: a newer epoch,
			// and C's delayed disconnect or bind cannot disturb D.
			sidD, epD := connect("g2", l2, "t-g2")
			assert.EqualValues(t, 3, epD)
			released, err = st.ReleaseDesktopGuestConnection(ctx, "g2", sidC)
			require.NoError(t, err)
			assert.False(t, released)
			_, err = st.BindDesktopGuestEpoch(ctx, "g2", sidC, epC, l2)
			requireRefusal2(t, err)
			assert.False(t, eligible("g2", sidC, epC, l2))
			assert.True(t, eligible("g2", sidD, epD, l2))

			// A Hub restart (a fresh registry over the same database) keeps
			// the counter; the next connection advances it.
			reg2 := registry.New(rs, registry.Config{})
			assert.EqualValues(t, 3, counter())
			epE, err := reg2.InsertSessionWithNextEpoch(ctx, registry.SessionRecord{SessionID: "sess-restart", PrincipalKind: registry.PrincipalDesktop,
				PrincipalID: alloc, ProjectID: proj.ID, ExecScope: dsk, RelayInstanceID: "relay-1", RelayGeneration: gen,
				Transport: registry.TransportWS, EndpointIncarnation: "restart"})
			require.NoError(t, err)
			assert.EqualValues(t, 4, epE)
			_, err = reg2.DeleteSessionCAS(ctx, "sess-restart", "relay-1", gen)
			require.NoError(t, err)

			// Rotation alone never forgets the allocation's counter; only the
			// terminal delete does, and only for agents and desktops.
			assert.EqualValues(t, 4, counter())
			assert.Error(t, reg.ForgetPrincipalEpoch(ctx, registry.PrincipalBroker, "b1"))
			_, err = st.MarkDesktopDeleting(ctx, dsk, now)
			require.NoError(t, err)
			assert.False(t, eligible("g2", sidD, epD, l2))
			assert.EqualValues(t, 4, counter(), "deleting revokes authority without resetting the epoch history")
			require.NoError(t, reg.ForgetPrincipalEpoch(ctx, registry.PrincipalDesktop, alloc))
			assert.EqualValues(t, 0, counter())
			_, newly, err := st.MarkDesktopCapacityReleased(ctx, dsk)
			require.NoError(t, err)
			assert.True(t, newly)
			_, newly, err = st.MarkDesktopCapacityReleased(ctx, dsk)
			require.NoError(t, err)
			assert.False(t, newly, "a repeated terminal delete releases once")
		})
	}
}

func requireRefusal2(t *testing.T, err error) {
	t.Helper()
	require.Error(t, err)
	assert.True(t, errors.Is(err, store.ErrDesktopGuestRefused))
}
