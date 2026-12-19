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

// Package codex implements the whole-run, streaming, deterministic Track 2 L1
// Go converter for Codex CLI native session rollout transcripts
// (.codex/sessions/YYYY/MM/DD/rollout-<timestamp>-<thread-uuid>.jsonl).
//
// Built on pkg/trajectory/convert/kit so all Track 2 L1 output invariants
// (<= 1 MiB lines, L1 + ATIF-v1.8 schema validity, run-wide dedupe_key
// uniqueness, single session_meta per session, 256-byte session_id cap,
// 10,000 sessions/run cap, strict timestamps, O(requests) memory) hold by
// construction.
package codex

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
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
	// HarnessName is the canonical harness identifier for Codex CLI.
	HarnessName = "codex"
	// ParserVersion is the Track 2 L1 parser version emitted by this converter.
	ParserVersion = "codex-1"
	// AgentName is the ATIF agent.name emitted in session_meta.
	AgentName = "codex"

	// forkBurstWindow is the duration after session_meta.timestamp within
	// which copied parent history in a forked session may appear without new
	// model output.
	forkBurstWindow = time.Second

	// maxPendingToolCalls caps buffered tool calls on one open agent turn so
	// adversarial tool bursts cannot grow memory unboundedly.
	maxPendingToolCalls = 64
	// maxPendingObservations caps buffered observations on one open agent turn.
	maxPendingObservations = 64
	// maxPendingTextBytes caps buffered text/reasoning bytes on one open agent
	// turn before flushing.
	maxPendingTextBytes = 256 * 1024
	// maxUnmatchedRecordSigs bounds the per-file window of emitted
	// token_usage_record signatures awaiting their paired event_msg/token_count
	// so out-of-order record/count pairs still suppress in O(1) memory. Real
	// Codex rollouts alternate strictly (at most 1 outstanding). If more than
	// maxUnmatchedRecordSigs consecutive records arrive without intervening
	// counts, the oldest signature is evicted and counted in
	// session_meta.stats.unmatched_record_evicted.
	maxUnmatchedRecordSigs = 16
)

// testedCodexVersionPatterns lists the cli_version globs validated against
// this parser version. Unknown major versions (e.g. 1.x) still convert, but
// usage records degrade to token_status=unverified rather than failing.
var testedCodexVersionPatterns = []string{"0.*"}

var defaultSessionStatKeys = []string{
	"lines_read",
	"partial_trailing_lines",
	"copied_prefix_skipped",
	"token_count_suppressed_by_record",
	"token_count_duplicate_skipped",
}

func init() {
	convert.Register(New())
}

// Converter implements convert.Converter for Codex CLI rollout JSONL files.
type Converter struct{}

// New returns a stateless Codex CLI trajectory converter.
func New() *Converter { return &Converter{} }

// Harness returns "codex".
func (*Converter) Harness() string { return HarnessName }

// ParserVersion returns "codex-1".
func (*Converter) ParserVersion() string { return ParserVersion }

// ATIFSchemaVersion implements convert.Converter.
func (*Converter) ATIFSchemaVersion() string { return telemetrycontract.ATIFSchemaVersionV18 }

// --- Native Codex JSONL wire types (type-tolerant via kit.Flex*) ---

type rawLine struct {
	Timestamp kit.FlexString   `json:"timestamp"`
	Type      kit.FlexString   `json:"type"`
	Ordinal   kit.FlexInt64Ptr `json:"ordinal"`
	Payload   json.RawMessage  `json:"payload"`
}

type sessionMetaPayload struct {
	ID                          kit.FlexString   `json:"id"`
	SessionID                   kit.FlexString   `json:"session_id"`
	Timestamp                   kit.FlexString   `json:"timestamp"`
	CLIVersion                  kit.FlexString   `json:"cli_version"`
	Originator                  kit.FlexString   `json:"originator"`
	Model                       kit.FlexString   `json:"model"`
	SubagentHistoryStartOrdinal kit.FlexInt64Ptr `json:"subagent_history_start_ordinal"`
	ForkedFromID                kit.FlexString   `json:"forked_from_id"`
	Source                      json.RawMessage  `json:"source"`
}

type sessionSourceObj struct {
	Subagent json.RawMessage `json:"subagent"`
	Fork     json.RawMessage `json:"fork"`
}

type subagentSourceObj struct {
	ThreadSpawn json.RawMessage `json:"thread_spawn"`
}

type threadSpawnObj struct {
	ParentThreadID kit.FlexString `json:"parent_thread_id"`
	AgentPath      kit.FlexString `json:"agent_path"`
	AgentNickname  kit.FlexString `json:"agent_nickname"`
}

type turnContextPayload struct {
	TurnID kit.FlexString `json:"turn_id"`
	Model  kit.FlexString `json:"model"`
}

type codexTokenUsage struct {
	InputTokens           kit.FlexInt64Ptr `json:"input_tokens"`
	CachedInputTokens     kit.FlexInt64Ptr `json:"cached_input_tokens"`
	CacheWriteInputTokens kit.FlexInt64Ptr `json:"cache_write_input_tokens"`
	OutputTokens          kit.FlexInt64Ptr `json:"output_tokens"`
	ReasoningOutputTokens kit.FlexInt64Ptr `json:"reasoning_output_tokens"`
	TotalTokens           kit.FlexInt64Ptr `json:"total_tokens"`
}

type tokenUsageRecordPayload struct {
	ResponseID  kit.FlexString     `json:"response_id"`
	ThreadID    kit.FlexString     `json:"thread_id"`
	SessionID   kit.FlexString     `json:"session_id"`
	TurnID      kit.FlexString     `json:"turn_id"`
	Model       kit.FlexString     `json:"model"`
	ServiceTier kit.FlexString     `json:"service_tier"`
	Usage       json.RawMessage    `json:"usage"`
	TotalCost   kit.FlexFloat64Ptr `json:"total_cost"`
	CostUSD     kit.FlexFloat64Ptr `json:"cost_usd"`
}

type eventMsgPayload struct {
	Type  kit.FlexString  `json:"type"`
	Info  json.RawMessage `json:"info"`
	Model kit.FlexString  `json:"model"`
}

type tokenCountInfo struct {
	LastTokenUsage  json.RawMessage    `json:"last_token_usage"`
	TotalTokenUsage json.RawMessage    `json:"total_token_usage"`
	TotalCost       kit.FlexFloat64Ptr `json:"total_cost"`
	CostUSD         kit.FlexFloat64Ptr `json:"cost_usd"`
}

type responseItemPayload struct {
	Type      kit.FlexString  `json:"type"`
	Role      kit.FlexString  `json:"role"`
	Phase     kit.FlexString  `json:"phase"`
	Content   json.RawMessage `json:"content"`
	Summary   json.RawMessage `json:"summary"`
	ID        kit.FlexString  `json:"id"`
	CallID    kit.FlexString  `json:"call_id"`
	Name      kit.FlexString  `json:"name"`
	Arguments json.RawMessage `json:"arguments"`
	Input     json.RawMessage `json:"input"`
	Output    json.RawMessage `json:"output"`
	Action    json.RawMessage `json:"action"`
	Status    kit.FlexString  `json:"status"`
	IsError   kit.FlexBool    `json:"is_error"`
}

// --- Converter state ---

type pendingToolCallMeta struct {
	startTS  string
	executor string
}

type pendingObsMeta struct {
	endTS   string
	isError bool
}

type pendingAgentStep struct {
	timestamp     string
	endTimestamp  string
	model         string
	texts         []string
	reasoning     []string
	textBytes     int
	toolCalls     []atifv18.ToolCall
	toolCallMeta  []pendingToolCallMeta
	toolCallIDs   map[string]bool
	observations  []atifv18.ObservationResult
	obsMeta       []pendingObsMeta
	metrics       *atifv18.Metrics
	metricsV2     *atifv2.StepMetrics
	llmCalls      int
	hasUsage      bool
	hasModelItems bool
}

func (p *pendingAgentStep) isEmpty() bool {
	return len(p.texts) == 0 && len(p.reasoning) == 0 && len(p.toolCalls) == 0 && len(p.observations) == 0 && p.metrics == nil && p.metricsV2 == nil
}

type usageSignature struct {
	input      int64
	cached     int64
	cacheWrite int64
	output     int64
	reasoning  int64
}

func makeUsageSignature(u *codexTokenUsage) usageSignature {
	return usageSignature{
		input:      kit.PtrVal(u.InputTokens.Val),
		cached:     kit.PtrVal(u.CachedInputTokens.Val),
		cacheWrite: kit.PtrVal(u.CacheWriteInputTokens.Val),
		output:     kit.PtrVal(u.OutputTokens.Val),
		reasoning:  kit.PtrVal(u.ReasoningOutputTokens.Val),
	}
}

type pendingTokenCount struct {
	rec                 telemetrycontract.UsageRecordInput
	metrics             *atifv18.Metrics
	metricsV2           *atifv2.StepMetrics
	sig                 usageSignature
	sawModelOutputAfter bool
}

type fileState struct {
	em                  *kit.Emitter
	emV2                *kit.EmitterV2
	file                convert.File
	explicitVersion     string
	sess                *kit.Session
	sessionBound        bool // true once the first session_meta bound the canonical session_id
	pendingSess         *kit.Session
	sessionMetaTS       time.Time
	hasSessionMetaTS    bool
	subagentStartOrd    int64
	hasSubagentStartOrd bool
	isForked            bool

	currentModel string
	currentVer   string
	lineNo       int64

	// Per-call pairing between top-level token_usage_record and
	// event_msg/token_count in O(1) memory:
	//   - On the wire, token_usage_record precedes its matching token_count;
	//     unmatchedRecordSigs holds up to maxUnmatchedRecordSigs recent emitted
	//     record signatures so matching token_count snapshots (including
	//     out-of-order pairs) are suppressed without losing standalone counts.
	//   - pendingTC buffers at most one token_count so if a token_count precedes
	//     its own token_usage_record with no intervening model output and the
	//     same usage signature, the duplicate count is dropped; otherwise (e.g.
	//     a mixed-era rollout switching from token_count to token_usage_record)
	//     the buffered pre-record call is flushed before emitting the record.
	unmatchedRecordSigs []usageSignature
	pendingTC           *pendingTokenCount
	tcCallOrdinal       int
	recFallbackOrdinal  int

	// Positive-delta gating for event_msg/token_count snapshots.
	hasPrevTotal    bool
	prevTotalInput  int64
	prevTotalOutput int64
	prevTotalTokens int64
	sawModelOutput  bool

	// Open ATIF agent step for pairing assistant messages, reasoning,
	// tool calls, matching tool outputs, and per-call metrics.
	pendingAgent *pendingAgentStep

	// Buffered compaction event for deduplicating paired top-level "compacted"
	// and "event_msg/context_compacted" records emitted for a single compaction.
	pendingCompaction *pendingCompactionV2
}

// Convert streams all Codex rollout files in deterministic order and emits
// canonical L1 usage_record, atif_step, and session_meta records via kit.Emitter.
func (c *Converter) Convert(ctx context.Context, in convert.Input, emit func(convert.Record) error) error {
	explicitVer := kit.CapIdentifier(strings.TrimSpace(in.HarnessVersion), kit.DefaultMaxIdentifierBytes)
	sessions := kit.NewSessionTracker(0, explicitVer)

	em, err := kit.NewEmitter(kit.Config{
		Harness:       HarnessName,
		ParserVersion: ParserVersion,
		AgentName:     AgentName,
		Sessions:      sessions,
	}, emit)
	if err != nil {
		return err
	}

	files := kit.SortFiles(in.Files)
	for _, f := range files {
		if err := ctx.Err(); err != nil {
			return err
		}
		if f.Reader == nil {
			continue
		}
		if err := c.convertFile(ctx, em, nil, f, explicitVer); err != nil {
			return err
		}
	}

	return em.EmitAllSessionMeta(explicitVer, defaultSessionStatKeys)
}

func (c *Converter) convertFile(ctx context.Context, em *kit.Emitter, emV2 *kit.EmitterV2, f convert.File, explicitVer string) error {
	fallbackSID := deriveSessionIDFromPath(f.NativeRelativePath)
	st := &fileState{
		em:              em,
		emV2:            emV2,
		file:            f,
		explicitVersion: explicitVer,
		currentVer:      explicitVer,
		pendingSess: &kit.Session{
			SessionID:          kit.CapSessionID(fallbackSID),
			NativeRelativePath: f.NativeRelativePath,
			AgentVersion:       explicitVer,
		},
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
			if len(line) > 0 && line[len(line)-1] != '\n' {
				st.activeSess().AddStat("partial_trailing_lines", 1)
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
		st.lineNo++
		st.activeSess().AddStat("lines_read", 1)

		ev, err := decodeRawLine(trimmed)
		if err != nil {
			st.activeSess().RecordParseError(fmt.Sprintf("line %d: %v", st.lineNo, err))
			if readErr == io.EOF {
				break
			}
			continue
		}

		if err := st.processLine(&ev); err != nil {
			return err
		}

		if readErr == io.EOF {
			break
		}
	}

	// Flush any remaining open agent step, buffered compaction, and buffered token_count usage.
	if err := st.flushPendingAgent(); err != nil {
		return err
	}
	if err := st.flushPendingCompactionV2(); err != nil {
		return err
	}
	if err := st.flushPendingTokenCount(); err != nil {
		return err
	}

	// If the file had lines/errors but never bound a session_meta, ensure its
	// fallback session is registered so parse errors/stats are reported.
	if st.sess == nil && st.pendingSess != nil && (st.pendingSess.Stat("lines_read") > 0 || st.pendingSess.ParseErrors > 0 || st.pendingSess.Stat("partial_trailing_lines") > 0) {
		st.bindSession(st.pendingSess.SessionID, false, "", "")
	}

	return nil
}

func (st *fileState) activeSess() *kit.Session {
	if st.sess != nil {
		return st.sess
	}
	return st.pendingSess
}

func (st *fileState) ensureSession() *kit.Session {
	if st.sess != nil {
		return st.sess
	}
	return st.bindSession(st.pendingSess.SessionID, false, "", "")
}

func (st *fileState) bindSession(rawSID string, isSub bool, parentSID, subID string) *kit.Session {
	sid := kit.CapSessionID(strings.TrimSpace(rawSID))
	normParent := ""
	if isSub && strings.TrimSpace(parentSID) != "" {
		normParent = kit.CapSessionID(strings.TrimSpace(parentSID))
	}
	normSubID := ""
	if isSub && strings.TrimSpace(subID) != "" {
		normSubID = kit.CapIdentifier(strings.TrimSpace(subID), kit.DefaultMaxIdentifierBytes)
	}
	sess := st.sessions().Ensure(sid, st.file.NativeRelativePath, isSub, normParent, normSubID)
	if isSub {
		sess.IsSubagent = true
		if normParent != "" && sess.ParentSessionID == "" {
			sess.ParentSessionID = normParent
		}
		if normSubID != "" && sess.SubagentID == "" {
			sess.SubagentID = normSubID
		}
	}
	if st.pendingSess != nil {
		sess.MergeFrom(st.pendingSess)
		st.pendingSess = nil
	}
	if st.currentVer != "" && sess.AgentVersion == "" {
		sess.AgentVersion = st.currentVer
	}
	if st.currentModel != "" && sess.DefaultModel == "" {
		sess.DefaultModel = st.currentModel
	}
	st.sess = sess
	return sess
}

func decodeRawLine(b []byte) (rawLine, error) {
	if len(b) == 0 || b[0] != '{' {
		return rawLine{}, fmt.Errorf("expected JSON object")
	}
	var ev rawLine
	if err := json.Unmarshal(b, &ev); err != nil {
		return rawLine{}, err
	}
	return ev, nil
}

func (st *fileState) processLine(ev *rawLine) error {
	lineType := string(ev.Type)
	lineTS := kit.NormalizeTimestampStrict(string(ev.Timestamp))

	// The first session_meta in a file binds the session. Any later
	// session_meta in the same rollout file (for example, a parent
	// session_meta copied into a fork or subagent prefix) only links parent
	// metadata and never rebinds the file away from its bound session.
	// Note: exact real Codex fork wire shape is unverified without a live fork
	// capture; this guard is defensive for both copied-prefix and repeated
	// session_meta shapes.
	if lineType == "session_meta" {
		if !st.sessionBound {
			return st.handleSessionMeta(ev, lineTS)
		}
		st.linkParentFromCopiedSessionMeta(ev)
		if st.isCopiedParentPrefix(ev, lineTS) {
			st.activeSess().AddStat("copied_prefix_skipped", 1)
		}
		return nil
	}

	// Allow turn_context inside a copied prefix to seed currentModel so
	// post-prefix calls inherit the active model without emitting steps/usage.
	if lineType == "turn_context" {
		return st.handleTurnContext(ev)
	}

	// Subagent/fork copied parent prefix stripping (fact sheet §1.4).
	// Strip all copied response items, usage records, and token_count snapshots
	// without letting copied items set sawModelOutput. Advance total_token_usage
	// watermark from stripped token_counts so post-burst heartbeats stay gated.
	if st.isCopiedParentPrefix(ev, lineTS) {
		st.advanceWatermarkFromStrippedTokenCount(ev)
		st.activeSess().AddStat("copied_prefix_skipped", 1)
		return nil
	}

	switch lineType {
	case "token_usage_record":
		return st.handleTokenUsageRecord(ev.Payload, lineTS, ev.Ordinal.Val)
	case "event_msg":
		return st.handleEventMsg(ev, lineTS)
	case "response_item":
		return st.handleResponseItem(ev, lineTS)
	case "compacted":
		if st.emV2 != nil {
			return st.handleCompactionV2(ev.Payload, lineTS, false)
		}
		return nil
	default:
		// world_state, unknown/future event types: ignore gracefully.
		return nil
	}
}

func (st *fileState) isCopiedParentPrefix(ev *rawLine, lineTS string) bool {
	if st.hasSubagentStartOrd && ev.Ordinal.Val != nil && *ev.Ordinal.Val < st.subagentStartOrd {
		return true
	}
	if !st.hasSessionMetaTS || lineTS == "" {
		return false
	}
	isSubOrFork := st.isForked || (st.sess != nil && st.sess.IsSubagent)
	if !isSubOrFork {
		return false
	}
	t, err := time.Parse(time.RFC3339Nano, lineTS)
	if err != nil {
		return false
	}
	// Events strictly predating session_meta.timestamp in a subagent or fork
	// are copied parent history.
	if t.Before(st.sessionMetaTS) {
		return true
	}
	// Fork burst (< 1000ms after the fork's session_meta.timestamp): strip all
	// copied parent lines structurally, ignoring copied response items rather
	// than gating on sawModelOutput.
	if st.isForked && t.Sub(st.sessionMetaTS) < forkBurstWindow {
		return true
	}
	return false
}

// linkParentFromCopiedSessionMeta extracts the parent session ID from a copied
// parent session_meta line inside a subagent/fork prefix without rebinding the
// file's session.
func (st *fileState) linkParentFromCopiedSessionMeta(ev *rawLine) {
	if st.sess == nil || st.sess.ParentSessionID != "" {
		return
	}
	var meta sessionMetaPayload
	if !kit.DecodeJSONObjectIfObject(ev.Payload, &meta) {
		return
	}
	rawParent := kit.FirstNonEmpty(strings.TrimSpace(string(meta.ID)), strings.TrimSpace(string(meta.SessionID)))
	if rawParent == "" {
		return
	}
	normParent := kit.CapSessionID(rawParent)
	if normParent != st.sess.SessionID {
		st.sess.ParentSessionID = normParent
	}
}

// advanceWatermarkFromStrippedTokenCount updates the total_token_usage
// watermark from a stripped token_count line so that a repeated post-prefix
// heartbeat snapshot with the same cumulative totals does not emit a spurious
// usage row.
func (st *fileState) advanceWatermarkFromStrippedTokenCount(ev *rawLine) {
	if string(ev.Type) != "event_msg" {
		return
	}
	var msg eventMsgPayload
	if !kit.DecodeJSONObjectIfObject(ev.Payload, &msg) || string(msg.Type) != "token_count" {
		return
	}
	var info tokenCountInfo
	if !kit.DecodeJSONObjectIfObject(msg.Info, &info) {
		return
	}
	var totalUsage codexTokenUsage
	if !kit.DecodeJSONObjectIfObject(info.TotalTokenUsage, &totalUsage) {
		return
	}
	totIn := kit.PtrVal(totalUsage.InputTokens.Val)
	totOut := kit.PtrVal(totalUsage.OutputTokens.Val)
	totAll := kit.PtrVal(totalUsage.TotalTokens.Val)
	if !st.hasPrevTotal || totIn > st.prevTotalInput || totOut > st.prevTotalOutput || totAll > st.prevTotalTokens {
		st.hasPrevTotal = true
		st.prevTotalInput = totIn
		st.prevTotalOutput = totOut
		st.prevTotalTokens = totAll
	}
}

func (st *fileState) handleSessionMeta(ev *rawLine, lineTS string) error {
	var meta sessionMetaPayload
	if !kit.DecodeJSONObjectIfObject(ev.Payload, &meta) {
		st.activeSess().RecordParseError(fmt.Sprintf("line %d: session_meta payload is not an object", st.lineNo))
		return nil
	}

	rawSID := kit.FirstNonEmpty(strings.TrimSpace(string(meta.ID)), strings.TrimSpace(string(meta.SessionID)))
	if rawSID == "" {
		rawSID = deriveSessionIDFromPath(st.file.NativeRelativePath)
	}

	var isSub bool
	var parentSID, subID string
	var src sessionSourceObj
	if kit.DecodeJSONObjectIfObject(meta.Source, &src) {
		var subObj subagentSourceObj
		if kit.DecodeJSONObjectIfObject(src.Subagent, &subObj) {
			var spawn threadSpawnObj
			if kit.DecodeJSONObjectIfObject(subObj.ThreadSpawn, &spawn) {
				isSub = true
				parentSID = strings.TrimSpace(string(spawn.ParentThreadID))
				subID = kit.FirstNonEmpty(
					strings.TrimSpace(string(spawn.AgentNickname)),
					strings.TrimSpace(string(spawn.AgentPath)),
					rawSID,
				)
			}
		}
		if kit.HasNonNullJSON(src.Fork) {
			st.isForked = true
		}
	}
	if strings.TrimSpace(string(meta.ForkedFromID)) != "" {
		st.isForked = true
	}

	if cliVer := strings.TrimSpace(string(meta.CLIVersion)); cliVer != "" {
		st.currentVer = kit.CapIdentifier(cliVer, kit.DefaultMaxIdentifierBytes)
	}
	if metaModel := strings.TrimSpace(string(meta.Model)); metaModel != "" {
		st.currentModel = kit.CapIdentifier(metaModel, kit.DefaultMaxIdentifierBytes)
	}
	if meta.SubagentHistoryStartOrdinal.Val != nil && *meta.SubagentHistoryStartOrdinal.Val > 0 {
		st.subagentStartOrd = *meta.SubagentHistoryStartOrdinal.Val
		st.hasSubagentStartOrd = true
	}

	metaTS := kit.FirstNonEmpty(kit.NormalizeTimestampStrict(string(meta.Timestamp)), lineTS)
	if metaTS != "" {
		if parsed, err := time.Parse(time.RFC3339Nano, metaTS); err == nil {
			st.sessionMetaTS = parsed
			st.hasSessionMetaTS = true
		}
	}

	// If an earlier line (such as a token_usage_record or response_item) bound
	// a fallback session before the first session_meta arrived, flush any open
	// step/count and rebind to the canonical session_meta ID.
	if st.sess != nil && st.sess.SessionID != kit.CapSessionID(rawSID) {
		if err := st.flushPendingAgent(); err != nil {
			return err
		}
		if err := st.flushPendingCompactionV2(); err != nil {
			return err
		}
		if err := st.flushPendingTokenCount(); err != nil {
			return err
		}
		st.sess = nil
	}
	sess := st.bindSession(rawSID, isSub, parentSID, subID)
	if st.currentVer != "" {
		sess.AgentVersion = st.currentVer
	}
	st.sessionBound = true
	return nil
}

func (st *fileState) handleTurnContext(ev *rawLine) error {
	var tc turnContextPayload
	if !kit.DecodeJSONObjectIfObject(ev.Payload, &tc) {
		return nil
	}
	if m := strings.TrimSpace(string(tc.Model)); m != "" {
		st.currentModel = kit.CapIdentifier(m, kit.DefaultMaxIdentifierBytes)
		sess := st.activeSess()
		if sess != nil && sess.DefaultModel == "" {
			sess.DefaultModel = st.currentModel
		}
	}
	return nil
}

func (st *fileState) handleTokenUsageRecord(rawPayload json.RawMessage, lineTS string, ordinal *int64) error {
	var rec tokenUsageRecordPayload
	if !kit.DecodeJSONObjectIfObject(rawPayload, &rec) {
		st.activeSess().RecordParseError(fmt.Sprintf("line %d: token_usage_record payload is not an object", st.lineNo))
		return nil
	}

	if st.sess == nil {
		if tid := kit.FirstNonEmpty(strings.TrimSpace(string(rec.ThreadID)), strings.TrimSpace(string(rec.SessionID))); tid != "" {
			st.bindSession(tid, false, "", "")
		}
	}
	sess := st.ensureSession()

	if lineTS == "" {
		sess.RecordParseError(fmt.Sprintf("line %d: token_usage_record missing valid RFC3339 timestamp", st.lineNo))
		return nil
	}

	var usage codexTokenUsage
	if !kit.DecodeJSONObjectIfObject(rec.Usage, &usage) {
		sess.RecordParseError(fmt.Sprintf("line %d: token_usage_record missing usage object", st.lineNo))
		return nil
	}
	recSig := makeUsageSignature(&usage)

	// Reconcile against any buffered token_count:
	//   - If a token_count immediately preceded this record with no intervening
	//     model output and identical token counts, they represent the same call:
	//     drop the buffered count and do not expect another count after this record.
	//   - Otherwise (e.g. a mixed-era rollout transitioning from token_count-only
	//     to token_usage_record), flush the buffered pre-record call first so it
	//     is never lost, then expect this record's following token_count.
	matchedPrecedingTC := false
	if st.pendingTC != nil {
		if !st.pendingTC.sawModelOutputAfter && st.pendingTC.sig == recSig {
			st.pendingTC = nil
			sess.AddStat("token_count_suppressed_by_record", 1)
			matchedPrecedingTC = true
		} else {
			if err := st.flushPendingTokenCount(); err != nil {
				return err
			}
		}
	}

	rawModel := kit.FirstNonEmpty(strings.TrimSpace(string(rec.Model)), st.currentModel)
	if rawModel != "" {
		rawModel = kit.CapIdentifier(rawModel, kit.DefaultMaxIdentifierBytes)
		if sess.DefaultModel == "" {
			sess.DefaultModel = rawModel
		}
	}
	model, modelSource := kit.ResolveModel(rawModel)

	rawRespID := strings.TrimSpace(string(rec.ResponseID))
	var dedupeKey string
	if rawRespID != "" {
		dedupeKey = kit.BuildDedupeKey(HarnessName, "resp", kit.CapIdentifier(rawRespID, kit.DefaultMaxIdentifierBytes))
	} else if ordinal != nil {
		dedupeKey = kit.BuildDedupeKey(HarnessName, "rec", "ord", sess.SessionID, strconv.FormatInt(*ordinal, 10))
	} else {
		st.recFallbackOrdinal++
		dedupeKey = kit.BuildDedupeKey(HarnessName, "rec", "seq", sess.SessionID, strconv.Itoa(st.recFallbackOrdinal))
	}

	costUSD := rec.CostUSD.Val
	if costUSD == nil {
		costUSD = rec.TotalCost.Val
	}
	serviceTier := kit.CapIdentifier(strings.TrimSpace(string(rec.ServiceTier)), kit.DefaultMaxIdentifierBytes)

	usageRec, stepMetrics, malformedErr := st.buildUsageAndMetrics(sess, &usage, dedupeKey, lineTS, model, modelSource, serviceTier, costUSD)
	if malformedErr != nil {
		sess.RecordParseError(fmt.Sprintf("line %d: %v", st.lineNo, malformedErr))
	}
	var stepMetricsV2 *atifv2.StepMetrics
	if st.emV2 != nil && malformedErr == nil {
		stepMetricsV2 = buildATIFV2Metrics(&usageRec, rawRespID)
	}

	if err := st.emitUsage(usageRec); err != nil {
		return err
	}

	if !matchedPrecedingTC {
		if len(st.unmatchedRecordSigs) >= maxUnmatchedRecordSigs {
			copy(st.unmatchedRecordSigs, st.unmatchedRecordSigs[1:])
			st.unmatchedRecordSigs[len(st.unmatchedRecordSigs)-1] = recSig
			sess.AddStat("unmatched_record_evicted", 1)
		} else {
			st.unmatchedRecordSigs = append(st.unmatchedRecordSigs, recSig)
		}
		st.attachMetricsToPendingAgent(stepMetrics, stepMetricsV2, lineTS, rawModel)
	} else if st.pendingAgent != nil && (stepMetrics != nil || stepMetricsV2 != nil) {
		// The preceding token_count already incremented llmCalls for this call;
		// refresh the attached metrics without double-counting llm_call_count.
		st.pendingAgent.metrics = stepMetrics
		st.pendingAgent.metricsV2 = stepMetricsV2
	}
	st.sawModelOutput = false
	return nil
}

func (st *fileState) handleEventMsg(ev *rawLine, lineTS string) error {
	var msg eventMsgPayload
	if !kit.DecodeJSONObjectIfObject(ev.Payload, &msg) {
		return nil
	}

	switch string(msg.Type) {
	case "task_started", "turn_started", "task_complete", "turn_complete", "turn_aborted":
		if err := st.flushPendingAgent(); err != nil {
			return err
		}
		return st.flushPendingCompactionV2()
	case "context_compacted":
		if st.emV2 != nil {
			return st.handleCompactionV2(ev.Payload, lineTS, true)
		}
		return nil
	case "token_usage_record":
		return st.handleTokenUsageRecord(ev.Payload, lineTS, ev.Ordinal.Val)
	case "token_count":
		return st.handleTokenCount(&msg, lineTS, ev.Ordinal.Val)
	default:
		return nil
	}
}

func (st *fileState) handleTokenCount(msg *eventMsgPayload, lineTS string, ordinal *int64) error {
	var info tokenCountInfo
	if !kit.DecodeJSONObjectIfObject(msg.Info, &info) {
		// Null or absent info (e.g. initial empty token_count snapshot): skip.
		return nil
	}

	var lastUsage codexTokenUsage
	hasLast := kit.DecodeJSONObjectIfObject(info.LastTokenUsage, &lastUsage)
	var totalUsage codexTokenUsage
	hasTotal := kit.DecodeJSONObjectIfObject(info.TotalTokenUsage, &totalUsage)

	if !hasLast {
		return nil
	}
	tcSig := makeUsageSignature(&lastUsage)

	// If a preceding token_usage_record is awaiting its paired token_count and
	// this count carries the same per-call usage, suppress it as the record's
	// pair while advancing the cumulative total_token_usage watermark so any
	// subsequent duplicate heartbeat stays suppressed.
	if idx := st.matchUnmatchedRecordSig(tcSig); idx >= 0 {
		if hasTotal {
			totIn := kit.PtrVal(totalUsage.InputTokens.Val)
			totOut := kit.PtrVal(totalUsage.OutputTokens.Val)
			totAll := kit.PtrVal(totalUsage.TotalTokens.Val)
			if !st.hasPrevTotal || totIn > st.prevTotalInput || totOut > st.prevTotalOutput || totAll > st.prevTotalTokens {
				st.hasPrevTotal = true
				st.prevTotalInput = totIn
				st.prevTotalOutput = totOut
				st.prevTotalTokens = totAll
			}
		}
		st.unmatchedRecordSigs = append(st.unmatchedRecordSigs[:idx], st.unmatchedRecordSigs[idx+1:]...)
		st.activeSess().AddStat("token_count_suppressed_by_record", 1)
		return nil
	}

	// Gate on positive delta in total_token_usage OR sawModelOutput so repeated
	// heartbeat/rate-limit snapshots do not double-count, while real calls after
	// a cumulative total reset (e.g. resumed session or unseeded fork) are kept.
	if hasTotal {
		totIn := kit.PtrVal(totalUsage.InputTokens.Val)
		totOut := kit.PtrVal(totalUsage.OutputTokens.Val)
		totAll := kit.PtrVal(totalUsage.TotalTokens.Val)
		if st.hasPrevTotal {
			identical := totIn == st.prevTotalInput && totOut == st.prevTotalOutput && totAll == st.prevTotalTokens
			if identical || (totIn <= st.prevTotalInput && totOut <= st.prevTotalOutput && totAll <= st.prevTotalTokens && !st.sawModelOutput) {
				st.activeSess().AddStat("token_count_duplicate_skipped", 1)
				return nil
			}
		} else if totIn == 0 && totOut == 0 && totAll == 0 && !st.sawModelOutput {
			return nil
		}
		st.hasPrevTotal = true
		st.prevTotalInput = totIn
		st.prevTotalOutput = totOut
		st.prevTotalTokens = totAll
	} else if !st.sawModelOutput {
		st.activeSess().AddStat("token_count_duplicate_skipped", 1)
		return nil
	}

	sess := st.ensureSession()
	if lineTS == "" {
		sess.RecordParseError(fmt.Sprintf("line %d: token_count missing valid RFC3339 timestamp", st.lineNo))
		return nil
	}

	// Flush any previously buffered token_count before buffering this new one.
	if err := st.flushPendingTokenCount(); err != nil {
		return err
	}

	var dedupeKey string
	if ordinal != nil {
		dedupeKey = kit.BuildDedupeKey(HarnessName, "tc", "ord", sess.SessionID, strconv.FormatInt(*ordinal, 10))
	} else {
		st.tcCallOrdinal++
		dedupeKey = kit.BuildDedupeKey(HarnessName, "tc", "seq", sess.SessionID, strconv.Itoa(st.tcCallOrdinal))
	}

	rawModel := kit.FirstNonEmpty(strings.TrimSpace(string(msg.Model)), st.currentModel)
	if rawModel != "" {
		rawModel = kit.CapIdentifier(rawModel, kit.DefaultMaxIdentifierBytes)
		if sess.DefaultModel == "" {
			sess.DefaultModel = rawModel
		}
	}
	model, modelSource := kit.ResolveModel(rawModel)

	costUSD := info.CostUSD.Val
	if costUSD == nil {
		costUSD = info.TotalCost.Val
	}

	usageRec, stepMetrics, malformedErr := st.buildUsageAndMetrics(sess, &lastUsage, dedupeKey, lineTS, model, modelSource, "", costUSD)
	if malformedErr != nil {
		sess.RecordParseError(fmt.Sprintf("line %d: %v", st.lineNo, malformedErr))
	}
	var stepMetricsV2 *atifv2.StepMetrics
	if st.emV2 != nil && malformedErr == nil {
		stepMetricsV2 = buildATIFV2Metrics(&usageRec, "")
	}

	st.pendingTC = &pendingTokenCount{
		rec:       usageRec,
		metrics:   stepMetrics,
		metricsV2: stepMetricsV2,
		sig:       tcSig,
	}
	st.attachMetricsToPendingAgent(stepMetrics, stepMetricsV2, lineTS, rawModel)
	st.sawModelOutput = false
	return nil
}

func (st *fileState) matchUnmatchedRecordSig(sig usageSignature) int {
	for i, s := range st.unmatchedRecordSigs {
		if s == sig {
			return i
		}
	}
	return -1
}

func (st *fileState) flushPendingTokenCount() error {
	if st.pendingTC == nil {
		return nil
	}
	ptc := st.pendingTC
	st.pendingTC = nil
	return st.emitUsage(ptc.rec)
}

func (st *fileState) buildUsageAndMetrics(
	sess *kit.Session,
	u *codexTokenUsage,
	dedupeKey, eventTS, model, modelSource, serviceTier string,
	costUSD *float64,
) (telemetrycontract.UsageRecordInput, *atifv18.Metrics, error) {
	rec := telemetrycontract.UsageRecordInput{
		SessionID:       sess.SessionID,
		DedupeKey:       dedupeKey,
		EventTS:         eventTS,
		Model:           model,
		ModelSource:     modelSource,
		ServiceTier:     serviceTier,
		Status:          telemetrycontract.UsageRecordStatusOK,
		Calls:           1,
		InputDerivation: telemetrycontract.InputDerivationDerived,
		IsSubagent:      sess.IsSubagent,
		SubagentID:      sess.SubagentID,
	}

	// Validate non-negativity and inclusive-input arithmetic (overflow-safe,
	// matching Track 1 codexUsageRule).
	var malformedErr error
	checkNonNeg := func(name string, p *int64) int64 {
		if p == nil {
			return 0
		}
		if *p < 0 && malformedErr == nil {
			malformedErr = fmt.Errorf("negative %s (%d)", name, *p)
		}
		return *p
	}

	inTotal := checkNonNeg("input_tokens", u.InputTokens.Val)
	cached := checkNonNeg("cached_input_tokens", u.CachedInputTokens.Val)
	cacheWrite := checkNonNeg("cache_write_input_tokens", u.CacheWriteInputTokens.Val)
	outTotal := checkNonNeg("output_tokens", u.OutputTokens.Val)
	reasoning := checkNonNeg("reasoning_output_tokens", u.ReasoningOutputTokens.Val)

	if malformedErr == nil && (cached > inTotal || cacheWrite > inTotal-cached) {
		malformedErr = fmt.Errorf("cached_input_tokens (%d) + cache_write_input_tokens (%d) exceeds input_tokens (%d)", cached, cacheWrite, inTotal)
	}

	if malformedErr != nil {
		rec.TokenStatus = telemetrycontract.TokenStatusMalformed
		return rec, nil, malformedErr
	}

	// Version gate: degrade to token_status=unverified for untested major versions.
	ver := st.currentVer
	if ver == "" {
		ver = sess.AgentVersion
	}
	if !kit.IsTestedHarnessVersion(ver, testedCodexVersionPatterns) {
		rec.TokenStatus = telemetrycontract.TokenStatusUnverified
	} else if u.InputTokens.Val != nil || u.OutputTokens.Val != nil {
		rec.TokenStatus = telemetrycontract.TokenStatusReported
	} else {
		rec.TokenStatus = telemetrycontract.TokenStatusNotReported
	}

	if u.InputTokens.Val != nil {
		excl := inTotal - cached - cacheWrite
		rec.Input = &excl
	}
	if u.OutputTokens.Val != nil {
		out := outTotal
		rec.Output = &out
	}
	if u.CachedInputTokens.Val != nil {
		cr := cached
		rec.CacheRead = &cr
	}
	if u.CacheWriteInputTokens.Val != nil {
		cw := cacheWrite
		rec.CacheWrite = &cw
	}
	if u.ReasoningOutputTokens.Val != nil {
		r := reasoning
		rec.Reasoning = &r
	}
	kit.ApplyCostUSD(&rec, costUSD)

	// Build matching ATIF-v1.8 Metrics (PromptTokens is inclusive of cache).
	m := buildATIFMetrics(&rec)
	return rec, m, nil
}

func buildATIFMetrics(rec *telemetrycontract.UsageRecordInput) *atifv18.Metrics {
	if rec == nil {
		return nil
	}
	hasPrompt := rec.Input != nil || rec.CacheRead != nil || rec.CacheWrite != nil
	hasComp := rec.Output != nil
	hasCached := rec.CacheRead != nil
	hasCost := rec.ReportedCostMicros != nil
	if !hasPrompt && !hasComp && !hasCached && !hasCost {
		return nil
	}

	m := &atifv18.Metrics{}
	if hasPrompt {
		prompt := kit.PtrVal(rec.Input) + kit.PtrVal(rec.CacheRead) + kit.PtrVal(rec.CacheWrite)
		m.PromptTokens = &prompt
	}
	if hasComp {
		out := *rec.Output
		m.CompletionTokens = &out
	}
	if hasCached {
		cr := *rec.CacheRead
		m.CachedTokens = &cr
	}
	if hasCost {
		c := float64(*rec.ReportedCostMicros) / 1e6
		m.CostUSD = &c
	}

	scionExtra := map[string]any{}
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
	if rec.TokenStatus != "" {
		scionExtra["token_status"] = rec.TokenStatus
	}
	if rec.ServiceTier != "" {
		scionExtra["service_tier"] = rec.ServiceTier
	}
	if rec.DedupeKey != "" {
		scionExtra["dedupe_key"] = rec.DedupeKey
	}
	if len(scionExtra) > 0 {
		m.Extra = map[string]any{"scion": scionExtra}
	}
	return m
}

func (st *fileState) handleResponseItem(ev *rawLine, lineTS string) error {
	if err := st.flushPendingCompactionV2(); err != nil {
		return err
	}
	var item responseItemPayload
	if !kit.DecodeJSONObjectIfObject(ev.Payload, &item) {
		return nil
	}

	switch string(item.Type) {
	case "message":
		return st.handleMessageItem(&item, lineTS)
	case "reasoning":
		return st.handleReasoningItem(&item, lineTS)
	case "function_call", "custom_tool_call", "web_search_call":
		return st.handleToolCallItem(&item, lineTS)
	case "function_call_output", "custom_tool_call_output":
		return st.handleToolOutputItem(&item, lineTS)
	default:
		return nil
	}
}

func (st *fileState) handleMessageItem(item *responseItemPayload, lineTS string) error {
	role := strings.ToLower(strings.TrimSpace(string(item.Role)))
	text := extractContentText(item.Content)

	switch role {
	case "developer", "system":
		if err := st.flushPendingAgent(); err != nil {
			return err
		}
		if text == "" {
			return nil
		}
		sess := st.ensureSession()
		if st.emV2 != nil {
			return st.emitSimpleStepV2(sess.SessionID, "system", lineTS, text)
		}
		step := &atifv18.Step{
			StepID:    st.em.Sessions().NextStepID(sess.SessionID),
			Timestamp: kit.OptStrPtr(lineTS),
			Source:    "system",
			Message:   atifv18.TextMessage(text),
		}
		return st.em.EmitStep(sess.SessionID, step)

	case "user":
		if err := st.flushPendingAgent(); err != nil {
			return err
		}
		if text == "" {
			return nil
		}
		sess := st.ensureSession()
		if st.emV2 != nil {
			return st.emitSimpleStepV2(sess.SessionID, "user", lineTS, text)
		}
		step := &atifv18.Step{
			StepID:    st.em.Sessions().NextStepID(sess.SessionID),
			Timestamp: kit.OptStrPtr(lineTS),
			Source:    "user",
			Message:   atifv18.TextMessage(text),
		}
		return st.em.EmitStep(sess.SessionID, step)

	case "assistant":
		if err := st.prepareForModelOutput(lineTS); err != nil {
			return err
		}
		if lineTS != "" {
			st.pendingAgent.endTimestamp = lineTS
		}
		if text != "" {
			st.pendingAgent.texts = append(st.pendingAgent.texts, text)
			st.pendingAgent.textBytes += len(text)
		}
		st.pendingAgent.hasModelItems = true
		st.sawModelOutput = true
		if st.pendingAgent.textBytes >= maxPendingTextBytes {
			return st.flushPendingAgent()
		}
		return nil

	default:
		return nil
	}
}

func (st *fileState) handleReasoningItem(item *responseItemPayload, lineTS string) error {
	if err := st.prepareForModelOutput(lineTS); err != nil {
		return err
	}
	if lineTS != "" {
		st.pendingAgent.endTimestamp = lineTS
	}
	summary := extractReasoningSummary(item.Summary)
	if summary != "" {
		st.pendingAgent.reasoning = append(st.pendingAgent.reasoning, summary)
		st.pendingAgent.textBytes += len(summary)
	}
	st.pendingAgent.hasModelItems = true
	st.sawModelOutput = true
	if st.pendingAgent.textBytes >= maxPendingTextBytes {
		return st.flushPendingAgent()
	}
	return nil
}

func (st *fileState) handleToolCallItem(item *responseItemPayload, lineTS string) error {
	if err := st.prepareForModelOutput(lineTS); err != nil {
		return err
	}
	if lineTS != "" {
		st.pendingAgent.endTimestamp = lineTS
	}

	callID := kit.CapIdentifier(kit.FirstNonEmpty(strings.TrimSpace(string(item.CallID)), strings.TrimSpace(string(item.ID))), kit.DefaultMaxIdentifierBytes)
	if callID == "" {
		callID = fmt.Sprintf("call_%d", st.lineNo)
	}
	fnName := kit.CapIdentifier(strings.TrimSpace(string(item.Name)), kit.DefaultMaxIdentifierBytes)
	if fnName == "" {
		if string(item.Type) == "web_search_call" {
			fnName = "web_search"
		} else {
			fnName = string(item.Type)
		}
	}

	executor := "environment"
	if string(item.Type) == "web_search_call" {
		executor = "provider"
	}

	var args map[string]any
	switch string(item.Type) {
	case "function_call":
		args = decodeToolArguments(item.Arguments)
	case "custom_tool_call":
		args = decodeToolArguments(item.Input)
	case "web_search_call":
		args = decodeToolArguments(item.Action)
	}
	if args == nil {
		args = map[string]any{}
	}

	st.pendingAgent.toolCalls = append(st.pendingAgent.toolCalls, atifv18.ToolCall{
		ToolCallID:   callID,
		FunctionName: fnName,
		Arguments:    args,
	})
	st.pendingAgent.toolCallMeta = append(st.pendingAgent.toolCallMeta, pendingToolCallMeta{
		startTS:  lineTS,
		executor: executor,
	})
	if st.pendingAgent.toolCallIDs == nil {
		st.pendingAgent.toolCallIDs = make(map[string]bool)
	}
	st.pendingAgent.toolCallIDs[callID] = true
	st.pendingAgent.hasModelItems = true
	st.sawModelOutput = true

	if len(st.pendingAgent.toolCalls) >= maxPendingToolCalls {
		return st.flushPendingAgent()
	}
	return nil
}

func (st *fileState) handleToolOutputItem(item *responseItemPayload, lineTS string) error {
	callID := kit.CapIdentifier(strings.TrimSpace(string(item.CallID)), kit.DefaultMaxIdentifierBytes)
	outText := extractContentText(item.Output)
	isErr := bool(item.IsError) || isToolErrorStatus(string(item.Status)) || hasNonZeroExitCode(outText)

	res := atifv18.ObservationResult{
		SourceCallID: kit.OptStrPtr(callID),
	}
	if outText != "" {
		msg := atifv18.TextMessage(outText)
		res.Content = &msg
	}

	// Attach to the open agent step when it owns this call_id (or is open with
	// tool calls and under the observation cap). Otherwise flush and emit a
	// standalone observation step.
	if st.pendingAgent != nil && (st.pendingAgent.toolCallIDs[callID] || len(st.pendingAgent.toolCalls) > 0) && len(st.pendingAgent.observations) < maxPendingObservations {
		st.pendingAgent.observations = append(st.pendingAgent.observations, res)
		st.pendingAgent.obsMeta = append(st.pendingAgent.obsMeta, pendingObsMeta{
			endTS:   lineTS,
			isError: isErr,
		})
		if lineTS != "" {
			st.pendingAgent.endTimestamp = lineTS
		}
		if len(st.pendingAgent.observations) >= maxPendingObservations {
			return st.flushPendingAgent()
		}
		return nil
	}

	if err := st.flushPendingAgent(); err != nil {
		return err
	}
	sess := st.ensureSession()
	if st.emV2 != nil {
		return st.emitStandaloneToolOutputV2(sess.SessionID, callID, outText, lineTS, isErr)
	}
	step := &atifv18.Step{
		StepID:      st.em.Sessions().NextStepID(sess.SessionID),
		Timestamp:   kit.OptStrPtr(lineTS),
		Source:      "agent",
		Message:     atifv18.TextMessage(""),
		Observation: &atifv18.Observation{Results: []atifv18.ObservationResult{res}},
	}
	return st.em.EmitStep(sess.SessionID, step)
}

func (st *fileState) prepareForModelOutput(lineTS string) error {
	if st.pendingTC != nil {
		st.pendingTC.sawModelOutputAfter = true
	}
	// If the open agent step already closed a model call (received usage) or
	// already received tool observations, flush it so the next model call starts
	// a fresh ATIF step.
	if st.pendingAgent != nil && (st.pendingAgent.hasUsage || len(st.pendingAgent.observations) > 0) {
		if err := st.flushPendingAgent(); err != nil {
			return err
		}
	}
	if st.pendingAgent == nil {
		st.pendingAgent = &pendingAgentStep{
			timestamp: lineTS,
			model:     st.currentModel,
		}
	} else {
		if st.pendingAgent.timestamp == "" && lineTS != "" {
			st.pendingAgent.timestamp = lineTS
		}
		if st.pendingAgent.model == "" && st.currentModel != "" {
			st.pendingAgent.model = st.currentModel
		}
	}
	return nil
}

func (st *fileState) attachMetricsToPendingAgent(metrics *atifv18.Metrics, metricsV2 *atifv2.StepMetrics, lineTS, rawModel string) {
	if st.pendingAgent == nil {
		if metrics == nil && metricsV2 == nil {
			return
		}
		st.pendingAgent = &pendingAgentStep{
			timestamp: lineTS,
			model:     rawModel,
		}
	}
	if st.pendingAgent.timestamp == "" && lineTS != "" {
		st.pendingAgent.timestamp = lineTS
	}
	if lineTS != "" {
		st.pendingAgent.endTimestamp = lineTS
	}
	if st.pendingAgent.model == "" && rawModel != "" {
		st.pendingAgent.model = rawModel
	}
	if metrics != nil {
		st.pendingAgent.metrics = metrics
	}
	if metricsV2 != nil {
		st.pendingAgent.metricsV2 = metricsV2
	}
	st.pendingAgent.llmCalls++
	st.pendingAgent.hasUsage = true
}

func (st *fileState) flushPendingAgent() error {
	p := st.pendingAgent
	st.pendingAgent = nil
	if p == nil || p.isEmpty() {
		return nil
	}
	sess := st.ensureSession()
	if st.emV2 != nil {
		return st.flushPendingAgentV2(sess, p)
	}

	step := &atifv18.Step{
		StepID:    st.em.Sessions().NextStepID(sess.SessionID),
		Timestamp: kit.OptStrPtr(p.timestamp),
		Source:    "agent",
		ModelName: kit.OptStrPtr(p.model),
		Message:   atifv18.TextMessage(strings.Join(p.texts, "\n")),
		Metrics:   p.metrics,
	}
	if len(p.reasoning) > 0 {
		r := strings.Join(p.reasoning, "\n")
		step.ReasoningContent = &r
	}
	if len(p.toolCalls) > 0 {
		step.ToolCalls = p.toolCalls
	}
	if len(p.observations) > 0 {
		step.Observation = &atifv18.Observation{Results: p.observations}
	}
	if p.llmCalls > 0 {
		c := p.llmCalls
		step.LLMCallCount = &c
	}
	return st.em.EmitStep(sess.SessionID, step)
}

// --- Content & argument extraction helpers ---

func extractContentText(raw json.RawMessage) string {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		return ""
	}
	if trimmed[0] == '"' {
		var s string
		if err := json.Unmarshal(trimmed, &s); err == nil {
			return s
		}
		return ""
	}
	if trimmed[0] == '[' {
		var parts []json.RawMessage
		if err := json.Unmarshal(trimmed, &parts); err != nil {
			return ""
		}
		var out []string
		for _, part := range parts {
			pt := bytes.TrimSpace(part)
			if len(pt) == 0 {
				continue
			}
			if pt[0] == '"' {
				var s string
				if json.Unmarshal(pt, &s) == nil && s != "" {
					out = append(out, s)
				}
				continue
			}
			if pt[0] == '{' {
				var block struct {
					Text     kit.FlexString `json:"text"`
					Content  kit.FlexString `json:"content"`
					ImageURL kit.FlexString `json:"image_url"`
					Type     kit.FlexString `json:"type"`
				}
				if json.Unmarshal(pt, &block) == nil {
					if s := kit.FirstNonEmpty(string(block.Text), string(block.Content)); s != "" {
						out = append(out, s)
					} else if string(block.Type) == "input_image" || string(block.ImageURL) != "" {
						out = append(out, "[image]")
					}
				}
			}
		}
		return strings.Join(out, "\n")
	}
	if trimmed[0] == '{' {
		var obj struct {
			Text    kit.FlexString `json:"text"`
			Content kit.FlexString `json:"content"`
			Output  kit.FlexString `json:"output"`
		}
		if json.Unmarshal(trimmed, &obj) == nil {
			if s := kit.FirstNonEmpty(string(obj.Text), string(obj.Content), string(obj.Output)); s != "" {
				return s
			}
		}
		return string(trimmed)
	}
	return string(trimmed)
}

func extractReasoningSummary(raw json.RawMessage) string {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		return ""
	}
	if trimmed[0] == '"' {
		var s string
		if json.Unmarshal(trimmed, &s) == nil {
			return s
		}
		return ""
	}
	if trimmed[0] == '[' {
		var items []json.RawMessage
		if json.Unmarshal(trimmed, &items) != nil {
			return ""
		}
		var parts []string
		for _, item := range items {
			it := bytes.TrimSpace(item)
			if len(it) == 0 {
				continue
			}
			if it[0] == '"' {
				var s string
				if json.Unmarshal(it, &s) == nil && s != "" {
					parts = append(parts, s)
				}
				continue
			}
			if it[0] == '{' {
				var obj struct {
					Text kit.FlexString `json:"text"`
				}
				if json.Unmarshal(it, &obj) == nil && string(obj.Text) != "" {
					parts = append(parts, string(obj.Text))
				}
			}
		}
		return strings.Join(parts, "\n")
	}
	return ""
}

func decodeToolArguments(raw json.RawMessage) map[string]any {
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
			sTrim := strings.TrimSpace(s)
			if strings.HasPrefix(sTrim, "{") {
				var m map[string]any
				if json.Unmarshal([]byte(sTrim), &m) == nil && m != nil {
					return m
				}
			}
			if s != "" {
				return map[string]any{"input": s}
			}
			return map[string]any{}
		}
	}
	var anyVal any
	if json.Unmarshal(trimmed, &anyVal) == nil && anyVal != nil {
		return map[string]any{"input": anyVal}
	}
	return map[string]any{}
}

// deriveSessionIDFromPath extracts the thread UUID from a standard Codex
// rollout path (e.g. ".codex/sessions/2026/11/29/rollout-2026-11-29T18-17-56-<uuid>.jsonl")
// or falls back to the filename stem or DefaultUnknownSessionID.
func deriveSessionIDFromPath(relPath string) string {
	base := path.Base(relPath)
	base = strings.TrimSuffix(base, ".jsonl")
	if base == "" || base == "." || base == "/" {
		return kit.DefaultUnknownSessionID
	}
	// Standard format: rollout-YYYY-MM-DDTHH-MM-SS-<uuid> (UUID is 36 chars).
	if strings.HasPrefix(base, "rollout-") && len(base) > 36 {
		cand := base[len(base)-36:]
		if looksLikeUUID(cand) {
			return cand
		}
	}
	return kit.CapSessionID(base)
}

func looksLikeUUID(s string) bool {
	if len(s) != 36 {
		return false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		if i == 8 || i == 13 || i == 18 || i == 23 {
			if c != '-' {
				return false
			}
			continue
		}
		isHex := (c >= '0' && c <= '9') || (c >= 'a' && c <= 'f') || (c >= 'A' && c <= 'F')
		if !isHex {
			return false
		}
	}
	return true
}
