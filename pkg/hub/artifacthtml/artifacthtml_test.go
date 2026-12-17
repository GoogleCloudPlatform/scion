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

package artifacthtml

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/artifacts"
	"github.com/GoogleCloudPlatform/scion/pkg/config"
)

func TestFormatOwnerNoticeTextNeverClaimsNewVersion(t *testing.T) {
	artID := "11111111-1111-1111-1111-111111111111"
	cid := "22222222-2222-2222-2222-222222222222"

	agentText := FormatOwnerNoticeText(artID, 3, []string{cid}, "Ada Lovelace", true)
	if !strings.Contains(agentText, "scion artifact comments --html scion://artifact/"+artID+"@3 --comment "+cid) {
		t.Fatalf("agent notice missing CLI retrieval hint: %s", agentText)
	}
	if !strings.Contains(agentText, "no new version was published") {
		t.Fatalf("agent notice should clarify no new version was published: %s", agentText)
	}

	userText := FormatOwnerNoticeText(artID, 3, []string{cid}, "Ada Lovelace", false)
	if !strings.Contains(userText, "Ada Lovelace posted 1 comment on HTML artifact "+artID+" (v3).") {
		t.Fatalf("unexpected user notice: %s", userText)
	}
}

func TestServeChangesImmediateGapLocalSignalAndRevocation(t *testing.T) {
	coord := NewCoordinator(NoticeDeps{})
	coord.SetIntervals(20*time.Millisecond, 30*time.Millisecond)

	var curRev atomic.Int64
	curRev.Store(2)
	var curSeq atomic.Int64
	curSeq.Store(1)
	var allowed atomic.Bool
	allowed.Store(true)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	req := httptest.NewRequest(http.MethodGet, "/api/v1/artifacts/a1/html-discussion/changes?after=1", nil).WithContext(ctx)
	rec := httptest.NewRecorder()

	done := make(chan struct{})
	go func() {
		defer close(done)
		coord.ServeChanges(rec, req, artifacts.HTMLChangesStreamRequest{
			Artifact:      &artifacts.Artifact{ID: "a1"},
			AfterRevision: 1,
			InitialRev:    2,
			InitialSeq:    1,
			Reauthorize: func(context.Context) (bool, error) {
				return allowed.Load(), nil
			},
			ReadRevision: func(context.Context) (int64, int, error) {
				return curRev.Load(), int(curSeq.Load()), nil
			},
		})
	}()

	time.Sleep(30 * time.Millisecond)
	curRev.Store(3)
	coord.NotifyArtifact("a1")

	time.Sleep(30 * time.Millisecond)
	allowed.Store(false)

	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("ServeChanges did not exit after revocation")
	}

	body := rec.Body.String()
	if !strings.Contains(body, "event: init\ndata: {\"revision\":2,\"currentSeq\":1}") {
		t.Fatalf("missing init event in SSE body:\n%s", body)
	}
	if !strings.Contains(body, "event: revision\ndata: {\"revision\":2,\"currentSeq\":1}") {
		t.Fatalf("missing gap-closing revision 2 in SSE body:\n%s", body)
	}
	if !strings.Contains(body, "event: revision\ndata: {\"revision\":3,\"currentSeq\":1}") {
		t.Fatalf("missing local-commit revision 3 in SSE body:\n%s", body)
	}
	if !strings.Contains(body, "event: revoked\n") {
		t.Fatalf("missing revoked event in SSE body:\n%s", body)
	}
}

// fakeNoticeStore implements only the artifacts.Store methods used by
// DrainNotices and deliverOne so notice retry, lease-expiry, and authorization
// branches can be tested deterministically without external state.
type fakeNoticeStore struct {
	artifacts.Store
	mu          sync.Mutex
	artifacts   map[string]*artifacts.Artifact
	notices     map[string]*artifacts.HTMLNotice
	leaseSeq    int
	completions []noticeCompletion
}

type noticeCompletion struct {
	deliveryID  string
	finalState  string
	nextAttempt *time.Time
}

func newFakeNoticeStore() *fakeNoticeStore {
	return &fakeNoticeStore{
		artifacts: map[string]*artifacts.Artifact{},
		notices:   map[string]*artifacts.HTMLNotice{},
	}
}

func (f *fakeNoticeStore) GetArtifact(_ context.Context, id string) (*artifacts.Artifact, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	a, ok := f.artifacts[id]
	if !ok {
		return nil, artifacts.ErrNotFound
	}
	cp := *a
	return &cp, nil
}

func (f *fakeNoticeStore) ClaimDueHTMLNotices(_ context.Context, now time.Time, leaseDuration time.Duration, limit int) ([]artifacts.HTMLNotice, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []artifacts.HTMLNotice
	for _, n := range f.notices {
		if len(out) >= limit {
			break
		}
		if !n.ExpiresAt.After(now) {
			continue
		}
		duePending := n.State == artifacts.HTMLNoticeStatePending && !n.NextAttemptAt.After(now)
		dueExpiredLease := n.State == artifacts.HTMLNoticeStateClaimed && n.LeaseExpires != nil && !n.LeaseExpires.After(now)
		if !duePending && !dueExpiredLease {
			continue
		}
		f.leaseSeq++
		n.State = artifacts.HTMLNoticeStateClaimed
		n.AttemptCount++
		n.LeaseToken = "lease-" + strings.Repeat("x", f.leaseSeq)
		exp := now.Add(leaseDuration)
		n.LeaseExpires = &exp
		cp := *n
		out = append(out, cp)
	}
	return out, nil
}

func (f *fakeNoticeStore) CompleteHTMLNotice(_ context.Context, deliveryID, leaseToken, finalState string, nextAttempt *time.Time) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	n, ok := f.notices[deliveryID]
	if !ok || n.State != artifacts.HTMLNoticeStateClaimed || n.LeaseToken != leaseToken {
		return nil
	}
	n.State = finalState
	if nextAttempt != nil {
		t := *nextAttempt
		n.NextAttemptAt = t
	}
	n.LeaseToken = ""
	n.LeaseExpires = nil
	f.completions = append(f.completions, noticeCompletion{
		deliveryID:  deliveryID,
		finalState:  finalState,
		nextAttempt: nextAttempt,
	})
	return nil
}

func (f *fakeNoticeStore) stateOf(id string) string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.notices[id].State
}

func (f *fakeNoticeStore) attemptsOf(id string) int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.notices[id].AttemptCount
}

func seedNotice(st *fakeNoticeStore, id, artID, actorKind, actorRef, recipKind, recipRef string, now time.Time) *artifacts.HTMLNotice {
	n := &artifacts.HTMLNotice{
		DeliveryID:    id,
		OperationID:   "op-" + id,
		ArtifactID:    artID,
		ActorKind:     actorKind,
		ActorRef:      actorRef,
		RecipientKind: recipKind,
		RecipientRef:  recipRef,
		CommentIDs:    []string{"c-1"},
		ViewedSeq:     1,
		State:         artifacts.HTMLNoticeStatePending,
		AttemptCount:  0,
		NextAttemptAt: now,
		CreatedAt:     now,
		ExpiresAt:     now.Add(24 * time.Hour),
	}
	st.mu.Lock()
	st.notices[id] = n
	st.mu.Unlock()
	return n
}

func TestDeliverOneAuthorizationAndRetryTransitions(t *testing.T) {
	ctx := context.Background()
	t0 := time.Date(2026, 12, 16, 0, 0, 0, 0, time.UTC)

	// 1. Permitted delivery succeeds first so subsequent denials are non-vacuous.
	t.Run("permitted-delivery", func(t *testing.T) {
		st := newFakeNoticeStore()
		st.artifacts["a1"] = &artifacts.Artifact{ID: "a1"}
		seedNotice(st, "n1", "a1", artifacts.PrincipalKindUser, "u-rev", artifacts.PrincipalKindAgent, "ag-owner", t0)

		var delivered []OwnerNoticePayload
		coord := NewCoordinator(NoticeDeps{
			ArtifactStore:    func() artifacts.Store { return st },
			FeatureEnabled:   func() bool { return true },
			CanRecipientRead: func(context.Context, string, string, string) (bool, error) { return true, nil },
			ActorLabel:       func(context.Context, string, string) string { return "Ada" },
			DeliverAgentNotice: func(_ context.Context, p OwnerNoticePayload) error {
				delivered = append(delivered, p)
				return nil
			},
		})
		coord.SetClock(func() time.Time { return t0 })
		coord.DrainNotices(ctx)

		if len(delivered) != 1 || delivered[0].RecipientRef != "ag-owner" {
			t.Fatalf("delivered = %+v, want 1 delivery to ag-owner", delivered)
		}
		if got := st.stateOf("n1"); got != artifacts.HTMLNoticeStateDelivered {
			t.Fatalf("notice state = %q, want delivered", got)
		}
	})

	// 2. Self-actor -> suppressed without calling deliver.
	t.Run("self-actor-suppressed", func(t *testing.T) {
		st := newFakeNoticeStore()
		st.artifacts["a1"] = &artifacts.Artifact{ID: "a1"}
		seedNotice(st, "n1", "a1", artifacts.PrincipalKindAgent, "ag-owner", artifacts.PrincipalKindAgent, "ag-owner", t0)

		called := false
		coord := NewCoordinator(NoticeDeps{
			ArtifactStore:    func() artifacts.Store { return st },
			FeatureEnabled:   func() bool { return true },
			CanRecipientRead: func(context.Context, string, string, string) (bool, error) { return true, nil },
			DeliverAgentNotice: func(context.Context, OwnerNoticePayload) error {
				called = true
				return nil
			},
		})
		coord.SetClock(func() time.Time { return t0 })
		coord.DrainNotices(ctx)
		if called || st.stateOf("n1") != artifacts.HTMLNoticeStateSuppressed {
			t.Fatalf("called=%v state=%q, want false/suppressed", called, st.stateOf("n1"))
		}
	})

	// 3. Deleted artifact -> suppressed.
	t.Run("deleted-artifact-suppressed", func(t *testing.T) {
		st := newFakeNoticeStore()
		del := t0.Add(-time.Minute)
		st.artifacts["a1"] = &artifacts.Artifact{ID: "a1", DeletedAt: &del}
		seedNotice(st, "n1", "a1", artifacts.PrincipalKindUser, "u-rev", artifacts.PrincipalKindUser, "u-owner", t0)

		called := false
		coord := NewCoordinator(NoticeDeps{
			ArtifactStore:    func() artifacts.Store { return st },
			FeatureEnabled:   func() bool { return true },
			CanRecipientRead: func(context.Context, string, string, string) (bool, error) { return true, nil },
			DeliverUserNotice: func(context.Context, OwnerNoticePayload) error {
				called = true
				return nil
			},
		})
		coord.SetClock(func() time.Time { return t0 })
		coord.DrainNotices(ctx)
		if called || st.stateOf("n1") != artifacts.HTMLNoticeStateSuppressed {
			t.Fatalf("called=%v state=%q, want false/suppressed", called, st.stateOf("n1"))
		}
	})

	// 4. CanRecipientRead == false -> suppressed.
	t.Run("recipient-cannot-read-suppressed", func(t *testing.T) {
		st := newFakeNoticeStore()
		st.artifacts["a1"] = &artifacts.Artifact{ID: "a1"}
		seedNotice(st, "n1", "a1", artifacts.PrincipalKindUser, "u-rev", artifacts.PrincipalKindUser, "u-owner", t0)

		called := false
		coord := NewCoordinator(NoticeDeps{
			ArtifactStore:    func() artifacts.Store { return st },
			FeatureEnabled:   func() bool { return true },
			CanRecipientRead: func(context.Context, string, string, string) (bool, error) { return false, nil },
			DeliverUserNotice: func(context.Context, OwnerNoticePayload) error {
				called = true
				return nil
			},
		})
		coord.SetClock(func() time.Time { return t0 })
		coord.DrainNotices(ctx)
		if called || st.stateOf("n1") != artifacts.HTMLNoticeStateSuppressed {
			t.Fatalf("called=%v state=%q, want false/suppressed", called, st.stateOf("n1"))
		}
	})

	// 5. Feature disabled -> stays pending, no delivery.
	t.Run("feature-off-stays-pending", func(t *testing.T) {
		st := newFakeNoticeStore()
		st.artifacts["a1"] = &artifacts.Artifact{ID: "a1"}
		seedNotice(st, "n1", "a1", artifacts.PrincipalKindUser, "u-rev", artifacts.PrincipalKindUser, "u-owner", t0)

		called := false
		coord := NewCoordinator(NoticeDeps{
			ArtifactStore:    func() artifacts.Store { return st },
			FeatureEnabled:   func() bool { return false },
			CanRecipientRead: func(context.Context, string, string, string) (bool, error) { return true, nil },
			DeliverUserNotice: func(context.Context, OwnerNoticePayload) error {
				called = true
				return nil
			},
		})
		coord.SetClock(func() time.Time { return t0 })
		coord.DrainNotices(ctx)
		if called || st.stateOf("n1") != artifacts.HTMLNoticeStatePending {
			t.Fatalf("called=%v state=%q, want false/pending", called, st.stateOf("n1"))
		}
	})

	// 6. ErrNoticeSuppressed -> suppressed.
	t.Run("err-notice-suppressed", func(t *testing.T) {
		st := newFakeNoticeStore()
		st.artifacts["a1"] = &artifacts.Artifact{ID: "a1"}
		seedNotice(st, "n1", "a1", artifacts.PrincipalKindUser, "u-rev", artifacts.PrincipalKindAgent, "ag-owner", t0)

		coord := NewCoordinator(NoticeDeps{
			ArtifactStore:    func() artifacts.Store { return st },
			FeatureEnabled:   func() bool { return true },
			CanRecipientRead: func(context.Context, string, string, string) (bool, error) { return true, nil },
			DeliverAgentNotice: func(context.Context, OwnerNoticePayload) error {
				return ErrNoticeSuppressed
			},
		})
		coord.SetClock(func() time.Time { return t0 })
		coord.DrainNotices(ctx)
		if got := st.stateOf("n1"); got != artifacts.HTMLNoticeStateSuppressed {
			t.Fatalf("state = %q, want suppressed", got)
		}
	})

	// 7. Transient error -> backoff retries up to 5 attempts, then failed.
	t.Run("transient-error-backoff-then-failed", func(t *testing.T) {
		st := newFakeNoticeStore()
		st.artifacts["a1"] = &artifacts.Artifact{ID: "a1"}
		seedNotice(st, "n1", "a1", artifacts.PrincipalKindUser, "u-rev", artifacts.PrincipalKindAgent, "ag-owner", t0)

		cur := t0
		coord := NewCoordinator(NoticeDeps{
			ArtifactStore:    func() artifacts.Store { return st },
			FeatureEnabled:   func() bool { return true },
			CanRecipientRead: func(context.Context, string, string, string) (bool, error) { return true, nil },
			DeliverAgentNotice: func(context.Context, OwnerNoticePayload) error {
				return errors.New("broker unavailable")
			},
		})
		coord.SetClock(func() time.Time { return cur })

		for attempt := 1; attempt <= noticeMaxAttempts; attempt++ {
			coord.DrainNotices(ctx)
			if got := st.attemptsOf("n1"); got != attempt {
				t.Fatalf("attempt %d: attempts=%d", attempt, got)
			}
			if attempt < noticeMaxAttempts {
				if got := st.stateOf("n1"); got != artifacts.HTMLNoticeStatePending {
					t.Fatalf("attempt %d: state=%q, want pending", attempt, got)
				}
				cur = cur.Add(5 * time.Minute)
			} else {
				if got := st.stateOf("n1"); got != artifacts.HTMLNoticeStateFailed {
					t.Fatalf("final attempt %d: state=%q, want failed", attempt, got)
				}
			}
		}
	})
}

func TestStartNoticeWorkerRedeliversAfterTransientFailureAndExpiredLease(t *testing.T) {
	t0 := time.Date(2026, 12, 16, 1, 0, 0, 0, time.UTC)

	t.Run("transient-failure-redelivered-without-new-commit", func(t *testing.T) {
		st := newFakeNoticeStore()
		st.artifacts["a1"] = &artifacts.Artifact{ID: "a1"}
		seedNotice(st, "n-retry", "a1", artifacts.PrincipalKindUser, "u-rev", artifacts.PrincipalKindAgent, "ag-owner", t0)

		var mu sync.Mutex
		cur := t0
		var calls atomic.Int32
		deliveredCh := make(chan struct{}, 1)

		coord := NewCoordinator(NoticeDeps{
			ArtifactStore:    func() artifacts.Store { return st },
			FeatureEnabled:   func() bool { return true },
			CanRecipientRead: func(context.Context, string, string, string) (bool, error) { return true, nil },
			DeliverAgentNotice: func(context.Context, OwnerNoticePayload) error {
				if calls.Add(1) == 1 {
					return errors.New("transient broker timeout")
				}
				select {
				case deliveredCh <- struct{}{}:
				default:
				}
				return nil
			},
		})
		coord.SetClock(func() time.Time {
			mu.Lock()
			defer mu.Unlock()
			return cur
		})

		wctx, cancel := context.WithCancel(context.Background())
		done := coord.StartNoticeWorker(wctx, 15*time.Millisecond)
		defer func() {
			cancel()
			<-done
		}()

		// Wait for initial startup drain (attempt 1 fails transiently).
		deadline := time.Now().Add(2 * time.Second)
		for time.Now().Before(deadline) && calls.Load() < 1 {
			time.Sleep(5 * time.Millisecond)
		}
		if calls.Load() != 1 || st.stateOf("n-retry") != artifacts.HTMLNoticeStatePending {
			t.Fatalf("after first attempt: calls=%d state=%q, want 1/pending", calls.Load(), st.stateOf("n-retry"))
		}

		// Advance clock past backoff without any new commit; periodic worker must redeliver.
		mu.Lock()
		cur = t0.Add(2 * time.Minute)
		mu.Unlock()

		select {
		case <-deliveredCh:
		case <-time.After(2 * time.Second):
			t.Fatal("worker did not redeliver after backoff elapsed")
		}
		deadline = time.Now().Add(2 * time.Second)
		for time.Now().Before(deadline) && st.stateOf("n-retry") != artifacts.HTMLNoticeStateDelivered {
			time.Sleep(5 * time.Millisecond)
		}
		if st.stateOf("n-retry") != artifacts.HTMLNoticeStateDelivered {
			t.Fatalf("state = %q, want delivered", st.stateOf("n-retry"))
		}
	})

	t.Run("expired-claimed-lease-reclaimed-and-delivered", func(t *testing.T) {
		st := newFakeNoticeStore()
		st.artifacts["a1"] = &artifacts.Artifact{ID: "a1"}
		n := seedNotice(st, "n-lease", "a1", artifacts.PrincipalKindUser, "u-rev", artifacts.PrincipalKindUser, "u-owner", t0)
		// Simulate a crashed worker that left the row claimed with an expired lease.
		expiredAt := t0.Add(-1 * time.Second)
		n.State = artifacts.HTMLNoticeStateClaimed
		n.AttemptCount = 1
		n.LeaseToken = "dead-worker-lease"
		n.LeaseExpires = &expiredAt

		deliveredCh := make(chan struct{}, 1)
		coord := NewCoordinator(NoticeDeps{
			ArtifactStore:    func() artifacts.Store { return st },
			FeatureEnabled:   func() bool { return true },
			CanRecipientRead: func(context.Context, string, string, string) (bool, error) { return true, nil },
			DeliverUserNotice: func(context.Context, OwnerNoticePayload) error {
				select {
				case deliveredCh <- struct{}{}:
				default:
				}
				return nil
			},
		})
		coord.SetClock(func() time.Time { return t0 })

		wctx, cancel := context.WithCancel(context.Background())
		done := coord.StartNoticeWorker(wctx, 15*time.Millisecond)
		defer func() {
			cancel()
			<-done
		}()

		select {
		case <-deliveredCh:
		case <-time.After(2 * time.Second):
			t.Fatal("worker did not reclaim and deliver expired lease")
		}
		deadline := time.Now().Add(2 * time.Second)
		for time.Now().Before(deadline) && st.stateOf("n-lease") != artifacts.HTMLNoticeStateDelivered {
			time.Sleep(5 * time.Millisecond)
		}
		if st.stateOf("n-lease") != artifacts.HTMLNoticeStateDelivered || st.attemptsOf("n-lease") != 2 {
			t.Fatalf("state=%q attempts=%d, want delivered/2", st.stateOf("n-lease"), st.attemptsOf("n-lease"))
		}
	})
}

func TestServeChangesMaxConnectionAgeJitterAndPerPrincipalCap(t *testing.T) {
	t.Run("closes at configured short max age and allows clean reconnect", func(t *testing.T) {
		coord := NewCoordinator(NoticeDeps{
			MaxConnectionAge: func() time.Duration { return 60 * time.Millisecond },
		})
		coord.SetIntervals(500*time.Millisecond, 500*time.Millisecond)

		runOnce := func(afterRev int64) (string, time.Duration) {
			ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
			defer cancel()
			req := httptest.NewRequest(http.MethodGet, "/api/v1/artifacts/art-age/html-discussion/changes", nil).WithContext(ctx)
			rec := httptest.NewRecorder()
			start := time.Now()
			coord.ServeChanges(rec, req, artifacts.HTMLChangesStreamRequest{
				Artifact:      &artifacts.Artifact{ID: "art-age"},
				PrincipalKey:  "user:age-test",
				AfterRevision: afterRev,
				InitialRev:    afterRev,
				InitialSeq:    1,
				Reauthorize:   func(context.Context) (bool, error) { return true, nil },
				ReadRevision:  func(context.Context) (int64, int, error) { return afterRev, 1, nil },
			})
			elapsed := time.Since(start)
			if rec.Code != http.StatusOK {
				t.Fatalf("status = %d, want 200", rec.Code)
			}
			if got := rec.Header().Get("Cache-Control"); got != "private, no-store" {
				t.Fatalf("Cache-Control = %q, want private, no-store", got)
			}
			return rec.Body.String(), elapsed
		}

		body1, elapsed1 := runOnce(2)
		if elapsed1 < 40*time.Millisecond || elapsed1 > 1*time.Second {
			t.Fatalf("stream 1 elapsed = %v, expected around 60ms", elapsed1)
		}
		if !strings.Contains(body1, "event: reconnect") {
			t.Fatalf("stream 1 missing reconnect event: %s", body1)
		}

		// Reconnecting after max-age close succeeds cleanly and sees init.
		body2, _ := runOnce(2)
		if !strings.Contains(body2, "event: init") || !strings.Contains(body2, "event: reconnect") {
			t.Fatalf("reconnected stream missing expected events: %s", body2)
		}
	})

	t.Run("draws jittered max age fresh per stream", func(t *testing.T) {
		jitterSamples := []float64{0.0, 1.0}
		var idx atomic.Int32
		var observed []time.Duration
		var obsMu sync.Mutex

		coord := NewCoordinator(NoticeDeps{
			MaxConnectionAge: func() time.Duration {
				i := int(idx.Add(1) - 1)
				u := jitterSamples[i%len(jitterSamples)]
				d := config.JitterLifetime(100*time.Millisecond, 1, u)
				obsMu.Lock()
				observed = append(observed, d)
				obsMu.Unlock()
				return d
			},
		})
		coord.SetIntervals(500*time.Millisecond, 500*time.Millisecond)

		openShort := func() {
			ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
			defer cancel()
			req := httptest.NewRequest(http.MethodGet, "/api/v1/artifacts/art-jit/html-discussion/changes", nil).WithContext(ctx)
			rec := httptest.NewRecorder()
			coord.ServeChanges(rec, req, artifacts.HTMLChangesStreamRequest{
				Artifact:     &artifacts.Artifact{ID: "art-jit"},
				PrincipalKey: "user:jit-test",
				InitialRev:   1,
				InitialSeq:   1,
				Reauthorize:  func(context.Context) (bool, error) { return true, nil },
				ReadRevision: func(context.Context) (int64, int, error) { return 1, 1, nil },
			})
		}
		openShort()
		openShort()

		obsMu.Lock()
		defer obsMu.Unlock()
		if len(observed) != 2 {
			t.Fatalf("expected 2 drawn ages, got %d", len(observed))
		}
		if observed[0] == observed[1] {
			t.Fatalf("expected distinct jittered ages, both were %v", observed[0])
		}
		if observed[0] != 80*time.Millisecond || observed[1] != 120*time.Millisecond {
			t.Fatalf("observed ages = %v, want [80ms 120ms]", observed)
		}
	})

	t.Run("enforces 6 concurrent streams per principal and releases on disconnect", func(t *testing.T) {
		coord := NewCoordinator(NoticeDeps{
			MaxConnectionAge: func() time.Duration { return 30 * time.Second },
		})
		coord.SetIntervals(500*time.Millisecond, 500*time.Millisecond)

		cancels := make([]context.CancelFunc, 0, MaxStreamsPerPrincipal)
		dones := make([]chan struct{}, 0, MaxStreamsPerPrincipal)
		started := make(chan struct{}, MaxStreamsPerPrincipal)

		for i := 0; i < MaxStreamsPerPrincipal; i++ {
			ctx, cancel := context.WithCancel(context.Background())
			cancels = append(cancels, cancel)
			done := make(chan struct{})
			dones = append(dones, done)
			go func() {
				defer close(done)
				req := httptest.NewRequest(http.MethodGet, "/api/v1/artifacts/art-cap/html-discussion/changes", nil).WithContext(ctx)
				rec := httptest.NewRecorder()
				started <- struct{}{}
				coord.ServeChanges(rec, req, artifacts.HTMLChangesStreamRequest{
					Artifact:     &artifacts.Artifact{ID: "art-cap"},
					PrincipalKey: "user:cap-test",
					InitialRev:   1,
					InitialSeq:   1,
					Reauthorize:  func(context.Context) (bool, error) { return true, nil },
					ReadRevision: func(context.Context) (int64, int, error) { return 1, 1, nil },
				})
			}()
		}
		defer func() {
			for _, c := range cancels {
				c()
			}
			for _, d := range dones {
				<-d
			}
		}()

		for i := 0; i < MaxStreamsPerPrincipal; i++ {
			<-started
		}
		deadline := time.Now().Add(2 * time.Second)
		for time.Now().Before(deadline) {
			coord.mu.Lock()
			n := coord.principalStreams["user:cap-test"]
			coord.mu.Unlock()
			if n == MaxStreamsPerPrincipal {
				break
			}
			time.Sleep(5 * time.Millisecond)
		}

		// 7th concurrent stream for the same principal must be rejected with 429.
		rec7 := httptest.NewRecorder()
		req7 := httptest.NewRequest(http.MethodGet, "/api/v1/artifacts/art-cap/html-discussion/changes", nil)
		coord.ServeChanges(rec7, req7, artifacts.HTMLChangesStreamRequest{
			Artifact:     &artifacts.Artifact{ID: "art-cap"},
			PrincipalKey: "user:cap-test",
		})
		if rec7.Code != http.StatusTooManyRequests {
			t.Fatalf("7th concurrent stream status = %d, want 429 (body: %s)", rec7.Code, rec7.Body.String())
		}
		if got := rec7.Header().Get("Cache-Control"); got != "private, no-store" {
			t.Fatalf("429 Cache-Control = %q, want private, no-store", got)
		}

		// Disconnect one stream and verify the slot is released so a new stream connects.
		cancels[0]()
		<-dones[0]

		ctx8, cancel8 := context.WithTimeout(context.Background(), 50*time.Millisecond)
		defer cancel8()
		rec8 := httptest.NewRecorder()
		req8 := httptest.NewRequest(http.MethodGet, "/api/v1/artifacts/art-cap/html-discussion/changes", nil).WithContext(ctx8)
		coord.ServeChanges(rec8, req8, artifacts.HTMLChangesStreamRequest{
			Artifact:     &artifacts.Artifact{ID: "art-cap"},
			PrincipalKey: "user:cap-test",
			InitialRev:   1,
			InitialSeq:   1,
			Reauthorize:  func(context.Context) (bool, error) { return true, nil },
			ReadRevision: func(context.Context) (int64, int, error) { return 1, 1, nil },
		})
		if rec8.Code != http.StatusOK {
			t.Fatalf("stream after release status = %d, want 200 (body: %s)", rec8.Code, rec8.Body.String())
		}
	})
}

func TestFormatNoticeTextAndOwnerVsMentionFlag(t *testing.T) {
	ctx := context.Background()
	t0 := time.Date(2026, 12, 16, 0, 0, 0, 0, time.UTC)

	st := newFakeNoticeStore()
	st.artifacts["a1"] = &artifacts.Artifact{
		ID:        "a1",
		OwnerKind: artifacts.PrincipalKindAgent,
		OwnerRef:  "ag-owner",
	}
	seedNotice(st, "n-owner", "a1", artifacts.PrincipalKindUser, "u-rev", artifacts.PrincipalKindAgent, "ag-owner", t0)
	seedNotice(st, "n-mention", "a1", artifacts.PrincipalKindUser, "u-rev", artifacts.PrincipalKindAgent, "ag-helper", t0)

	byRecipient := map[string]OwnerNoticePayload{}
	coord := NewCoordinator(NoticeDeps{
		ArtifactStore:    func() artifacts.Store { return st },
		FeatureEnabled:   func() bool { return true },
		CanRecipientRead: func(context.Context, string, string, string) (bool, error) { return true, nil },
		ActorLabel:       func(context.Context, string, string) string { return "Ada" },
		DeliverAgentNotice: func(_ context.Context, p OwnerNoticePayload) error {
			byRecipient[p.RecipientRef] = p
			return nil
		},
	})
	coord.SetClock(func() time.Time { return t0 })
	coord.DrainNotices(ctx)

	ownerP, ok := byRecipient["ag-owner"]
	if !ok || !ownerP.IsOwner {
		t.Fatalf("owner payload = (%+v, %v), want IsOwner=true", ownerP, ok)
	}
	if !strings.Contains(ownerP.MessageText, "posted 1 comment") || !strings.Contains(ownerP.MessageText, "--comment c-1") {
		t.Fatalf("unexpected owner message text: %q", ownerP.MessageText)
	}

	mentionP, ok := byRecipient["ag-helper"]
	if !ok || mentionP.IsOwner {
		t.Fatalf("mention payload = (%+v, %v), want IsOwner=false", mentionP, ok)
	}
	if !strings.Contains(mentionP.MessageText, "mentioned you in 1 comment") || !strings.Contains(mentionP.MessageText, "--comment c-1") {
		t.Fatalf("unexpected mention message text: %q", mentionP.MessageText)
	}
}

func TestServeChangesIdlePollDoesNotReauthorizeEveryTick(t *testing.T) {
	coord := NewCoordinator(NoticeDeps{})
	// Fast poll interval (10ms), slow reauth interval (120ms): idle poll ticks
	// must NOT call Reauthorize while revision/currentSeq are unchanged.
	coord.SetIntervals(10*time.Millisecond, 120*time.Millisecond)

	var pollReads atomic.Int64
	var reauthCalls atomic.Int64

	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Millisecond)
	defer cancel()

	req := httptest.NewRequest(http.MethodGet, "/api/v1/artifacts/a-idle/html-discussion/changes?after=1", nil).WithContext(ctx)
	rec := httptest.NewRecorder()
	coord.ServeChanges(rec, req, artifacts.HTMLChangesStreamRequest{
		Artifact:      &artifacts.Artifact{ID: "a-idle"},
		PrincipalKey:  "user:idle-check",
		AfterRevision: 1,
		InitialRev:    1,
		InitialSeq:    1,
		Reauthorize: func(context.Context) (bool, error) {
			reauthCalls.Add(1)
			return true, nil
		},
		ReadRevision: func(context.Context) (int64, int, error) {
			pollReads.Add(1)
			return 1, 1, nil
		},
	})

	if pollReads.Load() < 3 {
		t.Fatalf("expected at least 3 idle poll reads, got %d", pollReads.Load())
	}
	if reauthCalls.Load() != 0 {
		t.Fatalf("expected 0 Reauthorize calls on idle poll ticks before reauth interval, got %d", reauthCalls.Load())
	}
}
