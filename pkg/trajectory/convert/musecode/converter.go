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

// Package musecode implements the Track 2 L1 Go trajectory converter for Meta
// Muse Code native session JSONL transcripts
// (~/.local/share/muse/sessions/**/session.jsonl).
//
// Isolation invariant (AC8): this package lives under pkg/trajectory/convert/
// and must never be imported by pkg/hub or pkg/runtimebroker.
package musecode

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"math"
	"path"
	"strconv"
	"strings"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/telemetrycontract"
	atifv18 "github.com/GoogleCloudPlatform/scion/pkg/trajectory/atif/v1_8"
	atifv2 "github.com/GoogleCloudPlatform/scion/pkg/trajectory/atif/v2"
	"github.com/GoogleCloudPlatform/scion/pkg/trajectory/convert"
	"github.com/GoogleCloudPlatform/scion/pkg/trajectory/convert/kit"
)

const (
	// HarnessName is the canonical Scion harness identifier for Muse Code.
	HarnessName = "muse-code"

	// ParserVersionName is the converter parser_version for this implementation.
	ParserVersionName = "muse-code-1"

	// sessionsRootPrefix is the home-relative root for Muse Code session logs.
	sessionsRootPrefix = ".local/share/muse/sessions/"

	// maxOpenSteps bounds the number of simultaneously buffered in-progress
	// agent steps per file so memory stays strictly O(1) per file.
	maxOpenSteps = 16

	// maxSeenEnvelopeIDs bounds the FIFO dedupe cache for envelope IDs and
	// (run_id, source_run_record_id) pairs used to suppress duplicate ATIF steps
	// on replayed runtime envelopes while keeping heap O(1). Usage record
	// uniqueness is enforced run-wide by kit.DedupeGuard.
	maxSeenEnvelopeIDs = 8192

	// maxStepTextBytes pre-truncates huge step text/reasoning/tool content
	// before handing off to kit.Emitter's 1 MiB choke point.
	maxStepTextBytes = 256 * 1024

	// maxToolCallsPerStep bounds tool_calls buffered on one open agent step.
	maxToolCallsPerStep = 256

	// maxTimestampMicros caps Unix microsecond timestamps to year 9999 UTC so
	// Format(time.RFC3339Nano) always produces a valid 4-digit RFC3339 year.
	maxTimestampMicros = 253402300799_999999
	minTimestampMicros = 1_000_000 // >= 1970-01-01T00:00:01Z (rejects 0 / negative)
)

// testedMuseVersionPatterns lists Muse Code versions whose session.jsonl token
// semantics have been verified. Unknown non-empty versions still normalize, but
// degrade to token_status=unverified (contract v1 §4).
var testedMuseVersionPatterns = []string{
	"1.4.*",
}

// Converter implements convert.Converter for Muse Code transcripts.
type Converter struct{}

// New returns a new Muse Code trajectory converter.
func New() *Converter {
	return &Converter{}
}

func init() {
	convert.Register(New())
}

// Harness returns "muse-code".
func (*Converter) Harness() string { return HarnessName }

// ParserVersion returns "muse-code-1".
func (*Converter) ParserVersion() string { return ParserVersionName }

// ATIFSchemaVersion implements convert.Converter.
func (*Converter) ATIFSchemaVersion() string { return telemetrycontract.ATIFSchemaVersionV18 }

// pathSessionInfo holds session metadata derived from a native_relative_path.
type pathSessionInfo struct {
	rawSessionID       string
	isSubagent         bool
	rawParentSessionID string
	rawSubagentID      string
}

// parseSessionPath inspects a Muse Code session.jsonl path under
// .local/share/muse/sessions/ to determine fallback session ID and nested
// subagent/observer parent linkage.
//
// Standard layouts (Harbor muse_code.py:481-530):
//   - Root:     .local/share/muse/sessions/YYYY/MM/DD/<sid>/session.jsonl
//   - Subagent: .local/share/muse/sessions/YYYY/MM/DD/<parent>/<kind>/<child>/session.jsonl
//     (e.g. kind = "subagents" or "observers")
//   - Direct nested: .local/share/muse/sessions/YYYY/MM/DD/<parent>/<child>/session.jsonl
func parseSessionPath(relPath string) pathSessionInfo {
	trimmed := strings.TrimPrefix(relPath, sessionsRootPrefix)
	segs := strings.Split(trimmed, "/")
	// Drop trailing filename ("session.jsonl").
	if len(segs) >= 1 {
		segs = segs[:len(segs)-1]
	}
	switch {
	case len(segs) >= 6:
		// YYYY/MM/DD/<parent>/.../<kind>/<child>
		child := segs[len(segs)-1]
		parent := segs[len(segs)-3]
		if parent == "" {
			parent = segs[3]
		}
		return pathSessionInfo{
			rawSessionID:       child,
			isSubagent:         true,
			rawParentSessionID: parent,
			rawSubagentID:      child,
		}
	case len(segs) == 5:
		// YYYY/MM/DD/<parent>/<child>
		child := segs[4]
		parent := segs[3]
		return pathSessionInfo{
			rawSessionID:       child,
			isSubagent:         true,
			rawParentSessionID: parent,
			rawSubagentID:      child,
		}
	case len(segs) == 4:
		// YYYY/MM/DD/<root-sid>
		return pathSessionInfo{
			rawSessionID: segs[3],
		}
	case len(segs) >= 1 && segs[len(segs)-1] != "":
		return pathSessionInfo{
			rawSessionID: segs[len(segs)-1],
		}
	default:
		return pathSessionInfo{
			rawSessionID: kit.DefaultUnknownSessionID,
		}
	}
}

// --- Native Muse Code JSONL wire types (type-tolerant via kit.Flex*) ---

type rawEnvelope struct {
	SchemaVersion        kit.FlexInt64Ptr `json:"schema_version"`
	ID                   kit.FlexString   `json:"id"`
	Stream               json.RawMessage  `json:"stream"`
	Sequence             kit.FlexInt64Ptr `json:"sequence"`
	RecordedAt           json.RawMessage  `json:"recorded_at"`
	RecordType           kit.FlexString   `json:"record_type"`
	PayloadType          kit.FlexString   `json:"payload_type"`
	PayloadSchemaVersion kit.FlexInt64Ptr `json:"payload_schema_version"`
	Payload              json.RawMessage  `json:"payload"`
}

type rawStream struct {
	Kind kit.FlexString `json:"kind"`
	ID   kit.FlexString `json:"id"`
}

type rawPayload struct {
	Kind                    kit.FlexString   `json:"kind"`
	Record                  json.RawMessage  `json:"record"`
	RunID                   kit.FlexString   `json:"run_id"`
	SourceRunRecordID       kit.FlexString   `json:"source_run_record_id"`
	SourceRunRecordSequence kit.FlexInt64Ptr `json:"source_run_record_sequence"`
	Event                   json.RawMessage  `json:"event"`
}

type rawMetadataRecord struct {
	WorkspaceRoot kit.FlexString  `json:"workspace_root"`
	ProviderID    kit.FlexString  `json:"provider_id"`
	ModelID       kit.FlexString  `json:"model_id"`
	Build         json.RawMessage `json:"build"`
}

type rawBuildInfo struct {
	Semver kit.FlexString `json:"semver"`
}

type rawRunEvent struct {
	Kind             kit.FlexString  `json:"kind"`
	Prompt           kit.FlexString  `json:"prompt"`
	BaseInstructions kit.FlexString  `json:"base_instructions"`
	ResponseID       kit.FlexString  `json:"response_id"`
	MessageID        kit.FlexString  `json:"message_id"`
	Text             kit.FlexString  `json:"text"`
	Summary          kit.FlexString  `json:"summary"`
	Phase            kit.FlexString  `json:"phase"`
	Model            json.RawMessage `json:"model"`
	Status           kit.FlexString  `json:"status"`
	Error            kit.FlexString  `json:"error"`
	ToolCalls        json.RawMessage `json:"tool_calls"`
	Usage            json.RawMessage `json:"usage"`
	// Tool result fields (tool_result / tool_result_batch_committed)
	ToolCallID kit.FlexString  `json:"tool_call_id"`
	CallID     kit.FlexString  `json:"call_id"`
	Results    json.RawMessage `json:"results"`
}

type rawToolCall struct {
	CallID kit.FlexString  `json:"call_id"`
	ID     kit.FlexString  `json:"id"`
	Name   kit.FlexString  `json:"name"`
	Args   json.RawMessage `json:"args"`
}

type rawToolResult struct {
	ToolCallID kit.FlexString `json:"tool_call_id"`
	CallID     kit.FlexString `json:"call_id"`
	Text       kit.FlexString `json:"text"`
}

type rawUsage struct {
	InputTokens       kit.FlexInt64Ptr   `json:"input_tokens"`
	OutputTokens      kit.FlexInt64Ptr   `json:"output_tokens"`
	CachedTokens      kit.FlexInt64Ptr   `json:"cached_tokens"`
	CacheReadTokens   kit.FlexInt64Ptr   `json:"cache_read_tokens"`
	CachedInputTokens kit.FlexInt64Ptr   `json:"cached_input_tokens"`
	CacheWriteTokens  kit.FlexInt64Ptr   `json:"cache_write_tokens"`
	ReasoningTokens   kit.FlexInt64Ptr   `json:"reasoning_tokens"`
	CostUSD           kit.FlexFloat64Ptr `json:"cost_usd"`
}

// pendingStep buffers one in-progress Muse Code agent step until its tool
// results arrive or the turn/run ends.
type pendingStep struct {
	sessionID     string
	runID         string
	responseID    string
	timestamp     string
	endTimestamp  string
	modelName     string
	message       strings.Builder
	reasoning     strings.Builder
	toolCalls     []atifv18.ToolCall
	toolCallIndex map[string]bool
	observations  []atifv18.ObservationResult
	obsByCallID   map[string]int
	obsTimestamps map[string]string
	metrics       *atifv18.Metrics
	metricsV2     *atifv2.StepMetrics
	hasUsage      bool
}

func (p *pendingStep) hasContent() bool {
	return p.message.Len() > 0 ||
		p.reasoning.Len() > 0 ||
		len(p.toolCalls) > 0 ||
		len(p.observations) > 0 ||
		p.metrics != nil ||
		p.metricsV2 != nil
}

func (p *pendingStep) allToolCallsResolved() bool {
	if len(p.toolCallIndex) == 0 {
		return true
	}
	for cid := range p.toolCallIndex {
		if _, ok := p.obsByCallID[cid]; !ok {
			return false
		}
	}
	return true
}

// runState holds per-run shared converter state across all sorted files.
type runState struct {
	em                *kit.Emitter
	emV2              *kit.EmitterV2
	explicitVersion   string
	seenEnvelopeIDs   *kit.BoundedSet
	seenRunRecordIDs  *kit.BoundedSet
	systemStepEmitted map[string]bool
	seenActionIDs     map[string]map[string]int
}

func (rs *runState) isV2() bool { return rs.emV2 != nil }

func (rs *runState) sessions() *kit.SessionTracker {
	if rs.emV2 != nil {
		return rs.emV2.Sessions()
	}
	return rs.em.Sessions()
}

func (rs *runState) emitUsage(rec telemetrycontract.UsageRecordInput) error {
	if rs.emV2 != nil {
		return rs.emV2.EmitUsage(rec)
	}
	return rs.em.EmitUsage(rec)
}

func (rs *runState) uniqueActionID(sessionID, baseID string) string {
	if rs.seenActionIDs == nil {
		rs.seenActionIDs = make(map[string]map[string]int)
	}
	perSess := rs.seenActionIDs[sessionID]
	if perSess == nil {
		perSess = make(map[string]int)
		rs.seenActionIDs[sessionID] = perSess
	}
	n := perSess[baseID]
	perSess[baseID] = n + 1
	if n == 0 {
		return baseID
	}
	return kit.CapIdentifier(fmt.Sprintf("%s#%d", baseID, n+1), kit.DefaultMaxIdentifierBytes)
}

// fileState holds bounded per-file streaming state.
type fileState struct {
	rs           *runState
	relPath      string
	pathInfo     pathSessionInfo
	normParentID string
	subagentID   string
	curSession   *kit.Session
	currentModel string
	currentVer   string
	currentRunID string
	openSteps    []*pendingStep
	lineNo       int
}

// Convert transforms Muse Code session.jsonl files into Track 2 L1 records.
func (c *Converter) Convert(ctx context.Context, in convert.Input, emit func(convert.Record) error) error {
	explicitVer := normalizeMuseVersion(strings.TrimSpace(in.HarnessVersion))
	sessions := kit.NewSessionTracker(0, explicitVer)
	em, err := kit.NewEmitter(kit.Config{
		Harness:       HarnessName,
		ParserVersion: ParserVersionName,
		AgentName:     HarnessName,
		Sessions:      sessions,
	}, emit)
	if err != nil {
		return err
	}

	rs := &runState{
		em:                em,
		explicitVersion:   explicitVer,
		seenEnvelopeIDs:   kit.NewBoundedSet(maxSeenEnvelopeIDs),
		seenRunRecordIDs:  kit.NewBoundedSet(maxSeenEnvelopeIDs),
		systemStepEmitted: make(map[string]bool),
	}

	files := kit.SortFiles(in.Files)
	for _, f := range files {
		if err := ctx.Err(); err != nil {
			return err
		}
		if f.Reader == nil {
			continue
		}
		if path.Base(f.NativeRelativePath) != "session.jsonl" {
			continue
		}
		if err := rs.convertFile(ctx, f); err != nil {
			return err
		}
	}

	return em.EmitAllSessionMeta(explicitVer, nil)
}

func (rs *runState) convertFile(ctx context.Context, f convert.File) error {
	pinfo := parseSessionPath(f.NativeRelativePath)
	var normParentID string
	var subagentID string
	if pinfo.isSubagent {
		normParentID = rs.sessions().NormalizeID(pinfo.rawParentSessionID)
		subagentID = kit.CapIdentifier(pinfo.rawSubagentID, kit.DefaultMaxIdentifierBytes)
	}

	fs := &fileState{
		rs:           rs,
		relPath:      f.NativeRelativePath,
		pathInfo:     pinfo,
		normParentID: normParentID,
		subagentID:   subagentID,
		currentVer:   rs.explicitVersion,
	}

	br := bufio.NewReaderSize(f.Reader, 64*1024)
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		line, readErr := br.ReadBytes('\n')
		if readErr != nil && readErr != io.EOF {
			return fmt.Errorf("read %s: %w", f.NativeRelativePath, readErr)
		}
		if readErr == io.EOF {
			// Ignore partial final line lacking a terminating newline (contract v1 §2).
			if len(line) > 0 && line[len(line)-1] != '\n' {
				if fs.curSession != nil {
					fs.curSession.AddStat("partial_trailing_lines", 1)
				}
				break
			}
			if len(line) == 0 {
				break
			}
		}

		trimmed := bytes.TrimSpace(line)
		if len(trimmed) == 0 {
			if readErr == io.EOF {
				break
			}
			continue
		}
		fs.lineNo++

		if err := fs.processLine(trimmed); err != nil {
			return err
		}

		if readErr == io.EOF {
			break
		}
	}

	return fs.flushAllOpenSteps()
}

func (fs *fileState) ensureSession(rawSID string) *kit.Session {
	if rawSID == "" {
		rawSID = fs.pathInfo.rawSessionID
	}
	subID := fs.subagentID
	if fs.pathInfo.isSubagent && subID == "" {
		subID = kit.CapIdentifier(rawSID, kit.DefaultMaxIdentifierBytes)
	}
	sess := fs.rs.sessions().Ensure(rawSID, fs.relPath, fs.pathInfo.isSubagent, fs.normParentID, subID)
	if fs.curSession != nil && fs.curSession.SessionID != sess.SessionID {
		// Session switched mid-file; flush any open steps belonging to the
		// previous session before switching.
		_ = fs.flushAllOpenSteps()
	}
	fs.curSession = sess
	return sess
}

func (fs *fileState) processLine(trimmed []byte) error {
	var env rawEnvelope
	if len(trimmed) == 0 || trimmed[0] != '{' {
		sess := fs.ensureSession("")
		sess.RecordParseError("expected JSON object envelope")
		return nil
	}
	if err := json.Unmarshal(trimmed, &env); err != nil {
		sess := fs.ensureSession("")
		sess.RecordParseError(fmt.Sprintf("invalid JSON: %v", err))
		return nil
	}

	var streamObj rawStream
	kit.DecodeJSONObjectIfObject(env.Stream, &streamObj)
	rawSID := strings.TrimSpace(string(streamObj.ID))
	sess := fs.ensureSession(rawSID)
	sess.AddStat("lines_read", 1)

	// Validate envelope schema_version (Harbor muse_code.py:590 requires == 1).
	if env.SchemaVersion.Val == nil || *env.SchemaVersion.Val != 1 {
		sess.RecordParseError("unsupported or missing envelope schema_version")
		return nil
	}

	var payload rawPayload
	if !kit.DecodeJSONObjectIfObject(env.Payload, &payload) {
		sess.RecordParseError("missing or non-object payload")
		return nil
	}

	envID := kit.CapIdentifier(strings.TrimSpace(string(env.ID)), kit.DefaultMaxIdentifierBytes)
	if envID != "" {
		envKey := sess.SessionID + "\x00" + envID
		if fs.rs.seenEnvelopeIDs.Has(envKey) {
			sess.AddStat("duplicate_envelopes_skipped", 1)
			return nil
		}
		fs.rs.seenEnvelopeIDs.Add(envKey)
	}

	kind := strings.TrimSpace(string(payload.Kind))
	switch kind {
	case "metadata":
		return fs.handleMetadata(sess, payload.Record)
	case "run":
		return fs.handleRunPayload(sess, &env, &payload, envID)
	default:
		// Ignore unknown payload kinds without losing the session.
		return nil
	}
}

func (fs *fileState) handleMetadata(sess *kit.Session, rawRecord json.RawMessage) error {
	var rec rawMetadataRecord
	if !kit.DecodeJSONObjectIfObject(rawRecord, &rec) {
		return nil
	}
	if modelID := kit.CapIdentifier(strings.TrimSpace(string(rec.ModelID)), kit.DefaultMaxIdentifierBytes); modelID != "" {
		fs.currentModel = modelID
		if sess.DefaultModel == "" {
			sess.DefaultModel = modelID
		}
	}
	var build rawBuildInfo
	if kit.DecodeJSONObjectIfObject(rec.Build, &build) {
		if sv := normalizeMuseVersion(kit.CapIdentifier(strings.TrimSpace(string(build.Semver)), kit.DefaultMaxIdentifierBytes)); sv != "" {
			fs.currentVer = sv
			if sess.AgentVersion == "" {
				sess.AgentVersion = sv
			}
		}
	}
	return nil
}

func (fs *fileState) handleRunPayload(sess *kit.Session, env *rawEnvelope, payload *rawPayload, envID string) error {
	runID := kit.CapIdentifier(strings.TrimSpace(string(payload.RunID)), kit.DefaultMaxIdentifierBytes)
	sourceRecID := kit.CapIdentifier(strings.TrimSpace(string(payload.SourceRunRecordID)), kit.DefaultMaxIdentifierBytes)

	if sourceRecID != "" {
		rrKey := sess.SessionID + "\x00" + sourceRecID
		if fs.rs.seenRunRecordIDs.Has(rrKey) {
			sess.AddStat("duplicate_run_records_skipped", 1)
			return nil
		}
		fs.rs.seenRunRecordIDs.Add(rrKey)
	}

	var ev rawRunEvent
	if !kit.DecodeJSONObjectIfObject(payload.Event, &ev) {
		sess.RecordParseError("missing or non-object run event")
		return nil
	}

	if runID != fs.currentRunID {
		if err := fs.flushAllOpenSteps(); err != nil {
			return err
		}
		fs.currentRunID = runID
	}

	ts := parseMuseTimestamp(env.RecordedAt)
	payloadSchemaVer := int64(0)
	if env.PayloadSchemaVersion.Val != nil {
		payloadSchemaVer = *env.PayloadSchemaVersion.Val
	}

	evKind := strings.TrimSpace(string(ev.Kind))
	switch evKind {
	case "started":
		if err := fs.flushAllOpenSteps(); err != nil {
			return err
		}
		prompt, _ := kit.TruncateText(string(ev.Prompt), maxStepTextBytes)
		return fs.emitSimpleStep(sess, "user", prompt, ts, "")

	case "model_request_configured":
		instructions := string(ev.BaseInstructions)
		if instructions != "" && !fs.rs.systemStepEmitted[sess.SessionID] {
			if err := fs.flushAllOpenSteps(); err != nil {
				return err
			}
			fs.rs.systemStepEmitted[sess.SessionID] = true
			text, _ := kit.TruncateText(instructions, maxStepTextBytes)
			return fs.emitSimpleStep(sess, "system", text, ts, "")
		}
		return nil

	case "model_response_created":
		respID := kit.CapIdentifier(strings.TrimSpace(string(ev.ResponseID)), kit.DefaultMaxIdentifierBytes)
		_, err := fs.openAgentStep(sess, runID, respID, ts)
		return err

	case "assistant_message_committed":
		respID := kit.CapIdentifier(strings.TrimSpace(string(ev.ResponseID)), kit.DefaultMaxIdentifierBytes)
		ps, err := fs.findOrOpenAgentStep(sess, runID, respID, ts)
		if err != nil {
			return err
		}
		appendBounded(&ps.message, string(ev.Text), "\n", maxStepTextBytes)
		return nil

	case "reasoning_committed", "reasoning_summary_committed":
		respID := kit.CapIdentifier(strings.TrimSpace(string(ev.ResponseID)), kit.DefaultMaxIdentifierBytes)
		ps, err := fs.findOrOpenAgentStep(sess, runID, respID, ts)
		if err != nil {
			return err
		}
		appendBounded(&ps.reasoning, string(ev.Text), "\n", maxStepTextBytes)
		return nil

	case "assistant_tool_calls_committed":
		respID := kit.CapIdentifier(strings.TrimSpace(string(ev.ResponseID)), kit.DefaultMaxIdentifierBytes)
		ps, err := fs.findOrOpenAgentStep(sess, runID, respID, ts)
		if err != nil {
			return err
		}
		var calls []rawToolCall
		if kit.DecodeJSONArrayIfArray(ev.ToolCalls, &calls) {
			for _, tc := range calls {
				if len(ps.toolCalls) >= maxToolCallsPerStep {
					break
				}
				cid := kit.CapIdentifier(strings.TrimSpace(string(tc.CallID)), kit.DefaultMaxIdentifierBytes)
				if cid == "" {
					cid = kit.CapIdentifier(strings.TrimSpace(string(tc.ID)), kit.DefaultMaxIdentifierBytes)
				}
				if cid == "" {
					cid = fmt.Sprintf("call_%d", len(ps.toolCalls)+1)
				}
				fname := kit.CapIdentifier(strings.TrimSpace(string(tc.Name)), kit.DefaultMaxIdentifierBytes)
				if fname == "" {
					fname = "unknown"
				}
				args := parseToolCallArgs(tc.Args)
				ps.toolCalls = append(ps.toolCalls, atifv18.ToolCall{
					ToolCallID:   cid,
					FunctionName: fname,
					Arguments:    args,
				})
				if ps.toolCallIndex == nil {
					ps.toolCallIndex = make(map[string]bool)
				}
				ps.toolCallIndex[cid] = true
			}
		}
		return nil

	case "model_completed":
		return fs.handleModelCompleted(sess, runID, sourceRecID, envID, ts, payloadSchemaVer, &ev)

	case "automated_review_completed":
		return fs.handleAutomatedReviewCompleted(sess, sourceRecID, envID, ts, payloadSchemaVer, &ev)

	case "tool_result":
		return fs.handleToolResults(sess, runID, ts, []rawToolResult{{
			ToolCallID: ev.ToolCallID,
			CallID:     ev.CallID,
			Text:       ev.Text,
		}}, false)

	case "tool_result_batch_committed":
		var results []rawToolResult
		if kit.DecodeJSONArrayIfArray(ev.Results, &results) {
			return fs.handleToolResults(sess, runID, ts, results, true)
		}
		return nil

	case "context_compaction_installed":
		if err := fs.flushAllOpenSteps(); err != nil {
			return err
		}
		if fs.rs.isV2() {
			return fs.emitCompactionStepV2(sess, ts)
		}
		return fs.emitSimpleStep(sess, "system", "Context compacted", ts, "")

	case "terminal":
		return fs.flushAllOpenSteps()

	default:
		return nil
	}
}

func (fs *fileState) handleModelCompleted(
	sess *kit.Session,
	runID, sourceRecID, envID, ts string,
	payloadSchemaVer int64,
	ev *rawRunEvent,
) error {
	respID := kit.CapIdentifier(strings.TrimSpace(string(ev.ResponseID)), kit.DefaultMaxIdentifierBytes)
	ps, err := fs.findOrOpenAgentStep(sess, runID, respID, ts)
	if err != nil {
		return err
	}

	evModel := decodeEventModel(ev.Model)
	if evModel != "" {
		fs.currentModel = evModel
		if sess.DefaultModel == "" {
			sess.DefaultModel = evModel
		}
		ps.modelName = evModel
	} else if ps.modelName == "" && fs.currentModel != "" {
		ps.modelName = fs.currentModel
	}

	dedupeKey := buildMuseDedupeKey(sourceRecID, envID, sess.SessionID, fs.lineNo)
	usageRec, metrics, metricsV2, malformedErr := fs.decodeUsage(sess, dedupeKey, ts, evModel, ev, payloadSchemaVer)
	if malformedErr != nil {
		sess.RecordParseError(malformedErr.Error())
	}
	if ts != "" {
		ps.endTimestamp = ts
	}
	if metrics != nil {
		ps.metrics = metrics
	}
	if metricsV2 != nil {
		ps.metricsV2 = metricsV2
	}
	ps.hasUsage = true

	if usageRec != nil {
		if ts == "" {
			sess.RecordParseError("model_completed missing valid recorded_at timestamp")
		} else {
			if err := fs.rs.emitUsage(*usageRec); err != nil {
				return err
			}
		}
	}

	// If this step has no unresolved tool calls, flush it now to keep memory O(1).
	if len(ps.toolCalls) == 0 || ps.allToolCallsResolved() {
		return fs.flushOpenStep(ps)
	}
	return nil
}

func (fs *fileState) handleAutomatedReviewCompleted(
	sess *kit.Session,
	sourceRecID, envID, ts string,
	payloadSchemaVer int64,
	ev *rawRunEvent,
) error {
	if err := fs.flushAllOpenSteps(); err != nil {
		return err
	}

	evModel := decodeEventModel(ev.Model)
	if evModel != "" && sess.DefaultModel == "" {
		sess.DefaultModel = evModel
	}

	dedupeKey := buildMuseDedupeKey(sourceRecID, envID, sess.SessionID, fs.lineNo)
	usageRec, metrics, metricsV2, malformedErr := fs.decodeUsage(sess, dedupeKey, ts, evModel, ev, payloadSchemaVer)
	if malformedErr != nil {
		sess.RecordParseError(malformedErr.Error())
	}

	if usageRec != nil {
		if ts == "" {
			sess.RecordParseError("automated_review_completed missing valid recorded_at timestamp")
		} else {
			if err := fs.rs.emitUsage(*usageRec); err != nil {
				return err
			}
		}
	}

	msgText := kit.FirstNonEmpty(strings.TrimSpace(string(ev.Summary)), strings.TrimSpace(string(ev.Text)))
	modelName := kit.FirstNonEmpty(evModel, fs.currentModel, sess.DefaultModel)
	if fs.rs.isV2() {
		return fs.emitAutomatedReviewStepV2(sess, ts, modelName, msgText, metricsV2)
	}

	msgText, _ = kit.TruncateText(msgText, maxStepTextBytes)
	stepID := fs.rs.em.Sessions().NextStepID(sess.SessionID)
	step := &atifv18.Step{
		StepID:    stepID,
		Timestamp: kit.OptStrPtr(ts),
		Source:    "agent",
		ModelName: kit.OptStrPtr(modelName),
		Message:   atifv18.TextMessage(msgText),
		Metrics:   metrics,
	}
	return fs.rs.em.EmitStep(sess.SessionID, step)
}

func textContentPtr(s string) *atifv18.MessageContent {
	mc := atifv18.TextMessage(s)
	return &mc
}

func (fs *fileState) handleToolResults(sess *kit.Session, runID, ts string, results []rawToolResult, isBatch bool) error {
	for _, r := range results {
		cid := kit.CapIdentifier(strings.TrimSpace(string(r.ToolCallID)), kit.DefaultMaxIdentifierBytes)
		if cid == "" {
			cid = kit.CapIdentifier(strings.TrimSpace(string(r.CallID)), kit.DefaultMaxIdentifierBytes)
		}
		text, _ := kit.TruncateText(string(r.Text), maxStepTextBytes)

		var target *pendingStep
		if cid != "" {
			for i := len(fs.openSteps) - 1; i >= 0; i-- {
				ps := fs.openSteps[i]
				if ps.sessionID == sess.SessionID && ps.runID == runID && ps.toolCallIndex[cid] {
					target = ps
					break
				}
			}
		}

		if target != nil {
			obsRes := atifv18.ObservationResult{
				SourceCallID: kit.OptStrPtr(cid),
				Content:      textContentPtr(text),
			}
			if target.obsByCallID == nil {
				target.obsByCallID = make(map[string]int)
			}
			if idx, exists := target.obsByCallID[cid]; exists {
				// A durable batch supersedes an earlier individual result (Harbor muse_code.py:851).
				target.observations[idx] = obsRes
			} else {
				target.obsByCallID[cid] = len(target.observations)
				target.observations = append(target.observations, obsRes)
			}
			if ts != "" {
				if target.obsTimestamps == nil {
					target.obsTimestamps = make(map[string]string)
				}
				target.obsTimestamps[cid] = ts
				target.endTimestamp = ts
			}
			// Only auto-flush on a durable batch so a later batch can supersede
			// earlier individual tool_result events for the same call_id.
			if isBatch && target.hasUsage && target.allToolCallsResolved() {
				if err := fs.flushOpenStep(target); err != nil {
					return err
				}
			}
			continue
		}

		// Orphan tool result (no matching open tool call): emit standalone agent
		// observation step (Harbor muse_code.py:844).
		if fs.rs.isV2() {
			if err := fs.emitOrphanToolResultV2(sess, ts, text); err != nil {
				return err
			}
			continue
		}
		stepID := fs.rs.em.Sessions().NextStepID(sess.SessionID)
		step := &atifv18.Step{
			StepID:    stepID,
			Timestamp: kit.OptStrPtr(ts),
			Source:    "agent",
			Message:   atifv18.TextMessage(""),
			Observation: &atifv18.Observation{
				Results: []atifv18.ObservationResult{{
					Content: textContentPtr(text),
				}},
			},
		}
		if err := fs.rs.em.EmitStep(sess.SessionID, step); err != nil {
			return err
		}
	}
	return nil
}

func (fs *fileState) openAgentStep(sess *kit.Session, runID, respID, ts string) (*pendingStep, error) {
	if len(fs.openSteps) >= maxOpenSteps {
		if err := fs.flushOpenStep(fs.openSteps[0]); err != nil {
			return nil, err
		}
	}
	ps := &pendingStep{
		sessionID:  sess.SessionID,
		runID:      runID,
		responseID: respID,
		timestamp:  ts,
		modelName:  kit.FirstNonEmpty(fs.currentModel, sess.DefaultModel),
	}
	fs.openSteps = append(fs.openSteps, ps)
	return ps, nil
}

func (fs *fileState) findOrOpenAgentStep(sess *kit.Session, runID, respID, ts string) (*pendingStep, error) {
	if respID != "" {
		for i := len(fs.openSteps) - 1; i >= 0; i-- {
			ps := fs.openSteps[i]
			if ps.sessionID == sess.SessionID && ps.runID == runID && ps.responseID == respID {
				return ps, nil
			}
		}
	}
	if len(fs.openSteps) > 0 {
		last := fs.openSteps[len(fs.openSteps)-1]
		if last.sessionID == sess.SessionID && last.runID == runID && (respID == "" || last.responseID == "") {
			if respID != "" {
				last.responseID = respID
			}
			return last, nil
		}
	}
	return fs.openAgentStep(sess, runID, respID, ts)
}

func (fs *fileState) flushOpenStep(target *pendingStep) error {
	idx := -1
	for i, ps := range fs.openSteps {
		if ps == target {
			idx = i
			break
		}
	}
	if idx < 0 {
		return nil
	}
	// Preserve creation order by flushing any earlier open steps before target.
	toFlush := fs.openSteps[:idx+1]
	fs.openSteps = fs.openSteps[idx+1:]
	for _, ps := range toFlush {
		if err := fs.emitPendingStep(ps); err != nil {
			return err
		}
	}
	return nil
}

func (fs *fileState) flushAllOpenSteps() error {
	if len(fs.openSteps) == 0 {
		return nil
	}
	toFlush := fs.openSteps
	fs.openSteps = nil
	for _, ps := range toFlush {
		if err := fs.emitPendingStep(ps); err != nil {
			return err
		}
	}
	return nil
}

func (fs *fileState) emitPendingStep(ps *pendingStep) error {
	if !ps.hasContent() {
		return nil
	}
	if fs.rs.isV2() {
		return fs.emitPendingStepV2(ps)
	}
	stepID := fs.rs.em.Sessions().NextStepID(ps.sessionID)
	step := &atifv18.Step{
		StepID:           stepID,
		Timestamp:        kit.OptStrPtr(ps.timestamp),
		Source:           "agent",
		ModelName:        kit.OptStrPtr(ps.modelName),
		Message:          atifv18.TextMessage(strings.TrimSpace(ps.message.String())),
		ReasoningContent: kit.OptStrPtr(strings.TrimSpace(ps.reasoning.String())),
		ToolCalls:        ps.toolCalls,
		Metrics:          ps.metrics,
	}
	if len(ps.observations) > 0 {
		step.Observation = &atifv18.Observation{Results: ps.observations}
	}
	return fs.rs.em.EmitStep(ps.sessionID, step)
}

func (fs *fileState) emitSimpleStep(sess *kit.Session, source, message, ts, modelName string) error {
	if fs.rs.isV2() {
		return fs.emitSimpleStepV2(sess, source, message, ts, modelName)
	}
	stepID := fs.rs.em.Sessions().NextStepID(sess.SessionID)
	step := &atifv18.Step{
		StepID:    stepID,
		Timestamp: kit.OptStrPtr(ts),
		Source:    source,
		ModelName: kit.OptStrPtr(modelName),
		Message:   atifv18.TextMessage(message),
	}
	return fs.rs.em.EmitStep(sess.SessionID, step)
}

// decodeUsage parses Muse Code's usage object from model_completed or
// automated_review_completed into a canonical UsageRecordInput and matching
// ATIF-v1.8 Metrics.
//
// Token semantics (fact sheet §6.3, harnesses/muse-code/dialect.yaml):
//   - input_tokens is inclusive of cache_read and cache_write ->
//     input = input_tokens - cacheRead - cacheWrite (InputDerivation="derived")
//   - cacheRead = cache_read_tokens ?? cached_input_tokens ?? cached_tokens
//   - cacheWrite = cache_write_tokens
//   - output_tokens is inclusive of reasoning_tokens -> output = output_tokens
//   - reasoning = reasoning_tokens
//   - cost_usd -> reported_cost_micros (USD, source "provider")
func (fs *fileState) decodeUsage(
	sess *kit.Session,
	dedupeKey, ts, evModel string,
	ev *rawRunEvent,
	payloadSchemaVer int64,
) (*telemetrycontract.UsageRecordInput, *atifv18.Metrics, *atifv2.StepMetrics, error) {
	status := telemetrycontract.UsageRecordStatusOK
	evStatus := strings.ToLower(strings.TrimSpace(string(ev.Status)))
	if strings.TrimSpace(string(ev.Error)) != "" || evStatus == "failed" || evStatus == "error" {
		status = telemetrycontract.UsageRecordStatusError
	}

	var u rawUsage
	hasUsageObj := kit.DecodeJSONObjectIfObject(ev.Usage, &u)
	if !hasUsageObj && status == telemetrycontract.UsageRecordStatusOK {
		// No usage object and not an error call: nothing to emit as usage_record.
		return nil, nil, nil, nil
	}

	var model, modelSource string
	if evModel != "" {
		model = evModel
		modelSource = telemetrycontract.ModelSourceEvent
	} else if fallback := kit.FirstNonEmpty(fs.currentModel, sess.DefaultModel); fallback != "" {
		model = fallback
		modelSource = telemetrycontract.ModelSourceConfigured
	} else {
		model = "unknown"
		modelSource = telemetrycontract.ModelSourceUnknown
	}

	rec := telemetrycontract.UsageRecordInput{
		SessionID:   sess.SessionID,
		DedupeKey:   dedupeKey,
		EventTS:     ts,
		Model:       model,
		ModelSource: modelSource,
		Status:      status,
		Calls:       1,
		IsSubagent:  sess.IsSubagent,
		SubagentID:  sess.SubagentID,
	}

	var malformedErr error
	checkNonNeg := func(name string, p *int64) int64 {
		if p == nil {
			return 0
		}
		if *p < 0 {
			if malformedErr == nil {
				malformedErr = fmt.Errorf("negative %s (%d)", name, *p)
			}
			return 0
		}
		return *p
	}

	// Priority: cache_read_tokens ?? cached_input_tokens ?? cached_tokens.
	cacheReadPtr := u.CacheReadTokens.Val
	if cacheReadPtr == nil {
		cacheReadPtr = u.CachedInputTokens.Val
	}
	if cacheReadPtr == nil {
		cacheReadPtr = u.CachedTokens.Val
	}

	inTotal := checkNonNeg("input_tokens", u.InputTokens.Val)
	cacheRead := checkNonNeg("cache_read_tokens", cacheReadPtr)
	cacheWrite := checkNonNeg("cache_write_tokens", u.CacheWriteTokens.Val)
	outTotal := checkNonNeg("output_tokens", u.OutputTokens.Val)
	reasoning := checkNonNeg("reasoning_tokens", u.ReasoningTokens.Val)

	if malformedErr == nil && u.InputTokens.Val != nil {
		if cacheRead > inTotal || cacheWrite > inTotal-cacheRead {
			malformedErr = fmt.Errorf("cache_read (%d) + cache_write (%d) exceeds input_tokens (%d)", cacheRead, cacheWrite, inTotal)
		}
	}

	if malformedErr != nil {
		rec.TokenStatus = telemetrycontract.TokenStatusMalformed
		return &rec, nil, nil, malformedErr
	}

	// Version gate: degrade to token_status=unverified when muse version is
	// known and untested (not matching 1.4.*) or payload_schema_version is
	// outside {1, 3}.
	ver := kit.FirstNonEmpty(fs.currentVer, sess.AgentVersion, fs.rs.explicitVersion)
	unverified := !kit.IsTestedHarnessVersion(ver, testedMuseVersionPatterns) ||
		(payloadSchemaVer != 0 && payloadSchemaVer != 1 && payloadSchemaVer != 3)

	if u.InputTokens.Val != nil {
		excl := inTotal - cacheRead - cacheWrite
		rec.Input = &excl
		rec.InputDerivation = telemetrycontract.InputDerivationDerived
	}
	if u.OutputTokens.Val != nil {
		out := outTotal
		rec.Output = &out
	}
	if cacheReadPtr != nil {
		cr := cacheRead
		rec.CacheRead = &cr
	}
	if u.CacheWriteTokens.Val != nil {
		cw := cacheWrite
		rec.CacheWrite = &cw
	}
	if u.ReasoningTokens.Val != nil {
		r := reasoning
		rec.Reasoning = &r
	}
	kit.ApplyCostUSD(&rec, u.CostUSD.Val)

	switch {
	case unverified:
		rec.TokenStatus = telemetrycontract.TokenStatusUnverified
	case rec.Input != nil && rec.Output != nil:
		rec.TokenStatus = telemetrycontract.TokenStatusReported
	case rec.Input != nil || rec.Output != nil || rec.CacheRead != nil || rec.CacheWrite != nil || rec.Reasoning != nil:
		rec.TokenStatus = telemetrycontract.TokenStatusPartial
	default:
		rec.TokenStatus = telemetrycontract.TokenStatusNotReported
	}

	if fs.rs.isV2() {
		return &rec, nil, buildATIFMetricsV2(&rec, u.CostUSD.Val), nil
	}
	metrics := buildATIFMetrics(&rec, u.CostUSD.Val)
	return &rec, metrics, nil, nil
}

func buildATIFMetrics(rec *telemetrycontract.UsageRecordInput, costUSD *float64) *atifv18.Metrics {
	if rec == nil {
		return nil
	}
	var promptPtr *int64
	if rec.Input != nil || rec.CacheRead != nil || rec.CacheWrite != nil {
		// Safe sum (already bounded by input_tokens when Input != nil).
		var total int64
		overflow := false
		for _, p := range []*int64{rec.Input, rec.CacheRead, rec.CacheWrite} {
			if p == nil {
				continue
			}
			if total > math.MaxInt64-*p {
				overflow = true
				break
			}
			total += *p
		}
		if !overflow {
			promptPtr = &total
		}
	}
	var costPtr *float64
	if costUSD != nil && !math.IsNaN(*costUSD) && !math.IsInf(*costUSD, 0) && *costUSD >= 0 {
		v := *costUSD
		costPtr = &v
	}

	scionExtra := map[string]any{
		"token_status": rec.TokenStatus,
		"dedupe_key":   rec.DedupeKey,
	}
	if rec.Input != nil {
		scionExtra["input"] = *rec.Input
	}
	if rec.Output != nil {
		scionExtra["output"] = *rec.Output
	}
	if rec.CacheRead != nil {
		scionExtra["cache_read"] = *rec.CacheRead
	}
	if rec.CacheWrite != nil {
		scionExtra["cache_write"] = *rec.CacheWrite
	}
	if rec.Reasoning != nil {
		scionExtra["reasoning"] = *rec.Reasoning
	}
	if rec.InputDerivation != "" {
		scionExtra["input_derivation"] = rec.InputDerivation
	}

	return &atifv18.Metrics{
		PromptTokens:     promptPtr,
		CompletionTokens: rec.Output,
		CachedTokens:     rec.CacheRead,
		CostUSD:          costPtr,
		Extra: map[string]any{
			"scion": scionExtra,
		},
	}
}

// buildMuseDedupeKey builds an injective, run-wide dedupe_key starting with
// "muse-code:" (required by ValidateUsageRecordLine). It keys on
// source_run_record_id alone when present (matching t3code) so records copied
// across observer/review paths under different run_ids or envelope IDs are
// never double-counted. Distinct tag prefixes prevent collisions across
// fallback tiers even if raw IDs contain ":" or "%".
func buildMuseDedupeKey(sourceRecID, envID, sessionID string, lineNo int) string {
	switch {
	case sourceRecID != "":
		return kit.BuildDedupeKey(HarnessName, "src", sourceRecID)
	case envID != "":
		return kit.BuildDedupeKey(HarnessName, "env", envID)
	default:
		return kit.BuildDedupeKey(HarnessName, "pos", sessionID, strconv.Itoa(lineNo))
	}
}

// decodeEventModel extracts an event's model identifier type-tolerantly,
// accepting either a JSON string ("muse-spark-1.2") or an object carrying
// model_id ({"model_id": "muse-spark-review"}), matching t3code's
// provider-muse schema. Returns "" for missing, empty, or other JSON types.
func decodeEventModel(raw json.RawMessage) string {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		return ""
	}
	if trimmed[0] == '"' {
		var s string
		if err := json.Unmarshal(trimmed, &s); err == nil {
			if s = strings.TrimSpace(s); s != "" {
				return kit.CapIdentifier(s, kit.DefaultMaxIdentifierBytes)
			}
		}
		return ""
	}
	var obj struct {
		ModelID kit.FlexString `json:"model_id"`
	}
	if kit.DecodeJSONObjectIfObject(trimmed, &obj) {
		if s := strings.TrimSpace(string(obj.ModelID)); s != "" {
			return kit.CapIdentifier(s, kit.DefaultMaxIdentifierBytes)
		}
	}
	return ""
}

// parseMuseTimestamp parses Muse Code's recorded_at field, which is normally
// an int64 Unix microsecond timestamp (Harbor muse_code.py:727-731), or
// optionally an RFC3339 string. Never fabricates a timestamp.
func parseMuseTimestamp(raw json.RawMessage) string {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		return ""
	}
	if trimmed[0] == '"' {
		var s string
		if err := json.Unmarshal(trimmed, &s); err != nil {
			return ""
		}
		return kit.NormalizeTimestampStrict(s)
	}
	// Numeric microseconds (int64 or finite float64).
	var i int64
	if err := json.Unmarshal(trimmed, &i); err == nil {
		if i < minTimestampMicros || i > maxTimestampMicros {
			return ""
		}
		return time.UnixMicro(i).UTC().Format(time.RFC3339Nano)
	}
	var f float64
	if err := json.Unmarshal(trimmed, &f); err == nil && !math.IsNaN(f) && !math.IsInf(f, 0) {
		if f < minTimestampMicros || f > maxTimestampMicros {
			return ""
		}
		return time.UnixMicro(int64(f)).UTC().Format(time.RFC3339Nano)
	}
	return ""
}

// parseToolCallArgs decodes Muse's tool_calls[].args (either a JSON-encoded
// string containing an object, or a direct JSON object, or arbitrary value)
// into a map[string]any suitable for ATIF ToolCall.Arguments.
func parseToolCallArgs(raw json.RawMessage) map[string]any {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		return map[string]any{}
	}
	if trimmed[0] == '{' {
		var m map[string]any
		if json.Unmarshal(trimmed, &m) == nil && m != nil {
			return m
		}
	}
	if trimmed[0] == '"' {
		var s string
		if json.Unmarshal(trimmed, &s) == nil {
			var m map[string]any
			if len(s) > 0 && s[0] == '{' && json.Unmarshal([]byte(s), &m) == nil && m != nil {
				return m
			}
			trunc, _ := kit.TruncateText(s, maxStepTextBytes)
			return map[string]any{"raw": trunc}
		}
	}
	var anyVal any
	if json.Unmarshal(trimmed, &anyVal) == nil {
		return map[string]any{"raw": anyVal}
	}
	return map[string]any{}
}

// normalizeMuseVersion strips an optional "Muse Code " prefix and parenthetical
// wrapper (e.g. "Muse Code 1.4.25 (1.4.25-R9361.1)" -> "1.4.25") so version
// pattern matching works on both bare semver and CLI --version strings.
func normalizeMuseVersion(v string) string {
	v = strings.TrimSpace(v)
	if v == "" {
		return ""
	}
	v = strings.TrimPrefix(v, "Muse Code ")
	v = strings.TrimPrefix(v, "muse ")
	if idx := strings.IndexByte(v, ' '); idx > 0 {
		v = v[:idx]
	}
	return strings.TrimSpace(v)
}

func appendBounded(sb *strings.Builder, text, sep string, maxBytes int) {
	if text == "" || sb.Len() >= maxBytes {
		return
	}
	if sb.Len() > 0 && sep != "" {
		sb.WriteString(sep)
	}
	rem := maxBytes - sb.Len()
	if rem <= 0 {
		return
	}
	if len(text) > rem {
		trunc, _ := kit.TruncateText(text, rem)
		sb.WriteString(trunc)
		return
	}
	sb.WriteString(text)
}
