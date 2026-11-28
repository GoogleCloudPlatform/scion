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
	"context"
	"fmt"
	"os"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/sciontool/trajectory"
	"github.com/GoogleCloudPlatform/scion/pkg/storage"
	"github.com/GoogleCloudPlatform/scion/pkg/telemetrycontract"
	"github.com/GoogleCloudPlatform/scion/pkg/trajectory/l1"
	"github.com/GoogleCloudPlatform/scion/pkg/version"
)

// DefaultSettleDuration is the default --settle window (contract-v3 §C).
const DefaultSettleDuration = 2 * time.Hour

// manifestListClockSkew is the tolerance applied when pre-filtering runs by
// listed manifest object timestamps before downloading manifests (contract-v3 §E).
const manifestListClockSkew = 5 * time.Minute

// Per-run converter subprocess resource defaults (contract-v3 §E).
// Go runtimes reserve virtual address space for heap arenas, so 4096 MiB
// RLIMIT_AS paired with GOMEMLIMIT=768MiB avoids startup failures while
// bounding RSS. The 8 GiB stdout cap accommodates the 2 GiB per-run raw cap
// with expansion when streaming line-by-line via OnStdoutLine.
const (
	DefaultConverterTimeout            = 30 * time.Minute
	DefaultConverterCPUSeconds         = 1200
	DefaultConverterMaxAddressSpaceMiB = 4096
	DefaultConverterGoMemLimit         = "768MiB"
	DefaultConverterMaxStdoutBytes     = int64(8) << 30 // 8 GiB

	// DefaultMaxRunMemoryBytes caps estimated per-run parent state memory
	// (dedupe key hash set + session accumulators). At 32 B/dedupe entry this
	// allows ~4.19M unique usage records per run while preventing a hostile
	// event-dense run from exhausting parent heap.
	DefaultMaxRunMemoryBytes = int64(128) << 20 // 128 MiB
)

// Per-run outcome statuses reported in the job summary.
const (
	RunStatusConverted             = "converted"
	RunStatusDryRun                = "dry_run"
	RunStatusParseFailed           = "parse_failed"
	RunStatusSkippedUnsettled      = "skipped_unsettled"
	RunStatusSkippedAlreadyDone    = "skipped_already_converted"
	RunStatusSkippedPreviouslyFail = "skipped_previously_failed"
	RunStatusSkippedNoConverter    = "skipped_no_converter"
	RunStatusSkippedFiltered       = "skipped_filtered"
	RunStatusSkippedMaxRunsReached = "skipped_max_runs"
)

// Exit codes defined by contract-v3 §C.
const (
	ExitCodeOK          = 0
	ExitCodeFatal       = 1
	ExitCodeParseFailed = 2
)

// Options configures one invocation of Run.
type Options struct {
	// StorageURL is gs://<bucket>/<hub_id>/ or file:///path/<hub_id>/.
	// Optional when Storage and HubID are supplied directly (e.g. in tests).
	StorageURL string
	Storage    storage.Storage
	HubID      string
	BaseURI    string

	ProjectID     string
	RunID         string
	Harness       string
	Since         *time.Time
	Until         *time.Time
	Settle        time.Duration
	SettleSet     bool
	ParserVersion string
	Reconvert     bool
	MaxRuns       int
	WorkDir       string
	DryRun        bool

	// Optional overrides for testing / runtime customization.
	Now              func() time.Time
	Executor         trajectory.NormalizeExecutor
	ConverterCommand func(harness, parserVersion string) ([]string, error)
	// SupportedParserVersions optionally overrides which parser_version values
	// this binary implements (keyed by harness -> set of parser versions).
	// When nil, defaults to the registry's ConverterParserVersion per harness.
	SupportedParserVersions map[string][]string
	Limits                  trajectory.NormalizeLimits
	// GoMemLimit configures GOMEMLIMIT via ExtraEnv for Go converter
	// subprocesses (default DefaultConverterGoMemLimit = "768MiB").
	GoMemLimit string
	// MaxStdoutBytes caps total streaming stdout bytes per run (default
	// DefaultConverterMaxStdoutBytes = 8 GiB).
	MaxStdoutBytes int64
	// MaxRunMemoryBytes caps estimated per-run parent state memory (default
	// DefaultMaxRunMemoryBytes = 128 MiB). Exceeding it marks only that run
	// parse_failed and continues the batch.
	MaxRunMemoryBytes int64
	// MaxATIFAccumulationBytes optionally overrides the per-session ATIF
	// accumulation cap (default 64 MiB). Exceeding it degrades only that
	// session to an index-only entry while keeping Tier A usage_records.
	MaxATIFAccumulationBytes int64
	Timeout                  time.Duration
	MaxRowsPerChunk          int
	ConverterVersion         string

	// onStdoutLineHook is an unexported test hook invoked inside ProcessLine
	// to exercise real-executor goroutine panic recovery.
	onStdoutLineHook func([]byte) error
}

// RunOutcome describes the result of evaluating or converting one run.
type RunOutcome struct {
	ProjectID             string `json:"project_id"`
	AgentID               string `json:"agent_id"`
	RunID                 string `json:"run_id"`
	Harness               string `json:"harness"`
	ParserVersion         string `json:"parser_version,omitempty"`
	InventorySeq          int    `json:"inventory_seq"`
	DT                    string `json:"dt,omitempty"`
	Status                string `json:"status"`
	UsageRecordCount      int    `json:"usage_record_count,omitempty"`
	SessionCount          int    `json:"session_count,omitempty"`
	ObjectsWritten        int    `json:"objects_written,omitempty"`
	ObjectsVerified       int    `json:"objects_verified,omitempty"`
	PeakRSSBytes          int64  `json:"peak_rss_bytes,omitempty"`
	AttributionConflicts  int    `json:"attribution_conflicts,omitempty"`
	AttributionIncomplete bool   `json:"attribution_incomplete,omitempty"`
	DroppedLines          int    `json:"dropped_lines,omitempty"`
	FirstDropError        string `json:"first_drop_error,omitempty"`
	StrippedDimensions    int    `json:"stripped_dimensions,omitempty"`
	DuplicateUsageMerged  int    `json:"duplicate_usage_merged,omitempty"`
	MarkerPath            string `json:"marker_path,omitempty"`
	Error                 string `json:"error,omitempty"`
}

// Summary is the structured output of a converter job invocation.
type Summary struct {
	HubID           string       `json:"hub_id"`
	DryRun          bool         `json:"dry_run"`
	DiscoveredRuns  int          `json:"discovered_runs"`
	ConvertedRuns   int          `json:"converted_runs"`
	ParseFailedRuns int          `json:"parse_failed_runs"`
	SkippedRuns     int          `json:"skipped_runs"`
	Runs            []RunOutcome `json:"runs"`
}

// ExitCode returns 0 when all selected runs converted or skipped cleanly, or 2
// when at least one run ended in parse_failed.
func (s *Summary) ExitCode() int {
	if s != nil && s.ParseFailedRuns > 0 {
		return ExitCodeParseFailed
	}
	return ExitCodeOK
}

type resolvedConfig struct {
	hubID             string
	baseURI           string
	workDir           string
	converterCommand  func(harness, parserVersion string) ([]string, error)
	limits            trajectory.NormalizeLimits
	goMemLimit        string
	maxStdoutBytes    int64
	maxRunMemoryBytes int64
	maxATIFBytes      int64
	timeout           time.Duration
	maxRowsPerChunk   int
	converterVersion  string
	onStdoutLineHook  func([]byte) error
}

// Run executes one standalone storage-to-storage trajectory conversion batch
// (contract-v3 §C, §E).
func Run(ctx context.Context, opts Options) (*Summary, error) {
	if opts.ParserVersion != "" {
		if err := telemetrycontract.ValidateParserVersion(opts.ParserVersion); err != nil {
			return nil, fmt.Errorf("--parser-version: %w", err)
		}
		if opts.Harness != "" {
			if _, ok := resolveParserVersion(opts.Harness, opts.ParserVersion, opts.SupportedParserVersions); !ok {
				return nil, fmt.Errorf("parser_version %q is not implemented for harness %q", opts.ParserVersion, opts.Harness)
			}
		} else if !isAnyHarnessImplementing(opts.ParserVersion, opts.SupportedParserVersions) {
			return nil, fmt.Errorf("parser_version %q is not implemented by any harness in this binary", opts.ParserVersion)
		}
	}
	if opts.Since != nil && opts.Until != nil && opts.Since.After(*opts.Until) {
		return nil, fmt.Errorf("--since (%s) must not be after --until (%s)",
			opts.Since.Format(time.RFC3339), opts.Until.Format(time.RFC3339))
	}

	settle := opts.Settle
	if !opts.SettleSet && settle == 0 {
		settle = DefaultSettleDuration
	}
	if settle < 0 {
		return nil, fmt.Errorf("--settle must be non-negative (got %s)", settle)
	}
	if opts.MaxRuns < 0 {
		return nil, fmt.Errorf("--max-runs must be non-negative (got %d)", opts.MaxRuns)
	}
	if opts.Timeout < 0 {
		return nil, fmt.Errorf("--timeout must be non-negative (got %s)", opts.Timeout)
	}
	if opts.Limits.CPUSeconds < 0 {
		return nil, fmt.Errorf("--cpu-seconds must be non-negative (got %d)", opts.Limits.CPUSeconds)
	}
	if opts.MaxStdoutBytes < 0 {
		return nil, fmt.Errorf("--max-stdout-bytes must be non-negative (got %d)", opts.MaxStdoutBytes)
	}
	if opts.MaxRunMemoryBytes < 0 {
		return nil, fmt.Errorf("--max-run-memory-bytes must be non-negative (got %d)", opts.MaxRunMemoryBytes)
	}
	if opts.MaxATIFAccumulationBytes < 0 {
		return nil, fmt.Errorf("max ATIF accumulation bytes must be non-negative (got %d)", opts.MaxATIFAccumulationBytes)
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

	nowFn := opts.Now
	if nowFn == nil {
		nowFn = func() time.Time { return time.Now().UTC() }
	}
	now := nowFn().UTC()

	// Build SandboxExecutor lazily on the first actual conversion (once per
	// job process), so --dry-run and all-skipped batches work without spawning
	// or requiring non-root process-wide PR_SET_DUMPABLE setup.
	executor := opts.Executor
	ensureExecutor := func() (trajectory.NormalizeExecutor, error) {
		if executor != nil {
			return executor, nil
		}
		workHome := opts.WorkDir
		if workHome == "" {
			workHome = os.TempDir()
		}
		ex, err := trajectory.NewSandboxExecutor(trajectory.SandboxExecutorConfig{
			HomeDir:             workHome,
			AllowCurrentNonRoot: true,
		})
		if err != nil {
			return nil, fmt.Errorf("init sandbox executor (job must run as a non-root user): %w", err)
		}
		executor = ex
		return executor, nil
	}

	cmdFn := opts.ConverterCommand
	if cmdFn == nil {
		cmdFn = defaultConverterCommand
	}

	convVer := opts.ConverterVersion
	if convVer == "" {
		convVer = version.Short()
	}

	limits := opts.Limits
	if limits.CPUSeconds == 0 {
		limits.CPUSeconds = DefaultConverterCPUSeconds
	}
	if limits.MaxAddressSpaceMiB <= 0 {
		limits.MaxAddressSpaceMiB = DefaultConverterMaxAddressSpaceMiB
	}
	timeout := opts.Timeout
	if timeout == 0 {
		timeout = DefaultConverterTimeout
	}
	goMemLimit := opts.GoMemLimit
	if goMemLimit == "" {
		goMemLimit = DefaultConverterGoMemLimit
	}
	maxStdout := opts.MaxStdoutBytes
	if maxStdout == 0 {
		maxStdout = DefaultConverterMaxStdoutBytes
	}
	maxRunMem := opts.MaxRunMemoryBytes
	if maxRunMem == 0 {
		maxRunMem = DefaultMaxRunMemoryBytes
	}
	maxATIF := opts.MaxATIFAccumulationBytes
	if maxATIF == 0 {
		maxATIF = maxATIFAccumulationBytes
	}

	cfg := resolvedConfig{
		hubID:             hubID,
		baseURI:           baseURI,
		workDir:           opts.WorkDir,
		converterCommand:  cmdFn,
		limits:            limits,
		goMemLimit:        goMemLimit,
		maxStdoutBytes:    maxStdout,
		maxRunMemoryBytes: maxRunMem,
		maxATIFBytes:      maxATIF,
		timeout:           timeout,
		maxRowsPerChunk:   opts.MaxRowsPerChunk,
		converterVersion:  convVer,
		onStdoutLineHook:  opts.onStdoutLineHook,
	}

	if err := ctx.Err(); err != nil {
		return nil, err
	}

	// Discover runs from listing alone — zero manifest downloads yet.
	candidates, err := DiscoverRunCandidates(ctx, store, hubID, opts.ProjectID)
	if err != nil {
		return nil, err
	}

	summary := &Summary{
		HubID:          hubID,
		DryRun:         opts.DryRun,
		DiscoveredRuns: len(candidates),
		Runs:           make([]RunOutcome, 0, len(candidates)),
	}

	processed := 0
	for _, cand := range candidates {
		if err := ctx.Err(); err != nil {
			return summary, err
		}
		// 1. Listing-only scope filters (zero manifest downloads).
		if opts.ProjectID != "" && cand.Key.ProjectID != opts.ProjectID {
			continue
		}
		if opts.RunID != "" && cand.Key.RunID != opts.RunID {
			continue
		}
		if opts.Harness != "" && cand.Harness != opts.Harness {
			continue
		}

		// 2. Resolve parser version from registry + optional --parser-version.
		// When --parser-version is set without --harness, skip harnesses that
		// do not implement it rather than aborting the batch (contract-v3 §E).
		pv, supported := resolveParserVersion(cand.Harness, opts.ParserVersion, opts.SupportedParserVersions)
		if cand.ListingErr != nil {
			if pv != "" && supported && !opts.Reconvert {
				failedPath := l1.FailedMarkerObjectPath(
					hubID, cand.Key.ProjectID, cand.Key.AgentID, cand.Key.RunID, pv, cand.InventorySeq,
				)
				failedExists, err := store.Exists(ctx, failedPath)
				if err != nil && IsStorageAuthError(err) {
					return summary, err
				}
				if err == nil && failedExists {
					summary.SkippedRuns++
					summary.Runs = append(summary.Runs, RunOutcome{
						ProjectID:     cand.Key.ProjectID,
						AgentID:       cand.Key.AgentID,
						RunID:         cand.Key.RunID,
						Harness:       cand.Harness,
						ParserVersion: pv,
						InventorySeq:  cand.InventorySeq,
						Status:        RunStatusSkippedPreviouslyFail,
						MarkerPath:    failedPath,
					})
					continue
				}
			}
			out := RunOutcome{
				ProjectID:     cand.Key.ProjectID,
				AgentID:       cand.Key.AgentID,
				RunID:         cand.Key.RunID,
				Harness:       cand.Harness,
				ParserVersion: pv,
				InventorySeq:  cand.InventorySeq,
				Status:        RunStatusParseFailed,
				Error:         cand.ListingErr.Error(),
			}
			if !opts.DryRun && pv != "" && supported {
				if mErr := writeFailedMarker(ctx, store, cfg, cand.Key, pv, cand.InventorySeq, FailureClassListingError, &out); mErr != nil {
					return summary, mErr
				}
			}
			summary.ParseFailedRuns++
			summary.Runs = append(summary.Runs, out)
			continue
		}
		if pv == "" || !supported {
			status := RunStatusSkippedNoConverter
			if opts.ParserVersion != "" {
				status = RunStatusSkippedFiltered
			}
			summary.SkippedRuns++
			summary.Runs = append(summary.Runs, RunOutcome{
				ProjectID:    cand.Key.ProjectID,
				AgentID:      cand.Key.AgentID,
				RunID:        cand.Key.RunID,
				Harness:      cand.Harness,
				InventorySeq: cand.InventorySeq,
				Status:       status,
			})
			continue
		}

		// 3. Listing-only completion-marker and failed-marker checks (zero
		// manifest downloads for already-converted or previously-failed runs).
		markerPath := l1.CompletionMarkerObjectPath(
			hubID, cand.Key.ProjectID, cand.Key.AgentID, cand.Key.RunID, pv, cand.InventorySeq,
		)
		failedMarkerPath := l1.FailedMarkerObjectPath(
			hubID, cand.Key.ProjectID, cand.Key.AgentID, cand.Key.RunID, pv, cand.InventorySeq,
		)
		if !opts.Reconvert {
			exists, err := store.Exists(ctx, markerPath)
			if err != nil {
				if IsStorageAuthError(err) {
					return summary, err
				}
				summary.ParseFailedRuns++
				summary.Runs = append(summary.Runs, RunOutcome{
					ProjectID:     cand.Key.ProjectID,
					AgentID:       cand.Key.AgentID,
					RunID:         cand.Key.RunID,
					Harness:       cand.Harness,
					ParserVersion: pv,
					InventorySeq:  cand.InventorySeq,
					Status:        RunStatusParseFailed,
					Error:         fmt.Sprintf("check completion marker: %v", err),
				})
				continue
			}
			if exists {
				summary.SkippedRuns++
				summary.Runs = append(summary.Runs, RunOutcome{
					ProjectID:     cand.Key.ProjectID,
					AgentID:       cand.Key.AgentID,
					RunID:         cand.Key.RunID,
					Harness:       cand.Harness,
					ParserVersion: pv,
					InventorySeq:  cand.InventorySeq,
					Status:        RunStatusSkippedAlreadyDone,
					MarkerPath:    markerPath,
				})
				continue
			}

			failedExists, err := store.Exists(ctx, failedMarkerPath)
			if err != nil {
				if IsStorageAuthError(err) {
					return summary, err
				}
				summary.ParseFailedRuns++
				summary.Runs = append(summary.Runs, RunOutcome{
					ProjectID:     cand.Key.ProjectID,
					AgentID:       cand.Key.AgentID,
					RunID:         cand.Key.RunID,
					Harness:       cand.Harness,
					ParserVersion: pv,
					InventorySeq:  cand.InventorySeq,
					Status:        RunStatusParseFailed,
					Error:         fmt.Sprintf("check failed marker: %v", err),
				})
				continue
			}
			if failedExists {
				summary.SkippedRuns++
				summary.Runs = append(summary.Runs, RunOutcome{
					ProjectID:     cand.Key.ProjectID,
					AgentID:       cand.Key.AgentID,
					RunID:         cand.Key.RunID,
					Harness:       cand.Harness,
					ParserVersion: pv,
					InventorySeq:  cand.InventorySeq,
					Status:        RunStatusSkippedPreviouslyFail,
					MarkerPath:    failedMarkerPath,
				})
				continue
			}
		}

		// 3b. Listing-only pre-filters (contract-v3 §E: read manifests only for
		// runs that will actually be converted). When the storage listing
		// reports plausible manifest creation timestamps (not in the future
		// relative to now, e.g. from synthetic clocks), pre-filter unsettled and
		// --since/--until runs before downloading any manifests.
		if opts.MaxRuns > 0 && processed >= opts.MaxRuns {
			summary.SkippedRuns++
			summary.Runs = append(summary.Runs, RunOutcome{
				ProjectID:     cand.Key.ProjectID,
				AgentID:       cand.Key.AgentID,
				RunID:         cand.Key.RunID,
				Harness:       cand.Harness,
				ParserVersion: pv,
				InventorySeq:  cand.InventorySeq,
				Status:        RunStatusSkippedMaxRunsReached,
			})
			continue
		}
		if listedAt := cand.NewestManifestListedAt; !listedAt.IsZero() && !listedAt.After(now.Add(manifestListClockSkew)) {
			if opts.Since != nil && listedAt.Add(manifestListClockSkew).Before(*opts.Since) {
				continue
			}
			if opts.Until != nil && listedAt.Add(-manifestListClockSkew).After(*opts.Until) {
				continue
			}
			if settle > 0 && !listedAt.After(now) && now.Sub(listedAt) < settle {
				summary.SkippedRuns++
				summary.Runs = append(summary.Runs, RunOutcome{
					ProjectID:     cand.Key.ProjectID,
					AgentID:       cand.Key.AgentID,
					RunID:         cand.Key.RunID,
					Harness:       cand.Harness,
					ParserVersion: pv,
					InventorySeq:  cand.InventorySeq,
					Status:        RunStatusSkippedUnsettled,
				})
				continue
			}
		}

		// 4. Download & cross-check manifests only for candidate runs that need
		// settle/time confirmation and conversion.
		snap, err := LoadRunSnapshot(ctx, store, hubID, cand)
		if err != nil {
			return summary, err
		}
		if snap.DiscoveryErr != nil {
			out := RunOutcome{
				ProjectID:     snap.Key.ProjectID,
				AgentID:       snap.Key.AgentID,
				RunID:         snap.Key.RunID,
				Harness:       snap.Harness,
				ParserVersion: pv,
				InventorySeq:  snap.InventorySeq,
				DT:            snap.DT,
				Status:        RunStatusParseFailed,
				Error:         snap.DiscoveryErr.Error(),
			}
			if !opts.DryRun && snap.DiscoveryFailureClass != "" {
				if mErr := writeFailedMarker(ctx, store, cfg, snap.Key, pv, snap.InventorySeq, snap.DiscoveryFailureClass, &out); mErr != nil {
					return summary, mErr
				}
			}
			summary.ParseFailedRuns++
			summary.Runs = append(summary.Runs, out)
			continue
		}

		if opts.Since != nil && snap.NewestCommittedAt.Before(*opts.Since) {
			continue
		}
		if opts.Until != nil && snap.NewestCommittedAt.After(*opts.Until) {
			continue
		}

		// Settle window check.
		if settle > 0 && now.Sub(snap.NewestCommittedAt) < settle {
			summary.SkippedRuns++
			summary.Runs = append(summary.Runs, RunOutcome{
				ProjectID:     snap.Key.ProjectID,
				AgentID:       snap.Key.AgentID,
				RunID:         snap.Key.RunID,
				Harness:       snap.Harness,
				ParserVersion: pv,
				InventorySeq:  snap.InventorySeq,
				DT:            snap.DT,
				Status:        RunStatusSkippedUnsettled,
			})
			continue
		}

		if opts.MaxRuns > 0 && processed >= opts.MaxRuns {
			summary.SkippedRuns++
			summary.Runs = append(summary.Runs, RunOutcome{
				ProjectID:     snap.Key.ProjectID,
				AgentID:       snap.Key.AgentID,
				RunID:         snap.Key.RunID,
				Harness:       snap.Harness,
				ParserVersion: pv,
				InventorySeq:  snap.InventorySeq,
				DT:            snap.DT,
				Status:        RunStatusSkippedMaxRunsReached,
			})
			continue
		}
		processed++

		if opts.DryRun {
			summary.Runs = append(summary.Runs, RunOutcome{
				ProjectID:     snap.Key.ProjectID,
				AgentID:       snap.Key.AgentID,
				RunID:         snap.Key.RunID,
				Harness:       snap.Harness,
				ParserVersion: pv,
				InventorySeq:  snap.InventorySeq,
				DT:            snap.DT,
				Status:        RunStatusDryRun,
				MarkerPath:    markerPath,
			})
			continue
		}

		ex, err := ensureExecutor()
		if err != nil {
			return summary, err
		}

		outcome, failClass, fatalErr := convertRunIsolated(ctx, store, cfg, ex, snap, pv)
		if fatalErr != nil {
			return summary, fatalErr
		}
		if err := ctx.Err(); err != nil {
			return summary, err
		}
		if outcome.Status == RunStatusParseFailed && failClass != "" {
			if mErr := writeFailedMarker(ctx, store, cfg, snap.Key, pv, snap.InventorySeq, failClass, &outcome); mErr != nil {
				return summary, mErr
			}
		}
		switch outcome.Status {
		case RunStatusConverted:
			summary.ConvertedRuns++
		case RunStatusParseFailed:
			summary.ParseFailedRuns++
		default:
			summary.SkippedRuns++
		}
		summary.Runs = append(summary.Runs, outcome)
	}

	return summary, nil
}

func resolveParserVersion(harness, override string, supported map[string][]string) (string, bool) {
	spec, ok := telemetrycontract.HarnessTrajectorySpecFor(harness)
	defaultPV := ""
	if ok {
		defaultPV = spec.ConverterParserVersion
	}

	pv := defaultPV
	if override != "" {
		pv = override
	}
	if pv == "" {
		return "", false
	}

	if supported != nil {
		for _, s := range supported[harness] {
			if s == pv {
				return pv, true
			}
		}
		return pv, false
	}
	return pv, defaultPV != "" && pv == defaultPV
}

func isAnyHarnessImplementing(pv string, supported map[string][]string) bool {
	if supported != nil {
		for _, versions := range supported {
			for _, v := range versions {
				if v == pv {
					return true
				}
			}
		}
		return false
	}
	// Check built-in registry harnesses. Currently "claude" is registered;
	// derive harness prefix from pv ("<harness>-<N>") as a lookup hint.
	if spec, ok := telemetrycontract.HarnessTrajectorySpecFor("claude"); ok && spec.ConverterParserVersion == pv {
		return true
	}
	if idx := lastDashIndex(pv); idx > 0 {
		if spec, ok := telemetrycontract.HarnessTrajectorySpecFor(pv[:idx]); ok && spec.ConverterParserVersion == pv {
			return true
		}
	}
	return false
}

func lastDashIndex(s string) int {
	for i := len(s) - 1; i >= 0; i-- {
		if s[i] == '-' {
			return i
		}
	}
	return -1
}

func defaultConverterCommand(harness, parserVersion string) ([]string, error) {
	self, err := os.Executable()
	if err != nil {
		return nil, fmt.Errorf("resolve executable: %w", err)
	}
	return []string{
		self,
		"internal",
		"trajectory-convert",
		"--harness", harness,
		"--parser-version", parserVersion,
	}, nil
}
