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
	"strings"
	"testing"

	"golang.org/x/sys/unix"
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

	// Tight opt-in entry cap stops walking cleanly (non-fatal) and sets LimitReached,
	// and an in-container RunRound still ships already-tracked artifacts (O1).
	origMax := maxDiscoverEntries
	t.Cleanup(func() { maxDiscoverEntries = origMax })
	maxDiscoverEntries = 10
	disc, err := DiscoverContext(context.Background(), home, spec)
	if err != nil {
		t.Fatalf("DiscoverContext with opt-in cap must degrade non-fatally, got error: %v", err)
	}
	if !disc.LimitReached {
		t.Fatalf("expected LimitReached=true when entries exceed cap")
	}

	// Baseline one tracked file with cap off, then tighten cap below file count and
	// verify RunRound still ships the tracked artifact even when discovery stops early.
	maxDiscoverEntries = 0
	trackedPath := filepath.Join(projDir, "s-19.jsonl")
	baseSh, err := New(Config{HomeDir: home, RunID: "run-1", Harness: "claude"})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	if _, err := baseSh.Baseline(context.Background()); err != nil {
		t.Fatalf("Baseline: %v", err)
	}
	f, err := os.OpenFile(trackedPath, os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		t.Fatalf("open tracked: %v", err)
	}
	_, _ = f.WriteString("{\"after_cap\":true}\n")
	_ = f.Close()

	maxDiscoverEntries = 2
	var shipped []string
	sh, err := New(Config{
		HomeDir: home,
		RunID:   "run-1",
		Harness: "claude",
		Uploader: &stubShipperUploader{
			shipFn: func(_ context.Context, seg Segment) (ShipResult, error) {
				shipped = append(shipped, seg.NativeRelativePath)
				return ShipResult{Outcome: OutcomeCommitted, SegmentID: "seg-cap"}, nil
			},
		},
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	res, err := sh.RunRound(context.Background(), RoundOptions{Final: true, Reason: ReasonPeriodic})
	if err != nil {
		t.Fatalf("RunRound over discovery cap must not fail, got: %v", err)
	}
	if res.SegmentsShipped != 1 || len(shipped) != 1 || shipped[0] != ".claude/projects/p/s-19.jsonl" {
		t.Fatalf("expected tracked artifact s-19.jsonl shipped despite cap, got res=%+v shipped=%v", res, shipped)
	}
}

func TestShipper_NoCreateStateDir_ExistingUnbaselinedReturnsErrNoState(t *testing.T) {
	home := t.TempDir()
	// Create state dir, state.lock, and state.json with baselined=false.
	if err := SaveState(home, &State{Version: StateVersion, Harness: "claude", Baselined: false}); err != nil {
		t.Fatalf("SaveState: %v", err)
	}
	lk, err := acquireStateLock(context.Background(), home, 0)
	if err != nil {
		t.Fatalf("acquireStateLock: %v", err)
	}
	lk.Unlock()

	before, err := os.ReadFile(StatePath(home))
	if err != nil {
		t.Fatalf("ReadFile state.json: %v", err)
	}

	sh, err := New(Config{
		HomeDir:          home,
		RunID:            "run-1",
		Harness:          "claude",
		NoCreateStateDir: true,
		Uploader:         &stubShipperUploader{},
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	_, err = sh.RunRound(context.Background(), RoundOptions{Final: true, Reason: "broker_harvest_pre_delete"})
	if !errors.Is(err, ErrNoState) {
		t.Fatalf("expected ErrNoState for existing unbaselined state, got %v", err)
	}

	after, err := os.ReadFile(StatePath(home))
	if err != nil {
		t.Fatalf("ReadFile state.json after: %v", err)
	}
	if string(after) != string(before) {
		t.Fatalf("state.json was modified on NoCreateStateDir unbaselined guard:\nbefore=%s\nafter=%s", before, after)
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

func TestPendingBytesForTrackedChecked_RemovedParentDirIsNotIncomplete(t *testing.T) {
	home := t.TempDir()
	projDir := filepath.Join(home, ".claude", "projects", "demo")
	if err := os.MkdirAll(projDir, 0o755); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	trackedPath := filepath.Join(projDir, "session.jsonl")
	if err := os.WriteFile(trackedPath, []byte("{\"msg\":\"hi\"}\n"), 0o600); err != nil {
		t.Fatalf("write tracked: %v", err)
	}
	baseSh, err := New(Config{HomeDir: home, RunID: "run-1", Harness: "claude"})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	if _, err := baseSh.Baseline(context.Background()); err != nil {
		t.Fatalf("Baseline: %v", err)
	}
	st, exists, err := LoadState(home)
	if err != nil || !exists {
		t.Fatalf("LoadState: exists=%v err=%v", exists, err)
	}
	spec, _ := HarnessSpecFor("claude")

	// Leaf removed: openArtifactNoFollow returns bare ENOENT -> incomplete=false.
	if err := os.Remove(trackedPath); err != nil {
		t.Fatalf("remove leaf: %v", err)
	}
	pending, _, incomplete := PendingBytesForTrackedChecked(context.Background(), home, spec, st)
	if pending != 0 || incomplete {
		t.Fatalf("leaf removed: pending=%d incomplete=%v, want 0, false", pending, incomplete)
	}

	// Parent dir removed: openArtifactNoFollow returns fmt-wrapped ENOENT
	// ("open dir component ...: no such file or directory") -> must still
	// unwrap via errors.Is(err, os.ErrNotExist) and return incomplete=false.
	if err := os.RemoveAll(projDir); err != nil {
		t.Fatalf("remove parent dir: %v", err)
	}
	pending, _, incomplete = PendingBytesForTrackedChecked(context.Background(), home, spec, st)
	if pending != 0 || incomplete {
		t.Fatalf("parent dir removed: pending=%d incomplete=%v, want 0, false", pending, incomplete)
	}

	// Non-NotExist open error (permission denied) must still report incomplete=true.
	if os.Geteuid() != 0 {
		if err := os.MkdirAll(projDir, 0o755); err != nil {
			t.Fatalf("recreate parent dir: %v", err)
		}
		if err := os.WriteFile(trackedPath, []byte("{\"msg\":\"hi\"}\n"), 0o000); err != nil {
			t.Fatalf("write unreadable tracked: %v", err)
		}
		t.Cleanup(func() { _ = os.Chmod(trackedPath, 0o600) })
		_, _, incomplete = PendingBytesForTrackedChecked(context.Background(), home, spec, st)
		if !incomplete {
			t.Fatalf("chmod 0000 artifact: incomplete=false, want true")
		}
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

func TestShipper_RefusesCharDeviceWithoutOpening(t *testing.T) {
	if os.Geteuid() != 0 {
		t.Skip("mknod char device test requires root (euid == 0)")
	}

	t.Run("char_device_at_state_lock", func(t *testing.T) {
		home := t.TempDir()
		projDir := filepath.Join(home, ".claude", "projects", "p")
		if err := os.MkdirAll(projDir, 0o755); err != nil {
			t.Fatalf("mkdir: %v", err)
		}
		if err := os.WriteFile(filepath.Join(projDir, "s.jsonl"), []byte("{\"turn\":1}\n"), 0o600); err != nil {
			t.Fatalf("write: %v", err)
		}
		baseSh, err := New(Config{HomeDir: home, RunID: "run-1", Harness: "claude"})
		if err != nil {
			t.Fatalf("New: %v", err)
		}
		if _, err := baseSh.Baseline(context.Background()); err != nil {
			t.Fatalf("Baseline: %v", err)
		}
		lockPath := LockPath(home)
		if err := os.Remove(lockPath); err != nil {
			t.Fatalf("remove lock: %v", err)
		}
		// Unopenable char device 511:0 (no driver; open() fails with ENXIO)
		// proves O_PATH+fstat refuses the inode before calling open().
		if err := unix.Mknod(lockPath, unix.S_IFCHR|0o600, int(unix.Mkdev(511, 0))); err != nil {
			t.Fatalf("mknod state.lock: %v", err)
		}

		sh, err := New(Config{
			HomeDir:          home,
			RunID:            "run-1",
			Harness:          "claude",
			HarvestMode:      true,
			NoCreateStateDir: true,
			Uploader:         &stubShipperUploader{},
		})
		if err != nil {
			t.Fatalf("New harvest: %v", err)
		}
		_, err = sh.RunRound(context.Background(), RoundOptions{Final: true, Reason: "test"})
		if err == nil || errors.Is(err, unix.ENXIO) || !strings.Contains(err.Error(), "not a regular file") {
			t.Fatalf("expected non-regular refusal (without ENXIO open) for char device at state.lock, got %v", err)
		}
	})

	t.Run("char_device_at_artifact_leaf", func(t *testing.T) {
		home := t.TempDir()
		projDir := filepath.Join(home, ".claude", "projects", "p")
		if err := os.MkdirAll(projDir, 0o755); err != nil {
			t.Fatalf("mkdir: %v", err)
		}
		sessPath := filepath.Join(projDir, "s.jsonl")
		if err := os.WriteFile(sessPath, []byte("{\"turn\":1}\n"), 0o600); err != nil {
			t.Fatalf("write: %v", err)
		}
		baseSh, err := New(Config{HomeDir: home, RunID: "run-1", Harness: "claude"})
		if err != nil {
			t.Fatalf("New: %v", err)
		}
		if _, err := baseSh.Baseline(context.Background()); err != nil {
			t.Fatalf("Baseline: %v", err)
		}
		if err := os.Remove(sessPath); err != nil {
			t.Fatalf("remove artifact: %v", err)
		}
		// Unopenable char device 511:0 (no driver; open() fails with ENXIO)
		// proves O_PATH+fstat refuses the inode before calling open().
		if err := unix.Mknod(sessPath, unix.S_IFCHR|0o600, int(unix.Mkdev(511, 0))); err != nil {
			t.Fatalf("mknod artifact: %v", err)
		}

		sh, err := New(Config{
			HomeDir:          home,
			RunID:            "run-1",
			Harness:          "claude",
			HarvestMode:      true,
			NoCreateStateDir: true,
			Uploader:         &stubShipperUploader{},
		})
		if err != nil {
			t.Fatalf("New harvest: %v", err)
		}
		res, err := sh.RunRound(context.Background(), RoundOptions{Final: true, Reason: "test"})
		if err != nil {
			t.Fatalf("RunRound: %v", err)
		}
		artErr := res.ArtifactErrors[".claude/projects/p/s.jsonl"]
		if artErr == nil || errors.Is(artErr, unix.ENXIO) || !strings.Contains(artErr.Error(), "not a regular file") {
			t.Fatalf("expected non-regular refusal (without ENXIO open) for char device artifact, got %v", artErr)
		}
	})
}

func TestShipper_HarvestMode_SkipsSnapshotExportAndRespectsSnapshotGap(t *testing.T) {
	home := t.TempDir()
	// Create a synthetic HarnessSpec with all 3 artifact kinds: jsonl_append, snapshot, export.
	jsonlPath := filepath.Join(home, ".test", "logs", "session.jsonl")
	snapPath := filepath.Join(home, ".test", "db", "store.db")
	gapSnapPath := filepath.Join(home, ".test", "db", "preexisting.db")
	exportPath := filepath.Join(home, ".test", "export", "trace.bin")
	for _, p := range []string{jsonlPath, snapPath, gapSnapPath, exportPath} {
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatalf("mkdir %s: %v", p, err)
		}
		if err := os.WriteFile(p, []byte("initial-bytes\n"), 0o600); err != nil {
			t.Fatalf("write %s: %v", p, err)
		}
	}

	// Set up state dir + lock + tmp file representing an in-progress snapshot
	// that HarvestMode must NOT delete or abandon.
	tmpDir := TmpDir(home)
	if err := os.MkdirAll(tmpDir, 0o700); err != nil {
		t.Fatalf("mkdir tmpDir: %v", err)
	}
	inProgTmp := filepath.Join(tmpDir, "snap-inprog.db")
	if err := os.WriteFile(inProgTmp, []byte("snapshot-tmp-bytes"), 0o600); err != nil {
		t.Fatalf("write inProgTmp: %v", err)
	}
	if err := os.WriteFile(LockPath(home), nil, 0o600); err != nil {
		t.Fatalf("write lock: %v", err)
	}

	st := &State{
		Version:   StateVersion,
		Harness:   "custom-mixed",
		Baselined: true,
		Artifacts: map[string]*ArtifactState{
			".test/logs/session.jsonl": {
				NativeRelativePath: ".test/logs/session.jsonl",
				ArtifactKind:       ArtifactKindJSONLAppend,
				Baseline:           true,
			},
			".test/db/store.db": {
				NativeRelativePath: ".test/db/store.db",
				ArtifactKind:       ArtifactKindSnapshot,
				SnapshotInProgress: &InProgressSnapshot{
					TempName:       "snap-inprog.db",
					ArtifactSize:   18,
					ArtifactSHA256: "deadbeef",
				},
			},
			".test/db/preexisting.db": {
				NativeRelativePath: ".test/db/preexisting.db",
				ArtifactKind:       ArtifactKindSnapshot,
				SnapshotGap:        SnapshotGapPreBaselineContent,
			},
			".test/export/trace.bin": {
				NativeRelativePath: ".test/export/trace.bin",
				ArtifactKind:       ArtifactKindExport,
			},
		},
	}
	if err := SaveState(home, st); err != nil {
		t.Fatalf("SaveState: %v", err)
	}

	spec := HarnessSpec{
		Name: "custom-mixed",
		Rules: []ArtifactRule{
			{Root: ".test/logs", Suffix: ".jsonl", Kind: ArtifactKindJSONLAppend},
			{Root: ".test/db", Suffix: ".db", Kind: ArtifactKindSnapshot},
			{Root: ".test/export", Suffix: ".bin", Kind: ArtifactKindExport, ExportCommand: []string{"/bin/false", "{out}"}},
		},
	}

	var shippedPaths []string
	sh, err := New(Config{
		HomeDir:          home,
		RunID:            "run-1",
		Harness:          "custom-mixed",
		Spec:             &spec,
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
		t.Fatalf("RunRound: %v", err)
	}
	if len(res.ArtifactErrors) != 0 {
		t.Fatalf("expected no artifact errors, got %v", res.ArtifactErrors)
	}
	if len(shippedPaths) != 1 || shippedPaths[0] != ".test/logs/session.jsonl" {
		t.Fatalf("expected only jsonl_append shipped in HarvestMode, got %v", shippedPaths)
	}

	// Verify in-progress snapshot temp file and state were NOT touched or deleted.
	if _, err := os.Stat(inProgTmp); err != nil {
		t.Fatalf("HarvestMode deleted in-progress snapshot temp file: %v", err)
	}
	stAfter, exists, err := LoadState(home)
	if err != nil || !exists {
		t.Fatalf("LoadState after: exists=%v err=%v", exists, err)
	}
	if stAfter.Artifacts[".test/db/store.db"].SnapshotInProgress == nil {
		t.Fatal("HarvestMode cleared SnapshotInProgress on skipped snapshot artifact")
	}
	if stAfter.Artifacts[".test/db/preexisting.db"].SnapshotGap != SnapshotGapPreBaselineContent {
		t.Fatal("HarvestMode modified SnapshotGap")
	}

	// PendingBytesForTracked must ignore snapshot, export, and SnapshotGap entries.
	pending, _ := PendingBytesForTracked(context.Background(), home, spec, stAfter)
	if pending != 0 {
		t.Fatalf("PendingBytesForTracked = %d, want 0 (snapshot/export/gap must be skipped)", pending)
	}
}

type harvestProbingUploader struct {
	probeOutcome ShipOutcome
	probeCalls   int
	shipCalls    int
}

func (u *harvestProbingUploader) Probe(_ context.Context, _ Segment) (ShipResult, error) {
	u.probeCalls++
	outcome := u.probeOutcome
	if outcome == "" {
		outcome = OutcomeCommitted
	}
	return ShipResult{Outcome: outcome, SegmentID: "probe-1"}, nil
}

func (u *harvestProbingUploader) Ship(_ context.Context, _ Segment) (ShipResult, error) {
	u.shipCalls++
	return ShipResult{Outcome: OutcomeCommitted, SegmentID: "seg-1"}, nil
}

func TestShipper_HarvestMode_RefusedPendingRebaselineAcceptedProbeSkipsDiscovery(t *testing.T) {
	for _, tc := range []struct {
		name         string
		probeOutcome ShipOutcome
	}{
		{name: "committed", probeOutcome: OutcomeCommitted},
		{name: "conflict", probeOutcome: OutcomeConflict},
	} {
		t.Run(tc.name, func(t *testing.T) {
			home := t.TempDir()
			projDir := filepath.Join(home, ".claude", "projects", "p")
			if err := os.MkdirAll(projDir, 0o755); err != nil {
				t.Fatalf("mkdir: %v", err)
			}
			trackedRel := ".claude/projects/p/tracked.jsonl"
			trackedPath := filepath.Join(home, filepath.FromSlash(trackedRel))
			preLine := "{\"pre\":true}\n"
			if err := os.WriteFile(trackedPath, []byte(preLine), 0o600); err != nil {
				t.Fatalf("write tracked: %v", err)
			}

			baseSh, err := New(Config{HomeDir: home, RunID: "run-d1", Harness: "claude"})
			if err != nil {
				t.Fatalf("New baseline: %v", err)
			}
			if _, err := baseSh.Baseline(context.Background()); err != nil {
				t.Fatalf("Baseline: %v", err)
			}

			// Simulate a prior refusal setting RefusedPendingRebaseline=true in state.json.
			st, ok, err := LoadState(home)
			if err != nil || !ok {
				t.Fatalf("LoadState: ok=%v err=%v", ok, err)
			}
			st.RefusedPendingRebaseline = true
			if err := SaveState(home, st); err != nil {
				t.Fatalf("SaveState: %v", err)
			}

			// Create an untracked file in the untrusted home and append new bytes
			// to the tracked artifact while capture was refused.
			untrackedRel := ".claude/projects/p/untracked-by-container.jsonl"
			if err := os.WriteFile(filepath.Join(home, filepath.FromSlash(untrackedRel)), []byte("{\"untracked\":true}\n"), 0o600); err != nil {
				t.Fatalf("write untracked: %v", err)
			}
			postLine := "{\"post\":true}\n"
			f, err := os.OpenFile(trackedPath, os.O_WRONLY|os.O_APPEND, 0o600)
			if err != nil {
				t.Fatalf("open tracked: %v", err)
			}
			if _, err := f.WriteString(postLine); err != nil {
				_ = f.Close()
				t.Fatalf("append tracked: %v", err)
			}
			_ = f.Close()

			up := &harvestProbingUploader{probeOutcome: tc.probeOutcome}
			harvestSh, err := New(Config{
				HomeDir:          home,
				RunID:            "run-d1",
				Harness:          "claude",
				HarvestMode:      true,
				NoCreateStateDir: true,
				Uploader:         up,
			})
			if err != nil {
				t.Fatalf("New harvest: %v", err)
			}
			if _, err := harvestSh.RunRound(context.Background(), RoundOptions{Final: true, Reason: "broker_harvest_pre_delete"}); err != nil {
				t.Fatalf("RunRound: %v", err)
			}
			if up.probeCalls != 1 {
				t.Fatalf("expected 1 Probe call, got %d", up.probeCalls)
			}
			if up.shipCalls != 0 {
				t.Fatalf("expected 0 Ship calls during rebaseline round, got %d", up.shipCalls)
			}

			stAfter, ok, err := LoadState(home)
			if err != nil || !ok {
				t.Fatalf("LoadState after: ok=%v err=%v", ok, err)
			}
			if _, discoveredUntracked := stAfter.Artifacts[untrackedRel]; discoveredUntracked {
				t.Fatalf("HarvestMode rebaseline called Discover and added untracked artifact %q to state.json", untrackedRel)
			}
			if stAfter.RefusedPendingRebaseline {
				t.Fatal("expected RefusedPendingRebaseline to be cleared after accepted probe")
			}
			if stAfter.LastRebaselineReason != "capture_accepted" {
				t.Fatalf("LastRebaselineReason = %q, want %q", stAfter.LastRebaselineReason, "capture_accepted")
			}
			trackedState := stAfter.Artifacts[trackedRel]
			if trackedState == nil {
				t.Fatalf("tracked artifact %q missing from state.json", trackedRel)
			}
			wantOffset := int64(len(preLine) + len(postLine))
			if trackedState.RawCommittedOffset != wantOffset {
				t.Fatalf("tracked RawCommittedOffset = %d, want %d (rebased past refused-window bytes)", trackedState.RawCommittedOffset, wantOffset)
			}
		})
	}
}

func TestShipper_HarvestMode_RebaselineRespectsNoCreateStateDir(t *testing.T) {
	home := t.TempDir()
	sh, err := New(Config{
		HomeDir:          home,
		RunID:            "run-nocreate",
		Harness:          "claude",
		HarvestMode:      true,
		NoCreateStateDir: true,
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	if _, err := sh.Rebaseline(context.Background(), "capture_accepted"); !errors.Is(err, ErrNoState) {
		t.Fatalf("Rebaseline error = %v, want ErrNoState", err)
	}
	if _, err := os.Stat(filepath.Join(home, ".scion")); !os.IsNotExist(err) {
		t.Fatalf("Rebaseline created .scion dir despite NoCreateStateDir: stat err = %v", err)
	}
}

func TestShipper_HarvestMode_RebaselinePreservesPendingOnExcludedTrackedArtifacts(t *testing.T) {
	home := t.TempDir()
	projDir := filepath.Join(home, ".claude", "projects", "p")
	if err := os.MkdirAll(projDir, 0o755); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	trackedRel := ".claude/projects/p/tracked.jsonl"
	trackedPath := filepath.Join(home, filepath.FromSlash(trackedRel))
	if err := os.WriteFile(trackedPath, []byte("{\"pre\":true}\n"), 0o600); err != nil {
		t.Fatalf("write tracked: %v", err)
	}

	baseSh, err := New(Config{HomeDir: home, RunID: "run-d1-pending", Harness: "claude"})
	if err != nil {
		t.Fatalf("New baseline: %v", err)
	}
	if _, err := baseSh.Baseline(context.Background()); err != nil {
		t.Fatalf("Baseline: %v", err)
	}

	st, ok, err := LoadState(home)
	if err != nil || !ok {
		t.Fatalf("LoadState: ok=%v err=%v", ok, err)
	}
	st.RefusedPendingRebaseline = true
	// Add a tracked export artifact excluded from harvest discovery with an
	// in-flight Pending segment. HarvestMode rebaseline must leave it untouched.
	excludedRel := ".claude/exports/session-export.bin"
	wantPending := &PendingSegment{
		ByteEnd:        128,
		RawSHA256:      "deadbeef",
		IncompleteTail: false,
	}
	st.Artifacts[excludedRel] = &ArtifactState{
		NativeRelativePath: excludedRel,
		ArtifactKind:       ArtifactKindExport,
		Generation:         1,
		Pending:            wantPending,
	}
	if err := SaveState(home, st); err != nil {
		t.Fatalf("SaveState: %v", err)
	}

	// Append to tracked.jsonl so HarvestMode triggers Prober.Probe -> rebaselineLocked.
	f, err := os.OpenFile(trackedPath, os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		t.Fatalf("open tracked: %v", err)
	}
	if _, err := f.WriteString("{\"post\":true}\n"); err != nil {
		_ = f.Close()
		t.Fatalf("append tracked: %v", err)
	}
	_ = f.Close()

	up := &harvestProbingUploader{probeOutcome: OutcomeCommitted}
	harvestSh, err := New(Config{
		HomeDir:          home,
		RunID:            "run-d1-pending",
		Harness:          "claude",
		HarvestMode:      true,
		NoCreateStateDir: true,
		Uploader:         up,
	})
	if err != nil {
		t.Fatalf("New harvest: %v", err)
	}
	if _, err := harvestSh.RunRound(context.Background(), RoundOptions{Final: true, Reason: "broker_harvest_pre_delete"}); err != nil {
		t.Fatalf("RunRound: %v", err)
	}
	if up.probeCalls != 1 {
		t.Fatalf("expected 1 Probe call, got %d", up.probeCalls)
	}

	stAfter, ok, err := LoadState(home)
	if err != nil || !ok {
		t.Fatalf("LoadState after: ok=%v err=%v", ok, err)
	}
	excludedAfter := stAfter.Artifacts[excludedRel]
	if excludedAfter == nil || excludedAfter.Pending == nil {
		t.Fatalf("HarvestMode rebaseline cleared Pending on excluded tracked artifact %q", excludedRel)
	}
	if *excludedAfter.Pending != *wantPending {
		t.Fatalf("excluded artifact Pending = %+v, want %+v", *excludedAfter.Pending, *wantPending)
	}
}
