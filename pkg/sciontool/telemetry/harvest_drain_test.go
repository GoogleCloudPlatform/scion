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
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/telemetrycontract"
	"github.com/GoogleCloudPlatform/scion/pkg/util/privatefs"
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
