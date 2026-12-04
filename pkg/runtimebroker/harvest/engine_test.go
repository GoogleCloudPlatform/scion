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

package harvest

import (
	"bytes"
	"compress/gzip"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/GoogleCloudPlatform/scion/pkg/sciontool/telemetry"
	"github.com/GoogleCloudPlatform/scion/pkg/telemetrycontract"
	"github.com/GoogleCloudPlatform/scion/pkg/trajectory/shipper"
	"github.com/GoogleCloudPlatform/scion/pkg/util/filelock"
)

type fakeHub struct {
	mu sync.Mutex

	prepareErr error
	uploadErr  error
	commitErr  error
	usageErr   error

	prepared  []PrepareSegmentRequest
	uploaded  map[string][]byte // segmentID -> compressed bytes
	committed map[string][]byte // segmentID -> raw bytes
	usage     []telemetrycontract.UsageEvent
	reports   []Report

	onPrepare func(agentID string, req PrepareSegmentRequest) (*telemetrycontract.TrajectorySegmentPrepareResponse, error)
}

func newFakeHub() *fakeHub {
	return &fakeHub{
		uploaded:  make(map[string][]byte),
		committed: make(map[string][]byte),
	}
}

func (f *fakeHub) PrepareTrajectorySegment(_ context.Context, agentID string, req PrepareSegmentRequest) (*telemetrycontract.TrajectorySegmentPrepareResponse, error) {
	f.mu.Lock()
	onPrepare := f.onPrepare
	f.mu.Unlock()
	if onPrepare != nil {
		return onPrepare(agentID, req)
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.prepareErr != nil {
		return nil, f.prepareErr
	}
	f.prepared = append(f.prepared, req)
	segID := fmt.Sprintf("seg-%d", len(f.prepared))
	return &telemetrycontract.TrajectorySegmentPrepareResponse{
		SegmentID: segID,
		State:     telemetrycontract.TrajectorySegmentStateUploadRequired,
		Upload: &telemetrycontract.TrajectorySegmentUploadInstruction{
			Method: http.MethodPut,
			URL:    "https://fake.local/upload/" + segID,
		},
	}, nil
}

func (f *fakeHub) UploadTrajectorySegment(_ context.Context, inst telemetrycontract.TrajectorySegmentUploadInstruction, compressed []byte) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.uploadErr != nil {
		return f.uploadErr
	}
	segID := strings.TrimPrefix(inst.URL, "https://fake.local/upload/")
	f.uploaded[segID] = append([]byte(nil), compressed...)
	return nil
}

func (f *fakeHub) CommitTrajectorySegment(_ context.Context, _ string, segmentID string) (*telemetrycontract.TrajectorySegmentCommitResponse, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.commitErr != nil {
		return nil, f.commitErr
	}
	gz, ok := f.uploaded[segmentID]
	if !ok {
		return nil, &HTTPError{Operation: "commit", StatusCode: http.StatusUnprocessableEntity, Code: telemetrycontract.TrajectoryErrVerificationFailed}
	}
	r, err := gzip.NewReader(bytes.NewReader(gz))
	if err != nil {
		return nil, err
	}
	raw, err := io.ReadAll(r)
	_ = r.Close()
	if err != nil {
		return nil, err
	}
	f.committed[segmentID] = raw
	return &telemetrycontract.TrajectorySegmentCommitResponse{
		SegmentID: segmentID,
		State:     telemetrycontract.TrajectorySegmentStateCommitted,
	}, nil
}

func (f *fakeHub) IngestUsageEvents(_ context.Context, _ string, req telemetrycontract.UsageIngestRequest) (*telemetrycontract.UsageIngestResponse, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.usageErr != nil {
		return nil, f.usageErr
	}
	f.usage = append(f.usage, req.Events...)
	return &telemetrycontract.UsageIngestResponse{Accepted: len(req.Events)}, nil
}

func (f *fakeHub) ReportTrajectoryHarvest(_ context.Context, _ string, report Report) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.reports = append(f.reports, report)
	return nil
}

func writeTestUsageEvent(t *testing.T, homeDir, hubID, id, runID, agentID string) {
	t.Helper()
	ob, err := telemetry.OpenAnalyticsOutbox(telemetry.HubAnalyticsOutboxDirFor(homeDir))
	if err != nil {
		t.Fatalf("OpenAnalyticsOutbox: %v", err)
	}
	if _, err := ob.PinHubID(hubID); err != nil {
		t.Fatalf("PinHubID: %v", err)
	}
	now := time.Now().UTC()
	inTok := int64(10)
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
	if _, err := ob.AppendUsage(ev); err != nil {
		t.Fatalf("AppendUsage: %v", err)
	}
}

func TestEngine_Harvest_HappyPathAndReplayIdempotent(t *testing.T) {
	homeDir := t.TempDir()
	// Create a claude session file, baseline it, then append complete + incomplete tail lines.
	sessDir := filepath.Join(homeDir, ".claude", "projects", "proj-a")
	if err := os.MkdirAll(sessDir, 0o755); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	sessFile := filepath.Join(sessDir, "session-1.jsonl")
	if err := os.WriteFile(sessFile, []byte("{\"pre\":\"baseline\"}\n"), 0o600); err != nil {
		t.Fatalf("write pre-baseline: %v", err)
	}
	sh, err := shipper.New(shipper.Config{HomeDir: homeDir, Harness: "claude"})
	if err != nil {
		t.Fatalf("shipper.New: %v", err)
	}
	if _, err := sh.Baseline(context.Background()); err != nil {
		t.Fatalf("Baseline: %v", err)
	}
	// Append new lines including an incomplete tail (no trailing newline).
	appended := "{\"turn\":1}\n{\"turn\":2,\"tail\":true}"
	f, err := os.OpenFile(sessFile, os.O_APPEND|os.O_WRONLY, 0)
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	if _, err := f.WriteString(appended); err != nil {
		t.Fatalf("append: %v", err)
	}
	_ = f.Close()

	// Also leave a crash-left usage event in staging.jsonl.
	writeTestUsageEvent(t, homeDir, "hub-1", "ev-1", "run-1", "agent-1")

	hub := newFakeHub()
	eng := New(Config{Hub: hub, HubID: "hub-1"})
	target := Target{
		AgentID:      "agent-1",
		Slug:         "ag-1",
		ProjectID:    "proj-1",
		RunID:        "run-1",
		Harness:      "claude",
		HomeDir:      homeDir,
		RuntimeName:  "docker",
		HomeReadable: true,
	}

	rep := eng.Harvest(context.Background(), target, TriggerPreDelete)
	if rep.Outcome != OutcomeComplete {
		t.Fatalf("Outcome = %q, want %q (report=%+v)", rep.Outcome, OutcomeComplete, rep)
	}
	if rep.Trajectory != TrajectoryShipped {
		t.Fatalf("Trajectory = %q, want %q", rep.Trajectory, TrajectoryShipped)
	}
	if rep.Usage != UsageDrained {
		t.Fatalf("Usage = %q, want %q", rep.Usage, UsageDrained)
	}
	if rep.SegmentsCommitted != 1 || rep.BytesCommitted != int64(len(appended)) {
		t.Fatalf("committed = (%d, %d), want (1, %d)", rep.SegmentsCommitted, rep.BytesCommitted, len(appended))
	}
	if rep.UsageEventsDrained != 1 || rep.UsageEventsPending != 0 {
		t.Fatalf("usage = (%d, %d), want (1, 0)", rep.UsageEventsDrained, rep.UsageEventsPending)
	}
	if len(hub.prepared) != 1 || !hub.prepared[0].IncompleteTail || hub.prepared[0].RunID != "run-1" {
		t.Fatalf("unexpected prepare req: %+v", hub.prepared)
	}
	if got := string(hub.committed["seg-1"]); got != appended {
		t.Fatalf("committed bytes = %q, want %q", got, appended)
	}
	if len(hub.reports) != 1 || hub.reports[0].Outcome != OutcomeComplete {
		t.Fatalf("reports = %+v, want 1 complete", hub.reports)
	}

	// Replay harvest must be nothing_pending with zero new uploads.
	rep2 := eng.Harvest(context.Background(), target, TriggerPreDelete)
	if rep2.Outcome != OutcomeNothingPending {
		t.Fatalf("replay Outcome = %q, want %q", rep2.Outcome, OutcomeNothingPending)
	}
	if rep2.Trajectory != TrajectoryNothingPending || rep2.Usage != UsageNothingPending {
		t.Fatalf("replay traj/usage = %q/%q, want nothing_pending/nothing_pending", rep2.Trajectory, rep2.Usage)
	}
	if len(hub.prepared) != 1 || len(hub.usage) != 1 {
		t.Fatalf("replay duplicated uploads: prepared=%d usage=%d", len(hub.prepared), len(hub.usage))
	}
}

func TestEngine_Harvest_NoStateNoOutboxCreatesNothing(t *testing.T) {
	homeDir := t.TempDir()
	hub := newFakeHub()
	eng := New(Config{Hub: hub, HubID: "hub-1"})

	rep := eng.Harvest(context.Background(), Target{
		AgentID:      "agent-1",
		RunID:        "run-1",
		Harness:      "claude",
		HomeDir:      homeDir,
		RuntimeName:  "docker",
		HomeReadable: true,
	}, TriggerPostExit)

	if rep.Outcome != OutcomeNothingPending || rep.Trajectory != TrajectoryNoState || rep.Usage != UsageNoOutbox {
		t.Fatalf("unexpected report: %+v", rep)
	}
	entries, err := os.ReadDir(homeDir)
	if err != nil {
		t.Fatalf("ReadDir: %v", err)
	}
	if len(entries) != 0 {
		t.Fatalf("harvest created files in empty home: %v", entries)
	}
}

func TestEngine_Harvest_NoStateStillDrainsOutbox(t *testing.T) {
	homeDir := t.TempDir()
	writeTestUsageEvent(t, homeDir, "hub-1", "ev-1", "run-1", "agent-1")

	hub := newFakeHub()
	eng := New(Config{Hub: hub, HubID: "hub-1"})

	rep := eng.Harvest(context.Background(), Target{
		AgentID:      "agent-1",
		RunID:        "run-1",
		Harness:      "claude",
		HomeDir:      homeDir,
		RuntimeName:  "docker",
		HomeReadable: true,
	}, TriggerPostExit)

	if rep.Outcome != OutcomeComplete || rep.Trajectory != TrajectoryNoState || rep.Usage != UsageDrained {
		t.Fatalf("unexpected report: %+v", rep)
	}
	if _, err := os.Stat(shipper.StatePath(homeDir)); !os.IsNotExist(err) {
		t.Fatalf("harvest must not create state.json when absent")
	}
}

func TestEngine_Harvest_CaptureRefusedAndRunCap(t *testing.T) {
	setupHome := func(t *testing.T) string {
		t.Helper()
		homeDir := t.TempDir()
		sessDir := filepath.Join(homeDir, ".claude", "projects", "p")
		if err := os.MkdirAll(sessDir, 0o755); err != nil {
			t.Fatalf("mkdir: %v", err)
		}
		if err := os.WriteFile(filepath.Join(sessDir, "s.jsonl"), nil, 0o600); err != nil {
			t.Fatalf("create: %v", err)
		}
		sh, _ := shipper.New(shipper.Config{HomeDir: homeDir, Harness: "claude"})
		if _, err := sh.Baseline(context.Background()); err != nil {
			t.Fatalf("Baseline: %v", err)
		}
		if err := os.WriteFile(filepath.Join(sessDir, "s.jsonl"), []byte("{\"a\":1}\n"), 0o600); err != nil {
			t.Fatalf("write: %v", err)
		}
		return homeDir
	}

	t.Run("capture_disabled", func(t *testing.T) {
		hub := newFakeHub()
		hub.prepareErr = &HTTPError{Operation: "prepare", StatusCode: http.StatusForbidden, Code: telemetrycontract.TrajectoryErrCaptureDisabled}
		eng := New(Config{Hub: hub, HubID: "hub-1"})
		rep := eng.Harvest(context.Background(), Target{
			AgentID: "a1", RunID: "r1", Harness: "claude", HomeDir: setupHome(t), RuntimeName: "docker", HomeReadable: true,
		}, TriggerPostExit)
		if rep.Trajectory != TrajectoryCaptureRefused || rep.Outcome != OutcomeNothingPending {
			t.Fatalf("got traj=%q outcome=%q, want capture_refused/nothing_pending", rep.Trajectory, rep.Outcome)
		}
	})

	t.Run("run_cap_exceeded", func(t *testing.T) {
		hub := newFakeHub()
		hub.prepareErr = &HTTPError{Operation: "prepare", StatusCode: http.StatusRequestEntityTooLarge, Code: telemetrycontract.TrajectoryErrRunCapExceeded}
		eng := New(Config{Hub: hub, HubID: "hub-1"})
		rep := eng.Harvest(context.Background(), Target{
			AgentID: "a1", RunID: "r1", Harness: "claude", HomeDir: setupHome(t), RuntimeName: "docker", HomeReadable: true,
		}, TriggerPostExit)
		if rep.Outcome != OutcomePartial {
			t.Fatalf("got outcome=%q, want partial (rep=%+v)", rep.Outcome, rep)
		}
	})
}

func TestEngine_Harvest_ShipperLockHeldNeverSteals(t *testing.T) {
	homeDir := t.TempDir()
	sessDir := filepath.Join(homeDir, ".claude", "projects", "p")
	if err := os.MkdirAll(sessDir, 0o755); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	if err := os.WriteFile(filepath.Join(sessDir, "s.jsonl"), nil, 0o600); err != nil {
		t.Fatalf("create: %v", err)
	}
	sh, _ := shipper.New(shipper.Config{HomeDir: homeDir, Harness: "claude"})
	if _, err := sh.Baseline(context.Background()); err != nil {
		t.Fatalf("Baseline: %v", err)
	}
	if err := os.WriteFile(filepath.Join(sessDir, "s.jsonl"), []byte("{\"a\":1}\n"), 0o600); err != nil {
		t.Fatalf("write: %v", err)
	}

	// Hold state.lock externally.
	lk, err := filelock.Acquire(shipper.LockPath(homeDir), 0o600, time.Second)
	if err != nil {
		t.Fatalf("Acquire lock: %v", err)
	}
	defer lk.Unlock()

	hub := newFakeHub()
	eng := New(Config{Hub: hub, HubID: "hub-1", LockTimeout: 100 * time.Millisecond})
	rep := eng.Harvest(context.Background(), Target{
		AgentID: "a1", RunID: "r1", Harness: "claude", HomeDir: homeDir, RuntimeName: "docker", HomeReadable: true,
	}, TriggerPostExit)

	if rep.Trajectory != TrajectoryError || rep.ErrorCode != ErrCodeLockTimeout || rep.Outcome != OutcomeFailed {
		t.Fatalf("unexpected lock-held report: %+v", rep)
	}
	if strings.Contains(rep.Error, homeDir) {
		t.Fatalf("Report.Error leaked homeDir: %q", rep.Error)
	}
}

func TestEngine_Harvest_UnavailableReportedOncePerAgentRunTrigger(t *testing.T) {
	hub := newFakeHub()
	eng := New(Config{Hub: hub, HubID: "hub-1"})
	target := Target{
		AgentID:      "a1",
		RunID:        "r1",
		Harness:      "claude",
		RuntimeName:  "substrate",
		HomeReadable: false,
	}

	rep1 := eng.Harvest(context.Background(), target, TriggerPostExit)
	rep2 := eng.Harvest(context.Background(), target, TriggerPostExit)
	if rep1.Outcome != OutcomeUnavailable || rep2.Outcome != OutcomeUnavailable {
		t.Fatalf("expected unavailable, got %q and %q", rep1.Outcome, rep2.Outcome)
	}
	if len(hub.reports) != 1 {
		t.Fatalf("expected unavailable reported once, got %d reports", len(hub.reports))
	}
	// Different trigger reports once too.
	_ = eng.Harvest(context.Background(), target, TriggerPreDelete)
	if len(hub.reports) != 2 {
		t.Fatalf("expected 2 reports across distinct triggers, got %d", len(hub.reports))
	}
}

func TestEngine_Harvest_NonClaudeHarnessSkipped(t *testing.T) {
	homeDir := t.TempDir()
	writeTestUsageEvent(t, homeDir, "hub-1", "ev-1", "run-1", "agent-1")

	hub := newFakeHub()
	eng := New(Config{Hub: hub, HubID: "hub-1"})
	rep := eng.Harvest(context.Background(), Target{
		AgentID: "agent-1", RunID: "run-1", Harness: "gemini", HomeDir: homeDir, RuntimeName: "docker", HomeReadable: true,
	}, TriggerPreDelete)

	if rep.Trajectory != TrajectorySkipped || rep.Usage != UsageDrained || rep.Outcome != OutcomeComplete {
		t.Fatalf("unexpected report: %+v", rep)
	}
}

func TestEngine_Harvest_OutboxHubMismatch(t *testing.T) {
	homeDir := t.TempDir()
	writeTestUsageEvent(t, homeDir, "hub-old", "ev-1", "run-1", "agent-1")

	hub := newFakeHub()
	eng := New(Config{Hub: hub, HubID: "hub-new"})
	rep := eng.Harvest(context.Background(), Target{
		AgentID: "agent-1", RunID: "run-1", Harness: "claude", HomeDir: homeDir, RuntimeName: "docker", HomeReadable: true,
	}, TriggerPreDelete)

	if rep.Usage != UsageSkipped || rep.ErrorCode != ErrCodeHubMismatch {
		t.Fatalf("expected usage=skipped error_code=hub_mismatch, got %+v", rep)
	}
	if len(hub.usage) != 0 {
		t.Fatalf("expected 0 usage events drained on hub mismatch, got %d", len(hub.usage))
	}
}

func TestSanitizeReportError(t *testing.T) {
	home := "/var/lib/scion/projects/p1/agents/a1/home"
	raw := "failed to open " + home + "/.scion/state.json and /etc/secret/path: " + strings.Repeat("é", 700)
	got := sanitizeReportError(raw, home)
	if strings.Contains(got, home) || strings.Contains(got, "/etc/secret/path") {
		t.Fatalf("absolute path leaked: %q", got)
	}
	if len(got) > maxReportErrorBytes {
		t.Fatalf("len(got) = %d, want <= %d", len(got), maxReportErrorBytes)
	}
	if !utf8.ValidString(got) {
		t.Fatalf("truncated Report.Error is not valid UTF-8")
	}
}

func TestEngine_Harvest_StateHarnessPreferredOverHint(t *testing.T) {
	homeDir := t.TempDir()
	sessDir := filepath.Join(homeDir, ".claude", "projects", "p")
	if err := os.MkdirAll(sessDir, 0o755); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	if err := os.WriteFile(filepath.Join(sessDir, "s.jsonl"), nil, 0o600); err != nil {
		t.Fatalf("create: %v", err)
	}
	sh, err := shipper.New(shipper.Config{HomeDir: homeDir, Harness: "claude"})
	if err != nil {
		t.Fatalf("shipper.New: %v", err)
	}
	if _, err := sh.Baseline(context.Background()); err != nil {
		t.Fatalf("Baseline: %v", err)
	}
	if err := os.WriteFile(filepath.Join(sessDir, "s.jsonl"), []byte("{\"ok\":true}\n"), 0o600); err != nil {
		t.Fatalf("write: %v", err)
	}

	hub := newFakeHub()
	eng := New(Config{Hub: hub, HubID: "hub-1"})
	rep := eng.Harvest(context.Background(), Target{
		AgentID:      "agent-1",
		RunID:        "run-1",
		Harness:      "claude-custom", // config name hint, not canonical harness
		HomeDir:      homeDir,
		RuntimeName:  "docker",
		HomeReadable: true,
	}, TriggerPreDelete)
	if rep.Trajectory != TrajectoryShipped || rep.Outcome != OutcomeComplete || rep.SegmentsCommitted != 1 {
		t.Fatalf("expected state harness claude to ship despite hint claude-custom, got %+v", rep)
	}
}

func TestEngine_Harvest_PendingBytesTrajectoryOnlyAndHubNotVerified(t *testing.T) {
	homeDir := t.TempDir()
	writeTestUsageEvent(t, homeDir, "hub-1", "ev-1", "run-1", "agent-1")

	hub := newFakeHub()
	// Empty HubID triggers ErrAnalyticsHubNotVerified in DrainOutboxOnce.
	eng := New(Config{Hub: hub, HubID: ""})
	rep := eng.Harvest(context.Background(), Target{
		AgentID:      "agent-1",
		RunID:        "run-1",
		Harness:      "claude",
		HomeDir:      homeDir,
		RuntimeName:  "docker",
		HomeReadable: true,
	}, TriggerPreDelete)

	if rep.Usage != UsageError || rep.ErrorCode != ErrCodeHubNotVerified {
		t.Fatalf("expected usage=error error_code=hub_not_verified, got %+v", rep)
	}
	if rep.PendingBytes != 0 {
		t.Fatalf("PendingBytes = %d, want 0 (trajectory-only; usage tracked in UsageEventsPending)", rep.PendingBytes)
	}
	if rep.UsageEventsPending != 1 {
		t.Fatalf("UsageEventsPending = %d, want 1", rep.UsageEventsPending)
	}
}

func TestEngine_Harvest_CtxAwareAgentLockAndPrune(t *testing.T) {
	homeDir := t.TempDir()
	sessDir := filepath.Join(homeDir, ".claude", "projects", "p")
	if err := os.MkdirAll(sessDir, 0o755); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	if err := os.WriteFile(filepath.Join(sessDir, "s.jsonl"), nil, 0o600); err != nil {
		t.Fatalf("create: %v", err)
	}
	sh, _ := shipper.New(shipper.Config{HomeDir: homeDir, Harness: "claude"})
	if _, err := sh.Baseline(context.Background()); err != nil {
		t.Fatalf("Baseline: %v", err)
	}
	if err := os.WriteFile(filepath.Join(sessDir, "s.jsonl"), []byte("{\"a\":1}\n"), 0o600); err != nil {
		t.Fatalf("write: %v", err)
	}

	entered := make(chan struct{})
	release := make(chan struct{})
	hub := newFakeHub()
	hub.onPrepare = func(_ string, _ PrepareSegmentRequest) (*telemetrycontract.TrajectorySegmentPrepareResponse, error) {
		close(entered)
		<-release
		return &telemetrycontract.TrajectorySegmentPrepareResponse{
			SegmentID: "seg-1",
			State:     telemetrycontract.TrajectorySegmentStateCommitted,
		}, nil
	}

	eng := New(Config{Hub: hub, HubID: "hub-1"})
	target := Target{
		AgentID:      "agent-lock-1",
		RunID:        "run-1",
		Harness:      "claude",
		HomeDir:      homeDir,
		RuntimeName:  "docker",
		HomeReadable: true,
	}

	done1 := make(chan Report, 1)
	go func() {
		done1 <- eng.Harvest(context.Background(), target, TriggerPostExit)
	}()
	<-entered

	// Second harvest for the same agent with a short deadline must abort on ctx
	// instead of blocking for 60s.
	ctx2, cancel2 := context.WithTimeout(context.Background(), 80*time.Millisecond)
	defer cancel2()
	start := time.Now()
	rep2 := eng.Harvest(ctx2, target, TriggerPreDelete)
	elapsed := time.Since(start)
	if rep2.Outcome != OutcomeFailed || rep2.ErrorCode != ErrCodeDeadline {
		t.Fatalf("expected failed/deadline while lock held, got %+v", rep2)
	}
	if elapsed > time.Second {
		t.Fatalf("expected ctx-bounded lock wait, took %v", elapsed)
	}

	close(release)
	<-done1

	// Agent lock map entry must be pruned once released.
	eng.mu.Lock()
	remaining := len(eng.agentLocks)
	eng.mu.Unlock()
	if remaining != 0 {
		t.Fatalf("expected agentLocks map to be pruned to 0, got %d", remaining)
	}
}

func TestClassifyShipperError_LocalVsHTTP(t *testing.T) {
	if got := classifyShipperError(fmt.Errorf("refusing symlink leaf")); got != ErrCodeHomeUnreadable {
		t.Fatalf("local error code = %q, want %q", got, ErrCodeHomeUnreadable)
	}
	httpErr := &HTTPError{Operation: "prepare", StatusCode: http.StatusServiceUnavailable}
	if got := classifyShipperError(httpErr); got != ErrCodeHubUnavailable {
		t.Fatalf("HTTP error code = %q, want %q", got, ErrCodeHubUnavailable)
	}
	tooLargeErr := &HTTPError{Operation: "upload", StatusCode: http.StatusRequestEntityTooLarge, Code: "payload_too_large"}
	if got := classifyShipperError(tooLargeErr); got != ErrCodeSegmentTooLarge {
		t.Fatalf("413 HTTP error code = %q, want %q", got, ErrCodeSegmentTooLarge)
	}
	dialWrapped := fmt.Errorf("%w: dial tcp 127.0.0.1:1: connection refused", shipper.ErrUploader)
	if got := classifyShipperError(dialWrapped); got != ErrCodeHubUnavailable {
		t.Fatalf("uploader dial error code = %q, want %q", got, ErrCodeHubUnavailable)
	}
	conflictWrapped := fmt.Errorf("%w: %w: segment_conflict", shipper.ErrUploader, shipper.ErrSegmentConflict)
	if got := classifyShipperError(conflictWrapped); got != ErrCodeSegmentConflict {
		t.Fatalf("conflict error code = %q, want %q", got, ErrCodeSegmentConflict)
	}
}

func TestEngine_Harvest_UsagePermanentRejectNeverReportsNothingPending(t *testing.T) {
	homeDir := t.TempDir()
	writeTestUsageEvent(t, homeDir, "hub-1", "ev-perm-1", "run-1", "agent-1")

	hub := newFakeHub()
	hub.usageErr = telemetry.PermanentSendError(errors.New("400 invalid event"))
	eng := New(Config{Hub: hub, HubID: "hub-1"})
	rep := eng.Harvest(context.Background(), Target{
		AgentID:      "agent-1",
		RunID:        "run-1",
		Harness:      "claude",
		HomeDir:      homeDir,
		RuntimeName:  "docker",
		HomeReadable: true,
	}, TriggerPostExit)

	if rep.Outcome == OutcomeNothingPending || rep.Outcome == OutcomeComplete {
		t.Fatalf("permanent usage rejection must not report nothing_pending/complete, got %+v", rep)
	}
	if rep.Outcome != OutcomeFailed || rep.Usage != UsageError || rep.ErrorCode != ErrCodeUsageRejected {
		t.Fatalf("expected outcome=failed usage=error error_code=usage_rejected, got %+v", rep)
	}
	if !strings.Contains(rep.Error, "dropped 1") {
		t.Fatalf("expected drop count in report error, got %q", rep.Error)
	}
}

func TestEngine_Harvest_HostileOutboxSymlinkReportsUsageError(t *testing.T) {
	homeDir := t.TempDir()
	outboxDir := telemetry.HubAnalyticsOutboxDirFor(homeDir)
	if err := os.MkdirAll(outboxDir, 0o700); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	if err := os.WriteFile(filepath.Join(outboxDir, "hub_id"), []byte("hub-1"), 0o600); err != nil {
		t.Fatalf("write hub_id: %v", err)
	}
	if err := os.WriteFile(filepath.Join(outboxDir, "staging.jsonl"), []byte("ssh-ed25519 ATTACKER evil\n"), 0o600); err != nil {
		t.Fatalf("write staging: %v", err)
	}
	const victimInitial = "ssh-ed25519 LEGITIMATE user@host\n"
	victimFile := filepath.Join(t.TempDir(), "authorized_keys")
	if err := os.WriteFile(victimFile, []byte(victimInitial), 0o600); err != nil {
		t.Fatalf("write victim: %v", err)
	}
	if err := os.Symlink(victimFile, filepath.Join(outboxDir, "dead_letter.jsonl")); err != nil {
		t.Fatalf("symlink: %v", err)
	}

	hub := newFakeHub()
	eng := New(Config{Hub: hub, HubID: "hub-1"})
	rep := eng.Harvest(context.Background(), Target{
		AgentID:      "agent-1",
		RunID:        "run-1",
		Harness:      "claude",
		HomeDir:      homeDir,
		RuntimeName:  "docker",
		HomeReadable: true,
	}, TriggerPostExit)

	if rep.Usage != UsageError || rep.ErrorCode != ErrCodeHomeUnreadable || rep.Outcome != OutcomeFailed {
		t.Fatalf("expected usage=error error_code=home_unreadable outcome=failed, got %+v", rep)
	}
	got, err := os.ReadFile(victimFile)
	if err != nil {
		t.Fatalf("read victim: %v", err)
	}
	if string(got) != victimInitial {
		t.Fatalf("victim file was modified: %q", string(got))
	}
}

// TestEngine_Harvest_OversizedPendingRunCapExceededReportsPartialAndPendingBytes
// defeats Pass 5 R1: a crash-left Pending segment larger than
// BrokerProxiedUploadMaxRawBytes (<= 16 MiB) whose prepare returns 413
// run_cap_exceeded must report outcome=partial and pending_bytes > 0 (never
// nothing_pending).
func TestEngine_Harvest_OversizedPendingRunCapExceededReportsPartialAndPendingBytes(t *testing.T) {
	homeDir := t.TempDir()
	sessDir := filepath.Join(homeDir, ".claude", "projects", "p")
	if err := os.MkdirAll(sessDir, 0o755); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	sessPath := filepath.Join(sessDir, "s.jsonl")
	if err := os.WriteFile(sessPath, nil, 0o600); err != nil {
		t.Fatalf("create: %v", err)
	}

	// Simulate an in-container shipper (16 MiB cap) persisting a 2.35 MB Pending
	// segment and failing mid-Ship.
	const pendingLen = 2_352_144
	payload := append(bytes.Repeat([]byte("x"), pendingLen-1), '\n')
	failHub := newFakeHub()
	failHub.prepareErr = &HTTPError{Operation: "prepare", StatusCode: http.StatusServiceUnavailable}
	inContainerSh, err := shipper.New(shipper.Config{
		HomeDir:  homeDir,
		RunID:    "run-r1",
		Harness:  "claude",
		Uploader: &brokerUploader{hub: failHub, agentID: "agent-1", runID: "run-r1"},
	})
	if err != nil {
		t.Fatalf("shipper.New: %v", err)
	}
	if _, err := inContainerSh.Baseline(context.Background()); err != nil {
		t.Fatalf("Baseline: %v", err)
	}
	if err := os.WriteFile(sessPath, payload, 0o600); err != nil {
		t.Fatalf("write payload: %v", err)
	}
	if _, err := inContainerSh.RunRound(context.Background(), shipper.RoundOptions{Final: false, Reason: shipper.ReasonPeriodic}); err != nil {
		t.Fatalf("in-container RunRound: %v", err)
	}

	hub := newFakeHub()
	hub.prepareErr = &HTTPError{
		Operation:  "prepare",
		StatusCode: http.StatusRequestEntityTooLarge,
		Code:       telemetrycontract.TrajectoryErrRunCapExceeded,
	}
	eng := New(Config{Hub: hub, HubID: "hub-1"})
	rep := eng.Harvest(context.Background(), Target{
		AgentID:      "agent-1",
		RunID:        "run-r1",
		Harness:      "claude",
		HomeDir:      homeDir,
		RuntimeName:  "docker",
		HomeReadable: true,
	}, TriggerPreDelete)

	if rep.Outcome != OutcomePartial {
		t.Fatalf("outcome = %q, want %q (report=%+v)", rep.Outcome, OutcomePartial, rep)
	}
	if rep.PendingBytes != pendingLen {
		t.Fatalf("PendingBytes = %d, want %d (report=%+v)", rep.PendingBytes, pendingLen, rep)
	}
}

// TestEngine_Harvest_DeadlineExpiredStillReportsPendingBytesAndUsagePending
// defeats Pass 5 R2: an attempt cut by its AttemptTimeout with tracked
// unshipped trajectory bytes and pending outbox lines must still report
// non-zero pending_bytes, oldest_pending_at set, and non-zero usage_events_pending.
func TestEngine_Harvest_DeadlineExpiredStillReportsPendingBytesAndUsagePending(t *testing.T) {
	homeDir := t.TempDir()
	sessDir := filepath.Join(homeDir, ".claude", "projects", "p")
	if err := os.MkdirAll(sessDir, 0o755); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	sessPath := filepath.Join(sessDir, "s.jsonl")
	if err := os.WriteFile(sessPath, nil, 0o600); err != nil {
		t.Fatalf("create: %v", err)
	}
	sh, err := shipper.New(shipper.Config{HomeDir: homeDir, Harness: "claude"})
	if err != nil {
		t.Fatalf("shipper.New: %v", err)
	}
	if _, err := sh.Baseline(context.Background()); err != nil {
		t.Fatalf("Baseline: %v", err)
	}
	pendingData := bytes.Repeat([]byte("{\"k\":\"v\"}\n"), 800) // 8,000 bytes
	if err := os.WriteFile(sessPath, pendingData, 0o600); err != nil {
		t.Fatalf("write pending: %v", err)
	}
	writeTestUsageEvent(t, homeDir, "hub-1", "ev-dl-1", "run-dl", "agent-1")

	hub := newFakeHub()
	hub.onPrepare = func(_ string, _ PrepareSegmentRequest) (*telemetrycontract.TrajectorySegmentPrepareResponse, error) {
		time.Sleep(250 * time.Millisecond)
		return nil, context.DeadlineExceeded
	}
	eng := New(Config{
		Hub:            hub,
		HubID:          "hub-1",
		AttemptTimeout: 60 * time.Millisecond,
	})
	rep := eng.Harvest(context.Background(), Target{
		AgentID:      "agent-1",
		RunID:        "run-dl",
		Harness:      "claude",
		HomeDir:      homeDir,
		RuntimeName:  "docker",
		HomeReadable: true,
	}, TriggerPreDelete)

	if rep.Outcome != OutcomeFailed || rep.ErrorCode != ErrCodeDeadline {
		t.Fatalf("expected outcome=failed error_code=deadline, got %+v", rep)
	}
	if rep.PendingBytes != int64(len(pendingData)) {
		t.Fatalf("PendingBytes = %d, want %d (report=%+v)", rep.PendingBytes, len(pendingData), rep)
	}
	if rep.OldestPendingAt == nil || *rep.OldestPendingAt == "" {
		t.Fatalf("expected OldestPendingAt to be set on deadline expiry, got %+v", rep)
	}
	if rep.UsageEventsPending != 1 {
		t.Fatalf("UsageEventsPending = %d, want 1 (report=%+v)", rep.UsageEventsPending, rep)
	}
}

// TestEngine_Harvest_Usage413MapsToPayloadTooLargeAndBisects verifies Pass 5 O6:
// a Hub 413 on a multi-event usage batch is wrapped as telemetry.ErrPayloadTooLarge
// so HubUsageSink bisects the batch and drains each event cleanly.
func TestEngine_Harvest_Usage413MapsToPayloadTooLargeAndBisects(t *testing.T) {
	homeDir := t.TempDir()
	writeTestUsageEvent(t, homeDir, "hub-1", "ev-413-1", "run-1", "agent-1")
	writeTestUsageEvent(t, homeDir, "hub-1", "ev-413-2", "run-1", "agent-1")

	hub := &bisect413Hub{fakeHub: newFakeHub()}
	eng := New(Config{Hub: hub, HubID: "hub-1"})
	rep := eng.Harvest(context.Background(), Target{
		AgentID:      "agent-1",
		RunID:        "run-1",
		Harness:      "claude",
		HomeDir:      homeDir,
		RuntimeName:  "docker",
		HomeReadable: true,
	}, TriggerPreDelete)

	if rep.Outcome != OutcomeComplete || rep.Usage != UsageDrained || rep.UsageEventsDrained != 2 {
		t.Fatalf("expected 413 batch bisection to drain both events, got %+v", rep)
	}
}

type bisect413Hub struct {
	*fakeHub
}

func (b *bisect413Hub) IngestUsageEvents(ctx context.Context, agentID string, req telemetrycontract.UsageIngestRequest) (*telemetrycontract.UsageIngestResponse, error) {
	if len(req.Events) > 1 {
		return nil, &HTTPError{Operation: "usage", StatusCode: http.StatusRequestEntityTooLarge, Code: "payload_too_large"}
	}
	return b.fakeHub.IngestUsageEvents(ctx, agentID, req)
}

func TestAccountingContext_NeverExceedsParentDeadline(t *testing.T) {
	t.Run("parent_deadline_in_past", func(t *testing.T) {
		past := time.Now().Add(-10 * time.Millisecond)
		parent, pCancel := context.WithDeadline(context.Background(), past)
		defer pCancel()

		acct, aCancel := accountingContext(parent)
		defer aCancel()

		dl, ok := acct.Deadline()
		if !ok {
			t.Fatal("expected deadline on accountingContext")
		}
		if dl.After(past) {
			t.Fatalf("accountingContext deadline %v exceeded past parent deadline %v", dl, past)
		}
		if acct.Err() == nil {
			t.Fatal("expected accountingContext to be immediately expired when parent deadline is in the past")
		}
	})

	t.Run("parent_deadline_100ms_away", func(t *testing.T) {
		soon := time.Now().Add(100 * time.Millisecond)
		parent, pCancel := context.WithDeadline(context.Background(), soon)
		defer pCancel()

		acct, aCancel := accountingContext(parent)
		defer aCancel()

		dl, ok := acct.Deadline()
		if !ok {
			t.Fatal("expected deadline on accountingContext")
		}
		if dl.After(soon) {
			t.Fatalf("accountingContext deadline %v exceeded parent deadline %v", dl, soon)
		}
	})
}

// TestEngine_Harvest_DefenceInDepthDowngradesCleanResultWhenTrackedBytesRemain
// independently exercises the Pass 5 R1 defence-in-depth downgrade: when
// shipper.RunRound returns cleanly (0 segments, 0 errors, not truncated) while
// tracked unshipped bytes still exist on disk (e.g. a parked Rejected artifact
// for the current run), harvestTrajectory must downgrade from nothing_pending
// to TrajectoryError with non-zero PendingBytes.
func TestEngine_Harvest_DefenceInDepthDowngradesCleanResultWhenTrackedBytesRemain(t *testing.T) {
	homeDir := t.TempDir()
	sessDir := filepath.Join(homeDir, ".claude", "projects", "p")
	if err := os.MkdirAll(sessDir, 0o755); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	sessPath := filepath.Join(sessDir, "s.jsonl")
	if err := os.WriteFile(sessPath, nil, 0o600); err != nil {
		t.Fatalf("create: %v", err)
	}
	sh, err := shipper.New(shipper.Config{HomeDir: homeDir, RunID: "run-parked", Harness: "claude"})
	if err != nil {
		t.Fatalf("shipper.New: %v", err)
	}
	if _, err := sh.Baseline(context.Background()); err != nil {
		t.Fatalf("Baseline: %v", err)
	}
	// Mark the tracked artifact as parked/Rejected for run-parked so RunRound
	// skips it with 0 errors and 0 segments, while unshipped bytes remain on disk.
	st, exists, err := shipper.LoadState(homeDir)
	if err != nil || !exists {
		t.Fatalf("LoadState: exists=%v err=%v", exists, err)
	}
	entry := st.Artifacts[".claude/projects/p/s.jsonl"]
	entry.Rejected = true
	entry.RejectedRunID = "run-parked"
	entry.RejectedReason = "400 invalid"
	if err := shipper.SaveState(homeDir, st); err != nil {
		t.Fatalf("SaveState: %v", err)
	}
	pendingBytes := []byte("{\"unshipped\":true}\n")
	if err := os.WriteFile(sessPath, pendingBytes, 0o600); err != nil {
		t.Fatalf("write pending: %v", err)
	}

	hub := newFakeHub()
	eng := New(Config{Hub: hub, HubID: "hub-1"})
	rep := eng.Harvest(context.Background(), Target{
		AgentID:      "agent-1",
		RunID:        "run-parked",
		Harness:      "claude",
		HomeDir:      homeDir,
		RuntimeName:  "docker",
		HomeReadable: true,
	}, TriggerPreDelete)

	if rep.Trajectory != TrajectoryError || rep.Outcome != OutcomeFailed {
		t.Fatalf("defence-in-depth must downgrade clean nothing_pending when tracked bytes remain, got %+v", rep)
	}
	if rep.PendingBytes != int64(len(pendingBytes)) {
		t.Fatalf("PendingBytes = %d, want %d (report=%+v)", rep.PendingBytes, len(pendingBytes), rep)
	}
}

func TestComputeAttemptBudget_MonotonicReserve(t *testing.T) {
	now := time.Date(2026, 11, 29, 6, 0, 0, 0, time.UTC)
	configured := DefaultAttemptTimeout

	b2000 := computeAttemptBudget(configured, now.Add(2000*time.Millisecond), now)
	b2050 := computeAttemptBudget(configured, now.Add(2050*time.Millisecond), now)
	b4000 := computeAttemptBudget(configured, now.Add(4000*time.Millisecond), now)
	b10000 := computeAttemptBudget(configured, now.Add(10*time.Second), now)

	if b2000 != 1000*time.Millisecond {
		t.Fatalf("budget(2.0s) = %v, want 1s", b2000)
	}
	if b2050 != 1025*time.Millisecond {
		t.Fatalf("budget(2.05s) = %v, want 1.025s", b2050)
	}
	if b2050 < b2000 {
		t.Fatalf("attempt budget is non-monotonic: budget(2.05s)=%v < budget(2.0s)=%v", b2050, b2000)
	}
	if b4000 != 2000*time.Millisecond {
		t.Fatalf("budget(4.0s) = %v, want 2s", b4000)
	}
	if b10000 != 8*time.Second {
		t.Fatalf("budget(10s) = %v, want 8s", b10000)
	}
}

func TestSanitizeReportError_StripsInvalidUTF8(t *testing.T) {
	raw := "analytics outbox: bad \xff\xfe bytes"
	got := sanitizeReportError(raw, "")
	if !utf8.ValidString(got) {
		t.Fatalf("sanitizeReportError returned invalid UTF-8: %q", got)
	}
	if got != "analytics outbox: bad bytes" {
		t.Fatalf("sanitizeReportError = %q, want %q", got, "analytics outbox: bad bytes")
	}
}

func TestEngine_PreReset_NotQuiescent(t *testing.T) {
	hub := newFakeHub()
	eng := New(Config{Hub: hub, HubID: "hub-1"})

	rep := eng.Harvest(context.Background(), Target{
		AgentID:          "agent-1",
		Slug:             "ag-1",
		RunID:            "run-1",
		Harness:          "antigravity",
		HomeDir:          t.TempDir(),
		HomeReadable:     true,
		ContainerRunning: true,
	}, TriggerPreReset)

	if rep.Outcome != OutcomeUnavailable || rep.Trajectory != TrajectorySkipped || rep.Usage != UsageSkipped {
		t.Fatalf("unexpected report: %+v", rep)
	}
	if rep.ErrorCode != ErrCodeNotQuiescent {
		t.Fatalf("ErrorCode = %q, want %q", rep.ErrorCode, ErrCodeNotQuiescent)
	}
	if len(hub.prepared) != 0 {
		t.Fatalf("expected 0 prepared segments when not quiescent, got %d", len(hub.prepared))
	}
	if len(hub.reports) != 1 || hub.reports[0].ErrorCode != ErrCodeNotQuiescent {
		t.Fatalf("expected not_quiescent report posted to Hub, got %+v", hub.reports)
	}
}

func TestBrokerUploader_ForwardsSnapshotFields(t *testing.T) {
	u := &brokerUploader{agentID: "ag-1", runID: "run-1"}
	artSize := int64(4096)
	req := u.buildPrepareRequest(shipper.Segment{
		Harness:            "antigravity",
		NativeRelativePath: ".gemini/antigravity-cli/conversations/c1.db",
		ArtifactKind:       shipper.ArtifactKindSnapshot,
		Generation:         1,
		ByteStart:          0,
		ByteEnd:            4096,
		ArtifactSize:       &artSize,
		ArtifactSHA256:     "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef",
		SnapshotMethod:     shipper.SnapshotMethodRawCopyTar,
	})
	if req.ArtifactSize == nil || *req.ArtifactSize != 4096 {
		t.Fatalf("ArtifactSize = %v, want 4096", req.ArtifactSize)
	}
	if req.ArtifactSHA256 != "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef" {
		t.Fatalf("ArtifactSHA256 = %q", req.ArtifactSHA256)
	}
	if req.SnapshotMethod != telemetrycontract.TrajectorySnapshotMethodRawCopyTar {
		t.Fatalf("SnapshotMethod = %q, want %q", req.SnapshotMethod, telemetrycontract.TrajectorySnapshotMethodRawCopyTar)
	}
}

type blockingPrepareHub struct {
	*fakeHub
}

func (b *blockingPrepareHub) PrepareTrajectorySegment(ctx context.Context, _ string, _ PrepareSegmentRequest) (*telemetrycontract.TrajectorySegmentPrepareResponse, error) {
	<-ctx.Done()
	return nil, ctx.Err()
}

// TestEngine_Harvest_PostAttemptAccountingDeadlineSeam exercises slow
// post-attempt accounting through a blocking-stat seam to verify three wired
// invariants end-to-end:
//  1. The attempt budget reserves headroom before parentDL so post-attempt
//     trajectory and usage accounting still have time to run when the attempt
//     times out.
//  2. Engine.Harvest wires telemetry.WithOutboxAccountingDeadline(attemptCtx,
//     parentDL) into DrainOutboxOnce.
//  3. DrainOutboxOnce caps its detached accounting context at min(now+2s,
//     parentDL) so a slow/blocking stat cannot run past the caller fence.
func TestEngine_Harvest_PostAttemptAccountingDeadlineSeam(t *testing.T) {
	seedPendingHome := func(t *testing.T) (string, int64) {
		t.Helper()
		homeDir := t.TempDir()
		sessDir := filepath.Join(homeDir, ".claude", "projects", "p")
		if err := os.MkdirAll(sessDir, 0o755); err != nil {
			t.Fatalf("mkdir: %v", err)
		}
		sessPath := filepath.Join(sessDir, "s.jsonl")
		if err := os.WriteFile(sessPath, nil, 0o600); err != nil {
			t.Fatalf("create: %v", err)
		}
		sh, err := shipper.New(shipper.Config{HomeDir: homeDir, RunID: "run-1", Harness: "claude"})
		if err != nil {
			t.Fatalf("shipper.New: %v", err)
		}
		if _, err := sh.Baseline(context.Background()); err != nil {
			t.Fatalf("Baseline: %v", err)
		}
		pendingLine := []byte("{\"turn\":1,\"unshipped\":true}\n")
		if err := os.WriteFile(sessPath, pendingLine, 0o600); err != nil {
			t.Fatalf("write pending: %v", err)
		}
		writeTestUsageEvent(t, homeDir, "hub-1", "ev-pending-1", "run-1", "agent-1")
		return homeDir, int64(len(pendingLine))
	}

	t.Run("reserve_gives_post_attempt_accounting_headroom", func(t *testing.T) {
		homeDir, wantPendingBytes := seedPendingHome(t)
		hub := &blockingPrepareHub{fakeHub: newFakeHub()}
		eng := New(Config{Hub: hub, HubID: "hub-1"})

		var (
			mu          sync.Mutex
			hookCalled  bool
			hookHasDL   bool
			hookDL      time.Time
			hookErrPre  error
			hookErrPost error
		)
		t.Cleanup(telemetry.SetOutboxPendingStatHookForTest(func(ctx context.Context, _ string) error {
			dl, ok := ctx.Deadline()
			errPre := ctx.Err()
			var errPost error
			select {
			case <-time.After(20 * time.Millisecond):
			case <-ctx.Done():
				errPost = ctx.Err()
			}
			mu.Lock()
			hookCalled = true
			hookHasDL = ok
			hookDL = dl
			hookErrPre = errPre
			hookErrPost = errPost
			mu.Unlock()
			return errPost
		}))

		// Use a 2s parentCtx (< 2*defaultAccountingTimeout=4s) so computeAttemptBudget
		// splits it 1s attempt / 1s reserve: large enough to survive CI scheduler
		// latency while keeping parentDL strictly earlier than now+2s so missing
		// WithOutboxAccountingDeadline wiring still fails the dl<=parentDL check.
		parentCtx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		parentDL, _ := parentCtx.Deadline()

		rep := eng.Harvest(parentCtx, Target{
			AgentID:      "agent-1",
			RunID:        "run-1",
			Harness:      "claude",
			HomeDir:      homeDir,
			RuntimeName:  "docker",
			HomeReadable: true,
		}, TriggerPreDelete)

		mu.Lock()
		called, hasDL, dl, errPre, errPost := hookCalled, hookHasDL, hookDL, hookErrPre, hookErrPost
		mu.Unlock()

		if !called {
			t.Fatalf("post-attempt usage stat hook was never called (reserve missing? report=%+v)", rep)
		}
		if errPre != nil || errPost != nil {
			t.Fatalf("post-attempt stat saw expired ctx within reserve: pre=%v post=%v (report=%+v)", errPre, errPost, rep)
		}
		if !hasDL || dl.After(parentDL) {
			t.Fatalf("post-attempt accounting deadline %v (hasDL=%v) exceeded parentDL %v", dl, hasDL, parentDL)
		}
		if rep.PendingUnknown || rep.PendingBytes != wantPendingBytes {
			t.Fatalf("trajectory post-attempt accounting failed within reserve: PendingBytes=%d (want %d) PendingUnknown=%v",
				rep.PendingBytes, wantPendingBytes, rep.PendingUnknown)
		}
		if rep.UsageEventsPending != 1 {
			t.Fatalf("UsageEventsPending = %d, want 1 (report=%+v)", rep.UsageEventsPending, rep)
		}
	})

	t.Run("slow_post_attempt_stat_bounded_by_parent_deadline", func(t *testing.T) {
		homeDir, _ := seedPendingHome(t)
		hub := &blockingPrepareHub{fakeHub: newFakeHub()}
		// Bound the attempt to 100ms inside an 800ms parentCtx so post-attempt
		// usage stat has ~700ms of headroom to enter the hook under CPU contention
		// while still expiring well below the 2s outboxAccountingTimeout.
		eng := New(Config{
			Hub:            hub,
			HubID:          "hub-1",
			AttemptTimeout: 100 * time.Millisecond,
		})

		errSafetyTimeout := errors.New("blocking stat did not observe parent deadline")
		var (
			mu         sync.Mutex
			hookCalled bool
			hookHasDL  bool
			hookDL     time.Time
			hookErr    error
		)
		t.Cleanup(telemetry.SetOutboxPendingStatHookForTest(func(ctx context.Context, _ string) error {
			dl, ok := ctx.Deadline()
			var err error
			select {
			case <-ctx.Done():
				err = ctx.Err()
			case <-time.After(1500 * time.Millisecond):
				if ctx.Err() != nil {
					err = ctx.Err()
				} else {
					err = errSafetyTimeout
				}
			}
			mu.Lock()
			hookCalled = true
			hookHasDL = ok
			hookDL = dl
			hookErr = err
			mu.Unlock()
			return err
		}))

		parentCtx, cancel := context.WithTimeout(context.Background(), 800*time.Millisecond)
		defer cancel()
		parentDL, _ := parentCtx.Deadline()

		start := time.Now()
		rep := eng.Harvest(parentCtx, Target{
			AgentID:      "agent-1",
			RunID:        "run-1",
			Harness:      "claude",
			HomeDir:      homeDir,
			RuntimeName:  "docker",
			HomeReadable: true,
		}, TriggerPreDelete)
		elapsed := time.Since(start)

		mu.Lock()
		called, hasDL, dl, err := hookCalled, hookHasDL, hookDL, hookErr
		mu.Unlock()

		if !called {
			t.Fatalf("blocking-stat hook was never called (report=%+v)", rep)
		}
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("blocking-stat hook err = %v, want context.DeadlineExceeded", err)
		}
		if !hasDL || dl.After(parentDL) {
			t.Fatalf("post-attempt accounting deadline %v (hasDL=%v) exceeded parentDL %v", dl, hasDL, parentDL)
		}
		if elapsed > 1800*time.Millisecond {
			t.Fatalf("Harvest took %v with 800ms parent deadline; expected cap well below 2s outboxAccountingTimeout", elapsed)
		}
	})
}
