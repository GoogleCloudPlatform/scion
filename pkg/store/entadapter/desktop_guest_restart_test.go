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

package entadapter_test

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/GoogleCloudPlatform/scion/pkg/ent/desktopcreateintent"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
)

// The lifecycle writer (ptone/scion#13140) is not part of this branch, so the
// tests write the rows it produces directly: Start and Restart commit the next
// incarnation and a pending-start marker on the desktop row, leave the
// original create intent untouched, and clear the marker once the provider
// confirms the advanced run.
const (
	pendingStartReason = "start outcome unresolved"
	pendingStopReason  = "stop outcome unresolved"
)

// setRow writes the desktop row exactly as a lifecycle writer would leave it.
func (f *guestFixture) setRow(status string, inc int64, quarantined bool, reason string) {
	f.t.Helper()
	_, err := f.client.Desktop.UpdateOneID(f.d.ID).SetStatus(status).SetIncarnation(inc).
		SetQuarantined(quarantined).SetQuarantineReason(reason).Save(context.Background())
	require.NoError(f.t, err)
}

// rotate commits the pending Start or Restart of incarnation inc from status
// from and points the fixture's launch at the advanced run.
func (f *guestFixture) rotate(from string, inc int64) store.DesktopGuestLaunch {
	f.t.Helper()
	old := f.launch
	f.setRow(from, inc, true, pendingStartReason)
	f.launch.Incarnation = inc
	return old
}

// confirmAdvanced is the provider's confirmed result for the pending Start.
func (f *guestFixture) confirmAdvanced() {
	f.t.Helper()
	_, err := f.client.Desktop.UpdateOneID(f.d.ID).SetStatus(store.DesktopStatusRunning).SetQuarantined(false).
		SetQuarantineReason("").SetDispatchState(store.DesktopDispatchConfirmed).Save(context.Background())
	require.NoError(f.t, err)
}

func (f *guestFixture) requireIntentUntouched() {
	f.t.Helper()
	in, err := f.client.DesktopCreateIntent.Query().Where(desktopcreateintent.DesktopIDEQ(f.d.ID)).Only(context.Background())
	require.NoError(f.t, err)
	assert.EqualValues(f.t, 1, in.Incarnation)
	assert.Equal(f.t, store.DesktopIntentDesiredRunning, in.DesiredState)
}

// requireStaleRefused asserts that a credential of the superseded run grants
// nothing on any operation.
func (f *guestFixture) requireStaleRefused(old store.DesktopGuestLaunch, id, hash, tok string) {
	f.t.Helper()
	ctx := context.Background()
	_, err := f.st.IssueDesktopGuestBootstrap(ctx, store.DesktopGuestIssue{
		BindingID: id + "-reissue", Launch: old, SecretHash: hash + "x", ExpiresAt: f.now.Add(time.Minute), Now: f.now})
	requireRefusal(f.t, err, store.DesktopGuestBindingMismatch)
	_, err = f.st.RedeemDesktopGuestBootstrap(ctx, store.DesktopGuestRedeem{BindingID: id, Launch: old, SecretHash: hash,
		TokenHash: tok + "y", TokenExpiresAt: f.now.Add(time.Minute), Now: f.now})
	requireRefusal(f.t, err, store.DesktopGuestBindingMismatch)
	_, err = f.st.AdmitDesktopGuestConnection(ctx, store.DesktopGuestAdmit{BindingID: id, Launch: old, TokenHash: tok, SessionID: "old", Now: f.now})
	requireRefusal(f.t, err, store.DesktopGuestBindingMismatch)
	_, err = f.st.BindDesktopGuestEpoch(ctx, id, "old", 9, old)
	requireRefusal(f.t, err, store.DesktopGuestBindingMismatch)
	_, err = f.st.CheckDesktopGuestSession(ctx, id, "old", tok, old, f.now)
	requireRefusal(f.t, err, store.DesktopGuestBindingMismatch)
	m, err := f.st.EvaluateDesktopGuestMedia(ctx, id, "old", 9, old, f.now)
	require.NoError(f.t, err)
	assert.False(f.t, m.Eligible)
	assert.Equal(f.t, store.DesktopGuestBindingMismatch, m.Reason)
}

func TestDesktopGuest_RotatedLaunchAdmitsInBothOrdersAcrossSuccessiveRotations(t *testing.T) {
	cases := []struct {
		name string
		from string
	}{
		{"restart from running", store.DesktopStatusRunning},
		{"restart from paused", store.DesktopStatusPaused},
		{"restart from stopped", "stopped"},
		{"start from stopped", "stopped"},
	}
	for _, c := range cases {
		for _, guestFirst := range []bool{true, false} {
			t.Run(fmt.Sprintf("%s/guestFirst=%v", c.name, guestFirst), func(t *testing.T) {
				ctx := context.Background()
				f := newGuestFixture(t)
				f.confirmProvider()
				_, err := f.issue("b1", "h1")
				require.NoError(t, err)
				_, err = f.redeem("b1", "h1", "t1")
				require.NoError(t, err)

				prevID, prevHash, prevTok := "b1", "h1", "t1"
				for rot, inc := 0, int64(2); rot < 2; rot, inc = rot+1, inc+1 {
					old := f.rotate(c.from, inc)
					id, hash, tok := fmt.Sprintf("r%d", inc), fmt.Sprintf("rh%d", inc), fmt.Sprintf("rt%d", inc)

					// The advanced run is pending: it may bootstrap, but has no media.
					_, err = f.issue(id, hash)
					require.NoError(t, err)
					f.requireStaleRefused(old, prevID, prevHash, prevTok)

					bring := func() {
						_, err := f.redeem(id, hash, tok)
						require.NoError(t, err)
						_, err = f.redeem(id, hash, tok+"2")
						requireRefusal(t, err, store.DesktopGuestConsumed)
						_, err = f.admit(id, tok, "s"+id)
						require.NoError(t, err)
						_, err = f.st.BindDesktopGuestEpoch(ctx, id, "s"+id, inc, f.launch)
						require.NoError(t, err)
					}
					if guestFirst {
						bring()
						m := f.media(id, "s"+id, inc)
						assert.True(t, m.Connected)
						assert.False(t, m.Eligible, "no media before provider confirmation")
						f.confirmAdvanced()
					} else {
						f.confirmAdvanced()
						pre, err := f.st.EvaluateDesktopGuestMedia(ctx, id, "s"+id, inc, f.launch, f.now)
						if err == nil {
							assert.False(t, pre.Eligible, "no media before the guest connects")
						}
						bring()
					}
					m := f.media(id, "s"+id, inc)
					assert.True(t, m.Connected)
					assert.True(t, m.ProviderConfirmed)
					assert.True(t, m.Eligible)

					// Steady state after the rotation: refresh still works.
					_, err = f.st.CheckDesktopGuestSession(ctx, id, "s"+id, tok, f.launch, f.now)
					require.NoError(t, err)
					f.requireStaleRefused(old, prevID, prevHash, prevTok)
					f.requireIntentUntouched()
					prevID, prevHash, prevTok = id, hash, tok
					// The next rotation starts from the running state.
					c.from = store.DesktopStatusRunning
					if rot == 0 && c.name != "restart from running" {
						c.from = "stopped"
					}
				}
			})
		}
	}
}

func TestDesktopGuest_InterruptedStartBootstrapIsCancellable(t *testing.T) {
	ctx := context.Background()
	t.Run("cancel before issue", func(t *testing.T) {
		f := newGuestFixture(t)
		f.rotate("stopped", 2)
		_, err := f.st.MarkDesktopDeleting(ctx, f.d.ID, f.now)
		require.NoError(t, err)
		_, err = f.issue("b1", "h1")
		require.Error(t, err)
		assert.ErrorIs(t, err, store.ErrDesktopGuestRefused)
		_, err = f.st.GetDesktopGuestBindingByLaunch(ctx, f.launch.AllocationID, f.launch.Incarnation)
		assert.ErrorIs(t, err, store.ErrNotFound)
	})
	t.Run("cancel between issue and redeem", func(t *testing.T) {
		f := newGuestFixture(t)
		f.rotate("stopped", 2)
		_, err := f.issue("b1", "h1")
		require.NoError(t, err)
		_, err = f.st.MarkDesktopDeleting(ctx, f.d.ID, f.now)
		require.NoError(t, err)
		_, err = f.redeem("b1", "h1", "t1")
		require.Error(t, err)
		assert.ErrorIs(t, err, store.ErrDesktopGuestRefused)
		// A late provider success cannot restore authority.
		no := false
		_, err = f.st.TransitionDesktop(ctx, f.d.ID, store.DesktopWriteGuard{AllocationID: f.d.AllocationID, Incarnation: 2,
			OperationID: f.launch.OperationID, PermittedStatuses: []string{"stopped"}, AllowQuarantined: true},
			store.DesktopTransition{Status: store.DesktopStatusRunning, Quarantine: &no})
		require.Error(t, err)
		_, err = f.redeem("b1", "h1", "t1")
		require.Error(t, err)
		assert.False(t, f.media("b1", "s", 1).Eligible)
	})
	t.Run("pending start becomes a pending stop between redeem and admit", func(t *testing.T) {
		f := newGuestFixture(t)
		f.rotate("stopped", 2)
		_, err := f.issue("b1", "h1")
		require.NoError(t, err)
		_, err = f.redeem("b1", "h1", "t1")
		require.NoError(t, err)
		f.setRow(store.DesktopStatusRunning, 2, true, pendingStopReason)
		_, err = f.admit("b1", "t1", "s1")
		requireRefusal(t, err, store.DesktopGuestNoLaunch)
		_, err = f.st.RefreshDesktopGuestToken(ctx, store.DesktopGuestRefresh{BindingID: "b1", Launch: f.launch,
			TokenHash: "t1", NewTokenHash: "t2", NewTokenExpiresAt: f.now.Add(time.Minute), Now: f.now})
		requireRefusal(t, err, store.DesktopGuestNoLaunch)
	})
}

func TestDesktopGuest_NonLaunchingRowsGrantNoBootstrap(t *testing.T) {
	cases := []struct {
		name   string
		status string
		inc    int64
		q      bool
		reason string
	}{
		{"ordinary stopped", "stopped", 2, false, ""},
		{"stopped with stale reason, run not advanced", "stopped", 1, true, pendingStartReason},
		{"stopped with stop pending", "stopped", 2, true, pendingStopReason},
		{"stopped with unrelated quarantine", "stopped", 2, true, "operator hold"},
		{"running with stop pending", store.DesktopStatusRunning, 2, true, pendingStopReason},
		{"running with unrelated quarantine", store.DesktopStatusRunning, 2, true, "operator hold"},
		{"running with unadvanced pending start", store.DesktopStatusRunning, 1, true, pendingStartReason},
		{"paused with stop pending", store.DesktopStatusPaused, 2, true, pendingStopReason},
		{"provisioning rotated", store.DesktopStatusProvisioning, 2, false, ""},
		{"deleting", store.DesktopStatusDeleting, 2, false, ""},
		{"deleted", store.DesktopStatusDeleted, 2, false, ""},
		{"error", store.DesktopStatusError, 2, false, ""},
		{"lost", "lost", 2, false, ""},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			f := newGuestFixture(t)
			f.setRow(c.status, c.inc, c.q, c.reason)
			f.launch.Incarnation = c.inc
			_, err := f.issue("b1", "h1")
			require.Error(t, err)
			assert.ErrorIs(t, err, store.ErrDesktopGuestRefused)
			_, err = f.st.GetDesktopGuestBindingByLaunch(context.Background(), f.launch.AllocationID, f.launch.Incarnation)
			assert.ErrorIs(t, err, store.ErrNotFound)
		})
	}
}

func TestDesktopGuest_RotatedLaunchRefusesMismatchedIdentity(t *testing.T) {
	mut := map[string]func(l *store.DesktopGuestLaunch){
		"project":     func(l *store.DesktopGuestLaunch) { l.ProjectID = "other" },
		"broker":      func(l *store.DesktopGuestLaunch) { l.BrokerID = "other" },
		"operation":   func(l *store.DesktopGuestLaunch) { l.OperationID = "other" },
		"allocation":  func(l *store.DesktopGuestLaunch) { l.AllocationID = "other" },
		"scope":       func(l *store.DesktopGuestLaunch) { l.Scope = "other" },
		"incarnation": func(l *store.DesktopGuestLaunch) { l.Incarnation++ },
		"previous":    func(l *store.DesktopGuestLaunch) { l.Incarnation-- },
	}
	for name, m := range mut {
		t.Run(name, func(t *testing.T) {
			f := newGuestFixture(t)
			f.rotate("stopped", 2)
			l := f.launch
			m(&l)
			_, err := f.st.IssueDesktopGuestBootstrap(context.Background(), store.DesktopGuestIssue{
				BindingID: "b1", Launch: l, SecretHash: "h1", ExpiresAt: f.now.Add(time.Minute), Now: f.now})
			require.Error(t, err)
			assert.ErrorIs(t, err, store.ErrDesktopGuestRefused)
		})
	}
}

func TestDesktopGuest_RegressedGenerationBelowIntentRefused(t *testing.T) {
	f := newGuestFixtureAt(t, 3)
	// The row now carries an older generation than the intent recorded.
	f.setRow(store.DesktopStatusRunning, 2, false, "")
	f.launch.Incarnation = 2
	_, err := f.issue("b1", "h1")
	requireRefusal(t, err, store.DesktopGuestBindingMismatch)
}

func TestDesktopGuest_OriginalIntentAloneIsNotAuthority(t *testing.T) {
	// The create intent still wants the desktop running and names the
	// original incarnation, yet a credential for that superseded run is
	// refused once the row has advanced.
	f := newGuestFixture(t)
	orig := f.launch
	f.rotate(store.DesktopStatusRunning, 2)
	_, err := f.st.IssueDesktopGuestBootstrap(context.Background(), store.DesktopGuestIssue{
		BindingID: "b1", Launch: orig, SecretHash: "h1", ExpiresAt: f.now.Add(time.Minute), Now: f.now})
	requireRefusal(t, err, store.DesktopGuestBindingMismatch)
}
