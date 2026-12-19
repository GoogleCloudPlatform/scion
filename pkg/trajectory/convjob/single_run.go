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
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/sciontool/trajectory"
	"github.com/GoogleCloudPlatform/scion/pkg/storage"
)

const (
	// DefaultSingleRunMaxAddressSpaceMiB is the default RLIMIT_AS ceiling (6144 MiB)
	// for per-run child worker processes spawned under the sandbox runner
	// (contract-v3 §F).
	//
	// Nesting requirement: the harness converter runs as a grandchild inside
	// this `--single-run` child, and `internal normalize-exec` clamps every
	// child RLIMIT_AS to its parent's hard limit (setRlimitClamped). Setting
	// the child ceiling to 6144 MiB (>= converter's 4096 MiB default) ensures
	// the converter gets its full 4096 MiB virtual address space (paired with
	// GOMEMLIMIT=768MiB via ExtraEnv) while both processes remain OS-bounded.
	DefaultSingleRunMaxAddressSpaceMiB = 6144

	// DefaultSingleRunTimeoutMargin is added on top of the converter wall-clock
	// timeout for the `--single-run` child process so segment download,
	// reassembly, validation, and L1 upload time do not starve or preempt the
	// converter's own timeout budget.
	DefaultSingleRunTimeoutMargin = 10 * time.Minute

	// DefaultSingleRunCPUMarginSeconds is added on top of the converter
	// RLIMIT_CPU ceiling for the `--single-run` child process so gzip
	// decompression, hashing, and chunk compression CPU do not exhaust the
	// child's CPU limit before the converter's own budget.
	DefaultSingleRunCPUMarginSeconds = 300

	// DefaultSingleRunMaxFileSizeMiB is the default RLIMIT_FSIZE ceiling (4096 MiB)
	// for per-run child worker processes so they can spool raw/usage/ATIF temp
	// files and write local storage while converter subprocesses keep RLIMIT_FSIZE=0.
	DefaultSingleRunMaxFileSizeMiB = 4096

	// maxSingleRunStdinBytes caps the JSON input passed from parent to child.
	maxSingleRunStdinBytes = 16 << 20

	// maxSingleRunStdoutBytes caps the small structured JSON result emitted by
	// a --single-run child process.
	maxSingleRunStdoutBytes = 4 << 20
)

// FormatRunKey formats a RunKey as "<project_id>/<agent_id>/<run_id>" for
// `--single-run`.
func FormatRunKey(k RunKey) string {
	return k.ProjectID + "/" + k.AgentID + "/" + k.RunID
}

// ParseRunKey parses "<project_id>/<agent_id>/<run_id>" into a RunKey.
func ParseRunKey(s string) (RunKey, error) {
	parts := strings.Split(s, "/")
	if len(parts) != 3 {
		return RunKey{}, fmt.Errorf("invalid --single-run key %q (expected <project>/<agent>/<run>)", s)
	}
	for _, p := range parts {
		if !isSafePathToken(p) {
			return RunKey{}, fmt.Errorf("invalid --single-run key %q: unsafe path token %q", s, p)
		}
	}
	return RunKey{
		ProjectID: parts[0],
		AgentID:   parts[1],
		RunID:     parts[2],
	}, nil
}

// SingleRunInput is the structured JSON payload sent by the parent orchestrator
// on stdin to `sciontool trajectory convert --single-run <project>/<agent>/<run>`.
type SingleRunInput struct {
	Candidate                RunCandidate  `json:"candidate"`
	ParserVersion            string        `json:"parser_version"`
	ATIFVersion              string        `json:"atif_version,omitempty"`
	Since                    *time.Time    `json:"since,omitempty"`
	Until                    *time.Time    `json:"until,omitempty"`
	Settle                   time.Duration `json:"settle"`
	Now                      time.Time     `json:"now"`
	MaxRowsPerChunk          int           `json:"max_rows_per_chunk,omitempty"`
	MaxRunMemoryBytes        int64         `json:"max_run_memory_bytes,omitempty"`
	MaxATIFAccumulationBytes int64         `json:"max_atif_accumulation_bytes,omitempty"`
	MaxSessionsPerRun        int           `json:"max_sessions_per_run,omitempty"`
	SnapshotFSizeFactor      int           `json:"snapshot_fsize_factor,omitempty"`
	MaxSnapshotGenerations   int           `json:"max_snapshot_generations,omitempty"`
	SingleRunMaxFileSizeMiB  int           `json:"single_run_max_file_size_mib,omitempty"`
}

// SingleRunResult is the small structured JSON line emitted on stdout by a
// `--single-run` child worker process (contract-v3 §F).
type SingleRunResult struct {
	Outcome      RunOutcome `json:"outcome"`
	FailureKind  string     `json:"failure_kind,omitempty"`
	FailureClass string     `json:"failure_class,omitempty"`
	FatalError   string     `json:"fatal_error,omitempty"`
	FilteredOut  bool       `json:"filtered_out,omitempty"`
}

// RunSingle executes one run's conversion inside a `--single-run` child worker
// process (contract-v3 §F). When stdin contains a JSON SingleRunInput from the
// parent orchestrator, it uses that candidate directly; when stdin is empty, it
// discovers the target run from storage.
func RunSingle(ctx context.Context, opts Options, runKeyStr string, stdin io.Reader) (*SingleRunResult, error) {
	// Mark the single-run worker as a Linux child subreaper so any converter
	// descendant that escapes the process group (e.g. via setsid) is reparented
	// to this worker and killed/reaped before any output is built or uploaded.
	if err := enableChildSubreaper(); err != nil {
		return nil, err
	}

	key, err := ParseRunKey(runKeyStr)
	if err != nil {
		return nil, err
	}

	store := opts.Storage
	hubID := opts.HubID
	baseURI := opts.BaseURI
	var closeStore func()
	if store == nil {
		target, err := ParseStorageURL(opts.StorageURL)
		if err != nil {
			return nil, err
		}
		opened, err := OpenStorage(ctx, target)
		if err != nil {
			return nil, fmt.Errorf("open storage: %w", err)
		}
		store = opened
		closeStore = func() { _ = opened.Close() }
		hubID = target.HubID
		baseURI = target.BaseURI
	}
	if closeStore != nil {
		defer closeStore()
	}
	if hubID == "" {
		return nil, fmt.Errorf("hub_id is required")
	}

	var input SingleRunInput
	var hasInput bool
	if stdin != nil {
		raw, rErr := io.ReadAll(io.LimitReader(stdin, maxSingleRunStdinBytes+1))
		if rErr != nil {
			return nil, fmt.Errorf("read single-run input: %w", rErr)
		}
		if len(raw) > maxSingleRunStdinBytes {
			return nil, fmt.Errorf("single-run input exceeds %d bytes", maxSingleRunStdinBytes)
		}
		raw = bytes.TrimSpace(raw)
		if len(raw) > 0 {
			if err := json.Unmarshal(raw, &input); err != nil {
				return nil, fmt.Errorf("decode single-run input: %w", err)
			}
			hasInput = true
		}
	}

	nowFn := opts.Now
	if nowFn == nil {
		nowFn = func() time.Time { return time.Now().UTC() }
	}
	now := nowFn().UTC()

	settle := opts.Settle
	if !opts.SettleSet && settle == 0 {
		settle = DefaultSettleDuration
	}

	var cand RunCandidate
	var pv string
	since := opts.Since
	until := opts.Until
	if hasInput {
		cand = input.Candidate
		pv = input.ParserVersion
		if input.ATIFVersion != "" {
			normVer, avErr := NormalizeATIFVersionFlag(input.ATIFVersion)
			if avErr != nil {
				return nil, fmt.Errorf("invalid single-run input atif_version: %w", avErr)
			}
			opts.ATIFVersion = normVer
		}
		if input.Since != nil {
			since = input.Since
		}
		if input.Until != nil {
			until = input.Until
		}
		settle = input.Settle
		if !input.Now.IsZero() {
			now = input.Now.UTC()
		}
		if input.MaxRowsPerChunk > 0 {
			opts.MaxRowsPerChunk = input.MaxRowsPerChunk
		}
		if input.MaxRunMemoryBytes > 0 {
			opts.MaxRunMemoryBytes = input.MaxRunMemoryBytes
		}
		if input.MaxATIFAccumulationBytes > 0 {
			opts.MaxATIFAccumulationBytes = input.MaxATIFAccumulationBytes
		}
		if input.MaxSessionsPerRun > 0 {
			opts.MaxSessionsPerRun = input.MaxSessionsPerRun
		}
		if input.SnapshotFSizeFactor > 0 {
			opts.SnapshotFSizeFactor = input.SnapshotFSizeFactor
		}
		if input.MaxSnapshotGenerations > 0 {
			opts.MaxSnapshotGenerations = input.MaxSnapshotGenerations
		}
		if input.SingleRunMaxFileSizeMiB > 0 {
			opts.SingleRunLimits.MaxFileSizeMiB = input.SingleRunMaxFileSizeMiB
		}
	} else {
		foundCand, found, err := DiscoverSingleRunCandidate(ctx, store, hubID, key)
		if err != nil {
			if IsStorageAuthError(err) {
				return &SingleRunResult{
					FailureKind: FailureKindFatalAuth,
					FatalError:  err.Error(),
				}, nil
			}
			return nil, err
		}
		if !found {
			return nil, fmt.Errorf("run %s not found in storage", runKeyStr)
		}
		cand = foundCand
		atifVerExplicit := strings.TrimSpace(opts.ATIFVersion) != ""
		atifVer, avErr := NormalizeATIFVersionFlag(opts.ATIFVersion)
		if avErr != nil {
			return nil, avErr
		}
		opts.ATIFVersion = atifVer
		resolvedPV, supported := resolveParserVersionForATIF(cand.Harness, opts.ParserVersion, atifVer, atifVerExplicit, opts.SupportedParserVersions)
		if resolvedPV == "" || !supported {
			return nil, fmt.Errorf("no supported parser_version for harness %q", cand.Harness)
		}
		pv = resolvedPV
	}

	cfg := buildResolvedConfig(opts, hubID, baseURI)
	cfg.isSingleRunWorker = true
	ensureExecutor := makeLazySandboxExecutor(opts.Executor, opts.WorkDir, opts.SelfExe)

	res := executeSingleRunInProcess(ctx, store, cfg, ensureExecutor, cand, pv, since, until, settle, now, opts.DryRun)
	return &res, nil
}

func executeSingleRunInProcess(
	ctx context.Context,
	store storage.Storage,
	cfg resolvedConfig,
	ensureExecutor func() (trajectory.NormalizeExecutor, error),
	cand RunCandidate,
	pv string,
	since, until *time.Time,
	settle time.Duration,
	now time.Time,
	dryRun bool,
) SingleRunResult {
	snap, err := LoadRunSnapshot(ctx, store, cfg.hubID, cand)
	if err != nil {
		if ctx.Err() != nil {
			return SingleRunResult{
				FailureKind: FailureKindFatalCancel,
				FatalError:  ctx.Err().Error(),
			}
		}
		if IsStorageAuthError(err) {
			return SingleRunResult{
				FailureKind: FailureKindFatalAuth,
				FatalError:  err.Error(),
			}
		}
		return SingleRunResult{
			Outcome: RunOutcome{
				ProjectID:     cand.Key.ProjectID,
				AgentID:       cand.Key.AgentID,
				RunID:         cand.Key.RunID,
				Harness:       cand.Harness,
				ParserVersion: pv,
				InventorySeq:  cand.InventorySeq,
				Status:        RunStatusParseFailed,
				Error:         err.Error(),
			},
			FailureKind: FailureKindTransient,
		}
	}
	if snap.DiscoveryErr != nil {
		fk := snap.DiscoveryFailureKind
		if fk == "" {
			fk = FailureKindTransient
		}
		return SingleRunResult{
			Outcome: RunOutcome{
				ProjectID:     snap.Key.ProjectID,
				AgentID:       snap.Key.AgentID,
				RunID:         snap.Key.RunID,
				Harness:       snap.Harness,
				ParserVersion: pv,
				InventorySeq:  snap.InventorySeq,
				DT:            snap.DT,
				Status:        RunStatusParseFailed,
				Error:         snap.DiscoveryErr.Error(),
			},
			FailureKind:  fk,
			FailureClass: snap.DiscoveryFailureClass,
		}
	}

	if since != nil && snap.NewestCommittedAt.Before(*since) {
		return SingleRunResult{FilteredOut: true}
	}
	if until != nil && snap.NewestCommittedAt.After(*until) {
		return SingleRunResult{FilteredOut: true}
	}

	if settle > 0 && now.Sub(snap.NewestCommittedAt) < settle {
		return SingleRunResult{
			Outcome: RunOutcome{
				ProjectID:     snap.Key.ProjectID,
				AgentID:       snap.Key.AgentID,
				RunID:         snap.Key.RunID,
				Harness:       snap.Harness,
				ParserVersion: pv,
				InventorySeq:  snap.InventorySeq,
				DT:            snap.DT,
				Status:        RunStatusSkippedUnsettled,
			},
		}
	}

	if dryRun {
		return SingleRunResult{
			Outcome: RunOutcome{
				ProjectID:     snap.Key.ProjectID,
				AgentID:       snap.Key.AgentID,
				RunID:         snap.Key.RunID,
				Harness:       snap.Harness,
				ParserVersion: pv,
				InventorySeq:  snap.InventorySeq,
				DT:            snap.DT,
				Status:        RunStatusDryRun,
			},
		}
	}

	ex, err := ensureExecutor()
	if err != nil {
		return SingleRunResult{
			Outcome: RunOutcome{
				ProjectID:     snap.Key.ProjectID,
				AgentID:       snap.Key.AgentID,
				RunID:         snap.Key.RunID,
				Harness:       snap.Harness,
				ParserVersion: pv,
				InventorySeq:  snap.InventorySeq,
				DT:            snap.DT,
				Status:        RunStatusParseFailed,
				Error:         err.Error(),
			},
			FailureKind: FailureKindTransient,
		}
	}

	outcome, failKind, failClass, fatalErr := convertRunIsolated(ctx, store, cfg, ex, snap, pv)
	if fatalErr != nil {
		if failKind == "" {
			if ctx.Err() != nil {
				failKind = FailureKindFatalCancel
			} else if IsStorageAuthError(fatalErr) {
				failKind = FailureKindFatalAuth
			}
		}
		return SingleRunResult{
			Outcome:     outcome,
			FailureKind: failKind,
			FatalError:  fatalErr.Error(),
		}
	}
	return SingleRunResult{
		Outcome:      outcome,
		FailureKind:  failKind,
		FailureClass: failClass,
	}
}

// executeSingleRunChild spawns a per-run `sciontool trajectory convert
// --single-run <project>/<agent>/<run>` child process under the sandbox runner
// (contract-v3 §F) so the parent orchestrator's memory is bounded by
// construction regardless of how hostile or large a run is.
func executeSingleRunChild(
	ctx context.Context,
	childExec trajectory.NormalizeExecutor,
	opts Options,
	cfg resolvedConfig,
	cand RunCandidate,
	pv string,
	settle time.Duration,
	now time.Time,
) (SingleRunResult, error) {
	selfExe := opts.SelfExe
	if selfExe == "" {
		exe, err := os.Executable()
		if err != nil {
			return SingleRunResult{}, fmt.Errorf("resolve executable for --single-run child: %w", err)
		}
		selfExe = exe
	}

	storageURL := opts.StorageURL
	if strings.HasPrefix(storageURL, "file://") {
		rawPath := strings.TrimPrefix(storageURL, "file://")
		if absPath, err := filepath.Abs(rawPath); err == nil {
			storageURL = "file://" + filepath.ToSlash(absPath)
		}
	}

	workDir := cfg.workDir
	if workDir == "" {
		workDir = os.TempDir()
	}
	if absWork, err := filepath.Abs(workDir); err == nil {
		workDir = absWork
	}

	args := []string{
		selfExe,
		"trajectory", "convert",
		"--single-run", FormatRunKey(cand.Key),
		"--storage", storageURL,
		"--atif-version", cfg.atifVersion,
		"--parser-version", pv,
		"--work-dir", workDir,
		"--settle", settle.String(),
		"--timeout", cfg.timeout.String(),
		"--cpu-seconds", strconv.Itoa(cfg.limits.CPUSeconds),
		"--max-address-space-mib", strconv.Itoa(cfg.limits.MaxAddressSpaceMiB),
		"--max-stdout-bytes", strconv.FormatInt(cfg.maxStdoutBytes, 10),
		"--max-run-memory-bytes", strconv.FormatInt(cfg.maxRunMemoryBytes, 10),
		"--max-sessions-per-run", strconv.Itoa(cfg.maxSessionsPerRun),
		"--gomemlimit", cfg.goMemLimit,
	}
	if opts.Reconvert {
		args = append(args, "--reconvert")
	}

	input := SingleRunInput{
		Candidate:                cand,
		ParserVersion:            pv,
		ATIFVersion:              cfg.atifVersion,
		Since:                    opts.Since,
		Until:                    opts.Until,
		Settle:                   settle,
		Now:                      now,
		MaxRowsPerChunk:          cfg.maxRowsPerChunk,
		MaxRunMemoryBytes:        cfg.maxRunMemoryBytes,
		MaxATIFAccumulationBytes: cfg.maxATIFBytes,
		MaxSessionsPerRun:        cfg.maxSessionsPerRun,
		SnapshotFSizeFactor:      cfg.snapshotFSizeFactor,
		MaxSnapshotGenerations:   cfg.maxSnapshotGenerations,
		SingleRunMaxFileSizeMiB:  cfg.singleRunMaxFileSizeMiB,
	}
	inputBytes, err := json.Marshal(input)
	if err != nil {
		return SingleRunResult{}, fmt.Errorf("marshal single-run input: %w", err)
	}

	childLimits := opts.SingleRunLimits
	if childLimits.MaxAddressSpaceMiB <= 0 {
		childLimits.MaxAddressSpaceMiB = DefaultSingleRunMaxAddressSpaceMiB
		if cfg.limits.MaxAddressSpaceMiB > childLimits.MaxAddressSpaceMiB {
			childLimits.MaxAddressSpaceMiB = cfg.limits.MaxAddressSpaceMiB
		}
	}
	if childLimits.CPUSeconds <= 0 {
		childLimits.CPUSeconds = cfg.limits.CPUSeconds + DefaultSingleRunCPUMarginSeconds
	}
	if childLimits.MaxFileSizeMiB <= 0 {
		childLimits.MaxFileSizeMiB = DefaultSingleRunMaxFileSizeMiB
	}

	childTimeoutMargin := opts.SingleRunTimeoutMargin
	if childTimeoutMargin <= 0 {
		childTimeoutMargin = DefaultSingleRunTimeoutMargin
	}
	childTimeout := cfg.timeout + childTimeoutMargin

	var extraEnv map[string]string
	if cfg.goMemLimit != "" {
		extraEnv = map[string]string{"GOMEMLIMIT": cfg.goMemLimit}
	}

	execRes, execErr := childExec.Execute(ctx, trajectory.NormalizeExecRequest{
		Command:             args,
		Input:               inputBytes,
		Limits:              childLimits,
		Timeout:             childTimeout,
		ExtraEnv:            extraEnv,
		MaxStdoutTotalBytes: maxSingleRunStdoutBytes,
	})
	if ctxErr := ctx.Err(); ctxErr != nil {
		return SingleRunResult{
			FailureKind: FailureKindFatalCancel,
			FatalError:  ctxErr.Error(),
		}, nil
	}
	if execErr != nil && execRes == nil {
		// Child process failed to start (e.g. fork EAGAIN/ENOMEM): transient.
		return SingleRunResult{
			Outcome: RunOutcome{
				ProjectID:     cand.Key.ProjectID,
				AgentID:       cand.Key.AgentID,
				RunID:         cand.Key.RunID,
				Harness:       cand.Harness,
				ParserVersion: pv,
				InventorySeq:  cand.InventorySeq,
				Status:        RunStatusParseFailed,
				Error:         fmt.Sprintf("start single-run child: %v", execErr),
			},
			FailureKind: FailureKindTransient,
		}, nil
	}

	if execRes.TimedOut {
		return SingleRunResult{
			Outcome: RunOutcome{
				ProjectID:         cand.Key.ProjectID,
				AgentID:           cand.Key.AgentID,
				RunID:             cand.Key.RunID,
				Harness:           cand.Harness,
				ParserVersion:     pv,
				InventorySeq:      cand.InventorySeq,
				Status:            RunStatusParseFailed,
				ChildPeakRSSBytes: execRes.PeakRSSBytes,
				Error:             "single-run child timed out",
			},
			FailureKind:  FailureKindAttempt,
			FailureClass: FailureClassConverterTimeout,
		}, nil
	}

	// Parse the structured SingleRunResult emitted by the child on stdout.
	var parsed SingleRunResult
	parsedOK := false
	for i := len(execRes.StdoutLines) - 1; i >= 0; i-- {
		line := bytes.TrimSpace(execRes.StdoutLines[i])
		if len(line) == 0 {
			continue
		}
		if err := json.Unmarshal(line, &parsed); err == nil && (parsed.Outcome.Status != "" || parsed.FailureKind != "" || parsed.FilteredOut) {
			parsedOK = true
			break
		}
	}

	if parsedOK {
		parsed.Outcome.ChildPeakRSSBytes = execRes.PeakRSSBytes
		return parsed, nil
	}

	// Child crashed / OOM-killed / exited without a valid structured result:
	// attempt-counted per contract-v3 §F.
	msg := fmt.Sprintf("single-run child exited with code %d", execRes.ExitCode)
	if execRes.Signal != "" {
		msg += fmt.Sprintf(" (signal %s)", execRes.Signal)
	}
	if len(execRes.Stderr) > 0 {
		snippet := strings.TrimSpace(string(execRes.Stderr))
		if len(snippet) > 512 {
			snippet = snippet[:512]
		}
		msg += ": " + snippet
	}
	return SingleRunResult{
		Outcome: RunOutcome{
			ProjectID:         cand.Key.ProjectID,
			AgentID:           cand.Key.AgentID,
			RunID:             cand.Key.RunID,
			Harness:           cand.Harness,
			ParserVersion:     pv,
			InventorySeq:      cand.InventorySeq,
			Status:            RunStatusParseFailed,
			ChildPeakRSSBytes: execRes.PeakRSSBytes,
			Error:             msg,
		},
		FailureKind:  FailureKindAttempt,
		FailureClass: FailureClassChildCrash,
	}, nil
}

func makeLazySandboxExecutor(preset trajectory.NormalizeExecutor, workDir, selfExe string) func() (trajectory.NormalizeExecutor, error) {
	executor := preset
	return func() (trajectory.NormalizeExecutor, error) {
		if executor != nil {
			return executor, nil
		}
		workHome := workDir
		if workHome == "" {
			workHome = os.TempDir()
		}
		ex, err := trajectory.NewSandboxExecutor(trajectory.SandboxExecutorConfig{
			HomeDir:             workHome,
			AllowCurrentNonRoot: true,
			SelfExe:             selfExe,
		})
		if err != nil {
			return nil, fmt.Errorf("init sandbox executor (job must run as a non-root user): %w", err)
		}
		executor = ex
		return executor, nil
	}
}
