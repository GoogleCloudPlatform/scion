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
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/sciontool/trajectory"
	"github.com/GoogleCloudPlatform/scion/pkg/storage"
	"github.com/GoogleCloudPlatform/scion/pkg/telemetrycontract"
	"github.com/GoogleCloudPlatform/scion/pkg/trajectory/atif/v1_8"
	"github.com/GoogleCloudPlatform/scion/pkg/trajectory/l1"
)

const (
	// DefaultMaxUsageRecordsPerChunk is the maximum number of usage_records
	// rows per chunk file (contract-v3 §C: <= 50k rows).
	DefaultMaxUsageRecordsPerChunk = 50_000

	// normalizerInterfaceVersion is the stdin/stdout protocol version (v1 §2).
	normalizerInterfaceVersion = 1

	// maxNormalizerStateBytes caps the serialized opaque state object (1 MiB).
	maxNormalizerStateBytes = 1 << 20

	// maxATIFAccumulationBytes caps per-session spooled ATIF steps (64 MiB).
	// Exceeding this cap degrades only that session to an index-only entry
	// (atif_object: null) so Tier A usage_records are never lost.
	maxATIFAccumulationBytes = 64 << 20

	// MaxSessionIDBytes caps raw session_id length (contract-v3 §F). Longer
	// values are deterministically hashed to "h:<sha256-32-hex>" at the parse
	// boundary so attacker-controlled IDs cannot bypass memory budgets.
	MaxSessionIDBytes = 256

	// DefaultMaxSessionsPerRun caps full ATIF-emitting sessions per run
	// (contract-v3 §F). Sessions beyond this cap degrade immediately to
	// index-only entries with a counted reason.
	DefaultMaxSessionsPerRun = 10_000

	// maxErrorSnippetBytes caps stored first_error strings per session/run.
	maxErrorSnippetBytes = 256

	// estimatedBytesPerDedupeEntry is the conservative per-request parent
	// memory cost of seenDedupeKeys (map[[16]byte]struct{}): 16-byte truncated
	// SHA-256 key + SwissTable control byte + load-factor/growth slack (~19.4 B
	// steady-state, ~32 B worst-case right after 2x table growth). At the
	// default 128 MiB per-run memory budget this bounds a single run to
	// ~4.19M unique usage records before marking the run failed.
	estimatedBytesPerDedupeEntry = 32

	// sessionStructOverheadBytes is the fixed struct/map overhead charged per
	// session in addition to exact attacker-controlled string/extra byte sizes.
	sessionStructOverheadBytes = 256

	// sessionErrorOverheadBytes is the fixed struct/map overhead charged per
	// sessionErrors entry in addition to exact key and first_error byte sizes.
	sessionErrorOverheadBytes = 64

	// maxOpenStepWriters caps simultaneously open ATIF step spool file
	// descriptors per run to avoid hitting ulimit -n while keeping I/O fast.
	maxOpenStepWriters = 8
)

// atifValidationError distinguishes ATIF schema-validation failures (which
// degrade only that session to index-only) from local I/O errors during ATIF
// assembly (which must fail the run as transient so a complete release is
// never published with a degraded session due to ENOSPC/I/O).
type atifValidationError struct {
	err error
}

func (e *atifValidationError) Error() string { return e.err.Error() }
func (e *atifValidationError) Unwrap() error { return e.err }

// normalizeSessionID enforces contract-v3 §F's 256-byte cap on session_id by
// hashing longer values deterministically to "h:<32-hex-sha256-prefix>".
func normalizeSessionID(id string) string {
	if len(id) <= MaxSessionIDBytes {
		return id
	}
	sum := sha256.Sum256([]byte(id))
	return "h:" + hex.EncodeToString(sum[:16])
}

func truncateErrorSnippet(s string) string {
	if len(s) <= maxErrorSnippetBytes {
		return s
	}
	return s[:maxErrorSnippetBytes]
}

// converterRequest matches contract v1 §2 stdin JSON protocol.
type converterRequest struct {
	InterfaceVersion int                 `json:"interface_version"`
	Harness          string              `json:"harness"`
	HarnessVersion   string              `json:"harness_version"`
	ParserVersion    string              `json:"parser_version"`
	Mode             string              `json:"mode"`
	Run              converterRunInfo    `json:"run"`
	Artifacts        []converterArtifact `json:"artifacts"`
	State            map[string]any      `json:"state"`
}

type converterRunInfo struct {
	RunID   string `json:"run_id"`
	AgentID string `json:"agent_id"`
}

type converterArtifact struct {
	Key            string `json:"key"`
	Path           string `json:"path"`
	Kind           string `json:"kind"`
	Generation     int    `json:"generation"`
	ParsedOffset   int64  `json:"parsed_offset"`
	EndOffset      int64  `json:"end_offset"`
	FileOffsetBase int64  `json:"file_offset_base"`
}

type parsedOutput struct {
	usageSpoolPath       string
	usageRecordCount     int
	sessions             map[string]*sessionAccum
	sessionErrors        map[string]*telemetrycontract.ParseErrorSummary
	strippedDims         int
	droppedLines         int
	firstDropErr         string
	duplicateUsageMerged int
}

type sessionAccum struct {
	meta             telemetrycontract.SessionMeta
	hasMeta          bool
	stepsFile        string
	stepsBytes       int64
	stepCount        int
	droppedStepCount int
	atifDegraded     bool
	prevStepID       int
	promptSum        int64
	compSum          int64
	cachedSum        int64
	costSum          float64
	hasCost          bool
}

func (sa *sessionAccum) shouldEmitATIF() bool {
	return sa.stepCount > 0 && sa.droppedStepCount == 0 && !sa.atifDegraded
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
	artifacts, err := reassembleSegments(ctx, store, snap.Segments, spoolDir)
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

	// 2. Run converter subprocess under sandbox executor with incremental
	// streaming stdout parsing. Recover panics inside the OnStdoutLine
	// goroutine so validator panics never crash the worker process.
	req := converterRequest{
		InterfaceVersion: normalizerInterfaceVersion,
		Harness:          snap.Harness,
		HarnessVersion:   attr.HarnessVersion,
		ParserVersion:    parserVersion,
		Mode:             telemetrycontract.TrajectoryCapturePolicyFull,
		Run: converterRunInfo{
			RunID:   snap.Key.RunID,
			AgentID: snap.Key.AgentID,
		},
		Artifacts: artifacts,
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
	streamParser.onLineHook = cfg.onStdoutLineHook

	var extraEnv map[string]string
	if cfg.goMemLimit != "" {
		extraEnv = map[string]string{"GOMEMLIMIT": cfg.goMemLimit}
	}

	safeOnStdoutLine := func(b []byte) (lineErr error) {
		defer func() {
			if r := recover(); r != nil {
				lineErr = permanentErr(FailureClassPanic, fmt.Errorf("panic while processing converter output: %v", r))
			}
		}()
		return streamParser.ProcessLine(b)
	}

	execRes, err := executor.Execute(ctx, trajectory.NormalizeExecRequest{
		Command:             cmdArgs,
		Input:               reqBytes,
		Limits:              cfg.limits,
		Timeout:             cfg.timeout,
		ExtraEnv:            extraEnv,
		MaxStdoutTotalBytes: cfg.maxStdoutBytes,
		OnStdoutLine:        safeOnStdoutLine,
	})
	if err != nil {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return outcome, FailureKindFatalCancel, "", ctxErr
		}
		outcome.Status = RunStatusParseFailed
		outcome.Error = fmt.Sprintf("execute converter: %v", err)
		// Unclassified errors (e.g. local spool ENOSPC or fork EAGAIN/ENOMEM)
		// remain FailureKindTransient per contract-v3 §F.
		fk, fc := classifyRunFailure(err)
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
	outcome.DroppedLines = parsed.droppedLines
	outcome.FirstDropError = parsed.firstDropErr
	outcome.StrippedDimensions = parsed.strippedDims
	outcome.DuplicateUsageMerged = parsed.duplicateUsageMerged

	// 3. Order sessions deterministically and precompute ATIF paths/URIs for
	// sessions that will emit an ATIF object (zero-step sessions, sessions
	// over the per-run cap, sessions with dropped ATIF steps, and sessions
	// colliding on session_key degrade to index-only entries without losing
	// Tier A usage_records).
	orderedSessions := orderSessions(parsed.sessions, snap.Harness, attr.HarnessVersion)
	sessionURIByID := make(map[string]string, len(orderedSessions))
	atifPathByID := make(map[string]string, len(orderedSessions))
	usedSessionKeys := make(map[string]struct{}, len(orderedSessions))
	for _, sa := range orderedSessions {
		if !sa.shouldEmitATIF() {
			continue
		}
		sk := l1.SessionKey(sa.meta.NativeRelativePath)
		if _, dupKey := usedSessionKeys[sk]; dupKey {
			// Degrade colliding session to index-only rather than failing the
			// run with a HashConflictError on the shared ATIF object path.
			streamParser.addSessionErrors(sa.meta.SessionID, 1, "session_key collision")
			sa.atifDegraded = true
			sa.droppedStepCount++
			continue
		}
		usedSessionKeys[sk] = struct{}{}
		objPath := l1.ATIFObjectPath(
			cfg.hubID,
			snap.Key.ProjectID,
			snap.Key.AgentID,
			snap.Key.RunID,
			sk,
			parserVersion,
			snap.InventorySeq,
			telemetrycontract.ATIFFileFormatJSON,
			telemetrycontract.TrajectoryContentEncodingGzip,
		)
		atifPathByID[sa.meta.SessionID] = objPath
		sessionURIByID[sa.meta.SessionID] = buildTrajectoryURI(cfg.baseURI, objPath)
	}

	// 4. Stream-build and validate all eligible ATIF objects to disk before
	// writing anything to storage.
	type preparedSession struct {
		session *sessionAccum
		objPath string // empty for zero-step or degraded sessions
		gzPath  string // empty for zero-step or degraded sessions
	}
	atifOutDir := filepath.Join(runDir, "atif-out")
	if err := os.MkdirAll(atifOutDir, 0o700); err != nil {
		outcome.Status = RunStatusParseFailed
		outcome.Error = fmt.Sprintf("create atif out dir: %v", err)
		return outcome, FailureKindTransient, "", nil
	}
	preparedSessions := make([]preparedSession, 0, len(orderedSessions))
	for i, sa := range orderedSessions {
		if !sa.shouldEmitATIF() {
			preparedSessions = append(preparedSessions, preparedSession{session: sa})
			continue
		}
		outFile := filepath.Join(atifOutDir, fmt.Sprintf("%04d.atif.json.gz", i))
		if err := buildAndValidateATIFToFile(sa, attr, parserVersion, outFile); err != nil {
			_ = os.Remove(outFile)
			var valErr *atifValidationError
			if !errors.As(err, &valErr) {
				// Local I/O error (e.g. ENOSPC) while building ATIF must NEVER
				// complete a release with a degraded session; abort as transient.
				outcome.Status = RunStatusParseFailed
				outcome.Error = fmt.Sprintf("build ATIF for session %s: %v", sa.meta.SessionID, err)
				return outcome, FailureKindTransient, "", nil
			}
			// Schema validation failure: degrade ONLY this session to an
			// index-only entry rather than losing the run's Tier A usage records.
			streamParser.addSessionErrors(sa.meta.SessionID, 1, fmt.Sprintf("ATIF validation failed: %v", err))
			sa.atifDegraded = true
			sa.droppedStepCount++
			delete(sessionURIByID, sa.meta.SessionID)
			delete(atifPathByID, sa.meta.SessionID)
			preparedSessions = append(preparedSessions, preparedSession{session: sa})
			continue
		}
		preparedSessions = append(preparedSessions, preparedSession{
			session: sa,
			objPath: atifPathByID[sa.meta.SessionID],
			gzPath:  outFile,
		})
	}

	// 5. Write order (contract-v3 §C):
	//    (a) usage_records chunks (streamed from disk spool -> gzip temp file -> storage)
	//    (b) run_inventory (streamed to temp file -> storage, final=true in Phase 1)
	//    (c) ATIF objects (non-empty, non-degraded sessions only)
	//    (d) completion marker last (streamed to temp file -> storage, no converter_version)
	var objectsWritten int
	var objectsVerified int

	maxPerChunk := cfg.maxRowsPerChunk
	if maxPerChunk <= 0 {
		maxPerChunk = DefaultMaxUsageRecordsPerChunk
	}
	wCount, vCount, streamErr := streamUsageChunksAndInventory(
		ctx, store, cfg, snap, parserVersion, attr, sessionURIByID,
		parsed.usageSpoolPath, runDir, maxPerChunk,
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
	outcome.UsageRecordCount = parsed.usageRecordCount

	// (c) ATIF objects streamed from disk (skipped for zero-step or degraded sessions),
	// while streaming the session index entries straight to a temp file so we
	// never hold or json.Marshal the full sessions array in memory (contract-v3 §F).
	markerFilePath := filepath.Join(runDir, "sessions-index.json")
	markerFile, err := os.OpenFile(markerFilePath, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o600)
	if err != nil {
		outcome.Status = RunStatusParseFailed
		outcome.Error = fmt.Sprintf("create session index temp file: %v", err)
		return outcome, FailureKindTransient, "", nil
	}
	markerClosed := false
	defer func() {
		if !markerClosed {
			_ = markerFile.Close()
		}
		_ = os.Remove(markerFilePath)
	}()
	markerBuf := bufio.NewWriterSize(markerFile, 64*1024)
	if err := writeSessionIndexHeader(markerBuf, snap.Key.RunID, parserVersion, snap.InventorySeq); err != nil {
		outcome.Status = RunStatusParseFailed
		outcome.Error = fmt.Sprintf("write session index header: %v", err)
		return outcome, FailureKindTransient, "", nil
	}

	for idx, ps := range preparedSessions {
		if err := ctx.Err(); err != nil {
			return outcome, FailureKindFatalCancel, "", err
		}
		var atifObjPtr *string
		stepCount := ps.session.stepCount
		if ps.objPath != "" {
			w, _, err := WriteFileIfAbsentVerify(ctx, store, ps.objPath, ps.gzPath, "application/gzip")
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
			p := ps.objPath
			atifObjPtr = &p
		} else {
			stepCount = 0
		}

		var errCount int
		var firstErr string
		if pe := parsed.sessionErrors[ps.session.meta.SessionID]; pe != nil {
			errCount = pe.Count
			firstErr = pe.FirstError
		}
		normStatus := telemetrycontract.NormalizeStatusOK
		if ps.objPath == "" && (errCount > 0 || ps.session.droppedStepCount > 0) {
			normStatus = telemetrycontract.NormalizeStatusParseFailed
		}
		entry := l1.SessionIndexEntry{
			SessionID:          ps.session.meta.SessionID,
			NativeRelativePath: ps.session.meta.NativeRelativePath,
			IsSubagent:         ps.session.meta.IsSubagent,
			ParentSessionID:    ps.session.meta.ParentSessionID,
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

	// (d) Finish spooled completion marker and upload LAST (no converter_version
	// or wall-clock fields per contract-v3 §F).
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
	markerClosed = true
	if err := markerFile.Close(); err != nil {
		outcome.Status = RunStatusParseFailed
		outcome.Error = fmt.Sprintf("close session index: %v", err)
		return outcome, FailureKindTransient, "", nil
	}

	markerPath := l1.CompletionMarkerObjectPath(
		cfg.hubID, snap.Key.ProjectID, snap.Key.AgentID, snap.Key.RunID,
		parserVersion, snap.InventorySeq,
	)
	w, _, err := WriteFileIfAbsentVerify(ctx, store, markerPath, markerFilePath, "application/json")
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

func writeSessionIndexHeader(w *bufio.Writer, runID, parserVersion string, inventorySeq int) error {
	runIDJSON, err := json.Marshal(runID)
	if err != nil {
		return err
	}
	pvJSON, err := json.Marshal(parserVersion)
	if err != nil {
		return err
	}
	atifVerJSON, err := json.Marshal(telemetrycontract.ATIFSchemaVersionV18)
	if err != nil {
		return err
	}
	fileFmtJSON, err := json.Marshal(telemetrycontract.ATIFFileFormatJSON)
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
	if parsed.droppedLines > 0 {
		if _, err := fmt.Fprintf(w, `,"dropped_lines":%d`, parsed.droppedLines); err != nil {
			return err
		}
	}
	if parsed.firstDropErr != "" {
		b, err := json.Marshal(parsed.firstDropErr)
		if err != nil {
			return err
		}
		if _, err := fmt.Fprintf(w, `,"first_drop_error":%s`, b); err != nil {
			return err
		}
	}
	if parsed.strippedDims > 0 {
		if _, err := fmt.Fprintf(w, `,"stripped_dimensions":%d`, parsed.strippedDims); err != nil {
			return err
		}
	}
	if parsed.duplicateUsageMerged > 0 {
		if _, err := fmt.Fprintf(w, `,"duplicate_usage_merged":%d`, parsed.duplicateUsageMerged); err != nil {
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
	usageSpoolPath string,
	runDir string,
	maxPerChunk int,
) (objectsWritten int, objectsVerified int, err error) {
	invFilePath := filepath.Join(runDir, "run_inventory.json")
	invFile, err := os.OpenFile(invFilePath, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o600)
	if err != nil {
		return 0, 0, fmt.Errorf("create run_inventory temp file: %w", err)
	}
	invClosed := false
	defer func() {
		if !invClosed {
			_ = invFile.Close()
		}
		_ = os.Remove(invFilePath)
	}()

	invBuf := bufio.NewWriterSize(invFile, 64*1024)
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

	spoolFile, err := os.Open(usageSpoolPath)
	if err != nil {
		return 0, 0, fmt.Errorf("open usage spool: %w", err)
	}
	defer func() { _ = spoolFile.Close() }()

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
		chunkBuf      *bufio.Writer
		chunkGZ       *gzip.Writer
		chunkRows     int
	)

	openChunk := func() error {
		chunkID = l1.ChunkID(snap.Key.RunID, parserVersion, snap.InventorySeq, ordinal)
		chunkFilePath = filepath.Join(chunkDir, fmt.Sprintf("chunk-%06d.jsonl.gz", ordinal))
		f, oErr := os.OpenFile(chunkFilePath, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o600)
		if oErr != nil {
			return fmt.Errorf("create usage chunk temp file: %w", oErr)
		}
		chunkFile = f
		chunkBuf = bufio.NewWriterSize(f, 64*1024)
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
		chunkBuf = nil
	}

	flushChunk := func() error {
		if chunkFile == nil {
			return nil
		}
		gzErr := chunkGZ.Close()
		bufErr := chunkBuf.Flush()
		closeErr := chunkFile.Close()
		pathToUpload := chunkFilePath
		cid := chunkID
		rows := chunkRows
		chunkGZ = nil
		chunkBuf = nil
		chunkFile = nil
		chunkFilePath = ""
		defer func() { _ = os.Remove(pathToUpload) }()

		if gzErr != nil {
			return fmt.Errorf("close gzip usage chunk %d: %w", ordinal, gzErr)
		}
		if bufErr != nil {
			return fmt.Errorf("flush usage chunk %d: %w", ordinal, bufErr)
		}
		if closeErr != nil {
			return fmt.Errorf("close usage chunk %d: %w", ordinal, closeErr)
		}

		chunkObjPath := l1.UsageRecordsObjectPath(
			cfg.hubID, snap.DT, snap.Key.ProjectID, snap.Key.AgentID, snap.Key.RunID,
			parserVersion, snap.InventorySeq, cid,
		)
		written, sha, upErr := WriteFileIfAbsentVerify(ctx, store, chunkObjPath, pathToUpload, "application/gzip")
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

	// Finish and upload run_inventory (final=true in Phase 1 per contract-v3 §C).
	if _, err := invBuf.WriteString(`],"final":true}`); err != nil {
		return objectsWritten, objectsVerified, fmt.Errorf("write run_inventory footer: %w", err)
	}
	if err := invBuf.Flush(); err != nil {
		return objectsWritten, objectsVerified, fmt.Errorf("flush run_inventory: %w", err)
	}
	invClosed = true
	if err := invFile.Close(); err != nil {
		return objectsWritten, objectsVerified, fmt.Errorf("close run_inventory: %w", err)
	}

	invPath := l1.RunInventoryObjectPath(
		cfg.hubID, snap.DT, snap.Key.ProjectID, snap.Key.AgentID, snap.Key.RunID,
		parserVersion, snap.InventorySeq,
	)
	written, _, err := WriteFileIfAbsentVerify(ctx, store, invPath, invFilePath, "application/json")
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
// checks contiguity starting at byte_start=0, enforces per-segment and per-run
// raw byte budgets, downloads strictly from the authoritative listed path,
// streams each decompressed segment through io.LimitReader(gz, wantLen+1) to
// prevent decompression bombs, and verifies exact length and non-empty raw_sha256.
func reassembleSegments(
	ctx context.Context,
	store storage.Storage,
	segments []VerifiedSegment,
	spoolDir string,
) ([]converterArtifact, error) {
	type fileGenKey struct {
		path string
		gen  int
	}
	groups := make(map[fileGenKey][]VerifiedSegment)
	var keys []fileGenKey
	for _, vs := range segments {
		k := fileGenKey{path: vs.Manifest.NativeRelativePath, gen: vs.Manifest.Generation}
		if _, ok := groups[k]; !ok {
			keys = append(keys, k)
		}
		groups[k] = append(groups[k], vs)
	}
	sort.Slice(keys, func(i, j int) bool {
		if keys[i].path != keys[j].path {
			return keys[i].path < keys[j].path
		}
		return keys[i].gen < keys[j].gen
	})

	var totalDeclaredBytes int64
	artifacts := make([]converterArtifact, 0, len(keys))
	for idx, k := range keys {
		segs := groups[k]
		sort.Slice(segs, func(i, j int) bool {
			return segs[i].Manifest.ByteStart < segs[j].Manifest.ByteStart
		})

		outPath := filepath.Join(spoolDir, fmt.Sprintf("%04d.raw", idx))
		outFile, err := os.OpenFile(outPath, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o600)
		if err != nil {
			return nil, fmt.Errorf("create spool file: %w", err)
		}

		var expectedOffset int64
		artifactKind := segs[0].Manifest.ArtifactKind
		if artifactKind == "" {
			artifactKind = telemetrycontract.TrajectoryArtifactKindJSONLAppend
		}

		for _, vs := range segs {
			if err := ctx.Err(); err != nil {
				_ = outFile.Close()
				return nil, err
			}
			seg := vs.Manifest
			listedPath := vs.ListedPath
			if seg.ByteEnd < seg.ByteStart {
				_ = outFile.Close()
				return nil, permanentErr(FailureClassReassemblyInvalid, fmt.Errorf("segment %s has invalid byte range [%d,%d)", listedPath, seg.ByteStart, seg.ByteEnd))
			}
			if seg.ByteStart != expectedOffset {
				_ = outFile.Close()
				return nil, permanentErr(FailureClassReassemblyInvalid, fmt.Errorf("segment contiguity error for %s gen %d: got byte_start=%d, want %d",
					k.path, k.gen, seg.ByteStart, expectedOffset))
			}
			if strings.TrimSpace(seg.RawSHA256) == "" {
				_ = outFile.Close()
				return nil, permanentErr(FailureClassReassemblyInvalid, fmt.Errorf("segment %s missing required raw_sha256", listedPath))
			}
			wantLen := seg.ByteEnd - seg.ByteStart
			if wantLen > telemetrycontract.DefaultTrajectoryMaxSegmentRawBytes {
				_ = outFile.Close()
				return nil, permanentErr(FailureClassReassemblyInvalid, fmt.Errorf("segment %s declared raw length %d exceeds per-segment cap %d",
					listedPath, wantLen, telemetrycontract.DefaultTrajectoryMaxSegmentRawBytes))
			}
			totalDeclaredBytes += wantLen
			if totalDeclaredBytes > telemetrycontract.DefaultTrajectoryMaxRunRawBytes {
				_ = outFile.Close()
				return nil, permanentErr(FailureClassReassemblyInvalid, fmt.Errorf("run declared raw size %d exceeds per-run cap %d",
					totalDeclaredBytes, telemetrycontract.DefaultTrajectoryMaxRunRawBytes))
			}

			// Always read from the authoritative listedPath, never trusting
			// the manifest's object_path field.
			rc, _, dlErr := store.Download(ctx, listedPath)
			if dlErr != nil {
				_ = outFile.Close()
				if IsStorageAuthError(dlErr) {
					return nil, &fatalStorageAuthError{err: fmt.Errorf("download segment %s: %w", listedPath, dlErr)}
				}
				return nil, fmt.Errorf("download segment %s: %w", listedPath, dlErr)
			}

			srcR := &sourceTrackingReader{r: rc}
			gz, err := gzip.NewReader(srcR)
			if err != nil {
				_ = rc.Close()
				_ = outFile.Close()
				if srcR.err != nil {
					if IsStorageAuthError(srcR.err) {
						return nil, &fatalStorageAuthError{err: fmt.Errorf("read segment %s: %w", listedPath, srcR.err)}
					}
					// Source read error (e.g. mid-stream 503/reset) is transient.
					return nil, fmt.Errorf("read segment %s: %w", listedPath, srcR.err)
				}
				return nil, permanentErr(FailureClassReassemblyInvalid, fmt.Errorf("corrupt gzip segment %s: %w", listedPath, err))
			}

			h := sha256.New()
			dstW := &spoolTrackingWriter{w: outFile}
			// Bound decompression to wantLen+1 bytes (contract-v3 §E) so an
			// agent-uploaded gzip bomb cannot fill disk or OOM the job.
			n, copyErr := io.Copy(io.MultiWriter(dstW, h), io.LimitReader(gz, wantLen+1))
			if srcR.err != nil {
				_ = gz.Close()
				_ = rc.Close()
				_ = outFile.Close()
				if IsStorageAuthError(srcR.err) {
					return nil, &fatalStorageAuthError{err: fmt.Errorf("read segment %s: %w", listedPath, srcR.err)}
				}
				// Mid-body storage read error is transient (never poisons the run).
				return nil, fmt.Errorf("read segment %s: %w", listedPath, srcR.err)
			}
			if dstW.err != nil {
				_ = gz.Close()
				_ = rc.Close()
				_ = outFile.Close()
				// Local work-dir spool write error (e.g. ENOSPC) is transient.
				return nil, fmt.Errorf("write spool segment %s: %w", listedPath, dstW.err)
			}
			if n > wantLen {
				_ = gz.Close()
				_ = rc.Close()
				_ = outFile.Close()
				return nil, permanentErr(FailureClassReassemblyInvalid, fmt.Errorf("segment %s decompressed size exceeds declared length %d", listedPath, wantLen))
			}
			gzCloseErr := gz.Close()
			rcCloseErr := rc.Close()
			if copyErr != nil {
				_ = outFile.Close()
				if srcR.err != nil {
					return nil, fmt.Errorf("read segment %s: %w", listedPath, srcR.err)
				}
				if dstW.err != nil {
					return nil, fmt.Errorf("write spool segment %s: %w", listedPath, dstW.err)
				}
				return nil, permanentErr(FailureClassReassemblyInvalid, fmt.Errorf("decompress segment %s: %w", listedPath, copyErr))
			}
			if gzCloseErr != nil {
				_ = outFile.Close()
				if srcR.err != nil {
					return nil, fmt.Errorf("read segment %s: %w", listedPath, srcR.err)
				}
				return nil, permanentErr(FailureClassReassemblyInvalid, fmt.Errorf("corrupt gzip trailer %s: %w", listedPath, gzCloseErr))
			}
			if rcCloseErr != nil {
				_ = outFile.Close()
				return nil, fmt.Errorf("close segment %s: %w", listedPath, rcCloseErr)
			}

			if n != wantLen {
				_ = outFile.Close()
				return nil, permanentErr(FailureClassReassemblyInvalid, fmt.Errorf("segment %s raw length mismatch: got %d, manifest says %d", listedPath, n, wantLen))
			}
			gotSHA := hex.EncodeToString(h.Sum(nil))
			if !strings.EqualFold(gotSHA, seg.RawSHA256) {
				_ = outFile.Close()
				return nil, permanentErr(FailureClassReassemblyInvalid, fmt.Errorf("segment %s raw_sha256 mismatch: got %s, manifest says %s", listedPath, gotSHA, seg.RawSHA256))
			}
			expectedOffset = seg.ByteEnd
		}

		if err := outFile.Close(); err != nil {
			return nil, fmt.Errorf("close spool file: %w", err)
		}
		// Mark spooled artifact read-only for the converter subprocess (contract v1 §2).
		if err := os.Chmod(outPath, 0o444); err != nil { //winsec:not-protection unix-only sciontool converter spool file read-only guard
			return nil, fmt.Errorf("chmod spool file: %w", err)
		}

		artifacts = append(artifacts, converterArtifact{
			Key:            k.path,
			Path:           outPath,
			Kind:           artifactKind,
			Generation:     k.gen,
			ParsedOffset:   0,
			EndOffset:      expectedOffset,
			FileOffsetBase: 0,
		})
	}
	return artifacts, nil
}

type openStepWriter struct {
	file *os.File
	buf  *bufio.Writer
}

// outputStreamParser parses converter JSONL stdout incrementally via
// OnStdoutLine without holding a run's usage records or ATIF steps in memory.
// Validated usage records are spooled straight to usageSpoolPath while
// deduplication tracks only a 16-byte truncated SHA-256 per unique dedupe_key.
type outputStreamParser struct {
	harness           string
	stepsDir          string
	usageSpoolPath    string
	usageSpoolFile    *os.File
	usageSpoolWriter  *bufio.Writer
	out               *parsedOutput
	seenDedupeKeys    map[[16]byte]struct{}
	stepWriters       map[string]*openStepWriter
	stepWriterOrder   []string
	maxRunMemoryBytes int64
	maxATIFBytes      int64
	maxSessionsPerRun int
	trackedBytes      int64
	sawParsedOffsets  bool
	sawState          bool
	stepFileCounter   int
	linesSeen         int
	closed            bool
	onLineHook        func([]byte) error
}

func newOutputStreamParser(harness, stepsDir, usageSpoolPath string, maxRunMemoryBytes, maxATIFBytes int64, maxSessionsPerRun int) (*outputStreamParser, error) {
	f, err := os.OpenFile(usageSpoolPath, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o600)
	if err != nil {
		return nil, fmt.Errorf("create usage spool: %w", err)
	}
	if maxATIFBytes <= 0 {
		maxATIFBytes = maxATIFAccumulationBytes
	}
	if maxSessionsPerRun <= 0 {
		maxSessionsPerRun = DefaultMaxSessionsPerRun
	}
	return &outputStreamParser{
		harness:          harness,
		stepsDir:         stepsDir,
		usageSpoolPath:   usageSpoolPath,
		usageSpoolFile:   f,
		usageSpoolWriter: bufio.NewWriterSize(f, 64*1024),
		out: &parsedOutput{
			usageSpoolPath: usageSpoolPath,
			sessions:       make(map[string]*sessionAccum),
			sessionErrors:  make(map[string]*telemetrycontract.ParseErrorSummary),
		},
		seenDedupeKeys:    make(map[[16]byte]struct{}),
		stepWriters:       make(map[string]*openStepWriter, maxOpenStepWriters),
		maxRunMemoryBytes: maxRunMemoryBytes,
		maxATIFBytes:      maxATIFBytes,
		maxSessionsPerRun: maxSessionsPerRun,
	}, nil
}

func dedupeKeyHash(dedupeKey string) [16]byte {
	sum := sha256.Sum256([]byte(dedupeKey))
	var out [16]byte
	copy(out[:], sum[:16])
	return out
}

func (p *outputStreamParser) chargeMemory(additional int64) error {
	if additional <= 0 {
		return nil
	}
	if p.maxRunMemoryBytes > 0 && p.trackedBytes+additional > p.maxRunMemoryBytes {
		return attemptErr(FailureClassBudgetExceeded, fmt.Errorf("per-run memory budget exceeded (%d bytes limit; %d tracked, %d usage records, %d sessions)",
			p.maxRunMemoryBytes, p.trackedBytes+additional, len(p.seenDedupeKeys), len(p.out.sessions)))
	}
	p.trackedBytes += additional
	return nil
}

func (p *outputStreamParser) Close() error {
	if p.closed {
		return nil
	}
	p.closed = true
	var firstErr error
	if p.usageSpoolWriter != nil {
		if err := p.usageSpoolWriter.Flush(); err != nil && firstErr == nil {
			firstErr = err
		}
		p.usageSpoolWriter = nil
	}
	if p.usageSpoolFile != nil {
		if err := p.usageSpoolFile.Close(); err != nil && firstErr == nil {
			firstErr = err
		}
		p.usageSpoolFile = nil
	}
	for id, w := range p.stepWriters {
		if err := w.buf.Flush(); err != nil && firstErr == nil {
			firstErr = err
		}
		if err := w.file.Close(); err != nil && firstErr == nil {
			firstErr = err
		}
		delete(p.stepWriters, id)
	}
	p.stepWriterOrder = nil
	return firstErr
}

func (p *outputStreamParser) writeStepLine(sessionID, stepsFile string, line []byte) error {
	w, ok := p.stepWriters[sessionID]
	if !ok {
		if len(p.stepWriters) >= maxOpenStepWriters && len(p.stepWriterOrder) > 0 {
			evictID := p.stepWriterOrder[0]
			p.stepWriterOrder = p.stepWriterOrder[1:]
			if ew, exists := p.stepWriters[evictID]; exists {
				fErr := ew.buf.Flush()
				cErr := ew.file.Close()
				delete(p.stepWriters, evictID)
				if fErr != nil {
					return fErr
				}
				if cErr != nil {
					return cErr
				}
			}
		}
		f, err := os.OpenFile(stepsFile, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
		if err != nil {
			return err
		}
		w = &openStepWriter{file: f, buf: bufio.NewWriterSize(f, 64*1024)}
		p.stepWriters[sessionID] = w
		p.stepWriterOrder = append(p.stepWriterOrder, sessionID)
	}
	if _, err := w.buf.Write(line); err != nil {
		return err
	}
	return w.buf.WriteByte('\n')
}

func (p *outputStreamParser) closeAndRemoveStepWriter(sessionID, stepsFile string) {
	if w, ok := p.stepWriters[sessionID]; ok {
		_ = w.buf.Flush()
		_ = w.file.Close()
		delete(p.stepWriters, sessionID)
		for i, id := range p.stepWriterOrder {
			if id == sessionID {
				p.stepWriterOrder = append(p.stepWriterOrder[:i], p.stepWriterOrder[i+1:]...)
				break
			}
		}
	}
	if stepsFile != "" {
		_ = os.Remove(stepsFile)
	}
}

func (p *outputStreamParser) getSession(rawSessionID string) (*sessionAccum, error) {
	sessionID := normalizeSessionID(rawSessionID)
	sa, ok := p.out.sessions[sessionID]
	if !ok {
		overCap := p.maxSessionsPerRun > 0 && len(p.out.sessions) >= p.maxSessionsPerRun
		stepsFile := ""
		if !overCap {
			p.stepFileCounter++
			stepsFile = filepath.Join(p.stepsDir, fmt.Sprintf("sess-%04d.jsonl", p.stepFileCounter))
		}
		// Charge fixed struct overhead plus exact attacker-controlled key/path lengths
		// (using only the deterministic basename of stepsFile so budget accounting
		// does not depend on random temp-dir path length).
		cost := sessionStructOverheadBytes + int64(len(sessionID)) + int64(len(filepath.Base(stepsFile)))
		if err := p.chargeMemory(cost); err != nil {
			return nil, err
		}
		sa = &sessionAccum{
			meta: telemetrycontract.SessionMeta{
				SessionID: sessionID,
			},
			stepsFile: stepsFile,
		}
		p.out.sessions[sessionID] = sa
		if overCap {
			sa.atifDegraded = true
			sa.droppedStepCount++
			if err := p.addSessionErrorsBudgeted(sessionID, 1, fmt.Sprintf("session count exceeds %d per-run cap", p.maxSessionsPerRun)); err != nil {
				return nil, err
			}
		}
	}
	return sa, nil
}

func (p *outputStreamParser) recordLineErr(sessionID, errMsg string) {
	errMsg = truncateErrorSnippet(errMsg)
	p.out.droppedLines++
	if p.out.firstDropErr == "" {
		p.out.firstDropErr = errMsg
	}
	if sessionID == "" {
		return
	}
	p.addSessionErrors(normalizeSessionID(sessionID), 1, errMsg)
}

func (p *outputStreamParser) addSessionErrors(sessionID string, count int, firstErr string) {
	_ = p.addSessionErrorsBudgeted(sessionID, count, firstErr)
}

func (p *outputStreamParser) addSessionErrorsBudgeted(sessionID string, count int, firstErr string) error {
	if count <= 0 || sessionID == "" {
		return nil
	}
	sessionID = normalizeSessionID(sessionID)
	firstErr = truncateErrorSnippet(firstErr)
	pe, ok := p.out.sessionErrors[sessionID]
	if !ok {
		cost := sessionErrorOverheadBytes + int64(len(sessionID)) + int64(len(firstErr))
		if err := p.chargeMemory(cost); err != nil {
			return err
		}
		pe = &telemetrycontract.ParseErrorSummary{}
		p.out.sessionErrors[sessionID] = pe
	} else if pe.FirstError == "" && firstErr != "" {
		if err := p.chargeMemory(int64(len(firstErr))); err != nil {
			return err
		}
	}
	pe.Count += count
	if pe.FirstError == "" && firstErr != "" {
		pe.FirstError = firstErr
	}
	return nil
}

func (p *outputStreamParser) ProcessLine(rawLine []byte) error {
	p.linesSeen++
	if p.onLineHook != nil {
		if err := p.onLineHook(rawLine); err != nil {
			return err
		}
	}
	line := bytes.TrimSpace(rawLine)
	if len(line) == 0 {
		return nil
	}
	if p.sawState {
		return permanentErr(FailureClassProtocolError, fmt.Errorf("protocol error: output line %d appeared after final state line", p.linesSeen))
	}
	if len(line) > telemetrycontract.MaxNormalizerLineBytes {
		return permanentErr(FailureClassProtocolError, fmt.Errorf("protocol error: line %d exceeds %d bytes", p.linesSeen, telemetrycontract.MaxNormalizerLineBytes))
	}

	var env struct {
		Type      string `json:"type"`
		SessionID string `json:"session_id"`
	}
	if err := json.Unmarshal(line, &env); err != nil {
		return permanentErr(FailureClassProtocolError, fmt.Errorf("protocol error: invalid JSON on line %d: %w", p.linesSeen, err))
	}
	normEnvSessionID := normalizeSessionID(env.SessionID)

	switch env.Type {
	case "usage_record":
		rec, stripped, err := telemetrycontract.ValidateUsageRecordLine(line, p.harness)
		p.out.strippedDims += stripped
		if err != nil {
			p.recordLineErr(normEnvSessionID, err.Error())
			return nil
		}
		rec.SessionID = normalizeSessionID(rec.SessionID)
		key := dedupeKeyHash(rec.DedupeKey)
		if _, dup := p.seenDedupeKeys[key]; dup {
			// Contract-v3 §E: converters guarantee run-wide dedupe_key
			// uniqueness; duplicates are skipped and counted in stats.
			p.out.duplicateUsageMerged++
			return nil
		}
		if err := p.chargeMemory(estimatedBytesPerDedupeEntry); err != nil {
			return err
		}
		p.seenDedupeKeys[key] = struct{}{}
		recBytes, err := json.Marshal(rec)
		if err != nil {
			return fmt.Errorf("marshal usage_record for spool: %w", err)
		}
		if _, err := p.usageSpoolWriter.Write(recBytes); err != nil {
			return fmt.Errorf("spool usage_record: %w", err)
		}
		if err := p.usageSpoolWriter.WriteByte('\n'); err != nil {
			return fmt.Errorf("spool usage_record newline: %w", err)
		}
		p.out.usageRecordCount++

	case "atif_step":
		if sa, ok := p.out.sessions[normEnvSessionID]; ok && sa.atifDegraded {
			// Session already degraded (e.g. exceeded ATIF cap or session count
			// cap); skip remaining steps without failing the run or losing Tier A.
			return nil
		}
		prevStepID := 0
		if sa, ok := p.out.sessions[normEnvSessionID]; ok {
			prevStepID = sa.prevStepID
		}
		rawSessionID, step, err := telemetrycontract.ValidateATIFStepLine(line, prevStepID)
		if err != nil {
			p.recordLineErr(normEnvSessionID, err.Error())
			if normEnvSessionID != "" {
				sa, bErr := p.getSession(normEnvSessionID)
				if bErr != nil {
					return bErr
				}
				sa.droppedStepCount++
			}
			return nil
		}
		sessionID := normalizeSessionID(rawSessionID)
		sa, err := p.getSession(sessionID)
		if err != nil {
			return err
		}
		if sa.atifDegraded {
			return nil
		}
		if err := v1_8.ValidateStepJSON(step.Raw); err != nil {
			p.recordLineErr(sessionID, err.Error())
			sa.droppedStepCount++
			return nil
		}
		// Harbor ATIF-v1.8 requires sequential step_id starting from 1.
		if step.StepID != sa.stepCount+1 {
			p.recordLineErr(sessionID, fmt.Sprintf("atif_step: step_id %d is not sequential (expected %d)", step.StepID, sa.stepCount+1))
			sa.droppedStepCount++
			return nil
		}
		compactStep, err := compactCanonicalJSON(step.Raw)
		if err != nil {
			p.recordLineErr(sessionID, fmt.Sprintf("canonicalize step: %v", err))
			sa.droppedStepCount++
			return nil
		}
		if sa.stepsBytes+int64(len(compactStep))+1 > p.maxATIFBytes {
			// Degrade ONLY this session to an index-only entry (atif_object: null)
			// and keep processing the run's Tier A usage_records and other sessions.
			p.closeAndRemoveStepWriter(sessionID, sa.stepsFile)
			sa.atifDegraded = true
			sa.droppedStepCount++
			p.recordLineErr(sessionID, fmt.Sprintf("ATIF exceeds %d byte cap", p.maxATIFBytes))
			return nil
		}
		if err := p.writeStepLine(sessionID, sa.stepsFile, compactStep); err != nil {
			return fmt.Errorf("spool ATIF step: %w", err)
		}
		sa.stepsBytes += int64(len(compactStep)) + 1
		sa.stepCount++
		sa.prevStepID = step.StepID
		if step.Metrics != nil {
			if step.Metrics.PromptTokens != nil {
				sa.promptSum += *step.Metrics.PromptTokens
			}
			if step.Metrics.CompletionTokens != nil {
				sa.compSum += *step.Metrics.CompletionTokens
			}
			if step.Metrics.CachedTokens != nil {
				sa.cachedSum += *step.Metrics.CachedTokens
			}
			if step.Metrics.CostUSD != nil {
				sa.costSum += *step.Metrics.CostUSD
				sa.hasCost = true
			}
		}

	case "session_meta":
		sm, stripped, err := telemetrycontract.ValidateSessionMetaLine(line, p.harness)
		p.out.strippedDims += stripped
		if err != nil {
			return permanentErr(FailureClassProtocolError, fmt.Errorf("protocol error: invalid session_meta on line %d: %w", p.linesSeen, err))
		}
		sm.SessionID = normalizeSessionID(sm.SessionID)
		if sm.ParentSessionID != nil {
			normParent := normalizeSessionID(*sm.ParentSessionID)
			sm.ParentSessionID = &normParent
		}
		sa, err := p.getSession(sm.SessionID)
		if err != nil {
			return err
		}
		// Charge attacker-sized metadata fields to the per-run memory budget.
		metaBytes := int64(len(sm.NativeRelativePath) + len(sm.Agent.Name) + len(sm.Agent.Version) + len(sm.Agent.ModelName))
		if sm.ParentSessionID != nil {
			metaBytes += int64(len(*sm.ParentSessionID))
		}
		if len(sm.Agent.Extra) > 0 {
			if eb, mErr := json.Marshal(sm.Agent.Extra); mErr == nil {
				metaBytes += int64(len(eb))
			}
		}
		if err := p.chargeMemory(metaBytes); err != nil {
			return err
		}
		cnt, firstErr := extractStatsParseError(sm.Stats)
		// Drop opaque stats map after extracting parse_error so it cannot bloat memory.
		sm.Stats = nil
		sa.meta = sm
		sa.hasMeta = true
		if cnt > 0 {
			if err := p.addSessionErrorsBudgeted(sm.SessionID, cnt, firstErr); err != nil {
				return err
			}
		}

	case "parsed_offsets":
		if p.sawParsedOffsets {
			return permanentErr(FailureClassProtocolError, errors.New("protocol error: duplicate parsed_offsets line"))
		}
		var po struct {
			Offsets map[string]int64 `json:"offsets"`
		}
		if err := json.Unmarshal(line, &po); err != nil || po.Offsets == nil {
			return permanentErr(FailureClassProtocolError, fmt.Errorf("protocol error: invalid parsed_offsets on line %d", p.linesSeen))
		}
		p.sawParsedOffsets = true

	case "state":
		if p.sawState {
			return permanentErr(FailureClassProtocolError, errors.New("protocol error: duplicate state line"))
		}
		var st struct {
			State json.RawMessage `json:"state"`
		}
		if err := json.Unmarshal(line, &st); err != nil || len(bytes.TrimSpace(st.State)) == 0 {
			return permanentErr(FailureClassProtocolError, fmt.Errorf("protocol error: invalid state on line %d", p.linesSeen))
		}
		if len(st.State) > maxNormalizerStateBytes {
			return permanentErr(FailureClassProtocolError, fmt.Errorf("protocol error: state exceeds %d bytes", maxNormalizerStateBytes))
		}
		var stateObj map[string]any
		if err := json.Unmarshal(st.State, &stateObj); err != nil || stateObj == nil {
			return permanentErr(FailureClassProtocolError, fmt.Errorf("protocol error: state must be a JSON object"))
		}
		p.sawState = true

	default:
		p.recordLineErr(normEnvSessionID, fmt.Sprintf("unknown output line type %q", env.Type))
	}

	return nil
}

func (p *outputStreamParser) Finalize() (*parsedOutput, error) {
	if err := p.Close(); err != nil {
		return nil, fmt.Errorf("flush output spool: %w", err)
	}
	// Release the dedupe key set immediately so GC can reclaim its memory
	// before chunk streaming and ATIF assembly.
	p.seenDedupeKeys = nil

	if !p.sawParsedOffsets {
		return nil, permanentErr(FailureClassProtocolError, errors.New("protocol error: missing required parsed_offsets line"))
	}
	if !p.sawState {
		return nil, permanentErr(FailureClassProtocolError, errors.New("protocol error: missing required state line"))
	}
	return p.out, nil
}

// extractStatsParseError reads converter-reported native parse errors from
// session_meta.stats.parse_error = {"count": N, "first_error": "..."}
// (contract-v3 §E).
func extractStatsParseError(stats map[string]any) (int, string) {
	if stats == nil {
		return 0, ""
	}
	raw, ok := stats["parse_error"]
	if !ok || raw == nil {
		return 0, ""
	}
	m, ok := raw.(map[string]any)
	if !ok {
		return 0, ""
	}
	var count int
	switch v := m["count"].(type) {
	case float64:
		count = int(v)
	case int:
		count = v
	case int64:
		count = int(v)
	case json.Number:
		if n, err := v.Int64(); err == nil {
			count = int(n)
		}
	}
	if count <= 0 {
		return 0, ""
	}
	firstErr, _ := m["first_error"].(string)
	return count, firstErr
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

func orderSessions(sessions map[string]*sessionAccum, harness, harnessVersion string) []*sessionAccum {
	list := make([]*sessionAccum, 0, len(sessions))
	for _, sa := range sessions {
		if sa.meta.NativeRelativePath == "" {
			sa.meta.NativeRelativePath = sa.meta.SessionID
		}
		if sa.meta.Agent.Name == "" {
			sa.meta.Agent.Name = harness
		}
		if sa.meta.Agent.Version == "" {
			if harnessVersion != "" {
				sa.meta.Agent.Version = harnessVersion
			} else {
				sa.meta.Agent.Version = "unknown"
			}
		}
		list = append(list, sa)
	}
	sort.Slice(list, func(i, j int) bool {
		if list[i].meta.NativeRelativePath != list[j].meta.NativeRelativePath {
			return list[i].meta.NativeRelativePath < list[j].meta.NativeRelativePath
		}
		if list[i].hasMeta != list[j].hasMeta {
			return list[i].hasMeta
		}
		return list[i].meta.SessionID < list[j].meta.SessionID
	})
	return list
}

// buildAndValidateATIFToFile streams the assembled ATIF-v1.8 JSON trajectory
// directly into a deterministic gzip file on disk without holding the full
// steps slice or marshalled JSON in memory.
//
// Each individual step was already validated against #/$defs/Step
// (v1_8.ValidateStepJSON) and sequential step_id order during ProcessLine;
// here we validate the root trajectory envelope (schema_version, session_id,
// agent, final_metrics) with a single placeholder step via
// v1_8.ValidateTrajectoryJSON so memory stays O(max_single_step) even for a
// 64 MiB session.
func buildAndValidateATIFToFile(sa *sessionAccum, attr l1.RunAttribution, parserVersion, outPath string) error {
	if sa.stepCount <= 0 {
		return &atifValidationError{err: errors.New("cannot build ATIF trajectory with 0 steps")}
	}

	agent := telemetrycontract.ATIFAgent{
		Name:      sa.meta.Agent.Name,
		Version:   sa.meta.Agent.Version,
		ModelName: sa.meta.Agent.ModelName,
		Extra:     l1.StampATIFAgentExtra(sa.meta.Agent.Extra, attr, parserVersion),
	}

	fm := &telemetrycontract.ATIFFinalMetrics{
		TotalPromptTokens:     sa.promptSum,
		TotalCompletionTokens: sa.compSum,
		TotalCachedTokens:     sa.cachedSum,
		TotalSteps:            sa.stepCount,
	}
	if sa.hasCost {
		c := sa.costSum
		fm.TotalCostUSD = &c
	}

	// Validate the root ATIF-v1.8 envelope using a minimal placeholder step
	// (each real step was already validated against #/$defs/Step when spooled).
	envelope := telemetrycontract.ATIFTrajectory{
		SchemaVersion: telemetrycontract.ATIFSchemaVersionV18,
		SessionID:     sa.meta.SessionID,
		Agent:         agent,
		Steps:         []json.RawMessage{json.RawMessage(`{"step_id":1,"source":"user","message":""}`)},
		FinalMetrics:  fm,
	}
	envJSON, err := json.Marshal(envelope)
	if err != nil {
		return fmt.Errorf("marshal ATIF envelope: %w", err)
	}
	if err := v1_8.ValidateTrajectoryJSON(envJSON); err != nil {
		return &atifValidationError{err: err}
	}

	// Pre-marshal the small header/footer fragments matching ATIFTrajectory's
	// exact field order so streaming output is byte-identical to json.Marshal.
	schemaJSON, err := json.Marshal(telemetrycontract.ATIFSchemaVersionV18)
	if err != nil {
		return err
	}
	sessIDJSON, err := json.Marshal(sa.meta.SessionID)
	if err != nil {
		return err
	}
	agentJSON, err := json.Marshal(agent)
	if err != nil {
		return err
	}
	fmJSON, err := json.Marshal(fm)
	if err != nil {
		return err
	}

	inFile, err := os.Open(sa.stepsFile)
	if err != nil {
		return fmt.Errorf("open spooled steps: %w", err)
	}
	defer func() { _ = inFile.Close() }()

	outFile, err := os.OpenFile(outPath, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o600)
	if err != nil {
		return fmt.Errorf("create ATIF output file: %w", err)
	}
	bufOut := bufio.NewWriterSize(outFile, 64*1024)
	gz := gzip.NewWriter(bufOut)
	gz.ModTime = time.Time{}
	gz.Name = ""
	gz.Comment = ""
	gz.Extra = nil
	gz.OS = 255

	writeStr := func(s string) error {
		_, wErr := io.WriteString(gz, s)
		return wErr
	}
	writeBytes := func(b []byte) error {
		_, wErr := gz.Write(b)
		return wErr
	}

	var writeErr error
	for _, fn := range []func() error{
		func() error { return writeStr(`{"schema_version":`) },
		func() error { return writeBytes(schemaJSON) },
		func() error { return writeStr(`,"session_id":`) },
		func() error { return writeBytes(sessIDJSON) },
		func() error { return writeStr(`,"agent":`) },
		func() error { return writeBytes(agentJSON) },
		func() error { return writeStr(`,"steps":[`) },
	} {
		if writeErr = fn(); writeErr != nil {
			break
		}
	}

	if writeErr == nil {
		scanner := bufio.NewScanner(inFile)
		scanner.Buffer(make([]byte, 0, 64*1024), telemetrycontract.MaxNormalizerLineBytes+1024)
		first := true
		for scanner.Scan() {
			line := bytes.TrimSpace(scanner.Bytes())
			if len(line) == 0 {
				continue
			}
			if !first {
				if writeErr = writeStr(`,`); writeErr != nil {
					break
				}
			}
			first = false
			if writeErr = writeBytes(line); writeErr != nil {
				break
			}
		}
		if writeErr == nil {
			if err := scanner.Err(); err != nil {
				writeErr = fmt.Errorf("read spooled steps: %w", err)
			}
		}
	}

	if writeErr == nil {
		if writeErr = writeStr(`],"final_metrics":`); writeErr == nil {
			if writeErr = writeBytes(fmJSON); writeErr == nil {
				writeErr = writeStr(`}`)
			}
		}
	}

	gzCloseErr := gz.Close()
	flushErr := bufOut.Flush()
	fileCloseErr := outFile.Close()
	if writeErr != nil {
		return writeErr
	}
	if gzCloseErr != nil {
		return fmt.Errorf("close ATIF gzip writer: %w", gzCloseErr)
	}
	if flushErr != nil {
		return fmt.Errorf("flush ATIF buffer: %w", flushErr)
	}
	if fileCloseErr != nil {
		return fmt.Errorf("close ATIF file: %w", fileCloseErr)
	}
	return nil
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

func compactCanonicalJSON(raw []byte) ([]byte, error) {
	var v any
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	if err := dec.Decode(&v); err != nil {
		return nil, err
	}
	return json.Marshal(v)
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
	return filepath.Walk(root, func(p string, info os.FileInfo, err error) error {
		if err != nil {
			return nil
		}
		if info.IsDir() {
			_ = os.Chmod(p, 0o700) //winsec:not-protection cleanup permission restore
		} else {
			_ = os.Chmod(p, 0o600) //winsec:not-protection cleanup permission restore
		}
		return nil
	})
}
