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

//go:build unix

package telemetry

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/GoogleCloudPlatform/scion/pkg/telemetrycontract"
	"github.com/GoogleCloudPlatform/scion/pkg/util/privatefs"
	"golang.org/x/sys/unix"
)

func makeHarvestTestUsageEvent(id, runID, agentID string) *telemetrycontract.UsageEvent {
	now := time.Now().UTC()
	inTok := int64(25)
	ev := &telemetrycontract.UsageEvent{
		Envelope:            telemetrycontract.NewEnvelope(telemetrycontract.EventTypeUsage, id, "sciontool/agent/"+agentID, now, now),
		UsageSource:         telemetrycontract.UsageSourceNative,
		SourceKind:          "claude.api_request",
		SourceSchemaVersion: "1",
		SourceEventID:       "rid-" + id,
		SourceIdentity:      telemetrycontract.SourceIdentityRequestID,
		RunID:               runID,
		Harness:             "claude",
		Model:               "claude-sonnet-4-6",
		ModelSource:         telemetrycontract.ModelSourceEvent,
		Status:              telemetrycontract.StatusSuccess,
		Calls:               1,
		Input:               &inTok,
		InputDerivation:     telemetrycontract.InputDerivationReported,
		TokenStatus:         telemetrycontract.TokenStatusReported,
		MalformedFields:     []string{},
	}
	ev.AgentID = agentID
	return ev
}

func TestDrainOutboxOnce_AbsentCreatesNothing(t *testing.T) {
	homeDir := t.TempDir()
	called := false
	post := func(ctx context.Context, req telemetrycontract.UsageIngestRequest) (*telemetrycontract.UsageIngestResponse, error) {
		called = true
		return &telemetrycontract.UsageIngestResponse{Accepted: len(req.Events)}, nil
	}

	stats, err := DrainOutboxOnce(context.Background(), homeDir, nil, post, "hub-1")
	if err != nil {
		t.Fatalf("DrainOutboxOnce error: %v", err)
	}
	if !stats.NoOutbox {
		t.Fatalf("expected NoOutbox=true, got %+v", stats)
	}
	if called {
		t.Fatal("post should not be called when outbox is absent")
	}
	// Verify nothing was created under homeDir (not even .scion).
	entries, err := os.ReadDir(homeDir)
	if err != nil {
		t.Fatalf("ReadDir: %v", err)
	}
	if len(entries) != 0 {
		t.Fatalf("expected empty homeDir, found %v", entries)
	}
}

func TestDrainOutboxOnce_CrashLeftStagingAndDrain(t *testing.T) {
	homeDir := t.TempDir()
	outboxDir := HubAnalyticsOutboxDirFor(homeDir)
	ob, err := OpenAnalyticsOutbox(outboxDir)
	if err != nil {
		t.Fatalf("OpenAnalyticsOutbox: %v", err)
	}
	if _, err := ob.PinHubID("hub-1"); err != nil {
		t.Fatalf("PinHubID: %v", err)
	}
	// Append two events that remain in staging.jsonl (simulating a crash before finalize).
	ev1 := makeHarvestTestUsageEvent("ev-1", "run-1", "agent-1")
	ev2 := makeHarvestTestUsageEvent("ev-2", "run-1", "agent-1")
	if _, err := ob.AppendUsage(ev1); err != nil {
		t.Fatalf("AppendUsage 1: %v", err)
	}
	if _, err := ob.AppendUsage(ev2); err != nil {
		t.Fatalf("AppendUsage 2: %v", err)
	}

	var received []telemetrycontract.UsageEvent
	post := func(ctx context.Context, req telemetrycontract.UsageIngestRequest) (*telemetrycontract.UsageIngestResponse, error) {
		received = append(received, req.Events...)
		return &telemetrycontract.UsageIngestResponse{Accepted: len(req.Events)}, nil
	}

	stats, err := DrainOutboxOnce(context.Background(), homeDir, nil, post, "hub-1")
	if err != nil {
		t.Fatalf("DrainOutboxOnce error: %v", err)
	}
	if stats.NoOutbox || stats.HubMismatch {
		t.Fatalf("unexpected flags: %+v", stats)
	}
	if stats.EventsDrained != 2 {
		t.Fatalf("EventsDrained = %d, want 2", stats.EventsDrained)
	}
	if stats.EventsPending != 0 || stats.PendingBytes != 0 {
		t.Fatalf("expected 0 pending after full drain, got %+v", stats)
	}
	if len(received) != 2 {
		t.Fatalf("received %d events, want 2", len(received))
	}
	for _, ev := range received {
		if ev.HubID != "hub-1" {
			t.Errorf("event %s HubID = %q, want hub-1", ev.EventID, ev.HubID)
		}
		if ev.RunID != "run-1" {
			t.Errorf("event %s RunID = %q, want run-1", ev.EventID, ev.RunID)
		}
	}

	// Second call is a clean no-op.
	stats2, err := DrainOutboxOnce(context.Background(), homeDir, nil, post, "hub-1")
	if err != nil {
		t.Fatalf("second DrainOutboxOnce error: %v", err)
	}
	if stats2.EventsDrained != 0 || stats2.EventsPending != 0 {
		t.Fatalf("expected 0 drained / 0 pending on replay, got %+v", stats2)
	}
}

func TestDrainOutboxOnce_PartialDrain(t *testing.T) {
	homeDir := t.TempDir()
	outboxDir := HubAnalyticsOutboxDirFor(homeDir)
	ob, err := OpenAnalyticsOutbox(outboxDir)
	if err != nil {
		t.Fatalf("OpenAnalyticsOutbox: %v", err)
	}
	if _, err := ob.PinHubID("hub-1"); err != nil {
		t.Fatalf("PinHubID: %v", err)
	}
	// Two events with different run_ids force HubUsageSink to send two separate
	// batches so we can succeed on the first and fail transiently on the second.
	if _, err := ob.AppendUsage(makeHarvestTestUsageEvent("ev-a", "run-1", "agent-1")); err != nil {
		t.Fatalf("AppendUsage a: %v", err)
	}
	if _, err := ob.AppendUsage(makeHarvestTestUsageEvent("ev-b", "run-2", "agent-1")); err != nil {
		t.Fatalf("AppendUsage b: %v", err)
	}

	transientErr := errors.New("hub 503 temporary")
	calls := 0
	post := func(ctx context.Context, req telemetrycontract.UsageIngestRequest) (*telemetrycontract.UsageIngestResponse, error) {
		calls++
		if calls == 1 {
			return &telemetrycontract.UsageIngestResponse{Accepted: len(req.Events)}, nil
		}
		return nil, transientErr
	}

	stats, err := DrainOutboxOnce(context.Background(), homeDir, nil, post, "hub-1")
	if !errors.Is(err, transientErr) {
		t.Fatalf("expected transientErr, got %v", err)
	}
	// Both lines were in one DrainBatch call; when sendGroup fails on group 2,
	// DrainBatch does not advance cursor so EventsPending remains > 0.
	if stats.EventsPending == 0 || stats.PendingBytes == 0 {
		t.Fatalf("expected pending events after partial/failed drain, got %+v", stats)
	}

	// Retry succeeds and drains both events cleanly.
	var delivered []string
	postOK := func(ctx context.Context, req telemetrycontract.UsageIngestRequest) (*telemetrycontract.UsageIngestResponse, error) {
		for _, ev := range req.Events {
			delivered = append(delivered, ev.EventID)
		}
		return &telemetrycontract.UsageIngestResponse{Accepted: len(req.Events)}, nil
	}
	stats2, err := DrainOutboxOnce(context.Background(), homeDir, nil, postOK, "hub-1")
	if err != nil {
		t.Fatalf("retry DrainOutboxOnce error: %v", err)
	}
	if stats2.EventsDrained != 2 || stats2.EventsPending != 0 {
		t.Fatalf("expected 2 drained / 0 pending on retry, got %+v", stats2)
	}
	if len(delivered) != 2 {
		t.Fatalf("delivered = %v, want 2 events", delivered)
	}
}

func TestDrainOutboxOnce_PinnedHubMismatchRefuses(t *testing.T) {
	homeDir := t.TempDir()
	outboxDir := HubAnalyticsOutboxDirFor(homeDir)
	ob, err := OpenAnalyticsOutbox(outboxDir)
	if err != nil {
		t.Fatalf("OpenAnalyticsOutbox: %v", err)
	}
	if _, err := ob.PinHubID("hub-old"); err != nil {
		t.Fatalf("PinHubID: %v", err)
	}
	if _, err := ob.AppendUsage(makeHarvestTestUsageEvent("ev-1", "run-1", "agent-1")); err != nil {
		t.Fatalf("AppendUsage: %v", err)
	}

	called := false
	post := func(ctx context.Context, req telemetrycontract.UsageIngestRequest) (*telemetrycontract.UsageIngestResponse, error) {
		called = true
		return &telemetrycontract.UsageIngestResponse{Accepted: len(req.Events)}, nil
	}

	stats, err := DrainOutboxOnce(context.Background(), homeDir, nil, post, "hub-new")
	if err != nil {
		t.Fatalf("DrainOutboxOnce error: %v", err)
	}
	if !stats.HubMismatch {
		t.Fatalf("expected HubMismatch=true, got %+v", stats)
	}
	if stats.EventsDrained != 0 {
		t.Fatalf("expected 0 EventsDrained on hub mismatch, got %d", stats.EventsDrained)
	}
	if called {
		t.Fatal("post should not be called on hub mismatch")
	}
	// Verify hub_id file is unchanged.
	pinned, err := os.ReadFile(filepath.Join(outboxDir, "hub_id"))
	if err != nil {
		t.Fatalf("read hub_id: %v", err)
	}
	if string(pinned) != "hub-old" {
		t.Fatalf("hub_id mutated to %q, want hub-old", string(pinned))
	}
}

func TestDrainOutboxOnce_BoundedLockTimeout(t *testing.T) {
	homeDir := t.TempDir()
	outboxDir := HubAnalyticsOutboxDirFor(homeDir)
	ob, err := OpenAnalyticsOutbox(outboxDir)
	if err != nil {
		t.Fatalf("OpenAnalyticsOutbox: %v", err)
	}
	if _, err := ob.PinHubID("hub-1"); err != nil {
		t.Fatalf("PinHubID: %v", err)
	}
	// Hold the outbox lock in this test.
	unlock, err := ob.lock()
	if err != nil {
		t.Fatalf("lock: %v", err)
	}
	defer unlock()

	ctx, cancel := context.WithTimeout(context.Background(), 150*time.Millisecond)
	defer cancel()
	post := func(ctx context.Context, req telemetrycontract.UsageIngestRequest) (*telemetrycontract.UsageIngestResponse, error) {
		return &telemetrycontract.UsageIngestResponse{}, nil
	}
	_, err = DrainOutboxOnce(ctx, homeDir, nil, post, "hub-1")
	if !errors.Is(err, ErrAnalyticsOutboxLocked) {
		t.Fatalf("expected ErrAnalyticsOutboxLocked, got %v", err)
	}
}

func TestDrainOutboxOnce_PreservesOwnerAsRoot(t *testing.T) {
	homeDir := t.TempDir()
	outboxDir := HubAnalyticsOutboxDirFor(homeDir)
	ob, err := OpenAnalyticsOutbox(outboxDir)
	if err != nil {
		t.Fatalf("OpenAnalyticsOutbox: %v", err)
	}
	if _, err := ob.PinHubID("hub-1"); err != nil {
		t.Fatalf("PinHubID: %v", err)
	}
	if _, err := ob.AppendUsage(makeHarvestTestUsageEvent("ev-1", "run-1", "agent-1")); err != nil {
		t.Fatalf("AppendUsage: %v", err)
	}
	// Finalize into ready-1.jsonl so DrainOutboxOnce atomically writes cursor
	// (exercising root fchown on the cursor temp file).
	if _, err := ob.finalize(context.Background(), "hub-1"); err != nil {
		t.Fatalf("finalize: %v", err)
	}

	origGeteuid := outboxGeteuid
	origFchown := outboxFchown
	t.Cleanup(func() {
		outboxGeteuid = origGeteuid
		outboxFchown = origFchown
	})
	outboxGeteuid = func() int { return 0 }
	var chowned []OutboxOwner
	outboxFchown = func(_ int, uid, gid int) error {
		chowned = append(chowned, OutboxOwner{UID: uid, GID: gid})
		return nil
	}

	wantOwner := &OutboxOwner{UID: 1000, GID: 1000}
	post := func(ctx context.Context, req telemetrycontract.UsageIngestRequest) (*telemetrycontract.UsageIngestResponse, error) {
		return &telemetrycontract.UsageIngestResponse{Accepted: len(req.Events)}, nil
	}
	stats, err := DrainOutboxOnce(context.Background(), homeDir, wantOwner, post, "hub-1")
	if err != nil {
		t.Fatalf("DrainOutboxOnce error: %v", err)
	}
	if stats.EventsDrained != 1 {
		t.Fatalf("EventsDrained = %d, want 1", stats.EventsDrained)
	}
	if len(chowned) == 0 {
		t.Fatal("expected root fchown calls for created cursor temp file")
	}
	for _, got := range chowned {
		if got != *wantOwner {
			t.Errorf("fchowned to %+v, want %+v", got, *wantOwner)
		}
	}
}

func TestDrainOutboxOnce_HostileSymlinkMatrix(t *testing.T) {
	const victimInitial = "ssh-ed25519 LEGITIMATE user@host\n"

	postOK := func(ctx context.Context, req telemetrycontract.UsageIngestRequest) (*telemetrycontract.UsageIngestResponse, error) {
		return &telemetrycontract.UsageIngestResponse{Accepted: len(req.Events)}, nil
	}

	// 1. Directory-level symlinks: .scion and analytics-outbox-hub.
	t.Run("symlink_.scion", func(t *testing.T) {
		homeDir := t.TempDir()
		victimDir := t.TempDir()
		if err := os.Symlink(victimDir, filepath.Join(homeDir, ".scion")); err != nil {
			t.Fatalf("symlink: %v", err)
		}
		_, err := DrainOutboxOnce(context.Background(), homeDir, nil, postOK, "hub-1")
		if !errors.Is(err, privatefs.ErrReparsePoint) {
			t.Fatalf("expected ErrReparsePoint, got %v", err)
		}
		entries, _ := os.ReadDir(victimDir)
		if len(entries) != 0 {
			t.Fatalf("victim dir mutated: %v", entries)
		}
	})

	t.Run("symlink_analytics-outbox-hub", func(t *testing.T) {
		homeDir := t.TempDir()
		victimDir := t.TempDir()
		if err := os.MkdirAll(filepath.Join(homeDir, ".scion"), 0o700); err != nil {
			t.Fatalf("mkdir: %v", err)
		}
		if err := os.Symlink(victimDir, filepath.Join(homeDir, ".scion", hubAnalyticsOutboxName)); err != nil {
			t.Fatalf("symlink: %v", err)
		}
		_, err := DrainOutboxOnce(context.Background(), homeDir, nil, postOK, "hub-1")
		if !errors.Is(err, privatefs.ErrReparsePoint) {
			t.Fatalf("expected ErrReparsePoint, got %v", err)
		}
		entries, _ := os.ReadDir(victimDir)
		if len(entries) != 0 {
			t.Fatalf("victim dir mutated: %v", entries)
		}
	})

	// 2. File-level symlinks inside analytics-outbox-hub.
	fileTargets := []string{
		"lock",
		"hub_id",
		"staging.jsonl",
		"finalizing-00000000000000000001.jsonl",
		"ready-1.jsonl",
		"cursor",
		"dead_letter.jsonl",
		"dead_letters",
	}
	for _, targetName := range fileTargets {
		t.Run("symlink_"+targetName, func(t *testing.T) {
			homeDir := t.TempDir()
			outboxDir := HubAnalyticsOutboxDirFor(homeDir)
			if err := os.MkdirAll(outboxDir, 0o700); err != nil {
				t.Fatalf("mkdir: %v", err)
			}
			// Seed valid hub_id and staging (including attacker non-JSON line
			// for the dead_letter.jsonl PoC) unless the target itself is hub_id/staging.
			if targetName != "hub_id" {
				if err := os.WriteFile(filepath.Join(outboxDir, "hub_id"), []byte("hub-1"), 0o600); err != nil {
					t.Fatalf("write hub_id: %v", err)
				}
			}
			if targetName != "staging.jsonl" {
				if err := os.WriteFile(filepath.Join(outboxDir, "staging.jsonl"), []byte("ssh-ed25519 ATTACKER evil\n"), 0o600); err != nil {
					t.Fatalf("write staging: %v", err)
				}
			}

			victimFile := filepath.Join(t.TempDir(), "authorized_keys")
			if err := os.WriteFile(victimFile, []byte(victimInitial), 0o600); err != nil {
				t.Fatalf("write victim: %v", err)
			}
			if err := os.Symlink(victimFile, filepath.Join(outboxDir, targetName)); err != nil {
				t.Fatalf("symlink %s: %v", targetName, err)
			}

			_, err := DrainOutboxOnce(context.Background(), homeDir, nil, postOK, "hub-1")
			if !errors.Is(err, privatefs.ErrReparsePoint) {
				t.Fatalf("symlink %s: expected ErrReparsePoint, got %v", targetName, err)
			}
			got, rerr := os.ReadFile(victimFile)
			if rerr != nil {
				t.Fatalf("read victim: %v", rerr)
			}
			if string(got) != victimInitial {
				t.Fatalf("victim file was modified via symlink %s: got %q", targetName, string(got))
			}
		})
	}
}

func TestDrainOutboxOnce_RefusesHardLinkAsRoot(t *testing.T) {
	homeDir := t.TempDir()
	outboxDir := HubAnalyticsOutboxDirFor(homeDir)
	if err := os.MkdirAll(outboxDir, 0o700); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	if err := os.WriteFile(filepath.Join(outboxDir, "hub_id"), []byte("hub-1"), 0o600); err != nil {
		t.Fatalf("write hub_id: %v", err)
	}

	const victimInitial = "root-owned-target\n"
	victimFile := filepath.Join(t.TempDir(), "victim")
	if err := os.WriteFile(victimFile, []byte(victimInitial), 0o600); err != nil {
		t.Fatalf("write victim: %v", err)
	}
	if err := os.Link(victimFile, filepath.Join(outboxDir, "staging.jsonl")); err != nil {
		t.Fatalf("hard link: %v", err)
	}

	origGeteuid := outboxGeteuid
	origFchown := outboxFchown
	t.Cleanup(func() {
		outboxGeteuid = origGeteuid
		outboxFchown = origFchown
	})
	outboxGeteuid = func() int { return 0 }
	outboxFchown = func(int, int, int) error { return nil }

	postOK := func(ctx context.Context, req telemetrycontract.UsageIngestRequest) (*telemetrycontract.UsageIngestResponse, error) {
		return &telemetrycontract.UsageIngestResponse{Accepted: len(req.Events)}, nil
	}
	_, err := DrainOutboxOnce(context.Background(), homeDir, &OutboxOwner{UID: 1000, GID: 1000}, postOK, "hub-1")
	if !errors.Is(err, ErrOutboxHardLinkRefused) {
		t.Fatalf("expected ErrOutboxHardLinkRefused as root, got %v", err)
	}
	got, rerr := os.ReadFile(victimFile)
	if rerr != nil {
		t.Fatalf("read victim: %v", rerr)
	}
	if string(got) != victimInitial {
		t.Fatalf("victim file mutated: %q", string(got))
	}
}

func TestDrainOutboxOnce_SparseMultiHundredMiBNoNewline(t *testing.T) {
	homeDir := t.TempDir()
	outboxDir := HubAnalyticsOutboxDirFor(homeDir)
	if err := os.MkdirAll(outboxDir, 0o700); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	if err := os.WriteFile(filepath.Join(outboxDir, "hub_id"), []byte("hub-1"), 0o600); err != nil {
		t.Fatalf("write hub_id: %v", err)
	}
	// Create a 512 MiB sparse staging.jsonl with zero newlines (costs no disk).
	f, err := os.OpenFile(filepath.Join(outboxDir, "staging.jsonl"), os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		t.Fatalf("create sparse staging: %v", err)
	}
	if err := f.Truncate(512 << 20); err != nil {
		_ = f.Close()
		t.Fatalf("truncate sparse staging: %v", err)
	}
	_ = f.Close()

	var before, after runtime.MemStats
	runtime.ReadMemStats(&before)
	start := time.Now()
	ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancel()

	postOK := func(ctx context.Context, req telemetrycontract.UsageIngestRequest) (*telemetrycontract.UsageIngestResponse, error) {
		return &telemetrycontract.UsageIngestResponse{Accepted: len(req.Events)}, nil
	}
	_, err = DrainOutboxOnce(ctx, homeDir, nil, postOK, "hub-1")
	elapsed := time.Since(start)
	runtime.ReadMemStats(&after)

	if !errors.Is(err, ErrOutboxTooLarge) {
		t.Fatalf("expected ErrOutboxTooLarge for 512 MiB sparse staging, got %v", err)
	}
	if elapsed >= 200*time.Millisecond {
		t.Fatalf("expected immediate refusal before 200ms deadline, took %v", elapsed)
	}
	if delta := after.TotalAlloc - before.TotalAlloc; delta > 8<<20 {
		t.Fatalf("excessive allocation %d bytes on 512 MiB sparse file", delta)
	}
}

func TestDrainOutboxOnce_ReadyFile100MiBLine(t *testing.T) {
	homeDir := t.TempDir()
	outboxDir := HubAnalyticsOutboxDirFor(homeDir)
	if err := os.MkdirAll(outboxDir, 0o700); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	if err := os.WriteFile(filepath.Join(outboxDir, "hub_id"), []byte("hub-1"), 0o600); err != nil {
		t.Fatalf("write hub_id: %v", err)
	}
	// Create a 100 MiB sparse ready-1.jsonl ending in '\n' (one 100 MiB line).
	f, err := os.OpenFile(filepath.Join(outboxDir, "ready-1.jsonl"), os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		t.Fatalf("create sparse ready: %v", err)
	}
	if _, err := f.WriteAt([]byte{'\n'}, (100<<20)-1); err != nil {
		_ = f.Close()
		t.Fatalf("write trailing newline: %v", err)
	}
	_ = f.Close()

	var before, after runtime.MemStats
	runtime.ReadMemStats(&before)
	start := time.Now()
	ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancel()

	postOK := func(ctx context.Context, req telemetrycontract.UsageIngestRequest) (*telemetrycontract.UsageIngestResponse, error) {
		return &telemetrycontract.UsageIngestResponse{Accepted: len(req.Events)}, nil
	}
	_, err = DrainOutboxOnce(ctx, homeDir, nil, postOK, "hub-1")
	elapsed := time.Since(start)
	runtime.ReadMemStats(&after)

	if !errors.Is(err, ErrOutboxTooLarge) {
		t.Fatalf("expected ErrOutboxTooLarge for 100 MiB ready line, got %v", err)
	}
	if elapsed >= 200*time.Millisecond {
		t.Fatalf("expected immediate refusal before 200ms deadline, took %v", elapsed)
	}
	if delta := after.TotalAlloc - before.TotalAlloc; delta > 8<<20 {
		t.Fatalf("excessive allocation %d bytes on 100 MiB ready file", delta)
	}
}

func TestDrainOutboxOnce_OversizedLineWithinCapSkippedAndCounted(t *testing.T) {
	homeDir := t.TempDir()
	outboxDir := HubAnalyticsOutboxDirFor(homeDir)
	if err := os.MkdirAll(outboxDir, 0o700); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	if err := os.WriteFile(filepath.Join(outboxDir, "hub_id"), []byte("hub-1"), 0o600); err != nil {
		t.Fatalf("write hub_id: %v", err)
	}
	// One 256 KiB line (> analyticsMaxLineBytes = 64 KiB, well under 64 MiB file cap)
	// followed by one valid usage event.
	validEv := makeHarvestTestUsageEvent("ev-after-big", "run-1", "agent-1")
	validEv.ProducerEpoch = "ep-1"
	validEv.ProducerSeq = 1
	validEv.SourceOccurrence = 1
	validLine, err := json.Marshal(validEv)
	if err != nil {
		t.Fatalf("marshal valid event: %v", err)
	}
	var content bytes.Buffer
	content.Write(bytes.Repeat([]byte("A"), 256<<10))
	content.WriteByte('\n')
	content.Write(validLine)
	content.WriteByte('\n')
	if err := os.WriteFile(filepath.Join(outboxDir, "staging.jsonl"), content.Bytes(), 0o600); err != nil {
		t.Fatalf("write staging: %v", err)
	}

	var received []string
	postOK := func(ctx context.Context, req telemetrycontract.UsageIngestRequest) (*telemetrycontract.UsageIngestResponse, error) {
		for _, ev := range req.Events {
			received = append(received, ev.EventID)
		}
		return &telemetrycontract.UsageIngestResponse{Accepted: len(req.Events)}, nil
	}
	stats, err := DrainOutboxOnce(context.Background(), homeDir, nil, postOK, "hub-1")
	if err != nil {
		t.Fatalf("DrainOutboxOnce error: %v", err)
	}
	if stats.EventsDrained != 1 || stats.EventsDropped != 1 || stats.EventsPending != 0 {
		t.Fatalf("expected drained=1 dropped=1 pending=0, got %+v", stats)
	}
	if len(received) != 1 || received[0] != "ev-after-big" {
		t.Fatalf("received = %v, want [ev-after-big]", received)
	}
}

func TestDrainOutboxOnce_PerDrainCapAndCanceledCtx(t *testing.T) {
	homeDir := t.TempDir()
	outboxDir := HubAnalyticsOutboxDirFor(homeDir)
	if err := os.MkdirAll(outboxDir, 0o700); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	if err := os.WriteFile(filepath.Join(outboxDir, "hub_id"), []byte("hub-1"), 0o600); err != nil {
		t.Fatalf("write hub_id: %v", err)
	}
	// Two 128 KiB files exceed a tightened 200 KiB per-drain cap while each is under per-file cap.
	chunk := append(bytes.Repeat([]byte("x"), 128<<10), '\n')
	if err := os.WriteFile(filepath.Join(outboxDir, "ready-1.jsonl"), chunk, 0o600); err != nil {
		t.Fatalf("write ready-1: %v", err)
	}
	if err := os.WriteFile(filepath.Join(outboxDir, "ready-2.jsonl"), chunk, 0o600); err != nil {
		t.Fatalf("write ready-2: %v", err)
	}

	origDrain := brokerMaxDrainBytes
	t.Cleanup(func() { brokerMaxDrainBytes = origDrain })
	brokerMaxDrainBytes = 200 << 10

	postOK := func(ctx context.Context, req telemetrycontract.UsageIngestRequest) (*telemetrycontract.UsageIngestResponse, error) {
		return &telemetrycontract.UsageIngestResponse{Accepted: len(req.Events)}, nil
	}
	_, err := DrainOutboxOnce(context.Background(), homeDir, nil, postOK, "hub-1")
	if !errors.Is(err, ErrOutboxTooLarge) {
		t.Fatalf("expected ErrOutboxTooLarge when cumulative files exceed drain cap, got %v", err)
	}
}

func TestDrainOutboxOnce_EventsDroppedAndNoCursorContentEcho(t *testing.T) {
	t.Run("permanent_reject_and_unparseable_counted", func(t *testing.T) {
		homeDir := t.TempDir()
		outboxDir := HubAnalyticsOutboxDirFor(homeDir)
		if err := os.MkdirAll(outboxDir, 0o700); err != nil {
			t.Fatalf("mkdir: %v", err)
		}
		if err := os.WriteFile(filepath.Join(outboxDir, "hub_id"), []byte("hub-1"), 0o600); err != nil {
			t.Fatalf("write hub_id: %v", err)
		}
		evPerm := makeHarvestTestUsageEvent("ev-perm-reject", "run-1", "agent-1")
		evPerm.ProducerEpoch = "ep-1"
		evPerm.ProducerSeq = 1
		evPerm.SourceOccurrence = 1
		validEv, _ := json.Marshal(evPerm)
		var content bytes.Buffer
		content.WriteString("not-json-at-all\n")
		content.Write(validEv)
		content.WriteByte('\n')
		if err := os.WriteFile(filepath.Join(outboxDir, "staging.jsonl"), content.Bytes(), 0o600); err != nil {
			t.Fatalf("write staging: %v", err)
		}

		postPermFail := func(ctx context.Context, req telemetrycontract.UsageIngestRequest) (*telemetrycontract.UsageIngestResponse, error) {
			return nil, PermanentSendError(errors.New("400 bad request"))
		}
		stats, err := DrainOutboxOnce(context.Background(), homeDir, nil, postPermFail, "hub-1")
		if err != nil {
			t.Fatalf("DrainOutboxOnce error: %v", err)
		}
		if stats.EventsDrained != 0 || stats.EventsDropped != 2 {
			t.Fatalf("expected drained=0 dropped=2, got %+v", stats)
		}
	})

	t.Run("corrupt_cursor_does_not_echo_file_content", func(t *testing.T) {
		homeDir := t.TempDir()
		outboxDir := HubAnalyticsOutboxDirFor(homeDir)
		if err := os.MkdirAll(outboxDir, 0o700); err != nil {
			t.Fatalf("mkdir: %v", err)
		}
		if err := os.WriteFile(filepath.Join(outboxDir, "hub_id"), []byte("hub-1"), 0o600); err != nil {
			t.Fatalf("write hub_id: %v", err)
		}
		const secretSentinel = "SECRET_AGENT_CURSOR_BYTES"
		if err := os.WriteFile(filepath.Join(outboxDir, "cursor"), []byte(secretSentinel+"\n"), 0o600); err != nil {
			t.Fatalf("write cursor: %v", err)
		}
		postOK := func(ctx context.Context, req telemetrycontract.UsageIngestRequest) (*telemetrycontract.UsageIngestResponse, error) {
			return &telemetrycontract.UsageIngestResponse{Accepted: len(req.Events)}, nil
		}
		_, err := DrainOutboxOnce(context.Background(), homeDir, nil, postOK, "hub-1")
		if err == nil {
			t.Fatal("expected error for corrupt cursor")
		}
		if strings.Contains(err.Error(), secretSentinel) {
			t.Fatalf("error echoed agent file content: %v", err)
		}
	})

	t.Run("torn_trailing_fragment_counted_as_dropped", func(t *testing.T) {
		homeDir := t.TempDir()
		outboxDir := HubAnalyticsOutboxDirFor(homeDir)
		if err := os.MkdirAll(outboxDir, 0o700); err != nil {
			t.Fatalf("mkdir: %v", err)
		}
		if err := os.WriteFile(filepath.Join(outboxDir, "hub_id"), []byte("hub-1"), 0o600); err != nil {
			t.Fatalf("write hub_id: %v", err)
		}
		// One valid event followed by an unterminated torn fragment (no '\n').
		evValid := makeHarvestTestUsageEvent("ev-before-torn", "run-1", "agent-1")
		evValid.ProducerEpoch = "ep-1"
		evValid.ProducerSeq = 1
		evValid.SourceOccurrence = 1
		validLine, _ := json.Marshal(evValid)
		var content bytes.Buffer
		content.Write(validLine)
		content.WriteByte('\n')
		content.WriteString(`{"event_id":"torn-no-newline`)
		if err := os.WriteFile(filepath.Join(outboxDir, "staging.jsonl"), content.Bytes(), 0o600); err != nil {
			t.Fatalf("write staging: %v", err)
		}

		postOK := func(ctx context.Context, req telemetrycontract.UsageIngestRequest) (*telemetrycontract.UsageIngestResponse, error) {
			return &telemetrycontract.UsageIngestResponse{Accepted: len(req.Events)}, nil
		}
		stats, err := DrainOutboxOnce(context.Background(), homeDir, nil, postOK, "hub-1")
		if err != nil {
			t.Fatalf("DrainOutboxOnce error: %v", err)
		}
		if stats.EventsDrained != 1 || stats.EventsDropped != 1 || stats.EventsPending != 0 {
			t.Fatalf("expected drained=1 dropped=1 pending=0 for torn fragment, got %+v", stats)
		}
	})

	t.Run("invalid_utf8_filename_not_echoed_in_error", func(t *testing.T) {
		homeDir := t.TempDir()
		outboxDir := HubAnalyticsOutboxDirFor(homeDir)
		if err := os.MkdirAll(outboxDir, 0o700); err != nil {
			t.Fatalf("mkdir: %v", err)
		}
		if err := os.WriteFile(filepath.Join(outboxDir, "hub_id"), []byte("hub-1"), 0o600); err != nil {
			t.Fatalf("write hub_id: %v", err)
		}
		// Plant a symlink with invalid UTF-8 bytes and an agent-chosen marker.
		evilName := "finalizing-\xff\xfe-evil.jsonl"
		if err := os.Symlink("/etc/hosts", filepath.Join(outboxDir, evilName)); err != nil {
			t.Fatalf("symlink: %v", err)
		}
		postOK := func(ctx context.Context, req telemetrycontract.UsageIngestRequest) (*telemetrycontract.UsageIngestResponse, error) {
			return &telemetrycontract.UsageIngestResponse{Accepted: len(req.Events)}, nil
		}
		_, err := DrainOutboxOnce(context.Background(), homeDir, nil, postOK, "hub-1")
		if !errors.Is(err, privatefs.ErrReparsePoint) {
			t.Fatalf("expected ErrReparsePoint for symlinked finalizing file, got %v", err)
		}
		if strings.Contains(err.Error(), "evil") {
			t.Fatalf("error echoed agent-chosen filename: %q", err.Error())
		}
		if !utf8.ValidString(err.Error()) {
			t.Fatalf("error string contains invalid UTF-8: %q", err.Error())
		}
	})
}

func TestDrainOutboxOnce_LockTimeoutDoesNotLeakGoroutinesOrFDs(t *testing.T) {
	homeDir := t.TempDir()
	outboxDir := HubAnalyticsOutboxDirFor(homeDir)
	if err := os.MkdirAll(outboxDir, 0o700); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	if err := os.WriteFile(filepath.Join(outboxDir, "hub_id"), []byte("hub-1"), 0o600); err != nil {
		t.Fatalf("write hub_id: %v", err)
	}
	lockPath := filepath.Join(outboxDir, "lock")
	holder, err := os.OpenFile(lockPath, os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		t.Fatalf("open lock holder: %v", err)
	}
	defer func() {
		_ = unix.Flock(int(holder.Fd()), unix.LOCK_UN)
		_ = holder.Close()
	}()
	if err := unix.Flock(int(holder.Fd()), unix.LOCK_EX|unix.LOCK_NB); err != nil {
		t.Fatalf("flock holder: %v", err)
	}

	postOK := func(ctx context.Context, req telemetrycontract.UsageIngestRequest) (*telemetrycontract.UsageIngestResponse, error) {
		return &telemetrycontract.UsageIngestResponse{Accepted: len(req.Events)}, nil
	}

	countFDs := func() (int, bool) {
		entries, err := os.ReadDir("/proc/self/fd")
		if err != nil {
			return 0, false
		}
		return len(entries), true
	}

	// Warm up once before taking baselines.
	ctx0, cancel0 := context.WithTimeout(context.Background(), 30*time.Millisecond)
	_, err0 := DrainOutboxOnce(ctx0, homeDir, nil, postOK, "hub-1")
	cancel0()
	if !errors.Is(err0, ErrAnalyticsOutboxLocked) && !errors.Is(err0, context.DeadlineExceeded) {
		t.Fatalf("warmup expected lock timeout or deadline exceeded, got %v", err0)
	}
	runtime.GC()
	baseGoroutines := runtime.NumGoroutine()
	baseFDs, hasProcFD := countFDs()

	const attempts = 6
	for i := 0; i < attempts; i++ {
		ctx, cancel := context.WithTimeout(context.Background(), 25*time.Millisecond)
		_, derr := DrainOutboxOnce(ctx, homeDir, nil, postOK, "hub-1")
		cancel()
		if !errors.Is(derr, ErrAnalyticsOutboxLocked) && !errors.Is(derr, context.DeadlineExceeded) {
			t.Fatalf("attempt %d: expected lock timeout or deadline exceeded, got %v", i, derr)
		}
	}

	runtime.GC()
	afterGoroutines := runtime.NumGoroutine()
	if afterGoroutines > baseGoroutines+2 {
		t.Fatalf("goroutines leaked across %d timed-out lock attempts: before=%d after=%d", attempts, baseGoroutines, afterGoroutines)
	}
	if hasProcFD {
		afterFDs, _ := countFDs()
		if afterFDs > baseFDs+1 {
			t.Fatalf("file descriptors leaked across %d timed-out lock attempts: before=%d after=%d", attempts, baseFDs, afterFDs)
		}
	}
}

func TestDrainOutboxOnce_RefusesCharDeviceWithoutOpening(t *testing.T) {
	if os.Geteuid() != 0 {
		t.Skip("mknod char device test requires root (euid == 0)")
	}
	postOK := func(ctx context.Context, req telemetrycontract.UsageIngestRequest) (*telemetrycontract.UsageIngestResponse, error) {
		return &telemetrycontract.UsageIngestResponse{Accepted: len(req.Events)}, nil
	}

	t.Run("char_device_at_lock", func(t *testing.T) {
		homeDir := t.TempDir()
		outboxDir := HubAnalyticsOutboxDirFor(homeDir)
		if err := os.MkdirAll(outboxDir, 0o700); err != nil {
			t.Fatalf("mkdir: %v", err)
		}
		if err := os.WriteFile(filepath.Join(outboxDir, "hub_id"), []byte("hub-1"), 0o600); err != nil {
			t.Fatalf("write hub_id: %v", err)
		}
		// Unopenable char device 511:0 (no driver; open() fails with ENXIO)
		// planted at outbox lock must be refused via O_PATH+fstat before any
		// open() call.
		if err := unix.Mknod(filepath.Join(outboxDir, "lock"), unix.S_IFCHR|0o600, int(unix.Mkdev(511, 0))); err != nil {
			t.Fatalf("mknod lock: %v", err)
		}
		_, err := DrainOutboxOnce(context.Background(), homeDir, nil, postOK, "hub-1")
		if err == nil || errors.Is(err, unix.ENXIO) || !strings.Contains(err.Error(), "non-regular") {
			t.Fatalf("expected non-regular refusal (without ENXIO open) for char device at lock, got %v", err)
		}
	})

	t.Run("char_device_at_staging", func(t *testing.T) {
		homeDir := t.TempDir()
		outboxDir := HubAnalyticsOutboxDirFor(homeDir)
		if err := os.MkdirAll(outboxDir, 0o700); err != nil {
			t.Fatalf("mkdir: %v", err)
		}
		if err := os.WriteFile(filepath.Join(outboxDir, "hub_id"), []byte("hub-1"), 0o600); err != nil {
			t.Fatalf("write hub_id: %v", err)
		}
		if err := unix.Mknod(filepath.Join(outboxDir, "staging.jsonl"), unix.S_IFCHR|0o600, int(unix.Mkdev(511, 0))); err != nil {
			t.Fatalf("mknod staging.jsonl: %v", err)
		}
		_, err := DrainOutboxOnce(context.Background(), homeDir, nil, postOK, "hub-1")
		if err == nil || errors.Is(err, unix.ENXIO) || !strings.Contains(err.Error(), "non-regular") {
			t.Fatalf("expected non-regular refusal (without ENXIO open) for char device at staging.jsonl, got %v", err)
		}
	})
}

func TestDrainOutboxOnce_CoexistsWithRelocatedParkingDir(t *testing.T) {
	homeDir := t.TempDir()
	outboxDir := HubAnalyticsOutboxDirFor(homeDir)
	parkedDir := filepath.Join(outboxDir, "relocated", "hub-old")
	if err := os.MkdirAll(parkedDir, 0o700); err != nil {
		t.Fatalf("mkdir parkedDir: %v", err)
	}
	if err := os.WriteFile(filepath.Join(outboxDir, "hub_id"), []byte("hub-new\n"), 0o600); err != nil {
		t.Fatalf("write hub_id: %v", err)
	}

	// Parked event belonging to hub-old under relocated/hub-old/ready-1.jsonl.
	oldEv := makeHarvestTestUsageEvent("ev-parked-old", "run-old", "agent-1")
	oldEv.HubID = "hub-old"
	oldEv.ProducerEpoch = "ep-old"
	oldEv.ProducerSeq = 1
	oldEv.SourceOccurrence = 1
	oldLine, _ := json.Marshal(oldEv)
	parkedFile := filepath.Join(parkedDir, "ready-1.jsonl")
	if err := os.WriteFile(parkedFile, append(oldLine, '\n'), 0o600); err != nil {
		t.Fatalf("write parked ready: %v", err)
	}

	// Active event belonging to hub-new in top-level staging.jsonl.
	newEv := makeHarvestTestUsageEvent("ev-active-new", "run-new", "agent-1")
	newEv.ProducerEpoch = "ep-new"
	newEv.ProducerSeq = 1
	newEv.SourceOccurrence = 1
	newLine, _ := json.Marshal(newEv)
	if err := os.WriteFile(filepath.Join(outboxDir, "staging.jsonl"), append(newLine, '\n'), 0o600); err != nil {
		t.Fatalf("write staging: %v", err)
	}

	var deliveredIDs []string
	postOK := func(ctx context.Context, req telemetrycontract.UsageIngestRequest) (*telemetrycontract.UsageIngestResponse, error) {
		for _, ev := range req.Events {
			deliveredIDs = append(deliveredIDs, ev.EventID)
		}
		return &telemetrycontract.UsageIngestResponse{Accepted: len(req.Events)}, nil
	}

	stats, err := DrainOutboxOnce(context.Background(), homeDir, nil, postOK, "hub-new")
	if err != nil {
		t.Fatalf("DrainOutboxOnce error: %v", err)
	}
	if stats.HubMismatch {
		t.Fatalf("expected HubMismatch=false when relocated/ is a parking directory, got %+v", stats)
	}
	if stats.EventsDrained != 1 || stats.EventsPending != 0 {
		t.Fatalf("expected 1 drained, 0 pending, got %+v", stats)
	}
	if len(deliveredIDs) != 1 || deliveredIDs[0] != "ev-active-new" {
		t.Fatalf("expected only active hub-new event delivered, got %v", deliveredIDs)
	}
	// Parked file under relocated/hub-old/ must remain untouched.
	if _, err := os.Stat(parkedFile); err != nil {
		t.Fatalf("parked file under relocated/ was modified or removed: %v", err)
	}

	// Symlinked relocated entry must still be refused.
	symlinkHome := t.TempDir()
	symlinkOutbox := HubAnalyticsOutboxDirFor(symlinkHome)
	if err := os.MkdirAll(symlinkOutbox, 0o700); err != nil {
		t.Fatalf("mkdir symlinkOutbox: %v", err)
	}
	if err := os.WriteFile(filepath.Join(symlinkOutbox, "hub_id"), []byte("hub-new\n"), 0o600); err != nil {
		t.Fatalf("write hub_id: %v", err)
	}
	if err := os.Symlink(t.TempDir(), filepath.Join(symlinkOutbox, "relocated")); err != nil {
		t.Fatalf("symlink relocated: %v", err)
	}
	_, err = DrainOutboxOnce(context.Background(), symlinkHome, nil, postOK, "hub-new")
	if !errors.Is(err, privatefs.ErrReparsePoint) {
		t.Fatalf("expected ErrReparsePoint for symlinked relocated dir, got %v", err)
	}
}
