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
	maxATIFAccumulationBytes = 64 << 20
)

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
	usageRecords         []telemetrycontract.UsageRecordInput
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
	prevStepID       int
	promptSum        int64
	compSum          int64
	cachedSum        int64
	costSum          float64
	hasCost          bool
}

func (sa *sessionAccum) shouldEmitATIF() bool {
	return sa.stepCount > 0 && sa.droppedStepCount == 0
}

func convertRunIsolated(
	ctx context.Context,
	store storage.Storage,
	cfg resolvedConfig,
	executor trajectory.NormalizeExecutor,
	snap RunSnapshot,
	parserVersion string,
) (outcome RunOutcome, fatalErr error) {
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
		}
	}()

	if err := ctx.Err(); err != nil {
		return outcome, err
	}

	if snap.DiscoveryErr != nil {
		outcome.Status = RunStatusParseFailed
		outcome.Error = snap.DiscoveryErr.Error()
		return outcome, nil
	}

	manifests := make([]l1.SegmentManifest, len(snap.Segments))
	for i, vs := range snap.Segments {
		manifests[i] = vs.Manifest
	}
	attr, err := l1.ResolveRunAttribution(manifests)
	if err != nil {
		outcome.Status = RunStatusParseFailed
		outcome.Error = fmt.Sprintf("resolve attribution: %v", err)
		return outcome, nil
	}
	outcome.AttributionConflicts = attr.Conflicts
	outcome.AttributionIncomplete = attr.Incomplete

	runDir, err := createPrivateRunDir(cfg.workDir, snap.Key.RunID)
	if err != nil {
		outcome.Status = RunStatusParseFailed
		outcome.Error = fmt.Sprintf("create work dir: %v", err)
		return outcome, nil
	}
	defer func() {
		_ = makeTreeWritable(runDir)
		_ = os.RemoveAll(runDir)
	}()

	spoolDir := filepath.Join(runDir, "spool")
	if err := os.MkdirAll(spoolDir, 0o700); err != nil {
		outcome.Status = RunStatusParseFailed
		outcome.Error = fmt.Sprintf("create spool dir: %v", err)
		return outcome, nil
	}

	// 1. Reassemble and verify contiguity, length bounds, and raw_sha256,
	// reading strictly from the authoritative listed storage paths.
	artifacts, err := reassembleSegments(ctx, store, snap.Segments, spoolDir)
	if err != nil {
		if err := ctx.Err(); err != nil {
			return outcome, err
		}
		var authErr *fatalStorageAuthError
		if errors.As(err, &authErr) {
			return outcome, authErr
		}
		outcome.Status = RunStatusParseFailed
		outcome.Error = err.Error()
		return outcome, nil
	}

	// 2. Run converter subprocess under sandbox executor with incremental
	// streaming stdout parsing. Recover panics inside the OnStdoutLine
	// goroutine so validator panics never crash the job process.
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
		return outcome, nil
	}

	cmdArgs, err := cfg.converterCommand(snap.Harness, parserVersion)
	if err != nil {
		outcome.Status = RunStatusParseFailed
		outcome.Error = fmt.Sprintf("resolve converter command: %v", err)
		return outcome, nil
	}

	stepsDir := filepath.Join(runDir, "atif-steps")
	if err := os.MkdirAll(stepsDir, 0o700); err != nil {
		outcome.Status = RunStatusParseFailed
		outcome.Error = fmt.Sprintf("create steps dir: %v", err)
		return outcome, nil
	}
	streamParser := newOutputStreamParser(snap.Harness, stepsDir)
	streamParser.onLineHook = cfg.onStdoutLineHook

	var extraEnv map[string]string
	if cfg.goMemLimit != "" {
		extraEnv = map[string]string{"GOMEMLIMIT": cfg.goMemLimit}
	}

	safeOnStdoutLine := func(b []byte) (lineErr error) {
		defer func() {
			if r := recover(); r != nil {
				lineErr = fmt.Errorf("panic while processing converter output: %v", r)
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
			return outcome, ctxErr
		}
		outcome.Status = RunStatusParseFailed
		outcome.Error = fmt.Sprintf("execute converter: %v", err)
		return outcome, nil
	}
	outcome.PeakRSSBytes = execRes.PeakRSSBytes
	if execRes.TimedOut {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return outcome, ctxErr
		}
		outcome.Status = RunStatusParseFailed
		outcome.Error = "converter subprocess timed out"
		return outcome, nil
	}
	if execRes.StdoutExceeded {
		outcome.Status = RunStatusParseFailed
		outcome.Error = "converter subprocess exceeded stdout limit"
		return outcome, nil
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
		return outcome, nil
	}

	// Support test executors that populate StdoutLines instead of invoking
	// OnStdoutLine directly.
	if streamParser.linesSeen == 0 && len(execRes.StdoutLines) > 0 {
		for _, line := range execRes.StdoutLines {
			if err := safeOnStdoutLine(line); err != nil {
				outcome.Status = RunStatusParseFailed
				outcome.Error = err.Error()
				return outcome, nil
			}
		}
	}

	parsed, err := streamParser.Finalize()
	if err != nil {
		outcome.Status = RunStatusParseFailed
		outcome.Error = err.Error()
		return outcome, nil
	}
	outcome.DroppedLines = parsed.droppedLines
	outcome.FirstDropError = parsed.firstDropErr
	outcome.StrippedDimensions = parsed.strippedDims
	outcome.DuplicateUsageMerged = parsed.duplicateUsageMerged

	// 3. Order sessions deterministically and precompute ATIF paths/URIs for
	// sessions that will emit an ATIF object (zero-step sessions and sessions
	// with dropped ATIF steps degrade to index-only entries without losing
	// Tier A usage_records).
	orderedSessions := orderSessions(parsed.sessions, snap.Harness, attr.HarnessVersion)
	sessionURIByID := make(map[string]string, len(orderedSessions))
	atifPathByID := make(map[string]string, len(orderedSessions))
	for _, sa := range orderedSessions {
		if !sa.shouldEmitATIF() {
			continue
		}
		sk := l1.SessionKey(sa.meta.NativeRelativePath)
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
		if cfg.baseURI != "" {
			sessionURIByID[sa.meta.SessionID] = strings.TrimRight(cfg.baseURI, "/") + "/" + objPath
		} else {
			sessionURIByID[sa.meta.SessionID] = objPath
		}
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
		return outcome, nil
	}
	preparedSessions := make([]preparedSession, 0, len(orderedSessions))
	for i, sa := range orderedSessions {
		if !sa.shouldEmitATIF() {
			preparedSessions = append(preparedSessions, preparedSession{session: sa})
			continue
		}
		outFile := filepath.Join(atifOutDir, fmt.Sprintf("%04d.atif.json.gz", i))
		if err := buildAndValidateATIFToFile(sa, attr, parserVersion, outFile); err != nil {
			// Degrade only this session to an index-only entry rather than
			// losing the run's Tier A usage records.
			streamParser.addSessionErrors(sa.meta.SessionID, 1, fmt.Sprintf("ATIF validation failed: %v", err))
			sa.droppedStepCount++
			delete(sessionURIByID, sa.meta.SessionID)
			delete(atifPathByID, sa.meta.SessionID)
			_ = os.Remove(outFile)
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
	//    (a) usage_records chunks
	//    (b) run_inventory
	//    (c) ATIF objects (non-empty, non-degraded sessions only)
	//    (d) completion marker last
	var objectsWritten int
	var objectsVerified int

	inventoryChunks := make([]telemetrycontract.RunInventoryChunk, 0)
	maxPerChunk := cfg.maxRowsPerChunk
	if maxPerChunk <= 0 {
		maxPerChunk = DefaultMaxUsageRecordsPerChunk
	}
	for ordinal, start := 0, 0; start < len(parsed.usageRecords); ordinal, start = ordinal+1, start+maxPerChunk {
		if err := ctx.Err(); err != nil {
			return outcome, err
		}
		end := start + maxPerChunk
		if end > len(parsed.usageRecords) {
			end = len(parsed.usageRecords)
		}
		slice := parsed.usageRecords[start:end]
		chunkID := l1.ChunkID(snap.Key.RunID, parserVersion, snap.InventorySeq, ordinal)

		var rawBuf bytes.Buffer
		for rowIdx, in := range slice {
			enriched := telemetrycontract.EnrichUsageRecord(in, snap.Harness, parserVersion, snap.NewestCommittedAt)
			trajURI := sessionURIByID[in.SessionID]
			line, err := l1.StampUsageRecord(enriched, attr, snap.InventorySeq, chunkID, int64(rowIdx), trajURI)
			if err != nil {
				outcome.Status = RunStatusParseFailed
				outcome.Error = fmt.Sprintf("stamp usage record %d: %v", rowIdx, err)
				return outcome, nil
			}
			rawBuf.Write(line)
			rawBuf.WriteByte('\n')
		}

		gzBytes, err := l1.GzipDeterministic(rawBuf.Bytes())
		if err != nil {
			outcome.Status = RunStatusParseFailed
			outcome.Error = fmt.Sprintf("gzip usage_records chunk %d: %v", ordinal, err)
			return outcome, nil
		}

		chunkPath := l1.UsageRecordsObjectPath(
			cfg.hubID, snap.DT, snap.Key.ProjectID, snap.Key.AgentID, snap.Key.RunID,
			parserVersion, snap.InventorySeq, chunkID,
		)
		written, sha, err := WriteIfAbsentVerify(ctx, store, chunkPath, gzBytes, "application/gzip")
		if err != nil {
			if ctxErr := ctx.Err(); ctxErr != nil {
				return outcome, ctxErr
			}
			var authErr *fatalStorageAuthError
			if errors.As(err, &authErr) {
				return outcome, authErr
			}
			outcome.Status = RunStatusParseFailed
			outcome.Error = err.Error()
			return outcome, nil
		}
		if written {
			objectsWritten++
		} else {
			objectsVerified++
		}
		inventoryChunks = append(inventoryChunks, telemetrycontract.RunInventoryChunk{
			ChunkID:          chunkID,
			ExpectedRowCount: len(slice),
			SHA256:           sha,
		})
	}
	outcome.UsageRecordCount = len(parsed.usageRecords)

	// (b) run_inventory (final=true in Phase 1 per contract-v3 §C).
	inv := telemetrycontract.RunInventory{
		SchemaVersion: telemetrycontract.TrajectoryL1InventorySchemaVersion,
		RunID:         snap.Key.RunID,
		ParserVersion: parserVersion,
		InventorySeq:  snap.InventorySeq,
		Chunks:        inventoryChunks,
		Final:         true,
	}
	invBytes, err := json.Marshal(inv)
	if err != nil {
		outcome.Status = RunStatusParseFailed
		outcome.Error = fmt.Sprintf("marshal run_inventory: %v", err)
		return outcome, nil
	}
	invPath := l1.RunInventoryObjectPath(
		cfg.hubID, snap.DT, snap.Key.ProjectID, snap.Key.AgentID, snap.Key.RunID,
		parserVersion, snap.InventorySeq,
	)
	written, _, err := WriteIfAbsentVerify(ctx, store, invPath, invBytes, "application/json")
	if err != nil {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return outcome, ctxErr
		}
		var authErr *fatalStorageAuthError
		if errors.As(err, &authErr) {
			return outcome, authErr
		}
		outcome.Status = RunStatusParseFailed
		outcome.Error = err.Error()
		return outcome, nil
	}
	if written {
		objectsWritten++
	} else {
		objectsVerified++
	}

	// (c) ATIF objects streamed from disk (skipped for zero-step or degraded sessions).
	indexEntries := make([]l1.SessionIndexEntry, 0, len(preparedSessions))
	for _, ps := range preparedSessions {
		if err := ctx.Err(); err != nil {
			return outcome, err
		}
		var atifObjPtr *string
		stepCount := ps.session.stepCount
		if ps.objPath != "" {
			w, _, err := WriteFileIfAbsentVerify(ctx, store, ps.objPath, ps.gzPath, "application/gzip")
			if err != nil {
				if ctxErr := ctx.Err(); ctxErr != nil {
					return outcome, ctxErr
				}
				var authErr *fatalStorageAuthError
				if errors.As(err, &authErr) {
					return outcome, authErr
				}
				outcome.Status = RunStatusParseFailed
				outcome.Error = err.Error()
				return outcome, nil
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
		indexEntries = append(indexEntries, l1.SessionIndexEntry{
			SessionID:          ps.session.meta.SessionID,
			NativeRelativePath: ps.session.meta.NativeRelativePath,
			IsSubagent:         ps.session.meta.IsSubagent,
			ParentSessionID:    ps.session.meta.ParentSessionID,
			ATIFObject:         atifObjPtr,
			StepCount:          stepCount,
			NormalizeStatus:    normStatus,
			ParseErrorCount:    errCount,
			FirstError:         firstErr,
		})
	}
	outcome.SessionCount = len(indexEntries)

	// (d) Completion marker written LAST.
	marker := l1.SessionIndex{
		SchemaVersion:         l1.SessionIndexSchemaVersion,
		RunID:                 snap.Key.RunID,
		ParserVersion:         parserVersion,
		InventorySeq:          snap.InventorySeq,
		ATIFSchemaVersion:     telemetrycontract.ATIFSchemaVersionV18,
		FileFormat:            telemetrycontract.ATIFFileFormatJSON,
		Sessions:              indexEntries,
		AttributionConflicts:  attr.Conflicts,
		AttributionIncomplete: attr.Incomplete,
		DroppedLines:          parsed.droppedLines,
		FirstDropError:        parsed.firstDropErr,
		StrippedDimensions:    parsed.strippedDims,
		DuplicateUsageMerged:  parsed.duplicateUsageMerged,
		// ConvertedAt uses the snapshot's newest committed_at so two runs of
		// the same snapshot (including --reconvert) produce byte-identical
		// completion markers and pass hash verification.
		ConvertedAt:      snap.NewestCommittedAt.UTC().Format("2006-01-02T15:04:05.999999999Z07:00"),
		ConverterVersion: cfg.converterVersion,
	}
	markerBytes, err := json.Marshal(marker)
	if err != nil {
		outcome.Status = RunStatusParseFailed
		outcome.Error = fmt.Sprintf("marshal completion marker: %v", err)
		return outcome, nil
	}
	markerPath := l1.CompletionMarkerObjectPath(
		cfg.hubID, snap.Key.ProjectID, snap.Key.AgentID, snap.Key.RunID,
		parserVersion, snap.InventorySeq,
	)
	w, _, err := WriteIfAbsentVerify(ctx, store, markerPath, markerBytes, "application/json")
	if err != nil {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return outcome, ctxErr
		}
		var authErr *fatalStorageAuthError
		if errors.As(err, &authErr) {
			return outcome, authErr
		}
		outcome.Status = RunStatusParseFailed
		outcome.Error = err.Error()
		return outcome, nil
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
	return outcome, nil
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
				return nil, fmt.Errorf("segment %s has invalid byte range [%d,%d)", listedPath, seg.ByteStart, seg.ByteEnd)
			}
			if seg.ByteStart != expectedOffset {
				_ = outFile.Close()
				return nil, fmt.Errorf("segment contiguity error for %s gen %d: got byte_start=%d, want %d",
					k.path, k.gen, seg.ByteStart, expectedOffset)
			}
			if strings.TrimSpace(seg.RawSHA256) == "" {
				_ = outFile.Close()
				return nil, fmt.Errorf("segment %s missing required raw_sha256", listedPath)
			}
			wantLen := seg.ByteEnd - seg.ByteStart
			if wantLen > telemetrycontract.DefaultTrajectoryMaxSegmentRawBytes {
				_ = outFile.Close()
				return nil, fmt.Errorf("segment %s declared raw length %d exceeds per-segment cap %d",
					listedPath, wantLen, telemetrycontract.DefaultTrajectoryMaxSegmentRawBytes)
			}
			totalDeclaredBytes += wantLen
			if totalDeclaredBytes > telemetrycontract.DefaultTrajectoryMaxRunRawBytes {
				_ = outFile.Close()
				return nil, fmt.Errorf("run declared raw size %d exceeds per-run cap %d",
					totalDeclaredBytes, telemetrycontract.DefaultTrajectoryMaxRunRawBytes)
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

			gz, err := gzip.NewReader(rc)
			if err != nil {
				_ = rc.Close()
				_ = outFile.Close()
				return nil, fmt.Errorf("corrupt gzip segment %s: %w", listedPath, err)
			}

			h := sha256.New()
			// Bound decompression to wantLen+1 bytes (contract-v3 §E) so an
			// agent-uploaded gzip bomb cannot fill disk or OOM the job.
			n, copyErr := io.Copy(io.MultiWriter(outFile, h), io.LimitReader(gz, wantLen+1))
			if n > wantLen {
				_ = gz.Close()
				_ = rc.Close()
				_ = outFile.Close()
				return nil, fmt.Errorf("segment %s decompressed size exceeds declared length %d", listedPath, wantLen)
			}
			gzCloseErr := gz.Close()
			rcCloseErr := rc.Close()
			if copyErr != nil {
				_ = outFile.Close()
				return nil, fmt.Errorf("decompress segment %s: %w", listedPath, copyErr)
			}
			if gzCloseErr != nil {
				_ = outFile.Close()
				return nil, fmt.Errorf("corrupt gzip trailer %s: %w", listedPath, gzCloseErr)
			}
			if rcCloseErr != nil {
				_ = outFile.Close()
				return nil, fmt.Errorf("close segment %s: %w", listedPath, rcCloseErr)
			}

			if n != wantLen {
				_ = outFile.Close()
				return nil, fmt.Errorf("segment %s raw length mismatch: got %d, manifest says %d", listedPath, n, wantLen)
			}
			gotSHA := hex.EncodeToString(h.Sum(nil))
			if !strings.EqualFold(gotSHA, seg.RawSHA256) {
				_ = outFile.Close()
				return nil, fmt.Errorf("segment %s raw_sha256 mismatch: got %s, manifest says %s", listedPath, gotSHA, seg.RawSHA256)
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

// outputStreamParser parses converter JSONL stdout incrementally via
// OnStdoutLine without buffering the whole run's output in memory.
type outputStreamParser struct {
	harness          string
	stepsDir         string
	out              *parsedOutput
	usageByDedupe    map[string]telemetrycontract.UsageRecordInput
	sawParsedOffsets bool
	sawState         bool
	stepFileCounter  int
	linesSeen        int
	onLineHook       func([]byte) error
}

func newOutputStreamParser(harness, stepsDir string) *outputStreamParser {
	return &outputStreamParser{
		harness:  harness,
		stepsDir: stepsDir,
		out: &parsedOutput{
			sessions:      make(map[string]*sessionAccum),
			sessionErrors: make(map[string]*telemetrycontract.ParseErrorSummary),
		},
		usageByDedupe: make(map[string]telemetrycontract.UsageRecordInput),
	}
}

func (p *outputStreamParser) getSession(sessionID string) *sessionAccum {
	sa, ok := p.out.sessions[sessionID]
	if !ok {
		p.stepFileCounter++
		sa = &sessionAccum{
			meta: telemetrycontract.SessionMeta{
				SessionID: sessionID,
			},
			stepsFile: filepath.Join(p.stepsDir, fmt.Sprintf("sess-%04d.jsonl", p.stepFileCounter)),
		}
		p.out.sessions[sessionID] = sa
	}
	return sa
}

func (p *outputStreamParser) recordLineErr(sessionID, errMsg string) {
	p.out.droppedLines++
	if p.out.firstDropErr == "" {
		p.out.firstDropErr = errMsg
	}
	if sessionID == "" {
		return
	}
	p.addSessionErrors(sessionID, 1, errMsg)
}

func (p *outputStreamParser) addSessionErrors(sessionID string, count int, firstErr string) {
	if count <= 0 || sessionID == "" {
		return
	}
	pe, ok := p.out.sessionErrors[sessionID]
	if !ok {
		pe = &telemetrycontract.ParseErrorSummary{}
		p.out.sessionErrors[sessionID] = pe
	}
	pe.Count += count
	if pe.FirstError == "" && firstErr != "" {
		pe.FirstError = firstErr
	}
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
		return fmt.Errorf("protocol error: output line %d appeared after final state line", p.linesSeen)
	}
	if len(line) > telemetrycontract.MaxNormalizerLineBytes {
		return fmt.Errorf("protocol error: line %d exceeds %d bytes", p.linesSeen, telemetrycontract.MaxNormalizerLineBytes)
	}

	var env struct {
		Type      string `json:"type"`
		SessionID string `json:"session_id"`
	}
	if err := json.Unmarshal(line, &env); err != nil {
		return fmt.Errorf("protocol error: invalid JSON on line %d: %w", p.linesSeen, err)
	}

	switch env.Type {
	case "usage_record":
		rec, stripped, err := telemetrycontract.ValidateUsageRecordLine(line, p.harness)
		p.out.strippedDims += stripped
		if err != nil {
			p.recordLineErr(env.SessionID, err.Error())
			return nil
		}
		if existing, dup := p.usageByDedupe[rec.DedupeKey]; dup {
			p.usageByDedupe[rec.DedupeKey] = mergeUsageRecord(existing, rec)
			p.out.duplicateUsageMerged++
		} else {
			p.usageByDedupe[rec.DedupeKey] = rec
		}

	case "atif_step":
		prevStepID := 0
		if sa, ok := p.out.sessions[env.SessionID]; ok {
			prevStepID = sa.prevStepID
		}
		sessionID, step, err := telemetrycontract.ValidateATIFStepLine(line, prevStepID)
		if err != nil {
			p.recordLineErr(env.SessionID, err.Error())
			if env.SessionID != "" {
				p.getSession(env.SessionID).droppedStepCount++
			}
			return nil
		}
		if err := v1_8.ValidateStepJSON(step.Raw); err != nil {
			p.recordLineErr(sessionID, err.Error())
			p.getSession(sessionID).droppedStepCount++
			return nil
		}
		sa := p.getSession(sessionID)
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
		if sa.stepsBytes+int64(len(compactStep))+1 > maxATIFAccumulationBytes {
			return fmt.Errorf("session %s exceeded max ATIF accumulation size (%d bytes)",
				sessionID, maxATIFAccumulationBytes)
		}
		if err := appendLineFile(sa.stepsFile, compactStep); err != nil {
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
			return fmt.Errorf("protocol error: invalid session_meta on line %d: %w", p.linesSeen, err)
		}
		sa := p.getSession(sm.SessionID)
		sa.meta = sm
		sa.hasMeta = true
		if cnt, firstErr := extractStatsParseError(sm.Stats); cnt > 0 {
			p.addSessionErrors(sm.SessionID, cnt, firstErr)
		}

	case "parsed_offsets":
		if p.sawParsedOffsets {
			return errors.New("protocol error: duplicate parsed_offsets line")
		}
		var po struct {
			Offsets map[string]int64 `json:"offsets"`
		}
		if err := json.Unmarshal(line, &po); err != nil || po.Offsets == nil {
			return fmt.Errorf("protocol error: invalid parsed_offsets on line %d", p.linesSeen)
		}
		p.sawParsedOffsets = true

	case "state":
		if p.sawState {
			return errors.New("protocol error: duplicate state line")
		}
		var st struct {
			State json.RawMessage `json:"state"`
		}
		if err := json.Unmarshal(line, &st); err != nil || len(bytes.TrimSpace(st.State)) == 0 {
			return fmt.Errorf("protocol error: invalid state on line %d", p.linesSeen)
		}
		if len(st.State) > maxNormalizerStateBytes {
			return fmt.Errorf("protocol error: state exceeds %d bytes", maxNormalizerStateBytes)
		}
		var stateObj map[string]any
		if err := json.Unmarshal(st.State, &stateObj); err != nil || stateObj == nil {
			return fmt.Errorf("protocol error: state must be a JSON object")
		}
		p.sawState = true

	default:
		p.recordLineErr(env.SessionID, fmt.Sprintf("unknown output line type %q", env.Type))
	}

	return nil
}

func (p *outputStreamParser) Finalize() (*parsedOutput, error) {
	if !p.sawParsedOffsets {
		return nil, errors.New("protocol error: missing required parsed_offsets line")
	}
	if !p.sawState {
		return nil, errors.New("protocol error: missing required state line")
	}

	records := make([]telemetrycontract.UsageRecordInput, 0, len(p.usageByDedupe))
	for _, r := range p.usageByDedupe {
		records = append(records, r)
	}
	sort.Slice(records, func(i, j int) bool {
		if records[i].EventTS != records[j].EventTS {
			return records[i].EventTS < records[j].EventTS
		}
		return records[i].DedupeKey < records[j].DedupeKey
	})
	p.out.usageRecords = records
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

// mergeUsageRecord merges duplicate dedupe_key records within a run using
// per-channel max (contract v1 §3).
func mergeUsageRecord(a, b telemetrycontract.UsageRecordInput) telemetrycontract.UsageRecordInput {
	out := a
	if b.Calls > out.Calls {
		out.Calls = b.Calls
	}
	out.Input = maxInt64Ptr(out.Input, b.Input)
	out.Output = maxInt64Ptr(out.Output, b.Output)
	out.CacheRead = maxInt64Ptr(out.CacheRead, b.CacheRead)
	out.CacheWrite = maxInt64Ptr(out.CacheWrite, b.CacheWrite)
	out.CacheWrite1h = maxInt64Ptr(out.CacheWrite1h, b.CacheWrite1h)
	out.Reasoning = maxInt64Ptr(out.Reasoning, b.Reasoning)
	out.ReportedCostMicros = maxInt64Ptr(out.ReportedCostMicros, b.ReportedCostMicros)
	if out.Model == "" {
		out.Model = b.Model
		out.ModelSource = b.ModelSource
	}
	if out.ServiceTier == "" {
		out.ServiceTier = b.ServiceTier
	}
	if out.NativeRequestIDRaw == "" {
		out.NativeRequestIDRaw = b.NativeRequestIDRaw
	}
	if out.SessionID == "" {
		out.SessionID = b.SessionID
	}
	return out
}

func maxInt64Ptr(a, b *int64) *int64 {
	if a == nil && b == nil {
		return nil
	}
	if a == nil {
		v := *b
		return &v
	}
	if b == nil {
		v := *a
		return &v
	}
	if *b > *a {
		v := *b
		return &v
	}
	v := *a
	return &v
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
		return errors.New("cannot build ATIF trajectory with 0 steps")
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
		return err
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

func appendLineFile(path string, line []byte) error {
	f, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		return err
	}
	_, wErr := f.Write(line)
	if wErr == nil {
		_, wErr = f.Write([]byte{'\n'})
	}
	cErr := f.Close()
	if wErr != nil {
		return wErr
	}
	return cErr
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
