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

package hub

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/experiments"
	"github.com/GoogleCloudPlatform/scion/pkg/storage"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/GoogleCloudPlatform/scion/pkg/telemetrycontract"
	"github.com/GoogleCloudPlatform/scion/pkg/trajectory/l1"
)

const (
	// mutationTypeTrajectoryATIFRead is the MutationAuditRecord.MutationType
	// recorded synchronously before issuing any signed ATIF download URL.
	mutationTypeTrajectoryATIFRead    = "trajectory_atif_read"
	trajectoryATIFReadAuditTargetType = "trajectory_atif"

	trajectoryDownloadKindATIF         = "atif"
	trajectoryDownloadObjParam         = "obj"
	defaultTrajectoryRunsLimit         = 50
	maxTrajectoryRunsLimit             = 100
	maxTrajectoryRunsMarkerConcurrency = 8
	defaultTrajectorySessLimit         = 100
	maxTrajectorySessLimit             = 500
	trajectoryATIFListPageSize         = 1000
	trajectoryContentTypeBinary        = "application/octet-stream"
	trajectoryContentTypeNDJSON        = "application/x-ndjson"
)

// Package-level bounds overridable in unit tests.
var (
	atifListMaxObjects       = 10000
	atifListMaxPages         = 50
	atifMaxSessionIndexBytes = int64(32 << 20) // 32 MiB
	atifMaxFailedMarkerBytes = int64(1 << 20)  // 1 MiB
)

var errTrajectoryObjectTooLarge = errors.New("trajectory metadata object exceeds size limit")

// atifRunMarkers summarizes the highest complete and failed markers seen for a
// single run during a bounded storage listing.
type atifRunMarkers struct {
	bestSessions *l1.ParsedATIFMarker
	bestFailed   *l1.ParsedATIFMarker
}

func (m *atifRunMarkers) record(mk l1.ParsedATIFMarker) {
	switch mk.Kind {
	case l1.ATIFMarkerKindSessions:
		if m.bestSessions == nil || l1.CompareRelease(mk.ParserVersion, mk.InventorySeq, m.bestSessions.ParserVersion, m.bestSessions.InventorySeq) > 0 {
			cp := mk
			m.bestSessions = &cp
		}
	case l1.ATIFMarkerKindFailed:
		if m.bestFailed == nil || l1.CompareRelease(mk.ParserVersion, mk.InventorySeq, m.bestFailed.ParserVersion, m.bestFailed.InventorySeq) > 0 {
			cp := mk
			m.bestFailed = &cp
		}
	}
}

// listMarkerPrefixBounded lists marker objects matching prefix (e.g.
// ".../run={r}/sessions.p" or ".../run={r}/failed.p") in bounded pages so
// listing cost scales with the number of releases rather than the number of
// ATIF session payload objects.
func listMarkerPrefixBounded(ctx context.Context, stor storage.Storage, hubID, prefix string, out *atifRunMarkers) (bool, error) {
	if stor == nil {
		return false, nil
	}

	var (
		startOffset string
		seenObjects int
	)
	pageSize := trajectoryATIFListPageSize
	if atifListMaxObjects > 0 && atifListMaxObjects < pageSize {
		pageSize = atifListMaxObjects
	}

	for page := 0; page < atifListMaxPages; page++ {
		res, err := stor.List(ctx, storage.ListOptions{
			Prefix:      prefix,
			MaxResults:  pageSize,
			StartOffset: startOffset,
		})
		if err != nil {
			if errors.Is(err, storage.ErrNotFound) {
				return false, nil
			}
			return false, err
		}
		if res == nil {
			break
		}
		for _, obj := range res.Objects {
			seenObjects++
			if seenObjects > atifListMaxObjects {
				return true, nil
			}
			if mk, ok := l1.ParseATIFMarkerPath(hubID, obj.Name); ok {
				out.record(mk)
			}
		}
		if res.NextOffset == "" {
			break
		}
		if seenObjects >= atifListMaxObjects || page == atifListMaxPages-1 {
			return true, nil
		}
		startOffset = res.NextOffset
	}
	return false, nil
}

// listRunATIFMarkersBounded resolves the highest complete and failed markers
// for one run by listing only its "sessions.p" and "failed.p" prefixes.
// ATIF payload objects (*.atif.json.gz) are never enumerated, so a run with
// 10,000+ session objects resolves in O(releases). If either marker prefix
// exceeds the bound, truncated is true and callers must treat the run status
// as "unknown" rather than mislabeling it.
func listRunATIFMarkersBounded(ctx context.Context, stor storage.Storage, hubID, projectID, agentID, runID string) (*atifRunMarkers, bool, error) {
	markers := &atifRunMarkers{}
	if stor == nil {
		return markers, false, nil
	}
	runPrefix := l1.ATIFRunPrefix(hubID, projectID, agentID, runID)

	sessTrunc, err := listMarkerPrefixBounded(ctx, stor, hubID, runPrefix+"sessions.p", markers)
	if err != nil {
		return nil, false, err
	}
	if sessTrunc {
		return nil, true, nil
	}
	// When at least one complete sessions.p* marker exists, the run is
	// converted (highest complete sessions.p* wins) and failed.p* does not
	// override it; skip the failed.p listing on the hot path.
	if markers.bestSessions != nil {
		return markers, false, nil
	}
	failTrunc, err := listMarkerPrefixBounded(ctx, stor, hubID, runPrefix+"failed.p", markers)
	if err != nil {
		return nil, false, err
	}
	if failTrunc {
		return nil, true, nil
	}
	return markers, false, nil
}

// readBoundedStorageJSON downloads objectPath up to maxBytes and unmarshals it
// into dst. If the object exceeds maxBytes, errTrajectoryObjectTooLarge is
// returned rather than a partial decode.
func readBoundedStorageJSON(ctx context.Context, stor storage.Storage, objectPath string, maxBytes int64, dst any) error {
	rc, obj, err := stor.Download(ctx, objectPath)
	if err != nil {
		return err
	}
	defer func() { _ = rc.Close() }()

	if obj != nil && obj.Size > maxBytes {
		return fmt.Errorf("%w: %d bytes > %d byte cap", errTrajectoryObjectTooLarge, obj.Size, maxBytes)
	}
	data, err := io.ReadAll(io.LimitReader(rc, maxBytes+1))
	if err != nil {
		return err
	}
	if int64(len(data)) > maxBytes {
		return fmt.Errorf("%w: exceeds %d byte cap", errTrajectoryObjectTooLarge, maxBytes)
	}
	if err := json.Unmarshal(data, dst); err != nil {
		return fmt.Errorf("invalid trajectory metadata JSON: %w", err)
	}
	return nil
}

func conversionStatusWithoutMarker(harness string) string {
	if harness == "" {
		return telemetrycontract.TrajectoryConversionStatusPending
	}
	spec, ok := telemetrycontract.HarnessTrajectorySpecFor(harness)
	if !ok || spec.ConverterParserVersion == "" {
		return telemetrycontract.TrajectoryConversionStatusNoConverter
	}
	return telemetrycontract.TrajectoryConversionStatusPending
}

func resolveRunStatusFromMarkers(markers *atifRunMarkers, harness string, listingTruncated bool) (status, parserVersion string, inventorySeq int) {
	if listingTruncated {
		return telemetrycontract.TrajectoryConversionStatusUnknown, "", 0
	}
	if markers != nil && markers.bestSessions != nil {
		return telemetrycontract.TrajectoryConversionStatusConverted,
			markers.bestSessions.ParserVersion,
			markers.bestSessions.InventorySeq
	}
	if markers != nil && markers.bestFailed != nil {
		return telemetrycontract.TrajectoryConversionStatusParseFailed,
			markers.bestFailed.ParserVersion,
			markers.bestFailed.InventorySeq
	}
	return conversionStatusWithoutMarker(harness), "", 0
}

type trajectoryRunsCursor struct {
	AfterRunID string `json:"after_run_id"`
}

func encodeTrajectoryRunsCursor(afterRunID string) string {
	b, _ := json.Marshal(trajectoryRunsCursor{AfterRunID: afterRunID})
	return base64.RawURLEncoding.EncodeToString(b)
}

func decodeTrajectoryRunsCursor(cursor string) (string, error) {
	if cursor == "" {
		return "", nil
	}
	raw, err := base64.RawURLEncoding.DecodeString(cursor)
	if err != nil {
		return "", fmt.Errorf("invalid cursor")
	}
	var c trajectoryRunsCursor
	if err := json.Unmarshal(raw, &c); err != nil || c.AfterRunID == "" {
		return "", fmt.Errorf("invalid cursor")
	}
	return c.AfterRunID, nil
}

type trajectorySessionsCursor struct {
	ParserVersion string `json:"pv"`
	InventorySeq  int    `json:"seq"`
	Offset        int    `json:"o"`
}

func encodeTrajectorySessionsCursor(pv string, seq, offset int) string {
	b, _ := json.Marshal(trajectorySessionsCursor{
		ParserVersion: pv,
		InventorySeq:  seq,
		Offset:        offset,
	})
	return base64.RawURLEncoding.EncodeToString(b)
}

func decodeTrajectorySessionsCursor(cursor string) (trajectorySessionsCursor, error) {
	raw, err := base64.RawURLEncoding.DecodeString(cursor)
	if err != nil {
		return trajectorySessionsCursor{}, fmt.Errorf("invalid cursor")
	}
	var c trajectorySessionsCursor
	if err := json.Unmarshal(raw, &c); err != nil {
		return trajectorySessionsCursor{}, fmt.Errorf("invalid cursor")
	}
	if err := telemetrycontract.ValidateParserVersion(c.ParserVersion); err != nil || c.InventorySeq < 0 || c.Offset < 0 {
		return trajectorySessionsCursor{}, fmt.Errorf("invalid cursor")
	}
	return c, nil
}

// handleAgentTrajectoryRunsList serves
// GET /api/v1/agents/{id}/trajectory/runs.
//
// Lists runs for an agent along with their Track 2 ATIF conversion status
// (converted | parse_failed | pending | no_converter | unknown).
func (s *Server) handleAgentTrajectoryRunsList(w http.ResponseWriter, r *http.Request, id string) {
	if !s.experimentEnabled(experiments.TokenomicsTrajectoryCapture) {
		NotFound(w, "route")
		return
	}
	if r.Method != http.MethodGet {
		MethodNotAllowed(w, http.MethodGet)
		return
	}
	if !s.requireUserTrajectoryReadAuth(w, r) {
		return
	}

	ctx := r.Context()
	agent, err := s.store.GetAgent(ctx, id)
	if err != nil {
		writeErrorFromErr(w, err, "")
		return
	}
	if agent == nil {
		NotFound(w, "Agent")
		return
	}
	if !s.authorizeAgentTrajectoryRead(w, r, agent) {
		return
	}

	q := r.URL.Query()
	limit := defaultTrajectoryRunsLimit
	if limitStr := strings.TrimSpace(q.Get("limit")); limitStr != "" {
		n, err := strconv.Atoi(limitStr)
		if err != nil || n < 1 {
			ValidationError(w, "limit must be a positive integer", nil)
			return
		}
		if n > maxTrajectoryRunsLimit {
			n = maxTrajectoryRunsLimit
		}
		limit = n
	}
	afterRunID := ""
	if cursorStr := strings.TrimSpace(q.Get("cursor")); cursorStr != "" {
		after, err := decodeTrajectoryRunsCursor(cursorStr)
		if err != nil {
			ValidationError(w, "invalid cursor", nil)
			return
		}
		afterRunID = after
	}

	// Fetch one stable keyset page of committed runs (run_id ASC, afterRunID)
	// and resolve marker status per run on this page only, with bounded
	// parallelism so GCS latency stays well within CLI/UI deadlines.
	dbRuns, dbHasMore, err := s.store.ListCommittedTrajectoryRuns(ctx, agent.ProjectID, agent.ID, afterRunID, limit)
	if err != nil {
		writeErrorFromErr(w, err, "")
		return
	}

	validRuns := make([]*store.TrajectoryRunAggregate, 0, len(dbRuns))
	for _, agg := range dbRuns {
		if agg != nil {
			validRuns = append(validRuns, agg)
		}
	}

	hubID := s.usageLedgerHubID()
	stor := s.GetStorage()
	page := make([]telemetrycontract.TrajectoryRunSummary, len(validRuns))
	var (
		anyTruncated atomic.Bool
		firstErr     error
		firstErrRun  string
		errOnce      sync.Once
	)
	if len(validRuns) > 0 {
		listCtx, cancel := context.WithCancel(ctx)
		defer cancel()

		workers := maxTrajectoryRunsMarkerConcurrency
		if len(validRuns) < workers {
			workers = len(validRuns)
		}
		var nextIdx atomic.Int64
		var wg sync.WaitGroup
		wg.Add(workers)
		for wIdx := 0; wIdx < workers; wIdx++ {
			go func() {
				defer wg.Done()
				for {
					i := int(nextIdx.Add(1) - 1)
					if i >= len(validRuns) {
						return
					}
					if listCtx.Err() != nil {
						return
					}
					agg := validRuns[i]
					markers, runTrunc, listErr := listRunATIFMarkersBounded(listCtx, stor, hubID, agent.ProjectID, agent.ID, agg.RunID)
					if listErr != nil {
						errOnce.Do(func() {
							firstErr = listErr
							firstErrRun = agg.RunID
							cancel()
						})
						return
					}
					if runTrunc {
						anyTruncated.Store(true)
					}
					status, pv, seq := resolveRunStatusFromMarkers(markers, agg.Harness, runTrunc)
					lastCommitted := ""
					if agg.LastCommittedAt != nil {
						lastCommitted = agg.LastCommittedAt.UTC().Format(time.RFC3339Nano)
					}
					page[i] = telemetrycontract.TrajectoryRunSummary{
						RunID:            agg.RunID,
						Harness:          agg.Harness,
						ConversionStatus: status,
						ParserVersion:    pv,
						InventorySeq:     seq,
						SegmentCount:     agg.SegmentCount,
						RawBytes:         agg.RawBytes,
						LastCommittedAt:  lastCommitted,
					}
				}
			}()
		}
		wg.Wait()
	}
	if firstErr != nil {
		slog.ErrorContext(ctx, "trajectory runs list: storage listing failed",
			"agent_id", agent.ID, "project_id", agent.ProjectID, "run_id", firstErrRun, "error", firstErr)
		RuntimeError(w, "Failed to list converted trajectory runs")
		return
	}

	var nextCursor string
	if dbHasMore && len(page) > 0 {
		nextCursor = encodeTrajectoryRunsCursor(page[len(page)-1].RunID)
	}

	writeJSON(w, http.StatusOK, telemetrycontract.TrajectoryRunsListResponse{
		AgentID:    agent.ID,
		ProjectID:  agent.ProjectID,
		Runs:       page,
		NextCursor: nextCursor,
		Truncated:  anyTruncated.Load(),
	})
}

// handleAgentTrajectoryRunSessionsList serves
// GET /api/v1/agents/{id}/trajectory/runs/{runId}/sessions.
//
// Reads at most one bounded prefix listing of the run's ATIF prefix and at
// most one marker object (the latest complete sessions.p*.s*.json or latest
// failed.p*.s*.json). Never performs per-session HEAD calls.
func (s *Server) handleAgentTrajectoryRunSessionsList(w http.ResponseWriter, r *http.Request, id, runID string) {
	if !s.experimentEnabled(experiments.TokenomicsTrajectoryCapture) {
		NotFound(w, "route")
		return
	}
	if r.Method != http.MethodGet {
		MethodNotAllowed(w, http.MethodGet)
		return
	}
	if !s.requireUserTrajectoryReadAuth(w, r) {
		return
	}
	if err := telemetrycontract.ValidateTrajectoryPathID("run_id", runID); err != nil {
		ValidationError(w, err.Error(), nil)
		return
	}

	ctx := r.Context()
	agent, err := s.store.GetAgent(ctx, id)
	if err != nil {
		writeErrorFromErr(w, err, "")
		return
	}
	if agent == nil {
		NotFound(w, "Agent")
		return
	}
	if !s.authorizeAgentTrajectoryRead(w, r, agent) {
		return
	}

	q := r.URL.Query()
	limit := defaultTrajectorySessLimit
	if limitStr := strings.TrimSpace(q.Get("limit")); limitStr != "" {
		n, err := strconv.Atoi(limitStr)
		if err != nil || n < 1 || n > maxTrajectorySessLimit {
			ValidationError(w, fmt.Sprintf("limit must be between 1 and %d", maxTrajectorySessLimit), nil)
			return
		}
		limit = n
	}
	var (
		offset   int
		pinnedPV string
		pinnedSq int
		hasPin   bool
	)
	if cursorStr := strings.TrimSpace(q.Get("cursor")); cursorStr != "" {
		c, err := decodeTrajectorySessionsCursor(cursorStr)
		if err != nil {
			ValidationError(w, "invalid cursor", nil)
			return
		}
		pinnedPV = c.ParserVersion
		pinnedSq = c.InventorySeq
		offset = c.Offset
		hasPin = true
	}

	pvParam := strings.TrimSpace(q.Get("parser_version"))
	seqParam := strings.TrimSpace(q.Get("inventory_seq"))
	if pvParam != "" || seqParam != "" {
		if pvParam == "" || seqParam == "" {
			ValidationError(w, "parser_version and inventory_seq must be provided together", nil)
			return
		}
		if err := telemetrycontract.ValidateParserVersion(pvParam); err != nil {
			ValidationError(w, err.Error(), nil)
			return
		}
		parsedSeq, err := strconv.Atoi(seqParam)
		if err != nil || parsedSeq < 0 {
			ValidationError(w, "inventory_seq must be a non-negative integer", nil)
			return
		}
		if hasPin && (pinnedPV != pvParam || pinnedSq != parsedSeq) {
			ValidationError(w, "cursor release does not match parser_version and inventory_seq", nil)
			return
		}
		pinnedPV = pvParam
		pinnedSq = parsedSeq
		hasPin = true
	}

	hubID := s.usageLedgerHubID()
	stor := s.GetStorage()

	// Look up one raw segment for harness attribution and pending/no_converter detection.
	rawSegs, _, err := s.store.ListCommittedTrajectorySegments(ctx, store.TrajectorySegmentListFilter{
		ProjectID: agent.ProjectID,
		AgentID:   agent.ID,
		RunID:     runID,
		Limit:     1,
	})
	if err != nil {
		writeErrorFromErr(w, err, "")
		return
	}
	harness := ""
	if len(rawSegs) > 0 && rawSegs[0] != nil {
		harness = rawSegs[0].Harness
	}

	var indexPath, chosenPV string
	var chosenSeq int
	if hasPin {
		chosenPV = pinnedPV
		chosenSeq = pinnedSq
		indexPath = l1.CompletionMarkerObjectPath(hubID, agent.ProjectID, agent.ID, runID, chosenPV, chosenSeq)
	} else {
		markers, truncated, err := listRunATIFMarkersBounded(ctx, stor, hubID, agent.ProjectID, agent.ID, runID)
		if err != nil {
			slog.ErrorContext(ctx, "trajectory run sessions: storage listing failed",
				"agent_id", agent.ID, "project_id", agent.ProjectID, "run_id", runID, "error", err)
			RuntimeError(w, "Failed to list converted trajectory sessions")
			return
		}

		// If the per-run ATIF listing was truncated past the bound, never mislabel
		// the run or serve a potentially stale release.
		if truncated {
			writeJSON(w, http.StatusOK, telemetrycontract.TrajectoryRunSessionsResponse{
				AgentID:          agent.ID,
				ProjectID:        agent.ProjectID,
				RunID:            runID,
				Harness:          harness,
				ConversionStatus: telemetrycontract.TrajectoryConversionStatusUnknown,
				Sessions:         []telemetrycontract.TrajectorySessionSummary{},
			})
			return
		}

		if markers == nil || (markers.bestSessions == nil && markers.bestFailed == nil) {
			if len(rawSegs) == 0 {
				NotFound(w, "Trajectory run")
				return
			}
			writeJSON(w, http.StatusOK, telemetrycontract.TrajectoryRunSessionsResponse{
				AgentID:          agent.ID,
				ProjectID:        agent.ProjectID,
				RunID:            runID,
				Harness:          harness,
				ConversionStatus: conversionStatusWithoutMarker(harness),
				Sessions:         []telemetrycontract.TrajectorySessionSummary{},
			})
			return
		}

		// Failed marker only (no complete sessions.p* marker).
		if markers.bestSessions == nil {
			resp := telemetrycontract.TrajectoryRunSessionsResponse{
				AgentID:          agent.ID,
				ProjectID:        agent.ProjectID,
				RunID:            runID,
				Harness:          harness,
				ConversionStatus: telemetrycontract.TrajectoryConversionStatusParseFailed,
				ParserVersion:    markers.bestFailed.ParserVersion,
				InventorySeq:     markers.bestFailed.InventorySeq,
				Sessions:         []telemetrycontract.TrajectorySessionSummary{},
			}
			var fm l1.FailedMarker
			if err := readBoundedStorageJSON(ctx, stor, markers.bestFailed.ObjectPath, atifMaxFailedMarkerBytes, &fm); err != nil {
				slog.WarnContext(ctx, "trajectory run sessions: failed to read failed marker",
					"agent_id", agent.ID, "run_id", runID, "error", err)
			} else {
				resp.FailureReason = fm.Reason
			}
			writeJSON(w, http.StatusOK, resp)
			return
		}

		chosenPV = markers.bestSessions.ParserVersion
		chosenSeq = markers.bestSessions.InventorySeq
		indexPath = markers.bestSessions.ObjectPath
	}

	// Read the chosen (latest or cursor-pinned) session index.
	var idx l1.SessionIndex
	if err := readBoundedStorageJSON(ctx, stor, indexPath, atifMaxSessionIndexBytes, &idx); err != nil {
		if errors.Is(err, storage.ErrNotFound) {
			NotFound(w, "Trajectory run")
			return
		}
		if errors.Is(err, errTrajectoryObjectTooLarge) {
			writeError(w, http.StatusBadGateway, ErrCodeRuntimeError,
				"Trajectory session index exceeds maximum supported size", nil)
			return
		}
		slog.ErrorContext(ctx, "trajectory run sessions: failed to read session index",
			"agent_id", agent.ID, "run_id", runID, "error", err)
		RuntimeError(w, "Failed to read trajectory session index")
		return
	}

	pv := idx.ParserVersion
	if pv == "" {
		pv = chosenPV
	}
	seq := idx.InventorySeq
	if seq == 0 {
		seq = chosenSeq
	}

	var slice []l1.SessionIndexEntry
	var nextCursor string
	if offset < len(idx.Sessions) {
		end := offset + limit
		if end < len(idx.Sessions) {
			nextCursor = encodeTrajectorySessionsCursor(pv, seq, end)
		} else {
			end = len(idx.Sessions)
		}
		slice = idx.Sessions[offset:end]
	}

	summaries := make([]telemetrycontract.TrajectorySessionSummary, 0, len(slice))
	for _, entry := range slice {
		hasATIF := entry.ATIFObject != nil && strings.TrimSpace(*entry.ATIFObject) != ""
		summaries = append(summaries, telemetrycontract.TrajectorySessionSummary{
			SessionID:          entry.SessionID,
			NativeRelativePath: entry.NativeRelativePath,
			IsSubagent:         entry.IsSubagent,
			ParentSessionID:    entry.ParentSessionID,
			StepCount:          entry.StepCount,
			NormalizeStatus:    entry.NormalizeStatus,
			ParseErrorCount:    entry.ParseErrorCount,
			FirstError:         entry.FirstError,
			HasATIF:            hasATIF,
			ParserVersion:      pv,
			InventorySeq:       seq,
			ATIFSchemaVersion:  idx.ATIFSchemaVersion,
			FileFormat:         atifResponseFileFormat(idx.FileFormat),
		})
	}

	writeJSON(w, http.StatusOK, telemetrycontract.TrajectoryRunSessionsResponse{
		AgentID:               agent.ID,
		ProjectID:             agent.ProjectID,
		RunID:                 runID,
		Harness:               harness,
		ConversionStatus:      telemetrycontract.TrajectoryConversionStatusConverted,
		ParserVersion:         pv,
		InventorySeq:          seq,
		ATIFSchemaVersion:     idx.ATIFSchemaVersion,
		FileFormat:            atifResponseFileFormat(idx.FileFormat),
		ConvertedAt:           idx.ConvertedAt,
		AttributionConflicts:  idx.AttributionConflicts,
		AttributionIncomplete: idx.AttributionIncomplete,
		Sessions:              summaries,
		NextCursor:            nextCursor,
	})
}

type trajectoryATIFReadAuditSummary struct {
	ProjectID     string `json:"project_id"`
	AgentID       string `json:"agent_id"`
	RunID         string `json:"run_id"`
	SessionID     string `json:"session_id"`
	ParserVersion string `json:"parser_version"`
	InventorySeq  int    `json:"inventory_seq"`
	ObjectPath    string `json:"object_path"`
}

// atifResponseFileFormat normalizes the index-supplied (untrusted) file_format
// against the closed allowlist ("json", "jsonl"), falling back to "json" so
// clients can safely treat it as a filename extension.
func atifResponseFileFormat(raw string) string {
	return telemetrycontract.NormalizeATIFFileFormat(raw)
}

func atifContentTypeAndEncoding(fileFormat, basename string) (contentType, contentEncoding string) {
	if strings.HasSuffix(basename, ".gz") {
		return trajectoryContentTypeGzip, telemetrycontract.TrajectoryContentEncodingGzip
	}
	if fileFormat == telemetrycontract.ATIFFileFormatJSONL || (fileFormat == "" && strings.HasSuffix(basename, ".jsonl")) {
		return trajectoryContentTypeNDJSON, "identity"
	}
	if fileFormat == "" || fileFormat == telemetrycontract.ATIFFileFormatJSON {
		return trajectoryContentTypeJSON, "identity"
	}
	return trajectoryContentTypeBinary, "identity"
}

func atifDownloadHMACTarget(runID, sessionID string) string {
	return runID + "\x00" + sessionID
}

// handleAgentTrajectorySessionATIFDownload serves
// GET /api/v1/agents/{id}/trajectory/runs/{runId}/sessions/{sessionId}/download.
//
// Writes a mandatory read-audit row synchronously BEFORE signing or returning
// any download URL. If the audit write fails, the request fails and no URL is
// issued.
func (s *Server) handleAgentTrajectorySessionATIFDownload(w http.ResponseWriter, r *http.Request, id, runID, sessionID string) {
	if !s.experimentEnabled(experiments.TokenomicsTrajectoryCapture) {
		NotFound(w, "route")
		return
	}
	if r.Method != http.MethodGet {
		MethodNotAllowed(w, http.MethodGet)
		return
	}
	if !s.requireUserTrajectoryReadAuth(w, r) {
		return
	}
	if err := telemetrycontract.ValidateTrajectoryPathID("run_id", runID); err != nil {
		ValidationError(w, err.Error(), nil)
		return
	}
	if err := telemetrycontract.ValidateTrajectoryPathID("session_id", sessionID); err != nil {
		ValidationError(w, err.Error(), nil)
		return
	}

	ctx := r.Context()
	agent, err := s.store.GetAgent(ctx, id)
	if err != nil {
		writeErrorFromErr(w, err, "")
		return
	}
	if agent == nil {
		NotFound(w, "Agent")
		return
	}
	if !s.authorizeAgentTrajectoryRead(w, r, agent) {
		return
	}

	stor := s.GetStorage()
	if stor == nil {
		RuntimeError(w, "Hub storage is not configured")
		return
	}

	hubID := s.usageLedgerHubID()
	q := r.URL.Query()
	modeParam := strings.TrimSpace(q.Get("mode"))
	var forceHubProxy bool
	switch modeParam {
	case "", "download":
		forceHubProxy = false
	case "view":
		forceHubProxy = true
	default:
		ValidationError(w, "mode must be download or view", nil)
		return
	}
	pvParam := strings.TrimSpace(q.Get("parser_version"))
	seqParam := strings.TrimSpace(q.Get("inventory_seq"))

	var indexPath, pv string
	var seq int
	if pvParam != "" || seqParam != "" {
		if pvParam == "" || seqParam == "" {
			ValidationError(w, "parser_version and inventory_seq must be provided together", nil)
			return
		}
		if err := telemetrycontract.ValidateParserVersion(pvParam); err != nil {
			ValidationError(w, err.Error(), nil)
			return
		}
		parsedSeq, err := strconv.Atoi(seqParam)
		if err != nil || parsedSeq < 0 {
			ValidationError(w, "inventory_seq must be a non-negative integer", nil)
			return
		}
		pv = pvParam
		seq = parsedSeq
		indexPath = l1.CompletionMarkerObjectPath(hubID, agent.ProjectID, agent.ID, runID, pv, seq)
	} else {
		markers, truncated, err := listRunATIFMarkersBounded(ctx, stor, hubID, agent.ProjectID, agent.ID, runID)
		if err != nil {
			slog.ErrorContext(ctx, "trajectory ATIF download: storage listing failed",
				"agent_id", agent.ID, "run_id", runID, "error", err)
			RuntimeError(w, "Failed to locate converted trajectory release")
			return
		}
		if truncated {
			RuntimeError(w, "Trajectory run listing exceeded maximum object bound")
			return
		}
		if markers == nil || markers.bestSessions == nil {
			NotFound(w, "Trajectory session")
			return
		}
		pv = markers.bestSessions.ParserVersion
		seq = markers.bestSessions.InventorySeq
		indexPath = markers.bestSessions.ObjectPath
	}

	var idx l1.SessionIndex
	if err := readBoundedStorageJSON(ctx, stor, indexPath, atifMaxSessionIndexBytes, &idx); err != nil {
		if errors.Is(err, storage.ErrNotFound) {
			NotFound(w, "Trajectory session")
			return
		}
		if errors.Is(err, errTrajectoryObjectTooLarge) {
			writeError(w, http.StatusBadGateway, ErrCodeRuntimeError,
				"Trajectory session index exceeds maximum supported size", nil)
			return
		}
		slog.ErrorContext(ctx, "trajectory ATIF download: failed to read session index",
			"agent_id", agent.ID, "run_id", runID, "error", err)
		RuntimeError(w, "Failed to read trajectory session index")
		return
	}

	var matched *l1.SessionIndexEntry
	for i := range idx.Sessions {
		if idx.Sessions[i].SessionID == sessionID {
			matched = &idx.Sessions[i]
			break
		}
	}
	if matched == nil || matched.ATIFObject == nil || strings.TrimSpace(*matched.ATIFObject) == "" {
		NotFound(w, "Trajectory session")
		return
	}

	basename, err := l1.ValidateATIFObjectPath(hubID, agent.ProjectID, agent.ID, runID, *matched.ATIFObject)
	if err != nil {
		slog.ErrorContext(ctx, "trajectory ATIF download: session index atif_object failed path containment",
			"agent_id", agent.ID, "run_id", runID, "session_id", sessionID, "error", err)
		RuntimeError(w, "Trajectory session object path failed validation")
		return
	}
	objectPath := l1.ATIFRunPrefix(hubID, agent.ProjectID, agent.ID, runID) + basename
	contentType, contentEncoding := atifContentTypeAndEncoding(idx.FileFormat, basename)

	// Mandatory synchronous read-audit write BEFORE issuing any signed URL.
	now := s.trajectoryNow().Truncate(time.Microsecond)
	auditSummary := trajectoryATIFReadAuditSummary{
		ProjectID:     agent.ProjectID,
		AgentID:       agent.ID,
		RunID:         runID,
		SessionID:     sessionID,
		ParserVersion: pv,
		InventorySeq:  seq,
		ObjectPath:    objectPath,
	}
	summaryBytes, err := json.Marshal(auditSummary)
	if err != nil {
		RuntimeError(w, "Failed to serialize trajectory read audit record")
		return
	}
	auditRecord := &store.MutationAuditRecord{
		Timestamp:    now,
		MutationType: mutationTypeTrajectoryATIFRead,
		TargetType:   trajectoryATIFReadAuditTargetType,
		TargetID:     runID + "/" + sessionID,
		AfterSummary: string(summaryBytes),
	}
	auditActorFromContext(ctx).ApplyActor(auditRecord)
	if err := s.store.CreateMutationAudit(ctx, auditRecord); err != nil {
		slog.ErrorContext(ctx, "trajectory ATIF download: mandatory read-audit write failed",
			"agent_id", agent.ID, "project_id", agent.ProjectID, "run_id", runID, "session_id", sessionID, "error", err)
		writeError(w, http.StatusInternalServerError, ErrCodeInternalError,
			"Failed to record trajectory read audit", nil)
		return
	}

	downloadURL, expiresAt, err := s.buildTrajectoryATIFDownloadURL(ctx, r, stor, agent.ID, runID, sessionID, basename, objectPath, contentType, forceHubProxy, now)
	if err != nil {
		slog.ErrorContext(ctx, "trajectory ATIF download: failed to issue signed URL",
			"agent_id", agent.ID, "run_id", runID, "session_id", sessionID, "provider", stor.Provider(), "error", err)
		RuntimeError(w, "Failed to issue trajectory ATIF download URL")
		return
	}

	w.Header().Set("Cache-Control", "no-store")
	writeJSON(w, http.StatusOK, telemetrycontract.TrajectorySessionATIFDownloadResponse{
		AgentID:           agent.ID,
		RunID:             runID,
		SessionID:         sessionID,
		ParserVersion:     pv,
		InventorySeq:      seq,
		ATIFSchemaVersion: idx.ATIFSchemaVersion,
		FileFormat:        atifResponseFileFormat(idx.FileFormat),
		ContentEncoding:   contentEncoding,
		URL:               downloadURL,
		Method:            http.MethodGet,
		ExpiresAt:         expiresAt.UTC().Format(time.RFC3339),
		ContentType:       contentType,
	})
}

func (s *Server) buildTrajectoryATIFDownloadURL(
	ctx context.Context,
	r *http.Request,
	stor storage.Storage,
	agentID, runID, sessionID, basename, objectPath, contentType string,
	forceHubProxy bool,
	now time.Time,
) (string, time.Time, error) {
	ttl := s.trajectoryDownloadURLTTLDuration()
	expiresAt := now.Add(ttl)
	disposition := fmt.Sprintf("attachment; filename=%q", basename)

	if !forceHubProxy && storage.SupportsRemoteSignedURLs(stor) {
		signed, err := stor.GenerateSignedURL(ctx, objectPath, storage.SignedURLOptions{
			Method:                     http.MethodGet,
			Expires:                    ttl,
			ResponseContentType:        contentType,
			ResponseContentDisposition: disposition,
		})
		if err == nil && signed != nil && signed.URL != "" {
			exp := signed.Expires
			if exp.IsZero() {
				exp = expiresAt
			}
			return signed.URL, exp, nil
		}
		slog.WarnContext(ctx, "trajectory ATIF download: object storage signed GET unavailable; falling back to Hub-proxied HMAC URL",
			"provider", stor.Provider(), "agent_id", agentID, "run_id", runID, "session_id", sessionID, "error", err)
	}

	sigQuery, err := s.signTrajectoryDownloadURL(agentID, atifDownloadHMACTarget(runID, sessionID), trajectoryDownloadKindATIF, objectPath, expiresAt)
	if err != nil {
		return "", time.Time{}, err
	}
	downloadURL := s.proxyBaseURL(r) +
		telemetrycontract.TrajectorySessionATIFContentAgentPath(agentID, runID, sessionID) +
		"?" + sigQuery + "&" + trajectoryDownloadObjParam + "=" + url.QueryEscape(basename)
	return downloadURL, expiresAt, nil
}

// handleAgentTrajectorySessionATIFContentRead serves
// GET /api/v1/agents/{id}/trajectory/runs/{runId}/sessions/{sessionId}/content.
//
// Authorized exclusively by the short-lived HMAC capability URL issued by the
// audit-logged download endpoint. Unsigned, expired, or tampered requests fail
// uniformly with 403 before any storage access.
func (s *Server) handleAgentTrajectorySessionATIFContentRead(w http.ResponseWriter, r *http.Request, id, runID, sessionID string) {
	if !s.experimentEnabled(experiments.TokenomicsTrajectoryCapture) {
		NotFound(w, "route")
		return
	}
	if r.Method != http.MethodGet {
		MethodNotAllowed(w, http.MethodGet)
		return
	}

	// Validate signature shape, expiry, kind, and object basename BEFORE any
	// store or storage lookup (uniform 403, no existence oracle).
	kid, exp, gotSig, ok := s.parseTrajectoryDownloadSigParams(r, s.trajectoryNow())
	if !ok {
		writeError(w, http.StatusForbidden, ErrCodeForbidden,
			"Invalid or expired trajectory download signature", nil)
		return
	}
	if strings.TrimSpace(r.URL.Query().Get(trajectoryDownloadKindParam)) != trajectoryDownloadKindATIF {
		writeError(w, http.StatusForbidden, ErrCodeForbidden,
			"Invalid or expired trajectory download signature", nil)
		return
	}
	if err := telemetrycontract.ValidateTrajectoryPathID("run_id", runID); err != nil {
		writeError(w, http.StatusForbidden, ErrCodeForbidden,
			"Invalid or expired trajectory download signature", nil)
		return
	}
	if err := telemetrycontract.ValidateTrajectoryPathID("session_id", sessionID); err != nil {
		writeError(w, http.StatusForbidden, ErrCodeForbidden,
			"Invalid or expired trajectory download signature", nil)
		return
	}
	basename := strings.TrimSpace(r.URL.Query().Get(trajectoryDownloadObjParam))
	if err := l1.ValidateATIFBasename(basename); err != nil {
		writeError(w, http.StatusForbidden, ErrCodeForbidden,
			"Invalid or expired trajectory download signature", nil)
		return
	}

	ctx := r.Context()
	agent, err := s.store.GetAgent(ctx, id)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			writeError(w, http.StatusForbidden, ErrCodeForbidden,
				"Invalid or expired trajectory download signature", nil)
			return
		}
		writeErrorFromErr(w, err, "")
		return
	}
	if agent == nil || agent.ProjectID == "" {
		writeError(w, http.StatusForbidden, ErrCodeForbidden,
			"Invalid or expired trajectory download signature", nil)
		return
	}

	objectPath := l1.ATIFRunPrefix(s.usageLedgerHubID(), agent.ProjectID, agent.ID, runID) + basename
	if !s.matchTrajectoryDownloadMAC(kid, exp, gotSig, agent.ID, atifDownloadHMACTarget(runID, sessionID), trajectoryDownloadKindATIF, objectPath) {
		writeError(w, http.StatusForbidden, ErrCodeForbidden,
			"Invalid or expired trajectory download signature", nil)
		return
	}

	stor := s.GetStorage()
	if stor == nil {
		RuntimeError(w, "Hub storage is not configured")
		return
	}

	rc, _, err := stor.Download(ctx, objectPath)
	if err != nil {
		if errors.Is(err, storage.ErrNotFound) {
			NotFound(w, "Trajectory session content")
			return
		}
		slog.ErrorContext(ctx, "trajectory ATIF content download failed",
			"agent_id", agent.ID, "run_id", runID, "session_id", sessionID, "error", err)
		RuntimeError(w, "Failed to read trajectory session content")
		return
	}
	defer func() { _ = rc.Close() }()

	contentType, _ := atifContentTypeAndEncoding("", basename)
	w.Header().Set("Content-Type", contentType)
	w.Header().Set("Content-Disposition", fmt.Sprintf("attachment; filename=%q", basename))
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.WriteHeader(http.StatusOK)
	_, _ = io.Copy(w, rc)
}
