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

package cmd

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/hubclient"
)

func TestProjectAppSync_NotAgentAllowedAndWindowsGated(t *testing.T) {
	if agentAllowed["project.app.sync"] {
		t.Fatal("project.app.sync must NOT be in agentAllowed (human-only)")
	}
	if windowsAllowed["project.app.sync"] {
		t.Fatal("project.app.sync must stay gated on Windows (workstation-only)")
	}
}

func TestRunProjectAppSyncOnce_DryRunAckAndApply(t *testing.T) {
	const (
		oldDigest = "sha256:1111111111111111111111111111111111111111111111111111111111111111"
		newDigest = "sha256:2222222222222222222222222222222222222222222222222222222222222222"
	)

	var applyCalls int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/api/v1/projects/proj-1/app":
			_ = json.NewEncoder(w).Encode(hubclient.ProjectAppResponse{
				Binding: &hubclient.ProjectAppBinding{
					ProjectID:  "proj-1",
					SourceKind: "local",
					SourceURL:  "/tmp/local-app",
					Digest:     oldDigest,
					Name:       "local-app",
					MountName:  "local-app",
					ApplyState: "ok",
					Revision:   3,
				},
			})
		case r.Method == http.MethodPost && r.URL.Path == "/api/v1/projects/proj-1/app/sync":
			var req hubclient.ProjectAppSyncRequest
			_ = json.NewDecoder(r.Body).Decode(&req)
			plan := &hubclient.ProjectAppUpgradePlan{
				From: hubclient.ProjectAppSnapshotRef{Digest: oldDigest},
				To:   hubclient.ProjectAppSnapshotRef{Digest: newDigest},
				Items: []hubclient.ProjectAppItemChange{
					{Kind: "template", Slug: "worker", Op: "update"},
				},
				ExecutableChanges: []hubclient.ProjectAppExecChange{
					{Kind: "bin", Target: "bin/hello", Op: "add", Summary: "added bin/hello"},
				},
			}
			if req.DryRun {
				_ = json.NewEncoder(w).Encode(hubclient.ProjectAppSyncResponse{
					DryRun:         true,
					SnapshotDigest: newDigest,
					Plan:           plan,
				})
				return
			}
			atomic.AddInt32(&applyCalls, 1)
			if req.ExpectedRevision != 3 || req.ExpectedDigest != newDigest || !req.AcknowledgeExecutableContent {
				http.Error(w, "invalid apply request", http.StatusUnprocessableEntity)
				return
			}
			_ = json.NewEncoder(w).Encode(hubclient.ProjectAppSyncResponse{
				DryRun:         false,
				SnapshotDigest: newDigest,
				Plan:           plan,
				Binding: &hubclient.ProjectAppBinding{
					ProjectID:  "proj-1",
					SourceKind: "local",
					SourceURL:  "/tmp/local-app",
					Digest:     newDigest,
					Name:       "local-app",
					MountName:  "local-app",
					ApplyState: "ok",
					Revision:   4,
				},
			})
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	client, err := hubclient.New(srv.URL)
	if err != nil {
		t.Fatalf("hubclient.New: %v", err)
	}

	// 1. Dry-run prints target digest without applying.
	var buf bytes.Buffer
	if err := runProjectAppSyncOnce(context.Background(), client.Projects(), "proj-1", projectAppSyncOptions{
		DryRun: true,
		Out:    &buf,
	}); err != nil {
		t.Fatalf("dry-run failed: %v", err)
	}
	if !strings.Contains(buf.String(), newDigest) {
		t.Fatalf("dry-run output missing digest:\n%s", buf.String())
	}
	if atomic.LoadInt32(&applyCalls) != 0 {
		t.Fatalf("dry-run must not call apply")
	}

	// 2. Non-TTY without --yes refuses executable changes.
	buf.Reset()
	err = runProjectAppSyncOnce(context.Background(), client.Projects(), "proj-1", projectAppSyncOptions{
		IsTTY: false,
		Yes:   false,
		Out:   &buf,
	})
	if err == nil || !strings.Contains(err.Error(), "--yes") {
		t.Fatalf("expected --yes error for unacknowledged exec changes, got: %v", err)
	}
	if atomic.LoadInt32(&applyCalls) != 0 {
		t.Fatalf("unacknowledged run must not call apply")
	}

	// 2b. JSON mode on a TTY without --yes must refuse without writing prompt text to stdout.
	buf.Reset()
	err = runProjectAppSyncOnce(context.Background(), client.Projects(), "proj-1", projectAppSyncOptions{
		JSONOut: true,
		IsTTY:   true,
		Yes:     false,
		Out:     &buf,
	})
	if err == nil || !strings.Contains(err.Error(), "--yes") {
		t.Fatalf("expected --yes error for JSON+TTY unacknowledged exec changes, got: %v", err)
	}
	if buf.Len() != 0 {
		t.Fatalf("expected empty stdout in JSON mode when refusing prompt, got:\n%s", buf.String())
	}
	if atomic.LoadInt32(&applyCalls) != 0 {
		t.Fatalf("JSON+TTY unacknowledged run must not call apply")
	}

	// 3. With --yes applies and prints revision 4 + read-only note.
	buf.Reset()
	if err := runProjectAppSyncOnce(context.Background(), client.Projects(), "proj-1", projectAppSyncOptions{
		Yes: true,
		Out: &buf,
	}); err != nil {
		t.Fatalf("apply with --yes failed: %v", err)
	}
	if atomic.LoadInt32(&applyCalls) != 1 {
		t.Fatalf("expected 1 apply call, got %d", atomic.LoadInt32(&applyCalls))
	}
	if !strings.Contains(buf.String(), "revision 4") || !strings.Contains(buf.String(), "read-only") {
		t.Fatalf("unexpected apply output:\n%s", buf.String())
	}
}

func TestRunProjectAppSyncOnce_UnchangedTextAndJSON(t *testing.T) {
	const digest = "sha256:3333333333333333333333333333333333333333333333333333333333333333"
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/api/v1/projects/proj-1/app":
			_ = json.NewEncoder(w).Encode(hubclient.ProjectAppResponse{
				Binding: &hubclient.ProjectAppBinding{
					ProjectID:  "proj-1",
					SourceKind: "local",
					SourceURL:  "/tmp/local-app",
					Digest:     digest,
					Name:       "local-app",
					MountName:  "local-app",
					ApplyState: "ok",
					Revision:   7,
				},
			})
		case r.Method == http.MethodPost && r.URL.Path == "/api/v1/projects/proj-1/app/sync":
			_ = json.NewEncoder(w).Encode(hubclient.ProjectAppSyncResponse{
				DryRun:         true,
				Unchanged:      true,
				SnapshotDigest: digest,
			})
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	client, err := hubclient.New(srv.URL)
	if err != nil {
		t.Fatalf("hubclient.New: %v", err)
	}

	// Text mode: non-dry-run unchanged sync must NOT print "Dry run:".
	var buf bytes.Buffer
	if err := runProjectAppSyncOnce(context.Background(), client.Projects(), "proj-1", projectAppSyncOptions{
		DryRun:  false,
		JSONOut: false,
		Out:     &buf,
	}); err != nil {
		t.Fatalf("unchanged text sync failed: %v", err)
	}
	if strings.Contains(buf.String(), "Dry run:") {
		t.Fatalf("non-dry-run unchanged sync must not say Dry run:\n%s", buf.String())
	}
	if !strings.Contains(buf.String(), "Application is already up to date") {
		t.Fatalf("unexpected unchanged text output:\n%s", buf.String())
	}

	// JSON mode: dryRun must be false (omitted) and binding must be populated.
	buf.Reset()
	if err := runProjectAppSyncOnce(context.Background(), client.Projects(), "proj-1", projectAppSyncOptions{
		DryRun:  false,
		JSONOut: true,
		Out:     &buf,
	}); err != nil {
		t.Fatalf("unchanged json sync failed: %v", err)
	}
	var decoded hubclient.ProjectAppSyncResponse
	if err := json.Unmarshal(buf.Bytes(), &decoded); err != nil {
		t.Fatalf("decode unchanged json: %v\n%s", err, buf.String())
	}
	if decoded.DryRun {
		t.Fatalf("expected dryRun=false in non-dry-run unchanged JSON, got true:\n%s", buf.String())
	}
	if !decoded.Unchanged {
		t.Fatalf("expected unchanged=true in JSON:\n%s", buf.String())
	}
	if decoded.Binding == nil || decoded.Binding.Revision != 7 {
		t.Fatalf("expected binding with revision 7 in unchanged JSON, got %+v", decoded.Binding)
	}
}

type fakeAppSyncWatchClock struct {
	tickCh         chan time.Time
	pollDone       chan struct{}
	tickerCreated  chan time.Duration
	tickerStopped  chan struct{}
	debounceCh     chan time.Time
	debounceResets chan time.Duration
	debounceStops  chan struct{}
}

func newFakeAppSyncWatchClock() *fakeAppSyncWatchClock {
	return &fakeAppSyncWatchClock{
		tickCh:         make(chan time.Time),
		pollDone:       make(chan struct{}, 1),
		tickerCreated:  make(chan time.Duration, 1),
		tickerStopped:  make(chan struct{}, 1),
		debounceCh:     make(chan time.Time),
		debounceResets: make(chan time.Duration, 16),
		debounceStops:  make(chan struct{}, 16),
	}
}

func (c *fakeAppSyncWatchClock) NewTicker(d time.Duration) (<-chan time.Time, func()) {
	c.tickerCreated <- d
	return c.tickCh, func() {
		select {
		case c.tickerStopped <- struct{}{}:
		default:
		}
	}
}

func (c *fakeAppSyncWatchClock) NewTimer(d time.Duration) appSyncWatchTimer {
	c.debounceResets <- d
	return &fakeAppSyncWatchTimer{clock: c}
}

func (c *fakeAppSyncWatchClock) PollDone() {
	c.pollDone <- struct{}{}
}

type fakeAppSyncWatchTimer struct {
	clock *fakeAppSyncWatchClock
}

func (f *fakeAppSyncWatchTimer) Chan() <-chan time.Time { return f.clock.debounceCh }

func (f *fakeAppSyncWatchTimer) Reset(d time.Duration) {
	f.clock.debounceResets <- d
}

func (f *fakeAppSyncWatchTimer) Stop() {
	select {
	case f.clock.debounceStops <- struct{}{}:
	default:
	}
}

func (c *fakeAppSyncWatchClock) tick(t *testing.T) {
	t.Helper()
	select {
	case c.tickCh <- time.Now():
	case <-time.After(2 * time.Second):
		t.Fatal("timed out sending poll tick")
	}
	select {
	case <-c.pollDone:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for poll completion")
	}
}

func (c *fakeAppSyncWatchClock) expectDebounceReset(t *testing.T, want time.Duration) {
	t.Helper()
	select {
	case got := <-c.debounceResets:
		if got != want {
			t.Fatalf("expected debounce reset %v, got %v", want, got)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for debounce reset")
	}
}

func (c *fakeAppSyncWatchClock) fireDebounce(t *testing.T) {
	t.Helper()
	select {
	case c.debounceCh <- time.Now():
	case <-time.After(2 * time.Second):
		t.Fatal("timed out firing debounce timer")
	}
}

func TestWatchLocalAppDir_DebounceIgnoresGitAndCancelsCleanly(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "a.txt"), []byte("v1"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(dir, ".git"), 0o755); err != nil {
		t.Fatal(err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	const (
		pollInterval = 15 * time.Millisecond
		debounce     = 60 * time.Millisecond
	)
	clock := newFakeAppSyncWatchClock()

	var syncCount int32
	synced := make(chan int32, 8)
	done := make(chan error, 1)

	go func() {
		done <- watchLocalAppDirWithClock(ctx, dir, pollInterval, debounce, clock, func(_ context.Context) {
			n := atomic.AddInt32(&syncCount, 1)
			synced <- n
		})
	}()

	// Wait until watchLocalAppDirWithClock has taken its initial snapshot and
	// registered the poll ticker.
	select {
	case got := <-clock.tickerCreated:
		if got != pollInterval {
			t.Fatalf("expected poll interval %v, got %v", pollInterval, got)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for poll ticker creation")
	}

	// Edits inside .git must NOT arm debounce or trigger a sync.
	if err := os.WriteFile(filepath.Join(dir, ".git", "index"), []byte("git-noise"), 0o644); err != nil {
		t.Fatal(err)
	}
	clock.tick(t)
	select {
	case d := <-clock.debounceResets:
		t.Fatalf(".git edit unexpectedly armed debounce (%v)", d)
	default:
	}
	select {
	case n := <-synced:
		t.Fatalf(".git edit unexpectedly triggered sync #%d", n)
	default:
	}

	// Multiple rapid edits before debounce fires must coalesce into 1 sync.
	// Use distinct sizes (3, 4, 5 vs initial 2-byte "v1") so each write changes
	// the metadata fingerprint even within a single kernel mtime tick.
	for i := 0; i < 3; i++ {
		if err := os.WriteFile(filepath.Join(dir, "a.txt"), []byte(strings.Repeat("x", i+3)), 0o644); err != nil {
			t.Fatal(err)
		}
		clock.tick(t)
		clock.expectDebounceReset(t, debounce)
	}
	select {
	case n := <-synced:
		t.Fatalf("sync #%d fired before debounce elapsed", n)
	default:
	}

	clock.fireDebounce(t)
	select {
	case n := <-synced:
		if n != 1 {
			t.Fatalf("expected sync #1, got #%d", n)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for debounced sync #1")
	}

	// Confirm no extra duplicate sync is scheduled from the burst.
	clock.tick(t)
	select {
	case d := <-clock.debounceResets:
		t.Fatalf("expected rapid edits to coalesce into 1 sync, got extra debounce reset (%v)", d)
	default:
	}
	select {
	case n := <-synced:
		t.Fatalf("expected rapid edits to coalesce into 1 sync, got extra sync #%d", n)
	default:
	}

	// A later edit triggers sync #2.
	if err := os.WriteFile(filepath.Join(dir, "b.txt"), []byte("new-file"), 0o644); err != nil {
		t.Fatal(err)
	}
	clock.tick(t)
	clock.expectDebounceReset(t, debounce)
	clock.fireDebounce(t)
	select {
	case n := <-synced:
		if n != 2 {
			t.Fatalf("expected sync #2, got #%d", n)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for sync #2")
	}

	// Context cancellation exits cleanly and stops both ticker and debounce timer.
	cancel()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("watchLocalAppDir returned error on cancel: %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("watchLocalAppDir did not exit after context cancellation")
	}
	select {
	case <-clock.tickerStopped:
	default:
		t.Fatal("expected poll ticker to be stopped on exit")
	}
	select {
	case <-clock.debounceStops:
	default:
		t.Fatal("expected debounce timer to be stopped on exit")
	}
}

func TestWatchLocalAppDir_RealClockSmoke(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "a.txt"), []byte("v1"), 0o644); err != nil {
		t.Fatal(err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	synced := make(chan struct{}, 4)
	done := make(chan error, 1)

	go func() {
		done <- watchLocalAppDir(ctx, dir, 10*time.Millisecond, 20*time.Millisecond, func(_ context.Context) {
			select {
			case synced <- struct{}{}:
			default:
			}
		})
	}()

	// Write with a retry ticker so the test does not race against the watcher's
	// initial directory fingerprint on a slow runner.
	deadline := time.After(5 * time.Second)
	retry := time.NewTicker(100 * time.Millisecond)
	defer retry.Stop()
	for attempt := 1; ; attempt++ {
		if err := os.WriteFile(filepath.Join(dir, "b.txt"), []byte(strings.Repeat("y", attempt)), 0o644); err != nil {
			t.Fatal(err)
		}
		select {
		case <-synced:
			goto syncedOK
		case <-retry.C:
		case <-deadline:
			t.Fatal("timed out waiting for real-clock watch sync")
		}
	}

syncedOK:
	cancel()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("watchLocalAppDir returned error on cancel: %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("watchLocalAppDir did not exit after context cancellation")
	}
}
