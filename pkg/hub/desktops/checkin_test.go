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

package desktops

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/GoogleCloudPlatform/scion/pkg/conduit/clock"
	"github.com/GoogleCloudPlatform/scion/pkg/conduit/registry"
	"github.com/GoogleCloudPlatform/scion/pkg/conduit/relay"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
)

type closeRecorder struct {
	done   chan struct{}
	closes atomic.Int32
	code   atomic.Uint32
}

func newCloseRecorder() *closeRecorder { return &closeRecorder{done: make(chan struct{})} }

func (c *closeRecorder) Done() <-chan struct{} { return c.done }

func (c *closeRecorder) CloseWithCode(code uint32, _ string) error {
	c.closes.Add(1)
	c.code.Store(code)
	return nil
}

// checkinWorld is a tracker on a fake clock with one armed connection and
// scripted live checks.
type checkinWorld struct {
	clk     *clock.Fake
	tr      *CheckinTracker
	handle  *closeRecorder
	record  *CheckinRecord
	p       relay.Principal
	sess    relay.RefreshSession
	b       store.DesktopGuestBinding
	row     registry.SessionRecord
	current int64
	noRow   bool

	credErr, listErr error
	// during, when set, runs inside the credential check.
	during func(ctx context.Context)
	checks atomic.Int32
}

func (w *checkinWorld) CheckSession(ctx context.Context, _, _, _ string) (*store.DesktopGuestBinding, error) {
	w.checks.Add(1)
	if w.during != nil {
		w.during(ctx)
	}
	if w.credErr != nil {
		return nil, w.credErr
	}
	b := w.b
	return &b, nil
}

func (w *checkinWorld) ListPrincipalSessions(context.Context, string, string) (registry.PrincipalSessions, error) {
	ps := registry.PrincipalSessions{PrincipalKind: registry.PrincipalDesktop, PrincipalID: "alloc", CurrentEpoch: w.current}
	if !w.noRow {
		ps.Sessions = []registry.SessionView{{Session: w.row}}
	}
	return ps, w.listErr
}

func newCheckinWorld(t *testing.T) *checkinWorld {
	t.Helper()
	w := &checkinWorld{clk: clock.NewFake(time.Unix(1_000_000, 0)), current: 3}
	w.tr = NewCheckinTracker(CheckinConfig{Clock: w.clk})
	w.p = relay.Principal{Kind: registry.PrincipalDesktop, ID: "alloc", ProjectID: "proj", ExecScope: "dsk", Incarnation: "7", SessionID: "s1"}
	w.sess = relay.RefreshSession{SessionID: "s1", EndpointIncarnation: "7"}
	w.b = store.DesktopGuestBinding{ID: "bind", AllocationID: "alloc", ProjectID: "proj", DesktopID: "dsk", Incarnation: 7, SessionID: "s1", ConnectionEpoch: 3}
	w.row = registry.SessionRecord{SessionID: "s1", PrincipalKind: registry.PrincipalDesktop, PrincipalID: "alloc", ProjectID: "proj",
		ExecScope: "dsk", EndpointIncarnation: "7", RelayInstanceID: "relay-a", RelayGeneration: 2, ConnectionEpoch: 3}
	w.arm(t)
	return w
}

// arm reserves and arms w.p's session.
func (w *checkinWorld) arm(t *testing.T) {
	t.Helper()
	r, err := w.tr.Reserve(w.p.SessionID)
	require.NoError(t, err)
	id, err := NewCheckinIdentity(w.p, &w.b, w.row, w.row.ConnectionEpoch)
	require.NoError(t, err)
	w.record, w.handle = r, newCloseRecorder()
	require.NoError(t, w.tr.Arm(context.Background(), r, id, w.handle))
}

func (w *checkinWorld) refresh(ctx context.Context) error {
	return w.tr.Refresh(ctx, w.p, w.sess, "token", w, w)
}

func (w *checkinWorld) tracked() int {
	w.tr.mu.Lock()
	defer w.tr.mu.Unlock()
	return len(w.tr.records)
}

func refusalCause(t *testing.T, err error) CheckinCause {
	t.Helper()
	var r *CheckinRefusal
	require.ErrorAs(t, err, &r)
	return r.Cause
}

// assertEnded asserts the record is gone, no timer is left and the tracker
// closed the handle closes times.
func (w *checkinWorld) assertEnded(t *testing.T, closes int32) {
	t.Helper()
	assert.Zero(t, w.tracked())
	assert.Zero(t, w.clk.Pending(), "no timer left")
	w.clk.Advance(time.Hour)
	assert.Equal(t, closes, w.handle.closes.Load())
}

func TestCheckinDefaults(t *testing.T) {
	c := CheckinConfig{}.withDefaults()
	assert.Equal(t, 35*time.Second, c.InitialCheckinDeadline)
	assert.Equal(t, 35*time.Second, c.RenewedCheckinDeadline)
	assert.Equal(t, 5*time.Second, c.EvalTimeout)
	assert.Equal(t, 5*time.Second, c.ReleaseTimeout)
	assert.NotNil(t, c.Clock)
}

func TestCheckinExpiresWithoutRefresh(t *testing.T) {
	w := newCheckinWorld(t)
	w.clk.Advance(35*time.Second - time.Nanosecond)
	assert.Zero(t, w.handle.closes.Load())
	w.clk.Advance(time.Nanosecond)
	assert.Equal(t, int32(1), w.handle.closes.Load())
	assert.Equal(t, uint32(4401), w.handle.code.Load())
	assert.Equal(t, CheckinNotTracked, refusalCause(t, w.refresh(context.Background())), "late check-in after expiry")
	w.assertEnded(t, 1)
}

func TestCheckinTimelyRefreshMovesDeadlineAndStaleTimerIsNoop(t *testing.T) {
	w := newCheckinWorld(t)
	stale := w.record.armVersion
	for range 3 {
		w.clk.Advance(30 * time.Second)
		require.NoError(t, w.refresh(context.Background()))
		assert.Equal(t, 1, w.clk.Pending(), "one deadline timer, no evaluation timer left")
	}
	w.tr.expire(w.record, stale)
	w.tr.expire(w.record, w.record.armVersion) // current version, not yet due
	assert.Zero(t, w.handle.closes.Load())
	w.clk.Advance(35 * time.Second)
	w.assertEnded(t, 1)
}

// Ordering A: a callback that enters before the arm gets no credit and keeps
// the bind from arming afterwards.
func TestCheckinRefreshBeforeArmIsTerminal(t *testing.T) {
	w := newCheckinWorld(t)
	w.tr.Disarm(w.record)
	r, err := w.tr.Reserve("s1")
	require.NoError(t, err)
	assert.Equal(t, CheckinBeforeBind, refusalCause(t, w.refresh(context.Background())))
	assert.Zero(t, w.checks.Load(), "no live check, no credit")
	id, err := NewCheckinIdentity(w.p, &w.b, w.row, 3)
	require.NoError(t, err)
	require.ErrorIs(t, w.tr.Arm(context.Background(), r, id, w.handle), ErrCheckinNotPending)
	_, ok := w.tr.Pending("s1")
	assert.False(t, ok)
	w.assertEnded(t, 0)
}

func TestCheckinReservationAndArmGuards(t *testing.T) {
	w := newCheckinWorld(t)
	id := w.record.id
	_, err := w.tr.Reserve("s1")
	require.ErrorIs(t, err, ErrCheckinNotPending, "duplicate registration")
	require.ErrorIs(t, w.tr.Arm(context.Background(), w.record, id, w.handle), ErrCheckinNotPending, "armed twice")
	w.tr.Disarm(w.record)

	// Disconnect before the arm: never armed, cleaned up by record identity.
	old, err := w.tr.Reserve("s1")
	require.NoError(t, err)
	w.tr.Disarm(old)
	assert.Zero(t, w.tracked())
	require.ErrorIs(t, w.tr.Arm(context.Background(), old, id, w.handle), ErrCheckinNotPending)

	// A cancelled bind never arms.
	r, err := w.tr.Reserve("s1")
	require.NoError(t, err)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	require.ErrorIs(t, w.tr.Arm(ctx, r, id, w.handle), ErrCheckinNotPending)

	// The retired record neither arms nor disarms its successor.
	require.ErrorIs(t, w.tr.Arm(context.Background(), old, id, w.handle), ErrCheckinNotPending)
	w.tr.Disarm(old)
	got, ok := w.tr.Pending("s1")
	require.True(t, ok)
	assert.Same(t, r, got)
	w.tr.Disarm(r)

	var nilTracker *CheckinTracker
	_, err = nilTracker.Reserve("s1")
	require.ErrorIs(t, err, ErrCheckinNotPending)
	require.Error(t, nilTracker.Refresh(context.Background(), w.p, w.sess, "token", w, w))
	w.assertEnded(t, 0)
}

// countingClock counts the timers created on it.
type countingClock struct {
	*clock.Fake
	timers atomic.Int32
}

func (c *countingClock) AfterFunc(d time.Duration, f func()) clock.Timer {
	c.timers.Add(1)
	return c.Fake.AfterFunc(d, f)
}

// A session that has already ended, or cannot say, is never armed.
func TestCheckinArmRefusesEndedSession(t *testing.T) {
	ended := newCloseRecorder()
	close(ended.done)
	for name, handle := range map[string]*closeRecorder{"closed done": ended, "nil done": {}} {
		t.Run(name, func(t *testing.T) {
			w := newCheckinWorld(t)
			id := w.record.id
			w.tr.Disarm(w.record)
			clk := &countingClock{Fake: w.clk}
			w.tr.cfg.Clock = clk

			old, err := w.tr.Reserve("s1")
			require.NoError(t, err)
			require.ErrorIs(t, w.tr.Arm(context.Background(), old, id, handle), ErrCheckinNotPending)
			require.ErrorIs(t, w.tr.Arm(context.Background(), old, id, newCloseRecorder()), ErrCheckinNotPending,
				"the refused record stays unarmable")
			_, ok := w.tr.Pending("s1")
			assert.False(t, ok)
			_, err = w.tr.Reserve("s1")
			require.ErrorIs(t, err, ErrCheckinNotPending, "reserved until its Disarm")
			assert.Equal(t, CheckinNotTracked, refusalCause(t, w.refresh(context.Background())))
			_, err = w.tr.Reserve("s1")
			require.ErrorIs(t, err, ErrCheckinNotPending, "a check-in does not free the id")
			assert.Zero(t, clk.timers.Load())
			assert.Zero(t, handle.closes.Load(), "the tracker does not close an ended session")

			w.tr.Disarm(old)
			next, err := w.tr.Reserve("s1")
			require.NoError(t, err)
			live := newCloseRecorder()
			require.NoError(t, w.tr.Arm(context.Background(), next, id, live))
			w.tr.Disarm(old)
			assert.Equal(t, 1, w.tracked(), "a stale Disarm keeps the successor")
			w.clk.Advance(35 * time.Second)
			assert.Equal(t, int32(1), live.closes.Load())
			assert.Zero(t, w.tracked())
		})
	}
}

// A stale disconnect and stale timers of a retired connection never disturb a
// successor, on the same tracker or on another runtime's.
func TestCheckinReplacementIsolated(t *testing.T) {
	w := newCheckinWorld(t)
	old, oldVersion, oldHandle := w.record, w.record.armVersion, w.handle
	w.tr.Disarm(old)
	w.clk.Advance(time.Second)
	w.arm(t)
	w.tr.Disarm(old)
	w.tr.expire(old, oldVersion)
	w.clk.Advance(34 * time.Second)
	assert.Zero(t, w.handle.closes.Load(), "the predecessor's deadline does not apply")
	require.NoError(t, w.refresh(context.Background()))
	assert.Zero(t, oldHandle.closes.Load())

	other := NewCheckinTracker(CheckinConfig{Clock: w.clk})
	r2, err := other.Reserve("s1")
	require.NoError(t, err)
	h2 := newCloseRecorder()
	require.NoError(t, other.Arm(context.Background(), r2, w.record.id, h2))
	other.Disarm(w.record) // a foreign record is not in this tracker
	w.tr.Disarm(w.record)
	w.clk.Advance(35 * time.Second)
	assert.Equal(t, int32(1), h2.closes.Load())
	assert.Zero(t, w.handle.closes.Load())
}

func TestCheckinRefusalsAreClassifiedAndTerminal(t *testing.T) {
	boom := errors.New("store down")
	cases := []struct {
		name string
		mod  func(w *checkinWorld)
		want CheckinCause
	}{
		{"principal kind", func(w *checkinWorld) { w.p.Kind = registry.PrincipalAgent }, CheckinIdentityMismatch},
		{"principal allocation", func(w *checkinWorld) { w.p.ID = "x" }, CheckinIdentityMismatch},
		{"principal project", func(w *checkinWorld) { w.p.ProjectID = "x" }, CheckinIdentityMismatch},
		{"principal scope", func(w *checkinWorld) { w.p.ExecScope = "x" }, CheckinIdentityMismatch},
		{"principal incarnation", func(w *checkinWorld) { w.p.Incarnation = "07" }, CheckinIdentityMismatch},
		{"principal session", func(w *checkinWorld) { w.p.SessionID = "x" }, CheckinIdentityMismatch},
		{"endpoint incarnation", func(w *checkinWorld) { w.sess.EndpointIncarnation = "8" }, CheckinIdentityMismatch},
		{"unknown session", func(w *checkinWorld) { w.sess.SessionID = "x" }, CheckinNotTracked},
		{"binding id", func(w *checkinWorld) { w.b.ID = "x" }, CheckinIdentityMismatch},
		{"binding allocation", func(w *checkinWorld) { w.b.AllocationID = "x" }, CheckinIdentityMismatch},
		{"binding project", func(w *checkinWorld) { w.b.ProjectID = "x" }, CheckinIdentityMismatch},
		{"binding desktop", func(w *checkinWorld) { w.b.DesktopID = "x" }, CheckinIdentityMismatch},
		{"binding incarnation", func(w *checkinWorld) { w.b.Incarnation = 8 }, CheckinIdentityMismatch},
		{"binding session", func(w *checkinWorld) { w.b.SessionID = "x" }, CheckinIdentityMismatch},
		{"binding epoch", func(w *checkinWorld) { w.b.ConnectionEpoch = 0 }, CheckinIdentityMismatch},
		{"row kind", func(w *checkinWorld) { w.row.PrincipalKind = registry.PrincipalAgent }, CheckinIdentityMismatch},
		{"row allocation", func(w *checkinWorld) { w.row.PrincipalID = "x" }, CheckinIdentityMismatch},
		{"row project", func(w *checkinWorld) { w.row.ProjectID = "x" }, CheckinIdentityMismatch},
		{"row scope", func(w *checkinWorld) { w.row.ExecScope = "x" }, CheckinIdentityMismatch},
		{"row incarnation", func(w *checkinWorld) { w.row.EndpointIncarnation = "8" }, CheckinIdentityMismatch},
		{"row relay instance", func(w *checkinWorld) { w.row.RelayInstanceID = "relay-b" }, CheckinIdentityMismatch},
		{"row relay generation", func(w *checkinWorld) { w.row.RelayGeneration = 3 }, CheckinIdentityMismatch},
		{"row epoch", func(w *checkinWorld) { w.row.ConnectionEpoch = 4 }, CheckinIdentityMismatch},
		{"credential denied", func(w *checkinWorld) { w.credErr = denied(store.DesktopGuestStaleSession) }, CheckinCredentialDenied},
		{"credential store error", func(w *checkinWorld) { w.credErr = boom }, CheckinEvaluationFailed},
		{"registry error", func(w *checkinWorld) { w.listErr = boom }, CheckinEvaluationFailed},
		{"row missing under a higher counter", func(w *checkinWorld) { w.noRow, w.current = true, 9 }, CheckinSessionRowMissing},
		{"counter unknown", func(w *checkinWorld) { w.current = 0 }, CheckinEpochUnknown},
		{"counter lower", func(w *checkinWorld) { w.current = 2 }, CheckinIdentityMismatch},
		{"counter strictly higher", func(w *checkinWorld) { w.current = 4 }, CheckinSuperseded},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			w := newCheckinWorld(t)
			tc.mod(w)
			err := w.refresh(context.Background())
			assert.Equal(t, tc.want, refusalCause(t, err))
			if w.sess.SessionID != "s1" {
				return // another session's record is untouched
			}
			// The caller closes the session; the tracker does not.
			w.assertEnded(t, 0)
		})
	}
}

func TestCheckinIdentityRequiresOneConnection(t *testing.T) {
	w := newCheckinWorld(t)
	for name, mod := range map[string]func(p *relay.Principal, b *store.DesktopGuestBinding, r *registry.SessionRecord, e *int64){
		"kind": func(p *relay.Principal, _ *store.DesktopGuestBinding, _ *registry.SessionRecord, _ *int64) {
			p.Kind = "agent"
		},
		"no session": func(p *relay.Principal, _ *store.DesktopGuestBinding, r *registry.SessionRecord, _ *int64) {
			p.SessionID, r.SessionID = "", ""
		},
		"zero epoch": func(_ *relay.Principal, _ *store.DesktopGuestBinding, r *registry.SessionRecord, e *int64) {
			r.ConnectionEpoch, *e = 0, 0
		},
		"binding launch": func(_ *relay.Principal, b *store.DesktopGuestBinding, _ *registry.SessionRecord, _ *int64) {
			b.Incarnation = 8
		},
		"binding desktop": func(_ *relay.Principal, b *store.DesktopGuestBinding, _ *registry.SessionRecord, _ *int64) {
			b.DesktopID = "x"
		},
		"local session": func(_ *relay.Principal, _ *store.DesktopGuestBinding, r *registry.SessionRecord, _ *int64) {
			r.SessionID = "x"
		},
		"local epoch": func(_ *relay.Principal, _ *store.DesktopGuestBinding, r *registry.SessionRecord, _ *int64) {
			r.ConnectionEpoch = 4
		},
		"relay instance": func(_ *relay.Principal, _ *store.DesktopGuestBinding, r *registry.SessionRecord, _ *int64) {
			r.RelayInstanceID = ""
		},
		"relay generation": func(_ *relay.Principal, _ *store.DesktopGuestBinding, r *registry.SessionRecord, _ *int64) {
			r.RelayGeneration = 0
		},
		"local incarnation": func(_ *relay.Principal, _ *store.DesktopGuestBinding, r *registry.SessionRecord, _ *int64) {
			r.EndpointIncarnation = "8"
		},
	} {
		p, b, r, e := w.p, w.b, w.row, int64(3)
		mod(&p, &b, &r, &e)
		_, err := NewCheckinIdentity(p, &b, r, e)
		assert.Error(t, err, name)
	}
	_, err := NewCheckinIdentity(w.p, nil, w.row, 3)
	assert.Error(t, err)
}

// §10:59: a positive check commits only strictly before both the deadline and
// the evaluation budget, whether or not a timer has run.
func TestCheckinEqualityAndLatenessLose(t *testing.T) {
	// A clock whose timers never run isolates the re-sample under lock.
	for name, tc := range map[string]struct {
		before, during time.Duration
		ok             bool
	}{
		"just inside evaluation budget": {0, 5*time.Second - time.Nanosecond, true},
		"equal to evaluation budget":    {0, 5 * time.Second, false},
		"just inside deadline":          {33 * time.Second, 2*time.Second - time.Nanosecond, true},
		"equal to deadline":             {33 * time.Second, 2 * time.Second, false},
		"entered at deadline":           {35 * time.Second, 0, false},
	} {
		t.Run(name, func(t *testing.T) {
			w := newCheckinWorld(t)
			lazy := &lazyTimers{Fake: w.clk}
			w.tr.cfg.Clock = lazy
			w.clk.Advance(0)
			w.tr.mu.Lock()
			w.record.timer.Stop() // the delayed deadline timer
			w.tr.mu.Unlock()
			w.clk.Advance(tc.before)
			w.during = func(context.Context) { w.clk.Advance(tc.during) }
			err := w.refresh(context.Background())
			if tc.ok {
				require.NoError(t, err)
				return
			}
			assert.Equal(t, CheckinExpired, refusalCause(t, err))
			assert.Zero(t, w.tracked())
		})
	}
}

// lazyTimers reads the fake time but never runs a timer.
type lazyTimers struct{ *clock.Fake }

func (l *lazyTimers) AfterFunc(time.Duration, func()) clock.Timer { return stoppedTimer{} }

type stoppedTimer struct{}

func (stoppedTimer) Stop() bool { return false }

func TestCheckinEvaluationCancellation(t *testing.T) {
	t.Run("budget on the tracker clock", func(t *testing.T) {
		w := newCheckinWorld(t)
		w.during = func(ctx context.Context) {
			_, hasDeadline := ctx.Deadline()
			assert.False(t, hasDeadline, "no synthetic deadline on a real-clock context")
			w.clk.Advance(5 * time.Second)
			assert.ErrorIs(t, ctx.Err(), context.Canceled)
		}
		assert.Equal(t, CheckinExpired, refusalCause(t, w.refresh(context.Background())))
		w.assertEnded(t, 0)
	})
	t.Run("earlier parent cancellation", func(t *testing.T) {
		w := newCheckinWorld(t)
		ctx, cancel := context.WithCancel(context.Background())
		w.during = func(evalCtx context.Context) {
			cancel()
			assert.Error(t, evalCtx.Err())
		}
		assert.Equal(t, CheckinExpired, refusalCause(t, w.refresh(ctx)))
		w.assertEnded(t, 0)
	})
}

// An evaluator that ignores cancellation neither delays expiry nor closes
// twice, and its late success renews nothing.
func TestCheckinStalledEvaluatorDoesNotBlockExpiry(t *testing.T) {
	w := newCheckinWorld(t)
	entered, release := make(chan struct{}), make(chan struct{})
	w.during = func(context.Context) {
		close(entered)
		<-release
	}
	done := make(chan error, 1)
	go func() { done <- w.refresh(context.Background()) }()
	<-entered
	w.clk.Advance(35 * time.Second)
	assert.Equal(t, int32(1), w.handle.closes.Load())
	close(release)
	assert.Equal(t, CheckinExpired, refusalCause(t, <-done))
	w.assertEnded(t, 1)
}

// Launch deletion closes the session while a check-in is evaluating and the
// deadline is due: no panic, no leak, at most one tracker close.
func TestCheckinDisconnectRacesRefreshAndExpiry(t *testing.T) {
	for range 200 {
		w := newCheckinWorld(t)
		w.clk.Advance(34 * time.Second)
		var wg sync.WaitGroup
		for _, f := range []func(){
			func() { _ = w.refresh(context.Background()) },
			func() { w.clk.Advance(time.Second) },
			func() { w.tr.Disarm(w.record) },
		} {
			wg.Add(1)
			go func() { defer wg.Done(); f() }()
		}
		wg.Wait()
		w.tr.Disarm(w.record)
		assert.LessOrEqual(t, w.handle.closes.Load(), int32(1))
		assert.Zero(t, w.tracked())
		assert.Zero(t, w.clk.Pending())
	}
}

type releaserFunc func(ctx context.Context) (bool, error)

func (f releaserFunc) Release(ctx context.Context, _, _ string) (bool, error) { return f(ctx) }

func TestReleaseGuestConnectionReportsUnresolvedOnce(t *testing.T) {
	var out bytes.Buffer
	prev := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&out, nil)))
	t.Cleanup(func() { slog.SetDefault(prev) })
	var calls int
	err := ReleaseGuestConnection(context.Background(), releaserFunc(func(context.Context) (bool, error) {
		calls++
		return false, errors.New("store down")
	}), "b", "s", "a", time.Minute)
	require.Error(t, err)
	assert.Equal(t, 1, calls, "no retry")
	assert.Equal(t, 1, strings.Count(out.String(), "level="))
	assert.Contains(t, out.String(), "unresolved")
}

func TestReleaseGuestConnectionIsDetachedAndBounded(t *testing.T) {
	cancelled, cancel := context.WithCancel(context.Background())
	cancel()
	require.NoError(t, ReleaseGuestConnection(cancelled, releaserFunc(func(ctx context.Context) (bool, error) {
		_, bounded := ctx.Deadline()
		assert.True(t, bounded)
		return true, ctx.Err()
	}), "b", "s", "a", time.Minute))
	err := ReleaseGuestConnection(context.Background(), releaserFunc(func(ctx context.Context) (bool, error) {
		<-ctx.Done()
		return false, ctx.Err()
	}), "b", "s", "a", time.Millisecond)
	require.ErrorIs(t, err, context.DeadlineExceeded, "a timeout is unresolved, never success")
}
