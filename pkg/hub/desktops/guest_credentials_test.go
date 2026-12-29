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

package desktops

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strconv"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/GoogleCloudPlatform/scion/pkg/store"
)

type guestEnv struct {
	*intentEnv
	g *GuestCredentials
}

func newGuestEnv(t *testing.T) *guestEnv {
	e := newIntentEnv(t, 4)
	return &guestEnv{intentEnv: e, g: NewGuestCredentials(e.st)}
}

// createDesktop runs a real managed create and returns the committed row.
func (e *guestEnv) createDesktop(t *testing.T, name, requestID string) *store.Desktop {
	t.Helper()
	resp := e.create(t, "owner-1", CreateDesktopRequest{Name: name, RequestID: requestID})
	require.Equal(t, http.StatusCreated, resp.StatusCode)
	id := stringID(t, decodeBody(t, resp))
	d, err := e.st.GetDesktop(context.Background(), id)
	require.NoError(t, err)
	return d
}

// loseReplyDesktop leaves a desktop whose broker create reply was lost: the
// row is pending (provisioning) and quarantined, the provider holds it.
func (e *guestEnv) loseReplyDesktop(t *testing.T, requestID string) (*store.Desktop, func() int) {
	t.Helper()
	var lose atomic.Bool
	lose.Store(true)
	e.fa.loseReply = func() error {
		if lose.Load() {
			return errors.New("connection reset by peer")
		}
		return nil
	}
	resp := e.create(t, "owner-1", CreateDesktopRequest{Name: "Lost", RequestID: requestID})
	require.Equal(t, http.StatusBadGateway, resp.StatusCode)
	items, err := e.st.ListDesktopsByProject(context.Background(), e.proj.ID)
	require.NoError(t, err)
	require.Len(t, items, 1)
	require.True(t, items[0].Quarantined)
	// Provider inventory/retry of the same operation confirms the workload.
	return items[0], func() int {
		lose.Store(false)
		return e.create(t, "owner-1", CreateDesktopRequest{Name: "Lost", RequestID: requestID}).StatusCode
	}
}

func (e *guestEnv) connect(t *testing.T, d *store.Desktop, session string, epoch int64, token string) {
	t.Helper()
	ctx := context.Background()
	b, err := e.g.AdmitConnection(ctx, token, session)
	require.NoError(t, err)
	require.NoError(t, e.g.BindEpoch(ctx, b.ID, session, epoch))
}

func (e *guestEnv) redeemFresh(t *testing.T, d *store.Desktop) (*GuestToken, string) {
	t.Helper()
	boot, err := e.g.IssueBootstrap(context.Background(), d)
	require.NoError(t, err)
	tok, err := e.g.Redeem(context.Background(), boot)
	require.NoError(t, err)
	return tok, boot
}

func TestGuestCredentials_ProviderFirstLeavesBootstrapRedeemable(t *testing.T) {
	e := newGuestEnv(t)
	ctx := context.Background()
	d := e.createDesktop(t, "PF", "req-pf")
	require.Equal(t, store.DesktopDispatchConfirmed, d.DispatchState)
	boot, err := e.g.IssueBootstrap(ctx, d)
	require.NoError(t, err)

	tok, err := e.g.Redeem(ctx, boot)
	require.NoError(t, err)
	b, err := e.g.AdmitConnection(ctx, tok.Token, "s1")
	require.NoError(t, err)
	m, err := e.g.Media(ctx, b.ID, "s1", 0)
	require.NoError(t, err)
	assert.False(t, m.Eligible, "no epoch bound yet")
	require.NoError(t, e.g.BindEpoch(ctx, b.ID, "s1", 3))
	m, err = e.g.Media(ctx, b.ID, "s1", 3)
	require.NoError(t, err)
	assert.True(t, m.Eligible)
	assert.Equal(t, effects{desktops: 1, intents: 1, slots: 1, dispatches: 1, charges: 1, held: 1}, e.effects(t))
}

func TestGuestCredentials_RedemptionFirstAfterLostReplyThenInventory(t *testing.T) {
	e := newGuestEnv(t)
	ctx := context.Background()
	d, inventory := e.loseReplyDesktop(t, "req-rf")
	tok, _ := e.redeemFresh(t, d)
	b, err := e.g.AdmitConnection(ctx, tok.Token, "s1")
	require.NoError(t, err)
	require.NoError(t, e.g.BindEpoch(ctx, b.ID, "s1", 1))

	m, err := e.g.Media(ctx, b.ID, "s1", 1)
	require.NoError(t, err)
	assert.True(t, m.Connected)
	assert.False(t, m.Eligible, "a guest connection is not provider confirmation")
	assert.False(t, m.ProviderConfirmed)

	require.Equal(t, http.StatusOK, inventory())
	m, err = e.g.Media(ctx, b.ID, "s1", 1)
	require.NoError(t, err)
	assert.True(t, m.Eligible)
	assert.Equal(t, effects{desktops: 1, intents: 1, slots: 1, dispatches: 2, charges: 1, held: 1}, e.effects(t),
		"one allocation and one charge across both observations")
}

func TestGuestCredentials_WrongIncarnationReportOrCredentialGrantsNothing(t *testing.T) {
	e := newGuestEnv(t)
	ctx := context.Background()
	d := e.createDesktop(t, "WI", "req-wi")
	// A complete target for another incarnation is shape only.
	stale := *d
	stale.Incarnation = d.Incarnation + 1
	_, err := e.g.IssueBootstrap(ctx, &stale)
	assert.Equal(t, store.DesktopGuestBindingMismatch, GuestCause(err))
	other := *d
	other.AllocationID = "alloc-not-this-run"
	_, err = e.g.IssueBootstrap(ctx, &other)
	assert.Equal(t, store.DesktopGuestBindingMismatch, GuestCause(err))
}

func TestGuestCredentials_ConcurrentRedemptionAndReplay(t *testing.T) {
	e := newGuestEnv(t)
	ctx := context.Background()
	d := e.createDesktop(t, "CR", "req-cr")
	boot, err := e.g.IssueBootstrap(ctx, d)
	require.NoError(t, err)

	var wg sync.WaitGroup
	var wins atomic.Int32
	start := make(chan struct{})
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			if _, err := e.g.Redeem(ctx, boot); err == nil {
				wins.Add(1)
			} else {
				assert.ErrorIs(t, err, ErrGuestDenied)
			}
		}()
	}
	close(start)
	wg.Wait()
	assert.EqualValues(t, 1, wins.Load())

	_, err = e.g.Redeem(ctx, boot)
	assert.Equal(t, store.DesktopGuestConsumed, GuestCause(err), "replay")
}

func TestGuestCredentials_StoppedOrDeletedRunRefusesEverything(t *testing.T) {
	e := newGuestEnv(t)
	ctx := context.Background()
	d := e.createDesktop(t, "ST", "req-st")
	pending, err := e.g.IssueBootstrap(ctx, d)
	require.NoError(t, err)
	// A second run's bootstrap, redeemed and connected.
	d2 := e.createDesktop(t, "ST2", "req-st2")
	tok, _ := e.redeemFresh(t, d2)
	b, err := e.g.AdmitConnection(ctx, tok.Token, "s1")
	require.NoError(t, err)
	require.NoError(t, e.g.BindEpoch(ctx, b.ID, "s1", 1))

	for _, id := range []string{d.ID, d2.ID} {
		resp := e.doJSON(t, http.MethodDelete, "/api/v1/desktops/"+id, "owner-1", store.DesktopPrincipalHuman, nil)
		require.Less(t, resp.StatusCode, 300)
	}
	_, err = e.g.Redeem(ctx, pending)
	assert.Contains(t, []store.DesktopGuestRefusal{store.DesktopGuestRevokedState, store.DesktopGuestNoLaunch}, GuestCause(err))
	_, err = e.g.Refresh(ctx, tok.Token)
	assert.Contains(t, []store.DesktopGuestRefusal{store.DesktopGuestRevokedState, store.DesktopGuestNoLaunch}, GuestCause(err))
	_, err = e.g.AdmitConnection(ctx, tok.Token, "s2")
	assert.Error(t, err)
	m, err := e.g.Media(ctx, b.ID, "s1", 1)
	require.NoError(t, err)
	assert.False(t, m.Eligible)
	_, err = e.g.IssueBootstrap(ctx, d)
	assert.Error(t, err, "no new bootstrap for a deleted launch")
}

func TestGuestCredentials_CancellationBetweenObservationsIsNeverRevived(t *testing.T) {
	e := newGuestEnv(t)
	ctx := context.Background()
	d, inventory := e.loseReplyDesktop(t, "req-cancel")
	tok, _ := e.redeemFresh(t, d)
	b, err := e.g.AdmitConnection(ctx, tok.Token, "s1")
	require.NoError(t, err)
	require.NoError(t, e.g.BindEpoch(ctx, b.ID, "s1", 1))

	resp := e.doJSON(t, http.MethodDelete, "/api/v1/desktops/"+d.ID, "owner-1", store.DesktopPrincipalHuman, nil)
	require.Less(t, resp.StatusCode, 500)
	// Late provider confirmation arrives after the cancellation: no revival.
	assert.Equal(t, http.StatusGone, inventory(), "the retried create reports the cancellation")
	m, err := e.g.Media(ctx, b.ID, "s1", 1)
	require.NoError(t, err)
	assert.False(t, m.Eligible)
	_, err = e.g.AdmitConnection(ctx, tok.Token, "s2")
	assert.Error(t, err)
}

func TestGuestCredentials_ReplacementConnectionOwnsEpochWithoutExtraChargeOrRelease(t *testing.T) {
	e := newGuestEnv(t)
	ctx := context.Background()
	d := e.createDesktop(t, "RC", "req-rc")
	tok, boot := e.redeemFresh(t, d)
	before := e.effects(t)

	e.connect(t, d, "A", 1, tok.Token)
	e.connect(t, d, "B", 2, tok.Token)

	// A's delayed bind, renewal, disconnect and expiry are all inert.
	bid := tok.Binding.ID
	assert.Error(t, e.g.BindEpoch(ctx, bid, "A", 1))
	_, err := e.g.CheckSession(ctx, bid, "A", tok.Token)
	assert.Equal(t, store.DesktopGuestStaleSession, GuestCause(err), "no stale renewal from A")
	released, err := e.g.Release(ctx, bid, "A")
	require.NoError(t, err)
	assert.False(t, released)
	for _, inventoryBetween := range []bool{false, true} {
		if inventoryBetween {
			// Provider inventory arriving between A's stale events and B's end.
			_, err := e.fa.InspectAllocation(ctx, d.BrokerID, d.AllocationID)
			require.NoError(t, err)
		}
		m, err := e.g.Media(ctx, bid, "B", 2)
		require.NoError(t, err)
		assert.True(t, m.Eligible, "only B holds eligibility")
		m, err = e.g.Media(ctx, bid, "A", 1)
		require.NoError(t, err)
		assert.False(t, m.Eligible)
	}
	_, err = e.g.CheckSession(ctx, bid, "B", tok.Token)
	require.NoError(t, err)

	// B really disconnects: eligibility is gone though the provider still
	// confirms the workload; nothing stopped, allocated or released.
	released, err = e.g.Release(ctx, bid, "B")
	require.NoError(t, err)
	assert.True(t, released)
	m, err := e.g.Media(ctx, bid, "B", 2)
	require.NoError(t, err)
	assert.False(t, m.Eligible)
	assert.True(t, m.ProviderConfirmed)
	assert.Equal(t, before, e.effects(t), "no extra allocation, charge or release")
	got, err := e.st.GetDesktop(ctx, d.ID)
	require.NoError(t, err)
	assert.Equal(t, store.DesktopStatusRunning, got.Status)
	assert.Nil(t, got.DeletedAt)

	// The consumed bootstrap is never redeemable again.
	_, err = e.g.IssueBootstrap(ctx, d)
	assert.Equal(t, store.DesktopGuestAlreadyIssued, GuestCause(err))
	_, err = e.g.Redeem(ctx, boot)
	assert.Equal(t, store.DesktopGuestConsumed, GuestCause(err))
}

func TestGuestCredentials_RefreshRotatesAndEnforcesExpiry(t *testing.T) {
	e := newGuestEnv(t)
	ctx := context.Background()
	now := time.Now().UTC()
	e.g.Now = func() time.Time { return now }
	d := e.createDesktop(t, "RF", "req-rf2")
	tok, _ := e.redeemFresh(t, d)
	e.connect(t, d, "s1", 1, tok.Token)

	next, err := e.g.Refresh(ctx, tok.Token)
	require.NoError(t, err)
	_, err = e.g.Refresh(ctx, tok.Token)
	assert.Equal(t, store.DesktopGuestUnknown, GuestCause(err), "rotated-out token is dead")
	_, err = e.g.CheckSession(ctx, tok.Binding.ID, "s1", tok.Token)
	assert.Error(t, err)
	_, err = e.g.CheckSession(ctx, tok.Binding.ID, "s1", next.Token)
	require.NoError(t, err)

	now = now.Add(DefaultGuestTokenTTL + time.Second)
	_, err = e.g.CheckSession(ctx, tok.Binding.ID, "s1", next.Token)
	assert.Equal(t, store.DesktopGuestExpired, GuestCause(err))
	_, err = e.g.Refresh(ctx, next.Token)
	assert.Equal(t, store.DesktopGuestExpired, GuestCause(err))
	m, err := e.g.Media(ctx, tok.Binding.ID, "s1", 1)
	require.NoError(t, err)
	assert.False(t, m.Eligible, "no media after expiry")
}

func TestGuestCredentials_HTTPRoutesAcceptOnlyGuestCredentials(t *testing.T) {
	e := newGuestEnv(t)
	d := e.createDesktop(t, "HT", "req-ht")
	boot, err := e.g.IssueBootstrap(context.Background(), d)
	require.NoError(t, err)

	do := func(h http.HandlerFunc, method, bearer string) *httptest.ResponseRecorder {
		r := httptest.NewRequest(method, "/x", nil)
		if bearer != "" {
			r.Header.Set("Authorization", "Bearer "+bearer)
		}
		w := httptest.NewRecorder()
		h(w, r)
		return w
	}
	// An agent JWT, a user token, a bootstrap on the refresh route and a
	// workload token on the redeem route are all refused identically.
	agentJWT := "eyJhbGciOiJIUzI1NiJ9.eyJzdWIiOiJhZ2VudC0xIn0.c2ln"
	for _, c := range []string{"", agentJWT, "scion_pat_abc", boot + "x-not"} {
		w := do(e.g.HandleRefresh, http.MethodPost, c)
		assert.Equal(t, http.StatusUnauthorized, w.Code, "refresh with %q", c)
	}
	assert.Equal(t, http.StatusUnauthorized, do(e.g.HandleRedeem, http.MethodPost, agentJWT).Code)
	assert.Equal(t, http.StatusMethodNotAllowed, do(e.g.HandleRedeem, http.MethodGet, boot).Code)
	w := do(e.g.HandleRedeem, http.MethodPost, boot)
	require.Equal(t, http.StatusOK, w.Code)
	assert.Contains(t, w.Body.String(), `"token":"dgw1.`)
	assert.Equal(t, "no-store", w.Header().Get("Cache-Control"))
	// Replay is the same generic denial as an unknown credential.
	replay := do(e.g.HandleRedeem, http.MethodPost, boot)
	unknown := do(e.g.HandleRedeem, http.MethodPost, formatGuestCredential(GuestBootstrapPrefix, "nope", "nope"))
	assert.Equal(t, http.StatusUnauthorized, replay.Code)
	assert.Equal(t, unknown.Body.String(), replay.Body.String())
}

// rotateRow writes the desktop row as the lifecycle writer leaves it while a
// Start or Restart is pending: the next incarnation plus the pending-start
// marker. The create intent is not touched.
func (e *guestEnv) rotateRow(t *testing.T, id, status string, inc int64) *store.Desktop {
	t.Helper()
	_, err := e.client.Desktop.UpdateOneID(id).SetStatus(status).SetIncarnation(inc).
		SetQuarantined(true).SetQuarantineReason("start outcome unresolved").Save(context.Background())
	require.NoError(t, err)
	d, err := e.st.GetDesktop(context.Background(), id)
	require.NoError(t, err)
	return d
}

func (e *guestEnv) confirmRow(t *testing.T, id string) {
	t.Helper()
	_, err := e.client.Desktop.UpdateOneID(id).SetStatus(store.DesktopStatusRunning).SetQuarantined(false).
		SetQuarantineReason("").SetDispatchState(store.DesktopDispatchConfirmed).Save(context.Background())
	require.NoError(t, err)
}

func TestGuestCredentials_RotatedRunsKeepOneWorkloadOneChargeAndDenyPriorCredentials(t *testing.T) {
	e := newGuestEnv(t)
	ctx := context.Background()
	d := e.createDesktop(t, "Rot", "req-rot")
	baseline := e.effects(t)

	tok1, boot1 := e.redeemFresh(t, d)
	b1, err := e.g.AdmitConnection(ctx, tok1.Token, "s1")
	require.NoError(t, err)
	require.NoError(t, e.g.BindEpoch(ctx, b1.ID, "s1", 1))

	for inc := int64(2); inc <= 3; inc++ {
		prevTok := tok1
		pending := e.rotateRow(t, d.ID, "stopped", inc)
		boot, err := e.g.IssueBootstrap(ctx, pending)
		require.NoError(t, err, "the pending advanced run may bootstrap")
		tokN, err := e.g.Redeem(ctx, boot)
		require.NoError(t, err)
		_, err = e.g.Redeem(ctx, boot)
		assert.Equal(t, store.DesktopGuestConsumed, GuestCause(err))

		// The prior run's bootstrap and workload credentials grant nothing.
		_, err = e.g.Redeem(ctx, boot1)
		require.Error(t, err)
		_, err = e.g.Refresh(ctx, prevTok.Token)
		require.Error(t, err)
		_, err = e.g.AdmitConnection(ctx, prevTok.Token, "stale")
		require.Error(t, err)

		sess := "s" + strconv.FormatInt(inc, 10)
		bN, err := e.g.AdmitConnection(ctx, tokN.Token, sess)
		require.NoError(t, err)
		require.NoError(t, e.g.BindEpoch(ctx, bN.ID, sess, inc))
		m, err := e.g.Media(ctx, bN.ID, sess, inc)
		require.NoError(t, err)
		assert.False(t, m.Eligible, "connected, but the provider has not confirmed the advanced run")
		e.confirmRow(t, d.ID)
		m, err = e.g.Media(ctx, bN.ID, sess, inc)
		require.NoError(t, err)
		assert.True(t, m.Eligible)
		tok1 = tokN
		_ = boot
	}

	// Same-ID Create replay finds the committed desktop: no second workload
	// or charge.
	assert.Equal(t, http.StatusOK, e.create(t, "owner-1", CreateDesktopRequest{Name: "Rot", RequestID: "req-rot"}).StatusCode)
	assert.Equal(t, baseline, e.effects(t))
	intent, err := e.st.GetDesktopCreateIntentByDesktop(ctx, d.ID)
	require.NoError(t, err)
	assert.EqualValues(t, 1, intent.Incarnation, "the original create intent is not rewritten")
}

func TestGuestCredentials_LostRedemptionReplyKeepsSpentStateUntilExplicitRotation(t *testing.T) {
	e := newGuestEnv(t)
	ctx := context.Background()
	d := e.createDesktop(t, "Lost", "req-lost-redeem")
	baseline := e.effects(t)

	boot, err := e.g.IssueBootstrap(ctx, d)
	require.NoError(t, err)
	_, err = e.g.Redeem(ctx, boot) // the reply is lost: the guest never sees the token
	require.NoError(t, err)

	// The spent state survives; nothing restarts or re-issues automatically.
	_, err = e.g.Redeem(ctx, boot)
	assert.Equal(t, store.DesktopGuestConsumed, GuestCause(err))
	_, err = e.g.IssueBootstrap(ctx, d)
	assert.Equal(t, store.DesktopGuestAlreadyIssued, GuestCause(err))
	assert.Equal(t, baseline, e.effects(t))
	cur, err := e.st.GetDesktop(ctx, d.ID)
	require.NoError(t, err)
	assert.EqualValues(t, d.Incarnation, cur.Incarnation)

	// An explicitly authorized rotation recovers.
	pending := e.rotateRow(t, d.ID, store.DesktopStatusRunning, d.Incarnation+1)
	boot2, err := e.g.IssueBootstrap(ctx, pending)
	require.NoError(t, err)
	_, err = e.g.Redeem(ctx, boot2)
	require.NoError(t, err)
	assert.Equal(t, baseline, e.effects(t))
}
