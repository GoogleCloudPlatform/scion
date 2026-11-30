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
		availBefore int64
		measureErr  error
		wantKind    string
		wantClass   string
	}{
		{
			name:        "external_full_disk_zero_written_stays_transient",
			hasSnapshot: true,
			used:        0,
			availBefore: 1 << 20,
			wantKind:    FailureKindTransient,
		},
		{
			name:        "external_nearly_full_disk_small_legit_write_stays_transient",
			hasSnapshot: true,
			used:        4 << 10,
			availBefore: 8 << 10, // availBefore < maxCap
			wantKind:    FailureKindTransient,
		},
		{
			name:        "healthy_disk_small_write_stays_transient",
			hasSnapshot: true,
			used:        1 << 20,
			availBefore: 500 << 20,
			wantKind:    FailureKindTransient,
		},
		{
			name:        "converter_exceeded_quota_is_attempt_counted",
			hasSnapshot: true,
			used:        maxCap + 1,
			availBefore: 500 << 20,
			wantKind:    FailureKindAttempt,
			wantClass:   FailureClassFileSizeExceeded,
		},
		{
			name:        "converter_consumed_half_of_free_space_is_attempt_counted",
			hasSnapshot: true,
			used:        60 << 20,
			availBefore: 120 << 20, // availBefore >= maxCap && used >= availBefore/2
			wantKind:    FailureKindAttempt,
			wantClass:   FailureClassFileSizeExceeded,
		},
		{
			name:        "workdir_measure_error_fails_closed_attempt_counted",
			hasSnapshot: true,
			used:        0,
			availBefore: 500 << 20,
			measureErr:  errors.New("permission denied"),
			wantKind:    FailureKindAttempt,
			wantClass:   FailureClassFileSizeExceeded,
		},
		{
			name:        "jsonl_only_run_stays_transient",
			hasSnapshot: false,
			used:        maxCap + 1,
			availBefore: 500 << 20,
			wantKind:    FailureKindTransient,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			gotKind, gotClass := classifyRunFailureForMode(enospc, tc.hasSnapshot, tc.used, maxCap, tc.availBefore, tc.measureErr)
			if gotKind != tc.wantKind || gotClass != tc.wantClass {
				t.Fatalf("classifyRunFailureForMode() = (%q, %q), want (%q, %q)", gotKind, gotClass, tc.wantKind, tc.wantClass)
			}
		})
	}
}

type runawayWorkDirExecutor struct {
	canceled chan struct{}
}

func (e *runawayWorkDirExecutor) Execute(ctx context.Context, req trajectory.NormalizeExecRequest) (*trajectory.NormalizeExecResult, error) {
	if req.WorkDir == "" {
		return nil, errors.New("expected non-empty WorkDir")
	}
	// Write 2 MiB across two files inside WorkDir (exceeding the 1 MiB cap)
	// and then wait until the live WorkDir quota monitor cancels ctx.
	chunk := bytes.Repeat([]byte("a"), 1<<20)
	for i := 0; i < 2; i++ {
		if err := os.WriteFile(filepath.Join(req.WorkDir, fmt.Sprintf("blob-%d.tmp", i)), chunk, 0o600); err != nil {
			return nil, err
		}
	}
	select {
	case <-ctx.Done():
		close(e.canceled)
		return nil, ctx.Err()
	case <-time.After(15 * time.Second):
		return nil, errors.New("live WorkDir quota monitor did not cancel runaway converter")
	}
}

func TestConvertJob_LiveWorkDirQuotaMonitorCancelsRunawayConverter(t *testing.T) {
	origPoll := workDirQuotaPollInterval
	workDirQuotaPollInterval = 20 * time.Millisecond
	t.Cleanup(func() { workDirQuotaPollInterval = origPoll })

	const hubID = "hub-live-quota"
	storeRoot := t.TempDir()
	loc, err := storage.NewLocal(storage.Config{Provider: storage.ProviderLocal, LocalPath: storeRoot})
	if err != nil {
		t.Fatalf("NewLocal: %v", err)
	}
	tCommit := time.Date(2026, 11, 30, 4, 0, 0, 0, time.UTC)
	writeSnapshotArtifact(t, loc, snapshotSegmentWriteSpec{
		hubID: hubID, projectID: "proj-q", agentID: "ag-q", runID: "run-live-quota",
		harness: "antigravity", relPath: ".gemini/antigravity/state.vscdb", generation: 0,
		snapshotMethod: telemetrycontract.TrajectorySnapshotMethodVacuumInto,
		fullPayload:    []byte("tiny-snapshot-bytes"),
		committedAt:    tCommit,
	})

	execStub := &runawayWorkDirExecutor{canceled: make(chan struct{})}
	start := time.Now()
	sum, err := Run(context.Background(), Options{
		Storage:                 loc,
		HubID:                   hubID,
		WorkDir:                 t.TempDir(),
		Settle:                  0,
		SettleSet:               true,
		Now:                     func() time.Time { return tCommit.Add(4 * time.Hour) },
		Timeout:                 30 * time.Second,
		Limits:                  trajectory.NormalizeLimits{MaxFileSizeMiB: 1}, // 1 MiB WorkDir cap
		Executor:                execStub,
		InProcess:               true,
		ParserVersion:           "antigravity-1",
		SupportedParserVersions: map[string][]string{"antigravity": {"antigravity-1"}},
		ConverterCommand:        func(_, _ string) ([]string, error) { return []string{"/bin/true"}, nil },
	})
	elapsed := time.Since(start)
	if err != nil {
		t.Fatalf("Run returned fatal err: %v", err)
	}
	if elapsed > 5*time.Second {
		t.Fatalf("expected live quota monitor to cancel runaway converter quickly, took %v", elapsed)
	}
	select {
	case <-execStub.canceled:
	default:
		t.Fatalf("expected executor context to be canceled by live quota monitor")
	}
	if sum.ParseFailedRuns != 1 || sum.ConvertedRuns != 0 {
		t.Fatalf("expected 1 parse_failed run, got %+v", sum)
	}
	if !strings.Contains(sum.Runs[0].Error, "exceeded") {
		t.Fatalf("expected WorkDir quota exceeded error, got %q", sum.Runs[0].Error)
	}

	// Verify attempt 1 marker was persisted (attempt-counted file_size_exceeded).
	listed, err := loc.List(context.Background(), storage.ListOptions{Prefix: hubID + "/"})
	if err != nil {
		t.Fatalf("list storage: %v", err)
	}
	sawAttempt := false
	for _, obj := range listed.Objects {
		if strings.Contains(obj.Name, "attempt.pantigravity-1.s1.n1.json") {
			sawAttempt = true
		}
	}
	if !sawAttempt {
		t.Fatalf("expected attempt 1 marker for live WorkDir quota breach")
	}
}
