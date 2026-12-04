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

package bridge

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/a2aproject/a2a-go/v2/a2a"

	"github.com/GoogleCloudPlatform/scion/extras/scion-a2a-bridge/internal/state"
	"github.com/GoogleCloudPlatform/scion/pkg/messages"
)

// sharedTestReplyWaitStore is a deterministic in-memory replyWaitLeaseStore
// shared between two standalone-style Bridge instances in unit tests. It
// enforces the exact same semantics as PostgresTaskStore's a2a_reply_waits
// table: hashed key, atomic CAS acquire on expiry, holder-checked heartbeat,
// holder-checked release, and fail-closed validation.
type sharedTestReplyWaitStore struct {
	mu           sync.Mutex
	now          time.Time
	leases       map[string]testReplyWaitLease
	acquireErr   error
	heartbeatErr error
	releaseErr   error
}

type testReplyWaitLease struct {
	holder    string
	taskID    string
	expiresAt time.Time
}

func newSharedTestReplyWaitStore() *sharedTestReplyWaitStore {
	return &sharedTestReplyWaitStore{
		now:    time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC),
		leases: make(map[string]testReplyWaitLease),
	}
}

func (s *sharedTestReplyWaitStore) advance(d time.Duration) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.now = s.now.Add(d)
}

func (s *sharedTestReplyWaitStore) setAcquireErr(err error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.acquireErr = err
}

func (s *sharedTestReplyWaitStore) setHeartbeatErr(err error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.heartbeatErr = err
}

func (s *sharedTestReplyWaitStore) AcquireReplyWait(_ context.Context, key, holder, taskID string, ttl time.Duration) (bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.acquireErr != nil {
		return false, s.acquireErr
	}
	if key == "" || holder == "" || ttl <= 0 {
		return false, fmt.Errorf("invalid reply wait lease arguments: %w", a2a.ErrInvalidRequest)
	}
	hashed := hashReplyWaitKey(key)
	if existing, ok := s.leases[hashed]; ok && existing.expiresAt.After(s.now) {
		return false, nil
	}
	s.leases[hashed] = testReplyWaitLease{
		holder:    holder,
		taskID:    taskID,
		expiresAt: s.now.Add(ttl),
	}
	return true, nil
}

func (s *sharedTestReplyWaitStore) HeartbeatReplyWait(_ context.Context, key, holder string, ttl time.Duration) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.heartbeatErr != nil {
		return s.heartbeatErr
	}
	if key == "" || holder == "" || ttl <= 0 {
		return fmt.Errorf("invalid reply wait heartbeat arguments: %w", a2a.ErrInvalidRequest)
	}
	hashed := hashReplyWaitKey(key)
	existing, ok := s.leases[hashed]
	if !ok || existing.holder != holder || !existing.expiresAt.After(s.now) {
		return fmt.Errorf("reply wait lease not held by %s", holder)
	}
	existing.expiresAt = s.now.Add(ttl)
	s.leases[hashed] = existing
	return nil
}

func (s *sharedTestReplyWaitStore) ReleaseReplyWait(ctx context.Context, key, holder string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.releaseErr != nil {
		return s.releaseErr
	}
	if key == "" || holder == "" {
		return fmt.Errorf("invalid reply wait release arguments: %w", a2a.ErrInvalidRequest)
	}
	hashed := hashReplyWaitKey(key)
	if existing, ok := s.leases[hashed]; ok && existing.holder == holder {
		delete(s.leases, hashed)
	}
	return nil
}

// newReplicaPair builds two independent Bridge instances that share only the
// Hub and the shared replyWaitLeaseStore (mirroring two standalone replicas).
func newReplicaPair(t *testing.T, f *fakeConvHub, mutate func(*Config)) (*Bridge, *Bridge, *sharedTestReplyWaitStore) {
	t.Helper()
	leaseStore := newSharedTestReplyWaitStore()
	replicaA, _, _ := newExecTestBridge(t, f, mutate)
	replicaB, _, _ := newExecTestBridge(t, f, mutate)
	replicaA.replyWaitStore = leaseStore
	replicaB.replyWaitStore = leaseStore
	return replicaA, replicaB, leaseStore
}

// TestReplyWait_CrossReplica_NoCaller proves ptone/scion#5393: two standalone
// replicas sharing the Hub and shared lease store refuse a second concurrent
// call without a caller for the same agent, and allow a subsequent call once
// the first completes and releases the lease.
func TestReplyWait_CrossReplica_NoCaller(t *testing.T) {
	f := newFakeConvHub(t)
	f.seedConversation()

	replicaA, replicaB, _ := newReplicaPair(t, f, func(c *Config) {
		c.Timeouts.SendMessage = 10 * time.Second
	})

	first := runExecAsync(context.Background(), replicaA, "task-nocaller-a", nil, false, "first admin request")
	f.awaitSend(t)

	start := time.Now()
	second := runExec(context.Background(), replicaB, "task-nocaller-b", nil, false, "second admin request")
	if second.final != a2a.TaskStateFailed || second.text != replyMsgBusy {
		t.Fatalf("replicaB concurrent call ended %v %q, want failed %q", second.final, second.text, replyMsgBusy)
	}
	if elapsed := time.Since(start); elapsed > 2*time.Second {
		t.Fatalf("replicaB refusal took %v, want immediate refusal", elapsed)
	}
	if _, _, _, sends := f.counts(); sends != 1 {
		t.Fatalf("sends = %d, want 1 (replicaB must not send while replicaA holds the lease)", sends)
	}

	// Complete the first call on replicaA.
	f.addAgentRow(messages.TypeInstruction, execTestDMKey, "first admin reply")
	if out := awaitOutcome(t, first); out.final != a2a.TaskStateCompleted || out.text != "first admin reply" {
		t.Fatalf("replicaA first call ended %v %q, want completed with first admin reply", out.final, out.text)
	}

	// Once replicaA releases the lease, replicaB can serve the next call without a caller.
	third := runExecAsync(context.Background(), replicaB, "task-nocaller-c", nil, false, "third admin request")
	f.awaitSend(t)
	f.addAgentRow(messages.TypeInstruction, execTestDMKey, "third admin reply")
	if out := awaitOutcome(t, third); out.final != a2a.TaskStateCompleted || out.text != "third admin reply" {
		t.Fatalf("replicaB sequential call ended %v %q, want completed with third admin reply", out.final, out.text)
	}
}

// TestReplyWait_CrossReplica_SameUserCaller proves that two standalone replicas
// also enforce the same-caller concurrency check for an authenticated user
// caller hitting different replicas.
func TestReplyWait_CrossReplica_SameUserCaller(t *testing.T) {
	f := newFakeConvHub(t)
	f.seedConversation()

	replicaA, replicaB, _ := newReplicaPair(t, f, func(c *Config) {
		c.Timeouts.SendMessage = 10 * time.Second
	})

	first := runExecAsync(context.Background(), replicaA, "task-user-a", execTestCaller(), false, "first user request")
	f.awaitSend(t)

	second := runExec(context.Background(), replicaB, "task-user-b", execTestCaller(), false, "second user request")
	if second.final != a2a.TaskStateFailed || second.text != replyMsgBusy {
		t.Fatalf("replicaB same-user concurrent call ended %v %q, want failed %q", second.final, second.text, replyMsgBusy)
	}
	if _, _, _, sends := f.counts(); sends != 1 {
		t.Fatalf("sends = %d, want 1", sends)
	}

	f.addAgentRow(messages.TypeInstruction, execTestDMKey, "user reply 1")
	if out := awaitOutcome(t, first); out.final != a2a.TaskStateCompleted || out.text != "user reply 1" {
		t.Fatalf("replicaA first call ended %v %q, want completed", out.final, out.text)
	}

	third := runExecAsync(context.Background(), replicaB, "task-user-c", execTestCaller(), false, "second sequential user request")
	f.awaitSend(t)
	f.addAgentRow(messages.TypeInstruction, execTestDMKey, "user reply 2")
	if out := awaitOutcome(t, third); out.final != a2a.TaskStateCompleted || out.text != "user reply 2" {
		t.Fatalf("replicaB sequential call ended %v %q, want completed", out.final, out.text)
	}
}

// TestReplyWait_CrossReplica_DifferentCallersAllowed proves that different
// principals (e.g. an authenticated user vs a call without a caller) are not
// blocked by each other across replicas.
func TestReplyWait_CrossReplica_DifferentCallersAllowed(t *testing.T) {
	f := newFakeConvHub(t)
	f.seedConversation()

	replicaA, replicaB, _ := newReplicaPair(t, f, func(c *Config) {
		c.Timeouts.SendMessage = 3 * time.Second
	})

	first := runExecAsync(context.Background(), replicaA, "task-diff-admin", nil, false, "admin request")
	f.awaitSend(t)

	second := runExecAsync(context.Background(), replicaB, "task-diff-user", execTestCaller(), false, "user request")
	f.awaitSend(t)

	if _, _, _, sends := f.counts(); sends != 2 {
		t.Fatalf("sends = %d, want 2 (different principals must not block each other)", sends)
	}

	f.addAgentRow(messages.TypeInstruction, execTestDMKey, "reply")
	if out := awaitOutcome(t, first); out.text == replyMsgBusy {
		t.Fatalf("admin call was unexpectedly refused as busy")
	}
	if out := awaitOutcome(t, second); out.text == replyMsgBusy {
		t.Fatalf("user call was unexpectedly refused as busy")
	}
}

// TestReplyWait_CrossReplica_FailClosedOnStoreError proves that a backing store
// error fails closed: the call is refused without falling back to in-memory
// state and without sending anything to the Hub.
func TestReplyWait_CrossReplica_FailClosedOnStoreError(t *testing.T) {
	f := newFakeConvHub(t)
	f.seedConversation()

	replicaA, _, leaseStore := newReplicaPair(t, f, func(c *Config) {
		c.Timeouts.SendMessage = 5 * time.Second
	})
	leaseStore.setAcquireErr(errors.New("postgres connection refused"))

	out := runExec(context.Background(), replicaA, "task-store-err", nil, false, "request during db outage")
	if out.final != a2a.TaskStateFailed || out.text != replyMsgLeaseError {
		t.Fatalf("call ended %v %q, want failed %q", out.final, out.text, replyMsgLeaseError)
	}
	if _, _, _, sends := f.counts(); sends != 0 {
		t.Fatalf("sends = %d, want 0 (must fail closed before sending to hub)", sends)
	}
}

// TestReplyWait_CrossReplica_FailClosedOnMissingBinding proves that missing or
// empty principal/agent/holder/ttl bindings fail closed and never send to Hub.
func TestReplyWait_CrossReplica_FailClosedOnMissingBinding(t *testing.T) {
	t.Run("empty admin principal fails closed in executor", func(t *testing.T) {
		f := newFakeConvHub(t)
		f.seedConversation()

		replicaA, _, _ := newReplicaPair(t, f, func(c *Config) {
			c.Hub.User = ""
			c.Hub.UserID = ""
		})
		out := runExec(context.Background(), replicaA, "task-empty-admin", nil, false, "no principal")
		if out.final != a2a.TaskStateFailed || out.text != replyMsgLeaseError {
			t.Fatalf("call ended %v %q, want failed %q", out.final, out.text, replyMsgLeaseError)
		}
		if _, _, _, sends := f.counts(); sends != 0 {
			t.Fatalf("sends = %d, want 0", sends)
		}
	})

	t.Run("empty caller UserID fails closed in executor", func(t *testing.T) {
		f := newFakeConvHub(t)
		f.seedConversation()

		replicaA, _, _ := newReplicaPair(t, f, nil)
		badCaller := &CallerIdentity{
			UserID:    "",
			Email:     "missing-id@example.com",
			RawToken:  execTestCallerToken,
			TokenType: "uat",
		}
		out := runExec(context.Background(), replicaA, "task-empty-caller-id", badCaller, false, "missing user id")
		if out.final != a2a.TaskStateFailed || out.text != replyMsgLeaseError {
			t.Fatalf("call ended %v %q, want failed %q", out.final, out.text, replyMsgLeaseError)
		}
		if _, _, _, sends := f.counts(); sends != 0 {
			t.Fatalf("sends = %d, want 0", sends)
		}
	})

	t.Run("replyWaitKey returns empty when principal or agentID is empty", func(t *testing.T) {
		if got := replyWaitKey(nil, "", "agent-1"); got != "" {
			t.Errorf("replyWaitKey(nil, empty, agent-1) = %q, want empty", got)
		}
		if got := replyWaitKey(&CallerIdentity{UserID: ""}, "admin", "agent-1"); got != "" {
			t.Errorf("replyWaitKey(empty user, admin, agent-1) = %q, want empty", got)
		}
		if got := replyWaitKey(nil, "admin", ""); got != "" {
			t.Errorf("replyWaitKey(nil, admin, empty) = %q, want empty", got)
		}
	})

	t.Run("acquireReplyWait and heartbeatReplyWait reject empty key, holder, or non-positive ttl", func(t *testing.T) {
		ctx := context.Background()
		for _, mode := range []string{"plugin", "standalone"} {
			b := &Bridge{}
			if mode == "standalone" {
				b.replyWaitStore = newSharedTestReplyWaitStore()
			}
			if ok, err := b.acquireReplyWait(ctx, "", "h1", "t1", time.Second); err == nil || ok {
				t.Errorf("%s: acquire empty key = (%v, %v), want (false, err)", mode, ok, err)
			}
			if ok, err := b.acquireReplyWait(ctx, "k1", "", "t1", time.Second); err == nil || ok {
				t.Errorf("%s: acquire empty holder = (%v, %v), want (false, err)", mode, ok, err)
			}
			if ok, err := b.acquireReplyWait(ctx, "k1", "h1", "t1", 0); err == nil || ok {
				t.Errorf("%s: acquire zero ttl = (%v, %v), want (false, err)", mode, ok, err)
			}
			if err := b.heartbeatReplyWait(ctx, "", "h1", time.Second); err == nil {
				t.Errorf("%s: heartbeat empty key succeeded, want error", mode)
			}
			if err := b.heartbeatReplyWait(ctx, "k1", "", time.Second); err == nil {
				t.Errorf("%s: heartbeat empty holder succeeded, want error", mode)
			}
			if err := b.heartbeatReplyWait(ctx, "k1", "h1", 0); err == nil {
				t.Errorf("%s: heartbeat zero ttl succeeded, want error", mode)
			}
		}
	})
}

// TestReplyWait_CrossReplica_LeaseExpiryAndHolderIsolation verifies crash
// recovery via TTL expiry, holder-verified release, holder-verified heartbeat,
// and append fencing on lost lease.
func TestReplyWait_CrossReplica_LeaseExpiryAndHolderIsolation(t *testing.T) {
	ctx := context.Background()
	leaseStore := newSharedTestReplyWaitStore()
	replicaA := &Bridge{replyWaitStore: leaseStore}
	replicaB := &Bridge{replyWaitStore: leaseStore}

	key := replyWaitKey(nil, "admin-1", "agent-1")
	const ttl = 10 * time.Second

	// Replica A acquires the lease.
	ok, err := replicaA.acquireReplyWait(ctx, key, "holder-A", "task-a", ttl)
	if err != nil || !ok {
		t.Fatalf("replicaA acquire = (%v, %v), want (true, nil)", ok, err)
	}

	// Replica B is refused while lease is active.
	ok, err = replicaB.acquireReplyWait(ctx, key, "holder-B", "task-b", ttl)
	if err != nil || ok {
		t.Fatalf("replicaB acquire before expiry = (%v, %v), want (false, nil)", ok, err)
	}

	// Heartbeat succeeds for holder-A and fails for holder-B.
	if err := replicaA.heartbeatReplyWait(ctx, key, "holder-A", ttl); err != nil {
		t.Fatalf("replicaA heartbeat failed: %v", err)
	}
	if err := replicaB.heartbeatReplyWait(ctx, key, "holder-B", ttl); err == nil {
		t.Fatalf("replicaB heartbeat with wrong holder succeeded, want error")
	}

	// Append fence agrees for holder-A and refuses holder-B.
	fenceA := replicaA.replyAppendFence("task-a", key, "holder-A", ttl)
	fenceB := replicaB.replyAppendFence("task-b", key, "holder-B", ttl)
	if !fenceA(ctx) {
		t.Fatalf("fenceA returned false while holder-A holds lease")
	}
	if fenceB(ctx) {
		t.Fatalf("fenceB returned true while holder-A holds lease")
	}

	// Advance past TTL: replica A is presumed crashed/stalled; replica B takes over.
	leaseStore.advance(ttl + time.Second)
	ok, err = replicaB.acquireReplyWait(ctx, key, "holder-B", "task-b", ttl)
	if err != nil || !ok {
		t.Fatalf("replicaB acquire after expiry = (%v, %v), want (true, nil)", ok, err)
	}

	// Stale replica A's fence and heartbeat must now fail closed.
	if fenceA(ctx) {
		t.Fatalf("stale fenceA returned true after replicaB acquired lease")
	}
	if err := replicaA.heartbeatReplyWait(ctx, key, "holder-A", ttl); err == nil {
		t.Fatalf("stale replicaA heartbeat succeeded after replicaB acquired lease")
	}

	// Stale replica A's deferred release must NOT delete replica B's active lease.
	replicaA.releaseReplyWait(ctx, key, "holder-A")
	ok, err = replicaA.acquireReplyWait(ctx, key, "holder-C", "task-c", ttl)
	if err != nil || ok {
		t.Fatalf("holder-C acquired lease after stale holder-A release: (%v, %v), want (false, nil)", ok, err)
	}

	// Replica B's own release frees the lease cleanly.
	replicaB.releaseReplyWait(ctx, key, "holder-B")
	ok, err = replicaA.acquireReplyWait(ctx, key, "holder-C", "task-c", ttl)
	if err != nil || !ok {
		t.Fatalf("holder-C acquire after holder-B release = (%v, %v), want (true, nil)", ok, err)
	}
}

// TestReplyWait_CrossReplica_LostLeaseAbortsWait proves that if a waiting
// replica loses its reply-wait lease mid-wait, waitForTaskEvent aborts
// immediately instead of returning a reply after lease loss.
func TestReplyWait_CrossReplica_LostLeaseAbortsWait(t *testing.T) {
	f := newFakeConvHub(t)
	f.seedConversation()

	replicaA, _, leaseStore := newReplicaPair(t, f, func(c *Config) {
		c.Timeouts.SendMessage = 10 * time.Second
	})

	done := runExecAsync(context.Background(), replicaA, "task-lost-lease", nil, false, "request before stall")
	f.awaitSend(t)

	// Simulate lease loss (e.g. stalled replica whose lease expired and was
	// taken by another replica).
	leaseStore.setHeartbeatErr(errors.New("reply wait lease not held"))

	out := awaitOutcome(t, done)
	if out.final != a2a.TaskStateFailed {
		t.Fatalf("call after lease loss ended %v %q, want TaskStateFailed", out.final, out.text)
	}
	if strings.Contains(out.text, "Timeout waiting") {
		t.Fatalf("call timed out instead of aborting on lost lease: %q", out.text)
	}
}

// TestReplyWait_KeyHashingAndHolderUniqueness checks that hashed keys are
// Postgres-safe (no NUL bytes, fixed hex length, distinct) and that holder
// tokens are unique per call even for the same taskID.
func TestReplyWait_KeyHashingAndHolderUniqueness(t *testing.T) {
	k1 := replyWaitKey(nil, "admin-user", "agent-1")
	k2 := replyWaitKey(nil, "admin-user", "agent-2")
	h1 := hashReplyWaitKey(k1)
	h2 := hashReplyWaitKey(k2)
	if len(h1) != 64 || strings.ContainsRune(h1, '\x00') {
		t.Fatalf("unexpected hashReplyWaitKey output: %q (len=%d)", h1, len(h1))
	}
	if h1 != hashReplyWaitKey(k1) {
		t.Fatalf("hashReplyWaitKey is not deterministic")
	}
	if h1 == h2 {
		t.Fatalf("distinct keys produced identical hashes: %q", h1)
	}

	holder1 := newReplyWaitHolder("task-same")
	holder2 := newReplyWaitHolder("task-same")
	if holder1 == "" || holder2 == "" || holder1 == holder2 {
		t.Fatalf("newReplyWaitHolder must return distinct non-empty tokens: %q vs %q", holder1, holder2)
	}
}

// TestSetSDKTaskStore_WiresReplyWaitStore proves that wiring PostgresTaskStore
// in standalone mode automatically enables the shared reply-wait lease store,
// and clearing it returns to plugin mode.
func TestSetSDKTaskStore_WiresReplyWaitStore(t *testing.T) {
	b := &Bridge{}
	pg := &PostgresTaskStore{}
	b.SetSDKTaskStore(pg)
	if b.replyWaitStore != pg {
		t.Fatalf("SetSDKTaskStore did not wire replyWaitStore")
	}
	b.SetSDKTaskStore(nil)
	if b.replyWaitStore != nil {
		t.Fatalf("SetSDKTaskStore(nil) did not clear replyWaitStore")
	}
}

// TestPostgresTaskStore_ReplyWaitInvalidArgsFailClosed verifies that
// PostgresTaskStore's reply-wait lease methods fail closed on missing/invalid
// arguments before touching the database.
func TestPostgresTaskStore_ReplyWaitInvalidArgsFailClosed(t *testing.T) {
	pg := &PostgresTaskStore{}
	ctx := context.Background()
	if ok, err := pg.AcquireReplyWait(ctx, "", "h1", "t1", time.Second); err == nil || ok {
		t.Fatalf("AcquireReplyWait empty key = (%v, %v), want (false, err)", ok, err)
	}
	if ok, err := pg.AcquireReplyWait(ctx, "k1", "", "t1", time.Second); err == nil || ok {
		t.Fatalf("AcquireReplyWait empty holder = (%v, %v), want (false, err)", ok, err)
	}
	if ok, err := pg.AcquireReplyWait(ctx, "k1", "h1", "t1", 0); err == nil || ok {
		t.Fatalf("AcquireReplyWait zero ttl = (%v, %v), want (false, err)", ok, err)
	}
	if err := pg.HeartbeatReplyWait(ctx, "", "h1", time.Second); err == nil {
		t.Fatalf("HeartbeatReplyWait empty key succeeded, want error")
	}
	if err := pg.HeartbeatReplyWait(ctx, "k1", "", time.Second); err == nil {
		t.Fatalf("HeartbeatReplyWait empty holder succeeded, want error")
	}
	if err := pg.HeartbeatReplyWait(ctx, "k1", "h1", 0); err == nil {
		t.Fatalf("HeartbeatReplyWait zero ttl succeeded, want error")
	}
	if err := pg.ReleaseReplyWait(ctx, "", "h1"); err == nil {
		t.Fatalf("ReleaseReplyWait empty key succeeded, want error")
	}
	if err := pg.ReleaseReplyWait(ctx, "k1", ""); err == nil {
		t.Fatalf("ReleaseReplyWait empty holder succeeded, want error")
	}
}

type nthFailReplyWaitStore struct {
	calls  int64
	failAt int64
}

func (s *nthFailReplyWaitStore) AcquireReplyWait(context.Context, string, string, string, time.Duration) (bool, error) {
	return true, nil
}

func (s *nthFailReplyWaitStore) HeartbeatReplyWait(context.Context, string, string, time.Duration) error {
	if atomic.AddInt64(&s.calls, 1) >= s.failAt {
		return errors.New("reply wait lease lost")
	}
	return nil
}

func (s *nthFailReplyWaitStore) ReleaseReplyWait(context.Context, string, string) error {
	return nil
}

// TestReplyWait_WaitForTaskEvent_LeaseLostBeforeEmit verifies that losing the
// reply-wait lease between the pre-read check and emitting a response event
// aborts waitForTaskEvent without returning the event.
func TestReplyWait_WaitForTaskEvent_LeaseLostBeforeEmit(t *testing.T) {
	st, err := state.NewSQLite(filepath.Join(t.TempDir(), "s.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = st.Close() }()
	ctx := context.Background()
	now := time.Now()
	if err := st.CreateTask(ctx, &state.Task{
		ID:        "t1",
		ContextID: "c",
		ProjectID: "p",
		AgentSlug: "a",
		State:     TaskStateSubmitted,
		CreatedAt: now,
		UpdatedAt: now,
		Metadata:  "{}",
	}); err != nil {
		t.Fatal(err)
	}
	payload, err := json.Marshal(TaskStatusUpdate{
		TaskID: "t1",
		Status: TaskStatus{
			State:   TaskStateWorking,
			Message: &Message{MessageID: "m", Role: RoleAgent, Parts: []Part{{Text: "reply"}}},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := st.AppendTaskEvent(ctx, &state.TaskEvent{
		TaskID:   "t1",
		Kind:     "message",
		Payload:  payload,
		DedupKey: "d1",
	}); err != nil {
		t.Fatal(err)
	}
	b := &Bridge{store: st, replyWaitStore: &nthFailReplyWaitStore{failAt: 2}}
	ev, err := b.waitForTaskEvent(ctx, "t1", 2*time.Second, waitOptions{
		replyWaitKey:    "k",
		replyWaitHolder: "h",
		replyWaitTTL:    time.Minute,
	})
	if err == nil || ev != nil {
		t.Fatalf("event emitted after lease loss: ev=%v err=%v", ev, err)
	}
}

// TestReplyWait_ReleaseSucceedsWhenContextCanceled proves that releaseReplyWait
// detaches cancellation from a canceled parent context (while keeping a bounded
// timeout) so deferred cleanup still releases the shared lease in PostgreSQL
// when a request is canceled or times out.
func TestReplyWait_ReleaseSucceedsWhenContextCanceled(t *testing.T) {
	leaseStore := newSharedTestReplyWaitStore()
	b := &Bridge{replyWaitStore: leaseStore}

	ctx := context.Background()
	key := replyWaitKey(nil, "admin-user", pollTestAgentID)
	ok, err := b.acquireReplyWait(ctx, key, "holder-1", "task-1", time.Minute)
	if err != nil || !ok {
		t.Fatalf("acquireReplyWait = (%v, %v), want (true, nil)", ok, err)
	}

	canceledCtx, cancel := context.WithCancel(context.Background())
	cancel()
	b.releaseReplyWait(canceledCtx, key, "holder-1")

	ok, err = b.acquireReplyWait(ctx, key, "holder-2", "task-2", time.Minute)
	if err != nil || !ok {
		t.Fatalf("acquireReplyWait after release with canceled ctx = (%v, %v), want (true, nil)", ok, err)
	}
}
