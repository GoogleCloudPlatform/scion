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

package commands

import (
	"encoding/json"
	"fmt"
	"io"
	"os"
	"runtime/debug"
	"sort"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/sciontool/trajectory"
	"github.com/GoogleCloudPlatform/scion/pkg/trajectory/convjob"
	"github.com/spf13/cobra"
)

// defaultJobProcessMemoryLimitBytes sets a soft Go heap ceiling (768 MiB) on
// the parent converter job process when GOMEMLIMIT is not explicitly configured
// in the environment, keeping RSS within container budgets (AC12).
const defaultJobProcessMemoryLimitBytes int64 = 768 << 20

type trajectoryConvertFlags struct {
	storageURL                  string
	projectID                   string
	runID                       string
	singleRun                   string
	harness                     string
	since                       string
	until                       string
	settle                      time.Duration
	atifVersion                 string
	parserVersion               string
	reconvert                   bool
	maxRuns                     int
	workDir                     string
	dryRun                      bool
	format                      string
	timeout                     time.Duration
	cpuSeconds                  int
	maxAddressSpaceMiB          int
	singleRunMaxAddressSpaceMiB int
	maxStdoutBytes              int64
	maxRunMemoryBytes           int64
	maxSessionsPerRun           int
	maxSnapshotGenerations      int
	goMemLimit                  string
}

var trajectoryCmd = &cobra.Command{
	Use:   "trajectory",
	Short: "Standalone trajectory storage tools",
}

func newTrajectoryConvertCmd() *cobra.Command {
	flags := &trajectoryConvertFlags{
		settle:                      convjob.DefaultSettleDuration,
		format:                      "text",
		timeout:                     convjob.DefaultConverterTimeout,
		cpuSeconds:                  convjob.DefaultConverterCPUSeconds,
		maxAddressSpaceMiB:          convjob.DefaultConverterMaxAddressSpaceMiB,
		singleRunMaxAddressSpaceMiB: convjob.DefaultSingleRunMaxAddressSpaceMiB,
		maxStdoutBytes:              convjob.DefaultConverterMaxStdoutBytes,
		maxRunMemoryBytes:           convjob.DefaultMaxRunMemoryBytes,
		maxSessionsPerRun:           convjob.DefaultMaxSessionsPerRun,
		maxSnapshotGenerations:      convjob.DefaultMaxSnapshotGenerations,
		goMemLimit:                  convjob.DefaultConverterGoMemLimit,
	}

	cmd := &cobra.Command{
		Use:   "convert",
		Short: "Convert settled raw L0 trajectories in storage into L1 usage, inventory, and ATIF objects",
		Long: `Standalone, Hub-independent storage-to-storage trajectory converter job.

Reads Hub-authored raw segment manifests and segments directly from GCS, S3
(when built with -tags sciontool_s3), or local storage, runs the sandboxed
harness converter subprocess, and writes
deterministic L1 usage_records, run_inventory, ATIF trajectories, and
per-release completion markers back to storage using create-if-absent writes.

Non-root requirement: when executing conversions (without --dry-run), this
command must run as a non-root user (for example, pass --user in docker run);
the sandbox executor fails closed when invoked as UID 0 without a privilege-drop
target.

Cloud Run gen2 memory note: on Cloud Run gen2, /tmp (and in-memory empty_dir
volumes) count against the container's memory limit. Size the container memory
to hold parent, single-run worker, and converter RSS (soft-capped by
--gomemlimit) plus one run's spooled files under --work-dir.

Summary output: routine skips (skipped_already_converted,
skipped_previously_failed, skipped_no_converter, skipped_filtered) are
reported as per-status counts in skip_counts rather than per-run entries in
runs so parent memory stays bounded across large hub histories. Transient
per-project listing errors are recorded in project_errors and cause exit 1
after remaining projects finish.

Exit codes:
  0  Every selected run converted or skipped cleanly.
  2  One or more runs ended in parse_failed (others completed).
  1  Fatal error (invalid flags, unsupported parser version, storage auth
     failure, or transient project listing error).`,
		RunE: func(cmd *cobra.Command, args []string) error {
			return runTrajectoryConvert(cmd, flags)
		},
	}

	f := cmd.Flags()
	f.StringVar(&flags.storageURL, "storage", "", "Storage root URL (gs://<bucket>/<hub_id>/, s3://<bucket>/<hub_id>/, or file:///path/<hub_id>/)")
	f.StringVar(&flags.projectID, "project", "", "Filter to a single project ID")
	f.StringVar(&flags.runID, "run", "", "Filter to a single run ID")
	f.StringVar(&flags.singleRun, "single-run", "", "Internal process-per-run worker mode for <project>/<agent>/<run>")
	f.StringVar(&flags.harness, "harness", "", "Filter to a single harness name")
	f.StringVar(&flags.since, "since", "", "Include runs with newest manifest committed_at >= RFC3339 timestamp")
	f.StringVar(&flags.until, "until", "", "Include runs with newest manifest committed_at <= RFC3339 timestamp")
	f.DurationVar(&flags.settle, "settle", convjob.DefaultSettleDuration, "Minimum age of newest manifest committed_at before a run is eligible")
	f.StringVar(&flags.atifVersion, "atif-version", "", "Target ATIF schema version: v1.8 / ATIF-v1.8 (default) or v2.0 / ATIF-v2.0 (falls back to SCION_ATIF_VERSION)")
	f.StringVar(&flags.parserVersion, "parser-version", "", "Override the registry parser_version (must be implemented by this binary)")
	f.BoolVar(&flags.reconvert, "reconvert", false, "Ignore existing completion markers (writes remain create-if-absent with hash verification)")
	f.IntVar(&flags.maxRuns, "max-runs", 0, "Maximum number of eligible runs to process in this invocation (0 = unlimited)")
	f.StringVar(&flags.workDir, "work-dir", "", "Scratch directory for per-run spooling (default $TMPDIR; MUST be on a dedicated filesystem such as a Cloud Run in-memory empty_dir volume, tmpfs, or a dedicated volume — sharing a filesystem with / or other writers can cause ambient disk writes to trigger live quota cancellation or attempt-counted ENOSPC on honest runs; snapshot runs peak at ~K*total_snapshot_bytes + 4x largest snapshot, ~7x for a single snapshot path; tmpfs/ext4/xfs enables spool_mode=o_tmpfile while overlayfs falls back to create_unlink)")
	f.BoolVar(&flags.dryRun, "dry-run", false, "Discover and evaluate eligible runs without writing any objects")
	f.StringVar(&flags.format, "format", "text", "Output summary format: text or json")
	f.DurationVar(&flags.timeout, "timeout", convjob.DefaultConverterTimeout, "Per-run converter subprocess wall-clock timeout")
	f.IntVar(&flags.cpuSeconds, "cpu-seconds", convjob.DefaultConverterCPUSeconds, "Per-run converter subprocess RLIMIT_CPU ceiling in seconds")
	f.IntVar(&flags.maxAddressSpaceMiB, "max-address-space-mib", convjob.DefaultConverterMaxAddressSpaceMiB, "Per-run converter subprocess RLIMIT_AS ceiling in MiB")
	f.IntVar(&flags.singleRunMaxAddressSpaceMiB, "single-run-max-address-space-mib", convjob.DefaultSingleRunMaxAddressSpaceMiB, "Per-run worker child RLIMIT_AS ceiling in MiB")
	f.Int64Var(&flags.maxStdoutBytes, "max-stdout-bytes", convjob.DefaultConverterMaxStdoutBytes, "Per-run streaming converter stdout byte cap")
	f.Int64Var(&flags.maxRunMemoryBytes, "max-run-memory-bytes", convjob.DefaultMaxRunMemoryBytes, "Per-run parent state memory budget in bytes")
	f.IntVar(&flags.maxSessionsPerRun, "max-sessions-per-run", convjob.DefaultMaxSessionsPerRun, "Maximum full ATIF sessions per run before degrading extras to index-only")
	f.IntVar(&flags.maxSnapshotGenerations, "max-snapshot-generations", convjob.DefaultMaxSnapshotGenerations, "Maximum complete snapshot/export generations passed per path (newest first)")
	f.StringVar(&flags.goMemLimit, "gomemlimit", convjob.DefaultConverterGoMemLimit, "GOMEMLIMIT value passed to Go converter subprocesses via ExtraEnv")

	return cmd
}

func runTrajectoryConvert(cmd *cobra.Command, flags *trajectoryConvertFlags) error {
	if os.Getenv("GOMEMLIMIT") == "" {
		debug.SetMemoryLimit(defaultJobProcessMemoryLimitBytes)
	}
	if flags.format != "text" && flags.format != "json" {
		return fmt.Errorf("invalid --format %q (must be text or json)", flags.format)
	}
	if flags.storageURL == "" {
		return fmt.Errorf("--storage is required")
	}

	rawATIFVersion := flags.atifVersion
	if !cmd.Flags().Changed("atif-version") && rawATIFVersion == "" {
		rawATIFVersion = os.Getenv("SCION_ATIF_VERSION")
	}
	if _, err := convjob.NormalizeATIFVersionFlag(rawATIFVersion); err != nil {
		return err
	}

	opts := convjob.Options{
		StorageURL:             flags.storageURL,
		ProjectID:              flags.projectID,
		RunID:                  flags.runID,
		Harness:                flags.harness,
		Settle:                 flags.settle,
		SettleSet:              cmd.Flags().Changed("settle"),
		ATIFVersion:            rawATIFVersion,
		ParserVersion:          flags.parserVersion,
		Reconvert:              flags.reconvert,
		MaxRuns:                flags.maxRuns,
		WorkDir:                flags.workDir,
		DryRun:                 flags.dryRun,
		Timeout:                flags.timeout,
		MaxStdoutBytes:         flags.maxStdoutBytes,
		MaxRunMemoryBytes:      flags.maxRunMemoryBytes,
		MaxSessionsPerRun:      flags.maxSessionsPerRun,
		MaxSnapshotGenerations: flags.maxSnapshotGenerations,
		GoMemLimit:             flags.goMemLimit,
		Limits: trajectory.NormalizeLimits{
			CPUSeconds:         flags.cpuSeconds,
			MaxAddressSpaceMiB: flags.maxAddressSpaceMiB,
		},
		SingleRunLimits: trajectory.NormalizeLimits{
			MaxAddressSpaceMiB: flags.singleRunMaxAddressSpaceMiB,
			MaxFileSizeMiB:     convjob.DefaultSingleRunMaxFileSizeMiB,
		},
	}

	if flags.since != "" {
		t, err := time.Parse(time.RFC3339Nano, flags.since)
		if err != nil {
			return fmt.Errorf("invalid --since timestamp %q: %w", flags.since, err)
		}
		utc := t.UTC()
		opts.Since = &utc
	}
	if flags.until != "" {
		t, err := time.Parse(time.RFC3339Nano, flags.until)
		if err != nil {
			return fmt.Errorf("invalid --until timestamp %q: %w", flags.until, err)
		}
		utc := t.UTC()
		opts.Until = &utc
	}

	if flags.singleRun != "" {
		res, err := convjob.RunSingle(cmd.Context(), opts, flags.singleRun, cmd.InOrStdin())
		if err != nil {
			return err
		}
		line, err := json.Marshal(res)
		if err != nil {
			return fmt.Errorf("marshal single-run result: %w", err)
		}
		if _, err := fmt.Fprintln(cmd.OutOrStdout(), string(line)); err != nil {
			return err
		}
		return nil
	}

	summary, err := convjob.Run(cmd.Context(), opts)
	if summary != nil {
		if wErr := writeTrajectoryConvertSummary(cmd.OutOrStdout(), summary, flags.format); wErr != nil && err == nil {
			return wErr
		}
	}
	if err != nil {
		return err
	}

	if code := summary.ExitCode(); code != convjob.ExitCodeOK {
		return &ExitError{Code: code}
	}
	return nil
}

func writeTrajectoryConvertSummary(w io.Writer, summary *convjob.Summary, format string) error {
	if format == "json" {
		enc := json.NewEncoder(w)
		enc.SetIndent("", "  ")
		return enc.Encode(summary)
	}
	summaryLine := fmt.Sprintf("hub=%q discovered=%d converted=%d parse_failed=%d skipped=%d dry_run=%v",
		summary.HubID, summary.DiscoveredRuns, summary.ConvertedRuns, summary.ParseFailedRuns, summary.SkippedRuns, summary.DryRun)
	if summary.SkippedCorruptGenerations > 0 {
		summaryLine += fmt.Sprintf(" skipped_corrupt_generations=%d", summary.SkippedCorruptGenerations)
	}
	if summary.NewestSnapshotGenerationsSkipped > 0 {
		summaryLine += fmt.Sprintf(" newest_snapshot_generations_skipped=%d", summary.NewestSnapshotGenerationsSkipped)
	}
	_, err := fmt.Fprintln(w, summaryLine)
	if err != nil {
		return err
	}
	if len(summary.SkipCounts) > 0 {
		keys := make([]string, 0, len(summary.SkipCounts))
		for k := range summary.SkipCounts {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		for _, k := range keys {
			if _, err := fmt.Fprintf(w, "  skip_count status=%q count=%d\n", k, summary.SkipCounts[k]); err != nil {
				return err
			}
		}
	}
	for _, pe := range summary.ProjectErrors {
		if _, err := fmt.Fprintf(w, "  project_error project=%q error=%q\n", pe.ProjectID, pe.Error); err != nil {
			return err
		}
	}
	for _, r := range summary.Runs {
		line := fmt.Sprintf("  %s project=%q agent=%q run=%q harness=%q pv=%q seq=%d",
			r.Status, r.ProjectID, r.AgentID, r.RunID, r.Harness, r.ParserVersion, r.InventorySeq)
		if r.Status == convjob.RunStatusConverted {
			line += fmt.Sprintf(" usage=%d sessions=%d written=%d verified=%d",
				r.UsageRecordCount, r.SessionCount, r.ObjectsWritten, r.ObjectsVerified)
		}
		if r.PeakRSSBytes > 0 {
			line += fmt.Sprintf(" peak_rss_bytes=%d", r.PeakRSSBytes)
		}
		if r.ChildPeakRSSBytes > 0 {
			line += fmt.Sprintf(" child_peak_rss_bytes=%d", r.ChildPeakRSSBytes)
		}
		if r.SkippedCorruptGenerations > 0 {
			line += fmt.Sprintf(" skipped_corrupt_generations=%d", r.SkippedCorruptGenerations)
		}
		if r.NewestSnapshotGenerationSkipped {
			line += " newest_snapshot_generation_skipped=true"
		}
		if r.Error != "" {
			line += fmt.Sprintf(" error=%q", r.Error)
		}
		if _, err := fmt.Fprintln(w, line); err != nil {
			return err
		}
	}
	return nil
}

func init() {
	trajectoryCmd.AddCommand(newTrajectoryConvertCmd())
	rootCmd.AddCommand(trajectoryCmd)
}
