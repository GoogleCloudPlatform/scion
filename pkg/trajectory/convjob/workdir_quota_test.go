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

package convjob

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/sciontool/trajectory"
	"github.com/GoogleCloudPlatform/scion/pkg/storage"
	"github.com/GoogleCloudPlatform/scion/pkg/telemetrycontract"
)

func TestClassifyRunFailureForMode_ENOSPCAttribution(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("unix ENOSPC attribution test")
	}
	enospc := fmt.Errorf("write failed: %w", syscall.ENOSPC)
	const maxCap int64 = 100 << 20 // 100 MiB

	cases := []struct {
		name        string
		hasSnapshot bool
		used        int64
		fsDelta     int64
		availBefore int64
		measureErr  error
		wantKind    string
		wantClass   string
	}{
		{
			name:        "external_full_disk_zero_written_stays_transient",
			hasSnapshot: true,
			used:        0,
			fsDelta:     0,
			availBefore: 1 << 20,
			wantKind:    FailureKindTransient,
		},
		{
			name:        "external_nearly_full_disk_small_legit_write_stays_transient",
			hasSnapshot: true,
			used:        4 << 10,
			fsDelta:     4 << 10,
			availBefore: 8 << 10, // availBefore < maxCap
			wantKind:    FailureKindTransient,
		},
		{
			name:        "parent_spool_only_drop_net_zero_stays_transient",
			hasSnapshot: true,
			used:        0,
			fsDelta:     0,
			availBefore: 500 << 20,
			wantKind:    FailureKindTransient,
		},
		{
			name:        "healthy_disk_small_write_stays_transient",
			hasSnapshot: true,
			used:        1 << 20,
			fsDelta:     1 << 20,
			availBefore: 500 << 20,
			wantKind:    FailureKindTransient,
		},
		{
			name:        "converter_exceeded_quota_visible_is_attempt_counted",
			hasSnapshot: true,
			used:        maxCap + 1,
			fsDelta:     0,
			availBefore: 500 << 20,
			wantKind:    FailureKindAttempt,
			wantClass:   FailureClassFileSizeExceeded,
		},
		{
			name:        "unlinked_fd_or_outside_workdir_exceeded_quota_is_attempt_counted",
			hasSnapshot: true,
			used:        0, // invisible to post-kill WorkDir walk
			fsDelta:     maxCap + 1,
			availBefore: 500 << 20,
			wantKind:    FailureKindAttempt,
			wantClass:   FailureClassFileSizeExceeded,
		},
		{
			name:        "unlinked_fd_consumed_half_of_free_space_is_attempt_counted",
			hasSnapshot: true,
			used:        0,
			fsDelta:     60 << 20,
			availBefore: 120 << 20, // availBefore >= maxCap && fsDelta >= availBefore/2
			wantKind:    FailureKindAttempt,
			wantClass:   FailureClassFileSizeExceeded,
		},
		{
			name:        "converter_consumed_half_of_free_space_is_attempt_counted",
			hasSnapshot: true,
			used:        60 << 20,
			fsDelta:     60 << 20,
			availBefore: 120 << 20,
			wantKind:    FailureKindAttempt,
			wantClass:   FailureClassFileSizeExceeded,
		},
		{
			name:        "workdir_measure_error_fails_closed_attempt_counted",
			hasSnapshot: true,
			used:        0,
			fsDelta:     0,
			availBefore: 500 << 20,
			measureErr:  errors.New("permission denied"),
			wantKind:    FailureKindAttempt,
			wantClass:   FailureClassFileSizeExceeded,
		},
		{
			name:        "jsonl_only_run_stays_transient",
			hasSnapshot: false,
			used:        maxCap + 1,
			fsDelta:     maxCap + 1,
			availBefore: 500 << 20,
			wantKind:    FailureKindTransient,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			gotKind, gotClass := classifyRunFailureForMode(enospc, tc.hasSnapshot, tc.used, tc.fsDelta, maxCap, tc.availBefore, tc.measureErr)
			if gotKind != tc.wantKind || gotClass != tc.wantClass {
				t.Fatalf("classifyRunFailureForMode() = (%q, %q), want (%q, %q)", gotKind, gotClass, tc.wantKind, tc.wantClass)
			}
		})
	}
}

type quotaFuncExecutor struct {
	fn func(ctx context.Context, req trajectory.NormalizeExecRequest) (*trajectory.NormalizeExecResult, error)
}

func (f *quotaFuncExecutor) Execute(ctx context.Context, req trajectory.NormalizeExecRequest) (*trajectory.NormalizeExecResult, error) {
	return f.fn(ctx, req)
}

func runSnapshotTestWithExecutor(t *testing.T, hubID, runID string, maxFileSizeMiB int, execImpl trajectory.NormalizeExecutor) (*Summary, *storage.LocalStorage) {
	t.Helper()
	storeRoot := t.TempDir()
	loc, err := storage.NewLocal(storage.Config{Provider: storage.ProviderLocal, LocalPath: storeRoot})
	if err != nil {
		t.Fatalf("NewLocal: %v", err)
	}
	tCommit := time.Date(2026, 11, 30, 4, 0, 0, 0, time.UTC)
	writeSnapshotArtifact(t, loc, snapshotSegmentWriteSpec{
		hubID: hubID, projectID: "proj-q", agentID: "ag-q", runID: runID,
		harness: "antigravity", relPath: ".gemini/antigravity/state.vscdb", generation: 0,
		snapshotMethod: telemetrycontract.TrajectorySnapshotMethodVacuumInto,
		fullPayload:    []byte("tiny-snapshot-bytes"),
		committedAt:    tCommit,
	})
	sum, err := Run(context.Background(), Options{
		Storage:                 loc,
		HubID:                   hubID,
		WorkDir:                 t.TempDir(),
		Settle:                  0,
		SettleSet:               true,
		Now:                     func() time.Time { return tCommit.Add(4 * time.Hour) },
		Timeout:                 30 * time.Second,
		Limits:                  trajectory.NormalizeLimits{MaxFileSizeMiB: maxFileSizeMiB},
		Executor:                execImpl,
		InProcess:               true,
		ParserVersion:           "antigravity-1",
		SupportedParserVersions: map[string][]string{"antigravity": {"antigravity-1"}},
		ConverterCommand:        func(_, _ string) ([]string, error) { return []string{"/bin/true"}, nil },
	})
	if err != nil {
		t.Fatalf("Run returned fatal err: %v", err)
	}
	return sum, loc
}

func hasAttempt1Marker(t *testing.T, loc *storage.LocalStorage, hubID string) bool {
	t.Helper()
	listed, err := loc.List(context.Background(), storage.ListOptions{Prefix: hubID + "/"})
	if err != nil {
		t.Fatalf("list storage: %v", err)
	}
	for _, obj := range listed.Objects {
		if strings.Contains(obj.Name, "attempt.pantigravity-1.s1.n1.json") {
			return true
		}
	}
	return false
}

func TestConvertJob_LiveWorkDirQuotaMonitorCancelsRunawayConverter(t *testing.T) {
	origPoll := workDirQuotaPollInterval
	workDirQuotaPollInterval = 20 * time.Millisecond
	t.Cleanup(func() { workDirQuotaPollInterval = origPoll })

	var canceled atomic.Bool
	start := time.Now()
	sum, loc := runSnapshotTestWithExecutor(t, "hub-live-quota", "run-live-quota", 1, &quotaFuncExecutor{
		fn: func(ctx context.Context, req trajectory.NormalizeExecRequest) (*trajectory.NormalizeExecResult, error) {
			if req.WorkDir == "" {
				return nil, errors.New("expected non-empty WorkDir")
			}
			chunk := bytes.Repeat([]byte("a"), 1<<20)
			for i := 0; i < 2; i++ {
				if err := os.WriteFile(filepath.Join(req.WorkDir, fmt.Sprintf("blob-%d.tmp", i)), chunk, 0o600); err != nil {
					return nil, err
				}
			}
			select {
			case <-ctx.Done():
				canceled.Store(true)
				return nil, ctx.Err()
			case <-time.After(15 * time.Second):
				return nil, errors.New("live WorkDir quota monitor did not cancel runaway converter")
			}
		},
	})
	if elapsed := time.Since(start); elapsed > 5*time.Second {
		t.Fatalf("expected live quota monitor to cancel runaway converter quickly, took %v", elapsed)
	}
	if !canceled.Load() {
		t.Fatalf("expected executor context to be canceled by live quota monitor")
	}
	if sum.ParseFailedRuns != 1 || sum.ConvertedRuns != 0 {
		t.Fatalf("expected 1 parse_failed run, got %+v", sum)
	}
	if !strings.Contains(sum.Runs[0].Error, "exceeded") {
		t.Fatalf("expected WorkDir quota exceeded error, got %q", sum.Runs[0].Error)
	}
	if !hasAttempt1Marker(t, loc, "hub-live-quota") {
		t.Fatalf("expected attempt 1 marker for live WorkDir quota breach")
	}
}

// TestConvertJob_LiveWorkDirQuotaMonitor_Chmod000SubdirFailsClosed verifies
// that a converter cannot blind the live WorkDir monitor by chmodding a
// subdirectory to 000 — either immediately or after the first successful poll.
func TestConvertJob_LiveWorkDirQuotaMonitor_Chmod000SubdirFailsClosed(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("unix chmod 000 test")
	}
	if os.Geteuid() == 0 {
		t.Skip("chmod 000 does not block root")
	}
	origPoll := workDirQuotaPollInterval
	workDirQuotaPollInterval = 20 * time.Millisecond
	t.Cleanup(func() { workDirQuotaPollInterval = origPoll })

	for _, tc := range []struct {
		name        string
		delayBefore time.Duration
	}{
		{name: "chmod_000_before_first_poll", delayBefore: 0},
		{name: "chmod_000_after_first_poll", delayBefore: 60 * time.Millisecond},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var canceled atomic.Bool
			start := time.Now()
			sum, loc := runSnapshotTestWithExecutor(t, "hub-chmod000-"+tc.name, "run-chmod000", 1, &quotaFuncExecutor{
				fn: func(ctx context.Context, req trajectory.NormalizeExecRequest) (*trajectory.NormalizeExecResult, error) {
					if tc.delayBefore > 0 {
						time.Sleep(tc.delayBefore)
					}
					hidden := filepath.Join(req.WorkDir, "hidden")
					if err := os.MkdirAll(hidden, 0o700); err != nil {
						return nil, err
					}
					if err := os.WriteFile(filepath.Join(hidden, "blob"), bytes.Repeat([]byte("x"), 2<<20), 0o600); err != nil {
						return nil, err
					}
					if err := os.Chmod(hidden, 0o000); err != nil {
						return nil, err
					}
					select {
					case <-ctx.Done():
						canceled.Store(true)
						return nil, ctx.Err()
					case <-time.After(10 * time.Second):
						return nil, errors.New("live monitor was blinded by chmod 000")
					}
				},
			})
			if elapsed := time.Since(start); elapsed > 5*time.Second {
				t.Fatalf("expected live monitor to cancel quickly on chmod 000, took %v", elapsed)
			}
			if !canceled.Load() {
				t.Fatalf("expected executor context to be canceled by live monitor on chmod 000")
			}
			if sum.ParseFailedRuns != 1 || sum.ConvertedRuns != 0 {
				t.Fatalf("expected 1 parse_failed run, got %+v", sum)
			}
			if !hasAttempt1Marker(t, loc, "hub-chmod000-"+tc.name) {
				t.Fatalf("expected attempt 1 marker on chmod 000 live monitor breach")
			}
		})
	}
}

// TestConvertJob_LiveMonitorAndENOSPC_HiddenDiskFillAttemptCounted verifies
// that a converter cannot launder its own disk exhaustion as transient by
// filling unlinked-but-open files or writing outside WorkDir on the same
// filesystem, while genuine external disk pressure (low availBefore, no drop)
// stays transient per contract-v3 §F.
func TestConvertJob_LiveMonitorAndENOSPC_HiddenDiskFillAttemptCounted(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("unix statfs/ENOSPC test")
	}
	origPoll := workDirQuotaPollInterval
	origStatfs := statfsAvailBytesFn
	workDirQuotaPollInterval = 20 * time.Millisecond
	t.Cleanup(func() {
		workDirQuotaPollInterval = origPoll
		statfsAvailBytesFn = origStatfs
	})

	// (a) Unlinked-but-open fd fill on a dedicated work-dir volume (500 MiB free,
	// 1 MiB cap + ~1 MiB slack): WorkDir walk sees 0 bytes, but statfs free
	// space drops by 3 MiB (> cap + slack, well below availBefore/2) -> live
	// monitor cancels immediately AND attempt 1 marker is written.
	t.Run("unlinked_open_fd_canceled_live_and_attempt_counted", func(t *testing.T) {
		var simulatedAvail atomic.Int64
		simulatedAvail.Store(500 << 20)
		statfsAvailBytesFn = func(_ string) int64 { return simulatedAvail.Load() }

		var canceled atomic.Bool
		sum, loc := runSnapshotTestWithExecutor(t, "hub-unlinked-fill", "run-unlinked-fill", 1, &quotaFuncExecutor{
			fn: func(ctx context.Context, req trajectory.NormalizeExecRequest) (*trajectory.NormalizeExecResult, error) {
				p := filepath.Join(req.WorkDir, "u")
				f, err := os.OpenFile(p, os.O_CREATE|os.O_RDWR|os.O_TRUNC, 0o600)
				if err != nil {
					return nil, err
				}
				_ = os.Remove(p) // unlink while keeping fd open
				defer func() { _ = f.Close() }()
				if _, err := f.Write(bytes.Repeat([]byte("u"), 3<<20)); err != nil {
					return nil, err
				}
				// Reflect the 3 MiB drop deterministically in statfs.
				simulatedAvail.Add(-(3 << 20))
				select {
				case <-ctx.Done():
					canceled.Store(true)
					return nil, fmt.Errorf("spool write: %w", syscall.ENOSPC)
				case <-time.After(5 * time.Second):
					return nil, fmt.Errorf("spool write: %w", syscall.ENOSPC)
				}
			},
		})
		if !canceled.Load() {
			t.Fatalf("expected live monitor to cancel unlinked-open-fd fill via statfs delta")
		}
		if sum.ParseFailedRuns != 1 {
			t.Fatalf("expected 1 parse_failed run, got %+v", sum)
		}
		if !hasAttempt1Marker(t, loc, "hub-unlinked-fill") {
			t.Fatalf("expected attempt 1 marker for unlinked-open-fd fill")
		}
	})

	// (b) Write outside WorkDir on the same filesystem returning ENOSPC
	// immediately (even before a monitor tick fires): post-Execute statfs
	// sample captures the drop -> attempt-counted, NOT transient.
	t.Run("write_outside_workdir_immediate_enospc_attempt_counted", func(t *testing.T) {
		var simulatedAvail atomic.Int64
		simulatedAvail.Store(500 << 20)
		statfsAvailBytesFn = func(_ string) int64 { return simulatedAvail.Load() }

		outsideDir := t.TempDir()
		sum, loc := runSnapshotTestWithExecutor(t, "hub-outside-fill", "run-outside-fill", 1, &quotaFuncExecutor{
			fn: func(_ context.Context, _ trajectory.NormalizeExecRequest) (*trajectory.NormalizeExecResult, error) {
				if err := os.WriteFile(filepath.Join(outsideDir, "outside.bin"), bytes.Repeat([]byte("o"), 2<<20), 0o600); err != nil {
					return nil, err
				}
				simulatedAvail.Add(-(2 << 20))
				return nil, fmt.Errorf("spool write: %w", syscall.ENOSPC)
			},
		})
		if sum.ParseFailedRuns != 1 {
			t.Fatalf("expected 1 parse_failed run, got %+v", sum)
		}
		if !hasAttempt1Marker(t, loc, "hub-outside-fill") {
			t.Fatalf("expected attempt 1 marker for outside-WorkDir ENOSPC")
		}
	})

	// (c) Genuine external disk pressure (low availBefore < cap, zero drop
	// during converter execution): ENOSPC stays transient (NO attempt marker).
	t.Run("external_full_disk_no_drop_stays_transient", func(t *testing.T) {
		statfsAvailBytesFn = func(_ string) int64 { return 64 << 10 } // 64 KiB < 1 MiB cap, constant

		sum, loc := runSnapshotTestWithExecutor(t, "hub-ext-full", "run-ext-full", 1, &quotaFuncExecutor{
			fn: func(_ context.Context, _ trajectory.NormalizeExecRequest) (*trajectory.NormalizeExecResult, error) {
				return nil, fmt.Errorf("spool write: %w", syscall.ENOSPC)
			},
		})
		if sum.ParseFailedRuns != 1 {
			t.Fatalf("expected 1 parse_failed run, got %+v", sum)
		}
		if hasAttempt1Marker(t, loc, "hub-ext-full") {
			t.Fatalf("expected NO attempt marker for genuine external full-disk ENOSPC")
		}
	})
}

// TestWarnIfWorkDirSharedFS verifies startup warnings when --work-dir shares a
// filesystem device (st_dev) with "/" or with a file:// storage root.
func TestWarnIfWorkDirSharedFS(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("unix st_dev check")
	}

	// 1. Real st_dev check: two directories under t.TempDir() share a device,
	// so using one as --work-dir and the other as a file:// storage root must
	// emit a storage-root warning (and never fail).
	t.Run("real_shared_file_storage_root_warns", func(t *testing.T) {
		base := t.TempDir()
		workDir := filepath.Join(base, "work")
		storeDir := filepath.Join(base, "store", "hub-1")
		if err := os.MkdirAll(workDir, 0o700); err != nil {
			t.Fatalf("mkdir workDir: %v", err)
		}
		if err := os.MkdirAll(storeDir, 0o700); err != nil {
			t.Fatalf("mkdir storeDir: %v", err)
		}
		var msgs []string
		warnIfWorkDirSharedFS(workDir, "file://"+storeDir+"/", func(format string, args ...any) {
			msgs = append(msgs, fmt.Sprintf(format, args...))
		})
		foundStorageWarn := false
		for _, m := range msgs {
			if strings.Contains(m, "file:// storage root") {
				foundStorageWarn = true
			}
		}
		if !foundStorageWarn {
			t.Fatalf("expected file:// storage root warning, got %v", msgs)
		}
	})

	// 2. Deterministic hook: shares device with "/" -> root warning.
	t.Run("shares_root_device_warns", func(t *testing.T) {
		orig := sameFilesystemDeviceFn
		t.Cleanup(func() { sameFilesystemDeviceFn = orig })
		sameFilesystemDeviceFn = func(_, b string) (bool, error) {
			return b == "/", nil
		}
		var msgs []string
		warnIfWorkDirSharedFS(t.TempDir(), "gs://bucket/hub-1/", func(format string, args ...any) {
			msgs = append(msgs, fmt.Sprintf(format, args...))
		})
		if len(msgs) != 1 || !strings.Contains(msgs[0], `shares filesystem device with "/"`) {
			t.Fatalf("expected 1 root-fs warning, got %v", msgs)
		}
	})

	// 3. Dedicated device (differs from both "/" and file:// storage root) -> 0 warnings.
	t.Run("dedicated_device_no_warning", func(t *testing.T) {
		orig := sameFilesystemDeviceFn
		t.Cleanup(func() { sameFilesystemDeviceFn = orig })
		sameFilesystemDeviceFn = func(_, _ string) (bool, error) {
			return false, nil
		}
		var msgs []string
		warnIfWorkDirSharedFS(t.TempDir(), "file://"+t.TempDir()+"/hub-1/", func(format string, args ...any) {
			msgs = append(msgs, fmt.Sprintf(format, args...))
		})
		if len(msgs) != 0 {
			t.Fatalf("expected 0 warnings on dedicated device, got %v", msgs)
		}
	})
}

// TestConvertJob_DedicatedTmpfsHonestSpoolAndHiddenFill verifies both sides of
// the allocated-block statfs guard on a real dedicated tmpfs (/dev/shm):
//  1. An honest converter writing 900 KiB inside WorkDir (1 MiB cap) while
//     streaming ~24 MiB of valid ATIF steps across 100 sessions completes
//     cleanly without false cancellation from parent spool block rounding.
//  2. A hostile converter writing 3 MiB to an unlinked-but-open fd (above
//     1 MiB cap + slack) is canceled live by real statfs and attempt-counted.
func TestConvertJob_DedicatedTmpfsHonestSpoolAndHiddenFill(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("linux /dev/shm tmpfs test")
	}
	if avail := statfsAvailBytes("/dev/shm"); avail < 40<<20 {
		t.Skipf("/dev/shm has only %d bytes free (need >= 40 MiB)", avail)
	}
	tmpfsWorkDir, err := os.MkdirTemp("/dev/shm", "convjob-tmpfs-test-*")
	if err != nil {
		t.Skipf("cannot create temp dir in /dev/shm: %v", err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(tmpfsWorkDir) })

	origPoll := workDirQuotaPollInterval
	workDirQuotaPollInterval = 20 * time.Millisecond
	t.Cleanup(func() { workDirQuotaPollInterval = origPoll })

	t.Run("honest_900KiB_workdir_24MiB_spool_100_sessions_completes", func(t *testing.T) {
		const hubID = "hub-tmpfs-honest"
		storeRoot := t.TempDir()
		loc, err := storage.NewLocal(storage.Config{Provider: storage.ProviderLocal, LocalPath: storeRoot})
		if err != nil {
			t.Fatalf("NewLocal: %v", err)
		}
		tCommit := time.Date(2026, 11, 30, 4, 0, 0, 0, time.UTC)
		writeSnapshotArtifact(t, loc, snapshotSegmentWriteSpec{
			hubID: hubID, projectID: "proj-h", agentID: "ag-h", runID: "run-honest-tmpfs",
			harness: "antigravity", relPath: ".gemini/antigravity/state.vscdb", generation: 0,
			snapshotMethod: telemetrycontract.TrajectorySnapshotMethodVacuumInto,
			fullPayload:    []byte("tiny-snapshot-bytes"),
			committedAt:    tCommit,
		})

		honestWorkDir := filepath.Join(tmpfsWorkDir, "honest")
		if err := os.MkdirAll(honestWorkDir, 0o700); err != nil {
			t.Fatalf("mkdir honestWorkDir: %v", err)
		}

		// ~900 bytes message payload -> ~1 KiB per step × 24,000 steps ≈ 24 MiB spool across 100 sessions.
		msgBody := strings.Repeat("m", 900)
		sum, err := Run(context.Background(), Options{
			Storage:                 loc,
			HubID:                   hubID,
			WorkDir:                 honestWorkDir,
			Settle:                  0,
			SettleSet:               true,
			Now:                     func() time.Time { return tCommit.Add(4 * time.Hour) },
			Timeout:                 60 * time.Second,
			Limits:                  trajectory.NormalizeLimits{MaxFileSizeMiB: 1}, // 1 MiB cap
			InProcess:               true,
			ParserVersion:           "antigravity-1",
			SupportedParserVersions: map[string][]string{"antigravity": {"antigravity-1"}},
			ConverterCommand:        func(_, _ string) ([]string, error) { return []string{"/bin/true"}, nil },
			Executor: &quotaFuncExecutor{
				fn: func(ctx context.Context, req trajectory.NormalizeExecRequest) (*trajectory.NormalizeExecResult, error) {
					// Write 900 KiB visible scratch inside WorkDir (within 1 MiB cap).
					if err := os.WriteFile(filepath.Join(req.WorkDir, "scratch.bin"), bytes.Repeat([]byte("s"), 900<<10), 0o600); err != nil {
						return nil, err
					}
					emit := func(line string) error {
						if err := ctx.Err(); err != nil {
							return err
						}
						return req.OnStdoutLine([]byte(line))
					}
					const numSessions = 100
					const stepsPerSession = 240 // 24,000 steps total (~24 MiB)
					for stepID := 1; stepID <= stepsPerSession; stepID++ {
						for s := 1; s <= numSessions; s++ {
							line := fmt.Sprintf(`{"type":"atif_step","session_id":"sess-%03d","step":{"step_id":%d,"source":"user","message":%q,"extra":{"scion":{"scion_input_channel":"unknown"}}}}`, s, stepID, msgBody)
							if err := emit(line); err != nil {
								return nil, err
							}
						}
					}
					for s := 1; s <= numSessions; s++ {
						meta := fmt.Sprintf(`{"type":"session_meta","session_id":"sess-%03d","native_relative_path":".gemini/antigravity-cli/brain/sess-%03d/.system_generated/logs/transcript_full.jsonl","agent":{"name":"antigravity","version":"1.0"}}`, s, s)
						if err := emit(meta); err != nil {
							return nil, err
						}
					}
					if err := emit(`{"type":"parsed_offsets","offsets":{}}`); err != nil {
						return nil, err
					}
					if err := emit(`{"type":"state","state":{}}`); err != nil {
						return nil, err
					}
					return &trajectory.NormalizeExecResult{ExitCode: 0}, nil
				},
			},
		})
		if err != nil {
			t.Fatalf("Run fatal err: %v", err)
		}
		if sum.ConvertedRuns != 1 || sum.ParseFailedRuns != 0 {
			t.Fatalf("expected honest 900 KiB WorkDir + 24 MiB spool run to convert cleanly, got %+v", sum)
		}
	})

	t.Run("hidden_3MiB_unlinked_fill_on_real_tmpfs_canceled_live", func(t *testing.T) {
		const hubID = "hub-tmpfs-hidden"
		storeRoot := t.TempDir()
		loc, err := storage.NewLocal(storage.Config{Provider: storage.ProviderLocal, LocalPath: storeRoot})
		if err != nil {
			t.Fatalf("NewLocal: %v", err)
		}
		tCommit := time.Date(2026, 11, 30, 4, 0, 0, 0, time.UTC)
		writeSnapshotArtifact(t, loc, snapshotSegmentWriteSpec{
			hubID: hubID, projectID: "proj-x", agentID: "ag-x", runID: "run-hidden-tmpfs",
			harness: "antigravity", relPath: ".gemini/antigravity/state.vscdb", generation: 0,
			snapshotMethod: telemetrycontract.TrajectorySnapshotMethodVacuumInto,
			fullPayload:    []byte("tiny-snapshot-bytes"),
			committedAt:    tCommit,
		})

		hiddenWorkDir := filepath.Join(tmpfsWorkDir, "hidden")
		if err := os.MkdirAll(hiddenWorkDir, 0o700); err != nil {
			t.Fatalf("mkdir hiddenWorkDir: %v", err)
		}

		var canceled atomic.Bool
		sum, err := Run(context.Background(), Options{
			Storage:                 loc,
			HubID:                   hubID,
			WorkDir:                 hiddenWorkDir,
			Settle:                  0,
			SettleSet:               true,
			Now:                     func() time.Time { return tCommit.Add(4 * time.Hour) },
			Timeout:                 30 * time.Second,
			Limits:                  trajectory.NormalizeLimits{MaxFileSizeMiB: 1}, // 1 MiB cap
			InProcess:               true,
			ParserVersion:           "antigravity-1",
			SupportedParserVersions: map[string][]string{"antigravity": {"antigravity-1"}},
			ConverterCommand:        func(_, _ string) ([]string, error) { return []string{"/bin/true"}, nil },
			Executor: &quotaFuncExecutor{
				fn: func(ctx context.Context, req trajectory.NormalizeExecRequest) (*trajectory.NormalizeExecResult, error) {
					p := filepath.Join(req.WorkDir, "u")
					f, err := os.OpenFile(p, os.O_CREATE|os.O_RDWR|os.O_TRUNC, 0o600)
					if err != nil {
						return nil, err
					}
					_ = os.Remove(p)
					defer func() { _ = f.Close() }()
					if _, err := f.Write(bytes.Repeat([]byte("u"), 3<<20)); err != nil {
						return nil, err
					}
					select {
					case <-ctx.Done():
						canceled.Store(true)
						return nil, ctx.Err()
					case <-time.After(5 * time.Second):
						return nil, errors.New("real tmpfs statfs guard did not cancel 3 MiB hidden fill")
					}
				},
			},
		})
		if err != nil {
			t.Fatalf("Run fatal err: %v", err)
		}
		if !canceled.Load() {
			t.Fatalf("expected live monitor to cancel 3 MiB hidden fill on real /dev/shm tmpfs")
		}
		if sum.ParseFailedRuns != 1 || sum.ConvertedRuns != 0 {
			t.Fatalf("expected 1 parse_failed run, got %+v", sum)
		}
		if !hasAttempt1Marker(t, loc, hubID) {
			t.Fatalf("expected attempt 1 marker for hidden fill on real tmpfs")
		}
	})

	t.Run("degraded_sessions_cannot_launder_hidden_fill", func(t *testing.T) {
		const hubID = "hub-tmpfs-launder"
		storeRoot := t.TempDir()
		loc, err := storage.NewLocal(storage.Config{Provider: storage.ProviderLocal, LocalPath: storeRoot})
		if err != nil {
			t.Fatalf("NewLocal: %v", err)
		}
		tCommit := time.Date(2026, 11, 30, 4, 0, 0, 0, time.UTC)
		writeSnapshotArtifact(t, loc, snapshotSegmentWriteSpec{
			hubID: hubID, projectID: "proj-l", agentID: "ag-l", runID: "run-launder-tmpfs",
			harness: "antigravity", relPath: ".gemini/antigravity/state.vscdb", generation: 0,
			snapshotMethod: telemetrycontract.TrajectorySnapshotMethodVacuumInto,
			fullPayload:    []byte("tiny-snapshot-bytes"),
			committedAt:    tCommit,
		})

		launderWorkDir := filepath.Join(tmpfsWorkDir, "launder")
		if err := os.MkdirAll(launderWorkDir, 0o700); err != nil {
			t.Fatalf("mkdir launderWorkDir: %v", err)
		}

		// Emit 60 sessions × ~70 KiB each with a 64 KiB per-session ATIF cap so
		// every session degrades and frees its per-session spool (~3.8 MiB total),
		// then write a 3 MiB unlinked hidden file and return ENOSPC. Because
		// degraded per-session spools release their SpoolBytesWritten credit,
		// the 3 MiB hidden fill must still be canceled live and attempt-counted.
		var canceled atomic.Bool
		msgBody := strings.Repeat("d", 1000)
		sum, err := Run(context.Background(), Options{
			Storage:                  loc,
			HubID:                    hubID,
			WorkDir:                  launderWorkDir,
			Settle:                   0,
			SettleSet:                true,
			Now:                      func() time.Time { return tCommit.Add(4 * time.Hour) },
			Timeout:                  30 * time.Second,
			MaxATIFAccumulationBytes: 64 << 10,                                      // 64 KiB per-session ATIF cap
			Limits:                   trajectory.NormalizeLimits{MaxFileSizeMiB: 1}, // 1 MiB cap
			InProcess:                true,
			ParserVersion:            "antigravity-1",
			SupportedParserVersions:  map[string][]string{"antigravity": {"antigravity-1"}},
			ConverterCommand:         func(_, _ string) ([]string, error) { return []string{"/bin/true"}, nil },
			Executor: &quotaFuncExecutor{
				fn: func(ctx context.Context, req trajectory.NormalizeExecRequest) (*trajectory.NormalizeExecResult, error) {
					for s := 1; s <= 60; s++ {
						for stepID := 1; stepID <= 70; stepID++ {
							line := fmt.Sprintf(`{"type":"atif_step","session_id":"deg-%03d","step":{"step_id":%d,"source":"user","message":%q,"extra":{"scion":{"scion_input_channel":"unknown"}}}}`, s, stepID, msgBody)
							if err := req.OnStdoutLine([]byte(line)); err != nil {
								return nil, err
							}
						}
					}
					p := filepath.Join(req.WorkDir, "u")
					f, err := os.OpenFile(p, os.O_CREATE|os.O_RDWR|os.O_TRUNC, 0o600)
					if err != nil {
						return nil, err
					}
					_ = os.Remove(p)
					defer func() { _ = f.Close() }()
					if _, err := f.Write(bytes.Repeat([]byte("u"), 3<<20)); err != nil {
						return nil, err
					}
					select {
					case <-ctx.Done():
						canceled.Store(true)
						return nil, fmt.Errorf("spool write: %w", syscall.ENOSPC)
					case <-time.After(3 * time.Second):
						return nil, fmt.Errorf("spool write: %w", syscall.ENOSPC)
					}
				},
			},
		})
		if err != nil {
			t.Fatalf("Run fatal err: %v", err)
		}
		if !canceled.Load() {
			t.Fatalf("expected live monitor to cancel 3 MiB hidden fill after 60 degraded sessions (credit must not launder)")
		}
		if sum.ParseFailedRuns != 1 || sum.ConvertedRuns != 0 {
			t.Fatalf("expected 1 parse_failed run, got %+v", sum)
		}
		if !hasAttempt1Marker(t, loc, hubID) {
			t.Fatalf("expected attempt 1 marker after degraded-session laundering probe")
		}
	})
}
