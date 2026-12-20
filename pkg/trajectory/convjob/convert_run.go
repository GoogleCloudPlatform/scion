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
	"bufio"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"hash"
	"io"
	"io/fs"
	"log"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync/atomic"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/sciontool/trajectory"
	"github.com/GoogleCloudPlatform/scion/pkg/storage"
	"github.com/GoogleCloudPlatform/scion/pkg/telemetrycontract"
	"github.com/GoogleCloudPlatform/scion/pkg/trajectory/convert"
	"github.com/GoogleCloudPlatform/scion/pkg/trajectory/convjob/stream"
	"github.com/GoogleCloudPlatform/scion/pkg/trajectory/l1"
)

const (
	// DefaultMaxUsageRecordsPerChunk is the maximum number of usage_records
	// rows per chunk file (contract-v3 §C: <= 50k rows).
	DefaultMaxUsageRecordsPerChunk = 50_000

	// normalizerInterfaceVersionV1 is the v1.8 stdin/stdout protocol version (v1 §2).
	normalizerInterfaceVersionV1 = 1
	// normalizerInterfaceVersionV2 is the v2.0 stdin/stdout protocol version.
	normalizerInterfaceVersionV2 = 2

	// maxATIFAccumulationBytes caps per-session spooled ATIF steps (64 MiB).
	// Exceeding this cap degrades only that session to an index-only entry
	// (atif_object: null) so Tier A usage_records are never lost.
	maxATIFAccumulationBytes = stream.MaxATIFAccumulationBytes

	// MaxSessionIDBytes caps raw session_id length (contract-v3 §F).
	MaxSessionIDBytes = stream.MaxSessionIDBytes

	// DefaultMaxSessionsPerRun caps full ATIF-emitting sessions per run
	// (contract-v3 §F).
	DefaultMaxSessionsPerRun = stream.DefaultMaxSessionsPerRun

	// maxUnlinkedOutputFDs caps simultaneously open unlinked ATIF output FDs
	// during Step 4/5; runs exceeding this count spill additional ATIF files
	// to atif-out/ and upload them via WriteVerifiedFileIfAbsent (verifying
	// parent-recorded size and SHA-256 on the open fd before upload).
	maxUnlinkedOutputFDs = 64

	// descendantReapTimeout bounds how long we wait after SIGKILLing surviving
	// converter descendants before failing the run attempt-counted.
	descendantReapTimeout = 5 * time.Second
)

type outputHashingWriter struct {
	w io.Writer
	h hash.Hash
	n int64
}

func (hw *outputHashingWriter) Write(p []byte) (int, error) {
	n, err := hw.w.Write(p)
	if n > 0 {
		_, _ = hw.h.Write(p[:n])
		hw.n += int64(n)
	}
	return n, err
}

func dirTotalBytes(root string) (int64, error) {
	var total int64
	err := filepath.WalkDir(root, func(_ string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			if os.IsNotExist(walkErr) {
				return nil
			}
			return walkErr
		}
		if d.Type().IsRegular() {
			info, err := d.Info()
			if err != nil {
				if os.IsNotExist(err) {
					return nil
				}
				return err
			}
			total += info.Size()
		}
		return nil
	})
	return total, err
}

// workDirQuotaPollInterval controls how frequently the live WorkDir quota
// monitor polls dirTotalBytes and statfsAvailBytes while a snapshot converter
// subprocess is running.
var workDirQuotaPollInterval = 100 * time.Millisecond

// statfsAvailBytesFn is the filesystem free-space probe used for live quota
// monitoring and ENOSPC attribution (overridable in unit tests).
var statfsAvailBytesFn = statfsAvailBytes

// classifyRunFailureForMode wraps classifyRunFailure for the live converter
// Execute error path. On snapshot runs (non-zero RLIMIT_FSIZE and writable
// WorkDir), ENOSPC is attempt-counted as file_size_exceeded ONLY when this
// run's converter actually caused the exhaustion — measured by the larger of
// visible WorkDir bytes and the peak net filesystem free-space drop
// (availBefore - availNow - parentSpoolBytes) over the converter's lifetime,
// catching unlinked-but-open files and writes outside WorkDir on the same
// filesystem. Genuine external disk pressure (low availBefore with no
// converter-driven drop, or drop fully explained by parent spool writes) stays
// transient per contract-v3 §F.
func classifyRunFailureForMode(err error, hasSnapshot bool, workDirUsed, fsDeltaConsumed, maxWorkDirBytes, availBefore int64, workDirMeasureErr error) (string, string) {
	if hasSnapshot && isNoSpaceErr(err) {
		effectiveUsed := workDirUsed
		if fsDeltaConsumed > effectiveUsed {
			effectiveUsed = fsDeltaConsumed
		}
		converterCaused := workDirMeasureErr != nil ||
			(maxWorkDirBytes > 0 && effectiveUsed > maxWorkDirBytes) ||
			(effectiveUsed > 0 && availBefore > 0 && availBefore >= maxWorkDirBytes && effectiveUsed >= availBefore/2)
		if converterCaused {
			return FailureKindAttempt, FailureClassFileSizeExceeded
		}
		return FailureKindTransient, ""
	}
	return classifyRunFailure(err)
}

type atifValidationError = stream.ATIFValidationError
type parsedOutput = stream.ParsedOutput
type sessionAccum = stream.SessionAccum

func normalizeSessionID(id string) string {
	return stream.NormalizeSessionID(id)
}

func truncateErrorSnippet(s string) string {
	return stream.TruncateErrorSnippet(s)
}

func newOutputStreamParser(harness, stepsDir, usageSpoolPath string, maxRunMemoryBytes, maxATIFBytes int64, maxSessionsPerRun int) (*stream.Parser, error) {
	return stream.NewParser(harness, stepsDir, usageSpoolPath, maxRunMemoryBytes, maxATIFBytes, maxSessionsPerRun)
}

func orderSessions(sessions map[string]*sessionAccum, harness, harnessVersion string) []*sessionAccum {
	return stream.OrderSessions(sessions, harness, harnessVersion)
}

func buildAndValidateATIFToFile(sa *sessionAccum, attr l1.RunAttribution, parserVersion, outPath string) error {
	return stream.BuildAndValidateATIFToFile(sa, attr, parserVersion, outPath)
}

// converterRequest matches contract v1 §2 (interface_version 1) and ATIF-v2.0
// (interface_version 2) stdin JSON protocol.
type converterRequest struct {
	InterfaceVersion  int                 `json:"interface_version"`
	ATIFSchemaVersion string              `json:"atif_schema_version,omitempty"`
	Harness           string              `json:"harness"`
	HarnessVersion    string              `json:"harness_version"`
	ParserVersion     string              `json:"parser_version"`
	Mode              string              `json:"mode"`
	Run               converterRunInfo    `json:"run"`
	Artifacts         []converterArtifact `json:"artifacts"`
	WorkDir           string              `json:"work_dir,omitempty"`
	State             map[string]any      `json:"state"`
}

type converterRunInfo struct {
	RunID   string `json:"run_id"`
	AgentID string `json:"agent_id"`
}

type converterArtifact struct {
	Key            string `json:"key"`
	Path           string `json:"path"`
	Kind           string `json:"kind"`
	SnapshotMethod string `json:"snapshot_method,omitempty"`
	Generation     int    `json:"generation"`
	Size           int64  `json:"size,omitempty"`
	ParsedOffset   int64  `json:"parsed_offset"`
	EndOffset      int64  `json:"end_offset"`
	FileOffsetBase int64  `json:"file_offset_base"`
}

// computeSnapshotFSizeMiB sizes RLIMIT_FSIZE (in MiB, rounded up, minimum 1 MiB)
// for a converter subprocess that handles snapshot artifacts, equal to
// maxSnapshotBytes * factor. Capped at maxFSizeMiB (defaulting to
// DefaultSingleRunMaxFileSizeMiB) so the converter never requests a larger
// RLIMIT_FSIZE than its parent worker.
func computeSnapshotFSizeMiB(maxSnapshotBytes int64, factor, maxFSizeMiB int) int {
	if factor <= 0 {
		factor = DefaultSnapshotFSizeFactor
	}
	if maxFSizeMiB <= 0 {
		maxFSizeMiB = DefaultSingleRunMaxFileSizeMiB
	}
	if maxSnapshotBytes <= 0 {
		return 1
	}
	const mib = int64(1 << 20)
	// Avoid int64 overflow on hostile sizes by computing in MiB directly when large.
	limitBytes := maxSnapshotBytes
	if limitBytes > (int64(maxFSizeMiB)*mib)/int64(factor) {
		return maxFSizeMiB
	}
	limitBytes *= int64(factor)
	res := int((limitBytes + mib - 1) / mib)
	if res < 1 {
		res = 1
	}
	if res > maxFSizeMiB {
		res = maxFSizeMiB
	}
	return res
}

func convertRunIsolated(
	ctx context.Context,
	store storage.Storage,
	cfg resolvedConfig,
	executor trajectory.NormalizeExecutor,
	snap RunSnapshot,
	parserVersion string,
) (outcome RunOutcome, failKind string, failClass string, fatalErr error) {
	outcome = RunOutcome{
		ProjectID:     snap.Key.ProjectID,
		AgentID:       snap.Key.AgentID,
		RunID:         snap.Key.RunID,
		Harness:       snap.Harness,
		ParserVersion: parserVersion,
		InventorySeq:  snap.InventorySeq,
		DT:            snap.DT,
	}

	defer func() {
		if r := recover(); r != nil {
			outcome.Status = RunStatusParseFailed
			outcome.Error = fmt.Sprintf("panic during conversion: %v", r)
			failKind = FailureKindPermanent
			failClass = FailureClassPanic
		}
	}()

	if err := ctx.Err(); err != nil {
		return outcome, FailureKindFatalCancel, "", err
	}

	if snap.DiscoveryErr != nil {
		outcome.Status = RunStatusParseFailed
		outcome.Error = snap.DiscoveryErr.Error()
		fk := snap.DiscoveryFailureKind
		if fk == "" {
			fk = FailureKindTransient
		}
		return outcome, fk, snap.DiscoveryFailureClass, nil
	}

	manifests := make([]l1.SegmentManifest, len(snap.Segments))
	for i, vs := range snap.Segments {
		manifests[i] = vs.Manifest
	}
	attr, err := l1.ResolveRunAttribution(manifests)
	if err != nil {
		outcome.Status = RunStatusParseFailed
		outcome.Error = fmt.Sprintf("resolve attribution: %v", err)
		return outcome, FailureKindPermanent, FailureClassManifestInvalid, nil
	}
	outcome.AttributionConflicts = attr.Conflicts
	outcome.AttributionIncomplete = attr.Incomplete

	runDir, err := createPrivateRunDir(cfg.workDir, snap.Key.RunID)
	if err != nil {
		outcome.Status = RunStatusParseFailed
		outcome.Error = fmt.Sprintf("create work dir: %v", err)
		return outcome, FailureKindTransient, "", nil
	}
	defer func() {
		_ = makeTreeWritable(runDir)
		_ = os.RemoveAll(runDir)
	}()

	spoolDir := filepath.Join(runDir, "spool")
	if err := os.MkdirAll(spoolDir, 0o700); err != nil {
		outcome.Status = RunStatusParseFailed
		outcome.Error = fmt.Sprintf("create spool dir: %v", err)
		return outcome, FailureKindTransient, "", nil
	}

	// 1. Reassemble and verify contiguity, length bounds, and raw_sha256,
	// reading strictly from the authoritative listed storage paths.
	artifacts, reasmStats, err := reassembleSegments(ctx, store, snap.Segments, spoolDir, cfg.maxSnapshotGenerations)
	outcome.SkippedCorruptGenerations = reasmStats.skippedCorruptGenerations
	outcome.NewestSnapshotGenerationSkipped = reasmStats.newestSnapshotGenerationSkipped
	if reasmStats.skippedCorruptGenerations > 0 || reasmStats.newestSnapshotGenerationSkipped {
		log.Printf("convjob: run=%s skipped_corrupt_generations=%d newest_snapshot_generation_skipped=%v",
			snap.Key.RunID, reasmStats.skippedCorruptGenerations, reasmStats.newestSnapshotGenerationSkipped)
	}
	if err != nil {
		if err := ctx.Err(); err != nil {
			return outcome, FailureKindFatalCancel, "", err
		}
		var authErr *fatalStorageAuthError
		if errors.As(err, &authErr) {
			return outcome, FailureKindFatalAuth, "", authErr
		}
		outcome.Status = RunStatusParseFailed
		outcome.Error = err.Error()
		fk, fc := classifyRunFailure(err)
		return outcome, fk, fc, nil
	}

	// Defence in depth: mark the raw input spool directory read-only before
	// launching the converter subprocess (files inside are already 0444).
	// The deferred makeTreeWritable(runDir) restores permissions before cleanup.
	_ = os.Chmod(spoolDir, 0o500) //winsec:not-protection unix-only sciontool converter spool dir read-only guard

	// 2. Run converter subprocess under sandbox executor with incremental
	// streaming stdout parsing. When (and only when) the run contains snapshot
	// artifacts, provision a private per-run conv-work directory and set a
	// bounded non-zero RLIMIT_FSIZE sized to largest_snapshot * factor; runs
	// without snapshots keep WorkDir="" and RLIMIT_FSIZE=0.
	var (
		hasSnapshot      bool
		maxSnapshotBytes int64
	)
	for _, art := range artifacts {
		if art.Kind == telemetrycontract.TrajectoryArtifactKindSnapshot {
			hasSnapshot = true
			if art.Size > maxSnapshotBytes {
				maxSnapshotBytes = art.Size
			}
		}
	}

	var convWorkDir string
	var maxWorkDirBytes int64
	execLimits := cfg.limits
	if hasSnapshot {
		convWorkDir = filepath.Join(runDir, "conv-work")
		if err := os.MkdirAll(convWorkDir, 0o700); err != nil {
			outcome.Status = RunStatusParseFailed
			outcome.Error = fmt.Sprintf("create converter work dir: %v", err)
			return outcome, FailureKindTransient, "", nil
		}
		if execLimits.MaxFileSizeMiB <= 0 {
			execLimits.MaxFileSizeMiB = computeSnapshotFSizeMiB(maxSnapshotBytes, cfg.snapshotFSizeFactor, cfg.singleRunMaxFileSizeMiB)
		}
		maxWorkDirBytes = int64(execLimits.MaxFileSizeMiB) << 20
	}

	atifSchemaVersion := cfg.atifVersion
	if c, ok := convert.Lookup(snap.Harness, parserVersion); ok && c.ATIFSchemaVersion() != "" {
		atifSchemaVersion = c.ATIFSchemaVersion()
	}
	if atifSchemaVersion == "" {
		atifSchemaVersion = telemetrycontract.ATIFSchemaVersionV18
	}
	fileFormat := telemetrycontract.ATIFFileFormatJSON
	ifaceVer := normalizerInterfaceVersionV1
	if atifSchemaVersion == telemetrycontract.ATIFSchemaVersionV20 {
		fileFormat = telemetrycontract.ATIFFileFormatJSONL
		ifaceVer = normalizerInterfaceVersionV2
	}

	req := converterRequest{
		InterfaceVersion:  ifaceVer,
		ATIFSchemaVersion: atifSchemaVersion,
		Harness:           snap.Harness,
		HarnessVersion:    attr.HarnessVersion,
		ParserVersion:     parserVersion,
		Mode:              telemetrycontract.TrajectoryCapturePolicyFull,
		Run: converterRunInfo{
			RunID:   snap.Key.RunID,
			AgentID: snap.Key.AgentID,
		},
		Artifacts: artifacts,
		WorkDir:   convWorkDir,
		State:     map[string]any{},
	}
	reqBytes, err := json.Marshal(req)
	if err != nil {
		outcome.Status = RunStatusParseFailed
		outcome.Error = fmt.Sprintf("marshal converter request: %v", err)
		return outcome, FailureKindPermanent, FailureClassProtocolError, nil
	}

	cmdArgs, err := cfg.converterCommand(snap.Harness, parserVersion)
	if err != nil {
		outcome.Status = RunStatusParseFailed
		outcome.Error = fmt.Sprintf("resolve converter command: %v", err)
		return outcome, FailureKindTransient, "", nil
	}

	stepsDir := filepath.Join(runDir, "atif-steps")
	if err := os.MkdirAll(stepsDir, 0o700); err != nil {
		outcome.Status = RunStatusParseFailed
		outcome.Error = fmt.Sprintf("create steps dir: %v", err)
		return outcome, FailureKindTransient, "", nil
	}
	usageSpoolPath := filepath.Join(runDir, "usage-spool.jsonl")
	streamParser, err := newOutputStreamParser(
		snap.Harness, stepsDir, usageSpoolPath,
		cfg.maxRunMemoryBytes, cfg.maxATIFBytes, cfg.maxSessionsPerRun,
	)
	if err != nil {
		outcome.Status = RunStatusParseFailed
		outcome.Error = fmt.Sprintf("init output stream parser: %v", err)
		return outcome, FailureKindTransient, "", nil
	}
	defer func() { _ = streamParser.Close() }()
	streamParser.SetATIFSchemaVersion(atifSchemaVersion)
	outcome.SpoolMode = streamParser.SpoolMode()
	log.Printf("convjob: run=%s spool_mode=%s", snap.Key.RunID, outcome.SpoolMode)
	streamParser.SetOnLineHook(cfg.onStdoutLineHook)

	var extraEnv map[string]string
	if cfg.goMemLimit != "" {
		extraEnv = map[string]string{"GOMEMLIMIT": cfg.goMemLimit}
	}

	const statfsFixedSlackBytes int64 = 1 << 20

	var availBefore int64
	var fsBlockSize int64 = 4096
	var maxNetFSConsumed atomic.Int64
	if hasSnapshot && convWorkDir != "" {
		availBefore = statfsAvailBytesFn(convWorkDir)
		fsBlockSize = statfsBlockSize(convWorkDir)
	}

	// recordStatfsSample measures the current filesystem free-space drop net
	// of the parent's own spool allocation (the larger of allocated on-disk
	// blocks via fstat Blocks*512 and logical SpoolBytesWritten so buffered
	// bytes are also accounted for) and updates maxNetFSConsumed. Returns
	// (netConsumed, openSpools).
	recordStatfsSample := func() (int64, int) {
		if availBefore <= 0 || convWorkDir == "" {
			return 0, 0
		}
		availNow := statfsAvailBytesFn(convWorkDir)
		if availNow < 0 {
			return 0, 0
		}
		parentAllocated, openSpools := streamParser.SpoolAllocatedBytes()
		parentSpool := streamParser.SpoolBytesWritten()
		if parentAllocated > parentSpool {
			parentSpool = parentAllocated
		}
		netConsumed := availBefore - availNow - parentSpool
		if netConsumed <= 0 {
			return 0, openSpools
		}
		for {
			prev := maxNetFSConsumed.Load()
			if netConsumed <= prev || maxNetFSConsumed.CompareAndSwap(prev, netConsumed) {
				break
			}
		}
		return netConsumed, openSpools
	}

	safeOnStdoutLine := func(b []byte) (lineErr error) {
		defer func() {
			if r := recover(); r != nil {
				lineErr = permanentErr(FailureClassPanic, fmt.Errorf("panic while processing converter output: %v", r))
			}
		}()
		lErr := streamParser.ProcessLine(b)
		if lErr != nil && hasSnapshot && isNoSpaceErr(lErr) {
			// Sample filesystem free space immediately while the converter is
			// still alive so unlinked-but-open files that caused this ENOSPC
			// are captured even if they exit before the next monitor tick.
			_, _ = recordStatfsSample()
		}
		return lErr
	}

	execCtx, cancelExec := context.WithCancel(ctx)
	var liveQuotaExceeded atomic.Bool
	var liveQuotaBytes atomic.Int64
	var liveQuotaMsg atomic.Value // string
	var watchDone chan struct{}
	if hasSnapshot && convWorkDir != "" && maxWorkDirBytes > 0 {
		watchDone = make(chan struct{})
		poll := workDirQuotaPollInterval
		if poll <= 0 {
			poll = 100 * time.Millisecond
		}
		go func() {
			defer close(watchDone)
			ticker := time.NewTicker(poll)
			defer ticker.Stop()
			for {
				select {
				case <-execCtx.Done():
					return
				case <-ticker.C:
					// 1. Check filesystem free-space delta net of parent
					// allocated spool bytes on the dedicated --work-dir
					// filesystem, with bounded slack (1 block per open parent
					// spool + 1 MiB) so block rounding on honest spools or
					// small converter files cannot trip the guard.
					if netFS, openSpools := recordStatfsSample(); netFS > maxWorkDirBytes+int64(openSpools)*fsBlockSize+statfsFixedSlackBytes {
						liveQuotaBytes.Store(netFS)
						liveQuotaExceeded.Store(true)
						cancelExec()
						return
					}
					// 2. Walk WorkDir; fail closed on any non-ENOENT error
					// (e.g. chmod 000 subdirectory attempting to blind the monitor).
					used, uErr := dirTotalBytes(convWorkDir)
					if uErr != nil && !os.IsNotExist(uErr) {
						liveQuotaMsg.Store(fmt.Sprintf("measure converter WorkDir during execution: %v", uErr))
						liveQuotaExceeded.Store(true)
						cancelExec()
						return
					}
					if uErr == nil && used > maxWorkDirBytes {
						liveQuotaBytes.Store(used)
						liveQuotaExceeded.Store(true)
						cancelExec()
						return
					}
				}
			}
		}()
	}

	execRes, err := executor.Execute(execCtx, trajectory.NormalizeExecRequest{
		Command:             cmdArgs,
		Input:               reqBytes,
		Limits:              execLimits,
		Timeout:             cfg.timeout,
		WorkDir:             convWorkDir,
		ExtraEnv:            extraEnv,
		MaxStdoutTotalBytes: cfg.maxStdoutBytes,
		OnStdoutLine:        safeOnStdoutLine,
	})
	cancelExec()
	if watchDone != nil {
		<-watchDone
	}
	if hasSnapshot && convWorkDir != "" {
		// Sample once more after Execute returns (before RemoveAll) to capture
		// fast bursts or files written outside WorkDir on the same filesystem.
		_, _ = recordStatfsSample()
	}
	var reapErr error
	var workDirQuotaErr error
	var workDirUsed int64
	var workDirMeasureErr error
	if cfg.isSingleRunWorker {
		// Kill and reap ALL surviving descendants (including setsid/setpgid
		// escapees on both JSONL and snapshot runs) and confirm none remain
		// BEFORE inspecting WorkDir or building/uploading any output object.
		reapErr = killAndReapAllDescendants(ctx, descendantReapTimeout)
	}
	if hasSnapshot && convWorkDir != "" {
		// Make WorkDir writable before measuring so a converter cannot evade
		// the quota check by chmodding a subdirectory to 000; fail closed on
		// any walk error.
		_ = makeTreeWritable(convWorkDir)
		workDirUsed, workDirMeasureErr = dirTotalBytes(convWorkDir)
		fsDelta := maxNetFSConsumed.Load()
		if liveQuotaExceeded.Load() {
			if msg, ok := liveQuotaMsg.Load().(string); ok && msg != "" {
				workDirQuotaErr = attemptErr(FailureClassFileSizeExceeded, errors.New(msg))
			} else {
				observed := liveQuotaBytes.Load()
				if workDirUsed > observed {
					observed = workDirUsed
				}
				if fsDelta > observed {
					observed = fsDelta
				}
				workDirQuotaErr = attemptErr(FailureClassFileSizeExceeded, fmt.Errorf("converter WorkDir/filesystem usage %d exceeded %d byte cap during execution", observed, maxWorkDirBytes))
			}
		} else if maxWorkDirBytes > 0 {
			if workDirMeasureErr != nil {
				workDirQuotaErr = attemptErr(FailureClassFileSizeExceeded, fmt.Errorf("measure converter WorkDir size: %w", workDirMeasureErr))
			} else if workDirUsed > maxWorkDirBytes {
				workDirQuotaErr = attemptErr(FailureClassFileSizeExceeded, fmt.Errorf("converter WorkDir total size %d exceeds %d byte cap", workDirUsed, maxWorkDirBytes))
			}
		}
		_ = os.RemoveAll(convWorkDir)
	}
	if reapErr != nil {
		outcome.Status = RunStatusParseFailed
		outcome.Error = reapErr.Error()
		fk, fc := classifyRunFailure(reapErr)
		return outcome, fk, fc, nil
	}
	if workDirQuotaErr != nil && liveQuotaExceeded.Load() && ctx.Err() == nil {
		outcome.Status = RunStatusParseFailed
		outcome.Error = workDirQuotaErr.Error()
		fk, fc := classifyRunFailure(workDirQuotaErr)
		return outcome, fk, fc, nil
	}
	if err != nil {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return outcome, FailureKindFatalCancel, "", ctxErr
		}
		outcome.Status = RunStatusParseFailed
		outcome.Error = fmt.Sprintf("execute converter: %v", err)
		// Unclassified errors remain FailureKindTransient per contract-v3 §F.
		// Live ENOSPC on snapshot runs is attempt-counted when this run's
		// converter caused the exhaustion (visible WorkDir bytes or net
		// filesystem free-space drop over the converter's lifetime).
		fk, fc := classifyRunFailureForMode(err, hasSnapshot, workDirUsed, maxNetFSConsumed.Load(), maxWorkDirBytes, availBefore, workDirMeasureErr)
		return outcome, fk, fc, nil
	}
	if workDirQuotaErr != nil {
		outcome.Status = RunStatusParseFailed
		outcome.Error = workDirQuotaErr.Error()
		fk, fc := classifyRunFailure(workDirQuotaErr)
		return outcome, fk, fc, nil
	}
	outcome.PeakRSSBytes = execRes.PeakRSSBytes
	if execRes.TimedOut {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return outcome, FailureKindFatalCancel, "", ctxErr
		}
		outcome.Status = RunStatusParseFailed
		outcome.Error = "converter subprocess timed out"
		return outcome, FailureKindAttempt, FailureClassConverterTimeout, nil
	}
	if execRes.StdoutExceeded {
		outcome.Status = RunStatusParseFailed
		outcome.Error = "converter subprocess exceeded stdout limit"
		return outcome, FailureKindAttempt, FailureClassConverterStdoutExceeded, nil
	}
	if execRes.ExitCode != 0 {
		msg := fmt.Sprintf("converter subprocess exited with code %d", execRes.ExitCode)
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
		outcome.Status = RunStatusParseFailed
		outcome.Error = msg
		return outcome, FailureKindAttempt, FailureClassConverterExit, nil
	}

	parsed, err := streamParser.Finalize()
	if err != nil {
		outcome.Status = RunStatusParseFailed
		outcome.Error = err.Error()
		fk, fc := classifyRunFailure(err)
		return outcome, fk, fc, nil
	}
	outcome.DroppedLines = parsed.DroppedLines
	outcome.FirstDropError = parsed.FirstDropErr
	outcome.StrippedDimensions = parsed.StrippedDims
	outcome.DuplicateUsageMerged = parsed.DuplicateUsageMerged

	// 3. Order sessions deterministically and assign ATIF object paths via the
	// shared stream.AssignATIFObjects helper (contract-v3 §G: first session per
	// native_relative_path keeps sha256(path)[:16]; colliding sessions use
	// sha256(path + "\x00" + session_id)[:16] so no ATIF is dropped).
	orderedSessions := orderSessions(parsed.Sessions, snap.Harness, attr.HarnessVersion)
	atifPathByID := stream.AssignATIFObjectsWithFormat(
		orderedSessions,
		cfg.hubID,
		snap.Key.ProjectID,
		snap.Key.AgentID,
		snap.Key.RunID,
		parserVersion,
		snap.InventorySeq,
		fileFormat,
	)
	sessionURIByID := make(map[string]string, len(atifPathByID))
	for sid, objPath := range atifPathByID {
		sessionURIByID[sid] = buildTrajectoryURI(cfg.baseURI, objPath)
	}

	// 4. Stream-build and validate all eligible ATIF objects to unlinked FDs
	// (up to maxUnlinkedOutputFDs; spilled files beyond that cap record their
	// exact size and SHA-256 in parent memory and are verified on the open fd
	// immediately before upload) before writing anything to storage.
	type preparedSession struct {
		session  *sessionAccum
		objPath  string   // empty for zero-step or degraded sessions
		gzFile   *os.File // unlinked open fd when non-nil
		gzPath   string   // named path only on non-Unix or >maxUnlinkedOutputFDs
		gzSize   int64
		gzSHA256 string
	}
	atifOutDir := filepath.Join(runDir, "atif-out")
	if err := os.MkdirAll(atifOutDir, 0o700); err != nil {
		outcome.Status = RunStatusParseFailed
		outcome.Error = fmt.Sprintf("create atif out dir: %v", err)
		return outcome, FailureKindTransient, "", nil
	}
	preparedSessions := make([]preparedSession, 0, len(orderedSessions))
	defer func() {
		for _, ps := range preparedSessions {
			if ps.gzFile != nil {
				_ = ps.gzFile.Close()
			}
			if ps.gzPath != "" {
				_ = os.Remove(ps.gzPath)
			}
		}
	}()
	unlinkedATIFCount := 0
	for i, sa := range orderedSessions {
		if !sa.ShouldEmitATIF() {
			preparedSessions = append(preparedSessions, preparedSession{session: sa})
			continue
		}
		var (
			gzFile   *os.File
			gzPath   string
			gzSize   int64
			gzSHA256 string
			buildErr error
		)
		buildATIFToHandle := stream.BuildAndValidateATIFToHandle
		atifFilePattern := fmt.Sprintf("atif-%04d-*.json.gz", i)
		atifNamedFile := fmt.Sprintf("%04d.atif.json.gz", i)
		if atifSchemaVersion == telemetrycontract.ATIFSchemaVersionV20 {
			buildATIFToHandle = stream.BuildAndValidateATIFV2ToHandle
			atifFilePattern = fmt.Sprintf("atif-%04d-*.jsonl.gz", i)
			atifNamedFile = fmt.Sprintf("%04d.atif.jsonl.gz", i)
		}
		if unlinkedATIFCount < maxUnlinkedOutputFDs {
			f, namedPath, oErr := stream.OpenUnlinkedSpoolFile(atifOutDir, atifFilePattern)
			if oErr != nil {
				outcome.Status = RunStatusParseFailed
				outcome.Error = fmt.Sprintf("create ATIF output spool for session %s: %v", sa.Meta.SessionID, oErr)
				return outcome, FailureKindTransient, "", nil
			}
			gzSize, gzSHA256, buildErr = buildATIFToHandle(sa, attr, parserVersion, f)
			if buildErr != nil {
				_ = f.Close()
				if namedPath != "" {
					_ = os.Remove(namedPath)
				}
			} else {
				gzFile = f
				gzPath = namedPath
				unlinkedATIFCount++
			}
		} else {
			outFile := filepath.Join(atifOutDir, atifNamedFile)
			f, oErr := os.OpenFile(outFile, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o600)
			if oErr != nil {
				outcome.Status = RunStatusParseFailed
				outcome.Error = fmt.Sprintf("create ATIF output file for session %s: %v", sa.Meta.SessionID, oErr)
				return outcome, FailureKindTransient, "", nil
			}
			gzSize, gzSHA256, buildErr = buildATIFToHandle(sa, attr, parserVersion, f)
			cErr := f.Close()
			if buildErr == nil && cErr != nil {
				buildErr = fmt.Errorf("close ATIF file: %w", cErr)
			}
			if buildErr != nil {
				_ = os.Remove(outFile)
			} else {
				gzPath = outFile
			}
		}
		if buildErr != nil {
			var valErr *atifValidationError
			if !errors.As(buildErr, &valErr) {
				// Spool integrity failure is permanent (tampered spool); local
				// I/O errors (including post-Execute ENOSPC) remain transient
				// per contract-v3 §F so a complete release is never published
				// with a degraded session.
				outcome.Status = RunStatusParseFailed
				outcome.Error = fmt.Sprintf("build ATIF for session %s: %v", sa.Meta.SessionID, buildErr)
				fk, fc := classifyRunFailure(buildErr)
				return outcome, fk, fc, nil
			}
			// Schema validation failure: degrade ONLY this session to an
			// index-only entry rather than losing the run's Tier A usage records.
			streamParser.AddSessionErrors(sa.Meta.SessionID, 1, fmt.Sprintf("ATIF validation failed: %v", buildErr))
			sa.ATIFDegraded = true
			sa.DroppedStepCount++
			delete(sessionURIByID, sa.Meta.SessionID)
			delete(atifPathByID, sa.Meta.SessionID)
			preparedSessions = append(preparedSessions, preparedSession{session: sa})
			continue
		}
		preparedSessions = append(preparedSessions, preparedSession{
			session:  sa,
			objPath:  atifPathByID[sa.Meta.SessionID],
			gzFile:   gzFile,
			gzPath:   gzPath,
			gzSize:   gzSize,
			gzSHA256: gzSHA256,
		})
	}

	// 5. Write order (contract-v3 §C):
	//    (a) usage_records chunks (streamed from disk spool -> unlinked gzip fd -> storage)
	//    (b) run_inventory (streamed to unlinked fd -> storage, final=true in Phase 1)
	//    (c) ATIF objects (non-empty, non-degraded sessions only, from unlinked/verified fd)
	//    (d) completion marker last (streamed to unlinked fd -> storage, no converter_version)
	var objectsWritten int
	var objectsVerified int

	maxPerChunk := cfg.maxRowsPerChunk
	if maxPerChunk <= 0 {
		maxPerChunk = DefaultMaxUsageRecordsPerChunk
	}
	wCount, vCount, streamErr := streamUsageChunksAndInventory(
		ctx, store, cfg, snap, parserVersion, attr, sessionURIByID,
		parsed, runDir, maxPerChunk,
	)
	if streamErr != nil {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return outcome, FailureKindFatalCancel, "", ctxErr
		}
		var authErr *fatalStorageAuthError
		if errors.As(streamErr, &authErr) {
			return outcome, FailureKindFatalAuth, "", authErr
		}
		outcome.Status = RunStatusParseFailed
		outcome.Error = streamErr.Error()
		fk, fc := classifyRunFailure(streamErr)
		return outcome, fk, fc, nil
	}
	objectsWritten += wCount
	objectsVerified += vCount
	outcome.UsageRecordCount = parsed.UsageRecordCount

	// (c) ATIF objects streamed from parent-held unlinked/verified handles
	// (skipped for zero-step or degraded sessions), while streaming the session
	// index entries straight to an unlinked temp file so we never hold or
	// json.Marshal the full sessions array in memory (contract-v3 §F).
	markerFile, markerFilePath, err := stream.OpenUnlinkedSpoolFile(runDir, "sessions-index-*.json")
	if err != nil {
		outcome.Status = RunStatusParseFailed
		outcome.Error = fmt.Sprintf("create session index temp file: %v", err)
		return outcome, FailureKindTransient, "", nil
	}
	defer func() {
		_ = markerFile.Close()
		if markerFilePath != "" {
			_ = os.Remove(markerFilePath)
		}
	}()
	markerHW := &outputHashingWriter{w: markerFile, h: sha256.New()}
	markerBuf := bufio.NewWriterSize(markerHW, 64*1024)
	if err := writeSessionIndexHeader(markerBuf, snap.Key.RunID, parserVersion, snap.InventorySeq, atifSchemaVersion, fileFormat); err != nil {
		outcome.Status = RunStatusParseFailed
		outcome.Error = fmt.Sprintf("write session index header: %v", err)
		return outcome, FailureKindTransient, "", nil
	}

	for idx, ps := range preparedSessions {
		if err := ctx.Err(); err != nil {
			return outcome, FailureKindFatalCancel, "", err
		}
		var atifObjPtr *string
		stepCount := ps.session.StepCount
		if ps.objPath != "" {
			var (
				w     bool
				upErr error
			)
			if ps.gzFile != nil {
				w, _, upErr = WriteHandleIfAbsentVerify(ctx, store, ps.objPath, ps.gzFile, ps.gzSize, ps.gzSHA256, "application/gzip")
				_ = ps.gzFile.Close()
				preparedSessions[idx].gzFile = nil
			} else {
				w, _, upErr = WriteVerifiedFileIfAbsent(ctx, store, ps.objPath, ps.gzPath, ps.gzSize, ps.gzSHA256, "application/gzip")
			}
			if upErr != nil {
				if ctxErr := ctx.Err(); ctxErr != nil {
					return outcome, FailureKindFatalCancel, "", ctxErr
				}
				var authErr *fatalStorageAuthError
				if errors.As(upErr, &authErr) {
					return outcome, FailureKindFatalAuth, "", authErr
				}
				outcome.Status = RunStatusParseFailed
				outcome.Error = upErr.Error()
				fk, fc := classifyRunFailure(upErr)
				return outcome, fk, fc, nil
			}
			if w {
				objectsWritten++
			} else {
				objectsVerified++
			}
			p := ps.objPath
			atifObjPtr = &p
		} else {
			stepCount = 0
		}

		var errCount int
		var firstErr string
		if pe := parsed.SessionErrors[ps.session.Meta.SessionID]; pe != nil {
			errCount = pe.Count
			firstErr = pe.FirstError
		}
		normStatus := telemetrycontract.NormalizeStatusOK
		if ps.objPath == "" && (errCount > 0 || ps.session.DroppedStepCount > 0) {
			normStatus = telemetrycontract.NormalizeStatusParseFailed
		}
		entry := l1.SessionIndexEntry{
			SessionID:          ps.session.Meta.SessionID,
			NativeRelativePath: ps.session.Meta.NativeRelativePath,
			IsSubagent:         ps.session.Meta.IsSubagent,
			ParentSessionID:    ps.session.Meta.ParentSessionID,
			ATIFObject:         atifObjPtr,
			StepCount:          stepCount,
			NormalizeStatus:    normStatus,
			ParseErrorCount:    errCount,
			FirstError:         firstErr,
		}
		if idx > 0 {
			if err := markerBuf.WriteByte(','); err != nil {
				outcome.Status = RunStatusParseFailed
				outcome.Error = fmt.Sprintf("write session index separator: %v", err)
				return outcome, FailureKindTransient, "", nil
			}
		}
		entryBytes, err := json.Marshal(entry)
		if err != nil {
			outcome.Status = RunStatusParseFailed
			outcome.Error = fmt.Sprintf("marshal session index entry: %v", err)
			return outcome, FailureKindTransient, "", nil
		}
		if _, err := markerBuf.Write(entryBytes); err != nil {
			outcome.Status = RunStatusParseFailed
			outcome.Error = fmt.Sprintf("write session index entry: %v", err)
			return outcome, FailureKindTransient, "", nil
		}
	}
	outcome.SessionCount = len(preparedSessions)

	// (d) Finish spooled completion marker and upload LAST from the unlinked fd
	// (no converter_version or wall-clock fields per contract-v3 §F).
	convertedAt := snap.NewestCommittedAt.UTC().Format("2006-01-02T15:04:05.999999999Z07:00")
	if err := writeSessionIndexFooter(markerBuf, attr.Conflicts, attr.Incomplete, parsed, convertedAt); err != nil {
		outcome.Status = RunStatusParseFailed
		outcome.Error = fmt.Sprintf("write session index footer: %v", err)
		return outcome, FailureKindTransient, "", nil
	}
	if err := markerBuf.Flush(); err != nil {
		outcome.Status = RunStatusParseFailed
		outcome.Error = fmt.Sprintf("flush session index: %v", err)
		return outcome, FailureKindTransient, "", nil
	}

	markerPath := l1.CompletionMarkerObjectPath(
		cfg.hubID, snap.Key.ProjectID, snap.Key.AgentID, snap.Key.RunID,
		parserVersion, snap.InventorySeq,
	)
	markerSHA := hex.EncodeToString(markerHW.h.Sum(nil))
	w, _, err := WriteHandleIfAbsentVerify(ctx, store, markerPath, markerFile, markerHW.n, markerSHA, "application/json")
	if err != nil {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return outcome, FailureKindFatalCancel, "", ctxErr
		}
		var authErr *fatalStorageAuthError
		if errors.As(err, &authErr) {
			return outcome, FailureKindFatalAuth, "", authErr
		}
		outcome.Status = RunStatusParseFailed
		outcome.Error = err.Error()
		fk, fc := classifyRunFailure(err)
		return outcome, fk, fc, nil
	}
	if w {
		objectsWritten++
	} else {
		objectsVerified++
	}

	outcome.Status = RunStatusConverted
	outcome.ObjectsWritten = objectsWritten
	outcome.ObjectsVerified = objectsVerified
	outcome.MarkerPath = markerPath
	return outcome, "", "", nil
}

func writeSessionIndexHeader(w *bufio.Writer, runID, parserVersion string, inventorySeq int, atifSchemaVersion, fileFormat string) error {
	if atifSchemaVersion == "" {
		atifSchemaVersion = telemetrycontract.ATIFSchemaVersionV18
	}
	fileFormat = telemetrycontract.NormalizeATIFFileFormat(fileFormat)
	runIDJSON, err := json.Marshal(runID)
	if err != nil {
		return err
	}
	pvJSON, err := json.Marshal(parserVersion)
	if err != nil {
		return err
	}
	atifVerJSON, err := json.Marshal(atifSchemaVersion)
	if err != nil {
		return err
	}
	fileFmtJSON, err := json.Marshal(fileFormat)
	if err != nil {
		return err
	}
	_, err = fmt.Fprintf(w,
		`{"schema_version":%d,"run_id":%s,"parser_version":%s,"inventory_seq":%d,"atif_schema_version":%s,"file_format":%s,"sessions":[`,
		l1.SessionIndexSchemaVersion, runIDJSON, pvJSON, inventorySeq, atifVerJSON, fileFmtJSON)
	return err
}

func writeSessionIndexFooter(w *bufio.Writer, attrConflicts int, attrIncomplete bool, parsed *parsedOutput, convertedAt string) error {
	if _, err := fmt.Fprintf(w, `],"attribution_conflicts":%d,"attribution_incomplete":%t`, attrConflicts, attrIncomplete); err != nil {
		return err
	}
	if parsed.DroppedLines > 0 {
		if _, err := fmt.Fprintf(w, `,"dropped_lines":%d`, parsed.DroppedLines); err != nil {
			return err
		}
	}
	if parsed.FirstDropErr != "" {
		b, err := json.Marshal(parsed.FirstDropErr)
		if err != nil {
			return err
		}
		if _, err := fmt.Fprintf(w, `,"first_drop_error":%s`, b); err != nil {
			return err
		}
	}
	if parsed.StrippedDims > 0 {
		if _, err := fmt.Fprintf(w, `,"stripped_dimensions":%d`, parsed.StrippedDims); err != nil {
			return err
		}
	}
	if parsed.DuplicateUsageMerged > 0 {
		if _, err := fmt.Fprintf(w, `,"duplicate_usage_merged":%d`, parsed.DuplicateUsageMerged); err != nil {
			return err
		}
	}
	tsJSON, err := json.Marshal(convertedAt)
	if err != nil {
		return err
	}
	_, err = fmt.Fprintf(w, `,"converted_at":%s}`, tsJSON)
	return err
}

// streamUsageChunksAndInventory reads validated usage records from usageSpoolPath
// in chunks of at most maxPerChunk rows, streams each chunk directly into a
// deterministic gzip temp file and uploads it via WriteFileIfAbsentVerify, and
// streams the run_inventory JSON to a temp file before uploading it last.
// Parent memory stays O(1) regardless of total row or chunk count.
func streamUsageChunksAndInventory(
	ctx context.Context,
	store storage.Storage,
	cfg resolvedConfig,
	snap RunSnapshot,
	parserVersion string,
	attr l1.RunAttribution,
	sessionURIByID map[string]string,
	parsed *parsedOutput,
	runDir string,
	maxPerChunk int,
) (objectsWritten int, objectsVerified int, err error) {
	// Verify full usage spool integrity (byte count + SHA-256 computed in
	// parent memory while writing) BEFORE opening or uploading any chunk so a
	// tampered spool fails closed and publishes nothing.
	spoolFile, closeSpool, err := stream.VerifyUsageSpool(parsed)
	if err != nil {
		return 0, 0, err
	}
	if closeSpool {
		defer func() { _ = spoolFile.Close() }()
	}

	invFile, invFilePath, err := stream.OpenUnlinkedSpoolFile(runDir, "run-inventory-*.json")
	if err != nil {
		return 0, 0, fmt.Errorf("create run_inventory temp file: %w", err)
	}
	defer func() {
		_ = invFile.Close()
		if invFilePath != "" {
			_ = os.Remove(invFilePath)
		}
	}()

	invHW := &outputHashingWriter{w: invFile, h: sha256.New()}
	invBuf := bufio.NewWriterSize(invHW, 64*1024)
	runIDJSON, err := json.Marshal(snap.Key.RunID)
	if err != nil {
		return 0, 0, fmt.Errorf("marshal run_id: %w", err)
	}
	pvJSON, err := json.Marshal(parserVersion)
	if err != nil {
		return 0, 0, fmt.Errorf("marshal parser_version: %w", err)
	}
	if _, err := fmt.Fprintf(invBuf, `{"schema_version":%d,"run_id":%s,"parser_version":%s,"inventory_seq":%d,"chunks":[`,
		telemetrycontract.TrajectoryL1InventorySchemaVersion, runIDJSON, pvJSON, snap.InventorySeq); err != nil {
		return 0, 0, fmt.Errorf("write run_inventory header: %w", err)
	}

	scanner := bufio.NewScanner(spoolFile)
	scanner.Buffer(make([]byte, 0, 64*1024), telemetrycontract.MaxNormalizerLineBytes+1024)

	chunkDir := filepath.Join(runDir, "usage-chunks")
	if err := os.MkdirAll(chunkDir, 0o700); err != nil {
		return 0, 0, fmt.Errorf("create usage chunks dir: %w", err)
	}

	ordinal := 0
	var (
		chunkID       string
		chunkFilePath string
		chunkFile     *os.File
		chunkHW       *outputHashingWriter
		chunkBuf      *bufio.Writer
		chunkGZ       *gzip.Writer
		chunkRows     int
	)

	openChunk := func() error {
		chunkID = l1.ChunkID(snap.Key.RunID, parserVersion, snap.InventorySeq, ordinal)
		f, namedPath, oErr := stream.OpenUnlinkedSpoolFile(chunkDir, fmt.Sprintf("chunk-%06d-*.jsonl.gz", ordinal))
		if oErr != nil {
			return fmt.Errorf("create usage chunk temp file: %w", oErr)
		}
		chunkFile = f
		chunkFilePath = namedPath
		chunkHW = &outputHashingWriter{w: f, h: sha256.New()}
		chunkBuf = bufio.NewWriterSize(chunkHW, 64*1024)
		chunkGZ = gzip.NewWriter(chunkBuf)
		chunkGZ.ModTime = time.Time{}
		chunkGZ.Name = ""
		chunkGZ.Comment = ""
		chunkGZ.Extra = nil
		chunkGZ.OS = 255
		chunkRows = 0
		return nil
	}

	abortOpenChunk := func() {
		if chunkGZ != nil {
			_ = chunkGZ.Close()
			chunkGZ = nil
		}
		if chunkFile != nil {
			_ = chunkFile.Close()
			chunkFile = nil
		}
		if chunkFilePath != "" {
			_ = os.Remove(chunkFilePath)
			chunkFilePath = ""
		}
		chunkHW = nil
		chunkBuf = nil
	}

	flushChunk := func() error {
		if chunkFile == nil {
			return nil
		}
		gzErr := chunkGZ.Close()
		bufErr := chunkBuf.Flush()
		f := chunkFile
		hw := chunkHW
		pathToRemove := chunkFilePath
		cid := chunkID
		rows := chunkRows
		chunkGZ = nil
		chunkBuf = nil
		chunkHW = nil
		chunkFile = nil
		chunkFilePath = ""
		defer func() {
			_ = f.Close()
			if pathToRemove != "" {
				_ = os.Remove(pathToRemove)
			}
		}()

		if gzErr != nil {
			return fmt.Errorf("close gzip usage chunk %d: %w", ordinal, gzErr)
		}
		if bufErr != nil {
			return fmt.Errorf("flush usage chunk %d: %w", ordinal, bufErr)
		}

		chunkObjPath := l1.UsageRecordsObjectPath(
			cfg.hubID, snap.DT, snap.Key.ProjectID, snap.Key.AgentID, snap.Key.RunID,
			parserVersion, snap.InventorySeq, cid,
		)
		wantChunkSHA := hex.EncodeToString(hw.h.Sum(nil))
		written, sha, upErr := WriteHandleIfAbsentVerify(ctx, store, chunkObjPath, f, hw.n, wantChunkSHA, "application/gzip")
		if upErr != nil {
			return upErr
		}
		if written {
			objectsWritten++
		} else {
			objectsVerified++
		}

		if ordinal > 0 {
			if err := invBuf.WriteByte(','); err != nil {
				return fmt.Errorf("write run_inventory separator: %w", err)
			}
		}
		chunkEntryBytes, mErr := json.Marshal(telemetrycontract.RunInventoryChunk{
			ChunkID:          cid,
			ExpectedRowCount: rows,
			SHA256:           sha,
		})
		if mErr != nil {
			return fmt.Errorf("marshal run_inventory chunk %d: %w", ordinal, mErr)
		}
		if _, wErr := invBuf.Write(chunkEntryBytes); wErr != nil {
			return fmt.Errorf("write run_inventory chunk %d: %w", ordinal, wErr)
		}
		ordinal++
		return nil
	}

	defer abortOpenChunk()

	for scanner.Scan() {
		line := bytes.TrimSpace(scanner.Bytes())
		if len(line) == 0 {
			continue
		}
		if err := ctx.Err(); err != nil {
			return objectsWritten, objectsVerified, err
		}
		if chunkFile == nil {
			if err := openChunk(); err != nil {
				return objectsWritten, objectsVerified, err
			}
		}
		var in telemetrycontract.UsageRecordInput
		if err := json.Unmarshal(line, &in); err != nil {
			return objectsWritten, objectsVerified, fmt.Errorf("decode spooled usage_record: %w", err)
		}
		enriched := telemetrycontract.EnrichUsageRecord(in, snap.Harness, parserVersion, snap.NewestCommittedAt)
		trajURI := sessionURIByID[in.SessionID]
		stamped, err := l1.StampUsageRecord(enriched, attr, snap.InventorySeq, chunkID, int64(chunkRows), trajURI)
		if err != nil {
			return objectsWritten, objectsVerified, fmt.Errorf("stamp usage record %d: %w", chunkRows, err)
		}
		if _, err := chunkGZ.Write(stamped); err != nil {
			return objectsWritten, objectsVerified, fmt.Errorf("write usage chunk %d: %w", ordinal, err)
		}
		if _, err := chunkGZ.Write([]byte{'\n'}); err != nil {
			return objectsWritten, objectsVerified, fmt.Errorf("write usage chunk newline %d: %w", ordinal, err)
		}
		chunkRows++
		if chunkRows >= maxPerChunk {
			if err := flushChunk(); err != nil {
				return objectsWritten, objectsVerified, err
			}
		}
	}
	if err := scanner.Err(); err != nil {
		return objectsWritten, objectsVerified, fmt.Errorf("read usage spool: %w", err)
	}
	if err := flushChunk(); err != nil {
		return objectsWritten, objectsVerified, err
	}

	// Finish and upload run_inventory from the unlinked fd (final=true in Phase 1 per contract-v3 §C).
	if _, err := invBuf.WriteString(`],"final":true}`); err != nil {
		return objectsWritten, objectsVerified, fmt.Errorf("write run_inventory footer: %w", err)
	}
	if err := invBuf.Flush(); err != nil {
		return objectsWritten, objectsVerified, fmt.Errorf("flush run_inventory: %w", err)
	}

	invPath := l1.RunInventoryObjectPath(
		cfg.hubID, snap.DT, snap.Key.ProjectID, snap.Key.AgentID, snap.Key.RunID,
		parserVersion, snap.InventorySeq,
	)
	wantInvSHA := hex.EncodeToString(invHW.h.Sum(nil))
	written, _, err := WriteHandleIfAbsentVerify(ctx, store, invPath, invFile, invHW.n, wantInvSHA, "application/json")
	if err != nil {
		return objectsWritten, objectsVerified, err
	}
	if written {
		objectsWritten++
	} else {
		objectsVerified++
	}
	return objectsWritten, objectsVerified, nil
}

type sourceTrackingReader struct {
	r   io.Reader
	err error
}

func (s *sourceTrackingReader) Read(p []byte) (int, error) {
	n, err := s.r.Read(p)
	if err != nil && !errors.Is(err, io.EOF) && s.err == nil {
		s.err = err
	}
	return n, err
}

type spoolTrackingWriter struct {
	w   io.Writer
	err error
}

func (s *spoolTrackingWriter) Write(p []byte) (int, error) {
	n, err := s.w.Write(p)
	if err != nil && s.err == nil {
		s.err = err
	}
	return n, err
}

// reassembleSegments groups segments by (native_relative_path, generation),
// checks contiguity (starting at byte_start=0 for whole-file snapshot/export
// artifacts, or at the first segment's non-negative byte_start for
// jsonl_append delta artifacts), enforces per-segment and per-run
// raw byte budgets, downloads strictly from the authoritative listed path,
// streams each decompressed segment through io.LimitReader(gz, wantLen+1) to
// prevent decompression bombs, and verifies exact length and non-empty
// raw_sha256 into spoolDir.
//
// For whole-file snapshot/export artifacts, only complete, verified generations
// (contiguous byte ranges from 0 summing to manifest artifact_size, with
// consistent artifact_kind, snapshot_method, artifact_size, and artifact_sha256
// across all segments, passing per-segment raw_sha256 and whole-file
// artifact_sha256 verification) are eligible. Up to maxSnapshotGens (default
// DefaultMaxSnapshotGenerations = 3) verified generations per
// NativeRelativePath are selected in newest-first (descending Generation) order
// so converters can fall back if the newest generation fails database integrity
// checks while incomplete or corrupt generations (including a corrupt newest
// generation) fall back to the next verified older generation; the run fails
// permanently only when no verified generation exists for a path. For
// jsonl_append artifacts, all generations are reassembled in ascending
// Generation order.
type reassemblyStats struct {
	skippedCorruptGenerations       int
	newestSnapshotGenerationSkipped bool
}

func reassembleSegments(
	ctx context.Context,
	store storage.Storage,
	segments []VerifiedSegment,
	spoolDir string,
	maxSnapshotGens int,
) ([]converterArtifact, reassemblyStats, error) {
	if maxSnapshotGens <= 0 {
		maxSnapshotGens = DefaultMaxSnapshotGenerations
	}
	type fileGenKey struct {
		path string
		gen  int
	}
	groups := make(map[fileGenKey][]VerifiedSegment)
	keysByPath := make(map[string][]fileGenKey)
	var paths []string
	for _, vs := range segments {
		k := fileGenKey{path: vs.Manifest.NativeRelativePath, gen: vs.Manifest.Generation}
		if _, ok := groups[k]; !ok {
			if _, seenPath := keysByPath[k.path]; !seenPath {
				paths = append(paths, k.path)
			}
			keysByPath[k.path] = append(keysByPath[k.path], k)
		}
		groups[k] = append(groups[k], vs)
	}
	sort.Strings(paths)

	type preparedGroup struct {
		key              fileGenKey
		segs             []VerifiedSegment
		artifactKind     string
		snapshotMethod   string
		isWholeFile      bool
		wantArtifactSize int64
		hasArtifactSize  bool
		wantArtifactSHA  string
	}

	var totalDeclaredBytes int64
	reassembleOne := func(idx int, grp preparedGroup) (converterArtifact, error) {
		k := grp.key
		segs := grp.segs
		artifactKind := grp.artifactKind
		snapshotMethod := grp.snapshotMethod
		isWholeFile := grp.isWholeFile
		wantArtifactSize := grp.wantArtifactSize
		hasArtifactSize := grp.hasArtifactSize
		wantArtifactSHA := grp.wantArtifactSHA

		outPath := filepath.Join(spoolDir, fmt.Sprintf("%04d.raw", idx))
		outFile, err := os.OpenFile(outPath, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o600)
		if err != nil {
			return converterArtifact{}, fmt.Errorf("create spool file: %w", err)
		}

		var baseOffset int64
		if !isWholeFile && len(segs) > 0 {
			if segs[0].Manifest.ByteStart < 0 {
				_ = outFile.Close()
				_ = os.Remove(outPath)
				return converterArtifact{}, permanentErr(FailureClassReassemblyInvalid, fmt.Errorf("segment %s has negative byte_start %d", segs[0].ListedPath, segs[0].Manifest.ByteStart))
			}
			baseOffset = segs[0].Manifest.ByteStart
		}
		expectedOffset := baseOffset
		var genDeclaredBytes int64
		wholeSHA := sha256.New()

		for _, vs := range segs {
			if err := ctx.Err(); err != nil {
				_ = outFile.Close()
				_ = os.Remove(outPath)
				return converterArtifact{}, err
			}
			seg := vs.Manifest
			listedPath := vs.ListedPath
			if seg.ByteEnd < seg.ByteStart {
				_ = outFile.Close()
				_ = os.Remove(outPath)
				return converterArtifact{}, permanentErr(FailureClassReassemblyInvalid, fmt.Errorf("segment %s has invalid byte range [%d,%d)", listedPath, seg.ByteStart, seg.ByteEnd))
			}
			if seg.ByteStart != expectedOffset {
				_ = outFile.Close()
				_ = os.Remove(outPath)
				return converterArtifact{}, permanentErr(FailureClassReassemblyInvalid, fmt.Errorf("segment contiguity error for %s gen %d: got byte_start=%d, want %d",
					k.path, k.gen, seg.ByteStart, expectedOffset))
			}
			if strings.TrimSpace(seg.RawSHA256) == "" {
				_ = outFile.Close()
				_ = os.Remove(outPath)
				return converterArtifact{}, permanentErr(FailureClassReassemblyInvalid, fmt.Errorf("segment %s missing required raw_sha256", listedPath))
			}
			wantLen := seg.ByteEnd - seg.ByteStart
			if wantLen > telemetrycontract.DefaultTrajectoryMaxSegmentRawBytes {
				_ = outFile.Close()
				_ = os.Remove(outPath)
				return converterArtifact{}, permanentErr(FailureClassReassemblyInvalid, fmt.Errorf("segment %s declared raw length %d exceeds per-segment cap %d",
					listedPath, wantLen, telemetrycontract.DefaultTrajectoryMaxSegmentRawBytes))
			}
			if totalDeclaredBytes+genDeclaredBytes+wantLen > telemetrycontract.DefaultTrajectoryMaxRunRawBytes {
				_ = outFile.Close()
				_ = os.Remove(outPath)
				return converterArtifact{}, permanentErr(FailureClassReassemblyInvalid, fmt.Errorf("run declared raw size %d exceeds per-run cap %d",
					totalDeclaredBytes+genDeclaredBytes+wantLen, telemetrycontract.DefaultTrajectoryMaxRunRawBytes))
			}

			// Always read from the authoritative listedPath, never trusting
			// the manifest's object_path field.
			rc, _, dlErr := store.Download(ctx, listedPath)
			if dlErr != nil {
				_ = outFile.Close()
				_ = os.Remove(outPath)
				if IsStorageAuthError(dlErr) {
					return converterArtifact{}, &fatalStorageAuthError{err: fmt.Errorf("download segment %s: %w", listedPath, dlErr)}
				}
				return converterArtifact{}, fmt.Errorf("download segment %s: %w", listedPath, dlErr)
			}

			srcR := &sourceTrackingReader{r: rc}
			gz, err := gzip.NewReader(srcR)
			if err != nil {
				_ = rc.Close()
				_ = outFile.Close()
				_ = os.Remove(outPath)
				if srcR.err != nil {
					if IsStorageAuthError(srcR.err) {
						return converterArtifact{}, &fatalStorageAuthError{err: fmt.Errorf("read segment %s: %w", listedPath, srcR.err)}
					}
					return converterArtifact{}, fmt.Errorf("read segment %s: %w", listedPath, srcR.err)
				}
				return converterArtifact{}, permanentErr(FailureClassReassemblyInvalid, fmt.Errorf("corrupt gzip segment %s: %w", listedPath, err))
			}

			h := sha256.New()
			dstW := &spoolTrackingWriter{w: outFile}
			copyDst := io.MultiWriter(dstW, h)
			if isWholeFile {
				copyDst = io.MultiWriter(dstW, h, wholeSHA)
			}
			n, copyErr := io.Copy(copyDst, io.LimitReader(gz, wantLen+1))
			if srcR.err != nil {
				_ = gz.Close()
				_ = rc.Close()
				_ = outFile.Close()
				_ = os.Remove(outPath)
				if IsStorageAuthError(srcR.err) {
					return converterArtifact{}, &fatalStorageAuthError{err: fmt.Errorf("read segment %s: %w", listedPath, srcR.err)}
				}
				return converterArtifact{}, fmt.Errorf("read segment %s: %w", listedPath, srcR.err)
			}
			if dstW.err != nil {
				_ = gz.Close()
				_ = rc.Close()
				_ = outFile.Close()
				_ = os.Remove(outPath)
				return converterArtifact{}, fmt.Errorf("write spool segment %s: %w", listedPath, dstW.err)
			}
			if n > wantLen {
				_ = gz.Close()
				_ = rc.Close()
				_ = outFile.Close()
				_ = os.Remove(outPath)
				return converterArtifact{}, permanentErr(FailureClassReassemblyInvalid, fmt.Errorf("segment %s decompressed size exceeds declared length %d", listedPath, wantLen))
			}
			gzCloseErr := gz.Close()
			rcCloseErr := rc.Close()
			if copyErr != nil {
				_ = outFile.Close()
				_ = os.Remove(outPath)
				if srcR.err != nil {
					return converterArtifact{}, fmt.Errorf("read segment %s: %w", listedPath, srcR.err)
				}
				if dstW.err != nil {
					return converterArtifact{}, fmt.Errorf("write spool segment %s: %w", listedPath, dstW.err)
				}
				return converterArtifact{}, permanentErr(FailureClassReassemblyInvalid, fmt.Errorf("decompress segment %s: %w", listedPath, copyErr))
			}
			if gzCloseErr != nil {
				_ = outFile.Close()
				_ = os.Remove(outPath)
				if srcR.err != nil {
					return converterArtifact{}, fmt.Errorf("read segment %s: %w", listedPath, srcR.err)
				}
				return converterArtifact{}, permanentErr(FailureClassReassemblyInvalid, fmt.Errorf("corrupt gzip trailer %s: %w", listedPath, gzCloseErr))
			}
			if rcCloseErr != nil {
				_ = outFile.Close()
				_ = os.Remove(outPath)
				return converterArtifact{}, fmt.Errorf("close segment %s: %w", listedPath, rcCloseErr)
			}

			if n != wantLen {
				_ = outFile.Close()
				_ = os.Remove(outPath)
				return converterArtifact{}, permanentErr(FailureClassReassemblyInvalid, fmt.Errorf("segment %s raw length mismatch: got %d, manifest says %d", listedPath, n, wantLen))
			}
			gotSHA := hex.EncodeToString(h.Sum(nil))
			if !strings.EqualFold(gotSHA, seg.RawSHA256) {
				_ = outFile.Close()
				_ = os.Remove(outPath)
				return converterArtifact{}, permanentErr(FailureClassReassemblyInvalid, fmt.Errorf("segment %s raw_sha256 mismatch: got %s, manifest says %s", listedPath, gotSHA, seg.RawSHA256))
			}
			expectedOffset = seg.ByteEnd
			genDeclaredBytes += wantLen
		}

		if err := outFile.Close(); err != nil {
			_ = os.Remove(outPath)
			return converterArtifact{}, fmt.Errorf("close spool file: %w", err)
		}
		if hasArtifactSize && expectedOffset != wantArtifactSize {
			_ = os.Remove(outPath)
			return converterArtifact{}, permanentErr(FailureClassReassemblyInvalid, fmt.Errorf("artifact %s gen %d reassembled size %d does not match manifest artifact_size %d",
				k.path, k.gen, expectedOffset, wantArtifactSize))
		}
		if isWholeFile && wantArtifactSHA != "" {
			gotWholeSHA := hex.EncodeToString(wholeSHA.Sum(nil))
			if !strings.EqualFold(gotWholeSHA, wantArtifactSHA) {
				_ = os.Remove(outPath)
				return converterArtifact{}, permanentErr(FailureClassReassemblyInvalid, fmt.Errorf("artifact %s gen %d whole-file sha256 mismatch: got %s, manifest says %s",
					k.path, k.gen, gotWholeSHA, wantArtifactSHA))
			}
		}
		// Mark spooled artifact read-only for the converter subprocess (contract v1 §2).
		if err := os.Chmod(outPath, 0o444); err != nil { //winsec:not-protection unix-only sciontool converter spool file read-only guard
			_ = os.Remove(outPath)
			return converterArtifact{}, fmt.Errorf("chmod spool file: %w", err)
		}
		// Charge this generation against the per-run cap only after it passes
		// whole-file verification and is kept, so discarded corrupt generations
		// cannot starve healthy fallbacks.
		totalDeclaredBytes += genDeclaredBytes
		return converterArtifact{
			Key:            k.path,
			Path:           outPath,
			Kind:           artifactKind,
			SnapshotMethod: snapshotMethod,
			Generation:     k.gen,
			Size:           genDeclaredBytes,
			ParsedOffset:   baseOffset,
			EndOffset:      expectedOffset,
			FileOffsetBase: baseOffset,
		}, nil
	}

	type wholeFileCandidate struct {
		grp         preparedGroup
		incomplete  bool
		manifestErr error
	}

	artifacts := make([]converterArtifact, 0, len(groups))
	var stats reassemblyStats
	outIdx := 0
	for _, path := range paths {
		pathKeys := keysByPath[path]
		sort.Slice(pathKeys, func(i, j int) bool {
			return pathKeys[i].gen < pathKeys[j].gen
		})

		var (
			wholeFileCandidates []wholeFileCandidate
			sawWholeFile        bool
			sawJSONL            bool
			latestWholeGen      int
			jsonlGroups         []preparedGroup
		)

		// Iterate newest-to-oldest for whole-file candidate inspection so we
		// evaluate at most K verified generations newest-first and do not count
		// corrupt historical generations beyond K.
		for i := len(pathKeys) - 1; i >= 0; i-- {
			k := pathKeys[i]
			segs := groups[k]
			sort.Slice(segs, func(a, b int) bool {
				return segs[a].Manifest.ByteStart < segs[b].Manifest.ByteStart
			})

			artifactKind := segs[0].Manifest.ArtifactKind
			if artifactKind == "" {
				artifactKind = telemetrycontract.TrajectoryArtifactKindJSONLAppend
			}
			isSnapshot := artifactKind == telemetrycontract.TrajectoryArtifactKindSnapshot
			isExport := artifactKind == telemetrycontract.TrajectoryArtifactKindExport
			isWholeFile := isSnapshot || isExport

			// Validate per-segment artifact_kind agreement for every generation.
			var genKindErr error
			for _, vs := range segs {
				segKind := vs.Manifest.ArtifactKind
				if segKind == "" {
					segKind = telemetrycontract.TrajectoryArtifactKindJSONLAppend
				}
				if segKind != artifactKind {
					genKindErr = permanentErr(FailureClassReassemblyInvalid, fmt.Errorf("segment %s artifact_kind %q disagrees with generation kind %q", vs.ListedPath, segKind, artifactKind))
					break
				}
			}
			if genKindErr != nil {
				if isWholeFile {
					sawWholeFile = true
					if k.gen > latestWholeGen {
						latestWholeGen = k.gen
					}
					wholeFileCandidates = append(wholeFileCandidates, wholeFileCandidate{manifestErr: genKindErr})
					continue
				}
				return nil, stats, genKindErr
			}

			snapshotMethod := segs[0].Manifest.SnapshotMethod
			var (
				wantArtifactSize int64
				hasArtifactSize  bool
				wantArtifactSHA  string
			)
			if isWholeFile {
				sawWholeFile = true
				if k.gen > latestWholeGen {
					latestWholeGen = k.gen
				}
				if segs[0].Manifest.ArtifactSize == nil || *segs[0].Manifest.ArtifactSize < 0 {
					wholeFileCandidates = append(wholeFileCandidates, wholeFileCandidate{
						manifestErr: permanentErr(FailureClassReassemblyInvalid, fmt.Errorf("%s %s gen %d missing valid artifact_size", artifactKind, k.path, k.gen)),
					})
					continue
				}
				if strings.TrimSpace(segs[0].Manifest.ArtifactSHA256) == "" {
					wholeFileCandidates = append(wholeFileCandidates, wholeFileCandidate{
						manifestErr: permanentErr(FailureClassReassemblyInvalid, fmt.Errorf("%s %s gen %d missing required artifact_sha256", artifactKind, k.path, k.gen)),
					})
					continue
				}
				wantArtifactSize = *segs[0].Manifest.ArtifactSize
				hasArtifactSize = true
				wantArtifactSHA = segs[0].Manifest.ArtifactSHA256

				var expectedOffset int64
				complete := len(segs) > 0
				var segMetaErr error
				for _, vs := range segs {
					seg := vs.Manifest
					if seg.SnapshotMethod != snapshotMethod {
						segMetaErr = permanentErr(FailureClassReassemblyInvalid, fmt.Errorf("%s segment %s snapshot_method %q disagrees with %q", artifactKind, vs.ListedPath, seg.SnapshotMethod, snapshotMethod))
						break
					}
					if seg.ArtifactSize == nil || *seg.ArtifactSize != wantArtifactSize {
						segMetaErr = permanentErr(FailureClassReassemblyInvalid, fmt.Errorf("%s segment %s artifact_size disagrees with generation size %d", artifactKind, vs.ListedPath, wantArtifactSize))
						break
					}
					if !strings.EqualFold(seg.ArtifactSHA256, wantArtifactSHA) {
						segMetaErr = permanentErr(FailureClassReassemblyInvalid, fmt.Errorf("%s segment %s artifact_sha256 disagrees with generation sha256", artifactKind, vs.ListedPath))
						break
					}
					if seg.ByteEnd < seg.ByteStart {
						segMetaErr = permanentErr(FailureClassReassemblyInvalid, fmt.Errorf("segment %s has invalid byte range [%d,%d)", vs.ListedPath, seg.ByteStart, seg.ByteEnd))
						break
					}
					if seg.ByteStart != expectedOffset {
						complete = false
					} else {
						expectedOffset = seg.ByteEnd
					}
				}
				if segMetaErr != nil {
					wholeFileCandidates = append(wholeFileCandidates, wholeFileCandidate{manifestErr: segMetaErr})
					continue
				}
				if expectedOffset != wantArtifactSize {
					complete = false
				}
				if !complete {
					wholeFileCandidates = append(wholeFileCandidates, wholeFileCandidate{incomplete: true})
					continue
				}
				wholeFileCandidates = append(wholeFileCandidates, wholeFileCandidate{
					grp: preparedGroup{
						key:              k,
						segs:             segs,
						artifactKind:     artifactKind,
						snapshotMethod:   snapshotMethod,
						isWholeFile:      true,
						wantArtifactSize: wantArtifactSize,
						hasArtifactSize:  hasArtifactSize,
						wantArtifactSHA:  wantArtifactSHA,
					},
				})
			} else {
				sawJSONL = true
				if segs[0].Manifest.ArtifactSize != nil {
					if *segs[0].Manifest.ArtifactSize < 0 {
						return nil, stats, permanentErr(FailureClassReassemblyInvalid, fmt.Errorf("artifact %s gen %d has negative artifact_size %d", k.path, k.gen, *segs[0].Manifest.ArtifactSize))
					}
					wantArtifactSize = *segs[0].Manifest.ArtifactSize
					hasArtifactSize = true
					wantArtifactSHA = segs[0].Manifest.ArtifactSHA256
				}
				jsonlGroups = append(jsonlGroups, preparedGroup{
					key:              k,
					segs:             segs,
					artifactKind:     artifactKind,
					snapshotMethod:   snapshotMethod,
					isWholeFile:      false,
					wantArtifactSize: wantArtifactSize,
					hasArtifactSize:  hasArtifactSize,
					wantArtifactSHA:  wantArtifactSHA,
				})
			}
		}

		if sawWholeFile && sawJSONL {
			return nil, stats, permanentErr(FailureClassReassemblyInvalid, fmt.Errorf("artifact %s mixes whole-file and jsonl_append artifact_kind across generations", path))
		}

		if sawWholeFile {
			// wholeFileCandidates is ordered newest-first (descending Generation).
			// Stop as soon as K verified generations are kept so corrupt
			// historical generations beyond K are neither downloaded nor counted.
			kept := 0
			var firstManifestErr error
			var firstVerifyErr error
			for idx, cand := range wholeFileCandidates {
				if kept >= maxSnapshotGens {
					break
				}
				if cand.incomplete {
					if idx == 0 {
						stats.newestSnapshotGenerationSkipped = true
					}
					continue
				}
				if cand.manifestErr != nil {
					if firstManifestErr == nil {
						firstManifestErr = cand.manifestErr
					}
					stats.skippedCorruptGenerations++
					if idx == 0 {
						stats.newestSnapshotGenerationSkipped = true
					}
					continue
				}
				art, err := reassembleOne(outIdx, cand.grp)
				if err != nil {
					var ce *classifiedRunError
					if errors.As(err, &ce) && ce.kind == FailureKindPermanent && ce.class == FailureClassReassemblyInvalid {
						if firstVerifyErr == nil {
							firstVerifyErr = err
						}
						stats.skippedCorruptGenerations++
						if idx == 0 {
							stats.newestSnapshotGenerationSkipped = true
						}
						continue
					}
					return nil, stats, err
				}
				outIdx++
				kept++
				artifacts = append(artifacts, art)
			}
			if kept == 0 {
				if firstVerifyErr != nil {
					return nil, stats, firstVerifyErr
				}
				if firstManifestErr != nil {
					return nil, stats, firstManifestErr
				}
				return nil, stats, permanentErr(FailureClassReassemblyInvalid, fmt.Errorf("artifact %s has no complete generation (latest gen %d incomplete)", path, latestWholeGen))
			}
		} else {
			// Restore ascending generation order for jsonl_append.
			for i := len(jsonlGroups) - 1; i >= 0; i-- {
				art, err := reassembleOne(outIdx, jsonlGroups[i])
				if err != nil {
					return nil, stats, err
				}
				outIdx++
				artifacts = append(artifacts, art)
			}
		}
	}
	return artifacts, stats, nil
}

func buildTrajectoryURI(baseURI, objPath string) string {
	cleanObj := strings.TrimLeft(objPath, "/")
	if baseURI == "" {
		return cleanObj
	}
	if strings.HasSuffix(baseURI, "://") {
		return baseURI + cleanObj
	}
	return strings.TrimRight(baseURI, "/") + "/" + cleanObj
}

func hashFileSHA256(path string) (string, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", err
	}
	h := sha256.New()
	_, copyErr := io.Copy(h, f)
	closeErr := f.Close()
	if copyErr != nil {
		return "", copyErr
	}
	if closeErr != nil {
		return "", closeErr
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

func openFileReadOnly(path string) (*os.File, error) {
	return os.Open(path)
}

func createPrivateRunDir(baseWorkDir, runID string) (string, error) {
	if baseWorkDir == "" {
		baseWorkDir = os.TempDir()
	}
	if err := os.MkdirAll(baseWorkDir, 0o700); err != nil {
		return "", err
	}
	safe := strings.Map(func(r rune) rune {
		if (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') || r == '-' || r == '_' {
			return r
		}
		return '_'
	}, runID)
	if len(safe) > 32 {
		safe = safe[:32]
	}
	dir, err := os.MkdirTemp(baseWorkDir, "scion-conv-"+safe+"-")
	if err != nil {
		return "", err
	}
	if err := os.Chmod(dir, 0o700); err != nil { //winsec:not-protection unix-only sciontool converter work dir
		_ = os.RemoveAll(dir)
		return "", err
	}
	return dir, nil
}

func makeTreeWritable(root string) error {
	return filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return nil
		}
		if d.Type()&os.ModeSymlink != 0 {
			return nil
		}
		if d.IsDir() {
			_ = os.Chmod(p, 0o700) //winsec:not-protection cleanup permission restore
		} else {
			_ = os.Chmod(p, 0o600) //winsec:not-protection cleanup permission restore
		}
		return nil
	})
}
