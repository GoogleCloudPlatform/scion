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

// Package claude implements a whole-run, streaming, deterministic Go converter
// for Claude Code native JSONL transcripts (.claude/projects/**/*.jsonl,
// including subagents/agent-*.jsonl).
//
// Event-to-step bundling, thinking/redacted_thinking extraction, tool_use /
// tool_result pairing, and sidechain/subagent handling are ported from
// Harbor's Claude Code adapter (harbor-framework/harbor, Apache-2.0,
// src/harbor/agents/installed/claude_code.py @ harbor==0.27.0), adapted to
// bounded-memory streaming and Scion's exclusive token + usage_records contract.
//
// Bounded-memory trade-offs:
//   - Streaming usage deduplication keeps a FIFO window of maxRecentUsageKeys
//     (256) distinct base keys (message.id + requestId) and emits each entry
//     upon eviction (or at EOF). Claude Code emits streaming chunks for a
//     single API call consecutively, so 256 distinct API calls comfortably
//     covers late or out-of-order chunks while keeping memory O(1). Chunks for
//     the same message arriving more than 256 API calls apart would not merge.
//   - Event UUID deduplication and completed tool_call tracking each use a
//     bounded FIFO ring set of 4096 entries so retained heap stays O(1) on
//     multi-hundred-MB transcripts.
package claude

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"math"
	"path"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/telemetrycontract"
	atifv18 "github.com/GoogleCloudPlatform/scion/pkg/trajectory/atif/v1_8"
	"github.com/GoogleCloudPlatform/scion/pkg/trajectory/convert"
)

const (
	// HarnessName is the canonical harness identifier for Claude Code.
	HarnessName = "claude"
	// ParserVersion is the converter parser version registered in
	// pkg/telemetrycontract (contract-v2 §B).
	ParserVersion = "claude-1"

	// maxOpenTurns caps how many turns with unresolved tool_calls are kept in
	// memory at once so streaming RSS stays bounded even on pathological logs.
	maxOpenTurns = 64

	// maxRecentUsageKeys bounds the FIFO deduplication window for distinct
	// (message.id, requestId) base keys before emitting finalized usage records.
	// Must be > maxOpenTurns so an open turn's usage entry is still present
	// when the turn flushes.
	maxRecentUsageKeys = 256

	// maxSeenUUIDs and maxCompletedCalls bound the FIFO dedupe ring buffers so
	// memory stays O(1) regardless of transcript length.
	maxSeenUUIDs      = 4096
	maxCompletedCalls = 4096

	// maxFieldTextBytes caps individual text/observation fields before encoding
	// so typical steps stay far below telemetrycontract.MaxNormalizerLineBytes.
	maxFieldTextBytes = 256 << 10 // 256 KiB

	// maxStepLinePayloadBytes leaves headroom for the outer atif_step JSONL
	// envelope (`{"type":"atif_step","session_id":"...","step":...}\n`) so
	// every emitted line stays <= telemetrycontract.MaxNormalizerLineBytes.
	maxStepLinePayloadBytes = telemetrycontract.MaxNormalizerLineBytes - 4096

	// syntheticModel is Claude Code's placeholder model name for non-LLM
	// synthetic messages, which must be dropped.
	syntheticModel = "<synthetic>"

	truncationMarker = "... [truncated]"
)

// anthropicRequestIDPattern matches Track 1's trusted Anthropic request ID
// shape (pkg/sciontool/telemetry/usage_analytics.go:698). Only IDs matching
// this shape are hashed into rid1: so Track 2 never emits a rid1: that Track 1
// cannot produce.
var anthropicRequestIDPattern = regexp.MustCompile(`^req_[A-Za-z0-9]{16,}$`)

// TestedHarnessVersions lists the glob patterns of Claude Code versions
// verified against this converter (contract-v2 §F). When Input.HarnessVersion
// is non-empty and matches none of these patterns, token_status is forced to
// "unverified".
var TestedHarnessVersions = []string{"2.1.*"}

// Converter converts Claude Code JSONL transcripts into Track 2 L1 records.
type Converter struct{}

// New returns a new Claude Code converter.
func New() *Converter {
	return &Converter{}
}

func init() {
	convert.Register(New())
}

// Harness implements convert.Converter.
func (*Converter) Harness() string { return HarnessName }

// ParserVersion implements convert.Converter.
func (*Converter) ParserVersion() string { return ParserVersion }

// IsTestedHarnessVersion reports whether ver matches TestedHarnessVersions.
// An empty version returns true (no mismatch override triggered).
func IsTestedHarnessVersion(ver string) bool {
	if ver == "" {
		return true
	}
	for _, pat := range TestedHarnessVersions {
		if ok, err := path.Match(pat, ver); err == nil && ok {
			return true
		}
	}
	return false
}

// Convert streams usage_record, atif_step, and session_meta records for all
// Claude Code JSONL files in in.Files in deterministic order.
func (c *Converter) Convert(ctx context.Context, in convert.Input, emit func(convert.Record) error) error {
	if emit == nil {
		return fmt.Errorf("claude converter: emit callback is nil")
	}

	// Copy and sort files deterministically by (NativeRelativePath, Generation).
	files := make([]convert.File, len(in.Files))
	copy(files, in.Files)
	sort.SliceStable(files, func(i, j int) bool {
		if files[i].NativeRelativePath != files[j].NativeRelativePath {
			return files[i].NativeRelativePath < files[j].NativeRelativePath
		}
		return files[i].Generation < files[j].Generation
	})

	forceUnverified := !IsTestedHarnessVersion(in.HarnessVersion)
	// Run-scoped state shared across all files and generations:
	// - stepIDBySession keeps step_id strictly increasing per session across generations.
	// - emittedDedupeKeys guarantees run-wide dedupe_key uniqueness using fixed 16-byte hashes.
	// - emittedATIFBaseKeys prevents reopened turns from double-counting ATIF step metrics.
	runState := &runSharedState{
		stepIDBySession:     make(map[string]int),
		emittedDedupeKeys:   make(map[[16]byte]struct{}),
		emittedATIFBaseKeys: make(map[[16]byte]struct{}),
	}

	for _, f := range files {
		if err := ctx.Err(); err != nil {
			return err
		}
		if f.Reader == nil {
			continue
		}
		if err := c.convertFile(ctx, f, in.HarnessVersion, forceUnverified, runState, emit); err != nil {
			return err
		}
	}
	return nil
}

type runSharedState struct {
	stepIDBySession     map[string]int
	emittedDedupeKeys   map[[16]byte]struct{}
	emittedATIFBaseKeys map[[16]byte]struct{}
}

func hashKey16(s string) [16]byte {
	sum := sha256.Sum256([]byte(s))
	var out [16]byte
	copy(out[:], sum[:16])
	return out
}

// boundedSet is a fixed-capacity FIFO string set with O(1) lookup and O(1)
// eviction so dedupe tracking uses strictly bounded memory.
type boundedSet struct {
	cap   int
	ring  []string
	head  int
	count int
	items map[string]struct{}
}

func newBoundedSet(capacity int) *boundedSet {
	return &boundedSet{
		cap:   capacity,
		ring:  make([]string, capacity),
		items: make(map[string]struct{}, capacity),
	}
}

func (s *boundedSet) Has(v string) bool {
	_, ok := s.items[v]
	return ok
}

func (s *boundedSet) Add(v string) {
	if _, ok := s.items[v]; ok {
		return
	}
	if s.count == s.cap {
		delete(s.items, s.ring[s.head])
	} else {
		s.count++
	}
	s.ring[s.head] = v
	s.head = (s.head + 1) % s.cap
	s.items[v] = struct{}{}
}

// rawEvent is the minimal top-level JSON structure of a Claude Code JSONL line.
type rawEvent struct {
	Type              string          `json:"type"`
	Subtype           string          `json:"subtype"`
	UUID              string          `json:"uuid"`
	SessionID         string          `json:"sessionId"`
	AgentID           string          `json:"agentId"`
	Version           string          `json:"version"`
	Timestamp         string          `json:"timestamp"`
	CWD               string          `json:"cwd"`
	GitBranch         string          `json:"gitBranch"`
	RequestID         string          `json:"requestId"`
	Speed             string          `json:"speed"`
	CostUSD           *float64        `json:"costUSD"`
	IsSidechain       bool            `json:"isSidechain"`
	IsCompactSummary  bool            `json:"isCompactSummary"`
	IsAPIErrorMessage bool            `json:"isApiErrorMessage"`
	Error             json.RawMessage `json:"error"`
	Summary           string          `json:"summary"`
	UserType          string          `json:"userType"`
	Message           *rawMessage     `json:"message"`
	ToolUseResult     map[string]any  `json:"toolUseResult"`
}

type rawMessage struct {
	ID           string          `json:"id"`
	Role         string          `json:"role"`
	Model        string          `json:"model"`
	StopReason   string          `json:"stop_reason"`
	StopSequence string          `json:"stop_sequence"`
	RequestID    string          `json:"requestId"`
	Speed        string          `json:"speed"`
	CostUSD      *float64        `json:"costUSD"`
	Content      json.RawMessage `json:"content"`
	Usage        *rawUsage       `json:"usage"`
}

type rawUsage struct {
	InputTokens              *int64             `json:"input_tokens"`
	OutputTokens             *int64             `json:"output_tokens"`
	CacheReadInputTokens     *int64             `json:"cache_read_input_tokens"`
	CacheCreationInputTokens *int64             `json:"cache_creation_input_tokens"`
	CacheCreation            *rawCacheCreation  `json:"cache_creation"`
	ServiceTier              string             `json:"service_tier"`
	Speed                    string             `json:"speed"`
	Iterations               []rawUsageIterItem `json:"iterations"`
}

type rawCacheCreation struct {
	Ephemeral5mInputTokens *int64 `json:"ephemeral_5m_input_tokens"`
	Ephemeral1hInputTokens *int64 `json:"ephemeral_1h_input_tokens"`
}

type rawUsageIterItem struct {
	Type                     string            `json:"type"`
	Model                    string            `json:"model"`
	InputTokens              *int64            `json:"input_tokens"`
	OutputTokens             *int64            `json:"output_tokens"`
	CacheReadInputTokens     *int64            `json:"cache_read_input_tokens"`
	CacheCreationInputTokens *int64            `json:"cache_creation_input_tokens"`
	CacheCreation            *rawCacheCreation `json:"cache_creation"`
	ServiceTier              string            `json:"service_tier"`
	Speed                    string            `json:"speed"`
	CostUSD                  *float64          `json:"costUSD"`
}

// baseUsageEntry holds the streaming-collapsed usage state for one logical API
// call base key (`claude:<message.id>:<requestId>`). When any chunk for this
// base key carries `usage.iterations`, iteration expansion permanently
// supersedes the plain aggregate regardless of chunk order (R1).
type baseUsageEntry struct {
	baseKey       string
	hasIterations bool
	aggregate     *telemetrycontract.UsageRecordInput
	iterations    map[int]*telemetrycontract.UsageRecordInput // 1-based iteration index
}

func (e *baseUsageEntry) records() []telemetrycontract.UsageRecordInput {
	if e.hasIterations {
		indices := make([]int, 0, len(e.iterations))
		for idx := range e.iterations {
			indices = append(indices, idx)
		}
		sort.Ints(indices)
		out := make([]telemetrycontract.UsageRecordInput, 0, len(indices))
		for _, idx := range indices {
			out = append(out, *e.iterations[idx])
		}
		return out
	}
	if e.aggregate != nil {
		return []telemetrycontract.UsageRecordInput{*e.aggregate}
	}
	return nil
}

type toolCallState struct {
	call      atifv18.ToolCall
	hasResult bool
	result    atifv18.ObservationResult
}

type turnState struct {
	msgID         string
	timestamp     string
	modelName     string
	textParts     []string
	reasonPart    []string
	toolCalls     []*toolCallState
	extra         map[string]any
	usageBaseKeys []string
	truncated     bool
}

type fileState struct {
	relPath         string
	isSubagent      bool
	subagentID      string
	parentSessionID string
	sessionID       string
	agentVersion    string
	defaultModel    string
	forceUnverified bool

	run          *runSharedState
	stepsEmitted int
	usageEmitted int

	// Bounded working sets for streaming conversion (R4).
	openTurns      []*turnState
	turnByMsgID    map[string]*turnState
	pendingCalls   map[string]*toolCallState
	completedCalls *boundedSet
	seenEventUUIDs *boundedSet

	// Bounded FIFO window of recent base usage entries (maxRecentUsageKeys).
	usageFIFO  []string
	usageByKey map[string]*baseUsageEntry

	// Counters for session_meta.stats.
	linesRead             int
	parseErrors           int
	firstParseError       string
	partialTrailingLines  int
	skippedSidechain      int
	droppedSynthetic      int
	compactionEvents      int
	apiErrorEvents        int
	duplicateUsageSkipped int
}

func parseClaudePath(relPath string) (isSubagent bool, parentSessionID, subagentID string) {
	norm := filepath.ToSlash(relPath)
	parts := strings.Split(norm, "/")
	base := strings.TrimSuffix(path.Base(norm), ".jsonl")
	for i := 0; i < len(parts); i++ {
		if parts[i] == "subagents" && i > 0 {
			parent := parts[i-1]
			aid := strings.TrimPrefix(base, "agent-")
			return true, parent, aid
		}
	}
	return false, base, ""
}

func (c *Converter) convertFile(ctx context.Context, f convert.File, harnessVersion string, forceUnverified bool, runState *runSharedState, emit func(convert.Record) error) error {
	isSub, pathParent, pathSubID := parseClaudePath(f.NativeRelativePath)

	st := &fileState{
		relPath:         f.NativeRelativePath,
		isSubagent:      isSub,
		subagentID:      pathSubID,
		parentSessionID: pathParent,
		agentVersion:    harnessVersion,
		forceUnverified: forceUnverified,
		run:             runState,
		turnByMsgID:     make(map[string]*turnState),
		pendingCalls:    make(map[string]*toolCallState),
		completedCalls:  newBoundedSet(maxCompletedCalls),
		seenEventUUIDs:  newBoundedSet(maxSeenUUIDs),
		usageByKey:      make(map[string]*baseUsageEntry, maxRecentUsageKeys),
	}
	if isSub {
		st.sessionID = fmt.Sprintf("%s:subagent:%s", pathParent, pathSubID)
	} else {
		st.sessionID = pathParent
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
			// Ignore partial final line lacking a terminating newline.
			if len(line) > 0 && line[len(line)-1] != '\n' {
				st.partialTrailingLines++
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
		st.linesRead++

		var ev rawEvent
		if err := json.Unmarshal(trimmed, &ev); err != nil {
			st.recordParseError(fmt.Sprintf("line %d: %v", st.linesRead, err))
			if readErr == io.EOF {
				break
			}
			continue
		}

		if err := st.processEvent(&ev, emit); err != nil {
			return err
		}

		if readErr == io.EOF {
			break
		}
	}

	// Flush all remaining open turns, then drain remaining usage entries in FIFO order.
	if err := st.flushAllTurns(emit); err != nil {
		return err
	}
	if err := st.drainUsageFIFO(emit); err != nil {
		return err
	}

	// Always emit session_meta (including zero-step sessions, contract-v3 §E).
	ver := st.agentVersion
	if ver == "" {
		ver = "unknown"
	}
	var modelPtr *string
	if st.defaultModel != "" {
		m := st.defaultModel
		modelPtr = &m
	}
	var parentPtr *string
	if st.isSubagent && st.parentSessionID != "" {
		p := st.parentSessionID
		parentPtr = &p
	}
	stats := map[string]any{
		"lines_read":              st.linesRead,
		"steps_emitted":           st.stepsEmitted,
		"usage_records_emitted":   st.usageEmitted,
		"partial_trailing_lines":  st.partialTrailingLines,
		"skipped_sidechain":       st.skippedSidechain,
		"dropped_synthetic":       st.droppedSynthetic,
		"compaction_events":       st.compactionEvents,
		"api_error_events":        st.apiErrorEvents,
		"duplicate_usage_skipped": st.duplicateUsageSkipped,
	}
	if st.parseErrors > 0 {
		stats["parse_error"] = map[string]any{
			"count":       st.parseErrors,
			"first_error": truncateRunes(st.firstParseError, 256),
		}
	}
	meta := &convert.SessionMeta{
		SessionID:          st.sessionID,
		NativeRelativePath: st.relPath,
		Agent: atifv18.Agent{
			Name:      "claude-code",
			Version:   ver,
			ModelName: modelPtr,
			Extra: map[string]any{
				"scion": map[string]any{
					"parser_version": ParserVersion,
				},
			},
		},
		IsSubagent:      st.isSubagent,
		ParentSessionID: parentPtr,
		Stats:           stats,
	}
	if err := emit(convert.Record{
		Type:        convert.RecordTypeSessionMeta,
		SessionMeta: meta,
	}); err != nil {
		return err
	}

	return nil
}

func truncateRunes(s string, maxRunes int) string {
	runes := []rune(s)
	if len(runes) <= maxRunes {
		return s
	}
	return string(runes[:maxRunes])
}

func (st *fileState) nextStepID() int {
	st.run.stepIDBySession[st.sessionID]++
	st.stepsEmitted++
	return st.run.stepIDBySession[st.sessionID]
}

func (st *fileState) recordParseError(msg string) {
	st.parseErrors++
	if st.firstParseError == "" {
		st.firstParseError = msg
	}
}

func (st *fileState) processEvent(ev *rawEvent, emit func(convert.Record) error) error {
	// Deduplicate exact replayed event UUIDs within the bounded window
	// (Harbor claude_code.py:1347-1359).
	if ev.UUID != "" {
		if st.seenEventUUIDs.Has(ev.UUID) {
			return nil
		}
		st.seenEventUUIDs.Add(ev.UUID)
	}

	// Skip sidechain lines in parent files; they are read from subagents/agent-*.jsonl.
	if !st.isSubagent && ev.IsSidechain {
		st.skippedSidechain++
		return nil
	}

	// Adopt session/version/subagent identity from the first event that carries it.
	if ev.SessionID != "" {
		if st.isSubagent {
			st.parentSessionID = ev.SessionID
			if ev.AgentID != "" {
				st.subagentID = ev.AgentID
			}
			st.sessionID = fmt.Sprintf("%s:subagent:%s", st.parentSessionID, st.subagentID)
		} else {
			st.sessionID = ev.SessionID
		}
	}
	if ev.AgentID != "" && st.isSubagent {
		st.subagentID = ev.AgentID
		st.sessionID = fmt.Sprintf("%s:subagent:%s", st.parentSessionID, st.subagentID)
	}
	if ev.Version != "" && st.agentVersion == "" {
		st.agentVersion = ev.Version
	}

	// Handle summary / compaction boundary lines.
	if ev.Type == "summary" || (ev.Type == "system" && ev.Subtype == "compact_boundary") {
		st.compactionEvents++
		if err := st.flushAllTurns(emit); err != nil {
			return err
		}
		if strings.TrimSpace(ev.Summary) != "" {
			copied := true
			summaryText, wasTrunc := truncateText(ev.Summary, maxFieldTextBytes)
			step := &atifv18.Step{
				StepID:          st.nextStepID(),
				Timestamp:       optStrPtr(normalizeTimestamp(ev.Timestamp)),
				Source:          "system",
				Message:         atifv18.TextMessage(summaryText),
				IsCopiedContext: &copied,
			}
			if wasTrunc {
				step.Extra = map[string]any{"truncated": true}
			}
			return st.emitBoundedStep(step, emit)
		}
		return nil
	}

	// Handle standalone API error lines.
	isAPIError := ev.IsAPIErrorMessage || ev.Type == "api_error" || hasNonNullJSON(ev.Error)
	if isAPIError && ev.Type != "assistant" {
		st.apiErrorEvents++
		return st.recordAPIErrorUsage(ev, emit)
	}

	if ev.Message == nil {
		return nil
	}

	switch ev.Type {
	case "assistant":
		return st.handleAssistant(ev, isAPIError, emit)
	case "user":
		return st.handleUser(ev, emit)
	default:
		return nil
	}
}

func (st *fileState) handleAssistant(ev *rawEvent, isAPIError bool, emit func(convert.Record) error) error {
	msg := ev.Message
	// Claude Code 2.1 writes API errors as type:"assistant" with
	// isApiErrorMessage:true and model:"<synthetic>". Record them as
	// status:"error" usage rows rather than dropping them with ordinary
	// non-error <synthetic> placeholders, and skip emitting a synthetic ATIF step.
	if msg.Model == syntheticModel {
		if isAPIError {
			st.apiErrorEvents++
			return st.recordAPIErrorUsage(ev, emit)
		}
		st.droppedSynthetic++
		return nil
	}
	if isAPIError {
		st.apiErrorEvents++
	}
	if msg.Model != "" && st.defaultModel == "" {
		st.defaultModel = msg.Model
	}

	// Record usage (including iterations expansion and max-per-channel dedupe).
	baseKey, err := st.recordAssistantUsage(ev, isAPIError, emit)
	if err != nil {
		return err
	}

	// Extract text, reasoning, and tool_use blocks (Harbor claude_code.py:993-1076).
	text, reasoning, toolBlocks, contentTrunc := extractAssistantContent(msg.Content)

	// Skip empty non-tool assistant lines (e.g. pure API error stub without content).
	if text == "" && reasoning == "" && len(toolBlocks) == 0 && baseKey == "" {
		return nil
	}

	var turn *turnState
	if msg.ID != "" {
		turn = st.turnByMsgID[msg.ID]
	}
	if turn == nil {
		// Flush completed turns from the head before opening a new turn.
		if err := st.flushCompletedPrefix(emit); err != nil {
			return err
		}
		// Enforce bounded open-turn window.
		for len(st.openTurns) >= maxOpenTurns {
			if err := st.flushOldestTurn(emit); err != nil {
				return err
			}
		}

		modelName := msg.Model
		if modelName == "" {
			modelName = st.defaultModel
		}
		extra := buildAssistantExtra(ev, st.isSubagent, st.subagentID)
		turn = &turnState{
			msgID:     msg.ID,
			timestamp: normalizeTimestamp(ev.Timestamp),
			modelName: modelName,
			extra:     extra,
		}
		st.openTurns = append(st.openTurns, turn)
		if msg.ID != "" {
			st.turnByMsgID[msg.ID] = turn
		}
	}

	if contentTrunc {
		turn.truncated = true
	}
	if text != "" {
		turn.textParts = append(turn.textParts, text)
	}
	if reasoning != "" {
		turn.reasonPart = append(turn.reasonPart, reasoning)
	}
	if baseKey != "" && !containsString(turn.usageBaseKeys, baseKey) {
		turn.usageBaseKeys = append(turn.usageBaseKeys, baseKey)
	}

	for _, tb := range toolBlocks {
		callID := stringField(tb, "id")
		if callID == "" {
			callID = stringField(tb, "tool_use_id")
		}
		if callID == "" {
			continue
		}
		if _, pending := st.pendingCalls[callID]; pending {
			continue
		}
		if st.completedCalls.Has(callID) {
			continue
		}
		args := map[string]any{}
		if rawIn, ok := tb["input"]; ok && rawIn != nil {
			if m, ok := rawIn.(map[string]any); ok {
				args = m
			} else {
				args = map[string]any{"input": rawIn}
			}
		}
		tc := &toolCallState{
			call: atifv18.ToolCall{
				ToolCallID:   callID,
				FunctionName: stringField(tb, "name"),
				Arguments:    args,
			},
		}
		turn.toolCalls = append(turn.toolCalls, tc)
		st.pendingCalls[callID] = tc
	}

	return nil
}

func (st *fileState) handleUser(ev *rawEvent, emit func(convert.Record) error) error {
	raw := bytes.TrimSpace(ev.Message.Content)
	if len(raw) == 0 || bytes.Equal(raw, []byte("null")) {
		return nil
	}

	// Plain string user message.
	if raw[0] == '"' {
		var text string
		if err := json.Unmarshal(raw, &text); err != nil {
			return nil
		}
		if strings.TrimSpace(text) == "" {
			return nil
		}
		if err := st.flushAllTurns(emit); err != nil {
			return err
		}
		return st.emitUserStep(ev, text, emit)
	}

	// Array of content blocks (may contain tool_result and/or text blocks).
	if raw[0] == '[' {
		var blocks []any
		dec := json.NewDecoder(bytes.NewReader(raw))
		dec.UseNumber()
		if err := dec.Decode(&blocks); err != nil {
			return nil
		}
		var textParts []string
		for _, item := range blocks {
			m, ok := item.(map[string]any)
			if !ok {
				continue
			}
			btype := stringField(m, "type")
			switch btype {
			case "text":
				if txt, ok := m["text"].(string); ok {
					textParts = append(textParts, txt)
				}
			case "tool_result":
				callID := stringField(m, "tool_use_id")
				formatted, wasTrunc := formatToolResult(m, ev.ToolUseResult)
				if tc, ok := st.pendingCalls[callID]; ok && callID != "" {
					delete(st.pendingCalls, callID)
					st.completedCalls.Add(callID)
					cid := callID
					tc.hasResult = true
					tc.result = atifv18.ObservationResult{
						SourceCallID: &cid,
					}
					if formatted != "" {
						mc := atifv18.TextMessage(formatted)
						tc.result.Content = &mc
					}
					resExtra := map[string]any{}
					if isErr, ok := m["is_error"]; ok && isErr != nil {
						resExtra["tool_result_is_error"] = isErr
					}
					if wasTrunc {
						resExtra["truncated"] = true
					}
					if len(resExtra) > 0 {
						tc.result.Extra = resExtra
					}
				}
			}
		}

		// Flush any turns whose tool calls are now all resolved.
		if err := st.flushCompletedPrefix(emit); err != nil {
			return err
		}

		joined := strings.Join(textParts, "\n")
		if strings.TrimSpace(joined) != "" {
			if err := st.flushAllTurns(emit); err != nil {
				return err
			}
			return st.emitUserStep(ev, joined, emit)
		}
	}

	return nil
}

func (st *fileState) emitUserStep(ev *rawEvent, text string, emit func(convert.Record) error) error {
	text, wasTrunc := truncateText(text, maxFieldTextBytes)
	extra := map[string]any{
		"scion": map[string]any{
			"scion_input_channel": "unknown",
		},
	}
	if wasTrunc {
		extra["truncated"] = true
	}
	if st.isSubagent {
		extra["is_sidechain"] = true
		if st.subagentID != "" {
			extra["agent_id"] = st.subagentID
		}
	}
	var copiedPtr *bool
	if ev.IsCompactSummary {
		b := true
		copiedPtr = &b
	}
	step := &atifv18.Step{
		StepID:          st.nextStepID(),
		Timestamp:       optStrPtr(normalizeTimestamp(ev.Timestamp)),
		Source:          "user",
		Message:         atifv18.TextMessage(text),
		IsCopiedContext: copiedPtr,
		Extra:           extra,
	}
	return st.emitBoundedStep(step, emit)
}

func (st *fileState) turnHasPendingCalls(t *turnState) bool {
	for _, tc := range t.toolCalls {
		if _, ok := st.pendingCalls[tc.call.ToolCallID]; ok {
			return true
		}
	}
	return false
}

func (st *fileState) flushCompletedPrefix(emit func(convert.Record) error) error {
	for len(st.openTurns) > 0 {
		if st.turnHasPendingCalls(st.openTurns[0]) {
			break
		}
		if err := st.flushOldestTurn(emit); err != nil {
			return err
		}
	}
	return nil
}

func (st *fileState) flushAllTurns(emit func(convert.Record) error) error {
	for len(st.openTurns) > 0 {
		if err := st.flushOldestTurn(emit); err != nil {
			return err
		}
	}
	return nil
}

func (st *fileState) flushOldestTurn(emit func(convert.Record) error) error {
	turn := st.openTurns[0]
	st.openTurns = st.openTurns[1:]
	if turn.msgID != "" && st.turnByMsgID[turn.msgID] == turn {
		delete(st.turnByMsgID, turn.msgID)
	}
	for _, tc := range turn.toolCalls {
		delete(st.pendingCalls, tc.call.ToolCallID)
	}

	metrics, llmCalls := st.buildStepMetrics(turn.usageBaseKeys)
	if llmCalls < 1 {
		llmCalls = 1
	}

	msgText, msgTrunc := truncateText(strings.Join(turn.textParts, "\n\n"), maxFieldTextBytes)
	extra := turn.extra
	if turn.truncated || msgTrunc {
		extra = ensureExtraMap(extra)
		extra["truncated"] = true
	}

	step := &atifv18.Step{
		StepID:       st.nextStepID(),
		Timestamp:    optStrPtr(turn.timestamp),
		Source:       "agent",
		ModelName:    optStrPtr(turn.modelName),
		Message:      atifv18.TextMessage(msgText),
		LLMCallCount: &llmCalls,
		Metrics:      metrics,
		Extra:        extra,
	}
	if len(turn.reasonPart) > 0 {
		r, rTrunc := truncateText(strings.Join(turn.reasonPart, "\n\n"), maxFieldTextBytes)
		step.ReasoningContent = &r
		if rTrunc {
			step.Extra = ensureExtraMap(step.Extra)
			step.Extra["truncated"] = true
		}
	}
	if len(turn.toolCalls) > 0 {
		tcs := make([]atifv18.ToolCall, 0, len(turn.toolCalls))
		var results []atifv18.ObservationResult
		for _, tc := range turn.toolCalls {
			tcs = append(tcs, tc.call)
			if tc.hasResult {
				results = append(results, tc.result)
			}
		}
		step.ToolCalls = tcs
		if len(results) > 0 {
			step.Observation = &atifv18.Observation{Results: results}
		}
	}

	return st.emitBoundedStep(step, emit)
}

// emitBoundedStep guarantees that the serialized Step fits comfortably within
// telemetrycontract.MaxNormalizerLineBytes (1 MiB) by shrinking observation
// results, message/reasoning, and oversized tool_call arguments if needed,
// while preserving step.Metrics and step.Metrics.Extra verbatim (R3).
func (st *fileState) emitBoundedStep(step *atifv18.Step, emit func(convert.Record) error) error {
	enforceStepLineBudget(step, maxStepLinePayloadBytes)
	return emit(convert.Record{
		Type:      convert.RecordTypeATIFStep,
		SessionID: st.sessionID,
		ATIFStep:  step,
	})
}

// enforceStepLineBudget guarantees that the JSON-encoded Step (including HTML
// and control-character escaping) fits within maxBytes while preserving
// step.Metrics and step.Metrics.Extra intact.
//
// It iteratively halves the largest encoded offender (observation content,
// message, reasoning_content, or oversized tool_call arguments) and finishes
// with an unconditional last-resort marker replacement if needed so encoding
// can never exceed telemetrycontract.MaxNormalizerLineBytes.
func enforceStepLineBudget(step *atifv18.Step, maxBytes int) {
	encodedLen := func() int {
		b, err := atifv18.EncodeStep(step)
		if err != nil {
			return maxBytes + 1
		}
		return len(b)
	}
	if encodedLen() <= maxBytes {
		return
	}

	markTruncated := func() {
		step.Extra = ensureExtraMap(step.Extra)
		step.Extra["truncated"] = true
	}

	// Iteratively shrink the largest field by encoded size until the step fits.
	for iter := 0; iter < 64 && encodedLen() > maxBytes; iter++ {
		bestKind := ""
		bestIdx := -1
		bestEncLen := 0

		if step.Observation != nil {
			for i := range step.Observation.Results {
				c := step.Observation.Results[i].Content
				if c != nil && !c.IsParts && len(c.Text) > len(truncationMarker)+16 {
					if eb, err := json.Marshal(c.Text); err == nil && len(eb) > bestEncLen {
						bestEncLen = len(eb)
						bestKind = "obs"
						bestIdx = i
					}
				}
			}
		}
		if !step.Message.IsParts && len(step.Message.Text) > len(truncationMarker)+16 {
			if eb, err := json.Marshal(step.Message.Text); err == nil && len(eb) > bestEncLen {
				bestEncLen = len(eb)
				bestKind = "msg"
			}
		}
		if step.ReasoningContent != nil && len(*step.ReasoningContent) > len(truncationMarker)+16 {
			if eb, err := json.Marshal(*step.ReasoningContent); err == nil && len(eb) > bestEncLen {
				bestEncLen = len(eb)
				bestKind = "reason"
			}
		}
		for i := range step.ToolCalls {
			if _, already := step.ToolCalls[i].Arguments["_truncated"]; already {
				continue
			}
			if eb, err := json.Marshal(step.ToolCalls[i].Arguments); err == nil && len(eb) > 256 && len(eb) > bestEncLen {
				bestEncLen = len(eb)
				bestKind = "args"
				bestIdx = i
			}
		}

		if bestKind == "" {
			break
		}
		switch bestKind {
		case "obs":
			c := step.Observation.Results[bestIdx].Content
			newCap := len(c.Text) / 2
			if newCap < len(truncationMarker)+16 {
				newCap = len(truncationMarker) + 16
			}
			trimmed, _ := truncateText(c.Text, newCap)
			mc := atifv18.TextMessage(trimmed)
			step.Observation.Results[bestIdx].Content = &mc
			step.Observation.Results[bestIdx].Extra = ensureExtraMap(step.Observation.Results[bestIdx].Extra)
			step.Observation.Results[bestIdx].Extra["truncated"] = true
			markTruncated()
		case "msg":
			newCap := len(step.Message.Text) / 2
			if newCap < len(truncationMarker)+16 {
				newCap = len(truncationMarker) + 16
			}
			trimmed, _ := truncateText(step.Message.Text, newCap)
			step.Message = atifv18.TextMessage(trimmed)
			markTruncated()
		case "reason":
			newCap := len(*step.ReasoningContent) / 2
			if newCap < len(truncationMarker)+16 {
				newCap = len(truncationMarker) + 16
			}
			trimmed, _ := truncateText(*step.ReasoningContent, newCap)
			step.ReasoningContent = &trimmed
			markTruncated()
		case "args":
			ab, _ := json.Marshal(step.ToolCalls[bestIdx].Arguments)
			step.ToolCalls[bestIdx].Arguments = map[string]any{
				"_truncated":      true,
				"_original_bytes": len(ab),
			}
			markTruncated()
		}
	}

	// Unconditional last-resort fallback: replace bulky content with minimal
	// markers while preserving step.Metrics and step.Metrics.Extra intact.
	if encodedLen() > maxBytes {
		const fallbackMarker = "[truncated: line exceeded 1 MiB limit]"
		step.Message = atifv18.TextMessage(fallbackMarker)
		step.ReasoningContent = nil
		for i := range step.ToolCalls {
			step.ToolCalls[i].Arguments = map[string]any{"_truncated": true}
		}
		if step.Observation != nil {
			for i := range step.Observation.Results {
				mc := atifv18.TextMessage(fallbackMarker)
				step.Observation.Results[i].Content = &mc
				step.Observation.Results[i].Extra = map[string]any{"truncated": true}
			}
		}
		markTruncated()
	}
}

func (st *fileState) recordAssistantUsage(ev *rawEvent, isAPIError bool, emit func(convert.Record) error) (string, error) {
	msg := ev.Message
	rawReqID := firstNonEmpty(ev.RequestID, msg.RequestID)
	shapedReqID := shapeGateRequestID(rawReqID)
	baseKey := buildDedupeKey(msg.ID, rawReqID, st.sessionID, ev.UUID)
	eventTS := normalizeTimestampStrict(ev.Timestamp)
	if eventTS == "" {
		// O6: never fabricate 1970-01-01T00:00:00Z; mark as parse error and
		// skip emitting a usage_record with a synthetic timestamp.
		if msg.Usage != nil || isAPIError {
			st.recordParseError(fmt.Sprintf("line %d: missing or invalid timestamp %q on assistant usage event", st.linesRead, ev.Timestamp))
		}
		return "", nil
	}

	status := telemetrycontract.UsageRecordStatusOK
	if isAPIError {
		status = telemetrycontract.UsageRecordStatusError
	}

	modelName, modelSrc := resolveModel(msg.Model)
	usage := msg.Usage
	if usage == nil {
		if isAPIError {
			if err := st.mergeBaseAggregate(baseKey, telemetrycontract.UsageRecordInput{
				SessionID:          st.sessionID,
				NativeRequestIDRaw: shapedReqID,
				DedupeKey:          baseKey,
				EventTS:            eventTS,
				Model:              modelName,
				ModelSource:        modelSrc,
				ServiceTier:        resolveServiceTier(msg.Speed, ev.Speed, ""),
				Status:             status,
				Calls:              1,
				TokenStatus:        st.effectiveTokenStatus(telemetrycontract.TokenStatusNotReported),
				IsSubagent:         st.isSubagent,
				SubagentID:         st.subagentID,
			}, emit); err != nil {
				return "", err
			}
			return baseKey, nil
		}
		return "", nil
	}

	// Expand usage.iterations when present (design §5.3, R1).
	if len(usage.Iterations) > 0 {
		var expanded []struct {
			idx int
			rec telemetrycontract.UsageRecordInput
		}
		for idx, iter := range usage.Iterations {
			iterModel := firstNonEmpty(iter.Model, msg.Model)
			if iterModel == syntheticModel {
				continue
			}
			iterKey := fmt.Sprintf("%s:iter:%d", baseKey, idx+1)
			tier := resolveServiceTier(
				firstNonEmpty(iter.Speed, usage.Speed, msg.Speed, ev.Speed),
				"",
				firstNonEmpty(iter.ServiceTier, usage.ServiceTier),
			)
			iterModelName, iterModelSrc := resolveModel(iterModel)
			rec := telemetrycontract.UsageRecordInput{
				SessionID:          st.sessionID,
				NativeRequestIDRaw: shapedReqID,
				DedupeKey:          iterKey,
				EventTS:            eventTS,
				Model:              iterModelName,
				ModelSource:        iterModelSrc,
				ServiceTier:        tier,
				Status:             status,
				Calls:              1,
				Input:              nonNegPtr(iter.InputTokens),
				Output:             nonNegPtr(iter.OutputTokens),
				CacheRead:          nonNegPtr(iter.CacheReadInputTokens),
				CacheWrite:         nonNegPtr(iter.CacheCreationInputTokens),
				CacheWrite1h:       cacheWrite1hPtr(iter.CacheCreation),
				InputDerivation:    telemetrycontract.InputDerivationReported,
				TokenStatus:        st.effectiveTokenStatus(telemetrycontract.TokenStatusReported),
				IsSubagent:         st.isSubagent,
				SubagentID:         st.subagentID,
			}
			applyCost(&rec, iter.CostUSD)
			expanded = append(expanded, struct {
				idx int
				rec telemetrycontract.UsageRecordInput
			}{idx: idx + 1, rec: rec})
		}
		if len(expanded) == 0 {
			return "", nil
		}
		// If iterations lack per-iteration costUSD but the event/message carries
		// costUSD, allocate total reported_cost_micros proportionally by total
		// tokens across iterations (remainder on last iteration) so cost is
		// preserved without double-counting.
		anyIterCost := false
		for i := range expanded {
			if expanded[i].rec.ReportedCostMicros != nil {
				anyIterCost = true
				break
			}
		}
		eventCost := ev.CostUSD
		if eventCost == nil {
			eventCost = msg.CostUSD
		}
		if !anyIterCost && eventCost != nil && !math.IsNaN(*eventCost) && !math.IsInf(*eventCost, 0) && *eventCost >= 0 {
			totalMicros := int64(math.Round(*eventCost * 1e6))
			var totalWeight int64
			weights := make([]int64, len(expanded))
			for i := range expanded {
				w := ptrVal(expanded[i].rec.Input) + ptrVal(expanded[i].rec.Output) +
					ptrVal(expanded[i].rec.CacheRead) + ptrVal(expanded[i].rec.CacheWrite)
				weights[i] = w
				totalWeight += w
			}
			allocated := int64(0)
			for i := range expanded {
				var share int64
				if i == len(expanded)-1 {
					share = totalMicros - allocated
				} else if totalWeight > 0 {
					share = (totalMicros * weights[i]) / totalWeight
				} else {
					share = totalMicros / int64(len(expanded))
				}
				allocated += share
				s := share
				expanded[i].rec.ReportedCostMicros = &s
				expanded[i].rec.ReportedCostCurrency = "USD"
				expanded[i].rec.ReportedCostSource = "provider"
			}
		}
		if err := st.mergeBaseIterations(baseKey, expanded, emit); err != nil {
			return "", err
		}
		return baseKey, nil
	}

	tier := resolveServiceTier(firstNonEmpty(usage.Speed, msg.Speed, ev.Speed), "", usage.ServiceTier)
	costPtr := ev.CostUSD
	if costPtr == nil {
		costPtr = msg.CostUSD
	}
	rec := telemetrycontract.UsageRecordInput{
		SessionID:          st.sessionID,
		NativeRequestIDRaw: shapedReqID,
		DedupeKey:          baseKey,
		EventTS:            eventTS,
		Model:              modelName,
		ModelSource:        modelSrc,
		ServiceTier:        tier,
		Status:             status,
		Calls:              1,
		Input:              nonNegPtr(usage.InputTokens),
		Output:             nonNegPtr(usage.OutputTokens),
		CacheRead:          nonNegPtr(usage.CacheReadInputTokens),
		CacheWrite:         nonNegPtr(usage.CacheCreationInputTokens),
		CacheWrite1h:       cacheWrite1hPtr(usage.CacheCreation),
		InputDerivation:    telemetrycontract.InputDerivationReported,
		TokenStatus:        st.effectiveTokenStatus(telemetrycontract.TokenStatusReported),
		IsSubagent:         st.isSubagent,
		SubagentID:         st.subagentID,
	}
	applyCost(&rec, costPtr)
	if err := st.mergeBaseAggregate(baseKey, rec, emit); err != nil {
		return "", err
	}
	return baseKey, nil
}

func (st *fileState) recordAPIErrorUsage(ev *rawEvent, emit func(convert.Record) error) error {
	rawReqID := ev.RequestID
	msgID := ""
	model := ""
	if ev.Message != nil {
		msgID = ev.Message.ID
		model = ev.Message.Model
		rawReqID = firstNonEmpty(rawReqID, ev.Message.RequestID)
	}
	if model == syntheticModel {
		model = ""
	}
	eventTS := normalizeTimestampStrict(ev.Timestamp)
	if eventTS == "" {
		st.recordParseError(fmt.Sprintf("line %d: missing or invalid timestamp %q on api_error event", st.linesRead, ev.Timestamp))
		return nil
	}
	baseKey := buildDedupeKey(msgID, rawReqID, st.sessionID, ev.UUID)
	modelName, modelSrc := resolveModel(model)
	rec := telemetrycontract.UsageRecordInput{
		SessionID:          st.sessionID,
		NativeRequestIDRaw: shapeGateRequestID(rawReqID),
		DedupeKey:          baseKey,
		EventTS:            eventTS,
		Model:              modelName,
		ModelSource:        modelSrc,
		ServiceTier:        resolveServiceTier(ev.Speed, "", ""),
		Status:             telemetrycontract.UsageRecordStatusError,
		Calls:              1,
		TokenStatus:        st.effectiveTokenStatus(telemetrycontract.TokenStatusNotReported),
		IsSubagent:         st.isSubagent,
		SubagentID:         st.subagentID,
	}
	applyCost(&rec, ev.CostUSD)
	return st.mergeBaseAggregate(baseKey, rec, emit)
}

func (st *fileState) ensureBaseUsageEntry(baseKey string, emit func(convert.Record) error) (*baseUsageEntry, error) {
	if existing, ok := st.usageByKey[baseKey]; ok {
		return existing, nil
	}
	// Evict oldest entry when the bounded FIFO reaches capacity (R4).
	for len(st.usageFIFO) >= maxRecentUsageKeys {
		oldestKey := st.usageFIFO[0]
		st.usageFIFO = st.usageFIFO[1:]
		oldest := st.usageByKey[oldestKey]
		delete(st.usageByKey, oldestKey)
		if err := st.emitBaseUsageEntry(oldest, emit); err != nil {
			return nil, err
		}
	}
	entry := &baseUsageEntry{baseKey: baseKey}
	st.usageFIFO = append(st.usageFIFO, baseKey)
	st.usageByKey[baseKey] = entry
	return entry, nil
}

func (st *fileState) mergeBaseAggregate(baseKey string, next telemetrycontract.UsageRecordInput, emit func(convert.Record) error) error {
	entry, err := st.ensureBaseUsageEntry(baseKey, emit)
	if err != nil {
		return err
	}
	// R1: once iterations have been seen for this base key, ignore plain
	// aggregate chunks so reverse chunk order never resurrects double-counting.
	if entry.hasIterations {
		return nil
	}
	if entry.aggregate == nil {
		recCopy := next
		entry.aggregate = &recCopy
		return nil
	}
	mergeUsageRecord(entry.aggregate, &next)
	return nil
}

func (st *fileState) mergeBaseIterations(baseKey string, items []struct {
	idx int
	rec telemetrycontract.UsageRecordInput
}, emit func(convert.Record) error) error {
	entry, err := st.ensureBaseUsageEntry(baseKey, emit)
	if err != nil {
		return err
	}
	// R1: iteration expansion supersedes any earlier plain aggregate chunk.
	entry.hasIterations = true
	entry.aggregate = nil
	if entry.iterations == nil {
		entry.iterations = make(map[int]*telemetrycontract.UsageRecordInput, len(items))
	}
	for _, it := range items {
		if existing, ok := entry.iterations[it.idx]; ok {
			mergeUsageRecord(existing, &it.rec)
		} else {
			recCopy := it.rec
			entry.iterations[it.idx] = &recCopy
		}
	}
	return nil
}

func (st *fileState) emitBaseUsageEntry(entry *baseUsageEntry, emit func(convert.Record) error) error {
	if entry == nil {
		return nil
	}
	for _, rec := range entry.records() {
		// Guarantee run-wide dedupe_key uniqueness across all files,
		// generations, and post-eviction late chunks.
		kh := hashKey16(rec.DedupeKey)
		if _, seen := st.run.emittedDedupeKeys[kh]; seen {
			st.duplicateUsageSkipped++
			continue
		}
		st.run.emittedDedupeKeys[kh] = struct{}{}

		recCopy := rec
		st.usageEmitted++
		if err := emit(convert.Record{
			Type:  convert.RecordTypeUsage,
			Usage: &recCopy,
		}); err != nil {
			return err
		}
	}
	return nil
}

func (st *fileState) drainUsageFIFO(emit func(convert.Record) error) error {
	for _, key := range st.usageFIFO {
		entry := st.usageByKey[key]
		delete(st.usageByKey, key)
		if err := st.emitBaseUsageEntry(entry, emit); err != nil {
			return err
		}
	}
	st.usageFIFO = st.usageFIFO[:0]
	return nil
}

func (st *fileState) effectiveTokenStatus(base string) string {
	if st.forceUnverified {
		return telemetrycontract.TokenStatusUnverified
	}
	return base
}

func mergeUsageRecord(dst, next *telemetrycontract.UsageRecordInput) {
	dst.Input = maxInt64Ptr(dst.Input, next.Input)
	dst.Output = maxInt64Ptr(dst.Output, next.Output)
	dst.CacheRead = maxInt64Ptr(dst.CacheRead, next.CacheRead)
	dst.CacheWrite = maxInt64Ptr(dst.CacheWrite, next.CacheWrite)
	dst.CacheWrite1h = maxInt64Ptr(dst.CacheWrite1h, next.CacheWrite1h)
	dst.Reasoning = maxInt64Ptr(dst.Reasoning, next.Reasoning)
	dst.ReportedCostMicros = maxInt64Ptr(dst.ReportedCostMicros, next.ReportedCostMicros)
	if dst.ReportedCostMicros != nil && dst.ReportedCostCurrency == "" {
		dst.ReportedCostCurrency = next.ReportedCostCurrency
		dst.ReportedCostSource = next.ReportedCostSource
	}
	if dst.Model == "" && next.Model != "" {
		dst.Model = next.Model
		dst.ModelSource = next.ModelSource
	}
	if next.ServiceTier != "" && (dst.ServiceTier == "" || (dst.ServiceTier == "standard" && next.ServiceTier != "standard")) {
		dst.ServiceTier = next.ServiceTier
	}
	if dst.NativeRequestIDRaw == "" && next.NativeRequestIDRaw != "" {
		dst.NativeRequestIDRaw = next.NativeRequestIDRaw
	}
	if next.Status == telemetrycontract.UsageRecordStatusError {
		dst.Status = telemetrycontract.UsageRecordStatusError
	}
}

func (st *fileState) buildStepMetrics(usageBaseKeys []string) (*atifv18.Metrics, int) {
	if len(usageBaseKeys) == 0 {
		return nil, 0
	}
	var (
		sumInput, sumOutput, sumCacheRead, sumCacheWrite int64
		hasInput, hasOutput, hasCacheRead, hasCacheWrite bool
		sumCacheWrite1h                                  int64
		hasCacheWrite1h                                  bool
		sumCostMicros                                    int64
		hasCost                                          bool
		allHaveCost                                      = true
		llmCalls                                         int
		firstRec                                         *telemetrycontract.UsageRecordInput
		multiIter                                        bool
		primaryBaseKey                                   string
	)

	for _, bk := range usageBaseKeys {
		// Prevent reopened turns (e.g. tool_result arriving between two chunks
		// of the same message.id) from attributing the same base key's metrics
		// to two flushed ATIF steps.
		bh := hashKey16(bk)
		if _, already := st.run.emittedATIFBaseKeys[bh]; already {
			continue
		}
		entry, ok := st.usageByKey[bk]
		if !ok {
			continue
		}
		st.run.emittedATIFBaseKeys[bh] = struct{}{}
		if primaryBaseKey == "" {
			primaryBaseKey = entry.baseKey
		}
		recs := entry.records()
		if entry.hasIterations || len(recs) > 1 {
			multiIter = true
		}
		for i := range recs {
			r := &recs[i]
			if firstRec == nil {
				recCopy := *r
				firstRec = &recCopy
			}
			llmCalls++
			if r.Input != nil {
				sumInput += *r.Input
				hasInput = true
			}
			if r.Output != nil {
				sumOutput += *r.Output
				hasOutput = true
			}
			if r.CacheRead != nil {
				sumCacheRead += *r.CacheRead
				hasCacheRead = true
			}
			if r.CacheWrite != nil {
				sumCacheWrite += *r.CacheWrite
				hasCacheWrite = true
			}
			if r.CacheWrite1h != nil {
				sumCacheWrite1h += *r.CacheWrite1h
				hasCacheWrite1h = true
			}
			if r.ReportedCostMicros != nil {
				sumCostMicros += *r.ReportedCostMicros
				hasCost = true
			} else {
				allHaveCost = false
			}
		}
	}

	if !hasInput && !hasOutput && !hasCacheRead && !hasCacheWrite && !hasCost {
		return nil, llmCalls
	}

	m := &atifv18.Metrics{}
	if hasInput || hasCacheRead || hasCacheWrite {
		prompt := sumInput + sumCacheRead + sumCacheWrite
		m.PromptTokens = &prompt
	}
	if hasOutput {
		out := sumOutput
		m.CompletionTokens = &out
	}
	if hasCacheRead {
		cr := sumCacheRead
		m.CachedTokens = &cr
	}
	if hasCost && allHaveCost {
		costUSD := float64(sumCostMicros) / 1e6
		m.CostUSD = &costUSD
	}

	scionExtra := map[string]any{}
	if hasInput {
		scionExtra["input"] = sumInput
	}
	if hasOutput {
		scionExtra["output"] = sumOutput
	}
	if hasCacheRead {
		scionExtra["cache_read"] = sumCacheRead
	}
	if hasCacheWrite {
		scionExtra["cache_write"] = sumCacheWrite
	}
	if hasCacheWrite1h {
		scionExtra["cache_write_1h"] = sumCacheWrite1h
	}
	if firstRec != nil {
		if firstRec.InputDerivation != "" {
			scionExtra["input_derivation"] = firstRec.InputDerivation
		}
		if firstRec.TokenStatus != "" {
			scionExtra["token_status"] = firstRec.TokenStatus
		}
		if firstRec.ServiceTier != "" {
			scionExtra["service_tier"] = firstRec.ServiceTier
		}
		// O2: use the base key on multi-iteration steps so metrics.extra.scion
		// does not label an aggregated multi-iteration sum with ":iter:1".
		if multiIter && primaryBaseKey != "" {
			scionExtra["dedupe_key"] = primaryBaseKey
		} else if firstRec.DedupeKey != "" {
			scionExtra["dedupe_key"] = firstRec.DedupeKey
		}
		// O1: only hash shape-gated Anthropic request IDs matching Track 1.
		if firstRec.NativeRequestIDRaw != "" {
			scionExtra["native_request_id"] = telemetrycontract.NativeRequestIDHash(
				telemetrycontract.ClaudeRequestIDScope,
				telemetrycontract.ClaudeRequestIDEvent,
				firstRec.NativeRequestIDRaw,
			)
		}
	}
	if len(scionExtra) > 0 {
		m.Extra = map[string]any{"scion": scionExtra}
	}
	return m, llmCalls
}

// resolveServiceTier maps Claude Code's `speed` and `service_tier` fields to
// canonical `service_tier`. Claude Code writes `"service_tier": "standard"` on
// all responses and sets `"speed": "fast"` for fast-mode billing multipliers,
// so `speed` takes precedence over `service_tier` (R2).
func resolveServiceTier(speedPrimary, speedFallback, serviceTier string) string {
	return firstNonEmpty(speedPrimary, speedFallback, serviceTier)
}

func shapeGateRequestID(raw string) string {
	if anthropicRequestIDPattern.MatchString(raw) {
		return raw
	}
	return ""
}

func buildDedupeKey(msgID, reqID, sessionID, uuid string) string {
	if msgID != "" || reqID != "" {
		return fmt.Sprintf("claude:%s:%s", msgID, reqID)
	}
	if uuid != "" {
		return fmt.Sprintf("claude:%s:%s", sessionID, uuid)
	}
	return fmt.Sprintf("claude:%s:unknown", sessionID)
}

func extractAssistantContent(raw json.RawMessage) (text, reasoning string, toolBlocks []map[string]any, truncated bool) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		return "", "", nil, false
	}
	if trimmed[0] == '"' {
		var s string
		if err := json.Unmarshal(trimmed, &s); err == nil {
			out, tr := truncateText(strings.TrimSpace(s), maxFieldTextBytes)
			return out, "", nil, tr
		}
		return "", "", nil, false
	}
	if trimmed[0] != '[' {
		return "", "", nil, false
	}

	var blocks []any
	dec := json.NewDecoder(bytes.NewReader(trimmed))
	dec.UseNumber()
	if err := dec.Decode(&blocks); err != nil {
		return "", "", nil, false
	}

	var textParts []string
	var reasonParts []string
	for _, item := range blocks {
		m, ok := item.(map[string]any)
		if !ok {
			if s := stringifyValue(item); strings.TrimSpace(s) != "" {
				textParts = append(textParts, strings.TrimSpace(s))
			}
			continue
		}
		btype := stringField(m, "type")
		switch btype {
		case "tool_use":
			toolBlocks = append(toolBlocks, m)
		case "image", "document":
			textParts = append(textParts, formatBinaryBlockPlaceholder(btype, m))
		case "thinking", "reasoning", "analysis":
			val := stringField(m, "text")
			if val == "" {
				val = stringField(m, "thinking")
			}
			if strings.TrimSpace(val) != "" {
				reasonParts = append(reasonParts, strings.TrimSpace(val))
			}
		case "redacted_thinking":
			// Ported from Harbor claude_code.py:1027-1055: surface OpenRouter
			// plaintext reasoning, drop genuine Anthropic ciphertext.
			data := stringField(m, "data")
			if strings.HasPrefix(data, "openrouter.reasoning:") {
				payload := strings.TrimPrefix(data, "openrouter.reasoning:")
				if decoded, err := base64.RawStdEncoding.DecodeString(strings.TrimRight(payload, "=")); err == nil {
					var inner struct {
						Text string `json:"text"`
					}
					if err := json.Unmarshal(decoded, &inner); err == nil && strings.TrimSpace(inner.Text) != "" {
						reasonParts = append(reasonParts, strings.TrimSpace(inner.Text))
					}
				}
			}
		case "code":
			if code := stringField(m, "code"); strings.TrimSpace(code) != "" {
				textParts = append(textParts, strings.TrimSpace(code))
			}
		default:
			if txt, ok := m["text"].(string); ok {
				if strings.TrimSpace(txt) != "" {
					textParts = append(textParts, strings.TrimSpace(txt))
				}
			}
		}
	}
	joinedText, tr1 := truncateText(strings.Join(textParts, "\n\n"), maxFieldTextBytes)
	joinedReason, tr2 := truncateText(strings.Join(reasonParts, "\n\n"), maxFieldTextBytes)
	return joinedText, joinedReason, toolBlocks, tr1 || tr2
}

// formatBinaryBlockPlaceholder replaces inline base64 image/document payloads
// with a compact, deterministic placeholder so ATIF steps never blow past
// telemetrycontract.MaxNormalizerLineBytes (R3).
func formatBinaryBlockPlaceholder(blockType string, block map[string]any) string {
	mediaType := ""
	dataBytes := 0
	if src, ok := block["source"].(map[string]any); ok {
		mediaType = stringField(src, "media_type")
		if d, ok := src["data"].(string); ok {
			dataBytes = len(d)
		}
	}
	if mediaType != "" && dataBytes > 0 {
		return fmt.Sprintf("[%s omitted: media_type=%s, base64_bytes=%d]", blockType, mediaType, dataBytes)
	}
	if mediaType != "" {
		return fmt.Sprintf("[%s omitted: media_type=%s]", blockType, mediaType)
	}
	if dataBytes > 0 {
		return fmt.Sprintf("[%s omitted: base64_bytes=%d]", blockType, dataBytes)
	}
	return fmt.Sprintf("[%s omitted]", blockType)
}

func formatToolResult(block map[string]any, toolUseResult map[string]any) (string, bool) {
	var parts []string
	switch v := block["content"].(type) {
	case string:
		if strings.TrimSpace(v) != "" {
			parts = append(parts, strings.TrimSpace(v))
		}
	case []any:
		for _, item := range v {
			if m, ok := item.(map[string]any); ok {
				btype := stringField(m, "type")
				if btype == "image" || btype == "document" {
					parts = append(parts, formatBinaryBlockPlaceholder(btype, m))
					continue
				}
				if txt, ok := m["text"].(string); ok && strings.TrimSpace(txt) != "" {
					parts = append(parts, strings.TrimSpace(txt))
					continue
				}
			}
			if s := strings.TrimSpace(stringifyValue(item)); s != "" {
				parts = append(parts, s)
			}
		}
	default:
		if v != nil {
			if s := strings.TrimSpace(stringifyValue(v)); s != "" {
				parts = append(parts, s)
			}
		}
	}
	if len(parts) == 0 && len(toolUseResult) > 0 {
		var chunks []string
		if stdout := stringField(toolUseResult, "stdout"); stdout != "" {
			chunks = append(chunks, strings.TrimRight("[stdout]\n"+stdout, "\n\r\t "))
		}
		if stderr := stringField(toolUseResult, "stderr"); stderr != "" {
			chunks = append(chunks, strings.TrimRight("[stderr]\n"+stderr, "\n\r\t "))
		}
		if len(chunks) > 0 {
			parts = append(parts, strings.Join(chunks, "\n"))
		}
	}
	return truncateText(strings.Join(parts, "\n"), maxFieldTextBytes)
}

func truncateText(s string, maxBytes int) (string, bool) {
	if len(s) <= maxBytes {
		return s, false
	}
	keep := maxBytes - len(truncationMarker)
	if keep < 0 {
		keep = 0
	}
	// Avoid splitting a multi-byte UTF-8 rune at the cut boundary.
	for keep > 0 && (s[keep]&0xC0) == 0x80 {
		keep--
	}
	return s[:keep] + truncationMarker, true
}

func ensureExtraMap(m map[string]any) map[string]any {
	if m == nil {
		return map[string]any{}
	}
	return m
}

func buildAssistantExtra(ev *rawEvent, isSubagent bool, subagentID string) map[string]any {
	extra := map[string]any{}
	if ev.Message != nil {
		if ev.Message.StopReason != "" {
			extra["stop_reason"] = ev.Message.StopReason
		}
		if ev.Message.StopSequence != "" {
			extra["stop_sequence"] = ev.Message.StopSequence
		}
	}
	if isSubagent {
		extra["is_sidechain"] = true
		if subagentID != "" {
			extra["agent_id"] = subagentID
		}
	}
	if ev.CWD != "" {
		extra["cwd"] = ev.CWD
	}
	if len(extra) == 0 {
		return nil
	}
	return extra
}

func applyCost(rec *telemetrycontract.UsageRecordInput, costUSD *float64) {
	if costUSD == nil || math.IsNaN(*costUSD) || math.IsInf(*costUSD, 0) || *costUSD < 0 {
		return
	}
	micros := int64(math.Round(*costUSD * 1e6))
	rec.ReportedCostMicros = &micros
	rec.ReportedCostCurrency = "USD"
	rec.ReportedCostSource = "provider"
}

func cacheWrite1hPtr(cc *rawCacheCreation) *int64 {
	if cc == nil {
		return nil
	}
	return nonNegPtr(cc.Ephemeral1hInputTokens)
}

func nonNegPtr(p *int64) *int64 {
	if p == nil || *p < 0 {
		return nil
	}
	v := *p
	return &v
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

// resolveModel matches Track 1's resolveModelWithSource semantics: an event
// model yields (model, "event"); an absent model yields ("unknown", "unknown").
func resolveModel(model string) (string, string) {
	if model != "" {
		return model, telemetrycontract.ModelSourceEvent
	}
	return "unknown", telemetrycontract.ModelSourceUnknown
}

func ptrVal(p *int64) int64 {
	if p == nil {
		return 0
	}
	return *p
}

func normalizeTimestamp(ts string) string {
	return normalizeTimestampStrict(ts)
}

// normalizeTimestampStrict returns a canonical UTC RFC3339Nano timestamp only
// when ts parses cleanly as RFC3339/RFC3339Nano with year >= 1; otherwise "".
func normalizeTimestampStrict(ts string) string {
	ts = strings.TrimSpace(ts)
	if ts == "" {
		return ""
	}
	t, err := time.Parse(time.RFC3339Nano, ts)
	if err != nil || t.Year() < 1 {
		return ""
	}
	return t.UTC().Format(time.RFC3339Nano)
}

func optStrPtr(s string) *string {
	if s == "" {
		return nil
	}
	return &s
}

func firstNonEmpty(vals ...string) string {
	for _, v := range vals {
		if v != "" {
			return v
		}
	}
	return ""
}

func stringField(m map[string]any, key string) string {
	v, ok := m[key]
	if !ok || v == nil {
		return ""
	}
	s, _ := v.(string)
	return s
}

func stringifyValue(v any) string {
	if s, ok := v.(string); ok {
		return s
	}
	b, err := json.Marshal(v)
	if err != nil {
		return fmt.Sprint(v)
	}
	return string(b)
}

func hasNonNullJSON(raw json.RawMessage) bool {
	t := bytes.TrimSpace(raw)
	return len(t) > 0 && !bytes.Equal(t, []byte("null")) && !bytes.Equal(t, []byte(`""`)) && !bytes.Equal(t, []byte("false"))
}

func containsString(ss []string, target string) bool {
	for _, s := range ss {
		if s == target {
			return true
		}
	}
	return false
}
