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

package shipper

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"testing"
)

type stubShipperUploader struct {
	shipFn func(ctx context.Context, seg Segment) (ShipResult, error)
}

func (u *stubShipperUploader) Ship(ctx context.Context, seg Segment) (ShipResult, error) {
	if u.shipFn != nil {
		return u.shipFn(ctx, seg)
	}
	return ShipResult{Outcome: OutcomeCommitted, SegmentID: "seg-1"}, nil
}

func TestShipper_NoCreateStateDir_MissingDirReturnsErrNoStateAndCreatesNothing(t *testing.T) {
	home := t.TempDir()
	sessPath := filepath.Join(home, ".claude", "projects", "p", "s.jsonl")
	if err := os.MkdirAll(filepath.Dir(sessPath), 0o755); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	if err := os.WriteFile(sessPath, []byte("{\"turn\":1}\n"), 0o600); err != nil {
		t.Fatalf("write: %v", err)
	}

	// Baseline, then remove .scion (simulating concurrent delete removing the state dir).
	baseSh, err := New(Config{HomeDir: home, RunID: "run-1", Harness: "claude"})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	if _, err := baseSh.Baseline(context.Background()); err != nil {
		t.Fatalf("Baseline: %v", err)
	}
	if err := os.RemoveAll(filepath.Join(home, ".scion")); err != nil {
		t.Fatalf("RemoveAll .scion: %v", err)
	}

	sh, err := New(Config{
		HomeDir:          home,
		RunID:            "run-1",
		Harness:          "claude",
		NoCreateStateDir: true,
		HarvestMode:      true,
		Uploader:         &stubShipperUploader{},
	})
	if err != nil {
		t.Fatalf("New harvest: %v", err)
	}
	_, err = sh.RunRound(context.Background(), RoundOptions{Final: true, Reason: "broker_harvest_pre_delete"})
	if !errors.Is(err, ErrNoState) {
		t.Fatalf("expected ErrNoState when .scion vanished, got %v", err)
	}
	if _, statErr := os.Stat(filepath.Join(home, ".scion")); !os.IsNotExist(statErr) {
		t.Fatalf("expected .scion to remain absent, stat err = %v", statErr)
	}
}

func TestShipper_HarvestMode_SkipsDiscoveryAndShipsTrackedOnly(t *testing.T) {
	home := t.TempDir()
	projDir := filepath.Join(home, ".claude", "projects", "p")
	if err := os.MkdirAll(projDir, 0o755); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	trackedPath := filepath.Join(projDir, "tracked.jsonl")
	if err := os.WriteFile(trackedPath, []byte("{\"pre\":true}\n"), 0o600); err != nil {
		t.Fatalf("write tracked: %v", err)
	}

	baseSh, err := New(Config{HomeDir: home, RunID: "run-1", Harness: "claude"})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	if _, err := baseSh.Baseline(context.Background()); err != nil {
		t.Fatalf("Baseline: %v", err)
	}

	// Create many extra files that would blow a tight discovery cap, plus append to tracked.
	for i := 0; i < 30; i++ {
		p := filepath.Join(projDir, fmt.Sprintf("extra-%02d.jsonl", i))
		if err := os.WriteFile(p, []byte("{\"untracked\":true}\n"), 0o600); err != nil {
			t.Fatalf("write extra: %v", err)
		}
	}
	f, err := os.OpenFile(trackedPath, os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		t.Fatalf("open tracked: %v", err)
	}
	_, _ = f.WriteString("{\"post\":true}\n")
	_ = f.Close()

	origMax := maxDiscoverEntries
	t.Cleanup(func() { maxDiscoverEntries = origMax })
	maxDiscoverEntries = 5 // DiscoverContext would fail immediately if called.

	var shippedPaths []string
	sh, err := New(Config{
		HomeDir:          home,
		RunID:            "run-1",
		Harness:          "claude",
		HarvestMode:      true,
		NoCreateStateDir: true,
		Uploader: &stubShipperUploader{
			shipFn: func(_ context.Context, seg Segment) (ShipResult, error) {
				shippedPaths = append(shippedPaths, seg.NativeRelativePath)
				return ShipResult{Outcome: OutcomeCommitted, SegmentID: "seg-1"}, nil
			},
		},
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	res, err := sh.RunRound(context.Background(), RoundOptions{Final: true, Reason: "broker_harvest_pre_delete"})
	if err != nil {
		t.Fatalf("RunRound in HarvestMode failed: %v", err)
	}
	if res.SegmentsShipped != 1 || len(shippedPaths) != 1 || shippedPaths[0] != ".claude/projects/p/tracked.jsonl" {
		t.Fatalf("expected only tracked artifact shipped, got res=%+v paths=%v", res, shippedPaths)
	}
}

func TestDiscoverContext_EntryCapAndCanceledCtx(t *testing.T) {
	home := t.TempDir()
	projDir := filepath.Join(home, ".claude", "projects", "p")
	if err := os.MkdirAll(projDir, 0o755); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	for i := 0; i < 20; i++ {
		if err := os.WriteFile(filepath.Join(projDir, fmt.Sprintf("s-%02d.jsonl", i)), []byte("{}\n"), 0o600); err != nil {
			t.Fatalf("write: %v", err)
		}
	}
	spec, _ := HarnessSpecFor("claude")

	// Pre-canceled context returns context.Canceled.
	cctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := DiscoverContext(cctx, home, spec); !errors.Is(err, context.Canceled) {
		t.Fatalf("expected context.Canceled, got %v", err)
	}

	// Tight entry cap fails closed with ErrDiscoverLimitExceeded.
	origMax := maxDiscoverEntries
	t.Cleanup(func() { maxDiscoverEntries = origMax })
	maxDiscoverEntries = 10
	if _, err := DiscoverContext(context.Background(), home, spec); !errors.Is(err, ErrDiscoverLimitExceeded) {
		t.Fatalf("expected ErrDiscoverLimitExceeded, got %v", err)
	}
}

func TestPendingBytesForTracked_CountsTrackedOnlyNoPreBaseline(t *testing.T) {
	home := t.TempDir()
	projDir := filepath.Join(home, ".claude", "projects", "p")
	if err := os.MkdirAll(projDir, 0o755); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	trackedPath := filepath.Join(projDir, "tracked.jsonl")
	if err := os.WriteFile(trackedPath, []byte("1234567890\n"), 0o600); err != nil {
		t.Fatalf("write tracked: %v", err)
	}
	baseSh, err := New(Config{HomeDir: home, RunID: "run-1", Harness: "claude"})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	if _, err := baseSh.Baseline(context.Background()); err != nil {
		t.Fatalf("Baseline: %v", err)
	}

	// Append 5 bytes to tracked and write a huge untracked file.
	f, err := os.OpenFile(trackedPath, os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	_, _ = f.WriteString("abcd\n")
	_ = f.Close()
	if err := os.WriteFile(filepath.Join(projDir, "untracked.jsonl"), make([]byte, 4096), 0o600); err != nil {
		t.Fatalf("write untracked: %v", err)
	}

	st, exists, err := LoadState(home)
	if err != nil || !exists {
		t.Fatalf("LoadState: exists=%v err=%v", exists, err)
	}
	spec, _ := HarnessSpecFor("claude")
	pending, _ := PendingBytesForTracked(context.Background(), home, spec, st)
	if pending != 5 {
		t.Fatalf("PendingBytesForTracked = %d, want 5 (untracked pre-baseline must not be counted)", pending)
	}
}

func TestShipper_UploaderErrorsWrappedWithSentinels(t *testing.T) {
	home := t.TempDir()
	projDir := filepath.Join(home, ".claude", "projects", "p")
	if err := os.MkdirAll(projDir, 0o755); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	sessPath := filepath.Join(projDir, "s.jsonl")
	if err := os.WriteFile(sessPath, nil, 0o600); err != nil {
		t.Fatalf("write: %v", err)
	}
	baseSh, err := New(Config{HomeDir: home, RunID: "run-1", Harness: "claude"})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	if _, err := baseSh.Baseline(context.Background()); err != nil {
		t.Fatalf("Baseline: %v", err)
	}
	if err := os.WriteFile(sessPath, []byte("{\"turn\":1}\n"), 0o600); err != nil {
		t.Fatalf("write turn: %v", err)
	}

	// 1. Dial / network error wraps ErrUploader.
	dialErr := errors.New("dial tcp 127.0.0.1:1: connection refused")
	sh1, _ := New(Config{
		HomeDir:     home,
		RunID:       "run-1",
		Harness:     "claude",
		HarvestMode: true,
		Uploader: &stubShipperUploader{
			shipFn: func(_ context.Context, _ Segment) (ShipResult, error) {
				return ShipResult{Outcome: OutcomeRetryable, Message: dialErr.Error()}, dialErr
			},
		},
	})
	res1, err := sh1.RunRound(context.Background(), RoundOptions{Final: true, Reason: "test"})
	if err != nil {
		t.Fatalf("RunRound: %v", err)
	}
	artErr1 := res1.ArtifactErrors[".claude/projects/p/s.jsonl"]
	if !errors.Is(artErr1, ErrUploader) {
		t.Fatalf("expected ErrUploader wrap on dial failure, got %v", artErr1)
	}

	// 2. 409 Conflict wraps ErrUploader and ErrSegmentConflict.
	sh2, _ := New(Config{
		HomeDir:     home,
		RunID:       "run-1",
		Harness:     "claude",
		HarvestMode: true,
		Uploader: &stubShipperUploader{
			shipFn: func(_ context.Context, _ Segment) (ShipResult, error) {
				return ShipResult{Outcome: OutcomeConflict, Message: "segment_conflict"}, nil
			},
		},
	})
	res2, err := sh2.RunRound(context.Background(), RoundOptions{Final: true, Reason: "test"})
	if err != nil {
		t.Fatalf("RunRound: %v", err)
	}
	artErr2 := res2.ArtifactErrors[".claude/projects/p/s.jsonl"]
	if !errors.Is(artErr2, ErrUploader) || !errors.Is(artErr2, ErrSegmentConflict) {
		t.Fatalf("expected ErrUploader+ErrSegmentConflict on 409, got %v", artErr2)
	}
}
