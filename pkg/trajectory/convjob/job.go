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
	"errors"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/sciontool/trajectory"
	"github.com/GoogleCloudPlatform/scion/pkg/storage"
	"github.com/GoogleCloudPlatform/scion/pkg/telemetrycontract"
	"github.com/GoogleCloudPlatform/scion/pkg/trajectory/convert"
	"github.com/GoogleCloudPlatform/scion/pkg/trajectory/l1"
)

// DefaultSettleDuration is the default --settle window (contract-v3 §C).
const DefaultSettleDuration = 2 * time.Hour

// DefaultATIFVersion is the default ATIF schema version emitted by convjob
// (remains ATIF-v1.8 until staged default flip).
const DefaultATIFVersion = telemetrycontract.ATIFSchemaVersionV18

// NormalizeATIFVersionFlag validates and canonicalizes the --atif-version /
// SCION_ATIF_VERSION value. An empty value returns DefaultATIFVersion ("ATIF-v1.8").
// Accepted values: "v1.8", "ATIF-v1.8", "v2.0", "ATIF-v2.0".
func NormalizeATIFVersionFlag(raw string) (string, error) {
	switch strings.TrimSpace(raw) {
	case "", "v1.8", telemetrycontract.ATIFSchemaVersionV18:
		return telemetrycontract.ATIFSchemaVersionV18, nil
	case "v2.0", telemetrycontract.ATIFSchemaVersionV20:
		return telemetrycontract.ATIFSchemaVersionV20, nil
	default:
		return "", fmt.Errorf("invalid --atif-version %q (must be v1.8, ATIF-v1.8, v2.0, or ATIF-v2.0)", raw)
	}
}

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

	// DefaultSnapshotFSizeFactor multiplies the largest snapshot artifact's
	// uncompressed size to size the converter subprocess's RLIMIT_FSIZE (rounded
	// up to MiB, minimum 1 MiB) when a run contains snapshot artifacts. Runs
	// without snapshot artifacts keep RLIMIT_FSIZE=0.
	DefaultSnapshotFSizeFactor = 4

	// DefaultMaxSnapshotGenerations caps how many complete whole-file
	// snapshot/export generations per NativeRelativePath are passed to a
	// converter (newest first) so a converter can fall back if the newest
	// generation fails database integrity checks without spooling every
	// periodic snapshot from a long run.
	DefaultMaxSnapshotGenerations = 3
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
	// StorageURL is gs://<bucket>/<hub_id>/, s3://<bucket>/<hub_id>/, or file:///path/<hub_id>/.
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
	ATIFVersion   string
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
	// When nil, defaults to the converters registered in pkg/trajectory/convert
	// (convert.Lookup / convert.RegisteredHarnesses); harnesses without a
	// registered converter in this binary are skipped as skipped_no_converter.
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
	// MaxSessionsPerRun optionally overrides the per-run ATIF session cap
	// (default DefaultMaxSessionsPerRun = 10,000, contract-v3 §F).
	MaxSessionsPerRun int
	// SnapshotFSizeFactor optionally overrides the multiplier applied to the
	// largest snapshot artifact's uncompressed size when computing RLIMIT_FSIZE
	// for converter subprocesses on runs containing snapshot artifacts (default
	// DefaultSnapshotFSizeFactor = 4). Ignored for runs with no snapshots,
	// which keep RLIMIT_FSIZE=0.
	SnapshotFSizeFactor int
	// MaxSnapshotGenerations optionally overrides how many complete whole-file
	// snapshot/export generations per NativeRelativePath are passed to the
	// converter (newest first; default DefaultMaxSnapshotGenerations = 3).
	MaxSnapshotGenerations int
	// SingleRunLimits configures resource limits for per-run child worker
	// processes (default RLIMIT_AS 6144 MiB, RLIMIT_FSIZE 4096 MiB, contract-v3 §F).
	SingleRunLimits trajectory.NormalizeLimits
	// SingleRunTimeoutMargin is added on top of Timeout for the `--single-run`
	// child process to cover download, reassembly, validation, and upload I/O
	// (default DefaultSingleRunTimeoutMargin = 10m).
	SingleRunTimeoutMargin time.Duration
	// SingleRunExecutor optionally overrides the sandbox executor used by the
	// parent orchestrator to spawn per-run `--single-run` child processes.
	SingleRunExecutor trajectory.NormalizeExecutor
	// SelfExe optionally overrides os.Executable() when spawning `--single-run`
	// child processes (used in tests pointing at a built sciontool binary).
	SelfExe string
	// InProcess forces per-run conversion to run in-process even when
	// StorageURL is provided (for tests using custom in-process hooks/executors).
	InProcess        bool
	Timeout          time.Duration
	MaxRowsPerChunk  int
	ConverterVersion string
	// ListPageSize optionally overrides the per-call page size used when
	// streaming storage discovery (default DefaultDiscoveryPageSize = 999).
	ListPageSize int

	// onStdoutLineHook is an unexported test hook invoked inside ProcessLine
	// to exercise real-executor goroutine panic recovery.
	onStdoutLineHook func([]byte) error
	// onDiscoveryAccumulatorPeak is an unexported test hook invoked with the
	// current retained object-name count during streaming discovery.
	onDiscoveryAccumulatorPeak func(int)
}

// RunOutcome describes the result of evaluating or converting one run.
type RunOutcome struct {
	ProjectID                 string `json:"project_id"`
	AgentID                   string `json:"agent_id"`
	RunID                     string `json:"run_id"`
	Harness                   string `json:"harness"`
	ParserVersion             string `json:"parser_version,omitempty"`
	InventorySeq              int    `json:"inventory_seq"`
	DT                        string `json:"dt,omitempty"`
	Status                    string `json:"status"`
	UsageRecordCount          int    `json:"usage_record_count,omitempty"`
	SessionCount              int    `json:"session_count,omitempty"`
	ObjectsWritten            int    `json:"objects_written,omitempty"`
	ObjectsVerified           int    `json:"objects_verified,omitempty"`
	PeakRSSBytes              int64  `json:"peak_rss_bytes,omitempty"`
	ChildPeakRSSBytes         int64  `json:"child_peak_rss_bytes,omitempty"`
	AttributionConflicts      int    `json:"attribution_conflicts,omitempty"`
	AttributionIncomplete     bool   `json:"attribution_incomplete,omitempty"`
	DroppedLines              int    `json:"dropped_lines,omitempty"`
	FirstDropError            string `json:"first_drop_error,omitempty"`
	StrippedDimensions        int    `json:"stripped_dimensions,omitempty"`
	DuplicateUsageMerged      int    `json:"duplicate_usage_merged,omitempty"`
	SkippedCorruptGenerations int    `json:"skipped_corrupt_generations,omitempty"`
	// NewestSnapshotGenerationSkipped is true when the newest generation of any
	// whole-file snapshot/export artifact was skipped (whether incomplete or
	// corrupt) and conversion fell back to an older generation (or failed).
	NewestSnapshotGenerationSkipped bool   `json:"newest_snapshot_generation_skipped,omitempty"`
	SpoolMode                       string `json:"spool_mode,omitempty"`
	MarkerPath                      string `json:"marker_path,omitempty"`
	Error                           string `json:"error,omitempty"`
}

// ProjectError records a transient storage listing error for a single project
// so remaining projects continue processing while the job exits non-zero (1)
// at the end (contract-v3 §G).
type ProjectError struct {
	ProjectID string `json:"project_id"`
	Error     string `json:"error"`
}

// Summary is the structured output of a converter job invocation.
//
// Per contract-v3 §G, routine skips (skipped_already_converted,
// skipped_previously_failed, skipped_no_converter, skipped_filtered) are
// aggregated in SkipCounts rather than appended to Runs so parent memory does
// not grow with hub history. Runs retains entries for converted, parse_failed,
// skipped_unsettled, skipped_max_runs, and dry_run outcomes.
type Summary struct {
	HubID                            string         `json:"hub_id"`
	DryRun                           bool           `json:"dry_run"`
	DiscoveredRuns                   int            `json:"discovered_runs"`
	ConvertedRuns                    int            `json:"converted_runs"`
	ParseFailedRuns                  int            `json:"parse_failed_runs"`
	SkippedRuns                      int            `json:"skipped_runs"`
	SkippedCorruptGenerations        int            `json:"skipped_corrupt_generations,omitempty"`
	NewestSnapshotGenerationsSkipped int            `json:"newest_snapshot_generations_skipped,omitempty"`
	SkipCounts                       map[string]int `json:"skip_counts,omitempty"`
	ProjectErrors                    []ProjectError `json:"project_errors,omitempty"`
	Runs                             []RunOutcome   `json:"runs"`
}

func (s *Summary) recordRoutineSkip(status string) {
	s.SkippedRuns++
	if s.SkipCounts == nil {
		s.SkipCounts = make(map[string]int)
	}
	s.SkipCounts[status]++
}

// ExitCode returns 1 when any project hit a transient listing error, 2 when at
// least one run ended in parse_failed, or 0 when all selected runs converted
// or skipped cleanly.
func (s *Summary) ExitCode() int {
	if s != nil && len(s.ProjectErrors) > 0 {
		return ExitCodeFatal
	}
	if s != nil && s.ParseFailedRuns > 0 {
		return ExitCodeParseFailed
	}
	return ExitCodeOK
}

type resolvedConfig struct {
	hubID                   string
	baseURI                 string
	workDir                 string
	atifVersion             string
	converterCommand        func(harness, parserVersion string) ([]string, error)
	limits                  trajectory.NormalizeLimits
	goMemLimit              string
	maxStdoutBytes          int64
	maxRunMemoryBytes       int64
	maxATIFBytes            int64
	maxSessionsPerRun       int
	snapshotFSizeFactor     int
	maxSnapshotGenerations  int
	singleRunMaxFileSizeMiB int
	isSingleRunWorker       bool
	timeout                 time.Duration
	maxRowsPerChunk         int
	onStdoutLineHook        func([]byte) error
}

func buildResolvedConfig(opts Options, hubID, baseURI string) resolvedConfig {
	cmdFn := opts.ConverterCommand
	if cmdFn == nil {
		cmdFn = defaultConverterCommand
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
	maxSessions := opts.MaxSessionsPerRun
	if maxSessions == 0 {
		maxSessions = DefaultMaxSessionsPerRun
	}
	snapFactor := opts.SnapshotFSizeFactor
	if snapFactor <= 0 {
		snapFactor = DefaultSnapshotFSizeFactor
	}
	maxSnapGens := opts.MaxSnapshotGenerations
	if maxSnapGens <= 0 {
		maxSnapGens = DefaultMaxSnapshotGenerations
	}
	singleRunMaxFSize := opts.SingleRunLimits.MaxFileSizeMiB
	if singleRunMaxFSize <= 0 {
		singleRunMaxFSize = DefaultSingleRunMaxFileSizeMiB
	}
	atifVer, err := NormalizeATIFVersionFlag(opts.ATIFVersion)
	if err != nil {
		atifVer = DefaultATIFVersion
	}
	return resolvedConfig{
		hubID:                   hubID,
		baseURI:                 baseURI,
		workDir:                 opts.WorkDir,
		atifVersion:             atifVer,
		converterCommand:        cmdFn,
		limits:                  limits,
		goMemLimit:              goMemLimit,
		maxStdoutBytes:          maxStdout,
		maxRunMemoryBytes:       maxRunMem,
		maxATIFBytes:            maxATIF,
		maxSessionsPerRun:       maxSessions,
		snapshotFSizeFactor:     snapFactor,
		maxSnapshotGenerations:  maxSnapGens,
		singleRunMaxFileSizeMiB: singleRunMaxFSize,
		timeout:                 timeout,
		maxRowsPerChunk:         opts.MaxRowsPerChunk,
		onStdoutLineHook:        opts.onStdoutLineHook,
	}
}

// Run executes one standalone storage-to-storage trajectory conversion batch
// (contract-v3 §C, §E).
func Run(ctx context.Context, opts Options) (*Summary, error) {
	atifVersionExplicit := strings.TrimSpace(opts.ATIFVersion) != ""
	atifVersion, err := NormalizeATIFVersionFlag(opts.ATIFVersion)
	if err != nil {
		return nil, err
	}
	opts.ATIFVersion = atifVersion

	if opts.ParserVersion != "" {
		if err := telemetrycontract.ValidateParserVersion(opts.ParserVersion); err != nil {
			return nil, fmt.Errorf("--parser-version: %w", err)
		}
		if opts.Harness != "" {
			if _, ok := resolveParserVersionForATIF(opts.Harness, opts.ParserVersion, atifVersion, atifVersionExplicit, opts.SupportedParserVersions); !ok {
				return nil, fmt.Errorf("parser_version %q is not implemented for harness %q", opts.ParserVersion, opts.Harness)
			}
		} else if !isAnyHarnessImplementingForATIF(opts.ParserVersion, atifVersion, atifVersionExplicit, opts.SupportedParserVersions) {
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
	if opts.Limits.MaxAddressSpaceMiB < 0 {
		return nil, fmt.Errorf("--max-address-space-mib must be non-negative (got %d)", opts.Limits.MaxAddressSpaceMiB)
	}
	if opts.SingleRunLimits.MaxAddressSpaceMiB < 0 {
		return nil, fmt.Errorf("--single-run-max-address-space-mib must be non-negative (got %d)", opts.SingleRunLimits.MaxAddressSpaceMiB)
	}
	effectiveConvAS := opts.Limits.MaxAddressSpaceMiB
	if effectiveConvAS == 0 {
		effectiveConvAS = DefaultConverterMaxAddressSpaceMiB
	}
	effectiveSingleRunAS := opts.SingleRunLimits.MaxAddressSpaceMiB
	if effectiveSingleRunAS == 0 {
		effectiveSingleRunAS = DefaultSingleRunMaxAddressSpaceMiB
	}
	if effectiveConvAS > effectiveSingleRunAS {
		return nil, fmt.Errorf("--max-address-space-mib (%d) must not exceed --single-run-max-address-space-mib (%d)",
			effectiveConvAS, effectiveSingleRunAS)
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
	if opts.MaxSessionsPerRun < 0 {
		return nil, fmt.Errorf("--max-sessions-per-run must be non-negative (got %d)", opts.MaxSessionsPerRun)
	}
	if opts.SnapshotFSizeFactor < 0 {
		return nil, fmt.Errorf("snapshot FSize factor must be non-negative (got %d)", opts.SnapshotFSizeFactor)
	}
	if opts.MaxSnapshotGenerations < 0 {
		return nil, fmt.Errorf("--max-snapshot-generations must be non-negative (got %d)", opts.MaxSnapshotGenerations)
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
	ensureExecutor := makeLazySandboxExecutor(opts.Executor, opts.WorkDir, opts.SelfExe)
	ensureChildExecutor := makeLazySandboxExecutor(opts.SingleRunExecutor, opts.WorkDir, opts.SelfExe)

	cfg := buildResolvedConfig(opts, hubID, baseURI)

	// Process-per-run isolation (contract-v3 §F): use a sandboxed child
	// `sciontool trajectory convert --single-run` process whenever StorageURL
	// is configured (unless InProcess is forced or a custom in-process Storage/
	// Executor/onStdoutLineHook mock is supplied by unit tests).
	useSubprocess := !opts.InProcess && (opts.SingleRunExecutor != nil || (opts.Storage == nil && opts.StorageURL != "" && opts.Executor == nil && opts.onStdoutLineHook == nil))

	if !opts.DryRun {
		warnIfWorkDirSharedFS(cfg.workDir, opts.StorageURL, log.Printf)
	}

	if useSubprocess && !opts.DryRun {
		// Mark the orchestrator as a Linux child subreaper so any converter
		// descendant orphaned when a single-run worker is SIGKILLed or hits its
		// reap timeout reparents here rather than PID 1, and is killed/reaped
		// before the next run starts.
		if err := enableChildSubreaper(); err != nil {
			return nil, err
		}
	}

	if err := ctx.Err(); err != nil {
		return nil, err
	}

	summary := &Summary{
		HubID:  hubID,
		DryRun: opts.DryRun,
		Runs:   make([]RunOutcome, 0),
	}

	pageSize := opts.ListPageSize
	if pageSize <= 0 {
		pageSize = DefaultDiscoveryPageSize
	}

	processed := 0
	processProject := func(projectID string) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		// One paginated listing of this project's ATIF prefix for markers —
		// zero per-run HEAD/Exists calls, and marker memory is dropped when
		// moving to the next project (contract-v3 §F).
		markerIdx, err := discoverATIFMarkersPaged(ctx, store, hubID, projectID, pageSize)
		if err != nil {
			if IsStorageAuthError(err) || errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) || ctx.Err() != nil {
				return err
			}
			// Transient listing error in one project: record it (never marked)
			// and continue remaining projects; exit 1 at end (contract-v3 §G).
			summary.ProjectErrors = append(summary.ProjectErrors, ProjectError{
				ProjectID: projectID,
				Error:     err.Error(),
			})
			return nil
		}

		streamErr := streamRunCandidatesForPrefix(ctx, store, hubID, l1.RawPrefix(hubID, projectID), pageSize, opts.onDiscoveryAccumulatorPeak, func(cand RunCandidate) error {
			if err := ctx.Err(); err != nil {
				return err
			}
			summary.DiscoveredRuns++

			// 1. Listing-only scope filters (zero manifest downloads).
			if opts.ProjectID != "" && cand.Key.ProjectID != opts.ProjectID {
				return nil
			}
			if opts.RunID != "" && cand.Key.RunID != opts.RunID {
				return nil
			}
			if opts.Harness != "" && cand.Harness != opts.Harness {
				return nil
			}

			// 2. Resolve parser version from registry + optional --parser-version.
			// When --parser-version is set without --harness, skip harnesses that
			// do not implement it rather than aborting the batch (contract-v3 §E).
			pv, supported := resolveParserVersionForATIF(cand.Harness, opts.ParserVersion, atifVersion, atifVersionExplicit, opts.SupportedParserVersions)
			mk := MarkerKey{
				ProjectID:     cand.Key.ProjectID,
				AgentID:       cand.Key.AgentID,
				RunID:         cand.Key.RunID,
				ParserVersion: pv,
				InventorySeq:  cand.InventorySeq,
			}
			_, hasCompletionMarker := markerIdx.Completed[mk]
			_, hasFailedMarker := markerIdx.Failed[mk]
			existingAttempts := markerIdx.Attempts[mk]

			if cand.ListingErr != nil {
				if pv != "" && supported && !opts.Reconvert && hasFailedMarker {
					summary.recordRoutineSkip(RunStatusSkippedPreviouslyFail)
					return nil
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
					if mErr := persistRunFailureMarker(ctx, store, hubID, cand.Key, pv, cand.InventorySeq, existingAttempts, hasCompletionMarker, FailureKindPermanent, FailureClassListingError, &out); mErr != nil {
						return mErr
					}
				}
				summary.ParseFailedRuns++
				summary.Runs = append(summary.Runs, out)
				return nil
			}
			if pv == "" || !supported {
				status := RunStatusSkippedNoConverter
				if opts.ParserVersion != "" {
					status = RunStatusSkippedFiltered
				}
				summary.recordRoutineSkip(status)
				return nil
			}

			// 3. Listing-only completion-marker and failed-marker checks (zero
			// per-run HEAD/Exists calls and zero manifest downloads, contract-v3 §F).
			// Routine skips are aggregated in SkipCounts only (contract-v3 §G).
			if !opts.Reconvert {
				if hasCompletionMarker {
					summary.recordRoutineSkip(RunStatusSkippedAlreadyDone)
					return nil
				}
				if hasFailedMarker {
					summary.recordRoutineSkip(RunStatusSkippedPreviouslyFail)
					return nil
				}
			}

			// 3b. Listing-only pre-filters (contract-v3 §E). Note: --until is NOT
			// pre-filtered on object Created time because bucket copies/migrations
			// set Created > committed_at; --since and --settle are safe because
			// Created >= committed_at. Checked before --max-runs so unsettled runs
			// are reported as skipped_unsettled rather than skipped_max_runs.
			if listedAt := cand.NewestManifestListedAt; !listedAt.IsZero() && !listedAt.After(now.Add(manifestListClockSkew)) {
				if opts.Since != nil && listedAt.Add(manifestListClockSkew).Before(*opts.Since) {
					return nil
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
					return nil
				}
			}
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
				return nil
			}

			// 4. Execute run conversion (in a sandboxed --single-run child process
			// under process-per-run isolation, or in-process for mock-storage tests).
			var singleRes SingleRunResult
			if useSubprocess && !opts.DryRun {
				childExec, err := ensureChildExecutor()
				if err != nil {
					return err
				}
				singleRes, err = executeSingleRunChild(ctx, childExec, opts, cfg, cand, pv, settle, now)
				// Always kill and reap any surviving descendants (e.g., setsid
				// escapees reparented to this orchestrator after a worker
				// SIGKILL or worker reap timeout) before inspecting the result
				// or starting the next run.
				if reapErr := killAndReapAllDescendants(ctx, descendantReapTimeout); reapErr != nil {
					reapOutcome := singleRes.Outcome
					if reapOutcome.RunID == "" {
						reapOutcome = RunOutcome{
							ProjectID:     cand.Key.ProjectID,
							AgentID:       cand.Key.AgentID,
							RunID:         cand.Key.RunID,
							Harness:       cand.Harness,
							ParserVersion: pv,
							InventorySeq:  cand.InventorySeq,
						}
					}
					reapOutcome.Status = RunStatusParseFailed
					reapOutcome.Error = reapErr.Error()
					_ = persistRunFailureMarker(
						ctx, store, hubID, cand.Key, pv, cand.InventorySeq,
						existingAttempts, hasCompletionMarker,
						FailureKindAttempt, FailureClassDescendantAlive, &reapOutcome,
					)
					summary.ParseFailedRuns++
					summary.Runs = append(summary.Runs, reapOutcome)
					return fmt.Errorf("previous run %s left live descendants: %w", FormatRunKey(cand.Key), reapErr)
				}
				if err != nil {
					return err
				}
			} else {
				singleRes = executeSingleRunInProcess(ctx, store, cfg, ensureExecutor, cand, pv, opts.Since, opts.Until, settle, now, opts.DryRun)
			}

			if singleRes.FilteredOut {
				return nil
			}
			if singleRes.FailureKind == FailureKindFatalCancel {
				if ctx.Err() != nil {
					return ctx.Err()
				}
				return context.Canceled
			}
			if singleRes.FailureKind == FailureKindFatalAuth {
				return fmt.Errorf("%w: %s", storage.ErrAccessDenied, singleRes.FatalError)
			}

			outcome := singleRes.Outcome
			if outcome.Status == RunStatusSkippedUnsettled {
				summary.SkippedRuns++
				summary.Runs = append(summary.Runs, outcome)
				return nil
			}

			processed++
			if opts.DryRun {
				outcome.MarkerPath = l1.CompletionMarkerObjectPath(
					hubID, cand.Key.ProjectID, cand.Key.AgentID, cand.Key.RunID, pv, cand.InventorySeq,
				)
				summary.Runs = append(summary.Runs, outcome)
				return nil
			}

			if outcome.Status == RunStatusParseFailed && singleRes.FailureKind != "" && singleRes.FailureKind != FailureKindTransient {
				if mErr := persistRunFailureMarker(
					ctx, store, hubID, cand.Key, pv, cand.InventorySeq,
					existingAttempts, hasCompletionMarker,
					singleRes.FailureKind, singleRes.FailureClass, &outcome,
				); mErr != nil {
					return mErr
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
			summary.SkippedCorruptGenerations += outcome.SkippedCorruptGenerations
			if outcome.NewestSnapshotGenerationSkipped {
				summary.NewestSnapshotGenerationsSkipped++
			}
			summary.Runs = append(summary.Runs, outcome)
			return nil
		})
		if streamErr != nil {
			var listErr *listStorageError
			if errors.As(streamErr, &listErr) &&
				!IsStorageAuthError(listErr.err) &&
				!errors.Is(listErr.err, context.Canceled) &&
				!errors.Is(listErr.err, context.DeadlineExceeded) &&
				ctx.Err() == nil {
				summary.ProjectErrors = append(summary.ProjectErrors, ProjectError{
					ProjectID: projectID,
					Error:     listErr.Error(),
				})
				return nil
			}
			return streamErr
		}
		return nil
	}

	if opts.ProjectID != "" {
		if err := processProject(opts.ProjectID); err != nil {
			return summary, err
		}
	} else {
		if err := WalkRawProjects(ctx, store, hubID, pageSize, processProject); err != nil {
			return summary, err
		}
	}

	return summary, nil
}

func resolveParserVersion(harness, override string, supported map[string][]string) (string, bool) {
	return resolveParserVersionForATIF(harness, override, DefaultATIFVersion, false, supported)
}

func resolveParserVersionForATIF(harness, override, atifVersion string, atifVersionExplicit bool, supported map[string][]string) (string, bool) {
	// When opts.SupportedParserVersions is explicitly supplied (e.g. unit
	// tests overriding implemented versions), resolve against it and the
	// registry/telemetrycontract default for atifVersion.
	if supported != nil {
		defaultPV := ""
		if c, ok := convert.LookupForATIFVersion(harness, atifVersion); ok {
			defaultPV = c.ParserVersion()
		} else if c, ok := convert.Lookup(harness, ""); ok {
			defaultPV = c.ParserVersion()
		} else if spec, ok := telemetrycontract.HarnessTrajectorySpecFor(harness); ok {
			defaultPV = spec.ConverterParserVersion
		}
		pv := defaultPV
		if override != "" {
			pv = override
		}
		if pv == "" {
			return "", false
		}
		for _, s := range supported[harness] {
			if s == pv {
				return pv, true
			}
		}
		return pv, false
	}

	// Production path: when --parser-version is explicitly specified, look up
	// that exact converter (and confirm it matches --atif-version if explicitly
	// requested). Otherwise resolve via SupportedParserVersionsForATIF /
	// LookupForATIFVersion(harness, atifVersion).
	if override != "" {
		c, ok := convert.Lookup(harness, override)
		if !ok {
			return override, false
		}
		if atifVersionExplicit && c.ATIFSchemaVersion() != atifVersion {
			return override, false
		}
		return c.ParserVersion(), true
	}

	c, ok := convert.LookupForATIFVersion(harness, atifVersion)
	if !ok {
		return "", false
	}
	return c.ParserVersion(), true
}

func isAnyHarnessImplementingForATIF(pv, atifVersion string, atifVersionExplicit bool, supported map[string][]string) bool {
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
	for _, h := range convert.RegisteredHarnesses() {
		if c, ok := convert.Lookup(h, pv); ok {
			if !atifVersionExplicit || c.ATIFSchemaVersion() == atifVersion {
				return true
			}
		}
	}
	return false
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

// sameFilesystemDeviceFn is overridable in unit tests.
var sameFilesystemDeviceFn = sameFilesystemDevice

// existingAncestor walks up from path until it finds an existing filesystem
// entry so st_dev can be inspected even when --work-dir has not been created yet.
func existingAncestor(path string) string {
	cur := filepath.Clean(path)
	for {
		if _, err := os.Stat(cur); err == nil {
			return cur
		}
		parent := filepath.Dir(cur)
		if parent == cur {
			return cur
		}
		cur = parent
	}
}

// warnIfWorkDirSharedFS logs a startup warning (never an error) when
// --work-dir shares a filesystem device (st_dev) with "/" or with a file://
// storage root (contract-v3 §G).
func warnIfWorkDirSharedFS(workDir, storageURL string, logf func(format string, args ...any)) {
	if logf == nil {
		return
	}
	dir := strings.TrimSpace(workDir)
	if dir == "" {
		dir = os.TempDir()
	}
	probeDir := existingAncestor(dir)
	if same, err := sameFilesystemDeviceFn(probeDir, "/"); err == nil && same {
		logf("convjob: WARNING: --work-dir %q shares filesystem device with \"/\"; use a dedicated filesystem (a Cloud Run in-memory empty_dir volume, tmpfs, or a dedicated volume) so ambient disk writes cannot trigger live quota cancellation or attempt-counted ENOSPC on honest runs", dir)
	}
	if strings.HasPrefix(strings.TrimSpace(storageURL), "file://") {
		if target, err := ParseStorageURL(storageURL); err == nil && target.LocalDir != "" {
			probeStore := existingAncestor(target.LocalDir)
			if same, err := sameFilesystemDeviceFn(probeDir, probeStore); err == nil && same {
				logf("convjob: WARNING: --work-dir %q shares filesystem device with file:// storage root %q; use a dedicated filesystem for --work-dir so storage writes and converter scratch do not interfere", dir, target.LocalDir)
			}
		}
	}
}
