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

package relayrole

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/conduit"
	"github.com/GoogleCloudPlatform/scion/pkg/conduit/clock"
	"github.com/GoogleCloudPlatform/scion/pkg/conduit/relay"
)

var t0 = time.Date(2026, 10, 13, 12, 0, 0, 0, time.UTC)

// streamRecorder records what the scheduler did to one stream.
type streamRecorder struct {
	mu      sync.Mutex
	renewed [][]byte
	closed  []uint32
	reasons []string
}

func (r *streamRecorder) Renew(grant []byte) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.renewed = append(r.renewed, append([]byte(nil), grant...))
	return nil
}

func (r *streamRecorder) close(code uint32, reason string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.closed = append(r.closed, code)
	r.reasons = append(r.reasons, reason)
}

func (r *streamRecorder) closes() []uint32 {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]uint32(nil), r.closed...)
}

func newStreamRole(t *testing.T, hub *fakeHub, clk *clock.Fake, events Events) *Role {
	t.Helper()
	ro, err := New(Config{Hub: hub.client(), Clock: clk, RecheckInterval: time.Minute, Events: events})
	if err != nil {
		t.Fatal(err)
	}
	return ro
}

func trackStream(ro *Role, rec *streamRecorder) func() {
	return ro.Streams.Track(TrackedStream{
		UserSessionID: "user-s1",
		Target:        relay.TargetStream{SessionID: "agent-s1", StreamID: 7},
		OpenJTI:       "jti-1",
		LatestGrant:   []byte("open-grant"),
		AuthzUntil:    t0.Add(10 * time.Minute),
		Interval:      10 * time.Minute,
		Renewer:       rec,
		Close:         rec.close,
	})
}

func renewAnswer(grant string, until time.Time) func(string, []byte) hubAnswer {
	return func(path string, body []byte) hubAnswer {
		if path != "streams/recheck" {
			return hubAnswer{status: http.StatusOK, body: relay.HubSessionRecheckResponse{}}
		}
		var req relay.HubStreamRecheckRequest
		_ = json.Unmarshal(body, &req)
		res := make([]relay.HubStreamRecheckResult, len(req.Items))
		for i := range res {
			res[i] = relay.HubStreamRecheckResult{Renew: true, RenewalGrant: []byte(grant), AuthzUntil: until}
		}
		return hubAnswer{status: http.StatusOK, body: relay.HubStreamRecheckResponse{Results: res}}
	}
}

// TestStreamRenewalMovesDeadline: at about 80% of the interval the relay
// re-checks the stream with its latest grant; a renewal moves the deadline
// (the stream outlives the old one) and the next re-check presents the
// renewal as the latest grant.
func TestStreamRenewalMovesDeadline(t *testing.T) {
	hub := newFakeHub(t)
	clk := clock.NewFake(t0)
	ro := newStreamRole(t, hub, clk, nil)
	rec := &streamRecorder{}
	hub.setAnswer(renewAnswer("renewal-1", t0.Add(20*time.Minute)))
	defer trackStream(ro, rec)()

	clk.Advance(7 * time.Minute)
	if n := hub.count("streams/recheck"); n != 0 {
		t.Fatalf("re-checked before 80%% of the interval (%d calls)", n)
	}
	clk.Advance(time.Minute) // 8m: 80%
	if n := hub.count("streams/recheck"); n != 1 {
		t.Fatalf("re-checks at 80%%: %d, want 1", n)
	}
	var req relay.HubStreamRecheckRequest
	hub.last("streams/recheck", &req)
	if string(req.Items[0].LatestGrant) != "open-grant" || req.Items[0].TargetStreamID != 7 || req.Items[0].OpenJTI != "jti-1" {
		t.Fatalf("re-check item %+v", req.Items[0])
	}

	clk.Advance(4 * time.Minute) // 12m: past the old deadline
	if c := rec.closes(); len(c) != 0 {
		t.Fatalf("closed at the old deadline after a renewal: %v", c)
	}
	clk.Advance(4 * time.Minute) // 16m: 80% after the renewal at 8m
	hub.last("streams/recheck", &req)
	if string(req.Items[0].LatestGrant) != "renewal-1" {
		t.Fatalf("latest grant presented: %q, want the renewal", req.Items[0].LatestGrant)
	}
}

// fakeTargetSession records RefreshAuth calls (the rest of
// conduit.LocalSession is not used).
type fakeTargetSession struct {
	conduit.LocalSession
	mu   sync.Mutex
	cred []byte
	id   uint32
}

func (f *fakeTargetSession) RefreshAuth(cred []byte, streamID uint32) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.cred, f.id = append([]byte(nil), cred...), streamID
	return nil
}

// remoteTargetSession is a target session this relay does not hold (not a
// conduit.LocalSession).
type remoteTargetSession struct{ conduit.Session }

// recordingStreamRenewer records the credentials passed to Renew.
type recordingStreamRenewer struct {
	mu  sync.Mutex
	got [][]byte
}

func (r *recordingStreamRenewer) Renew(credential []byte) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.got = append(r.got, append([]byte(nil), credential...))
	return nil
}

// TestStreamRenewalCrossesTheHop: a renewal for a target on another relay
// goes to the bridged stream's own renewer (AuthRefresh over the hop), with
// the hub's grant bytes unchanged.
func TestStreamRenewalCrossesTheHop(t *testing.T) {
	hub := newFakeHub(t)
	clk := clock.NewFake(t0)
	ro := newStreamRole(t, hub, clk, nil)
	grant := []byte("renewal-grant-bytes-for-the-hop-test")
	hub.setAnswer(renewAnswer(string(grant), t0.Add(20*time.Minute)))
	bridged := &recordingStreamRenewer{}
	rec := &streamRecorder{}
	target := relay.TargetStream{SessionID: "agent-s2", StreamID: 7}
	defer ro.Streams.Track(TrackedStream{
		UserSessionID: "user-s2", Target: target,
		OpenJTI: "jti-2", LatestGrant: []byte("open-grant"),
		AuthzUntil: t0.Add(10 * time.Minute), Interval: 10 * time.Minute,
		Renewer: RenewerFor(remoteTargetSession{}, target, bridged), Close: rec.close,
	})()
	clk.Advance(8 * time.Minute)
	bridged.mu.Lock()
	defer bridged.mu.Unlock()
	if len(bridged.got) != 1 || !bytes.Equal(bridged.got[0], grant) {
		t.Fatalf("bridged stream renewals %q; want one, the grant unchanged", bridged.got)
	}
}

// TestHopRenewerWithoutAStreamFailsClosed: a stream to another relay with
// no conduit.StreamRenewer gets a renewer that refuses every renewal with
// ErrNoStreamRenewer instead of a nil one. A renewal for it does not panic
// the scheduler, sends nothing, and leaves the stream open for the target
// to end at its own deadline.
func TestHopRenewerWithoutAStreamFailsClosed(t *testing.T) {
	target := relay.TargetStream{SessionID: "agent-s3", StreamID: 9}
	r := RenewerFor(remoteTargetSession{}, target, nil)
	if r == nil {
		t.Fatal("RenewerFor returned a nil renewer for a stream without a StreamRenewer")
	}
	if err := r.Renew([]byte("renewal-grant")); !errors.Is(err, ErrNoStreamRenewer) {
		t.Fatalf("Renew = %v, want ErrNoStreamRenewer", err)
	}
	if HopRenewer(nil) == nil {
		t.Fatal("HopRenewer(nil) returned a nil renewer")
	}

	hub := newFakeHub(t)
	clk := clock.NewFake(t0)
	ro := newStreamRole(t, hub, clk, nil)
	hub.setAnswer(renewAnswer("renewal-grant-bytes-for-the-nil-test", t0.Add(20*time.Minute)))
	rec := &streamRecorder{}
	defer ro.Streams.Track(TrackedStream{
		UserSessionID: "user-s3", Target: target,
		OpenJTI: "jti-3", LatestGrant: []byte("open-grant"),
		AuthzUntil: t0.Add(10 * time.Minute), Interval: 10 * time.Minute,
		Renewer: r, Close: rec.close,
	})()
	clk.Advance(8 * time.Minute)
	rec.mu.Lock()
	defer rec.mu.Unlock()
	if len(rec.renewed) != 0 || len(rec.closed) != 0 {
		t.Fatalf("renewed %d, closed %v; want nothing sent and the stream left open", len(rec.renewed), rec.closed)
	}
}

// TestStreamRenewalSentAsAuthRefreshUnchanged (design §3.9 Delivery): a
// renewal reaches a target this relay holds as AuthRefresh carrying the
// hub's grant bytes unchanged and the target-side stream id.
func TestStreamRenewalSentAsAuthRefreshUnchanged(t *testing.T) {
	hub := newFakeHub(t)
	clk := clock.NewFake(t0)
	ro := newStreamRole(t, hub, clk, nil)
	grant := []byte("eyJ0eXAiOiJjb25kdWl0LXJlbmV3YWwrand0In0.payload.sig")
	hub.setAnswer(renewAnswer(string(grant), t0.Add(20*time.Minute)))
	target := &fakeTargetSession{}
	rec := &streamRecorder{}
	defer ro.Streams.Track(TrackedStream{
		UserSessionID: "user-s1", Target: relay.TargetStream{SessionID: "agent-s1", StreamID: 42},
		OpenJTI: "jti-1", LatestGrant: []byte("open-grant"),
		AuthzUntil: t0.Add(10 * time.Minute), Interval: 10 * time.Minute,
		Renewer: RenewerFor(target, relay.TargetStream{SessionID: "agent-s1", StreamID: 42}, nil), Close: rec.close,
	})()
	clk.Advance(8 * time.Minute)
	target.mu.Lock()
	defer target.mu.Unlock()
	if !bytes.Equal(target.cred, grant) || target.id != 42 {
		t.Fatalf("AuthRefresh{%d, %q}; want {42, the grant unchanged}", target.id, target.cred)
	}
}

// TestStreamRefusalCloses4401: a refused re-check closes the stream with
// 4401, including a refusal for a grant that does not match its inputs.
// Coarse public reasons pass through; internal diagnostic reasons collapse to
// the coarse unauthenticated token.
func TestStreamRefusalCloses4401(t *testing.T) {
	for _, tc := range []struct {
		hubReason  string
		wantReason string
	}{
		{"authz_expired", "authz_expired"},
		{"grant mismatch", relay.ReasonUnauthenticated},
	} {
		t.Run(tc.hubReason, func(t *testing.T) {
			hub := newFakeHub(t)
			clk := clock.NewFake(t0)
			ro := newStreamRole(t, hub, clk, nil)
			hub.setAnswer(func(path string, body []byte) hubAnswer {
				return hubAnswer{status: http.StatusOK, body: relay.HubStreamRecheckResponse{Results: []relay.HubStreamRecheckResult{{Close: true, CloseCode: conduit.CloseUnauthenticated, Reason: tc.hubReason}}}}
			})
			rec := &streamRecorder{}
			defer trackStream(ro, rec)()
			clk.Advance(8 * time.Minute)
			if c := rec.closes(); len(c) != 1 || c[0] != conduit.CloseUnauthenticated {
				t.Fatalf("closes %v, want [4401]", c)
			}
			rec.mu.Lock()
			defer rec.mu.Unlock()
			if len(rec.reasons) != 1 || rec.reasons[0] != tc.wantReason {
				t.Fatalf("reasons %v, want [%q]", rec.reasons, tc.wantReason)
			}
			if len(rec.renewed) != 0 {
				t.Fatal("a refusal forwarded something to the target")
			}
		})
	}
}

// TestStreamRefusalCloses4403Forbidden: a forbidden re-check closes the stream
// with 4403 and the coarse "forbidden" reason, never leaking internal detail.
func TestStreamRefusalCloses4403Forbidden(t *testing.T) {
	for _, hubReason := range []string{relay.ReasonForbidden, "role downgraded from admin to member", ""} {
		t.Run("reason="+hubReason, func(t *testing.T) {
			hub := newFakeHub(t)
			clk := clock.NewFake(t0)
			ro := newStreamRole(t, hub, clk, nil)
			hub.setAnswer(func(path string, body []byte) hubAnswer {
				return hubAnswer{status: http.StatusOK, body: relay.HubStreamRecheckResponse{Results: []relay.HubStreamRecheckResult{{Close: true, CloseCode: conduit.CloseForbidden, Reason: hubReason}}}}
			})
			rec := &streamRecorder{}
			defer trackStream(ro, rec)()
			clk.Advance(8 * time.Minute)
			rec.mu.Lock()
			defer rec.mu.Unlock()
			if len(rec.closed) != 1 || rec.closed[0] != conduit.CloseForbidden {
				t.Fatalf("closes %v, want [4403]", rec.closed)
			}
			if len(rec.reasons) != 1 || rec.reasons[0] != relay.ReasonForbidden {
				t.Fatalf("reasons %v, want [%q]", rec.reasons, relay.ReasonForbidden)
			}
			if len(rec.renewed) != 0 {
				t.Fatal("a refusal forwarded something to the target")
			}
		})
	}
}

// TestCloseReasonFor pins the allowlist of wire close reasons forwarded from
// the hub: coarse public tokens matching the close code pass through, while
// empty or detailed internal diagnostics collapse to the coarse default.
func TestCloseReasonFor(t *testing.T) {
	for _, tc := range []struct {
		name   string
		code   uint32
		reason string
		want   string
	}{
		{"4401 authz_expired", conduit.CloseUnauthenticated, "authz_expired", "authz_expired"},
		{"4401 unauthenticated", conduit.CloseUnauthenticated, relay.ReasonUnauthenticated, relay.ReasonUnauthenticated},
		{"4401 internal detail stripped", conduit.CloseUnauthenticated, "agent held", relay.ReasonUnauthenticated},
		{"4401 empty", conduit.CloseUnauthenticated, "", relay.ReasonUnauthenticated},
		{"4401 mismatched token", conduit.CloseUnauthenticated, relay.ReasonForbidden, relay.ReasonUnauthenticated},
		{"4403 forbidden", conduit.CloseForbidden, relay.ReasonForbidden, relay.ReasonForbidden},
		{"4403 internal detail stripped", conduit.CloseForbidden, "project role changed", relay.ReasonForbidden},
		{"4403 empty", conduit.CloseForbidden, "", relay.ReasonForbidden},
		{"4403 mismatched token", conduit.CloseForbidden, "authz_expired", relay.ReasonForbidden},
		{"4404 target_not_found", relay.CloseTargetNotFound, relay.ReasonTargetNotFound, relay.ReasonTargetNotFound},
		{"4404 internal detail stripped", relay.CloseTargetNotFound, "agent deleted", relay.ReasonTargetNotFound},
		{"4409 superseded_incarnation", relay.CloseSupersededIncarnation, relay.ReasonSupersededIncarnation, relay.ReasonSupersededIncarnation},
		{"4409 internal detail stripped", relay.CloseSupersededIncarnation, "epoch 3 < 4", relay.ReasonSupersededIncarnation},
		{"unknown code falls back", 4499, "internal detail", relay.ReasonUnauthenticated},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := closeReasonFor(tc.code, tc.reason); got != tc.want {
				t.Fatalf("closeReasonFor(%d, %q) = %q, want %q", tc.code, tc.reason, got, tc.want)
			}
		})
	}
}

// TestStreamHubUnreachableClosesAtDeadline: with the hub unreachable
// nothing is renewed and the stream closes at its deadline.
func TestStreamHubUnreachableClosesAtDeadline(t *testing.T) {
	hub := newFakeHub(t)
	clk := clock.NewFake(t0)
	ro := newStreamRole(t, hub, clk, nil)
	hub.srv.Close()
	rec := &streamRecorder{}
	defer trackStream(ro, rec)()
	clk.Advance(9 * time.Minute)
	if c := rec.closes(); len(c) != 0 {
		t.Fatalf("closed before the deadline: %v", c)
	}
	clk.Advance(time.Minute) // 10m: the deadline
	if c := rec.closes(); len(c) != 1 || c[0] != conduit.CloseUnauthenticated {
		t.Fatalf("closes %v, want [4401] at the deadline", c)
	}
}

// TestStreamRecheckTriggers: a sweep, a revocation event and an event
// connection reconnect each re-check the stream.
func TestStreamRecheckTriggers(t *testing.T) {
	hub := newFakeHub(t)
	clk := clock.NewFake(t0)
	events := newFakeEvents()
	ro := newStreamRole(t, hub, clk, events)
	hub.setAnswer(renewAnswer("renewal", t0.Add(20*time.Minute)))
	rec := &streamRecorder{}
	defer trackStream(ro, rec)()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	ro.Start(ctx)

	clk.Advance(time.Minute) // a sweep
	if n := hub.count("streams/recheck"); n != 1 {
		t.Fatalf("sweep re-checks: %d, want 1", n)
	}
	events.reconnect()
	if n := hub.count("streams/recheck"); n != 2 {
		t.Fatalf("after a reconnect: %d re-checks, want 2", n)
	}
	events.ch <- "conduit.authz.changed"
	hub.waitCalls("streams/recheck", 3)
}

// TestStreamTargetGoneCloses4404: a re-check that finds the target gone
// closes the stream with 4404 and the target_not_found reason.
func TestStreamTargetGoneCloses4404(t *testing.T) {
	hub := newFakeHub(t)
	clk := clock.NewFake(t0)
	ro := newStreamRole(t, hub, clk, nil)
	hub.setAnswer(func(path string, body []byte) hubAnswer {
		return hubAnswer{status: http.StatusOK, body: relay.HubStreamRecheckResponse{Results: []relay.HubStreamRecheckResult{{Close: true, CloseCode: relay.CloseTargetNotFound, Reason: "target_not_found"}}}}
	})
	rec := &streamRecorder{}
	defer trackStream(ro, rec)()
	clk.Advance(8 * time.Minute)
	rec.mu.Lock()
	defer rec.mu.Unlock()
	if len(rec.closed) != 1 || rec.closed[0] != relay.CloseTargetNotFound || rec.reasons[0] != relay.ReasonTargetNotFound {
		t.Fatalf("closes %v %v, want [4404] %s", rec.closed, rec.reasons, relay.ReasonTargetNotFound)
	}
}

// TestRecheckRunsCoalesce: triggers arriving while a re-check runs leave at
// most one run pending, which starts when the running one ends.
func TestRecheckRunsCoalesce(t *testing.T) {
	hub := newFakeHub(t)
	clk := clock.NewFake(t0)
	ro := newStreamRole(t, hub, clk, nil)
	release := make(chan struct{})
	renew := renewAnswer("renewal", t0.Add(20*time.Minute))
	var first sync.Once
	hub.setAnswer(func(path string, body []byte) hubAnswer {
		first.Do(func() { <-release }) // the first run blocks at the hub
		return renew(path, body)
	})
	rec := &streamRecorder{}
	defer trackStream(ro, rec)()

	done := make(chan struct{})
	go func() {
		defer close(done)
		ro.recheckAll(context.Background(), TriggerSweep)
	}()
	hub.waitCalls("streams/recheck", 1)
	for i := 0; i < 5; i++ {
		ro.recheckAll(context.Background(), TriggerNotify) // returns at once: coalesced
	}
	close(release)
	<-done
	if n := hub.count("streams/recheck"); n != 2 {
		t.Fatalf("%d re-check runs, want 2 (the running one and one pending)", n)
	}
}

// neitherAnswer answers every stream re-check item with result, a result
// carrying neither renew nor close.
func neitherAnswer(result relay.HubStreamRecheckResult) func(string, []byte) hubAnswer {
	return func(path string, body []byte) hubAnswer {
		if path != "streams/recheck" {
			return hubAnswer{status: http.StatusOK, body: relay.HubSessionRecheckResponse{}}
		}
		var req relay.HubStreamRecheckRequest
		_ = json.Unmarshal(body, &req)
		res := make([]relay.HubStreamRecheckResult, len(req.Items))
		for i := range res {
			res[i] = result
		}
		return hubAnswer{status: http.StatusOK, body: relay.HubStreamRecheckResponse{Results: res}}
	}
}

// TestStreamRecheckUnavailableNeverExtends (B5): an unavailable re-check
// result, at the interval or on a sweep, renews nothing and never moves the
// deadline: the stream still closes at its original deadline.
func TestStreamRecheckUnavailableNeverExtends(t *testing.T) {
	hub := newFakeHub(t)
	clk := clock.NewFake(t0)
	ro := newStreamRole(t, hub, clk, nil)
	hub.setAnswer(neitherAnswer(relay.HubStreamRecheckResult{Reason: "unavailable"}))
	rec := &streamRecorder{}
	defer trackStream(ro, rec)()
	clk.Advance(8 * time.Minute) // the interval re-check
	ro.Streams.RecheckAll(context.Background(), TriggerSweep)
	if n := hub.count("streams/recheck"); n != 2 {
		t.Fatalf("%d re-checks, want 2", n)
	}
	rec.mu.Lock()
	renewed := len(rec.renewed)
	rec.mu.Unlock()
	if renewed != 0 || len(rec.closes()) != 0 {
		t.Fatalf("renewed %d, closed %v before the deadline; want nothing", renewed, rec.closes())
	}
	clk.Advance(2 * time.Minute) // 10m: the original deadline
	if c := rec.closes(); len(c) != 1 || c[0] != conduit.CloseUnauthenticated {
		t.Fatalf("closes %v, want [4401] at the original deadline", c)
	}
}

// TestStreamRecheckNeitherFieldNeverCloses (B6): a re-check result with
// neither renew nor close, after an interval re-check, a sweep and an
// event, never closes the stream before its deadline.
func TestStreamRecheckNeitherFieldNeverCloses(t *testing.T) {
	hub := newFakeHub(t)
	clk := clock.NewFake(t0)
	ro := newStreamRole(t, hub, clk, nil)
	hub.setAnswer(neitherAnswer(relay.HubStreamRecheckResult{}))
	rec := &streamRecorder{}
	defer trackStream(ro, rec)()
	clk.Advance(8 * time.Minute)
	ro.Streams.RecheckAll(context.Background(), TriggerSweep)
	ro.Streams.RecheckAll(context.Background(), TriggerNotify)
	if n := hub.count("streams/recheck"); n != 3 {
		t.Fatalf("%d re-checks, want 3", n)
	}
	clk.Advance(time.Minute + 59*time.Second)
	if c := rec.closes(); len(c) != 0 {
		t.Fatalf("closes %v before the deadline, want none", c)
	}
}

type failingRenewer struct{ err error }

func (f failingRenewer) Renew([]byte) error { return f.err }

// TestStreamRenewalLogsInfoAndCallsOnRenewed verifies that delivering a
// renewal to the target logs an INFO line and invokes OnRenewed with the
// updated authorization deadline.
func TestStreamRenewalLogsInfoAndCallsOnRenewed(t *testing.T) {
	hub := newFakeHub(t)
	clk := clock.NewFake(t0)
	var logBuf bytes.Buffer
	logger := slog.New(slog.NewTextHandler(&logBuf, &slog.HandlerOptions{Level: slog.LevelInfo}))
	ro, err := New(Config{Hub: hub.client(), Clock: clk, RecheckInterval: time.Minute, Logger: logger})
	if err != nil {
		t.Fatal(err)
	}
	wantUntil := t0.Add(20 * time.Minute)
	hub.setAnswer(renewAnswer("renewed-grant", wantUntil))
	rec := &streamRecorder{}
	var gotDeadlines []time.Time
	defer ro.Streams.Track(TrackedStream{
		UserSessionID: "user-s1",
		Target:        relay.TargetStream{SessionID: "agent-s1", StreamID: 7},
		OpenJTI:       "jti-1",
		LatestGrant:   []byte("open-grant"),
		AuthzUntil:    t0.Add(10 * time.Minute),
		Interval:      10 * time.Minute,
		Renewer:       rec,
		OnRenewed:     func(d time.Time) { gotDeadlines = append(gotDeadlines, d) },
		Close:         rec.close,
	})()

	clk.Advance(8 * time.Minute)

	if len(gotDeadlines) != 1 || !gotDeadlines[0].Equal(wantUntil) {
		t.Fatalf("OnRenewed deadlines = %v, want [%v]", gotDeadlines, wantUntil)
	}
	logged := logBuf.String()
	for _, want := range []string{
		"level=INFO",
		"Conduit relay: renewal delivered to the target",
		"session_id=user-s1",
		"target_session_id=agent-s1",
		"target_stream_id=7",
		"trigger=" + TriggerInterval,
		"authz_until=",
	} {
		if !strings.Contains(logged, want) {
			t.Fatalf("expected %q in relay log:\n%s", want, logged)
		}
	}
}

// TestStreamRenewalDeliveryFailureNoInfoOrCallback verifies that when
// delivering a renewal to the target fails, only a WARN is logged (no INFO
// delivery log) and OnRenewed is not called.
func TestStreamRenewalDeliveryFailureNoInfoOrCallback(t *testing.T) {
	hub := newFakeHub(t)
	clk := clock.NewFake(t0)
	var logBuf bytes.Buffer
	logger := slog.New(slog.NewTextHandler(&logBuf, &slog.HandlerOptions{Level: slog.LevelInfo}))
	ro, err := New(Config{Hub: hub.client(), Clock: clk, RecheckInterval: time.Minute, Logger: logger})
	if err != nil {
		t.Fatal(err)
	}
	hub.setAnswer(renewAnswer("renewed-grant", t0.Add(20*time.Minute)))
	rec := &streamRecorder{}
	called := false
	defer ro.Streams.Track(TrackedStream{
		UserSessionID: "user-s1",
		Target:        relay.TargetStream{SessionID: "agent-s1", StreamID: 7},
		OpenJTI:       "jti-1",
		LatestGrant:   []byte("open-grant"),
		AuthzUntil:    t0.Add(10 * time.Minute),
		Interval:      10 * time.Minute,
		Renewer:       failingRenewer{err: errors.New("broken pipe")},
		OnRenewed:     func(time.Time) { called = true },
		Close:         rec.close,
	})()

	clk.Advance(8 * time.Minute)

	if called {
		t.Fatal("OnRenewed should not be called when renewal delivery to target fails")
	}
	logged := logBuf.String()
	if !strings.Contains(logged, "level=WARN") || !strings.Contains(logged, "renewal not delivered to the target") {
		t.Fatalf("expected WARN delivery failure log, got:\n%s", logged)
	}
	if strings.Contains(logged, "renewal delivered to the target") {
		t.Fatalf("unexpected INFO delivery log on failure:\n%s", logged)
	}
}

// TestStreamRecheck_IntervalSerializedWithRecheckAll verifies that interval
// re-checks are serialized with RecheckAll so an interval renewal and a
// sweep/notify/resync renewal cannot run concurrently against the hub and
// interleave out of order.
func TestStreamRecheck_IntervalSerializedWithRecheckAll(t *testing.T) {
	t.Run("interval blocks RecheckAll until complete", func(t *testing.T) {
		hub := newFakeHub(t)
		clk := clock.NewFake(t0)
		ro := newStreamRole(t, hub, clk, nil)

		intervalStarted := make(chan struct{})
		releaseInterval := make(chan struct{})
		var (
			mu       sync.Mutex
			inFlight int
			maxConc  int
			reqs     []relay.HubStreamRecheckRequest
		)
		hub.setAnswer(func(path string, body []byte) hubAnswer {
			if path != "streams/recheck" {
				return hubAnswer{status: http.StatusOK, body: relay.HubSessionRecheckResponse{}}
			}
			var req relay.HubStreamRecheckRequest
			_ = json.Unmarshal(body, &req)

			mu.Lock()
			inFlight++
			if inFlight > maxConc {
				maxConc = inFlight
			}
			reqs = append(reqs, req)
			callNum := len(reqs)
			mu.Unlock()
			defer func() {
				mu.Lock()
				inFlight--
				mu.Unlock()
			}()

			if callNum == 1 {
				close(intervalStarted)
				<-releaseInterval
				return hubAnswer{status: http.StatusOK, body: relay.HubStreamRecheckResponse{
					Results: []relay.HubStreamRecheckResult{{
						Renew:        true,
						RenewalGrant: []byte("grant-12m"),
						AuthzUntil:   t0.Add(12 * time.Minute),
					}},
				}}
			}
			return hubAnswer{status: http.StatusOK, body: relay.HubStreamRecheckResponse{
				Results: []relay.HubStreamRecheckResult{{
					Renew:        true,
					RenewalGrant: []byte("grant-20m"),
					AuthzUntil:   t0.Add(20 * time.Minute),
				}},
			}}
		})

		rec := &streamRecorder{}
		defer trackStream(ro, rec)()

		intervalDone := make(chan struct{})
		go func() {
			defer close(intervalDone)
			clk.Advance(8 * time.Minute)
		}()
		<-intervalStarted

		notifyDone := make(chan struct{})
		go func() {
			defer close(notifyDone)
			ro.Streams.RecheckAll(context.Background(), TriggerNotify)
		}()

		// Wait briefly for the notify goroutine to enter recheck; if it is
		// properly serialized it must not reach the hub before interval finishes.
		// Release interval only after checking, then verify maxConc == 1 and
		// that notify observed the grant from interval.
		time.Sleep(50 * time.Millisecond)
		close(releaseInterval)
		<-intervalDone
		<-notifyDone

		mu.Lock()
		gotMaxConc := maxConc
		gotReqs := append([]relay.HubStreamRecheckRequest(nil), reqs...)
		mu.Unlock()

		if gotMaxConc != 1 {
			t.Fatalf("max concurrent stream re-checks = %d, want 1", gotMaxConc)
		}
		if len(gotReqs) != 2 {
			t.Fatalf("got %d re-check calls, want 2", len(gotReqs))
		}
		if got := string(gotReqs[1].Items[0].LatestGrant); got != "grant-12m" {
			t.Fatalf("second re-check presented LatestGrant %q, want %q", got, "grant-12m")
		}
		rec.mu.Lock()
		gotRenewals := append([][]byte(nil), rec.renewed...)
		rec.mu.Unlock()
		if len(gotRenewals) != 2 || string(gotRenewals[0]) != "grant-12m" || string(gotRenewals[1]) != "grant-20m" {
			t.Fatalf("target renewals = %q, want [grant-12m grant-20m]", gotRenewals)
		}
	})

	t.Run("RecheckAll blocks interval until complete", func(t *testing.T) {
		hub := newFakeHub(t)
		clk := clock.NewFake(t0)
		ro := newStreamRole(t, hub, clk, nil)

		notifyStarted := make(chan struct{})
		releaseNotify := make(chan struct{})
		var (
			mu       sync.Mutex
			inFlight int
			maxConc  int
			reqs     []relay.HubStreamRecheckRequest
		)
		hub.setAnswer(func(path string, body []byte) hubAnswer {
			if path != "streams/recheck" {
				return hubAnswer{status: http.StatusOK, body: relay.HubSessionRecheckResponse{}}
			}
			var req relay.HubStreamRecheckRequest
			_ = json.Unmarshal(body, &req)

			mu.Lock()
			inFlight++
			if inFlight > maxConc {
				maxConc = inFlight
			}
			reqs = append(reqs, req)
			callNum := len(reqs)
			mu.Unlock()
			defer func() {
				mu.Lock()
				inFlight--
				mu.Unlock()
			}()

			if callNum == 1 {
				close(notifyStarted)
				<-releaseNotify
				return hubAnswer{status: http.StatusOK, body: relay.HubStreamRecheckResponse{
					Results: []relay.HubStreamRecheckResult{{
						Renew:        true,
						RenewalGrant: []byte("grant-20m"),
						AuthzUntil:   t0.Add(20 * time.Minute),
					}},
				}}
			}
			return hubAnswer{status: http.StatusOK, body: relay.HubStreamRecheckResponse{
				Results: []relay.HubStreamRecheckResult{{
					Renew:        true,
					RenewalGrant: []byte("grant-12m"),
					AuthzUntil:   t0.Add(12 * time.Minute),
				}},
			}}
		})

		rec := &streamRecorder{}
		defer trackStream(ro, rec)()

		notifyDone := make(chan struct{})
		go func() {
			defer close(notifyDone)
			ro.recheckAll(context.Background(), TriggerNotify)
		}()
		<-notifyStarted

		intervalDone := make(chan struct{})
		go func() {
			defer close(intervalDone)
			clk.Advance(8 * time.Minute)
		}()

		time.Sleep(50 * time.Millisecond)
		close(releaseNotify)
		<-notifyDone
		<-intervalDone

		mu.Lock()
		gotMaxConc := maxConc
		gotReqs := append([]relay.HubStreamRecheckRequest(nil), reqs...)
		mu.Unlock()

		if gotMaxConc != 1 {
			t.Fatalf("max concurrent stream re-checks = %d, want 1", gotMaxConc)
		}
		if len(gotReqs) != 2 {
			t.Fatalf("got %d re-check calls, want 2", len(gotReqs))
		}
		if got := string(gotReqs[1].Items[0].LatestGrant); got != "grant-20m" {
			t.Fatalf("interval re-check presented LatestGrant %q, want %q", got, "grant-20m")
		}
		// The second response had an older deadline (12m < 20m) so it must not
		// overwrite LatestGrant or be forwarded to the target.
		rec.mu.Lock()
		gotRenewals := append([][]byte(nil), rec.renewed...)
		rec.mu.Unlock()
		if len(gotRenewals) != 1 || string(gotRenewals[0]) != "grant-20m" {
			t.Fatalf("target renewals = %q, want [grant-20m]", gotRenewals)
		}
	})
}

// TestStreamRecheck_StaleRenewalDoesNotOverwriteNewerGrant verifies that
// StreamScheduler.recheck keeps LatestGrant, AuthzUntil, and renewedFrom
// monotonic: a renewal whose AuthzUntil is older than or equal to the stream's
// current AuthzUntil is neither applied nor forwarded to the target.
func TestStreamRecheck_StaleRenewalDoesNotOverwriteNewerGrant(t *testing.T) {
	hub := newFakeHub(t)
	clk := clock.NewFake(t0)
	ro := newStreamRole(t, hub, clk, nil)
	rec := &streamRecorder{}
	var onRenewedCalls []time.Time
	defer ro.Streams.Track(TrackedStream{
		UserSessionID: "user-s1",
		Target:        relay.TargetStream{SessionID: "agent-s1", StreamID: 7},
		OpenJTI:       "jti-1",
		LatestGrant:   []byte("open-grant"),
		AuthzUntil:    t0.Add(10 * time.Minute),
		Interval:      10 * time.Minute,
		Renewer:       rec,
		OnRenewed:     func(d time.Time) { onRenewedCalls = append(onRenewedCalls, d) },
		Close:         rec.close,
	})()

	// Advance to T+5m and apply a newer grant (T+20m).
	clk.Advance(5 * time.Minute)
	hub.setAnswer(renewAnswer("grant-20m", t0.Add(20*time.Minute)))
	ro.Streams.RecheckAll(context.Background(), TriggerNotify)

	// Advance to T+6m and receive an older grant (T+12m) and an equal grant (T+20m).
	clk.Advance(time.Minute)
	hub.setAnswer(renewAnswer("grant-12m", t0.Add(12*time.Minute)))
	ro.Streams.RecheckAll(context.Background(), TriggerSweep)

	hub.setAnswer(renewAnswer("grant-20m-dup", t0.Add(20*time.Minute)))
	ro.Streams.RecheckAll(context.Background(), TriggerSweep)

	// Verify state stayed monotonic: LatestGrant is still "grant-20m",
	// AuthzUntil is still T+20m, and renewedFrom was not reset to T+6m.
	ro.Streams.mu.Lock()
	var st *trackedStream
	for s := range ro.Streams.streams {
		st = s
	}
	ro.Streams.mu.Unlock()
	if st == nil {
		t.Fatal("tracked stream missing")
	}
	st.mu.Lock()
	gotGrant := string(st.LatestGrant)
	gotUntil := st.AuthzUntil
	gotRenewedFrom := st.renewedFrom
	st.mu.Unlock()

	if gotGrant != "grant-20m" {
		t.Fatalf("LatestGrant = %q, want %q", gotGrant, "grant-20m")
	}
	if !gotUntil.Equal(t0.Add(20 * time.Minute)) {
		t.Fatalf("AuthzUntil = %v, want %v", gotUntil, t0.Add(20*time.Minute))
	}
	if !gotRenewedFrom.Equal(t0.Add(5 * time.Minute)) {
		t.Fatalf("renewedFrom = %v, want %v (must not reset on stale renewal)", gotRenewedFrom, t0.Add(5*time.Minute))
	}

	rec.mu.Lock()
	gotRenewals := append([][]byte(nil), rec.renewed...)
	rec.mu.Unlock()
	if len(gotRenewals) != 1 || string(gotRenewals[0]) != "grant-20m" {
		t.Fatalf("target renewals = %q, want only [grant-20m]", gotRenewals)
	}
	if len(onRenewedCalls) != 1 || !onRenewedCalls[0].Equal(t0.Add(20*time.Minute)) {
		t.Fatalf("OnRenewed calls = %v, want [%v]", onRenewedCalls, t0.Add(20*time.Minute))
	}

	// Next interval re-check should fire at T+5m + 8m = T+13m (not T+6m + 8m = T+14m)
	// and present "grant-20m".
	beforeCount := hub.count("streams/recheck")
	clk.Advance(7 * time.Minute) // T+6m -> T+13m
	if n := hub.count("streams/recheck"); n != beforeCount+1 {
		t.Fatalf("re-checks at T+13m = %d, want %d (renewedFrom must remain T+5m)", n, beforeCount+1)
	}
	var req relay.HubStreamRecheckRequest
	hub.last("streams/recheck", &req)
	if got := string(req.Items[0].LatestGrant); got != "grant-20m" {
		t.Fatalf("next re-check presented LatestGrant %q, want %q", got, "grant-20m")
	}
}
