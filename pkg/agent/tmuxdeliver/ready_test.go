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

package tmuxdeliver_test

import (
	"context"
	"errors"
	"fmt"
	"io"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/agent/state"
	"github.com/GoogleCloudPlatform/scion/pkg/agent/tmuxdeliver"
)

const nonce = "0123456789abcdef0123456789abcdef"

func probeOut(session, now, initrun, initspec, ready, readymtime string) string {
	return fmt.Sprintf("session=%s\nnow=%s\ninitrun=%s\ninitspec=%s\nready=%s\nreadymtime=%s\n",
		session, now, initrun, initspec, ready, readymtime)
}

func TestProbeArgv_IsConstantShell(t *testing.T) {
	a, b := tmuxdeliver.ProbeArgv(), tmuxdeliver.ProbeArgv()
	if !reflect.DeepEqual(a, b) || len(a) != 3 || a[0] != "sh" || a[1] != "-c" {
		t.Fatalf("ProbeArgv = %q", a)
	}
}

func TestParseProbe(t *testing.T) {
	hookRun := "nonce=" + nonce + " mode=" + state.ReadyModeHook
	settleRun := "nonce=" + nonce + " mode=" + state.ReadyModeSettle
	cases := []struct {
		name       string
		out        string
		ready      bool
		mode       string
		reason     string
		fresh      bool
		deadline   time.Duration
		wantSettle time.Duration
	}{
		{name: "no session", out: probeOut("", "1000", hookRun, "", "", ""), mode: state.ReadyModeHook, reason: "tmux session not found", wantSettle: time.Second},
		{name: "hook ready, old marker", out: probeOut("900", "1000", hookRun, "", "nonce="+nonce, "990"), ready: true, mode: state.ReadyModeHook, wantSettle: time.Second},
		{name: "hook ready, fresh marker", out: probeOut("900", "1000", hookRun, "", "nonce="+nonce, "1000"), ready: true, mode: state.ReadyModeHook, fresh: true, wantSettle: time.Second},
		{name: "hook marker missing", out: probeOut("900", "1000", hookRun, "", "", ""), mode: state.ReadyModeHook, reason: "ready marker missing", wantSettle: time.Second},
		{name: "hook marker from another run", out: probeOut("900", "1000", hookRun, "", "nonce=ffffffffffffffffffffffffffffffff", "990"), mode: state.ReadyModeHook, reason: "ready marker from another run", wantSettle: time.Second},
		{name: "settle mode old session", out: probeOut("900", "1000", settleRun, "", "", ""), ready: true, mode: state.ReadyModeSettle, wantSettle: time.Second},
		{name: "settle mode young session", out: probeOut("995", "1000", settleRun, "", "", ""), mode: state.ReadyModeSettle, reason: "session younger than 8s", wantSettle: time.Second},
		{name: "no init-run file, old session", out: probeOut("900", "1000", "", "", "", ""), ready: true, mode: tmuxdeliver.ModeNoInitRun, wantSettle: time.Second},
		{name: "hook line 2 sets settle and deadline", out: probeOut("900", "1000", hookRun, "strategy=hook settle_ms=2000 deadline_ms=30000", "nonce="+nonce, "990"), ready: true, mode: state.ReadyModeHook, deadline: 30 * time.Second, wantSettle: 2 * time.Second},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			p := tmuxdeliver.ParseProbe(tc.out, 8*time.Second, time.Second)
			if p.Ready != tc.ready || p.Mode != tc.mode || p.Reason != tc.reason || p.MarkerFresh != tc.fresh || p.Deadline != tc.deadline || p.Settle != tc.wantSettle {
				t.Errorf("ParseProbe = %+v", p)
			}
			if tc.mode != tmuxdeliver.ModeNoInitRun && p.Nonce != nonce {
				t.Errorf("nonce = %q, want %q", p.Nonce, nonce)
			}
		})
	}
}

// fakeClock drives Wait in tests: Sleep advances it instantly.
type fakeClock struct {
	t      time.Time
	sleeps []time.Duration
}

func (c *fakeClock) now() time.Time          { return c.t }
func (c *fakeClock) advance(d time.Duration) { c.t = c.t.Add(d) }
func (c *fakeClock) sleep(ctx context.Context, d time.Duration) bool {
	if ctx.Err() != nil {
		return false
	}
	c.sleeps = append(c.sleeps, d)
	c.t = c.t.Add(d)
	return true
}
func (c *fakeClock) probeCtx(ctx context.Context, _ time.Duration) (context.Context, context.CancelFunc) {
	return context.WithCancel(ctx)
}

// scriptRunner answers successive probes from a script.
type scriptRunner struct {
	outs []string
	errs []error
	n    int
}

func (s *scriptRunner) Run(_ context.Context, argv []string, stdin io.Reader) (string, error) {
	if !reflect.DeepEqual(argv, tmuxdeliver.ProbeArgv()) || stdin != nil {
		return "", errors.New("unexpected command")
	}
	i := s.n
	if i >= len(s.outs) {
		i = len(s.outs) - 1
	}
	s.n++
	var err error
	if i < len(s.errs) {
		err = s.errs[i]
	}
	return s.outs[i], err
}

func waitCfg(r tmuxdeliver.Runner, c *fakeClock, memo *tmuxdeliver.MemoStore) tmuxdeliver.WaitConfig {
	return tmuxdeliver.WaitConfig{
		Runner:          r,
		Timings:         tmuxdeliver.Timings{PollInterval: 500 * time.Millisecond, Deadline: 3 * time.Second, Settle: time.Second, SettleFallback: 8 * time.Second},
		Memo:            memo,
		Key:             "container-1",
		Now:             c.now,
		Sleep:           c.sleep,
		ProbeTimeoutCtx: c.probeCtx,
	}
}

var (
	hookRun    = "nonce=" + nonce + " mode=" + state.ReadyModeHook
	noSession  = probeOut("", "1000", hookRun, "", "", "")
	notReady   = probeOut("900", "1000", hookRun, "", "", "")
	readyOld   = probeOut("900", "1000", hookRun, "", "nonce="+nonce, "990")
	readyFresh = probeOut("900", "1000", hookRun, "", "nonce="+nonce, "1000")
)

func TestWait_ReadyFirstProbe(t *testing.T) {
	c := &fakeClock{t: time.Unix(1000, 0)}
	res := tmuxdeliver.Wait(context.Background(), waitCfg(&scriptRunner{outs: []string{readyOld}}, c, &tmuxdeliver.MemoStore{}))
	if res.Outcome != tmuxdeliver.WaitReady || len(c.sleeps) != 0 {
		t.Fatalf("Wait = %+v, sleeps %v", res, c.sleeps)
	}
}

func TestWait_FreshMarkerSettles(t *testing.T) {
	c := &fakeClock{t: time.Unix(1000, 0)}
	res := tmuxdeliver.Wait(context.Background(), waitCfg(&scriptRunner{outs: []string{readyFresh}}, c, &tmuxdeliver.MemoStore{}))
	if res.Outcome != tmuxdeliver.WaitSettled || !reflect.DeepEqual(c.sleeps, []time.Duration{time.Second}) {
		t.Fatalf("Wait = %+v, sleeps %v", res, c.sleeps)
	}
}

func TestWait_ReadyDuringWaitSettles(t *testing.T) {
	c := &fakeClock{t: time.Unix(1000, 0)}
	res := tmuxdeliver.Wait(context.Background(), waitCfg(&scriptRunner{outs: []string{notReady, readyOld}}, c, &tmuxdeliver.MemoStore{}))
	if res.Outcome != tmuxdeliver.WaitSettled {
		t.Fatalf("Wait = %+v", res)
	}
	if want := []time.Duration{500 * time.Millisecond, time.Second}; !reflect.DeepEqual(c.sleeps, want) {
		t.Errorf("sleeps = %v, want %v", c.sleeps, want)
	}
}

// TestWait_TimeoutThenMemo: the first wait times out (first timeout); a later
// wait for the same run returns WaitRunTimedOut without waiting.
func TestWait_TimeoutThenMemo(t *testing.T) {
	memo := &tmuxdeliver.MemoStore{}
	c := &fakeClock{t: time.Unix(1000, 0)}
	res := tmuxdeliver.Wait(context.Background(), waitCfg(&scriptRunner{outs: []string{notReady}}, c, memo))
	if res.Outcome != tmuxdeliver.WaitTimedOut || !res.FirstTimeout || res.Waited != 3*time.Second {
		t.Fatalf("first Wait = %+v", res)
	}
	c2 := &fakeClock{t: time.Unix(2000, 0)}
	res = tmuxdeliver.Wait(context.Background(), waitCfg(&scriptRunner{outs: []string{notReady}}, c2, memo))
	if res.Outcome != tmuxdeliver.WaitRunTimedOut || len(c2.sleeps) != 0 {
		t.Fatalf("second Wait = %+v, sleeps %v", res, c2.sleeps)
	}
	if memo.Len() != 1 {
		t.Errorf("memo size = %d, want 1", memo.Len())
	}
}

// TestWait_NilMemo works without a memo and warns on every timeout.
func TestWait_NilMemo(t *testing.T) {
	c := &fakeClock{t: time.Unix(1000, 0)}
	res := tmuxdeliver.Wait(context.Background(), waitCfg(&scriptRunner{outs: []string{notReady}}, c, nil))
	if res.Outcome != tmuxdeliver.WaitTimedOut || !res.FirstTimeout {
		t.Fatalf("Wait = %+v", res)
	}
}

func TestWait_TargetGone(t *testing.T) {
	c := &fakeClock{t: time.Unix(1000, 0)}
	gone := errors.New("no such container")
	cfg := waitCfg(&scriptRunner{outs: []string{""}, errs: []error{gone}}, c, nil)
	cfg.Gone = func(_ context.Context, err error) bool { return errors.Is(err, gone) }
	res := tmuxdeliver.Wait(context.Background(), cfg)
	if res.Outcome != tmuxdeliver.WaitTargetGone || !errors.Is(res.ProbeErr, gone) {
		t.Fatalf("Wait = %+v", res)
	}
}

func TestWait_Cancelled(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	c := &fakeClock{t: time.Unix(1000, 0)}
	res := tmuxdeliver.Wait(ctx, waitCfg(&scriptRunner{outs: []string{notReady}}, c, nil))
	if res.Outcome != tmuxdeliver.WaitCancelled {
		t.Fatalf("Wait = %+v", res)
	}
}

// TestWait_LineTwoDeadline: a hook line 2 deadline replaces the caller's.
func TestWait_LineTwoDeadline(t *testing.T) {
	out := probeOut("900", "1000", hookRun, "strategy=hook settle_ms=1000 deadline_ms=10000", "", "")
	c := &fakeClock{t: time.Unix(1000, 0)}
	res := tmuxdeliver.Wait(context.Background(), waitCfg(&scriptRunner{outs: []string{out}}, c, nil))
	if res.Outcome != tmuxdeliver.WaitTimedOut || res.Waited != 10*time.Second {
		t.Fatalf("Wait = %+v", res)
	}
}

// TestWait_RouteCaps: a line 2 asking for a 10 min deadline and a 60 s settle
// is held to the caps (90 s, 10 s); without caps (the exec path) line 2's
// values apply.
func TestWait_RouteCaps(t *testing.T) {
	notReadyLong := probeOut("900", "1000", hookRun, "strategy=hook settle_ms=60000 deadline_ms=600000", "", "")
	readyLong := probeOut("900", "1000", hookRun, "strategy=hook settle_ms=60000 deadline_ms=600000", "nonce="+nonce, "1000")

	c := &fakeClock{t: time.Unix(1000, 0)}
	cfg := waitCfg(&scriptRunner{outs: []string{notReadyLong}}, c, nil)
	cfg.MaxDeadline, cfg.MaxSettle = tmuxdeliver.MaxReadyTimeout, tmuxdeliver.MaxReadySettle
	res := tmuxdeliver.Wait(context.Background(), cfg)
	if res.Outcome != tmuxdeliver.WaitTimedOut || res.Waited != 90*time.Second {
		t.Fatalf("capped deadline: Wait = %+v, want a timeout after 90s", res)
	}

	c = &fakeClock{t: time.Unix(1000, 0)}
	cfg = waitCfg(&scriptRunner{outs: []string{readyLong}}, c, nil)
	cfg.MaxDeadline, cfg.MaxSettle = tmuxdeliver.MaxReadyTimeout, tmuxdeliver.MaxReadySettle
	res = tmuxdeliver.Wait(context.Background(), cfg)
	if res.Outcome != tmuxdeliver.WaitSettled || !reflect.DeepEqual(c.sleeps, []time.Duration{10 * time.Second}) {
		t.Fatalf("capped settle: Wait = %+v, sleeps %v, want one 10s settle", res, c.sleeps)
	}

	c = &fakeClock{t: time.Unix(1000, 0)}
	res = tmuxdeliver.Wait(context.Background(), waitCfg(&scriptRunner{outs: []string{notReadyLong}}, c, nil))
	if res.Outcome != tmuxdeliver.WaitTimedOut || res.Waited != 10*time.Minute {
		t.Fatalf("uncapped: Wait = %+v, want line 2's 10 min deadline", res)
	}
}

// TestMemoStore_NewNonceDropsOld: a new run for a key drops the key's older
// runs.
func TestMemoStore_NewNonceDropsOld(t *testing.T) {
	memo := &tmuxdeliver.MemoStore{}
	c := &fakeClock{t: time.Unix(1000, 0)}
	_ = tmuxdeliver.Wait(context.Background(), waitCfg(&scriptRunner{outs: []string{readyOld}}, c, memo))
	other := "ffffffffffffffffffffffffffffffff"
	newRun := probeOut("900", "1000", "nonce="+other+" mode="+state.ReadyModeHook, "", "nonce="+other, "990")
	_ = tmuxdeliver.Wait(context.Background(), waitCfg(&scriptRunner{outs: []string{newRun}}, c, memo))
	if memo.Len() != 1 {
		t.Fatalf("memo size = %d, want 1", memo.Len())
	}
	memo.Clear()
	if memo.Len() != 0 {
		t.Fatalf("memo size after Clear = %d", memo.Len())
	}
}

// funcRunner calls fn on each probe with its 1-based call count.
type funcRunner struct {
	fn func(ctx context.Context, call int) (string, error)
	n  int
}

func (f *funcRunner) Run(ctx context.Context, argv []string, stdin io.Reader) (string, error) {
	if !reflect.DeepEqual(argv, tmuxdeliver.ProbeArgv()) || stdin != nil {
		return "", errors.New("unexpected command")
	}
	f.n++
	return f.fn(ctx, f.n)
}

// TestWait_DeadlineKeepsLastCompletedProbe checks that when the final probe's
// exec timeout is clipped by the readiness deadline and fails with
// DeadlineExceeded, Wait reports the last completed probe's mode and reason,
// records CompletedProbes, sets FinalProbeCutByDeadline, keeps ProbeErr, and
// memoizes the hook-mode timeout for that nonce.
func TestWait_DeadlineKeepsLastCompletedProbe(t *testing.T) {
	memo := &tmuxdeliver.MemoStore{}
	c := &fakeClock{t: time.Unix(1000, 0)}
	r := &funcRunner{fn: func(_ context.Context, n int) (string, error) {
		switch n {
		case 1:
			c.advance(50 * time.Millisecond)
			return noSession, nil
		case 2:
			c.advance(50 * time.Millisecond)
			return notReady, nil
		default:
			c.advance(100 * time.Millisecond)
			return "", fmt.Errorf("docker exec: %w", context.DeadlineExceeded)
		}
	}}
	cfg := waitCfg(r, c, memo)
	cfg.Timings.PollInterval = 400 * time.Millisecond
	cfg.Timings.Deadline = time.Second

	res := tmuxdeliver.Wait(context.Background(), cfg)
	if res.Outcome != tmuxdeliver.WaitTimedOut {
		t.Fatalf("Outcome = %v, want WaitTimedOut (%+v)", res.Outcome, res)
	}
	if res.Mode != state.ReadyModeHook {
		t.Errorf("Mode = %q, want %q", res.Mode, state.ReadyModeHook)
	}
	if res.Reason != "ready marker missing" {
		t.Errorf("Reason = %q, want %q", res.Reason, "ready marker missing")
	}
	if res.CompletedProbes != 2 {
		t.Errorf("CompletedProbes = %d, want 2", res.CompletedProbes)
	}
	if !res.FinalProbeCutByDeadline {
		t.Errorf("FinalProbeCutByDeadline = false, want true")
	}
	if !res.FirstTimeout {
		t.Errorf("FirstTimeout = false, want true")
	}
	if res.Waited != time.Second {
		t.Errorf("Waited = %v, want 1s", res.Waited)
	}
	if !errors.Is(res.ProbeErr, context.DeadlineExceeded) {
		t.Errorf("ProbeErr = %v, want context.DeadlineExceeded", res.ProbeErr)
	}

	// Hook-mode timeout must be memoized despite the clipped final probe.
	c2 := &fakeClock{t: time.Unix(2000, 0)}
	res2 := tmuxdeliver.Wait(context.Background(), waitCfg(&scriptRunner{outs: []string{notReady}}, c2, memo))
	if res2.Outcome != tmuxdeliver.WaitRunTimedOut || len(c2.sleeps) != 0 {
		t.Fatalf("second Wait = %+v, sleeps %v; want WaitRunTimedOut with no sleeps", res2, c2.sleeps)
	}
}

// TestWait_DeadlineNoCompletedProbe checks that when no probe completes before
// the deadline, Wait reports the probe failure, CompletedProbes=0, and
// FinalProbeCutByDeadline=true.
func TestWait_DeadlineNoCompletedProbe(t *testing.T) {
	c := &fakeClock{t: time.Unix(1000, 0)}
	r := &funcRunner{fn: func(_ context.Context, _ int) (string, error) {
		c.advance(500 * time.Millisecond)
		return "", fmt.Errorf("docker exec: %w", context.DeadlineExceeded)
	}}
	cfg := waitCfg(r, c, nil)
	cfg.Timings.PollInterval = 200 * time.Millisecond
	cfg.Timings.Deadline = 500 * time.Millisecond

	res := tmuxdeliver.Wait(context.Background(), cfg)
	if res.Outcome != tmuxdeliver.WaitTimedOut {
		t.Fatalf("Outcome = %v, want WaitTimedOut (%+v)", res.Outcome, res)
	}
	if res.Mode != tmuxdeliver.ModeNoInitRun {
		t.Errorf("Mode = %q, want %q", res.Mode, tmuxdeliver.ModeNoInitRun)
	}
	if !strings.Contains(res.Reason, "context deadline exceeded") {
		t.Errorf("Reason = %q, want substring %q", res.Reason, "context deadline exceeded")
	}
	if res.CompletedProbes != 0 {
		t.Errorf("CompletedProbes = %d, want 0", res.CompletedProbes)
	}
	if !res.FinalProbeCutByDeadline {
		t.Errorf("FinalProbeCutByDeadline = false, want true")
	}
	if !errors.Is(res.ProbeErr, context.DeadlineExceeded) {
		t.Errorf("ProbeErr = %v, want context.DeadlineExceeded", res.ProbeErr)
	}
}

// TestWait_DeadlineExactlyAtDeadline checks boundary cases where the fake clock
// lands exactly on the deadline (remaining == 0).
func TestWait_DeadlineExactlyAtDeadline(t *testing.T) {
	t.Run("first probe completes exactly at deadline", func(t *testing.T) {
		c := &fakeClock{t: time.Unix(1000, 0)}
		r := &funcRunner{fn: func(_ context.Context, _ int) (string, error) {
			c.advance(500 * time.Millisecond)
			return notReady, nil
		}}
		cfg := waitCfg(r, c, nil)
		cfg.Timings.PollInterval = 200 * time.Millisecond
		cfg.Timings.Deadline = 500 * time.Millisecond

		res := tmuxdeliver.Wait(context.Background(), cfg)
		if r.n != 1 {
			t.Fatalf("probes = %d, want 1", r.n)
		}
		if res.Outcome != tmuxdeliver.WaitTimedOut || res.Mode != state.ReadyModeHook || res.Reason != "ready marker missing" {
			t.Fatalf("Wait = %+v", res)
		}
		if res.CompletedProbes != 1 || res.FinalProbeCutByDeadline || res.ProbeErr != nil {
			t.Errorf("Wait = %+v, want CompletedProbes=1 FinalProbeCutByDeadline=false ProbeErr=nil", res)
		}
	})

	t.Run("final probe starts at deadline and is cut", func(t *testing.T) {
		c := &fakeClock{t: time.Unix(1000, 0)}
		r := &funcRunner{fn: func(_ context.Context, n int) (string, error) {
			if n == 1 {
				return notReady, nil
			}
			return "", context.DeadlineExceeded
		}}
		cfg := waitCfg(r, c, nil)
		cfg.Timings.PollInterval = 200 * time.Millisecond
		cfg.Timings.Deadline = 200 * time.Millisecond

		res := tmuxdeliver.Wait(context.Background(), cfg)
		if r.n != 2 {
			t.Fatalf("probes = %d, want 2", r.n)
		}
		if res.Outcome != tmuxdeliver.WaitTimedOut || res.Mode != state.ReadyModeHook || res.Reason != "ready marker missing" {
			t.Fatalf("Wait = %+v", res)
		}
		if res.CompletedProbes != 1 || !res.FinalProbeCutByDeadline || !errors.Is(res.ProbeErr, context.DeadlineExceeded) {
			t.Errorf("Wait = %+v, want CompletedProbes=1 FinalProbeCutByDeadline=true ProbeErr=DeadlineExceeded", res)
		}
	})

	t.Run("final probe starts at deadline and completes", func(t *testing.T) {
		c := &fakeClock{t: time.Unix(1000, 0)}
		r := &funcRunner{fn: func(_ context.Context, n int) (string, error) {
			if n == 1 {
				return noSession, nil
			}
			return notReady, nil
		}}
		cfg := waitCfg(r, c, nil)
		cfg.Timings.PollInterval = 200 * time.Millisecond
		cfg.Timings.Deadline = 200 * time.Millisecond

		res := tmuxdeliver.Wait(context.Background(), cfg)
		if r.n != 2 {
			t.Fatalf("probes = %d, want 2", r.n)
		}
		if res.Outcome != tmuxdeliver.WaitTimedOut || res.Mode != state.ReadyModeHook || res.Reason != "ready marker missing" {
			t.Fatalf("Wait = %+v", res)
		}
		if res.CompletedProbes != 2 || res.FinalProbeCutByDeadline || res.ProbeErr != nil {
			t.Errorf("Wait = %+v, want CompletedProbes=2 FinalProbeCutByDeadline=false ProbeErr=nil", res)
		}
	})
}

// TestWait_DeadlineNonDeadlineFinalError checks that a non-deadline exec error
// on a clipped final probe preserves the last completed probe's result, keeps
// ProbeErr, and does not set FinalProbeCutByDeadline.
func TestWait_DeadlineNonDeadlineFinalError(t *testing.T) {
	c := &fakeClock{t: time.Unix(1000, 0)}
	transient := errors.New("transient exec failure")
	r := &funcRunner{fn: func(_ context.Context, n int) (string, error) {
		if n == 1 {
			return notReady, nil
		}
		c.advance(400 * time.Millisecond)
		return "", transient
	}}
	cfg := waitCfg(r, c, nil)
	cfg.Timings.PollInterval = 600 * time.Millisecond
	cfg.Timings.Deadline = time.Second

	res := tmuxdeliver.Wait(context.Background(), cfg)
	if res.Outcome != tmuxdeliver.WaitTimedOut || res.Mode != state.ReadyModeHook || res.Reason != "ready marker missing" {
		t.Fatalf("Wait = %+v", res)
	}
	if res.CompletedProbes != 1 {
		t.Errorf("CompletedProbes = %d, want 1", res.CompletedProbes)
	}
	if res.FinalProbeCutByDeadline {
		t.Errorf("FinalProbeCutByDeadline = true, want false for non-deadline error")
	}
	if !errors.Is(res.ProbeErr, transient) {
		t.Errorf("ProbeErr = %v, want %v", res.ProbeErr, transient)
	}
}

// TestWait_DeadlineUnclippedTimeoutNotMarkedCut checks that when the final
// probe had the full ReadyProbeTimeout (not clipped by the deadline) and timed
// out, Wait preserves the last completed probe without setting
// FinalProbeCutByDeadline.
func TestWait_DeadlineUnclippedTimeoutNotMarkedCut(t *testing.T) {
	c := &fakeClock{t: time.Unix(1000, 0)}
	r := &funcRunner{fn: func(_ context.Context, n int) (string, error) {
		if n == 1 {
			return notReady, nil
		}
		// Started at t=4s with 6s remaining (> ReadyProbeTimeout=5s), so the
		// exec timeout was not clipped by the readiness deadline.
		c.advance(6 * time.Second)
		return "", context.DeadlineExceeded
	}}
	cfg := waitCfg(r, c, nil)
	cfg.Timings.PollInterval = 4 * time.Second
	cfg.Timings.Deadline = 10 * time.Second

	res := tmuxdeliver.Wait(context.Background(), cfg)
	if res.Outcome != tmuxdeliver.WaitTimedOut || res.Mode != state.ReadyModeHook || res.Reason != "ready marker missing" {
		t.Fatalf("Wait = %+v", res)
	}
	if res.CompletedProbes != 1 {
		t.Errorf("CompletedProbes = %d, want 1", res.CompletedProbes)
	}
	if res.FinalProbeCutByDeadline {
		t.Errorf("FinalProbeCutByDeadline = true, want false when probe was not clipped")
	}
	if !errors.Is(res.ProbeErr, context.DeadlineExceeded) {
		t.Errorf("ProbeErr = %v, want context.DeadlineExceeded", res.ProbeErr)
	}
}

// TestWait_DeadlineProbeCtxExpiredWithPlainError checks that when a clipped
// final probe's context expires and the runner returns a plain error that does
// not wrap context.DeadlineExceeded (such as "docker failed: signal: killed"),
// FinalProbeCutByDeadline is still set via pctx.Err() and the last completed
// probe is reported.
func TestWait_DeadlineProbeCtxExpiredWithPlainError(t *testing.T) {
	memo := &tmuxdeliver.MemoStore{}
	c := &fakeClock{t: time.Unix(1000, 0)}
	killed := errors.New("docker failed: signal: killed")
	ctxCalls := 0
	r := &funcRunner{fn: func(_ context.Context, n int) (string, error) {
		if n == 1 {
			return notReady, nil
		}
		c.advance(400 * time.Millisecond)
		return "", killed
	}}
	cfg := waitCfg(r, c, memo)
	cfg.Timings.PollInterval = 600 * time.Millisecond
	cfg.Timings.Deadline = time.Second
	cfg.ProbeTimeoutCtx = func(ctx context.Context, _ time.Duration) (context.Context, context.CancelFunc) {
		ctxCalls++
		if ctxCalls == 1 {
			return context.WithCancel(ctx)
		}
		// Already-expired deadline creates no real timer and sets pctx.Err() to
		// context.DeadlineExceeded while keeping ctx live.
		return context.WithDeadline(ctx, time.Unix(0, 0))
	}

	res := tmuxdeliver.Wait(context.Background(), cfg)
	if res.Outcome != tmuxdeliver.WaitTimedOut || res.Mode != state.ReadyModeHook || res.Reason != "ready marker missing" {
		t.Fatalf("Wait = %+v", res)
	}
	if res.CompletedProbes != 1 {
		t.Errorf("CompletedProbes = %d, want 1", res.CompletedProbes)
	}
	if !res.FinalProbeCutByDeadline {
		t.Errorf("FinalProbeCutByDeadline = false, want true")
	}
	if !errors.Is(res.ProbeErr, killed) {
		t.Errorf("ProbeErr = %v, want %v", res.ProbeErr, killed)
	}

	// Hook-mode timeout must be memoized for this nonce.
	c2 := &fakeClock{t: time.Unix(2000, 0)}
	res2 := tmuxdeliver.Wait(context.Background(), waitCfg(&scriptRunner{outs: []string{notReady}}, c2, memo))
	if res2.Outcome != tmuxdeliver.WaitRunTimedOut || len(c2.sleeps) != 0 {
		t.Fatalf("second Wait = %+v, sleeps %v; want WaitRunTimedOut with no sleeps", res2, c2.sleeps)
	}
}
