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

package hub

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/GoogleCloudPlatform/scion/pkg/conduit/clock"
	"github.com/GoogleCloudPlatform/scion/pkg/conduit/grant"
)

// Unit tests of the user-stream re-check tracker (conduit_stream_authz.go)
// with a stub check and a fake clock. This file builds without SQLite
// (go vet -tags no_sqlite), so it uses nothing from the SQLite-tagged
// test files.

// trackerWait bounds a real-time wait in these tests.
const trackerWait = 10 * time.Second

// authzRecorder collects re-check log lines and metric increments.
type authzRecorder struct {
	mu      sync.Mutex
	buf     bytes.Buffer
	metrics []string // trigger/outcome/kind
}

func (r *authzRecorder) Write(p []byte) (int, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.buf.Write(p)
}

func (r *authzRecorder) RecordConduitStreamAuthz(trigger, outcome, kind string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.metrics = append(r.metrics, trigger+"/"+outcome+"/"+kind)
}

// lines returns the decoded conduit_stream_authz log lines.
func (r *authzRecorder) lines(t *testing.T) []map[string]any {
	t.Helper()
	r.mu.Lock()
	defer r.mu.Unlock()
	var out []map[string]any
	for _, l := range strings.Split(strings.TrimSpace(r.buf.String()), "\n") {
		if l == "" {
			continue
		}
		var m map[string]any
		require.NoError(t, json.Unmarshal([]byte(l), &m), l)
		if m["msg"] == "conduit_stream_authz" {
			out = append(out, m)
		}
	}
	return out
}

func (r *authzRecorder) text() string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.buf.String()
}

func (r *authzRecorder) metricList() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]string(nil), r.metrics...)
}

func newAuthzRecorder() (*authzRecorder, *slog.Logger) {
	r := &authzRecorder{}
	return r, slog.New(slog.NewJSONHandler(r, &slog.HandlerOptions{Level: slog.LevelDebug}))
}

// closeRecorder records a stream's Close calls.
type closeRecorder struct {
	mu     sync.Mutex
	closes []string
}

func (c *closeRecorder) close(code uint32, reason string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.closes = append(c.closes, strconv.FormatUint(uint64(code), 10)+" "+reason)
}

func (c *closeRecorder) list() []string {
	c.mu.Lock()
	defer c.mu.Unlock()
	return append([]string(nil), c.closes...)
}

// stubCheck returns a settable verdict per user.
type stubCheck struct {
	mu       sync.Mutex
	verdicts map[string]conduitAuthzVerdict
	calls    int
	block    chan struct{} // when set, checks wait on it (or ctx)
}

func (s *stubCheck) set(user string, v conduitAuthzVerdict) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.verdicts[user] = v
}

func (s *stubCheck) check(ctx context.Context, st *conduitUserStream) (conduitAuthzVerdict, string) {
	s.mu.Lock()
	s.calls++
	v := s.verdicts[st.UserID]
	block := s.block
	s.mu.Unlock()
	if block != nil {
		select {
		case <-block:
		case <-ctx.Done():
		}
	}
	return v, "stub"
}

func (s *stubCheck) callCount() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.calls
}

type authzTrackerFixture struct {
	clk   *clock.Fake
	check *stubCheck
	rec   *authzRecorder
	a     *conduitStreamAuthz
}

func newAuthzTrackerFixture(t *testing.T, interval time.Duration) *authzTrackerFixture {
	t.Helper()
	rec, logger := newAuthzRecorder()
	f := &authzTrackerFixture{
		clk:   clock.NewFake(time.Date(2026, 10, 8, 1, 0, 0, 0, time.UTC)),
		check: &stubCheck{verdicts: map[string]conduitAuthzVerdict{}},
		rec:   rec,
	}
	f.a = newConduitStreamAuthz(conduitStreamAuthzConfig{
		Check:           f.check.check,
		Clock:           f.clk,
		RecheckInterval: interval,
		Metrics:         rec,
		Logger:          logger,
	})
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	f.a.Start(ctx)
	return f
}

func (f *authzTrackerFixture) track(user, agent, project, kind string, id uint32) *closeRecorder {
	c := &closeRecorder{}
	f.a.Track(&conduitUserStream{
		Kind: kind, Identity: NewAuthenticatedUser(user, user+"@x", user, "member", "api"),
		UserID: user, AgentID: agent, ProjectID: project, SessionID: "sess-1", StreamID: id,
		Close: c.close,
	})
	return c
}

// TestConduitStreamAuthz_SweepClosesRevokedStream: with no event at all,
// the periodic sweep re-checks every tracked stream within one
// authz_recheck_interval, closes a revoked one with 4401 authz_expired and
// records trigger=sweep; a still-permitted stream records passed and stays
// open.
func TestConduitStreamAuthz_SweepClosesRevokedStream(t *testing.T) {
	f := newAuthzTrackerFixture(t, 60*time.Second)
	revoked := f.track("u1", "agent-x", "p1", grant.StreamKindPTY, 1)
	kept := f.track("u2", "agent-x", "p1", grant.StreamKindPTY, 3)
	f.check.set("u1", conduitAuthzDenied)

	f.clk.Advance(59 * time.Second)
	assert.Zero(t, f.check.callCount(), "sweep ran before its interval")
	f.clk.Advance(time.Second)

	assert.Equal(t, []string{"4401 authz_expired"}, revoked.list())
	assert.Empty(t, kept.list())
	assert.Equal(t, 1, f.a.Len(), "the closed stream is no longer tracked")
	assert.ElementsMatch(t, []string{"sweep/closed/pty", "sweep/passed/pty"}, f.rec.metricList())

	// The sweep re-arms: the next interval checks the remaining stream.
	f.clk.Advance(60 * time.Second)
	assert.ElementsMatch(t, []string{"sweep/closed/pty", "sweep/passed/pty", "sweep/passed/pty"}, f.rec.metricList())
}

// TestConduitStreamAuthz_SweepDisabled: a negative interval (test hook)
// disables the sweep.
func TestConduitStreamAuthz_SweepDisabled(t *testing.T) {
	f := newAuthzTrackerFixture(t, -1)
	f.track("u1", "agent-x", "p1", grant.StreamKindPTY, 1)
	f.clk.Advance(time.Hour)
	assert.Zero(t, f.check.callCount())
}

// TestConduitStreamAuthz_TargetGoneCloses4404 (R6): a deleted agent closes
// the stream with 4404 target_not_found, never 4401.
func TestConduitStreamAuthz_TargetGoneCloses4404(t *testing.T) {
	f := newAuthzTrackerFixture(t, -1)
	c := f.track("u1", "agent-x", "p1", grant.StreamKindPTY, 1)
	f.check.set("u1", conduitAuthzTargetGone)
	f.a.Recheck(context.Background(), conduitAuthzTriggerNotify, conduitAuthzMatch{AgentID: "agent-x"})
	assert.Equal(t, []string{"4404 target_not_found"}, c.list())
	assert.Equal(t, []string{"notify/target_gone/pty"}, f.rec.metricList())
}

// TestConduitStreamAuthz_UnavailableNeverClosesOrRenews (O3): a check that
// cannot be evaluated records deferred_unavailable on every trigger and
// neither closes nor renews the stream; once evaluation recovers the next
// check decides normally.
func TestConduitStreamAuthz_UnavailableNeverClosesOrRenews(t *testing.T) {
	f := newAuthzTrackerFixture(t, 60*time.Second)
	c := f.track("u1", "agent-x", "p1", grant.StreamKindPTY, 1)
	f.check.set("u1", conduitAuthzUnavailable)

	for i := 0; i < 3; i++ {
		f.clk.Advance(60 * time.Second)
	}
	f.a.Recheck(context.Background(), conduitAuthzTriggerNotify, conduitAuthzMatch{})
	assert.Empty(t, c.list(), "an unavailable check closed the stream")
	assert.Equal(t, 1, f.a.Len())
	for _, m := range f.rec.metricList() {
		assert.True(t, strings.HasSuffix(m, "/deferred_unavailable/pty"), m)
	}
	for _, l := range f.rec.lines(t) {
		assert.Equal(t, "deferred_unavailable", l["outcome"], "an unavailable check renewed or closed the stream")
		assert.Equal(t, "WARN", l["level"])
	}

	// Recovery: the next check decides on the real state.
	f.check.set("u1", conduitAuthzDenied)
	f.clk.Advance(60 * time.Second)
	assert.Equal(t, []string{"4401 authz_expired"}, c.list())
}

// TestConduitStreamAuthz_LateVerdictIsUnavailable: a check that outlives
// its timeout is unavailable even if it then returns a verdict.
func TestConduitStreamAuthz_LateVerdictIsUnavailable(t *testing.T) {
	rec, logger := newAuthzRecorder()
	check := &stubCheck{verdicts: map[string]conduitAuthzVerdict{"u1": conduitAuthzDenied}, block: make(chan struct{})}
	a := newConduitStreamAuthz(conduitStreamAuthzConfig{
		Check: check.check, Clock: clock.NewFake(time.Now()), RecheckInterval: -1,
		CheckTimeout: time.Millisecond, Metrics: rec, Logger: logger,
	})
	c := &closeRecorder{}
	a.Track(&conduitUserStream{Kind: grant.StreamKindTCP, UserID: "u1", Close: c.close})
	a.Recheck(context.Background(), conduitAuthzTriggerNotify, conduitAuthzMatch{})
	assert.Empty(t, c.list())
	assert.Equal(t, []string{"notify/deferred_unavailable/tcp"}, rec.metricList())
}

// TestConduitStreamAuthz_NotifyPrecision (R3, R4 at the tracker): a
// revocation event re-checks only the streams it selects; other users'
// streams and streams to other agents see no check at all.
func TestConduitStreamAuthz_NotifyPrecision(t *testing.T) {
	f := newAuthzTrackerFixture(t, -1)
	u1 := f.track("u1", "agent-x", "p1", grant.StreamKindPTY, 1)
	u2 := f.track("u2", "agent-x", "p1", grant.StreamKindPTY, 3)
	other := f.track("u1", "agent-y", "p2", grant.StreamKindTCP, 5)
	f.check.set("u1", conduitAuthzDenied)

	f.a.Recheck(context.Background(), conduitAuthzTriggerNotify, conduitAuthzMatch{UserID: "u1", ProjectID: "p1"})
	assert.Equal(t, []string{"4401 authz_expired"}, u1.list())
	assert.Empty(t, u2.list())
	assert.Empty(t, other.list())
	assert.Equal(t, 1, f.check.callCount(), "streams outside the match were checked")
	assert.Equal(t, []string{"notify/closed/pty"}, f.rec.metricList())
}

// TestConduitStreamAuthz_LogLine: each re-check emits one structured log
// line with the 16b evidence fields and a matching metric increment; the
// trigger is recorded server-side.
func TestConduitStreamAuthz_LogLine(t *testing.T) {
	f := newAuthzTrackerFixture(t, -1)
	f.track("u1", "agent-x", "p1", grant.StreamKindTCP, 7)
	f.check.set("u1", conduitAuthzDenied)
	f.a.Recheck(context.Background(), conduitAuthzTriggerResync, conduitAuthzMatch{})

	lines := f.rec.lines(t)
	require.Len(t, lines, 1)
	l := lines[0]
	assert.Equal(t, "resync", l["trigger"])
	assert.Equal(t, "closed", l["outcome"])
	assert.Equal(t, "tcp", l["kind"])
	assert.EqualValues(t, 7, l["stream_id"])
	assert.Equal(t, "sess-1", l["session_id"])
	assert.Equal(t, "agent-x", l["agent_id"])
	assert.Equal(t, "p1", l["project_id"])
	assert.Equal(t, "user", l["principal_kind"])
	for _, k := range []string{"check_start", "check_end"} {
		assert.Contains(t, l, k)
	}
	assert.Equal(t, []string{"resync/closed/tcp"}, f.rec.metricList())
}

// TestConduitStreamAuthz_ClosedOnce: concurrent triggers close a stream
// once; a stream already closed is not checked again.
func TestConduitStreamAuthz_ClosedOnce(t *testing.T) {
	f := newAuthzTrackerFixture(t, -1)
	c := f.track("u1", "agent-x", "p1", grant.StreamKindPTY, 1)
	f.check.set("u1", conduitAuthzDenied)
	var wg sync.WaitGroup
	for _, trig := range []string{conduitAuthzTriggerNotify, conduitAuthzTriggerSweep, conduitAuthzTriggerResync} {
		wg.Add(1)
		go func() {
			defer wg.Done()
			f.a.Recheck(context.Background(), trig, conduitAuthzMatch{})
		}()
	}
	wg.Wait()
	assert.Equal(t, []string{"4401 authz_expired"}, c.list())
}

// TestConduitAuthzMatchForEvent maps trigger events to the streams they
// select.
func TestConduitAuthzMatchForEvent(t *testing.T) {
	data, err := json.Marshal(conduitAuthzMatch{UserID: "u1"})
	require.NoError(t, err)
	for _, tc := range []struct {
		evt  Event
		want conduitAuthzMatch
		ok   bool
	}{
		{Event{Subject: conduitAuthzChangedSubject, Data: data}, conduitAuthzMatch{UserID: "u1"}, true},
		{Event{Subject: conduitAuthzChangedSubject, Data: []byte("{")}, conduitAuthzMatch{}, true},
		{Event{Subject: "agent.a1.deleted"}, conduitAuthzMatch{AgentID: "a1"}, true},
		{Event{Subject: "agent.a1.ports"}, conduitAuthzMatch{AgentID: "a1"}, true},
		{Event{Subject: "project.p1.deleted"}, conduitAuthzMatch{ProjectID: "p1"}, true},
		{Event{Subject: "agent.a1.status"}, conduitAuthzMatch{}, false},
		{Event{Subject: "project.p1.agent.deleted"}, conduitAuthzMatch{}, false},
	} {
		got, ok := conduitAuthzMatchForEvent(tc.evt)
		assert.Equal(t, tc.ok, ok, tc.evt.Subject)
		assert.Equal(t, tc.want, got, tc.evt.Subject)
	}
}

// TestConduitStreamAuthz_SweepFixedPeriod: the next sweep tick is armed
// before a sweep runs, so a slow sweep does not push later ticks back; a
// tick that finds the previous sweep still running is skipped and logged.
func TestConduitStreamAuthz_SweepFixedPeriod(t *testing.T) {
	// No stream deadline: the only pending timer is the sweep's.
	f := newDeadlineFixture(t, 60*time.Second, -1)
	f.track("u1", "agent-x", "p1", grant.StreamKindPTY, 1)
	entered := make(chan struct{}, 4)
	release := make(chan struct{})
	f.check.mu.Lock()
	f.check.block = release
	f.check.mu.Unlock()
	f.a.cfg.Check = func(ctx context.Context, st *conduitUserStream) (conduitAuthzVerdict, string) {
		entered <- struct{}{}
		return f.check.check(ctx, st)
	}

	first := make(chan struct{})
	go func() {
		defer close(first)
		f.clk.Advance(60 * time.Second) // runs the first, slow sweep
	}()
	<-entered
	require.True(t, f.clk.WaitFor(trackerWait, func(pending int) bool { return pending == 1 }),
		"the next tick was not armed before the sweep ran")

	f.clk.Advance(60 * time.Second) // the next tick, while the first sweep runs
	assert.Contains(t, f.rec.text(), "conduit_stream_authz_sweep_skipped")
	close(release)
	<-first
	assert.Equal(t, 1, f.check.callCount(), "the skipped tick re-checked the stream")
	assert.Contains(t, f.rec.text(), `"msg":"conduit_stream_authz_sweep"`)
}

// TestConduitNotifyQueue_Coalesces: notify matches recorded while a
// re-check runs are deduplicated, a match-all absorbs the rest, and too
// many distinct matches collapse into one re-check of every stream.
func TestConduitNotifyQueue_Coalesces(t *testing.T) {
	q := newConduitNotifyQueue()
	q.add(conduitAuthzMatch{UserID: "u1"})
	q.add(conduitAuthzMatch{UserID: "u1"})
	q.add(conduitAuthzMatch{AgentID: "a1"})
	all, ms := q.take()
	assert.False(t, all)
	assert.ElementsMatch(t, []conduitAuthzMatch{{UserID: "u1"}, {AgentID: "a1"}}, ms)

	q.add(conduitAuthzMatch{UserID: "u1"})
	q.add(conduitAuthzMatch{})
	q.add(conduitAuthzMatch{UserID: "u2"})
	all, ms = q.take()
	assert.True(t, all)
	assert.Empty(t, ms)

	for i := 0; i <= conduitNotifyMaxPending; i++ {
		q.add(conduitAuthzMatch{UserID: strconv.Itoa(i)})
	}
	all, ms = q.take()
	assert.True(t, all, "the pending set was not bounded")
	assert.Empty(t, ms)

	all, ms = q.take()
	assert.False(t, all)
	assert.Empty(t, ms)
}

// Authorization deadline (conduit.stream_authz_max) of tracked streams.

// renewRecorder records the renewal notices sent for a stream.
type renewRecorder struct {
	mu     sync.Mutex
	n      int
	err    error
	grants [][]byte
}

func (r *renewRecorder) renew(g []byte) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.n++
	r.grants = append(r.grants, append([]byte(nil), g...))
	return r.err
}

func (r *renewRecorder) count() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.n
}

// newDeadlineFixture is a tracker with the sweep at sweep (negative:
// off) and user streams bounded by authzMax.
func newDeadlineFixture(t *testing.T, sweep, authzMax time.Duration) *authzTrackerFixture {
	t.Helper()
	rec, logger := newAuthzRecorder()
	f := &authzTrackerFixture{
		clk:   clock.NewFake(time.Date(2026, 10, 8, 1, 0, 0, 0, time.UTC)),
		check: &stubCheck{verdicts: map[string]conduitAuthzVerdict{}},
		rec:   rec,
	}
	f.a = newConduitStreamAuthz(conduitStreamAuthzConfig{
		Check:              f.check.check,
		Clock:              f.clk,
		RecheckInterval:    sweep,
		UserStreamAuthzMax: authzMax,
		Metrics:            rec,
		Logger:             logger,
	})
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	f.a.Start(ctx)
	return f
}

// trackRenewable tracks a PTY stream of user that records its closes and
// renewal notices.
func (f *authzTrackerFixture) trackRenewable(user string, id uint32) (*conduitUserStream, *closeRecorder, *renewRecorder) {
	c, r := &closeRecorder{}, &renewRecorder{}
	st := &conduitUserStream{
		Kind: grant.StreamKindPTY, Identity: NewAuthenticatedUser(user, user+"@x", user, "member", "api"),
		UserID: user, AgentID: "agent-x", ProjectID: "p1", SessionID: "sess-1", StreamID: id,
		Admitted: f.clk.Now(), Close: c.close, Renew: r.renew,
	}
	f.a.Track(st)
	return st, c, r
}

// TestConduitStreamAuthz_DeadlineDefaults: without configuration a user
// stream's deadline is its admission time plus 8h.
func TestConduitStreamAuthz_DeadlineDefaults(t *testing.T) {
	f := newAuthzTrackerFixture(t, -1)
	st, _, _ := f.trackRenewable("u1", 1)
	assert.Equal(t, st.Admitted.Add(8*time.Hour), st.Deadline())
}

// TestConduitStreamAuthz_IntervalRecheckAtDeadline (expiry): a stream is
// re-checked with trigger interval exactly when it reaches its deadline,
// not before.
func TestConduitStreamAuthz_IntervalRecheckAtDeadline(t *testing.T) {
	f := newDeadlineFixture(t, -1, time.Hour)
	st, c, _ := f.trackRenewable("u1", 1)
	assert.Equal(t, st.Admitted.Add(time.Hour), st.Deadline())

	f.clk.Advance(time.Hour - time.Second)
	assert.Zero(t, f.check.callCount(), "re-checked before the deadline")
	f.clk.Advance(time.Second)
	assert.Equal(t, 1, f.check.callCount())
	assert.Equal(t, []string{"interval/renewed/pty"}, f.rec.metricList())
	lines := f.rec.lines(t)
	require.Len(t, lines, 1)
	assert.Equal(t, "interval", lines[0]["trigger"])
	assert.Empty(t, c.list())
}

// TestConduitStreamAuthz_ZeroAdmittedRecorded: a stream tracked without
// an admission time gets the clock's current time as its Admitted, and its
// deadline is that time plus the interval.
func TestConduitStreamAuthz_ZeroAdmittedRecorded(t *testing.T) {
	f := newDeadlineFixture(t, -1, time.Hour)
	f.clk.Advance(5 * time.Minute)
	now := f.clk.Now()
	st := &conduitUserStream{
		Kind: grant.StreamKindPTY, Identity: NewAuthenticatedUser("u1", "u1@x", "u1", "member", "api"),
		UserID: "u1", AgentID: "agent-x", ProjectID: "p1", SessionID: "sess-1", StreamID: 1,
		Close: (&closeRecorder{}).close, Renew: (&renewRecorder{}).renew,
	}
	untrack := f.a.Track(st)
	t.Cleanup(untrack)
	assert.Equal(t, now, st.Admitted)
	assert.Equal(t, now.Add(time.Hour), st.Deadline())
}

// TestConduitStreamAuthz_RevocationBeforeDeadlineCloses (revocation): a
// revocation before the deadline still closes the stream on the 2.7 path
// (trigger notify), and the closed stream's deadline never fires.
func TestConduitStreamAuthz_RevocationBeforeDeadlineCloses(t *testing.T) {
	f := newDeadlineFixture(t, -1, time.Hour)
	_, c, r := f.trackRenewable("u1", 1)
	f.clk.Advance(30 * time.Minute)
	f.check.set("u1", conduitAuthzDenied)
	f.a.Recheck(context.Background(), conduitAuthzTriggerNotify, conduitAuthzMatch{UserID: "u1"})
	assert.Equal(t, []string{"4401 authz_expired"}, c.list())
	assert.Equal(t, []string{"notify/closed/pty"}, f.rec.metricList())

	f.clk.Advance(2 * time.Hour)
	assert.Equal(t, 1, f.check.callCount(), "the closed stream's deadline fired")
	assert.Equal(t, []string{"4401 authz_expired"}, c.list())
	assert.Zero(t, r.count())
}

// TestConduitStreamAuthz_IntervalRenews (C16b renew): permission still
// holds at the deadline, so the stream is sent one AuthRefresh{stream_id}
// renewal notice, its deadline moves forward by exactly one interval, and
// it stays open. The next deadline renews again.
func TestConduitStreamAuthz_IntervalRenews(t *testing.T) {
	f := newDeadlineFixture(t, -1, time.Hour)
	st, c, r := f.trackRenewable("u1", 7)
	d0 := st.Deadline()

	f.clk.Advance(time.Hour)
	assert.Equal(t, 1, r.count(), "renewal notice")
	assert.Equal(t, d0.Add(time.Hour), st.Deadline(), "the deadline moved by exactly one interval")
	assert.Empty(t, c.list())
	assert.Equal(t, 1, f.a.Len())
	lines := f.rec.lines(t)
	require.Len(t, lines, 1)
	assert.Equal(t, "renewed", lines[0]["outcome"])
	assert.Equal(t, "local", lines[0]["notice"])
	assert.EqualValues(t, 7, lines[0]["stream_id"])
	assert.Equal(t, "INFO", lines[0]["level"])

	f.clk.Advance(time.Hour)
	assert.Equal(t, 2, r.count())
	assert.Equal(t, d0.Add(2*time.Hour), st.Deadline())
	assert.Equal(t, []string{"interval/renewed/pty", "interval/renewed/pty"}, f.rec.metricList())
}

// TestConduitStreamAuthz_RenewWithoutNotice: a stream whose target session
// is held by another node has no notice sender. It is renewed all the
// same (the deadline is enforced here), recorded as notice=not_delivered
// at INFO, never WARN; a failing sender is logged in the detail and does
// not stop the renewal either.
func TestConduitStreamAuthz_RenewWithoutNotice(t *testing.T) {
	f := newDeadlineFixture(t, -1, time.Hour)
	st := &conduitUserStream{
		Kind: grant.StreamKindTCP, Identity: NewAuthenticatedUser("u1", "u1@x", "u1", "member", "api"),
		UserID: "u1", AgentID: "agent-x", ProjectID: "p1", StreamID: 3, Admitted: f.clk.Now(),
		Close: (&closeRecorder{}).close,
	}
	f.a.Track(st)
	failing, _, rf := f.trackRenewable("u2", 5)
	rf.err = errors.New("session closed")
	d0 := st.Deadline()

	f.clk.Advance(time.Hour)
	assert.Equal(t, d0.Add(time.Hour), st.Deadline())
	assert.Equal(t, d0.Add(time.Hour), failing.Deadline())
	byStream := map[float64]map[string]any{}
	for _, l := range f.rec.lines(t) {
		byStream[l["stream_id"].(float64)] = l
	}
	require.Len(t, byStream, 2)
	assert.Equal(t, "not_delivered", byStream[3]["notice"])
	assert.Equal(t, "INFO", byStream[3]["level"])
	assert.Equal(t, "renewed", byStream[5]["outcome"])
	assert.Contains(t, byStream[5]["detail"], "session closed")
}

// TestConduitStreamAuthz_IntervalClosesWhenRevoked (C16b close):
// permission no longer holds at the deadline, so the stream is closed
// once with 4401 authz_expired, untracked, and never renewed.
func TestConduitStreamAuthz_IntervalClosesWhenRevoked(t *testing.T) {
	f := newDeadlineFixture(t, -1, time.Hour)
	_, c, r := f.trackRenewable("u1", 1)
	f.check.set("u1", conduitAuthzDenied)
	f.clk.Advance(time.Hour)
	assert.Equal(t, []string{"4401 authz_expired"}, c.list())
	assert.Equal(t, []string{"interval/closed/pty"}, f.rec.metricList())
	assert.Zero(t, r.count())
	assert.Zero(t, f.a.Len())
	f.clk.Advance(3 * time.Hour)
	assert.Equal(t, []string{"4401 authz_expired"}, c.list(), "closed more than once")
}

// TestConduitStreamAuthz_IntervalTargetGoneCloses4404: an agent deleted by
// the deadline closes the stream with 4404 target_not_found, as in 2.7.
func TestConduitStreamAuthz_IntervalTargetGoneCloses4404(t *testing.T) {
	f := newDeadlineFixture(t, -1, time.Hour)
	_, c, _ := f.trackRenewable("u1", 1)
	f.check.set("u1", conduitAuthzTargetGone)
	f.clk.Advance(time.Hour)
	assert.Equal(t, []string{"4404 target_not_found"}, c.list())
	assert.Equal(t, []string{"interval/target_gone/pty"}, f.rec.metricList())
}

// TestConduitStreamAuthz_UnavailableNeverExtends: while checks cannot be
// evaluated, repeated sweep and notify checks record deferred_unavailable
// and leave the deadline exactly where it was, with no renewal notice. The
// stream is not closed early; at the deadline, with the check still
// unavailable, it is closed with 4401 authz_expired.
func TestConduitStreamAuthz_UnavailableNeverExtends(t *testing.T) {
	f := newDeadlineFixture(t, time.Minute, time.Hour)
	st, c, r := f.trackRenewable("u1", 1)
	d0 := st.Deadline()
	f.check.set("u1", conduitAuthzUnavailable)

	for i := 0; i < 59; i++ {
		f.clk.Advance(time.Minute) // a sweep each minute
		f.a.Recheck(context.Background(), conduitAuthzTriggerNotify, conduitAuthzMatch{UserID: "u1"})
		require.Equal(t, d0, st.Deadline(), "an unavailable check moved the deadline (minute %d)", i+1)
	}
	assert.Empty(t, c.list(), "closed before the deadline")
	assert.Zero(t, r.count(), "an unavailable check sent a renewal notice")
	for _, m := range f.rec.metricList() {
		assert.Contains(t, []string{"sweep/deferred_unavailable/pty", "notify/deferred_unavailable/pty"}, m)
	}
	assert.Len(t, f.rec.metricList(), 2*59)

	f.clk.Advance(time.Minute - time.Second)
	assert.Empty(t, c.list(), "closed before the deadline")
	f.clk.Advance(time.Second)
	assert.Equal(t, []string{"4401 authz_expired"}, c.list())
	assert.Contains(t, f.rec.metricList(), "interval/expired_unavailable/pty")
	assert.Zero(t, r.count())
	assert.Zero(t, f.a.Len())
	for _, l := range f.rec.lines(t) {
		if l["outcome"] == "expired_unavailable" {
			assert.Equal(t, "WARN", l["level"])
		}
	}
}

// TestConduitStreamAuthz_NonIntervalPassDoesNotRenew: notify, resync and
// sweep checks that pass never move the deadline or send a notice; only
// the interval check renews.
func TestConduitStreamAuthz_NonIntervalPassDoesNotRenew(t *testing.T) {
	f := newDeadlineFixture(t, time.Minute, time.Hour)
	st, _, r := f.trackRenewable("u1", 1)
	d0 := st.Deadline()
	f.clk.Advance(30 * time.Minute) // 30 sweeps
	f.a.Recheck(context.Background(), conduitAuthzTriggerNotify, conduitAuthzMatch{})
	f.a.Recheck(context.Background(), conduitAuthzTriggerResync, conduitAuthzMatch{})
	assert.Equal(t, d0, st.Deadline())
	assert.Zero(t, r.count())
	for _, m := range f.rec.metricList() {
		assert.True(t, strings.HasSuffix(m, "/passed/pty"), m)
	}
}

// TestConduitStreamAuthz_UntrackStopsDeadline: a stream that ended is
// never re-checked at its deadline.
func TestConduitStreamAuthz_UntrackStopsDeadline(t *testing.T) {
	f := newDeadlineFixture(t, -1, time.Hour)
	c, r := &closeRecorder{}, &renewRecorder{}
	untrack := f.a.Track(&conduitUserStream{Kind: grant.StreamKindPTY, UserID: "u1", Close: c.close, Renew: r.renew})
	untrack()
	f.clk.Advance(2 * time.Hour)
	assert.Zero(t, f.check.callCount())
	assert.Zero(t, r.count())
}

// TestConduitStreamAuthz_ForbiddenCloses4403: an active principal that
// loses permission (conduitAuthzForbidden) closes with 4403 forbidden on
// every trigger (notify, resync, sweep, interval), while an inactive
// principal (conduitAuthzDenied) and an unrenewed deadline expiry
// (interval + conduitAuthzUnavailable) close with 4401 authz_expired.
func TestConduitStreamAuthz_ForbiddenCloses4403(t *testing.T) {
	for _, trigger := range []string{
		conduitAuthzTriggerNotify,
		conduitAuthzTriggerResync,
		conduitAuthzTriggerSweep,
		conduitAuthzTriggerInterval,
	} {
		t.Run("forbidden/"+trigger, func(t *testing.T) {
			f := newDeadlineFixture(t, -1, time.Hour)
			st, c, r := f.trackRenewable("u1", 1)
			f.check.set("u1", conduitAuthzForbidden)
			if trigger == conduitAuthzTriggerInterval {
				f.clk.Advance(time.Hour)
			} else {
				f.a.Recheck(context.Background(), trigger, conduitAuthzMatch{UserID: "u1"})
			}
			assert.Equal(t, []string{"4403 forbidden"}, c.list())
			assert.Equal(t, []string{trigger + "/closed/pty"}, f.rec.metricList())
			assert.Zero(t, r.count())
			assert.Zero(t, f.a.Len())
			assert.True(t, st.closed)
		})
	}

	t.Run("denied_inactive_closes_4401", func(t *testing.T) {
		f := newDeadlineFixture(t, -1, time.Hour)
		_, c, _ := f.trackRenewable("u1", 1)
		f.check.set("u1", conduitAuthzDenied)
		f.a.Recheck(context.Background(), conduitAuthzTriggerNotify, conduitAuthzMatch{UserID: "u1"})
		assert.Equal(t, []string{"4401 authz_expired"}, c.list())
		assert.Equal(t, []string{"notify/closed/pty"}, f.rec.metricList())
	})

	t.Run("interval_unavailable_expires_4401", func(t *testing.T) {
		f := newDeadlineFixture(t, -1, time.Hour)
		_, c, _ := f.trackRenewable("u1", 1)
		f.check.set("u1", conduitAuthzUnavailable)
		f.clk.Advance(time.Hour)
		assert.Equal(t, []string{"4401 authz_expired"}, c.list())
		assert.Equal(t, []string{"interval/expired_unavailable/pty"}, f.rec.metricList())
	})
}

// TestConduitStreamAuthz_DeadlineDisabled: a negative interval (test hook)
// gives streams no deadline.
func TestConduitStreamAuthz_DeadlineDisabled(t *testing.T) {
	f := newDeadlineFixture(t, -1, -1)
	st, _, _ := f.trackRenewable("u1", 1)
	assert.True(t, st.Deadline().IsZero())
	f.clk.Advance(48 * time.Hour)
	assert.Zero(t, f.check.callCount())
}

// TestConduitStreamAuthz_IntervalCheckBeforeDeadlineIsNoop: an interval
// check that runs before the stream's deadline (a stale or replaced
// timer) evaluates nothing, sends no notice, records no metric and leaves
// the deadline where it was.
func TestConduitStreamAuthz_IntervalCheckBeforeDeadlineIsNoop(t *testing.T) {
	for name, v := range map[string]conduitAuthzVerdict{
		"allowed": conduitAuthzAllowed, "denied": conduitAuthzDenied, "forbidden": conduitAuthzForbidden, "unavailable": conduitAuthzUnavailable,
	} {
		t.Run(name, func(t *testing.T) {
			f := newDeadlineFixture(t, -1, time.Hour)
			st, c, r := f.trackRenewable("u1", 1)
			f.check.set("u1", v)
			d0 := st.Deadline()
			f.clk.Advance(30 * time.Minute)
			f.a.check(context.Background(), conduitAuthzTriggerInterval, st)
			assert.Zero(t, f.check.callCount(), "the check was evaluated before the deadline")
			assert.Zero(t, r.count())
			assert.Empty(t, c.list())
			assert.Empty(t, f.rec.metricList())
			assert.Equal(t, d0, st.Deadline())
		})
	}
}

// TestConduitStreamAuthz_IntervalCheckTwiceRenewsOnce: a second interval
// check at the same reached deadline (a duplicate timer firing) finds the
// deadline already moved and renews nothing: one renewal, deadline
// d0+interval.
func TestConduitStreamAuthz_IntervalCheckTwiceRenewsOnce(t *testing.T) {
	f := newDeadlineFixture(t, -1, time.Hour)
	st, _, r := f.trackRenewable("u1", 1)
	d0 := st.Deadline()
	f.clk.Advance(time.Hour) // the deadline timer runs the first check
	f.a.check(context.Background(), conduitAuthzTriggerInterval, st)
	assert.Equal(t, 1, f.check.callCount())
	assert.Equal(t, 1, r.count())
	assert.Equal(t, d0.Add(time.Hour), st.Deadline())
	assert.Equal(t, []string{"interval/renewed/pty"}, f.rec.metricList())
}

// TestConduitStreamAuthz_IntervalRenewsEachInterval: across three
// intervals in one clock step the stream is renewed exactly three times,
// each by one interval.
func TestConduitStreamAuthz_IntervalRenewsEachInterval(t *testing.T) {
	f := newDeadlineFixture(t, -1, time.Hour)
	st, c, r := f.trackRenewable("u1", 1)
	d0 := st.Deadline()
	f.clk.Advance(3 * time.Hour)
	assert.Equal(t, 3, r.count())
	assert.Equal(t, d0.Add(3*time.Hour), st.Deadline())
	assert.Empty(t, c.list())
}

// TestConduitStreamAuthz_RenewRefusals: renew itself refuses a deadline
// that has not been reached, and a stream with no deadline or one that
// was untracked, so nothing but a reached deadline is ever extended.
func TestConduitStreamAuthz_RenewRefusals(t *testing.T) {
	f := newDeadlineFixture(t, -1, time.Hour)
	st, _, _ := f.trackRenewable("u1", 1)
	d0 := st.Deadline()

	ok, detail := f.a.renew(st, "")
	assert.False(t, ok)
	assert.Equal(t, "deadline not reached", detail)
	assert.Equal(t, d0, st.Deadline())

	st.stopDeadline()
	f.clk.Advance(2 * time.Hour)
	ok, detail = f.a.renew(st, "x")
	assert.False(t, ok)
	assert.Equal(t, "x; no deadline to renew", detail)
	assert.Equal(t, d0, st.Deadline())

	none := &conduitUserStream{}
	ok, _ = f.a.renew(none, "")
	assert.False(t, ok)
	assert.True(t, none.Deadline().IsZero())
}

// TestConduitStreamAuthz_RunContextEndedExpiresAtDeadline: after the
// tracker's run context ends (Stop), a check that honours its context is
// unavailable. The stream is not closed early and never renewed; at its
// deadline it is closed with 4401 authz_expired, logged at WARN.
func TestConduitStreamAuthz_RunContextEndedExpiresAtDeadline(t *testing.T) {
	rec, logger := newAuthzRecorder()
	clk := clock.NewFake(time.Date(2026, 10, 8, 1, 0, 0, 0, time.UTC))
	var calls int
	var mu sync.Mutex
	a := newConduitStreamAuthz(conduitStreamAuthzConfig{
		Check: func(ctx context.Context, st *conduitUserStream) (conduitAuthzVerdict, string) {
			mu.Lock()
			calls++
			mu.Unlock()
			if ctx.Err() != nil {
				return conduitAuthzUnavailable, "context ended"
			}
			return conduitAuthzAllowed, ""
		},
		Clock: clk, RecheckInterval: -1, UserStreamAuthzMax: time.Hour, Metrics: rec, Logger: logger,
	})
	ctx, cancel := context.WithCancel(context.Background())
	a.Start(ctx)
	c, r := &closeRecorder{}, &renewRecorder{}
	a.Track(&conduitUserStream{
		Kind: grant.StreamKindPTY, Identity: NewAuthenticatedUser("u1", "u1@x", "u1", "member", "api"),
		UserID: "u1", Admitted: clk.Now(), Close: c.close, Renew: r.renew,
	})
	cancel()

	clk.Advance(time.Hour - time.Second)
	assert.Empty(t, c.list(), "closed before the deadline")
	clk.Advance(time.Second)
	assert.Equal(t, []string{"4401 authz_expired"}, c.list())
	assert.Zero(t, r.count(), "renewed after the run context ended")
	assert.Equal(t, []string{"interval/expired_unavailable/pty"}, rec.metricList())
	lines := rec.lines(t)
	require.Len(t, lines, 1)
	assert.Equal(t, "WARN", lines[0]["level"])
	mu.Lock()
	assert.Equal(t, 1, calls)
	mu.Unlock()
}

// TestConduitStreamAuthz_NoticeSentOutsideStreamLock: the renewal notice
// is sent after the stream's check lock is released, so a slow notice
// does not hold up another check of the same stream.
func TestConduitStreamAuthz_NoticeSentOutsideStreamLock(t *testing.T) {
	f := newDeadlineFixture(t, -1, time.Hour)
	st, _, _ := f.trackRenewable("u1", 1)
	entered, release := make(chan struct{}), make(chan struct{})
	st.Renew = func([]byte) error {
		close(entered)
		<-release
		return nil
	}
	advanced := make(chan struct{})
	go func() {
		defer close(advanced)
		f.clk.Advance(time.Hour) // renews, then blocks in the notice
	}()
	<-entered
	checked := make(chan struct{})
	go func() {
		defer close(checked)
		f.a.Recheck(context.Background(), conduitAuthzTriggerNotify, conduitAuthzMatch{})
	}()
	select {
	case <-checked:
	case <-time.After(trackerWait):
		t.Fatal("a check of the stream waited on the renewal notice")
	}
	close(release)
	<-advanced
	assert.Equal(t, 2, f.check.callCount())
}

// TestConduitStreamAuthz_EarlyIntervalCheckRearms: an interval check that
// fires before the deadline of a still-tracked stream whose timer is gone
// re-arms it, idempotently: after repeated early checks exactly one timer
// is pending, and the deadline still fires once, renewing by one interval.
func TestConduitStreamAuthz_EarlyIntervalCheckRearms(t *testing.T) {
	f := newDeadlineFixture(t, -1, time.Hour)
	st, _, r := f.trackRenewable("u1", 1)
	d0 := st.Deadline()
	st.dmu.Lock()
	st.timer.Stop()
	st.dmu.Unlock()
	require.True(t, f.clk.WaitFor(trackerWait, func(pending int) bool { return pending == 0 }))

	f.clk.Advance(30 * time.Minute)
	f.a.check(context.Background(), conduitAuthzTriggerInterval, st)
	f.a.check(context.Background(), conduitAuthzTriggerInterval, st)
	assert.Zero(t, f.check.callCount(), "an early interval check was evaluated")
	assert.Equal(t, d0, st.Deadline())
	require.True(t, f.clk.WaitFor(trackerWait, func(pending int) bool { return pending == 1 }),
		"the early check did not re-arm exactly one timer")

	f.clk.Advance(30 * time.Minute)
	assert.Equal(t, 1, r.count(), "the deadline did not fire once")
	assert.Equal(t, d0.Add(time.Hour), st.Deadline())
}
